package runtime

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/store"
)

// scope is the place in a run that events belong to.
type scope struct {
	tenant  core.TenantID
	session core.SessionID
	run     core.RunID
	task    core.TaskID
	step    core.StepID
}

func (in StartRunInput) scope(run core.RunID, task core.TaskID) scope {
	return scope{tenant: in.TenantID, session: in.SessionID, run: run, task: task}
}

func (s scope) at(step core.StepID) scope {
	s.step = step
	return s
}

func (s scope) ofRun() scope {
	return scope{tenant: s.tenant, session: s.session, run: s.run}
}

// event returns an event of the scope with payload as JSON.
func (s scope) event(typ string, vis core.Visibility, payload map[string]any) core.Event {
	return core.Event{
		TenantID: s.tenant, SessionID: s.session, RunID: s.run, TaskID: s.task, StepID: s.step,
		Type: typ, Visibility: vis, Payload: mustJSON(payload),
	}
}

func (o *Orchestrator) systemEvent(ctx context.Context, at scope, payload map[string]any) {
	o.emit(ctx, at.event(core.EvSystem, core.VisibilityInternal, payload))
}

var (
	errModelCall    = errors.New("model")
	errLoopDetected = errors.New("loop detected")
	errPaused       = errors.New("run paused")
	errStore        = errors.New("store")
)

// errorCode classifies err for error_recorded events.
func errorCode(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timed_out"
	case errors.Is(err, core.ErrBudgetExceeded):
		return "budget_exceeded"
	case errors.Is(err, core.ErrPolicyDenied):
		return "policy_denied"
	case errors.Is(err, model.ErrUnsupported):
		return "unsupported_capability"
	case errors.Is(err, errPaused):
		return "paused"
	case errors.Is(err, errLoopDetected):
		return "loop_detected"
	case errors.Is(err, errModelCall):
		return "provider_unavailable"
	default:
		return "failed"
	}
}

// errorEvent is the error_recorded event for err with fields.
func errorEvent(at scope, vis core.Visibility, err error, fields map[string]any) core.Event {
	return at.event(core.EvError, vis, withFields(fields, map[string]any{"code": errorCode(err), "message": err.Error()}))
}

func (o *Orchestrator) logErr(ctx context.Context, op string, err error, attrs ...any) {
	if err != nil {
		o.Log.ErrorContext(ctx, op+" failed", append(attrs, "err", err)...)
	}
}

func withFields(base, extra map[string]any) map[string]any {
	out := maps.Clone(base)
	maps.Copy(out, extra)
	return out
}

// stateEvent is the run_state_changed event for status.
func stateEvent(at scope, status core.RunStatus, reason string) core.Event {
	return at.event(core.EvRunStateChanged, core.VisibilityPublic, map[string]any{"status": status, "reason": reason})
}

// state returns the run's state while this process executes it, or nil.
func (o *Orchestrator) state(run core.RunID) *runState {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.runs[run]
}

// emit commits events alone; see commit.
func (o *Orchestrator) emit(ctx context.Context, events ...core.Event) error {
	return o.commit(ctx, store.Change{Events: events, RunID: events[0].RunID})
}

// commit stores c as one step of the run it belongs to, together with the
// usage so far. It ignores ctx's end, so what finished while the run was being
// stopped is kept. A failed write stops the run with nothing stored after it,
// and a later recovery continues from the last stored step; callers need the
// error only when what they do next relies on the write.
func (o *Orchestrator) commit(ctx context.Context, c store.Change) error {
	st := o.state(c.RunID)
	if st == nil {
		return fmt.Errorf("run %s is not executing here: %w", c.RunID, core.ErrConflict)
	}
	st.link(c.Events)
	return o.write(ctx, st, c)
}

func (o *Orchestrator) write(ctx context.Context, st *runState, c store.Change) error {
	st.writing.Lock()
	defer st.writing.Unlock()
	if st.failed != nil {
		return st.failed
	}
	usage := o.Budget.Snapshot(c.RunID)
	if c.Run.Usage == nil && usage != st.usage {
		c.Run.Usage = &usage
	}
	c.TenantID, c.Token = st.tenant, st.token
	for i := range c.Events {
		completeEvent(&c.Events[i])
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), max(o.Lease, time.Second))
	defer cancel()
	if _, err := o.Store.Commit(ctx, c); err != nil {
		st.failed = fmt.Errorf("%w: %w", errStore, err)
		o.logErr(ctx, "store a step of the run", err, "run_id", c.RunID)
		st.cancel(st.failed)
		return st.failed
	}
	st.usage = usage
	return nil
}

// link gives events their IDs, the task_spawned event of their task as
// parent, the previous event of their step as cause and the task's actor.
func (st *runState) link(events []core.Event) {
	st.activity.Lock()
	defer st.activity.Unlock()
	for i := range events {
		ev := &events[i]
		ev.ID = core.EventID(core.NewID())
		st.lastAt, st.lastEvent = time.Now(), ev.Type
		if ev.Type == core.EvTaskSpawned {
			st.taskSpawned[ev.TaskID] = ev.ID
		} else if ev.TaskID != "" {
			ev.ParentEventID = st.taskSpawned[ev.TaskID]
		}
		if ev.ActorID == "" {
			ev.ActorID = st.taskActor[ev.TaskID]
		}
		if ev.StepID != "" {
			ev.CausationID = string(st.lastInStep[ev.StepID])
			st.lastInStep[ev.StepID] = ev.ID
			if ev.Type == core.EvModelCompleted || ev.Type == core.EvToolCompleted {
				delete(st.lastInStep, ev.StepID)
			}
		}
	}
}

// completeEvent makes ev the system principal's unless it names an actor; the
// events of a run share its ID as correlation ID.
func completeEvent(ev *core.Event) {
	ev.ActorID = cmp.Or(ev.ActorID, core.SystemPrincipal)
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = time.Now().UTC()
	}
	ev.CorrelationID = cmp.Or(ev.CorrelationID, string(ev.RunID))
}

func (o *Orchestrator) spawnedEvent(runID core.RunID, task core.TaskID) core.EventID {
	st := o.state(runID)
	if st == nil || task == "" {
		return ""
	}
	st.activity.Lock()
	defer st.activity.Unlock()
	return st.taskSpawned[task]
}

// restoreSpawned links the coming events of a task that an earlier execution spawned.
func (o *Orchestrator) restoreSpawned(runID core.RunID, task core.TaskID, spawned core.EventID) {
	if st := o.state(runID); st != nil && spawned != "" {
		st.activity.Lock()
		st.taskSpawned[task] = spawned
		st.activity.Unlock()
	}
}

func (o *Orchestrator) setTaskActor(runID core.RunID, task core.TaskID, actor core.PrincipalID) {
	st := o.state(runID)
	if st == nil {
		return
	}
	st.activity.Lock()
	st.taskActor[task] = actor
	st.activity.Unlock()
}

// watchIdle emits an idle_wait diagnostic, without counting it as activity,
// whenever the run has emitted nothing for IdleWarnAfter.
func (o *Orchestrator) watchIdle(ctx context.Context, stop <-chan struct{}, log *slog.Logger, runID core.RunID, in StartRunInput, st *runState) {
	timer := time.NewTimer(o.IdleWarnAfter)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-timer.C:
		}
		st.activity.Lock()
		idle, last := time.Since(st.lastAt), st.lastEvent
		st.activity.Unlock()
		if idle < o.IdleWarnAfter {
			timer.Reset(o.IdleWarnAfter - idle)
			continue
		}
		log.WarnContext(ctx, "run idle", "idle_for", idle, "last_event", last)
		idleEvent := in.scope(runID, "").event(core.EvSystem, core.VisibilityInternal,
			map[string]any{"event": "idle_wait", "idle_for": idle.String(), "last_event": last})
		_ = o.write(ctx, st, store.Change{RunID: runID, Events: []core.Event{idleEvent}})
		timer.Reset(o.IdleWarnAfter)
	}
}

func (o *Orchestrator) startSpan(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	if o.Tracer == nil {
		return ctx, trace.SpanFromContext(ctx)
	}
	return o.Tracer.Start(ctx, name, trace.WithAttributes(attrs...))
}

// endSpan records err, without its secrets, on span and ends it.
func (o *Orchestrator) endSpan(span trace.Span, err error) {
	if err != nil {
		msg := o.Redactor.Redact(err.Error())
		span.RecordError(errors.New(msg))
		span.SetStatus(codes.Error, msg)
	}
	span.End()
}

// jsonOrText returns raw as JSON, or as a string when it is not JSON.
func jsonOrText(raw []byte) any {
	if json.Valid(raw) {
		return json.RawMessage(raw)
	}
	return string(raw)
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return b
}

// redactErr hides secrets in err's message, keeping err for errors.Is and errors.As.
func (o *Orchestrator) redactErr(err error) error {
	if err == nil || o.Redactor == nil {
		return err
	}
	if msg := o.Redactor.Redact(err.Error()); msg != err.Error() {
		return redactedError{msg: msg, err: err}
	}
	return err
}

type redactedError struct {
	msg string
	err error
}

func (e redactedError) Error() string { return e.msg }
func (e redactedError) Unwrap() error { return e.err }

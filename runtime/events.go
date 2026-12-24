package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
)

func (o *Orchestrator) systemEvent(ctx context.Context, in StartRunInput, runID core.RunID, taskID core.TaskID, payload map[string]any) {
	o.emit(ctx, core.Event{
		TenantID:   in.TenantID,
		SessionID:  in.SessionID,
		RunID:      runID,
		TaskID:     taskID,
		Type:       core.EvSystem,
		Visibility: core.VisibilityInternal,
		Payload:    mustJSON(payload),
	})
}

var (
	errModelCall    = errors.New("model")
	errLoopDetected = errors.New("loop detected")
	errPaused       = errors.New("run paused")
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

// recordError emits an error_recorded event for err with fields.
func (o *Orchestrator) recordError(ctx context.Context, in StartRunInput, runID core.RunID, taskID core.TaskID, vis core.Visibility, err error, fields map[string]any) {
	o.emit(context.WithoutCancel(ctx), core.Event{
		TenantID:   in.TenantID,
		SessionID:  in.SessionID,
		RunID:      runID,
		TaskID:     taskID,
		Type:       core.EvError,
		Visibility: vis,
		Payload:    mustJSON(withFields(fields, map[string]any{"code": errorCode(err), "message": err.Error()})),
	})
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

func (o *Orchestrator) transitionRun(ctx context.Context, runID core.RunID, tenant core.TenantID, status core.RunStatus, reason string) {
	r, err := o.Store.GetRun(ctx, tenant, runID)
	if err != nil {
		o.logErr(ctx, "read run", err, "run_id", runID)
		return
	}
	o.logErr(ctx, "update run status", o.Store.UpdateRunStatus(ctx, tenant, runID, status, reason), "run_id", runID)
	o.emit(ctx, core.Event{
		TenantID:   tenant,
		SessionID:  r.SessionID,
		RunID:      runID,
		Type:       core.EvRunStateChanged,
		Visibility: core.VisibilityPublic,
		Payload:    mustJSON(map[string]any{"status": status, "reason": reason}),
	})
}

// emit appends ev, linking it to the task_spawned event of its task as parent
// and to the previous event of its step as cause.
func (o *Orchestrator) emit(ctx context.Context, ev core.Event) {
	ev.ID = core.EventID(core.NewID())
	o.mu.Lock()
	st := o.runs[ev.RunID]
	o.mu.Unlock()
	if st != nil {
		st.activity.Lock()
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
		st.activity.Unlock()
	}
	o.appendEvent(ctx, ev)
}

func (o *Orchestrator) spawnedEvent(runID core.RunID, task core.TaskID) core.EventID {
	o.mu.Lock()
	st := o.runs[runID]
	o.mu.Unlock()
	if st == nil || task == "" {
		return ""
	}
	st.activity.Lock()
	defer st.activity.Unlock()
	return st.taskSpawned[task]
}

func (o *Orchestrator) setTaskActor(runID core.RunID, task core.TaskID, actor core.PrincipalID) {
	o.mu.Lock()
	st := o.runs[runID]
	o.mu.Unlock()
	if st == nil {
		return
	}
	st.activity.Lock()
	st.taskActor[task] = actor
	st.activity.Unlock()
}

// appendEvent stores ev, by default as the system principal's; the events of
// a run share its ID as correlation ID.
func (o *Orchestrator) appendEvent(ctx context.Context, ev core.Event) {
	if ev.ActorID == "" {
		ev.ActorID = core.SystemPrincipal
	}
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = time.Now().UTC()
	}
	if ev.CorrelationID == "" && ev.RunID != "" {
		ev.CorrelationID = string(ev.RunID)
	}
	_, err := o.Store.Append(ctx, []core.Event{ev})
	o.logErr(ctx, "append event", err, "run_id", ev.RunID, "type", ev.Type)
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
		o.appendEvent(ctx, core.Event{
			TenantID:   in.TenantID,
			SessionID:  in.SessionID,
			RunID:      runID,
			Type:       core.EvSystem,
			Visibility: core.VisibilityInternal,
			Payload:    mustJSON(map[string]any{"event": "idle_wait", "idle_for": idle.String(), "last_event": last}),
		})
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

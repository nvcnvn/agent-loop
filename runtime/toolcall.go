package runtime

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/observe"
	"github.com/nvcnvn/agent-loop/policy"
	"github.com/nvcnvn/agent-loop/store"
	"github.com/nvcnvn/agent-loop/tool"
)

type allowedTool struct {
	def              core.ToolDefinition
	reg              *tool.Registry
	exec             tool.Executor
	slot             string
	requiresApproval bool
	approvalReason   string
	budgets          []policy.ToolBudget
}

// plannedTool is a tool call of a model reply and how it will be answered.
type plannedTool struct {
	tc               model.ToolCall
	call             tool.Call
	exec             tool.Executor
	slot             string
	requiresApproval bool
	approvalReason   string
	builtin          bool
	reserved         bool // counts toward the tool's budget; it no longer does if the call never starts
	runParallel      bool
	budgets          []policy.ToolBudget
	answer           *model.Message // stored by an earlier execution
	refused          error
}

// runToolCalls answers the tool calls of one model reply, in their order.
// With earlier, an earlier execution scheduled them: results it stored are
// used, a call it had started runs again only if that is safe, and the others run now.
func (o *Orchestrator) runToolCalls(ctx context.Context, at scope, calls []model.ToolCall, earlier []*callProgress, allowed map[string]allowedTool, builtins map[string]tool.Executor, maxParallel int) ([]model.Message, error) {
	plans, err := o.planToolCalls(ctx, at, calls, earlier, allowed, builtins)
	if err != nil {
		return nil, err
	}
	// Once a call failed the task, nobody needs to decide about the others.
	waiting, stopWaiting := context.WithCancel(ctx)
	defer stopWaiting()
	approvals, err := o.askForCalls(waiting, at, plans)
	if err != nil {
		return nil, err
	}
	var once sync.Once
	var failed error // by the first call that failed the task
	fail := func(err error) {
		once.Do(func() { failed = err })
		stopWaiting()
	}

	out := make([]model.Message, len(plans))
	slots := make(chan struct{}, max(maxParallel, 1))
	clock := &o.state(at.run).clock
	run := func(i int) (err error) {
		p := plans[i]
		defer func() {
			if p.reserved {
				o.Budget.ReleaseTool(at.run, p.call.Tool.Name)
			}
		}()
		if a := approvals[i]; a != nil {
			approval, err := o.answer(waiting, a)
			if err != nil {
				if waiting.Err() != nil && ctx.Err() == nil {
					return nil
				}
				return err
			}
			if approval.Status != "approved" {
				p.refused = fmt.Errorf("call to tool %s was not approved (%s)", p.call.Tool.Name, approval.Status)
			}
		}
		if p.runParallel {
			taken := false
			clock.waiting(func() {
				select {
				case slots <- struct{}{}:
					taken = true
				case <-waiting.Done():
				}
			})
			defer func() {
				if err != nil {
					fail(err) // before the next call gets the slot
				}
				if taken {
					<-slots
				}
			}()
		}
		if waiting.Err() != nil {
			return ctx.Err()
		}
		switch {
		case p.answer != nil:
			out[i] = *p.answer
		case p.refused != nil:
			out[i], err = o.toolFailed(ctx, at, p.call, p.tc, p.refused, false)
		default:
			out[i], err = o.invokeTool(ctx, waiting, at, &p, fail)
		}
		return err
	}
	var wg sync.WaitGroup
	for i, p := range plans {
		call := func() {
			if err := run(i); err != nil {
				fail(err)
			}
		}
		if !p.runParallel {
			clock.waiting(wg.Wait)
			call()
			continue
		}
		clock.enter()
		wg.Go(func() {
			defer clock.leave()
			call()
		})
	}
	clock.waiting(wg.Wait)
	if failed != nil {
		return nil, failed
	}
	return out, nil
}

// askForCalls asks for every approval the calls need, all at once, and returns each by its call's index.
func (o *Orchestrator) askForCalls(ctx context.Context, at scope, plans []plannedTool) ([]*asked, error) {
	approvals := make([]*asked, len(plans))
	var questions []question
	var calls []int
	for i, p := range plans {
		if p.requiresApproval {
			questions = append(questions, question{
				at: at.at(p.call.StepID), key: string(p.call.StepID), reason: p.approvalReason,
				subject: map[string]any{"tool": p.call.Tool.Name},
				request: mustJSON(map[string]any{"tool": p.call.Tool.Name, "input": jsonOrText(p.call.Input)}),
			})
			calls = append(calls, i)
		}
	}
	if len(questions) == 0 {
		return approvals, nil
	}
	open, err := o.ask(ctx, questions...)
	for i, a := range open {
		approvals[calls[i]] = a
	}
	return approvals, err
}

// planToolCalls decides how each call is answered and stores the calls as scheduled, unless earlier has them.
func (o *Orchestrator) planToolCalls(ctx context.Context, at scope, calls []model.ToolCall, earlier []*callProgress, allowed map[string]allowedTool, builtins map[string]tool.Executor) ([]plannedTool, error) {
	if len(earlier) == len(calls) {
		plans := make([]plannedTool, len(calls))
		for i, tc := range calls {
			c := earlier[i]
			if c.done {
				plans[i].answer = &model.Message{Role: model.RoleTool, Name: tc.Name, ToolCallID: tc.ID, Content: c.content}
				continue
			}
			plans[i] = o.planToolCall(at.at(c.step), tc, !c.started.IsZero(), allowed, builtins)
		}
		return plans, nil
	}

	if err := o.Budget.ReserveToolCalls(at.run, len(calls)); err != nil {
		return nil, err
	}
	for _, tc := range calls {
		if tc.Name == backgroundTool { // the same check can get another answer
			continue
		}
		stalled, count := o.LoopDet.Observe(at.run, tc.Name, hashInput(tc.Input))
		if !stalled {
			continue
		}
		err := fmt.Errorf("%w on tool %s after %d identical calls", errLoopDetected, tc.Name, count)
		key := policy.ToolKey(tc.Name, hashInput(tc.Input))
		if err := o.onLoop(ctx, at, key, map[string]any{"kind": "repeated_tool_call", "tool": tc.Name, "count": count}, err); err != nil {
			o.Budget.Release(at.run, core.Usage{ToolCalls: int64(len(calls))})
			return nil, err
		}
	}
	plans := make([]plannedTool, len(calls))
	scheduled := make([]core.Event, len(calls))
	for i, tc := range calls {
		step := at.at(core.StepID(core.NewID()))
		plans[i] = o.planToolCall(step, tc, false, allowed, builtins)
		scheduled[i] = step.event(core.EvToolScheduled, core.VisibilityInternal, map[string]any{"tool": tc.Name, "input": jsonOrText(tc.Input)})
	}
	return plans, o.emit(ctx, scheduled...)
}

// planToolCall decides how one call is answered; started means an earlier
// execution had begun it, with its approval, and stored no result.
func (o *Orchestrator) planToolCall(at scope, tc model.ToolCall, started bool, allowed map[string]allowedTool, builtins map[string]tool.Executor) plannedTool {
	p := plannedTool{tc: tc, call: tool.Call{
		TenantID:       at.tenant,
		RunID:          at.run,
		TaskID:         at.task,
		StepID:         at.step,
		ID:             tc.ID,
		Tool:           core.ToolDefinition{Name: tc.Name},
		Input:          tc.Input,
		IdempotencyKey: string(at.step),
		Secrets:        o.toolSecrets(),
	}}
	if exec, ok := builtins[tc.Name]; ok {
		p.call.Tool, p.exec, p.builtin, p.runParallel = core.ToolDefinition{ID: core.ToolID(tc.Name), Name: tc.Name}, exec, true, tc.Name == delegateTool && !delegatesInBackground(tc)
		return p
	}
	t, ok := allowed[tc.Name]
	if ok {
		p.call.Tool = t.def
	}
	if started && !(ok && repeatable(t.def)) {
		p.refused = errCutOff
		return p
	}
	if !ok {
		p.refused = fmt.Errorf("%w: tool %s is not available to this agent", core.ErrPolicyDenied, tc.Name)
		return p
	}
	if err := t.reg.CheckInput(tc.Name, tc.Input); err != nil {
		p.refused = fmt.Errorf("invalid input for tool %s: %w", tc.Name, err)
		return p
	}
	if !started {
		if err := o.Budget.ReserveTool(at.run, t.def.Name, t.budgets...); err != nil {
			p.refused = err
			return p
		}
		p.reserved, p.requiresApproval, p.approvalReason = true, t.requiresApproval, t.approvalReason
	}
	p.exec, p.slot, p.budgets = t.exec, t.slot, t.budgets
	p.runParallel = t.def.Concurrency == core.ConcurrencyParallelRead || t.def.Concurrency == core.ConcurrencyParallelIsolatedWrite
	return p
}

// toolCallRetried names the system event of a retry, which counts as a tool call.
const toolCallRetried = "tool_call_retried"

// errCutOff tells the model about a call that may or may not have happened.
var errCutOff = errors.New("interrupted: the process running this call stopped before its result was stored, " +
	"so it may or may not have taken effect; check its effect before calling it again")

// repeatable reports whether a call that may already have run may run again
// with its idempotency key.
func repeatable(def core.ToolDefinition) bool {
	return def.Idempotency == core.IdemIdempotent || def.Idempotency == core.IdemConditionalIdempotent ||
		def.SideEffect == core.SideNone || def.SideEffect == core.SideReadExternal
}

// invokeTool runs a tool call, retrying it as ToolRetry allows, within its time budgets.
// Once waiting ends, as another call failed the task, a call that has not started
// never does, no person is asked, and a delegated agent stops; a tool that runs may finish.
func (o *Orchestrator) invokeTool(ctx, waiting context.Context, at scope, p *plannedTool, failed func(error)) (_ model.Message, err error) {
	if p.builtin {
		ctx = waiting
	}
	call, tc := p.call, p.tc
	at = at.at(call.StepID)
	ctx, span := o.startSpan(ctx, "execute_tool "+call.Tool.Name,
		attribute.String("gen_ai.operation.name", "execute_tool"),
		attribute.String("gen_ai.tool.name", call.Tool.Name),
		attribute.String("agentloop.step_id", string(call.StepID)))
	defer func() { o.endSpan(span, err) }()
	// Built-ins take no slot: a delegating task holding one its descendants
	// wait for would deadlock, and a question would block other runs' questions.
	slot := &toolSlot{sems: &o.sems, key: p.slot, limit: o.Concurrency.PerTool}
	if call.Tool.Concurrency == core.ConcurrencyExclusive {
		slot.limit = 1
	}
	if err := slot.take(waiting); err != nil {
		return model.Message{}, fmt.Errorf("tool %s: %w", call.Tool.Name, err)
	}
	defer func() {
		if err != nil {
			failed(err) // before the next call gets the slot
		}
		slot.leave()
	}()
	if waiting.Err() != nil { // a call stored as started counts as one that may have happened
		return model.Message{}, fmt.Errorf("tool %s: %w", call.Tool.Name, waiting.Err())
	}
	p.reserved = false
	if err := o.emit(ctx, at.event(core.EvToolStarted, core.VisibilityInternal, map[string]any{"tool": call.Tool.Name})); err != nil {
		return model.Message{}, err
	}
	callStart := time.Now()
	res, took, cost, err := o.executeWithRetries(ctx, waiting, at, p.exec, call, p.budgets, slot)
	if err != nil {
		span.RecordError(errors.New(o.Redactor.Redact(err.Error())))
	}
	o.Metrics.Observe("agentloop_tool_call_duration_seconds", time.Since(callStart).Seconds(), "tool", call.Tool.Name)
	o.Budget.CommitTool(at.run, call.Tool.Name, took, cost)
	var costErr error
	if cost > 0 {
		costErr = o.Budget.Commit(at.run, core.Usage{CostUnits: cost})
	}
	fail := func(err error, fatal bool) (model.Message, error) {
		msg, serr := o.toolFailed(ctx, at, call, tc, err, fatal)
		if fatal {
			return model.Message{}, fmt.Errorf("tool %s: %w", call.Tool.Name, err)
		}
		return msg, serr
	}
	if err != nil && o.state(at.run).interrupted(ctx) { // the next execution finds out what became of the call
		return model.Message{}, fmt.Errorf("tool %s: %w", call.Tool.Name, err)
	}
	if err != nil {
		return fail(cmp.Or(costErr, err), costErr != nil || ctx.Err() != nil || errors.Is(err, errNotAsked) || errors.Is(err, core.ErrBudgetExceeded) || errors.Is(err, errLoopDetected))
	}
	for _, a := range res.Artifacts {
		if err := o.checkArtifactSize(cmp.Or(a.Name, call.Tool.Name), len(a.Content)); err != nil {
			return fail(err, false)
		}
	}
	output := bytes.ToValidUTF8(res.Output, []byte("\uFFFD"))
	artifacts, events := toolArtifacts(at, call.Tool.Name, res.Artifacts)
	o.Metrics.Add("agentloop_tool_calls_total", 1, "tool", call.Tool.Name, "outcome", "ok")
	completed := map[string]any{"tool": call.Tool.Name}
	if json.Valid(output) {
		completed["output"] = json.RawMessage(output)
	}
	// Encoding rewrites the whitespace and escapes of JSON, and the model must be told the same again.
	if !bytes.Equal(mustJSON(json.RawMessage(output)), output) {
		completed["output_text"] = string(output)
	}
	if len(artifacts) > 0 {
		var ids []string
		for _, a := range artifacts {
			ids = append(ids, a.ID)
		}
		completed["artifacts"] = ids
	}
	if cost > 0 {
		completed["cost_units"] = cost
	}
	if err := o.commit(ctx, store.Change{
		RunID: at.run, Artifacts: artifacts, Events: append(events, at.event(core.EvToolCompleted, core.VisibilityInternal, completed)),
	}); err != nil {
		return model.Message{}, err
	}
	if costErr != nil {
		return model.Message{}, fmt.Errorf("tool %s: %w", call.Tool.Name, costErr)
	}
	return model.Message{
		Role:       model.RoleTool,
		Name:       call.Tool.Name,
		ToolCallID: tc.ID,
		Content:    string(output),
	}, nil
}

// toolArtifacts returns what a tool call produced as artifacts to store, each with its artifact_created event.
func toolArtifacts(at scope, producer string, produced []tool.Artifact) ([]store.Artifact, []core.Event) {
	var artifacts []store.Artifact
	var events []core.Event
	for _, p := range produced {
		a := store.Artifact{
			ID: core.NewID(), TenantID: at.tenant, SessionID: at.session, RunID: at.run, TaskID: at.task, StepID: at.step, Producer: producer,
			Kind: cmp.Or(p.Kind, "file"), Name: cmp.Or(p.Name, producer), MimeType: cmp.Or(p.MimeType, "application/octet-stream"),
			Content: p.Content, Metadata: p.Metadata,
		}
		artifacts = append(artifacts, a)
		events = append(events, at.event(core.EvArtifact, core.VisibilityParticipant, map[string]any{
			"artifact_id": a.ID, "name": a.Name, "kind": a.Kind, "mime_type": a.MimeType, "size": len(a.Content), "producer": a.Producer,
		}))
	}
	return artifacts, events
}

func (o *Orchestrator) checkArtifactSize(name string, size int) error {
	if o.MaxArtifactBytes > 0 && int64(size) > o.MaxArtifactBytes {
		return fmt.Errorf("%s is %d bytes, more than the %d an artifact may hold", name, size, o.MaxArtifactBytes)
	}
	return nil
}

// errNotAsked ends a call that needed a person's permission to go on after another call had failed the task.
var errNotAsked = errors.New("the task failed before the call could go on")

// within is context.WithTimeout, without a timeout when d is zero.
func within(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d == 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

// toolSlot is a call's place among the running calls of its tool; one without a key needs none.
type toolSlot struct {
	sems    *policy.Semaphores
	key     string
	limit   int
	release func()
}

func (s *toolSlot) take(ctx context.Context) (err error) {
	if s.key != "" {
		s.release, err = s.sems.Acquire(ctx, s.key, s.limit)
	}
	return err
}

func (s *toolSlot) leave() {
	if s.release != nil {
		s.release()
		s.release = nil
	}
}

// executeWithRetries calls exec until it succeeds or may not be retried, and
// returns how long its attempts took together and what they cost. Only
// idempotent and conditionally idempotent tools (each call carries its step ID
// as idempotency key) are retried, after tool.ErrTransient or a timeout of
// the call itself, while the run has tool calls and the tool time left.
func (o *Orchestrator) executeWithRetries(ctx, waiting context.Context, at scope, exec tool.Executor, call tool.Call, budgets []policy.ToolBudget, slot *toolSlot) (res tool.Result, took time.Duration, cost int64, err error) {
	left, usedUp := o.Budget.ToolTimeLeft(at.run, call.Tool.Name, budgets...)
	if usedUp {
		return res, 0, 0, fmt.Errorf("tool %s used its time budget for this run", call.Tool.Name)
	}
	bctx, stop := within(ctx, left)
	defer func() { stop() }()
	since := time.Now()
	outOfTime := func(err error) error {
		return fmt.Errorf("tool %s used the rest of its time budget for this run: %w", call.Tool.Name, err)
	}
	backoff := o.ToolRetry.Backoff
	for attempt := 1; ; attempt++ {
		tctx, cancel := bctx, context.CancelFunc(func() {})
		if call.Tool.Timeout > 0 {
			tctx, cancel = context.WithTimeout(bctx, call.Tool.Timeout)
		}
		start := time.Now()
		res, err = safeExecute(tctx, exec, call)
		err = o.redactErr(err)
		cancel()
		took += time.Since(start)
		cost += max(res.CostUnits, 0)
		if err != nil && bctx.Err() != nil && ctx.Err() == nil {
			return res, took, cost, outOfTime(err)
		}
		if err == nil || !o.retriesTool(ctx, call, attempt, err) {
			return res, took, cost, err
		}
		if stalled, n := o.LoopDet.ObserveRetry(at.run); stalled {
			storm := fmt.Errorf("%w: %d retries within %s, the last of tool %s after: %w", errLoopDetected, n, o.LoopDet.RetryWindow, call.Tool.Name, err)
			spent := time.Since(since)
			slot.leave() // a person may be asked, and other calls need not wait for that
			if lerr := o.onLoop(waiting, at, "", map[string]any{"kind": "retry_storm", "retries": n, "tool": call.Tool.Name}, storm); lerr != nil {
				if waiting.Err() != nil {
					lerr = fmt.Errorf("%w: %w", errNotAsked, lerr)
				}
				return res, took, cost, lerr
			}
			if serr := slot.take(waiting); serr != nil {
				return res, took, cost, fmt.Errorf("%w: %w", errNotAsked, serr)
			}
			if left > 0 { // the answer took none of the tool's time
				stop()
				left = max(left-spent, 1)
				bctx, stop = within(ctx, left)
				since = time.Now()
			}
		}
		if o.Budget.ReserveToolCall(at.run) != nil {
			return res, took, cost, err
		}
		o.systemEvent(ctx, at, map[string]any{"event": toolCallRetried, "tool": call.Tool.Name, "attempt": attempt + 1, "error": err.Error()})
		select {
		case <-ctx.Done():
			return res, took, cost, ctx.Err()
		case <-bctx.Done():
			return res, took, cost, outOfTime(err)
		case <-time.After(backoff):
		}
		backoff *= 2
	}
}

// retriesTool reports whether a failed call may run again.
func (o *Orchestrator) retriesTool(ctx context.Context, call tool.Call, attempt int, err error) bool {
	safe := call.Tool.Idempotency == core.IdemIdempotent || call.Tool.Idempotency == core.IdemConditionalIdempotent
	return safe && attempt < o.ToolRetry.MaxAttempts && ctx.Err() == nil &&
		(errors.Is(err, tool.ErrTransient) || errors.Is(err, context.DeadlineExceeded))
}

func safeExecute(ctx context.Context, exec tool.Executor, call tool.Call) (res tool.Result, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return exec.Execute(ctx, call)
}

// toolFailed stores a failed call and returns what the model is told. A fatal
// error, which fails the task, is recorded with its code so re-execution fails the same way.
func (o *Orchestrator) toolFailed(ctx context.Context, at scope, call tool.Call, tc model.ToolCall, err error, fatal bool) (model.Message, error) {
	o.Log.WarnContext(ctx, "tool call failed", "run_id", at.run, "task_id", at.task, "tool", call.Tool.Name, "err", err)
	// A refused call's name comes from model output, so it must not become a label value.
	label := call.Tool.Name
	if call.Tool.ID == "" {
		label = "unknown"
	}
	o.Metrics.Add("agentloop_tool_calls_total", 1, "tool", label, "outcome", "error")
	msg := o.Redactor.Redact(err.Error())
	failed := map[string]any{"tool": call.Tool.Name, "error": msg}
	if fatal {
		failed["fatal"] = errorCode(err)
	}
	stored := o.emit(ctx, at.at(call.StepID).event(core.EvToolCompleted, core.VisibilityInternal, failed))
	return model.Message{Role: model.RoleTool, Name: call.Tool.Name, ToolCallID: tc.ID, Content: toolError(msg)}, stored
}

// toolError is what the model is told about a call that failed with msg.
func toolError(msg string) string { return string(mustJSON(map[string]string{"error": msg})) }

// toolResult is a tool_call_completed event's payload.
type toolResult struct {
	tool   string
	output string
	err    string
	fatal  string // the code of an error that failed the task
	cost   int64
}

func parseToolResult(payload json.RawMessage) (toolResult, error) {
	var p struct {
		Tool       string          `json:"tool"`
		Output     json.RawMessage `json:"output"`
		OutputText string          `json:"output_text"`
		Error      string          `json:"error"`
		Fatal      string          `json:"fatal"`
		CostUnits  int64           `json:"cost_units"`
	}
	err := json.Unmarshal(payload, &p)
	return toolResult{tool: p.Tool, output: cmp.Or(p.OutputText, string(p.Output)), err: p.Error, fatal: p.Fatal, cost: p.CostUnits}, err
}

// content is what the model was told about the call.
func (r toolResult) content() string {
	if r.err != "" {
		return toolError(r.err)
	}
	return r.output
}

func hashInput(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8])
}

// toolSecrets is Secrets, adding each secret it gives out to Redactor.
func (o *Orchestrator) toolSecrets() tool.Secrets {
	if o.Secrets == nil {
		return nil
	}
	return redactedSecrets{o.Secrets, o.Redactor}
}

type redactedSecrets struct {
	tool.Secrets
	redactor *observe.Redactor
}

func (r redactedSecrets) Secret(ctx context.Context, tenant core.TenantID, name string) (string, error) {
	v, err := r.Secrets.Secret(ctx, tenant, name)
	if err == nil {
		r.redactor.Add(v)
	}
	return v, err
}

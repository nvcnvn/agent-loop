package runtime

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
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

func (o *Orchestrator) runToolCalls(ctx context.Context, tenant core.TenantID, session core.SessionID, runID core.RunID, taskID core.TaskID, calls []model.ToolCall, allowed map[string]allowedTool, builtins map[string]tool.Executor, maxParallel int) ([]model.Message, error) {
	type toolOut struct {
		idx int
		msg model.Message
		err error
	}
	type plannedTool struct {
		idx              int
		tc               model.ToolCall
		call             tool.Call
		exec             tool.Executor
		slot             string
		requiresApproval bool
		approvalReason   string
		runParallel      bool
		refused          error
		budgets          []policy.ToolBudget
	}

	if err := o.Budget.ReserveToolCalls(runID, len(calls)); err != nil {
		return nil, err
	}
	reserved := core.Usage{ToolCalls: int64(len(calls))}
	plans := make([]plannedTool, 0, len(calls))
	preflightOK := false
	defer func() {
		if !preflightOK {
			o.Budget.Release(runID, reserved)
		}
	}()

	for i, tc := range calls {
		if stalled, count := o.LoopDet.Observe(runID, tc.Name, hashInput(tc.Input)); stalled {
			err := fmt.Errorf("%w on tool %s after %d identical calls", errLoopDetected, tc.Name, count)
			key := policy.ToolKey(tc.Name, hashInput(tc.Input))
			if err := o.onLoop(ctx, tenant, session, runID, taskID, key, map[string]any{"kind": "repeated_tool_call", "tool": tc.Name, "count": count}, err); err != nil {
				return nil, err
			}
		}
		stepID := core.StepID(core.NewID())
		callRec := tool.Call{
			TenantID:       tenant,
			RunID:          runID,
			TaskID:         taskID,
			StepID:         stepID,
			Tool:           core.ToolDefinition{Name: tc.Name},
			Input:          tc.Input,
			IdempotencyKey: string(stepID),
			Secrets:        o.toolSecrets(),
		}
		if exec, ok := builtins[tc.Name]; ok {
			callRec.Tool = core.ToolDefinition{ID: core.ToolID(tc.Name), Name: tc.Name}
			plans = append(plans, plannedTool{idx: i, tc: tc, call: callRec, exec: exec, runParallel: tc.Name == delegateTool})
			continue
		}
		allowedTool, ok := allowed[tc.Name]
		if !ok {
			plans = append(plans, plannedTool{idx: i, tc: tc, call: callRec, refused: fmt.Errorf("%w: tool %s is not available to this agent", core.ErrPolicyDenied, tc.Name)})
			continue
		}
		if err := allowedTool.reg.CheckInput(tc.Name, tc.Input); err != nil {
			callRec.Tool = allowedTool.def
			plans = append(plans, plannedTool{idx: i, tc: tc, call: callRec, refused: fmt.Errorf("invalid input for tool %s: %w", tc.Name, err)})
			continue
		}
		def := allowedTool.def
		callRec.Tool = def
		if err := o.Budget.ReserveTool(runID, def.Name, allowedTool.budgets...); err != nil {
			plans = append(plans, plannedTool{idx: i, tc: tc, call: callRec, refused: err})
			continue
		}
		plans = append(plans, plannedTool{
			budgets:          allowedTool.budgets,
			idx:              i,
			tc:               tc,
			call:             callRec,
			exec:             allowedTool.exec,
			slot:             allowedTool.slot,
			requiresApproval: allowedTool.requiresApproval,
			approvalReason:   allowedTool.approvalReason,
			runParallel:      def.Concurrency == core.ConcurrencyParallelRead || def.Concurrency == core.ConcurrencyParallelIsolatedWrite,
		})
	}
	preflightOK = true
	o.persistUsage(ctx, tenant, runID)

	results := make(chan toolOut, len(calls))
	group := make(chan struct{}, max(maxParallel, 1))
	gctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup

	for _, plan := range plans {
		o.emit(ctx, core.Event{
			TenantID:   tenant,
			SessionID:  session,
			RunID:      runID,
			TaskID:     taskID,
			StepID:     plan.call.StepID,
			Type:       core.EvToolScheduled,
			Visibility: core.VisibilityInternal,
			Payload:    mustJSON(map[string]any{"tool": plan.call.Tool.Name, "input": json.RawMessage(plan.tc.Input)}),
		})
	}

	for i := range plans {
		if plans[i].requiresApproval {
			call := plans[i].call
			request := mustJSON(map[string]any{"tool": call.Tool.Name, "input": json.RawMessage(call.Input)})
			approval, err := o.awaitApproval(gctx, tenant, session, runID, taskID, call.StepID, plans[i].approvalReason, map[string]any{"tool": call.Tool.Name}, request)
			status := approval.Status
			if err != nil {
				return nil, err
			}
			if status != "approved" {
				plans[i].refused = fmt.Errorf("call to tool %s was not approved (%s)", plans[i].call.Tool.Name, status)
				o.Budget.ReleaseTool(runID, plans[i].call.Tool.Name)
			}
		}
	}

	for _, plan := range plans {
		if plan.refused != nil {
			results <- toolOut{idx: plan.idx, msg: o.toolFailed(ctx, tenant, session, runID, taskID, plan.call, plan.tc, plan.refused, false)}
			continue
		}
		if plan.runParallel {
			select {
			case group <- struct{}{}:
			case <-gctx.Done():
				results <- toolOut{idx: plan.idx, err: gctx.Err()}
				continue
			}
			wg.Add(1)
			go func(plan plannedTool) {
				defer wg.Done()
				defer func() { <-group }()
				msg, err := o.invokeTool(gctx, plan.exec, plan.slot, plan.call, plan.tc, plan.budgets, tenant, session, runID, taskID)
				results <- toolOut{idx: plan.idx, msg: msg, err: err}
			}(plan)
		} else {
			wg.Wait()
			msg, err := o.invokeTool(gctx, plan.exec, plan.slot, plan.call, plan.tc, plan.budgets, tenant, session, runID, taskID)
			results <- toolOut{idx: plan.idx, msg: msg, err: err}
		}
	}
	wg.Wait()
	close(results)

	collected := make([]toolOut, 0, len(calls))
	for r := range results {
		collected = append(collected, r)
	}
	sort.Slice(collected, func(i, j int) bool { return collected[i].idx < collected[j].idx })

	out := make([]model.Message, 0, len(collected))
	for _, r := range collected {
		if r.err != nil {
			return nil, r.err
		}
		out = append(out, r.msg)
	}
	return out, nil
}

// invokeTool runs a tool call, retrying it as ToolRetry allows, within its time budgets.
func (o *Orchestrator) invokeTool(ctx context.Context, exec tool.Executor, slot string, call tool.Call, tc model.ToolCall, budgets []policy.ToolBudget, tenant core.TenantID, session core.SessionID, runID core.RunID, taskID core.TaskID) (_ model.Message, err error) {
	ctx, span := o.startSpan(ctx, "execute_tool "+call.Tool.Name,
		attribute.String("gen_ai.operation.name", "execute_tool"),
		attribute.String("gen_ai.tool.name", call.Tool.Name),
		attribute.String("agentloop.step_id", string(call.StepID)))
	defer func() { o.endSpan(span, err) }()
	// Built-ins take no slot: a delegating task holding one its descendants
	// wait for would deadlock, and a question would block other runs' questions.
	if slot != "" {
		limit := o.Concurrency.PerTool
		if call.Tool.Concurrency == core.ConcurrencyExclusive {
			limit = 1
		}
		releaseTool, err := o.sems.Acquire(ctx, slot, limit)
		if err != nil {
			return model.Message{}, fmt.Errorf("tool %s: %w", call.Tool.Name, err)
		}
		defer releaseTool()
	}
	o.emit(ctx, core.Event{
		TenantID:   tenant,
		SessionID:  session,
		RunID:      runID,
		TaskID:     taskID,
		StepID:     call.StepID,
		Type:       core.EvToolStarted,
		Visibility: core.VisibilityInternal,
		Payload:    mustJSON(map[string]any{"tool": call.Tool.Name}),
	})
	callStart := time.Now()
	res, took, cost, err := o.executeWithRetries(ctx, exec, call, budgets, tenant, session, runID, taskID)
	if err != nil {
		span.RecordError(errors.New(o.Redactor.Redact(err.Error())))
	}
	o.Metrics.Observe("agentloop_tool_call_duration_seconds", time.Since(callStart).Seconds(), "tool", call.Tool.Name)
	o.Budget.CommitTool(runID, call.Tool.Name, took, cost)
	var costErr error
	if cost > 0 {
		costErr = o.Budget.Commit(runID, core.Usage{CostUnits: cost})
		o.persistUsage(ctx, tenant, runID)
	}
	if err != nil {
		if fatal := ctx.Err() != nil || errors.Is(err, core.ErrBudgetExceeded) || errors.Is(err, errLoopDetected); fatal {
			o.toolFailed(ctx, tenant, session, runID, taskID, call, tc, err, true)
			return model.Message{}, fmt.Errorf("tool %s: %w", call.Tool.Name, err)
		}
		if costErr != nil {
			o.toolFailed(ctx, tenant, session, runID, taskID, call, tc, costErr, true)
			return model.Message{}, fmt.Errorf("tool %s: %w", call.Tool.Name, costErr)
		}
		return o.toolFailed(ctx, tenant, session, runID, taskID, call, tc, err, false), nil
	}
	artifacts, err := o.storeArtifacts(ctx, tenant, session, runID, taskID, call, res.Artifacts)
	if err != nil {
		if ctx.Err() != nil {
			o.toolFailed(ctx, tenant, session, runID, taskID, call, tc, err, true)
			return model.Message{}, fmt.Errorf("tool %s: %w", call.Tool.Name, err)
		}
		return o.toolFailed(ctx, tenant, session, runID, taskID, call, tc, err, false), nil
	}
	o.Metrics.Add("agentloop_tool_calls_total", 1, "tool", call.Tool.Name, "outcome", "ok")
	completed := map[string]any{"tool": call.Tool.Name, "output": json.RawMessage(res.Output)}
	if len(artifacts) > 0 {
		completed["artifacts"] = artifacts
	}
	if cost > 0 {
		completed["cost_units"] = cost
	}
	o.emit(ctx, core.Event{
		TenantID:   tenant,
		SessionID:  session,
		RunID:      runID,
		TaskID:     taskID,
		StepID:     call.StepID,
		Type:       core.EvToolCompleted,
		Visibility: core.VisibilityInternal,
		Payload:    mustJSON(completed),
	})
	if costErr != nil {
		return model.Message{}, fmt.Errorf("tool %s: %w", call.Tool.Name, costErr)
	}
	return model.Message{
		Role:       model.RoleTool,
		Name:       call.Tool.Name,
		ToolCallID: tc.ID,
		Content:    string(res.Output),
	}, nil
}

func failedPayload(name, msg, code string, fatal bool) map[string]any {
	p := map[string]any{"tool": name, "error": msg}
	if fatal {
		p["fatal"] = code
	}
	return p
}

// storeArtifacts stores what a tool call produced, each with an
// artifact_created event, and returns their IDs.
func (o *Orchestrator) storeArtifacts(ctx context.Context, tenant core.TenantID, session core.SessionID, runID core.RunID, taskID core.TaskID, call tool.Call, produced []tool.Artifact) ([]string, error) {
	for _, p := range produced {
		if err := o.checkArtifactSize(cmp.Or(p.Name, call.Tool.Name), len(p.Content)); err != nil {
			return nil, err
		}
	}
	var ids []string
	for _, p := range produced {
		a := store.Artifact{
			TenantID: tenant, SessionID: session, RunID: runID, TaskID: taskID, StepID: call.StepID, Producer: call.Tool.Name,
			Kind: cmp.Or(p.Kind, "file"), Name: cmp.Or(p.Name, call.Tool.Name), MimeType: p.MimeType, Content: p.Content, Metadata: p.Metadata,
		}
		id, err := o.Store.PutArtifact(ctx, a)
		if err != nil {
			return nil, fmt.Errorf("store artifact %q: %w", a.Name, err)
		}
		ids = append(ids, id)
		o.emit(ctx, core.Event{
			TenantID:   tenant,
			SessionID:  session,
			RunID:      runID,
			TaskID:     taskID,
			StepID:     call.StepID,
			Type:       core.EvArtifact,
			Visibility: core.VisibilityParticipant,
			Payload: mustJSON(map[string]any{
				"artifact_id": id, "name": a.Name, "kind": a.Kind, "mime_type": cmp.Or(a.MimeType, "application/octet-stream"),
				"size": len(a.Content), "producer": a.Producer,
			}),
		})
	}
	return ids, nil
}

func (o *Orchestrator) checkArtifactSize(name string, size int) error {
	if o.MaxArtifactBytes > 0 && int64(size) > o.MaxArtifactBytes {
		return fmt.Errorf("%s is %d bytes, more than the %d an artifact may hold", name, size, o.MaxArtifactBytes)
	}
	return nil
}

// executeWithRetries calls exec until it succeeds or may not be retried, and
// returns how long its attempts took together and what they cost. Only
// idempotent and conditionally idempotent tools (each call carries its step ID
// as idempotency key) are retried, after tool.ErrTransient or a timeout of
// the call itself, while the run has tool calls and the tool time left.
func (o *Orchestrator) executeWithRetries(ctx context.Context, exec tool.Executor, call tool.Call, budgets []policy.ToolBudget, tenant core.TenantID, session core.SessionID, runID core.RunID, taskID core.TaskID) (res tool.Result, took time.Duration, cost int64, err error) {
	left, usedUp := o.Budget.ToolTimeLeft(runID, call.Tool.Name, budgets...)
	if usedUp {
		return res, 0, 0, fmt.Errorf("tool %s used its time budget for this run", call.Tool.Name)
	}
	bctx := ctx
	if left > 0 {
		var cancel context.CancelFunc
		bctx, cancel = context.WithTimeout(ctx, left)
		defer cancel()
	}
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
		if stalled, n := o.LoopDet.ObserveRetry(runID); stalled {
			storm := fmt.Errorf("%w: %d retries within %s, the last of tool %s after: %w", errLoopDetected, n, o.LoopDet.RetryWindow, call.Tool.Name, err)
			if lerr := o.onLoop(ctx, tenant, session, runID, taskID, "", map[string]any{"kind": "retry_storm", "retries": n, "tool": call.Tool.Name}, storm); lerr != nil {
				return res, took, cost, lerr
			}
		}
		if o.Budget.ReserveToolCall(runID) != nil {
			return res, took, cost, err
		}
		o.emit(ctx, core.Event{
			TenantID:   tenant,
			SessionID:  session,
			RunID:      runID,
			TaskID:     taskID,
			StepID:     call.StepID,
			Type:       core.EvSystem,
			Visibility: core.VisibilityInternal,
			Payload:    mustJSON(map[string]any{"event": "tool_call_retried", "tool": call.Tool.Name, "attempt": attempt + 1, "error": err.Error()}),
		})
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

// toolFailed records a failed call and returns what the model is told. A fatal
// error, which fails the task, is recorded with its code so re-execution fails the same way.
func (o *Orchestrator) toolFailed(ctx context.Context, tenant core.TenantID, session core.SessionID, runID core.RunID, taskID core.TaskID, call tool.Call, tc model.ToolCall, err error, fatal bool) model.Message {
	o.Log.WarnContext(ctx, "tool call failed", "run_id", runID, "task_id", taskID, "tool", call.Tool.Name, "err", err)
	// A refused call's name comes from model output, so it must not become a label value.
	label := call.Tool.Name
	if call.Tool.ID == "" {
		label = "unknown"
	}
	o.Metrics.Add("agentloop_tool_calls_total", 1, "tool", label, "outcome", "error")
	o.emit(ctx, core.Event{
		TenantID:   tenant,
		SessionID:  session,
		RunID:      runID,
		TaskID:     taskID,
		StepID:     call.StepID,
		Type:       core.EvToolCompleted,
		Visibility: core.VisibilityInternal,
		Payload:    mustJSON(failedPayload(call.Tool.Name, o.Redactor.Redact(err.Error()), errorCode(err), fatal)),
	})
	return model.Message{
		Role:       model.RoleTool,
		Name:       call.Tool.Name,
		ToolCallID: tc.ID,
		Content:    string(mustJSON(map[string]string{"error": o.Redactor.Redact(err.Error())})),
	}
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

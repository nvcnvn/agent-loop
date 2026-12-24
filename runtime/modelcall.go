package runtime

import (
	"context"
	"fmt"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
)

// modelCall makes one budgeted, traced and recorded model call for agent,
// filling the request's IDs and model.
func (o *Orchestrator) modelCall(ctx context.Context, runID core.RunID, in StartRunInput, taskID core.TaskID, agent Agent, req model.ChatRequest) (model.ChatResponse, error) {
	if err := o.checkCost(ctx, runID, in, taskID); err != nil {
		return model.ChatResponse{}, err
	}
	if err := o.Budget.ReserveModelCall(runID); err != nil {
		return model.ChatResponse{}, err
	}
	stepID := core.StepID(core.NewID())
	req.TenantID, req.RunID, req.StepID, req.Model = in.TenantID, runID, stepID, agent.Model
	// ponytail: the whole request is stored per call, so a task's stored history
	// grows quadratically with its tool loops; store deltas if that ever matters.
	o.emit(ctx, core.Event{
		TenantID:      in.TenantID,
		SessionID:     in.SessionID,
		RunID:         runID,
		TaskID:        taskID,
		StepID:        stepID,
		Type:          core.EvModelStarted,
		Visibility:    core.VisibilityInternal,
		ActorID:       core.AgentPrincipal(agent.Name),
		Payload:       mustJSON(map[string]any{"model": agent.Model, "agent": agent.Name}),
		HiddenPayload: mustJSON(map[string]any{"request": req}),
	})

	releaseAgent, err := o.sems.Acquire(ctx, "agent:"+string(agent.tenant)+"/"+agent.Name, o.Concurrency.PerAgent)
	if err != nil {
		return model.ChatResponse{}, err
	}
	callStart := time.Now()
	cctx, span := o.startSpan(ctx, "chat "+agent.Model,
		attribute.String("gen_ai.operation.name", "chat"),
		attribute.String("gen_ai.request.model", agent.Model),
		attribute.String("agentloop.step_id", string(stepID)))
	resp, err := o.chat(cctx, agent, req, Delta{RunID: runID, TaskID: taskID, StepID: stepID, Agent: agent.Name})
	span.SetAttributes(
		attribute.Int64("gen_ai.usage.input_tokens", resp.Usage.PromptTokens),
		attribute.Int64("gen_ai.usage.output_tokens", resp.Usage.CompletionTokens),
		attribute.Int("agentloop.tool_calls", len(resp.ToolCalls)))
	o.endSpan(span, err)
	releaseAgent()
	o.Metrics.Observe("agentloop_model_call_duration_seconds", time.Since(callStart).Seconds(), "model", agent.Model)
	if err != nil {
		o.Metrics.Add("agentloop_model_calls_total", 1, "model", agent.Model, "outcome", "error")
		return model.ChatResponse{}, fmt.Errorf("%w: %w", errModelCall, o.redactErr(err))
	}
	o.Metrics.Add("agentloop_model_calls_total", 1, "model", agent.Model, "outcome", "ok")
	o.Metrics.Add("agentloop_tokens_total", float64(resp.Usage.PromptTokens), "model", agent.Model, "type", "prompt")
	o.Metrics.Add("agentloop_tokens_total", float64(resp.Usage.CompletionTokens), "model", agent.Model, "type", "completion")
	o.Metrics.Add("agentloop_cost_units_total", float64(resp.Usage.CostUnits), "model", agent.Model)
	usage := resp.Usage
	usage.ModelCalls = 0
	o.emit(ctx, core.Event{
		TenantID:      in.TenantID,
		SessionID:     in.SessionID,
		RunID:         runID,
		TaskID:        taskID,
		StepID:        stepID,
		Type:          core.EvModelCompleted,
		Visibility:    core.VisibilityInternal,
		ActorID:       core.AgentPrincipal(agent.Name),
		Payload:       mustJSON(map[string]any{"usage": resp.Usage, "tool_calls": len(resp.ToolCalls)}),
		HiddenPayload: mustJSON(map[string]any{"content": resp.Message.Content, "thinking": resp.Message.Thinking, "response": withoutRaw(resp)}),
	})
	commitErr := o.Budget.Commit(runID, usage)
	o.persistUsage(ctx, in.TenantID, runID)
	return resp, commitErr
}

func withoutRaw(r model.ChatResponse) model.ChatResponse {
	r.Raw = nil
	return r
}

// chat streams the reply to delta subscribers when the provider can stream.
func (o *Orchestrator) chat(ctx context.Context, agent Agent, req model.ChatRequest, d Delta) (model.ChatResponse, error) {
	s, ok := agent.Provider.(model.Streamer)
	if !ok {
		return agent.Provider.Chat(ctx, req)
	}
	return s.ChatStream(ctx, req, func(md model.Delta) {
		if md.Content != "" && d.TaskID != "" {
			d.Content = md.Content
			o.deltas.publish(d)
		}
	})
}

// costGate holds a run's one answer to whether it may go past ApproveAbove.
type costGate struct {
	mu       sync.Mutex
	asking   chan struct{} // closed when the caller asking a human is done; nil when nobody asks
	answered bool
	err      error
}

// checkCost asks once per execution whether a run past ApproveAbove may call
// models again; other callers wait for that answer or their own context. When
// the asker's context ends first, the next caller asks again.
func (o *Orchestrator) checkCost(ctx context.Context, runID core.RunID, in StartRunInput, taskID core.TaskID) error {
	limit := o.ApproveAbove
	if limit.TotalTokens <= 0 && limit.CostUnits <= 0 || o.skipApprovals {
		return nil
	}
	used := o.Budget.Snapshot(runID)
	if !(limit.TotalTokens > 0 && used.TotalTokens > limit.TotalTokens || limit.CostUnits > 0 && used.CostUnits > limit.CostUnits) {
		return nil
	}
	o.mu.Lock()
	st := o.runs[runID]
	o.mu.Unlock()
	if st == nil {
		return nil
	}
	g := &st.cost
	g.mu.Lock()
	for !g.answered && g.asking != nil {
		asking := g.asking
		g.mu.Unlock()
		select {
		case <-asking:
		case <-ctx.Done():
			return ctx.Err()
		}
		g.mu.Lock()
	}
	if g.answered {
		defer g.mu.Unlock()
		return g.err
	}
	asking := make(chan struct{})
	g.asking = asking
	g.mu.Unlock()

	subject := map[string]any{"gate": "cost", "total_tokens": used.TotalTokens, "cost_units": used.CostUnits,
		"approve_above": map[string]int64{"total_tokens": limit.TotalTokens, "cost_units": limit.CostUnits}}
	approval, err := o.awaitApproval(ctx, in.TenantID, in.SessionID, runID, taskID, core.StepID(core.NewID()), "run passed its cost approval threshold", subject, mustJSON(subject))
	status := approval.Status
	g.mu.Lock()
	defer g.mu.Unlock()
	defer close(asking)
	g.asking = nil
	if err != nil {
		return err
	}
	g.answered = true
	if status != "approved" {
		g.err = fmt.Errorf("%w: going past the cost approval threshold was not approved (%s)", core.ErrPolicyDenied, status)
	}
	return g.err
}

func (o *Orchestrator) persistUsage(ctx context.Context, tenant core.TenantID, runID core.RunID) {
	o.logErr(ctx, "update run usage", o.Store.UpdateRunUsage(ctx, tenant, runID, o.Budget.Snapshot(runID)), "run_id", runID)
}

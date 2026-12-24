package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
)

// modelCall makes one budgeted, traced and recorded model call for agent,
// filling the request's IDs and model. t is nil for a call that is no turn of the task but has another purpose.
func (o *Orchestrator) modelCall(ctx context.Context, at scope, agent Agent, purpose string, t *turn, req model.ChatRequest) (model.ChatResponse, error) {
	if err := o.checkCost(ctx, at); err != nil {
		return model.ChatResponse{}, err
	}
	if err := o.Budget.ReserveModelCall(at.run); err != nil {
		return model.ChatResponse{}, err
	}
	at.step = core.StepID(core.NewID())
	req.TenantID, req.RunID, req.StepID, req.Model, req.Parameters = at.tenant, at.run, at.step, agent.Model, agent.Parameters
	about := map[string]any{"model": agent.Model, "agent": agent.Name}
	if t != nil && t.heard > 0 {
		about["heard"] = t.heard
	}
	if purpose != "" {
		about["purpose"] = purpose
	}
	stored, err := json.Marshal(t.stored(req))
	if err != nil {
		return model.ChatResponse{}, fmt.Errorf("model request: %w", err)
	}
	asked := at.event(core.EvModelStarted, core.VisibilityInternal, about)
	asked.ActorID, asked.HiddenPayload = core.AgentPrincipal(agent.Name), stored
	if err := o.emit(ctx, asked); err != nil {
		return model.ChatResponse{}, err
	}
	if t != nil {
		t.follows(at.step, req)
	}

	releaseAgent, err := o.sems.Acquire(ctx, "agent:"+string(agent.tenant)+"/"+agent.Name, o.Concurrency.PerAgent)
	if err != nil {
		return model.ChatResponse{}, err
	}
	callStart := time.Now()
	cctx, span := o.startSpan(ctx, "chat "+agent.Model,
		attribute.String("gen_ai.operation.name", "chat"),
		attribute.String("gen_ai.request.model", agent.Model),
		attribute.String("agentloop.step_id", string(at.step)))
	var resp model.ChatResponse
	if o.replay != nil {
		resp, err = o.replay.chat(cctx, at.task, purpose, req)
	} else {
		resp, err = o.chat(cctx, agent, req, Delta{RunID: at.run, TaskID: at.task, StepID: at.step, Agent: agent.Name})
	}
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
	resp.ToolCalls, resp.Message.ToolCalls = asStored(resp.ToolCalls), asStored(resp.Message.ToolCalls)
	usage := resp.Usage
	usage.ModelCalls = 0
	budgetErr := o.Budget.Commit(at.run, usage)
	answered := at.event(core.EvModelCompleted, core.VisibilityInternal, map[string]any{"usage": resp.Usage, "tool_calls": len(resp.ToolCalls)})
	answered.ActorID = core.AgentPrincipal(agent.Name)
	answered.HiddenPayload = mustJSON(map[string]any{"content": resp.Message.Content, "thinking": resp.Message.Thinking, "response": withoutRaw(resp)})
	if err := o.emit(ctx, answered); err != nil {
		return model.ChatResponse{}, err
	}
	return resp, budgetErr
}

// asStored returns tool calls with their inputs as the store gives them back, so that a run that goes on
// or is re-executed says the same to the model. An input that is no JSON becomes a text, which the model
// is told is wrong.
func asStored(calls []model.ToolCall) []model.ToolCall {
	calls = slices.Clone(calls)
	for i, c := range calls {
		if len(bytes.TrimSpace(c.Input)) == 0 {
			calls[i].Input = json.RawMessage(`{}`)
		} else if b, err := json.Marshal(c.Input); err == nil {
			calls[i].Input = b
		} else {
			calls[i].Input = mustJSON(string(c.Input))
		}
	}
	return calls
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
// costGateName marks the approval of a run past ApproveAbove.
const costGateName = "cost"

type costGate struct {
	mu       sync.Mutex
	asking   chan struct{} // closed when the caller asking a human is done; nil when nobody asks
	answered bool
	err      error
}

// checkCost asks once per execution whether a run past ApproveAbove may call
// models again; other callers wait for that answer or their own context. When
// the asker's context ends first, the next caller asks again.
func (o *Orchestrator) checkCost(ctx context.Context, at scope) error {
	limit := o.ApproveAbove
	if limit.TotalTokens <= 0 && limit.CostUnits <= 0 || o.skipApprovals {
		return nil
	}
	used := o.Budget.Snapshot(at.run)
	if !(limit.TotalTokens > 0 && used.TotalTokens > limit.TotalTokens || limit.CostUnits > 0 && used.CostUnits > limit.CostUnits) {
		return nil
	}
	st := o.state(at.run)
	if st == nil {
		return nil
	}
	g := &st.cost
	g.mu.Lock()
	for !g.answered && g.asking != nil {
		asking := g.asking
		g.mu.Unlock()
		st.clock.waiting(func() {
			select {
			case <-asking:
			case <-ctx.Done():
			}
		})
		if err := ctx.Err(); err != nil {
			return err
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

	subject := map[string]any{"gate": costGateName, "total_tokens": used.TotalTokens, "cost_units": used.CostUnits,
		"approve_above": map[string]int64{"total_tokens": limit.TotalTokens, "cost_units": limit.CostUnits}}
	approval, err := o.awaitApproval(ctx, question{
		at: at.at(core.StepID(core.NewID())), key: gateKey(costGateName, ""), reason: "run passed its cost approval threshold", subject: subject, request: mustJSON(subject),
	})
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

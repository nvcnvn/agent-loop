package runtime_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
	"github.com/nvcnvn/agent-loop/tool"
)

// Acceptance: §Budget and Safety – a run that used up a budget waits for more of it and then goes on without doing anything twice.
func TestRunPausesAtASpentBudgetAndGoesOnWithMore(t *testing.T) {
	for name, tc := range map[string]struct{ limits, more core.Limits }{
		"model calls":       {core.Limits{MaxModelCalls: 2}, core.Limits{MaxModelCalls: 9}},
		"tool calls":        {core.Limits{MaxToolCalls: 1}, core.Limits{MaxToolCalls: 9}},
		"sub agents":        {core.Limits{MaxSubAgents: 1}, core.Limits{MaxSubAgents: 9}},
		"prompt tokens":     {core.Limits{MaxPromptTokens: 25}, core.Limits{MaxPromptTokens: 900}},
		"completion tokens": {core.Limits{MaxCompletionTokens: 3}, core.Limits{MaxCompletionTokens: 900}},
		"cost units":        {core.Limits{MaxCostUnits: 7}, core.Limits{MaxCostUnits: 900}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := waitCtx()
			defer cancel()
			s := store.NewMemStore()
			var modelCalls, toolCalls atomic.Int32
			provider := replyFunc(func(req model.ChatRequest) model.ChatResponse {
				modelCalls.Add(1)
				out := answer("found it")
				if n := len(toolAnswers(req)); n < 3 {
					out = callTools(fmt.Sprintf(`buy {"n":%d}`, n))
				}
				out.Usage = core.Usage{PromptTokens: 10, CompletionTokens: 1}
				return out
			})
			o := orchestrator(s, toolsOf(t, map[string]tool.ExecutorFunc{"buy": func(ctx context.Context, c tool.Call) (tool.Result, error) {
				toolCalls.Add(1)
				res, err := done(ctx, c)
				res.CostUnits = 4
				return res, err
			}}, nil), runtime.Agent{Name: "a", Model: "m", Tools: []string{"buy"}, MaxToolLoops: 8, Provider: provider})
			workflow := oneStage("a")
			workflow.Stages = append(workflow.Stages, runtime.Stage{Name: "again", Kind: runtime.StageParallel, FailurePolicy: runtime.BestEffort, Agents: []runtime.AgentStep{{Name: "a", Prompt: "again"}}})
			run := startRun(ctx, t, s, o, workflow, tc.limits)
			for range 2 {
				res, _ := o.Wait(ctx, core.DefaultTenant, run)
				if res.Status != core.RunPaused || res.FailureReason == "" || !strings.HasSuffix(res.FailureReason, name) {
					t.Fatalf("%+v", res)
				}
				if again, _ := o.ReExecute(ctx, core.DefaultTenant, run, core.DefaultPrincipal); again.Status != core.RunPaused || !strings.HasSuffix(again.FailureReason, name) {
					t.Fatalf("re-executed: %+v", again)
				}
				if err := o.Resume(ctx, core.DefaultTenant, run, core.DefaultPrincipal, core.Limits{}); err != nil {
					t.Fatal(err)
				}
			}
			if res, _ := o.Wait(ctx, core.DefaultTenant, run); res.Status != core.RunPaused {
				t.Fatalf("%+v", res)
			}
			if err := o.Resume(ctx, core.DefaultTenant, run, core.DefaultPrincipal, tc.more); err != nil {
				t.Fatal(err)
			}
			res, err := o.Wait(ctx, core.DefaultTenant, run)
			if err != nil || res.Outputs["again"] != "a=found it" || modelCalls.Load() != 8 || toolCalls.Load() != 6 {
				t.Fatalf("%d model calls, %d tool calls: %+v %v", modelCalls.Load(), toolCalls.Load(), res, err)
			}
		})
	}
}

func TestResumeRaisesLimitsUpToTheServersMaximum(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := orchestrator(s, toolsOf(t, nil, nil), runtime.Agent{Name: "a", Model: "m", Provider: always(answer("x"))})
	o.MaxLimits.MaxModelCalls = 5
	run := startRun(ctx, t, s, o, runtime.Workflow{Stages: []runtime.Stage{
		{Name: "one", Agents: []runtime.AgentStep{{Name: "a", Prompt: "1"}}}, {Name: "two", Agents: []runtime.AgentStep{{Name: "a", Prompt: "2"}}},
	}}, core.Limits{MaxModelCalls: 1, MaxDepth: 2})
	if res, _ := o.Wait(ctx, core.DefaultTenant, run); res.Status != core.RunPaused {
		t.Fatalf("%+v", res)
	}
	if err := o.Resume(ctx, core.DefaultTenant, run, core.DefaultPrincipal, core.Limits{MaxModelCalls: 50}); err != nil {
		t.Fatal(err)
	}
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || res.Usage.ModelCalls != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	if stored, _ := s.GetRun(ctx, core.DefaultTenant, run); stored.Limits.MaxModelCalls != 5 || stored.Limits.MaxDepth != 2 {
		t.Fatalf("limits %+v", stored.Limits)
	}
	events, _ := s.ListRunEvents(ctx, core.DefaultTenant, run, 0, 0, core.EvRunStateChanged)
	if !slices.ContainsFunc(events, func(ev core.Event) bool { return strings.Contains(string(ev.Payload), `"max_model_calls":5`) }) {
		t.Fatal("no event says which limits the run went on with")
	}
}

func TestTaskWithoutBudgetIsNotRetried(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := orchestrator(s, toolsOf(t, nil, nil), runtime.Agent{Name: "a", Model: "m", Provider: always(answer("no json"))})
	w := oneStage("a")
	w.Stages[0].OutputSchema, w.Stages[0].Retry = []byte(`{"type":"object"}`), runtime.RetryPolicy{MaxAttempts: 3}
	run := startRun(ctx, t, s, o, w, core.Limits{MaxModelCalls: 1})
	if res, _ := o.Wait(ctx, core.DefaultTenant, run); res.Status != core.RunPaused {
		t.Fatalf("%+v", res)
	}
	if tasks, _ := s.ListRunTasks(ctx, core.DefaultTenant, run); len(tasks) != 1 {
		t.Fatalf("%d attempts", len(tasks))
	}
}

func TestSpentBudgetIsNoFailureThatAStageTolerates(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := orchestrator(s, toolsOf(t, nil, nil), runtime.Agent{Name: "a", Model: "m", Provider: always(answer("x"))})
	run := startRun(ctx, t, s, o, runtime.Workflow{Stages: []runtime.Stage{{
		Name: "s", Kind: runtime.StageParallel, FailurePolicy: runtime.BestEffort, Agents: []runtime.AgentStep{{Name: "a", Prompt: "1"}, {Name: "a", Prompt: "2"}},
	}}}, core.Limits{MaxModelCalls: 1})
	if res, _ := o.Wait(ctx, core.DefaultTenant, run); res.Status != core.RunPaused {
		t.Fatalf("%+v", res)
	}
	if err := o.Resume(ctx, core.DefaultTenant, run, core.DefaultPrincipal, core.Limits{MaxModelCalls: 3}); err != nil {
		t.Fatal(err)
	}
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || res.Outputs["s"] != "a=x\na=x" {
		t.Fatalf("%+v %v", res, err)
	}
}

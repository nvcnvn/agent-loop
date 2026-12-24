package runtime_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/policy"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
	"github.com/nvcnvn/agent-loop/tool"
)

func TestAskingTakesNoneOfTheToolsTime(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	var calls atomic.Int32
	o := orchestrator(s, toolsOf(t, map[string]tool.ExecutorFunc{"flaky": func(ctx context.Context, c tool.Call) (tool.Result, error) {
		if calls.Add(1) == 1 {
			return tool.Result{}, tool.ErrTransient
		}
		return done(ctx, c)
	}}, func(d *core.ToolDefinition) { d.Idempotency = core.IdemIdempotent }), runtime.Agent{Name: "a", Model: "m", Tools: []string{"flaky"}, Provider: replyFunc(func(req model.ChatRequest) model.ChatResponse {
		if a := toolAnswers(req); len(a) > 0 {
			return answer(a[0].Content)
		}
		return callTools(`flaky {}`)
	})})
	o.LoopResponse, o.LoopDet.RetryStorm, o.ToolRetry.Backoff = runtime.LoopApprove, 1, time.Millisecond
	o.Policy.Budgets = map[string]policy.ToolBudget{"flaky": {MaxTime: 100 * time.Millisecond}}
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	id := questions(ctx, t, s, run, 1)[0].ID
	time.Sleep(150 * time.Millisecond)
	decide(ctx, t, s, id, "approved")
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || calls.Load() != 2 || res.Outputs["s"] != "{}" {
		t.Fatalf("%d calls: %+v %v", calls.Load(), res, err)
	}
}

// Whatever a hand-back loop did to its run, resuming the run is a person's permission to carry on.
func TestResumeLetsAHandBackLoopCarryOn(t *testing.T) {
	for _, response := range []runtime.LoopResponse{runtime.LoopFail, runtime.LoopPause, runtime.LoopApprove} {
		t.Run(string(response), func(t *testing.T) {
			ctx, cancel := waitCtx()
			defer cancel()
			s := store.NewMemStore()
			var good atomic.Bool
			var drafts atomic.Int32
			process := func(owner string) *runtime.Orchestrator {
				o := orchestrator(s, toolsOf(t, nil, nil), runtime.Agent{Name: "a", Model: "m", Provider: replyFunc(func(model.ChatRequest) model.ChatResponse {
					if drafts.Add(1); good.Load() {
						return answer("good")
					}
					return answer("bad draft")
				})})
				o.Owner, o.LoopResponse = owner, response
				return o
			}
			workflow := oneStage("a")
			workflow.Stages[0].HandBack = &runtime.HandBack{When: "^bad", To: "s", MaxTimes: 9}
			first := process("first")
			run := startRun(ctx, t, s, first, workflow, core.Limits{})
			if response == runtime.LoopApprove {
				decide(ctx, t, s, questions(ctx, t, s, run, 1)[0].ID, "rejected")
			}
			if res, _ := first.Wait(ctx, core.DefaultTenant, run); !strings.Contains(res.FailureReason, "near-identical drafts") {
				t.Fatalf("%+v", res)
			}
			looped := drafts.Load()
			good.Store(true)
			second := process("second")
			if err := second.Resume(ctx, core.DefaultTenant, run, core.DefaultPrincipal, core.Limits{}); err != nil {
				t.Fatal(err)
			}
			if res, err := second.Wait(ctx, core.DefaultTenant, run); err != nil || res.Outputs["s"] != "good" || drafts.Load() != looped+1 {
				t.Fatalf("%d more drafts: %+v %v", drafts.Load()-looped, res, err)
			}
			if asked, _ := s.ListApprovals(ctx, core.DefaultTenant, store.ApprovalFilter{RunID: run}); len(asked) > 1 {
				t.Fatalf("asked %d times", len(asked))
			}
			reExecutedAlike(ctx, t, second, run)
		})
	}
}

func TestResumePermitsOneHandBackLoopOnly(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := orchestrator(s, toolsOf(t, nil, nil), runtime.Agent{Name: "a", Model: "m", Provider: always(answer("bad draft"))})
	o.LoopDet.ReplyRepeats = 2
	workflow := oneStage("a")
	workflow.Stages[0].HandBack = &runtime.HandBack{When: "^bad", To: "s", MaxTimes: 20}
	run := startRun(ctx, t, s, o, workflow, core.Limits{})
	for n := range 3 {
		if res, _ := o.Wait(ctx, core.DefaultTenant, run); res.Status != core.RunFailed || res.Usage.ModelCalls != int64(2*(n+1)) {
			t.Fatalf("after %d resumes: %+v", n, res)
		}
		if err := o.Resume(ctx, core.DefaultTenant, run, core.DefaultPrincipal, core.Limits{}); err != nil {
			t.Fatal(err)
		}
	}
	_ = o.Shutdown(ctx)
}

func TestRunAgainCountsAHandBackByTwoStagesOnce(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := orchestrator(s, toolsOf(t, nil, nil), runtime.Agent{Name: "a", Model: "m", Provider: always(answer("bad"))})
	review := func(name string) runtime.Stage {
		return runtime.Stage{Name: name, DependsOn: []string{"draft"}, HandBack: &runtime.HandBack{When: "^bad", To: "draft"}, Agents: []runtime.AgentStep{{Name: "a", Prompt: name}}}
	}
	run := startRun(ctx, t, s, o, runtime.Workflow{Stages: []runtime.Stage{
		{Name: "draft", ApproveStart: true, Agents: []runtime.AgentStep{{Name: "a", Prompt: "d"}}}, review("r1"), review("r2"),
	}}, core.Limits{})
	decide(ctx, t, s, questions(ctx, t, s, run, 1)[0].ID, "approved")
	var request struct {
		RunAgain int `json:"run_again"`
	}
	if q := questions(ctx, t, s, run, 2)[1]; json.Unmarshal(q.Request, &request) != nil || request.RunAgain != 1 {
		t.Fatalf("the draft runs again for the first time, but the question is %s", q.Request)
	}
	_ = o.Cancel(ctx, core.DefaultTenant, run, core.DefaultPrincipal, "")
}

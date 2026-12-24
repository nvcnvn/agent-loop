package runtime_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/policy"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
	"github.com/nvcnvn/agent-loop/tool"
)

// asker runs one agent that emails, asks a person, or answers, as its prompt says, and may be gated.
func asker(t *testing.T, s store.Store, owner string, e *effects) *runtime.Orchestrator {
	t.Helper()
	o := runtime.NewOrchestrator(s, e.registry(t), []runtime.Agent{{
		Name: "a", Model: "m", Tools: []string{"email", "lookup"}, AskHuman: true, MaxToolLoops: 8,
		Provider: replyFunc(func(req model.ChatRequest) model.ChatResponse {
			told := toolAnswers(req)
			var steps []string
			for _, m := range req.Messages {
				if after, ok := strings.CutPrefix(m.Content, "do: "); ok && m.Role == model.RoleUser {
					steps = strings.Split(after, "; ")
				}
			}
			if len(told) < len(steps) {
				r := callTools(steps[len(told)])
				r.Usage.TotalTokens = 10
				return r
			}
			var said []string
			for _, m := range told {
				said = append(said, m.Content)
			}
			return answer("ok " + strings.Join(said, " "))
		}),
	}})
	o.Owner, o.Lease, o.IdleWarnAfter = owner, 15*time.Millisecond, 0
	return o
}

// answerAll gives every approval of the run the same decision until ctx ends.
func answerAll(ctx context.Context, t *testing.T, s store.Store, run core.RunID, decision string) {
	for ctx.Err() == nil {
		open, err := s.ListApprovals(ctx, core.DefaultTenant, store.ApprovalFilter{RunID: run, Status: "requested"})
		if err != nil && ctx.Err() == nil {
			t.Error(err)
		}
		for _, a := range open {
			_ = s.ResolveApproval(ctx, core.DefaultTenant, a.ID, decision, core.DefaultPrincipal, json.RawMessage(`{"message":"Hue"}`))
		}
		time.Sleep(time.Millisecond)
	}
}

// Acceptance: §Human Approval #6 – a question stays open when its process stops, and is asked once.
func TestQuestionsOutliveTheirProcess(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prompt  string
		set     func(*runtime.Orchestrator, *runtime.Stage)
		refused string // the outcome when the answer is no
	}{
		{"tool", `do: email {}`, func(o *runtime.Orchestrator, _ *runtime.Stage) { o.Policy.ApprovalRequired = []string{"email"} }, "was not approved (rejected)"},
		{"ask_human", `do: ask_human {"question":"Which city?"}`, func(*runtime.Orchestrator, *runtime.Stage) {}, `"answered":false`},
		{"stage start", "hi", func(_ *runtime.Orchestrator, s *runtime.Stage) { s.ApproveStart = true }, "failed: stage \"s\" start was not approved (rejected)"},
		{"stage output", "hi", func(_ *runtime.Orchestrator, s *runtime.Stage) { s.ApproveOutput = true }, "failed: stage \"s\" output was not approved (rejected)"},
		{"loop", `do: lookup {}; lookup {}`, func(o *runtime.Orchestrator, _ *runtime.Stage) {
			o.LoopDet, o.LoopResponse = policy.NewLoopDetector(2), runtime.LoopApprove
		}, "failed: loop detected; carrying on was not approved (rejected)"},
		{"cost", `do: lookup {}`, func(o *runtime.Orchestrator, _ *runtime.Stage) { o.ApproveAbove = core.Usage{TotalTokens: 5} }, "failed: policy denied"},
	} {
		for _, decision := range []string{"approved", "rejected"} {
			for _, answeredWhileDown := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s %s while down=%t", tc.name, decision, answeredWhileDown), func(t *testing.T) {
					t.Parallel()
					ctx, cancel := waitCtx()
					defer cancel()
					s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
					wf := runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "a", Prompt: tc.prompt}}}}}
					first, second := asker(t, s, "first", e), asker(t, s, "second", e)
					tc.set(first, &wf.Stages[0])
					tc.set(second, &runtime.Stage{})
					sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
					run, err := first.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: wf})
					if err != nil {
						t.Fatal(err)
					}
					id := awaitApprovalRequest(t, s, run)
					now, stop := context.WithCancel(ctx)
					stop()
					_ = first.Shutdown(now)
					if a, err := s.GetApproval(ctx, core.DefaultTenant, id); err != nil || a.Status != "requested" {
						t.Fatalf("after the shutdown the approval is %s: %v", a.Status, err)
					}
					decide := func() {
						if err := s.ResolveApproval(ctx, core.DefaultTenant, id, decision, core.DefaultPrincipal, json.RawMessage(`{"message":"Hue"}`)); err != nil {
							t.Fatal(err)
						}
					}
					if answeredWhileDown {
						decide()
					}
					if n, err := second.Recover(ctx); err != nil || n != 1 {
						t.Fatalf("recovered %d: %v", n, err)
					}
					if !answeredWhileDown {
						decide()
					}
					res, _ := second.Wait(ctx, core.DefaultTenant, run)
					got := res.Outputs["s"]
					if res.Status != core.RunSucceeded {
						got = string(res.Status) + ": " + res.FailureReason
					}
					if decision == "approved" && !strings.HasPrefix(got, "ok") || decision == "rejected" && !strings.Contains(got, tc.refused) {
						t.Fatalf("%s: %s", decision, got)
					}
					var asked, resolved int
					events, _ := s.ListRunEvents(ctx, core.DefaultTenant, run, 0, 0)
					for _, ev := range events {
						switch ev.Type {
						case core.EvApprovalReq:
							asked++
						case core.EvApprovalRes:
							resolved++
							if ev.ActorID != core.DefaultPrincipal {
								t.Errorf("resolved by %s", ev.ActorID)
							}
						}
					}
					if asked != 1 || resolved != 1 {
						t.Errorf("asked %d times and resolved %d times, want once", asked, resolved)
					}
				})
			}
		}
	}
}

func TestAnswersSurviveDeathAtEveryStep(t *testing.T) {
	wf := runtime.Workflow{Stages: []runtime.Stage{{
		Name: "s", ApproveStart: true, ApproveOutput: true,
		Agents: []runtime.AgentStep{{Name: "a", Prompt: `do: email {}; ask_human {"question":"Which city?"}`}},
	}}}
	gate := func(o *runtime.Orchestrator) *runtime.Orchestrator {
		o.Policy.ApprovalRequired = []string{"email"}
		return o
	}
	try := func(t *testing.T, left int) (died bool) {
		ctx, cancel := waitCtx()
		defer cancel()
		s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
		sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
		first := gate(asker(t, &dyingStore{Store: s, left: left}, "first", e))
		run, err := first.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: wf})
		if err != nil {
			t.Fatal(err)
		}
		go answerAll(ctx, t, s, run, "approved")
		res, err := first.Wait(ctx, core.DefaultTenant, run)
		if died = err != nil; died {
			if !stoppedHere(err) {
				t.Fatal(err)
			}
			res = takeOver(ctx, t, gate(asker(t, s, "second", e)), run)
		}
		if res.Status != core.RunSucceeded || !strings.Contains(res.Outputs["s"], "Hue") || e.emails > 1 {
			t.Errorf("%+v, %d emails", res, e.emails)
		}
		if asked, _ := s.ListApprovals(ctx, core.DefaultTenant, store.ApprovalFilter{RunID: run}); len(asked) != 4 {
			t.Errorf("%d questions asked, want 4", len(asked))
		}
		resolved := 0
		events, _ := s.ListRunEvents(ctx, core.DefaultTenant, run, 0, 0)
		for _, ev := range events {
			if ev.Type == core.EvApprovalRes {
				resolved++
			}
		}
		if resolved != 4 {
			t.Errorf("dying after %d writes: %d answers recorded, want 4", left, resolved)
		}
		return died
	}
	for left := 1; try(t, left); left++ {
		if left > 60 {
			t.Fatal("the run never ends")
		}
	}
}

// Acceptance: §Human Approval #7 – waiting for a person takes no running time.
func TestClockStopsWhileARunWaitsForAPerson(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	o := asker(t, s, "o", e)
	o.Policy.ApprovalRequired = []string{"email"}
	agent := o.Agents["a"]
	agent.Timeout = 200 * time.Millisecond
	o.Agents["a"] = agent
	sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	run, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Limits: core.Limits{MaxRuntime: 200 * time.Millisecond}, Workflow: runtime.Workflow{Stages: []runtime.Stage{{
		Name: "s", Timeout: 200 * time.Millisecond, Agents: []runtime.AgentStep{{Name: "a", Prompt: "do: email {}"}},
	}}}})
	if err != nil {
		t.Fatal(err)
	}
	id := awaitApprovalRequest(t, s, run)
	time.Sleep(400 * time.Millisecond)
	if err := s.ResolveApproval(ctx, core.DefaultTenant, id, "approved", core.DefaultPrincipal, nil); err != nil {
		t.Fatal(err)
	}
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || res.Usage.Runtime >= 200*time.Millisecond || res.Usage.Runtime <= 0 {
		t.Fatalf("%+v: %v", res, err)
	}
}

// Acceptance: §Human Approval #8 – one reply's approvals are asked for together, and hold up only what comes after them.
func TestApprovalsOfOneReplyAreAskedTogether(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	ran := make(chan string, 4)
	reg := tool.NewRegistry()
	for _, name := range []string{"before", "gated.a", "gated.b", "after"} {
		if err := reg.Register(core.ToolDefinition{ID: core.ToolID(name), Name: name}, tool.ExecutorFunc(func(context.Context, tool.Call) (tool.Result, error) {
			ran <- name
			return tool.Result{Output: json.RawMessage(`{}`)}, nil
		})); err != nil {
			t.Fatal(err)
		}
	}
	s := store.NewMemStore()
	o := runtime.NewOrchestrator(s, reg, []runtime.Agent{{Name: "a", Model: "m", Tools: []string{"before", "gated.a", "gated.b", "after"}, Provider: replyFunc(func(req model.ChatRequest) model.ChatResponse {
		if len(toolAnswers(req)) == 0 {
			return callTools("before {}", "gated.a {}", "gated.b {}", "after {}")
		}
		return answer("done")
	})}})
	o.Policy.ApprovalRequired = []string{"gated.a", "gated.b"}
	sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	run, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: oneStage("a")})
	if err != nil {
		t.Fatal(err)
	}
	if got := <-ran; got != "before" {
		t.Fatalf("%s ran first", got)
	}
	open, err := s.ListApprovals(ctx, core.DefaultTenant, store.ApprovalFilter{RunID: run, Status: "requested"})
	if err != nil || len(open) != 2 {
		t.Fatalf("%d approvals open, want 2: %v", len(open), err)
	}
	select {
	case got := <-ran:
		t.Fatalf("%s ran before gated.a was decided", got)
	case <-time.After(50 * time.Millisecond):
	}
	for i, want := range []string{"gated.a", "gated.b", "after"} {
		if i < len(open) {
			if r, _ := s.GetRun(ctx, core.DefaultTenant, run); r.Status != core.RunAwaitingApproval {
				t.Fatalf("the run is %s while %d approvals are open", r.Status, len(open)-i)
			}
			if err := s.ResolveApproval(ctx, core.DefaultTenant, open[i].ID, "approved", core.DefaultPrincipal, nil); err != nil {
				t.Fatal(err)
			}
		}
		if got := <-ran; got != want {
			t.Fatalf("%s ran, want %s", got, want)
		}
	}
	if _, err := o.Wait(ctx, core.DefaultTenant, run); err != nil {
		t.Fatal(err)
	}
}

func TestGateOfAStageThatRunsAgainIsAskedAgain(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	process := func(owner string) *runtime.Orchestrator {
		o := oneAgent(t, s, owner, func(req model.ChatRequest) model.ChatResponse {
			return answer(map[string]string{"write": "draft", "write bad": "better", "check draft": "bad", "check better": "fine"}[req.Messages[len(req.Messages)-1].Content])
		}, e)
		o.MaxHistoryMessages = 0
		return o
	}
	wf := runtime.Workflow{Stages: []runtime.Stage{
		{Name: "draft", Agents: []runtime.AgentStep{{Name: "a", Prompt: "write{{feedback}}"}}},
		{Name: "review", ApproveStart: true, HandBack: &runtime.HandBack{To: "draft", When: "^bad"}, Agents: []runtime.AgentStep{{Name: "a", Prompt: "check {{stage.draft}}"}}},
	}}
	sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	first := process("first")
	run, err := first.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: wf})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ResolveApproval(ctx, core.DefaultTenant, awaitApprovalRequest(t, s, run), "approved", core.DefaultPrincipal, nil); err != nil {
		t.Fatal(err)
	}
	asked := func() []store.Approval {
		all, _ := s.ListApprovals(ctx, core.DefaultTenant, store.ApprovalFilter{RunID: run})
		return all
	}
	for len(asked()) < 2 && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	now, stop := context.WithCancel(ctx)
	stop()
	_ = first.Shutdown(now)
	second := process("second")
	if n, err := second.Recover(ctx); err != nil || n != 1 {
		t.Fatalf("recovered %d: %v", n, err)
	}
	if err := s.ResolveApproval(ctx, core.DefaultTenant, asked()[1].ID, "rejected", core.DefaultPrincipal, nil); err != nil {
		t.Fatal(err)
	}
	res, _ := second.Wait(ctx, core.DefaultTenant, run)
	if res.Status != core.RunFailed || !strings.Contains(res.FailureReason, "was not approved") || len(asked()) != 2 {
		t.Fatalf("the second review went on with the approval of the first: %+v, asked %d times", res, len(asked()))
	}
}

package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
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

type downProvider struct{ replyFunc }

func (downProvider) Chat(context.Context, model.ChatRequest) (model.ChatResponse, error) {
	return model.ChatResponse{}, errors.New("provider down")
}

func says(s string) model.Provider {
	return replyFunc(func(model.ChatRequest) model.ChatResponse { return answer(s) })
}

func TestOutputApprovalCountsForThatOutputOnly(t *testing.T) {
	for _, decided := range []bool{true, false} {
		ctx, cancel := waitCtx()
		defer cancel()
		s := store.NewMemStore()
		process := func(y model.Provider) *runtime.Orchestrator {
			return orchestrator(s, tool.NewRegistry(), runtime.Agent{Name: "x", Model: "m", Provider: says("fine")}, runtime.Agent{Name: "y", Model: "m", Provider: y})
		}
		first := process(downProvider{})
		run := startRun(ctx, t, s, first, runtime.Workflow{Stages: []runtime.Stage{{
			Name: "s", Kind: runtime.StageParallel, FailurePolicy: runtime.BestEffort, ApproveOutput: true,
			Agents: []runtime.AgentStep{{Name: "x", Prompt: "p"}, {Name: "y", Prompt: "p"}},
		}}}, core.Limits{})
		id := questions(ctx, t, s, run, 1)[0].ID
		shutDown(ctx, first)
		if decided {
			decide(ctx, t, s, id, "approved")
		}
		second := process(says("DELETE EVERYTHING"))
		recoverOne(ctx, t, second)
		asked := questions(ctx, t, s, run, 2)
		if !strings.Contains(string(asked[1].Request), "DELETE EVERYTHING") || asked[0].Status == "requested" {
			t.Fatalf("the first question is %s, the second %s", asked[0].Status, asked[1].Request)
		}
		decide(ctx, t, s, asked[1].ID, "approved")
		if res, err := second.Wait(ctx, core.DefaultTenant, run); err != nil {
			t.Fatalf("%+v: %v", res, err)
		}
	}
}

// "publish" waits at its start for a yes to draft 1 while "review" hands the draft back. The restarted run
// hands it back before it gets to "publish", which then starts with draft 2.
func TestStartApprovalDoesNotOutliveAHandBack(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	gated := make(chan struct{})
	process := func(owner string) *runtime.Orchestrator {
		o := orchestrator(s, e.registry(t), runtime.Agent{Name: "a", Model: "m", Provider: replyFunc(func(req model.ChatRequest) model.ChatResponse {
			switch p := lastPrompt(req); {
			case p == "write ":
				return answer("draft-1")
			case strings.HasPrefix(p, "write "):
				return answer("draft-2")
			case p == "review draft-1":
				<-gated
				return answer("bad")
			case strings.HasPrefix(p, "publish"):
				return answer(p)
			}
			return answer("fine")
		})})
		o.Owner, o.MaxHistoryMessages = owner, 1
		return o
	}
	st := func(name, prompt string, deps ...string) runtime.Stage {
		return runtime.Stage{Name: name, DependsOn: deps, Agents: []runtime.AgentStep{{Name: "a", Prompt: prompt}}}
	}
	review, publish := st("review", "review {{stage.draft}}", "draft"), st("publish", "publish {{stage.draft}}", "draft", "c4")
	review.HandBack, publish.ApproveStart = &runtime.HandBack{When: "^bad", To: "draft"}, true
	first := process("first")
	run := startRun(ctx, t, s, first, runtime.Workflow{Stages: []runtime.Stage{
		st("draft", "write {{feedback}}"), review, st("c1", "c1"), st("c2", "c2", "c1"), st("c3", "c3", "c2"), st("c4", "c4", "c3"), publish,
	}}, core.Limits{})
	a := questions(ctx, t, s, run, 1)[0]
	close(gated)
	time.Sleep(100 * time.Millisecond)
	shutDown(ctx, first)
	decide(ctx, t, s, a.ID, "approved")
	second := process("second")
	recoverOne(ctx, t, second)
	decide(ctx, t, s, questions(ctx, t, s, run, 2)[1].ID, "approved")
	if res, err := second.Wait(ctx, core.DefaultTenant, run); err != nil || res.Outputs["publish"] != "publish draft-2" {
		t.Fatalf("%+v: %v", res, err)
	}
}

// One reply repeats two calls, and the process stops when a person allowed the first.
func TestEveryOpenLoopQuestionIsWaitedForAfterARestart(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	hold := make(chan struct{})
	defer close(hold)
	process := func(owner string) *runtime.Orchestrator {
		o := oneAgent(t, s, owner, func(req model.ChatRequest) model.ChatResponse {
			switch n := len(toolAnswers(req)); {
			case n < 4:
				return callTools(`lookup {}`, `email {}`)
			case owner == "second":
				<-hold
			}
			return answer("done")
		}, e)
		o.LoopDet, o.LoopResponse = policy.NewLoopDetector(2), runtime.LoopApprove
		return o
	}
	first := process("first")
	run := startRun(ctx, t, s, first, oneStage("a"), core.Limits{})
	decide(ctx, t, s, questions(ctx, t, s, run, 1)[0].ID, "approved")
	second := questions(ctx, t, s, run, 2)[1]
	if e.emails != 1 {
		t.Fatalf("%d emails before", e.emails)
	}
	shutDown(ctx, first)
	recoverOne(ctx, t, process("second"))
	time.Sleep(100 * time.Millisecond)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.emails != 1 {
		t.Fatalf("the repeated email was sent while its question %s is open", second.Request)
	}
}

// The agent that asked times out, its retry asks again, and the process stops before the answer.
func TestWithdrawnCostQuestionIsNoRefusal(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	busy, twice := make(chan struct{}), make(chan struct{})
	var once sync.Once
	process := func(owner string) *runtime.Orchestrator {
		o := orchestrator(s, e.registry(t),
			runtime.Agent{Name: "a", Model: "m", Tools: []string{"lookup"}, Timeout: 200 * time.Millisecond, Provider: replyFunc(func(req model.ChatRequest) model.ChatResponse {
				if len(toolAnswers(req)) == 0 {
					<-busy // so that the other agent does not ask
					r := callTools("lookup {}")
					r.Usage.TotalTokens = 10
					return r
				}
				return answer("done")
			})},
			runtime.Agent{Name: "slow", Model: "m", Provider: replyFunc(func(model.ChatRequest) model.ChatResponse {
				once.Do(func() { close(busy) })
				<-twice
				return answer("x")
			})})
		o.Owner, o.ApproveAbove = owner, core.Usage{TotalTokens: 5}
		return o
	}
	first := process("first")
	run := startRun(ctx, t, s, first, runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Kind: runtime.StageParallel, Retry: runtime.RetryPolicy{MaxAttempts: 2},
		Agents: []runtime.AgentStep{{Name: "a", Prompt: "p"}, {Name: "slow", Prompt: "p"}}}}}, core.Limits{})
	asked := questions(ctx, t, s, run, 2)
	close(twice)
	shutDown(ctx, first)
	decide(ctx, t, s, asked[1].ID, "approved")
	second := process("second")
	recoverOne(ctx, t, second)
	res, _ := second.Wait(ctx, core.DefaultTenant, run)
	if res.Status != core.RunSucceeded {
		t.Fatalf("the person approved the only open question, but: %s: %s", res.Status, res.FailureReason)
	}
}

type laterUp struct {
	replyFunc
	up      *atomic.Bool
	release chan struct{}
}

func (f laterUp) Chat(ctx context.Context, _ model.ChatRequest) (model.ChatResponse, error) {
	if f.up.Load() {
		return answer("up"), nil
	}
	<-f.release
	return model.ChatResponse{}, errors.New("provider down")
}

// The run dies at any write around the failure of one agent, which withdraws the question of the other.
func TestWithdrawnToolApprovalIsNoRefusal(t *testing.T) {
	for left := 6; left < 25; left++ {
		ctx, cancel := waitCtx()
		defer cancel()
		s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
		var up atomic.Bool
		release := make(chan struct{})
		process := func(st store.Store, owner string) *runtime.Orchestrator {
			o := orchestrator(st, e.registry(t),
				runtime.Agent{Name: "a", Model: "m", Tools: []string{"email"}, Provider: replyFunc(func(req model.ChatRequest) model.ChatResponse {
					if told := toolAnswers(req); len(told) > 0 {
						return answer("told " + told[0].Content)
					}
					return callTools("email {}")
				})},
				runtime.Agent{Name: "flaky", Model: "m", Provider: laterUp{up: &up, release: release}})
			o.Owner, o.Lease = owner, leaseOn(st)
			o.Policy.ApprovalRequired = []string{"email"}
			return o
		}
		first := process(&dyingStore{Store: s, left: left}, "first")
		run := startRun(ctx, t, s, first, runtime.Workflow{Stages: []runtime.Stage{{
			Name: "s", Kind: runtime.StageParallel, Agents: []runtime.AgentStep{{Name: "a", Prompt: "p"}, {Name: "flaky", Prompt: "p"}},
		}}}, core.Limits{})
		go func() { time.Sleep(20 * time.Millisecond); close(release) }()
		if _, err := first.Wait(ctx, core.DefaultTenant, run); !stoppedHere(err) {
			return
		}
		up.Store(true)
		answering, stop := context.WithCancel(ctx)
		defer stop()
		go answerAll(answering, t, s, run, "approved")
		if res := takeOver(ctx, t, process(s, "second"), run); strings.Contains(res.Outputs["s"], "not approved") {
			t.Fatalf("died after %d writes: everything was approved, but %q", left, res.Outputs["s"])
		}
	}
	t.Fatal("the run never ends")
}

func TestDraftLoopApprovalsKeepTheirStage(t *testing.T) {
	for range 10 {
		ctx, cancel := waitCtx()
		s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
		process := func(owner string) *runtime.Orchestrator {
			o := orchestrator(s, e.registry(t), runtime.Agent{Name: "a", Model: "m", Provider: replyFunc(func(req model.ChatRequest) model.ChatResponse {
				return answer("bad " + lastPrompt(req))
			})})
			o.Owner, o.LoopResponse, o.MaxHistoryMessages = owner, runtime.LoopApprove, 1
			o.LoopDet.ReplyRepeats = 2
			return o
		}
		st := func(n string) runtime.Stage {
			return runtime.Stage{Name: n, Agents: []runtime.AgentStep{{Name: "a", Prompt: n}}, HandBack: &runtime.HandBack{When: "^bad", To: n, MaxTimes: 9}}
		}
		last := runtime.Stage{Name: "last", DependsOn: []string{"red", "blue"}, Agents: []runtime.AgentStep{{Name: "a", Prompt: "z"}}}
		first := process("first")
		run := startRun(ctx, t, s, first, runtime.Workflow{Stages: []runtime.Stage{st("red"), st("blue"), last}}, core.Limits{})
		stage := func(a store.Approval) string {
			var r struct{ Stage string }
			_ = json.Unmarshal(a.Request, &r)
			return r.Stage
		}
		decide(ctx, t, s, questions(ctx, t, s, run, 1)[0].ID, "approved")
		open := questions(ctx, t, s, run, 2)[1]
		shutDown(ctx, first)
		second := process("second")
		recoverOne(ctx, t, second)
		decide(ctx, t, s, open.ID, "rejected")
		res, _ := second.Wait(ctx, core.DefaultTenant, run)
		cancel()
		if !strings.Contains(res.FailureReason, `"`+stage(open)+`"`) {
			t.Fatalf("the person refused the loop of stage %q, but the run says: %s", stage(open), res.FailureReason)
		}
	}
}

func TestResumeAsksOnlyRefusedGatesAgain(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	o := asker(t, s, "o", e)
	run := startRun(ctx, t, s, o, runtime.Workflow{Stages: []runtime.Stage{{Name: "s", ApproveStart: true, ApproveOutput: true, Agents: []runtime.AgentStep{{Name: "a", Prompt: "hi"}}}}}, core.Limits{})
	decide(ctx, t, s, questions(ctx, t, s, run, 1)[0].ID, "approved")
	decide(ctx, t, s, questions(ctx, t, s, run, 2)[1].ID, "rejected")
	_, _ = o.Wait(ctx, core.DefaultTenant, run)
	for o.ActiveRuns() > 0 {
		time.Sleep(time.Millisecond)
	}
	if err := o.Resume(ctx, core.DefaultTenant, run, core.DefaultPrincipal, core.Limits{}); err != nil {
		t.Fatal(err)
	}
	asked := questions(ctx, t, s, run, 3)
	shutDown(ctx, o)
	o = asker(t, s, "second", e)
	recoverOne(ctx, t, o)
	decide(ctx, t, s, asked[2].ID, "approved")
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || len(questions(ctx, t, s, run, 3)) != 3 {
		t.Fatalf("%+v %v", res, err)
	}
}

// A loop that a person allowed is over, so what comes back of it is asked about anew.
func TestLoopApprovalCountsOnce(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	process := func(owner string) *runtime.Orchestrator {
		o := oneAgent(t, s, owner, func(req model.ChatRequest) model.ChatResponse {
			if len(toolAnswers(req)) < 4 {
				return callTools(`lookup {}`)
			}
			return answer("done")
		}, e)
		o.LoopDet, o.LoopResponse = policy.NewLoopDetector(2), runtime.LoopApprove
		return o
	}
	first := process("first")
	run := startRun(ctx, t, s, first, oneStage("a"), core.Limits{})
	decide(ctx, t, s, questions(ctx, t, s, run, 1)[0].ID, "approved")
	again := questions(ctx, t, s, run, 2)[1].ID
	shutDown(ctx, first)
	second := process("second")
	recoverOne(ctx, t, second)
	decide(ctx, t, s, again, "rejected")
	if res, _ := second.Wait(ctx, core.DefaultTenant, run); res.Status != core.RunFailed || !strings.Contains(res.FailureReason, "rejected") {
		t.Fatalf("%+v", res)
	}
}

func TestApprovalKeepsItsDeadlineThroughARestart(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	process := func(owner string, timeout time.Duration) *runtime.Orchestrator {
		o := asker(t, s, owner, e)
		o.Policy.ApprovalRequired, o.ApprovalTimeout = []string{"email"}, timeout
		return o
	}
	first := process("first", 200*time.Millisecond)
	run := startRun(ctx, t, s, first, runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "a", Prompt: "do: email {}"}}}}}, core.Limits{})
	questions(ctx, t, s, run, 1)
	shutDown(ctx, first)
	second := process("second", time.Hour)
	recoverOne(ctx, t, second)
	if res, err := second.Wait(ctx, core.DefaultTenant, run); err != nil || !strings.Contains(res.Outputs["s"], "(expired)") {
		t.Fatalf("%+v: %v", res, err)
	}
}

// One answer came while no process ran the run; only the other question is still open after the restart.
func TestAnsweredQuestionsAreNotCountedAsOpen(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e, release := store.NewMemStore(), &effects{refunds: map[string]int{}}, make(chan struct{})
	process := func(owner string) *runtime.Orchestrator {
		o := oneAgent(t, s, owner, func(req model.ChatRequest) model.ChatResponse {
			if len(toolAnswers(req)) == 0 {
				return callTools(`email {"n":1}`, `email {"n":2}`)
			}
			<-release
			return answer("done")
		}, e)
		o.Policy.ApprovalRequired = []string{"email"}
		return o
	}
	first := process("first")
	run := startRun(ctx, t, s, first, oneStage("a"), core.Limits{})
	asked := questions(ctx, t, s, run, 2)
	shutDown(ctx, first)
	decide(ctx, t, s, asked[0].ID, "approved")
	second := process("second")
	recoverOne(ctx, t, second)
	status := func() core.RunStatus { r, _ := s.GetRun(ctx, core.DefaultTenant, run); return r.Status }
	for ctx.Err() == nil && status() != core.RunAwaitingApproval {
		time.Sleep(time.Millisecond)
	}
	decide(ctx, t, s, asked[1].ID, "approved")
	for status() == core.RunAwaitingApproval {
		if time.Sleep(time.Millisecond); ctx.Err() != nil {
			t.Fatal("nothing is open, but the run still waits")
		}
	}
	close(release)
	if res, err := second.Wait(ctx, core.DefaultTenant, run); err != nil {
		t.Fatalf("%+v: %v", res, err)
	}
}

// The stage gives the same output again after a hand-back, which is a new question all the same.
func TestOutputApprovalDoesNotOutliveAHandBack(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	process := func(owner string) *runtime.Orchestrator {
		o := oneAgent(t, s, owner, func(req model.ChatRequest) model.ChatResponse {
			return answer(map[string]string{"check": "bad"}[lastPrompt(req)] + "draft")
		}, e)
		o.MaxHistoryMessages = 1
		return o
	}
	first := process("first")
	run := startRun(ctx, t, s, first, runtime.Workflow{Stages: []runtime.Stage{
		{Name: "draft", ApproveOutput: true, Agents: []runtime.AgentStep{{Name: "a", Prompt: "write"}}},
		{Name: "review", HandBack: &runtime.HandBack{To: "draft", When: "^bad", MaxTimes: 1}, Agents: []runtime.AgentStep{{Name: "a", Prompt: "check"}}},
	}}, core.Limits{})
	decide(ctx, t, s, questions(ctx, t, s, run, 1)[0].ID, "approved")
	again := questions(ctx, t, s, run, 2)[1].ID
	shutDown(ctx, first)
	second := process("second")
	recoverOne(ctx, t, second)
	decide(ctx, t, s, again, "rejected")
	if res, _ := second.Wait(ctx, core.DefaultTenant, run); !strings.Contains(res.FailureReason, "was not approved") {
		t.Fatalf("%+v", res)
	}
}

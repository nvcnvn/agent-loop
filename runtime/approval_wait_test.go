package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
	"github.com/nvcnvn/agent-loop/tool"
)

func startRun(ctx context.Context, t *testing.T, s store.Store, o *runtime.Orchestrator, wf runtime.Workflow, l core.Limits) core.RunID {
	t.Helper()
	sid, err := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	if err != nil {
		t.Fatal(err)
	}
	run, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: wf, Limits: l})
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// questions waits until the run asked n times and returns the approvals in the order of asking.
func questions(ctx context.Context, t *testing.T, s store.Store, run core.RunID, n int) []store.Approval {
	t.Helper()
	for ctx.Err() == nil {
		var out []store.Approval
		evs, _ := s.ListRunEvents(ctx, core.DefaultTenant, run, 0, 0)
		for _, ev := range evs {
			if ev.Type == core.EvApprovalReq {
				var p struct {
					ID core.ApprovalID `json:"approval_id"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				a, _ := s.GetApproval(ctx, core.DefaultTenant, p.ID)
				out = append(out, a)
			}
		}
		if len(out) >= n {
			return out
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("never asked %d times", n)
	return nil
}

func decide(ctx context.Context, t *testing.T, s store.Store, id core.ApprovalID, d string) {
	t.Helper()
	if err := s.ResolveApproval(ctx, core.DefaultTenant, id, d, core.DefaultPrincipal, nil); err != nil {
		t.Fatal(err)
	}
}

func shutDown(ctx context.Context, o *runtime.Orchestrator) {
	now, stop := context.WithCancel(ctx)
	stop()
	_ = o.Shutdown(now)
}

func recoverOne(ctx context.Context, t *testing.T, o *runtime.Orchestrator) {
	t.Helper()
	if n, err := o.Recover(ctx); err != nil || n != 1 {
		t.Fatalf("recovered %d: %v", n, err)
	}
}

func orchestrator(s store.Store, reg *tool.Registry, agents ...runtime.Agent) *runtime.Orchestrator {
	o := runtime.NewOrchestrator(s, reg, agents)
	o.Lease, o.IdleWarnAfter = leaseOn(s), 0
	return o
}

func toolsOf(t *testing.T, tools map[string]tool.ExecutorFunc, mod func(*core.ToolDefinition)) *tool.Registry {
	t.Helper()
	reg := tool.NewRegistry()
	for name, f := range tools {
		d := core.ToolDefinition{ID: core.ToolID(name), Name: name}
		if mod != nil {
			mod(&d)
		}
		if err := reg.Register(d, f); err != nil {
			t.Fatal(err)
		}
	}
	return reg
}

func TestRunWorksOnceItsQuestionsAreDecided(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	in, out := make(chan struct{}), make(chan struct{})
	ok := func(context.Context, tool.Call) (tool.Result, error) {
		return tool.Result{Output: json.RawMessage(`{}`)}, nil
	}
	reg := toolsOf(t, map[string]tool.ExecutorFunc{"one": func(c context.Context, k tool.Call) (tool.Result, error) {
		close(in)
		<-out
		return ok(c, k)
	}, "two": ok}, nil)
	o := orchestrator(s, reg, runtime.Agent{Name: "a", Model: "m", Tools: []string{"one", "two"}, Provider: replyFunc(func(req model.ChatRequest) model.ChatResponse {
		if len(toolAnswers(req)) == 0 {
			return callTools("one {}", "two {}")
		}
		return answer("done")
	})})
	o.Policy.ApprovalRequired = []string{"one", "two"}
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	for _, a := range questions(ctx, t, s, run, 2) {
		decide(ctx, t, s, a.ID, "approved")
	}
	<-in
	time.Sleep(100 * time.Millisecond)
	r, _ := s.GetRun(ctx, core.DefaultTenant, run)
	open, _ := s.ListApprovals(ctx, core.DefaultTenant, store.ApprovalFilter{RunID: run, Status: "requested"})
	close(out)
	if r.Status == core.RunAwaitingApproval && len(open) == 0 {
		t.Fatalf("the run is %s with %d approvals open while tool one works", r.Status, len(open))
	}
}

func TestRunWorksOnceItsAskerTimedOut(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	var tries atomic.Int32
	hold := make(chan struct{})
	o := orchestrator(s, e.registry(t),
		runtime.Agent{Name: "a", Model: "m", Tools: []string{"email"}, Timeout: 100 * time.Millisecond, Provider: replyFunc(func(req model.ChatRequest) model.ChatResponse {
			if tries.Add(1) == 1 {
				return callTools("email {}")
			}
			<-hold
			return answer("done")
		})},
		runtime.Agent{Name: "slow", Model: "m", Provider: replyFunc(func(model.ChatRequest) model.ChatResponse { <-hold; return answer("x") })})
	o.Policy.ApprovalRequired = []string{"email"}
	run := startRun(ctx, t, s, o, runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Kind: runtime.StageParallel, FailurePolicy: runtime.BestEffort,
		Agents: []runtime.AgentStep{{Name: "a", Prompt: "p"}, {Name: "slow", Prompt: "p"}}}}}, core.Limits{})
	questions(ctx, t, s, run, 1)
	time.Sleep(300 * time.Millisecond)
	r, _ := s.GetRun(ctx, core.DefaultTenant, run)
	open, _ := s.ListApprovals(ctx, core.DefaultTenant, store.ApprovalFilter{RunID: run, Status: "requested"})
	close(hold)
	if r.Status == core.RunAwaitingApproval && len(open) == 0 {
		t.Fatalf("the run is %s with no approval open", r.Status)
	}
}

func TestApprovalExpiresWhileAnEarlierCallWorks(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	out := make(chan struct{})
	defer close(out)
	ok := func(context.Context, tool.Call) (tool.Result, error) {
		return tool.Result{Output: json.RawMessage(`{}`)}, nil
	}
	reg := toolsOf(t, map[string]tool.ExecutorFunc{"long": func(c context.Context, k tool.Call) (tool.Result, error) {
		<-out
		return ok(c, k)
	}, "gated": ok}, nil)
	o := orchestrator(s, reg, runtime.Agent{Name: "a", Model: "m", Tools: []string{"long", "gated"}, Provider: replyFunc(func(req model.ChatRequest) model.ChatResponse {
		if len(toolAnswers(req)) == 0 {
			return callTools("long {}", "gated {}")
		}
		return answer("done")
	})})
	o.Policy.ApprovalRequired, o.ApprovalTimeout = []string{"gated"}, 100*time.Millisecond
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	id := questions(ctx, t, s, run, 1)[0].ID
	time.Sleep(400 * time.Millisecond)
	a, _ := s.GetApproval(ctx, core.DefaultTenant, id)
	r, _ := s.GetRun(ctx, core.DefaultTenant, run)
	if a.Status != "expired" {
		t.Fatalf("300ms after its expiry the approval is %s and the run %s", a.Status, r.Status)
	}
}

func TestClockStopsWhileAFinishedStageWaitsForAHandBackQuestion(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	var n atomic.Int32
	o := orchestrator(s, e.registry(t),
		runtime.Agent{Name: "w", Model: "m", Provider: replyFunc(func(model.ChatRequest) model.ChatResponse {
			if n.Add(1) > 3 {
				return answer("good")
			}
			return answer("bad draft")
		})},
		runtime.Agent{Name: "slow", Model: "m", Provider: replyFunc(func(model.ChatRequest) model.ChatResponse {
			if n.Load() >= 2 {
				time.Sleep(60 * time.Millisecond)
			}
			return answer("bad other")
		})})
	o.LoopResponse = runtime.LoopApprove
	run := startRun(ctx, t, s, o, runtime.Workflow{Stages: []runtime.Stage{
		{Name: "root", Agents: []runtime.AgentStep{{Name: "slow", Prompt: "r"}}},
		{Name: "draft", DependsOn: []string{"root"}, HandBack: &runtime.HandBack{When: "^bad", To: "root", MaxTimes: 9}, Agents: []runtime.AgentStep{{Name: "w", Prompt: "d"}}},
		{Name: "side", DependsOn: []string{"root"}, Agents: []runtime.AgentStep{{Name: "slow", Prompt: "s"}}},
	}}, core.Limits{MaxRuntime: 500 * time.Millisecond})
	a := questions(ctx, t, s, run, 1)[0]
	time.Sleep(700 * time.Millisecond)
	got, _ := s.GetApproval(ctx, core.DefaultTenant, a.ID)
	if got.Status != "requested" {
		res, _ := o.Wait(ctx, core.DefaultTenant, run)
		t.Fatalf("question %s withdrawn: %+v", got.Status, res)
	}
	decide(ctx, t, s, a.ID, "approved")
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil {
		t.Fatalf("%+v %v", res, err)
	}
}

// A retry storm asks a person in the middle of an exclusive tool call that the other agent waits to make.
func TestAskingCallHoldsNoSlotOfItsTool(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	var n atomic.Int32
	reg := toolsOf(t, map[string]tool.ExecutorFunc{"x": func(context.Context, tool.Call) (tool.Result, error) {
		if n.Add(1) == 1 {
			return tool.Result{}, tool.ErrTransient
		}
		return tool.Result{Output: json.RawMessage(`{}`)}, nil
	}}, func(d *core.ToolDefinition) {
		d.Concurrency, d.Idempotency = core.ConcurrencyExclusive, core.IdemIdempotent
	})
	o := orchestrator(s, reg, runtime.Agent{Name: "a", Model: "m", Tools: []string{"x"}, Provider: replyFunc(func(req model.ChatRequest) model.ChatResponse {
		if len(toolAnswers(req)) == 0 {
			return callTools("x {}")
		}
		return answer("done")
	})})
	o.LoopResponse, o.LoopDet.RetryStorm = runtime.LoopApprove, 1
	run := startRun(ctx, t, s, o, runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Kind: runtime.StageParallel,
		Agents: []runtime.AgentStep{{Name: "a", Prompt: "1"}, {Name: "a", Prompt: "2"}}}}}, core.Limits{MaxRuntime: 200 * time.Millisecond})
	id := questions(ctx, t, s, run, 1)[0].ID
	time.Sleep(400 * time.Millisecond)
	if a, _ := s.GetApproval(ctx, core.DefaultTenant, id); a.Status != "requested" {
		res, _ := o.Wait(ctx, core.DefaultTenant, run)
		t.Fatalf("question %s; run %s after %s", a.Status, res.Status, res.Usage.Runtime)
	}
	decide(ctx, t, s, id, "approved")
}

func TestParallelCallsStopAfterAFatalOne(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	var ran atomic.Int32
	reg := toolsOf(t, map[string]tool.ExecutorFunc{"p": func(context.Context, tool.Call) (tool.Result, error) {
		ran.Add(1)
		time.Sleep(50 * time.Millisecond)
		return tool.Result{CostUnits: 100}, core.ErrBudgetExceeded
	}}, func(d *core.ToolDefinition) { d.Concurrency = core.ConcurrencyParallelIsolatedWrite })
	o := orchestrator(s, reg, runtime.Agent{Name: "a", Model: "m", Tools: []string{"p"}, Provider: replyFunc(func(model.ChatRequest) model.ChatResponse {
		return callTools(`p {"n":1}`, `p {"n":2}`, `p {"n":3}`)
	})})
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{MaxConcurrent: 1})
	res, _ := o.Wait(ctx, core.DefaultTenant, run)
	if ran.Load() > 1 {
		t.Fatalf("%d calls ran although the first failed the task: %+v", ran.Load(), res)
	}
}

type blipStore struct {
	store.Store
	blips atomic.Int32
}

func (b *blipStore) WaitForApproval(ctx context.Context, id core.ApprovalID) (store.Approval, error) {
	if b.blips.Add(-1) >= 0 {
		return store.Approval{}, errors.New("connection reset by peer")
	}
	return b.Store.WaitForApproval(ctx, id)
}

func TestFailedReadWhileWaitingIsTriedAgain(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	m, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	s := &blipStore{Store: m}
	s.blips.Store(1)
	o := oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
		if len(toolAnswers(req)) == 0 {
			return callTools("email {}")
		}
		return answer("done")
	}, e)
	o.Policy.ApprovalRequired = []string{"email"}
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	decide(ctx, t, s, questions(ctx, t, s, run, 1)[0].ID, "approved")
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || e.emails != 1 {
		t.Fatalf("%d emails: %+v %v", e.emails, res, err)
	}
}

func TestClockRunsWhileAnythingWorks(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	reg := e.registry(t)
	if err := reg.Register(core.ToolDefinition{ID: "hang", Name: "hang", Concurrency: core.ConcurrencyParallelIsolatedWrite}, tool.ExecutorFunc(func(ctx context.Context, _ tool.Call) (tool.Result, error) {
		<-ctx.Done()
		return tool.Result{}, ctx.Err()
	})); err != nil {
		t.Fatal(err)
	}
	asks := func(req model.ChatRequest) model.ChatResponse { return callTools("email {}") }
	for name, agents := range map[string][]runtime.Agent{
		"another agent": {{Name: "a", Model: "m", Tools: []string{"email"}, Provider: replyFunc(asks)}, {Name: "b", Model: "m", Provider: &slowProvider{delay: time.Hour}}},
		"another call": {{Name: "a", Model: "m", Tools: []string{"email", "hang"}, Provider: replyFunc(func(model.ChatRequest) model.ChatResponse {
			return callTools("hang {}", "email {}")
		})}},
	} {
		t.Run(name, func(t *testing.T) {
			o := orchestrator(s, reg, agents...)
			o.Policy.ApprovalRequired = []string{"email"}
			stage := runtime.Stage{Name: "s", Kind: runtime.StageParallel}
			for _, a := range agents {
				stage.Agents = append(stage.Agents, runtime.AgentStep{Name: a.Name, Prompt: "p"})
			}
			run := startRun(ctx, t, s, o, runtime.Workflow{Stages: []runtime.Stage{stage}}, core.Limits{MaxRuntime: 100 * time.Millisecond})
			if res, err := o.Wait(ctx, core.DefaultTenant, run); res.Status != core.RunTimedOut || res.Usage.Runtime < 100*time.Millisecond {
				t.Fatalf("%+v: %v", res, err)
			}
		})
	}
}

func TestRunBeginsToWaitOnce(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	o := asker(t, s, "o", e)
	run := startRun(ctx, t, s, o, runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Kind: runtime.StageParallel, Agents: []runtime.AgentStep{
		{Name: "a", Prompt: `do: ask_human {"question":"1"}`}, {Name: "a", Prompt: `do: ask_human {"question":"2"}`},
	}}}}, core.Limits{})
	for _, a := range questions(ctx, t, s, run, 2) {
		decide(ctx, t, s, a.ID, "approved")
	}
	if _, err := o.Wait(ctx, core.DefaultTenant, run); err != nil {
		t.Fatal(err)
	}
	waits := 0
	events, _ := s.ListRunEvents(ctx, core.DefaultTenant, run, 0, 0)
	for _, ev := range events {
		var change struct{ Status core.RunStatus }
		if json.Unmarshal(ev.Payload, &change) == nil && ev.Type == core.EvRunStateChanged && change.Status == core.RunAwaitingApproval {
			waits++
		}
	}
	if waits != 1 {
		t.Fatalf("the run began to wait %d times, want once", waits)
	}
}

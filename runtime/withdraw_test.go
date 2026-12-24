package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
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

func parallel(d *core.ToolDefinition) { d.Concurrency = core.ConcurrencyParallelIsolatedWrite }

func done(context.Context, tool.Call) (tool.Result, error) {
	return tool.Result{Output: json.RawMessage(`{}`)}, nil
}

// spends waits for release, then ends its task by going over the budget.
func spends(release <-chan struct{}) tool.ExecutorFunc {
	return func(context.Context, tool.Call) (tool.Result, error) {
		<-release
		return tool.Result{CostUnits: 100}, core.ErrBudgetExceeded
	}
}

// always is a model that gives r to every request.
func always(r model.ChatResponse) replyFunc {
	return func(model.ChatRequest) model.ChatResponse { return r }
}

// failsWhileAsking waits until the run asks a person, lets something else of it fail, and expects the run to stop.
func failsWhileAsking(ctx context.Context, t *testing.T, s store.Store, o *runtime.Orchestrator, run core.RunID, release chan struct{}) {
	t.Helper()
	id := questions(ctx, t, s, run, 1)[0].ID
	close(release)
	if res, err := o.Wait(ctx, core.DefaultTenant, run); res.Status != core.RunPaused && res.Status != core.RunFailed {
		t.Fatalf("the run is still waiting for a person: %+v %v", res, err)
	}
	if a, _ := s.GetApproval(ctx, core.DefaultTenant, id); a.Status != "canceled" {
		t.Fatalf("the question is %s", a.Status)
	}
}

func TestFailedCallWithdrawsTheQuestionsOfTheOthers(t *testing.T) {
	for name, call := range map[string]string{"gated call": `gated {}`, "delegated agent": `delegate {"agent":"c","task":"x"}`} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := waitCtx()
			defer cancel()
			s, release := store.NewMemStore(), make(chan struct{})
			o := orchestrator(s, toolsOf(t, map[string]tool.ExecutorFunc{"spend": spends(release), "gated": done}, parallel),
				runtime.Agent{Name: "a", Model: "m", Tools: []string{"spend", "gated"}, Children: []string{"c"}, Provider: always(callTools(`spend {}`, call))},
				runtime.Agent{Name: "c", Model: "m", AskHuman: true, Provider: always(callTools(`ask_human {"question":"?"}`))})
			o.Policy.ApprovalRequired = []string{"gated"}
			failsWhileAsking(ctx, t, s, o, startRun(ctx, t, s, o, oneStage("a"), core.Limits{}), release)
		})
	}
}

// failsLate is a model that fails once release is closed, and never answers while it is not.
type failsLate struct{ release chan struct{} }

func (failsLate) Name() string { return "late" }
func (failsLate) Capabilities(context.Context, string) (model.Capabilities, error) {
	return model.Capabilities{}, nil
}
func (f failsLate) Chat(ctx context.Context, _ model.ChatRequest) (model.ChatResponse, error) {
	select {
	case <-ctx.Done():
		return model.ChatResponse{}, ctx.Err()
	case <-f.release:
		return model.ChatResponse{}, errors.New("down")
	}
}

func TestFailedStageWithdrawsTheQuestionAboutHandBacks(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, release := store.NewMemStore(), make(chan struct{})
	o := orchestrator(s, toolsOf(t, nil, nil),
		runtime.Agent{Name: "w", Model: "m", Provider: always(answer("bad draft"))},
		runtime.Agent{Name: "f", Model: "m", Provider: failsLate{release}})
	o.LoopResponse, o.LoopDet.ReplyRepeats = runtime.LoopApprove, 1
	stage := func(name, agent string, deps ...string) runtime.Stage {
		return runtime.Stage{Name: name, DependsOn: deps, Agents: []runtime.AgentStep{{Name: agent, Prompt: name}}}
	}
	draft := stage("draft", "w", "root")
	draft.HandBack = &runtime.HandBack{When: "^bad", To: "draft"}
	run := startRun(ctx, t, s, o, runtime.Workflow{Stages: []runtime.Stage{stage("root", "w"), draft, stage("side", "f", "root")}}, core.Limits{})
	failsWhileAsking(ctx, t, s, o, run, release)
}

func TestNoCallOfATakenToolSlotStartsAfterAFailedOne(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	for range 300 {
		s := store.NewMemStore()
		var ran atomic.Int32
		o := orchestrator(s, toolsOf(t, map[string]tool.ExecutorFunc{"spend": func(context.Context, tool.Call) (tool.Result, error) {
			ran.Add(1)
			time.Sleep(100 * time.Microsecond)
			return tool.Result{CostUnits: 100}, core.ErrBudgetExceeded
		}}, parallel), runtime.Agent{Name: "a", Model: "m", Tools: []string{"spend"}, Provider: always(callTools(`spend {"n":1}`, `spend {"n":2}`, `spend {"n":3}`))})
		o.Concurrency.PerTool = 1
		run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
		if res, _ := o.Wait(ctx, core.DefaultTenant, run); ran.Load() != 1 || res.Status != core.RunPaused {
			t.Fatalf("%d calls ran: %+v", ran.Load(), res)
		}
	}
}

// A shutdown reaches the parts of a run one after the other, and what fails first must not withdraw what the others ask.
func TestShutdownLeavesEveryQuestionOpen(t *testing.T) {
	for range 100 {
		ctx, cancel := waitCtx()
		s := store.NewMemStore()
		o := orchestrator(s, toolsOf(t, map[string]tool.ExecutorFunc{"gated": done, "hang": func(ctx context.Context, _ tool.Call) (tool.Result, error) {
			<-ctx.Done()
			return tool.Result{}, ctx.Err()
		}}, parallel), runtime.Agent{Name: "a", Model: "m", Tools: []string{"gated", "hang"}, Timeout: time.Minute, Provider: always(callTools(`hang {}`, `gated {}`))})
		o.Policy.ApprovalRequired = []string{"gated"}
		run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
		id := questions(ctx, t, s, run, 1)[0].ID
		shutDown(ctx, o)
		if a, err := s.GetApproval(ctx, core.DefaultTenant, id); err != nil || a.Status != "requested" {
			t.Fatalf("the question is %s after a shutdown: %v", a.Status, err)
		}
		cancel()
	}
}

func TestRunThatTimedOutStaysSoThroughAShutdown(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, timedOut, release := store.NewMemStore(), make(chan struct{}), make(chan struct{})
	o := orchestrator(s, toolsOf(t, map[string]tool.ExecutorFunc{"stubborn": func(ctx context.Context, _ tool.Call) (tool.Result, error) {
		<-ctx.Done()
		close(timedOut)
		<-release
		return tool.Result{}, ctx.Err()
	}}, nil), runtime.Agent{Name: "a", Model: "m", Tools: []string{"stubborn"}, Provider: always(callTools(`stubborn {}`))})
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{MaxRuntime: 30 * time.Millisecond})
	<-timedOut
	time.AfterFunc(20*time.Millisecond, func() { close(release) })
	shutDown(ctx, o)
	if res, err := o.Wait(ctx, core.DefaultTenant, run); res.Status != core.RunTimedOut {
		t.Fatalf("%+v: %v", res, err)
	}
}

// besideSlow runs agent a, which asks and times out, beside one that works until the run ends.
func besideSlow(retry runtime.RetryPolicy) (runtime.Workflow, runtime.Agent) {
	slow := runtime.Agent{Name: "slow", Model: "m", Provider: failsLate{}}
	return runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Kind: runtime.StageParallel, FailurePolicy: runtime.BestEffort, Retry: retry,
		Agents: []runtime.AgentStep{{Name: "a", Prompt: "p"}, {Name: "slow", Prompt: "p"}}}}}, slow
}

// blip fails the first withdrawal of an approval.
type blip struct {
	store.Store
	failed atomic.Bool
}

func (b *blip) ResolveApproval(ctx context.Context, tenant core.TenantID, id core.ApprovalID, status string, by core.PrincipalID, r json.RawMessage) error {
	if status == "canceled" && b.failed.CompareAndSwap(false, true) {
		return errors.New("connection reset")
	}
	return b.Store.ResolveApproval(ctx, tenant, id, status, by, r)
}

func TestWithdrawalIsTriedAgain(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := &blip{Store: store.NewMemStore()}
	workflow, slow := besideSlow(runtime.RetryPolicy{})
	o := orchestrator(s, toolsOf(t, map[string]tool.ExecutorFunc{"gated": done}, nil),
		runtime.Agent{Name: "a", Model: "m", Tools: []string{"gated"}, Timeout: 30 * time.Millisecond, Provider: always(callTools(`gated {}`))}, slow)
	o.Policy.ApprovalRequired = []string{"gated"}
	run := startRun(ctx, t, s, o, workflow, core.Limits{})
	id := questions(ctx, t, s, run, 1)[0].ID
	for a, _ := s.GetApproval(ctx, core.DefaultTenant, id); a.Status != "canceled"; a, _ = s.GetApproval(ctx, core.DefaultTenant, id) {
		if time.Sleep(time.Millisecond); ctx.Err() != nil {
			t.Fatalf("the question of an agent that timed out is %s", a.Status)
		}
	}
	if r, _ := s.GetRun(ctx, core.DefaultTenant, run); r.Status.Terminal() || !s.failed.Load() {
		t.Fatalf("the run is %s, one withdrawal failed: %t", r.Status, s.failed.Load())
	}
}

func TestCallThatNeverRanLeavesTheToolsBudget(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	workflow, slow := besideSlow(runtime.RetryPolicy{MaxAttempts: 2})
	o := orchestrator(s, toolsOf(t, map[string]tool.ExecutorFunc{"gated": done}, nil),
		runtime.Agent{Name: "a", Model: "m", Tools: []string{"gated"}, Timeout: 50 * time.Millisecond, Provider: always(callTools(`gated {}`))}, slow)
	o.Policy.ApprovalRequired, o.Policy.Budgets = []string{"gated"}, map[string]policy.ToolBudget{"gated": {MaxCalls: 1}}
	run := startRun(ctx, t, s, o, workflow, core.Limits{})
	if first := questions(ctx, t, s, run, 2)[0]; first.Status != "canceled" {
		t.Fatalf("the first question is %s", first.Status)
	}
}

func TestProcessWithoutItsClaimWithdrawsNothing(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	workflow, slow := besideSlow(runtime.RetryPolicy{})
	o := orchestrator(s, toolsOf(t, map[string]tool.ExecutorFunc{"gated": done}, nil),
		runtime.Agent{Name: "a", Model: "m", Tools: []string{"gated"}, Timeout: 50 * time.Millisecond, Provider: always(callTools(`gated {}`))}, slow)
	o.Policy.ApprovalRequired, o.Lease = []string{"gated"}, time.Minute
	run := startRun(ctx, t, s, o, workflow, core.Limits{})
	id := questions(ctx, t, s, run, 1)[0].ID
	if _, err := s.RenewClaim(ctx, run, store.FirstToken, -time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimRun(ctx, core.DefaultTenant, run, "another process", time.Minute); err != nil {
		t.Fatal(err)
	}
	parked(ctx, t, o)
	if a, _ := s.GetApproval(ctx, core.DefaultTenant, id); a.Status != "requested" {
		t.Fatalf("the process without a claim made the question %s", a.Status)
	}
}

func TestEveryWithdrawalOfAnEndedRunIsTold(t *testing.T) {
	for name, closed := range map[string]bool{"open": false, "closed by a process that then died": true} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := waitCtx()
			defer cancel()
			s := store.NewMemStore()
			o := asker(t, s, "o", &effects{refunds: map[string]int{}})
			run := startRun(ctx, t, s, o, does(`do: ask_human {"question":"?"}`), core.Limits{})
			id := questions(ctx, t, s, run, 1)[0].ID
			shutDown(ctx, o)
			if closed {
				if err := s.ResolveApproval(ctx, core.DefaultTenant, id, "canceled", "", nil); err != nil {
					t.Fatal(err)
				}
			}
			if err := o.Cancel(ctx, core.DefaultTenant, run, core.DefaultPrincipal, "enough"); err != nil {
				t.Fatal(err)
			}
			events, _ := s.ListRunEvents(ctx, core.DefaultTenant, run, 0, 0)
			told := slices.DeleteFunc(events, func(ev core.Event) bool {
				return ev.Type != core.EvApprovalRes || !strings.Contains(string(ev.Payload), string(id)) || !strings.Contains(string(ev.Payload), `"canceled"`)
			})
			if r, _ := s.GetRun(ctx, core.DefaultTenant, run); len(told) != 1 || r.Status != core.RunCanceled {
				t.Fatalf("%d events say that the approval of the %s run is canceled", len(told), r.Status)
			}
		})
	}
}

package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
	"github.com/nvcnvn/agent-loop/tool"
)

func does(prompt string) runtime.Workflow {
	return runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "a", Prompt: prompt}}}}}
}

// parked waits until the process executes no run.
func parked(ctx context.Context, t *testing.T, o *runtime.Orchestrator) {
	t.Helper()
	for o.ActiveRuns() > 0 {
		if time.Sleep(time.Millisecond); ctx.Err() != nil {
			t.Fatal("the run is not parked")
		}
	}
}

// Acceptance: §Human Approval #9 – a run that only waits for a person takes no process, and goes on after whatever ends the wait.
func TestParkedRunLeavesItsPlaceToOthers(t *testing.T) {
	for how, want := range map[string]string{
		"approved": "succeeded: ok ", "rejected": "succeeded: ok {\"error\":\"call to tool email was not approved (rejected)\"}",
		"expired": "succeeded: ok {\"error\":\"call to tool email was not approved (expired)\"}", "canceled": "canceled: canceled",
	} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := waitCtx()
			defer cancel()
			s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
			o := asker(t, s, "o", e)
			o.Policy.ApprovalRequired, o.MaxActiveRuns, o.ParkAfter = []string{"email"}, 1, 5*time.Millisecond
			if how == "expired" {
				o.ApprovalTimeout = 100 * time.Millisecond
			}
			run := startRun(ctx, t, s, o, does(`do: email {}`), core.Limits{})
			other := startRun(ctx, t, s, o, does("hi"), core.Limits{})
			id := questions(ctx, t, s, run, 1)[0].ID
			if res, err := o.Wait(ctx, core.DefaultTenant, other); err != nil || res.Outputs["s"] != "ok " {
				t.Fatalf("the other run: %+v %v", res, err)
			}
			if r, _ := s.GetRun(ctx, core.DefaultTenant, run); r.Status != core.RunAwaitingApproval || r.Owner != "" {
				t.Fatalf("the waiting run is %s, held by %q", r.Status, r.Owner)
			}
			switch how {
			case "canceled":
				if err := o.Cancel(ctx, core.DefaultTenant, run, core.DefaultPrincipal, "enough"); err != nil {
					t.Fatal(err)
				}
			case "approved", "rejected":
				decide(ctx, t, s, id, how)
			}
			res, _ := o.Wait(ctx, core.DefaultTenant, run)
			if got := string(res.Status) + ": " + res.Outputs["s"] + res.FailureReason; !strings.HasPrefix(got, want) {
				t.Fatalf("got %s, want %s", got, want)
			}
			if asked := questions(ctx, t, s, run, 1); len(asked) != 1 || asked[0].Status != how || e.emails > 1 {
				t.Fatalf("%d emails, asked %+v", e.emails, asked)
			}
			if _, err := runtime.Replay(ctx, s, core.DefaultTenant, run); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRunIsParkedAsOftenAsItAsks(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	o := asker(t, s, "o", e)
	o.ParkAfter = time.Millisecond
	run := startRun(ctx, t, s, o, does("do: "+strings.TrimSuffix(strings.Repeat(`ask_human {"question":"?"}; `, 7), "; ")), core.Limits{})
	for n := range 7 {
		id := questions(ctx, t, s, run, n+1)[n].ID
		parked(ctx, t, o)
		decide(ctx, t, s, id, "approved")
	}
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || res.Usage.ModelCalls != 8 {
		t.Fatalf("%+v: %v", res, err)
	}
	var metrics strings.Builder
	if o.Metrics.WriteText(&metrics); strings.Contains(metrics.String(), `outcome="error"`) {
		t.Fatal("a call that waited for its answer while the run was parked counts as failed")
	}
}

// Whether the answer comes before, while or after the run is parked, the run goes on.
func TestAnswerWhileParkingIsNotMissed(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	o := asker(t, s, "o", e)
	o.ParkAfter = 2 * time.Millisecond
	runs := map[core.RunID]bool{}
	for i := range 60 {
		run := startRun(ctx, t, s, o, does(`do: ask_human {"question":"?"}`), core.Limits{})
		runs[run] = true
		go func() {
			id := questions(ctx, t, s, run, 1)[0].ID
			time.Sleep(time.Duration(i%8) * 500 * time.Microsecond)
			_ = s.ResolveApproval(ctx, core.DefaultTenant, id, "approved", core.DefaultPrincipal, nil)
		}()
	}
	for run := range runs {
		if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil {
			t.Fatalf("%+v: %v", res, err)
		}
	}
}

// worksThenAsks works for 60ms before each of its two replies, of which the first asks a person.
func worksThenAsks(req model.ChatRequest) model.ChatResponse {
	time.Sleep(60 * time.Millisecond)
	if len(toolAnswers(req)) == 0 {
		return callTools(`ask_human {"question":"?"}`)
	}
	return answer("done")
}

func TestParkingDoesNotGiveARunMoreTime(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := orchestrator(s, toolsOf(t, nil, nil), runtime.Agent{Name: "a", Model: "m", AskHuman: true, Provider: replyFunc(worksThenAsks)})
	o.ParkAfter = time.Millisecond
	run := startRun(ctx, t, s, o, does("x"), core.Limits{MaxRuntime: 100 * time.Millisecond})
	id := questions(ctx, t, s, run, 1)[0].ID
	parked(ctx, t, o)
	decide(ctx, t, s, id, "approved")
	if res, _ := o.Wait(ctx, core.DefaultTenant, run); res.Status != core.RunTimedOut || res.Usage.Runtime < 100*time.Millisecond || res.Usage.Runtime > 160*time.Millisecond {
		t.Fatalf("%+v", res)
	}
	if err := o.Resume(ctx, core.DefaultTenant, run, core.DefaultPrincipal, core.Limits{}); err != nil {
		t.Fatal(err)
	}
	for r, _ := s.GetRun(ctx, core.DefaultTenant, run); r.Status == core.RunTimedOut; r, _ = s.GetRun(ctx, core.DefaultTenant, run) {
		time.Sleep(time.Millisecond)
	}
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil {
		t.Fatalf("a person's resume gives the time again: %+v %v", res, err)
	}
}

// Acceptance: §Observability and Operations #6 – processes that share a store share its queue.
func TestProcessesShareTheQueue(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	var did [2]atomic.Int32
	process := func(i int) *runtime.Orchestrator {
		o := orchestrator(s, toolsOf(t, nil, nil), runtime.Agent{Name: "a", Model: "m", Provider: replyFunc(func(model.ChatRequest) model.ChatResponse {
			did[i].Add(1)
			time.Sleep(20 * time.Millisecond)
			return answer("done")
		})})
		o.Owner, o.MaxActiveRuns = fmt.Sprint(i), 1
		return o
	}
	first, second := process(0), process(1)
	go second.Serve(ctx)
	var runs []core.RunID
	for range 8 {
		runs = append(runs, startRun(ctx, t, s, first, oneStage("a"), core.Limits{}))
	}
	for _, run := range runs {
		if res, err := first.Wait(ctx, core.DefaultTenant, run); err != nil || res.Outputs["s"] != "done" {
			t.Fatalf("%+v: %v", res, err)
		}
	}
	if a, b := did[0].Load(), did[1].Load(); a+b != 8 || a == 0 || b == 0 {
		t.Fatalf("the first process executed %d runs, the second %d", a, b)
	}
}

// A shutdown waits for the model call under way, not for the rest of the run, which the next process does.
func TestShutdownHandsOverBetweenSteps(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e, calls, release := store.NewMemStore(), &effects{refunds: map[string]int{}}, atomic.Int32{}, make(chan struct{})
	process := func(owner string) *runtime.Orchestrator {
		return oneAgent(t, s, owner, func(req model.ChatRequest) model.ChatResponse {
			calls.Add(1)
			<-release
			if len(toolAnswers(req)) == 0 {
				return callTools(`email {}`)
			}
			return answer("done")
		}, e)
	}
	first := process("first")
	run := startRun(ctx, t, s, first, oneStage("a"), core.Limits{})
	modelCalled(ctx, t, s, run)
	time.AfterFunc(20*time.Millisecond, func() { close(release) })
	if err := first.Shutdown(ctx); err != nil || calls.Load() != 1 || e.emails != 0 {
		t.Fatalf("shut down after %d model calls and %d emails: %v", calls.Load(), e.emails, err)
	}
	r, _ := s.GetRun(ctx, core.DefaultTenant, run)
	if r.Status != core.RunRunning || r.Owner != "" {
		t.Fatalf("the run is %s, held by %q", r.Status, r.Owner)
	}
	second := process("second")
	recoverOne(ctx, t, second)
	if res, err := second.Wait(ctx, core.DefaultTenant, run); err != nil || calls.Load() != 2 || e.emails != 1 {
		t.Fatalf("%d model calls and %d emails: %+v %v", calls.Load(), e.emails, res, err)
	}
	var progress []string
	events, _ := s.ListRunEvents(ctx, core.DefaultTenant, run, 0, 0)
	for _, ev := range events {
		var change struct{ Status string }
		if ev.Type == core.EvRunStateChanged && json.Unmarshal(ev.Payload, &change) == nil {
			progress = append(progress, change.Status)
		}
	}
	if got := strings.Join(progress, " "); got != "queued running running succeeded" {
		t.Fatalf("the run was %s", got)
	}
}

func TestShutdownDuringAToolCallMakesNoFurtherModelCall(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, called, release := store.NewMemStore(), make(chan struct{}), make(chan struct{})
	var models atomic.Int32
	o := orchestrator(s, toolsOf(t, map[string]tool.ExecutorFunc{"slow": func(ctx context.Context, c tool.Call) (tool.Result, error) {
		close(called)
		<-release
		return done(ctx, c)
	}}, nil), runtime.Agent{Name: "a", Model: "m", Tools: []string{"slow"}, Provider: replyFunc(func(req model.ChatRequest) model.ChatResponse {
		if models.Add(1); len(toolAnswers(req)) == 0 {
			return callTools(`slow {}`)
		}
		return answer("done")
	})})
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	<-called
	time.AfterFunc(20*time.Millisecond, func() { close(release) })
	if err := o.Shutdown(ctx); err != nil || models.Load() != 1 {
		t.Fatalf("shut down after %d model calls: %v", models.Load(), err)
	}
	if r, _ := s.GetRun(ctx, core.DefaultTenant, run); r.Status != core.RunRunning || r.Owner != "" {
		t.Fatalf("the run is %s, held by %q", r.Status, r.Owner)
	}
}

func TestShutdownDoesNotWaitForPeople(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := asker(t, s, "o", &effects{refunds: map[string]int{}})
	o.ParkAfter = 0
	run := startRun(ctx, t, s, o, does(`do: ask_human {"question":"?"}`), core.Limits{})
	id := questions(ctx, t, s, run, 1)[0].ID
	if err := o.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	r, _ := s.GetRun(ctx, core.DefaultTenant, run)
	if a, _ := s.GetApproval(ctx, core.DefaultTenant, id); a.Status != "requested" || r.Status != core.RunAwaitingApproval || r.Owner != "" {
		t.Fatalf("the question is %s, the run %s, held by %q", a.Status, r.Status, r.Owner)
	}
}

// unreadable fails the first read of a run's tasks.
type unreadable struct {
	store.Store
	failed atomic.Bool
}

func (u *unreadable) ListRunTasks(ctx context.Context, tenant core.TenantID, run core.RunID) ([]store.Task, error) {
	if u.failed.CompareAndSwap(false, true) {
		return nil, errors.New("connection reset")
	}
	return u.Store.ListRunTasks(ctx, tenant, run)
}

func TestRunThatCouldNotBeginIsClaimedAgain(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := &unreadable{Store: store.NewMemStore()}
	o := orchestrator(s, toolsOf(t, nil, nil), runtime.Agent{Name: "a", Model: "m", Provider: always(answer("done"))})
	o.Lease = 30 * time.Millisecond
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	for r, _ := s.GetRun(ctx, core.DefaultTenant, run); r.Status != core.RunSucceeded; r, _ = s.GetRun(ctx, core.DefaultTenant, run) {
		if time.Sleep(time.Millisecond); ctx.Err() != nil {
			t.Fatalf("the run is %s", r.Status)
		}
	}
	if !s.failed.Load() {
		t.Fatal("no read failed")
	}
}

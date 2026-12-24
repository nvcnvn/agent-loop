package runtime_test

import (
	"context"
	"encoding/json"
	"fmt"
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

func TestResumeKeepsCountingToolLoops(t *testing.T) {
	for _, tc := range []struct {
		name      string
		lookups   int
		succeeds  bool
		wantCalls int32
	}{{"enough", 1, true, 2}, {"too few", 9, false, 3}} {
		for left := 4; left < 12; left++ {
			t.Run(fmt.Sprintf("%s, dying after %d writes", tc.name, left), func(t *testing.T) {
				ctx, cancel := waitCtx()
				defer cancel()
				s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
				var stored atomic.Int32
				reply := replyFunc(func(req model.ChatRequest) model.ChatResponse {
					if n := len(toolAnswers(req)); n < tc.lookups {
						stored.Store(int32(n + 1))
						return callTools(fmt.Sprintf(`lookup {"n":%d}`, n))
					}
					stored.Store(int32(tc.lookups + 1))
					return answer("done")
				})
				process := func(st store.Store, owner string) *runtime.Orchestrator {
					o := oneAgent(t, st, owner, reply, e)
					a := o.Agents["a"]
					a.MaxToolLoops = 2
					o.Agents["a"] = a
					return o
				}
				sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
				first := process(&dyingStore{Store: s, left: left}, "first")
				run, err := first.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: oneStage("a")})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := first.Wait(ctx, core.DefaultTenant, run); err == nil || !stoppedHere(err) {
					return // it ended before that write
				}
				second := process(s, "second")
				for n := 0; n == 0; time.Sleep(2 * time.Millisecond) {
					if n, err = second.Recover(ctx); err != nil {
						t.Fatal(err)
					}
				}
				if res, _ := second.Wait(ctx, core.DefaultTenant, run); (res.Status == core.RunSucceeded) != tc.succeeds || stored.Load() != tc.wantCalls {
					t.Fatalf("%d model calls: %+v", stored.Load(), res)
				}
				if tc.succeeds {
					return
				}
				if err := second.Resume(ctx, core.DefaultTenant, run, core.DefaultPrincipal, core.Limits{}); err != nil {
					t.Fatal(err)
				}
				if _, _ = second.Wait(ctx, core.DefaultTenant, run); stored.Load() != 6 {
					t.Fatalf("a person resumed the failed run and it made %d model calls in all, want 3 more", stored.Load())
				}
			})
		}
	}
}

func TestResumeKeepsCountingToolCalls(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	reply := replyFunc(func(req model.ChatRequest) model.ChatResponse {
		if n := len(toolAnswers(req)); n < 2 {
			return callTools(fmt.Sprintf(`lookup {"n":%d}`, n))
		}
		return answer(toolAnswers(req)[1].Content)
	})
	run := startAndDie(ctx, t, s, 8, reply, e, oneStage("a"))
	// A sibling's write may have stored a reservation of calls that were never scheduled.
	claim := claimOnceFree(ctx, t, s, run, time.Nanosecond)
	if _, err := s.Commit(ctx, store.Change{TenantID: core.DefaultTenant, RunID: run, Token: claim.Token, Run: store.RunUpdate{Usage: &core.Usage{ToolCalls: 40}}}); err != nil {
		t.Fatal(err)
	}
	second := oneAgent(t, s, "second", reply, e)
	second.Policy.Budgets = map[string]policy.ToolBudget{"lookup": {MaxCalls: 1}}
	if res := takeOver(ctx, t, second, run); !strings.Contains(res.Outputs["s"], "budget") || res.Usage.ToolCalls != 2 {
		t.Fatalf("the call the first process made is not counted: %+v", res)
	}
}

// emptyReplies stores replies as versions before did when a tool call's input was no JSON.
type emptyReplies struct{ store.Store }

func (s emptyReplies) Commit(ctx context.Context, c store.Change) ([]core.Event, error) {
	c.Events = slices.Clone(c.Events)
	for i := range c.Events {
		if c.Events[i].Type == core.EvModelCompleted {
			c.Events[i].HiddenPayload = json.RawMessage(`{}`)
		}
	}
	return s.Store.Commit(ctx, c)
}

func TestResumeForgetsTheCallsOfAReplyItAsksForAgain(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e, asked := store.NewMemStore(), &effects{refunds: map[string]int{}}, 0
	reply := replyFunc(func(req model.ChatRequest) model.ChatResponse {
		asked++
		switch {
		case len(toolAnswers(req)) > 0:
			return answer("done")
		case asked == 1:
			return callTools(`lookup {}`)
		default:
			return callTools(`email {}`)
		}
	})
	run := startAndDie(ctx, t, emptyReplies{s}, 7, reply, e, oneStage("a"))
	if res := takeOver(ctx, t, oneAgent(t, s, "second", reply, e), run); res.Status != core.RunSucceeded || e.emails != 1 {
		t.Fatalf("%d emails: %+v", e.emails, res)
	}
}

func TestResumeRunsAgainTheCallThatFailedTheRun(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	calls := 0
	prov := model.NewMockProvider(model.MockResponse{ToolCalls: []model.ToolCall{{ID: "1", Name: "slow", Input: json.RawMessage(`{}`)}}}, model.MockResponse{Content: "done"})
	o, _, sid := setup(t, []runtime.Agent{{Name: "a", Model: "m", Provider: prov, Tools: []string{"slow"}}})
	if err := o.Tools.Register(core.ToolDefinition{ID: "slow", Name: "slow", Idempotency: core.IdemIdempotent}, tool.ExecutorFunc(func(ctx context.Context, _ tool.Call) (tool.Result, error) {
		if calls++; calls == 1 {
			<-ctx.Done()
		}
		return tool.Result{Output: json.RawMessage(`{}`)}, ctx.Err()
	})); err != nil {
		t.Fatal(err)
	}
	wf := oneStage("a")
	wf.Stages[0].Timeout = 50 * time.Millisecond
	run, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: wf})
	if err != nil {
		t.Fatal(err)
	}
	if res, _ := o.Wait(ctx, core.DefaultTenant, run); res.Status != core.RunTimedOut {
		t.Fatalf("%+v", res)
	}
	if err := o.Resume(ctx, core.DefaultTenant, run, core.DefaultPrincipal, core.Limits{}); err != nil {
		t.Fatal(err)
	}
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || calls != 2 {
		t.Fatalf("%d calls: %+v %v", calls, res, err)
	}
}

func TestLostRunStopsAtOnce(t *testing.T) {
	for name, lose := range map[string]func(context.Context, *testing.T, *dyingStore, core.RunID){
		"failed write": func(_ context.Context, _ *testing.T, d *dyingStore, _ core.RunID) {
			d.mu.Lock()
			defer d.mu.Unlock()
			d.left = 0
		},
		"claimed again": func(ctx context.Context, t *testing.T, d *dyingStore, run core.RunID) {
			stall := func(on bool) {
				d.mu.Lock()
				defer d.mu.Unlock()
				d.stall = on
			}
			stall(true)
			defer stall(false)
			claimOnceFree(ctx, t, d, run, time.Minute)
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := waitCtx()
			defer cancel()
			s := store.NewMemStore()
			d := &dyingStore{Store: s, left: 1 << 30}
			o := runtime.NewOrchestrator(d, tool.NewRegistry(), []runtime.Agent{{Name: "hangs", Model: "m", Provider: &slowProvider{delay: time.Hour}}})
			o.Owner, o.Lease = "first", 30*time.Millisecond
			if o.IdleWarnAfter = 0; name == "failed write" {
				o.IdleWarnAfter = 20 * time.Millisecond // the only writes while the model call hangs
				o.Lease = time.Minute
			}
			sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
			run, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: oneStage("hangs")})
			if err != nil {
				t.Fatal(err)
			}
			for events, _ := s.ListRunEvents(ctx, core.DefaultTenant, run, 0, 0); len(events) < 4; events, _ = s.ListRunEvents(ctx, core.DefaultTenant, run, 0, 0) {
				time.Sleep(time.Millisecond)
			}
			lose(ctx, t, d, run)
			for o.ActiveRuns() > 0 {
				if time.Sleep(time.Millisecond); ctx.Err() != nil {
					t.Fatal("still executing the lost run")
				}
			}
			if r, _ := s.GetRun(context.Background(), core.DefaultTenant, run); r.Status.Terminal() {
				t.Fatalf("the lost run is %s", r.Status)
			}
		})
	}
}

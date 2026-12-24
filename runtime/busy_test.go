package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
)

// Acceptance: §Session and Run Lifecycle – a run started while another of its session is going does what its on_active says.
func TestStartInABusySession(t *testing.T) {
	for _, tc := range []struct {
		on       runtime.OnActive
		refused  error
		first    core.RunStatus
		together bool
		second   string
	}{
		{"", nil, core.RunSucceeded, true, "second"},
		{runtime.OnActiveParallel, nil, core.RunSucceeded, true, "second"},
		{runtime.OnActiveEnqueue, nil, core.RunSucceeded, false, "(did first), second"},
		{runtime.OnActiveReject, core.ErrConflict, core.RunSucceeded, false, ""},
		{runtime.OnActiveInterrupt, nil, core.RunCanceled, false, "second"},
	} {
		t.Run(string(tc.on), func(t *testing.T) {
			ctx, cancel := waitCtx()
			defer cancel()
			s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
			goOn, began := make(chan struct{}), make(chan struct{}, 9)
			o := oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
				told := turns(req)
				if strings.HasSuffix(told, "first") {
					return answer("did first")
				}
				began <- struct{}{}
				return answer(told)
			}, e)
			a := o.Agents["a"]
			a.Provider = holdsFirst{goOn, a.Provider}
			o.Agents["a"] = a
			start := func(sid core.SessionID, prompt string, on runtime.OnActive) (core.RunID, error) {
				w := oneStage("a")
				w.Stages[0].Agents[0].Prompt = prompt
				return o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: w, OnActive: on})
			}
			sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
			first, err := start(sid, "first", tc.on)
			if err != nil {
				t.Fatal(err)
			}
			second, err := start(sid, "second", tc.on)
			if !errors.Is(err, tc.refused) {
				t.Fatalf("second start: %v", err)
			}
			if tc.together {
				<-began
			} else if len(began) > 0 {
				t.Fatal("the second run began during the first")
			}
			if tc.on != runtime.OnActiveInterrupt {
				close(goOn)
			}
			if res, _ := o.Wait(ctx, core.DefaultTenant, first); res.Status != tc.first {
				t.Fatalf("%+v", res)
			}
			if tc.refused != nil {
				if runs, _ := s.ListRuns(ctx, core.DefaultTenant, sid); len(runs) != 1 {
					t.Fatalf("a refused run was stored: %+v", runs)
				}
				if _, err := start(sid, "second", tc.on); err != nil {
					t.Fatalf("the session is idle: %v", err)
				}
				return
			}
			if res, _ := o.Wait(ctx, core.DefaultTenant, second); res.Outputs["s"] != tc.second {
				t.Fatalf("%+v", res)
			}
		})
	}
}

// holdsFirst answers the prompt "first" only once goOn is closed.
type holdsFirst struct {
	goOn chan struct{}
	model.Provider
}

func (h holdsFirst) Chat(ctx context.Context, req model.ChatRequest) (model.ChatResponse, error) {
	if strings.HasSuffix(turns(req), "first") {
		select {
		case <-h.goOn:
		case <-ctx.Done():
			return model.ChatResponse{}, ctx.Err()
		}
	}
	return h.Provider.Chat(ctx, req)
}

func TestMessageGoesToTheRunThatIsGoingNotToOneInTheQueue(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	goOn := make(chan struct{})
	o := oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
		<-goOn
		return answer(turns(req))
	}, e)
	first := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	for r, _ := s.GetRun(ctx, core.DefaultTenant, first); r.Status != core.RunRunning; r, _ = s.GetRun(ctx, core.DefaultTenant, first) {
		time.Sleep(time.Millisecond)
	}
	sid := sessionOf(t, s, first)
	if _, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: oneStage("a"), OnActive: runtime.OnActiveEnqueue}); err != nil {
		t.Fatal(err)
	}
	if posted, err := o.PostMessage(ctx, wrote(sid, "stop")); err != nil || posted.Told != first {
		t.Fatalf("told %s, want %s: %v", posted.Told, first, err)
	}
	close(goOn)
	if res, err := o.Wait(ctx, core.DefaultTenant, first); err != nil || !strings.HasSuffix(res.Outputs["s"], "stop") {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestUnknownOnActiveIsRefused(t *testing.T) {
	orch, s, sid := setup(t, []runtime.Agent{{Name: "a", Model: "m", Provider: model.NewMockProvider()}})
	if _, err := orch.StartRun(t.Context(), runtime.StartRunInput{SessionID: sid, Workflow: oneStage("a"), OnActive: "queue"}); err == nil {
		t.Fatal("accepted")
	}
	if runs, _ := s.ListRuns(t.Context(), core.DefaultTenant, sid); len(runs) != 0 {
		t.Fatalf("stored %+v", runs)
	}
}

func TestInterruptCancelsWhateverItWaitsFor(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	sid := newSession(t, s)
	last := core.RunID("ffffffff-ffff-7fff-bfff-ffffffffffff")
	workflow, err := json.Marshal(prompted("old"))
	if err != nil {
		t.Fatal(err)
	}
	for id, r := range map[core.RunID]store.Run{
		core.RunID(core.NewID()): {Status: core.RunRunning, Owner: "gone", LeaseUntil: time.Now().Add(time.Hour)},
		last:                     {Status: core.RunQueued},
	} {
		r.ID, r.TenantID, r.SessionID, r.Workflow, r.QueuedAt = id, core.DefaultTenant, sid, workflow, time.Now().Add(-time.Minute)
		if _, err := s.CreateRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	asked, stop := context.WithCancel(ctx)
	o := oneAgent(t, &hookStore{
		Store: s,
		next: func(context.Context) error {
			stop() // whoever asks goes away
			return core.ErrNotFound
		},
		tasks: func(ctx context.Context, _ core.RunID) error { return ctx.Err() },
	}, "o", nil, newEffects())
	m := wrote(sid, "stop that")
	m.Run = &runtime.StartRunInput{Workflow: prompted("new"), OnActive: runtime.OnActiveInterrupt}
	posted, err := o.PostMessage(asked, m)
	if err != nil {
		t.Fatal(err)
	}
	runs, _ := s.ListRuns(ctx, core.DefaultTenant, sid)
	for _, r := range runs {
		if stopped := r.CancelRequested || r.Status == core.RunCanceled; stopped == (r.ID == posted.RunID) {
			t.Errorf("run %s is %s, canceling: %v", r.ID, r.Status, r.CancelRequested)
		}
	}
}

// The first message is slow to look for what it interrupts: by then the second one has interrupted it.
func TestLateInterruptLeavesTheNewerRunAlone(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, goOn := store.NewMemStore(), make(chan struct{})
	sid := newSession(t, s)
	interrupting := func(words string) runtime.HumanMessage {
		m := wrote(sid, words)
		m.Run = &runtime.StartRunInput{Workflow: prompted("do"), OnActive: runtime.OnActiveInterrupt}
		return m
	}
	o := oneAgent(t, s, "o", nil, newEffects())
	o.Agents["a"] = runtime.Agent{Name: "a", Model: "m", MaxToolLoops: 1, Provider: gateProvider(goOn)}
	var once sync.Once
	var newer core.RunID
	claimsNothing := func(context.Context) error { return core.ErrNotFound }
	slow := oneAgent(t, &hookStore{Store: s, next: claimsNothing, runs: func() {
		once.Do(func() {
			posted, err := o.PostMessage(ctx, interrupting("second"))
			if err != nil {
				t.Error(err)
			}
			newer = posted.RunID
			for run := (store.Run{}); run.Status != core.RunRunning && ctx.Err() == nil; run, _ = s.GetRun(ctx, core.DefaultTenant, newer) {
				time.Sleep(time.Millisecond)
			}
		})
	}}, "slow", nil, newEffects())
	slow.Agents = o.Agents
	posted, err := slow.PostMessage(ctx, interrupting("first"))
	if err != nil {
		t.Fatal(err)
	}
	if run, err := s.GetRun(ctx, core.DefaultTenant, newer); err != nil || run.CancelRequested {
		t.Errorf("the last message's run is canceled: %v", err)
	}
	close(goOn)
	if res, _ := o.Wait(ctx, core.DefaultTenant, posted.RunID); res.Status != core.RunCanceled {
		t.Errorf("the first message's run: %+v", res)
	}
	if res, _ := o.Wait(ctx, core.DefaultTenant, newer); res.Status != core.RunSucceeded {
		t.Fatalf("the last message's run: %+v", res)
	}
}

func TestSameKeyIsReplayedThoughItsOwnRunIsActive(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, goOn := store.NewMemStore(), make(chan struct{})
	defer close(goOn)
	reply := func(model.ChatRequest) model.ChatResponse { <-goOn; return answer("x") }
	m := wrote(newSession(t, s), "m")
	m.Run = &runtime.StartRunInput{Workflow: prompted("x"), OnActive: runtime.OnActiveReject, IdempotencyKey: "k"}
	first := oneAgent(t, s, "o", reply, newEffects())
	var once sync.Once
	var started runtime.PostedMessage
	again, err := oneAgent(t, &hookStore{Store: s, runs: func() {
		once.Do(func() { started, _ = first.PostMessage(ctx, m) })
	}}, "again", reply, newEffects()).PostMessage(ctx, m)
	if err != nil || !again.Replayed || started.RunID == "" || again.RunID != started.RunID {
		t.Fatalf("%+v, then %+v %v", started, again, err)
	}
}

func TestMessageIsStoredThoughWhoeverPostsItGoesAway(t *testing.T) {
	for _, starts := range []bool{false, true} {
		s := store.NewMemStore()
		ctx, leave := context.WithCancel(t.Context())
		o := oneAgent(t, &hookStore{Store: s, commit: func(ctx context.Context, c store.Change) error {
			leave()
			return ctx.Err()
		}}, "o", func(model.ChatRequest) model.ChatResponse { return answer("x") }, newEffects())
		sid := newSession(t, s)
		m := wrote(sid, "m")
		if starts {
			m.Run = &runtime.StartRunInput{Workflow: prompted("x")}
		}
		if _, err := o.PostMessage(ctx, m); err != nil {
			t.Errorf("starting a run: %v: %v", starts, err)
		}
		if _, err := o.PostMessage(ctx, m); err == nil {
			t.Error("a post by somebody who is gone already was stored")
		}
	}
}

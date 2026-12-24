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
)

// hookStore calls a hook, where one is set, before the store; its error replaces the call.
type hookStore struct {
	store.Store
	commit func(context.Context, store.Change) error
	next   func(context.Context) error
	tasks  func(context.Context, core.RunID) error
	runs   func()
}

func (h *hookStore) ListRuns(ctx context.Context, tenant core.TenantID, session core.SessionID) ([]store.Run, error) {
	if h.runs != nil {
		h.runs()
	}
	return h.Store.ListRuns(ctx, tenant, session)
}

func (h *hookStore) Commit(ctx context.Context, c store.Change) ([]core.Event, error) {
	if h.commit != nil {
		if err := h.commit(ctx, c); err != nil {
			return nil, err
		}
	}
	return h.Store.Commit(ctx, c)
}

func (h *hookStore) NextRun(ctx context.Context, w store.Worker) (store.Claim, error) {
	if h.next != nil {
		if err := h.next(ctx); err != nil {
			return store.Claim{}, err
		}
	}
	return h.Store.NextRun(ctx, w)
}

func (h *hookStore) ListRunTasks(ctx context.Context, tenant core.TenantID, run core.RunID) ([]store.Task, error) {
	if h.tasks != nil {
		if err := h.tasks(ctx, run); err != nil {
			return nil, err
		}
	}
	return h.Store.ListRunTasks(ctx, tenant, run)
}

func hang(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func newEffects() *effects { return &effects{refunds: map[string]int{}} }

func status(t *testing.T, s store.Store, run core.RunID, want core.RunStatus, within time.Duration) {
	t.Helper()
	for end := time.Now().Add(within); ; time.Sleep(time.Millisecond) {
		r, err := s.GetRun(context.Background(), core.DefaultTenant, run)
		if r.Status == want {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("after %s the run is %s (%s), held by %q: %v", within, r.Status, r.FailureReason, r.Owner, err)
		}
	}
}

func TestCancelElsewhereJustBeforeParking(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	a, b := asker(t, s, "a", newEffects()), asker(t, s, "b", newEffects())
	a.Lease, a.ParkAfter = 300*time.Millisecond, 30*time.Millisecond
	run := startRun(ctx, t, s, a, does(`do: ask_human {"question":"?"}`), core.Limits{})
	questions(ctx, t, s, run, 1)
	if err := b.Cancel(ctx, core.DefaultTenant, run, core.DefaultPrincipal, "enough"); err != nil {
		t.Fatal(err)
	}
	status(t, s, run, core.RunCanceled, 5*time.Second)
}

func TestFailedWritesAreRetriedOnceALease(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	var broken atomic.Bool
	broken.Store(true)
	s := &hookStore{Store: store.NewMemStore(), commit: func(_ context.Context, c store.Change) error {
		if broken.Load() && len(c.Events) > 0 && c.Events[0].Type == core.EvModelCompleted {
			return errors.New("disk full")
		}
		return nil
	}}
	var calls atomic.Int32
	o := oneAgent(t, s, "o", func(model.ChatRequest) model.ChatResponse { calls.Add(1); return answer("done") }, newEffects())
	o.Lease = 500 * time.Millisecond
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	time.Sleep(250 * time.Millisecond)
	if n := calls.Load(); n != 1 {
		t.Fatalf("%d paid calls within half a lease", n)
	}
	broken.Store(false)
	status(t, s, run, core.RunSucceeded, 5*time.Second)
}

func TestParkingIsTriedAgain(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	var tries atomic.Int32
	s := &hookStore{Store: store.NewMemStore(), commit: func(_ context.Context, c store.Change) error {
		if len(c.Run.WhileOpen) > 0 && tries.Add(1) < 3 {
			return errors.New("connection reset")
		}
		return nil
	}}
	o := asker(t, s, "a", newEffects())
	o.ParkAfter, o.MaxActiveRuns = 5*time.Millisecond, 1
	startRun(ctx, t, s, o, does(`do: ask_human {"question":"?"}`), core.Limits{})
	other := startRun(ctx, t, s, o, does("hi"), core.Limits{})
	status(t, s, other, core.RunSucceeded, 5*time.Second)
}

func TestAnswerToOneOfTwoWhileParking(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	mem := store.NewMemStore()
	var second atomic.Value
	s := &hookStore{Store: mem, commit: func(_ context.Context, c store.Change) error {
		if id, ok := second.Load().(core.ApprovalID); ok && len(c.Run.WhileOpen) == 2 {
			_ = mem.ResolveApproval(ctx, core.DefaultTenant, id, "approved", core.DefaultPrincipal, nil)
		}
		return nil
	}}
	o := oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
		if len(toolAnswers(req)) == 0 {
			return callTools(`email {"n":1}`, `email {"n":2}`)
		}
		return answer("done")
	}, newEffects())
	o.Policy.ApprovalRequired, o.ParkAfter = []string{"email"}, 50*time.Millisecond
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	second.Store(questions(ctx, t, s, run, 2)[1].ID)
	parked(ctx, t, o)
}

func TestRunParkedAfterServeEndedGoesOn(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := asker(t, s, "a", newEffects())
	o.ParkAfter = 5 * time.Millisecond
	serving, stop := context.WithCancel(ctx)
	stop()
	o.Serve(serving)
	run := startRun(ctx, t, s, o, does(`do: ask_human {"question":"?"}`), core.Limits{})
	id := questions(ctx, t, s, run, 1)[0].ID
	parked(ctx, t, o)
	decide(ctx, t, s, id, "approved")
	status(t, s, run, core.RunSucceeded, 5*time.Second)
}

func within(t *testing.T, d time.Duration, what string, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		t.Fatalf("%s still blocks after %s", what, d)
		return nil
	}
}

func TestStoreThatHangsHoldsNeitherStartsNorShutdown(t *testing.T) {
	s := &hookStore{Store: store.NewMemStore(), next: hang}
	o := asker(t, s, "a", newEffects())
	o.Lease = time.Minute
	sid, _ := s.CreateSession(t.Context(), store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	for range 2 {
		_ = within(t, 3*time.Second, "StartRun with 50ms", func() error {
			ctx, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer stop()
			_, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: does("hi")})
			return err
		})
	}
	_ = within(t, 3*time.Second, "Shutdown with 50ms", func() error {
		ctx, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer stop()
		return o.Shutdown(ctx)
	})
}

func TestShutdownWhileGivingUpARunHangs(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	giving := make(chan struct{}, 9)
	s := &hookStore{Store: store.NewMemStore(),
		tasks: func(context.Context, core.RunID) error { return errors.New("connection reset") },
		commit: func(ctx context.Context, c store.Change) error {
			if c.Run.Release {
				giving <- struct{}{}
				return hang(ctx)
			}
			return nil
		}}
	o := asker(t, s, "a", newEffects())
	o.Lease = 100 * time.Millisecond
	startRun(ctx, t, s, o, does("hi"), core.Limits{})
	<-giving
	_ = within(t, 4*time.Second, "Shutdown", func() error { shutDown(ctx, o); return nil })
}

func TestStartAfterShutdownIsRefused(t *testing.T) {
	s := store.NewMemStore()
	o := asker(t, s, "a", newEffects())
	sid, _ := s.CreateSession(t.Context(), store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	if err := o.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := o.StartRun(t.Context(), runtime.StartRunInput{SessionID: sid, Workflow: does("hi")}); !errors.Is(err, core.ErrOverloaded) {
		t.Fatal(err)
	}
}

func TestWaitEndsWithTheProcess(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := asker(t, s, "a", newEffects())
	o.ParkAfter = 5 * time.Millisecond
	run := startRun(ctx, t, s, o, does(`do: ask_human {"question":"?"}`), core.Limits{})
	questions(ctx, t, s, run, 1)
	parked(ctx, t, o)
	waited := make(chan error, 1)
	go func() { _, err := o.Wait(ctx, core.DefaultTenant, run); waited <- err }()
	time.Sleep(20 * time.Millisecond)
	if err := o.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if err := within(t, 3*time.Second, "Wait", func() error { return <-waited }); err == nil || ctx.Err() != nil {
		t.Fatal(err)
	}
}

func TestWaitGoesOnWhenAnotherProcessTookTheRun(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	var calls atomic.Int32
	taken, goOn := make(chan struct{}), make(chan struct{})
	reply := func(model.ChatRequest) model.ChatResponse {
		if calls.Add(1) == 1 {
			close(taken)
			<-goOn
		}
		return answer("done")
	}
	first, second := oneAgent(t, s, "first", reply, newEffects()), oneAgent(t, s, "second", reply, newEffects())
	first.Lease = time.Minute
	run := startRun(ctx, t, s, first, oneStage("a"), core.Limits{})
	<-taken
	if _, err := s.Commit(ctx, store.Change{TenantID: core.DefaultTenant, RunID: run, Run: store.RunUpdate{Release: true}}); err != nil { // as if the lease had passed
		t.Fatal(err)
	}
	recoverOne(ctx, t, second)
	close(goOn)
	if res, err := first.Wait(ctx, core.DefaultTenant, run); err != nil || res.Outputs["s"] != "done" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestRunThatIsSlowToLoadHoldsNoOther(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	mem := store.NewMemStore()
	var slow atomic.Value
	loading := make(chan struct{}, 9)
	s := &hookStore{Store: mem, tasks: func(ctx context.Context, run core.RunID) error {
		if run == slow.Load() {
			loading <- struct{}{}
			return hang(ctx)
		}
		return nil
	}}
	idle := asker(t, &hookStore{Store: mem, next: func(context.Context) error { return core.ErrNotFound }}, "idle", newEffects())
	slow.Store(startRun(ctx, t, mem, idle, does("hi"), core.Limits{}))
	o := asker(t, s, "a", newEffects())
	o.Lease = time.Minute
	go o.Serve(ctx)
	<-loading
	status(t, mem, startRun(ctx, t, mem, idle, does("hi"), core.Limits{}), core.RunSucceeded, 3*time.Second)
}

func TestRunWithAnUnreadableEventCanBeCanceled(t *testing.T) {
	for _, held := range []bool{false, true} {
		ctx, cancel := waitCtx()
		defer cancel()
		s := store.NewMemStore()
		o := asker(t, s, "a", newEffects())
		sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
		wf, _ := json.Marshal(does("hi"))
		run, _ := s.CreateRun(ctx, store.Run{TenantID: core.DefaultTenant, SessionID: sid, Status: core.RunQueued, Workflow: wf})
		if _, err := s.Append(ctx, []core.Event{{TenantID: core.DefaultTenant, SessionID: sid, RunID: run, Type: core.EvRunStateChanged, Payload: json.RawMessage(`[1]`)}}); err != nil {
			t.Fatal(err)
		}
		if held {
			if _, err := s.ClaimRun(ctx, core.DefaultTenant, run, "dead", 50*time.Millisecond); err != nil {
				t.Fatal(err)
			}
		}
		if err := o.Cancel(ctx, core.DefaultTenant, run, core.DefaultPrincipal, "x"); err != nil {
			t.Fatal(err)
		}
		go o.Serve(ctx)
		status(t, s, run, core.RunCanceled, 5*time.Second)
	}
}

func TestRunResumedByAnOlderVersionKeepsItsTime(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := asker(t, s, "a", newEffects())
	sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	wf, _ := json.Marshal(does("hi"))
	run, _ := s.CreateRun(ctx, store.Run{TenantID: core.DefaultTenant, SessionID: sid, Status: core.RunRunning, Workflow: wf,
		Limits: core.Limits{MaxRuntime: time.Hour}.Defaults(), Usage: core.Usage{Runtime: 2 * time.Hour}})
	if _, err := s.Append(ctx, []core.Event{{TenantID: core.DefaultTenant, SessionID: sid, RunID: run, Type: core.EvRunStateChanged, Payload: json.RawMessage(`{"status":"queued","reason":"resumed"}`)}}); err != nil {
		t.Fatal(err)
	}
	recoverOne(ctx, t, o)
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil {
		t.Fatalf("%+v %v", res, err)
	}
}

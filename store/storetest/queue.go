package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/store"
)

type queue struct {
	*testing.T
	store.Store
	sessions map[core.TenantID]core.SessionID
}

func (q queue) add(tenant core.TenantID, workflow string, status core.RunStatus) core.RunID {
	q.Helper()
	ctx := context.Background()
	if q.sessions[tenant] == "" {
		sid, err := q.CreateSession(ctx, store.Session{TenantID: tenant, CreatedBy: core.DefaultPrincipal})
		if err != nil {
			q.Fatal(err)
		}
		q.sessions[tenant] = sid
	}
	wf, _ := json.Marshal(map[string]string{"name": workflow})
	id, err := q.CreateRun(ctx, store.Run{TenantID: tenant, SessionID: q.sessions[tenant], Status: status, Workflow: wf})
	if err != nil {
		q.Fatal(err)
	}
	return id
}

// next has w claim until nothing is left for it, and checks that it got want.
func (q queue) next(w store.Worker, want ...core.RunID) []store.Claim {
	q.Helper()
	if w.Lease == 0 {
		w.Lease = time.Minute
	}
	var claims []store.Claim
	for i := 0; ; i++ {
		c, err := q.NextRun(context.Background(), w)
		if errors.Is(err, core.ErrNotFound) && i == len(want) {
			return claims
		}
		if err != nil || i >= len(want) || c.RunID != want[i] {
			q.Fatalf("claim %d of %s: %+v %v, want %v", i, w.Owner, c, err, want)
		}
		claims, w.Executing = append(claims, c), append(w.Executing, c.RunID)
	}
}

func (q queue) release(c store.Claim, u store.RunUpdate) error {
	u.Release = true
	_, err := q.Commit(context.Background(), store.Change{TenantID: c.TenantID, RunID: c.RunID, Token: c.Token, Run: u})
	return err
}

func (q queue) approval(run core.RunID) core.ApprovalID {
	q.Helper()
	id, err := q.CreateApproval(context.Background(), store.Approval{TenantID: core.DefaultTenant, RunID: run})
	if err != nil {
		q.Fatal(err)
	}
	return id
}

// Queue checks that a store hands out its unfinished runs in a fair order,
// each to one process, within caps, and no sooner than they are to be woken.
func Queue(t *testing.T, open func() store.Store) {
	t.Helper()
	ctx := context.Background()
	other := core.TenantID(core.NewID())
	test := func(name string, f func(q queue)) {
		t.Run(name, func(t *testing.T) {
			f(queue{t, open(), map[core.TenantID]core.SessionID{}})
		})
	}

	test("order", func(q queue) {
		first := q.add(core.DefaultTenant, "", core.RunQueued)
		second := q.add(core.DefaultTenant, "", core.RunQueued)
		running := q.add(core.DefaultTenant, "", core.RunRunning)
		theirs := q.add(other, "", core.RunAwaitingApproval)
		for _, s := range []core.RunStatus{core.RunPaused, core.RunSucceeded, core.RunFailed, core.RunCanceled, core.RunTimedOut} {
			q.add(core.DefaultTenant, "", s)
		}
		if n, err := q.WaitingRuns(ctx); n != 2 || err != nil {
			q.Fatalf("%d runs waiting: %v", n, err)
		}
		q.next(store.Worker{Owner: "a"}, first, theirs, second, running)
		if n, err := q.WaitingRuns(ctx); n != 0 || err != nil {
			q.Fatalf("%d runs waiting after all were claimed: %v", n, err)
		}
		q.next(store.Worker{Owner: "b"})
	})

	test("caps", func(q queue) {
		var mine, named [3]core.RunID
		for i := range mine {
			mine[i] = q.add(core.DefaultTenant, "", core.RunQueued)
		}
		claims := q.next(store.Worker{Owner: "a", PerTenant: 2}, mine[0], mine[1])
		q.next(store.Worker{Owner: "b", PerTenant: 2})
		if err := q.release(claims[0], store.RunUpdate{Status: core.RunSucceeded}); err != nil {
			q.Fatal(err)
		}
		q.next(store.Worker{Owner: "b", PerTenant: 2}, mine[2])
		for i := range named {
			named[i] = q.add(other, "w", core.RunQueued)
		}
		unnamed := q.add(other, "", core.RunQueued)
		unnamed2 := q.add(other, "", core.RunQueued)
		a := store.Worker{Owner: "a", Executing: []core.RunID{mine[1]}, PerWorkflow: 1}
		a.Executing = append(a.Executing, q.next(a, named[0], unnamed, unnamed2)[0].RunID)
		same := q.add(core.DefaultTenant, "w", core.RunQueued)
		q.next(store.Worker{Owner: "c", PerWorkflow: 1}, same)
	})

	test("caps after a restart", func(q queue) {
		first, second := q.add(core.DefaultTenant, "", core.RunQueued), q.add(core.DefaultTenant, "", core.RunQueued)
		q.next(store.Worker{Owner: "a", PerTenant: 1}, first)
		q.next(store.Worker{Owner: "a", PerTenant: 1}, first)
		q.next(store.Worker{Owner: "a", PerTenant: 2, Executing: []core.RunID{first}}, second)
	})

	test("NUL character", func(q queue) {
		q.add(core.DefaultTenant, "w\x00", core.RunQueued)
		theirs := q.add(other, "w", core.RunQueued)
		if _, err := q.NextRun(ctx, store.Worker{Owner: "a", Lease: time.Minute}); err != nil {
			q.Fatal(err)
		}
		q.next(store.Worker{Owner: "b"}, theirs)
	})

	test("turns", func(q queue) {
		create := func(tenant core.TenantID) core.RunID {
			id, err := q.CreateRun(ctx, store.Run{TenantID: tenant, SessionID: q.sessions[tenant], Status: core.RunQueued, InTurn: true})
			if err != nil {
				q.Fatal(err)
			}
			return id
		}
		q.add(core.DefaultTenant, "", core.RunPaused)
		first := q.add(core.DefaultTenant, "", core.RunQueued)
		second, third := create(core.DefaultTenant), create(core.DefaultTenant)
		beside := q.add(core.DefaultTenant, "", core.RunQueued)
		q.add(other, "", core.RunSucceeded)
		theirs := create(other)
		b := store.Worker{Owner: "b"}
		if n, err := q.WaitingRuns(ctx); n != 3 || err != nil { // not second and third
			q.Fatalf("%d runs wait for a process: %v", n, err)
		}
		claims := q.next(store.Worker{Owner: "a"}, first, theirs, beside)
		if r, err := q.GetRun(ctx, core.DefaultTenant, second); err != nil || !r.InTurn {
			q.Fatalf("%+v %v", r, err)
		}
		if err := q.release(claims[0], store.RunUpdate{Status: core.RunSucceeded}); err != nil {
			q.Fatal(err)
		}
		q.next(b) // beside is claimed
		if err := q.release(claims[2], store.RunUpdate{Status: core.RunRunning, WakeAt: store.Never}); err != nil {
			q.Fatal(err)
		}
		q.next(b) // beside has begun
		if _, err := q.Commit(ctx, store.Change{TenantID: core.DefaultTenant, RunID: beside, Run: store.RunUpdate{Status: core.RunFailed}}); err != nil {
			q.Fatal(err)
		}
		claim := q.next(b, second)[0]
		if err := q.release(claim, store.RunUpdate{Status: core.RunRunning}); err != nil {
			q.Fatal(err)
		}
		later := q.add(core.DefaultTenant, "", core.RunRunning)
		claims = q.next(b, second, later) // it goes on, whatever else began
		for _, c := range claims {
			if err := q.release(c, store.RunUpdate{Status: core.RunSucceeded}); err != nil {
				q.Fatal(err)
			}
		}
		q.next(b, third)
	})

	test("turns by the time queued", func(q queue) {
		q.add(core.DefaultTenant, "", core.RunSucceeded)
		low, high := core.RunID(core.NewID()), core.RunID(core.NewID())
		at := time.Now().Add(-time.Minute)
		for _, r := range []store.Run{{ID: low, QueuedAt: at.Add(time.Second)}, {ID: high, QueuedAt: at}} {
			r.TenantID, r.SessionID, r.Status, r.InTurn = core.DefaultTenant, q.sessions[core.DefaultTenant], core.RunQueued, true
			if _, err := q.CreateRun(ctx, r); err != nil {
				q.Fatal(err)
			}
		}
		claim := q.next(store.Worker{Owner: "a"}, high)[0]
		if err := q.release(claim, store.RunUpdate{Status: core.RunSucceeded}); err != nil {
			q.Fatal(err)
		}
		q.next(store.Worker{Owner: "a"}, low)
	})

	test("only when idle", func(q queue) {
		q.add(core.DefaultTenant, "", core.RunPaused)
		start := func() (core.RunID, error) {
			run := store.Run{ID: core.RunID(core.NewID()), TenantID: core.DefaultTenant, SessionID: q.sessions[core.DefaultTenant], Status: core.RunQueued}
			_, err := q.Commit(ctx, store.Change{TenantID: core.DefaultTenant, RunID: run.ID, Create: &run, WhenIdle: true})
			return run.ID, err
		}
		for range 5 {
			var wg sync.WaitGroup
			started := make(chan core.RunID, 8)
			for range 8 {
				wg.Go(func() {
					if id, err := start(); err == nil {
						started <- id
					} else if !errors.Is(err, core.ErrConflict) {
						q.Error(err)
					}
				})
			}
			wg.Wait()
			if len(started) != 1 {
				q.Fatalf("%d runs started in one session", len(started))
			}
			if _, err := q.Commit(ctx, store.Change{TenantID: core.DefaultTenant, RunID: <-started, Run: store.RunUpdate{Status: core.RunSucceeded}}); err != nil {
				q.Fatal(err)
			}
		}
	})

	test("left behind", func(q queue) {
		run := q.add(core.DefaultTenant, "", core.RunQueued)
		q.next(store.Worker{Owner: "a"}, run)
		q.next(store.Worker{Owner: "b"})
		q.next(store.Worker{Owner: "a", Lease: 20 * time.Millisecond}, run) // a was restarted
		time.Sleep(50 * time.Millisecond)
		q.next(store.Worker{Owner: "b"}, run)
	})

	test("wake", func(q queue) {
		run := q.add(core.DefaultTenant, "", core.RunQueued)
		wake, stop := q.WatchRuns()
		defer stop()
		drain := func() {
			for {
				select {
				case <-wake:
				case <-time.After(50 * time.Millisecond):
					return
				}
			}
		}
		woken := func(why string) {
			q.Helper()
			select {
			case <-wake:
			case <-time.After(3 * time.Second):
				q.Fatalf("%s woke nobody", why)
			}
		}
		a := store.Worker{Owner: "a"}
		claim := q.next(a, run)[0]
		first, second := q.approval(run), q.approval(run)
		until := store.RunUpdate{WakeAt: store.Never, WhileOpen: []core.ApprovalID{first, second}}
		if err := q.release(claim, until); err != nil {
			q.Fatal(err)
		}
		q.next(a)
		drain()
		if err := q.ResolveApproval(ctx, core.DefaultTenant, first, "approved", "", nil); err != nil {
			q.Fatal(err)
		}
		woken("an answer")
		claim = q.next(a, run)[0]
		if err := q.release(claim, until); !errors.Is(err, core.ErrConflict) {
			q.Fatalf("released to wait for an approval that is resolved: %v", err)
		}
		if _, err := q.RenewClaim(ctx, run, claim.Token, time.Minute); err != nil {
			q.Fatalf("the refused release ended the claim: %v", err)
		}
		if err := q.release(claim, store.RunUpdate{WakeAt: store.Never}); err != nil {
			q.Fatal(err)
		}
		drain()
		if err := q.RequestCancel(ctx, core.DefaultTenant, run); err != nil {
			q.Fatal(err)
		}
		woken("a cancel request")
		claim = q.next(a, run)[0]
		if err := q.release(claim, store.RunUpdate{WakeAt: store.Never, WhileOpen: []core.ApprovalID{second}}); !errors.Is(err, core.ErrConflict) {
			q.Fatalf("released to wait for a person although it is to be canceled: %v", err)
		}
		if err := q.release(claim, store.RunUpdate{WakeAt: time.Now().Add(100 * time.Millisecond)}); err != nil {
			q.Fatal(err)
		}
		q.next(a)
		time.Sleep(150 * time.Millisecond)
		claim = q.next(a, run)[0]
		drain()
		if err := q.release(claim, store.RunUpdate{}); err != nil {
			q.Fatal(err)
		}
		woken("a release")
		q.next(a, run)
		q.add(core.DefaultTenant, "", core.RunQueued)
		woken("a new run")
	})

	test("answer while parking", func(q queue) {
		for i := range 60 {
			run := q.add(core.DefaultTenant, "", core.RunQueued)
			claim, err := q.ClaimRun(ctx, core.DefaultTenant, run, "a", time.Minute)
			if err != nil {
				q.Fatal(err)
			}
			id := q.approval(run)
			var parked error
			var wg sync.WaitGroup
			wg.Go(func() {
				parked = q.release(claim, store.RunUpdate{WakeAt: store.Never, WhileOpen: []core.ApprovalID{id}})
			})
			wg.Go(func() {
				time.Sleep(time.Duration(i%6) * 200 * time.Microsecond)
				if err := q.ResolveApproval(ctx, core.DefaultTenant, id, "approved", "", nil); err != nil {
					q.Error(err)
				}
			})
			wg.Wait()
			if parked == nil {
				claim = q.next(store.Worker{Owner: "a"}, run)[0]
			} else if !errors.Is(parked, core.ErrConflict) {
				q.Fatal(parked)
			}
			if err := q.release(claim, store.RunUpdate{Status: core.RunSucceeded}); err != nil {
				q.Fatal(err)
			}
		}
	})

	test("processes choosing at once", func(q queue) {
		for range 12 {
			q.add(core.DefaultTenant, "", core.RunQueued)
		}
		var mu sync.Mutex
		claimed := map[core.RunID]string{}
		var wg sync.WaitGroup
		for _, owner := range []string{"a", "b", "c", "d"} {
			wg.Go(func() {
				w := store.Worker{Owner: owner, Lease: time.Minute, PerTenant: 9}
				for {
					c, err := q.NextRun(ctx, w)
					if errors.Is(err, core.ErrNotFound) {
						return
					}
					if err != nil {
						q.Error(err)
						return
					}
					w.Executing = append(w.Executing, c.RunID)
					mu.Lock()
					if by, twice := claimed[c.RunID]; twice {
						q.Errorf("%s and %s both claimed run %s", by, owner, c.RunID)
					}
					claimed[c.RunID] = owner
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		if len(claimed) != 9 {
			q.Fatalf("%d runs execute at once, cap 9", len(claimed))
		}
	})
}

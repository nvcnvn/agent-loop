package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/store"
)

// keepLease renews the run's lease every third of Lease until stopped. It
// stops the run when another process took it, or when no renewal succeeded
// for a whole Lease, since another process may take it then; and it cancels
// the run when its cancellation was asked for elsewhere.
func (o *Orchestrator) keepLease(runID core.RunID, st *runState) (stop func()) {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		every := max(o.Lease/3, time.Millisecond)
		t := time.NewTicker(every)
		defer t.Stop()
		renewed := time.Now()
		for {
			select {
			case <-done:
				return
			case <-t.C:
			}
			attempt := time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), every)
			cancelRequested, err := o.Store.RenewClaim(ctx, runID, st.token, o.Lease)
			cancel()
			switch {
			case errors.Is(err, store.ErrClaimLost):
				st.cancel(err)
				return
			case err != nil:
				o.logErr(context.Background(), "renew run lease", err, "run_id", runID)
				if time.Since(renewed) >= o.Lease {
					st.cancel(fmt.Errorf("%w: no renewal for %s: %w", store.ErrClaimLost, o.Lease, err))
					return
				}
			default:
				renewed = attempt
				if cancelRequested {
					st.cancel(nil)
				}
			}
		}
	})
	return func() {
		close(done)
		wg.Wait()
	}
}

// interrupted reports whether ctx, of the run, ended because this process stops
// executing the run, which another execution then continues, rather than the run
// ending. It asks the run's context, as one below may end before it gets the cause.
func (st *runState) interrupted(ctx context.Context) bool {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(st.ctx.Err(), context.DeadlineExceeded) {
		return false
	}
	return stopsHere(st.ctx)
}

// stopsHere reports whether ctx was ended to stop executing its run in this process.
func stopsHere(ctx context.Context) bool {
	cause := context.Cause(ctx)
	return errors.Is(cause, errShutdown) || errors.Is(cause, errParked) || errors.Is(cause, store.ErrClaimLost) || errors.Is(cause, errStore)
}

// writeTimeout bounds what a claim waits for: when the store takes longer than a Lease, another process may have the run.
func (o *Orchestrator) writeTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, max(o.Lease, time.Second))
}

// commitAnyway stores c even when whoever asks goes away meanwhile, so that its
// error says that nothing was stored, unless the store cannot tell.
func (o *Orchestrator) commitAnyway(ctx context.Context, c store.Change) ([]core.Event, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := o.writeTimeout(context.WithoutCancel(ctx))
	defer cancel()
	return o.Store.Commit(ctx, c)
}

// giveUp releases a run this process claimed and cannot execute. Unless that
// is for a shutdown, no process tries again until a Lease passed.
func (o *Orchestrator) giveUp(ctx context.Context, claim store.Claim) {
	update := store.RunUpdate{Release: true}
	stopping := errors.Is(context.Cause(ctx), errShutdown)
	if !stopping {
		update.WakeAt = time.Now().Add(o.Lease)
	}
	ctx, cancel := o.writeTimeout(context.WithoutCancel(ctx))
	defer cancel()
	_, err := o.Store.Commit(ctx, store.Change{TenantID: claim.TenantID, RunID: claim.RunID, Token: claim.Token, Run: update})
	if !errors.Is(err, store.ErrClaimLost) {
		o.logErr(ctx, "release run", err, "run_id", claim.RunID)
	}
	if stopping {
		return
	}
	if err != nil && !errors.Is(err, store.ErrClaimLost) { // the store may still say that the run is this process's, to be taken back at once
		o.mu.Lock()
		o.unreleased[claim.RunID] = true
		o.mu.Unlock()
	}
	time.AfterFunc(o.Lease, func() {
		o.mu.Lock()
		delete(o.unreleased, claim.RunID)
		o.mu.Unlock()
		o.claimMore()
	})
}

var orchestrators atomic.Int64

func defaultOwner() string {
	owner := fmt.Sprintf("%s/%d", hostname(), os.Getpid())
	if n := orchestrators.Add(1); n > 1 {
		owner = fmt.Sprintf("%s/%d", owner, n)
	}
	return owner
}

func hostname() string {
	name, err := os.Hostname()
	if err != nil {
		return "agent-loop"
	}
	return name
}

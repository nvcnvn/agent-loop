package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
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
	cause := context.Cause(st.ctx)
	return errors.Is(cause, errShutdown) || errors.Is(cause, store.ErrClaimLost) || errors.Is(cause, errStore)
}

// giveUp releases a run this process claimed and does not execute after all.
func (o *Orchestrator) giveUp(ctx context.Context, tenant core.TenantID, runID core.RunID, token int64) {
	_, err := o.Store.Commit(context.WithoutCancel(ctx), store.Change{TenantID: tenant, RunID: runID, Token: token, Run: store.RunUpdate{Release: true}})
	if !errors.Is(err, store.ErrClaimLost) {
		o.logErr(ctx, "release run", err, "run_id", runID)
	}
}

func hostname() string {
	name, err := os.Hostname()
	if err != nil {
		return "agent-loop"
	}
	return name
}

package runtime

import (
	"context"
	"os"
	"sync"
	"time"

	"github.com/nvcnvn/agent-loop/core"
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
			held, err := o.Store.RenewLeases(ctx, o.Owner, []core.RunID{runID}, o.Lease)
			cancel()
			if err != nil {
				o.logErr(context.Background(), "renew run lease", err, "run_id", runID)
				if time.Since(renewed) >= o.Lease {
					st.cancel(errLeaseLost)
					return
				}
				continue
			}
			renewed = attempt
			switch cancelRequested, ok := held[runID]; {
			case !ok:
				st.cancel(errLeaseLost)
				return
			case cancelRequested:
				st.cancel(nil)
			}
		}
	})
	return func() {
		close(done)
		wg.Wait()
	}
}

// stillLeased stops renewing the run's lease and reports whether this process
// still holds it, checking the store once more so a run taken over since the
// last renewal writes no final status. Writes before that are not fenced.
func (o *Orchestrator) stillLeased(runID core.RunID, stopLease func(), lost func() bool) bool {
	stopLease()
	if lost() {
		return false
	}
	held, err := o.Store.RenewLeases(context.Background(), o.Owner, []core.RunID{runID}, o.Lease)
	if err != nil {
		o.logErr(context.Background(), "renew run lease", err, "run_id", runID)
		return true
	}
	_, ok := held[runID]
	return ok
}

func hostname() string {
	name, err := os.Hostname()
	if err != nil {
		return "agent-loop"
	}
	return name
}

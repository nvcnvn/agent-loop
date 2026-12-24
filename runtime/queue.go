package runtime

import (
	"context"
	"errors"
	"fmt"

	"github.com/nvcnvn/agent-loop/core"
)

// admit reserves room for one more executing or queued run, or returns
// core.ErrOverloaded when the queue is full (unless force) or the
// orchestrator is shutting down. release gives the room back.
func (o *Orchestrator) admit(force bool) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closing {
		return fmt.Errorf("%w: shutting down", core.ErrOverloaded)
	}
	if o.slots == nil && o.MaxActiveRuns > 0 {
		o.slots = make(chan struct{}, o.MaxActiveRuns)
		o.capacity = o.MaxActiveRuns + o.MaxQueuedRuns
	}
	if !force && o.slots != nil && o.inflight >= o.capacity {
		return fmt.Errorf("%w: %d runs executing or queued", core.ErrOverloaded, o.capacity)
	}
	o.inflight++
	o.admitted.Add(1)
	return nil
}

func (o *Orchestrator) release() {
	o.mu.Lock()
	o.inflight--
	o.mu.Unlock()
	o.admitted.Done()
}

// errShutdown is the cancellation cause of runs that Shutdown checkpoints,
// and errLeaseLost of runs another process took over.
var (
	errShutdown  = errors.New("orchestrator shutting down")
	errLeaseLost = errors.New("run lease taken by another process")
)

// Shutdown stops admitting runs and waits for admitted ones to finish. When
// ctx ends first, it stops the remaining runs without recording a terminal
// status, so Recover resumes them in the next process, and returns ctx.Err().
// Wait on such a run returns core.ErrNotFound. It needs an orchestrator made
// by NewOrchestrator.
func (o *Orchestrator) Shutdown(ctx context.Context) error {
	o.mu.Lock()
	o.closing = true
	o.mu.Unlock()
	drained := make(chan struct{})
	go func() {
		o.admitted.Wait()
		close(drained)
	}()
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
	}
	o.stopRuns(errShutdown)
	<-drained
	return ctx.Err()
}

// queueAndExecute waits for the run's tenant, workflow and global slots, then
// executes the run.
func (o *Orchestrator) queueAndExecute(ctx context.Context, runID core.RunID, in StartRunInput, st *runState) {
	defer o.release()
	stopLease := o.keepLease(runID, st)
	o.queued.Add(1)
	releaseSlots, err := o.acquireRunSlots(ctx, in)
	o.queued.Add(-1)
	if err == nil {
		defer releaseSlots()
	}
	o.executing.Add(1)
	defer o.executing.Add(-1)
	o.execute(ctx, runID, in, st, stopLease)
}

// acquireRunSlots takes the tenant and workflow slots before the global one,
// so a run blocked on its own tenant or workflow does not hold a global slot.
func (o *Orchestrator) acquireRunSlots(ctx context.Context, in StartRunInput) (func(), error) {
	var releases []func()
	releaseAll := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	keys := []struct {
		key   string
		limit int
	}{{"tenant:" + string(in.TenantID), o.Concurrency.PerTenant}}
	if in.Workflow.Name != "" {
		keys = append(keys, struct {
			key   string
			limit int
		}{"workflow:" + string(in.TenantID) + "/" + in.Workflow.Name, o.Concurrency.PerWorkflow})
	}
	for _, k := range keys {
		release, err := o.sems.Acquire(ctx, k.key, k.limit)
		if err != nil {
			releaseAll()
			return nil, err
		}
		releases = append(releases, release)
	}
	if o.slots != nil {
		select {
		case o.slots <- struct{}{}:
			releases = append(releases, func() { <-o.slots })
		case <-ctx.Done():
			releaseAll()
			return nil, ctx.Err()
		}
	}
	return releaseAll, nil
}

// QueuedRuns returns how many runs are waiting for a slot.
func (o *Orchestrator) QueuedRuns() int { return int(o.queued.Load()) }

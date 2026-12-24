package runtime

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/store"
)

// takeSlot reserves room to execute one more run, unless there is none or the orchestrator is shutting down.
func (o *Orchestrator) takeSlot() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closing || o.MaxActiveRuns > 0 && o.inflight >= o.MaxActiveRuns {
		return false
	}
	o.inflight++
	o.admitted.Add(1)
	return true
}

func (o *Orchestrator) freeSlot() {
	o.mu.Lock()
	o.inflight--
	o.mu.Unlock()
	o.admitted.Done()
}

// claiming keeps the room this process has from changing, by claims or by runs
// it adds to the queue, until released.
func (o *Orchestrator) claiming(ctx context.Context) (release func(), err error) {
	return o.sems.Acquire(ctx, "claiming", 1)
}

// enqueue stores change, which adds a run to the queue, and claims what this
// process has room for. With no room and a full queue it returns core.ErrOverloaded.
func (o *Orchestrator) enqueue(ctx context.Context, change store.Change) ([]core.Event, error) {
	events, err := o.addToQueue(ctx, change)
	if err != nil {
		return nil, err
	}
	select {
	case <-o.claimMore():
	case <-ctx.Done(): // the run is stored, so whoever claims it, it is started
	}
	return events, nil
}

func (o *Orchestrator) addToQueue(ctx context.Context, change store.Change) ([]core.Event, error) {
	release, err := o.claiming(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	o.mu.Lock()
	closing, room := o.closing, o.MaxQueuedRuns+o.MaxActiveRuns-o.inflight
	o.mu.Unlock()
	if closing {
		return nil, fmt.Errorf("%w: shutting down", core.ErrOverloaded)
	}
	if o.MaxActiveRuns > 0 {
		waiting, err := o.Store.WaitingRuns(ctx)
		if err != nil {
			return nil, err
		}
		if waiting >= room {
			return nil, fmt.Errorf("%w: %d runs queued", core.ErrOverloaded, waiting)
		}
	}
	return o.commitAnyway(ctx, change)
}

// claimed is a run this process claimed from the queue.
type claimed struct {
	begun chan struct{} // closed once the run executes, or err or ended says why it does not
	err   error
	ended bool // it got its final status without being executed
}

// claimRuns claims runs from the queue while this process has room, and starts them.
func (o *Orchestrator) claimRuns(ctx context.Context) ([]*claimed, error) {
	release, err := o.claiming(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	var out []*claimed
	for o.takeSlot() {
		o.mu.Lock()
		w := store.Worker{Owner: o.Owner, Lease: o.Lease, PerTenant: o.Concurrency.PerTenant, PerWorkflow: o.Concurrency.PerWorkflow}
		for id := range o.runs {
			w.Executing = append(w.Executing, id)
		}
		for id := range o.unreleased {
			w.Executing = append(w.Executing, id)
		}
		o.mu.Unlock()
		asking, cancel := o.writeTimeout(ctx)
		claim, err := o.Store.NextRun(asking, w)
		cancel()
		if err != nil {
			o.freeSlot()
			if errors.Is(err, core.ErrNotFound) {
				err = nil
			}
			return out, err
		}
		c := &claimed{begun: make(chan struct{})}
		out = append(out, c)
		runCtx, st := o.register(claim)
		go o.executeClaimed(runCtx, claim, st, c)
	}
	return out, nil
}

// executeClaimed executes a run this process claimed until it ends, parks or is handed over.
func (o *Orchestrator) executeClaimed(ctx context.Context, claim store.Claim, st *runState, c *claimed) {
	defer close(st.done) // last, so a run Wait has seen the end of holds no slot
	defer o.claimMore()
	defer o.freeSlot()
	stopLease := o.keepLease(claim.RunID, st)
	loading, cancel := o.writeTimeout(context.WithoutCancel(ctx)) // a canceled run is loaded too, to end it
	in, err := o.begin(loading, claim, st)
	cancel()
	c.err, c.ended = err, err == nil && in == nil
	if err != nil || in == nil {
		stopLease()
		if err != nil {
			o.logErr(ctx, "resume run", err, "run_id", claim.RunID)
			o.Budget.Forget(claim.RunID)
			o.giveUp(ctx, claim)
		}
		st.stopped = err
		o.unregister(claim.RunID)
		close(c.begun)
		return
	}
	close(c.begun)
	o.execute(ctx, claim.RunID, *in, st, stopLease)
}

// claimMore claims runs in the background, after one was added or this process
// got room for one, and returns a channel that is closed when it is done.
func (o *Orchestrator) claimMore() <-chan struct{} {
	done := make(chan struct{})
	if o.replay != nil {
		close(done)
		return done
	}
	go func() {
		defer close(done)
		if _, err := o.claimRuns(o.base); o.base.Err() == nil {
			o.logErr(o.base, "claim runs", err)
		}
	}()
	return done
}

// Recover claims the runs that wait for a process, up to MaxActiveRuns, and
// returns how many of them execute here now.
func (o *Orchestrator) Recover(ctx context.Context) (int, error) {
	runs, err := o.claimRuns(ctx)
	errs := []error{err}
	n := 0
	for _, c := range runs {
		<-c.begun
		if errs = append(errs, c.err); c.err == nil && !c.ended {
			n++
		}
	}
	return n, errors.Join(errs...)
}

// Serve executes waiting runs until ctx ends: those other processes started,
// those a dead process left, and those a person or the time has woken.
func (o *Orchestrator) Serve(ctx context.Context) {
	o.mu.Lock()
	o.serving++
	o.mu.Unlock()
	defer func() {
		o.mu.Lock()
		o.serving--
		o.mu.Unlock()
	}()
	wake, stop := o.Store.WatchRuns()
	defer stop()
	t := time.NewTicker(max(o.Lease/3, time.Millisecond))
	defer t.Stop()
	for {
		if _, err := o.claimRuns(ctx); ctx.Err() == nil {
			o.logErr(ctx, "claim runs", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-t.C:
		}
	}
}

// Causes of the end of a run's context when another execution goes on with the run.
var (
	errShutdown = errors.New("orchestrator shutting down")
	errParked   = errors.New("waiting for a person")
)

// Shutdown stops claiming runs and hands over the ones executing here, each
// once its current model and tool calls are stored. When ctx ends first, it
// cuts those calls off and returns ctx.Err() as soon as the store answered, or
// a Lease passed. Other processes, or the next one, go on with the runs. It needs an orchestrator made by NewOrchestrator.
func (o *Orchestrator) Shutdown(ctx context.Context) error {
	o.mu.Lock()
	o.closing = true
	for _, st := range o.runs {
		if _, idle := st.clock.stopped(); idle {
			st.cancel(errShutdown)
		}
	}
	o.mu.Unlock()
	drained := make(chan struct{})
	go func() {
		o.admitted.Wait()
		close(drained)
	}()
	select {
	case <-drained:
		o.stopRuns(errShutdown) // ends the Serve that parking a run started
		return nil
	case <-ctx.Done():
	}
	o.stopRuns(errShutdown)
	<-drained
	return ctx.Err()
}

// betweenSteps holds a task between its model and tool calls once the
// orchestrator shuts down: the run is handed over when all its tasks are held.
func (o *Orchestrator) betweenSteps(ctx context.Context, run core.RunID) error {
	o.mu.Lock()
	st, closing := o.runs[run], o.closing
	o.mu.Unlock()
	if st == nil || !closing {
		return ctx.Err()
	}
	st.clock.waiting(func() { <-ctx.Done() })
	return ctx.Err()
}

// clockStopped runs when everything the run does waits, until it is parked or goes on.
func (o *Orchestrator) clockStopped(run core.RunID, st *runState, stop int) {
	for {
		o.mu.Lock()
		closing := o.closing
		o.mu.Unlock()
		if !closing {
			if o.ParkAfter <= 0 {
				return
			}
			time.Sleep(o.ParkAfter)
		}
		if now, stopped := st.clock.stopped(); !stopped || now != stop {
			return
		}
		if closing {
			st.cancel(errShutdown)
			return
		}
		if !o.park(run, st) {
			return
		}
	}
}

// park gives up a run that only waits for people. Resolving one of its
// approvals, or the expiry of one, puts it back in the queue. It reports
// whether to try again later, as the store failed or something just changed.
func (o *Orchestrator) park(run core.RunID, st *runState) (again bool) {
	st.asking.Lock()
	defer st.asking.Unlock()
	if len(st.open) == 0 || st.ctx.Err() != nil {
		return false
	}
	update := store.RunUpdate{Release: true, WakeAt: store.Never}
	for id, expires := range st.open {
		update.WhileOpen = append(update.WhileOpen, id)
		if !expires.IsZero() && expires.Before(update.WakeAt) {
			update.WakeAt = expires
		}
	}
	usage := o.Budget.Snapshot(run)
	usage.Runtime += st.clock.now()
	update.Usage = &usage
	ctx, cancel := o.writeTimeout(context.Background())
	defer cancel()
	st.writing.Lock()
	defer st.writing.Unlock()
	if st.failed != nil {
		return false
	}
	_, err := o.Store.Commit(ctx, store.Change{TenantID: st.tenant, RunID: run, Token: st.token, Run: update})
	switch {
	case err == nil:
		st.failed = errParked
		st.cancel(errParked)
		o.mu.Lock()
		if o.serving == 0 { // or no process might notice the answer
			go o.Serve(o.base)
		}
		o.mu.Unlock()
	case !errors.Is(err, core.ErrConflict):
		o.logErr(ctx, "park run", err, "run_id", run)
	}
	return err != nil && !errors.Is(err, store.ErrClaimLost)
}

// QueuedRuns returns how many queued runs no process has claimed.
func (o *Orchestrator) QueuedRuns() int {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	n, err := o.Store.WaitingRuns(ctx)
	o.logErr(ctx, "count queued runs", err)
	return n
}

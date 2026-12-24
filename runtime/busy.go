package runtime

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/store"
)

// OnActive is what starting a run does when another one of the session is unfinished and not paused.
type OnActive string

// The choices of OnActive.
const (
	OnActiveParallel  OnActive = "parallel"  // both run at once, and neither sees what the other does
	OnActiveEnqueue   OnActive = "enqueue"   // the new run begins when the others have ended
	OnActiveReject    OnActive = "reject"    // the start fails with core.ErrConflict
	OnActiveInterrupt OnActive = "interrupt" // the others are canceled, and then the new run begins
)

// checkOnActive refuses a choice there is not, and a start that is to be rejected.
func (o *Orchestrator) checkOnActive(ctx context.Context, in StartRunInput) error {
	switch in.OnActive {
	case "", OnActiveParallel, OnActiveEnqueue, OnActiveInterrupt:
		return nil
	case OnActiveReject:
	default:
		return fmt.Errorf("%w: unknown on_active %q", core.ErrInvalid, in.OnActive)
	}
	runs, err := o.Store.ListRuns(ctx, in.TenantID, in.SessionID)
	if err != nil {
		return err
	}
	for _, r := range runs {
		if r.Active() {
			return fmt.Errorf("run %s of the session is %s: %w", r.ID, r.Status, core.ErrConflict)
		}
	}
	return nil
}

// interrupt cancels the active runs of the session that run would wait for, so that its turn comes.
func (o *Orchestrator) interrupt(ctx context.Context, run store.Run) {
	ctx = context.WithoutCancel(ctx) // whoever started the run may not wait for this
	runs, err := o.Store.ListRuns(ctx, run.TenantID, run.SessionID)
	o.logErr(ctx, "interrupt the session's other runs", err, "run_id", run.ID)
	i := slices.IndexFunc(runs, func(r store.Run) bool { return r.ID == run.ID })
	if i < 0 || runs[i].Status != core.RunQueued { // its turn has come, so what goes on now is newer
		return
	}
	run = runs[i]
	for _, r := range runs {
		behind := r.Status == core.RunQueued && cmp.Or(r.QueuedAt.Compare(run.QueuedAt), cmp.Compare(r.ID, run.ID)) >= 0
		if !r.Active() || behind || r.ID == run.ID {
			continue
		}
		if err := o.Cancel(ctx, run.TenantID, r.ID, run.StartedBy, "interrupted by run "+string(run.ID)); !errors.Is(err, core.ErrConflict) {
			o.logErr(ctx, "interrupt a run", err, "run_id", r.ID)
		}
	}
}

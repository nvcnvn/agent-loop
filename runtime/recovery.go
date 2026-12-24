package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/store"
)

// Resume continues the tenant's unfinished, failed or timed-out run that no live process executes; by is who asked.
func (o *Orchestrator) Resume(ctx context.Context, tenant core.TenantID, runID core.RunID, by core.PrincipalID) error {
	return o.resume(ctx, tenant, runID, by, false)
}

// Recover resumes every unfinished run no live process holds and returns how many it resumed.
func (o *Orchestrator) Recover(ctx context.Context) (int, error) {
	runs, err := o.Store.ListUnfinishedRuns(ctx)
	if len(runs) == 0 && err != nil {
		return 0, err
	}
	errs := []error{err}
	resumed := 0
	for _, run := range runs {
		if run.Status == core.RunPaused {
			continue
		}
		if err := o.resume(ctx, run.TenantID, run.ID, core.SystemPrincipal, true); errors.Is(err, core.ErrConflict) {
			continue
		} else if err != nil {
			errs = append(errs, fmt.Errorf("run %s: %w", run.ID, err))
			continue
		}
		resumed++
	}
	return resumed, errors.Join(errs...)
}

// maxStalls is how many processes in a row may stop executing a run, without
// handing it over or storing the result of one step, before it fails.
const maxStalls = 5

func (o *Orchestrator) resume(ctx context.Context, tenant core.TenantID, runID core.RunID, by core.PrincipalID, force bool) error {
	runCtx, st, err := o.claim(runID, tenant)
	if err != nil {
		return err
	}
	started := false
	defer func() {
		if !started {
			o.unclaim(runID, st)
		}
	}()
	// Read only after claiming, so a run that just finished here is seen as terminal.
	run, err := o.Store.GetRun(ctx, tenant, runID)
	if err != nil {
		return err
	}
	if run.Status == core.RunSucceeded || run.Status == core.RunCanceled {
		return fmt.Errorf("run %s already %s: %w", run.ID, run.Status, core.ErrConflict)
	}
	claim, err := o.Store.ClaimRun(ctx, tenant, runID, o.Owner, o.Lease)
	if err != nil {
		return err
	}
	st.token = claim.Token
	defer func() {
		if !started {
			o.giveUp(ctx, tenant, runID, claim.Token)
		}
	}()
	// The process that held the run may have changed it until the claim.
	if run, err = o.Store.GetRun(ctx, tenant, runID); err != nil {
		return err
	}
	if run.Status == core.RunSucceeded || run.Status == core.RunCanceled {
		return fmt.Errorf("run %s already %s: %w", run.ID, run.Status, core.ErrConflict)
	}
	prior, err := o.loadProgress(ctx, run)
	if err != nil {
		return err
	}
	reopen := run.Status.Terminal() || run.Status == core.RunPaused
	if reopen {
		prior.reopen()
	}
	if run.CancelRequested {
		return o.endUnexecuted(ctx, run, claim, prior, core.RunCanceled, "canceled while no process executed it")
	}
	if claim.Stalls >= maxStalls {
		return o.endUnexecuted(ctx, run, claim, prior, core.RunFailed,
			fmt.Sprintf("the last %d processes executing the run stopped without storing the result of a step", claim.Stalls))
	}
	in, err := o.storedInput(ctx, run)
	if err != nil {
		return err
	}
	in.prior = prior
	if err := o.admit(force); err != nil {
		return err
	}
	o.restoreBudget(run, prior)
	st.usage, st.prior = run.Usage, prior
	stages, tasks := prior.completed()
	resumed := in.scope(runID, "").event(core.EvSystem, core.VisibilityInternal,
		map[string]any{"event": "run_resumed", "from_status": run.Status, "reused_stages": stages, "reused_tasks": tasks})
	resumed.ActorID = by
	change := store.Change{RunID: runID, Events: []core.Event{resumed}}
	if reopen {
		reopened := stateEvent(in.scope(runID, ""), core.RunQueued, runReopened)
		reopened.ActorID = by
		change.Run.Status = core.RunQueued
		change.Events = []core.Event{reopened, resumed}
	}
	if err := o.commit(ctx, change); err != nil {
		o.Budget.Forget(runID)
		o.release()
		return err
	}
	started = true
	go o.queueAndExecute(runCtx, run.ID, in, st)
	return nil
}

// storedInput rebuilds the start input of a stored run, with the agents it started with.
func (o *Orchestrator) storedInput(ctx context.Context, run store.Run) (StartRunInput, error) {
	in := StartRunInput{TenantID: run.TenantID, SessionID: run.SessionID, PrincipalID: run.StartedBy, Limits: run.Limits}
	if err := json.Unmarshal(run.Workflow, &in.Workflow); err != nil {
		return in, fmt.Errorf("stored workflow: %w", err)
	}
	if len(run.Input) > 0 {
		if err := json.Unmarshal(run.Input, &in.Input); err != nil {
			return in, fmt.Errorf("stored input: %w", err)
		}
	}
	var err error
	if in.agents, err = o.storedAgents(ctx, run); err != nil {
		return in, err
	}
	if in.plan, err = compileWorkflow(in.Workflow, in.agents); err != nil {
		return in, fmt.Errorf("stored workflow: %w", err)
	}
	artifacts, err := o.Store.ListRunArtifacts(ctx, run.TenantID, run.ID)
	if err != nil {
		return in, err
	}
	for _, a := range artifacts {
		if a.Kind == inputImageKind && a.Producer == "" {
			if in.Images == nil {
				in.Images = map[string]model.Image{}
			}
			in.Images[a.Name] = model.Image{MimeType: a.MimeType, Data: a.Content}
		}
	}
	return in, nil
}

// restoreBudget counts what earlier executions of the run used.
func (o *Orchestrator) restoreBudget(run store.Run, prior *progress) {
	usage := run.Usage
	// Agents and calls are reserved before they are stored, so the stored
	// counts can include some that never came to be.
	usage.SubAgents, usage.ToolCalls = int64(prior.total), prior.called
	o.Budget.Init(run.ID, run.Limits)
	_ = o.Budget.Commit(run.ID, usage) // over budget already: the next reservation fails the run
	for name, use := range prior.tools {
		o.Budget.RestoreTool(run.ID, name, use.calls, use.took, use.cost)
	}
}

// endUnexecuted gives a run this process claimed but does not execute its final status.
func (o *Orchestrator) endUnexecuted(ctx context.Context, run store.Run, claim store.Claim, prior *progress, status core.RunStatus, reason string) error {
	at := scope{tenant: run.TenantID, session: run.SessionID, run: run.ID}
	events, err := o.withdrawAll(ctx, at, claim.Token, prior)
	if err != nil {
		return err
	}
	ended := at.event(core.EvRunStateChanged, core.VisibilityPublic, map[string]any{"status": status, "failure_reason": reason})
	events = append(events, ended)
	for i := range events {
		events[i].ID = core.EventID(core.NewID())
		completeEvent(&events[i])
	}
	_, err = o.Store.Commit(ctx, store.Change{
		TenantID: run.TenantID, RunID: run.ID, Token: claim.Token,
		Run:   store.RunUpdate{Status: status, Reason: reason, Release: true},
		Tasks: prior.abandoned(), Events: events,
	})
	return err
}

// KeepRecovering calls Recover every interval until ctx ends, taking over the runs of processes that died.
func (o *Orchestrator) KeepRecovering(ctx context.Context, every time.Duration) {
	if every <= 0 {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if n, err := o.Recover(ctx); err != nil {
			o.Log.ErrorContext(ctx, "recover runs", "resumed", n, "err", err)
		} else if n > 0 {
			o.Log.InfoContext(ctx, "took over unfinished runs", "count", n)
		}
	}
}

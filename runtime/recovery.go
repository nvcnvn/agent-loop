package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/store"
)

// Resume puts the tenant's failed, timed-out or paused run back in the queue,
// or an unfinished one that no live process holds; by is who asked.
func (o *Orchestrator) Resume(ctx context.Context, tenant core.TenantID, runID core.RunID, by core.PrincipalID, limits core.Limits) error {
	run, err := o.Store.GetRun(ctx, tenant, runID)
	if err != nil {
		return err
	}
	if run.Status == core.RunSucceeded || run.Status == core.RunCanceled {
		return fmt.Errorf("run %s already %s: %w", run.ID, run.Status, core.ErrConflict)
	}
	if _, err := o.storedInput(ctx, run); errors.Is(err, errNotExecutable) {
		return fmt.Errorf("%w: %w", core.ErrConflict, err)
	} else if err != nil {
		return err
	}
	claim, err := o.Store.ClaimRun(ctx, tenant, runID, o.Owner+"/resume", o.Lease)
	if err != nil {
		return err
	}
	change := store.Change{TenantID: tenant, RunID: runID, Token: claim.Token, Run: store.RunUpdate{Release: true}}
	// The process that held the run may have changed it until the claim.
	if run, err = o.Store.GetRun(ctx, tenant, runID); err == nil && (run.Status == core.RunSucceeded || run.Status == core.RunCanceled) {
		err = fmt.Errorf("run %s already %s: %w", run.ID, run.Status, core.ErrConflict)
	}
	if err == nil {
		if run.Status.Terminal() || run.Status == core.RunPaused {
			about := map[string]any{"status": core.RunQueued, "reason": runReopened, "runtime": run.Usage.Runtime}
			if limits != (core.Limits{}) {
				limits = limits.Fill(run.Limits).Defaults().Cap(o.MaxLimits)
				change.Run.Limits, about["limits"] = &limits, limits
			}
			reopened := scope{tenant: tenant, session: run.SessionID, run: runID}.event(core.EvRunStateChanged, core.VisibilityPublic, about)
			reopened.ActorID = by
			completeEvent(&reopened)
			change.Run.Status, change.Events = core.RunQueued, []core.Event{reopened}
		}
		_, err = o.enqueue(ctx, change)
	}
	if err != nil {
		o.giveUp(ctx, claim)
	}
	return err
}

// maxStalls is how many processes in a row may stop executing a run, without
// handing it over or storing the result of one step, before it fails.
const maxStalls = 5

// begin loads a claimed run to go on after its last stored step, or gives it
// its final status and returns nil when it should not go on.
func (o *Orchestrator) begin(ctx context.Context, claim store.Claim, st *runState) (*StartRunInput, error) {
	run, err := o.Store.GetRun(ctx, claim.TenantID, claim.RunID)
	if err != nil {
		return nil, err
	}
	prior, err := o.loadProgress(ctx, run)
	if err != nil && !(run.CancelRequested && errors.Is(err, errUnreadable)) {
		return nil, err
	}
	switch {
	case run.CancelRequested:
		return nil, o.endUnexecuted(ctx, run, claim, prior, core.RunCanceled, "canceled while no process executed it")
	case claim.Stalls >= maxStalls:
		return nil, o.endUnexecuted(ctx, run, claim, prior, core.RunFailed,
			fmt.Sprintf("the last %d processes executing the run stopped without storing the result of a step", claim.Stalls))
	case run.ParentRunID != "": // only the process that began a re-execution has the recorded results
		return nil, o.endUnexecuted(ctx, run, claim, prior, core.RunFailed, "the process re-executing the run stopped")
	}
	in, err := o.storedInput(ctx, run)
	if errors.Is(err, errNotExecutable) {
		return nil, o.endUnexecuted(ctx, run, claim, prior, core.RunFailed, err.Error())
	}
	if err != nil {
		return nil, err
	}
	in.prior, in.ran = prior, run.Usage.Runtime-prior.ranBefore
	o.restoreBudget(run, prior)
	st.usage, st.prior = run.Usage, prior
	if run.Status == core.RunQueued && run.StartedAt.IsZero() && prior.total == 0 {
		return &in, nil
	}
	stages, tasks := prior.completed()
	return &in, o.emit(ctx, in.scope(run.ID, "").event(core.EvSystem, core.VisibilityInternal,
		map[string]any{"event": "run_resumed", "from_status": run.Status, "reused_stages": stages, "reused_tasks": tasks}))
}

// errNotExecutable is what storedInput returns for a run that this process, as it is configured, cannot execute.
var errNotExecutable = errors.New("this server cannot go on with the run")

// storedInput rebuilds the start input of a stored run, with the agents it started with.
func (o *Orchestrator) storedInput(ctx context.Context, run store.Run) (StartRunInput, error) {
	in := StartRunInput{TenantID: run.TenantID, SessionID: run.SessionID, PrincipalID: run.StartedBy, Limits: run.Limits}
	if err := json.Unmarshal(run.Workflow, &in.Workflow); err != nil {
		return in, fmt.Errorf("%w: stored workflow: %w", errNotExecutable, err)
	}
	if len(run.Input) > 0 {
		if err := json.Unmarshal(run.Input, &in.Input); err != nil {
			return in, fmt.Errorf("%w: stored input: %w", errNotExecutable, err)
		}
	}
	var err error
	if in.agents, err = o.storedAgents(ctx, run); err != nil {
		return in, err
	}
	if in.plan, err = compileWorkflow(in.Workflow, in.agents); err != nil {
		return in, fmt.Errorf("%w: stored workflow: %w", errNotExecutable, err)
	}
	if err := checkProviders(in); err != nil {
		return in, fmt.Errorf("%w: %w", errNotExecutable, err)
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
	_ = o.Budget.Commit(run.ID, usage) // over budget already: the next reservation pauses the run
	for name, use := range prior.tools {
		o.Budget.RestoreTool(run.ID, name, use.calls, use.took, use.cost)
	}
}

// endUnexecuted gives a run this process claimed but does not execute its final status, after events.
func (o *Orchestrator) endUnexecuted(ctx context.Context, run store.Run, claim store.Claim, prior *progress, status core.RunStatus, reason string, events ...core.Event) error {
	at := scope{tenant: run.TenantID, session: run.SessionID, run: run.ID}
	withdrawn, err := o.withdrawAll(ctx, at, claim.Token, prior)
	if err != nil {
		return err
	}
	ended := at.event(core.EvRunStateChanged, core.VisibilityPublic, map[string]any{"status": status, "failure_reason": reason})
	if len(events) > 0 {
		ended.ActorID = events[0].ActorID
	}
	events = append(append(events, withdrawn...), ended)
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

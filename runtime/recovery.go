package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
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
	if err := o.Store.ClaimRun(ctx, tenant, runID, o.Owner, o.Lease); err != nil {
		return err
	}
	defer func() {
		if !started {
			o.logErr(ctx, "release run", o.Store.ReleaseRun(context.WithoutCancel(ctx), runID, o.Owner), "run_id", runID)
		}
	}()
	in := StartRunInput{TenantID: run.TenantID, SessionID: run.SessionID, Limits: run.Limits}
	if err := json.Unmarshal(run.Workflow, &in.Workflow); err != nil {
		return fmt.Errorf("stored workflow: %w", err)
	}
	if len(run.Input) > 0 {
		if err := json.Unmarshal(run.Input, &in.Input); err != nil {
			return fmt.Errorf("stored input: %w", err)
		}
	}
	if in.agents, err = o.agentsFor(ctx, run.TenantID); err != nil {
		return err
	}
	if in.plan, err = compileWorkflow(in.Workflow, in.agents); err != nil {
		return fmt.Errorf("stored workflow: %w", err)
	}
	artifacts, err := o.Store.ListRunArtifacts(ctx, run.TenantID, run.ID)
	if err != nil {
		return err
	}
	for _, a := range artifacts {
		if a.Kind == inputImageKind && a.Producer == "" {
			if in.Images == nil {
				in.Images = map[string]model.Image{}
			}
			in.Images[a.Name] = model.Image{MimeType: a.MimeType, Data: a.Content}
		}
	}
	reuse, attempts, err := o.reconcileTasks(ctx, run)
	if err != nil {
		return err
	}
	in.reuse = reuse
	if err := o.Approvals.CancelRunApprovals(ctx, run.TenantID, run.ID); err != nil {
		return err
	}
	if run.CancelRequested {
		return o.finishCanceled(ctx, run, "canceled while no process executed it")
	}
	if err := o.admit(force); err != nil {
		return err
	}
	if run.Status.Terminal() || run.Status == core.RunPaused {
		reopened := run
		reopened.Status, reopened.FailureReason, reopened.EndedAt = core.RunQueued, "", time.Time{}
		if err := o.Store.UpdateRun(ctx, reopened); err != nil {
			o.release()
			return err
		}
		o.emit(ctx, core.Event{
			TenantID:   run.TenantID,
			SessionID:  run.SessionID,
			RunID:      run.ID,
			Type:       core.EvRunStateChanged,
			Visibility: core.VisibilityPublic,
			ActorID:    by,
			Payload:    mustJSON(map[string]any{"status": core.RunQueued, "reason": "resumed"}),
		})
	}
	usage := run.Usage
	// A parallel stage reserves all its agents up front, so the stored count
	// can include agents that never started; tasks are what actually ran.
	usage.SubAgents = int64(attempts)
	o.Budget.Init(run.ID, run.Limits)
	_ = o.Budget.Commit(run.ID, usage) // over budget already: the next reservation fails the run
	o.emit(ctx, core.Event{
		TenantID:   run.TenantID,
		SessionID:  run.SessionID,
		RunID:      run.ID,
		Type:       core.EvSystem,
		Visibility: core.VisibilityInternal,
		ActorID:    by,
		Payload:    mustJSON(map[string]any{"event": "run_resumed", "from_status": run.Status, "reused_tasks": reuse.count()}),
	})
	started = true
	go o.queueAndExecute(runCtx, run.ID, in, st)
	return nil
}

// reconcileTasks collects the outputs of the run's completed tasks, marks
// tasks that were still running as failed, and returns how many tasks the
// run has created.
func (o *Orchestrator) reconcileTasks(ctx context.Context, run store.Run) (*completedTasks, int, error) {
	tasks, err := o.Store.ListRunTasks(ctx, run.TenantID, run.ID)
	if err != nil {
		return nil, 0, err
	}
	c := &completedTasks{outputs: map[string][]string{}}
	for _, t := range tasks {
		switch t.Status {
		case core.TaskCompleted:
			var in struct{ Prompt, Stage string }
			var out struct{ Content string }
			if json.Unmarshal(t.Input, &in) != nil || json.Unmarshal(t.Output, &out) != nil {
				continue
			}
			key := taskKey(in.Stage, t.AgentName, in.Prompt)
			c.outputs[key] = append(c.outputs[key], out.Content)
		case core.TaskPending, core.TaskRunning:
			t.Status, t.Error = core.TaskFailed, "interrupted"
			if err := o.Store.UpdateTask(ctx, t); err != nil {
				return nil, 0, err
			}
		}
	}
	return c, len(tasks), nil
}

// completedTasks holds reusable task outputs keyed by stage, agent and prompt.
type completedTasks struct {
	mu      sync.Mutex
	outputs map[string][]string
}

func taskKey(stage, agent, prompt string) string { return stage + "\x00" + agent + "\x00" + prompt }

func (c *completedTasks) take(stage, agent, prompt string) (string, bool) {
	if c == nil {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	key := taskKey(stage, agent, prompt)
	outs := c.outputs[key]
	if len(outs) == 0 {
		return "", false
	}
	c.outputs[key] = outs[1:]
	return outs[0], true
}

// toRun returns how many of the stage's agent steps have no reusable output.
func (c *completedTasks) toRun(stage string, steps []AgentStep, prompts []string) int {
	if c == nil {
		return len(steps)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	used := map[string]int{}
	n := 0
	for i, step := range steps {
		key := taskKey(stage, step.Name, prompts[i])
		if used[key] < len(c.outputs[key]) {
			used[key]++
			continue
		}
		n++
	}
	return n
}

func (c *completedTasks) count() int {
	n := 0
	for _, outs := range c.outputs {
		n += len(outs)
	}
	return n
}

// finishCanceled ends a run no process is executing as canceled.
func (o *Orchestrator) finishCanceled(ctx context.Context, run store.Run, reason string) error {
	run.Status, run.FailureReason, run.EndedAt = core.RunCanceled, reason, time.Now().UTC()
	if err := o.Store.UpdateRun(ctx, run); err != nil {
		return err
	}
	o.emit(ctx, core.Event{
		TenantID: run.TenantID, SessionID: run.SessionID, RunID: run.ID, Type: core.EvRunStateChanged, Visibility: core.VisibilityPublic,
		Payload: mustJSON(map[string]any{"status": core.RunCanceled, "failure_reason": reason}),
	})
	return nil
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

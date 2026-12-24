// Package runtime contains the orchestrator that turns a workflow definition
// into a tree of tasks, model calls and tool calls, persisting every event.
//
// The orchestrator is event-sourced: durable state lives in the EventStore,
// and the runs/tasks tables are projections that can be rebuilt from events.
// Concurrent execution is supported via parallel task groups; events are
// always given a deterministic per-run sequence by the event store, even
// when the producing goroutines finish out of order.
package runtime

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/observe"
	"github.com/nvcnvn/agent-loop/policy"
	"github.com/nvcnvn/agent-loop/store"
	"github.com/nvcnvn/agent-loop/tool"
)

// StartRunInput carries everything the orchestrator needs to begin.
type StartRunInput struct {
	TenantID       core.TenantID
	PrincipalID    core.PrincipalID
	SessionID      core.SessionID
	IdempotencyKey string
	Workflow       Workflow
	// Template names one of Orchestrator.Workflows to run instead of Workflow.
	Template string
	Input    map[string]string // available as {{input.<key>}} in templates
	// Images are named input images that agent steps show the model.
	Images map[string]model.Image
	Limits core.Limits
	// OnActive is what the start does when a run of the session is going already; zero means OnActiveParallel.
	OnActive OnActive

	history []model.Message
	parent  core.RunID
	agents  map[string]Agent // the agents the run's tenant may use
	prior   *progress        // what earlier executions of the run stored; nil for a new run
	ran     time.Duration    // of MaxRuntime, by earlier executions
	plan    *plan
}

// Result is the terminal state returned by Wait.
type Result struct {
	RunID         core.RunID        `json:"run_id"`
	Status        core.RunStatus    `json:"status"`
	Outputs       map[string]string `json:"outputs"` // stage name -> aggregated output
	Usage         core.Usage        `json:"usage"`
	FailureReason string            `json:"failure_reason,omitempty"`
}

// Orchestrator is the central runtime entry point.
type Orchestrator struct {
	Store store.Store // any driver: store.MemStore or store/pg.Store
	// Tools are the tools every tenant's runs may call; TenantTools adds a
	// tenant's own, which no other tenant sees and which replace shared ones of the same name.
	Tools       *tool.Registry
	TenantTools map[core.TenantID]*tool.Registry
	// TenantPolicies apply to a tenant's runs on top of Policy.
	TenantPolicies map[core.TenantID]policy.ToolPolicy
	Agents         map[string]Agent
	// Provider and Model run the agents tenants define over the API; Model unless the agent names one.
	Provider model.Provider
	// Providers are more endpoints, which agents pick by name.
	Providers map[string]model.Provider
	Model     string
	// Workflows are the named workflow templates a run can start by name.
	Workflows map[string]Workflow
	Policy    policy.ToolPolicy
	Budget    *policy.BudgetManager
	LoopDet   *policy.LoopDetector
	Approvals store.ApprovalStore // typically the same Store
	// MaxLimits caps the limits a caller may request for a run.
	MaxLimits core.Limits
	// DefaultLimits fills the limits a run does not ask for, before core.Limits.Defaults does.
	DefaultLimits core.Limits
	// Log receives run lifecycle and error logs; NewOrchestrator sets slog.Default().
	Log *slog.Logger
	// Tracer records a span per run, stage, task, model call, tool call and approval wait;
	// NewOrchestrator uses the global OpenTelemetry tracer provider.
	Tracer trace.Tracer
	// Metrics records run, model and tool metrics; nil disables them. NewOrchestrator registers
	// the queue gauges on the instance it creates.
	Metrics *observe.Metrics
	// ApprovalTimeout is how long a tool approval stays open; zero or less means it never expires.
	ApprovalTimeout time.Duration
	// MaxActiveRuns caps how many runs this process executes at once; zero means no cap.
	MaxActiveRuns int
	// MaxQueuedRuns caps how many runs wait in the queue all processes share before StartRun refuses more.
	MaxQueuedRuns int
	// Concurrency bounds runs per tenant and workflow over all processes, and model calls per agent
	// and executions per tool in this one; set it before the first StartRun.
	Concurrency policy.ConcurrencyLimits
	// MaxHistoryMessages caps how many earlier session messages an agent sees; zero means all.
	MaxHistoryMessages int
	// Compaction summarizes long session history when a run starts.
	Compaction Compaction
	// IdleWarnAfter is how long a run may go without an event before it gets an idle_wait diagnostic; zero disables it.
	IdleWarnAfter time.Duration
	// Secrets gives tool calls their credentials (tool.Call.Secrets); nil gives them none.
	Secrets tool.Secrets
	// Redactor hides secrets, those Secrets returned included, in the errors of tool and model calls
	// before anything records them, and in trace errors; nil hides nothing.
	Redactor *observe.Redactor
	// Retention is how long idle sessions and memories are kept; Purge applies it.
	Retention Retention
	// ParkAfter is how long a run only waits for people before this process gives up its slot and
	// lease; it goes back in the queue once someone answers. Zero keeps waiting runs here.
	ParkAfter time.Duration
	// Owner names this orchestrator in the run leases that keep each run to one of those sharing the store. No two running ones may have the same; default host/pid, with a number after the first in a process.
	Owner string
	// Lease is how long a run stays this process's without a renewal, renewed every third of it; it must be positive.
	Lease time.Duration
	// LoopResponse is what a detected runaway loop does to its run.
	LoopResponse LoopResponse
	// ApproveAbove asks a human, once per execution, before a model call of a run whose total tokens or cost units passed its positive fields.
	ApproveAbove core.Usage
	// MaxArtifactBytes caps the content of each stored artifact, input images included; zero means no cap.
	MaxArtifactBytes int64
	// ToolRetry retries a call of an idempotent tool that failed with tool.ErrTransient or timed out.
	ToolRetry RetryPolicy

	mu   sync.Mutex
	runs map[core.RunID]*runState
	// unreleased are runs whose release the store did not take, which this process leaves alone for a Lease.
	unreleased map[core.RunID]bool
	inflight   int            // slots taken
	admitted   sync.WaitGroup // counts the same, for Shutdown
	serving    int            // Serve calls going on
	closing    bool
	base       context.Context // parent of every run context; Shutdown cancels it
	stopRuns   context.CancelCauseFunc
	sems       policy.Semaphores
	deltas     deltaHub
	// replay is what a re-execution follows.
	replay *replay
	// skipApprovals runs tool calls and passes the cost threshold without
	// approval, for re-execution, whose recorded results already reflect each decision.
	skipApprovals bool
}

type runState struct {
	token int64 // this execution's claim of the run

	writing sync.Mutex // serializes the run's writes
	usage   core.Usage // as last stored
	failed  error      // the write that failed, after which nothing is stored

	clock clock
	prior *progress // what earlier executions stored; nil for a new run

	asking sync.Mutex
	open   map[core.ApprovalID]time.Time // approvals the run waits for, and when they expire

	activity    sync.Mutex
	lastAt      time.Time
	lastEvent   string
	taskSpawned map[core.TaskID]core.EventID
	lastInStep  map[core.StepID]core.EventID
	taskActor   map[core.TaskID]core.PrincipalID

	cost costGate

	tenant  core.TenantID
	ctx     context.Context // ends with the execution
	cancel  context.CancelCauseFunc
	done    chan struct{}
	result  *Result
	stopped error // why this process stopped executing the run before its end
	outputs map[string]string
}

const defaultToolLoops = 4

// NewOrchestrator wires sensible defaults around the provided store.
func NewOrchestrator(s store.Store, reg *tool.Registry, agents []Agent) *Orchestrator {
	am := map[string]Agent{}
	for _, a := range agents {
		if a.MaxToolLoops == 0 {
			a.MaxToolLoops = defaultToolLoops
		}
		am[a.Name] = a
	}
	o := &Orchestrator{
		Metrics:            observe.New(),
		Tracer:             otel.Tracer("github.com/nvcnvn/agent-loop/runtime"),
		Store:              s,
		Tools:              reg,
		Agents:             am,
		Workflows:          map[string]Workflow{},
		Budget:             policy.NewBudgetManager(),
		LoopDet:            policy.NewLoopDetector(5),
		Approvals:          s,
		Log:                slog.Default(),
		ApprovalTimeout:    15 * time.Minute,
		IdleWarnAfter:      2 * time.Minute,
		Owner:              defaultOwner(),
		Lease:              30 * time.Second,
		ParkAfter:          time.Second,
		MaxArtifactBytes:   10 << 20,
		ToolRetry:          RetryPolicy{MaxAttempts: 3, Backoff: 200 * time.Millisecond},
		MaxHistoryMessages: 50,
		MaxActiveRuns:      64,
		MaxQueuedRuns:      256,
		MaxLimits: core.Limits{
			MaxDepth:      8,
			MaxSubAgents:  64,
			MaxConcurrent: 16,
			MaxToolCalls:  256,
			MaxModelCalls: 256,
			MaxRuntime:    time.Hour,
			// Cost stays uncapped until a provider reports it.
			MaxPromptTokens:     4_000_000,
			MaxCompletionTokens: 1_000_000,
		},
		runs:       map[core.RunID]*runState{},
		unreleased: map[core.RunID]bool{},
	}
	o.base, o.stopRuns = context.WithCancelCause(context.Background())
	o.Metrics.Gauge("agentloop_runs_queued", func() float64 { return float64(o.QueuedRuns()) })
	o.Metrics.Gauge("agentloop_runs_executing", func() float64 { return float64(o.ActiveRuns()) })
	return o
}

// StartRun puts a run in the queue, which this process executes in the
// background if it has room, and returns its ID.
func (o *Orchestrator) StartRun(ctx context.Context, in StartRunInput) (core.RunID, error) {
	existing, err := o.prepareRun(ctx, &in)
	if err != nil || existing != "" {
		return existing, err
	}
	id, _, err := o.createRun(ctx, in, store.Change{})
	return id, err
}

// prepareRun fills in's defaults, workflow, agents and plan and checks them,
// or returns the run an earlier start with the same idempotency key created.
func (o *Orchestrator) prepareRun(ctx context.Context, in *StartRunInput) (core.RunID, error) {
	if in.TenantID == "" {
		in.TenantID = core.DefaultTenant
	}
	if in.PrincipalID == "" {
		in.PrincipalID = core.DefaultPrincipal
	}
	if _, err := o.Store.GetSession(ctx, in.TenantID, in.SessionID); err != nil {
		return "", fmt.Errorf("session: %w", err)
	}
	in.Limits = in.Limits.Fill(o.DefaultLimits).Defaults().Cap(o.MaxLimits)

	if existing, err := o.startedBefore(ctx, *in); existing != "" || err != nil {
		return existing, err
	}
	if in.Template != "" {
		if w := in.Workflow; len(w.Stages) > 0 || w.ToolPolicy != nil || w.Name != "" || len(w.InputSchema) > 0 {
			return "", fmt.Errorf("%w: give a workflow or a template, not both", core.ErrInvalid)
		}
		wf, ok := o.Workflows[in.Template]
		if !ok {
			return "", fmt.Errorf("%w: no workflow template %q", core.ErrInvalid, in.Template)
		}
		in.Workflow = wf
	}
	agents, err := o.agentsFor(ctx, in.TenantID)
	if err != nil {
		return "", err
	}
	in.agents = agents
	p, err := compileWorkflow(in.Workflow, in.agents)
	if err != nil {
		return "", fmt.Errorf("%w: %w", core.ErrInvalid, err)
	}
	if err := errors.Join(checkProviders(*in), p.checkInput(in.Input)); err != nil {
		return "", fmt.Errorf("%w: %w", core.ErrInvalid, err)
	}
	for _, stage := range in.Workflow.Stages {
		for _, step := range stage.Agents {
			for _, name := range step.Images {
				if _, ok := in.Images[name]; !ok {
					return "", fmt.Errorf("%w: stage %q: agent %s shows image %q, which the run input lacks", core.ErrInvalid, stage.Name, step.Name, name)
				}
			}
		}
	}
	for name, img := range in.Images {
		if err := o.checkArtifactSize("image "+name, len(img.Data)); err != nil {
			return "", fmt.Errorf("%w: %w", core.ErrInvalid, err)
		}
	}
	in.plan = p
	if err := o.checkOnActive(ctx, *in); err != nil {
		if existing, ferr := o.startedBefore(ctx, *in); existing != "" { // the active run may be this one
			return existing, ferr
		}
		return "", err
	}
	return "", nil
}

// startedBefore returns the run that already used in's idempotency key, if any.
func (o *Orchestrator) startedBefore(ctx context.Context, in StartRunInput) (core.RunID, error) {
	if in.IdempotencyKey == "" {
		return "", nil
	}
	if len(in.IdempotencyKey) > 1024 || strings.ContainsRune(in.IdempotencyKey, 0) || !utf8.ValidString(in.IdempotencyKey) {
		return "", fmt.Errorf("%w: an idempotency key is plain text of at most 1024 bytes", core.ErrInvalid)
	}
	existing, err := o.Store.FindByIdempotency(ctx, in.TenantID, in.IdempotencyKey)
	if errors.Is(err, core.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if existing.SessionID != in.SessionID {
		return "", fmt.Errorf("idempotency key used by a run of another session: %w", core.ErrConflict)
	}
	return existing.ID, nil
}

// createRun stores a prepared run in the queue, with change, and returns the
// events stored: none when another start with its idempotency key came first.
func (o *Orchestrator) createRun(ctx context.Context, in StartRunInput, change store.Change) (core.RunID, []core.Event, error) {
	workflow, _ := json.Marshal(in.Workflow)
	input, _ := json.Marshal(in.Input)
	run := store.Run{
		ID:             core.RunID(core.NewID()),
		TenantID:       in.TenantID,
		SessionID:      in.SessionID,
		Status:         core.RunQueued,
		Limits:         in.Limits,
		IdempotencyKey: in.IdempotencyKey,
		ParentRunID:    in.parent,
		StartedBy:      in.PrincipalID,
		Workflow:       workflow,
		Agents:         mustJSON(reachable(in)),
		Input:          input,
		InTurn:         in.OnActive == OnActiveEnqueue || in.OnActive == OnActiveInterrupt,
	}
	queued := stateEvent(in.scope(run.ID, ""), core.RunQueued, "started")
	queued.ActorID, queued.ID = in.PrincipalID, core.EventID(core.NewID())
	completeEvent(&queued)
	change.TenantID, change.RunID, change.Create, change.WhenIdle = in.TenantID, run.ID, &run, in.OnActive == OnActiveReject
	change.Events = append(change.Events, queued)
	for i := range change.Messages {
		change.Messages[i].For = run.ID
	}
	for name, img := range in.Images {
		change.Artifacts = append(change.Artifacts, store.Artifact{
			TenantID: in.TenantID, SessionID: in.SessionID, RunID: run.ID,
			Kind: inputImageKind, Name: name, MimeType: img.MimeType, Content: img.Data,
		})
	}
	if o.replay != nil {
		return run.ID, nil, o.executeHere(ctx, change, in)
	}
	events, err := o.enqueue(ctx, change)
	if errors.Is(err, core.ErrConflict) {
		if existing, ferr := o.startedBefore(ctx, in); existing != "" || ferr != nil {
			return existing, nil, ferr
		}
	}
	if err != nil {
		return "", nil, err
	}
	if in.OnActive == OnActiveInterrupt {
		o.interrupt(ctx, run)
	}
	return run.ID, events, nil
}

// executeHere stores a re-execution as held by this process, which alone has the recorded results, and executes it.
func (o *Orchestrator) executeHere(ctx context.Context, change store.Change, in StartRunInput) error {
	change.Create.Owner, change.Create.LeaseUntil = o.Owner, time.Now().Add(o.Lease)
	if _, err := o.Store.Commit(ctx, change); err != nil {
		return err
	}
	runCtx, st := o.register(store.Claim{TenantID: in.TenantID, RunID: change.RunID, Token: store.FirstToken})
	o.Budget.Init(change.RunID, in.Limits)
	go func() {
		defer close(st.done)
		o.execute(runCtx, change.RunID, in, st, o.keepLease(change.RunID, st))
	}()
	return nil
}

// register adds the state of a run this process claimed.
func (o *Orchestrator) register(claim store.Claim) (context.Context, *runState) {
	parent := o.base
	if parent == nil {
		parent = context.Background()
	}
	runCtx, cancel := context.WithCancelCause(parent)
	st := &runState{
		token: claim.Token, tenant: claim.TenantID, open: map[core.ApprovalID]time.Time{},
		lastAt: time.Now(), cancel: cancel, done: make(chan struct{}), outputs: map[string]string{},
		taskSpawned: map[core.TaskID]core.EventID{}, lastInStep: map[core.StepID]core.EventID{}, taskActor: map[core.TaskID]core.PrincipalID{},
	}
	st.clock.onStop = func(stop int) { o.clockStopped(claim.RunID, st, stop) }
	o.mu.Lock()
	defer o.mu.Unlock()
	o.runs[claim.RunID] = st
	return runCtx, st
}

func (o *Orchestrator) unregister(runID core.RunID) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.runs, runID)
}

// Wait blocks until the tenant's run ends or is paused, in whatever process.
// It returns early, with why, when this process stopped executing the run
// because of a shutdown or a failed write.
func (o *Orchestrator) Wait(ctx context.Context, tenant core.TenantID, runID core.RunID) (Result, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var changed <-chan core.Event
	for {
		o.mu.Lock()
		st, closing := o.runs[runID], o.closing
		o.mu.Unlock()
		if st != nil && st.tenant == tenant {
			select {
			case <-ctx.Done():
				return Result{}, ctx.Err()
			case <-st.done:
			}
			if st.result != nil {
				return *st.result, runError(st.result.Status, st.result.FailureReason)
			}
			if errors.Is(st.stopped, errShutdown) || errors.Is(st.stopped, errStore) && !errors.Is(st.stopped, store.ErrClaimLost) {
				return Result{RunID: runID}, fmt.Errorf("run %s stopped here before its end: %w", runID, st.stopped)
			}
		}
		if changed == nil { // before reading the run, so no change is missed
			var stop func()
			changed, stop = o.Store.Subscribe(ctx, runID, 0)
			defer stop()
		}
		res, ended, err := o.storedResult(ctx, tenant, runID)
		if ended || err != nil {
			return res, err
		}
		if closing {
			return Result{RunID: runID}, fmt.Errorf("run %s goes on in another process: %w", runID, errShutdown)
		}
		for ev := (core.Event{}); ev.Type != core.EvRunStateChanged && o.base.Err() == nil; {
			var ok bool
			select {
			case <-ctx.Done():
				return Result{}, ctx.Err()
			case <-o.base.Done():
			case ev, ok = <-changed:
				if !ok {
					return Result{}, cmp.Or(ctx.Err(), errStore)
				}
			}
		}
	}
}

// storedResult reads the run's result from the store, and whether it ended or was paused.
func (o *Orchestrator) storedResult(ctx context.Context, tenant core.TenantID, runID core.RunID) (Result, bool, error) {
	run, err := o.Store.GetRun(ctx, tenant, runID)
	if err != nil || !run.Status.Terminal() && run.Status != core.RunPaused {
		return Result{}, false, err
	}
	res := Result{RunID: runID, Status: run.Status, Usage: run.Usage, FailureReason: run.FailureReason}
	if len(run.Output) > 0 {
		if err := json.Unmarshal(run.Output, &res.Outputs); err != nil {
			return Result{}, true, fmt.Errorf("run %s output: %w", runID, err)
		}
	}
	return res, true, runError(run.Status, run.FailureReason)
}

func runError(status core.RunStatus, reason string) error {
	switch status {
	case core.RunSucceeded:
		return nil
	case core.RunCanceled:
		return fmt.Errorf("%s: %w", reason, context.Canceled)
	case core.RunTimedOut:
		return fmt.Errorf("%s: %w", reason, context.DeadlineExceeded)
	default:
		return errors.New(reason)
	}
}

// ActiveRuns returns how many runs this orchestrator is executing.
func (o *Orchestrator) ActiveRuns() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.runs)
}

// Cancel ends the tenant's run, recording who asked and why in an audit
// event. The process executing the run stops it soon after; Wait observes its
// end. A run that already ended gives core.ErrConflict.
func (o *Orchestrator) Cancel(ctx context.Context, tenant core.TenantID, runID core.RunID, by core.PrincipalID, reason string) error {
	run, err := o.Store.GetRun(ctx, tenant, runID)
	if err != nil {
		return err
	}
	if run.Status.Terminal() {
		return fmt.Errorf("run %s already %s: %w", runID, run.Status, core.ErrConflict)
	}
	if held, err := o.cancelUnheld(ctx, run, by, reason); !held {
		return err
	}
	if _, err := o.Store.Append(ctx, []core.Event{cancelRequested(run, by, reason)}); err != nil {
		return err
	}
	if st := o.state(runID); st != nil && st.tenant == tenant {
		st.cancel(nil)
	}
	return o.Store.RequestCancel(ctx, tenant, runID)
}

func cancelRequested(run store.Run, by core.PrincipalID, reason string) core.Event {
	at := scope{tenant: run.TenantID, session: run.SessionID, run: run.ID}
	ev := at.event(core.EvSystem, core.VisibilityAudit, map[string]any{"event": "run_cancel_requested", "reason": reason})
	ev.ActorID = by
	completeEvent(&ev)
	return ev
}

// cancelUnheld cancels a run that no process executes, or returns core.ErrConflict when one does.
func (o *Orchestrator) cancelUnheld(ctx context.Context, run store.Run, by core.PrincipalID, reason string) (held bool, err error) {
	claim, err := o.Store.ClaimRun(ctx, run.TenantID, run.ID, o.Owner+"/cancel", o.Lease)
	if err != nil {
		return errors.Is(err, core.ErrConflict), err
	}
	prior, err := o.loadProgress(ctx, run)
	if err == nil || errors.Is(err, errUnreadable) {
		run, err = o.Store.GetRun(ctx, run.TenantID, run.ID)
	}
	if err == nil && run.Status.Terminal() {
		err = fmt.Errorf("run %s already %s: %w", run.ID, run.Status, core.ErrConflict)
	}
	if err == nil {
		err = o.endUnexecuted(ctx, run, claim, prior, core.RunCanceled, "canceled while "+string(run.Status), cancelRequested(run, by, reason))
	}
	if err != nil {
		o.giveUp(ctx, claim)
	}
	return false, err
}

// execute is the main run loop.
func (o *Orchestrator) execute(ctx context.Context, runID core.RunID, in StartRunInput, st *runState, stopLease func()) {
	st.clock.enter()
	defer st.clock.leave()
	ctx, stopTimer := st.clock.withTimeout(ctx, in.Limits.MaxRuntime-in.ran)
	defer stopTimer()
	st.ctx = ctx

	stageOutputs := map[string]string{}
	var finalStatus core.RunStatus = core.RunSucceeded
	var failureReason string
	var runErr error

	ctx, span := o.startSpan(ctx, "run "+in.Workflow.Name,
		attribute.String("agentloop.run_id", string(runID)),
		attribute.String("agentloop.tenant_id", string(in.TenantID)),
		attribute.String("agentloop.session_id", string(in.SessionID)))
	defer func() {
		span.SetAttributes(attribute.String("agentloop.run_status", string(finalStatus)))
		var err error
		if finalStatus != core.RunSucceeded && failureReason != "" {
			err = errors.New(failureReason)
		}
		o.endSpan(span, err)
	}()
	log := o.Log.With("run_id", runID, "tenant_id", in.TenantID, "session_id", in.SessionID)
	if span.SpanContext().IsValid() {
		log = log.With("trace_id", span.SpanContext().TraceID().String())
	}
	log.InfoContext(ctx, "run started", "workflow", in.Workflow.Name)

	runnable := false
	if ctx.Err() != nil {
		finalStatus = core.RunCanceled
		failureReason = "canceled"
	} else {
		_ = o.commit(ctx, store.Change{RunID: runID, Run: store.RunUpdate{Status: core.RunRunning},
			Events: []core.Event{stateEvent(in.scope(runID, ""), core.RunRunning, "")}})
		runnable = true
	}

	stopIdleWatch := func() {}
	if o.IdleWarnAfter > 0 {
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() { o.watchIdle(ctx, stop, log, runID, in, st) })
		stopIdleWatch = func() { close(stop); wg.Wait() }
	}

	if runnable {
		history, err := o.sessionHistory(ctx, in, runID)
		if err != nil {
			err = fmt.Errorf("session history: %w", err)
		} else {
			withHistory := in
			withHistory.history = history
			err = o.runStages(ctx, runID, withHistory, in.plan, stageOutputs)
		}
		runErr = err
		switch {
		case err == nil:
		case errors.Is(err, errPaused), errors.Is(err, core.ErrBudgetExceeded):
			finalStatus = core.RunPaused
			failureReason = err.Error()
		case errors.Is(err, context.Canceled):
			finalStatus = core.RunCanceled
			failureReason = "canceled"
		case errors.Is(err, context.DeadlineExceeded):
			finalStatus = core.RunTimedOut
			failureReason = "deadline exceeded"
			if ctx.Err() == nil {
				failureReason = err.Error()
			}
		default:
			finalStatus = core.RunFailed
			failureReason = err.Error()
		}
	}

	usage := o.Budget.Snapshot(runID)
	usage.Runtime += st.clock.now()

	stopIdleWatch()
	stopLease()
	done := func() {
		o.LoopDet.Reset(runID)
		o.Budget.Forget(runID)
		if o.replay == nil { // ReExecute asks how the copy ended, maybe after it did
			o.unregister(runID)
		}
	}
	// Whatever stopped this execution, a run that got to its end or to a pause has that recorded.
	var final error
	if !st.interrupted(ctx) || finalStatus == core.RunSucceeded || finalStatus == core.RunPaused {
		output, _ := json.Marshal(stageOutputs)
		at := in.scope(runID, "")
		var events []core.Event
		if finalStatus == core.RunFailed || finalStatus == core.RunTimedOut {
			if runErr == nil {
				runErr = errors.New(failureReason)
			}
			events = append(events, errorEvent(at, core.VisibilityParticipant, runErr, map[string]any{"scope": "run"}))
		}
		withdrawn, err := o.withdrawAll(context.WithoutCancel(ctx), in.scope(runID, ""), st.token, in.prior)
		o.logErr(ctx, "cancel approvals left open", err, "run_id", runID)
		events = append(events, withdrawn...)
		final = o.commit(ctx, store.Change{
			RunID:  runID,
			Run:    store.RunUpdate{Status: finalStatus, Reason: failureReason, Usage: &usage, Output: output, Release: true},
			Tasks:  in.prior.abandoned(),
			Events: append(events, at.event(core.EvRunStateChanged, core.VisibilityPublic, map[string]any{"status": finalStatus, "failure_reason": failureReason})),
		})
	} else {
		final = context.Cause(ctx)
		switch {
		case errors.Is(final, errShutdown):
			_ = o.commit(ctx, store.Change{RunID: runID, Run: store.RunUpdate{Usage: &usage, Release: true}})
		case errors.Is(final, errStore):
			o.giveUp(ctx, store.Claim{TenantID: in.TenantID, RunID: runID, Token: st.token})
		}
	}
	if final != nil {
		finalStatus, failureReason = core.RunRunning, ""
		st.stopped = final
		done()
		level := slog.LevelWarn
		if errors.Is(final, errShutdown) || errors.Is(final, errParked) {
			level = slog.LevelInfo
		}
		log.Log(ctx, level, "run stopped here; another execution continues it", "cause", final)
		return
	}
	done()
	level := slog.LevelInfo
	if finalStatus == core.RunFailed {
		level = slog.LevelWarn
	}
	o.Metrics.Add("agentloop_runs_finished_total", 1, "status", string(finalStatus))
	o.Metrics.Observe("agentloop_run_duration_seconds", usage.Runtime.Seconds())
	log.Log(ctx, level, "run finished",
		"status", finalStatus,
		"failure_reason", failureReason,
		"duration", usage.Runtime,
		"prompt_tokens", usage.PromptTokens,
		"completion_tokens", usage.CompletionTokens,
		"model_calls", usage.ModelCalls,
		"tool_calls", usage.ToolCalls,
	)

	st.result = &Result{
		RunID:         runID,
		Status:        finalStatus,
		Outputs:       stageOutputs,
		Usage:         usage,
		FailureReason: failureReason,
	}
}

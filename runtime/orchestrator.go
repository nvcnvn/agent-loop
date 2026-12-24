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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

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
	Images   map[string]model.Image
	Limits   core.Limits
	Metadata map[string]any

	history []model.Message
	parent  core.RunID
	agents  map[string]Agent // the agents the run's tenant may use
	prior   *progress        // what earlier executions of the run stored; nil for a new run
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
	Model    string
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
	// MaxActiveRuns caps how many runs execute at once (zero means no cap); read at the first StartRun.
	MaxActiveRuns int
	// MaxQueuedRuns caps how many runs wait for a slot; read at the first StartRun.
	MaxQueuedRuns int
	// Concurrency bounds runs per tenant and workflow, model calls per agent, and executions per
	// tool; set it before the first StartRun. A run waiting for its tenant or workflow slot counts
	// toward MaxQueuedRuns.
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
	// Owner names this process in the run leases that keep each run to one process sharing the store; default host/pid.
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

	mu        sync.Mutex
	runs      map[core.RunID]*runState
	inflight  int            // admitted runs, from admit until queueAndExecute returns
	admitted  sync.WaitGroup // counts the same runs, for Shutdown
	closing   bool
	base      context.Context // parent of every run context; Shutdown cancels it
	stopRuns  context.CancelCauseFunc
	capacity  int // MaxActiveRuns+MaxQueuedRuns when slots was made
	slots     chan struct{}
	queued    atomic.Int64
	executing atomic.Int64
	sems      policy.Semaphores
	deltas    deltaHub
	// replayTools answers built-in questions during re-execution.
	replayTools tool.Executor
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
	open   int // approvals the run waits for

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
		Owner:              fmt.Sprintf("%s/%d", hostname(), os.Getpid()),
		Lease:              30 * time.Second,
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
		runs: map[core.RunID]*runState{},
	}
	o.base, o.stopRuns = context.WithCancelCause(context.Background())
	o.Metrics.Gauge("agentloop_runs_queued", func() float64 { return float64(o.QueuedRuns()) })
	o.Metrics.Gauge("agentloop_runs_executing", func() float64 { return float64(o.executing.Load()) })
	return o
}

// StartRun creates a run record and begins executing the workflow in a
// background goroutine. It returns immediately.
func (o *Orchestrator) StartRun(ctx context.Context, in StartRunInput) (core.RunID, error) {
	existing, err := o.prepareRun(ctx, &in)
	if err != nil || existing != "" {
		return existing, err
	}
	return o.createRun(ctx, in)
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
			return "", errors.New("give a workflow or a template, not both")
		}
		wf, ok := o.Workflows[in.Template]
		if !ok {
			return "", fmt.Errorf("workflow template %q: %w", in.Template, core.ErrNotFound)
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
		return "", err
	}
	if err := p.checkInput(in.Input); err != nil {
		return "", err
	}
	for _, stage := range in.Workflow.Stages {
		for _, step := range stage.Agents {
			for _, name := range step.Images {
				if _, ok := in.Images[name]; !ok {
					return "", fmt.Errorf("stage %q: agent %s shows image %q, which the run input lacks", stage.Name, step.Name, name)
				}
			}
		}
	}
	for name, img := range in.Images {
		if err := o.checkArtifactSize("image "+name, len(img.Data)); err != nil {
			return "", err
		}
	}
	in.plan = p
	return "", nil
}

// startedBefore returns the run that already used in's idempotency key, if any.
func (o *Orchestrator) startedBefore(ctx context.Context, in StartRunInput) (core.RunID, error) {
	if in.IdempotencyKey == "" {
		return "", nil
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

// createRun stores a prepared run and starts it.
func (o *Orchestrator) createRun(ctx context.Context, in StartRunInput) (core.RunID, error) {
	if err := o.admit(false); err != nil {
		return "", err
	}
	started := false
	defer func() {
		if !started {
			o.release()
		}
	}()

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
		Agents:         agentsToStore(in),
		Input:          input,
		Owner:          o.Owner,
		LeaseUntil:     time.Now().Add(o.Lease),
	}
	queued := stateEvent(in.scope(run.ID, ""), core.RunQueued, "started")
	queued.ActorID = in.PrincipalID
	change := store.Change{RunID: run.ID, Create: &run, Events: []core.Event{queued}}
	for name, img := range in.Images {
		change.Artifacts = append(change.Artifacts, store.Artifact{
			TenantID: in.TenantID, SessionID: in.SessionID, RunID: run.ID,
			Kind: inputImageKind, Name: name, MimeType: img.MimeType, Content: img.Data,
		})
	}
	runCtx, st, err := o.claim(run.ID, in.TenantID)
	if err != nil {
		return "", err
	}
	st.token = store.FirstToken
	o.Budget.Init(run.ID, in.Limits)
	st.link(change.Events)
	completeEvent(&change.Events[0])
	change.TenantID = in.TenantID
	if _, err := o.Store.Commit(ctx, change); err != nil {
		o.unclaim(run.ID, st)
		o.Budget.Forget(run.ID)
		// Another start with the same idempotency key may have come first.
		if existing, ferr := o.startedBefore(ctx, in); errors.Is(err, core.ErrConflict) && (existing != "" || ferr != nil) {
			return existing, ferr
		}
		return "", err
	}
	started = true
	go o.queueAndExecute(runCtx, run.ID, in, st)
	return run.ID, nil
}

// claim registers the run as executing in this process, or returns
// core.ErrConflict if it already is.
func (o *Orchestrator) claim(runID core.RunID, tenant core.TenantID) (context.Context, *runState, error) {
	parent := o.base
	if parent == nil {
		parent = context.Background()
	}
	runCtx, cancel := context.WithCancelCause(parent)
	st := &runState{
		lastAt: time.Now(), tenant: tenant, cancel: cancel, done: make(chan struct{}), outputs: map[string]string{},
		taskSpawned: map[core.TaskID]core.EventID{}, lastInStep: map[core.StepID]core.EventID{}, taskActor: map[core.TaskID]core.PrincipalID{},
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, running := o.runs[runID]; running {
		cancel(nil)
		return nil, nil, fmt.Errorf("run %s is already executing: %w", runID, core.ErrConflict)
	}
	o.runs[runID] = st
	return runCtx, st, nil
}

// unclaim undoes a claim whose run never started.
func (o *Orchestrator) unclaim(runID core.RunID, st *runState) {
	st.cancel(nil)
	o.mu.Lock()
	delete(o.runs, runID)
	o.mu.Unlock()
	close(st.done)
}

// Wait blocks until the tenant's run reaches a terminal state. A run this
// orchestrator is not executing is answered from the store.
func (o *Orchestrator) Wait(ctx context.Context, tenant core.TenantID, runID core.RunID) (Result, error) {
	o.mu.Lock()
	st := o.runs[runID]
	o.mu.Unlock()
	if st == nil || st.tenant != tenant {
		return o.storedResult(ctx, tenant, runID)
	}
	select {
	case <-ctx.Done():
		return Result{}, ctx.Err()
	case <-st.done:
		if st.result == nil {
			res, err := o.storedResult(ctx, tenant, runID)
			if st.stopped != nil && errors.Is(err, core.ErrNotFound) {
				err = fmt.Errorf("%w; it stopped here: %w", err, st.stopped)
			}
			return res, err
		}
		return *st.result, runError(st.result.Status, st.result.FailureReason)
	}
}

func (o *Orchestrator) storedResult(ctx context.Context, tenant core.TenantID, runID core.RunID) (Result, error) {
	run, err := o.Store.GetRun(ctx, tenant, runID)
	if err != nil {
		return Result{}, err
	}
	if !run.Status.Terminal() && run.Status != core.RunPaused {
		return Result{}, fmt.Errorf("run %s is %s but not executing here: %w", runID, run.Status, core.ErrNotFound)
	}
	res := Result{RunID: runID, Status: run.Status, Usage: run.Usage, FailureReason: run.FailureReason}
	if len(run.Output) > 0 {
		if err := json.Unmarshal(run.Output, &res.Outputs); err != nil {
			return Result{}, fmt.Errorf("run %s output: %w", runID, err)
		}
	}
	return res, runError(run.Status, run.FailureReason)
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

// ActiveRuns returns how many runs this orchestrator is executing or has queued.
func (o *Orchestrator) ActiveRuns() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.runs)
}

// Cancel signals the tenant's run to stop, recording who asked and why in an
// audit event. It returns immediately; Wait observes the terminal status. A
// run that already ended gives core.ErrConflict.
func (o *Orchestrator) Cancel(ctx context.Context, tenant core.TenantID, runID core.RunID, by core.PrincipalID, reason string) error {
	o.mu.Lock()
	st, ok := o.runs[runID]
	o.mu.Unlock()
	if ok && st.tenant == tenant {
		run, err := o.Store.GetRun(ctx, tenant, runID)
		if err != nil {
			return err
		}
		if run.Status.Terminal() {
			return fmt.Errorf("run %s already %s: %w", runID, run.Status, core.ErrConflict)
		}
		if err := o.auditCancel(ctx, run, by, reason); err != nil {
			return err
		}
		st.cancel(nil)
		return o.Store.RequestCancel(ctx, tenant, runID)
	}
	run, err := o.Store.GetRun(ctx, tenant, runID)
	if err != nil {
		return err
	}
	if run.Status.Terminal() {
		return fmt.Errorf("run %s already %s: %w", runID, run.Status, core.ErrConflict)
	}
	if run.Status == core.RunPaused {
		if err := o.cancelPaused(ctx, tenant, runID, by, reason); !errors.Is(err, core.ErrConflict) {
			return err
		}
	}
	if err := o.auditCancel(ctx, run, by, reason); err != nil {
		return err
	}
	// Another process executes the run, or will once it recovers it, and cancels it then.
	return o.Store.RequestCancel(ctx, tenant, runID)
}

// auditCancel records who asked to cancel a run and why.
func (o *Orchestrator) auditCancel(ctx context.Context, run store.Run, by core.PrincipalID, reason string) error {
	_, err := o.Store.Append(ctx, []core.Event{cancelRequested(run, by, reason)})
	return err
}

func cancelRequested(run store.Run, by core.PrincipalID, reason string) core.Event {
	at := scope{tenant: run.TenantID, session: run.SessionID, run: run.ID}
	ev := at.event(core.EvSystem, core.VisibilityAudit, map[string]any{"event": "run_cancel_requested", "reason": reason})
	ev.ActorID = by
	completeEvent(&ev)
	return ev
}

// cancelPaused cancels a paused run, holding its claim so it cannot be resumed meanwhile.
func (o *Orchestrator) cancelPaused(ctx context.Context, tenant core.TenantID, runID core.RunID, by core.PrincipalID, reason string) error {
	_, st, err := o.claim(runID, tenant)
	if err != nil {
		return err
	}
	defer o.unclaim(runID, st)
	claim, err := o.Store.ClaimRun(ctx, tenant, runID, o.Owner, o.Lease)
	if err != nil {
		return err
	}
	ended := false
	defer func() {
		if !ended {
			o.giveUp(ctx, tenant, runID, claim.Token)
		}
	}()
	run, err := o.Store.GetRun(ctx, tenant, runID)
	if err != nil {
		return err
	}
	if run.Status != core.RunPaused {
		return fmt.Errorf("run %s is %s, no longer paused: %w", runID, run.Status, core.ErrConflict)
	}
	const why = "canceled while paused"
	canceled := scope{tenant: tenant, session: run.SessionID, run: runID}.event(core.EvRunStateChanged, core.VisibilityPublic,
		map[string]any{"status": core.RunCanceled, "failure_reason": why})
	canceled.ActorID = by
	completeEvent(&canceled)
	_, err = o.Store.Commit(ctx, store.Change{
		TenantID: tenant, RunID: runID, Token: claim.Token,
		Run:    store.RunUpdate{Status: core.RunCanceled, Reason: why, Release: true},
		Events: []core.Event{cancelRequested(run, by, reason), canceled},
	})
	ended = err == nil
	return err
}

// execute is the main run loop.
func (o *Orchestrator) execute(ctx context.Context, runID core.RunID, in StartRunInput, st *runState, stopLease func()) {
	st.clock.enter()
	defer st.clock.leave()
	ctx, stopTimer := st.clock.withTimeout(ctx, in.Limits.MaxRuntime)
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
		failureReason = "canceled while queued"
	} else {
		_ = o.commit(ctx, store.Change{RunID: runID, Run: store.RunUpdate{Status: core.RunRunning},
			Events: []core.Event{stateEvent(in.scope(runID, ""), core.RunRunning, "")}})
		history, err := o.sessionHistory(ctx, in, runID)
		if err != nil {
			finalStatus = core.RunFailed
			failureReason = "session history: " + err.Error()
			runErr = fmt.Errorf("session history: %w", err)
		}
		in.history = history
		runnable = err == nil
	}

	stopIdleWatch := func() {}
	if o.IdleWarnAfter > 0 {
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() { o.watchIdle(ctx, stop, log, runID, in, st) })
		stopIdleWatch = func() { close(stop); wg.Wait() }
	}

	if runnable {
		err := o.runStages(ctx, runID, in, in.plan, stageOutputs)
		runErr = err
		switch {
		case err == nil:
		case errors.Is(err, errPaused):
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
		o.mu.Lock()
		delete(o.runs, runID)
		o.mu.Unlock()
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
		// Not released after a failed write: the lease then runs out first, and this start counts toward maxStalls.
		if errors.Is(final, errShutdown) {
			_ = o.commit(ctx, store.Change{RunID: runID, Run: store.RunUpdate{Usage: &usage, Release: true}})
		}
	}
	if final != nil {
		finalStatus, failureReason = core.RunRunning, ""
		st.stopped = final
		done()
		log.WarnContext(ctx, "run stopped before its end; another execution continues it", "cause", final)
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

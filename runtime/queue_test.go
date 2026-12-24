package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/policy"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
	"github.com/nvcnvn/agent-loop/tool"
)

// Acceptance: §Observability and Operations #4 – backpressure.
func TestRunsQueueThenOverload(t *testing.T) {
	release := make(chan struct{})
	orch, s, sid := setup(t, []runtime.Agent{{Name: "gated", Model: "m", Provider: gateProvider(release)}})
	orch.MaxActiveRuns, orch.MaxQueuedRuns = 1, 1
	ctx, cancel := waitCtx()
	defer cancel()
	start := func(maxRuntime time.Duration) (core.RunID, error) {
		return orch.StartRun(ctx, runtime.StartRunInput{
			SessionID: sid,
			Workflow:  runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "gated", Prompt: "x"}}}}},
			Limits:    core.Limits{MaxRuntime: maxRuntime},
		})
	}
	first, err := start(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for {
		run, err := s.GetRun(ctx, core.DefaultTenant, first)
		if err != nil {
			t.Fatal(err)
		}
		if run.Status == core.RunRunning {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("first run never started")
		}
		time.Sleep(time.Millisecond)
	}
	second, err := start(50 * time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := start(time.Minute); !errors.Is(err, core.ErrOverloaded) {
		t.Fatalf("third run err=%v want ErrOverloaded", err)
	}
	for orch.QueuedRuns() != 1 {
		if ctx.Err() != nil {
			t.Fatal("run never queued")
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if run, _ := s.GetRun(ctx, core.DefaultTenant, second); run.Status != core.RunQueued {
		t.Fatalf("queued run status=%s; its MaxRuntime must not run while it waits", run.Status)
	}
	close(release)
	for _, id := range []core.RunID{first, second} {
		if res, err := orch.Wait(ctx, core.DefaultTenant, id); err != nil {
			t.Fatalf("run %s: status=%s err=%v", id, res.Status, err)
		}
	}
	if _, err := start(time.Minute); err != nil {
		t.Fatalf("run after the queue drained: %v", err)
	}
}

func TestCancelQueuedRun(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	orch, _, sid := setup(t, []runtime.Agent{{Name: "gated", Model: "m", Provider: gateProvider(release)}})
	orch.MaxActiveRuns = 1
	ctx, cancel := waitCtx()
	defer cancel()
	wf := runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "gated", Prompt: "x"}}}}}
	if _, err := orch.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: wf}); err != nil {
		t.Fatal(err)
	}
	queued, err := orch.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: wf})
	if err != nil {
		t.Fatal(err)
	}
	for orch.QueuedRuns() != 1 {
		if ctx.Err() != nil {
			t.Fatal("run never queued")
		}
		time.Sleep(time.Millisecond)
	}
	if err := orch.Cancel(ctx, core.DefaultTenant, queued, "", "test"); err != nil {
		t.Fatal(err)
	}
	if res, _ := orch.Wait(ctx, core.DefaultTenant, queued); res.Status != core.RunCanceled {
		t.Fatalf("status=%s want canceled", res.Status)
	}
}

// Acceptance: §Concurrent Sub-Agent Workflow #4 – excess runs wait for their tenant or workflow slot.
func TestTenantAndWorkflowConcurrencyLimits(t *testing.T) {
	for _, tc := range []struct {
		name   string
		limits policy.ConcurrencyLimits
		other  func(*runtime.StartRunInput, core.SessionID)
	}{
		{"tenant", policy.ConcurrencyLimits{PerTenant: 1}, func(in *runtime.StartRunInput, sid core.SessionID) {
			in.TenantID, in.SessionID = "other-tenant", sid
		}},
		{"workflow", policy.ConcurrencyLimits{PerWorkflow: 1}, func(in *runtime.StartRunInput, _ core.SessionID) {
			in.Workflow.Name = "other-workflow"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(gateProvider)
			orch, s, sid := setup(t, []runtime.Agent{{Name: "gated", Model: "m", Provider: release}})
			orch.Concurrency = tc.limits
			ctx, cancel := waitCtx()
			defer cancel()
			otherSID, _ := s.CreateSession(ctx, store.Session{TenantID: "other-tenant", CreatedBy: core.DefaultPrincipal})
			in := func() runtime.StartRunInput {
				return runtime.StartRunInput{TenantID: core.DefaultTenant, SessionID: sid, Workflow: runtime.Workflow{
					Name:   "wf",
					Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "gated", Prompt: "x"}}}},
				}}
			}
			status := func(tenant core.TenantID, id core.RunID) core.RunStatus {
				run, _ := s.GetRun(ctx, tenant, id)
				return run.Status
			}
			awaitRunning := func(tenant core.TenantID, id core.RunID) {
				for status(tenant, id) != core.RunRunning {
					if ctx.Err() != nil {
						t.Fatalf("run %s never started", id)
					}
					time.Sleep(time.Millisecond)
				}
			}
			first, _ := orch.StartRun(ctx, in())
			awaitRunning(core.DefaultTenant, first)
			second, _ := orch.StartRun(ctx, in())
			otherIn := in()
			tc.other(&otherIn, otherSID)
			other, err := orch.StartRun(ctx, otherIn)
			if err != nil {
				t.Fatal(err)
			}
			awaitRunning(otherIn.TenantID, other)
			time.Sleep(20 * time.Millisecond)
			if got := status(core.DefaultTenant, second); got != core.RunQueued {
				t.Fatalf("second run status=%s want queued", got)
			}
			close(release)
			for _, r := range []struct {
				tenant core.TenantID
				id     core.RunID
			}{{core.DefaultTenant, first}, {core.DefaultTenant, second}, {otherIn.TenantID, other}} {
				if res, err := orch.Wait(ctx, r.tenant, r.id); err != nil {
					t.Fatalf("status=%s err=%v", res.Status, err)
				}
			}
		})
	}
}

// Acceptance: §Tool Calling #5 – exclusive tools are serialized across runs; tool groups are bounded.
func TestToolConcurrencyLimits(t *testing.T) {
	var mu sync.Mutex
	active, peak := map[string]int{}, map[string]int{}
	track := func(key string, d time.Duration) {
		mu.Lock()
		active[key]++
		peak[key] = max(peak[key], active[key])
		mu.Unlock()
		time.Sleep(d)
		mu.Lock()
		active[key]--
		mu.Unlock()
	}
	calls := []model.ToolCall{
		{ID: "1", Name: "read", Input: json.RawMessage(`{"n":1}`)},
		{ID: "2", Name: "read", Input: json.RawMessage(`{"n":2}`)},
		{ID: "3", Name: "read", Input: json.RawMessage(`{"n":3}`)},
		{ID: "4", Name: "lock", Input: json.RawMessage(`{}`)},
	}
	var agents []runtime.Agent
	var steps []runtime.AgentStep
	for _, name := range []string{"a", "b", "c"} {
		prov := model.NewMockProvider(model.MockResponse{ToolCalls: calls}, model.MockResponse{Content: "ok"})
		agents = append(agents, runtime.Agent{Name: name, Model: "m", Provider: prov, Tools: []string{"read", "lock"}})
		steps = append(steps, runtime.AgentStep{Name: name, Prompt: "x"})
	}
	orch, _, sid := setup(t, agents)
	orch.Concurrency = policy.ConcurrencyLimits{PerTool: 2}
	_ = orch.Tools.Register(core.ToolDefinition{Name: "read", Concurrency: core.ConcurrencyParallelRead}, tool.ExecutorFunc(func(context.Context, tool.Call) (tool.Result, error) {
		track("read", 20*time.Millisecond)
		return tool.Result{Output: json.RawMessage(`{}`)}, nil
	}))
	_ = orch.Tools.Register(core.ToolDefinition{Name: "lock", Concurrency: core.ConcurrencyExclusive}, tool.ExecutorFunc(func(context.Context, tool.Call) (tool.Result, error) {
		track("lock", 20*time.Millisecond)
		return tool.Result{Output: json.RawMessage(`{}`)}, nil
	}))
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow:  runtime.Workflow{Stages: []runtime.Stage{{Name: "fan", Kind: runtime.StageParallel, Agents: steps}}},
		Limits:    core.Limits{MaxConcurrent: 3},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := orch.Wait(ctx, core.DefaultTenant, runID); err != nil {
		t.Fatalf("status=%s err=%v", res.Status, err)
	}
	if peak["read"] != 2 || peak["lock"] != 1 {
		t.Fatalf("peak concurrency=%v want read=2 (PerTool) and lock=1 (exclusive)", peak)
	}
}

func TestPerAgentConcurrencyLimit(t *testing.T) {
	prov := &peakProvider{}
	orch, _, sid := setup(t, []runtime.Agent{{Name: "a", Model: "m", Provider: prov}})
	orch.Concurrency = policy.ConcurrencyLimits{PerAgent: 1}
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow: runtime.Workflow{Stages: []runtime.Stage{{Name: "fan", Kind: runtime.StageParallel, Agents: []runtime.AgentStep{
			{Name: "a", Prompt: "1"}, {Name: "a", Prompt: "2"}, {Name: "a", Prompt: "3"},
		}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := orch.Wait(ctx, core.DefaultTenant, runID); err != nil {
		t.Fatalf("status=%s err=%v", res.Status, err)
	}
	if prov.peak != 1 {
		t.Fatalf("peak concurrent model calls of agent a=%d want 1", prov.peak)
	}
}

type peakProvider struct {
	mu           sync.Mutex
	active, peak int
}

func (p *peakProvider) Name() string { return "peak" }
func (p *peakProvider) Capabilities(context.Context, string) (model.Capabilities, error) {
	return model.Capabilities{}, nil
}
func (p *peakProvider) Chat(context.Context, model.ChatRequest) (model.ChatResponse, error) {
	p.mu.Lock()
	p.active++
	p.peak = max(p.peak, p.active)
	p.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	p.mu.Lock()
	p.active--
	p.mu.Unlock()
	return model.ChatResponse{Message: model.Message{Role: model.RoleAssistant, Content: "ok"}}, nil
}

func TestToolGroupBoundedByMaxConcurrent(t *testing.T) {
	var mu sync.Mutex
	active, peak := 0, 0
	calls := []model.ToolCall{
		{ID: "1", Name: "read", Input: json.RawMessage(`{"n":1}`)},
		{ID: "2", Name: "read", Input: json.RawMessage(`{"n":2}`)},
		{ID: "3", Name: "read", Input: json.RawMessage(`{"n":3}`)},
	}
	prov := model.NewMockProvider(model.MockResponse{ToolCalls: calls}, model.MockResponse{Content: "ok"})
	orch, _, sid := setup(t, []runtime.Agent{{Name: "a", Model: "m", Provider: prov, Tools: []string{"read"}}})
	_ = orch.Tools.Register(core.ToolDefinition{Name: "read", Concurrency: core.ConcurrencyParallelRead}, tool.ExecutorFunc(func(context.Context, tool.Call) (tool.Result, error) {
		mu.Lock()
		active++
		peak = max(peak, active)
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		active--
		mu.Unlock()
		return tool.Result{Output: json.RawMessage(`{}`)}, nil
	}))
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow:  runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "a", Prompt: "x"}}}}},
		Limits:    core.Limits{MaxConcurrent: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := orch.Wait(ctx, core.DefaultTenant, runID); err != nil {
		t.Fatalf("status=%s err=%v", res.Status, err)
	}
	if peak != 2 {
		t.Fatalf("peak parallel tools=%d want 2 (MaxConcurrent)", peak)
	}
}

// modelCalled waits until the run has called a model.
func modelCalled(ctx context.Context, t *testing.T, s store.Store, run core.RunID) {
	t.Helper()
	for {
		events, _ := s.ListRunEvents(ctx, core.DefaultTenant, run, 0, 0)
		if slices.ContainsFunc(events, func(ev core.Event) bool { return ev.Type == core.EvModelStarted }) {
			return
		}
		if time.Sleep(time.Millisecond); ctx.Err() != nil {
			t.Fatal("no model was called")
		}
	}
}

// Acceptance: §Observability and Operations #3 – graceful shutdown drains runs.
func TestShutdownDrainsRuns(t *testing.T) {
	release := make(gateProvider)
	orch, s, sid := setup(t, []runtime.Agent{{Name: "gated", Model: "m", Provider: release}})
	ctx, cancel := waitCtx()
	defer cancel()
	in := runtime.StartRunInput{SessionID: sid, Workflow: runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "gated", Prompt: "x"}}}}}}
	runID, err := orch.StartRun(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	modelCalled(ctx, t, s, runID)
	shutdown := make(chan error, 1)
	go func() { shutdown <- orch.Shutdown(ctx) }()
	for {
		if _, err := orch.StartRun(ctx, in); errors.Is(err, core.ErrOverloaded) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case err := <-shutdown:
		t.Fatalf("shutdown returned before the run finished: %v", err)
	default:
	}
	close(release)
	if err := <-shutdown; err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if res, err := orch.Wait(ctx, core.DefaultTenant, runID); err != nil || res.Status != core.RunSucceeded {
		t.Fatalf("drained run status=%s err=%v", res.Status, err)
	}
}

// Acceptance: §Observability and Operations #3 – runs left at the deadline resume after restart.
func TestShutdownCheckpointsRunsForRecovery(t *testing.T) {
	release := make(gateProvider)
	orch, s, sid := setup(t, []runtime.Agent{{Name: "gated", Model: "m", Provider: release}})
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "gated", Prompt: "x"}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	modelCalled(ctx, t, s, runID)
	short, stop := context.WithTimeout(ctx, 30*time.Millisecond)
	defer stop()
	if err := orch.Shutdown(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown err=%v want DeadlineExceeded", err)
	}
	run, err := s.GetRun(ctx, core.DefaultTenant, runID)
	if err != nil || run.Status.Terminal() {
		t.Fatalf("checkpointed run=%+v err=%v; want it left unfinished", run, err)
	}
	events, err := s.ListRunEvents(ctx, core.DefaultTenant, runID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		var p struct{ Status core.RunStatus }
		if ev.Type == core.EvRunStateChanged && json.Unmarshal(ev.Payload, &p) == nil && p.Status.Terminal() {
			t.Fatalf("terminal event written for a checkpointed run: %s", ev.Payload)
		}
	}

	restarted := runtime.NewOrchestrator(s, orch.Tools, []runtime.Agent{{Name: "gated", Model: "m", Provider: release}})
	close(release)
	if n, err := restarted.Recover(ctx); err != nil || n != 1 {
		t.Fatalf("recovered %d err=%v", n, err)
	}
	if res, err := restarted.Wait(ctx, core.DefaultTenant, runID); err != nil || res.Status != core.RunSucceeded {
		t.Fatalf("recovered run status=%s err=%v", res.Status, err)
	}
}

func TestShutdownLeavesQueuedRunQueued(t *testing.T) {
	release := make(gateProvider)
	defer close(release)
	orch, s, sid := setup(t, []runtime.Agent{{Name: "gated", Model: "m", Provider: release}})
	orch.MaxActiveRuns = 1
	ctx, cancel := waitCtx()
	defer cancel()
	in := runtime.StartRunInput{SessionID: sid, Workflow: runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "gated", Prompt: "x"}}}}}}
	first, _ := orch.StartRun(ctx, in)
	modelCalled(ctx, t, s, first)
	queued, err := orch.StartRun(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	short, stop := context.WithTimeout(ctx, 30*time.Millisecond)
	defer stop()
	if err := orch.Shutdown(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown err=%v", err)
	}
	for id, want := range map[core.RunID]core.RunStatus{first: core.RunRunning, queued: core.RunQueued} {
		if run, err := s.GetRun(ctx, core.DefaultTenant, id); err != nil || run.Status != want {
			t.Fatalf("run status=%s err=%v want %s", run.Status, err, want)
		}
	}
}

// gateProvider answers "done" once its channel is closed.
type gateProvider chan struct{}

func (gateProvider) Name() string { return "gate" }
func (gateProvider) Capabilities(context.Context, string) (model.Capabilities, error) {
	return model.Capabilities{}, nil
}
func (g gateProvider) Chat(ctx context.Context, _ model.ChatRequest) (model.ChatResponse, error) {
	select {
	case <-ctx.Done():
		return model.ChatResponse{}, ctx.Err()
	case <-g:
		return model.ChatResponse{Message: model.Message{Role: model.RoleAssistant, Content: "done"}}, nil
	}
}

type slowProvider struct{ delay time.Duration }

func (s *slowProvider) Name() string { return "slow" }
func (s *slowProvider) Capabilities(_ context.Context, _ string) (model.Capabilities, error) {
	return model.Capabilities{}, nil
}
func (s *slowProvider) Chat(ctx context.Context, _ model.ChatRequest) (model.ChatResponse, error) {
	select {
	case <-ctx.Done():
		return model.ChatResponse{}, ctx.Err()
	case <-time.After(s.delay):
		return model.ChatResponse{Message: model.Message{Role: model.RoleAssistant, Content: "slow"}}, nil
	}
}

const noSpace = "no space left on device"

// readOnly is a store that still hands out runs but takes no other writes.
type readOnly struct {
	store.Store
	broken atomic.Bool
	claims atomic.Int32
}

func (s *readOnly) NextRun(ctx context.Context, w store.Worker) (store.Claim, error) {
	c, err := s.Store.NextRun(ctx, w)
	if err == nil {
		s.claims.Add(1)
	}
	return c, err
}

func (s *readOnly) Commit(ctx context.Context, c store.Change) ([]core.Event, error) {
	if s.broken.Load() {
		return nil, errors.New(noSpace)
	}
	return s.Store.Commit(ctx, c)
}

func TestRunThatCannotBeReleasedIsNotClaimedInALoop(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := &readOnly{Store: store.NewMemStore()}
	run, err := s.CreateRun(ctx, store.Run{TenantID: core.DefaultTenant, SessionID: newSession(t, s), Status: core.RunQueued, Limits: core.Limits{}.Defaults(),
		Workflow: json.RawMessage(`{"stages":[{"name":"s","agents":[{"name":"a","prompt":"x"}]}]}`), Agents: json.RawMessage(`{"a":{"name":"a","model":"m","max_tool_loops":4}}`)})
	if err != nil {
		t.Fatal(err)
	}
	s.broken.Store(true)
	o := oneAgent(t, s, "o", func(model.ChatRequest) model.ChatResponse { return answer("done") }, newEffects())
	o.Lease = 100 * time.Millisecond
	serving, stop := context.WithCancel(ctx)
	defer stop()
	go o.Serve(serving)
	time.Sleep(10 * o.Lease)
	if n := s.claims.Load(); n < 2 || n > 25 {
		t.Errorf("claimed %d times in 10 leases", n)
	}
	s.broken.Store(false)
	res, err := o.Wait(ctx, core.DefaultTenant, run)
	for err != nil && strings.Contains(err.Error(), noSpace) { // of an attempt that began before
		res, err = o.Wait(ctx, core.DefaultTenant, run)
	}
	if err != nil || res.Outputs["s"] != "done" {
		t.Fatalf("%+v %v", res, err)
	}
}

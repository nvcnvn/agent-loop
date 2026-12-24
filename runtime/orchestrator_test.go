package runtime_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
	"github.com/nvcnvn/agent-loop/tool"
)

func setup(t *testing.T, agents []runtime.Agent) (*runtime.Orchestrator, store.Store, core.SessionID) {
	t.Helper()
	s := store.NewMemStore()
	reg := tool.NewRegistry()
	if err := tool.RegisterBuiltins(reg); err != nil {
		t.Fatal(err)
	}
	orch := runtime.NewOrchestrator(s, reg, agents)
	sid, err := s.CreateSession(context.Background(), store.Session{
		TenantID:  core.DefaultTenant,
		CreatedBy: core.DefaultPrincipal,
	})
	if err != nil {
		t.Fatal(err)
	}
	return orch, s, sid
}

func waitCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 5*time.Second)
}

// Acceptance: §Session and Run Lifecycle #1 – simple sequential run.
func TestSequentialRunSucceeds(t *testing.T) {
	prov := model.NewMockProvider(model.MockResponse{Content: "hi"})
	orch, _, sid := setup(t, []runtime.Agent{
		{Name: "echo", Model: "mock", Provider: prov},
	})

	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow: runtime.Workflow{
			Stages: []runtime.Stage{{
				Name:   "reply",
				Kind:   runtime.StageSequential,
				Agents: []runtime.AgentStep{{Name: "echo", Prompt: "say hi"}},
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := orch.Wait(ctx, core.DefaultTenant, runID)
	if err != nil {
		t.Fatalf("wait: %v (status=%s reason=%s)", err, res.Status, res.FailureReason)
	}
	if res.Status != core.RunSucceeded {
		t.Fatalf("status=%s want succeeded", res.Status)
	}
	if got := res.Outputs["reply"]; got != "hi" {
		t.Fatalf("output=%q", got)
	}
}

func TestRunLifecycleIsLogged(t *testing.T) {
	prov := model.NewMockProvider(model.MockResponse{Content: "hi"})
	orch, _, sid := setup(t, []runtime.Agent{{Name: "echo", Model: "mock", Provider: prov}})
	var buf bytes.Buffer
	orch.Log = slog.New(slog.NewJSONHandler(&buf, nil))
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow:  runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "echo", Prompt: "x"}}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orch.Wait(ctx, core.DefaultTenant, runID); err != nil {
		t.Fatal(err)
	}
	var finished map[string]any
	for line := range strings.Lines(buf.String()) {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		if rec["msg"] == "run finished" {
			finished = rec
		}
	}
	if finished == nil || finished["run_id"] != string(runID) || finished["status"] != string(core.RunSucceeded) {
		t.Fatalf("missing run finished record: %s", buf.String())
	}
}

// Acceptance: §Session and Run Lifecycle #5 – agents see earlier session messages.
func TestRunSeesEarlierSessionMessages(t *testing.T) {
	prov := model.NewMockProvider(
		model.MockResponse{Content: "first answer"},
		model.MockResponse{Content: "second answer"},
		model.MockResponse{Content: "reviewed"},
		model.MockResponse{Content: "capped"},
	)
	orch, s, sid := setup(t, []runtime.Agent{
		{Name: "a", Model: "m", Provider: prov, Instructions: "be brief"},
		{Name: "b", Model: "m", Provider: prov},
	})
	ctx, cancel := waitCtx()
	defer cancel()
	for _, m := range []store.MessageProjection{
		{SessionID: sid, Role: "user", Visibility: core.VisibilityParticipant, Content: "my name is Ada"},
		{SessionID: sid, Role: "assistant", Visibility: core.VisibilityParticipant, Content: "posted as assistant"},
	} {
		if err := s.AddMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	start := func(stage runtime.Stage) {
		t.Helper()
		runID, err := orch.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: runtime.Workflow{Stages: []runtime.Stage{stage}}})
		if err != nil {
			t.Fatal(err)
		}
		if res, err := orch.Wait(ctx, core.DefaultTenant, runID); err != nil {
			t.Fatalf("status=%s err=%v", res.Status, err)
		}
	}
	start(runtime.Stage{Name: "s", Agents: []runtime.AgentStep{{Name: "a", Prompt: "hello"}}})
	start(runtime.Stage{Name: "s", Agents: []runtime.AgentStep{{Name: "a", Prompt: "what is my name?"}, {Name: "b", Prompt: "review"}}})

	render := func(msgs []model.Message) string {
		var parts []string
		for _, m := range msgs {
			parts = append(parts, m.Role+":"+m.Content)
		}
		return strings.Join(parts, " | ")
	}
	orch.MaxHistoryMessages = 1
	start(runtime.Stage{Name: "s", Agents: []runtime.AgentStep{{Name: "b", Prompt: "last"}}})

	calls := prov.Calls()
	for i, want := range []string{
		"system:be brief | user:my name is Ada | user:posted as assistant | user:hello",
		"system:be brief | user:my name is Ada | user:posted as assistant | assistant:first answer | user:what is my name?",
		"user:my name is Ada | user:posted as assistant | assistant:first answer | user:review",
		"assistant:reviewed | user:last",
	} {
		if got := render(calls[i].Messages); got != want {
			t.Fatalf("call %d messages:\n got %s\nwant %s", i, got, want)
		}
	}
}

func TestUsagePersistedDuringRunAndStateReleased(t *testing.T) {
	prov := model.NewMockProvider(
		model.MockResponse{ToolCalls: []model.ToolCall{{ID: "1", Name: "probe", Input: json.RawMessage(`{}`)}}},
		model.MockResponse{Content: "done"},
	)
	orch, s, sid := setup(t, []runtime.Agent{{Name: "ag", Model: "m", Provider: prov, Tools: []string{"probe"}}})
	var midRun core.Usage
	_ = orch.Tools.Register(core.ToolDefinition{Name: "probe"}, tool.ExecutorFunc(func(ctx context.Context, c tool.Call) (tool.Result, error) {
		run, err := s.GetRun(ctx, c.TenantID, c.RunID)
		midRun = run.Usage
		return tool.Result{Output: json.RawMessage(`{}`)}, err
	}))
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow:  runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "ag", Prompt: "x"}}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orch.Wait(ctx, core.DefaultTenant, runID); err != nil {
		t.Fatal(err)
	}
	if midRun.ModelCalls != 1 || midRun.ToolCalls != 1 || midRun.SubAgents != 1 {
		t.Fatalf("usage stored mid-run=%+v", midRun)
	}
	if orch.ActiveRuns() != 0 {
		t.Fatalf("active runs=%d after the run ended", orch.ActiveRuns())
	}
	if u := orch.Budget.Snapshot(runID); u != (core.Usage{}) {
		t.Fatalf("budget still tracks the finished run: %+v", u)
	}
	res, err := orch.Wait(ctx, core.DefaultTenant, runID)
	if err != nil || res.Status != core.RunSucceeded || res.Outputs["s"] != "done" || res.Usage.ModelCalls != 2 {
		t.Fatalf("Wait on finished run: %+v err=%v", res, err)
	}
	if _, err := orch.Wait(ctx, "other-tenant", runID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-tenant Wait err=%v", err)
	}
}

// Acceptance: §Observability and Operations #2 – metrics.
func TestRunMetrics(t *testing.T) {
	prov := model.NewMockProvider(
		model.MockResponse{ToolCalls: []model.ToolCall{
			{ID: "1", Name: "echo", Input: json.RawMessage(`{"text":"a"}`)},
			{ID: "2", Name: "nope", Input: json.RawMessage(`{}`)},
		}, Usage: core.Usage{PromptTokens: 10, CompletionTokens: 3, TotalTokens: 13, CostUnits: 2}},
		model.MockResponse{Content: "done", Usage: core.Usage{PromptTokens: 20, CompletionTokens: 5, TotalTokens: 25}},
	)
	orch, _, sid := setup(t, []runtime.Agent{{Name: "ag", Model: "m", Provider: prov, Tools: []string{"echo"}}})
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow:  runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "ag", Prompt: "x"}}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orch.Wait(ctx, core.DefaultTenant, runID); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	orch.Metrics.WriteText(&b)
	for _, want := range []string{
		`agentloop_runs_finished_total{status="succeeded"} 1`,
		`agentloop_run_duration_seconds_count 1`,
		`agentloop_model_calls_total{model="m",outcome="ok"} 2`,
		`agentloop_model_call_duration_seconds_count{model="m"} 2`,
		`agentloop_tokens_total{model="m",type="prompt"} 30`,
		`agentloop_tokens_total{model="m",type="completion"} 8`,
		`agentloop_cost_units_total{model="m"} 2`,
		`agentloop_tool_calls_total{tool="echo",outcome="ok"} 1`,
		`agentloop_tool_calls_total{tool="unknown",outcome="error"} 1`,
		`agentloop_tool_call_duration_seconds_count{tool="echo"} 1`,
		"agentloop_runs_queued 0",
		"agentloop_runs_executing 0",
	} {
		if !strings.Contains(b.String(), want+"\n") {
			t.Fatalf("missing %q in:\n%s", want, b.String())
		}
	}
}

// Acceptance: §Session and Run Lifecycle #2 – idempotency.
func TestIdempotentStartRun(t *testing.T) {
	prov := model.NewMockProvider(
		model.MockResponse{Content: "ok"},
		model.MockResponse{Content: "ok2"},
	)
	orch, _, sid := setup(t, []runtime.Agent{{Name: "a", Model: "m", Provider: prov}})
	ctx, cancel := waitCtx()
	defer cancel()
	in := runtime.StartRunInput{
		SessionID:      sid,
		IdempotencyKey: "fixed",
		Workflow: runtime.Workflow{Stages: []runtime.Stage{{
			Name:   "s",
			Agents: []runtime.AgentStep{{Name: "a", Prompt: "x"}},
		}}},
	}
	r1, err := orch.StartRun(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := orch.StartRun(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if r1 != r2 {
		t.Fatalf("idempotent start returned different IDs: %s vs %s", r1, r2)
	}
}

func TestStartRunCapsClientLimits(t *testing.T) {
	pa := model.NewMockProvider(model.MockResponse{Content: "A"})
	pb := model.NewMockProvider(model.MockResponse{Content: "B"})
	orch, s, sid := setup(t, []runtime.Agent{
		{Name: "a", Model: "m", Provider: pa},
		{Name: "b", Model: "m", Provider: pb},
	})
	orch.MaxLimits = core.Limits{MaxToolCalls: 8, MaxRuntime: time.Minute}
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow: runtime.Workflow{Stages: []runtime.Stage{{
			Name:   "fan",
			Kind:   runtime.StageParallel,
			Agents: []runtime.AgentStep{{Name: "a", Prompt: "x"}, {Name: "b", Prompt: "y"}},
		}}},
		Limits: core.Limits{MaxToolCalls: 1 << 30, MaxRuntime: 1000 * time.Hour, MaxConcurrent: -1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := orch.Wait(ctx, core.DefaultTenant, runID); err != nil || res.Status != core.RunSucceeded {
		t.Fatalf("status=%s err=%v", res.Status, err)
	}
	run, err := s.GetRun(ctx, core.DefaultTenant, runID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Limits.MaxToolCalls != 8 || run.Limits.MaxRuntime != time.Minute || run.Limits.MaxConcurrent <= 0 {
		t.Fatalf("limits not capped: %+v", run.Limits)
	}
}

// Acceptance: §Budget and Safety #4 – an agent that keeps giving near-identical
// rejected answers fails before its tool-loop cap, while one that fixes its
// answer succeeds however similar the fix is.
func TestNearIdenticalRepliesFailTheRun(t *testing.T) {
	same := model.MockResponse{Content: `{"total": "about forty"}`}
	prov := model.NewMockProvider(same, same, same, same, same, same)
	orch, s, sid := setup(t, []runtime.Agent{{Name: "ag", Model: "m", Provider: prov, MaxToolLoops: 6}})
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: runtime.Workflow{Stages: []runtime.Stage{{
		Name: "s", Agents: []runtime.AgentStep{{Name: "ag", Prompt: "x"}},
		OutputSchema: json.RawMessage(`{"type":"object","properties":{"total":{"type":"number"}},"required":["total"]}`),
	}}}})
	if err != nil {
		t.Fatal(err)
	}
	res, _ := orch.Wait(ctx, core.DefaultTenant, runID)
	if res.Status != core.RunFailed || !strings.Contains(res.FailureReason, "3 near-identical rejected answers") || len(prov.Calls()) != 3 {
		t.Fatalf("status=%s reason=%q model calls=%d", res.Status, res.FailureReason, len(prov.Calls()))
	}
	events, _ := s.ListRunEvents(ctx, core.DefaultTenant, runID, 0, 0)
	var audited, coded bool
	for _, ev := range events {
		audited = audited || ev.Visibility == core.VisibilityAudit && strings.Contains(string(ev.Payload), `"event":"loop_detected"`)
		coded = coded || ev.Type == core.EvError && strings.Contains(string(ev.Payload), `"code":"loop_detected"`)
	}
	if !audited || !coded {
		t.Fatalf("loop_detected audit event=%v error code=%v", audited, coded)
	}

	fixed := model.NewMockProvider(same, same, model.MockResponse{Content: `{"total": 40}`})
	orch, _, sid = setup(t, []runtime.Agent{{Name: "ag", Model: "m", Provider: fixed, MaxToolLoops: 6}})
	runID, err = orch.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: runtime.Workflow{Stages: []runtime.Stage{{
		Name: "s", Agents: []runtime.AgentStep{{Name: "ag", Prompt: "x"}},
		OutputSchema: json.RawMessage(`{"type":"object","properties":{"total":{"type":"number"}},"required":["total"]}`),
	}}}})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := orch.Wait(ctx, core.DefaultTenant, runID); err != nil || res.Outputs["s"] != `{"total": 40}` {
		t.Fatalf("fixed answer: %+v %v", res, err)
	}
}

// Acceptance: §Persistence and Replay #2 – strict replay reconstructs status.
func TestStrictReplay(t *testing.T) {
	prov := model.NewMockProvider(model.MockResponse{Content: "hi"})
	orch, s, sid := setup(t, []runtime.Agent{{Name: "echo", Model: "m", Provider: prov}})
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow: runtime.Workflow{Stages: []runtime.Stage{{
			Name:   "s",
			Agents: []runtime.AgentStep{{Name: "echo", Prompt: "p"}},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orch.Wait(ctx, core.DefaultTenant, runID); err != nil {
		t.Fatal(err)
	}
	res, err := runtime.Replay(ctx, s, core.DefaultTenant, runID)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if res.Status != core.RunSucceeded {
		t.Fatalf("replay status=%s", res.Status)
	}
}

// Acceptance: §Budget and Safety #1 – stop run when tool-call budget exhausted.
func TestBudgetExceededStopsRun(t *testing.T) {
	echoCall := func(text, id string) model.ToolCall {
		raw, _ := json.Marshal(map[string]string{"text": text})
		return model.ToolCall{ID: id, Name: "echo", Input: raw}
	}
	prov := model.NewMockProvider(
		model.MockResponse{ToolCalls: []model.ToolCall{echoCall("a", "1"), echoCall("b", "2"), echoCall("c", "3")}},
		model.MockResponse{Content: "never reached"},
	)
	orch, _, sid := setup(t, []runtime.Agent{
		{Name: "ag", Model: "m", Provider: prov, Tools: []string{"echo"}},
	})
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow: runtime.Workflow{Stages: []runtime.Stage{{
			Name:   "s",
			Agents: []runtime.AgentStep{{Name: "ag", Prompt: "x"}},
		}}},
		Limits: core.Limits{MaxToolCalls: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := orch.Wait(ctx, core.DefaultTenant, runID)
	if err == nil || res.Status != core.RunPaused {
		t.Fatalf("the run went on: %s", res.Status)
	}
	if !strings.Contains(err.Error(), "tool calls") {
		t.Fatalf("expected tool-call budget message, got %v", err)
	}
}

// Acceptance: §Safety – loop detector catches repeated identical tool calls.
func TestLoopDetectorTripsOnRepeats(t *testing.T) {
	echoCall := func() model.ToolCall {
		raw, _ := json.Marshal(map[string]string{"text": "same"})
		return model.ToolCall{ID: "1", Name: "echo", Input: raw}
	}
	resps := make([]model.MockResponse, 0, 8)
	for i := 0; i < 8; i++ {
		resps = append(resps, model.MockResponse{ToolCalls: []model.ToolCall{echoCall()}})
	}
	prov := model.NewMockProvider(resps...)
	orch, _, sid := setup(t, []runtime.Agent{
		{Name: "ag", Model: "m", Provider: prov, Tools: []string{"echo"}, MaxToolLoops: 8},
	})
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow: runtime.Workflow{Stages: []runtime.Stage{{
			Name:   "s",
			Agents: []runtime.AgentStep{{Name: "ag", Prompt: "x"}},
		}}},
		Limits: core.Limits{MaxToolCalls: 32, MaxModelCalls: 32},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = orch.Wait(ctx, core.DefaultTenant, runID)
	if err == nil || !strings.Contains(err.Error(), "identical calls") {
		t.Fatalf("expected loop detection, got %v", err)
	}
}

// Acceptance: §Session and Run Lifecycle #3 – cancellation.
func TestCancelStopsRun(t *testing.T) {
	// Slow provider: blocks until ctx cancellation.
	slow := &slowProvider{delay: 2 * time.Second}
	orch, _, sid := setup(t, []runtime.Agent{{Name: "slow", Model: "m", Provider: slow}})
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow: runtime.Workflow{Stages: []runtime.Stage{{
			Name:   "s",
			Agents: []runtime.AgentStep{{Name: "slow", Prompt: "x"}},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		if err := orch.Cancel(context.Background(), core.DefaultTenant, runID, "", "test"); err != nil {
			t.Error(err)
		}
	}()
	res, _ := orch.Wait(ctx, core.DefaultTenant, runID)
	if res.Status != core.RunCanceled && res.Status != core.RunFailed {
		t.Fatalf("expected canceled/failed, got %s", res.Status)
	}
}

// Acceptance: §Security #1 – cross-tenant run cancellation.
func TestCancelIgnoresOtherTenant(t *testing.T) {
	slow := &slowProvider{delay: 200 * time.Millisecond}
	orch, _, sid := setup(t, []runtime.Agent{{Name: "slow", Model: "m", Provider: slow}})
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow: runtime.Workflow{Stages: []runtime.Stage{{
			Name:   "s",
			Agents: []runtime.AgentStep{{Name: "slow", Prompt: "x"}},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := orch.Cancel(ctx, "other-tenant", runID, "", "test"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-tenant cancel err=%v want ErrNotFound", err)
	}
	res, err := orch.Wait(ctx, core.DefaultTenant, runID)
	if err != nil || res.Status != core.RunSucceeded {
		t.Fatalf("status=%s err=%v want succeeded", res.Status, err)
	}
}

// Acceptance: §Budget and Safety #5 – long idle wait emits a diagnostic event.
func TestIdleWaitEmitsDiagnostic(t *testing.T) {
	orch, s, sid := setup(t, []runtime.Agent{{Name: "slow", Model: "m", Provider: &slowProvider{delay: 300 * time.Millisecond}}})
	orch.IdleWarnAfter = 50 * time.Millisecond
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow:  runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "slow", Prompt: "x"}}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := orch.Wait(ctx, core.DefaultTenant, runID); err != nil {
		t.Fatalf("status=%s err=%v", res.Status, err)
	}
	events, err := s.ListRunEvents(ctx, core.DefaultTenant, runID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var idleWaits int
	for i, ev := range events {
		var p struct {
			Event     string
			LastEvent string `json:"last_event"`
		}
		_ = json.Unmarshal(ev.Payload, &p)
		if ev.Type == core.EvSystem && p.Event == "idle_wait" {
			idleWaits++
			if p.LastEvent != core.EvModelStarted {
				t.Fatalf("idle_wait last_event=%q want %s", p.LastEvent, core.EvModelStarted)
			}
		}
		if i == len(events)-1 && ev.Type != core.EvRunStateChanged {
			t.Fatalf("last event is %s, want the terminal run_state_changed", ev.Type)
		}
	}
	if idleWaits == 0 {
		t.Fatal("no idle_wait event")
	}
}

func TestEveryEventNamesItsActor(t *testing.T) {
	prov := model.NewMockProvider(
		model.MockResponse{ToolCalls: []model.ToolCall{
			{ID: "1", Name: "echo", Input: json.RawMessage(`{"text":"x"}`)},
			{ID: "2", Name: "delegate", Input: json.RawMessage(`{"agent":"helper","task":"help"}`)},
		}},
		model.MockResponse{Content: "helped"},
		model.MockResponse{Content: "done"},
	)
	orch, s, sid := setup(t, []runtime.Agent{
		{Name: "lead", Model: "m", Provider: prov, Tools: []string{"echo"}, Children: []string{"helper"}},
		{Name: "helper", Model: "m", Provider: prov},
	})
	orch.Policy.ApprovalRequired = []string{"echo"}
	starter, approver := core.PrincipalID("00000000-0000-0000-0000-0000000000a1"), core.PrincipalID("00000000-0000-0000-0000-0000000000a2")
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid, PrincipalID: starter,
		Workflow: runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "lead", Prompt: "x"}}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ResolveApproval(ctx, core.DefaultTenant, awaitApprovalRequest(t, s, runID), "approved", approver, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := orch.Wait(ctx, core.DefaultTenant, runID); err != nil {
		t.Fatal(err)
	}
	run, err := s.GetRun(ctx, core.DefaultTenant, runID)
	if err != nil || run.StartedBy != starter {
		t.Fatalf("started_by=%q err=%v", run.StartedBy, err)
	}
	events, err := s.ListRunEvents(ctx, core.DefaultTenant, runID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	lead, helper := core.AgentPrincipal("lead"), core.AgentPrincipal("helper")
	taskAgent := map[core.TaskID]core.PrincipalID{}
	for _, ev := range events {
		if ev.ActorID == "" {
			t.Fatalf("%s has no actor", ev.Type)
		}
		var p struct {
			Agent  string
			Tool   string
			Status string
			Reason string
		}
		_ = json.Unmarshal(ev.Payload, &p)
		want := core.SystemPrincipal
		switch {
		case ev.Type == core.EvRunStateChanged && p.Reason == "started":
			want = starter
		case ev.Type == core.EvApprovalRes:
			want = approver
		case ev.Type == core.EvTaskSpawned && p.Agent == "lead":
			taskAgent[ev.TaskID] = lead
		case ev.Type == core.EvTaskSpawned:
			want = lead
			taskAgent[ev.TaskID] = helper
		}
		if ev.Type != core.EvTaskSpawned && ev.TaskID != "" && ev.Type != core.EvApprovalRes {
			want = taskAgent[ev.TaskID]
		}
		if ev.ActorID != want {
			t.Errorf("%s %s: actor %s, want %s", ev.Type, ev.Payload, ev.ActorID, want)
		}
	}
	if len(taskAgent) != 2 {
		t.Fatalf("tasks: %v", taskAgent)
	}
}

func TestStartRunSaysWhenTheCallerIsWrong(t *testing.T) {
	o, _, sid := setup(t, []runtime.Agent{{Name: "a", Model: "m", Provider: model.NewMockProvider()}})
	o.MaxArtifactBytes = 10
	asking := oneStage("a")
	asking.InputSchema = json.RawMessage(`{"type":"object","required":["q"]}`)
	looking := oneStage("a")
	looking.Stages[0].Agents[0].Images = []string{"chart"}
	for name, in := range map[string]runtime.StartRunInput{
		"no stages":     {},
		"input":         {Workflow: asking},
		"image missing": {Workflow: looking},
		"image too big": {Workflow: oneStage("a"), Images: map[string]model.Image{"x": {MimeType: "image/png", Data: make([]byte, 11)}}},
		"on_active":     {Workflow: oneStage("a"), OnActive: "maybe"},
		"key not UTF-8": {Workflow: oneStage("a"), IdempotencyKey: "\xff"},
		"key too long":  {Workflow: oneStage("a"), IdempotencyKey: strings.Repeat("k", 1025)},
		"two workflows": {Workflow: oneStage("a"), Template: "t"},
		"unknown agent": {Workflow: oneStage("b")},
	} {
		in.SessionID = sid
		if _, err := o.StartRun(t.Context(), in); !errors.Is(err, core.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

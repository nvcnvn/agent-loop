package runtime_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/observe"
	"github.com/nvcnvn/agent-loop/policy"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/tool"
)

// Acceptance: §Tool Calling #4 – parallel read-only tool calls fan in.
func TestParallelToolCalls(t *testing.T) {
	// Model first asks for two parallel echo calls, then returns final answer.
	echoCall := func(text, id string) model.ToolCall {
		raw, _ := json.Marshal(map[string]string{"text": text})
		return model.ToolCall{ID: id, Name: "echo", Input: raw}
	}
	prov := model.NewMockProvider(
		model.MockResponse{ToolCalls: []model.ToolCall{echoCall("alpha", "1"), echoCall("beta", "2")}},
		model.MockResponse{Content: "done"},
	)
	orch, _, sid := setup(t, []runtime.Agent{
		{Name: "tooluser", Model: "m", Provider: prov, Tools: []string{"echo"}},
	})
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow: runtime.Workflow{Stages: []runtime.Stage{{
			Name:   "s",
			Agents: []runtime.AgentStep{{Name: "tooluser", Prompt: "use echo twice"}},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := orch.Wait(ctx, core.DefaultTenant, runID)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != core.RunSucceeded {
		t.Fatalf("status=%s reason=%s", res.Status, res.FailureReason)
	}
	if res.Usage.ToolCalls != 2 {
		t.Fatalf("tool calls=%d want 2", res.Usage.ToolCalls)
	}
}

// Acceptance: §Tool Calling #2 – tool call denied by policy.
func TestToolDeniedByPolicy(t *testing.T) {
	echoCall := func(text, id string) model.ToolCall {
		raw, _ := json.Marshal(map[string]string{"text": text})
		return model.ToolCall{ID: id, Name: "echo", Input: raw}
	}
	prov := model.NewMockProvider(
		model.MockResponse{ToolCalls: []model.ToolCall{echoCall("hi", "1")}},
		model.MockResponse{Content: "fallback"},
	)
	orch, s, sid := setup(t, []runtime.Agent{
		{Name: "ag", Model: "m", Provider: prov, Tools: []string{"echo"}},
	})
	orch.Policy.Denylist = []string{"echo"}

	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow: runtime.Workflow{Stages: []runtime.Stage{{
			Name:   "s",
			Agents: []runtime.AgentStep{{Name: "ag", Prompt: "x"}},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := orch.Wait(ctx, core.DefaultTenant, runID)
	if err != nil || res.Outputs["s"] != "fallback" {
		t.Fatalf("status=%s err=%v outputs=%v; want the model to answer after the refusal", res.Status, err, res.Outputs)
	}
	events, _ := s.ListRunEvents(ctx, core.DefaultTenant, runID, 0, 0)
	for _, ev := range events {
		if ev.Type == core.EvToolStarted {
			t.Fatalf("denied tool was executed: %s", ev.Payload)
		}
	}
	calls := prov.Calls()
	last := calls[len(calls)-1].Messages
	if msg := last[len(last)-1]; msg.Role != model.RoleTool || !strings.Contains(msg.Content, "not available") {
		t.Fatalf("model did not get the refusal as a tool result: %+v", msg)
	}
}

func TestToolErrorsReturnToModel(t *testing.T) {
	prov := model.NewMockProvider(
		model.MockResponse{ToolCalls: []model.ToolCall{
			{ID: "1", Name: "fails", Input: json.RawMessage(`{}`)},
			{ID: "2", Name: "panics", Input: json.RawMessage(`{}`)},
		}},
		model.MockResponse{Content: "recovered"},
	)
	orch, s, sid := setup(t, []runtime.Agent{
		{Name: "ag", Model: "m", Provider: prov, Tools: []string{"fails", "panics"}},
	})
	_ = orch.Tools.Register(core.ToolDefinition{Name: "fails"}, tool.ExecutorFunc(func(context.Context, tool.Call) (tool.Result, error) {
		return tool.Result{}, errors.New("disk full")
	}))
	_ = orch.Tools.Register(core.ToolDefinition{Name: "panics", Concurrency: core.ConcurrencyParallelRead}, tool.ExecutorFunc(func(context.Context, tool.Call) (tool.Result, error) {
		panic("nil map")
	}))
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow: runtime.Workflow{Stages: []runtime.Stage{{
			Name:   "s",
			Agents: []runtime.AgentStep{{Name: "ag", Prompt: "x"}},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := orch.Wait(ctx, core.DefaultTenant, runID)
	if err != nil || res.Outputs["s"] != "recovered" {
		t.Fatalf("status=%s err=%v reason=%s", res.Status, err, res.FailureReason)
	}
	msgs := prov.Calls()[1].Messages
	results := msgs[len(msgs)-2:]
	if !strings.Contains(results[0].Content, "disk full") || !strings.Contains(results[1].Content, "nil map") {
		t.Fatalf("tool errors not returned to the model: %+v", results)
	}
	events, _ := s.ListRunEvents(ctx, core.DefaultTenant, runID, 0, 0)
	stored := map[string]string{}
	for _, ev := range events {
		if ev.Type == core.EvToolCompleted {
			var p struct{ Tool, Error string }
			_ = json.Unmarshal(ev.Payload, &p)
			stored[p.Tool] = p.Error
		}
	}
	if !strings.Contains(stored["fails"], "disk full") || !strings.Contains(stored["panics"], "nil map") {
		t.Fatalf("tool_call_completed events missing errors: %v", stored)
	}
}

// Acceptance: §Tool Calling #1 – input is validated against the tool's schema
// before approval and execution, and a mismatch goes back to the model.
func TestToolInputValidatedBeforeExecution(t *testing.T) {
	prov := model.NewMockProvider(
		model.MockResponse{ToolCalls: []model.ToolCall{{ID: "1", Name: "refund", Input: json.RawMessage(`{"order_id":7}`)}}},
		model.MockResponse{Content: "fixed"},
	)
	orch, s, sid := setup(t, []runtime.Agent{{Name: "ag", Model: "m", Provider: prov, Tools: []string{"refund"}}})
	ran := false
	if err := orch.Tools.Register(core.ToolDefinition{
		Name:             "refund",
		RequiresApproval: true,
		InputSchema:      json.RawMessage(`{"type":"object","properties":{"order_id":{"type":"string"}},"required":["order_id"]}`),
	}, tool.ExecutorFunc(func(context.Context, tool.Call) (tool.Result, error) {
		ran = true
		return tool.Result{Output: json.RawMessage(`{}`)}, nil
	})); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow:  runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "ag", Prompt: "x"}}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := orch.Wait(ctx, core.DefaultTenant, runID)
	if err != nil || res.Outputs["s"] != "fixed" {
		t.Fatalf("status=%s err=%v reason=%s", res.Status, err, res.FailureReason)
	}
	if ran {
		t.Fatal("tool ran with input that does not match its schema")
	}
	msgs := prov.Calls()[1].Messages
	if got := msgs[len(msgs)-1].Content; !strings.Contains(got, "invalid input for tool refund") {
		t.Fatalf("validation error not returned to the model: %s", got)
	}
	events, _ := s.ListRunEvents(ctx, core.DefaultTenant, runID, 0, 0)
	for _, ev := range events {
		if ev.Type == core.EvApprovalReq || ev.Type == core.EvToolStarted {
			t.Fatalf("invalid call reached %s", ev.Type)
		}
	}
}

// Acceptance: §Tool Calling #5 – exclusive tools do not overlap parallel ones.
func TestExclusiveToolWaitsForEarlierParallelTools(t *testing.T) {
	prov := model.NewMockProvider(
		model.MockResponse{ToolCalls: []model.ToolCall{
			{ID: "1", Name: "slowread", Input: json.RawMessage(`{"n":"r1"}`)},
			{ID: "2", Name: "slowread", Input: json.RawMessage(`{"n":"r2"}`)},
			{ID: "3", Name: "excl", Input: json.RawMessage(`{"n":"x"}`)},
			{ID: "4", Name: "slowread", Input: json.RawMessage(`{"n":"r3"}`)},
		}},
		model.MockResponse{Content: "done"},
	)
	orch, s, sid := setup(t, []runtime.Agent{{Name: "ag", Model: "m", Provider: prov, Tools: []string{"slowread", "excl"}}})
	sleepy := tool.ExecutorFunc(func(context.Context, tool.Call) (tool.Result, error) {
		time.Sleep(20 * time.Millisecond)
		return tool.Result{Output: json.RawMessage(`{}`)}, nil
	})
	_ = orch.Tools.Register(core.ToolDefinition{Name: "slowread", Concurrency: core.ConcurrencyParallelRead}, sleepy)
	_ = orch.Tools.Register(core.ToolDefinition{Name: "excl", Concurrency: core.ConcurrencyExclusive}, sleepy)
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow:  runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "ag", Prompt: "x"}}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := orch.Wait(ctx, core.DefaultTenant, runID); err != nil {
		t.Fatalf("status=%s err=%v", res.Status, err)
	}

	events, _ := s.ListRunEvents(ctx, core.DefaultTenant, runID, 0, 0)
	callOfStep := map[core.StepID]string{}
	started, completed := map[string]int64{}, map[string]int64{}
	for _, ev := range events {
		switch ev.Type {
		case core.EvToolScheduled:
			var p struct {
				Input struct{ N string }
			}
			_ = json.Unmarshal(ev.Payload, &p)
			callOfStep[ev.StepID] = p.Input.N
		case core.EvToolStarted:
			started[callOfStep[ev.StepID]] = ev.Sequence
		case core.EvToolCompleted:
			completed[callOfStep[ev.StepID]] = ev.Sequence
		}
	}
	if len(completed) != 4 {
		t.Fatalf("completed calls=%v want 4", completed)
	}
	if started["x"] < completed["r1"] || started["x"] < completed["r2"] || started["r3"] < completed["x"] {
		t.Fatalf("exclusive tool overlapped parallel tools: started=%v completed=%v", started, completed)
	}
}

func TestToolErrorAfterCancelFailsTask(t *testing.T) {
	prov := model.NewMockProvider(
		model.MockResponse{ToolCalls: []model.ToolCall{{ID: "1", Name: "blocks", Input: json.RawMessage(`{}`)}}},
		model.MockResponse{Content: "should not be asked"},
	)
	orch, _, sid := setup(t, []runtime.Agent{{Name: "ag", Model: "m", Provider: prov, Tools: []string{"blocks"}}})
	started := make(chan struct{})
	_ = orch.Tools.Register(core.ToolDefinition{Name: "blocks"}, tool.ExecutorFunc(func(ctx context.Context, _ tool.Call) (tool.Result, error) {
		close(started)
		<-ctx.Done()
		return tool.Result{}, ctx.Err()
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
	<-started
	if err := orch.Cancel(ctx, core.DefaultTenant, runID, "", "test"); err != nil {
		t.Fatal(err)
	}
	res, _ := orch.Wait(ctx, core.DefaultTenant, runID)
	if res.Status != core.RunCanceled || len(prov.Calls()) != 1 {
		t.Fatalf("status=%s model calls=%d; want canceled after 1 call", res.Status, len(prov.Calls()))
	}
}

// A workflow's tool policy narrows what its runs may call, on top of the server's.
func TestWorkflowToolPolicy(t *testing.T) {
	call := model.MockResponse{ToolCalls: []model.ToolCall{{ID: "1", Name: "echo", Input: json.RawMessage(`{"text":"x"}`)}}}
	prov := model.NewMockProvider(call, model.MockResponse{Content: "done"}, call, model.MockResponse{Content: "done"})
	orch, s, sid := setup(t, []runtime.Agent{{Name: "ag", Model: "m", Provider: prov, Tools: []string{"echo"}}})
	ctx, cancel := waitCtx()
	defer cancel()
	run := func(p *policy.ToolPolicy) (core.RunID, []model.ToolSpec) {
		t.Helper()
		runID, err := orch.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: runtime.Workflow{
			ToolPolicy: p,
			Stages:     []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "ag", Prompt: "x"}}}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		if res, err := orch.Wait(ctx, core.DefaultTenant, runID); err != nil {
			t.Fatalf("res=%+v err=%v", res, err)
		}
		calls := prov.Calls()
		return runID, calls[len(calls)-2].Tools
	}
	denied, tools := run(&policy.ToolPolicy{DenySideEffects: []core.SideEffectLevel{core.SideNone}})
	if len(tools) != 0 {
		t.Fatalf("denied tool offered: %v", tools)
	}
	events, _ := s.ListRunEvents(ctx, core.DefaultTenant, denied, 0, 0)
	for _, ev := range events {
		if ev.Type == core.EvToolCompleted && !strings.Contains(string(ev.Payload), "not available") {
			t.Fatalf("denied tool ran: %s", ev.Payload)
		}
	}
	if _, tools := run(nil); len(tools) != 1 {
		t.Fatalf("a run without the policy lost the tool: %v", tools)
	}
	orch.Workflows["t"] = runtime.Workflow{Name: "t", Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "ag", Prompt: "x"}}}}}
	if _, err := orch.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Template: "t", Workflow: runtime.Workflow{
		ToolPolicy: &policy.ToolPolicy{Denylist: []string{"echo"}},
	}}); err == nil {
		t.Fatal("a template run dropped the policy sent with it instead of refusing it")
	}
	prov.Push(call)
	prov.Push(model.MockResponse{Content: "done"})
	gated, err := orch.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: runtime.Workflow{
		ToolPolicy: &policy.ToolPolicy{ApproveSideEffects: []core.SideEffectLevel{core.SideNone}},
		Stages:     []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "ag", Prompt: "x"}}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ResolveApproval(ctx, core.DefaultTenant, awaitApprovalRequest(t, s, gated), "approved", "", nil); err != nil {
		t.Fatal(err)
	}
	if res, err := orch.Wait(ctx, core.DefaultTenant, gated); err != nil || res.Outputs["s"] != "done" {
		t.Fatalf("approved run: %+v %v", res, err)
	}
	if _, err := orch.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: runtime.Workflow{
		ToolPolicy: &policy.ToolPolicy{ApproveSideEffects: []core.SideEffectLevel{"emails"}},
		Stages:     []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "ag", Prompt: "x"}}}},
	}}); err == nil {
		t.Fatal("unknown side effect accepted")
	}
}

// An agent saves an artifact through a tool; it is stored with its run, task,
// step and producer, and announced with artifact_created.
func TestToolArtifactsAreStoredAndAnnounced(t *testing.T) {
	prov := model.NewMockProvider(
		model.MockResponse{ToolCalls: []model.ToolCall{{ID: "1", Name: "artifact.save", Input: json.RawMessage(`{"name":"report.md","content":"# Findings","kind":"report","mime_type":"text/markdown"}`)}}},
		model.MockResponse{Content: "saved"},
	)
	orch, s, sid := setup(t, []runtime.Agent{{Name: "writer", Model: "m", Provider: prov, Tools: []string{"artifact.save"}}})
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "writer", Prompt: "x"}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := orch.Wait(ctx, core.DefaultTenant, runID); err != nil {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	artifacts, _ := s.ListRunArtifacts(ctx, core.DefaultTenant, runID)
	tasks, _ := s.ListRunTasks(ctx, core.DefaultTenant, runID)
	if len(artifacts) != 1 || len(tasks) != 1 {
		t.Fatalf("artifacts=%+v tasks=%d", artifacts, len(tasks))
	}
	a := artifacts[0]
	if a.Name != "report.md" || a.Kind != "report" || a.MimeType != "text/markdown" || string(a.Content) != "# Findings" ||
		a.Producer != "artifact.save" || a.TaskID != tasks[0].ID || a.StepID == "" || a.SessionID != sid {
		t.Fatalf("artifact=%+v", a)
	}
	events, _ := s.ListRunEvents(ctx, core.DefaultTenant, runID, 0, 0)
	var announced, completed bool
	for _, ev := range events {
		switch ev.Type {
		case core.EvArtifact:
			announced = ev.StepID == a.StepID && ev.Visibility == core.VisibilityParticipant && strings.Contains(string(ev.Payload), a.ID)
		case core.EvToolCompleted:
			completed = strings.Contains(string(ev.Payload), `"artifacts":["`+a.ID+`"]`)
		}
	}
	if !announced || !completed {
		t.Fatalf("artifact_created=%v tool_call_completed lists it=%v", announced, completed)
	}
}

// Acceptance: §Policy and Budget Contract – tool-call groups reserve before execution.
func TestToolCallBudgetReservesWholeGroup(t *testing.T) {
	echoCall := func(text, id string) model.ToolCall {
		raw, _ := json.Marshal(map[string]string{"text": text})
		return model.ToolCall{ID: id, Name: "echo", Input: raw}
	}
	prov := model.NewMockProvider(
		model.MockResponse{ToolCalls: []model.ToolCall{echoCall("a", "1"), echoCall("b", "2"), echoCall("c", "3")}},
		model.MockResponse{Content: "never reached"},
	)
	orch, s, sid := setup(t, []runtime.Agent{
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
	if err == nil {
		t.Fatalf("expected budget-exceeded failure, got %s", res.Status)
	}
	if res.Usage.ToolCalls != 0 {
		t.Fatalf("tool calls=%d want 0 because group reservation failed before scheduling", res.Usage.ToolCalls)
	}
	events, err := s.ListRunEvents(ctx, core.DefaultTenant, runID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		if ev.Type == core.EvToolScheduled || ev.Type == core.EvToolStarted || ev.Type == core.EvToolCompleted {
			t.Fatalf("unexpected tool event after failed group reservation: %s", ev.Type)
		}
	}
}

func TestArtifactSizeIsCapped(t *testing.T) {
	prov := model.NewMockProvider(
		model.MockResponse{ToolCalls: []model.ToolCall{{ID: "1", Name: "artifact.save", Input: json.RawMessage(`{"name":"big.txt","content":"too long for the cap"}`)}}},
		model.MockResponse{Content: "could not save"},
	)
	orch, s, sid := setup(t, []runtime.Agent{{Name: "writer", Model: "m", Provider: prov, Tools: []string{"artifact.save"}}})
	orch.MaxArtifactBytes = 8
	ctx, cancel := waitCtx()
	defer cancel()
	wf := runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "writer", Prompt: "x"}}}}}
	if _, err := orch.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: wf, Images: map[string]model.Image{"p": {MimeType: "image/png", Data: make([]byte, 9)}}}); err == nil {
		t.Fatal("accepted an input image over the cap")
	}
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: wf})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := orch.Wait(ctx, core.DefaultTenant, runID); err != nil || res.Outputs["s"] != "could not save" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if artifacts, _ := s.ListRunArtifacts(ctx, core.DefaultTenant, runID); len(artifacts) != 0 {
		t.Fatalf("stored %+v", artifacts)
	}
	msgs := prov.Calls()[1].Messages
	if last := msgs[len(msgs)-1]; !strings.Contains(last.Content, "more than the 8 an artifact may hold") {
		t.Fatalf("the agent was told %q", last.Content)
	}
}

// Acceptance: §Security #2 – a tool's secret stays out of logs and traces.
func TestToolSecretsAreRedacted(t *testing.T) {
	prov := model.NewMockProvider(
		model.MockResponse{ToolCalls: []model.ToolCall{{ID: "1", Name: "crm", Input: json.RawMessage(`{}`)}}},
		model.MockResponse{Content: "done"},
	)
	orch, _, sid := setup(t, []runtime.Agent{{Name: "ag", Model: "m", Provider: prov, Tools: []string{"crm"}}})
	t.Setenv("TEST_SECRET_CRM_TOKEN", "tok-9f8e7d6c")
	orch.Secrets = tool.EnvSecrets{Prefix: "TEST_SECRET_"}
	orch.Redactor, _ = observe.NewRedactor()
	var logs bytes.Buffer
	orch.Log = slog.New(orch.Redactor.Handler(slog.NewJSONHandler(&logs, nil)))
	rec := tracetest.NewSpanRecorder()
	orch.Tracer = sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)).Tracer("test")
	if err := orch.Tools.Register(core.ToolDefinition{Name: "crm", SideEffect: core.SideNone}, tool.ExecutorFunc(func(ctx context.Context, c tool.Call) (tool.Result, error) {
		token, err := c.Secrets.Secret(ctx, c.TenantID, "crm-token")
		if err != nil {
			return tool.Result{}, err
		}
		return tool.Result{}, errors.New("crm rejected token " + token)
	})); err != nil {
		t.Fatal(err)
	}
	if _, err := runWorkflow(t, orch, runtime.StartRunInput{SessionID: sid, Workflow: runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "ag", Prompt: "x"}}}}}}); err != nil {
		t.Fatal(err)
	}
	if err := orch.Shutdown(t.Context()); err != nil { // the run's last lines come after its result
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "crm rejected token [REDACTED]") || strings.Contains(logs.String(), "tok-9f8e7d6c") {
		t.Fatalf("logs: %s", logs.String())
	}
	if last := prov.Calls()[1].Messages; strings.Contains(last[len(last)-1].Content, "tok-9f8e7d6c") {
		t.Fatalf("the model was told the secret: %s", last[len(last)-1].Content)
	}
	for _, span := range rec.Ended() {
		for _, ev := range span.Events() {
			for _, a := range ev.Attributes {
				if strings.Contains(a.Value.String(), "tok-9f8e7d6c") {
					t.Fatalf("span %s carries the secret: %s", span.Name(), a.Value.String())
				}
			}
		}
		if strings.Contains(span.Status().Description, "tok-9f8e7d6c") {
			t.Fatalf("span %s status carries the secret", span.Name())
		}
	}
}

func TestToolSecretsStayOutOfStoredEvents(t *testing.T) {
	prov := model.NewMockProvider(model.MockResponse{ToolCalls: []model.ToolCall{{ID: "1", Name: "crm", Input: json.RawMessage(`{}`)}}})
	orch, s, sid := setup(t, []runtime.Agent{{Name: "ag", Model: "m", Provider: prov, Tools: []string{"crm"}}})
	t.Setenv("TEST_SECRET_CRM_TOKEN", "tok-1a2b3c4d")
	orch.Secrets = tool.EnvSecrets{Prefix: "TEST_SECRET_"}
	orch.Redactor, _ = observe.NewRedactor()
	orch.LoopDet.RetryStorm = 2
	orch.ToolRetry = runtime.RetryPolicy{MaxAttempts: 5, Backoff: time.Millisecond}
	if err := orch.Tools.Register(core.ToolDefinition{Name: "crm", SideEffect: core.SideNone, Idempotency: core.IdemIdempotent}, tool.ExecutorFunc(func(ctx context.Context, c tool.Call) (tool.Result, error) {
		token, _ := c.Secrets.Secret(ctx, c.TenantID, "crm-token")
		return tool.Result{}, fmt.Errorf("%w: crm down for token %s", tool.ErrTransient, token)
	})); err != nil {
		t.Fatal(err)
	}
	res, _ := runWorkflow(t, orch, runtime.StartRunInput{SessionID: sid, Workflow: runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "ag", Prompt: "x"}}}}}})
	if res.Status != core.RunFailed || strings.Contains(res.FailureReason, "tok-1a2b3c4d") {
		t.Fatalf("status %s, reason %q", res.Status, res.FailureReason)
	}
	events, _ := s.ListRunEvents(context.Background(), core.DefaultTenant, res.RunID, 0, 0)
	for _, ev := range events {
		if strings.Contains(string(ev.Payload)+string(ev.HiddenPayload), "tok-1a2b3c4d") {
			t.Fatalf("%s carries the secret: %s", ev.Type, ev.Payload)
		}
	}
	tasks, _ := s.ListRunTasks(context.Background(), core.DefaultTenant, res.RunID)
	if strings.Contains(tasks[0].Error, "tok-1a2b3c4d") {
		t.Fatalf("task error %q", tasks[0].Error)
	}
}

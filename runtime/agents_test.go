package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
	"github.com/nvcnvn/agent-loop/tool"
)

// Acceptance: §Agent Definition #1 – a tenant defines agents over the API and its runs use them.
func TestTenantDefinedAgents(t *testing.T) {
	prov := model.NewMockProvider()
	orch, s, sid := setup(t, []runtime.Agent{{Name: "lead", Model: "m", Provider: model.NewMockProvider()}})
	orch.Provider, orch.Model = prov, "server-model"
	orch.Providers = map[string]model.Provider{"cheap": model.NewMockProvider()}
	ctx, cancel := waitCtx()
	defer cancel()
	for name, a := range map[string]runtime.Agent{
		"configured name": {Name: "lead"},
		"unknown tool":    {Name: "x", Tools: []string{"nope"}},
		"unknown child":   {Name: "x", Children: []string{"ghost"}},
		"bad name":        {Name: "bad name!"},
		"negative":        {Name: "x", MaxToolLoops: -1},
		"no provider":     {Name: "x", ProviderName: "ghost", Model: "m"},
		"no model":        {Name: "x", ProviderName: "cheap"},
		"odd parameter":   {Name: "x", Parameters: map[string]any{"plugins": "web"}},
	} {
		if _, err := orch.PutAgent(ctx, core.DefaultTenant, a); !errors.Is(err, core.ErrInvalid) && !errors.Is(err, core.ErrConflict) {
			t.Errorf("%s: err=%v", name, err)
		}
	}
	if v, err := orch.PutAgent(ctx, core.DefaultTenant, runtime.Agent{Name: "writer", Instructions: "Write.", Tools: []string{"echo"}}); err != nil || v != 1 {
		t.Fatalf("v=%d err=%v", v, err)
	}
	if v, err := orch.PutAgent(ctx, core.DefaultTenant, runtime.Agent{Name: "boss", Children: []string{"writer"}, Model: "big"}); err != nil || v != 1 {
		t.Fatalf("v=%d err=%v", v, err)
	}
	prov.Push(model.MockResponse{ToolCalls: []model.ToolCall{{ID: "d", Name: "delegate", Input: json.RawMessage(`{"agent":"writer","task":"draft"}`)}}})
	prov.Push(model.MockResponse{Content: "drafted"})
	prov.Push(model.MockResponse{Content: "done"})
	res, err := runWorkflow(t, orch, runtime.StartRunInput{SessionID: sid, Workflow: oneStage("boss")})
	if err != nil || res.Outputs["s"] != "done" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	calls := prov.Calls()
	if calls[0].Model != "big" || calls[1].Model != "server-model" || calls[1].Messages[0].Content != "Write." {
		t.Fatalf("models %q %q, writer saw %+v", calls[0].Model, calls[1].Model, calls[1].Messages[0])
	}

	other := core.TenantID(core.NewID())
	osid, _ := s.CreateSession(ctx, store.Session{TenantID: other, CreatedBy: core.DefaultPrincipal})
	if _, err := orch.StartRun(ctx, runtime.StartRunInput{TenantID: other, SessionID: osid, Workflow: oneStage("writer")}); err == nil {
		t.Fatal("another tenant ran this tenant's agent")
	}
	if err := orch.DeleteAgent(ctx, core.DefaultTenant, "writer"); err != nil {
		t.Fatal(err)
	}
	if _, err := orch.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: oneStage("writer")}); err == nil {
		t.Fatal("a deleted agent still runs")
	}
	if err := orch.DeleteAgent(ctx, core.DefaultTenant, "lead"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("deleting a configured agent: %v", err)
	}
	agents, err := orch.ListAgents(context.Background(), core.DefaultTenant)
	if err != nil || len(agents) != 2 || agents[0].Name != "boss" || agents[0].Source != "api" || agents[1].Source != "config" {
		t.Fatalf("agents=%+v err=%v", agents, err)
	}
}

func TestTenantAgentsResumeAndReExecute(t *testing.T) {
	prov := model.NewMockProvider(model.MockResponse{Err: errors.New("provider down")})
	orch, s, sid := setup(t, nil)
	orch.Provider, orch.Model = prov, "m"
	ctx, cancel := waitCtx()
	defer cancel()
	if _, err := orch.PutAgent(ctx, core.DefaultTenant, runtime.Agent{Name: "w", Instructions: "v1"}); err != nil {
		t.Fatal(err)
	}
	res, _ := runWorkflow(t, orch, runtime.StartRunInput{SessionID: sid, Workflow: oneStage("w")})
	if res.Status != core.RunFailed {
		t.Fatalf("first attempt: %+v", res)
	}
	prov.Push(model.MockResponse{Content: "written"})
	if err := orch.Resume(ctx, core.DefaultTenant, res.RunID, core.DefaultPrincipal, core.Limits{}); err != nil {
		t.Fatal(err)
	}
	if res, err := orch.Wait(ctx, core.DefaultTenant, res.RunID); err != nil || res.Outputs["s"] != "written" {
		t.Fatalf("resumed: %+v %v", res, err)
	}
	if again, err := orch.ReExecute(ctx, core.DefaultTenant, res.RunID, core.SystemPrincipal); err != nil || again.Outputs["s"] != "written" {
		t.Fatalf("re-executed: %+v %v", again, err)
	}
	if _, err := orch.PutAgent(ctx, core.DefaultTenant, runtime.Agent{Name: "w", Instructions: "v2"}); err != nil {
		t.Fatal(err)
	}
	if again, _ := orch.ReExecute(ctx, core.DefaultTenant, res.RunID, core.SystemPrincipal); again.Status == core.RunSucceeded {
		t.Fatal("re-execution after the agent changed did not diverge")
	}
	if _, err := s.PutAgent(ctx, store.AgentDefinition{TenantID: core.DefaultTenant, Name: "broken", Definition: json.RawMessage(`{"timeout":"30s"}`)}); err != nil {
		t.Fatal(err)
	}
	if agents, err := orch.ListAgents(ctx, core.DefaultTenant); err != nil || len(agents) != 1 || agents[0].Name != "w" {
		t.Fatalf("a definition that does not decode broke the tenant: %+v %v", agents, err)
	}
	orch.Provider = nil
	if _, err := orch.PutAgent(ctx, core.DefaultTenant, runtime.Agent{Name: "x"}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("a server without a provider took an agent: %v", err)
	}
}

// A run goes on with the provider, model and parameters each agent started with.
func TestAgentsHaveTheirOwnProviderAndParameters(t *testing.T) {
	def, cheap := model.NewMockProvider(), model.NewMockProvider(model.MockResponse{Err: errors.New("provider down")})
	orch, _, sid := setup(t, []runtime.Agent{{Name: "lead", Model: "big", Provider: def, Parameters: map[string]any{"temperature": 0.7}}})
	orch.Provider, orch.Model, orch.Providers = def, "big", map[string]model.Provider{"cheap": cheap}
	ctx, cancel := waitCtx()
	defer cancel()
	worker := runtime.Agent{Name: "w", ProviderName: "cheap", Model: "small", Parameters: map[string]any{"max_tokens": 9.0}}
	if _, err := orch.PutAgent(ctx, core.DefaultTenant, worker); err != nil {
		t.Fatal(err)
	}
	def.Push(model.MockResponse{Content: "plan"})
	res, _ := runWorkflow(t, orch, runtime.StartRunInput{SessionID: sid, Workflow: runtime.Workflow{Stages: []runtime.Stage{
		{Name: "a", Agents: []runtime.AgentStep{{Name: "lead", Prompt: "go"}}}, {Name: "b", Agents: []runtime.AgentStep{{Name: "w", Prompt: "go"}}},
	}}})
	if res.Status != core.RunFailed {
		t.Fatalf("%+v", res)
	}
	worker.ProviderName, worker.Model = "", ""
	if _, err := orch.PutAgent(ctx, core.DefaultTenant, worker); err != nil {
		t.Fatal(err)
	}
	cheap.Push(model.MockResponse{Content: "done"})
	if err := orch.Resume(ctx, core.DefaultTenant, res.RunID, core.DefaultPrincipal, core.Limits{}); err != nil {
		t.Fatal(err)
	}
	if res, err := orch.Wait(ctx, core.DefaultTenant, res.RunID); err != nil || res.Outputs["b"] != "done" {
		t.Fatalf("%+v %v", res, err)
	}
	lead, w := def.Calls(), cheap.Calls()
	if len(lead) != 1 || lead[0].Parameters["temperature"] != 0.7 || len(w) != 2 || w[1].Model != "small" || w[1].Parameters["max_tokens"] != 9.0 {
		t.Fatalf("lead %+v, worker %+v", lead, w)
	}
	worker.ProviderName, worker.Model = "cheap", "small"
	if _, err := orch.PutAgent(ctx, core.DefaultTenant, worker); err != nil {
		t.Fatal(err)
	}
	if again, err := orch.ReExecute(ctx, core.DefaultTenant, res.RunID, core.SystemPrincipal); err != nil || again.Outputs["b"] != "done" || len(cheap.Calls()) != 2 {
		t.Fatalf("again %+v %v", again, err)
	}
}

// A tenant's agent outlives the provider it names.
func TestRunWithoutItsProviderIsRefusedOrFails(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	sid := newSession(t, s)
	in := runtime.StartRunInput{SessionID: sid, Workflow: oneStage("w")}
	with := func(owner string, providers map[string]model.Provider) *runtime.Orchestrator {
		o := runtime.NewOrchestrator(s, tool.NewRegistry(), []runtime.Agent{{Name: "ok", Model: "m", Provider: model.NewMockProvider()}})
		o.Owner, o.Provider, o.Model, o.Providers = owner, model.NewMockProvider(), "m", providers
		return o
	}
	before := with("before", map[string]model.Provider{"cheap": model.NewMockProvider(model.MockResponse{Content: "done"})})
	before.MaxActiveRuns = 0
	if _, err := before.PutAgent(ctx, core.DefaultTenant, runtime.Agent{Name: "w", ProviderName: "cheap", Model: "small"}); err != nil {
		t.Fatal(err)
	}
	queued, err := s.CreateRun(ctx, store.Run{TenantID: core.DefaultTenant, SessionID: sid, Status: core.RunQueued, Limits: core.Limits{}.Defaults(),
		Workflow: json.RawMessage(`{"stages":[{"name":"s","agents":[{"name":"w","prompt":"x"}]}]}`), Agents: json.RawMessage(`{"w":{"name":"w","model":"small","provider":"cheap","max_tool_loops":4}}`)})
	if err != nil {
		t.Fatal(err)
	}
	after := with("after", nil)
	if _, err := after.StartRun(ctx, in); err == nil || !strings.Contains(err.Error(), `no provider "cheap"`) {
		t.Fatal(err)
	}
	serving, stop := context.WithCancel(ctx)
	defer stop()
	go after.Serve(serving)
	res, err := after.Wait(ctx, core.DefaultTenant, queued)
	if err := after.Resume(ctx, core.DefaultTenant, queued, core.DefaultPrincipal, core.Limits{}); !errors.Is(err, core.ErrConflict) {
		t.Fatal(err)
	}
	stop()
	if down := after.Shutdown(ctx); down != nil {
		t.Fatal(down)
	}
	if res.Status != core.RunFailed || err == nil || !strings.Contains(err.Error(), `no provider "cheap"`) {
		t.Fatalf("%+v %v", res, err)
	}
	if err := before.Resume(ctx, core.DefaultTenant, queued, core.DefaultPrincipal, core.Limits{}); err != nil {
		t.Fatal(err)
	}
	if res, err := before.Wait(ctx, core.DefaultTenant, queued); err != nil || res.Outputs["s"] != "done" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestConfiguredAgentsFindTheirProviderByName(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	cheap := model.NewMockProvider(model.MockResponse{Content: "one"}, model.MockResponse{Content: "two"}, model.MockResponse{Content: "summary"}, model.MockResponse{Content: "three"})
	o, _, sid := setup(t, []runtime.Agent{{Name: "w", Model: "m", ProviderName: "cheap"}, {Name: "sum", Model: "s", ProviderName: "cheap"}})
	o.Providers = map[string]model.Provider{"cheap": cheap}
	o.Compaction = runtime.Compaction{Agent: "sum", MaxMessages: 1}
	for _, want := range []string{"one", "two", "three"} {
		if res, err := runWorkflow(t, o, runtime.StartRunInput{SessionID: sid, Workflow: oneStage("w")}); err != nil || res.Outputs["s"] != want {
			t.Fatalf("%+v %v", res, err)
		}
	}
	if calls := cheap.Calls(); len(calls) != 4 || calls[2].Model != "s" {
		t.Fatalf("%+v", calls)
	}
	if _, err := o.PutAgent(ctx, core.DefaultTenant, runtime.Agent{Name: "x"}); err == nil {
		t.Fatal("a server without a default provider took an agent")
	}
}

func TestParametersAreChecked(t *testing.T) {
	o, _, _ := setup(t, nil)
	o.Provider = model.NewMockProvider()
	for params, ok := range map[string]bool{
		`{"temperature":0.2,"top_p":1,"max_tokens":100,"seed":7,"stop":["a","b"]}`: true, `{"stop":"a"}`: true,
		`{"temperature":"hot"}`: false, `{"top_p":null}`: false, `{"max_tokens":{"a":1}}`: false, `{"seed":1.5}`: false, `{"stop":[1]}`: false, `{"stop":null}`: false,
		`{"stream":false}`: false, `{"min_p":0.1}`: false,
	} {
		a := runtime.Agent{Name: "w", Model: "m"}
		if err := json.Unmarshal([]byte(params), &a.Parameters); err != nil {
			t.Fatal(err)
		}
		if _, err := o.PutAgent(t.Context(), core.DefaultTenant, a); (err == nil) != ok || !ok && !errors.Is(err, core.ErrInvalid) {
			t.Errorf("%s: %v", params, err)
		}
		if err := (runtime.Config{Agents: []runtime.Agent{a}}).Validate(); (err == nil) != (ok || a.Parameters["min_p"] != nil) {
			t.Errorf("config %s: %v", params, err)
		}
	}
	if _, err := o.PutAgent(t.Context(), core.DefaultTenant, runtime.Agent{Name: "w", Parameters: map[string]any{"max_tokens": 9}}); err != nil {
		t.Error(err)
	}
	if err := (runtime.Config{Agents: []runtime.Agent{{Name: "w", ProviderName: "cheap"}}}).Validate(); err == nil {
		t.Error("an agent on a named provider has no model")
	}
}

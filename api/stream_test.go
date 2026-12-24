package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/agent-loop/api"
	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
	"github.com/nvcnvn/agent-loop/tool"
)

func TestHTTPShutdownClosesStreams(t *testing.T) {
	s := store.NewMemStore()
	gate := gatedProvider{release: make(chan struct{})}
	defer close(gate.release)
	orch := runtime.NewOrchestrator(s, tool.NewRegistry(), []runtime.Agent{{Name: "gated", Model: "m", Provider: gate}})
	hs := api.NewServer(orch, s).HTTPServer("")
	srv := httptest.NewUnstartedServer(hs.Handler)
	srv.Config = hs
	srv.Start()
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "gated", Prompt: "x"}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/runs/"+string(runID)+"/stream", nil)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := hs.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown blocked by an open stream: %v", err)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("stream did not end cleanly: %v", err)
	}
}

func TestSSEStream(t *testing.T) {
	srv, _, _ := newTestServer(t)
	defer srv.Close()
	c := srv.Client()

	// Session + run.
	resp, _ := c.Post(srv.URL+"/v1/sessions", "application/json", strings.NewReader(`{}`))
	var sresp struct {
		SessionID core.SessionID `json:"session_id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&sresp)
	resp.Body.Close()

	body, _ := json.Marshal(map[string]any{
		"session_id": sresp.SessionID,
		"workflow": map[string]any{
			"stages": []map[string]any{{
				"name":   "s",
				"agents": []map[string]any{{"name": "echo", "prompt": "x"}},
			}},
		},
	})
	resp, _ = c.Post(srv.URL+"/v1/runs", "application/json", bytes.NewReader(body))
	var rresp struct {
		RunID core.RunID `json:"run_id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&rresp)
	resp.Body.Close()

	// Open SSE.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/runs/"+string(rresp.RunID)+"/stream", nil)
	req.Header.Set("X-Role", "member")
	r, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("sse status=%d", r.StatusCode)
	}
	if got := r.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/event-stream") {
		t.Fatalf("content-type=%s", got)
	}

	stream, _ := io.ReadAll(r.Body)
	if strings.Contains(string(stream), core.EvModelStarted) || strings.Contains(string(stream), core.EvTaskSpawned) {
		t.Fatalf("SSE exposed internal event: %s", stream)
	}
	if !strings.Contains(string(stream), `"status":"succeeded"`) {
		t.Fatalf("did not see terminal succeeded event over SSE: %s", stream)
	}
	if !strings.Contains(string(stream), `"actor_id":"`+string(core.DefaultPrincipal)+`"`) {
		t.Fatalf("SSE does not name who started the run: %s", stream)
	}
	if strings.Contains(string(stream), "agent_message_delta") {
		t.Fatalf("deltas sent without ?deltas=1: %s", stream)
	}
	envelopes := map[string]map[string]any{}
	var event string
	for line := range strings.Lines(string(stream)) {
		if v, ok := strings.CutPrefix(line, "event: "); ok {
			event = strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(line, "data: "); ok {
			var env map[string]any
			if err := json.Unmarshal([]byte(v), &env); err != nil {
				t.Fatal(err)
			}
			envelopes[event] = env
		}
	}
	msg, state := envelopes[core.EvAgentMessage], envelopes[core.EvRunStateChanged]
	if msg["event_id"] == "" || msg["event_id"] == nil || msg["correlation_id"] != string(rresp.RunID) || msg["parent_event_id"] == nil {
		t.Fatalf("agent message envelope lacks its IDs: %v", msg)
	}
	if _, ok := state["parent_event_id"]; ok || state["causation_id"] != nil || state["correlation_id"] != string(rresp.RunID) {
		t.Fatalf("run state envelope: %v", state)
	}
}

// gatedStreamer streams "done" as two deltas once released.
type gatedStreamer struct{ gatedProvider }

func (g gatedStreamer) ChatStream(ctx context.Context, req model.ChatRequest, onDelta func(model.Delta)) (model.ChatResponse, error) {
	resp, err := g.Chat(ctx, req)
	if err == nil {
		onDelta(model.Delta{Content: "do"})
		onDelta(model.Delta{Content: "ne", Thinking: "secret"})
	}
	return resp, err
}

func TestSSEStreamDeltas(t *testing.T) {
	s := store.NewMemStore()
	gate := gatedStreamer{gatedProvider{release: make(chan struct{})}}
	orch := runtime.NewOrchestrator(s, tool.NewRegistry(), []runtime.Agent{{Name: "gated", Model: "m", Provider: gate}})
	srv := httptest.NewServer(api.NewServer(orch, s).Handler())
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow:  runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "gated", Prompt: "x"}}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/runs/"+string(runID)+"/stream?deltas=1", nil)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	close(gate.release)
	body, _ := io.ReadAll(resp.Body)
	stream := string(body)

	first := strings.Index(stream, "event: agent_message_delta\ndata: ")
	second := strings.Index(stream, `"content":"ne"`)
	final := strings.Index(stream, "event: "+core.EvAgentMessage)
	if first < 0 || !strings.Contains(stream, `"content":"do"`) || second < 0 || final < second {
		t.Fatalf("want deltas do, ne before %s:\n%s", core.EvAgentMessage, stream)
	}
	if strings.Contains(stream, "secret") {
		t.Fatalf("thinking leaked into deltas:\n%s", stream)
	}
}

// Regression: the live part of a stream was not scoped to the caller's tenant.
func TestSSEStreamRejectsOtherTenant(t *testing.T) {
	s := store.NewMemStore()
	gate := gatedProvider{release: make(chan struct{})}
	defer close(gate.release)
	orch := runtime.NewOrchestrator(s, tool.NewRegistry(), []runtime.Agent{{Name: "gated", Model: "m", Provider: gate}})
	srv := httptest.NewServer(api.NewServer(orch, s).Handler())
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow:  runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "gated", Prompt: "x"}}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/runs/"+string(runID)+"/stream", nil)
	req.Header.Set("X-Tenant-ID", "00000000-0000-0000-0000-0000000000bb")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-tenant stream status=%d want 404", resp.StatusCode)
	}
}

func TestSSEStreamOfFinishedRunCloses(t *testing.T) {
	srv, orch, s := newTestServer(t)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	sid, err := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		TenantID:  core.DefaultTenant,
		SessionID: sid,
		Workflow: runtime.Workflow{Stages: []runtime.Stage{{
			Name: "s", Agents: []runtime.AgentStep{{Name: "echo", Prompt: "x"}},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orch.Wait(ctx, core.DefaultTenant, runID); err != nil {
		t.Fatal(err)
	}

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/runs/"+string(runID)+"/stream", nil)
	r, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	stream, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatalf("stream did not close after replaying a terminal run: %v", err)
	}
	if !strings.Contains(string(stream), `"status":"succeeded"`) {
		t.Fatalf("history missing terminal event: %s", stream)
	}
}

func TestSSEStreamOfResumedRunPassesEarlierFailure(t *testing.T) {
	s := store.NewMemStore()
	prov := model.NewMockProvider(model.MockResponse{Err: errors.New("down")})
	orch := runtime.NewOrchestrator(s, tool.NewRegistry(), []runtime.Agent{{Name: "a", Model: "m", Provider: prov}})
	srv := httptest.NewServer(api.NewServer(orch, s).Handler())
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: runtime.Workflow{Stages: []runtime.Stage{
		{Name: "s", Agents: []runtime.AgentStep{{Name: "a", Prompt: "x"}}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if res, _ := orch.Wait(ctx, core.DefaultTenant, runID); res.Status != core.RunFailed {
		t.Fatalf("status=%s", res.Status)
	}
	prov.Push(model.MockResponse{Content: "ok"})
	resp, err := srv.Client().Post(srv.URL+"/v1/runs/"+string(runID)+"/resume", "application/json", nil)
	if err != nil || resp.StatusCode != http.StatusAccepted {
		t.Fatalf("resume: resp=%v err=%v", resp, err)
	}
	resp.Body.Close()
	if _, err := orch.Wait(ctx, core.DefaultTenant, runID); err != nil {
		t.Fatal(err)
	}

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/runs/"+string(runID)+"/stream", nil)
	r, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	stream, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	failed := strings.Index(string(stream), `"status":"failed"`)
	succeeded := strings.Index(string(stream), `"status":"succeeded"`)
	if failed < 0 || succeeded < failed {
		t.Fatalf("stream stopped at the earlier failure: %s", stream)
	}
}

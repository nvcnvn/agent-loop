package api_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
)

func TestResumeWithHigherLimits(t *testing.T) {
	srv, orch, s := newTestServer(t)
	defer srv.Close()
	echo := orch.Agents["echo"]
	echo.Provider = model.NewMockProvider(model.MockResponse{Content: "1"}, model.MockResponse{Content: "2"})
	orch.Agents["echo"] = echo
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	stage := func(name string) runtime.Stage {
		return runtime.Stage{Name: name, Agents: []runtime.AgentStep{{Name: "echo", Prompt: name}}}
	}
	run, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid, Workflow: runtime.Workflow{Stages: []runtime.Stage{stage("one"), stage("two")}}, Limits: core.Limits{MaxModelCalls: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		body string
		want int
		then core.RunStatus
	}{
		{`{"limits":{"max_model_calls":"many"}}`, http.StatusBadRequest, core.RunPaused},
		{``, http.StatusAccepted, core.RunPaused},
		{`{"limits":{"max_model_calls":2,"max_runtime":"1h"}}`, http.StatusAccepted, core.RunSucceeded},
	} {
		if res, _ := orch.Wait(ctx, core.DefaultTenant, run); res.Status != core.RunPaused {
			t.Fatalf("before %s: %+v", step.body, res)
		}
		resp, err := srv.Client().Post(srv.URL+"/v1/runs/"+string(run)+"/resume", "application/json", strings.NewReader(step.body))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if res, _ := orch.Wait(ctx, core.DefaultTenant, run); resp.StatusCode != step.want || res.Status != step.then {
			t.Fatalf("%s: status %d %+v", step.body, resp.StatusCode, res)
		}
	}
}

func TestStartIsRefusedInABusySession(t *testing.T) {
	srv, _, s := newTestServer(t)
	defer srv.Close()
	ctx := context.Background()
	sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	if _, err := s.CreateRun(ctx, store.Run{TenantID: core.DefaultTenant, SessionID: sid, Owner: "another process", LeaseUntil: time.Now().Add(time.Hour), Status: core.RunRunning}); err != nil {
		t.Fatal(err)
	}
	const run = `"on_active":"reject","workflow":{"stages":[{"name":"s","agents":[{"name":"echo","prompt":"x"}]}]}`
	for path, body := range map[string]string{
		"/v1/runs": `{"session_id":"` + string(sid) + `",` + run + `}`,
		"/v1/sessions/" + string(sid) + "/messages": `{"role":"user","content":"hi","run":{` + run + `}}`,
	} {
		resp, err := srv.Client().Post(srv.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusConflict {
			t.Errorf("%s: status %d", path, resp.StatusCode)
		}
	}
	if messages, _ := s.ListMessages(ctx, core.DefaultTenant, sid); len(messages) != 0 {
		t.Fatalf("stored %+v", messages)
	}
}

package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/store"
)

// Acceptance: §Session and Run Lifecycle #7 – posting a message starts a run with it as input.
func TestPostMessageStartsARun(t *testing.T) {
	srv, orch, s := newTestServer(t)
	defer srv.Close()
	ctx := context.Background()
	sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	post := func(body string, want int) map[string]any {
		t.Helper()
		resp, err := srv.Client().Post(srv.URL+"/v1/sessions/"+string(sid)+"/messages", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		if resp.StatusCode != want {
			t.Fatalf("status %d want %d: %v", resp.StatusCode, want, out)
		}
		return out
	}
	out := post(`{"role":"user","content":"What is new?","run":{"workflow":{"stages":[{"name":"s","agents":[{"name":"echo","prompt":"Answer: {{input.message}}"}]}]}}}`, http.StatusCreated)
	runID, _ := out["run_id"].(string)
	wctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if res, err := orch.Wait(wctx, core.DefaultTenant, core.RunID(runID)); err != nil || res.Status != core.RunSucceeded {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	post(`{"role":"user","content":"x","run":{"template":"missing"}}`, http.StatusBadRequest)
	post(`{"role":"user","content":"x","run":{}}`, http.StatusBadRequest)
	post(`{"role":"user","content":"x","run":{"template":"t","input":{"message":"mine"}}}`, http.StatusBadRequest)
	humans := func() int {
		msgs, _ := s.ListMessages(ctx, core.DefaultTenant, sid)
		return len(slices.DeleteFunc(msgs, func(m store.MessageProjection) bool { return m.Role != "user" }))
	}
	if n := humans(); n != 1 {
		t.Fatalf("a run that could not start left %d messages, want 1", n)
	}
	first := post(`{"role":"user","content":"again","run":{"idempotency_key":"k","workflow":{"stages":[{"name":"s","agents":[{"name":"echo","prompt":"x"}]}]}}}`, http.StatusCreated)
	second := post(`{"role":"user","content":"again","run":{"idempotency_key":"k","workflow":{"stages":[{"name":"s","agents":[{"name":"echo","prompt":"x"}]}]}}}`, http.StatusCreated)
	if first["run_id"] != second["run_id"] || second["replayed"] != true || second["event"] != nil {
		t.Fatalf("a replayed post: first %v, second %v", first, second)
	}
	if n := humans(); n != 2 {
		t.Fatalf("a replayed post was stored again: %d messages", n)
	}
}

func TestPostMessageToARun(t *testing.T) {
	srv, _, s := newTestServer(t)
	defer srv.Close()
	ctx := context.Background()
	run := func(status core.RunStatus) (core.SessionID, core.RunID) {
		sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
		id, err := s.CreateRun(ctx, store.Run{TenantID: core.DefaultTenant, SessionID: sid, Owner: "another process", LeaseUntil: time.Now().Add(time.Hour), Status: status})
		if err != nil {
			t.Fatal(err)
		}
		return sid, id
	}
	sid, going := run(core.RunRunning)
	_, elsewhere := run(core.RunRunning)
	over, ended := run(core.RunSucceeded)
	for _, tc := range []struct {
		name string
		sid  core.SessionID
		to   string
		want int
		told any
	}{
		{"the run that is going", sid, ``, http.StatusCreated, string(going)},
		{"a named run", sid, `,"run_id":"` + string(going) + `"`, http.StatusCreated, string(going)},
		{"a run of another session", sid, `,"run_id":"` + string(elsewhere) + `"`, http.StatusNotFound, nil},
		{"no ID", sid, `,"run_id":"x"`, http.StatusBadRequest, nil},
		{"a run that is going and one to start", sid, `,"run":{"template":"t"},"run_id":"` + string(going) + `"`, http.StatusBadRequest, nil},
		{"no run left", over, ``, http.StatusCreated, nil},
		{"a run that has ended", over, `,"run_id":"` + string(ended) + `"`, http.StatusConflict, nil},
	} {
		resp, err := srv.Client().Post(srv.URL+"/v1/sessions/"+string(tc.sid)+"/messages", "application/json", strings.NewReader(`{"role":"user","content":"stop"`+tc.to+`}`))
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		if resp.StatusCode != tc.want || out["told_run_id"] != tc.told {
			t.Errorf("%s: status %d %v", tc.name, resp.StatusCode, out)
		}
	}
	if messages, _ := s.ListMessages(ctx, core.DefaultTenant, sid); len(messages) != 2 {
		t.Fatalf("%d messages stored, want the 2 that were accepted", len(messages))
	}
}

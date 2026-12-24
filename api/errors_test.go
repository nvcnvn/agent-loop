package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nvcnvn/agent-loop/api"
	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
	"github.com/nvcnvn/agent-loop/tool"
)

var errDown = errors.New("connect to user=app database=loop: connection refused")

// down is a store that finds things but cannot list or write them.
type down struct{ store.Store }

func (down) Commit(context.Context, store.Change) ([]core.Event, error) { return nil, errDown }
func (down) CreateSession(context.Context, store.Session) (core.SessionID, error) {
	return "", errDown
}
func (down) ListSessions(context.Context, core.TenantID, core.PrincipalID) ([]store.Session, error) {
	return nil, errDown
}
func (down) ListRuns(context.Context, core.TenantID, core.SessionID) ([]store.Run, error) {
	return nil, errDown
}
func (down) ListRunEvents(context.Context, core.TenantID, core.RunID, int64, int, ...string) ([]core.Event, error) {
	return nil, errDown
}
func (down) RequestCancel(context.Context, core.TenantID, core.RunID) error { return errDown }

func TestStoreFailureIsNotTheCallersFault(t *testing.T) {
	ctx := context.Background()
	s := store.NewMemStore()
	sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	rid, _ := s.CreateRun(ctx, store.Run{TenantID: core.DefaultTenant, SessionID: sid, Status: core.RunQueued})
	workflow := `{"stages":[{"name":"s","agents":[{"name":"a","prompt":"x"}]}]}`
	ended, _ := s.CreateRun(ctx, store.Run{TenantID: core.DefaultTenant, SessionID: sid, Status: core.RunFailed, Workflow: json.RawMessage(workflow)})
	orch := runtime.NewOrchestrator(down{s}, tool.NewRegistry(), []runtime.Agent{{Name: "a", Model: "m", Provider: model.NewMockProvider()}})
	srv := api.NewServer(orch, down{s})
	var log bytes.Buffer
	srv.Log = slog.New(slog.NewJSONHandler(&log, nil))
	h := srv.Handler()
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/v1/sessions", `{}`},
		{"GET", "/v1/sessions", ``},
		{"GET", "/v1/sessions/" + string(sid) + "/runs", ``},
		{"POST", "/v1/sessions/" + string(sid) + "/messages", `{"role":"user","content":"hi"}`},
		{"POST", "/v1/sessions/" + string(sid) + "/messages", `{"role":"user","content":"hi","run":{"workflow":` + workflow + `}}`},
		{"POST", "/v1/runs", `{"session_id":"` + string(sid) + `","workflow":` + workflow + `}`},
		{"GET", "/v1/runs/" + string(rid) + "/events", ``},
		{"POST", "/v1/runs/" + string(rid) + "/cancel", ``},
		{"POST", "/v1/runs/" + string(ended) + "/resume", ``},
		{"POST", "/v1/runs/" + string(ended) + "/reexecute", ``},
	} {
		log.Reset()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, strings.NewReader(c.body)))
		var e struct {
			Code, Message string
			Retryable     bool
			RequestID     string `json:"request_id"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil || rec.Code != http.StatusInternalServerError || e.Code != "internal_error" || !e.Retryable {
			t.Errorf("%s %s: %d %s", c.method, c.path, rec.Code, rec.Body)
		}
		if strings.Contains(e.Message, "refused") || e.RequestID == "" || e.RequestID != rec.Header().Get("X-Request-Id") {
			t.Errorf("%s %s: %s with header %q", c.method, c.path, rec.Body, rec.Header().Get("X-Request-Id"))
		}
		if l := log.String(); !strings.Contains(l, `"level":"ERROR"`) || !strings.Contains(l, "connection refused") || !strings.Contains(l, `"request_id":"`+e.RequestID+`"`) {
			t.Errorf("%s %s logs %s", c.method, c.path, l)
		}
	}
}

func TestRequestKeepsTheIDOfItsProxy(t *testing.T) {
	srv, _, _ := newTestServer(t)
	defer srv.Close()
	for given, kept := range map[string]bool{"req-1.a_B": true, "": false, "two words": false, strings.Repeat("x", 65): false} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/healthz", nil)
		req.Header.Set("X-Request-Id", given)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got := resp.Header.Get("X-Request-Id"); got == "" || (got == given) != kept {
			t.Errorf("sent %q, got %q", given, got)
		}
	}
}

func TestIdempotencyKeyMustBeText(t *testing.T) {
	srv, _, s := newTestServer(t)
	defer srv.Close()
	sid, _ := s.CreateSession(context.Background(), store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	body := `{"session_id":"` + string(sid) + `","idempotency_key":"a\u0000b","workflow":{"stages":[{"name":"s","agents":[{"name":"echo","prompt":"x"}]}]}}`
	resp, err := srv.Client().Post(srv.URL+"/v1/runs", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

// outage is a store whose writes fail once left of them have been made.
type outage struct {
	store.Store
	left atomic.Int32
}

func (s *outage) Commit(ctx context.Context, c store.Change) ([]core.Event, error) {
	if s.left.Add(-1) < 0 {
		return nil, errDown
	}
	return s.Store.Commit(ctx, c)
}

func TestReExecutionThatIsLostIsAFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for left := int32(0); ; left++ {
		s := &outage{Store: store.NewMemStore()}
		s.left.Store(1000)
		orch := runtime.NewOrchestrator(s, tool.NewRegistry(), []runtime.Agent{{Name: "a", Model: "m", Provider: model.NewMockProvider(model.MockResponse{Content: "x"})}})
		orch.Log = slog.New(slog.DiscardHandler)
		var run core.RunID
		for ev, err := range orch.Run(t.Context(), runtime.Ask("a", "x")) {
			if err != nil {
				t.Fatal(err)
			}
			run = ev.RunID
		}
		srv := api.NewServer(orch, s)
		srv.Log = orch.Log
		s.left.Store(left)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(ctx, "POST", "/v1/runs/"+string(run)+"/reexecute", nil))
		if ctx.Err() != nil {
			t.Fatalf("after %d writes: no answer", left)
		}
		var got struct{ Status, Code string }
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		if got.Status == string(core.RunSucceeded) {
			if left < 3 {
				t.Fatalf("%d writes were enough", left)
			}
			return
		}
		if (rec.Code != http.StatusOK || got.Status == "") && (rec.Code != http.StatusInternalServerError || got.Code != "internal_error") {
			t.Errorf("after %d writes: %d %s", left, rec.Code, rec.Body)
		}
	}
}

func TestRunRecordedWithoutRequestsIsNotReExecuted(t *testing.T) {
	srv, _, s := newTestServer(t)
	defer srv.Close()
	ctx := t.Context()
	sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	run, _ := s.CreateRun(ctx, store.Run{TenantID: core.DefaultTenant, SessionID: sid, Status: core.RunSucceeded, Workflow: json.RawMessage(`{}`)})
	if _, err := s.Append(ctx, []core.Event{{TenantID: core.DefaultTenant, SessionID: sid, RunID: run, StepID: "s", Type: core.EvModelStarted, Payload: json.RawMessage(`{}`)}}); err != nil {
		t.Fatal(err)
	}
	resp, err := srv.Client().Post(srv.URL+"/v1/runs/"+string(run)+"/reexecute", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var e struct{ Code string }
	if err := json.NewDecoder(resp.Body).Decode(&e); err != nil || resp.StatusCode != http.StatusUnprocessableEntity || e.Code != "not_recorded" {
		t.Fatal(resp.StatusCode, e, err)
	}
}

func TestClientThatLeavesIsNoServerError(t *testing.T) {
	s := store.NewMemStore()
	srv := api.NewServer(runtime.NewOrchestrator(s, tool.NewRegistry(), nil), down{s})
	var log bytes.Buffer
	srv.Log = slog.New(slog.NewJSONHandler(&log, nil))
	ctx, leave := context.WithCancel(t.Context())
	leave()
	srv.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, "GET", "/v1/sessions", nil))
	if l := log.String(); !strings.Contains(l, `"level":"INFO"`) || !strings.Contains(l, "refused") {
		t.Fatal(l)
	}
}

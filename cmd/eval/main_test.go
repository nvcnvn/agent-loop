package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

// answers is a model that echoes its prompt, spending as many tokens as told.
type answers struct {
	model.Provider
	tokens int64
	hang   bool
}

func (a answers) Chat(ctx context.Context, req model.ChatRequest) (model.ChatResponse, error) {
	if a.hang {
		<-ctx.Done()
		return model.ChatResponse{}, ctx.Err()
	}
	said := req.Messages[len(req.Messages)-1].Content
	if said == "break" {
		return model.ChatResponse{}, errors.New(`agent "cheap" broke`)
	}
	return model.ChatResponse{Message: model.Message{Role: model.RoleAssistant, Content: said}, Usage: core.Usage{TotalTokens: a.tokens}}, nil
}

// newServer serves the templates team (a writer and a checker), single, stuck and asking.
func newServer(t *testing.T, wrap func(http.Handler) http.Handler) (string, store.Store) {
	t.Helper()
	s := store.NewMemStore()
	mock := model.NewMockProvider()
	o := runtime.NewOrchestrator(s, tool.NewRegistry(), []runtime.Agent{
		{Name: "cheap", Model: "m", Provider: answers{mock, 10, false}},
		{Name: "stuck", Model: "m", Provider: answers{mock, 0, true}},
	})
	step := func(name string, agents ...runtime.AgentStep) runtime.Stage {
		return runtime.Stage{Name: name, Agents: agents}
	}
	ask := runtime.AgentStep{Name: "cheap", Prompt: "{{input.question}}"}
	check := step("final", runtime.AgentStep{Name: "cheap", Prompt: "42 {{stage.draft}}"})
	check.DependsOn = []string{"draft"}
	gate := step("final", ask)
	gate.ApproveOutput = true
	for name, stages := range map[string][]runtime.Stage{
		"team": {step("draft", ask), check}, "single": {step("final", ask)}, "asking": {gate},
		"stuck": {step("final", runtime.AgentStep{Name: "stuck", Prompt: "x"})},
	} {
		o.Workflows[name] = runtime.Workflow{Name: name, Stages: stages}
	}
	srv := httptest.NewServer(wrap(api.NewServer(o, s).Handler()))
	t.Cleanup(srv.Close)
	return srv.URL, s
}

func asIs(h http.Handler) http.Handler { return h }

var cases = []testCase{
	{Name: "easy", Input: map[string]string{"question": "is it 42"}, Check: []string{"grep", "-q", `"succeeded".*"output":{[^}]*42`}},
	{Name: "hard", Input: map[string]string{"question": "what is it"}, Check: []string{"sh", "-c", `grep -q "output.:{[^}]*42" || { echo no answer; exit 1; }`}},
}

func TestEvalComparesTemplates(t *testing.T) {
	var lost atomic.Int32
	url, _ := newServer(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && lost.Add(1)%3 == 0 {
				http.Error(w, "gone for a moment", http.StatusBadGateway)
				return
			}
			h.ServeHTTP(w, r)
		})
	})
	e := &evaluation{server: url, templates: []string{"team", "single"}, cases: cases, times: 3, timeout: 10 * time.Second, poll: time.Millisecond}
	if err := e.run(t.Context(), 2); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	e.report(&out)
	lines := strings.Split(out.String(), "\n")
	for i, want := range []string{"team single", "right 6/6 3/6", "easy 3/3 3/3", "hard 3/3 0/3", "tokens per run 20 10", "cost units per run 0 0", "time per run 0s 0s"} {
		if got := strings.Join(strings.Fields(lines[i]), " "); got != want {
			t.Errorf("line %d is %q, want %q", i, got, want)
		}
	}
	if strings.Count(out.String(), "hard on single, run ") != 3 || strings.Count(out.String(), ": check: no answer") != 3 {
		t.Error(out.String())
	}
}

func TestEvalGivesUpOnRunsThatDoNotEnd(t *testing.T) {
	url, s := newServer(t, asIs)
	e := &evaluation{server: url, templates: []string{"stuck", "asking"}, cases: cases[:1], times: 1, timeout: 200 * time.Millisecond, poll: time.Millisecond}
	if err := e.run(t.Context(), 2); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"took longer than 200ms", "awaiting_approval, and nobody"} {
		r := e.results[i][0][0]
		if !strings.HasPrefix(r.wrong, want) || strings.Contains(r.wrong, "still be going") {
			t.Errorf("%q, want %q", r.wrong, want)
		}
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			run, err := s.GetRun(t.Context(), core.DefaultTenant, r.ID)
			if err != nil || time.Now().After(end) {
				t.Fatalf("%s: %v", run.Status, err)
			}
			if run.Status == core.RunCanceled {
				break
			}
		}
	}
}

func TestEvalStopsWhenItCannotStartRuns(t *testing.T) {
	url, s := newServer(t, asIs)
	e := &evaluation{server: url, templates: []string{"stuck", "missing"}, cases: cases[:1], times: 1, timeout: time.Minute, poll: time.Millisecond}
	if err := e.run(t.Context(), 2); err == nil || !strings.Contains(err.Error(), `easy on missing: POST /v1/runs: 400`) {
		t.Fatal(err)
	}
	sessions, err := s.ListSessions(t.Context(), core.DefaultTenant, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, sess := range sessions {
		runs, _ := s.ListRuns(t.Context(), core.DefaultTenant, sess.ID)
		for _, r := range runs {
			if !r.CancelRequested && r.Status != core.RunCanceled {
				t.Errorf("run %s goes on: %s", r.ID, r.Status)
			}
		}
	}
	e = &evaluation{server: url, templates: []string{"single"}, cases: []testCase{{Name: "x", Check: []string{"/no/such/command"}}}, times: 1, timeout: time.Minute, poll: time.Millisecond}
	if err := e.run(t.Context(), 1); err == nil || !strings.Contains(err.Error(), "/no/such/command") {
		t.Fatal(err)
	}
}

func TestEvalSendsItsKey(t *testing.T) {
	url, _ := newServer(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer k" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			h.ServeHTTP(w, r)
		})
	})
	e := &evaluation{server: url, key: "k", templates: []string{"single"}, cases: cases[:1], times: 1, timeout: time.Minute, poll: time.Millisecond}
	if err := e.run(t.Context(), 1); err != nil || e.results[0][0][0].wrong != "" {
		t.Fatal(err, e.results)
	}
}

func TestLoadRefusesCasesItCannotCheck(t *testing.T) {
	for data, want := range map[string]string{
		`[{"name":"a","check":["true"],"input":{"q":"x"}}]`: "",
		`[{"name":"a","check":["/no/such/command"]}]`:       "/no/such/command", `[{"name":"a","check":["true"]}] []`: "cases.json", `[]`: "no cases",
		`[{"name":"a"}]`:                      "case 1 needs",
		`[{"name":"a","checks":["true"]}]`:    "checks",
		`[{"name":"a","check":["true"]}, {}]`: "case 2 needs",
		`{"name":"a"}`:                        "cases.json",
	} {
		path := filepath.Join(t.TempDir(), "cases.json")
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		err := new(evaluation).load(path)
		if (want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", data, err, want)
		}
	}
}

func FuzzCases(f *testing.F) {
	f.Add([]byte(`[{"name":"a","check":["true"],"input":{"q":"x"}}]`))
	f.Add([]byte(`[null]`))
	f.Fuzz(func(t *testing.T, data []byte) {
		path := filepath.Join(t.TempDir(), "cases.json")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		var e evaluation
		if e.load(path) == nil && (len(e.cases) == 0 || len(e.cases[0].Check) == 0) {
			t.Fatalf("%q is taken for cases", data)
		}
	})
}

// A run costs money, so what is lost on the way is asked for again, and only once.
func TestEvalAsksAgainWhatTheServerDidNotAnswer(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]int{}
	url, s := newServer(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			n := seen[r.Method+r.URL.Path]
			seen[r.Method+r.URL.Path]++
			mu.Unlock()
			if n%3 == 0 {
				http.Error(w, "busy", http.StatusServiceUnavailable)
				return
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			if n%3 == 1 { // done, but the answer is lost
				panic(http.ErrAbortHandler)
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
		})
	})
	e := &evaluation{server: url, templates: []string{"team"}, cases: cases[:1], times: 2, timeout: 10 * time.Second, poll: time.Millisecond}
	if err := e.run(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	sessions, err := s.ListSessions(t.Context(), core.DefaultTenant, "")
	if err != nil {
		t.Fatal(err)
	}
	started := 0
	for _, sess := range sessions {
		runs, _ := s.ListRuns(t.Context(), core.DefaultTenant, sess.ID)
		started += len(runs)
	}
	if started != 2 || len(e.results[0][0]) != 2 || e.results[0][0][0].wrong+e.results[0][0][1].wrong != "" {
		t.Fatalf("%d runs for %+v", started, e.results)
	}
}

func TestEvalReportsWhatWasOverWhenItIsStopped(t *testing.T) {
	url, _ := newServer(t, asIs)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e := &evaluation{server: url, templates: []string{"single", "stuck"}, cases: cases[:1], times: 3, timeout: time.Minute, poll: time.Millisecond}
	time.AfterFunc(300*time.Millisecond, cancel)
	if err := e.run(ctx, 1); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	var out strings.Builder
	e.report(&out)
	if fields := strings.Join(strings.Fields(out.String()), " "); !strings.HasPrefix(fields, "single stuck right 1/1 0/0") {
		t.Fatal(out.String())
	}
}

func TestEvalCountsAsWrong(t *testing.T) {
	url, _ := newServer(t, asIs)
	easy := map[string]string{"question": "42"}
	for want, c := range map[string]testCase{
		"check: took longer than":            {Name: "slow", Input: easy, Check: []string{"sleep", "60"}},
		"check: exit status 1":               {Name: "silent", Input: easy, Check: []string{"false"}},
		`failed: model: agent "cheap" broke`: {Name: "broken", Input: map[string]string{"question": "break"}, Check: []string{"true"}},
		"":                                   {Name: "whole", Input: easy, Check: []string{"grep", "-q", `"workflow":.*"input":{"question":"42"}`}},
	} {
		e := &evaluation{server: url, templates: []string{"single"}, cases: []testCase{c}, times: 1, timeout: 500 * time.Millisecond, poll: time.Millisecond}
		if err := e.run(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
		if r := e.results[0][0][0]; !strings.HasPrefix(r.wrong, want) || want == "" && r.wrong != "" || r.ID == "" {
			t.Errorf("%+v, want %q", r, want)
		}
	}
}

package runtime_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
)

// Acceptance: §Session and Run Lifecycle – a run started while another of its session is going does what its on_active says.
func TestStartInABusySession(t *testing.T) {
	for _, tc := range []struct {
		on       runtime.OnActive
		refused  error
		first    core.RunStatus
		together bool
		second   string
	}{
		{"", nil, core.RunSucceeded, true, "second"},
		{runtime.OnActiveParallel, nil, core.RunSucceeded, true, "second"},
		{runtime.OnActiveEnqueue, nil, core.RunSucceeded, false, "(did first), second"},
		{runtime.OnActiveReject, core.ErrConflict, core.RunSucceeded, false, ""},
		{runtime.OnActiveInterrupt, nil, core.RunCanceled, false, "second"},
	} {
		t.Run(string(tc.on), func(t *testing.T) {
			ctx, cancel := waitCtx()
			defer cancel()
			s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
			goOn, began := make(chan struct{}), make(chan struct{}, 9)
			o := oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
				told := turns(req)
				if strings.HasSuffix(told, "first") {
					<-goOn
					return answer("did first")
				}
				began <- struct{}{}
				return answer(told)
			}, e)
			start := func(sid core.SessionID, prompt string, on runtime.OnActive) (core.RunID, error) {
				w := oneStage("a")
				w.Stages[0].Agents[0].Prompt = prompt
				return o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: w, OnActive: on})
			}
			sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
			first, err := start(sid, "first", tc.on)
			if err != nil {
				t.Fatal(err)
			}
			second, err := start(sid, "second", tc.on)
			if !errors.Is(err, tc.refused) {
				t.Fatalf("second start: %v", err)
			}
			if tc.together {
				<-began
			} else if len(began) > 0 {
				t.Fatal("the second run began during the first")
			}
			close(goOn)
			if res, _ := o.Wait(ctx, core.DefaultTenant, first); res.Status != tc.first {
				t.Fatalf("%+v", res)
			}
			if tc.refused != nil {
				if runs, _ := s.ListRuns(ctx, core.DefaultTenant, sid); len(runs) != 1 {
					t.Fatalf("a refused run was stored: %+v", runs)
				}
				if _, err := start(sid, "second", tc.on); err != nil {
					t.Fatalf("the session is idle: %v", err)
				}
				return
			}
			if res, _ := o.Wait(ctx, core.DefaultTenant, second); res.Outputs["s"] != tc.second {
				t.Fatalf("%+v", res)
			}
		})
	}
}

func TestMessageGoesToTheRunThatIsGoingNotToOneInTheQueue(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	goOn := make(chan struct{})
	o := oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
		<-goOn
		return answer(turns(req))
	}, e)
	first := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	for r, _ := s.GetRun(ctx, core.DefaultTenant, first); r.Status != core.RunRunning; r, _ = s.GetRun(ctx, core.DefaultTenant, first) {
		time.Sleep(time.Millisecond)
	}
	sid := sessionOf(t, s, first)
	if _, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: oneStage("a"), OnActive: runtime.OnActiveEnqueue}); err != nil {
		t.Fatal(err)
	}
	if posted, err := o.PostMessage(ctx, wrote(sid, "stop")); err != nil || posted.Told != first {
		t.Fatalf("told %s, want %s: %v", posted.Told, first, err)
	}
	close(goOn)
	if res, err := o.Wait(ctx, core.DefaultTenant, first); err != nil || !strings.HasSuffix(res.Outputs["s"], "stop") {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestUnknownOnActiveIsRefused(t *testing.T) {
	orch, s, sid := setup(t, []runtime.Agent{{Name: "a", Model: "m", Provider: model.NewMockProvider()}})
	if _, err := orch.StartRun(t.Context(), runtime.StartRunInput{SessionID: sid, Workflow: oneStage("a"), OnActive: "queue"}); err == nil {
		t.Fatal("accepted")
	}
	if runs, _ := s.ListRuns(t.Context(), core.DefaultTenant, sid); len(runs) != 0 {
		t.Fatalf("stored %+v", runs)
	}
}

package runtime_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
)

func TestConversationIsStoredOnce(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	const calls, size = 30, 4096
	o := oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
		if n := len(toolAnswers(req)); n < calls {
			return callTools(fmt.Sprintf(`lookup {"n":%d,"text":%q}`, n, strings.Repeat("x", size)))
		}
		return answer("done")
	}, newEffects())
	a := o.Agents["a"]
	a.MaxToolLoops = calls + 1
	o.Agents["a"] = a
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{MaxToolCalls: 99, MaxModelCalls: 99})
	reExecutedAlike(ctx, t, o, run)
	events, err := s.ListRunEvents(ctx, core.DefaultTenant, run, 0, 0, core.EvModelStarted)
	if err != nil {
		t.Fatal(err)
	}
	stored := 0
	for _, ev := range events {
		stored += len(ev.HiddenPayload)
	}
	if len(events) != calls+1 || stored > 2*calls*size {
		t.Fatalf("%d requests in %d bytes", len(events), stored)
	}
}

func TestReExecutionRefusesARequestWithoutItsBeginning(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	for _, hidden := range []string{`{"after":"gone","kept":1,"messages":[]}`, `{"kept":1}`, `{"after":"first","kept":9}`, `{"after":"first","kept":-1}`} {
		s := store.NewMemStore()
		o := oneAgent(t, s, "o", nil, newEffects())
		sid := newSession(t, s)
		run, err := s.CreateRun(ctx, store.Run{TenantID: core.DefaultTenant, SessionID: sid, Status: core.RunSucceeded, Workflow: json.RawMessage(`{}`)})
		if err != nil {
			t.Fatal(err)
		}
		event := func(typ string, step core.StepID, payload, hidden string) core.Event {
			return core.Event{TenantID: core.DefaultTenant, SessionID: sid, RunID: run, TaskID: "t", StepID: step, Type: typ, Payload: json.RawMessage(payload), HiddenPayload: json.RawMessage(hidden)}
		}
		if _, err := s.Append(ctx, []core.Event{
			event(core.EvTaskSpawned, "", `{"agent":"a"}`, `null`),
			event(core.EvModelStarted, "first", `{}`, `{"request":{"step_id":"first","messages":[{"role":"user","content":"go"}]}}`),
			event(core.EvModelStarted, "second", `{}`, hidden),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := o.ReExecute(ctx, core.DefaultTenant, run, core.DefaultPrincipal); !errors.Is(err, runtime.ErrNotRecorded) {
			t.Errorf("%s: %v", hidden, err)
		}
	}
}

// Acceptance: §Reliability – a run goes on, whatever its model called a tool with.
func TestTakeoverAfterAToolInputThatIsNoJSON(t *testing.T) {
	for _, input := range []string{`{"a":`, ``, " {\n\"a\" : \"<b>\" } "} {
		ctx, cancel := waitCtx()
		defer cancel()
		s := store.NewMemStore()
		asked := map[int]string{} // the last conversation of each length
		reply := replyFunc(func(req model.ChatRequest) model.ChatResponse {
			text, err := json.Marshal(req.Messages)
			if before := asked[len(req.Messages)]; err != nil || before != "" && before != string(text) {
				t.Errorf("%q: asked with %s, before with %s: %v", input, text, before, err)
			}
			asked[len(req.Messages)] = string(text)
			if n := len(toolAnswers(req)); n < 3 {
				r := callTools(`lookup {}`)
				if n == 1 {
					r.ToolCalls[0].Input = json.RawMessage(input)
					r.Message.ToolCalls = r.ToolCalls
				}
				return r
			}
			return answer("done")
		})
		run := startAndDie(ctx, t, s, 17, reply, newEffects(), oneStage("a"))
		second := oneAgent(t, s, "second", reply, newEffects())
		if res := takeOver(ctx, t, second, run); res.Status != core.RunSucceeded {
			t.Errorf("%q: %+v", input, res)
		}
		reExecutedAlike(ctx, t, second, run)
	}
}

func TestConversationIsStoredOnceWhenTheRunParks(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
		if n := len(toolAnswers(req)); n < 3 {
			return callTools(fmt.Sprintf(`email {"n":%d}`, n))
		}
		return answer("done")
	}, newEffects())
	o.Policy.ApprovalRequired, o.ParkAfter = []string{"email"}, time.Millisecond
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	for {
		r, err := s.GetRun(ctx, core.DefaultTenant, run)
		if err != nil {
			t.Fatal(err)
		}
		if r.Status == core.RunSucceeded {
			break
		}
		if r.Status == core.RunAwaitingApproval && r.Owner == "" {
			open, err := s.ListApprovals(ctx, core.DefaultTenant, store.ApprovalFilter{RunID: run, Status: "requested"})
			if err != nil {
				t.Fatal(err)
			}
			for _, a := range open {
				if err := s.ResolveApproval(ctx, core.DefaultTenant, a.ID, "approved", core.DefaultPrincipal, json.RawMessage(`{}`)); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := o.Recover(ctx); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(time.Millisecond)
	}
	events, err := s.ListRunEvents(ctx, core.DefaultTenant, run, 0, 0, core.EvModelStarted)
	if err != nil || len(events) != 4 {
		t.Fatal(events, err)
	}
	for _, ev := range events[1:] {
		if strings.Contains(string(ev.HiddenPayload), `"request"`) {
			t.Errorf("stored whole: %s", ev.HiddenPayload)
		}
	}
	reExecutedAlike(ctx, t, o, run)
}

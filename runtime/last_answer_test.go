package runtime_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
)

// looksUpForever calls a tool as long as it may, and otherwise says how often it was asked to answer.
func looksUpForever(req model.ChatRequest) model.ChatResponse {
	if len(req.Tools) > 0 {
		return callTools(fmt.Sprintf(`lookup {"n":%d}`, len(toolAnswers(req))))
	}
	asked := 0
	for _, m := range req.Messages {
		if m.Role == model.RoleUser && strings.Contains(m.Content, "say what is missing") {
			asked++
		}
	}
	return answer(fmt.Sprintf(`{"found":%d,"asked":%d}`, len(toolAnswers(req)), asked))
}

// Acceptance: §Sub-agents – an agent that used up its tool loops answers with what it has, also when its process dies meanwhile.
func TestAgentOutOfToolLoopsAnswersWithWhatItHas(t *testing.T) {
	for left := 9; left < 22; left++ {
		t.Run(fmt.Sprintf("dying after %d writes", left), func(t *testing.T) {
			ctx, cancel := waitCtx()
			defer cancel()
			s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
			process := func(st store.Store, owner string) *runtime.Orchestrator {
				o := oneAgent(t, st, owner, looksUpForever, e)
				a := o.Agents["a"]
				a.MaxToolLoops = 2
				o.Agents["a"] = a
				return o
			}
			first := process(&dyingStore{Store: s, left: left}, "first")
			run := startRun(ctx, t, s, first, oneStage("a"), core.Limits{})
			res, err := first.Wait(ctx, core.DefaultTenant, run)
			if err != nil {
				if !stoppedHere(err) {
					t.Fatal(err)
				}
				res = takeOver(ctx, t, process(s, "second"), run)
			}
			if res.Outputs["s"] != `{"found":2,"asked":1}` {
				t.Fatalf("%+v", res)
			}
			events, _ := s.ListRunEvents(ctx, core.DefaultTenant, run, 0, 0)
			for _, ev := range events {
				if ev.Type == core.EvAgentMessage && strings.Contains(string(ev.Payload), `"partial":true`) {
					return
				}
			}
			t.Fatal("no event says that the answer is partial")
		})
	}
}

func TestAgentThatOnlyGaveWrongAnswersGetsNoFurtherCall(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, calls := store.NewMemStore(), 0
	o := orchestrator(s, toolsOf(t, nil, nil), runtime.Agent{Name: "a", Model: "m", MaxToolLoops: 2, Provider: replyFunc(func(model.ChatRequest) model.ChatResponse {
		calls++
		return answer(fmt.Sprintf("wrong answer number %d", calls))
	})})
	workflow := oneStage("a")
	workflow.Stages[0].OutputSchema = []byte(`{"type":"object"}`)
	run := startRun(ctx, t, s, o, workflow, core.Limits{})
	if res, _ := o.Wait(ctx, core.DefaultTenant, run); calls != 2 || !strings.Contains(res.FailureReason, "exceeded MaxToolLoops") {
		t.Fatalf("%d calls: %+v", calls, res)
	}
}

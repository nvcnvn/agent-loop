package runtime_test

import (
	"encoding/json"
	"testing"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/runtime"
)

// Acceptance: §Sequential Multi-Agent Workflow – a stage's verdict is one value of its answer, whatever else the answer says.
func TestStageDecidesOnOneValueOfItsAnswer(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","required":["verdict"]}`)
	for name, tc := range map[string]struct {
		when    string
		reviews []string
		drafts  int
	}{
		"text elsewhere does not count": {"^rejected$", []string{`{"why":"rejected","verdict":"approved"}`}, 1},
		"the value decides":             {"^rejected$", []string{`{"why":"approved","verdict":"rejected"}`, `{"verdict":"approved"}`}, 2},
		"a value that is not text":      {"^false$", []string{`{"verdict": false}`, `{"verdict": true}`}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			var reviews []model.MockResponse
			for _, r := range tc.reviews {
				reviews = append(reviews, model.MockResponse{Content: r})
			}
			drafts := 0
			writer := replyFunc(func(model.ChatRequest) model.ChatResponse {
				drafts++
				return answer([]string{"", "a first text", "something quite different"}[drafts])
			})
			orch, _, sid := setup(t, []runtime.Agent{{Name: "writer", Model: "m", Provider: writer}, {Name: "reviewer", Model: "m", Provider: model.NewMockProvider(reviews...)}})
			res, err := runWorkflow(t, orch, runtime.StartRunInput{SessionID: sid, Workflow: runtime.Workflow{Stages: []runtime.Stage{
				{Name: "write", Agents: []runtime.AgentStep{{Name: "writer", Prompt: "write"}}},
				{Name: "review", DecideOn: "verdict", HandBack: &runtime.HandBack{When: tc.when, To: "write"}, OutputSchema: schema, Agents: []runtime.AgentStep{{Name: "reviewer", Prompt: "review"}}},
			}}})
			if err != nil || res.Status != core.RunSucceeded || drafts != tc.drafts {
				t.Fatalf("%d drafts, want %d: %+v %v", drafts, tc.drafts, res, err)
			}
		})
	}
}

func TestStageStopsOnOneValueOfItsAnswer(t *testing.T) {
	worker := model.NewMockProvider()
	orch, _, sid := setup(t, []runtime.Agent{
		{Name: "triage", Model: "m", Provider: model.NewMockProvider(model.MockResponse{Content: `{"category":"spam"}`})},
		{Name: "worker", Model: "m", Provider: worker},
	})
	res, err := runWorkflow(t, orch, runtime.StartRunInput{SessionID: sid, Workflow: runtime.Workflow{Stages: []runtime.Stage{
		{Name: "triage", DecideOn: "category", StopWhen: "^spam$", OutputSchema: json.RawMessage(`{"required":["category"]}`), Agents: []runtime.AgentStep{{Name: "triage", Prompt: "triage"}}},
		{Name: "work", Agents: []runtime.AgentStep{{Name: "worker", Prompt: "work"}}},
	}}})
	if err != nil || res.Status != core.RunSucceeded || len(worker.Calls()) != 0 {
		t.Fatalf("%d calls after the stop: %+v %v", len(worker.Calls()), res, err)
	}
}

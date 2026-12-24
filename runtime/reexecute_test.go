package runtime_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/policy"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
	"github.com/nvcnvn/agent-loop/tool"
)

// runToReExecute runs one agent that sees session history, calls a tool,
// gets a tool error back, and answers.
func runToReExecute(t *testing.T) (*runtime.Orchestrator, store.Store, core.RunID, runtime.Result) {
	t.Helper()
	prov := model.NewMockProvider(
		model.MockResponse{ToolCalls: []model.ToolCall{
			{ID: "c1", Name: "math.add", Input: json.RawMessage(`{"a":19,"b":23}`)},
			{ID: "c2", Name: "no.such.tool", Input: json.RawMessage(`{}`)},
		}},
		model.MockResponse{Content: "the sum is 42"},
	)
	orch, s, sid := setup(t, []runtime.Agent{{Name: "calc", Instructions: "Add numbers.", Tools: []string{"math.add"}, Provider: prov}})
	ctx, cancel := waitCtx()
	defer cancel()
	if err := s.AddMessage(ctx, store.MessageProjection{SessionID: sid, Role: "user", Visibility: core.VisibilityParticipant, Content: "I like sums."}); err != nil {
		t.Fatal(err)
	}
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: runtime.Workflow{Stages: []runtime.Stage{
		{Name: "add", Agents: []runtime.AgentStep{{Name: "calc", Prompt: "19+23?"}}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := orch.Wait(ctx, core.DefaultTenant, runID)
	if err != nil {
		t.Fatal(err)
	}
	return orch, s, runID, res
}

// Acceptance: §Persistence and Replay – re-execute a run from recorded model and tool outputs.
func TestReExecuteReproducesRun(t *testing.T) {
	orch, s, runID, orig := runToReExecute(t)
	ctx, cancel := waitCtx()
	defer cancel()

	asker := core.PrincipalID("00000000-0000-0000-0000-0000000000b7")
	again, err := orch.ReExecute(ctx, core.DefaultTenant, runID, asker)
	if err != nil {
		t.Fatal(err)
	}
	if again.Status != orig.Status || !maps.Equal(again.Outputs, orig.Outputs) || again.RunID == runID {
		t.Fatalf("original=%+v re-executed=%+v", orig, again)
	}
	copyRun, err := s.GetRun(ctx, core.DefaultTenant, again.RunID)
	if err != nil || copyRun.ParentRunID != runID || copyRun.StartedBy != asker {
		t.Fatalf("copy parent=%q err=%v", copyRun.ParentRunID, err)
	}
	events, _ := s.ListRunEvents(ctx, core.DefaultTenant, again.RunID, 0, 0)
	var outputs []string
	for _, ev := range events {
		if ev.Type == core.EvToolCompleted {
			outputs = append(outputs, string(ev.Payload))
		}
	}
	if len(outputs) != 2 || !slices.Contains(outputs, `{"output":{"sum":42},"tool":"math.add"}`) {
		t.Fatalf("tool results=%v", outputs)
	}
	msgs, _ := s.ListMessages(ctx, core.DefaultTenant, copyRun.SessionID)
	if len(msgs) == 0 || msgs[0].Content != "I like sums." {
		t.Fatalf("history not copied: %+v", msgs)
	}
}

func TestReExecuteDetectsDivergence(t *testing.T) {
	orch, _, runID, _ := runToReExecute(t)
	agent := orch.Agents["calc"]
	agent.Instructions = "Add numbers carefully."
	orch.Agents["calc"] = agent

	ctx, cancel := waitCtx()
	defer cancel()
	again, err := orch.ReExecute(ctx, core.DefaultTenant, runID, core.SystemPrincipal)
	if again.Status != core.RunFailed || err == nil || !strings.Contains(again.FailureReason, model.ErrNoFixture.Error()) {
		t.Fatalf("status=%s err=%v reason=%s", again.Status, err, again.FailureReason)
	}
}

func TestReExecuteRefusesUnfinishedOrUnrecordedRuns(t *testing.T) {
	orch, s, sid := setup(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runID, err := s.CreateRun(ctx, store.Run{TenantID: core.DefaultTenant, SessionID: sid, Status: core.RunRunning, Workflow: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orch.ReExecute(ctx, core.DefaultTenant, runID, core.SystemPrincipal); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("running: err=%v", err)
	}
	if _, err := s.Commit(ctx, store.Change{TenantID: core.DefaultTenant, RunID: runID, Run: store.RunUpdate{Status: core.RunSucceeded}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(ctx, []core.Event{{TenantID: core.DefaultTenant, SessionID: sid, RunID: runID, Type: core.EvModelStarted, Payload: json.RawMessage(`{}`)}}); err != nil {
		t.Fatal(err)
	}
	if _, err := orch.ReExecute(ctx, core.DefaultTenant, runID, core.SystemPrincipal); !errors.Is(err, runtime.ErrNotRecorded) {
		t.Fatalf("unrecorded: err=%v", err)
	}
}

func TestReExecuteTellsAgentsWithTheSamePromptApart(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := oneAgent(t, s, "o", nil, newEffects())
	w := prompted("write")
	w.Stages[0].Kind = runtime.StageParallel
	w.Stages[0].Agents = nil
	for i := range 6 {
		name := fmt.Sprint("a", i)
		o.Agents[name] = runtime.Agent{Name: name, Model: "m", MaxToolLoops: 1, Provider: replyFunc(func(model.ChatRequest) model.ChatResponse { return answer("by " + name) })}
		w.Stages[0].Agents = append(w.Stages[0].Agents, runtime.AgentStep{Name: name, Prompt: "write"})
	}
	run, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: newSession(t, s), Workflow: w})
	if err != nil {
		t.Fatal(err)
	}
	res, err := o.Wait(ctx, core.DefaultTenant, run)
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if again, err := o.ReExecute(ctx, core.DefaultTenant, run, core.DefaultPrincipal); err != nil || again.Outputs["s"] != res.Outputs["s"] {
			t.Fatalf("%q %v, want %q", again.Outputs["s"], err, res.Outputs["s"])
		}
	}
}

func TestReExecuteTellsTwinsApart(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	twins := prompted("write")
	twins.Stages[0].Kind = runtime.StageParallel
	twins.Stages[0].Agents = []runtime.AgentStep{{Name: "kid", Prompt: "write"}, {Name: "kid", Prompt: "write"}}
	for name, w := range map[string]runtime.Workflow{"in a stage": twins, "delegated": prompted("go")} {
		t.Run(name, func(t *testing.T) {
			for range 30 {
				s := store.NewMemStore()
				o := oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
					if done := toolAnswers(req); len(done) > 0 {
						return answer(done[0].Content + done[1].Content)
					}
					return callTools(`delegate {"agent":"kid","task":"write"}`, `delegate {"agent":"kid","task":"write"}`)
				}, newEffects())
				lead := o.Agents["a"]
				lead.Children = []string{"kid"}
				o.Agents["a"] = lead
				o.Tools = tool.NewRegistry()
				var looked atomic.Int32
				o.Tools.Register(core.ToolDefinition{ID: "look", Name: "look", SideEffect: core.SideReadExternal}, tool.ExecutorFunc(func(context.Context, tool.Call) (tool.Result, error) {
					return tool.Result{Output: json.RawMessage(strconv.Itoa(int(looked.Add(1))))}, nil
				}))
				o.Agents["kid"] = runtime.Agent{Name: "kid", Model: "m", MaxToolLoops: 1, Tools: []string{"look"}, Provider: replyFunc(func(req model.ChatRequest) model.ChatResponse {
					if done := toolAnswers(req); len(done) > 0 {
						return answer("saw " + done[0].Content)
					}
					return callTools("look {}")
				})}
				run, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: newSession(t, s), Workflow: w, Limits: core.Limits{MaxConcurrent: 2}})
				if err != nil {
					t.Fatal(err)
				}
				reExecutedAlike(ctx, t, o, run)
			}
		})
	}
}

// failsAt is a model whose calls with the given numbers, from 1, fail.
type failsAt struct {
	replyFunc
	calls *int
	at    []int
}

func (f failsAt) Chat(ctx context.Context, req model.ChatRequest) (model.ChatResponse, error) {
	if *f.calls++; slices.Contains(f.at, *f.calls) {
		return model.ChatResponse{}, errors.New("no connection")
	}
	return f.replyFunc.Chat(ctx, req)
}

func TestReExecuteARunThatNeededMoreAttemptsThanItHas(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := oneAgent(t, s, "o", nil, newEffects())
	o.Agents["a"] = runtime.Agent{Name: "a", Model: "m", MaxToolLoops: 1, Provider: failsAt{replyFunc(func(model.ChatRequest) model.ChatResponse { return answer("at last") }), new(int), []int{1, 2, 3}}}
	w := prompted("do")
	w.Stages[0].Retry = runtime.RetryPolicy{MaxAttempts: 2}
	run, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: newSession(t, s), Workflow: w})
	if err != nil {
		t.Fatal(err)
	}
	if res, _ := o.Wait(ctx, core.DefaultTenant, run); res.Status != core.RunFailed {
		t.Fatalf("%+v", res)
	}
	if err := o.Resume(ctx, core.DefaultTenant, run, core.DefaultPrincipal, core.Limits{}); err != nil {
		t.Fatal(err)
	}
	reExecutedAlike(ctx, t, o, run)
}

func TestReExecutionStopsWhereTheOriginalGotNoReply(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	sid := newSession(t, s)
	o := oneAgent(t, s, "o", nil, newEffects())
	o.Agents["a"] = runtime.Agent{Name: "a", Model: "m", MaxToolLoops: 1, Provider: failsAt{replyFunc(func(model.ChatRequest) model.ChatResponse {
		_, _ = o.PostMessage(ctx, wrote(sid, "in blue"))
		return answer("plain")
	}), new(int), []int{2}}}
	run, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: prompted("write")})
	if err != nil {
		t.Fatal(err)
	}
	if res, _ := o.Wait(ctx, core.DefaultTenant, run); res.Status != core.RunFailed {
		t.Fatalf("%+v", res)
	}
	if again, err := o.ReExecute(ctx, core.DefaultTenant, run, core.DefaultPrincipal); again.Status != core.RunFailed || !strings.Contains(again.FailureReason, model.ErrNoFixture.Error()) {
		t.Fatalf("%+v %v", again, err)
	}
}

func TestReExecuteARunOutOfToolLoops(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
		if len(req.Tools) == 0 {
			return answer("what I have")
		}
		return callTools(fmt.Sprintf(`lookup {"q":%d}`, len(req.Messages)))
	}, newEffects())
	run, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: newSession(t, s), Workflow: prompted("find")})
	if err != nil {
		t.Fatal(err)
	}
	reExecutedAlike(ctx, t, o, run)
}

// withoutPlaces is a store whose runs were recorded before tasks had a place.
type withoutPlaces struct{ store.Store }

func (s withoutPlaces) ListRunEvents(ctx context.Context, tenant core.TenantID, run core.RunID, after int64, limit int, types ...string) ([]core.Event, error) {
	events, err := s.Store.ListRunEvents(ctx, tenant, run, after, limit, types...)
	for i := range events {
		events[i].Payload = bytes.ReplaceAll(events[i].Payload, []byte(`"place"`), []byte(`"was"`))
	}
	return events, err
}

func TestReExecuteARunRecordedBeforeTasksHadAPlace(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := withoutPlaces{store.NewMemStore()}
	o := oneAgent(t, s, "o", func(model.ChatRequest) model.ChatResponse { return answer("done") }, newEffects())
	run, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: newSession(t, s), Workflow: prompted("do")})
	if err != nil {
		t.Fatal(err)
	}
	reExecutedAlike(ctx, t, o, run)
}

// Acceptance: §Re-execution – the loops the original was allowed do not stop its copy.
func TestReExecuteGoesByTheLoopsOfTheOriginal(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	same := func(times int) replyFunc {
		return func(req model.ChatRequest) model.ChatResponse {
			if len(toolAnswers(req)) < times {
				return callTools(`lookup {}`)
			}
			return answer("done")
		}
	}
	for name, configure := range map[string]func(*runtime.Orchestrator){
		"patient":  func(o *runtime.Orchestrator) { o.LoopDet = policy.NewLoopDetector(100) },
		"approved": func(o *runtime.Orchestrator) { o.LoopResponse = runtime.LoopApprove },
		"resumed":  func(*runtime.Orchestrator) {},
	} {
		s := store.NewMemStore()
		o := oneAgent(t, s, "o", same(8), newEffects())
		configure(o)
		a := o.Agents["a"]
		a.MaxToolLoops = 20
		o.Agents["a"] = a
		run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
		if name == "approved" {
			id := awaitApprovalRequest(t, s, run)
			if err := s.ResolveApproval(ctx, core.DefaultTenant, id, "approved", core.DefaultPrincipal, nil); err != nil {
				t.Fatal(err)
			}
		}
		if name == "resumed" {
			if res, _ := o.Wait(ctx, core.DefaultTenant, run); res.Status != core.RunFailed {
				t.Fatalf("%+v", res)
			}
			if err := o.Resume(ctx, core.DefaultTenant, run, core.DefaultPrincipal, core.Limits{}); err != nil {
				t.Fatal(err)
			}
		}
		if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || res.Status != core.RunSucceeded {
			t.Fatalf("%s: %+v %v", name, res, err)
		}
		reExecutedAlike(ctx, t, o, run)
	}
}

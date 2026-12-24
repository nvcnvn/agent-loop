package runtime_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
)

func prompted(prompt string) runtime.Workflow {
	w := oneStage("a")
	w.Stages[0].Agents[0].Prompt = prompt
	return w
}

func newSession(t *testing.T, s store.Store) core.SessionID {
	t.Helper()
	sid, err := s.CreateSession(t.Context(), store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	if err != nil {
		t.Fatal(err)
	}
	return sid
}

// summarizes has the orchestrator's compaction agent answer with reply.
func summarizes(o *runtime.Orchestrator, reply model.Provider, c runtime.Compaction) {
	c.Agent = "summarizer"
	o.Agents[c.Agent], o.Compaction = runtime.Agent{Name: c.Agent, Model: "m", Provider: reply}, c
}

func TestRunInTurnSeesTheRequestsBeforeItsOwnWithTheirAnswers(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, began, goOn := store.NewMemStore(), make(chan struct{}, 9), make(chan struct{})
	var mu sync.Mutex
	var saw []string
	o := oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
		began <- struct{}{}
		<-goOn
		mu.Lock()
		defer mu.Unlock()
		saw = append(saw, turns(req))
		return answer("did it")
	}, newEffects())
	sid := newSession(t, s)
	var runs []core.RunID
	for i := range 4 {
		m := wrote(sid, fmt.Sprint("order ", i))
		m.Run = &runtime.StartRunInput{Workflow: prompted("do: {{input.message}}"), OnActive: runtime.OnActiveEnqueue}
		posted, err := o.PostMessage(ctx, m)
		if err != nil {
			t.Fatal(err)
		}
		runs = append(runs, posted.RunID)
	}
	<-began
	if err := o.Cancel(ctx, core.DefaultTenant, runs[1], core.DefaultPrincipal, "no longer"); err != nil {
		t.Fatal(err)
	}
	close(goOn)
	for i, run := range runs {
		if _, err := o.Wait(ctx, core.DefaultTenant, run); err != nil && i != 1 {
			t.Fatal(err)
		}
	}
	want := []string{"do: order 0", "order 0, order 1, (did it), do: order 2", "order 0, order 1, (did it), order 2, (did it), do: order 3"}
	if !reflect.DeepEqual(saw, want) {
		t.Fatalf("the runs saw\n%s", strings.Join(saw, "\n"))
	}
	for i, run := range runs {
		if i == 1 {
			continue
		}
		if again, err := o.ReExecute(ctx, core.DefaultTenant, run, core.DefaultPrincipal); err != nil || again.Outputs["s"] != "did it" {
			t.Fatalf("run %d again: %+v %v", i, again, err)
		}
	}
}

func TestSummaryKeepsWhatWasWrittenToARunMeanwhile(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	var last string
	o := oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
		switch told := turns(req); {
		case strings.HasSuffix(told, "later"):
			last = told
			return answer("y")
		case strings.HasSuffix(told, "beside"), len(toolAnswers(req)) > 0:
			return answer("done")
		}
		return callTools("email {}")
	}, newEffects())
	summarizes(o, replyFunc(func(req model.ChatRequest) model.ChatResponse { return answer("(" + req.Messages[0].Content + ")") }), runtime.Compaction{MaxMessages: 1})
	o.Policy.ApprovalRequired, o.ParkAfter = []string{"email"}, time.Millisecond
	run := startRun(ctx, t, s, o, prompted("ship"), core.Limits{})
	id := questions(ctx, t, s, run, 1)[0].ID
	parked(ctx, t, o)
	sid := sessionOf(t, s, run)
	start := func(prompt string) {
		run, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: prompted(prompt)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := o.Wait(ctx, core.DefaultTenant, run); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 { // so that a summary covers when the run began
		start("beside")
	}
	if posted, err := o.PostMessage(ctx, wrote(sid, "never on Fridays")); err != nil || posted.Told != run {
		t.Fatalf("%+v %v", posted, err)
	}
	start("beside")
	start("beside")
	decide(ctx, t, s, id, "approved")
	if _, err := o.Wait(ctx, core.DefaultTenant, run); err != nil {
		t.Fatal(err)
	}
	if start("later"); strings.Count(last, "Fridays") != 1 {
		t.Fatalf("a later run sees %q", last)
	}
}

func TestResumedRunKeepsItsHistory(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	var mu sync.Mutex
	summaries := 0
	o := oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse { return answer(turns(req)) }, newEffects())
	summarizes(o, replyFunc(func(model.ChatRequest) model.ChatResponse {
		mu.Lock()
		defer mu.Unlock()
		summaries++
		return answer(fmt.Sprint("summary ", summaries))
	}), runtime.Compaction{MaxMessages: 2})
	sid := newSession(t, s)
	write := func(what string) {
		for i := range 3 {
			if err := s.AddMessage(ctx, store.MessageProjection{SessionID: sid, Role: "user", Visibility: core.VisibilityParticipant, Content: fmt.Sprint(what, i)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	write("before")
	w := prompted("one")
	w.Stages = append(w.Stages, runtime.Stage{Name: "next", Agents: []runtime.AgentStep{{Name: "a", Prompt: "two"}}})
	run, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: w, Limits: core.Limits{MaxModelCalls: 2}})
	if err != nil {
		t.Fatal(err)
	}
	if res, _ := o.Wait(ctx, core.DefaultTenant, run); res.Status != core.RunPaused {
		t.Fatalf("%+v", res)
	}
	write("meanwhile")
	if err := o.Resume(ctx, core.DefaultTenant, run, core.DefaultPrincipal, core.Limits{MaxModelCalls: 3}); err != nil {
		t.Fatal(err)
	}
	res, err := o.Wait(ctx, core.DefaultTenant, run)
	if want := "Summary of the earlier conversation:\nsummary 1, "; err != nil || res.Outputs["s"] != want+"one" || res.Outputs["next"] != want+"two" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestRunCanceledWhileItsHistoryIsSummarized(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, began := store.NewMemStore(), make(chan struct{}, 1)
	o := oneAgent(t, s, "o", func(model.ChatRequest) model.ChatResponse { return answer("x") }, newEffects())
	summarizes(o, notifyingGate{began}, runtime.Compaction{MaxMessages: 1})
	sid := newSession(t, s)
	for range 2 {
		if err := s.AddMessage(ctx, store.MessageProjection{SessionID: sid, Role: "user", Visibility: core.VisibilityParticipant, Content: "hi"}); err != nil {
			t.Fatal(err)
		}
	}
	run, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: oneStage("a")})
	if err != nil {
		t.Fatal(err)
	}
	<-began
	if err := o.Cancel(ctx, core.DefaultTenant, run, core.DefaultPrincipal, "x"); err != nil {
		t.Fatal(err)
	}
	if res, _ := o.Wait(ctx, core.DefaultTenant, run); res.Status != core.RunCanceled {
		t.Fatalf("%+v", res)
	}
}

// notifyingGate is a model that never answers and tells when it is asked.
type notifyingGate struct{ asked chan struct{} }

func (notifyingGate) Name() string { return "gate" }
func (notifyingGate) Capabilities(context.Context, string) (model.Capabilities, error) {
	return model.Capabilities{ToolCalling: true}, nil
}
func (g notifyingGate) Chat(ctx context.Context, _ model.ChatRequest) (model.ChatResponse, error) {
	g.asked <- struct{}{}
	<-ctx.Done()
	return model.ChatResponse{}, ctx.Err()
}

func TestAnswerToAParkedRunIsNoHistoryOfItsNextStage(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
		if len(toolAnswers(req)) == 0 && turns(req) != "next" {
			return callTools(`ask_human {"question":"Which color?"}`)
		}
		return answer(turns(req))
	}, newEffects())
	o.ParkAfter = time.Millisecond
	a := o.Agents["a"]
	a.AskHuman = true
	o.Agents["a"] = a
	w := prompted("first")
	w.Stages = append(w.Stages, runtime.Stage{Name: "next", Agents: []runtime.AgentStep{{Name: "a", Prompt: "next"}}})
	run := startRun(ctx, t, s, o, w, core.Limits{})
	questions(ctx, t, s, run, 1)
	parked(ctx, t, o)
	if posted, err := o.PostMessage(ctx, wrote(sessionOf(t, s, run), "red")); err != nil || posted.Answered != run {
		t.Fatalf("%+v %v", posted, err)
	}
	res, err := o.Wait(ctx, core.DefaultTenant, run)
	if err != nil || res.Outputs["next"] != "next" {
		t.Fatalf("%+v %v", res, err)
	}
	if again, err := o.ReExecute(ctx, core.DefaultTenant, run, core.DefaultPrincipal); err != nil || !reflect.DeepEqual(again.Outputs, res.Outputs) {
		t.Fatalf("%+v %v", again, err)
	}
}

func TestRefusedStartStoresNoMessage(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, goOn := store.NewMemStore(), make(chan struct{})
	o := oneAgent(t, s, "o", func(model.ChatRequest) model.ChatResponse { <-goOn; return answer("x") }, newEffects())
	defer close(goOn)
	sid := newSession(t, s)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			m := wrote(sid, fmt.Sprint("m", i))
			m.Run = &runtime.StartRunInput{Workflow: prompted("x"), OnActive: runtime.OnActiveReject}
			_, _ = o.PostMessage(ctx, m)
		})
	}
	wg.Wait()
	messages, _ := s.ListMessages(ctx, core.DefaultTenant, sid)
	runs, _ := s.ListRuns(ctx, core.DefaultTenant, sid)
	var input map[string]string
	if len(runs) != 1 || len(messages) != 1 || json.Unmarshal(runs[0].Input, &input) != nil || input["message"] != messages[0].Content || messages[0].For != runs[0].ID {
		t.Fatalf("%d runs, messages %+v", len(runs), messages)
	}
}

package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/observe"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
	"github.com/nvcnvn/agent-loop/tool"
)

const inBackground = `delegate {"agent":"kid","task":%q,"background":true}`

// leadAndKid is a process whose agent "a" hands tasks to "kid", in the background if it wants.
func leadAndKid(t *testing.T, s store.Store, owner string, e *effects, lead, kid model.Provider) *runtime.Orchestrator {
	t.Helper()
	o := oneAgent(t, s, owner, nil, e)
	o.Agents["a"] = runtime.Agent{Name: "a", Model: "m", Provider: lead, Tools: []string{"lookup"}, Children: []string{"kid"}, Background: true, MaxToolLoops: 4}
	o.Agents["kid"] = runtime.Agent{Name: "kid", Model: "m", Provider: kid, Tools: []string{"lookup", "email"}, MaxToolLoops: 4}
	return o
}

func countTasks(ctx context.Context, t *testing.T, s store.Store, run core.RunID) map[core.TaskStatus]int {
	t.Helper()
	tasks, err := s.ListRunTasks(ctx, core.DefaultTenant, run)
	if err != nil {
		t.Fatal(err)
	}
	n := map[core.TaskStatus]int{}
	for _, task := range tasks {
		n[task.Status]++
	}
	return n
}

// Acceptance: §Multi-Agent Workflow – an agent goes on while the tasks it delegated in the background run, hears each
// answer once, whenever the process dies meanwhile, and finishes after the last; re-execution hears them at the same calls.
func TestAgentGoesOnWhileItsBackgroundTasksRun(t *testing.T) {
	for left := 4; left < 34; left++ {
		t.Run(fmt.Sprintf("dying after %d writes", left), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := waitCtx()
			defer cancel()
			s, e := store.NewMemStore(), newEffects()
			var wentOn atomic.Bool
			lead := replyFunc(func(req model.ChatRequest) model.ChatResponse {
				told := turns(req)
				switch {
				case len(toolAnswers(req)) == 0:
					return callTools(fmt.Sprintf(inBackground, "one"), fmt.Sprintf(inBackground, "two"))
				case len(toolAnswers(req)) == 2:
					return callTools("lookup {}")
				case !strings.Contains(told, "kid-1 is done:\ndid one") || !strings.Contains(told, "kid-2 is done:\ndid two"):
					wentOn.Store(true)
					return answer("nothing else to do")
				}
				return answer(fmt.Sprintf("%d %d", strings.Count(told, "did one"), strings.Count(told, "did two")))
			})
			kid := replyFunc(func(req model.ChatRequest) model.ChatResponse {
				if len(toolAnswers(req)) == 0 {
					return callTools("lookup {}")
				}
				for end := time.Now().Add(20 * time.Millisecond); !wentOn.Load() && time.Now().Before(end); {
					time.Sleep(time.Millisecond)
				}
				return answer("did " + req.Messages[0].Content)
			})
			first := leadAndKid(t, &dyingStore{Store: s, left: left}, "first", e, lead, kid)
			second := leadAndKid(t, s, "second", e, lead, kid)
			run := startRun(ctx, t, s, first, oneStage("a"), core.Limits{})
			res, err := first.Wait(ctx, core.DefaultTenant, run)
			if stoppedHere(err) {
				res = takeOver(ctx, t, second, run)
			} else if err != nil {
				t.Fatal(err)
			}
			if res.Outputs["s"] != "1 1" || res.Usage.SubAgents != 3 {
				t.Fatalf("%+v", res)
			}
			if n := countTasks(ctx, t, s, run); n[core.TaskCompleted] != 3 || len(n) != 1 {
				t.Fatalf("tasks %v", n)
			}
			if !wentOn.Load() {
				t.Fatal("the agent waited for its background tasks")
			}
			again, err := second.ReExecute(ctx, core.DefaultTenant, run, core.DefaultPrincipal)
			if n := countTasks(ctx, t, s, again.RunID); err != nil || !reflect.DeepEqual(again.Outputs, res.Outputs) || n[core.TaskCompleted] != 3 {
				t.Fatalf("again: %+v %v %v", again, n, err)
			}
		})
	}
}

func TestAgentCorrectsChecksAndCancelsBackgroundTasks(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := leadAndKid(t, s, "o", newEffects(), replyFunc(func(req model.ChatRequest) model.ChatResponse {
		done, told := toolAnswers(req), turns(req)
		switch len(done) {
		case 0:
			return callTools(fmt.Sprintf(inBackground, "one"), fmt.Sprintf(inBackground, "two"))
		case 2:
			return callTools(`background_task {"task":"kid-2","action":"cancel"}`, `background_task {"task":"kid-1","action":"check"}`,
				`background_task {"task":"kid-9","action":"check"}`, `background_task {"task":"kid-1","action":"message","message":"in blue"}`)
		case 6:
			if !strings.Contains(told, "did one") {
				return answer("waiting")
			}
			return callTools(`background_task {"task":"kid-1","action":"message","message":"too late"}`)
		}
		var said []string
		for _, m := range done {
			said = append(said, m.Content)
		}
		return answer(strings.Join(said, "\n") + "\n" + told)
	}), replyFunc(func(req model.ChatRequest) model.ChatResponse {
		time.Sleep(time.Millisecond)
		told := turns(req)
		if strings.Contains(told, "in blue") {
			return answer("did one: " + told)
		}
		return callTools(fmt.Sprintf(`lookup {"n":%d}`, len(toolAnswers(req))))
	}))
	kid := o.Agents["kid"]
	kid.MaxToolLoops = 10000
	o.Agents["kid"] = kid
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{MaxModelCalls: 9999, MaxToolCalls: 9999})
	res, err := o.Wait(ctx, core.DefaultTenant, run)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`{"agent":"kid","background":"kid-1"}`, `{"status":"canceled","task":"kid-2"}`, `{"last_step":"`,
		`no background task \"kid-9\"; yours are: kid-1, kid-2`, "Background task kid-2 was canceled.",
		"The agent that gave you this task adds: in blue", "background task kid-1 has ended",
	} {
		if strings.Count(res.Outputs["s"], want) != 1 {
			t.Errorf("%q is %d times in\n%s", want, strings.Count(res.Outputs["s"], want), res.Outputs["s"])
		}
	}
	if n := countTasks(ctx, t, s, run); n[core.TaskCompleted] != 2 || n[core.TaskRunning] > 0 {
		t.Errorf("tasks %v", n)
	}
	if again, err := o.ReExecute(ctx, core.DefaultTenant, run, core.DefaultPrincipal); err != nil || !reflect.DeepEqual(again.Outputs, res.Outputs) {
		t.Fatalf("again: %+v %v", again, err)
	}
}

// waitsFor gives lead a background task and answers with what it was told in the end.
func waitsFor(req model.ChatRequest) model.ChatResponse {
	if told := turns(req); len(toolAnswers(req)) > 0 {
		if strings.Contains(told, "Background task") {
			return answer(told)
		}
		return answer("waiting")
	}
	return callTools(fmt.Sprintf(inBackground, "one"))
}

func TestFailedBackgroundTaskIsNewsForTheAgentNotAFailure(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := leadAndKid(t, s, "o", newEffects(), replyFunc(waitsFor), &flaky{err: errors.New("no connection")})
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || !strings.Contains(res.Outputs["s"], "Background task kid-1 failed: ") {
		t.Fatalf("%+v %v", res, err)
	}
}

// flaky is a model that fails with err.
type flaky struct{ err error }

func (*flaky) Name() string { return "flaky" }
func (*flaky) Capabilities(context.Context, string) (model.Capabilities, error) {
	return model.Capabilities{ToolCalling: true}, nil
}
func (f *flaky) Chat(context.Context, model.ChatRequest) (model.ChatResponse, error) {
	return model.ChatResponse{}, f.err
}

func TestBudgetSpentInTheBackgroundPausesTheRun(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := leadAndKid(t, s, "o", newEffects(), replyFunc(waitsFor), replyFunc(func(req model.ChatRequest) model.ChatResponse {
		if n := len(toolAnswers(req)); n < 3 {
			return callTools(fmt.Sprintf(`lookup {"n":%d}`, n))
		}
		return answer("did one")
	}))
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{MaxModelCalls: 4})
	if res, _ := o.Wait(ctx, core.DefaultTenant, run); res.Status != core.RunPaused || !strings.Contains(res.FailureReason, "budget") {
		t.Fatalf("%+v", res)
	}
	if err := o.Resume(ctx, core.DefaultTenant, run, core.DefaultPrincipal, core.Limits{MaxModelCalls: 20}); err != nil {
		t.Fatal(err)
	}
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || strings.Count(res.Outputs["s"], "did one") != 1 {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestRunParksWhenOnlyABackgroundTaskWaitsForAPerson(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), newEffects()
	o := leadAndKid(t, s, "o", e, replyFunc(waitsFor), replyFunc(func(req model.ChatRequest) model.ChatResponse {
		if len(toolAnswers(req)) == 0 {
			return callTools("email {}")
		}
		return answer("did one")
	}))
	o.Policy.ApprovalRequired, o.ParkAfter = []string{"email"}, time.Millisecond
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	id := questions(ctx, t, s, run, 1)[0].ID
	parked(ctx, t, o)
	decide(ctx, t, s, id, "approved")
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || strings.Count(res.Outputs["s"], "did one") != 1 || e.emails != 1 {
		t.Fatalf("%d emails, %+v %v", e.emails, res, err)
	}
}

func TestPersonReachesAnAgentThatWaitsForItsBackgroundTasks(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, goOn, waiting := store.NewMemStore(), make(chan struct{}), make(chan struct{}, 9)
	o := leadAndKid(t, s, "o", newEffects(), replyFunc(func(req model.ChatRequest) model.ChatResponse {
		told := turns(req)
		switch {
		case len(toolAnswers(req)) == 0:
			return callTools(fmt.Sprintf(inBackground, "one"))
		case strings.Contains(told, "stop it") && len(toolAnswers(req)) == 1:
			return callTools(`background_task {"task":"kid-1","action":"cancel"}`)
		case strings.Contains(told, "stop it"):
			return answer("stopped")
		}
		waiting <- struct{}{}
		return answer("waiting")
	}), notifyingGate{goOn})
	go func() { <-goOn }()
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	<-waiting
	if posted, err := o.PostMessage(ctx, wrote(sessionOf(t, s, run), "stop it")); err != nil || posted.Told != run {
		t.Fatalf("%+v %v", posted, err)
	}
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || res.Outputs["s"] != "stopped" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestFailedAgentStopsItsBackgroundTasks(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, asked := store.NewMemStore(), make(chan struct{}, 1)
	o := leadAndKid(t, s, "o", newEffects(), nil, notifyingGate{asked})
	a := o.Agents["a"]
	a.Provider = failsAfterDelegating{asked}
	o.Agents["a"] = a
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	if res, _ := o.Wait(ctx, core.DefaultTenant, run); res.Status != core.RunFailed || !strings.Contains(res.FailureReason, "no connection") {
		t.Fatalf("%+v", res)
	}
	if n := countTasks(ctx, t, s, run); n[core.TaskFailed] != 2 {
		t.Fatalf("tasks %v", n)
	}
	events, _ := s.ListRunEvents(ctx, core.DefaultTenant, run, 0, 0)
	if last := events[len(events)-1]; last.Type != core.EvRunStateChanged || slices.ContainsFunc(events, func(ev core.Event) bool { return ev.Type == core.EvTaskMessage }) {
		t.Fatalf("last event %+v", last)
	}
}

type failsAfterDelegating struct{ kidWorks chan struct{} }

func (failsAfterDelegating) Name() string { return "fails" }
func (failsAfterDelegating) Capabilities(context.Context, string) (model.Capabilities, error) {
	return model.Capabilities{ToolCalling: true}, nil
}
func (f failsAfterDelegating) Chat(_ context.Context, req model.ChatRequest) (model.ChatResponse, error) {
	if len(toolAnswers(req)) == 0 {
		return callTools(fmt.Sprintf(inBackground, "one")), nil
	}
	<-f.kidWorks
	return model.ChatResponse{}, errors.New("no connection")
}

func TestBackgroundNewsAndCorrectionsAreNotRepeatedAfterACrash(t *testing.T) {
	const correction = "The agent that gave you this task adds"
	for left := 4; left <= 30; left++ {
		dying := dyingStore{left: left}
		if left == 30 {
			dying = dyingStore{left: 99999, last: correction}
		}
		t.Run(fmt.Sprintf("dying after %d writes %s", dying.left, dying.last), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := waitCtx()
			defer cancel()
			s, e := store.NewMemStore(), newEffects()
			lead := replyFunc(func(req model.ChatRequest) model.ChatResponse {
				told := turns(req)
				switch {
				case len(toolAnswers(req)) == 0:
					return callTools(`delegate {"agent":"bad","task":"fail","background":true}`, fmt.Sprintf(inBackground, "work"))
				case len(toolAnswers(req)) == 2:
					return callTools(`background_task {"task":"kid-2","action":"message","message":"in blue"}`)
				case strings.Contains(told, "bad-1 failed") && strings.Contains(told, "kid-2 is done"):
					return answer(told)
				}
				return answer("waiting")
			})
			kid := replyFunc(func(req model.ChatRequest) model.ChatResponse {
				told := turns(req)
				if strings.HasPrefix(told, "work") && strings.Contains(told, "in blue") {
					return answer("did " + told)
				}
				time.Sleep(time.Millisecond)
				return callTools(fmt.Sprintf(`lookup {"n":%d}`, len(toolAnswers(req))))
			})
			dying.Store = s
			first := leadAndKid(t, &dying, "first", e, lead, kid)
			second := leadAndKid(t, s, "second", e, lead, kid)
			for _, o := range []*runtime.Orchestrator{first, second} {
				o.Agents["bad"] = runtime.Agent{Name: "bad", Model: "m", Provider: &flaky{err: errors.New("no connection")}, MaxToolLoops: 4}
				k := o.Agents["kid"]
				k.MaxToolLoops = 10000
				o.Agents["kid"] = k
				a := o.Agents["a"]
				a.Children = append(a.Children, "bad")
				o.Agents["a"] = a
			}
			run := startRun(ctx, t, s, first, oneStage("a"), core.Limits{MaxModelCalls: 99999, MaxToolCalls: 99999})
			res, err := first.Wait(ctx, core.DefaultTenant, run)
			if stoppedHere(err) {
				res = takeOver(ctx, t, second, run)
			} else if err != nil {
				t.Fatal(err)
			}
			for _, once := range []string{"bad-1 failed", "kid-2 is done", "in blue"} {
				if n := strings.Count(res.Outputs["s"], once); n != 1 {
					t.Errorf("%q %d times in %s", once, n, res.Outputs["s"])
				}
			}
		})
	}
}

func TestBackgroundTasksRunWithinTheConcurrencyLimit(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	var now, most atomic.Int32
	o := leadAndKid(t, s, "o", newEffects(), replyFunc(func(req model.ChatRequest) model.ChatResponse {
		switch told := turns(req); {
		case len(toolAnswers(req)) == 0:
			return callTools(fmt.Sprintf(inBackground, "one"), fmt.Sprintf(inBackground, "two"), fmt.Sprintf(inBackground, "three"), fmt.Sprintf(inBackground, "four"))
		default:
			return answer(fmt.Sprint(strings.Count(told, "did it")))
		}
	}), replyFunc(func(model.ChatRequest) model.ChatResponse {
		n := now.Add(1)
		defer now.Add(-1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		time.Sleep(5 * time.Millisecond)
		return answer("did it")
	}))
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{MaxConcurrent: 2})
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || res.Outputs["s"] != "4" || most.Load() != 2 {
		t.Fatalf("%d at a time, %+v %v", most.Load(), res, err)
	}
}

func TestAgentWithoutBackgroundWaitsForItsTasks(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := leadAndKid(t, s, "o", newEffects(), replyFunc(func(req model.ChatRequest) model.ChatResponse {
		if done := toolAnswers(req); len(done) > 0 {
			return answer(done[0].Content)
		}
		if len(req.Tools) != 2 || strings.Contains(string(req.Tools[1].InputSchema), "background") {
			t.Errorf("tools %+v", req.Tools)
		}
		return callTools(fmt.Sprintf(inBackground, "one"))
	}), replyFunc(func(model.ChatRequest) model.ChatResponse { return answer("did one") }))
	a := o.Agents["a"]
	a.Background = false
	o.Agents["a"] = a
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || !strings.Contains(res.Outputs["s"], `"answer":"did one"`) {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestTheSameCheckOnManyBackgroundTasksIsNoLoop(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := leadAndKid(t, s, "o", newEffects(), replyFunc(func(req model.ChatRequest) model.ChatResponse {
		switch len(toolAnswers(req)) {
		case 0:
			return callTools(fmt.Sprintf(inBackground, "find out about "+req.Messages[0].Content))
		case 1:
			return callTools(`background_task {"task":"kid-1","action":"check"}`)
		}
		return answer("fine")
	}), replyFunc(func(model.ChatRequest) model.ChatResponse { return answer("did one") }))
	wf := runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Kind: runtime.StageParallel}}}
	for i := range 5 {
		wf.Stages[0].Agents = append(wf.Stages[0].Agents, runtime.AgentStep{Name: "a", Prompt: fmt.Sprint("topic ", i)})
	}
	run := startRun(ctx, t, s, o, wf, core.Limits{})
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || res.Status != core.RunSucceeded {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestReExecutionOfNewsThatMadeTheTaskTooLong(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := leadAndKid(t, s, "o", newEffects(), replyFunc(func(req model.ChatRequest) model.ChatResponse {
		told := turns(req)
		switch {
		case strings.Contains(told, "Background task kid-1 is done"), strings.Contains(told, "SUM"):
			return answer("final with the news")
		case len(toolAnswers(req)) == 0:
			return callTools(fmt.Sprintf(inBackground, "one"))
		case len(toolAnswers(req)) == 1:
			return callTools("lookup {}")
		}
		return answer("waiting")
	}), replyFunc(func(model.ChatRequest) model.ChatResponse {
		time.Sleep(30 * time.Millisecond)
		return answer("did one " + strings.Repeat("a long report ", 200))
	}))
	o.Agents["sum"] = runtime.Agent{Name: "sum", Model: "m", Provider: replyFunc(func(model.ChatRequest) model.ChatResponse { return answer("SUM") })}
	o.Compaction = runtime.Compaction{Agent: "sum", TaskMaxTokens: 300}
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || res.Outputs["s"] != "final with the news" {
		t.Fatalf("%+v %v", res, err)
	}
	reExecutedAlike(ctx, t, o, run)
}

func TestReExecutionOfAnAgentThatHearsItsLeadAndItsHelperAtOnce(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	kidDone, corrected := make(chan struct{}), make(chan struct{})
	var once atomic.Bool
	lead := replyFunc(func(req model.ChatRequest) model.ChatResponse {
		told := turns(req)
		switch {
		case len(toolAnswers(req)) == 0:
			return callTools(`delegate {"agent":"mid","task":"one","background":true}`)
		case len(toolAnswers(req)) == 1:
			return callTools(`background_task {"task":"mid-1","action":"message","message":"in blue"}`)
		case strings.Contains(told, "mid-1 is done"):
			return answer(told)
		}
		if once.CompareAndSwap(false, true) {
			close(corrected)
		}
		return answer("waiting")
	})
	mid := replyFunc(func(req model.ChatRequest) model.ChatResponse {
		told := turns(req)
		switch len(toolAnswers(req)) {
		case 0:
			return callTools(fmt.Sprintf(inBackground, "sub"))
		case 1:
			<-corrected
			<-kidDone
			time.Sleep(20 * time.Millisecond)
			return callTools("lookup {}")
		}
		if strings.Contains(told, "in blue") && strings.Contains(told, "did sub") {
			return answer("mid has both")
		}
		return answer("mid lacks some")
	})
	kid := replyFunc(func(model.ChatRequest) model.ChatResponse {
		close(kidDone)
		return answer("did sub")
	})
	o := leadAndKid(t, s, "o", newEffects(), lead, kid)
	a := o.Agents["a"]
	a.Children = []string{"mid"}
	o.Agents["a"] = a
	o.Agents["mid"] = runtime.Agent{Name: "mid", Model: "m", Provider: mid, Tools: []string{"lookup"}, Children: []string{"kid"}, Background: true, MaxToolLoops: 4}
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || !strings.HasSuffix(res.Outputs["s"], "mid has both") {
		t.Fatalf("%+v %v", res, err)
	}
	reExecutedAlike(ctx, t, o, run)
}

func TestAToolWithABackgroundInputIsNoDelegation(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), newEffects()
	reply := replyFunc(func(req model.ChatRequest) model.ChatResponse {
		switch len(toolAnswers(req)) {
		case 0:
			return callTools(`shell {"cmd":"make","background":true}`)
		case 1:
			return callTools(`lookup {}`)
		}
		return answer(turns(req))
	})
	mk := func(st store.Store, owner string) *runtime.Orchestrator {
		o := oneAgent(t, st, owner, reply, e)
		if err := o.Tools.Register(core.ToolDefinition{ID: "shell", Name: "shell", SideEffect: core.SideReadExternal}, tool.ExecutorFunc(func(context.Context, tool.Call) (tool.Result, error) {
			return tool.Result{Output: json.RawMessage(`{"background":"job-1"}`)}, nil
		})); err != nil {
			t.Fatal(err)
		}
		a := o.Agents["a"]
		a.Tools = append(a.Tools, "shell")
		o.Agents["a"] = a
		return o
	}
	first, second := mk(&dyingStore{Store: s, left: 11}, "first"), mk(s, "second")
	run := startRun(ctx, t, s, first, oneStage("a"), core.Limits{})
	if _, err := first.Wait(ctx, core.DefaultTenant, run); !stoppedHere(err) {
		t.Fatal(err)
	}
	if res := takeOver(ctx, t, second, run); res.Status != core.RunSucceeded || strings.Contains(res.Outputs["s"], "Background task") {
		t.Fatalf("%+v", res)
	}
}

func TestAnswerIsCheckedBeforeTheAgentHearsMore(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	sid := newSession(t, s)
	var o *runtime.Orchestrator
	o = oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
		if told := turns(req); strings.Contains(told, "does not match") && strings.Contains(told, "in blue") {
			return answer(`{"x":1}`)
		}
		if _, err := o.PostMessage(ctx, wrote(sid, "in blue")); err != nil {
			t.Error(err)
		}
		return answer("not json")
	}, newEffects())
	w := prompted("go")
	w.Stages[0].OutputSchema = json.RawMessage(`{"type":"object","required":["x"]}`)
	run, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: w})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || res.Usage.ModelCalls != 2 {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestReplyOfAnAgentThatWaitsNeedsNoSchema(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := leadAndKid(t, s, "o", newEffects(), replyFunc(func(req model.ChatRequest) model.ChatResponse {
		switch told := turns(req); {
		case len(toolAnswers(req)) == 0:
			return callTools(fmt.Sprintf(inBackground, "one"))
		case strings.Contains(told, "does not match"):
			t.Error("told that waiting is no answer")
		case !strings.Contains(told, "is done"):
			return answer("waiting")
		}
		return answer(`{"x":1}`)
	}), replyFunc(func(model.ChatRequest) model.ChatResponse {
		time.Sleep(10 * time.Millisecond)
		return answer("did one")
	}))
	w := oneStage("a")
	w.Stages[0].OutputSchema = json.RawMessage(`{"type":"object","required":["x"]}`)
	run := startRun(ctx, t, s, o, w, core.Limits{})
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || res.Outputs["s"] != `{"x":1}` {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestShutdownIsNoNewsOfABackgroundTask(t *testing.T) {
	for i := range 200 {
		ctx, cancel := waitCtx()
		s, began := store.NewMemStore(), make(chan struct{}, 1)
		o := leadAndKid(t, s, "o", newEffects(), replyFunc(waitsFor), replyFunc(func(model.ChatRequest) model.ChatResponse {
			began <- struct{}{}
			return callTools("email {}", "email {}")
		}))
		o.Policy.ApprovalRequired = []string{"email"}
		run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
		<-began
		time.Sleep(time.Duration(i%60) * time.Microsecond)
		now, stop := context.WithCancel(ctx)
		stop()
		_ = o.Shutdown(now)
		if news, err := s.ListRunEvents(ctx, core.DefaultTenant, run, 0, 0, core.EvTaskMessage); err != nil || len(news) > 0 {
			t.Fatalf("%d: %v %v", i, news, err)
		}
		cancel()
	}
}

// unreachable is a model whose server does not say what it can do.
type unreachable struct{ replyFunc }

func (unreachable) Capabilities(context.Context, string) (model.Capabilities, error) {
	return model.Capabilities{}, errors.New("GET https://x/?key=s3cr3t-key-value: 401")
}

func TestBackgroundNewsNamesTheHelperAndKeepsSecrets(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := leadAndKid(t, s, "o", newEffects(), replyFunc(func(req model.ChatRequest) model.ChatResponse {
		if len(toolAnswers(req)) == 0 {
			return callTools(fmt.Sprintf(inBackground, "one"), `delegate {"agent":"nobody","task":"two","background":true}`, `delegate {"agent":"broken","task":"three","background":true}`)
		}
		return answer(turns(req))
	}), replyFunc(func(model.ChatRequest) model.ChatResponse { return answer("did one") }))
	o.Redactor, _ = observe.NewRedactor()
	o.Redactor.Add("s3cr3t-key-value")
	o.Agents["broken"] = runtime.Agent{Name: "broken", Model: "m", Tools: []string{"lookup"}, Provider: unreachable{}}
	a := o.Agents["a"]
	a.Children = append(a.Children, "broken")
	o.Agents["a"] = a
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	if _, err := o.Wait(ctx, core.DefaultTenant, run); err != nil {
		t.Fatal(err)
	}
	if failed, err := s.ListRunEvents(ctx, core.DefaultTenant, run, 0, 0, core.EvError); err != nil || len(failed) != 1 || strings.Contains(string(failed[0].Payload), "s3cr3t") {
		t.Errorf("%s %v", failed[0].Payload, err)
	}
	news, err := s.ListRunEvents(ctx, core.DefaultTenant, run, 0, 0, core.EvTaskMessage)
	if err != nil || len(news) != 2 {
		t.Fatalf("%v %v", news, err)
	}
	for _, ev := range news {
		var p struct{ Background, Content string }
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			t.Fatal(err)
		}
		helper, _, _ := strings.Cut(p.Background, "-")
		if ev.ActorID != core.AgentPrincipal(helper) || ev.Visibility != core.VisibilityInternal || strings.Contains(p.Content, "s3cr3t") {
			t.Errorf("%+v %s", ev, ev.Payload)
		}
	}
}

func TestCanceledBackgroundTaskStaysCanceledAfterACrash(t *testing.T) {
	lead := replyFunc(func(req model.ChatRequest) model.ChatResponse {
		switch done := toolAnswers(req); len(done) {
		case 0:
			return callTools(fmt.Sprintf(inBackground, "one"), fmt.Sprintf(inBackground, "two"))
		case 2:
			return callTools(`background_task {"task":"kid-2","action":"cancel"}`, `background_task {"task":"kid-1","action":"cancel"}`)
		case 4:
			return callTools("lookup {}")
		case 5:
			return callTools(`background_task {"task":"kid-1","action":"check"}`, `background_task {"task":"kid-2","action":"check"}`)
		default:
			return answer(done[5].Content + done[6].Content)
		}
	})
	kid := replyFunc(func(req model.ChatRequest) model.ChatResponse {
		time.Sleep(time.Millisecond)
		return callTools(fmt.Sprintf(`lookup {"n":%d}`, len(toolAnswers(req))))
	})
	for left := 12; left < 30; left++ {
		ctx, cancel := waitCtx()
		s, e := store.NewMemStore(), newEffects()
		first, second := leadAndKid(t, &dyingStore{Store: s, left: left}, "first", e, lead, kid), leadAndKid(t, s, "second", e, lead, kid)
		for _, o := range []*runtime.Orchestrator{first, second} {
			k := o.Agents["kid"]
			k.MaxToolLoops = 10000
			o.Agents["kid"] = k
		}
		run := startRun(ctx, t, s, first, oneStage("a"), core.Limits{MaxConcurrent: 1, MaxModelCalls: 9999, MaxToolCalls: 9999})
		res, err := first.Wait(ctx, core.DefaultTenant, run)
		if stoppedHere(err) {
			res = takeOver(ctx, t, second, run)
		} else if err != nil {
			t.Fatal(err)
		}
		if strings.Count(res.Outputs["s"], `"status":"canceled"`) != 2 {
			t.Errorf("died after %d: %+v", left, res)
		}
		cancel()
	}
}

// deaf is a store whose subscriptions bring nothing, or end at once.
type deaf struct {
	store.Store
	ends bool
}

func (d deaf) Subscribe(context.Context, core.RunID, int64) (<-chan core.Event, func()) {
	events := make(chan core.Event)
	if d.ends {
		close(events)
	}
	return events, func() {}
}

func TestAgentHearsItsBackgroundTasksWithoutASubscription(t *testing.T) {
	for _, ends := range []bool{false, true} {
		ctx, cancel := waitCtx()
		s := store.NewMemStore()
		kid := replyFunc(func(model.ChatRequest) model.ChatResponse {
			time.Sleep(10 * time.Millisecond)
			return answer("did one")
		})
		o := leadAndKid(t, deaf{s, ends}, "o", newEffects(), replyFunc(waitsFor), kid)
		run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
		if res, err := oneAgent(t, s, "other", nil, newEffects()).Wait(ctx, core.DefaultTenant, run); err != nil || !strings.Contains(res.Outputs["s"], "did one") {
			t.Fatalf("subscriptions end %v: %+v %v", ends, res, err)
		}
		cancel()
	}
}

func FuzzBackgroundTaskArguments(f *testing.F) {
	for _, action := range []string{"check", "message", "cancel", "stop"} {
		f.Add([]byte(fmt.Sprintf(`{"task":"kid-1","action":%q,"message":"in blue"}`, action)))
	}
	f.Add([]byte(`{"task":"kid-1","action":"message"}`))
	f.Add([]byte(`{"task":1}`))
	f.Add([]byte(`[]`))
	f.Fuzz(func(t *testing.T, input []byte) {
		if !json.Valid(input) {
			return
		}
		ctx, cancel := waitCtx()
		defer cancel()
		s := store.NewMemStore()
		o := leadAndKid(t, s, "o", newEffects(), replyFunc(func(req model.ChatRequest) model.ChatResponse {
			switch len(toolAnswers(req)) {
			case 0:
				return callTools(fmt.Sprintf(inBackground, "one"))
			case 1:
				return callTools("background_task " + string(input))
			}
			return answer("done")
		}), replyFunc(func(model.ChatRequest) model.ChatResponse { return answer("did one") }))
		run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
		if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || res.Status != core.RunSucceeded {
			t.Fatalf("%s: %+v %v", input, res, err)
		}
	})
}

func TestToolsWithTheNameOfABuiltinAreNotOffered(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse { return answer(fmt.Sprint(len(req.Tools))) }, newEffects())
	a := o.Agents["a"]
	a.Tools = []string{"delegate", "background_task", "ask_human"}
	o.Agents["a"] = a
	for _, name := range a.Tools {
		if err := o.Tools.Register(core.ToolDefinition{ID: core.ToolID(name), Name: name}, tool.ExecutorFunc(nil)); err != nil {
			t.Fatal(err)
		}
	}
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || res.Outputs["s"] != "0" {
		t.Fatalf("%+v %v", res, err)
	}
}

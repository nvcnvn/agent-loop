package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
)

// turns renders a conversation from its first user turn on, one word per turn, or the text of a user's.
func turns(req model.ChatRequest) string {
	var out []string
	for _, m := range req.Messages {
		switch {
		case m.Role == model.RoleUser:
			out = append(out, m.Content)
		case m.Role == model.RoleAssistant && len(m.ToolCalls) == 0:
			out = append(out, "("+m.Content+")")
		case m.Role != model.RoleSystem:
			out = append(out, string(m.Role))
		}
	}
	return strings.Join(out, ", ")
}

func sessionOf(t *testing.T, s store.Store, run core.RunID) core.SessionID {
	t.Helper()
	r, err := s.GetRun(t.Context(), core.DefaultTenant, run)
	if err != nil {
		t.Fatal(err)
	}
	return r.SessionID
}

// Acceptance: §Session and Run Lifecycle – a message to a run that is going reaches its agent before the next model
// call and before an answer counts, once, whenever the process dies meanwhile, and re-execution reads it at the same call.
func TestAgentHearsMessagesWhileItWorks(t *testing.T) {
	for left := 6; left < 26; left++ {
		t.Run(fmt.Sprintf("dying after %d writes", left), func(t *testing.T) {
			ctx, cancel := waitCtx()
			defer cancel()
			s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
			sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
			var poster *runtime.Orchestrator
			var posted [3]atomic.Bool
			say := func(i int, words string) {
				if posted[i].CompareAndSwap(false, true) {
					if p, err := poster.PostMessage(ctx, wrote(sid, words)); err != nil || p.Told == "" {
						t.Errorf("%+v %v", p, err)
					}
				}
			}
			reply := replyFunc(func(req model.ChatRequest) model.ChatResponse {
				switch told := turns(req); told {
				case "do a":
					say(1, "only red ones")
					return callTools("lookup {}")
				case "do a, assistant, tool, only red ones":
					return callTools(`lookup {"n":1}`)
				case "do a, assistant, tool, only red ones, assistant, tool":
					say(2, "and be brief")
					return answer("a long story")
				case "do a, assistant, tool, only red ones, assistant, tool, (a long story), and be brief",
					"do a, assistant, tool, only red ones, assistant, tool, and be brief": // the long story was never stored
					return callTools(`lookup {"n":2}`)
				case "do a, assistant, tool, only red ones, assistant, tool, (a long story), and be brief, assistant, tool",
					"do a, assistant, tool, only red ones, assistant, tool, and be brief, assistant, tool":
					if len(req.Tools) == 0 {
						return answer("not all tool loops came back")
					}
					return answer("red")
				default:
					return answer("heard " + told)
				}
			})
			process := func(st store.Store, owner string) *runtime.Orchestrator {
				o := oneAgent(t, st, owner, reply, e)
				a := o.Agents["a"]
				a.MaxToolLoops = 2
				o.Agents["a"] = a
				return o
			}
			poster = process(s, "poster")
			first, last := process(&dyingStore{Store: s, left: left}, "first"), poster
			workflow := oneStage("a")
			workflow.Stages[0].Agents[0].Prompt = "do a"
			run, err := first.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: workflow})
			if err != nil {
				t.Fatal(err)
			}
			res, err := first.Wait(ctx, core.DefaultTenant, run)
			if err != nil {
				if !stoppedHere(err) {
					t.Fatal(err)
				}
				last = process(s, "second")
				res = takeOver(ctx, t, last, run)
			}
			if res.Outputs["s"] != "red" {
				t.Fatalf("%+v", res)
			}
			again, err := last.ReExecute(ctx, core.DefaultTenant, run, core.DefaultPrincipal)
			if err != nil || again.Outputs["s"] != "red" {
				t.Fatalf("re-executed: %+v %v", again, err)
			}
		})
	}
}

func TestMessageWhileWaitingForApprovalIsHeardAfterwards(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	o := oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
		if len(toolAnswers(req)) == 0 {
			return callTools("email {}")
		}
		return answer(turns(req))
	}, e)
	o.Policy.ApprovalRequired, o.ParkAfter = []string{"email"}, time.Millisecond
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	open := questions(ctx, t, s, run, 1)[0]
	if posted, err := o.PostMessage(ctx, wrote(sessionOf(t, s, run), "STOP, wrong customer")); err != nil || posted.Told != run || posted.Answered != "" {
		t.Fatalf("%+v %v", posted, err)
	}
	decide(ctx, t, s, open.ID, "rejected")
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || !strings.HasSuffix(res.Outputs["s"], "tool, STOP, wrong customer") || e.emails != 0 {
		t.Fatalf("%d emails: %+v %v", e.emails, res, err)
	}
}

func TestMessageToAQueuedRunIsHeardOnceAndByLaterRunsAsHistory(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	busy := make(chan struct{})
	o := oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
		if told := turns(req); told != "wait" {
			return answer(told)
		}
		<-busy
		return answer("waited")
	}, e)
	o.MaxActiveRuns = 1
	stage := func(prompt string) runtime.Workflow {
		w := oneStage("a")
		w.Stages[0].Agents[0].Prompt = prompt
		return w
	}
	blocker := startRun(ctx, t, s, o, stage("wait"), core.Limits{})
	run := startRun(ctx, t, s, o, stage("paint"), core.Limits{})
	sid := sessionOf(t, s, run)
	if posted, err := o.PostMessage(ctx, wrote(sid, "in blue")); err != nil || posted.Told != run {
		t.Fatalf("%+v %v", posted, err)
	}
	close(busy)
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || res.Outputs["s"] != "paint, in blue" {
		t.Fatalf("%+v %v", res, err)
	}
	if again, err := o.ReExecute(ctx, core.DefaultTenant, run, core.DefaultPrincipal); err != nil || again.Outputs["s"] != "paint, in blue" {
		t.Fatalf("re-executed: %+v %v", again, err)
	}
	if posted, err := o.PostMessage(ctx, wrote(sid, "thanks")); err != nil || posted.Told != "" {
		t.Fatalf("a message with no run going: %+v %v", posted, err)
	}
	next, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: stage("more")})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := o.Wait(ctx, core.DefaultTenant, next); err != nil || res.Outputs["s"] != "in blue, (paint, in blue), thanks, more" {
		t.Fatalf("%+v %v", res, err)
	}
	if res, err := o.Wait(ctx, core.DefaultTenant, blocker); err != nil || res.Outputs["s"] != "waited" {
		t.Fatalf("a run of another session heard something: %+v %v", res, err)
	}
}

func TestMessageToANamedRun(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	o := oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
		if len(toolAnswers(req)) == 0 {
			return callTools("email {}")
		}
		return answer(turns(req))
	}, e)
	o.Policy.ApprovalRequired = []string{"email"}
	older := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	message := wrote(sessionOf(t, s, older), "for the newer one")
	newer, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: message.Session, Workflow: oneStage("a")})
	if err != nil {
		t.Fatal(err)
	}
	questions(ctx, t, s, older, 1)
	questions(ctx, t, s, newer, 1)
	if posted, err := o.PostMessage(ctx, message); err != nil || posted.Told != newer {
		t.Fatalf("%+v %v", posted, err)
	}
	message.Content, message.To = "only the older one", older
	if posted, err := o.PostMessage(ctx, message); err != nil || posted.Told != older {
		t.Fatalf("%+v %v", posted, err)
	}
	for _, run := range []core.RunID{older, newer} {
		decide(ctx, t, s, questions(ctx, t, s, run, 1)[0].ID, "approved")
		res, err := o.Wait(ctx, core.DefaultTenant, run)
		if err != nil || strings.Contains(res.Outputs["s"], "only the older one") != (run == older) || strings.Contains(res.Outputs["s"], "for the newer one") != (run == newer) {
			t.Fatalf("%+v %v", res, err)
		}
	}
	if _, err := o.PostMessage(ctx, message); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("a message to an ended run: %v", err)
	}
	message.Session = sessionOf(t, s, startRun(ctx, t, s, o, oneStage("a"), core.Limits{}))
	if _, err := o.PostMessage(ctx, message); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("a message to a run of another session: %v", err)
	}
	if messages, _ := s.ListMessages(ctx, core.DefaultTenant, message.Session); len(messages) != 0 {
		t.Fatalf("refused messages were stored: %+v", messages)
	}
}

func TestAnswerThatComesTooLateIsStillHeard(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	o := oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
		switch told := turns(req); {
		case len(toolAnswers(req)) == 0:
			return callTools(`ask_human {"question":"Which color?"}`)
		case !strings.Contains(told, "no, blue"):
			return callTools("lookup {}")
		default:
			return answer(told)
		}
	}, e)
	a := o.Agents["a"]
	a.MaxToolLoops, a.AskHuman = 1000, true
	o.Agents["a"] = a
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{MaxModelCalls: 1000, MaxToolCalls: 1000})
	questions(ctx, t, s, run, 1)
	overtaken := &hookStore{Store: s, commit: func(_ context.Context, c store.Change) error {
		if c.Answer != nil { // somebody else is just quicker
			return s.ResolveApproval(ctx, core.DefaultTenant, c.Answer.ID, "approved", core.DefaultPrincipal, json.RawMessage(`{"message":"red"}`))
		}
		return nil
	}}
	late := oneAgent(t, overtaken, "late", nil, e)
	posted, err := late.PostMessage(ctx, wrote(sessionOf(t, s, run), "no, blue"))
	if err != nil || posted.Answered != "" || posted.Told != run {
		t.Fatalf("%+v %v", posted, err)
	}
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || !strings.HasSuffix(res.Outputs["s"], "no, blue") {
		t.Fatalf("%+v %v", res, err)
	}
	if messages, _ := s.ListMessages(ctx, core.DefaultTenant, sessionOf(t, s, run)); len(messages) != 2 {
		t.Fatalf("messages: %+v", messages)
	}
}

func TestMessageDuringTheLastAnswerGivesTheToolsBack(t *testing.T) {
	for left := 9; left < 16; left++ {
		ctx, cancel := waitCtx()
		defer cancel()
		s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
		var poster *runtime.Orchestrator
		var sid core.SessionID
		var posted atomic.Bool
		reply := replyFunc(func(req model.ChatRequest) model.ChatResponse {
			switch told := turns(req); {
			case len(req.Tools) == 0:
				if posted.CompareAndSwap(false, true) {
					_, _ = poster.PostMessage(ctx, wrote(sid, "look again"))
				}
				return answer("this is all")
			case !strings.Contains(told, "look again"):
				return callTools("lookup {}")
			case strings.HasSuffix(told, "what is missing., look again"):
				return answer("told that it has no tools, though it has")
			default:
				return answer("looked again")
			}
		})
		process := func(st store.Store, owner string) *runtime.Orchestrator {
			o := oneAgent(t, st, owner, reply, e)
			a := o.Agents["a"]
			a.MaxToolLoops = 1
			o.Agents["a"] = a
			return o
		}
		poster = process(s, "poster")
		sid, _ = s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
		first := process(&dyingStore{Store: s, left: left}, "first")
		run, err := first.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: oneStage("a")})
		if err != nil {
			t.Fatal(err)
		}
		res, err := first.Wait(ctx, core.DefaultTenant, run)
		if err != nil {
			res = takeOver(ctx, t, process(s, "second"), run)
		}
		if res.Outputs["s"] != "looked again" {
			t.Fatalf("dying after %d writes: %+v", left, res)
		}
	}
}

func TestMessageGoesToTheWorkingRunNotToAPausedOne(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, goOn := store.NewMemStore(), make(chan struct{})
	o := oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
		if strings.HasPrefix(turns(req), "work") {
			<-goOn
			return answer(turns(req))
		}
		return callTools("lookup {}")
	}, newEffects())
	sid := newSession(t, s)
	working, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: prompted("work")})
	if err != nil {
		t.Fatal(err)
	}
	paused, _ := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: prompted("other"), Limits: core.Limits{MaxModelCalls: 1}})
	if res, _ := o.Wait(ctx, core.DefaultTenant, paused); res.Status != core.RunPaused {
		t.Fatalf("%+v", res)
	}
	posted, err := o.PostMessage(ctx, wrote(sid, "stop"))
	close(goOn)
	if res, _ := o.Wait(ctx, core.DefaultTenant, working); err != nil || posted.Told != working || !strings.HasSuffix(res.Outputs["s"], "stop") {
		t.Fatalf("told %s, want %s: %+v %v", posted.Told, working, res, err)
	}
	if posted, err := o.PostMessage(ctx, wrote(sid, "go on")); err != nil || posted.Told != paused {
		t.Fatalf("told %s, want %s: %v", posted.Told, paused, err)
	}
}

func reExecutedAlike(ctx context.Context, t *testing.T, o *runtime.Orchestrator, run core.RunID) {
	t.Helper()
	res, err := o.Wait(ctx, core.DefaultTenant, run)
	if err != nil {
		t.Fatalf("%+v %v", res, err)
	}
	again, err := o.ReExecute(ctx, core.DefaultTenant, run, core.DefaultPrincipal)
	if err != nil || !reflect.DeepEqual(again.Outputs, res.Outputs) {
		t.Fatalf("again: %+v %v\nfirst: %+v", again, err, res)
	}
}

func TestReExecutionOfTheSamePromptBeforeAndAfterAMessage(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	sid := newSession(t, s)
	var o *runtime.Orchestrator
	var once sync.Once
	o = oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
		told := turns(req)
		blue := strings.Contains(told, "in blue")
		switch {
		case strings.HasPrefix(told, "write") && blue:
			return answer("blue text")
		case strings.HasPrefix(told, "write"):
			return answer("plain")
		case strings.Contains(told, "review: plain"):
			once.Do(func() { _, _ = o.PostMessage(ctx, wrote(sid, "in blue")) })
			if blue {
				return answer("REJECTED")
			}
		}
		return answer("fine")
	}, newEffects())
	w := prompted("write")
	w.Stages = append(w.Stages, runtime.Stage{Name: "r", Agents: []runtime.AgentStep{{Name: "a", Prompt: "review: {{stage.s}}"}}, HandBack: &runtime.HandBack{When: "REJECTED", To: "s"}})
	run, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: w})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || res.Outputs["s"] != "blue text" {
		t.Fatalf("%+v %v", res, err)
	}
	reExecutedAlike(ctx, t, o, run)
}

func TestReExecutionOfTwinsWithAMessageBetweenThem(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	sid := newSession(t, s)
	var o *runtime.Orchestrator
	o = oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
		switch told := turns(req); {
		case strings.Contains(told, "in blue"):
			return answer("[" + told + "]")
		case len(toolAnswers(req)) == 0:
			return callTools("lookup {}")
		}
		_, _ = o.PostMessage(ctx, wrote(sid, "in blue"))
		return answer("plain")
	}, newEffects())
	w := prompted("vote")
	w.Stages[0].Kind, w.Stages[0].Agents = runtime.StageParallel, []runtime.AgentStep{{Name: "a", Prompt: "vote"}, {Name: "a", Prompt: "vote"}}
	run, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: w, Limits: core.Limits{MaxConcurrent: 1}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := o.Wait(ctx, core.DefaultTenant, run)
	if err != nil {
		t.Fatalf("%+v %v", res, err)
	}
	// Which twin runs first is up to the scheduler.
	if again, err := o.ReExecute(ctx, core.DefaultTenant, run, core.DefaultPrincipal); err != nil || len(again.Outputs["s"]) != len(res.Outputs["s"]) {
		t.Fatalf("again: %+v %v\nfirst: %+v", again, err, res)
	}
}

func TestReExecutionWhenACallWasCutOffBetweenTwoMessages(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	sid := newSession(t, s)
	dying := &dyingStore{Store: s, left: 1 << 30}
	var poster *runtime.Orchestrator
	calls := 0
	reply := replyFunc(func(req model.ChatRequest) model.ChatResponse {
		if calls++; calls > 2 {
			return answer(turns(req))
		}
		if _, err := poster.PostMessage(ctx, wrote(sid, fmt.Sprint("message ", calls))); err != nil {
			t.Error(err)
		}
		if calls == 2 { // the process dies during this call
			dying.mu.Lock()
			dying.left = 0
			dying.mu.Unlock()
		}
		return callTools("lookup {}")
	})
	poster = oneAgent(t, s, "poster", reply, newEffects())
	first := oneAgent(t, dying, "first", reply, newEffects())
	run, err := first.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: prompted("do")})
	if err != nil {
		t.Fatal(err)
	}
	parked(ctx, t, first)
	takeOver(ctx, t, poster, run)
	reExecutedAlike(ctx, t, poster, run)
}

func TestMessageGoesToAQueuedRunRatherThanAPausedOne(t *testing.T) {
	s := store.NewMemStore()
	sid := newSession(t, s)
	at := time.Now().Add(-time.Minute)
	var runs []core.RunID
	for i, status := range []core.RunStatus{core.RunQueued, core.RunPaused} {
		id, err := s.CreateRun(t.Context(), store.Run{TenantID: core.DefaultTenant, SessionID: sid, Status: status, QueuedAt: at.Add(time.Duration(i) * time.Second)})
		if err != nil {
			t.Fatal(err)
		}
		runs = append(runs, id)
	}
	o := oneAgent(t, s, "o", nil, newEffects())
	if posted, err := o.PostMessage(t.Context(), wrote(sid, "hi")); err != nil || posted.Told != runs[0] {
		t.Fatalf("%+v %v", posted, err)
	}
}

func TestMessageToARunThatEndsMeanwhileStaysInTheSession(t *testing.T) {
	s := store.NewMemStore()
	sid := newSession(t, s)
	run, err := s.CreateRun(t.Context(), store.Run{TenantID: core.DefaultTenant, SessionID: sid, Status: core.RunPaused})
	if err != nil {
		t.Fatal(err)
	}
	ends := &hookStore{Store: s, commit: func(ctx context.Context, c store.Change) error {
		_, err := s.Commit(ctx, store.Change{TenantID: core.DefaultTenant, RunID: run, Run: store.RunUpdate{Status: core.RunCanceled}})
		return err
	}}
	posted, err := oneAgent(t, ends, "o", nil, newEffects()).PostMessage(t.Context(), wrote(sid, "hi"))
	if err != nil || posted.Told != "" || posted.Event.RunID != "" {
		t.Fatalf("%+v %v", posted, err)
	}
	if messages, _ := s.ListMessages(t.Context(), core.DefaultTenant, sid); len(messages) != 1 || messages[0].For != "" {
		t.Fatalf("%+v", messages)
	}
}

func TestReExecutionOfMessagesDuringTheLastCalls(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	sid := newSession(t, s)
	var o *runtime.Orchestrator
	said := 0
	o = oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
		if said++; said <= 3 {
			_, _ = o.PostMessage(ctx, wrote(sid, fmt.Sprint("message ", said)))
		}
		return answer(fmt.Sprint(len(req.Messages)))
	}, newEffects())
	run, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: prompted("do")})
	if err != nil {
		t.Fatal(err)
	}
	reExecutedAlike(ctx, t, o, run)
}

func TestReExecutionOfTwinsThatHearDifferentMessages(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	sid := newSession(t, s)
	var o *runtime.Orchestrator
	var began sync.WaitGroup
	began.Add(2)
	turn := make(chan int, 1)
	turn <- 1
	firstDone := make(chan struct{})
	o = oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
		if strings.Contains(turns(req), "message") {
			if !strings.Contains(turns(req), "message 2") {
				defer close(firstDone)
			}
			return answer("heard")
		}
		began.Done()
		began.Wait()
		n := <-turn
		turn <- n + 1
		if n == 2 {
			<-firstDone
		}
		_, _ = o.PostMessage(ctx, wrote(sid, fmt.Sprint("message ", n)))
		return answer("a first answer")
	}, newEffects())
	w := prompted("vote")
	w.Stages[0].Kind, w.Stages[0].Agents = runtime.StageParallel, []runtime.AgentStep{{Name: "a", Prompt: "vote"}, {Name: "a", Prompt: "vote"}}
	run, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: w})
	if err != nil {
		t.Fatal(err)
	}
	reExecutedAlike(ctx, t, o, run)
}

func TestReExecutionOfAReExecutionHearsTheMessages(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	sid := newSession(t, s)
	var o *runtime.Orchestrator
	var once sync.Once
	o = oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
		once.Do(func() {
			if posted, err := o.PostMessage(ctx, wrote(sid, "in blue")); err != nil || posted.Told == "" {
				t.Error(posted, err)
			}
		})
		return answer(turns(req))
	}, newEffects())
	run, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: prompted("write")})
	if err != nil {
		t.Fatal(err)
	}
	res, err := o.Wait(ctx, core.DefaultTenant, run)
	if err != nil || !strings.Contains(res.Outputs["s"], "in blue") {
		t.Fatalf("%+v %v", res, err)
	}
	for range 3 {
		again, err := o.ReExecute(ctx, core.DefaultTenant, run, core.DefaultPrincipal)
		if err != nil || again.Outputs["s"] != res.Outputs["s"] {
			t.Fatalf("%+v %v, want %+v", again, err, res)
		}
		run = again.RunID
	}
}

func TestReExecutionOfAMessageThatMadeTheTaskTooLong(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	sid := newSession(t, s)
	var o *runtime.Orchestrator
	long := strings.Repeat("in blue ", 100)
	o = oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
		switch told := turns(req); {
		case strings.Contains(told, long):
			return answer("blue text")
		case len(toolAnswers(req)) < 2:
			return callTools("lookup {}")
		}
		if _, err := o.PostMessage(ctx, wrote(sid, long)); err != nil {
			t.Error(err)
		}
		return answer("plain")
	}, newEffects())
	summaries := 0
	summarizes(o, replyFunc(func(model.ChatRequest) model.ChatResponse { summaries++; return answer("looked twice") }), runtime.Compaction{TaskMaxTokens: 100})
	run, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: prompted("write")})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || res.Outputs["s"] != "blue text" || summaries != 1 {
		t.Fatalf("%+v after %d summaries: %v", res, summaries, err)
	}
	reExecutedAlike(ctx, t, o, run)
}

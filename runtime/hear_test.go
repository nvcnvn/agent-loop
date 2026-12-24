package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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

// overtaken answers each question itself just before somebody else does.
type overtaken struct{ store.Store }

func (s overtaken) ResolveApproval(ctx context.Context, tenant core.TenantID, id core.ApprovalID, status string, by core.PrincipalID, _ json.RawMessage) error {
	if err := s.Store.ResolveApproval(ctx, tenant, id, status, by, json.RawMessage(`{"message":"red"}`)); err != nil {
		return err
	}
	return core.ErrConflict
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
	late := oneAgent(t, s, "late", nil, e)
	late.Approvals = overtaken{s}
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

package runtime_test

import (
	"bytes"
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

func TestReExecutionOfARejectedAnswerAfterBackgroundNews(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := leadAndKid(t, s, "o", newEffects(), replyFunc(func(req model.ChatRequest) model.ChatResponse {
		switch told := turns(req); {
		case len(toolAnswers(req)) == 0:
			return callTools(fmt.Sprintf(inBackground, "one"))
		case !strings.Contains(told, "is done"):
			return answer("waiting")
		case !strings.Contains(told, "does not match"):
			return answer("no json")
		case len(req.Tools) > 0: // until its tool loops are used up
			return callTools(fmt.Sprintf(`lookup {"n":%d}`, len(toolAnswers(req))))
		}
		return answer(`{"x":1}`)
	}), always(answer("did one")))
	w := oneStage("a")
	w.Stages[0].OutputSchema = json.RawMessage(`{"type":"object","required":["x"]}`)
	reExecutedAlike(ctx, t, o, startRun(ctx, t, s, o, w, core.Limits{}))
}

func TestReExecutionOfATaskSummarizedAroundACrash(t *testing.T) {
	for n := range 2 * 28 {
		left, whileItWorks := 4+n/2, n%2 == 1
		t.Run(fmt.Sprintf("dying after %d writes, message while it works %t", left, whileItWorks), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := waitCtx()
			defer cancel()
			s, e := store.NewMemStore(), newEffects()
			sid := newSession(t, s)
			long := strings.Repeat("in blue ", 100)
			var asked, summaries atomic.Int32
			var poster *runtime.Orchestrator
			process := func(st store.Store, owner string) *runtime.Orchestrator {
				o := oneAgent(t, st, owner, func(req model.ChatRequest) model.ChatResponse {
					if n := asked.Add(1); n == 3 {
						if _, err := poster.PostMessage(ctx, wrote(sid, long)); err != nil {
							t.Error(err)
						}
						if whileItWorks {
							return callTools(`lookup {}`)
						}
					} else if n < 6 {
						return callTools(fmt.Sprintf(`lookup {"n":%d,"why":"because it is needed"}`, n))
					}
					return answer(turns(req))
				}, e)
				summarizes(o, replyFunc(func(model.ChatRequest) model.ChatResponse {
					return answer(fmt.Sprint("summary ", summaries.Add(1)))
				}), runtime.Compaction{TaskMaxTokens: map[bool]int64{false: 40, true: 150}[whileItWorks]})
				return o
			}
			poster = process(s, "poster")
			first, last := process(&dyingStore{Store: s, left: left}, "first"), poster
			run, err := first.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: prompted("write")})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := first.Wait(ctx, core.DefaultTenant, run); stoppedHere(err) {
				last = process(s, "second")
				takeOver(ctx, t, last, run)
			}
			reExecutedAlike(ctx, t, last, run)
		})
	}
}

func TestReExecutionOfATaskThatFailedAndWentOn(t *testing.T) {
	for name, lastWords := range map[string]model.ChatResponse{
		"calling tools":           callTools(`lookup {"n":9}`),
		"not matching the schema": answer("no json"),
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := waitCtx()
			defer cancel()
			s := store.NewMemStore()
			var failed atomic.Bool
			o := oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
				switch n := len(toolAnswers(req)); {
				case len(req.Tools) == 0 && !failed.Swap(true):
					return lastWords
				case len(req.Tools) == 0:
					return answer(`{"x":1}`)
				default:
					return callTools(fmt.Sprintf(`lookup {"n":%d}`, n))
				}
			}, newEffects())
			a := o.Agents["a"]
			a.MaxToolLoops = 2
			o.Agents["a"] = a
			w := oneStage("a")
			w.Stages[0].OutputSchema = json.RawMessage(`{"type":"object","required":["x"]}`)
			run := startRun(ctx, t, s, o, w, core.Limits{})
			if res, _ := o.Wait(ctx, core.DefaultTenant, run); res.Status != core.RunFailed {
				t.Fatalf("%+v", res)
			}
			if err := o.Resume(ctx, core.DefaultTenant, run, core.DefaultPrincipal, core.Limits{}); err != nil {
				t.Fatal(err)
			}
			reExecutedAlike(ctx, t, o, run)
		})
	}
}

func TestReExecutionOfALoopThatStoppedOneAgent(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
		if strings.HasPrefix(turns(req), "good") {
			return answer(`{"x":1}`)
		}
		return answer("no json")
	}, newEffects())
	o.LoopDet.ReplyRepeats = 3
	w := oneStage("a")
	w.Stages[0].OutputSchema = json.RawMessage(`{"type":"object","required":["x"]}`)
	w.Stages[0].Kind, w.Stages[0].FailurePolicy = runtime.StageParallel, runtime.BestEffort
	w.Stages[0].Agents = []runtime.AgentStep{{Name: "a", Prompt: "good"}, {Name: "a", Prompt: "bad"}}
	run := startRun(ctx, t, s, o, w, core.Limits{})
	stoppedAlike(ctx, t, o, run, 4)
}

// stoppedAlike checks that the run and its copy ended for the same reason and after calls model calls.
func stoppedAlike(ctx context.Context, t *testing.T, o *runtime.Orchestrator, run core.RunID, calls int64) {
	t.Helper()
	res, err := o.Wait(ctx, core.DefaultTenant, run)
	if res.Usage.ModelCalls != calls {
		t.Fatalf("%+v %v", res, err)
	}
	again, err := o.ReExecute(ctx, core.DefaultTenant, run, core.DefaultPrincipal)
	if again.FailureReason != res.FailureReason || again.Usage.ModelCalls != calls || again.Usage.SubAgents != res.Usage.SubAgents {
		t.Fatalf("again: %+v %v\nfirst: %+v", again, err, res)
	}
}

func TestReExecutionOfATaskThatALoopStoppedTwice(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := oneAgent(t, s, "o", always(callTools(`lookup {}`)), newEffects())
	a := o.Agents["a"]
	a.MaxToolLoops = 50
	o.Agents["a"] = a
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	if res, _ := o.Wait(ctx, core.DefaultTenant, run); !strings.Contains(res.FailureReason, "loop detected") {
		t.Fatalf("%+v", res)
	}
	if err := o.Resume(ctx, core.DefaultTenant, run, core.DefaultPrincipal, core.Limits{}); err != nil {
		t.Fatal(err)
	}
	stoppedAlike(ctx, t, o, run, 9)
}

func TestReExecutionOfARetryStorm(t *testing.T) {
	for name, noReply := range map[string]func(context.Context) error{
		"of errors":   func(context.Context) error { return errors.New("overloaded") },
		"of timeouts": func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := waitCtx()
			defer cancel()
			s := store.NewMemStore()
			o := oneAgent(t, s, "o", nil, newEffects())
			o.Agents["a"] = runtime.Agent{Name: "a", Model: "m", MaxToolLoops: 4, Timeout: 200 * time.Millisecond, Tools: []string{"lookup"},
				Provider: failsAfterTools{replyFunc(always(callTools(`lookup {}`))), noReply}}
			o.LoopDet.RetryStorm = 3
			w := oneStage("a")
			w.Stages[0].Retry = runtime.RetryPolicy{MaxAttempts: 6, Backoff: time.Millisecond}
			stoppedAlike(ctx, t, o, startRun(ctx, t, s, o, w, core.Limits{}), 6)
		})
	}
}

// failsAfterTools is a model that fails with noReply once it has a tool's answer.
type failsAfterTools struct {
	replyFunc
	noReply func(context.Context) error
}

func (f failsAfterTools) Chat(ctx context.Context, req model.ChatRequest) (model.ChatResponse, error) {
	if len(toolAnswers(req)) > 0 {
		return model.ChatResponse{}, f.noReply(ctx)
	}
	return f.replyFunc(req), nil
}

// failsOnce is a model that does not answer its nth call.
type failsOnce struct {
	replyFunc
	n, calls *atomic.Int32
}

func (f failsOnce) Chat(ctx context.Context, req model.ChatRequest) (model.ChatResponse, error) {
	if f.calls.Add(1) == f.n.Load() {
		return model.ChatResponse{}, errors.New("overloaded")
	}
	return f.replyFunc(req), ctx.Err()
}

func TestReExecutionOfATaskThatGotNoReplyAndWentOn(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := oneAgent(t, s, "o", nil, newEffects())
	var n, calls atomic.Int32
	n.Store(2)
	o.Agents["a"] = runtime.Agent{Name: "a", Model: "m", MaxToolLoops: 2, Tools: []string{"lookup"}, Provider: failsOnce{replyFunc(func(req model.ChatRequest) model.ChatResponse {
		if len(req.Tools) == 0 {
			return answer("done")
		}
		return callTools(fmt.Sprintf(`lookup {"n":%d}`, len(toolAnswers(req))))
	}), &n, &calls}}
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	if res, _ := o.Wait(ctx, core.DefaultTenant, run); res.Status != core.RunFailed {
		t.Fatalf("%+v", res)
	}
	if err := o.Resume(ctx, core.DefaultTenant, run, core.DefaultPrincipal, core.Limits{}); err != nil {
		t.Fatal(err)
	}
	reExecutedAlike(ctx, t, o, run)
}

// forgetsFailures stores resumed tasks as earlier versions read them: with the tool loops used before the failure.
type forgetsFailures struct{ store.Store }

func (s forgetsFailures) Commit(ctx context.Context, c store.Change) ([]core.Event, error) {
	for i := range c.Events {
		c.Events[i].Payload = bytes.Replace(c.Events[i].Payload, []byte(`"after_failure":true`), []byte(`"after_failure":false`), 1)
	}
	return s.Store.Commit(ctx, c)
}

// Acceptance: §Session and Run Lifecycle – a resumed task has all its tool loops again, whatever process goes on with it.
func TestATaskResumedAfterAFailureHasAllItsToolLoops(t *testing.T) {
	for name, version := range map[string]struct {
		store func(store.Store) store.Store
		calls int64
	}{
		"this version":    {func(s store.Store) store.Store { return s }, 8},
		"earlier version": {func(s store.Store) store.Store { return forgetsFailures{s} }, 6},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := waitCtx()
			defer cancel()
			s, e := store.NewMemStore(), newEffects()
			var n, calls atomic.Int32
			n.Store(3)
			process := func(st store.Store, owner string) *runtime.Orchestrator {
				o := oneAgent(t, st, owner, nil, e)
				o.Agents["a"] = runtime.Agent{Name: "a", Model: "m", MaxToolLoops: 4, Tools: []string{"lookup"}, Provider: failsOnce{replyFunc(func(req model.ChatRequest) model.ChatResponse {
					if len(req.Tools) == 0 {
						return answer("done")
					}
					return callTools(fmt.Sprintf(`lookup {"n":%d}`, len(toolAnswers(req))))
				}), &n, &calls}}
				return o
			}
			first := process(&dyingStore{Store: version.store(s), left: 1000, last: `{"n":2}`}, "first")
			run := startRun(ctx, t, s, first, oneStage("a"), core.Limits{})
			if res, _ := first.Wait(ctx, core.DefaultTenant, run); res.Status != core.RunFailed {
				t.Fatalf("%+v", res)
			}
			if err := first.Resume(ctx, core.DefaultTenant, run, core.DefaultPrincipal, core.Limits{}); err != nil {
				t.Fatal(err)
			}
			if res, err := first.Wait(ctx, core.DefaultTenant, run); !stoppedHere(err) {
				t.Fatalf("did not die: %+v %v", res, err)
			}
			second := process(s, "second")
			if res := takeOver(ctx, t, second, run); res.Status != core.RunSucceeded || res.Usage.ModelCalls != version.calls {
				t.Fatalf("%+v", res)
			}
			reExecutedAlike(ctx, t, second, run)
		})
	}
}

// Earlier versions decided whether to summarize before they heard what people wrote.
func TestReExecutionOfAMessageHeardAfterTheSummaryWasDecided(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	sid := newSession(t, s)
	var o *runtime.Orchestrator
	var asked atomic.Int32
	o = oneAgent(t, s, "o", func(model.ChatRequest) model.ChatResponse {
		switch asked.Add(1) {
		case 1:
			return callTools(`lookup {"n":1}`)
		case 2:
			if _, err := o.PostMessage(ctx, wrote(sid, strings.Repeat("in blue ", 100))); err != nil {
				t.Error(err)
			}
			return callTools(`lookup {"n":2}`)
		}
		return answer("done")
	}, newEffects())
	run, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: prompted("write")})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil {
		t.Fatalf("%+v %v", res, err)
	}
	summarizes(o, replyFunc(always(answer("summary"))), runtime.Compaction{TaskMaxTokens: 150})
	reExecutedAlike(ctx, t, o, run)
}

func TestReExecutionOfALoopThatWasLetOnBeforeAnotherFailure(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := oneAgent(t, s, "o", nil, newEffects())
	var n, calls atomic.Int32
	n.Store(7)
	o.Agents["a"] = runtime.Agent{Name: "a", Model: "m", MaxToolLoops: 50, Tools: []string{"lookup"}, Provider: failsOnce{replyFunc(always(callTools(`lookup {}`))), &n, &calls}}
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	if res, _ := o.Wait(ctx, core.DefaultTenant, run); !strings.Contains(res.FailureReason, "loop detected") {
		t.Fatalf("%+v", res)
	}
	if err := o.Resume(ctx, core.DefaultTenant, run, core.DefaultPrincipal, core.Limits{}); err != nil {
		t.Fatal(err)
	}
	if res, _ := o.Wait(ctx, core.DefaultTenant, run); !strings.Contains(res.FailureReason, "overloaded") {
		t.Fatalf("%+v", res)
	}
	if again, err := o.ReExecute(ctx, core.DefaultTenant, run, core.DefaultPrincipal); again.Usage.ModelCalls != 7 {
		t.Fatalf("again: %+v %v", again, err)
	}
}

func TestReExecutionOfAnApprovedRetryStorm(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := oneAgent(t, s, "o", nil, newEffects())
	var n, calls atomic.Int32
	n.Store(2)
	o.Agents["a"] = runtime.Agent{Name: "a", Model: "m", MaxToolLoops: 4, Tools: []string{"lookup"}, Provider: failsOnce{replyFunc(func(req model.ChatRequest) model.ChatResponse {
		if len(toolAnswers(req)) == 0 {
			return callTools(`lookup {}`)
		}
		return answer("done")
	}), &n, &calls}}
	o.LoopDet.RetryStorm, o.LoopResponse = 1, runtime.LoopApprove
	w := oneStage("a")
	w.Stages[0].Retry = runtime.RetryPolicy{MaxAttempts: 2, Backoff: time.Millisecond}
	run := startRun(ctx, t, s, o, w, core.Limits{})
	decide(ctx, t, s, questions(ctx, t, s, run, 1)[0].ID, "approved")
	reExecutedAlike(ctx, t, o, run)
}

func TestReExecutionOfNewsAfterTheLastToolLoopAndAFailure(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	var n, calls atomic.Int32
	n.Store(3)
	idle := make(chan struct{})
	o := leadAndKid(t, s, "o", newEffects(), failsOnce{replyFunc(func(req model.ChatRequest) model.ChatResponse {
		switch {
		case len(toolAnswers(req)) == 0:
			return callTools(fmt.Sprintf(inBackground, "one"))
		case !strings.Contains(turns(req), "is done"):
			close(idle)
			return answer("waiting")
		}
		return answer("done")
	}), &n, &calls}, replyFunc(func(model.ChatRequest) model.ChatResponse {
		<-idle
		return answer("did one")
	}))
	a := o.Agents["a"]
	a.MaxToolLoops = 1
	o.Agents["a"] = a
	run := startRun(ctx, t, s, o, oneStage("a"), core.Limits{})
	if res, _ := o.Wait(ctx, core.DefaultTenant, run); !strings.Contains(res.FailureReason, "overloaded") {
		t.Fatalf("%+v", res)
	}
	if err := o.Resume(ctx, core.DefaultTenant, run, core.DefaultPrincipal, core.Limits{}); err != nil {
		t.Fatal(err)
	}
	reExecutedAlike(ctx, t, o, run)
}

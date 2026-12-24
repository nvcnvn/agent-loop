package runtime_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
)

// sighted is a model that accepts images.
type sighted struct {
	reply func(model.ChatRequest) (model.ChatResponse, error)
}

func (sighted) Name() string { return "sighted" }
func (sighted) Capabilities(context.Context, string) (model.Capabilities, error) {
	return model.Capabilities{ToolCalling: true, Vision: true}, nil
}
func (m sighted) Chat(ctx context.Context, req model.ChatRequest) (model.ChatResponse, error) {
	r, err := m.reply(req)
	return r, cmp.Or(err, ctx.Err())
}

// twins runs a stage whose agents differ only in their images, in a process that dies after left writes, and lets
// another one finish it. Each agent's calls that failing names, per number of its images, get no reply.
func twins(ctx context.Context, t *testing.T, s store.Store, left int, retry runtime.RetryPolicy, failing map[int]*atomic.Int32) (*runtime.Orchestrator, core.RunID) {
	t.Helper()
	e := newEffects()
	process := func(st store.Store, owner string) *runtime.Orchestrator {
		o := oneAgent(t, st, owner, nil, e)
		a := o.Agents["a"]
		a.Provider = sighted{func(req model.ChatRequest) (model.ChatResponse, error) {
			images := len(req.Messages[0].Images)
			if f := failing[images]; f != nil && f.Add(-1) >= 0 {
				return model.ChatResponse{}, errors.New("overloaded")
			}
			if n := len(toolAnswers(req)); n < 2 {
				return callTools(fmt.Sprintf(`lookup {"n":%d}`, n)), nil
			}
			return answer(fmt.Sprintf("%d images", images)), nil
		}}
		o.Agents["a"] = a
		return o
	}
	first, second := process(&dyingStore{Store: s, left: left}, "first"), process(s, "second")
	run, err := first.StartRun(ctx, runtime.StartRunInput{
		SessionID: newSession(t, s), Images: map[string]model.Image{"p": {MimeType: "image/png", Data: []byte("\x89PNG")}},
		Workflow: runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Kind: runtime.StageParallel, Retry: retry, Agents: []runtime.AgentStep{
			{Name: "a", Prompt: "look", Images: []string{"p"}}, {Name: "a", Prompt: "look"},
		}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := first.Wait(ctx, core.DefaultTenant, run)
	if stoppedHere(err) {
		res = takeOver(ctx, t, second, run)
	} else if err != nil {
		t.Fatal(err)
	}
	if res.Outputs["s"] != "a=1 images\na=0 images" {
		t.Fatalf("%+v", res)
	}
	return second, run
}

// Acceptance: §Session and Run Lifecycle – agents of a stage that differ only in their images keep their own work
// when another process takes the run over.
func TestTwinsOfAStageKeepTheirOwnWorkAfterACrash(t *testing.T) {
	for left := 2; left < 24; left++ {
		t.Run(fmt.Sprintf("dying after %d writes", left), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := waitCtx()
			defer cancel()
			o, run := twins(ctx, t, store.NewMemStore(), left, runtime.RetryPolicy{}, nil)
			reExecutedAlike(ctx, t, o, run)
		})
	}
}

func TestTwinsOfAStageKeepTheirOwnAttemptsAfterACrash(t *testing.T) {
	for left := 4; left < 28; left++ {
		t.Run(fmt.Sprintf("dying after %d writes", left), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := waitCtx()
			defer cancel()
			s := store.NewMemStore()
			failing := map[int]*atomic.Int32{0: {}, 1: {}}
			failing[0].Store(1)
			failing[1].Store(1)
			_, run := twins(ctx, t, s, left, runtime.RetryPolicy{MaxAttempts: 3, Backoff: time.Millisecond}, failing)
			events, err := s.ListRunEvents(ctx, core.DefaultTenant, run, 0, 0, core.EvTaskSpawned)
			if err != nil {
				t.Fatal(err)
			}
			spawned := map[string]bool{}
			for _, ev := range events {
				var p struct {
					Place   string
					Attempt int
				}
				if err := json.Unmarshal(ev.Payload, &p); err != nil {
					t.Fatal(err)
				}
				which := fmt.Sprintf("attempt %d of agent %s", p.Attempt, p.Place)
				if spawned[which] {
					t.Error(which, "began twice")
				}
				spawned[which] = true
			}
		})
	}
}

// oldVersion stores tasks as versions before they had a place did.
type oldVersion struct{ store.Store }

func (s oldVersion) Commit(ctx context.Context, c store.Change) ([]core.Event, error) {
	for i := range c.Events {
		c.Events[i].Payload = bytes.Replace(c.Events[i].Payload, []byte(`"place"`), []byte(`"was"`), 1)
	}
	return s.Store.Commit(ctx, c)
}

func TestRetryOfATaskThatAnEarlierVersionBegan(t *testing.T) {
	for left := 8; left < 30; left++ {
		t.Run(fmt.Sprintf("dying after %d writes", left), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := waitCtx()
			defer cancel()
			s, e := store.NewMemStore(), newEffects()
			var failed atomic.Bool
			process := func(st store.Store, owner string) *runtime.Orchestrator {
				o := oneAgent(t, st, owner, nil, e)
				a := o.Agents["a"]
				a.Provider = sighted{func(req model.ChatRequest) (model.ChatResponse, error) {
					switch n := len(toolAnswers(req)); {
					case n == 0:
						return callTools(`lookup {}`), nil
					case n == 1 && !failed.Swap(true):
						return model.ChatResponse{}, errors.New("overloaded")
					case n == 1:
						return callTools(`email {}`), nil
					}
					return answer("sent"), nil
				}}
				o.Agents["a"] = a
				return o
			}
			w := oneStage("a")
			w.Stages[0].Retry = runtime.RetryPolicy{MaxAttempts: 2, Backoff: time.Millisecond}
			run := acrossVersions(ctx, t, s, process, `"tool":"lookup"`, left, w)
			reExecutedAlike(ctx, t, process(s, "reader"), run)
			if e.emails != 1 {
				t.Fatalf("%d emails", e.emails)
			}
		})
	}
}

func TestTwinsOfWhichAnEarlierVersionBeganOne(t *testing.T) {
	for left := 4; left < 18; left++ {
		for i := range 3 {
			t.Run(fmt.Sprintf("dying after %d writes, %d", left, i), func(t *testing.T) {
				t.Parallel()
				ctx, cancel := waitCtx()
				defer cancel()
				s, e := store.NewMemStore(), newEffects()
				process := func(st store.Store, owner string) *runtime.Orchestrator {
					return oneAgent(t, st, owner, func(req model.ChatRequest) model.ChatResponse {
						if len(toolAnswers(req)) == 0 {
							return callTools(`email {}`)
						}
						return answer("sent")
					}, e)
				}
				w := oneStage("a")
				w.Stages[0].Kind = runtime.StageParallel
				w.Stages[0].Agents = []runtime.AgentStep{{Name: "a", Prompt: "go"}, {Name: "a", Prompt: "go"}}
				run := acrossVersions(ctx, t, s, process, `"attempt":1`, left, w)
				if tasks, err := s.ListRunTasks(ctx, core.DefaultTenant, run); err != nil || len(tasks) != 2 {
					t.Fatalf("%d tasks, %v", len(tasks), err)
				}
			})
		}
	}
}

// acrossVersions runs w in a process of an earlier version that dies after storing last, one of this version that dies
// after left writes, and a third that finishes it.
func acrossVersions(ctx context.Context, t *testing.T, s store.Store, process func(store.Store, string) *runtime.Orchestrator, last string, left int, w runtime.Workflow) core.RunID {
	t.Helper()
	first := process(&dyingStore{Store: oldVersion{s}, left: 1000, last: last}, "first")
	run := startRun(ctx, t, s, first, w, core.Limits{})
	if res, err := first.Wait(ctx, core.DefaultTenant, run); !stoppedHere(err) {
		t.Fatalf("did not die: %+v %v", res, err)
	}
	second := process(&dyingStore{Store: s, left: left}, "second")
	for n := 0; n == 0; time.Sleep(time.Millisecond) {
		var err error
		if n, err = second.Recover(ctx); stoppedHere(err) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	res, err := second.Wait(ctx, core.DefaultTenant, run)
	if stoppedHere(err) {
		res = takeOver(ctx, t, process(s, "third"), run)
	} else if err != nil {
		t.Fatal(err)
	}
	if res.Status != core.RunSucceeded {
		t.Fatalf("%+v", res)
	}
	return run
}

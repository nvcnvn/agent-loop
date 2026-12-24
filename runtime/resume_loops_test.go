package runtime_test

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
)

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

// Acceptance: §Session and Run Lifecycle – a resumed task has all its tool loops again, whatever process goes on with it.
func TestATaskResumedAfterAFailureHasAllItsToolLoops(t *testing.T) {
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
	first := process(&dyingStore{Store: s, left: 1000, last: `{"n":2}`}, "first")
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
	if res := takeOver(ctx, t, second, run); res.Status != core.RunSucceeded || res.Usage.ModelCalls != 8 {
		t.Fatalf("%+v", res)
	}
}

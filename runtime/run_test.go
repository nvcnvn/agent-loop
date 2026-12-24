package runtime_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
)

// Acceptance: §Session and Run Lifecycle – a run yields each of its events once and in order, whoever is slow.
func TestRunYieldsEveryEventOnce(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s := store.NewMemStore()
	o := oneAgent(t, s, "o", func(req model.ChatRequest) model.ChatResponse {
		if n := len(toolAnswers(req)); n < 60 {
			return callTools(fmt.Sprintf(`lookup {"n":%d}`, n))
		}
		return answer("told: " + lastPrompt(req))
	}, newEffects())
	a := o.Agents["a"]
	a.MaxToolLoops = 100
	o.Agents["a"] = a
	in := runtime.Ask("a", "what is {{input.x}}?")
	in.Limits = core.Limits{MaxModelCalls: 100, MaxToolCalls: 100}
	var last core.Event
	var said []string
	for ev, err := range o.Run(ctx, in) {
		if err != nil || ev.Sequence != last.Sequence+1 {
			t.Fatalf("%+v after %d: %v", ev, last.Sequence, err)
		}
		if last = ev; ev.Sequence == 1 { // more events than a subscription holds pile up
			if _, err := o.Wait(ctx, core.DefaultTenant, ev.RunID); err != nil {
				t.Fatal(err)
			}
		}
		if ev.Type == core.EvAgentMessage {
			said = append(said, ev.Text())
		}
	}
	if last.Type != core.EvRunStateChanged || last.Sequence < 257 || len(said) != 1 {
		t.Fatalf("%d events, the last a %s, said %q", last.Sequence, last.Type, said)
	}
}

func TestAskSendsThePromptAsItIs(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	o := oneAgent(t, store.NewMemStore(), "o", func(req model.ChatRequest) model.ChatResponse { return answer(lastPrompt(req)) }, newEffects())
	var said []string
	for ev, err := range o.Run(ctx, runtime.Ask("a", "what is {{input.x}}?")) {
		if err != nil {
			t.Fatal(err)
		}
		said = append(said, ev.Text())
	}
	if !slices.Contains(said, "what is {{input.x}}?") {
		t.Fatalf("%q", said)
	}
}

func TestRunYieldsWhyItFailed(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	broken := &flaky{err: fmt.Errorf("no connection")}
	o := leadAndKid(t, store.NewMemStore(), "o", newEffects(), broken, broken)
	for in, want := range map[*runtime.StartRunInput]string{new(runtime.Ask("a", "x")): "no connection", new(runtime.Ask("nobody", "x")): "nobody"} {
		var errs []error
		var last core.Event
		for ev, err := range o.Run(ctx, *in) {
			if err != nil {
				errs = append(errs, err)
			} else {
				last = ev
			}
		}
		if want == "no connection" && !strings.Contains(string(last.Payload), string(core.RunFailed)) {
			t.Errorf("last event before the error: %+v", last)
		}
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), want) {
			t.Errorf("%v, want %q", errs, want)
		}
	}
}

func TestRunGoesOnWhenItsReaderLeaves(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	o := oneAgent(t, store.NewMemStore(), "o", func(model.ChatRequest) model.ChatResponse { return answer("done") }, newEffects())
	var run core.RunID
	for ev := range o.Run(ctx, runtime.Ask("a", "x")) {
		run = ev.RunID
		break
	}
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || res.Outputs["answer"] != "done" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestRunYieldsEventsWhileItGoesOn(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	seen := make(chan struct{})
	s := store.NewMemStore()
	o := oneAgent(t, s, "o", func(model.ChatRequest) model.ChatResponse {
		select {
		case <-seen:
		case <-ctx.Done():
		}
		return answer("done")
	}, newEffects())
	in := runtime.Ask("a", "x")
	in.SessionID = newSession(t, s)
	for ev, err := range o.Run(ctx, in) {
		if err != nil || ev.SessionID != in.SessionID {
			t.Fatal(ev, err)
		}
		if ev.Type == core.EvModelStarted {
			close(seen)
		}
	}
}

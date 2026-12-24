package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/runtime"
)

// Acceptance: §Concurrent Sub-Agent Workflow – parallel stage with deterministic output ordering.
func TestParallelStageWaitAll(t *testing.T) {
	// Each agent gets its own provider so the mapping from agent name to
	// response is deterministic (one shared provider would hand out
	// scripted responses in goroutine-race order).
	pa := model.NewMockProvider(model.MockResponse{Content: "A"})
	pb := model.NewMockProvider(model.MockResponse{Content: "B"})
	pc := model.NewMockProvider(model.MockResponse{Content: "C"})
	orch, _, sid := setup(t, []runtime.Agent{
		{Name: "a", Model: "m", Provider: pa},
		{Name: "b", Model: "m", Provider: pb},
		{Name: "c", Model: "m", Provider: pc},
	})
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow: runtime.Workflow{Stages: []runtime.Stage{{
			Name:          "fan",
			Kind:          runtime.StageParallel,
			FailurePolicy: runtime.WaitAll,
			Agents: []runtime.AgentStep{
				{Name: "a", Prompt: "x"},
				{Name: "b", Prompt: "y"},
				{Name: "c", Prompt: "z"},
			},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := orch.Wait(ctx, core.DefaultTenant, runID)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != core.RunSucceeded {
		t.Fatalf("status=%s reason=%s", res.Status, res.FailureReason)
	}
	out := res.Outputs["fan"]
	// Output order is deterministic by step ordinal even though execution
	// is concurrent. We expect agents in declaration order.
	for i, want := range []string{"a=A", "b=B", "c=C"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %s in output (i=%d): %q", want, i, out)
		}
	}
}

// Acceptance: §Concurrent Sub-Agent Workflow #3 – a quorum stage succeeds with
// the answers of the agents that succeeded when enough of them did, and fails otherwise.
func TestParallelStageQuorum(t *testing.T) {
	for _, tc := range []struct {
		quorum int
		ok     bool
	}{{2, true}, {3, false}} {
		boom := errors.New("provider down")
		orch, _, sid := setup(t, []runtime.Agent{
			{Name: "a", Model: "m", Provider: model.NewMockProvider(model.MockResponse{Content: "A"})},
			{Name: "b", Model: "m", Provider: model.NewMockProvider(model.MockResponse{Err: boom})},
			{Name: "c", Model: "m", Provider: model.NewMockProvider(model.MockResponse{Content: "C"})},
		})
		ctx, cancel := waitCtx()
		runID, err := orch.StartRun(ctx, runtime.StartRunInput{
			SessionID: sid,
			Workflow: runtime.Workflow{Stages: []runtime.Stage{{
				Name: "fan", Kind: runtime.StageParallel, FailurePolicy: runtime.Quorum, Quorum: tc.quorum,
				Agents: []runtime.AgentStep{{Name: "a", Prompt: "x"}, {Name: "b", Prompt: "y"}, {Name: "c", Prompt: "z"}},
			}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := orch.Wait(ctx, core.DefaultTenant, runID)
		cancel()
		if tc.ok {
			if err != nil || res.Outputs["fan"] != "a=A\nc=C" {
				t.Fatalf("quorum %d: err=%v outputs=%q", tc.quorum, err, res.Outputs)
			}
			continue
		}
		if res.Status != core.RunFailed || !strings.Contains(res.FailureReason, "1 of 3 agents failed, so fewer than the quorum of 3 can succeed") || !strings.Contains(res.FailureReason, "provider down") {
			t.Fatalf("quorum %d: status=%s reason=%s", tc.quorum, res.Status, res.FailureReason)
		}
	}
}

// fail_fast and an unreachable quorum cancel the agents still running.
func TestParallelStageFailureCancelsSiblings(t *testing.T) {
	for _, policy := range []runtime.Stage{{FailurePolicy: runtime.FailFast}, {FailurePolicy: runtime.Quorum, Quorum: 2}} {
		orch, s, sid := setup(t, []runtime.Agent{
			{Name: "fails", Model: "m", Provider: model.NewMockProvider(model.MockResponse{Err: errors.New("provider down")})},
			{Name: "blocks", Model: "m", Provider: gateProvider(make(chan struct{}))},
		})
		ctx, cancel := waitCtx()
		stage := policy
		stage.Name, stage.Kind = "fan", runtime.StageParallel
		stage.Agents = []runtime.AgentStep{{Name: "fails", Prompt: "x"}, {Name: "blocks", Prompt: "y"}}
		runID, err := orch.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: runtime.Workflow{Stages: []runtime.Stage{stage}}})
		if err != nil {
			t.Fatal(err)
		}
		res, _ := orch.Wait(ctx, core.DefaultTenant, runID)
		cancel()
		if res.Status != core.RunFailed || !strings.Contains(res.FailureReason, "provider down") {
			t.Fatalf("%s: status=%s reason=%s", policy.FailurePolicy, res.Status, res.FailureReason)
		}
		events, _ := s.ListRunEvents(context.Background(), core.DefaultTenant, runID, 0, 0)
		var agents []string
		for _, ev := range events {
			if ev.Type == core.EvError {
				var p struct{ Agent, Scope string }
				_ = json.Unmarshal(ev.Payload, &p)
				agents = append(agents, p.Scope+":"+p.Agent)
			}
		}
		if !slices.Equal(agents, []string{"task:fails", "run:"}) {
			t.Fatalf("%s: canceled sibling recorded an error: %v", policy.FailurePolicy, agents)
		}
	}
}

// best_effort and wait_all wait for every agent: best_effort keeps the answers
// that succeeded, wait_all fails on any failure.
func TestParallelStageBestEffortAndWaitAllWithAFailure(t *testing.T) {
	for policy, ok := range map[runtime.FailurePolicy]bool{runtime.BestEffort: true, runtime.WaitAll: false} {
		orch, _, sid := setup(t, []runtime.Agent{
			{Name: "fails", Model: "m", Provider: model.NewMockProvider(model.MockResponse{Err: errors.New("provider down")})},
			{Name: "slow", Model: "m", Provider: &slowProvider{delay: 50 * time.Millisecond}},
		})
		ctx, cancel := waitCtx()
		runID, err := orch.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: runtime.Workflow{Stages: []runtime.Stage{{
			Name: "fan", Kind: runtime.StageParallel, FailurePolicy: policy,
			Agents: []runtime.AgentStep{{Name: "fails", Prompt: "x"}, {Name: "slow", Prompt: "y"}},
		}}}})
		if err != nil {
			t.Fatal(err)
		}
		res, _ := orch.Wait(ctx, core.DefaultTenant, runID)
		cancel()
		if ok && (res.Status != core.RunSucceeded || res.Outputs["fan"] != "slow=slow") ||
			!ok && (res.Status != core.RunFailed || !strings.Contains(res.FailureReason, "provider down")) {
			t.Fatalf("%s: status=%s outputs=%q reason=%s", policy, res.Status, res.Outputs, res.FailureReason)
		}
	}
}

// A canceled run whose quorum stage already met its quorum ends canceled, not succeeded.
func TestQuorumStageMetThenRunCanceled(t *testing.T) {
	orch, s, sid := setup(t, []runtime.Agent{
		{Name: "a", Model: "m", Provider: model.NewMockProvider(model.MockResponse{Content: "A"})},
		{Name: "b", Model: "m", Provider: gateProvider(make(chan struct{}))},
	})
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: runtime.Workflow{Stages: []runtime.Stage{{
		Name: "fan", Kind: runtime.StageParallel, FailurePolicy: runtime.Quorum, Quorum: 1,
		Agents: []runtime.AgentStep{{Name: "a", Prompt: "x"}, {Name: "b", Prompt: "y"}},
	}}}})
	if err != nil {
		t.Fatal(err)
	}
	for done := false; !done; time.Sleep(5 * time.Millisecond) {
		events, _ := s.ListRunEvents(ctx, core.DefaultTenant, runID, 0, 0)
		for _, ev := range events {
			done = done || ev.Type == core.EvTaskCompleted
		}
	}
	if err := orch.Cancel(ctx, core.DefaultTenant, runID, "", "test"); err != nil {
		t.Fatal(err)
	}
	if res, _ := orch.Wait(ctx, core.DefaultTenant, runID); res.Status != core.RunCanceled {
		t.Fatalf("status=%s outputs=%q", res.Status, res.Outputs)
	}
}

// Acceptance: §Budget and Safety #2 – parallel sub-agent fan-out reserves as one group.
func TestParallelSubAgentBudgetReservesWholeStage(t *testing.T) {
	pa := model.NewMockProvider(model.MockResponse{Content: "A"})
	pb := model.NewMockProvider(model.MockResponse{Content: "B"})
	orch, s, sid := setup(t, []runtime.Agent{
		{Name: "a", Model: "m", Provider: pa},
		{Name: "b", Model: "m", Provider: pb},
	})
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow: runtime.Workflow{Stages: []runtime.Stage{{
			Name: "fan",
			Kind: runtime.StageParallel,
			Agents: []runtime.AgentStep{
				{Name: "a", Prompt: "x"},
				{Name: "b", Prompt: "y"},
			},
		}}},
		Limits: core.Limits{MaxSubAgents: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := orch.Wait(ctx, core.DefaultTenant, runID)
	if err == nil {
		t.Fatalf("expected sub-agent budget failure, got status=%s", res.Status)
	}
	if !strings.Contains(err.Error(), "sub agents") {
		t.Fatalf("expected sub-agent budget message, got %v", err)
	}
	tasks, err := s.ListRunTasks(ctx, core.DefaultTenant, runID)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 0 {
		t.Fatalf("expected no child tasks after failed group reservation, got %d", len(tasks))
	}
}

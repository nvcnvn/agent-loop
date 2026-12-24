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
	"github.com/nvcnvn/agent-loop/store"
	"github.com/nvcnvn/agent-loop/tool"
)

// Acceptance: §Human-in-the-Loop – approval-required tools pause before execution.
func TestApprovalRequiredToolWaitsForResolution(t *testing.T) {
	echoCall := func(text, id string) model.ToolCall {
		raw, _ := json.Marshal(map[string]string{"text": text})
		return model.ToolCall{ID: id, Name: "echo", Input: raw}
	}
	prov := model.NewMockProvider(
		model.MockResponse{ToolCalls: []model.ToolCall{echoCall("approve me", "1")}},
		model.MockResponse{Content: "done"},
	)
	orch, s, sid := setup(t, []runtime.Agent{
		{Name: "ag", Model: "m", Provider: prov, Tools: []string{"echo"}},
	})
	orch.Policy.ApprovalRequired = []string{"echo"}

	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow: runtime.Workflow{Stages: []runtime.Stage{{
			Name:   "s",
			Agents: []runtime.AgentStep{{Name: "ag", Prompt: "x"}},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}

	approvalID := awaitApprovalRequest(t, s, runID)
	run, err := s.GetRun(ctx, core.DefaultTenant, runID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != core.RunAwaitingApproval {
		t.Fatalf("status=%s want awaiting_approval", run.Status)
	}
	if err := s.ResolveApproval(ctx, core.DefaultTenant, approvalID, "approved", "approver-1", json.RawMessage(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}
	res, err := orch.Wait(ctx, core.DefaultTenant, runID)
	if err != nil {
		t.Fatalf("wait: %v (status=%s reason=%s)", err, res.Status, res.FailureReason)
	}
	if res.Status != core.RunSucceeded {
		t.Fatalf("status=%s reason=%s", res.Status, res.FailureReason)
	}
	if res.Usage.ToolCalls != 1 {
		t.Fatalf("tool calls=%d want 1", res.Usage.ToolCalls)
	}
	events, err := s.ListRunEvents(ctx, core.DefaultTenant, runID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	foundResolution := false
	for _, ev := range events {
		if ev.Type == core.EvApprovalRes {
			foundResolution = true
			if ev.ActorID != "approver-1" || !strings.Contains(string(ev.Payload), `"resolved_by":"approver-1"`) {
				t.Fatalf("approval_resolved does not name its resolver: actor=%q %s", ev.ActorID, ev.Payload)
			}
		}
	}
	if !foundResolution {
		t.Fatal("approval resolution event was not emitted")
	}
	byID := map[core.EventID]core.Event{}
	var chain []string
	for _, ev := range events {
		byID[ev.ID] = ev
		if ev.Type == core.EvToolCompleted {
			for cur := ev; ; cur = byID[core.EventID(cur.CausationID)] {
				chain = append([]string{cur.Type}, chain...)
				if cur.CausationID == "" {
					break
				}
			}
		}
	}
	want := []string{core.EvToolScheduled, core.EvApprovalReq, core.EvApprovalRes, core.EvToolStarted, core.EvToolCompleted}
	if !slices.Equal(chain, want) {
		t.Fatalf("causation chain=%v want %v", chain, want)
	}
}

// Acceptance: §Tool Calling #3 – approval for every external side-effecting
// tool, by class; re-execution does not ask again.
func TestSideEffectPolicyRequiresApproval(t *testing.T) {
	prov := model.NewMockProvider(
		model.MockResponse{ToolCalls: []model.ToolCall{{ID: "1", Name: "notify", Input: json.RawMessage(`{}`)}, {ID: "2", Name: "echo", Input: json.RawMessage(`{"text":"x"}`)}}},
		model.MockResponse{Content: "sent"},
	)
	orch, s, sid := setup(t, []runtime.Agent{{Name: "ag", Model: "m", Provider: prov, Tools: []string{"notify", "echo"}}})
	orch.Policy.ApproveSideEffects = []core.SideEffectLevel{core.SideWriteExternal}
	if err := orch.Tools.Register(core.ToolDefinition{Name: "notify", SideEffect: core.SideWriteExternal}, tool.ExecutorFunc(func(context.Context, tool.Call) (tool.Result, error) {
		return tool.Result{Output: json.RawMessage(`{"sent":true}`)}, nil
	})); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow:  runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "ag", Prompt: "x"}}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	approvalID := awaitApprovalRequest(t, s, runID)
	if err := s.ResolveApproval(ctx, core.DefaultTenant, approvalID, "approved", "", nil); err != nil {
		t.Fatal(err)
	}
	if res, err := orch.Wait(ctx, core.DefaultTenant, runID); err != nil || res.Outputs["s"] != "sent" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	requested, _ := approvalEvents(t, s, runID)
	if requested["tool"] != "notify" || !strings.Contains(requested["reason"].(string), "write_external") {
		t.Fatalf("approval_requested=%v", requested)
	}
	if list, _ := s.ListApprovals(ctx, core.DefaultTenant, store.ApprovalFilter{RunID: runID}); len(list) != 1 {
		t.Fatalf("approvals=%d want 1 (echo has no side effect)", len(list))
	}
	again, err := orch.ReExecute(ctx, core.DefaultTenant, runID, core.SystemPrincipal)
	if err != nil || again.Outputs["s"] != "sent" {
		t.Fatalf("re-execute: %+v %v", again, err)
	}
}

func awaitApprovalRequest(t *testing.T, s store.Store, runID core.RunID) core.ApprovalID {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		events, err := s.ListRunEvents(ctx, core.DefaultTenant, runID, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range events {
			if ev.Type != core.EvApprovalReq {
				continue
			}
			var payload struct {
				ApprovalID core.ApprovalID `json:"approval_id"`
			}
			if err := json.Unmarshal(ev.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			return payload.ApprovalID
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("approval request was not emitted")
	return ""
}

// Acceptance: §Human Approval #3 – a rejection goes back to the agent.
func TestRejectedApprovalReturnsToAgent(t *testing.T) {
	prov := model.NewMockProvider(
		model.MockResponse{ToolCalls: []model.ToolCall{{ID: "1", Name: "echo", Input: json.RawMessage(`{"text":"x"}`)}}},
		model.MockResponse{Content: "ok, skipped"},
	)
	orch, s, sid := setup(t, []runtime.Agent{{Name: "ag", Model: "m", Provider: prov, Tools: []string{"echo"}}})
	orch.Policy.ApprovalRequired = []string{"echo"}
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow:  runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "ag", Prompt: "x"}}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	approvalID := awaitApprovalRequest(t, s, runID)
	if err := s.ResolveApproval(ctx, core.DefaultTenant, approvalID, "rejected", "", nil); err != nil {
		t.Fatal(err)
	}
	res, err := orch.Wait(ctx, core.DefaultTenant, runID)
	if err != nil || res.Outputs["s"] != "ok, skipped" {
		t.Fatalf("status=%s err=%v reason=%s", res.Status, err, res.FailureReason)
	}
	msgs := prov.Calls()[1].Messages
	if last := msgs[len(msgs)-1]; last.Role != model.RoleTool || !strings.Contains(last.Content, "rejected") {
		t.Fatalf("agent did not get the rejection: %+v", last)
	}
	events, err := s.ListRunEvents(ctx, core.DefaultTenant, runID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var statuses []string
	for _, ev := range events {
		if ev.Type == core.EvToolStarted {
			t.Fatal("rejected tool was executed")
		}
		if ev.Type == core.EvRunStateChanged {
			var p struct{ Status string }
			if err := json.Unmarshal(ev.Payload, &p); err != nil {
				t.Fatal(err)
			}
			statuses = append(statuses, p.Status)
		}
	}
	if got := strings.Join(statuses, ","); got != "queued,running,awaiting_approval,running,succeeded" {
		t.Fatalf("run states=%s", got)
	}
}

// Acceptance: §Human Approval #4 – an unanswered approval expires.
func TestApprovalExpires(t *testing.T) {
	prov := model.NewMockProvider(
		model.MockResponse{ToolCalls: []model.ToolCall{{ID: "1", Name: "echo", Input: json.RawMessage(`{"text":"x"}`)}}},
		model.MockResponse{Content: "gave up"},
	)
	orch, s, sid := setup(t, []runtime.Agent{{Name: "ag", Model: "m", Provider: prov, Tools: []string{"echo"}}})
	orch.Policy.ApprovalRequired = []string{"echo"}
	orch.ApprovalTimeout = 50 * time.Millisecond
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow:  runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "ag", Prompt: "x"}}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	approvalID := awaitApprovalRequest(t, s, runID)
	res, err := orch.Wait(ctx, core.DefaultTenant, runID)
	if err != nil || res.Outputs["s"] != "gave up" {
		t.Fatalf("status=%s err=%v reason=%s", res.Status, err, res.FailureReason)
	}
	msgs := prov.Calls()[1].Messages
	if last := msgs[len(msgs)-1]; !strings.Contains(last.Content, "expired") {
		t.Fatalf("agent was not told the approval expired: %+v", last)
	}
	a, err := s.GetApproval(ctx, core.DefaultTenant, approvalID)
	if err != nil || a.Status != "expired" {
		t.Fatalf("approval=%+v err=%v", a, err)
	}
	if err := s.ResolveApproval(ctx, core.DefaultTenant, approvalID, "approved", "", nil); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("late approval err=%v want ErrConflict", err)
	}
	requested, resolved := approvalEvents(t, s, runID)
	if requested["expires_at"] == nil || resolved["status"] != "expired" {
		t.Fatalf("requested=%v resolved=%v", requested, resolved)
	}
	events, _ := s.ListRunEvents(ctx, core.DefaultTenant, runID, 0, 0)
	for _, ev := range events {
		if ev.Type == core.EvApprovalRes && ev.ActorID != core.SystemPrincipal {
			t.Fatalf("expired approval resolved by %q, want the system principal", ev.ActorID)
		}
	}
}

func approvalEvents(t *testing.T, s store.Store, runID core.RunID) (requested, resolved map[string]any) {
	t.Helper()
	events, err := s.ListRunEvents(context.Background(), core.DefaultTenant, runID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		var p map[string]any
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			t.Fatal(err)
		}
		switch ev.Type {
		case core.EvApprovalReq:
			requested = p
		case core.EvApprovalRes:
			resolved = p
		}
	}
	return requested, resolved
}

func TestCanceledRunCancelsPendingApproval(t *testing.T) {
	prov := model.NewMockProvider(
		model.MockResponse{ToolCalls: []model.ToolCall{{ID: "1", Name: "echo", Input: json.RawMessage(`{"text":"x"}`)}}},
	)
	orch, s, sid := setup(t, []runtime.Agent{{Name: "ag", Model: "m", Provider: prov, Tools: []string{"echo"}}})
	orch.Policy.ApprovalRequired = []string{"echo"}
	ctx, cancel := waitCtx()
	defer cancel()
	runID, err := orch.StartRun(ctx, runtime.StartRunInput{
		SessionID: sid,
		Workflow:  runtime.Workflow{Stages: []runtime.Stage{{Name: "s", Agents: []runtime.AgentStep{{Name: "ag", Prompt: "x"}}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	approvalID := awaitApprovalRequest(t, s, runID)
	if err := orch.Cancel(ctx, core.DefaultTenant, runID, "operator-7", "wrong order"); err != nil {
		t.Fatal(err)
	}
	if res, _ := orch.Wait(ctx, core.DefaultTenant, runID); res.Status != core.RunCanceled {
		t.Fatalf("status=%s want canceled", res.Status)
	}
	events, _ := s.ListRunEvents(ctx, core.DefaultTenant, runID, 0, 0)
	audited := false
	for _, ev := range events {
		if ev.Type == core.EvSystem && ev.Visibility == core.VisibilityAudit && ev.ActorID == "operator-7" &&
			strings.Contains(string(ev.Payload), `"event":"run_cancel_requested"`) && strings.Contains(string(ev.Payload), `"reason":"wrong order"`) {
			audited = true
		}
	}
	if !audited {
		t.Fatal("cancellation not audited with its principal and reason")
	}
	a, err := s.GetApproval(ctx, core.DefaultTenant, approvalID)
	if err != nil || a.Status != "canceled" {
		t.Fatalf("approval=%+v err=%v", a, err)
	}
	if _, resolved := approvalEvents(t, s, runID); resolved["status"] != "canceled" {
		t.Fatalf("resolved=%v", resolved)
	}
}

package runtime

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/store"
)

// awaitApproval records an approval request about subject, which its events
// carry, and waits until it is resolved, expires or ctx ends.
func (o *Orchestrator) awaitApproval(ctx context.Context, tenant core.TenantID, session core.SessionID, runID core.RunID, taskID core.TaskID, stepID core.StepID, reason string, subject map[string]any, request json.RawMessage) (store.Approval, error) {
	if reason == "" {
		reason = "tool requires approval"
	}
	ctx, span := o.startSpan(ctx, "await_approval", attribute.String("agentloop.step_id", string(stepID)))
	defer span.End()
	var expiresAt time.Time
	if o.ApprovalTimeout > 0 {
		expiresAt = time.Now().UTC().Add(o.ApprovalTimeout)
	}
	approvalID, err := o.Approvals.CreateApproval(ctx, store.Approval{
		TenantID:  tenant,
		RunID:     runID,
		StepID:    stepID,
		Reason:    reason,
		ExpiresAt: expiresAt,
		Request:   request,
	})
	if err != nil {
		return store.Approval{}, err
	}
	o.transitionRun(ctx, runID, tenant, core.RunAwaitingApproval, reason)
	o.emit(ctx, core.Event{
		TenantID:   tenant,
		SessionID:  session,
		RunID:      runID,
		TaskID:     taskID,
		StepID:     stepID,
		Type:       core.EvApprovalReq,
		Visibility: core.VisibilityParticipant,
		Payload:    mustJSON(withFields(subject, map[string]any{"approval_id": approvalID, "reason": reason, "expires_at": expiresAt})),
	})

	waitCtx, cancel := context.WithCancel(ctx)
	if !expiresAt.IsZero() {
		waitCtx, cancel = context.WithDeadline(ctx, expiresAt)
	}
	approval, waitErr := o.Approvals.WaitForApproval(waitCtx, approvalID)
	cancel()
	if waitErr != nil {
		status := "expired"
		if ctx.Err() != nil {
			status = "canceled"
		} else if !errors.Is(waitErr, context.DeadlineExceeded) {
			return store.Approval{}, fmt.Errorf("approval %s: %w", approvalID, waitErr)
		}
		approval, err = o.closeApproval(context.WithoutCancel(ctx), tenant, approvalID, status)
		if err != nil {
			return store.Approval{}, fmt.Errorf("approval %s: %w", approvalID, err)
		}
	}
	o.emit(context.WithoutCancel(ctx), core.Event{
		TenantID:   tenant,
		SessionID:  session,
		RunID:      runID,
		TaskID:     taskID,
		StepID:     stepID,
		Type:       core.EvApprovalRes,
		Visibility: core.VisibilityParticipant,
		ActorID:    cmp.Or(approval.ResolvedBy, core.SystemPrincipal),
		Payload:    mustJSON(withFields(subject, map[string]any{"approval_id": approvalID, "status": approval.Status, "resolved_by": approval.ResolvedBy})),
	})
	if ctx.Err() != nil {
		return store.Approval{}, fmt.Errorf("approval %s: %w", approvalID, ctx.Err())
	}
	o.transitionRun(ctx, runID, tenant, core.RunRunning, "")
	return approval, nil
}

// closeApproval resolves an open approval with status, or returns the
// decision a human recorded first.
func (o *Orchestrator) closeApproval(ctx context.Context, tenant core.TenantID, id core.ApprovalID, status string) (store.Approval, error) {
	if err := o.Approvals.ResolveApproval(ctx, tenant, id, status, "", nil); err != nil && !errors.Is(err, core.ErrConflict) {
		return store.Approval{}, err
	}
	return o.Approvals.GetApproval(ctx, tenant, id)
}

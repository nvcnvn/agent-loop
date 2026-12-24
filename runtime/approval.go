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
func (o *Orchestrator) awaitApproval(ctx context.Context, at scope, reason string, subject map[string]any, request json.RawMessage) (store.Approval, error) {
	if reason == "" {
		reason = "tool requires approval"
	}
	ctx, span := o.startSpan(ctx, "await_approval", attribute.String("agentloop.step_id", string(at.step)))
	defer span.End()
	var expiresAt time.Time
	if o.ApprovalTimeout > 0 {
		expiresAt = time.Now().UTC().Add(o.ApprovalTimeout)
	}
	approvalID := core.ApprovalID(core.NewID())
	if err := o.commit(ctx, store.Change{
		RunID: at.run,
		Run:   store.RunUpdate{Status: core.RunAwaitingApproval, Reason: reason},
		Approvals: []store.Approval{{
			ID: approvalID, TenantID: at.tenant, RunID: at.run, StepID: at.step, Reason: reason, ExpiresAt: expiresAt, Request: request,
		}},
		Events: []core.Event{
			stateEvent(scope{tenant: at.tenant, session: at.session, run: at.run}, core.RunAwaitingApproval, reason),
			at.event(core.EvApprovalReq, core.VisibilityParticipant,
				withFields(subject, map[string]any{"approval_id": approvalID, "reason": reason, "expires_at": expiresAt})),
		},
	}); err != nil {
		return store.Approval{}, err
	}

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
		var err error
		if approval, err = o.closeApproval(context.WithoutCancel(ctx), at.tenant, approvalID, status); err != nil {
			return store.Approval{}, fmt.Errorf("approval %s: %w", approvalID, err)
		}
	}
	resolved := at.event(core.EvApprovalRes, core.VisibilityParticipant,
		withFields(subject, map[string]any{"approval_id": approvalID, "status": approval.Status, "resolved_by": approval.ResolvedBy}))
	resolved.ActorID = cmp.Or(approval.ResolvedBy, core.SystemPrincipal)
	if ctx.Err() != nil {
		_ = o.emit(ctx, resolved)
		return store.Approval{}, fmt.Errorf("approval %s: %w", approvalID, ctx.Err())
	}
	err := o.commit(ctx, store.Change{
		RunID:  at.run,
		Run:    store.RunUpdate{Status: core.RunRunning},
		Events: []core.Event{resolved, stateEvent(scope{tenant: at.tenant, session: at.session, run: at.run}, core.RunRunning, "")},
	})
	return approval, err
}

// closeApproval resolves an open approval with status, or returns the
// decision a human recorded first.
func (o *Orchestrator) closeApproval(ctx context.Context, tenant core.TenantID, id core.ApprovalID, status string) (store.Approval, error) {
	if err := o.Approvals.ResolveApproval(ctx, tenant, id, status, "", nil); err != nil && !errors.Is(err, core.ErrConflict) {
		return store.Approval{}, err
	}
	return o.Approvals.GetApproval(ctx, tenant, id)
}

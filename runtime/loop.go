package runtime

import (
	"cmp"
	"context"
	"fmt"

	"github.com/nvcnvn/agent-loop/core"
)

// LoopResponse is what a detected runaway loop does to its run.
type LoopResponse string

const (
	// LoopFail fails the run; it is the default.
	LoopFail LoopResponse = "fail"
	// LoopPause leaves the run paused until it is resumed or canceled.
	LoopPause LoopResponse = "pause"
	// LoopApprove asks a human whether the run may carry on, and fails it unless approved.
	LoopApprove LoopResponse = "approve"
)

// onLoop records a detected loop, with detail, and answers it as LoopResponse
// says; nil lets the run carry on, with what the detector saw under key forgotten.
func (o *Orchestrator) onLoop(ctx context.Context, tenant core.TenantID, session core.SessionID, runID core.RunID, taskID core.TaskID, key string, detail map[string]any, err error) error {
	response := cmp.Or(o.LoopResponse, LoopFail)
	o.emit(ctx, core.Event{
		TenantID:   tenant,
		SessionID:  session,
		RunID:      runID,
		TaskID:     taskID,
		Type:       core.EvSystem,
		Visibility: core.VisibilityAudit,
		Payload:    mustJSON(withFields(detail, map[string]any{"event": "loop_detected", "error": err.Error(), "response": response})),
	})
	switch response {
	case LoopPause:
		return fmt.Errorf("%w: %w", errPaused, err)
	case LoopApprove:
		subject := withFields(detail, map[string]any{"gate": "loop", "error": err.Error()})
		approval, aerr := o.awaitApproval(ctx, tenant, session, runID, taskID, core.StepID(core.NewID()), "runaway loop detected", subject, mustJSON(subject))
		if aerr != nil {
			return aerr
		}
		if approval.Status != "approved" {
			return fmt.Errorf("%w; carrying on was not approved (%s)", err, approval.Status)
		}
		o.LoopDet.Clear(runID, key)
		return nil
	}
	return err
}

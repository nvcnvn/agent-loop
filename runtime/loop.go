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
func (o *Orchestrator) onLoop(ctx context.Context, at scope, key string, detail map[string]any, err error) error {
	response := cmp.Or(o.LoopResponse, LoopFail)
	_ = o.emit(ctx, at.event(core.EvSystem, core.VisibilityAudit,
		withFields(detail, map[string]any{"event": "loop_detected", "error": err.Error(), "response": response})))
	switch response {
	case LoopPause:
		return fmt.Errorf("%w: %w", errPaused, err)
	case LoopApprove:
		subject := withFields(detail, map[string]any{"gate": "loop", "error": err.Error()})
		approval, aerr := o.awaitApproval(ctx, at.at(core.StepID(core.NewID())), "runaway loop detected", subject, mustJSON(subject))
		if aerr != nil {
			return aerr
		}
		if approval.Status != "approved" {
			return fmt.Errorf("%w; carrying on was not approved (%s)", err, approval.Status)
		}
		o.LoopDet.Clear(at.run, key)
		return nil
	}
	return err
}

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

// loopGate marks the approvals that a detected loop asks for.
const loopGate = "loop"

// The system events by which a later execution knows how far the hand-backs of a run got.
const (
	loopDetected    = "loop_detected"
	repeatedDrafts  = "repeated_drafts" // the kind of a hand-back loop
	stageHandedBack = "stage_handed_back"
)

func loopKey(task core.TaskID, loop string) string {
	return gateKey(loopGate, string(task)+"\x00"+loop)
}

// openLoops waits for the answers about the loops that an earlier execution detected in the task and asked about.
func (o *Orchestrator) openLoops(ctx context.Context, at scope) error {
	st := o.state(at.run)
	if st == nil {
		return nil
	}
	questions := st.prior.loops(at.task)
	if len(questions) == 0 {
		return nil
	}
	open, err := o.ask(ctx, questions...)
	if err != nil {
		return err
	}
	for _, a := range open {
		approval, aerr := o.answer(ctx, a)
		if aerr == nil && approval.Status != "approved" {
			aerr = fmt.Errorf("%w; carrying on was not approved (%s)", errLoopDetected, approval.Status)
		}
		err = cmp.Or(err, aerr)
	}
	return err
}

// onLoop records a detected loop, with detail, and answers it as LoopResponse
// says; nil lets the run carry on, with what the detector saw under key forgotten.
func (o *Orchestrator) onLoop(ctx context.Context, at scope, key string, detail map[string]any, err error) error {
	if o.replay != nil && o.replay.succeeded { // someone let the original carry on, or a new process, which forgets
		o.LoopDet.Clear(at.run, key)
		return nil
	}
	response := cmp.Or(o.LoopResponse, LoopFail)
	_ = o.emit(ctx, at.event(core.EvSystem, core.VisibilityAudit,
		withFields(detail, map[string]any{"event": loopDetected, "error": err.Error(), "response": response})))
	switch response {
	case LoopPause:
		return fmt.Errorf("%w: %w", errPaused, err)
	case LoopApprove:
		subject := withFields(detail, map[string]any{"gate": loopGate, "loop": key, "error": err.Error()})
		approval, aerr := o.awaitApproval(ctx, question{
			at: at.at(core.StepID(core.NewID())), key: loopKey(at.task, key), loop: true, reason: "runaway loop detected", subject: subject, request: mustJSON(subject),
		})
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

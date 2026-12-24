package runtime

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/store"
)

// question is what a run asks a person before it goes on. Its key is how the
// run finds the answer again after a restart.
type question struct {
	at      scope
	key     string
	exact   bool // only an answer to this very request counts, not one to an earlier question under key
	loop    bool // asked by onLoop
	reason  string
	subject map[string]any  // in the approval's events
	request json.RawMessage // in the approval
}

// gateKey is the key of a question that no tool call asks: what kind of gate, and of what.
func gateKey(gate, of string) string { return gate + "\x00" + of }

// asked is a question with its approval, stored by this execution or an earlier one.
type asked struct {
	question
	approval store.Approval
	recorded bool          // approval_resolved is stored too
	closed   chan struct{} // once nobody waits for the answer anymore; err then says why there is none
	err      error
}

// approvalRetry is the pause after the store failed while a run waited for an answer.
const approvalRetry = 500 * time.Millisecond

// A withdrawal is tried maxWithdrawals times, each for withdrawTimeout, as
// whatever ended the question waits for it; the end of the run closes the approval otherwise.
const (
	maxWithdrawals  = 3
	withdrawTimeout = 5 * time.Second
)

// awaitApproval asks q and waits until it is answered, expires or ctx ends.
func (o *Orchestrator) awaitApproval(ctx context.Context, q question) (store.Approval, error) {
	open, err := o.ask(ctx, q)
	if err != nil {
		return store.Approval{}, err
	}
	return o.answer(ctx, open[0])
}

// ask stores the questions that an earlier execution had not asked, all in one
// step, and watches for the answers until ctx ends. Each needs a call of answer.
func (o *Orchestrator) ask(ctx context.Context, questions ...question) ([]*asked, error) {
	run := questions[0].at.run
	st := o.state(run)
	if st == nil {
		return nil, fmt.Errorf("run %s is not executing here: %w", run, core.ErrConflict)
	}
	if st.ctx.Err() != nil {
		return nil, context.Cause(st.ctx)
	}
	var expiresAt time.Time
	if o.ApprovalTimeout > 0 {
		expiresAt = time.Now().UTC().Add(o.ApprovalTimeout)
	}
	change := store.Change{RunID: run}
	var out, open []*asked
	for _, q := range questions {
		q.reason = cmp.Or(q.reason, "tool requires approval")
		a := st.prior.takeApproval(q.key)
		for a != nil && q.exact && !sameJSON(a.approval.Request, q.request) {
			if a.approval.Status == "requested" {
				var err error
				if a.approval, err = o.closeApproval(ctx, q.at, st.token, a.approval.ID, "canceled"); err != nil {
					return nil, err
				}
			}
			change.Events = append(change.Events, a.resolved()...)
			a = st.prior.takeApproval(q.key)
		}
		if a == nil {
			a = &asked{question: q, approval: store.Approval{
				ID: core.ApprovalID(core.NewID()), TenantID: q.at.tenant, RunID: run, StepID: q.at.step,
				Reason: q.reason, Status: "requested", ExpiresAt: expiresAt, Request: q.request,
			}}
			change.Approvals = append(change.Approvals, a.approval)
			change.Events = append(change.Events, q.at.event(core.EvApprovalReq, core.VisibilityParticipant,
				withFields(q.subject, map[string]any{"approval_id": a.approval.ID, "reason": q.reason, "expires_at": expiresAt})))
		}
		a.closed = make(chan struct{})
		out = append(out, a)
		if a.approval.Status == "requested" {
			open = append(open, a)
			continue
		}
		change.Events = append(change.Events, a.resolved()...)
		close(a.closed)
	}
	st.asking.Lock()
	defer st.asking.Unlock()
	if len(open) > 0 && len(st.open) == 0 {
		reason := open[0].reason
		change.Run = store.RunUpdate{Status: core.RunAwaitingApproval, Reason: reason}
		change.Events = append([]core.Event{stateEvent(questions[0].at.ofRun(), core.RunAwaitingApproval, reason)}, change.Events...)
	}
	if len(change.Events) > 0 {
		if err := o.commit(ctx, change); err != nil {
			return nil, err
		}
	}
	for _, a := range open {
		st.open[a.approval.ID] = a.approval.ExpiresAt
		go o.watch(ctx, st, a)
	}
	return out, nil
}

// answer waits until a is resolved, expires or the context it was asked with ends.
func (o *Orchestrator) answer(ctx context.Context, a *asked) (store.Approval, error) {
	if st := o.state(a.at.run); st != nil {
		st.clock.waiting(func() { <-a.closed })
	}
	if err := cmp.Or(a.err, ctx.Err()); err != nil {
		return store.Approval{}, fmt.Errorf("approval %s: %w", a.approval.ID, err)
	}
	return a.approval, nil
}

// watch stores the answer to a. The end of the task or run withdraws the
// approval; the end of only this execution leaves it open.
func (o *Orchestrator) watch(ctx context.Context, st *runState, a *asked) {
	defer close(a.closed)
	if a.err = o.waitForAnswer(ctx, st, a); a.err != nil && st.interrupted(ctx) {
		return
	}
	st.asking.Lock()
	defer st.asking.Unlock()
	delete(st.open, a.approval.ID)
	change := store.Change{RunID: a.at.run}
	if a.err == nil {
		change.Events = a.resolved()
	}
	if len(st.open) == 0 && st.ctx.Err() == nil {
		change.Run.Status = core.RunRunning
		change.Events = append(change.Events, stateEvent(a.at.ofRun(), core.RunRunning, ""))
	}
	if len(change.Events) > 0 {
		a.err = cmp.Or(a.err, o.commit(ctx, change))
	}
}

// resolved returns the event that records the answer, unless one is stored.
func (a *asked) resolved() []core.Event {
	if a.recorded {
		return nil
	}
	a.recorded = true
	ev := a.at.event(core.EvApprovalRes, core.VisibilityParticipant,
		withFields(a.subject, map[string]any{"approval_id": a.approval.ID, "status": a.approval.Status, "resolved_by": a.approval.ResolvedBy}))
	ev.ActorID = cmp.Or(a.approval.ResolvedBy, core.SystemPrincipal)
	return []core.Event{ev}
}

func (o *Orchestrator) waitForAnswer(ctx context.Context, st *runState, a *asked) error {
	ctx, span := o.startSpan(ctx, "await_approval", attribute.String("agentloop.step_id", string(a.at.step)))
	defer span.End()
	waitCtx := ctx
	if !a.approval.ExpiresAt.IsZero() {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithDeadline(ctx, a.approval.ExpiresAt)
		defer cancel()
	}
	for withdrawals := 0; ; {
		approval, err := o.Approvals.WaitForApproval(waitCtx, a.approval.ID)
		if st.interrupted(ctx) {
			return context.Cause(st.ctx)
		}
		if err != nil && waitCtx.Err() != nil {
			status := "expired"
			if ctx.Err() != nil {
				status = "canceled"
				withdrawals++
			}
			closing, cancel := context.WithTimeout(context.WithoutCancel(ctx), withdrawTimeout)
			approval, err = o.closeApproval(closing, a.at, st.token, a.approval.ID, status)
			cancel()
		}
		if err == nil {
			a.approval = approval
			return nil
		}
		if withdrawals == maxWithdrawals || errors.Is(err, core.ErrNotFound) || errors.Is(err, store.ErrClaimLost) {
			return err
		}
		o.logErr(ctx, "wait for an approval", err, "approval_id", a.approval.ID)
		select {
		case <-st.ctx.Done():
		case <-time.After(approvalRetry):
		}
	}
}

func sameJSON(a, b json.RawMessage) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

// closeApproval resolves an open approval with status, or returns the
// decision a human recorded first. Only the process that holds the run by
// token may, as another one may wait for the same answer.
func (o *Orchestrator) closeApproval(ctx context.Context, at scope, token int64, id core.ApprovalID, status string) (store.Approval, error) {
	if _, err := o.Store.RenewClaim(ctx, at.run, token, o.Lease); err != nil {
		return store.Approval{}, err
	}
	if err := o.Approvals.ResolveApproval(ctx, at.tenant, id, status, "", nil); err != nil && !errors.Is(err, core.ErrConflict) {
		return store.Approval{}, err
	}
	return o.Approvals.GetApproval(ctx, at.tenant, id)
}

// withdrawAll closes the approvals of a run that ends, and returns the events
// for those that an earlier execution asked for and this one did not get to.
func (o *Orchestrator) withdrawAll(ctx context.Context, at scope, token int64, prior *progress) ([]core.Event, error) {
	if _, err := o.Store.RenewClaim(ctx, at.run, token, o.Lease); err != nil {
		return nil, err
	}
	if err := o.Approvals.CancelRunApprovals(ctx, at.tenant, at.run); err != nil {
		return nil, err
	}
	var events []core.Event
	for _, a := range prior.unrecorded() {
		approval, err := o.Approvals.GetApproval(ctx, at.tenant, a.approval.ID)
		if err != nil {
			return events, err
		}
		a.approval = approval
		events = append(events, a.resolved()...)
	}
	return events, nil
}

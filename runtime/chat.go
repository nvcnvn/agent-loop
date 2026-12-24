package runtime

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/store"
	"github.com/nvcnvn/agent-loop/tool"
)

// askHumanTool is the built-in tool of agents with AskHuman.
const askHumanTool = "ask_human"

var askHumanSpec = model.ToolSpec{
	Name:        askHumanTool,
	Description: "Ask the people in this conversation a question and wait for their reply. Use it only when you cannot go on without their answer.",
	InputSchema: mustJSON(map[string]any{
		"type":       "object",
		"properties": map[string]any{"question": map[string]any{"type": "string"}},
		"required":   []string{"question"},
	}),
}

// inputGate marks the approvals that wait for a human message.
const inputGate = "input"

// askHuman asks the session's people a question as an approval of gate
// input, which the next message posted to the session answers, and returns
// that message, or that nobody answered.
func (o *Orchestrator) askHuman(in StartRunInput, runID core.RunID, taskID core.TaskID) tool.Executor {
	return tool.ExecutorFunc(func(ctx context.Context, call tool.Call) (tool.Result, error) {
		var req struct {
			Question string `json:"question"`
		}
		if err := json.Unmarshal(call.Input, &req); err != nil || strings.TrimSpace(req.Question) == "" {
			return tool.Result{}, errors.New(`ask_human takes {"question": "..."}`)
		}
		subject := map[string]any{"gate": inputGate, "question": req.Question}
		approval, err := o.awaitApproval(ctx, question{
			at: in.scope(runID, taskID).at(call.StepID), key: string(call.StepID), reason: "an agent asks a question", subject: subject, request: mustJSON(subject),
		})
		if err != nil {
			return tool.Result{}, err
		}
		var answer struct {
			Message string `json:"message"`
			Answer  string `json:"answer"`
		}
		_ = json.Unmarshal(approval.Resolution, &answer)
		if reply := cmp.Or(answer.Message, answer.Answer); approval.Status == "approved" && reply != "" {
			return tool.Result{Output: mustJSON(map[string]any{"answer": reply})}, nil
		}
		return tool.Result{Output: mustJSON(map[string]any{"answered": false, "status": approval.Status})}, nil
	})
}

// HumanMessage is what a person writes in a session.
type HumanMessage struct {
	Tenant  core.TenantID
	Session core.SessionID
	By      core.PrincipalID
	Role    string
	Content string
	// To is the run of the session it is meant for. When empty, that is the
	// run whose question is open longest, or else the unfinished run started last;
	// one that is queued only if no other is going, and a paused one last.
	To core.RunID
	// Run, when set, is started with the message as its input "message" instead.
	Run *StartRunInput
}

// PostedMessage is what PostMessage did: the stored message, the run whose
// question it answered, the run whose agents will read it, or the run it
// started (Replayed when an earlier message with the run's idempotency key
// started it and nothing was posted).
type PostedMessage struct {
	Event    core.Event      `json:"event"`
	Answered core.RunID      `json:"answered_run_id,omitempty"`
	Approval core.ApprovalID `json:"answered_approval_id,omitempty"`
	Told     core.RunID      `json:"told_run_id,omitempty"`
	RunID    core.RunID      `json:"run_id,omitempty"`
	Replayed bool            `json:"replayed,omitempty"`
}

// PostMessage stores a human message in a session, as an event and a message,
// together with what it does: it answers an open ask_human question, else each
// agent of the unfinished run reads it before its next model call and before
// its answer counts, else it stays in the session for the next run; with Run
// it starts that run. When that cannot be done, nothing is stored: a message To
// a run that has ended is refused with core.ErrConflict.
func (o *Orchestrator) PostMessage(ctx context.Context, m HumanMessage) (PostedMessage, error) {
	if m.Run != nil {
		return o.postAndStart(ctx, m)
	}
	for {
		runs, err := o.listeners(ctx, m)
		if err != nil {
			return PostedMessage{}, err
		}
		question, err := o.openQuestion(ctx, m.Tenant, runs)
		if err != nil {
			return PostedMessage{}, err
		}
		var posted PostedMessage
		c := m.change()
		switch {
		case question.ID != "":
			posted.Answered, posted.Approval = question.RunID, question.ID
			c.Messages[0].For = question.RunID
			c.Answer = &store.Approval{ID: question.ID, Status: "approved", ResolvedBy: m.By,
				Resolution: mustJSON(map[string]any{"message": m.Content, "event_id": c.Events[0].ID})}
		case len(runs) > 0:
			posted.Told = runs[0].ID
			c.RunID, c.Run.WhileUnfinished = posted.Told, true
			c.Messages[0].For, c.Events[0].RunID = posted.Told, posted.Told
		}
		events, err := o.commitAnyway(ctx, c)
		if len(runs) > 0 && errors.Is(err, core.ErrConflict) { // answered or ended meanwhile
			continue
		}
		if err != nil {
			return PostedMessage{}, err
		}
		posted.Event = events[0]
		return posted, nil
	}
}

// change stores the message in its session.
func (m HumanMessage) change() store.Change {
	ev := scope{tenant: m.Tenant, session: m.Session}.event(core.EvHumanMessage, core.VisibilityParticipant, map[string]any{"role": m.Role, "content": m.Content})
	ev.ID, ev.ActorID = core.EventID(core.NewID()), m.By
	return store.Change{TenantID: m.Tenant, Events: []core.Event{ev}, Messages: []store.MessageProjection{{
		SessionID: m.Session, EventID: ev.ID, Role: m.Role, Visibility: core.VisibilityParticipant, Content: m.Content,
	}}}
}

func (o *Orchestrator) postAndStart(ctx context.Context, m HumanMessage) (PostedMessage, error) {
	run := *m.Run
	run.TenantID, run.SessionID, run.PrincipalID = m.Tenant, m.Session, m.By
	if _, taken := run.Input["message"]; taken {
		return PostedMessage{}, fmt.Errorf("%w: input \"message\" is the posted message; leave it out", core.ErrInvalid)
	}
	run.Input = maps.Clone(run.Input)
	if run.Input == nil {
		run.Input = map[string]string{}
	}
	run.Input["message"] = m.Content
	existing, err := o.prepareRun(ctx, &run)
	if err != nil {
		return PostedMessage{}, err
	}
	if existing != "" {
		return PostedMessage{RunID: existing, Replayed: true}, nil
	}
	id, events, err := o.createRun(ctx, run, m.change())
	if err != nil {
		return PostedMessage{}, err
	}
	if len(events) == 0 {
		return PostedMessage{RunID: id, Replayed: true}, nil
	}
	return PostedMessage{Event: events[0], RunID: id}, nil
}

// listeners returns the unfinished runs the message may be for: those going, those queued, then those paused, each the latest first.
func (o *Orchestrator) listeners(ctx context.Context, m HumanMessage) ([]store.Run, error) {
	if m.To != "" {
		run, err := o.Store.GetRun(ctx, m.Tenant, m.To)
		if err != nil {
			return nil, err
		}
		if run.SessionID != m.Session {
			return nil, core.ErrNotFound
		}
		if run.Status.Terminal() {
			return nil, fmt.Errorf("run %s is %s: %w", run.ID, run.Status, core.ErrConflict)
		}
		return []store.Run{run}, nil
	}
	runs, err := o.Store.ListRuns(ctx, m.Tenant, m.Session)
	if err != nil {
		return nil, err
	}
	runs = slices.DeleteFunc(runs, func(r store.Run) bool { return r.Status.Terminal() })
	rank := func(r store.Run) int {
		return slices.Index([]core.RunStatus{core.RunQueued, core.RunPaused}, r.Status)
	}
	slices.SortFunc(runs, func(a, b store.Run) int {
		return cmp.Or(rank(a)-rank(b), b.QueuedAt.Compare(a.QueuedAt), cmp.Compare(b.ID, a.ID))
	})
	return runs, nil
}

// openQuestion returns the oldest open ask_human approval of the runs.
func (o *Orchestrator) openQuestion(ctx context.Context, tenant core.TenantID, runs []store.Run) (store.Approval, error) {
	var open []store.Approval
	for _, run := range runs {
		approvals, err := o.Approvals.ListApprovals(ctx, tenant, store.ApprovalFilter{RunID: run.ID, Status: "requested"})
		if err != nil {
			return store.Approval{}, err
		}
		for _, a := range approvals {
			var req struct {
				Gate string `json:"gate"`
			}
			if json.Unmarshal(a.Request, &req) == nil && req.Gate == inputGate {
				open = append(open, a)
			}
		}
	}
	if len(open) == 0 {
		return store.Approval{}, nil
	}
	return slices.MinFunc(open, func(a, b store.Approval) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	}), nil
}

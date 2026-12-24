package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/store"
	"github.com/nvcnvn/agent-loop/tool"
)

// ErrNotRecorded is returned when a run's events lack what re-execution needs.
var ErrNotRecorded = errors.New("run was not recorded for re-execution")

// ReExecute runs a finished or paused run again from its stored events and waits for the
// copy to finish. The copy has the original's workflow, input, images and
// limits, and runs as its child (ParentRunID) in a new session holding the
// history the original saw. Each model call is answered with the response
// recorded for an identical request, and each tool call with the result
// recorded for the same tool and input; approvals are not asked again. The
// copy ends like the original unless the runtime now builds different
// requests or handles the same responses differently, and a request that was
// never recorded fails it with model.ErrNoFixture. by is who asked, the copy's starter.
func (o *Orchestrator) ReExecute(ctx context.Context, tenant core.TenantID, runID core.RunID, by core.PrincipalID) (Result, error) {
	run, err := o.Store.GetRun(ctx, tenant, runID)
	if err != nil {
		return Result{}, err
	}
	if !run.Status.Terminal() && run.Status != core.RunPaused {
		return Result{}, fmt.Errorf("run %s is %s: %w", runID, run.Status, core.ErrConflict)
	}
	events, err := o.Store.ListRunEvents(ctx, tenant, runID, 0, 0)
	if err != nil {
		return Result{}, err
	}
	recorded, err := recordedOutputs(events)
	if err != nil {
		return Result{}, err
	}

	in := StartRunInput{TenantID: tenant, PrincipalID: by, Limits: run.Limits, parent: runID}
	if err := json.Unmarshal(run.Workflow, &in.Workflow); err != nil {
		return Result{}, fmt.Errorf("stored workflow: %w", err)
	}
	if len(run.Input) > 0 {
		if err := json.Unmarshal(run.Input, &in.Input); err != nil {
			return Result{}, fmt.Errorf("stored input: %w", err)
		}
	}
	artifacts, err := o.Store.ListRunArtifacts(ctx, tenant, runID)
	if err != nil {
		return Result{}, err
	}
	for _, a := range artifacts {
		if a.Kind == inputImageKind && a.Producer == "" {
			if in.Images == nil {
				in.Images = map[string]model.Image{}
			}
			in.Images[a.Name] = model.Image{MimeType: a.MimeType, Data: a.Content}
		}
	}
	if in.SessionID, err = o.copyHistory(ctx, run); err != nil {
		return Result{}, err
	}

	c, err := o.replayOrchestrator(recorded)
	if err != nil {
		return Result{}, err
	}
	copyID, err := c.StartRun(ctx, in)
	if err != nil {
		return Result{}, err
	}
	return c.Wait(ctx, tenant, copyID)
}

// replay answers the model calls, tool calls and questions of a re-execution
// with what the original run recorded. Each task of the copy follows one of
// the original, so that agents which ask the same get what each got.
type replay struct {
	mu        sync.Mutex
	unread    map[string][]*taskReplay    // the original's tasks nobody follows yet, per replayKey, oldest first
	following map[core.TaskID]*taskReplay // per task of the copy; "" is the run's own
}

// taskReplay is what a task of the original recorded.
type taskReplay struct {
	id        core.TaskID
	place     string // see taskSpec
	exchanges []model.Exchange
	last      core.StepID             // of the last of them
	models    *model.Replayer         // of exchanges
	results   map[string][]toolResult // of its tool calls, per toolKey, in recorded order
	asked     [][]model.Message       // the conversations of its agent's turns that the copy has not reached, oldest first
	unheard   int                     // 1 if the last of them got no reply
	replies   int                     // to its agent's turns that the copy has got; while the original is read, that it recorded
	forgiven  []int                   // the replies, by number, that failed the task, which later went on from them
	loop      string                  // the detected loop that stopped the task for good
}

func replayKey(parent core.TaskID, stage, agent, prompt string) string {
	return string(parent) + "\x00" + taskKey(stage, agent, prompt)
}

// recordedOutputs collects what the events say of the run's tasks and tool calls.
func recordedOutputs(events []core.Event) (*replay, error) {
	run := &taskReplay{results: map[string][]toolResult{}}
	r := &replay{unread: map[string][]*taskReplay{}, following: map[core.TaskID]*taskReplay{"": run}}
	tasks := map[core.TaskID]*taskReplay{"": run}
	keys := map[core.TaskID]string{}
	order := []core.TaskID{""}
	type call struct {
		task    *taskReplay
		request model.ChatRequest
		turn    bool
	}
	open := map[core.TaskID]core.StepID{}       // each task's last turn, until it is answered
	last := map[core.TaskID]model.ChatRequest{} // each task's last turn
	calls := map[core.StepID]call{}
	type toolCall struct {
		step core.StepID
		task core.TaskID
		key  string
	}
	var toolCalls []toolCall
	results := map[core.StepID]toolResult{}
	for _, ev := range events {
		switch ev.Type {
		case core.EvTaskSpawned:
			var p struct {
				Agent, Stage, Prompt, Place string
				Parent                      core.TaskID `json:"parent_task_id"`
			}
			if err := json.Unmarshal(ev.Payload, &p); err != nil {
				return nil, fmt.Errorf("task %s: %w", ev.TaskID, err)
			}
			tasks[ev.TaskID] = &taskReplay{id: ev.TaskID, place: p.Place, results: map[string][]toolResult{}}
			keys[ev.TaskID] = replayKey(p.Parent, p.Stage, p.Agent, p.Prompt)
			order = append(order, ev.TaskID)
		case core.EvModelStarted:
			var p struct{ Purpose string }
			if err := json.Unmarshal(ev.Payload, &p); err != nil {
				return nil, fmt.Errorf("model call %s: %w", ev.StepID, err)
			}
			t := tasks[ev.TaskID]
			if t == nil {
				return nil, fmt.Errorf("%w: model call %s belongs to no task", ErrNotRecorded, ev.StepID)
			}
			request, err := readRequest(ev, last[ev.TaskID])
			if err != nil {
				return nil, fmt.Errorf("%w: model call %s has no whole request: %w", ErrNotRecorded, ev.StepID, err)
			}
			calls[ev.StepID] = call{t, request, p.Purpose == ""}
			if p.Purpose == "" {
				t.loop = ""
				open[ev.TaskID], last[ev.TaskID] = ev.StepID, request
			}
		case core.EvModelCompleted:
			var h struct {
				Response *model.ChatResponse `json:"response"`
			}
			if err := json.Unmarshal(ev.HiddenPayload, &h); err != nil || h.Response == nil {
				return nil, fmt.Errorf("%w: model call %s has no stored response", ErrNotRecorded, ev.StepID)
			}
			c, known := calls[ev.StepID]
			if !known {
				return nil, fmt.Errorf("%w: model call %s has no stored request", ErrNotRecorded, ev.StepID)
			}
			if n := len(c.task.exchanges); n > 0 && !c.turn && !calls[c.task.last].turn && alike(c.task.exchanges[n-1].Request.Messages, c.request.Messages) {
				c.task.exchanges = c.task.exchanges[:n-1] // a crash lost the first summary, and the task went on with this one
			}
			c.task.exchanges, c.task.last = append(c.task.exchanges, model.Exchange{Request: c.request, Response: *h.Response}), ev.StepID
			if c.turn {
				c.task.asked = append(c.task.asked, c.request.Messages)
				c.task.replies++
				delete(open, ev.TaskID)
			}
		case core.EvSystem:
			var p struct {
				Event, Error string
				AfterFailure bool `json:"after_failure"`
			}
			if err := json.Unmarshal(ev.Payload, &p); err != nil {
				return nil, fmt.Errorf("event %s: %w", ev.ID, err)
			}
			t := tasks[ev.TaskID]
			if t == nil {
				continue
			}
			switch {
			case p.Event == loopDetected:
				t.loop = p.Error
			case p.Event == stageHandedBack:
				t.loop = ""
			case p.Event == taskResumed && p.AfterFailure:
				if _, unheard := open[ev.TaskID]; !unheard {
					t.forgiven = append(t.forgiven, t.replies)
				}
			}
		case core.EvError:
			var p struct {
				WillRetry bool `json:"will_retry"`
			}
			if err := json.Unmarshal(ev.Payload, &p); err != nil {
				return nil, fmt.Errorf("event %s: %w", ev.ID, err)
			}
			if t := tasks[ev.TaskID]; t != nil && p.WillRetry {
				t.loop = ""
			}
		case core.EvToolScheduled:
			var p struct {
				Tool  string          `json:"tool"`
				Input json.RawMessage `json:"input"`
			}
			if err := json.Unmarshal(ev.Payload, &p); err != nil {
				return nil, fmt.Errorf("tool call %s: %w", ev.StepID, err)
			}
			toolCalls = append(toolCalls, toolCall{ev.StepID, ev.TaskID, toolKey(p.Tool, p.Input)})
		case core.EvToolCompleted:
			got, err := parseToolResult(ev.Payload)
			if err != nil {
				return nil, fmt.Errorf("tool call %s: %w", ev.StepID, err)
			}
			results[ev.StepID] = got // a call that was cut off and ran again has a second result, which is the one the model saw
		}
	}
	for _, c := range toolCalls {
		if got, ok := results[c.step]; ok && tasks[c.task] != nil {
			t := tasks[c.task]
			t.results[c.key] = append(t.results[c.key], got)
		}
	}
	for _, id := range order {
		t := tasks[id]
		t.replies = 0
		if step, cutOff := open[id]; cutOff { // the task never got an answer to its last turn, and the copy asks it to say so
			t.asked, t.unheard = append(t.asked, calls[step].request.Messages), 1
		}
		var err error
		if t.models, err = model.NewReplayer(t.exchanges); err != nil {
			return nil, err
		}
		if id != "" && len(t.exchanges) > 0 {
			r.unread[keys[id]] = append(r.unread[keys[id]], t)
		}
	}
	return r, nil
}

// follow has a new task of the copy get what the next task of the original with the same work got.
func (r *replay) follow(id core.TaskID, spec taskSpec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	parent := spec.parent
	if p := r.following[parent]; p != nil {
		parent = p.id
	}
	key := replayKey(parent, spec.stage, spec.agent.Name, spec.prompt)
	if i := atPlace(r.unread[key], spec.place, func(t *taskReplay) (string, bool) { return t.place, true }); i >= 0 {
		r.following[id] = r.unread[key][i]
		r.unread[key] = slices.Delete(r.unread[key], i, i+1)
	}
}

func (r *replay) chat(ctx context.Context, task core.TaskID, purpose string, req model.ChatRequest) (model.ChatResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := r.following[task]
	if t == nil {
		return model.ChatResponse{}, fmt.Errorf("%w: the original has no such task as %s", model.ErrNoFixture, task)
	}
	resp, err := t.models.Chat(ctx, req)
	if err == nil && purpose == "" {
		t.asked = t.asked[1:]
		t.replies++
	}
	return resp, err
}

// asksNext reports whether the next turn of the original's agent is about messages as they are, without a new summary.
func (r *replay) asksNext(task core.TaskID, messages []model.Message) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := r.following[task]
	return t != nil && len(t.asked) > 0 && alike(t.asked[0], messages)
}

// loops returns how many tool loops the agent of a task has used before its next turn, which would be used by the
// copy's count: a process that took the original over may have counted otherwise.
func (r *replay) loops(task core.TaskID, used, most int) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := r.following[task]
	if t == nil || len(t.asked) == 0 {
		return used
	}
	next := t.asked[0]
	if next[len(next)-1].Content == answerNow {
		return most
	}
	if used == most {
		return 0
	}
	return used
}

// forgave reports whether the last reply failed the original's task, which later went on from it with all its tool
// loops, as a person resumed the run or the process ended before anyone was told.
func (r *replay) forgave(task core.TaskID) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := r.following[task]
	return t != nil && slices.Contains(t.forgiven, t.replies)
}

// loop returns the loop that stopped the original's task where one is detected in the copy's, or nil if the task went
// on: someone let it, or a new process, which forgets what was repeated.
func (r *replay) loop(task core.TaskID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := r.following[task]
	if t == nil || t.loop == "" || len(t.asked) > t.unheard {
		return nil
	}
	return fmt.Errorf("%w%s", errLoopDetected, strings.TrimPrefix(t.loop, errLoopDetected.Error()))
}

// hear returns what the agent of a task, whose conversation is messages, heard
// before its next turn: the user turns which that turn's request has at its end
// and messages has not. A summary of earlier rounds never holds them.
func (r *replay) hear(task core.TaskID, messages []model.Message) []model.Message {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := r.following[task]
	if t == nil || len(t.asked) == 0 {
		return nil
	}
	next, has := lastTurns(withoutAnswerNow(t.asked[0])), len(lastTurns(messages))
	next = next[min(has, len(next)):]
	if len(next) > 0 && strings.HasPrefix(next[0].Content, notMatching) { // the copy rejects the answer itself, before it hears more
		return nil
	}
	return next
}

func toolKey(name string, input json.RawMessage) string {
	var b bytes.Buffer
	if json.Compact(&b, input) != nil {
		b.Reset()
		b.Write(input)
	}
	return name + "\x00" + b.String()
}

// Execute answers a tool call with the next result its task recorded for the same tool and input.
func (r *replay) Execute(_ context.Context, c tool.Call) (tool.Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key, t := toolKey(c.Tool.Name, c.Input), r.following[c.TaskID]
	if t == nil || len(t.results[key]) == 0 {
		return tool.Result{}, fmt.Errorf("%w: no recorded result for tool %s with input %s", ErrNotRecorded, c.Tool.Name, c.Input)
	}
	got := t.results[key][0]
	t.results[key] = t.results[key][1:]
	switch {
	case got.fatal == "budget_exceeded":
		return tool.Result{}, fmt.Errorf("%w: %s", core.ErrBudgetExceeded, got.err)
	case got.fatal == "loop_detected", got.fatal == "paused":
		return tool.Result{}, fmt.Errorf("%w: %s", errLoopDetected, got.err)
	case got.err != "":
		return tool.Result{}, errors.New(got.err)
	}
	return tool.Result{Output: json.RawMessage(got.output), CostUnits: got.cost}, nil
}

// replayOrchestrator is a copy of o whose agents and tools answer from records.
func (o *Orchestrator) replayOrchestrator(recorded *replay) (*Orchestrator, error) {
	replay := func(src *tool.Registry) (*tool.Registry, error) {
		reg := tool.NewRegistry()
		for _, def := range src.List() {
			if err := reg.Register(def, recorded); err != nil {
				return nil, err
			}
		}
		return reg, nil
	}
	reg, err := replay(o.Tools)
	if err != nil {
		return nil, err
	}
	tenantTools := map[core.TenantID]*tool.Registry{}
	for tenant, src := range o.TenantTools {
		if tenantTools[tenant], err = replay(src); err != nil {
			return nil, err
		}
	}
	p, err := model.NewReplayer(nil) // says what models can do
	if err != nil {
		return nil, err
	}
	agents := make([]Agent, 0, len(o.Agents))
	for _, a := range o.Agents {
		a.Provider = p
		agents = append(agents, a)
	}
	c := NewOrchestrator(o.Store, reg, agents)
	c.Provider, c.Model, c.replay = p, o.Model, recorded
	c.Owner, c.Lease = o.Owner+"/replay/"+core.NewID(), o.Lease
	c.Workflows, c.MaxLimits, c.MaxHistoryMessages, c.Concurrency, c.Compaction = o.Workflows, o.MaxLimits, o.MaxHistoryMessages, o.Concurrency, o.Compaction
	c.Policy, c.TenantPolicies, c.TenantTools, c.skipApprovals = o.Policy, o.TenantPolicies, tenantTools, true
	c.LoopDet, c.MaxArtifactBytes = o.LoopDet, o.MaxArtifactBytes
	c.Log, c.Tracer = o.Log, o.Tracer
	return c, nil
}

// copyHistory creates a session holding the history the run's agents saw.
func (o *Orchestrator) copyHistory(ctx context.Context, run store.Run) (core.SessionID, error) {
	orig, err := o.Store.GetSession(ctx, run.TenantID, run.SessionID)
	if err != nil {
		return "", err
	}
	sid, err := o.Store.CreateSession(ctx, store.Session{TenantID: run.TenantID, CreatedBy: orig.CreatedBy, Title: "re-execution of run " + string(run.ID)})
	if err != nil {
		return "", err
	}
	msgs, err := o.messagesBefore(ctx, run)
	if err != nil {
		return "", err
	}
	copied := map[string]string{}
	for _, m := range msgs {
		if m.RunID == run.ID {
			continue
		}
		copied[m.ID] = core.NewID()
		m.ID, m.SessionID, m.EventID, m.For = copied[m.ID], sid, "", ""
		if m.Role == snapshotRole {
			var s snapshot
			if json.Unmarshal([]byte(m.Content), &s) == nil && s.ThroughID != "" {
				s.ThroughID = copied[s.ThroughID]
				m.Content = string(mustJSON(s))
			}
		}
		if err := o.Store.AddMessage(ctx, m); err != nil {
			return "", err
		}
	}
	return sid, nil
}

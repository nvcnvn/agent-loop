package runtime

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/store"
)

// progress is what earlier executions of a run stored, which this one
// continues from. The nil progress of a new run is empty.
type progress struct {
	mu     sync.Mutex
	stages map[string][]map[string]string // per stage, the outputs of each time it completed
	tasks  map[string][]*taskProgress     // per taskKey or delegating step, oldest first
	tools  map[string]*toolUse
	// approvals holds, per question key, those whose answer this execution may still need, oldest first.
	approvals map[string][]*asked
	withdrawn []*asked // by the runtime, so nobody refused and they are asked again
	// drafting holds the stages whose hand-back loop stopped the run, passed how often a person had each go on after one.
	drafting  map[string]bool
	passed    map[string]int
	all       map[core.TaskID]*taskProgress
	total     int             // tasks the run has created
	ranBefore time.Duration   // how long the run ran before a person last resumed it
	called    int64           // tool calls it has made, retries included
	open      []*taskProgress // tasks that had not ended
}

type toolUse struct {
	calls int
	took  time.Duration
	cost  int64
}

// taskProgress is how far a task got.
type taskProgress struct {
	store.Task
	taken      bool // this execution continues or uses it
	spawned    core.EventID
	place      string               // see taskSpec
	asked      core.StepID          // its last model call
	replies    int                  // the agent's model calls that completed
	request    model.ChatRequest    // of that call
	reply      *model.ChatResponse  // the answer to it, once it completed
	heard      int64                // the sequence of the last message to the run in that conversation
	forgiven   int                  // failed attempts that do not count, as a person resumed the run after them
	background []delegated          // its delegate calls that did not wait
	told       map[core.StepID]bool // its calls whose message to an agent is stored: how a background task ended, or a word to one
	calls      []*callProgress      // the reply's tool calls, once they were scheduled, in its order
}

// callProgress is how far a tool call got.
type callProgress struct {
	step    core.StepID
	tool    string
	input   json.RawMessage
	started time.Time
	done    bool
	content string // what the model is told, once it is done
}

func taskKey(stage, agent, prompt string) string { return stage + "\x00" + agent + "\x00" + prompt }

// runReopened is the reason of the state change of an ended or paused run that someone resumed.
const runReopened = "resumed"

var errUnreadable = errors.New("unreadable event")

// loadProgress reads the run's progress from its tasks and events. Tasks of a
// completed stage are left out, as the stage's stored outputs stand for them. With an error that
// is errUnreadable it returns what the other events say, enough to end the run.
func (o *Orchestrator) loadProgress(ctx context.Context, run store.Run) (*progress, error) {
	tasks, err := o.Store.ListRunTasks(ctx, run.TenantID, run.ID)
	if err != nil {
		return nil, err
	}
	events, err := o.Store.ListRunEvents(ctx, run.TenantID, run.ID, 0, 0)
	if err != nil {
		return nil, err
	}
	approvals, err := o.Approvals.ListApprovals(ctx, run.TenantID, store.ApprovalFilter{RunID: run.ID})
	if err != nil {
		return nil, err
	}
	p := &progress{
		stages: map[string][]map[string]string{}, tasks: map[string][]*taskProgress{}, tools: map[string]*toolUse{},
		approvals: map[string][]*asked{}, drafting: map[string]bool{}, passed: map[string]int{}, all: map[core.TaskID]*taskProgress{}, total: len(tasks),
	}
	questions := map[core.ApprovalID]*asked{}
	for _, a := range approvals {
		questions[a.ID] = &asked{approval: a}
	}
	steps := map[core.StepID]*callProgress{}
	inStage := map[string][]core.TaskID{}
	settled := map[core.TaskID]bool{}
	var bad error
	for _, t := range tasks {
		p.all[t.ID] = &taskProgress{Task: t}
	}
	for _, ev := range events {
		t := p.all[ev.TaskID]
		if t == nil {
			t = &taskProgress{}
		}
		switch ev.Type {
		case core.EvTaskSpawned:
			t.spawned = ev.ID
			var at struct{ Stage, Place string }
			if err := json.Unmarshal(ev.Payload, &at); err != nil {
				bad = cmp.Or(bad, fmt.Errorf("%w %s: %w", errUnreadable, ev.ID, err))
				continue
			}
			t.place = at.Place
			inStage[at.Stage] = append(inStage[at.Stage], ev.TaskID)
		case core.EvRunStateChanged:
			var change struct {
				Reason  string
				Runtime *time.Duration
			}
			if err := json.Unmarshal(ev.Payload, &change); err != nil {
				bad = cmp.Or(bad, fmt.Errorf("%w %s: %w", errUnreadable, ev.ID, err))
				continue
			}
			if change.Reason == runReopened {
				p.reopen()
				p.ranBefore = run.Usage.Runtime // of events stored without the runtime
				if change.Runtime != nil {
					p.ranBefore = *change.Runtime
				}
			}
		case core.EvApprovalReq, core.EvApprovalRes:
			if err := p.addApprovalEvent(questions, ev); err != nil {
				bad = cmp.Or(bad, fmt.Errorf("%w %s: %w", errUnreadable, ev.ID, err))
				continue
			}
		case core.EvModelStarted, core.EvModelCompleted:
			if err := t.addModelEvent(ev); err != nil {
				bad = cmp.Or(bad, fmt.Errorf("%w %s: %w", errUnreadable, ev.ID, err))
				continue
			}
		case core.EvToolScheduled:
			var call struct {
				Tool  string
				Input json.RawMessage
			}
			if err := json.Unmarshal(ev.Payload, &call); err != nil {
				bad = cmp.Or(bad, fmt.Errorf("%w %s: %w", errUnreadable, ev.ID, err))
				continue
			}
			c := &callProgress{step: ev.StepID, tool: call.Tool, input: call.Input}
			steps[ev.StepID] = c
			t.calls = append(t.calls, c)
			p.called++
		case core.EvToolStarted, core.EvToolCompleted:
			if c := steps[ev.StepID]; c != nil {
				if err := p.addToolEvent(c, ev); err != nil {
					bad = cmp.Or(bad, fmt.Errorf("%w %s: %w", errUnreadable, ev.ID, err))
					continue
				}
				t.addDelegated(c)
			}
		case core.EvTaskMessage:
			if t.told == nil {
				t.told = map[core.StepID]bool{}
			}
			t.told[ev.StepID] = true
		case core.EvSystem:
			var s struct {
				Event, Stage, Kind string
				AfterFailure       bool `json:"after_failure"`
			}
			if json.Unmarshal(ev.Payload, &s) != nil {
				continue
			}
			switch {
			case s.Event == taskResumed && s.AfterFailure:
				t.replies = 0
			case s.Event == loopDetected && s.Kind == repeatedDrafts:
				p.drafting[s.Stage] = true
			case s.Event == stageHandedBack:
				delete(p.drafting, s.Stage)
			}
			if s.Event == toolCallRetried {
				p.called++
			}
			if s.Event != stageCompleted {
				continue
			}
			var h struct{ Outputs map[string]string }
			if err := json.Unmarshal(ev.HiddenPayload, &h); err != nil {
				bad = cmp.Or(bad, fmt.Errorf("%w %s: %w", errUnreadable, ev.ID, err))
				continue
			}
			p.stages[s.Stage] = append(p.stages[s.Stage], h.Outputs)
			for _, id := range inStage[s.Stage] {
				settled[id] = true
			}
		}
	}
	for _, t := range tasks {
		if t := p.all[t.ID]; t.reply == nil {
			t.calls = nil
		}
		if t.Status == core.TaskPending || t.Status == core.TaskRunning {
			p.open = append(p.open, p.all[t.ID])
		}
		if !settled[t.ID] {
			p.addTask(p.all[t.ID])
		}
	}
	return p, bad
}

// reopen notes that a person resumed the run here: the tasks that failed get
// all their attempts again, and what was not approved is asked again.
func (p *progress) reopen() {
	for _, t := range p.all {
		if t.spawned != "" && t.Status == core.TaskFailed {
			t.forgiven = t.Attempt - 1
		}
	}
	for key := range p.drafting {
		p.passed[key]++
	}
	clear(p.drafting)
	for key, q := range p.approvals {
		p.approvals[key] = slices.DeleteFunc(q, func(a *asked) bool { return a.approval.Status != "approved" })
	}
}

func (p *progress) addApprovalEvent(questions map[core.ApprovalID]*asked, ev core.Event) error {
	var about struct {
		Approval          core.ApprovalID `json:"approval_id"`
		Gate, Stage, Loop string
	}
	var subject map[string]any
	if err := cmp.Or(json.Unmarshal(ev.Payload, &about), json.Unmarshal(ev.Payload, &subject)); err != nil {
		return err
	}
	a := questions[about.Approval]
	if a == nil {
		return nil
	}
	if ev.Type == core.EvApprovalRes {
		a.recorded = true
		return nil
	}
	for _, field := range []string{"approval_id", "reason", "expires_at"} {
		delete(subject, field)
	}
	a.question = question{
		at:  scope{tenant: ev.TenantID, session: ev.SessionID, run: ev.RunID, task: ev.TaskID, step: ev.StepID},
		key: string(ev.StepID), reason: a.approval.Reason, subject: subject, request: a.approval.Request,
	}
	switch about.Gate {
	case startGate, outputGate:
		a.key = gateKey(about.Gate, about.Stage)
	case loopGate:
		a.loop, a.key = true, loopKey(ev.TaskID, about.Loop)
	case costGateName:
		a.key = gateKey(costGateName, "")
	}
	if a.approval.Status == "canceled" {
		p.withdrawn = append(p.withdrawn, a)
	} else {
		p.approvals[a.key] = append(p.approvals[a.key], a)
	}
	return nil
}

// takeApproval returns the next approval an earlier execution asked for under key, or nil.
func (p *progress) takeApproval(key string) *asked {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	q := p.approvals[key]
	if len(q) == 0 {
		return nil
	}
	p.approvals[key] = q[1:]
	return q[0]
}

// passLoop reports whether a person resumed the run after the stage's next hand-back loop, which is their permission to carry on.
func (p *progress) passLoop(stage string) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.passed[stage] == 0 {
		return false
	}
	p.passed[stage]--
	return true
}

// unrecorded returns the approvals whose answer no event tells and this execution did not ask for again, oldest first.
func (p *progress) unrecorded() []*asked {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	out := slices.Clone(p.withdrawn)
	for _, q := range p.approvals {
		out = append(out, q...)
	}
	out = slices.DeleteFunc(out, func(a *asked) bool { return a.recorded })
	slices.SortFunc(out, func(a, b *asked) int { return cmp.Compare(a.approval.ID, b.approval.ID) })
	return out
}

// loops returns the questions about loops that an earlier execution detected in the task, oldest first.
func (p *progress) loops(task core.TaskID) []question {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []question
	for _, q := range p.approvals {
		for _, a := range q {
			if a.loop && a.at.task == task {
				out = append(out, a.question)
			}
		}
	}
	slices.SortFunc(out, func(a, b question) int { return cmp.Compare(a.at.step, b.at.step) })
	return out
}

// addTask files t under its key, in place of the failed attempt it retried.
func (p *progress) addTask(t *taskProgress) {
	var in struct{ Prompt, Stage, Step string }
	if json.Unmarshal(t.Input, &in) != nil {
		return
	}
	key := in.Step
	if key == "" {
		if t.ParentTaskID != "" {
			return
		}
		key = taskKey(in.Stage, t.AgentName, in.Prompt)
	}
	if q := p.tasks[key]; t.Attempt > 1 {
		if i := atPlace(q, t.place, func(o *taskProgress) (string, bool) {
			return o.place, o.Status == core.TaskFailed && o.Attempt == t.Attempt-1
		}); i >= 0 {
			t.forgiven = cmp.Or(t.forgiven, q[i].forgiven)
			p.tasks[key] = slices.Delete(q, i, i+1)
		}
	}
	p.tasks[key] = append(p.tasks[key], t)
	// Tasks under one key and at one place do the same work, so what is finished is used first.
	slices.SortStableFunc(p.tasks[key], func(a, b *taskProgress) int {
		return cmp.Compare(finished(b), finished(a))
	})
}

func finished(t *taskProgress) int {
	if t.Status == core.TaskCompleted {
		return 1
	}
	return 0
}

func (t *taskProgress) addModelEvent(ev core.Event) error {
	var p struct {
		Agent, Purpose string
		Heard          int64
	}
	if ev.Type == core.EvModelStarted {
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return err
		}
		if p.Agent != t.AgentName || p.Purpose != "" {
			return nil
		}
		request, err := readRequest(ev, t.request)
		if err != nil {
			return err
		}
		if p.Heard > t.heard {
			t.heard, t.replies = p.Heard, 0
		}
		t.request, t.reply, t.calls, t.asked = request, nil, nil, ev.StepID
		return nil
	}
	if ev.StepID != t.asked {
		return nil
	}
	var h struct{ Response *model.ChatResponse }
	if err := json.Unmarshal(ev.HiddenPayload, &h); err != nil || h.Response == nil {
		return err
	}
	t.reply = h.Response
	t.replies++
	return nil
}

// addDelegated notes c if it is a delegate call that got the name of a background task.
func (t *taskProgress) addDelegated(c *callProgress) {
	var got struct{ Background string }
	if c.tool != delegateTool || !c.done || json.Unmarshal([]byte(c.content), &got) != nil || got.Background == "" {
		return
	}
	call := delegated{name: got.Background, step: c.step}
	if json.Unmarshal(c.input, &call.delegation) == nil && call.inBackground() {
		t.background = append(t.background, call)
	}
}

func (p *progress) addToolEvent(c *callProgress, ev core.Event) error {
	r, err := parseToolResult(ev.Payload)
	if err != nil {
		return err
	}
	use := p.tools[r.tool]
	if use == nil {
		use = &toolUse{}
		p.tools[r.tool] = use
	}
	if ev.Type == core.EvToolStarted {
		if c.started.IsZero() {
			use.calls++
		}
		c.started = ev.OccurredAt
		return nil
	}
	if !c.started.IsZero() {
		use.took += ev.OccurredAt.Sub(c.started)
		use.cost += r.cost
	}
	// A fatal error ended the task, so what the call did is as uncertain as without a result.
	if r.fatal == "" {
		c.done, c.content = true, r.content()
	}
	return nil
}

// takeStage returns the stored outputs of the stage's next completion.
func (p *progress) takeStage(stage string) (map[string]string, bool) {
	if p == nil {
		return nil, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	q := p.stages[stage]
	if len(q) == 0 {
		return nil, false
	}
	p.stages[stage] = q[1:]
	return q[0], true
}

// atPlace returns the index of the first task that did the work of the agent at place, or -1. at tells the place of a
// task and whether it is wanted at all. Tasks of older versions have no place and stand in for any that is missing.
func atPlace[T any](tasks []T, place string, at func(T) (string, bool)) int {
	unplaced := -1
	for i, t := range tasks {
		p, wanted := at(t)
		if wanted && p == place {
			return i
		}
		if wanted && p == "" && unplaced < 0 {
			unplaced = i
		}
	}
	return unplaced
}

// takeTask returns the next earlier task under key and at place, or nil.
func (p *progress) takeTask(key, place string) *taskProgress {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	i := atPlace(p.tasks[key], place, func(t *taskProgress) (string, bool) { return t.place, true })
	if i < 0 {
		return nil
	}
	t := p.tasks[key][i]
	p.tasks[key] = slices.Delete(p.tasks[key], i, i+1)
	t.taken = true
	return t
}

// abandoned returns the tasks an earlier execution left running and this one did not continue, as failed.
func (p *progress) abandoned() []store.Task {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []store.Task
	for _, t := range p.open {
		if !t.taken {
			t.Status, t.Error = core.TaskFailed, "interrupted"
			out = append(out, t.Task)
		}
	}
	return out
}

// newTasks returns how many of the stage's agent steps have no earlier task to continue.
func (p *progress) newTasks(stage string, steps []AgentStep, prompts []string) int {
	if p == nil {
		return len(steps)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	used := map[string]int{}
	n := 0
	for i, step := range steps {
		key := taskKey(stage, step.Name, prompts[i])
		if used[key] < len(p.tasks[key]) {
			used[key]++
			continue
		}
		n++
	}
	return n
}

// completed counts the stages and tasks whose stored results are used as they are.
func (p *progress) completed() (stages, tasks int) {
	for _, s := range p.stages {
		stages += len(s)
	}
	for _, q := range p.tasks {
		for _, t := range q {
			if t.Status == core.TaskCompleted {
				tasks++
			}
		}
	}
	return stages, tasks
}

package runtime

import (
	"cmp"
	"context"
	"encoding/json"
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
	all    map[core.TaskID]*taskProgress
	total  int             // tasks the run has created
	called int64           // tool calls it has made, retries included
	open   []*taskProgress // tasks that had not ended
}

type toolUse struct {
	calls int
	took  time.Duration
	cost  int64
}

// taskProgress is how far a task got.
type taskProgress struct {
	store.Task
	taken    bool // this execution continues or uses it
	spawned  core.EventID
	asked    core.StepID         // its last model call
	replies  int                 // the agent's model calls that completed
	messages []model.Message     // the conversation its last model call was asked with
	reply    *model.ChatResponse // the answer to it, once it completed
	forgiven int                 // failed attempts that do not count, as a person resumed the run after them
	calls    []*callProgress     // the reply's tool calls, once they were scheduled, in its order
}

// callProgress is how far a tool call got.
type callProgress struct {
	step    core.StepID
	started time.Time
	done    bool
	content string // what the model is told, once it is done
}

// runReopened is the reason of the state change of an ended or paused run that someone resumed.
const runReopened = "resumed"

func taskKey(stage, agent, prompt string) string { return stage + "\x00" + agent + "\x00" + prompt }

// loadProgress reads the run's progress from its tasks and events. Tasks of a
// completed stage are left out, as the stage's stored outputs stand for them.
func (o *Orchestrator) loadProgress(ctx context.Context, run store.Run) (*progress, error) {
	tasks, err := o.Store.ListRunTasks(ctx, run.TenantID, run.ID)
	if err != nil {
		return nil, err
	}
	events, err := o.Store.ListRunEvents(ctx, run.TenantID, run.ID, 0, 0)
	if err != nil {
		return nil, err
	}
	p := &progress{stages: map[string][]map[string]string{}, tasks: map[string][]*taskProgress{}, tools: map[string]*toolUse{}, all: map[core.TaskID]*taskProgress{}, total: len(tasks)}
	steps := map[core.StepID]*callProgress{}
	inStage := map[string][]core.TaskID{}
	settled := map[core.TaskID]bool{}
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
			var at struct{ Stage string }
			if err := json.Unmarshal(ev.Payload, &at); err != nil {
				return nil, fmt.Errorf("event %s: %w", ev.ID, err)
			}
			inStage[at.Stage] = append(inStage[at.Stage], ev.TaskID)
		case core.EvRunStateChanged:
			var change struct{ Reason string }
			if err := json.Unmarshal(ev.Payload, &change); err != nil {
				return nil, fmt.Errorf("event %s: %w", ev.ID, err)
			}
			if change.Reason == runReopened {
				p.reopen()
			}
		case core.EvModelStarted, core.EvModelCompleted:
			if err := t.addModelEvent(ev); err != nil {
				return nil, fmt.Errorf("event %s: %w", ev.ID, err)
			}
		case core.EvToolScheduled:
			c := &callProgress{step: ev.StepID}
			steps[ev.StepID] = c
			t.calls = append(t.calls, c)
			p.called++
		case core.EvToolStarted, core.EvToolCompleted:
			if c := steps[ev.StepID]; c != nil {
				if err := p.addToolEvent(c, ev); err != nil {
					return nil, fmt.Errorf("event %s: %w", ev.ID, err)
				}
			}
		case core.EvSystem:
			var s struct{ Event, Stage string }
			if json.Unmarshal(ev.Payload, &s) != nil {
				continue
			}
			if s.Event == toolCallRetried {
				p.called++
			}
			if s.Event != stageCompleted {
				continue
			}
			var h struct{ Outputs map[string]string }
			if err := json.Unmarshal(ev.HiddenPayload, &h); err != nil {
				return nil, fmt.Errorf("event %s: %w", ev.ID, err)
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
	return p, nil
}

// reopen notes that a person resumed the run here: the tasks that failed get all their attempts again.
func (p *progress) reopen() {
	for _, t := range p.all {
		if t.spawned != "" && t.Status == core.TaskFailed {
			t.forgiven = t.Attempt - 1
		}
	}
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
		if i := slices.IndexFunc(q, func(o *taskProgress) bool { return o.Status == core.TaskFailed && o.Attempt == t.Attempt-1 }); i >= 0 {
			t.forgiven = cmp.Or(t.forgiven, q[i].forgiven)
			p.tasks[key] = slices.Delete(q, i, i+1)
		}
	}
	p.tasks[key] = append(p.tasks[key], t)
	// Tasks under one key do the same work, so what is finished is used first.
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
	var p struct{ Agent, Purpose string }
	if ev.Type == core.EvModelStarted {
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return err
		}
		if p.Agent != t.AgentName || p.Purpose != "" {
			return nil
		}
		var h struct{ Request model.ChatRequest }
		if err := json.Unmarshal(ev.HiddenPayload, &h); err != nil {
			return err
		}
		t.messages, t.reply, t.calls, t.asked = h.Request.Messages, nil, nil, ev.StepID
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

// takeTask returns the next earlier task under key, or nil.
func (p *progress) takeTask(key string) *taskProgress {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	q := p.tasks[key]
	if len(q) == 0 {
		return nil
	}
	p.tasks[key] = q[1:]
	q[0].taken = true
	return q[0]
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

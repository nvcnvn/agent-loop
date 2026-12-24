package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/tool"
)

// delegateTool is the built-in tool an agent with children calls to hand
// them tasks. It is also its tool ID, which no registered tool can have.
const delegateTool = "delegate"

// backgroundTool is the built-in tool of agents with Background for the tasks they delegated without waiting.
const backgroundTool = "background_task"

// builtinTool reports whether name is one of the tools the runtime itself offers to agents.
func builtinTool(name string) bool {
	return name == delegateTool || name == backgroundTool || name == askHumanTool
}

func delegateSpec(agent Agent, agents map[string]Agent) model.ToolSpec {
	desc := "Give a task to another agent and get its answer. The agents you can give tasks to:"
	var present []string
	for _, name := range agent.Children {
		if _, ok := agents[name]; !ok {
			continue
		}
		present = append(present, name)
		desc += "\n- " + name
		if role := agents[name].Role; role != "" {
			desc += ": " + role
		}
	}
	properties := map[string]any{
		"agent": map[string]any{"type": "string", "enum": present},
		"task":  map[string]any{"type": "string", "description": "everything the agent needs to know to do the task"},
	}
	if agent.Background {
		properties["background"] = map[string]any{"type": "boolean", "description": "Go on without waiting: you get a name for the task now, and its answer as a message once it is done. " +
			"With nothing else to do until then, reply without calling a tool, and you are asked again when there is news."}
	}
	return model.ToolSpec{
		Name:        delegateTool,
		Description: desc,
		InputSchema: mustJSON(map[string]any{"type": "object", "properties": properties, "required": []string{"agent", "task"}}),
	}
}

var backgroundSpec = model.ToolSpec{
	Name:        backgroundTool,
	Description: "Check, correct or cancel a task you gave to an agent in the background.",
	InputSchema: mustJSON(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"task":    map[string]any{"type": "string", "description": "the name delegate gave the task"},
			"action":  map[string]any{"type": "string", "enum": []string{"check", "message", "cancel"}},
			"message": map[string]any{"type": "string", "description": "what to tell the agent; it reads it before its next step, if it has one left"},
		},
		"required": []string{"task", "action"},
	}),
}

// delegation is the input of a delegate call.
type delegation struct {
	Agent      string `json:"agent"`
	Task       string `json:"task"`
	Background any    `json:"background"` // models also write "true"
}

func (d delegation) inBackground() bool { return fmt.Sprint(d.Background) == "true" }

func delegatesInBackground(call model.ToolCall) bool {
	var d delegation
	return call.Name == delegateTool && json.Unmarshal(call.Input, &d) == nil && d.inBackground()
}

// delegator hands an agent's tasks to its children, and keeps those that run in the background.
type delegator struct {
	o    *Orchestrator
	in   StartRunInput
	spec taskSpec // of the agent's own task
	at   scope

	ctx   context.Context // of the background tasks
	stop  context.CancelCauseFunc
	wg    sync.WaitGroup
	slots chan struct{}
	news  chan struct{}        // gets an element when a background task has ended
	told  map[core.StepID]bool // see taskProgress

	tasks []*backgroundTask
}

type backgroundTask struct {
	delegated
	cancel context.CancelFunc
	ended  chan struct{} // closed once it does not run, and its message to the agent is stored
}

// delegated is a delegate call that did not wait.
type delegated struct {
	delegation
	name string
	step core.StepID
}

func (o *Orchestrator) newDelegator(ctx context.Context, in StartRunInput, spec taskSpec, at scope, prior *taskProgress) (context.Context, *delegator) {
	ctx, stop := context.WithCancelCause(ctx)
	d := &delegator{
		o: o, in: in, spec: spec, at: at, ctx: ctx, stop: stop,
		slots: make(chan struct{}, max(in.Limits.MaxConcurrent, 1)), news: make(chan struct{}, 1),
	}
	if prior != nil {
		d.told = prior.told
	}
	return ctx, d
}

// close stops the background tasks and waits for them. It returns err, or
// what ended the agent's own task from within one of them.
func (d *delegator) close(err error) error {
	if cause := context.Cause(d.ctx); err != nil && endsRunOfTask(cause) {
		err = cause
	}
	clock := &d.o.state(d.at.run).clock
	if err == nil { // in a re-execution they may still be going
		clock.waiting(d.wg.Wait)
	}
	d.stop(nil)
	clock.waiting(d.wg.Wait)
	return err
}

// endsRunOfTask reports whether a task's error stops the whole run, whatever the task was for.
func endsRunOfTask(err error) bool {
	return errors.Is(err, core.ErrBudgetExceeded) || errors.Is(err, errLoopDetected) || errors.Is(err, errPaused)
}

func (d *delegator) child(name string) (Agent, error) {
	child, ok := d.in.agents[name]
	if !ok || !slices.Contains(d.spec.agent.Children, name) {
		return Agent{}, fmt.Errorf("%w: %s may not delegate to %q", core.ErrPolicyDenied, d.spec.agent.Name, name)
	}
	return child, nil
}

// delegate executes a call of delegateTool.
func (d *delegator) delegate(ctx context.Context, call tool.Call) (tool.Result, error) {
	var req delegation
	if err := json.Unmarshal(call.Input, &req); err != nil {
		return tool.Result{}, err
	}
	child, err := d.child(req.Agent)
	if err != nil {
		return tool.Result{}, err
	}
	o, run := d.o, d.at.run
	delegations := "delegate:" + string(d.at.task)
	if stalled, n := o.LoopDet.ObserveReply(run, delegations, req.Agent+" "+req.Task); stalled {
		err := fmt.Errorf("%w: agent %s delegated %d near-identical tasks", errLoopDetected, d.spec.agent.Name, n)
		if err := o.onLoop(ctx, d.at, delegations, map[string]any{"kind": "repeated_delegation", "agent": d.spec.agent.Name, "count": n}, err); err != nil {
			return tool.Result{}, err
		}
	}
	if req.inBackground() && d.spec.agent.Background {
		name := fmt.Sprintf("%s-%d", req.Agent, len(d.tasks)+1)
		d.start(delegated{delegation: req, name: name, step: call.StepID})
		return tool.Result{Output: mustJSON(map[string]string{"agent": req.Agent, "background": name})}, nil
	}
	out, err := o.runTask(ctx, run, d.in, d.childSpec(child, req.Task, call.StepID, call.ID), false)
	if err != nil {
		return tool.Result{}, err
	}
	return tool.Result{Output: mustJSON(map[string]string{"agent": req.Agent, "answer": out})}, nil
}

func (d *delegator) childSpec(child Agent, prompt string, step core.StepID, place string) taskSpec {
	return taskSpec{
		stage: d.spec.stage, agent: child, prompt: prompt, parent: d.at.task, step: step, place: place,
		spawnedBy: core.AgentPrincipal(d.spec.agent.Name), depth: d.spec.depth + 1,
	}
}

// start runs a task in the background, or only notes one whose end an earlier execution stored.
func (d *delegator) start(call delegated) {
	ctx, cancel := context.WithCancel(d.ctx)
	t := &backgroundTask{delegated: call, cancel: cancel, ended: make(chan struct{})}
	d.tasks = append(d.tasks, t)
	if d.told[call.step] {
		cancel()
		close(t.ended)
		return
	}
	clock := &d.o.state(d.at.run).clock
	clock.enter()
	d.wg.Go(func() {
		defer clock.leave()
		defer cancel()
		d.run(ctx, t, clock)
		close(t.ended)
		select {
		case d.news <- struct{}{}:
		default:
		}
	})
}

// run does a background task and stores how it ended as a message to the
// delegating agent, unless that agent's own task is stopping.
func (d *delegator) run(ctx context.Context, t *backgroundTask, clock *clock) {
	spec := d.childSpec(Agent{Name: t.Agent}, t.Task, t.step, t.name)
	spec.background = t.name
	child, err := d.child(t.Agent)
	if err == nil {
		clock.waiting(func() {
			select {
			case d.slots <- struct{}{}:
			case <-ctx.Done():
				err = ctx.Err()
			}
		})
	}
	if err == nil {
		spec.agent = child
		_, err = d.o.runTask(ctx, d.at.run, d.in, spec, false)
		<-d.slots
	}
	switch {
	case err == nil || d.ctx.Err() != nil || stopsHere(d.o.state(d.at.run).ctx):
	case endsRunOfTask(err):
		d.stop(err)
	case ctx.Err() != nil:
		_ = d.o.emit(ctx, backgroundNews(d.at.at(t.step), spec, core.TaskCanceled, " was canceled."))
	default:
		_ = d.o.emit(ctx, backgroundNews(d.at.at(t.step), spec, core.TaskFailed, " failed: "+err.Error()))
	}
}

// backgroundNews is the message that tells the agent whose task and delegate call at names how a background task ended.
func backgroundNews(at scope, spec taskSpec, status core.TaskStatus, how string) core.Event {
	ev := at.event(core.EvTaskMessage, core.VisibilityInternal, map[string]any{
		"background": spec.background, "status": status, "content": "Background task " + spec.background + how,
	})
	ev.ActorID = core.AgentPrincipal(spec.agent.Name)
	return ev
}

// idle reports whether every background task has ended and stored its message.
func (d *delegator) idle() bool {
	for _, t := range d.tasks {
		select {
		case <-t.ended:
		default:
			return false
		}
	}
	return true
}

// wait returns once there may be a message for the agent that came after sequence, or ctx is done.
func (d *delegator) wait(ctx context.Context, after int64) {
	events, stop := d.o.Store.Subscribe(ctx, d.at.run, after)
	defer stop()
	d.o.state(d.at.run).clock.waiting(func() {
		for {
			select {
			case ev, ok := <-events:
				if ok && !isFor(ev, d.at.task, d.spec.step) {
					continue
				}
				if !ok { // the store lost the subscription
					select {
					case <-ctx.Done():
					case <-d.news:
					case <-time.After(time.Second):
					}
				}
			case <-d.news:
			case <-ctx.Done():
			}
			return
		}
	})
}

// control executes a call of backgroundTool.
func (d *delegator) control(ctx context.Context, call tool.Call) (tool.Result, error) {
	var req struct{ Task, Action, Message string }
	if err := json.Unmarshal(call.Input, &req); err != nil {
		return tool.Result{}, err
	}
	var names []string
	var t *backgroundTask
	for _, b := range d.tasks {
		if names = append(names, b.name); b.name == req.Task {
			t = b
		}
	}
	if t == nil {
		return tool.Result{}, fmt.Errorf("no background task %q; yours are: %s", req.Task, strings.Join(names, ", "))
	}
	out := map[string]string{"task": t.name}
	switch req.Action {
	case "check":
		doing, err := d.doing(ctx, t)
		if err != nil {
			return tool.Result{}, err
		}
		out["last_step"] = doing
	case "message":
		if d.told[call.StepID] {
			break
		}
		if status, err := d.status(ctx, t); err != nil {
			return tool.Result{}, err
		} else if status != core.TaskRunning {
			return tool.Result{}, fmt.Errorf("background task %s has ended", t.name)
		}
		if req.Message == "" {
			return tool.Result{}, errors.New("message is empty")
		}
		ev := d.at.at(call.StepID).event(core.EvTaskMessage, core.VisibilityInternal, map[string]any{
			"to": t.step, "content": "The agent that gave you this task adds: " + req.Message,
		})
		if err := d.o.emit(ctx, ev); err != nil {
			return tool.Result{}, err
		}
	case "cancel":
		t.cancel()
		d.o.state(d.at.run).clock.waiting(func() { <-t.ended })
	default:
		return tool.Result{}, fmt.Errorf("unknown action %q", req.Action)
	}
	status, err := d.status(ctx, t)
	out["status"] = string(status)
	return tool.Result{Output: mustJSON(out)}, err
}

// status is how a background task ended, as the agent was or will be told, or that it runs.
func (d *delegator) status(ctx context.Context, t *backgroundTask) (core.TaskStatus, error) {
	news, err := d.o.Store.ListRunEvents(ctx, d.at.tenant, d.at.run, 0, 0, core.EvTaskMessage)
	for _, ev := range news {
		if ev.StepID == t.step {
			var p struct{ Status core.TaskStatus }
			err := json.Unmarshal(ev.Payload, &p)
			return p.Status, err
		}
	}
	return core.TaskRunning, err
}

// doing says what a background task's agent did last.
func (d *delegator) doing(ctx context.Context, t *backgroundTask) (string, error) {
	tasks, err := d.o.Store.ListRunTasks(ctx, d.at.tenant, d.at.run)
	if err != nil {
		return "", err
	}
	events, err := d.o.Store.ListRunEvents(ctx, d.at.tenant, d.at.run, 0, 0, core.EvToolScheduled, core.EvTaskSpawned)
	if err != nil {
		return "", err
	}
	var id core.TaskID
	for _, task := range tasks {
		var in struct{ Step core.StepID }
		if json.Unmarshal(task.Input, &in) == nil && in.Step == t.step {
			id = task.ID
		}
	}
	for _, ev := range slices.Backward(events) {
		if id == "" || ev.TaskID != id {
			continue
		}
		if ev.Type == core.EvToolScheduled {
			return "called a tool: " + string(ev.Payload), nil
		}
		return "started", nil
	}
	return "waiting to start", nil
}

// addressee returns the task, or the delegate call, whose agent an EvTaskMessage is for.
func addressee(ev core.Event) string {
	if ev.Type != core.EvTaskMessage {
		return ""
	}
	var p struct{ To string }
	if _ = json.Unmarshal(ev.Payload, &p); p.To != "" {
		return p.To
	}
	return string(ev.TaskID)
}

// isFor reports whether ev is a message that the agent of a task reads, which the delegate call step gave it, if one did.
func isFor(ev core.Event, task core.TaskID, step core.StepID) bool {
	to := addressee(ev)
	return ev.Type == core.EvHumanMessage || ev.Type == core.EvTaskMessage && (to == string(task) || to == string(step))
}

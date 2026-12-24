package runtime

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/policy"
	"github.com/nvcnvn/agent-loop/store"
	"github.com/nvcnvn/agent-loop/tool"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.opentelemetry.io/otel/attribute"
)

func (o *Orchestrator) runParallelStage(ctx context.Context, runID core.RunID, in StartRunInput, p *plan, i int, vars map[string]string, feedback string) (string, error) {
	stage := p.stages[i]
	prompts := make([]string, len(stage.Agents))
	for j, step := range stage.Agents {
		prompts[j] = render(step.Prompt, in.Input, vars, feedback)
	}
	if err := o.Budget.Reserve(runID, core.Usage{SubAgents: int64(in.prior.newTasks(stage.Name, stage.Agents, prompts))}); err != nil {
		return "", err
	}

	type result struct {
		idx int
		out string
		err error
	}
	clock := &o.state(runID).clock
	gctx, cancel := context.WithCancel(ctx)
	results := make(chan result, len(stage.Agents))
	sem := make(chan struct{}, in.Limits.MaxConcurrent)
	var wg sync.WaitGroup
	for j := range stage.Agents {
		clock.enter()
		wg.Go(func() {
			defer clock.leave()
			clock.waiting(func() {
				select {
				case sem <- struct{}{}:
				case <-gctx.Done():
				}
			})
			if gctx.Err() != nil {
				results <- result{idx: j, err: gctx.Err()}
				return
			}
			defer func() { <-sem }()
			out, err := o.runAgentStep(gctx, runID, in, p, i, j, prompts[j], true)
			results <- result{idx: j, out: out, err: err}
		})
	}
	defer wg.Wait()
	defer cancel()

	policy := stage.FailurePolicy
	if policy == "" {
		policy = FailFast
	}
	collected := make([]result, 0, len(stage.Agents))
	failures := 0
	var stageErr error
	for range stage.Agents {
		var r result
		clock.waiting(func() { r = <-results })
		collected = append(collected, r)
		if r.err == nil || stageErr != nil {
			continue
		}
		failures++
		switch {
		case policy == FailFast, errors.Is(r.err, errPaused), errors.Is(r.err, core.ErrBudgetExceeded):
			stageErr = r.err
		case policy == Quorum && failures > len(stage.Agents)-stage.Quorum:
			stageErr = fmt.Errorf("stage %q: %d of %d agents failed, so fewer than the quorum of %d can succeed: %w", stage.Name, failures, len(stage.Agents), stage.Quorum, r.err)
		default:
			continue
		}
		cancel()
	}
	if stageErr != nil {
		return "", stageErr
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	sort.Slice(collected, func(i, j int) bool { return collected[i].idx < collected[j].idx })

	var firstErr error
	parts := make([]string, 0, len(collected))
	for _, r := range collected {
		if r.err != nil {
			firstErr = cmp.Or(firstErr, r.err)
			continue
		}
		parts = append(parts, fmt.Sprintf("%s=%s", stage.Agents[r.idx].Name, r.out))
		vars[stage.Name+"."+stage.Agents[r.idx].Name] = r.out
	}
	if policy == WaitAll && firstErr != nil || len(parts) == 0 {
		return "", firstErr
	}
	return strings.Join(parts, "\n"), nil
}

// inputImageKind is the artifact kind that stores a run's input images.
const inputImageKind = "input_image"

// taskSpec is one agent task: a workflow step, or a task a parent task delegated.
type taskSpec struct {
	stage     string
	agent     Agent
	prompt    string
	images    []model.Image
	parent    core.TaskID
	step      core.StepID      // the parent's delegate call; empty for a stage task
	spawnedBy core.PrincipalID // the delegating agent; empty for a stage task
	place     string           // which agent of the stage, or which call of the parent's reply, it is; tells equal tasks apart
	depth     int
	retry     RetryPolicy
	schema    *jsonschema.Schema
	rawSchema json.RawMessage
}

// key is what the task is found by when its run is resumed.
func (spec taskSpec) key() string {
	if spec.step != "" {
		return string(spec.step)
	}
	return taskKey(spec.stage, spec.agent.Name, spec.prompt)
}

// runAgentStep runs agent step j of stage i; reserved means the caller has
// already reserved the sub-agent budget for its first attempt.
func (o *Orchestrator) runAgentStep(ctx context.Context, runID core.RunID, in StartRunInput, p *plan, i, j int, prompt string, reserved bool) (string, error) {
	stage := p.stages[i]
	step := stage.Agents[j]
	agent, ok := in.agents[step.Name]
	if !ok {
		return "", fmt.Errorf("unknown agent: %s", step.Name)
	}
	var images []model.Image
	for _, name := range step.Images {
		images = append(images, in.Images[name])
	}
	return o.runTask(ctx, runID, in, taskSpec{
		stage:     stage.Name,
		agent:     agent,
		prompt:    prompt,
		images:    images,
		place:     strconv.Itoa(j),
		retry:     stage.Retry,
		schema:    p.output[i],
		rawSchema: stage.OutputSchema,
	}, reserved)
}

// runTask runs spec, retrying as spec.retry allows. When an earlier execution
// of the run had the task, it uses its output or continues it where it
// stopped. Every attempt is a task that counts as a sub-agent.
func (o *Orchestrator) runTask(ctx context.Context, runID core.RunID, in StartRunInput, spec taskSpec, reserved bool) (string, error) {
	first := 1
	prior := in.prior.takeTask(spec.key())
	if prior != nil {
		if prior.Status == core.TaskCompleted {
			var out struct{ Content string }
			err := json.Unmarshal(prior.Output, &out)
			return out.Content, err
		}
		first = prior.Attempt
		spec.retry.MaxAttempts += prior.forgiven
	} else if !reserved {
		if err := o.Budget.ReserveSubAgent(runID); err != nil {
			return "", err
		}
	}
	backoff := spec.retry.Backoff
	for attempt := first; ; attempt++ {
		out, taskID, err := o.attemptTask(ctx, runID, in, spec, attempt, prior)
		prior = nil
		if err == nil {
			return out, nil
		}
		retry := spec.retries(ctx, attempt, err)
		if retry {
			if stalled, n := o.LoopDet.ObserveRetry(runID); stalled {
				storm := fmt.Errorf("%w: %d retries within %s, the last after: %w", errLoopDetected, n, o.LoopDet.RetryWindow, err)
				if lerr := o.onLoop(ctx, in.scope(runID, taskID), "", map[string]any{"kind": "retry_storm", "retries": n, "agent": spec.agent.Name}, storm); lerr != nil {
					retry, err = false, lerr
				}
			}
		}
		if retry {
			if rerr := o.Budget.ReserveSubAgent(runID); rerr != nil {
				retry, err = false, rerr
			}
		}
		if taskID != "" && ctx.Err() == nil {
			_ = o.emit(ctx, errorEvent(in.scope(runID, taskID), core.VisibilityInternal, err, map[string]any{
				"scope": "task", "agent": spec.agent.Name, "stage": spec.stage, "attempt": attempt, "will_retry": retry,
			}))
		}
		if !retry {
			return "", err
		}
		o.Metrics.Add("agentloop_task_retries_total", 1, "agent", spec.agent.Name)
		o.systemEvent(ctx, in.scope(runID, ""), map[string]any{
			"event": "task_retry_scheduled", "agent": spec.agent.Name, "stage": spec.stage,
			"attempt": attempt + 1, "error": err.Error(),
		})
		select {
		case <-ctx.Done():
			o.Budget.Release(runID, core.Usage{SubAgents: 1})
			return "", ctx.Err()
		case <-time.After(backoff):
		}
		backoff *= 2
	}
}

// retries reports whether a failed attempt is retried.
func (spec taskSpec) retries(ctx context.Context, attempt int, err error) bool {
	return attempt < spec.retry.MaxAttempts && ctx.Err() == nil && !errors.Is(err, core.ErrBudgetExceeded) && !errors.Is(err, model.ErrUnsupported) &&
		!errors.Is(err, errLoopDetected) && !errors.Is(err, core.ErrPolicyDenied)
}

// attemptTask runs one attempt of spec: a new task, or prior from where it stopped.
func (o *Orchestrator) attemptTask(ctx context.Context, runID core.RunID, in StartRunInput, spec taskSpec, attempt int, prior *taskProgress) (string, core.TaskID, error) {
	task := store.Task{
		ID:           core.TaskID(core.NewID()),
		TenantID:     in.TenantID,
		RunID:        runID,
		ParentTaskID: spec.parent,
		AgentName:    spec.agent.Name,
		Status:       core.TaskRunning,
		Depth:        spec.depth,
		Attempt:      attempt,
		Input:        mustJSON(map[string]any{"prompt": spec.prompt, "stage": spec.stage, "step": spec.step}),
	}
	var ev core.Event
	if prior != nil {
		failed := prior.Status == core.TaskFailed
		task.ID = prior.ID
		o.restoreSpawned(runID, task.ID, prior.spawned)
		if failed {
			prior.replies = 0 // it starts another attempt, with all its tool loops
		}
		ev = in.scope(runID, task.ID).event(core.EvSystem, core.VisibilityInternal,
			map[string]any{"event": "task_resumed", "agent": spec.agent.Name, "after_failure": failed})
	} else {
		ev = in.scope(runID, task.ID).event(core.EvTaskSpawned, core.VisibilityInternal, map[string]any{
			"agent": spec.agent.Name, "stage": spec.stage, "prompt": spec.prompt,
			"parent_task_id": spec.parent, "place": spec.place, "depth": spec.depth, "attempt": attempt,
		})
		ev.ActorID, ev.ParentEventID = cmp.Or(spec.spawnedBy, core.SystemPrincipal), o.spawnedEvent(runID, spec.parent)
	}
	taskID := task.ID
	if o.replay != nil {
		o.replay.follow(task.ID, spec)
	}
	o.setTaskActor(runID, taskID, core.AgentPrincipal(spec.agent.Name))
	if err := o.commit(ctx, store.Change{RunID: runID, Tasks: []store.Task{task}, Events: []core.Event{ev}}); err != nil {
		return "", taskID, err
	}
	ctx, span := o.startSpan(ctx, "task "+spec.agent.Name,
		attribute.String("agentloop.task_id", string(taskID)),
		attribute.String("agentloop.parent_task_id", string(spec.parent)),
		attribute.String("agentloop.stage", spec.stage),
		attribute.Int("agentloop.depth", spec.depth),
		attribute.Int("agentloop.attempt", attempt))
	actx := ctx
	if spec.agent.Timeout > 0 {
		var cancel context.CancelFunc
		actx, cancel = o.state(runID).clock.withTimeout(ctx, spec.agent.Timeout)
		defer cancel()
	}
	out, err := o.agentLoop(actx, runID, in, spec, taskID, prior)
	if err != nil && actx.Err() != nil && ctx.Err() == nil {
		err = fmt.Errorf("agent %s timed out after %s: %w", spec.agent.Name, spec.agent.Timeout, context.DeadlineExceeded)
	}
	o.endSpan(span, err)
	if err != nil {
		if !o.state(runID).interrupted(ctx) {
			task.Status, task.Error = core.TaskFailed, err.Error()
			_ = o.commit(ctx, store.Change{RunID: runID, Tasks: []store.Task{task}})
		}
		return "", taskID, err
	}
	return out, taskID, nil
}

// agentLoop calls the model and the tools it asks for until the model answers.
// With prior, it goes on after the last model reply and tool results stored.
func (o *Orchestrator) agentLoop(ctx context.Context, runID core.RunID, in StartRunInput, spec taskSpec, taskID core.TaskID, prior *taskProgress) (string, error) {
	agent := spec.agent
	at := in.scope(runID, taskID)
	if err := o.openLoops(ctx, at); err != nil {
		return "", err
	}
	messages := []model.Message{}
	if agent.Instructions != "" {
		messages = append(messages, model.Message{Role: model.RoleSystem, Content: agent.Instructions})
	}
	messages = append(messages, in.history...)
	messages = append(messages, model.Message{Role: model.RoleUser, Content: spec.prompt, Images: spec.images})
	loopStart := len(messages)
	loops := 0
	var reply *model.ChatResponse // stored but not acted on, or not completely
	var calls []*callProgress
	var read int64 // the sequence of the last message to the run that messages holds
	if prior != nil && prior.messages != nil {
		messages, reply, calls, loops, read = prior.messages, prior.reply, prior.calls, prior.replies, prior.heard
		loopStart = afterPrompt(messages, spec.prompt)
		if reply != nil {
			loops--
		}
		if loops < agent.MaxToolLoops {
			messages = withoutAnswerNow(messages)
		}
	}

	toolSpecs := []model.ToolSpec{}
	allowed := map[string]allowedTool{}
	policies := o.toolPolicies(in)
	for _, name := range agent.Tools {
		if name == delegateTool || name == askHumanTool {
			continue
		}
		reg, slot, ok := o.registryFor(in.TenantID, name)
		if !ok {
			continue
		}
		def, exec, _ := reg.Get(name)
		ok2, requiresApproval, reason := policy.AuthorizeAll(def, policies...)
		if !ok2 {
			o.systemEvent(ctx, at, map[string]any{"event": "tool_denied", "tool": def.Name, "reason": reason})
			continue
		}
		at := allowedTool{def: def, reg: reg, exec: exec, slot: slot, requiresApproval: requiresApproval && !o.skipApprovals, approvalReason: reason}
		for _, p := range policies {
			if b, ok := p.Budgets[def.Name]; ok {
				at.budgets = append(at.budgets, b)
			}
			if d, ok := p.Timeouts[def.Name]; ok && (at.def.Timeout <= 0 || d < at.def.Timeout) {
				at.def.Timeout = d
			}
		}
		allowed[def.Name] = at
		toolSpecs = append(toolSpecs, model.ToolSpec{
			Name:        def.Name,
			Description: def.Description,
			InputSchema: def.InputSchema,
		})
	}
	builtins := map[string]tool.Executor{}
	if agent.AskHuman {
		toolSpecs = append(toolSpecs, askHumanSpec)
		builtins[askHumanTool] = o.askHuman(in, runID, taskID)
		if o.replay != nil {
			builtins[askHumanTool] = o.replay
		}
	}
	hasChild := slices.ContainsFunc(agent.Children, func(c string) bool { _, ok := in.agents[c]; return ok })
	if hasChild && spec.depth < in.Limits.MaxDepth {
		toolSpecs = append(toolSpecs, delegateSpec(agent, in.agents))
		builtins[delegateTool] = tool.ExecutorFunc(func(ctx context.Context, call tool.Call) (tool.Result, error) {
			var req struct {
				Agent string `json:"agent"`
				Task  string `json:"task"`
			}
			if err := json.Unmarshal(call.Input, &req); err != nil {
				return tool.Result{}, err
			}
			child, ok := in.agents[req.Agent]
			if !ok || !slices.Contains(agent.Children, req.Agent) {
				return tool.Result{}, fmt.Errorf("%w: %s may not delegate to %q", core.ErrPolicyDenied, agent.Name, req.Agent)
			}
			delegations := "delegate:" + string(taskID)
			if stalled, n := o.LoopDet.ObserveReply(runID, delegations, req.Agent+" "+req.Task); stalled {
				err := fmt.Errorf("%w: agent %s delegated %d near-identical tasks", errLoopDetected, agent.Name, n)
				if err := o.onLoop(ctx, at, delegations, map[string]any{"kind": "repeated_delegation", "agent": agent.Name, "count": n}, err); err != nil {
					return tool.Result{}, err
				}
			}
			out, err := o.runTask(ctx, runID, in, taskSpec{
				stage: spec.stage, agent: child, prompt: req.Task, parent: taskID, step: call.StepID, place: call.ID, spawnedBy: core.AgentPrincipal(agent.Name), depth: spec.depth + 1,
			}, false)
			if err != nil {
				return tool.Result{}, err
			}
			return tool.Result{Output: mustJSON(map[string]string{"agent": req.Agent, "answer": out})}, nil
		})
	}

	if len(spec.images) > 0 || len(toolSpecs) > 0 {
		caps, err := agent.Provider.Capabilities(ctx, agent.Model)
		if err != nil {
			return "", fmt.Errorf("%w capabilities: %w", errModelCall, err)
		}
		if len(spec.images) > 0 && !caps.Vision {
			return "", fmt.Errorf("agent %s: model %s does not accept images: %w", agent.Name, agent.Model, model.ErrUnsupported)
		}
		if len(toolSpecs) > 0 && !caps.ToolCalling {
			return "", fmt.Errorf("agent %s: model %s does not call tools: %w", agent.Name, agent.Model, model.ErrUnsupported)
		}
	}

	// hear adds what people wrote to the run meanwhile, after which the agent has all its tool loops again.
	hear := func() (bool, error) {
		h, err := o.hear(ctx, at, messages, read)
		if err != nil || len(h.turns) == 0 {
			return false, err
		}
		messages, read, loops = append(withoutAnswerNow(messages), h.turns...), h.through, 0
		return true, nil
	}
	for ; loops <= agent.MaxToolLoops; loops++ {
		if err := o.betweenSteps(ctx, runID); err != nil {
			return "", err
		}
		last := loops == agent.MaxToolLoops
		if reply == nil {
			var err error
			if messages, err = o.compactTask(ctx, in, runID, taskID, spec.prompt, messages, loopStart); err != nil {
				return "", fmt.Errorf("compact task: %w", err)
			}
			if _, err := hear(); err != nil {
				return "", err
			}
			tools := toolSpecs
			if last = loops == agent.MaxToolLoops; last {
				switch end := messages[len(messages)-1]; {
				case end.Role == model.RoleTool:
					messages = append(messages, model.Message{Role: model.RoleUser, Content: answerNow})
				case end.Content != answerNow: // the calls went into answers that did not match the schema
					return "", exceededLoops(agent)
				}
				tools = nil
			}
			answer, err := o.modelCall(ctx, at, agent, "", read, model.ChatRequest{
				Messages:       messages,
				Tools:          tools,
				ResponseSchema: spec.rawSchema,
			})
			if err != nil {
				return "", err
			}
			reply = &answer
		}
		resp, earlier := *reply, calls
		reply, calls = nil, nil
		messages = append(messages, resp.Message)
		if len(resp.ToolCalls) > 0 {
			if last {
				return "", exceededLoops(agent)
			}
			if err := o.betweenSteps(ctx, runID); err != nil {
				return "", err
			}
			toolMessages, err := o.runToolCalls(ctx, at, resp.ToolCalls, earlier, allowed, builtins, in.Limits.MaxConcurrent)
			if err != nil {
				return "", err
			}
			messages = append(messages, toolMessages...)
			continue
		}
		content := resp.Message.Content
		if spec.schema != nil {
			if err := validateJSON(spec.schema, content); err != nil {
				o.systemEvent(ctx, at, map[string]any{"event": "output_rejected", "agent": agent.Name, "error": err.Error()})
				if stalled, count := o.LoopDet.ObserveReply(runID, string(taskID), content); stalled {
					err := fmt.Errorf("%w: agent %s gave %d near-identical rejected answers", errLoopDetected, agent.Name, count)
					if err := o.onLoop(ctx, at, string(taskID), map[string]any{"kind": "rejected_answers", "agent": agent.Name, "replies": count}, err); err != nil {
						return "", err
					}
				}
				messages = append(messages, model.Message{
					Role:    model.RoleUser,
					Content: "Your answer does not match the required output schema: " + err.Error() + "\nReply with only a JSON document that matches it.",
				})
				continue
			}
		}
		if more, err := hear(); err != nil {
			return "", err
		} else if more {
			loops = -1
			continue
		}
		return content, o.completeTask(ctx, at, agent.Name, content, last)
	}
	return "", exceededLoops(agent)
}

func withoutAnswerNow(messages []model.Message) []model.Message {
	if messages[len(messages)-1].Content == answerNow {
		return messages[:len(messages)-1]
	}
	return messages
}

// answerNow asks an agent that used up its MaxToolLoops for what it has, in one more model call without tools.
const answerNow = "You cannot call tools anymore. Answer now with what you have found out, and say what is missing."

func exceededLoops(agent Agent) error {
	return fmt.Errorf("agent %s exceeded MaxToolLoops=%d", agent.Name, agent.MaxToolLoops)
}

// afterPrompt returns the index after the message holding a task's prompt.
func afterPrompt(messages []model.Message, prompt string) int {
	for i, m := range slices.Backward(messages) {
		if m.Role == model.RoleUser && m.Content == prompt {
			return i + 1
		}
	}
	return len(messages)
}

func (o *Orchestrator) completeTask(ctx context.Context, at scope, agent, content string, partial bool) error {
	output, answer, completed := map[string]any{"content": content}, map[string]any{"agent": agent, "content": content}, map[string]any{"agent": agent}
	if partial {
		output["partial"], answer["partial"], completed["partial"] = true, true, true
	}
	return o.commit(ctx, store.Change{
		RunID: at.run,
		Tasks: []store.Task{{ID: at.task, TenantID: at.tenant, RunID: at.run, Status: core.TaskCompleted, Output: mustJSON(output)}},
		Messages: []store.MessageProjection{{
			SessionID: at.session, RunID: at.run, Role: "assistant:" + agent, Visibility: core.VisibilityPublic, Content: content,
		}},
		Events: []core.Event{
			at.event(core.EvAgentMessage, core.VisibilityPublic, answer),
			at.event(core.EvTaskCompleted, core.VisibilityInternal, completed),
		},
	})
}

// delegateTool is the built-in tool an agent with children calls to hand
// them tasks. It is also its tool ID, which no registered tool can have.
const delegateTool = "delegate"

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
	return model.ToolSpec{
		Name:        delegateTool,
		Description: desc,
		InputSchema: mustJSON(map[string]any{
			"type": "object",
			"properties": map[string]any{
				"agent": map[string]any{"type": "string", "enum": present},
				"task":  map[string]any{"type": "string", "description": "everything the agent needs to know to do the task"},
			},
			"required": []string{"agent", "task"},
		}),
	}
}

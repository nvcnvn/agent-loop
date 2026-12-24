package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/policy"
	"github.com/nvcnvn/agent-loop/tool"
)

// Agent is a runtime-resolvable agent definition.
type Agent struct {
	Name         string         `json:"name"`
	Role         string         `json:"role,omitempty"`
	Instructions string         `json:"instructions,omitempty"`
	Model        string         `json:"model,omitempty"` // provider model name
	Provider     model.Provider `json:"-"`
	// ProviderName is the one of Orchestrator.Providers the model is on; empty for the server's default.
	ProviderName string `json:"provider,omitempty"`
	// Parameters go with each of the agent's model calls; see model.ChatRequest.
	Parameters map[string]any `json:"parameters,omitempty"`
	Tools      []string       `json:"tools,omitempty"`    // tool names from the tool registry the agent may call
	Children   []string       `json:"children,omitempty"` // agents it may hand tasks to with the delegate tool
	// Background lets the agent delegate tasks without waiting for their answers, which then come as messages.
	Background   bool `json:"background,omitempty"`
	MaxToolLoops int  `json:"max_tool_loops,omitempty"`
	// AskHuman gives the agent the ask_human tool, whose answer is the next message posted to the session.
	AskHuman bool `json:"ask_human,omitempty"`
	// Timeout bounds each attempt of a task the agent runs; zero means no bound.
	Timeout time.Duration `json:"timeout,omitempty"`

	tenant core.TenantID // the tenant that defined the agent over the API; empty for a configured one
}

// StageKind picks between sequential and parallel execution within a stage.
type StageKind string

const (
	StageSequential StageKind = "sequential"
	StageParallel   StageKind = "parallel"
)

// FailurePolicy mirrors the values described in the domain model for fan-in.
type FailurePolicy string

const (
	FailFast   FailurePolicy = "fail_fast"
	WaitAll    FailurePolicy = "wait_all"
	BestEffort FailurePolicy = "best_effort"
	Quorum     FailurePolicy = "quorum"
)

// AgentStep is one agent invocation inside a stage.
type AgentStep struct {
	Name   string   `json:"name"`             // agent name; resolved against the registered agents
	Prompt string   `json:"prompt"`           // template; see render
	Images []string `json:"images,omitempty"` // names of run input images shown with the prompt
}

// RetryPolicy reruns a failed agent task.
type RetryPolicy struct {
	MaxAttempts int           `json:"max_attempts,omitempty"` // including the first; zero or one means no retry
	Backoff     time.Duration `json:"backoff,omitempty"`      // wait before the first retry, doubled for each later one
}

// HandBack sends work back to an earlier stage when a stage's output fails validation.
type HandBack struct {
	When     string `json:"when"`                // regexp; an output that matches it hands work back
	To       string `json:"to"`                  // the stage to run again, this one or one it depends on
	MaxTimes int    `json:"max_times,omitempty"` // hand-backs before the run fails; zero means 3
}

// Stage is one node of a workflow.
type Stage struct {
	Name          string        `json:"name"`
	Kind          StageKind     `json:"kind,omitempty"`
	Agents        []AgentStep   `json:"agents"`
	FailurePolicy FailurePolicy `json:"failure_policy,omitempty"`
	// Quorum is how many agents of a quorum stage must succeed.
	Quorum int `json:"quorum,omitempty"`
	// DependsOn names the stages that must finish first. When no stage of a
	// workflow sets it, each stage depends on the one before it.
	DependsOn []string      `json:"depends_on,omitempty"`
	Timeout   time.Duration `json:"timeout,omitempty"`
	Retry     RetryPolicy   `json:"retry,omitzero"`
	HandBack  *HandBack     `json:"hand_back,omitempty"`
	// DecideOn names the top-level value of the stage's JSON answer that
	// HandBack.When and StopWhen are matched with, instead of the whole answer.
	DecideOn string `json:"decide_on,omitempty"`
	// StopWhen is a regexp; when the stage output matches it, no further stage starts and the run succeeds.
	StopWhen string `json:"stop_when,omitempty"`
	// OutputSchema is a JSON Schema each agent's answer in the stage must satisfy.
	OutputSchema  json.RawMessage `json:"output_schema,omitempty"`
	ApproveStart  bool            `json:"approve_start,omitempty"`
	ApproveOutput bool            `json:"approve_output,omitempty"`
}

// Workflow is a graph of stages.
type Workflow struct {
	Name string `json:"name"`
	// InputSchema is a JSON Schema the run input, a JSON object of strings, must satisfy.
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
	// ToolPolicy applies to the workflow's runs on top of Orchestrator.Policy.
	ToolPolicy *policy.ToolPolicy `json:"tool_policy,omitempty"`
	Stages     []Stage            `json:"stages"`
}

const defaultHandBacks = 3

// plan is a validated workflow with its patterns and schemas compiled.
type plan struct {
	stages     []Stage
	deps       [][]int
	dependents [][]int
	input      *jsonschema.Schema
	output     []*jsonschema.Schema
	stopWhen   []*regexp.Regexp
	handWhen   []*regexp.Regexp
	handTo     []int
}

func compileWorkflow(wf Workflow, agents map[string]Agent) (*plan, error) {
	n := len(wf.Stages)
	if n == 0 {
		return nil, errors.New("workflow has no stages")
	}
	p := &plan{
		stages:     wf.Stages,
		deps:       make([][]int, n),
		dependents: make([][]int, n),
		output:     make([]*jsonschema.Schema, n),
		stopWhen:   make([]*regexp.Regexp, n),
		handWhen:   make([]*regexp.Regexp, n),
		handTo:     make([]int, n),
	}
	index := map[string]int{}
	graph := false
	for i, s := range wf.Stages {
		if s.Name == "" {
			return nil, fmt.Errorf("stage %d has no name", i)
		}
		if _, dup := index[s.Name]; dup {
			return nil, fmt.Errorf("duplicate stage %q", s.Name)
		}
		index[s.Name] = i
		graph = graph || len(s.DependsOn) > 0
	}
	var err error
	if wf.ToolPolicy != nil {
		if err := wf.ToolPolicy.Validate(); err != nil {
			return nil, err
		}
	}
	if len(wf.InputSchema) > 0 {
		if p.input, err = tool.CompileSchema(wf.InputSchema); err != nil {
			return nil, fmt.Errorf("input_schema: %w", err)
		}
	}
	for i, s := range wf.Stages {
		bad := func(format string, a ...any) error {
			return fmt.Errorf("stage %q: %s", s.Name, fmt.Sprintf(format, a...))
		}
		switch s.Kind {
		case "", StageSequential, StageParallel:
		default:
			return nil, bad("unknown kind %q", s.Kind)
		}
		switch s.FailurePolicy {
		case "", FailFast, WaitAll, BestEffort, Quorum:
		default:
			return nil, bad("unknown failure_policy %q", s.FailurePolicy)
		}
		if len(s.Agents) == 0 {
			return nil, bad("no agents")
		}
		if (s.FailurePolicy == Quorum) != (s.Quorum != 0) || s.Quorum < 0 || s.Quorum > len(s.Agents) {
			return nil, bad("quorum must be set for, and only for, failure_policy quorum, between 1 and the number of agents")
		}
		if s.FailurePolicy == Quorum && s.Kind != StageParallel {
			return nil, bad("failure_policy quorum needs kind parallel")
		}
		for _, a := range s.Agents {
			if _, ok := agents[a.Name]; !ok {
				return nil, bad("unknown agent %q", a.Name)
			}
		}
		if s.Timeout < 0 || s.Retry.MaxAttempts < 0 || s.Retry.Backoff < 0 {
			return nil, bad("timeout and retry must not be negative")
		}
		if graph {
			for _, d := range s.DependsOn {
				j, ok := index[d]
				if !ok || j == i {
					return nil, bad("depends on unknown stage %q", d)
				}
				p.deps[i] = append(p.deps[i], j)
				p.dependents[j] = append(p.dependents[j], i)
			}
		} else if i > 0 {
			p.deps[i] = []int{i - 1}
			p.dependents[i-1] = []int{i}
		}
		if s.StopWhen != "" {
			if p.stopWhen[i], err = regexp.Compile(s.StopWhen); err != nil {
				return nil, bad("stop_when: %v", err)
			}
		}
		if len(s.OutputSchema) > 0 {
			if p.output[i], err = tool.CompileSchema(s.OutputSchema); err != nil {
				return nil, bad("output_schema: %v", err)
			}
		}
		if s.DecideOn != "" {
			var schema struct {
				Type     string
				Required []string
			}
			_ = json.Unmarshal(s.OutputSchema, &schema)
			switch {
			case schema.Type != "object" || !slices.Contains(schema.Required, s.DecideOn):
				return nil, bad("decide_on %q needs an output_schema of type object that lists it in \"required\"", s.DecideOn)
			case s.Kind == StageParallel:
				return nil, bad("decide_on needs one answer, and a parallel stage has several")
			case s.HandBack == nil && s.StopWhen == "":
				return nil, bad("decide_on needs hand_back or stop_when")
			}
		}
	}
	if cyclic(p.deps) {
		return nil, errors.New("stage dependencies form a cycle")
	}
	for i, s := range wf.Stages {
		if s.HandBack == nil {
			continue
		}
		if p.handWhen[i], err = regexp.Compile(s.HandBack.When); err != nil || s.HandBack.When == "" {
			return nil, fmt.Errorf("stage %q: hand_back.when must be a non-empty regexp", s.Name)
		}
		to, ok := index[s.HandBack.To]
		if !ok || !slices.Contains(p.ancestorsOrSelf(i), to) {
			return nil, fmt.Errorf("stage %q: hand_back.to %q is not this stage or one it depends on", s.Name, s.HandBack.To)
		}
		if s.HandBack.MaxTimes < 0 {
			return nil, fmt.Errorf("stage %q: hand_back.max_times must not be negative", s.Name)
		}
		p.handTo[i] = to
	}
	return p, nil
}

func cyclic(deps [][]int) bool {
	const (
		unvisited = iota
		visiting
		visited
	)
	state := make([]int, len(deps))
	var visit func(int) bool
	visit = func(i int) bool {
		switch state[i] {
		case visiting:
			return true
		case visited:
			return false
		}
		state[i] = visiting
		for _, d := range deps[i] {
			if visit(d) {
				return true
			}
		}
		state[i] = visited
		return false
	}
	for i := range deps {
		if visit(i) {
			return true
		}
	}
	return false
}

func (p *plan) ancestorsOrSelf(i int) []int {
	return p.closure(i, p.deps)
}

func (p *plan) descendantsOrSelf(i int) []int {
	return p.closure(i, p.dependents)
}

func (p *plan) closure(i int, edges [][]int) []int {
	seen := map[int]bool{i: true}
	queue := []int{i}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, next := range edges[cur] {
			if !seen[next] {
				seen[next] = true
				queue = append(queue, next)
			}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

func (p *plan) checkInput(input map[string]string) error {
	if p.input == nil {
		return nil
	}
	doc := make(map[string]any, len(input))
	for k, v := range input {
		doc[k] = v
	}
	if err := p.input.Validate(doc); err != nil {
		return fmt.Errorf("input does not match the workflow input_schema: %w", err)
	}
	return nil
}

func validateJSON(s *jsonschema.Schema, text string) error {
	doc, err := jsonschema.UnmarshalJSON(strings.NewReader(text))
	if err != nil {
		return fmt.Errorf("the answer is not a JSON document: %w", err)
	}
	return s.Validate(doc)
}

// render fills {{input.<key>}}, {{stage.<name>}}, {{stage.<name>.<agent>}}
// and {{feedback}}, the output that last handed work back to this stage.
func render(tmpl string, input, vars map[string]string, feedback string) string {
	pairs := []string{"{{feedback}}", feedback}
	for k, v := range input {
		pairs = append(pairs, "{{input."+k+"}}", v)
	}
	for k, v := range vars {
		pairs = append(pairs, "{{stage."+k+"}}", v)
	}
	return strings.NewReplacer(pairs...).Replace(tmpl)
}

// runStages runs every stage once its dependencies have finished, applying
// hand-backs and stop conditions, and records stage outputs in vars.
func (o *Orchestrator) runStages(ctx context.Context, runID core.RunID, in StartRunInput, p *plan, vars map[string]string) error {
	type finished struct {
		i       int
		out     string
		vars    map[string]string
		err     error
		carryOn bool // the stage finished before; this lets its hand-back loop go on
	}
	const (
		pending = iota
		running
		done
	)
	clock := &o.state(runID).clock
	n := len(p.stages)
	state := make([]int, n)
	handBacks := make([]int, n)
	feedback := make([]string, n)
	rounds := make([]int, n)          // how often a hand-back had the stage run again
	results := make(chan finished, n) // room for all, so that no finished stage counts as busy
	gctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var failed error
	var stopped bool
	var resets []int
	active := 0
	for {
		if failed == nil && !stopped && len(resets) == 0 {
			for i := range n {
				if state[i] != pending || slices.ContainsFunc(p.deps[i], func(d int) bool { return state[d] != done }) {
					continue
				}
				state[i] = running
				active++
				local, round := maps.Clone(vars), rounds[i]
				clock.enter()
				go func() {
					defer clock.leave()
					out, err := o.runStage(gctx, runID, in, p, i, round, local, feedback[i])
					results <- finished{i: i, out: out, vars: local, err: err}
				}()
			}
		}
		if active == 0 {
			if len(resets) == 0 {
				return failed
			}
			again := map[int]bool{}
			for _, t := range resets {
				for _, d := range p.descendantsOrSelf(t) {
					again[d] = true
				}
			}
			for d := range again {
				state[d] = pending
				rounds[d]++
			}
			resets = nil
			continue
		}
		var r finished
		clock.waiting(func() { r = <-results })
		active--
		if failed != nil {
			continue
		}
		if r.err != nil {
			failed = r.err
			cancel()
			continue
		}
		stage := p.stages[r.i]
		vars[stage.Name] = r.out
		for _, a := range stage.Agents {
			if v, ok := r.vars[stage.Name+"."+a.Name]; ok {
				vars[stage.Name+"."+a.Name] = v
			}
		}
		if re := p.handWhen[r.i]; re != nil && re.MatchString(stage.decision(r.out)) {
			if !r.carryOn {
				handBacks[r.i]++
			}
			limit := stage.HandBack.MaxTimes
			if limit == 0 {
				limit = defaultHandBacks
			}
			to := p.handTo[r.i]
			if handBacks[r.i] > limit {
				failed = fmt.Errorf("stage %q still failed validation after handing work back to %q %d times", stage.Name, stage.HandBack.To, limit)
				cancel()
				continue
			}
			if !r.carryOn {
				drafts := "hand_back:" + stage.Name
				if stalled, count := o.LoopDet.ObserveReply(runID, drafts, vars[p.stages[to].Name]); stalled && in.prior.passLoop(stage.Name) {
					o.LoopDet.Clear(runID, drafts)
				} else if stalled {
					active++
					clock.enter()
					go func() { // a stage that fails meanwhile must be noticed
						defer clock.leave()
						err := fmt.Errorf("%w: stage %q handed back %d near-identical drafts", errLoopDetected, stage.Name, count)
						r.err = o.onLoop(gctx, in.scope(runID, ""), drafts, map[string]any{"kind": repeatedDrafts, "stage": stage.Name, "drafts": count}, err)
						r.carryOn = true
						results <- r
					}()
					continue
				}
			}
			state[r.i] = done
			o.systemEvent(ctx, in.scope(runID, ""), map[string]any{"event": stageHandedBack, "stage": stage.Name, "to": stage.HandBack.To, "count": handBacks[r.i]})
			feedback[to] = r.out
			resets = append(resets, to)
			continue
		}
		state[r.i] = done
		if re := p.stopWhen[r.i]; re != nil && re.MatchString(stage.decision(r.out)) {
			o.systemEvent(ctx, in.scope(runID, ""), map[string]any{"event": "workflow_stopped", "stage": stage.Name})
			stopped = true
		}
	}
}

// decision returns what hand_back.when and stop_when are matched with: the
// output, or its DecideOn value: a string as it is, anything else as JSON.
func (s Stage) decision(out string) string {
	if s.DecideOn == "" {
		return out
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal([]byte(out), &fields)
	var text *string
	if json.Unmarshal(fields[s.DecideOn], &text) == nil && text != nil {
		return *text
	}
	return string(fields[s.DecideOn])
}

// The gates of a stage.
const (
	startGate  = "start"
	outputGate = "output"
)

// stageCompleted names the system event that stores a stage's outputs, so resuming does not run it again.
const stageCompleted = "stage_completed"

// runStage runs one stage, between its approval gates, or takes the outputs
// an earlier execution stored, and returns its aggregated output.
func (o *Orchestrator) runStage(ctx context.Context, runID core.RunID, in StartRunInput, p *plan, i, round int, vars map[string]string, feedback string) (string, error) {
	stage := p.stages[i]
	if outputs, ok := in.prior.takeStage(stage.Name); ok {
		maps.Copy(vars, outputs)
		return outputs[stage.Name], nil
	}
	if stage.ApproveStart {
		if err := o.stageGate(ctx, runID, in, stage.Name, startGate, round, map[string]any{}); err != nil {
			return "", err
		}
	}
	ctx, span := o.startSpan(ctx, "stage "+stage.Name, attribute.String("agentloop.stage", stage.Name))
	defer span.End()
	sctx := ctx
	if stage.Timeout > 0 {
		var cancel context.CancelFunc
		sctx, cancel = o.state(runID).clock.withTimeout(ctx, stage.Timeout)
		defer cancel()
	}
	var out string
	var err error
	if stage.Kind == StageParallel {
		out, err = o.runParallelStage(sctx, runID, in, p, i, vars, feedback)
	} else {
		for j, step := range stage.Agents {
			out, err = o.runAgentStep(sctx, runID, in, p, i, j, render(step.Prompt, in.Input, vars, feedback), false)
			if err != nil {
				break
			}
			vars[stage.Name+"."+step.Name] = out
		}
	}
	if err != nil && sctx.Err() != nil && ctx.Err() == nil {
		out, err = "", fmt.Errorf("stage %q timed out after %s: %w", stage.Name, stage.Timeout, context.DeadlineExceeded)
	}
	if err == nil && stage.ApproveOutput {
		err = o.stageGate(ctx, runID, in, stage.Name, outputGate, round, map[string]any{"output": out})
	}
	if err != nil {
		msg := o.Redactor.Redact(err.Error())
		span.RecordError(errors.New(msg))
		span.SetStatus(codes.Error, msg)
		return out, err
	}
	outputs := map[string]string{stage.Name: out}
	for _, step := range stage.Agents {
		if v, ok := vars[stage.Name+"."+step.Name]; ok {
			outputs[stage.Name+"."+step.Name] = v
		}
	}
	completed := in.scope(runID, "").event(core.EvSystem, core.VisibilityInternal, map[string]any{"event": stageCompleted, "stage": stage.Name})
	completed.HiddenPayload = mustJSON(map[string]any{"outputs": outputs})
	return out, o.emit(ctx, completed)
}

// stageGate waits for a human to approve starting a stage or its output.
func (o *Orchestrator) stageGate(ctx context.Context, runID core.RunID, in StartRunInput, stage, gate string, round int, detail map[string]any) error {
	subject := withFields(detail, map[string]any{"stage": stage, "gate": gate})
	if round > 0 {
		subject["run_again"] = round // a yes from before the hand-back does not count
	}
	approval, err := o.awaitApproval(ctx, question{
		at: in.scope(runID, "").at(core.StepID(core.NewID())), key: gateKey(gate, stage), exact: true, reason: "stage " + gate + " requires approval", subject: subject, request: mustJSON(subject),
	})
	if err != nil {
		return err
	}
	if approval.Status != "approved" {
		return fmt.Errorf("stage %q %s was not approved (%s)", stage, gate, approval.Status)
	}
	return nil
}

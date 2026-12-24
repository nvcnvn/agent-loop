package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	models, tools, words, err := recordedOutputs(events)
	if err != nil {
		return Result{}, err
	}

	in := StartRunInput{TenantID: tenant, PrincipalID: by, Limits: run.Limits, parent: runID, heard: words.said}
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

	c, err := o.replayOrchestrator(models, tools)
	if err != nil {
		return Result{}, err
	}
	c.replayWords = words
	copyID, err := c.StartRun(ctx, in)
	if err != nil {
		return Result{}, err
	}
	return c.Wait(ctx, tenant, copyID)
}

// recordedOutputs collects the run's model exchanges per agent, its tool results and the messages it got.
func recordedOutputs(events []core.Event) (map[string]*model.Replayer, *toolReplay, *wordsReplay, error) {
	words := &wordsReplay{answered: map[string]int{}}
	type request struct {
		agent string
		model.ChatRequest
	}
	requests := map[core.StepID]request{}
	inputs := map[core.StepID]string{}
	results := map[core.StepID]toolResult{}
	var steps []core.StepID // in the order they got a result
	exchanges := map[string][]model.Exchange{}
	for _, ev := range events {
		switch ev.Type {
		case core.EvHumanMessage:
			words.said = append(words.said, ev)
		case core.EvModelStarted:
			var h struct {
				Request *model.ChatRequest `json:"request"`
			}
			if err := json.Unmarshal(ev.HiddenPayload, &h); err != nil || h.Request == nil {
				return nil, nil, nil, fmt.Errorf("%w: model call %s has no stored request", ErrNotRecorded, ev.StepID)
			}
			var about struct{ Agent string }
			if err := json.Unmarshal(ev.Payload, &about); err != nil {
				return nil, nil, nil, fmt.Errorf("model call %s: %w", ev.StepID, err)
			}
			requests[ev.StepID] = request{about.Agent, *h.Request}
		case core.EvModelCompleted:
			var h struct {
				Response *model.ChatResponse `json:"response"`
			}
			if err := json.Unmarshal(ev.HiddenPayload, &h); err != nil || h.Response == nil {
				return nil, nil, nil, fmt.Errorf("%w: model call %s has no stored response", ErrNotRecorded, ev.StepID)
			}
			asked := requests[ev.StepID]
			words.answered[conversationKey(asked.agent, asked.Messages)]++
			exchanges[asked.agent] = append(exchanges[asked.agent], model.Exchange{Request: asked.ChatRequest, Response: *h.Response})
		case core.EvToolScheduled:
			var p struct {
				Tool  string          `json:"tool"`
				Input json.RawMessage `json:"input"`
			}
			if err := json.Unmarshal(ev.Payload, &p); err != nil {
				return nil, nil, nil, fmt.Errorf("tool call %s: %w", ev.StepID, err)
			}
			inputs[ev.StepID] = toolKey(p.Tool, p.Input)
		case core.EvToolCompleted:
			r, err := parseToolResult(ev.Payload)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("tool call %s: %w", ev.StepID, err)
			}
			// A call that was cut off and ran again has a second result, which is the one the model saw.
			if _, again := results[ev.StepID]; !again {
				steps = append(steps, ev.StepID)
			}
			results[ev.StepID] = r
		}
	}
	tools := &toolReplay{results: map[string][]toolResult{}}
	for _, step := range steps {
		if key, ok := inputs[step]; ok {
			tools.results[key] = append(tools.results[key], results[step])
		}
	}
	models := map[string]*model.Replayer{}
	for agent, recorded := range exchanges {
		var err error
		if models[agent], err = model.NewReplayer(recorded); err != nil {
			return nil, nil, nil, err
		}
	}
	return models, tools, words, nil
}

// toolReplay answers tool calls with recorded results, in recorded order per
// tool and input.
type toolReplay struct {
	mu      sync.Mutex
	results map[string][]toolResult
}

func toolKey(name string, input json.RawMessage) string {
	var b bytes.Buffer
	if json.Compact(&b, input) != nil {
		b.Reset()
		b.Write(input)
	}
	return name + "\x00" + b.String()
}

func (t *toolReplay) Execute(_ context.Context, c tool.Call) (tool.Result, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	key := toolKey(c.Tool.Name, c.Input)
	q := t.results[key]
	if len(q) == 0 {
		return tool.Result{}, fmt.Errorf("%w: no recorded result for tool %s with input %s", ErrNotRecorded, c.Tool.Name, c.Input)
	}
	t.results[key] = q[1:]
	r := q[0]
	switch {
	case r.fatal == "budget_exceeded":
		return tool.Result{}, fmt.Errorf("%w: %s", core.ErrBudgetExceeded, r.err)
	case r.fatal == "loop_detected", r.fatal == "paused":
		return tool.Result{}, fmt.Errorf("%w: %s", errLoopDetected, r.err)
	case r.err != "":
		return tool.Result{}, errors.New(r.err)
	}
	return tool.Result{Output: json.RawMessage(r.output), CostUnits: r.cost}, nil
}

// replayOrchestrator is a copy of o whose agents and tools answer from records.
func (o *Orchestrator) replayOrchestrator(models map[string]*model.Replayer, tools tool.Executor) (*Orchestrator, error) {
	replay := func(src *tool.Registry) (*tool.Registry, error) {
		reg := tool.NewRegistry()
		for _, def := range src.List() {
			if err := reg.Register(def, tools); err != nil {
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
	p, err := model.NewReplayer(nil) // says what models can do; chat takes the agent's own from models
	if err != nil {
		return nil, err
	}
	agents := make([]Agent, 0, len(o.Agents))
	for _, a := range o.Agents {
		a.Provider = p
		agents = append(agents, a)
	}
	c := NewOrchestrator(o.Store, reg, agents)
	c.Provider, c.Model, c.replayModels, c.replayTools = p, o.Model, models, tools
	c.Owner, c.Lease = o.Owner+"/replay/"+core.NewID(), o.Lease
	c.Workflows, c.MaxLimits, c.MaxHistoryMessages, c.Concurrency, c.Compaction = o.Workflows, o.MaxLimits, o.MaxHistoryMessages, o.Concurrency, o.Compaction
	c.Policy, c.TenantPolicies, c.TenantTools, c.skipApprovals = o.Policy, o.TenantPolicies, tenantTools, true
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

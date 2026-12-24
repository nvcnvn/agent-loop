package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/store"
)

// ErrInvalidAgent is returned for an agent definition the API cannot store.
var ErrInvalidAgent = errors.New("invalid agent")

var agentName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

// AgentInfo is an agent a tenant's runs may use: one of Orchestrator.Agents
// (Source "config"), or one the tenant put over the API (Source "api").
type AgentInfo struct {
	Agent
	Source  string `json:"source"`
	Version int    `json:"version,omitempty"`
}

// agentsFor returns the agents a tenant's runs use: Orchestrator.Agents and
// the tenant's own, which run on Orchestrator.Provider and
// Orchestrator.Model unless they name others.
func (o *Orchestrator) agentsFor(ctx context.Context, tenant core.TenantID) (map[string]Agent, error) {
	infos, err := o.ListAgents(ctx, tenant)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Agent, len(infos))
	for _, info := range infos {
		out[info.Name] = info.Agent
	}
	return out, nil
}

// reachable returns the agents the workflow of in can use, by name.
func reachable(in StartRunInput) map[string]Agent {
	reached := map[string]Agent{}
	var reach func(name string)
	reach = func(name string) {
		a, ok := in.agents[name]
		if _, seen := reached[name]; !ok || seen {
			return
		}
		reached[name] = a
		for _, child := range a.Children {
			reach(child)
		}
	}
	for _, stage := range in.Workflow.Stages {
		for _, step := range stage.Agents {
			reach(step.Name)
		}
	}
	return reached
}

// checkProviders refuses a run with an agent whose provider this process does not have, or not anymore.
func checkProviders(in StartRunInput) error {
	for name, a := range reachable(in) {
		if a.Provider == nil {
			return fmt.Errorf("agent %q: no provider %q", name, a.ProviderName)
		}
	}
	return nil
}

// storedAgents returns the agents a run started with, on the providers they
// have now, or the tenant's current ones for a run stored without them.
func (o *Orchestrator) storedAgents(ctx context.Context, run store.Run) (map[string]Agent, error) {
	if len(run.Agents) == 0 {
		return o.agentsFor(ctx, run.TenantID)
	}
	var agents map[string]Agent
	if err := json.Unmarshal(run.Agents, &agents); err != nil {
		return nil, fmt.Errorf("%w: stored agents: %w", errNotExecutable, err)
	}
	for name, a := range agents {
		if _, configured := o.Agents[name]; !configured {
			a.tenant = run.TenantID
		}
		a.Provider = o.providerOf(a)
		agents[name] = a
	}
	return agents, nil
}

// providerOf returns the provider this process has now for an agent stored without it.
func (o *Orchestrator) providerOf(a Agent) model.Provider {
	if o.replay != nil {
		return o.Provider
	}
	if a.ProviderName != "" {
		return o.Providers[a.ProviderName]
	}
	if configured, ok := o.Agents[a.Name]; ok && configured.ProviderName == "" && configured.Provider != nil {
		return configured.Provider
	}
	return o.Provider
}

// ListAgents lists the agents a tenant's runs may use, by name.
func (o *Orchestrator) ListAgents(ctx context.Context, tenant core.TenantID) ([]AgentInfo, error) {
	out := make([]AgentInfo, 0, len(o.Agents))
	for _, a := range o.Agents {
		if a.Provider == nil {
			a.Provider = o.providerOf(a)
		}
		out = append(out, AgentInfo{Agent: a, Source: "config"})
	}
	stored, err := o.Store.ListAgents(ctx, tenant)
	if err != nil {
		return nil, err
	}
	for _, d := range stored {
		var a Agent
		if err := json.Unmarshal(d.Definition, &a); err != nil {
			o.Log.WarnContext(ctx, "skipping a stored agent that does not decode", "tenant_id", tenant, "agent", d.Name, "err", err)
			continue
		}
		if _, global := o.Agents[d.Name]; global || o.Provider == nil {
			continue
		}
		a.Name, a.tenant = d.Name, tenant
		a.Provider = o.providerOf(a)
		if a.Model == "" {
			a.Model = o.Model
		}
		if a.MaxToolLoops == 0 {
			a.MaxToolLoops = defaultToolLoops
		}
		out = append(out, AgentInfo{Agent: a, Source: "api", Version: d.Version})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// checkModel refuses an agent on a named provider without a model, as the server's default model is on another.
func (a Agent) checkModel() error {
	if a.ProviderName != "" && a.Model == "" {
		return errors.New("an agent that names a provider needs a model")
	}
	return nil
}

// requestFields are the parts of a request that a provider fills from other fields than ChatRequest.Parameters.
var requestFields = []string{"model", "messages", "tools", "tool_choice", "stream", "stream_options", "response_format"}

func (a Agent) checkParameters() error {
	for name, v := range a.Parameters {
		raw, err := json.Marshal(v)
		if err == nil {
			err = json.Unmarshal(raw, &v) // a number may be of any type in Go
		}
		if err != nil {
			return fmt.Errorf("parameter %q: %w", name, err)
		}
		if slices.Contains(requestFields, name) {
			return fmt.Errorf("%q is not a parameter", name)
		}
		number, isNumber := v.(float64)
		ok, want := true, ""
		switch name {
		case "temperature", "top_p":
			ok, want = isNumber, "a number"
		case "max_tokens", "seed":
			ok, want = isNumber && number == math.Trunc(number), "a whole number"
		case "stop":
			_, isText := v.(string)
			list, isList := v.([]any)
			ok, want = isText || isList && !slices.ContainsFunc(list, func(s any) bool { _, isText := s.(string); return !isText }), "a text or a list of texts"
		}
		if !ok {
			return fmt.Errorf("parameter %q must be %s", name, want)
		}
	}
	return nil
}

// PutAgent creates or replaces a tenant's agent and returns its version. Its
// name may not be one of Orchestrator.Agents, and its tools and children must exist.
func (o *Orchestrator) PutAgent(ctx context.Context, tenant core.TenantID, a Agent) (int, error) {
	if o.Provider == nil {
		return 0, fmt.Errorf("%w: this server runs no agents defined over the API", ErrInvalidAgent)
	}
	if !agentName.MatchString(a.Name) {
		return 0, fmt.Errorf("%w: a name is 1 to 64 letters, digits, '_', '.' or '-'", ErrInvalidAgent)
	}
	if _, global := o.Agents[a.Name]; global {
		return 0, fmt.Errorf("%w: %s is a configured agent", core.ErrConflict, a.Name)
	}
	if a.Timeout < 0 || a.MaxToolLoops < 0 {
		return 0, fmt.Errorf("%w: timeout and max_tool_loops must not be negative", ErrInvalidAgent)
	}
	if _, ok := o.Providers[a.ProviderName]; !ok && a.ProviderName != "" {
		return 0, fmt.Errorf("%w: unknown provider %q", ErrInvalidAgent, a.ProviderName)
	}
	if err := a.checkModel(); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrInvalidAgent, err)
	}
	if err := a.checkParameters(); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrInvalidAgent, err)
	}
	for name := range a.Parameters {
		if !slices.Contains(model.Parameters, name) {
			return 0, fmt.Errorf("%w: unknown parameter %q; there are %s", ErrInvalidAgent, name, strings.Join(model.Parameters, ", "))
		}
	}
	for _, name := range a.Tools {
		if _, _, ok := o.registryFor(tenant, name); !ok {
			return 0, fmt.Errorf("%w: unknown tool %q", ErrInvalidAgent, name)
		}
	}
	agents, err := o.agentsFor(ctx, tenant)
	if err != nil {
		return 0, err
	}
	for _, child := range a.Children {
		if _, ok := agents[child]; !ok && child != a.Name {
			return 0, fmt.Errorf("%w: unknown child agent %q", ErrInvalidAgent, child)
		}
	}
	a.Provider = nil
	def, err := json.Marshal(a)
	if err != nil {
		return 0, err
	}
	return o.Store.PutAgent(ctx, store.AgentDefinition{TenantID: tenant, Name: a.Name, Definition: def})
}

// DeleteAgent removes a tenant's agent.
func (o *Orchestrator) DeleteAgent(ctx context.Context, tenant core.TenantID, name string) error {
	if _, global := o.Agents[name]; global {
		return fmt.Errorf("%w: %s is a configured agent", core.ErrConflict, name)
	}
	return o.Store.DeleteAgent(ctx, tenant, name)
}

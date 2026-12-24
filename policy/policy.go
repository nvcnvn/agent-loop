// Package policy provides budget, approval, tool-policy and loop-detection
// services used by the runtime to enforce safety constraints from §9 of the
// requirements.
package policy

import (
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/nvcnvn/agent-loop/core"
)

// ToolPolicy decides which tools agents may call and which calls need approval,
// by tool name or by side-effect level.
type ToolPolicy struct {
	Allowlist        []string `json:"allowlist,omitempty"` // empty == allow all
	Denylist         []string `json:"denylist,omitempty"`
	ApprovalRequired []string `json:"approval_required,omitempty"` // tool names requiring approval
	// DenySideEffects and ApproveSideEffects deny, or require approval for,
	// every tool with one of the listed side-effect levels.
	DenySideEffects    []core.SideEffectLevel `json:"deny_side_effects,omitempty"`
	ApproveSideEffects []core.SideEffectLevel `json:"approve_side_effects,omitempty"`
	// Budgets limits, per run, how much each named tool may be used.
	Budgets map[string]ToolBudget `json:"budgets,omitempty"`
	// Timeouts caps each call of the named tools, below their own timeout.
	Timeouts map[string]time.Duration `json:"timeouts,omitempty"`
}

// ToolBudget limits one tool's use in a run; zero fields are unlimited.
type ToolBudget struct {
	MaxCalls     int           `json:"max_calls,omitempty"`
	MaxTime      time.Duration `json:"max_time,omitempty"` // summed over its calls; each call gets what is left
	MaxCostUnits int64         `json:"max_cost_units,omitempty"`
}

// Validate checks every listed side-effect level is a known one and no budget is negative.
func (p ToolPolicy) Validate() error {
	for name, b := range p.Budgets {
		if b.MaxCalls < 0 || b.MaxTime < 0 || b.MaxCostUnits < 0 {
			return fmt.Errorf("tool policy: budget of %s must not be negative", name)
		}
	}
	for name, d := range p.Timeouts {
		if d <= 0 {
			return fmt.Errorf("tool policy: timeout of %s must be positive", name)
		}
	}
	for _, level := range slices.Concat(p.DenySideEffects, p.ApproveSideEffects) {
		switch level {
		case core.SideNone, core.SideReadExternal, core.SideWriteInternal, core.SideWriteExternal, core.SideDangerous:
		default:
			return fmt.Errorf("tool policy: unknown side effect %q", level)
		}
	}
	return nil
}

// Authorize decides whether agents may call t and whether each call needs approval.
func (p ToolPolicy) Authorize(t core.ToolDefinition) (allowed bool, requiresApproval bool, reason string) {
	for _, d := range p.Denylist {
		if d == t.Name {
			return false, false, "tool in denylist"
		}
	}
	if slices.Contains(p.DenySideEffects, t.SideEffect) {
		return false, false, "tool side effect " + string(t.SideEffect) + " denied by policy"
	}
	if len(p.Allowlist) > 0 {
		ok := false
		for _, a := range p.Allowlist {
			if a == t.Name {
				ok = true
				break
			}
		}
		if !ok {
			return false, false, "tool not in allowlist"
		}
	}
	if t.RequiresApproval {
		return true, true, "tool definition requires approval"
	}
	for _, n := range p.ApprovalRequired {
		if n == t.Name {
			return true, true, "tool requires approval per policy"
		}
	}
	if slices.Contains(p.ApproveSideEffects, t.SideEffect) {
		return true, true, "tool side effect " + string(t.SideEffect) + " requires approval per policy"
	}
	return true, false, ""
}

// AuthorizeAll applies every policy to t: each must allow it, and a call
// needs approval when any policy asks for it.
func AuthorizeAll(t core.ToolDefinition, policies ...ToolPolicy) (allowed bool, requiresApproval bool, reason string) {
	for _, p := range policies {
		ok, approve, why := p.Authorize(t)
		if !ok {
			return false, false, why
		}
		if approve && !requiresApproval {
			requiresApproval, reason = true, why
		}
	}
	return true, requiresApproval, reason
}

// BudgetManager tracks per-run usage against limits with reserve/commit/release.
type BudgetManager struct {
	mu     sync.Mutex
	usage  map[core.RunID]*core.Usage
	limits map[core.RunID]core.Limits
	tools  map[core.RunID]map[string]*toolUse
}

type toolUse struct {
	calls int
	time  time.Duration
	cost  int64
}

func NewBudgetManager() *BudgetManager {
	return &BudgetManager{
		usage:  map[core.RunID]*core.Usage{},
		limits: map[core.RunID]core.Limits{},
		tools:  map[core.RunID]map[string]*toolUse{},
	}
}

// ReserveTool counts a call of a tool in a run against budgets, refusing it
// with core.ErrBudgetExceeded when one is used up.
func (b *BudgetManager) ReserveTool(run core.RunID, name string, budgets ...ToolBudget) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	u := b.toolUse(run, name)
	for _, bud := range budgets {
		switch {
		case bud.MaxCalls > 0 && u.calls >= bud.MaxCalls:
			return fmt.Errorf("%w: tool %s may be called %d times in a run", core.ErrBudgetExceeded, name, bud.MaxCalls)
		case bud.MaxTime > 0 && u.time >= bud.MaxTime:
			return fmt.Errorf("%w: tool %s used its %s in this run", core.ErrBudgetExceeded, name, bud.MaxTime)
		case bud.MaxCostUnits > 0 && u.cost >= bud.MaxCostUnits:
			return fmt.Errorf("%w: tool %s used its %d cost units in this run", core.ErrBudgetExceeded, name, bud.MaxCostUnits)
		}
	}
	u.calls++
	return nil
}

// ReleaseTool gives back a reserved call that never ran.
func (b *BudgetManager) ReleaseTool(run core.RunID, name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if u := b.toolUse(run, name); u.calls > 0 {
		u.calls--
	}
}

// ToolTimeLeft returns how much of the tightest time budget a tool has left in
// a run, zero when none limits it, and whether one is used up.
func (b *BudgetManager) ToolTimeLeft(run core.RunID, name string, budgets ...ToolBudget) (left time.Duration, usedUp bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	u := b.toolUse(run, name)
	limited := false
	for _, bud := range budgets {
		if bud.MaxTime <= 0 {
			continue
		}
		if rest := bud.MaxTime - u.time; !limited || rest < left {
			left = rest
		}
		limited = true
	}
	return max(left, 0), limited && left <= 0
}

// CommitTool records the time a tool call's attempts took and what they cost.
func (b *BudgetManager) CommitTool(run core.RunID, name string, took time.Duration, cost int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	u := b.toolUse(run, name)
	u.time += took
	u.cost += max(cost, 0)
}

// RestoreTool counts what a tool used in earlier executions of the run.
func (b *BudgetManager) RestoreTool(run core.RunID, name string, calls int, took time.Duration, cost int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	u := b.toolUse(run, name)
	u.calls, u.time, u.cost = u.calls+calls, u.time+took, u.cost+cost
}

func (b *BudgetManager) toolUse(run core.RunID, name string) *toolUse {
	if b.tools[run] == nil {
		b.tools[run] = map[string]*toolUse{}
	}
	if b.tools[run][name] == nil {
		b.tools[run][name] = &toolUse{}
	}
	return b.tools[run][name]
}

// Init declares the limits for a run. Idempotent.
func (b *BudgetManager) Init(run core.RunID, limits core.Limits) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.usage[run]; !ok {
		b.usage[run] = &core.Usage{}
	}
	b.limits[run] = limits.Defaults()
}

// ReserveToolCall reserves capacity before scheduling a tool call.
func (b *BudgetManager) ReserveToolCall(run core.RunID) error {
	return b.Reserve(run, core.Usage{ToolCalls: 1})
}

// ReserveToolCalls reserves capacity before scheduling a tool-call group.
func (b *BudgetManager) ReserveToolCalls(run core.RunID, count int) error {
	if count <= 0 {
		return nil
	}
	return b.Reserve(run, core.Usage{ToolCalls: int64(count)})
}

// ReserveModelCall reserves capacity before invoking a model provider.
func (b *BudgetManager) ReserveModelCall(run core.RunID) error {
	return b.Reserve(run, core.Usage{ModelCalls: 1})
}

// ReserveSubAgent reserves capacity before spawning a sub-agent task.
func (b *BudgetManager) ReserveSubAgent(run core.RunID) error {
	return b.Reserve(run, core.Usage{SubAgents: 1})
}

// Reserve records usage before execution starts. If the reservation would
// exceed a limit, usage is left unchanged.
func (b *BudgetManager) Reserve(run core.RunID, used core.Usage) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	u := b.usage[run]
	if u == nil {
		u = &core.Usage{}
		b.usage[run] = u
	}
	next := *u
	next.Add(used)
	if err := checkLimits(next, b.limits[run]); err != nil {
		return err
	}
	*u = next
	return nil
}

// Release rolls back a reservation that did not start execution.
func (b *BudgetManager) Release(run core.RunID, used core.Usage) {
	b.mu.Lock()
	defer b.mu.Unlock()
	u := b.usage[run]
	if u == nil {
		return
	}
	u.PromptTokens = maxInt64(0, u.PromptTokens-used.PromptTokens)
	u.CompletionTokens = maxInt64(0, u.CompletionTokens-used.CompletionTokens)
	u.CachedTokens = maxInt64(0, u.CachedTokens-used.CachedTokens)
	u.TotalTokens = maxInt64(0, u.TotalTokens-used.TotalTokens)
	u.CostUnits = maxInt64(0, u.CostUnits-used.CostUnits)
	u.ModelCalls = maxInt64(0, u.ModelCalls-used.ModelCalls)
	u.ToolCalls = maxInt64(0, u.ToolCalls-used.ToolCalls)
	u.SubAgents = maxInt64(0, u.SubAgents-used.SubAgents)
	u.Runtime -= used.Runtime
	if u.Runtime < 0 {
		u.Runtime = 0
	}
}

// Commit records actual usage after a successful call.
func (b *BudgetManager) Commit(run core.RunID, used core.Usage) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	u := b.usage[run]
	if u == nil {
		u = &core.Usage{}
		b.usage[run] = u
	}
	u.Add(used)
	return checkLimits(*u, b.limits[run])
}

// Forget drops a finished run's usage and limits.
func (b *BudgetManager) Forget(run core.RunID) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.usage, run)
	delete(b.limits, run)
	delete(b.tools, run)
}

// Snapshot returns the current accumulated usage.
func (b *BudgetManager) Snapshot(run core.RunID) core.Usage {
	b.mu.Lock()
	defer b.mu.Unlock()
	if u := b.usage[run]; u != nil {
		return *u
	}
	return core.Usage{}
}

func checkLimits(u core.Usage, l core.Limits) error {
	if l.MaxToolCalls > 0 && u.ToolCalls > int64(l.MaxToolCalls) {
		return fmt.Errorf("%w: tool calls", core.ErrBudgetExceeded)
	}
	if l.MaxModelCalls > 0 && u.ModelCalls > int64(l.MaxModelCalls) {
		return fmt.Errorf("%w: model calls", core.ErrBudgetExceeded)
	}
	if l.MaxSubAgents > 0 && u.SubAgents > int64(l.MaxSubAgents) {
		return fmt.Errorf("%w: sub agents", core.ErrBudgetExceeded)
	}
	if l.MaxPromptTokens > 0 && u.PromptTokens > l.MaxPromptTokens {
		return fmt.Errorf("%w: prompt tokens", core.ErrBudgetExceeded)
	}
	if l.MaxCompletionTokens > 0 && u.CompletionTokens > l.MaxCompletionTokens {
		return fmt.Errorf("%w: completion tokens", core.ErrBudgetExceeded)
	}
	if l.MaxCostUnits > 0 && u.CostUnits > l.MaxCostUnits {
		return fmt.Errorf("%w: cost units", core.ErrBudgetExceeded)
	}
	return nil
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

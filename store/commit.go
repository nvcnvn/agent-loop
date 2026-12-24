package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/nvcnvn/agent-loop/core"
)

// ErrClaimLost is returned for a write of a process whose claim of the run another claim or a release ended.
var ErrClaimLost = errors.New("run is no longer claimed by this process")

// FirstToken is the token of the claim CreateRun makes for a run with an Owner.
const FirstToken int64 = 1

// Claim is a process's hold on a run. Every claim of a run has a higher Token
// than the one before it, so Commit can refuse the writes of an earlier one.
type Claim struct {
	TenantID core.TenantID
	RunID    core.RunID
	Token    int64
	// Stalls counts how often the run began running since it last got anywhere (see Change.Advances).
	Stalls int
}

// RunUpdate changes a run; zero fields leave it as it is.
type RunUpdate struct {
	// Status replaces the status and the failure reason: running sets StartedAt
	// when it is unset and counts a stall, and a terminal status sets EndedAt, which others clear.
	Status core.RunStatus
	Reason string
	Usage  *core.Usage
	Limits *core.Limits
	Output json.RawMessage
	// Release ends the claim. No process claims the run again before WakeAt,
	// unless one of its approvals is resolved or its cancellation is requested.
	Release bool
	WakeAt  time.Time
	// WhileOpen makes the change fail with core.ErrConflict once one of these
	// approvals is resolved or the cancellation of the run is requested.
	WhileOpen []core.ApprovalID
	// WhileUnfinished makes the change fail with core.ErrConflict once the run has ended.
	WhileUnfinished bool
}

// Never is a WakeAt that does not come.
var Never = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

// Worker is a process that asks for a run to execute.
type Worker struct {
	Owner string
	Lease time.Duration
	// Executing are the runs the process has now. Others in its name are left
	// from before it was restarted, and it may claim them at once.
	Executing []core.RunID
	// PerTenant and PerWorkflow cap how many runs of a tenant, and of a
	// tenant's workflow name, all processes execute together; zero means no cap.
	PerTenant, PerWorkflow int
}

// Change is everything one step of a run stores. IDs left empty are filled in.
type Change struct {
	TenantID core.TenantID
	// RunID is the run Run changes and Token guards; both may be empty for a
	// change that belongs to no run.
	RunID core.RunID
	// Token is the writer's claim of the run, and the change fails with
	// ErrClaimLost when it is no longer the latest. Zero is not checked: it is
	// for writers that do not execute the run.
	Token int64

	// Create is a new run, whose ID must be RunID.
	Create *Run
	// WhenIdle makes the change fail with core.ErrConflict while another run of
	// the created run's session is unfinished and not paused.
	WhenIdle bool
	Run      RunUpdate
	// Tasks are created or, when they exist, get this status, output and error.
	Tasks     []Task
	Messages  []MessageProjection
	Approvals []Approval
	// Answer resolves the open approval with this ID by its Status, ResolvedBy
	// and Resolution; the change fails with core.ErrConflict when it is not open.
	Answer    *Approval
	Artifacts []Artifact
	Events    []core.Event
}

// Advances reports whether the change stores the result of a model or tool
// call, or the run ends, waits or is handed over with it.
func (c Change) Advances() bool {
	for _, ev := range c.Events {
		if ev.Type == core.EvModelCompleted || ev.Type == core.EvToolCompleted {
			return true
		}
	}
	return c.Run.Release || c.Run.Status != "" && c.Run.Status != core.RunRunning
}

// Committer stores all of a change or, on any error, none of it.
type Committer interface {
	// Commit returns the change's events as stored.
	Commit(ctx context.Context, c Change) ([]core.Event, error)
}

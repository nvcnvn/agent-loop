// Package store defines persistence ports and provides an in-memory
// implementation suitable for tests, examples and single-process deployments.
//
// Subpackage pg implements the same interfaces on PostgreSQL; the runtime
// never references a concrete type.
package store

import (
	"context"
	"encoding/json"
	"time"

	"github.com/nvcnvn/agent-loop/core"
)

// Session is the stored shape of a session.
type Session struct {
	ID        core.SessionID   `json:"session_id"`
	TenantID  core.TenantID    `json:"tenant_id"`
	CreatedBy core.PrincipalID `json:"created_by"`
	Title     string           `json:"title"`
	Project   string           `json:"project,omitempty"` // optional label; memories can be scoped to it
	Status    string           `json:"status"`
	Metadata  map[string]any   `json:"metadata,omitempty"`
	CreatedAt time.Time        `json:"created_at"`
	UpdatedAt time.Time        `json:"updated_at"`
}

// Participant is a principal's membership of a session, as owner, member or viewer.
type Participant struct {
	TenantID    core.TenantID    `json:"tenant_id"`
	SessionID   core.SessionID   `json:"session_id"`
	PrincipalID core.PrincipalID `json:"principal_id"`
	Role        string           `json:"role"`
	JoinedAt    time.Time        `json:"joined_at"`
}

// AgentDefinition is an agent a tenant defined over the API, its definition
// the runtime's JSON for it; Version counts its puts.
type AgentDefinition struct {
	TenantID   core.TenantID   `json:"tenant_id"`
	Name       string          `json:"name"`
	Definition json.RawMessage `json:"definition"`
	Version    int             `json:"version"`
	UpdatedAt  time.Time       `json:"updated_at"`
}

// AgentStore keeps tenants' agent definitions.
type AgentStore interface {
	// PutAgent creates or replaces a definition and returns its new version.
	PutAgent(ctx context.Context, a AgentDefinition) (int, error)
	ListAgents(ctx context.Context, tenant core.TenantID) ([]AgentDefinition, error)
	DeleteAgent(ctx context.Context, tenant core.TenantID, name string) error
}

// Run is the stored shape of a run.
type Run struct {
	ID             core.RunID       `json:"run_id"`
	TenantID       core.TenantID    `json:"tenant_id"`
	SessionID      core.SessionID   `json:"session_id"`
	ParentRunID    core.RunID       `json:"parent_run_id,omitempty"`
	StartedBy      core.PrincipalID `json:"started_by,omitempty"`
	Status         core.RunStatus   `json:"status"`
	Limits         core.Limits      `json:"limits"`
	Usage          core.Usage       `json:"usage"`
	FailureReason  string           `json:"failure_reason,omitempty"`
	IdempotencyKey string           `json:"idempotency_key,omitempty"`
	// InTurn makes the run begin only when no other run of its session is going or was queued before it.
	InTurn    bool            `json:"in_turn,omitempty"`
	QueuedAt  time.Time       `json:"queued_at"`
	StartedAt time.Time       `json:"started_at"`
	EndedAt   time.Time       `json:"ended_at"`
	Workflow  json.RawMessage `json:"workflow,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	Output    json.RawMessage `json:"output,omitempty"`
	// Agents are the definitions, by name, of the agents the run started with.
	Agents json.RawMessage `json:"-"`
	// Owner is the process executing the run while LeaseUntil has not passed.
	// CreateRun sets both, as the run's first claim, and ClaimRun and Commit change them.
	Owner      string    `json:"-"`
	LeaseUntil time.Time `json:"-"`
	// CancelRequested asks the run's executor to cancel it.
	CancelRequested bool `json:"cancel_requested"`
}

// WorkflowName returns the name of the run's workflow, which policy.ConcurrencyLimits.PerWorkflow counts by.
func (r Run) WorkflowName() string {
	var wf struct{ Name string }
	_ = json.Unmarshal(r.Workflow, &wf)
	return wf.Name
}

// Active reports whether the run executes, or will without a person resuming it.
func (r Run) Active() bool { return !r.Status.Terminal() && r.Status != core.RunPaused }

// Task is the stored shape of a task.
type Task struct {
	ID           core.TaskID
	TenantID     core.TenantID
	RunID        core.RunID
	ParentTaskID core.TaskID
	AgentName    string
	Status       core.TaskStatus
	Depth        int
	Attempt      int
	Input        json.RawMessage
	Output       json.RawMessage
	Error        string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// MessageProjection is a chat-friendly projection of an event.
type MessageProjection struct {
	ID        string         `json:"message_id"`
	SessionID core.SessionID `json:"session_id"`
	RunID     core.RunID     `json:"run_id,omitempty"`
	EventID   core.EventID   `json:"event_id,omitempty"`
	// For is the run a person's message starts, answers a question of, or is read by.
	For        core.RunID      `json:"for_run_id,omitempty"`
	Role       string          `json:"role"`
	Visibility core.Visibility `json:"visibility"`
	Content    string          `json:"content"`
	CreatedAt  time.Time       `json:"created_at"`
}

// Approval is the stored shape of an approval request.
type Approval struct {
	ID         core.ApprovalID  `json:"approval_id"`
	TenantID   core.TenantID    `json:"tenant_id"`
	RunID      core.RunID       `json:"run_id,omitempty"`
	StepID     core.StepID      `json:"step_id,omitempty"`
	Reason     string           `json:"reason"`
	Status     string           `json:"status"` // requested|approved|rejected|expired|canceled
	Request    json.RawMessage  `json:"request,omitempty"`
	Resolution json.RawMessage  `json:"resolution,omitempty"`
	CreatedAt  time.Time        `json:"created_at"`
	ResolvedAt time.Time        `json:"resolved_at,omitzero"`
	ResolvedBy core.PrincipalID `json:"resolved_by,omitempty"`
	// ExpiresAt, when set, is the time after which only "expired" or
	// "canceled" can resolve the approval.
	ExpiresAt time.Time `json:"expires_at,omitzero"`
}

// ApprovalFilter selects a tenant's approvals in ID order, which is creation
// order. Empty fields select all; status "requested" leaves out approvals
// that have expired without being resolved.
type ApprovalFilter struct {
	RunID  core.RunID
	Status string
	After  core.ApprovalID // only approvals after this one
	Limit  int             // zero means no limit
	// Participant, when set, keeps the approvals of runs in sessions it participates in.
	Participant core.PrincipalID
}

// Artifact is the stored shape of an artifact: a run's input image, or an
// output a tool produced at StepID.
type Artifact struct {
	ID        string         `json:"artifact_id"`
	TenantID  core.TenantID  `json:"tenant_id"`
	SessionID core.SessionID `json:"session_id"`
	RunID     core.RunID     `json:"run_id,omitempty"`
	TaskID    core.TaskID    `json:"task_id,omitempty"`
	StepID    core.StepID    `json:"step_id,omitempty"`
	Producer  string         `json:"producer,omitempty"` // the tool that produced it
	Kind      string         `json:"kind"`
	Name      string         `json:"name"`
	Version   int            `json:"version"` // 1 + the latest version of the name in the session
	MimeType  string         `json:"mime_type"`
	Size      int64          `json:"size"`
	Content   []byte         `json:"-"`
	Metadata  map[string]any `json:"metadata,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
}

// EventStore appends events and reads them back in deterministic order.
//
// Implementations MUST allocate per-run and per-session sequence numbers
// atomically so that even concurrent appends produce a strict total order.
type EventStore interface {
	Append(ctx context.Context, events []core.Event) ([]core.Event, error)
	ListRunEvents(ctx context.Context, tenant core.TenantID, run core.RunID, afterSeq int64, limit int, types ...string) ([]core.Event, error)
	ListSessionEvents(ctx context.Context, tenant core.TenantID, session core.SessionID, afterSeq int64, limit int) ([]core.Event, error)
	Subscribe(ctx context.Context, run core.RunID, afterSeq int64) (<-chan core.Event, func())
}

// SessionStore manages sessions, their participants (the creator owns a session) and message projections.
type SessionStore interface {
	CreateSession(ctx context.Context, s Session) (core.SessionID, error)
	GetSession(ctx context.Context, tenant core.TenantID, id core.SessionID) (Session, error)
	// ListSessions lists the tenant's sessions, newest first, or only those
	// participant takes part in when it is set.
	ListSessions(ctx context.Context, tenant core.TenantID, participant core.PrincipalID) ([]Session, error)
	// PutParticipant adds a participant to a session of its tenant, or changes its role.
	PutParticipant(ctx context.Context, p Participant) error
	GetParticipant(ctx context.Context, tenant core.TenantID, session core.SessionID, principal core.PrincipalID) (Participant, error)
	ListParticipants(ctx context.Context, tenant core.TenantID, session core.SessionID) ([]Participant, error)
	RemoveParticipant(ctx context.Context, tenant core.TenantID, session core.SessionID, principal core.PrincipalID) error
	AddMessage(ctx context.Context, m MessageProjection) error
	ListMessages(ctx context.Context, tenant core.TenantID, id core.SessionID) ([]MessageProjection, error)
}

// RunStore manages run records.
type RunStore interface {
	CreateRun(ctx context.Context, r Run) (core.RunID, error)
	GetRun(ctx context.Context, tenant core.TenantID, id core.RunID) (Run, error)
	ListRuns(ctx context.Context, tenant core.TenantID, sessionID core.SessionID) ([]Run, error)
	// NextRun claims the run that w executes next: one that is unfinished, not
	// paused, and neither held by a live process nor waiting to be woken. Tenants
	// with fewer runs executing go first, then runs queued earlier. It returns
	// core.ErrNotFound when there is none.
	NextRun(ctx context.Context, w Worker) (Claim, error)
	// WaitingRuns counts the queued runs that no process holds and
	// that wait for no other run of their session.
	WaitingRuns(ctx context.Context) (int, error)
	// WatchRuns signals when a run may have become claimable, until stop is called.
	WatchRuns() (wake <-chan struct{}, stop func())
	// ClaimRun makes owner the run's executor for lease, measured by the
	// store's clock, unless a process holds it (core.ErrConflict).
	ClaimRun(ctx context.Context, tenant core.TenantID, id core.RunID, owner string, lease time.Duration) (Claim, error)
	// RenewClaim extends the claim by lease and reports whether the run's
	// cancellation was requested, or ErrClaimLost once it was claimed again or released.
	RenewClaim(ctx context.Context, id core.RunID, token int64, lease time.Duration) (cancelRequested bool, err error)
	// RequestCancel asks the run's owner to cancel it.
	RequestCancel(ctx context.Context, tenant core.TenantID, id core.RunID) error
	FindByIdempotency(ctx context.Context, tenant core.TenantID, key string) (Run, error)
}

// TaskStore manages task records.
type TaskStore interface {
	CreateTask(ctx context.Context, t Task) (core.TaskID, error)
	ListRunTasks(ctx context.Context, tenant core.TenantID, run core.RunID) ([]Task, error)
}

// ApprovalStore manages approvals. ResolveApproval returns core.ErrConflict
// for an approval that is already resolved or expired.
type ApprovalStore interface {
	CreateApproval(ctx context.Context, a Approval) (core.ApprovalID, error)
	GetApproval(ctx context.Context, tenant core.TenantID, id core.ApprovalID) (Approval, error)
	// ResolveApproval records by, empty for the runtime itself, as who resolved it.
	ResolveApproval(ctx context.Context, tenant core.TenantID, id core.ApprovalID, status string, by core.PrincipalID, resolution json.RawMessage) error
	WaitForApproval(ctx context.Context, id core.ApprovalID) (Approval, error)
	ListApprovals(ctx context.Context, tenant core.TenantID, f ApprovalFilter) ([]Approval, error)
	// CancelRunApprovals resolves the run's open approvals as "canceled".
	CancelRunApprovals(ctx context.Context, tenant core.TenantID, run core.RunID) error
}

// ArtifactStore stores produced artifacts.
type ArtifactStore interface {
	PutArtifact(ctx context.Context, a Artifact) (string, error)
	GetArtifact(ctx context.Context, tenant core.TenantID, id string) (Artifact, error)
	ListRunArtifacts(ctx context.Context, tenant core.TenantID, run core.RunID) ([]Artifact, error)
	// ListArtifactVersions lists the versions of a name in a session, oldest first, maybe without their content.
	ListArtifactVersions(ctx context.Context, tenant core.TenantID, session core.SessionID, name string) ([]Artifact, error)
}

// Store is the aggregate persistence interface used by runtime and api.
// Both MemStore (in this package) and the PostgreSQL driver (subpackage pg)
// satisfy it.
type Store interface {
	// Ping reports whether the backing database is reachable.
	Ping(ctx context.Context) error
	Committer
	EventStore
	SessionStore
	RunStore
	TaskStore
	ApprovalStore
	ArtifactStore
	MemoryStore
	AgentStore
	RetentionStore
}

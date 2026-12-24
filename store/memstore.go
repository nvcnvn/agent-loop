package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/nvcnvn/agent-loop/core"
)

// MemStore aggregates an in-memory implementation of every store interface.
type MemStore struct {
	mu sync.RWMutex

	sessions  map[core.SessionID]Session
	members   map[core.SessionID]map[core.PrincipalID]Participant
	agents    map[core.TenantID]map[string]AgentDefinition
	runs      map[core.RunID]Run
	claims    map[core.RunID]memClaim
	runByIdem map[string]core.RunID
	tasks     map[core.TaskID]Task
	messages  map[core.SessionID][]MessageProjection
	approvals map[core.ApprovalID]*approvalEntry
	artifacts map[string]Artifact
	memories  []Memory

	events     []core.Event
	runSeq     map[core.RunID]int64
	sessionSeq map[core.SessionID]int64
	subsByRun  map[core.RunID]map[int]chan core.Event
	nextSubID  int
	watchers   map[chan struct{}]struct{}
}

type approvalEntry struct {
	approval Approval
	done     chan struct{}
}

// NewMemStore returns a fully wired in-memory implementation.
func NewMemStore() *MemStore {
	return &MemStore{
		sessions:   map[core.SessionID]Session{},
		members:    map[core.SessionID]map[core.PrincipalID]Participant{},
		agents:     map[core.TenantID]map[string]AgentDefinition{},
		runs:       map[core.RunID]Run{},
		claims:     map[core.RunID]memClaim{},
		runByIdem:  map[string]core.RunID{},
		tasks:      map[core.TaskID]Task{},
		messages:   map[core.SessionID][]MessageProjection{},
		approvals:  map[core.ApprovalID]*approvalEntry{},
		artifacts:  map[string]Artifact{},
		runSeq:     map[core.RunID]int64{},
		sessionSeq: map[core.SessionID]int64{},
		subsByRun:  map[core.RunID]map[int]chan core.Event{},
		watchers:   map[chan struct{}]struct{}{},
	}
}

// Ping always succeeds; there is no database to reach.
func (m *MemStore) Ping(context.Context) error { return nil }

func (m *MemStore) CreateSession(_ context.Context, s Session) (core.SessionID, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.ID == "" {
		s.ID = core.SessionID(core.NewID())
	}
	if s.CreatedAt.IsZero() {
		s.CreatedAt = time.Now().UTC()
	}
	s.UpdatedAt = s.CreatedAt
	if s.Status == "" {
		s.Status = "active"
	}
	m.sessions[s.ID] = s
	m.members[s.ID] = map[core.PrincipalID]Participant{}
	if s.CreatedBy != "" {
		m.members[s.ID][s.CreatedBy] = Participant{TenantID: s.TenantID, SessionID: s.ID, PrincipalID: s.CreatedBy, Role: "owner", JoinedAt: s.CreatedAt}
	}
	return s.ID, nil
}

func (m *MemStore) GetSession(_ context.Context, tenant core.TenantID, id core.SessionID) (Session, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.sessions[id]
	if !ok || s.TenantID != tenant {
		return Session{}, core.ErrNotFound
	}
	return s, nil
}

func (m *MemStore) ListSessions(_ context.Context, tenant core.TenantID, participant core.PrincipalID) ([]Session, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []Session{}
	for _, s := range m.sessions {
		if _, member := m.members[s.ID][participant]; s.TenantID == tenant && (participant == "" || member) {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (m *MemStore) PutParticipant(_ context.Context, p Participant) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.sessions[p.SessionID]; !ok || s.TenantID != p.TenantID {
		return core.ErrNotFound
	}
	if p.Role != "owner" && p.Role != "member" && p.Role != "viewer" {
		return fmt.Errorf("participant role %q is not owner, member or viewer", p.Role)
	}
	p.JoinedAt = time.Now().UTC()
	if old, ok := m.members[p.SessionID][p.PrincipalID]; ok {
		p.JoinedAt = old.JoinedAt
	}
	m.members[p.SessionID][p.PrincipalID] = p
	return nil
}

func (m *MemStore) GetParticipant(_ context.Context, tenant core.TenantID, session core.SessionID, principal core.PrincipalID) (Participant, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.members[session][principal]
	if !ok || p.TenantID != tenant {
		return Participant{}, core.ErrNotFound
	}
	return p, nil
}

func (m *MemStore) ListParticipants(_ context.Context, tenant core.TenantID, session core.SessionID) ([]Participant, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if s, ok := m.sessions[session]; !ok || s.TenantID != tenant {
		return nil, core.ErrNotFound
	}
	out := make([]Participant, 0, len(m.members[session]))
	for _, p := range m.members[session] {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].JoinedAt.Before(out[j].JoinedAt) || out[i].JoinedAt.Equal(out[j].JoinedAt) && out[i].PrincipalID < out[j].PrincipalID
	})
	return out, nil
}

func (m *MemStore) RemoveParticipant(_ context.Context, tenant core.TenantID, session core.SessionID, principal core.PrincipalID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p, ok := m.members[session][principal]; !ok || p.TenantID != tenant {
		return core.ErrNotFound
	}
	delete(m.members[session], principal)
	return nil
}

func (m *MemStore) PutAgent(_ context.Context, a AgentDefinition) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.agents[a.TenantID] == nil {
		m.agents[a.TenantID] = map[string]AgentDefinition{}
	}
	a.Version = m.agents[a.TenantID][a.Name].Version + 1
	a.UpdatedAt = time.Now().UTC()
	m.agents[a.TenantID][a.Name] = a
	return a.Version, nil
}

func (m *MemStore) ListAgents(_ context.Context, tenant core.TenantID) ([]AgentDefinition, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]AgentDefinition, 0, len(m.agents[tenant]))
	for _, a := range m.agents[tenant] {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (m *MemStore) DeleteAgent(_ context.Context, tenant core.TenantID, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.agents[tenant][name]; !ok {
		return core.ErrNotFound
	}
	delete(m.agents[tenant], name)
	return nil
}

func (m *MemStore) ListMessages(_ context.Context, tenant core.TenantID, id core.SessionID) ([]MessageProjection, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.sessions[id]
	if !ok || s.TenantID != tenant {
		return nil, core.ErrNotFound
	}
	out := make([]MessageProjection, len(m.messages[id]))
	copy(out, m.messages[id])
	return out, nil
}

func (m *MemStore) GetRun(_ context.Context, tenant core.TenantID, id core.RunID) (Run, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	r, ok := m.runs[id]
	if !ok || r.TenantID != tenant {
		return Run{}, core.ErrNotFound
	}
	return r, nil
}

func (m *MemStore) RequestCancel(_ context.Context, tenant core.TenantID, id core.RunID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.runs[id]
	if !ok || r.TenantID != tenant {
		return core.ErrNotFound
	}
	r.CancelRequested = true
	m.runs[id] = r
	m.wake(id)
	return nil
}

func (m *MemStore) ListRuns(_ context.Context, tenant core.TenantID, sessionID core.SessionID) ([]Run, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []Run{}
	for _, r := range m.runs {
		if r.TenantID == tenant && r.SessionID == sessionID {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].QueuedAt.Before(out[j].QueuedAt) })
	return out, nil
}

func (m *MemStore) FindByIdempotency(_ context.Context, tenant core.TenantID, key string) (Run, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	id, ok := m.runByIdem[string(tenant)+"|"+key]
	if !ok {
		return Run{}, core.ErrNotFound
	}
	return m.runs[id], nil
}

func (m *MemStore) ListRunTasks(_ context.Context, tenant core.TenantID, run core.RunID) ([]Task, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []Task{}
	for _, t := range m.tasks {
		if t.TenantID == tenant && t.RunID == run {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (m *MemStore) GetApproval(_ context.Context, tenant core.TenantID, id core.ApprovalID) (Approval, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	e, ok := m.approvals[id]
	if !ok || e.approval.TenantID != tenant {
		return Approval{}, core.ErrNotFound
	}
	return e.approval, nil
}

func (m *MemStore) ResolveApproval(_ context.Context, tenant core.TenantID, id core.ApprovalID, status string, by core.PrincipalID, resolution json.RawMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := Approval{ID: id, Status: status, ResolvedBy: by, Resolution: resolution}
	if err := m.resolvable(tenant, a); err != nil {
		return err
	}
	m.resolve(a)
	return nil
}

func (m *MemStore) resolvable(tenant core.TenantID, a Approval) error {
	e, ok := m.approvals[a.ID]
	if !ok || e.approval.TenantID != tenant {
		return core.ErrNotFound
	}
	expired := !e.approval.ExpiresAt.IsZero() && !time.Now().Before(e.approval.ExpiresAt)
	if e.approval.Status != "requested" || (expired && a.Status != "expired" && a.Status != "canceled") {
		return core.ErrConflict
	}
	return nil
}

func (m *MemStore) resolve(a Approval) {
	e := m.approvals[a.ID]
	e.approval.Status, e.approval.Resolution = a.Status, a.Resolution
	e.approval.ResolvedBy, e.approval.ResolvedAt = a.ResolvedBy, time.Now().UTC()
	close(e.done)
	m.wake(e.approval.RunID)
}

func (m *MemStore) CancelRunApprovals(_ context.Context, tenant core.TenantID, run core.RunID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.approvals {
		if e.approval.TenantID == tenant && e.approval.RunID == run && e.approval.Status == "requested" {
			e.approval.Status = "canceled"
			e.approval.ResolvedAt = time.Now().UTC()
			close(e.done)
		}
	}
	return nil
}

func (m *MemStore) ListApprovals(_ context.Context, tenant core.TenantID, f ApprovalFilter) ([]Approval, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	now := time.Now()
	out := []Approval{}
	for _, e := range m.approvals {
		a := e.approval
		if a.TenantID != tenant || f.RunID != "" && a.RunID != f.RunID || f.Status != "" && a.Status != f.Status || a.ID <= f.After {
			continue
		}
		if _, member := m.members[m.runs[a.RunID].SessionID][f.Participant]; f.Participant != "" && !member {
			continue
		}
		if f.Status == "requested" && !a.ExpiresAt.IsZero() && !now.Before(a.ExpiresAt) {
			continue
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}

func (m *MemStore) WaitForApproval(ctx context.Context, id core.ApprovalID) (Approval, error) {
	m.mu.RLock()
	e, ok := m.approvals[id]
	m.mu.RUnlock()
	if !ok {
		return Approval{}, core.ErrNotFound
	}
	select {
	case <-ctx.Done():
		return Approval{}, ctx.Err()
	case <-e.done:
		m.mu.RLock()
		defer m.mu.RUnlock()
		return e.approval, nil
	}
}

func (m *MemStore) GetArtifact(_ context.Context, tenant core.TenantID, id string) (Artifact, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	a, ok := m.artifacts[id]
	if !ok || a.TenantID != tenant {
		return Artifact{}, core.ErrNotFound
	}
	return a, nil
}

func (m *MemStore) ListRunArtifacts(_ context.Context, tenant core.TenantID, run core.RunID) ([]Artifact, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []Artifact{}
	for _, a := range m.artifacts {
		if a.TenantID == tenant && a.RunID == run {
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.Before(out[j].CreatedAt) || out[i].CreatedAt.Equal(out[j].CreatedAt) && out[i].ID < out[j].ID
	})
	return out, nil
}

func (m *MemStore) ListArtifactVersions(_ context.Context, tenant core.TenantID, session core.SessionID, name string) ([]Artifact, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []Artifact{}
	for _, a := range m.artifacts {
		if a.TenantID == tenant && a.SessionID == session && a.Name == name {
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	return out, nil
}

func (m *MemStore) ListRunEvents(_ context.Context, tenant core.TenantID, run core.RunID, afterSeq int64, limit int, types ...string) ([]core.Event, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []core.Event{}
	for _, ev := range m.events {
		if ev.RunID == run && ev.TenantID == tenant && ev.Sequence > afterSeq && (len(types) == 0 || slices.Contains(types, ev.Type)) {
			out = append(out, ev)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (m *MemStore) ListSessionEvents(_ context.Context, tenant core.TenantID, session core.SessionID, afterSeq int64, limit int) ([]core.Event, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []core.Event{}
	for _, ev := range m.events {
		if ev.SessionID == session && ev.TenantID == tenant && ev.SessionSequence > afterSeq {
			out = append(out, ev)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

// Subscribe streams new events for a run. The returned cancel func detaches
// the subscription. The channel is buffered; on overflow events are dropped
// and the client must catch up with ListRunEvents using Last-Event-ID.
func (m *MemStore) Subscribe(_ context.Context, run core.RunID, afterSeq int64) (<-chan core.Event, func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := m.nextSubID
	m.nextSubID++
	var backlog []core.Event
	for _, ev := range m.events {
		if ev.RunID == run && ev.Sequence > afterSeq {
			backlog = append(backlog, ev)
		}
	}
	ch := make(chan core.Event, len(backlog)+256)
	for _, ev := range backlog {
		ch <- ev
	}
	if m.subsByRun[run] == nil {
		m.subsByRun[run] = map[int]chan core.Event{}
	}
	m.subsByRun[run][id] = ch
	cancel := func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if subs, ok := m.subsByRun[run]; ok {
			if c, ok := subs[id]; ok {
				delete(subs, id)
				close(c)
			}
		}
	}
	return ch, cancel
}

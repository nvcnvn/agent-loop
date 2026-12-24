package store

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/nvcnvn/agent-loop/core"
)

func (m *MemStore) Commit(ctx context.Context, c Change) ([]core.Event, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkChange(c); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if c.Create != nil {
		m.createRun(*c.Create, now)
	}
	if c.RunID != "" {
		m.updateRun(c, now)
	}
	for _, t := range c.Tasks {
		m.putTask(t, now)
	}
	for _, msg := range c.Messages {
		msg.ID, msg.CreatedAt = cmp.Or(msg.ID, core.NewID()), orNow(msg.CreatedAt, now)
		m.messages[msg.SessionID] = append(m.messages[msg.SessionID], msg)
	}
	for _, a := range c.Approvals {
		a.ID, a.CreatedAt, a.Status = cmp.Or(a.ID, core.ApprovalID(core.NewID())), orNow(a.CreatedAt, now), cmp.Or(a.Status, "requested")
		m.approvals[a.ID] = &approvalEntry{approval: a, done: make(chan struct{})}
	}
	if a := c.Answer; a != nil {
		m.resolve(*a)
	}
	for _, a := range c.Artifacts {
		m.putArtifact(a, now)
	}
	out := make([]core.Event, len(c.Events))
	for i, ev := range c.Events {
		out[i] = m.appendEvent(ev, now)
	}
	return out, nil
}

// checkChange finds what makes c fail before any of it is applied.
func (m *MemStore) checkChange(c Change) error {
	if r := c.Create; r != nil {
		if r.ID != c.RunID || c.RunID == "" {
			return fmt.Errorf("change of run %q creates run %q", c.RunID, r.ID)
		}
		if _, taken := m.runByIdem[idemKey(*r)]; r.IdempotencyKey != "" && taken {
			return fmt.Errorf("idempotency key %q: %w", r.IdempotencyKey, core.ErrConflict)
		}
		for _, other := range m.runs {
			if c.WhenIdle && other.SessionID == r.SessionID && other.Active() {
				return fmt.Errorf("run %s of the session is %s: %w", other.ID, other.Status, core.ErrConflict)
			}
		}
	} else if c.RunID != "" {
		if r, ok := m.runs[c.RunID]; !ok || r.TenantID != c.TenantID {
			return core.ErrNotFound
		} else if c.Run.WhileUnfinished && r.Status.Terminal() {
			return fmt.Errorf("run %s is %s: %w", c.RunID, r.Status, core.ErrConflict)
		}
	}
	token := m.claims[c.RunID].Token
	if c.Create != nil && c.Create.Owner != "" {
		token = FirstToken
	}
	if c.Token != 0 && c.Token != token {
		return fmt.Errorf("run %s: %w", c.RunID, ErrClaimLost)
	}
	if len(c.Run.WhileOpen) > 0 && m.runs[c.RunID].CancelRequested {
		return fmt.Errorf("run %s is to be canceled: %w", c.RunID, core.ErrConflict)
	}
	for _, id := range c.Run.WhileOpen {
		if a, ok := m.approvals[id]; !ok || a.approval.Status != "requested" {
			return fmt.Errorf("approval %s is resolved: %w", id, core.ErrConflict)
		}
	}
	if a := c.Answer; a != nil {
		if err := m.resolvable(c.TenantID, *a); err != nil {
			return err
		}
	}
	for _, t := range c.Tasks {
		if cur, ok := m.tasks[t.ID]; ok && cur.TenantID != t.TenantID {
			return core.ErrNotFound
		}
	}
	return nil
}

func (m *MemStore) createRun(r Run, now time.Time) {
	r.QueuedAt, r.Status = orNow(r.QueuedAt, now), cmp.Or(r.Status, core.RunQueued)
	if r.Owner != "" {
		m.claims[r.ID] = memClaim{Claim: Claim{Token: FirstToken}}
	}
	m.runs[r.ID] = r
	if r.IdempotencyKey != "" {
		m.runByIdem[idemKey(r)] = r.ID
	}
}

func (m *MemStore) updateRun(c Change, now time.Time) {
	r, u := m.runs[c.RunID], c.Run
	if u.Status != "" {
		r.Status, r.FailureReason, r.EndedAt = u.Status, u.Reason, time.Time{}
		if u.Status == core.RunRunning {
			r.StartedAt = orNow(r.StartedAt, now)
		}
		if u.Status.Terminal() {
			r.EndedAt = now
		}
	}
	if u.Usage != nil {
		r.Usage = *u.Usage
	}
	if u.Limits != nil {
		r.Limits = *u.Limits
	}
	if u.Output != nil {
		r.Output = u.Output
	}
	claim := m.claims[c.RunID]
	if u.Release {
		r.Owner, r.LeaseUntil = "", time.Time{}
		claim.Token++
		claim.wakeAt = u.WakeAt
	}
	if c.Advances() {
		claim.Stalls = 0
	} else if u.Status == core.RunRunning {
		claim.Stalls++
	}
	m.claims[c.RunID], m.runs[c.RunID] = claim, r
	if r.Owner == "" {
		m.signal()
	}
}

func (m *MemStore) putTask(t Task, now time.Time) {
	t.ID = cmp.Or(t.ID, core.TaskID(core.NewID()))
	if cur, ok := m.tasks[t.ID]; ok {
		cur.Status, cur.Output, cur.Error, cur.UpdatedAt = t.Status, t.Output, t.Error, now
		t = cur
	} else {
		t.CreatedAt = orNow(t.CreatedAt, now)
		t.UpdatedAt, t.Status, t.Attempt = t.CreatedAt, cmp.Or(t.Status, core.TaskPending), cmp.Or(t.Attempt, 1)
	}
	m.tasks[t.ID] = t
}

func (m *MemStore) putArtifact(a Artifact, now time.Time) {
	a.ID, a.CreatedAt, a.MimeType = cmp.Or(a.ID, core.NewID()), orNow(a.CreatedAt, now), cmp.Or(a.MimeType, "application/octet-stream")
	a.Size, a.Version = int64(len(a.Content)), 1
	for _, other := range m.artifacts {
		if other.TenantID == a.TenantID && other.SessionID == a.SessionID && other.Name == a.Name {
			a.Version = max(a.Version, other.Version+1)
		}
	}
	m.artifacts[a.ID] = a
}

// appendEvent assigns the event its sequence numbers and sends it to subscribers.
func (m *MemStore) appendEvent(ev core.Event, now time.Time) core.Event {
	ev.ID, ev.OccurredAt, ev.RecordedAt = cmp.Or(ev.ID, core.EventID(core.NewID())), orNow(ev.OccurredAt, now), now
	ev.CorrelationID = cmp.Or(ev.CorrelationID, core.NewID())
	if ev.RunID != "" {
		m.runSeq[ev.RunID]++
		ev.Sequence = m.runSeq[ev.RunID]
	}
	if ev.SessionID != "" {
		m.sessionSeq[ev.SessionID]++
		ev.SessionSequence = m.sessionSeq[ev.SessionID]
	}
	m.events = append(m.events, ev)
	// Sending under the lock keeps delivery in sequence order and stops
	// cancel from closing a channel mid-send. A full channel drops the
	// event; clients reconnect with Last-Event-ID to recover from history.
	for _, ch := range m.subsByRun[ev.RunID] {
		select {
		case ch <- ev:
		default:
		}
	}
	return ev
}

// Append assigns sequence numbers atomically and fans out to subscribers.
func (m *MemStore) Append(ctx context.Context, events []core.Event) ([]core.Event, error) {
	return m.Commit(ctx, Change{Events: slices.Clone(events)})
}

func (m *MemStore) AddMessage(ctx context.Context, msg MessageProjection) error {
	_, err := m.Commit(ctx, Change{Messages: []MessageProjection{msg}})
	return err
}

func (m *MemStore) CreateRun(ctx context.Context, r Run) (core.RunID, error) {
	r.ID = cmp.Or(r.ID, core.RunID(core.NewID()))
	if _, err := m.Commit(ctx, Change{TenantID: r.TenantID, RunID: r.ID, Create: &r}); err != nil {
		if existing, ferr := m.FindByIdempotency(ctx, r.TenantID, r.IdempotencyKey); ferr == nil {
			return existing.ID, err
		}
		return "", err
	}
	return r.ID, nil
}

func (m *MemStore) CreateTask(ctx context.Context, t Task) (core.TaskID, error) {
	t.ID = cmp.Or(t.ID, core.TaskID(core.NewID()))
	_, err := m.Commit(ctx, Change{Tasks: []Task{t}})
	return t.ID, err
}

func (m *MemStore) CreateApproval(ctx context.Context, a Approval) (core.ApprovalID, error) {
	a.ID = cmp.Or(a.ID, core.ApprovalID(core.NewID()))
	_, err := m.Commit(ctx, Change{Approvals: []Approval{a}})
	return a.ID, err
}

func (m *MemStore) PutArtifact(ctx context.Context, a Artifact) (string, error) {
	a.ID = cmp.Or(a.ID, core.NewID())
	_, err := m.Commit(ctx, Change{Artifacts: []Artifact{a}})
	return a.ID, err
}

func idemKey(r Run) string { return string(r.TenantID) + "|" + r.IdempotencyKey }

func orNow(t, now time.Time) time.Time {
	if t.IsZero() {
		return now
	}
	return t
}

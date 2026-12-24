package store

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/nvcnvn/agent-loop/core"
)

type memClaim struct {
	Claim
	wakeAt time.Time
}

func (m *MemStore) ClaimRun(_ context.Context, tenant core.TenantID, id core.RunID, owner string, lease time.Duration) (Claim, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.runs[id]
	if !ok || r.TenantID != tenant {
		return Claim{}, core.ErrNotFound
	}
	if r.Owner != "" && time.Now().Before(r.LeaseUntil) {
		return Claim{}, fmt.Errorf("run %s is held by %s: %w", id, r.Owner, core.ErrConflict)
	}
	return m.claim(r, owner, lease), nil
}

func (m *MemStore) claim(r Run, owner string, lease time.Duration) Claim {
	c := m.claims[r.ID]
	c.TenantID, c.RunID, c.wakeAt = r.TenantID, r.ID, time.Time{}
	c.Token++
	r.Owner, r.LeaseUntil = owner, time.Now().Add(lease)
	m.runs[r.ID], m.claims[r.ID] = r, c
	return c.Claim
}

func (m *MemStore) RenewClaim(_ context.Context, id core.RunID, token int64, lease time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.runs[id]
	if !ok || m.claims[id].Token != token {
		return false, fmt.Errorf("run %s: %w", id, ErrClaimLost)
	}
	r.LeaseUntil = time.Now().Add(lease)
	m.runs[id] = r
	return r.CancelRequested, nil
}

func (m *MemStore) NextRun(_ context.Context, w Worker) (Claim, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	type workflow struct {
		tenant core.TenantID
		name   string
	}
	tenants, workflows := map[core.TenantID]int{}, map[workflow]int{}
	of := func(r Run) workflow { return workflow{r.TenantID, r.WorkflowName()} }
	var free []Run
	for _, r := range m.runs {
		left := r.Owner == w.Owner && !slices.Contains(w.Executing, r.ID)
		switch {
		case r.Status.Terminal():
		case r.Owner != "" && now.Before(r.LeaseUntil) && !left:
			tenants[r.TenantID]++
			workflows[of(r)]++
		case r.Status != core.RunPaused && !now.Before(m.claims[r.ID].wakeAt) && !slices.Contains(w.Executing, r.ID):
			free = append(free, r)
		}
	}
	free = slices.DeleteFunc(free, func(r Run) bool {
		wf := of(r)
		return m.waitsForTurn(r) || w.PerTenant > 0 && tenants[r.TenantID] >= w.PerTenant || w.PerWorkflow > 0 && wf.name != "" && workflows[wf] >= w.PerWorkflow
	})
	if len(free) == 0 {
		return Claim{}, core.ErrNotFound
	}
	return m.claim(slices.MinFunc(free, func(a, b Run) int {
		if d := tenants[a.TenantID] - tenants[b.TenantID]; d != 0 {
			return d
		}
		return a.QueuedAt.Compare(b.QueuedAt)
	}), w.Owner, w.Lease), nil
}

// waitsForTurn reports whether r is InTurn and another run of its session comes first.
func (m *MemStore) waitsForTurn(r Run) bool {
	if !r.InTurn || r.Status != core.RunQueued {
		return false
	}
	for _, other := range m.runs {
		earlier := cmp.Or(other.QueuedAt.Compare(r.QueuedAt), cmp.Compare(other.ID, r.ID)) < 0
		if other.SessionID == r.SessionID && other.ID != r.ID && other.Active() && (earlier || other.Status != core.RunQueued || other.Owner != "" && time.Now().Before(other.LeaseUntil)) {
			return true
		}
	}
	return false
}

func (m *MemStore) WaitingRuns(context.Context) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	n := 0
	for _, r := range m.runs {
		if r.Status == core.RunQueued && r.Owner == "" && !m.waitsForTurn(r) {
			n++
		}
	}
	return n, nil
}

func (m *MemStore) WatchRuns() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.watchers[ch] = struct{}{}
	return ch, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.watchers, ch)
	}
}

// wake makes a run that no process holds claimable now.
func (m *MemStore) wake(id core.RunID) {
	c := m.claims[id]
	c.wakeAt = time.Time{}
	if _, ok := m.runs[id]; ok {
		m.claims[id] = c
		m.signal()
	}
}

func (m *MemStore) signal() {
	for ch := range m.watchers {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

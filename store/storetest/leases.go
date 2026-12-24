package storetest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/store"
)

func newSession(t *testing.T, s store.Store) core.SessionID {
	t.Helper()
	sid, err := s.CreateSession(context.Background(), store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	if err != nil {
		t.Fatal(err)
	}
	return sid
}

func expire(t *testing.T, s store.Store, run core.RunID, c store.Claim) {
	t.Helper()
	if _, err := s.RenewClaim(context.Background(), run, c.Token, -time.Second); err != nil {
		t.Fatal(err)
	}
}

// Leases checks a RunStore lets one owner at a time hold a run, until its
// lease passes or it releases the run, and carries cancellation requests.
func Leases(t *testing.T, s store.Store) {
	t.Helper()
	ctx := context.Background()
	sid := newSession(t, s)
	run, err := s.CreateRun(ctx, store.Run{TenantID: core.DefaultTenant, SessionID: sid})
	if err != nil {
		t.Fatal(err)
	}
	created, err := s.CreateRun(ctx, store.Run{TenantID: core.DefaultTenant, SessionID: sid, Owner: "a", LeaseUntil: time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimRun(ctx, core.DefaultTenant, created, "b", time.Minute); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("b claimed a run a created leased: %v", err)
	}
	if _, err := s.RenewClaim(ctx, created, store.FirstToken, time.Minute); err != nil {
		t.Fatalf("a's creation is not its first claim: %v", err)
	}
	a, err := s.ClaimRun(ctx, core.DefaultTenant, run, "a", time.Minute)
	if err != nil || a.Stalls != 0 {
		t.Fatalf("claim of a free run: %+v %v", a, err)
	}
	if _, err := s.ClaimRun(ctx, core.DefaultTenant, run, "b", time.Minute); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("b claimed a's run: %v", err)
	}
	if _, err := s.ClaimRun(ctx, core.TenantID(core.NewID()), run, "b", time.Minute); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("another tenant's claim: %v", err)
	}
	if _, err := s.RenewClaim(ctx, run, a.Token+1, time.Minute); !errors.Is(err, store.ErrClaimLost) {
		t.Fatalf("renewal with a token nobody was given: %v", err)
	}
	if stored, _ := s.GetRun(ctx, core.DefaultTenant, run); stored.Owner != "a" || stored.LeaseUntil.IsZero() {
		t.Fatalf("stored lease: %+v", stored)
	}
	if err := s.RequestCancel(ctx, core.DefaultTenant, run); err != nil {
		t.Fatal(err)
	}
	if cancel, err := s.RenewClaim(ctx, run, a.Token, time.Minute); err != nil || !cancel {
		t.Fatalf("a's renewal after a cancel request: %v %v", cancel, err)
	}
	if _, err := s.Commit(ctx, store.Change{TenantID: core.DefaultTenant, RunID: run, Token: a.Token, Run: store.RunUpdate{Release: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RenewClaim(ctx, run, a.Token, time.Minute); !errors.Is(err, store.ErrClaimLost) {
		t.Fatalf("a renewed a run it released: %v", err)
	}
	b, err := s.ClaimRun(ctx, core.DefaultTenant, run, "b", 50*time.Millisecond)
	if err != nil || b.Stalls != 0 || b.Token <= a.Token {
		t.Fatalf("b's claim of a released run: %+v %v", b, err)
	}
	begin := store.Change{TenantID: core.DefaultTenant, RunID: run, Token: b.Token, Run: store.RunUpdate{Status: core.RunRunning}}
	if _, err := s.Commit(ctx, begin); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	again, err := s.ClaimRun(ctx, core.DefaultTenant, run, "a", time.Minute)
	if err != nil || again.Stalls != 1 || again.Token <= b.Token {
		t.Fatalf("a's claim of a run whose lease passed: %+v %v", again, err)
	}
	if _, err := s.RenewClaim(ctx, run, b.Token, time.Minute); !errors.Is(err, store.ErrClaimLost) {
		t.Fatalf("b still holds the run: %v", err)
	}
	for _, tc := range []struct {
		change store.Change
		want   int
	}{
		{begin, 2},
		{store.Change{Run: store.RunUpdate{Usage: &core.Usage{}}}, 2},
		{store.Change{Run: store.RunUpdate{Status: core.RunAwaitingApproval}}, 0},
		{begin, 1},
		{store.Change{Events: []core.Event{{TenantID: core.DefaultTenant, SessionID: sid, RunID: run, Type: core.EvModelCompleted, Visibility: core.VisibilityInternal}}}, 0},
	} {
		tc.change.TenantID, tc.change.RunID, tc.change.Token = core.DefaultTenant, run, again.Token
		if _, err := s.Commit(ctx, tc.change); err != nil {
			t.Fatal(err)
		}
		expire(t, s, run, again)
		if again, err = s.ClaimRun(ctx, core.DefaultTenant, run, "a", time.Minute); err != nil || again.Stalls != tc.want {
			t.Fatalf("%+v after %+v, want %d stalls: %v", again, tc.change.Run, tc.want, err)
		}
	}
}

// Commits checks a Committer stores a change whole or not at all, and refuses the writes of a claim that was lost.
func Commits(t *testing.T, s store.Store) {
	t.Helper()
	ctx := context.Background()
	sid := newSession(t, s)
	run, task := core.RunID(core.NewID()), core.TaskID(core.NewID())
	usage := core.Usage{ModelCalls: 2}
	change := func(token int64, status core.TaskStatus, events ...string) store.Change {
		c := store.Change{
			TenantID: core.DefaultTenant, RunID: run, Token: token,
			Run:       store.RunUpdate{Status: core.RunRunning, Reason: "step", Usage: &usage},
			Tasks:     []store.Task{{ID: task, TenantID: core.DefaultTenant, RunID: run, AgentName: "ag", Status: status, Error: string(status)}},
			Messages:  []store.MessageProjection{{SessionID: sid, RunID: run, Role: "user", Visibility: core.VisibilityPublic, Content: "nul \x00 and \xff"}},
			Approvals: []store.Approval{{TenantID: core.DefaultTenant, RunID: run, Reason: "why"}},
			Artifacts: []store.Artifact{
				{TenantID: core.DefaultTenant, SessionID: sid, RunID: run, Kind: "file", Name: "b\x00\xff", Content: []byte("1"), Metadata: map[string]any{"title": "x\x00"}},
				{TenantID: core.DefaultTenant, SessionID: sid, RunID: run, Kind: "file", Name: "a", Content: []byte("2")},
			},
		}
		for _, e := range events {
			c.Events = append(c.Events, core.Event{TenantID: core.DefaultTenant, SessionID: sid, RunID: run, Type: e, Visibility: core.VisibilityInternal})
		}
		return c
	}
	counts := func() [5]int {
		tasks, _ := s.ListRunTasks(ctx, core.DefaultTenant, run)
		messages, _ := s.ListMessages(ctx, core.DefaultTenant, sid)
		approvals, _ := s.ListApprovals(ctx, core.DefaultTenant, store.ApprovalFilter{RunID: run})
		artifacts, _ := s.ListRunArtifacts(ctx, core.DefaultTenant, run)
		events, _ := s.ListRunEvents(ctx, core.DefaultTenant, run, 0, 0)
		return [5]int{len(tasks), len(messages), len(approvals), len(artifacts), len(events)}
	}

	first := change(store.FirstToken, core.TaskRunning, "one", "two")
	first.Create = &store.Run{ID: run, TenantID: core.DefaultTenant, SessionID: sid, Owner: "a", LeaseUntil: time.Now().Add(-time.Second), IdempotencyKey: string(run)}
	stored, err := s.Commit(ctx, first)
	if err != nil || len(stored) != 2 || stored[0].Sequence != 1 || stored[1].Sequence != 2 {
		t.Fatalf("stored %+v: %v", stored, err)
	}
	if got := counts(); got != [5]int{1, 1, 1, 2, 2} {
		t.Fatalf("tasks, messages, approvals, artifacts, events = %v", got)
	}
	if events, err := s.ListRunEvents(ctx, core.DefaultTenant, run, 0, 1, "two", "three"); err != nil || len(events) != 1 || events[0].Type != "two" {
		t.Fatalf("events of two types: %+v %v", events, err)
	}
	if r, _ := s.GetRun(ctx, core.DefaultTenant, run); r.Status != core.RunRunning || r.StartedAt.IsZero() || r.FailureReason != "step" || r.Usage != usage {
		t.Fatalf("run %+v", r)
	}

	b, err := s.ClaimRun(ctx, core.DefaultTenant, run, "b", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Commit(ctx, change(store.FirstToken, core.TaskCompleted, "late")); !errors.Is(err, store.ErrClaimLost) {
		t.Fatalf("write of a lost claim: %v", err)
	}
	other := change(b.Token, core.TaskCompleted, "other tenant")
	other.TenantID = core.TenantID(core.NewID())
	if _, err := s.Commit(ctx, other); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("write of another tenant: %v", err)
	}
	duplicate := change(b.Token, core.TaskCompleted, "duplicate")
	dup := core.RunID(core.NewID())
	duplicate.RunID, duplicate.Token = dup, 0
	duplicate.Create = &store.Run{ID: dup, TenantID: core.DefaultTenant, SessionID: sid, IdempotencyKey: string(run)}
	if _, err := s.Commit(ctx, duplicate); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("second run with one idempotency key: %v", err)
	}
	if got := counts(); got != [5]int{1, 1, 1, 2, 2} {
		t.Fatalf("a refused change left something behind: %v", got)
	}
	if tasks, _ := s.ListRunTasks(ctx, core.DefaultTenant, run); tasks[0].Status != core.TaskRunning {
		t.Fatalf("a refused change moved the task to %s", tasks[0].Status)
	}

	if _, err := s.Commit(ctx, change(b.Token, core.TaskCompleted, core.EvToolCompleted)); err != nil {
		t.Fatal(err)
	}
	if tasks, _ := s.ListRunTasks(ctx, core.DefaultTenant, run); len(tasks) != 1 || tasks[0].Status != core.TaskCompleted || tasks[0].Error != "completed" {
		t.Fatalf("tasks %+v", tasks)
	}
	expire(t, s, run, b)
	if again, err := s.ClaimRun(ctx, core.DefaultTenant, run, "b", time.Minute); err != nil || again.Stalls != 0 {
		t.Fatalf("stalls after progress: %+v %v", again, err)
	} else if _, err := s.Commit(ctx, store.Change{
		TenantID: core.DefaultTenant, RunID: run, Token: again.Token, Run: store.RunUpdate{Status: core.RunFailed, Reason: "x\x00", Release: true},
	}); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.GetRun(ctx, core.DefaultTenant, run); r.EndedAt.IsZero() || r.Owner != "" || r.Usage != usage {
		t.Fatalf("ended run %+v", r)
	}
	unfinished := store.Change{TenantID: core.DefaultTenant, RunID: run, Run: store.RunUpdate{WhileUnfinished: true}}
	if _, err := s.Commit(ctx, unfinished); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("change of an unfinished run, once it has ended: %v", err)
	}
	if _, err := s.Commit(ctx, store.Change{TenantID: core.DefaultTenant, RunID: run, Run: store.RunUpdate{Status: core.RunQueued}}); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.GetRun(ctx, core.DefaultTenant, run); !r.EndedAt.IsZero() || r.FailureReason != "" {
		t.Fatalf("reopened run %+v", r)
	}
	unfinished.Run.Limits = &core.Limits{MaxToolCalls: 7}
	if _, err := s.Commit(ctx, unfinished); err != nil {
		t.Fatalf("change of an unfinished run: %v", err)
	}
	if r, _ := s.GetRun(ctx, core.DefaultTenant, run); r.Limits != *unfinished.Run.Limits || r.Status != core.RunQueued {
		t.Fatalf("run with other limits %+v", r)
	}
}

// Documents checks JSON payloads come back byte for byte, which replay and resume compare and send to models.
func Documents(t *testing.T, s store.Store) {
	t.Helper()
	ctx := context.Background()
	sid := newSession(t, s)
	run, err := s.CreateRun(ctx, store.Run{TenantID: core.DefaultTenant, SessionID: sid})
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range []string{`{"b":1,"a":2}`, `{ "a" : [1.0, 1e3] }`, `{"a":"\u0000"}`, `{"a":"\ud800"}`, `{"a":1,"a":2}`} {
		ev := core.Event{TenantID: core.DefaultTenant, SessionID: sid, RunID: run, Type: "t", Visibility: core.VisibilityInternal, Payload: []byte(doc), HiddenPayload: []byte(doc)}
		if _, err := s.Append(ctx, []core.Event{ev}); err != nil {
			t.Fatalf("%s: %v", doc, err)
		}
		events, err := s.ListRunEvents(ctx, core.DefaultTenant, run, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := events[len(events)-1]; string(got.Payload) != doc || string(got.HiddenPayload) != doc {
			t.Fatalf("stored %s, read %s and %s", doc, got.Payload, got.HiddenPayload)
		}
	}
}

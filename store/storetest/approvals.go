package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/store"
)

// Approvals checks how an ApprovalStore lists approvals by tenant, run,
// status and page, and records who resolved one. Run IDs must be UUIDs of runs the driver accepts approvals for.
func Approvals(t *testing.T, s store.ApprovalStore, run, otherRun core.RunID) {
	t.Helper()
	ctx := context.Background()
	principal := core.PrincipalID(core.NewID())
	create := func(tenant core.TenantID, run core.RunID) core.ApprovalID {
		t.Helper()
		id, err := s.CreateApproval(ctx, store.Approval{TenantID: tenant, RunID: run, Reason: "r"})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	first, second, other := create(core.DefaultTenant, run), create(core.DefaultTenant, run), create(core.DefaultTenant, otherRun)
	create(core.TenantID(core.NewID()), run)
	if err := s.ResolveApproval(ctx, core.DefaultTenant, second, "approved", principal, nil); err != nil {
		t.Fatal(err)
	}
	if a, err := s.GetApproval(ctx, core.DefaultTenant, second); err != nil || a.ResolvedBy != principal {
		t.Fatalf("resolved_by=%q err=%v", a.ResolvedBy, err)
	}
	expired, err := s.CreateApproval(ctx, store.Approval{TenantID: core.DefaultTenant, RunID: otherRun, ExpiresAt: time.Now().Add(-time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	ids := func(run core.RunID, status string, after core.ApprovalID, limit int) []core.ApprovalID {
		t.Helper()
		list, err := s.ListApprovals(ctx, core.DefaultTenant, store.ApprovalFilter{RunID: run, Status: status, After: after, Limit: limit})
		if err != nil {
			t.Fatal(err)
		}
		out := []core.ApprovalID{}
		for _, a := range list {
			out = append(out, a.ID)
		}
		return out
	}
	for name, c := range map[string]struct {
		got, want []core.ApprovalID
	}{
		"run, requested":  {ids(run, "requested", "", 0), []core.ApprovalID{first}},
		"run, any":        {ids(run, "", "", 0), []core.ApprovalID{first, second}},
		"tenant, any":     {ids("", "", "", 0), []core.ApprovalID{first, second, other, expired}},
		"approved":        {ids("", "approved", "", 0), []core.ApprovalID{second}},
		"requested, live": {ids("", "requested", "", 0), []core.ApprovalID{first, other}},
		"first page":      {ids("", "", "", 2), []core.ApprovalID{first, second}},
		"next page":       {ids("", "", second, 2), []core.ApprovalID{other, expired}},
	} {
		if len(c.got) != len(c.want) {
			t.Fatalf("%s: got %v want %v", name, c.got, c.want)
		}
		for i := range c.got {
			if c.got[i] != c.want[i] {
				t.Fatalf("%s: got %v want %v", name, c.got, c.want)
			}
		}
	}
}

// Answers checks that a change stores a message together with the approval it resolves, or neither.
func Answers(t *testing.T, s store.Store) {
	t.Helper()
	ctx := context.Background()
	sid, by := newSession(t, s), core.PrincipalID(core.NewID())
	run, err := s.CreateRun(ctx, store.Run{TenantID: core.DefaultTenant, SessionID: sid, Status: core.RunQueued})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := s.ClaimRun(ctx, core.DefaultTenant, run, "a", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	asked := store.Approval{ID: core.ApprovalID(core.NewID()), TenantID: core.DefaultTenant, RunID: run}
	if _, err := s.Commit(ctx, store.Change{
		TenantID: core.DefaultTenant, RunID: run, Token: claim.Token, Approvals: []store.Approval{asked},
		Run: store.RunUpdate{Release: true, WakeAt: store.Never},
	}); err != nil {
		t.Fatal(err)
	}
	answer := func(tenant core.TenantID, text string) error {
		_, err := s.Commit(ctx, store.Change{
			TenantID: tenant,
			Answer:   &store.Approval{ID: asked.ID, Status: "approved", ResolvedBy: by, Resolution: json.RawMessage(`{"message":"` + text + `"}`)},
			Messages: []store.MessageProjection{{SessionID: sid, For: run, Role: "user", Visibility: core.VisibilityParticipant, Content: text}},
		})
		return err
	}
	if err := answer(core.TenantID(core.NewID()), "stranger"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("answer by another tenant: %v", err)
	}
	if c, err := s.NextRun(ctx, store.Worker{Owner: "b", Lease: time.Minute}); err == nil {
		t.Fatalf("claimed %+v before the answer", c)
	}
	if err := answer(core.DefaultTenant, "red"); err != nil {
		t.Fatal(err)
	}
	if err := answer(core.DefaultTenant, "blue"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("second answer: %v", err)
	}
	messages, err := s.ListMessages(ctx, core.DefaultTenant, sid)
	if err != nil || len(messages) != 1 || messages[0].Content != "red" || messages[0].For != run || messages[0].CreatedAt.IsZero() {
		t.Fatalf("messages %+v %v", messages, err)
	}
	if a, err := s.GetApproval(ctx, core.DefaultTenant, asked.ID); err != nil || a.Status != "approved" || a.ResolvedBy != by || string(a.Resolution) != `{"message":"red"}` {
		t.Fatalf("approval %+v %v", a, err)
	}
	if c, err := s.NextRun(ctx, store.Worker{Owner: "b", Lease: time.Minute}); err != nil || c.RunID != run {
		t.Fatalf("the answer did not wake the run: %+v %v", c, err)
	}
}

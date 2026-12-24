//go:build pg

package pg_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/store"
)

// Readers of a session order its messages and runs by these times, so a change that has to wait must not carry the time at which it asked.
func TestPg_TimesInASessionFollowTheOrderOfCommits(t *testing.T) {
	s := freshStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	sid, err := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	if err != nil {
		t.Fatal(err)
	}
	add := func() core.RunID {
		id, err := s.CreateRun(ctx, store.Run{TenantID: core.DefaultTenant, SessionID: sid, Status: core.RunQueued})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	begins, ends, created := add(), add(), core.RunID(core.NewID())
	conn, err := pgx.Connect(ctx, dsn(t))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.WithoutCancel(ctx))
	other, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec(ctx, `SELECT 1 FROM sessions WHERE session_id=$1 FOR NO KEY UPDATE`, string(sid)); err != nil {
		t.Fatal(err)
	}
	changes := []store.Change{
		{RunID: begins, Run: store.RunUpdate{Status: core.RunRunning}},
		{RunID: ends, Run: store.RunUpdate{Status: core.RunCanceled}},
		{Messages: []store.MessageProjection{{SessionID: sid, Role: "user", Visibility: core.VisibilityParticipant, Content: "hi"}}},
		{RunID: created, Create: &store.Run{ID: created, TenantID: core.DefaultTenant, SessionID: sid, Status: core.RunQueued}},
	}
	errs := make(chan error, len(changes))
	for _, c := range changes {
		c.TenantID = core.DefaultTenant
		go func() { _, err := s.Commit(ctx, c); errs <- err }()
	}
	time.Sleep(200 * time.Millisecond)
	var released time.Time
	if err := other.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&released); err != nil {
		t.Fatal(err)
	}
	if err := other.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for range changes {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	times := map[string]time.Time{}
	runs, err := s.ListRuns(ctx, core.DefaultTenant, sid)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range runs {
		switch r.ID {
		case begins:
			times["a run began"] = r.StartedAt
		case ends:
			times["a run ended"] = r.EndedAt
		case created:
			times["a run was created"] = r.QueuedAt
		}
	}
	messages, err := s.ListMessages(ctx, core.DefaultTenant, sid)
	if err != nil || len(messages) != 1 || len(times) != 3 {
		t.Fatalf("%+v %+v %v", times, messages, err)
	}
	times["a message was written"] = messages[0].CreatedAt
	for what, at := range times {
		if !at.After(released) {
			t.Errorf("%s at %v, though the session was free from %v", what, at, released)
		}
	}
}

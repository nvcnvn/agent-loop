package pg

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/store"
)

func (s *Store) Commit(ctx context.Context, c store.Change) ([]core.Event, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, mapErr(err)
	}
	defer tx.Rollback(ctx)
	if err := lockSessions(ctx, tx, sessionsOf(c)); err != nil {
		return nil, err
	}
	if c.WhenIdle {
		if err := sessionIsIdle(ctx, tx, c.Create.SessionID); err != nil {
			return nil, err
		}
	}
	if c.Create != nil {
		if err := s.insertRun(ctx, tx, *c.Create); err != nil {
			return nil, err
		}
	}
	if c.RunID != "" {
		if err := lockRun(ctx, tx, c); err != nil {
			return nil, err
		}
		if err := s.updateRun(ctx, tx, c); err != nil {
			return nil, err
		}
	}
	for _, t := range c.Tasks {
		if err := s.putTask(ctx, tx, t); err != nil {
			return nil, err
		}
	}
	for _, m := range c.Messages {
		if err := s.insertMessage(ctx, tx, m); err != nil {
			return nil, err
		}
	}
	for _, a := range c.Approvals {
		if err := s.insertApproval(ctx, tx, a); err != nil {
			return nil, err
		}
	}
	if c.Answer != nil {
		if err := s.resolve(ctx, tx, c.TenantID, *c.Answer); err != nil {
			return nil, mapErr(err)
		}
	}
	if err := s.insertArtifacts(ctx, tx, c.Artifacts); err != nil {
		return nil, err
	}
	out := make([]core.Event, 0, len(c.Events))
	var runs []string
	for _, ev := range c.Events {
		stored, err := s.insertEvent(ctx, tx, ev)
		if err != nil {
			return nil, err
		}
		out = append(out, stored)
		if ev.RunID != "" && !slices.Contains(runs, string(ev.RunID)) {
			runs = append(runs, string(ev.RunID))
		}
	}
	if c.Create != nil && c.Create.Owner == "" || c.Run.Release {
		if _, err := tx.Exec(ctx, `SELECT pg_notify('`+runsChannel+`', '')`); err != nil {
			return nil, mapErr(err)
		}
	}
	if len(runs) > 0 {
		if _, err := tx.Exec(ctx, `SELECT pg_notify('`+eventsChannel+`', r) FROM unnest($1::text[]) r`, runs); err != nil {
			return nil, mapErr(err)
		}
	}
	return out, mapErr(tx.Commit(ctx))
}

// sessionIsIdle fails with core.ErrConflict while a run of the session is
// unfinished and not paused. The lock lets one change that asks this at a time go on.
func sessionIsIdle(ctx context.Context, tx pgx.Tx, session core.SessionID) error {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM sessions WHERE session_id=$1 FOR NO KEY UPDATE`, string(session)); err != nil {
		return mapErr(err)
	}
	var busy bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs WHERE session_id=$1 AND `+unfinished+`)`, string(session)).Scan(&busy); err != nil {
		return mapErr(err)
	}
	if busy {
		return fmt.Errorf("a run of the session is unfinished: %w", core.ErrConflict)
	}
	return nil
}

// sessionsOf lists the sessions the change writes into.
func sessionsOf(c store.Change) []string {
	var ids []string
	add := func(id core.SessionID) {
		if !slices.Contains(ids, string(id)) {
			ids = append(ids, string(id))
		}
	}
	if c.Create != nil {
		add(c.Create.SessionID)
	}
	for _, m := range c.Messages {
		add(m.SessionID)
	}
	for _, a := range c.Artifacts {
		add(a.SessionID)
	}
	for _, ev := range c.Events {
		add(ev.SessionID)
	}
	return ids
}

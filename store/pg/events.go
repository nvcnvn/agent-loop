package pg

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nvcnvn/agent-loop/core"
)

// allocSequence atomically reserves the next sequence value for a scope.
func allocSequence(ctx context.Context, tx pgx.Tx, scope, scopeID string) (int64, error) {
	var seq int64
	err := tx.QueryRow(ctx, `
		INSERT INTO event_counters (scope_type, scope_id, next_sequence)
		VALUES ($1, $2, 2)
		ON CONFLICT (scope_type, scope_id)
		DO UPDATE SET next_sequence = event_counters.next_sequence + 1
		RETURNING next_sequence - 1`, scope, scopeID).Scan(&seq)
	return seq, err
}

func (s *Store) Append(ctx context.Context, events []core.Event) ([]core.Event, error) {
	if len(events) == 0 {
		return nil, nil
	}
	out := make([]core.Event, 0, len(events))

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var sessions []string
	for _, ev := range events {
		if !slices.Contains(sessions, string(ev.SessionID)) {
			sessions = append(sessions, string(ev.SessionID))
		}
	}
	if err := lockSessions(ctx, tx, sessions); err != nil {
		return nil, err
	}

	for _, ev := range events {
		ev.ID = core.EventID(uuidOrNew(string(ev.ID)))
		now := time.Now().UTC()
		if ev.OccurredAt.IsZero() {
			ev.OccurredAt = now
		}
		ev.RecordedAt = now
		if ev.CorrelationID == "" {
			ev.CorrelationID = core.NewID()
		}
		if ev.RunID != "" {
			seq, err := allocSequence(ctx, tx, "run", string(ev.RunID))
			if err != nil {
				return nil, mapErr(err)
			}
			ev.Sequence = seq
		}
		if ev.SessionID != "" {
			seq, err := allocSequence(ctx, tx, "session", string(ev.SessionID))
			if err != nil {
				return nil, mapErr(err)
			}
			ev.SessionSequence = seq
		}

		_, err := tx.Exec(ctx, `
			INSERT INTO run_events (event_id, tenant_id, session_id, run_id, sequence, session_sequence,
			                        event_type, visibility, actor_id, task_id, step_id, parent_event_id,
			                        correlation_id, causation_id, payload, hidden_payload,
			                        occurred_at, recorded_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)`,
			string(ev.ID), string(ev.TenantID), string(ev.SessionID), nullableUUID(string(ev.RunID)),
			ev.Sequence, ev.SessionSequence, ev.Type, string(ev.Visibility),
			nullableUUID(string(ev.ActorID)), nullableUUID(string(ev.TaskID)), nullableUUID(string(ev.StepID)),
			nullableUUID(string(ev.ParentEventID)), ev.CorrelationID, nullable(ev.CausationID),
			s.Sealer.json("run_events.payload", encJSON(ev.Payload)), nullableJSON(s.Sealer.json("run_events.hidden_payload", ev.HiddenPayload)),
			ev.OccurredAt, ev.RecordedAt,
		)
		if err != nil {
			return nil, mapErr(err)
		}
		out = append(out, ev)
	}
	var runs []string
	for _, ev := range out {
		if ev.RunID != "" && !slices.Contains(runs, string(ev.RunID)) {
			runs = append(runs, string(ev.RunID))
		}
	}
	if len(runs) > 0 {
		if _, err := tx.Exec(ctx, `SELECT pg_notify('`+eventsChannel+`', r) FROM unnest($1::text[]) r`, runs); err != nil {
			return nil, mapErr(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, mapErr(err)
	}
	return out, nil
}

func (s *Store) ListRunEvents(ctx context.Context, tenant core.TenantID, run core.RunID, afterSeq int64, limit int) ([]core.Event, error) {
	q := `SELECT event_id, tenant_id, session_id, run_id, sequence, session_sequence,
	             event_type, visibility, actor_id, task_id, step_id, parent_event_id,
	             correlation_id, causation_id, payload, hidden_payload,
	             occurred_at, recorded_at
	      FROM run_events WHERE tenant_id=$1 AND run_id=$2 AND sequence>$3 ORDER BY sequence`
	args := []any{string(tenant), string(run), afterSeq}
	if limit > 0 {
		q += " LIMIT $4"
		args = append(args, limit)
	}
	return s.queryEvents(ctx, q, args...)
}

func (s *Store) ListSessionEvents(ctx context.Context, tenant core.TenantID, session core.SessionID, afterSeq int64, limit int) ([]core.Event, error) {
	q := `SELECT event_id, tenant_id, session_id, run_id, sequence, session_sequence,
	             event_type, visibility, actor_id, task_id, step_id, parent_event_id,
	             correlation_id, causation_id, payload, hidden_payload,
	             occurred_at, recorded_at
	      FROM run_events WHERE tenant_id=$1 AND session_id=$2 AND session_sequence>$3 ORDER BY session_sequence`
	args := []any{string(tenant), string(session), afterSeq}
	if limit > 0 {
		q += " LIMIT $4"
		args = append(args, limit)
	}
	return s.queryEvents(ctx, q, args...)
}

func (s *Store) queryEvents(ctx context.Context, q string, args ...any) ([]core.Event, error) {
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	out := []core.Event{}
	for rows.Next() {
		var (
			ev                   core.Event
			eid, tid, sid        string
			rid, actor, task, sp *string
			parent, caus         *string
			vis                  string
			payload, hidden      []byte
		)
		if err := rows.Scan(&eid, &tid, &sid, &rid, &ev.Sequence, &ev.SessionSequence,
			&ev.Type, &vis, &actor, &task, &sp, &parent,
			&ev.CorrelationID, &caus, &payload, &hidden,
			&ev.OccurredAt, &ev.RecordedAt); err != nil {
			return nil, err
		}
		ev.ID = core.EventID(eid)
		ev.TenantID = core.TenantID(tid)
		ev.SessionID = core.SessionID(sid)
		if rid != nil {
			ev.RunID = core.RunID(*rid)
		}
		ev.Visibility = core.Visibility(vis)
		if actor != nil {
			ev.ActorID = core.PrincipalID(*actor)
		}
		if task != nil {
			ev.TaskID = core.TaskID(*task)
		}
		if sp != nil {
			ev.StepID = core.StepID(*sp)
		}
		if parent != nil {
			ev.ParentEventID = core.EventID(*parent)
		}
		if caus != nil {
			ev.CausationID = *caus
		}
		if ev.Payload, err = s.Sealer.openJSON("run_events.payload", payload); err != nil {
			return nil, err
		}
		if ev.HiddenPayload, err = s.Sealer.openJSON("run_events.hidden_payload", hidden); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, nil
}

// Subscribe delivers a run's events after afterSeq as notifications arrive. It
// returns a channel and a cancel func; the channel is closed when the cancel
// func is invoked or the context is canceled.
func (s *Store) Subscribe(ctx context.Context, run core.RunID, afterSeq int64) (<-chan core.Event, func()) {
	ch := make(chan core.Event, 64)
	subCtx, cancel := context.WithCancel(ctx)
	wake, unwatch := s.notify.watch(eventsChannel, string(run))
	go func() {
		defer close(ch)
		defer unwatch()
		seq := afterSeq
		t := time.NewTicker(s.Recheck)
		defer t.Stop()
		for {
			events, err := s.queryEvents(subCtx, `
				SELECT event_id, tenant_id, session_id, run_id, sequence, session_sequence,
				       event_type, visibility, actor_id, task_id, step_id, parent_event_id,
				       correlation_id, causation_id, payload, hidden_payload,
				       occurred_at, recorded_at
				FROM run_events WHERE run_id=$1 AND sequence>$2 ORDER BY sequence`,
				string(run), seq)
			if err != nil {
				return
			}
			for _, ev := range events {
				select {
				case ch <- ev:
					seq = ev.Sequence
				case <-subCtx.Done():
					return
				}
			}
			select {
			case <-subCtx.Done():
				return
			case <-wake:
			case <-t.C:
			}
		}
	}()
	return ch, cancel
}

// lockSessions takes a key-share lock on sessions, which a purge waits for and
// which waits for a purge, so nothing is written into a session being deleted;
// it fails with core.ErrNotFound when one is gone.
func lockSessions(ctx context.Context, tx pgx.Tx, sessions []string) error {
	rows, err := tx.Query(ctx, `SELECT session_id FROM sessions WHERE session_id = ANY($1::uuid[]) FOR KEY SHARE`, sessions)
	if err != nil {
		return mapErr(err)
	}
	n := 0
	for rows.Next() {
		n++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return mapErr(err)
	}
	if n < len(sessions) {
		return fmt.Errorf("session: %w", core.ErrNotFound)
	}
	return nil
}

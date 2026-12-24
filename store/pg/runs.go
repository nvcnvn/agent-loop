package pg

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/store"
)

func (s *Store) CreateRun(ctx context.Context, r store.Run) (core.RunID, error) {
	r.ID = core.RunID(uuidOrNew(string(r.ID)))
	_, err := s.Commit(ctx, store.Change{TenantID: r.TenantID, RunID: r.ID, Create: &r})
	if errors.Is(err, core.ErrConflict) && r.IdempotencyKey != "" {
		if existing, gerr := s.FindByIdempotency(ctx, r.TenantID, r.IdempotencyKey); gerr == nil {
			return existing.ID, core.ErrConflict
		}
	}
	if err != nil {
		return "", err
	}
	return r.ID, nil
}

func (s *Store) insertRun(ctx context.Context, tx pgx.Tx, r store.Run) error {
	limits, _ := json.Marshal(r.Limits)
	usage, _ := json.Marshal(r.Usage)
	_, err := tx.Exec(ctx, `
		INSERT INTO runs (run_id, tenant_id, session_id, parent_run_id, status,
		                  limits, usage_totals, failure_reason, idempotency_key,
		                  workflow, agents, input, output, queued_at, started_at, ended_at, started_by, updated_at,
		                  owner, lease_until, lease_token, workflow_name, in_turn)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,coalesce($14, clock_timestamp()),$15,$16,$17, now(),
		        $18, CASE WHEN $18::text IS NULL THEN NULL ELSE now() + make_interval(secs => $19) END,
		        CASE WHEN $18::text IS NULL THEN 0 ELSE $20::bigint END, $21, $22)`,
		string(r.ID), string(r.TenantID), string(r.SessionID), nullableUUID(string(r.ParentRunID)),
		string(cmp.Or(r.Status, core.RunQueued)), limits, usage, cleanText(r.FailureReason), nullable(r.IdempotencyKey),
		nullableJSON(r.Workflow), nullableJSON(r.Agents), nullableJSON(s.Sealer.json("runs.input", r.Input)), nullableJSON(s.Sealer.json("runs.output", r.Output)),
		nullableTime(r.QueuedAt), nullableTime(r.StartedAt), nullableTime(r.EndedAt), nullableUUID(string(r.StartedBy)),
		nullable(r.Owner), time.Until(r.LeaseUntil).Seconds(), store.FirstToken, cleanText(r.WorkflowName()), r.InTurn,
	)
	return mapErr(err)
}

// lockRun checks that the change's run exists and its writer still holds it.
// The lock makes a new claim wait until the change is committed.
func lockRun(ctx context.Context, tx pgx.Tx, c store.Change) error {
	var token int64
	var canceling bool
	var status core.RunStatus
	if err := tx.QueryRow(ctx, `SELECT lease_token, cancel_requested, status FROM runs WHERE run_id=$1 AND tenant_id=$2 FOR NO KEY UPDATE`,
		string(c.RunID), string(c.TenantID)).Scan(&token, &canceling, &status); err != nil {
		return mapErr(err)
	}
	if c.Run.WhileUnfinished && status.Terminal() {
		return fmt.Errorf("run %s is %s: %w", c.RunID, status, core.ErrConflict)
	}
	if c.Token != 0 && c.Token != token {
		return fmt.Errorf("run %s: %w", c.RunID, store.ErrClaimLost)
	}
	if open := c.Run.WhileOpen; len(open) > 0 {
		if canceling {
			return fmt.Errorf("run %s is to be canceled: %w", c.RunID, core.ErrConflict)
		}
		ids := make([]string, len(open))
		for i, id := range open {
			ids[i] = string(id)
		}
		var still int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM approvals WHERE approval_id = ANY($1::uuid[]) AND status='requested'`, ids).Scan(&still); err != nil {
			return mapErr(err)
		}
		if still != len(open) {
			return fmt.Errorf("an approval run %s waits for is resolved: %w", c.RunID, core.ErrConflict)
		}
	}
	return nil
}

func (s *Store) updateRun(ctx context.Context, tx pgx.Tx, c store.Change) error {
	u := c.Run
	if u.Status == "" && u.Usage == nil && u.Limits == nil && u.Output == nil && !u.Release && !c.Advances() {
		return nil
	}
	var usage []byte
	if u.Usage != nil {
		usage, _ = json.Marshal(u.Usage)
	}
	var limits []byte
	if u.Limits != nil {
		limits, _ = json.Marshal(u.Limits)
	}
	_, err := tx.Exec(ctx, `
		UPDATE runs SET
			status=CASE WHEN $2='' THEN status ELSE $2 END,
			failure_reason=CASE WHEN $2='' THEN failure_reason ELSE $3 END,
			started_at=CASE WHEN $2='running' THEN coalesce(started_at, clock_timestamp()) ELSE started_at END,
			ended_at=CASE WHEN $2='' THEN ended_at WHEN $4 THEN clock_timestamp() END,
			usage_totals=coalesce($5::jsonb, usage_totals),
			output=coalesce($6::json, output),
			stalls=CASE WHEN $7 THEN 0 WHEN $2='running' THEN stalls + 1 ELSE stalls END,
			owner=CASE WHEN $8 THEN NULL ELSE owner END,
			lease_until=CASE WHEN $8 THEN NULL ELSE lease_until END,
			lease_token=lease_token + CASE WHEN $8 THEN 1 ELSE 0 END,
			wake_at=CASE WHEN $8 THEN $9::timestamptz ELSE wake_at END,
			limits=coalesce($10::jsonb, limits),
			updated_at=now()
		WHERE run_id=$1`,
		string(c.RunID), string(u.Status), cleanText(u.Reason), u.Status.Terminal(),
		nullableJSON(usage), nullableJSON(s.Sealer.json("runs.output", u.Output)), c.Advances(), u.Release, nullableTime(u.WakeAt), nullableJSON(limits))
	return mapErr(err)
}

func (s *Store) GetRun(ctx context.Context, tenant core.TenantID, id core.RunID) (store.Run, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT run_id, tenant_id, session_id, parent_run_id, status, limits, usage_totals,
		       failure_reason, idempotency_key, workflow, agents, input, output,
		       queued_at, started_at, ended_at, started_by, owner, lease_until, cancel_requested, in_turn
		FROM runs WHERE run_id=$1 AND tenant_id=$2`, string(id), string(tenant))
	return s.scanRun(row)
}

func (s *Store) RequestCancel(ctx context.Context, tenant core.TenantID, id core.RunID) error {
	return mapErr(pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE runs SET cancel_requested=true WHERE run_id=$1 AND tenant_id=$2`, string(id), string(tenant))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return core.ErrNotFound
		}
		return wakeRun(ctx, tx, string(id))
	}))
}

func (s *Store) ListRuns(ctx context.Context, tenant core.TenantID, sessionID core.SessionID) ([]store.Run, error) {
	return s.queryRuns(ctx, `WHERE tenant_id=$1 AND session_id=$2`, string(tenant), string(sessionID))
}

func (s *Store) queryRuns(ctx context.Context, where string, args ...any) ([]store.Run, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT run_id, tenant_id, session_id, parent_run_id, status, limits, usage_totals,
		       failure_reason, idempotency_key, workflow, agents, input, output,
		       queued_at, started_at, ended_at, started_by, owner, lease_until, cancel_requested, in_turn
		FROM runs `+where+` ORDER BY queued_at, run_id`, args...)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	out := []store.Run{}
	var unreadable []error
	for rows.Next() {
		r, err := s.scanRun(rows)
		if errors.Is(err, ErrSealed) || errors.Is(err, errCorrupt) {
			unreadable = append(unreadable, err)
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, mapErr(err)
	}
	return out, errors.Join(unreadable...)
}

func (s *Store) FindByIdempotency(ctx context.Context, tenant core.TenantID, key string) (store.Run, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT run_id, tenant_id, session_id, parent_run_id, status, limits, usage_totals,
		       failure_reason, idempotency_key, workflow, agents, input, output,
		       queued_at, started_at, ended_at, started_by, owner, lease_until, cancel_requested, in_turn
		FROM runs WHERE tenant_id=$1 AND idempotency_key=$2`, string(tenant), key)
	return s.scanRun(row)
}

func (s *Store) scanRun(row rowScanner) (store.Run, error) {
	var (
		out                  store.Run
		rid, tid, sid        string
		parent, idem         *string
		limits, usage        []byte
		workflow, in, output []byte
		agents               []byte
		started, ended       *time.Time
		status               string
		startedBy            *string
		owner                *string
		leaseUntil           *time.Time
	)
	if err := row.Scan(&rid, &tid, &sid, &parent, &status, &limits, &usage,
		&out.FailureReason, &idem, &workflow, &agents, &in, &output,
		&out.QueuedAt, &started, &ended, &startedBy, &owner, &leaseUntil, &out.CancelRequested, &out.InTurn); err != nil {
		return store.Run{}, mapErr(err)
	}
	out.ID = core.RunID(rid)
	out.TenantID = core.TenantID(tid)
	out.SessionID = core.SessionID(sid)
	if parent != nil {
		out.ParentRunID = core.RunID(*parent)
	}
	out.Status = core.RunStatus(status)
	if idem != nil {
		out.IdempotencyKey = *idem
	}
	if started != nil {
		out.StartedAt = *started
	}
	if startedBy != nil {
		out.StartedBy = core.PrincipalID(*startedBy)
	}
	if owner != nil {
		out.Owner = *owner
	}
	if leaseUntil != nil {
		out.LeaseUntil = *leaseUntil
	}
	if ended != nil {
		out.EndedAt = *ended
	}
	if len(limits) > 0 {
		_ = json.Unmarshal(limits, &out.Limits)
	}
	if len(usage) > 0 {
		_ = json.Unmarshal(usage, &out.Usage)
	}
	out.Workflow, out.Agents = workflow, agents
	var err error
	if out.Input, err = s.Sealer.openJSON("runs.input", in); err != nil {
		return store.Run{}, err
	}
	if out.Output, err = s.Sealer.openJSON("runs.output", output); err != nil {
		return store.Run{}, err
	}
	return out, nil
}

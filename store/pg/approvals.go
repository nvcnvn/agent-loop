package pg

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/store"
)

func (s *Store) CreateApproval(ctx context.Context, a store.Approval) (core.ApprovalID, error) {
	a.ID = core.ApprovalID(uuidOrNew(string(a.ID)))
	if _, err := s.Commit(ctx, store.Change{Approvals: []store.Approval{a}}); err != nil {
		return "", err
	}
	return a.ID, nil
}

func (s *Store) insertApproval(ctx context.Context, tx pgx.Tx, a store.Approval) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO approvals (approval_id, tenant_id, run_id, step_id, reason, status, request, created_at, expires_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		uuidOrNew(string(a.ID)), string(a.TenantID), nullableUUID(string(a.RunID)), nullableUUID(string(a.StepID)),
		cleanText(a.Reason), cmp.Or(a.Status, "requested"), s.Sealer.json("approvals.request", encJSON(a.Request)), orNow(a.CreatedAt), nullableTime(a.ExpiresAt),
	)
	return mapErr(err)
}

const approvalColumns = `approval_id, tenant_id, run_id, step_id, reason, status, request, resolution, created_at, resolved_at, expires_at, resolved_by`

func (s *Store) scanApproval(row rowScanner) (store.Approval, error) {
	var (
		a                 store.Approval
		aid, tid          string
		rid, sid, by      *string
		req, res          []byte
		resolved, expires *time.Time
	)
	if err := row.Scan(&aid, &tid, &rid, &sid, &a.Reason, &a.Status, &req, &res, &a.CreatedAt, &resolved, &expires, &by); err != nil {
		return store.Approval{}, mapErr(err)
	}
	a.ID = core.ApprovalID(aid)
	a.TenantID = core.TenantID(tid)
	if rid != nil {
		a.RunID = core.RunID(*rid)
	}
	if sid != nil {
		a.StepID = core.StepID(*sid)
	}
	var err error
	if a.Request, err = s.Sealer.openJSON("approvals.request", req); err != nil {
		return store.Approval{}, err
	}
	if a.Resolution, err = s.Sealer.openJSON("approvals.resolution", res); err != nil {
		return store.Approval{}, err
	}
	if resolved != nil {
		a.ResolvedAt = *resolved
	}
	if expires != nil {
		a.ExpiresAt = *expires
	}
	if by != nil {
		a.ResolvedBy = core.PrincipalID(*by)
	}
	return a, nil
}

func (s *Store) GetApproval(ctx context.Context, tenant core.TenantID, id core.ApprovalID) (store.Approval, error) {
	return s.scanApproval(s.pool.QueryRow(ctx, `
		SELECT `+approvalColumns+` FROM approvals WHERE approval_id=$1 AND tenant_id=$2`, string(id), string(tenant)))
}

func (s *Store) ResolveApproval(ctx context.Context, tenant core.TenantID, id core.ApprovalID, status string, by core.PrincipalID, resolution json.RawMessage) error {
	return mapErr(pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return s.resolve(ctx, tx, tenant, store.Approval{ID: id, Status: status, ResolvedBy: by, Resolution: resolution})
	}))
}

func (s *Store) resolve(ctx context.Context, tx pgx.Tx, tenant core.TenantID, a store.Approval) error {
	var run *string
	err := tx.QueryRow(ctx, `
		UPDATE approvals SET status=$3, resolution=$4, resolved_at=now(), resolved_by=$5
		WHERE approval_id=$1 AND tenant_id=$2 AND status='requested'
		  AND ($3 IN ('expired', 'canceled') OR expires_at IS NULL OR expires_at > now())
		RETURNING run_id`,
		string(a.ID), string(tenant), a.Status, nullableJSON(s.Sealer.json("approvals.resolution", a.Resolution)), nullableUUID(string(a.ResolvedBy)),
	).Scan(&run)
	if errors.Is(err, pgx.ErrNoRows) { // not found, already resolved, or expired
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM approvals WHERE approval_id=$1 AND tenant_id=$2)`, string(a.ID), string(tenant)).Scan(&exists); err != nil || !exists {
			return cmp.Or(err, core.ErrNotFound)
		}
		return core.ErrConflict
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT pg_notify('`+approvalsChannel+`', $1)`, string(a.ID)); err != nil || run == nil {
		return err
	}
	return wakeRun(ctx, tx, *run)
}

func (s *Store) CancelRunApprovals(ctx context.Context, tenant core.TenantID, run core.RunID) error {
	_, err := s.pool.Exec(ctx, `
		WITH canceled AS (
			UPDATE approvals SET status='canceled', resolved_at=now()
			WHERE tenant_id=$1 AND run_id=$2 AND status='requested'
			RETURNING approval_id)
		SELECT pg_notify('`+approvalsChannel+`', approval_id::text) FROM canceled`, string(tenant), string(run))
	return mapErr(err)
}

func (s *Store) ListApprovals(ctx context.Context, tenant core.TenantID, f store.ApprovalFilter) ([]store.Approval, error) {
	limit := any(nil)
	if f.Limit > 0 {
		limit = f.Limit
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+approvalColumns+` FROM approvals
		WHERE tenant_id=$1 AND ($2::uuid IS NULL OR run_id = $2::uuid) AND ($3 = '' OR status = $3)
		  AND ($3 <> 'requested' OR expires_at IS NULL OR expires_at > now())
		  AND ($4::uuid IS NULL OR approval_id > $4::uuid)
		  AND ($6::uuid IS NULL OR run_id IN (
		      SELECT r.run_id FROM runs r JOIN session_participants p ON p.session_id = r.session_id
		      WHERE r.tenant_id = $1 AND p.tenant_id = $1 AND p.principal_id = $6::uuid))
		ORDER BY approval_id
		LIMIT $5`, string(tenant), nullableUUID(string(f.RunID)), f.Status, nullableUUID(string(f.After)), limit, nullableUUID(string(f.Participant)))
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	out := []store.Approval{}
	for rows.Next() {
		a, err := s.scanApproval(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, mapErr(rows.Err())
}

// WaitForApproval waits until the approval resolves or ctx is canceled.
func (s *Store) WaitForApproval(ctx context.Context, id core.ApprovalID) (store.Approval, error) {
	wake, unwatch := s.notify.watch(approvalsChannel, string(id))
	defer unwatch()
	t := time.NewTicker(s.Recheck)
	defer t.Stop()
	for {
		a, err := s.scanApproval(s.pool.QueryRow(ctx, `
			SELECT `+approvalColumns+` FROM approvals WHERE approval_id=$1`, string(id)))
		if err != nil {
			return store.Approval{}, err
		}
		if a.Status != "requested" {
			return a, nil
		}
		select {
		case <-ctx.Done():
			return store.Approval{}, ctx.Err()
		case <-wake:
		case <-t.C:
		}
	}
}

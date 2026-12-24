package pg

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/store"
)

// unfinished matches the partial indexes of the queue.
const unfinished = `status IN ('queued', 'running', 'awaiting_approval')`

const claimRun = `
	UPDATE runs SET owner=$2, lease_until=now() + make_interval(secs => $3), lease_token=lease_token + 1, wake_at=NULL
	WHERE run_id=$1
	RETURNING tenant_id, run_id, lease_token, stalls`

func scanClaim(row rowScanner) (store.Claim, error) {
	var c store.Claim
	var tenant, run string
	err := row.Scan(&tenant, &run, &c.Token, &c.Stalls)
	c.TenantID, c.RunID = core.TenantID(tenant), core.RunID(run)
	return c, mapErr(err)
}

func (s *Store) ClaimRun(ctx context.Context, tenant core.TenantID, id core.RunID, owner string, lease time.Duration) (store.Claim, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return store.Claim{}, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var held bool
	if err := tx.QueryRow(ctx, `
		SELECT owner IS NOT NULL AND lease_until >= now() FROM runs WHERE run_id=$1 AND tenant_id=$2 FOR UPDATE`,
		string(id), string(tenant)).Scan(&held); err != nil {
		return store.Claim{}, mapErr(err)
	}
	if held {
		return store.Claim{}, fmt.Errorf("run %s is held by a process: %w", id, core.ErrConflict)
	}
	c, err := scanClaim(tx.QueryRow(ctx, claimRun, string(id), owner, lease.Seconds()))
	if err != nil {
		return store.Claim{}, err
	}
	return c, mapErr(tx.Commit(ctx))
}

func (s *Store) RenewClaim(ctx context.Context, id core.RunID, token int64, lease time.Duration) (bool, error) {
	var cancel bool
	err := s.pool.QueryRow(ctx, `
		UPDATE runs SET lease_until=now() + make_interval(secs => $3)
		WHERE run_id=$1 AND lease_token=$2
		RETURNING cancel_requested`, string(id), token, lease.Seconds()).Scan(&cancel)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("run %s: %w", id, store.ErrClaimLost)
	}
	return cancel, mapErr(err)
}

// waitsForTurn matches a run r that is in turn while another of its session is going or came before it.
const waitsForTurn = `(r.in_turn AND r.status = 'queued' AND EXISTS (
	SELECT 1 FROM runs e
	WHERE e.session_id = r.session_id AND e.run_id <> r.run_id AND e.` + unfinished + `
	  AND (e.status <> 'queued' OR e.lease_until >= now() OR (e.queued_at, e.run_id) < (r.queued_at, r.run_id))))`

// claimable matches the runs r that the process $1 may claim, if no cap forbids it, while it executes $2.
const claimable = `r.` + unfinished + `
	AND (r.owner IS NULL OR r.owner = $1 OR r.lease_until < now())
	AND (r.wake_at IS NULL OR r.wake_at <= now())
	AND r.run_id <> ALL($2::uuid[])
	AND NOT ` + waitsForTurn

// chooseRun claims a run within the caps $4 per tenant and $5 per workflow.
const chooseRun = `
	WITH held AS (
		SELECT tenant_id, workflow_name, count(*) AS runs
		FROM runs
		WHERE ` + unfinished + ` AND owner IS NOT NULL AND lease_until >= now()
		  AND (owner <> $1 OR run_id = ANY($2::uuid[]))
		GROUP BY 1, 2),
	tenants AS (SELECT tenant_id, sum(runs) AS runs FROM held GROUP BY 1),
	next AS MATERIALIZED (
		SELECT r.run_id
		FROM runs r
		LEFT JOIN tenants t ON t.tenant_id = r.tenant_id
		LEFT JOIN held h ON h.tenant_id = r.tenant_id AND h.workflow_name = r.workflow_name
		WHERE ` + claimable + `
		  AND ($4 = 0 OR coalesce(t.runs, 0) < $4)
		  AND ($5 = 0 OR r.workflow_name = '' OR coalesce(h.runs, 0) < $5)
		ORDER BY coalesce(t.runs, 0), r.queued_at
		LIMIT 1
		FOR UPDATE OF r SKIP LOCKED)
	UPDATE runs SET owner=$1, lease_until=now() + make_interval(secs => $3), lease_token=lease_token + 1, wake_at=NULL
	FROM next WHERE runs.run_id = next.run_id
	RETURNING runs.tenant_id, runs.run_id, runs.lease_token, runs.stalls`

// NextRun lets one process at a time choose, so that processes choosing at
// once cannot pass a cap together. The lock and the choice are sent as one
// batch, which is one transaction, so a process whose connection goes silent
// never keeps the lock.
func (s *Store) NextRun(ctx context.Context, w store.Worker) (store.Claim, error) {
	executing := make([]string, len(w.Executing))
	for i, id := range w.Executing {
		executing[i] = string(id)
	}
	var any bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs r WHERE `+claimable+`)`, w.Owner, executing).Scan(&any); err != nil {
		return store.Claim{}, mapErr(err)
	}
	if !any {
		return store.Claim{}, core.ErrNotFound
	}
	var c store.Claim
	var b pgx.Batch
	b.Queue(`SELECT pg_advisory_xact_lock(hashtextextended('agentloop next run', 0))`)
	b.Queue(chooseRun, w.Owner, executing, w.Lease.Seconds(), w.PerTenant, w.PerWorkflow).QueryRow(func(row pgx.Row) (err error) {
		c, err = scanClaim(row)
		return err
	})
	err := s.pool.SendBatch(ctx, &b).Close()
	return c, mapErr(err)
}

func (s *Store) WaitingRuns(ctx context.Context) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM runs r WHERE r.`+unfinished+` AND r.status = 'queued' AND r.owner IS NULL AND NOT `+waitsForTurn).Scan(&n)
	return n, mapErr(err)
}

func (s *Store) WatchRuns() (<-chan struct{}, func()) { return s.notify.watch(runsChannel, "") }

// wakeRun makes a run that no process holds claimable now. It updates the row
// whatever wake_at was, so as to wait for a process that is parking the run.
func wakeRun(ctx context.Context, tx pgx.Tx, run string) error {
	_, err := tx.Exec(ctx, `UPDATE runs SET wake_at=NULL WHERE run_id=$1`, run)
	if err == nil {
		_, err = tx.Exec(ctx, `SELECT pg_notify('`+runsChannel+`', '')`)
	}
	return mapErr(err)
}

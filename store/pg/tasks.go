package pg

import (
	"cmp"
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/store"
)

func (s *Store) CreateTask(ctx context.Context, t store.Task) (core.TaskID, error) {
	t.ID = core.TaskID(uuidOrNew(string(t.ID)))
	if _, err := s.Commit(ctx, store.Change{Tasks: []store.Task{t}}); err != nil {
		return "", err
	}
	return t.ID, nil
}

func (s *Store) putTask(ctx context.Context, tx pgx.Tx, t store.Task) error {
	output, failure := nullableJSON(s.Sealer.json("tasks.output", t.Output)), cleanText(t.Error)
	if t.ID != "" {
		tag, err := tx.Exec(ctx, `UPDATE tasks SET status=$3, output=$4, error=$5, updated_at=now() WHERE task_id=$1 AND tenant_id=$2`,
			string(t.ID), string(t.TenantID), string(t.Status), output, failure)
		if err != nil || tag.RowsAffected() > 0 {
			return mapErr(err)
		}
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO tasks (task_id, tenant_id, run_id, parent_task_id, agent_name, status,
		                   depth, attempt, input, output, error, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$12)`,
		uuidOrNew(string(t.ID)), string(t.TenantID), string(t.RunID), nullableUUID(string(t.ParentTaskID)),
		t.AgentName, string(cmp.Or(t.Status, core.TaskPending)), t.Depth, cmp.Or(t.Attempt, 1),
		nullableJSONOr(s.Sealer.json("tasks.input", t.Input), "{}"), output, failure, orNow(t.CreatedAt),
	)
	return mapErr(err)
}

func (s *Store) ListRunTasks(ctx context.Context, tenant core.TenantID, run core.RunID) ([]store.Task, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT task_id, tenant_id, run_id, parent_task_id, agent_name, status,
		       depth, attempt, input, output, error, created_at, updated_at
		FROM tasks WHERE tenant_id=$1 AND run_id=$2 ORDER BY created_at, task_id`,
		string(tenant), string(run))
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	out := []store.Task{}
	for rows.Next() {
		var (
			t            store.Task
			tid, ten, rn string
			parent       *string
			status       string
			input, outp  []byte
		)
		if err := rows.Scan(&tid, &ten, &rn, &parent, &t.AgentName, &status,
			&t.Depth, &t.Attempt, &input, &outp, &t.Error, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, err
		}
		t.ID = core.TaskID(tid)
		t.TenantID = core.TenantID(ten)
		t.RunID = core.RunID(rn)
		if parent != nil {
			t.ParentTaskID = core.TaskID(*parent)
		}
		t.Status = core.TaskStatus(status)
		if t.Input, err = s.Sealer.openJSON("tasks.input", input); err != nil {
			return nil, err
		}
		if t.Output, err = s.Sealer.openJSON("tasks.output", outp); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

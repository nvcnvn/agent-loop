package pg

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/store"
)

func (s *Store) PutArtifact(ctx context.Context, a store.Artifact) (string, error) {
	a.ID = uuidOrNew(a.ID)
	if _, err := s.Commit(ctx, store.Change{Artifacts: []store.Artifact{a}}); err != nil {
		return "", err
	}
	return a.ID, nil
}

// insertArtifacts takes the names' locks in one order, so two changes of the same names cannot wait for each other.
func (s *Store) insertArtifacts(ctx context.Context, tx pgx.Tx, artifacts []store.Artifact) error {
	var names []string
	for _, a := range artifacts {
		names = append(names, string(a.SessionID)+"/"+cleanText(a.Name))
	}
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		// Puts of one name take turns, so each reads the version the one before it wrote.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, name); err != nil {
			return mapErr(err)
		}
	}
	for _, a := range artifacts {
		if _, err := tx.Exec(ctx, `
			INSERT INTO artifacts (`+artifactColumns+`)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,
			        (SELECT COALESCE(max(version), 0) + 1 FROM artifacts WHERE session_id=$3 AND name=$9),
			        $10,$11,$12,$13,$14)`,
			uuidOrNew(a.ID), string(a.TenantID), string(a.SessionID), nullableUUID(string(a.RunID)), nullableUUID(string(a.TaskID)),
			nullableUUID(string(a.StepID)), cleanText(a.Producer), cleanText(a.Kind), cleanText(a.Name), cleanText(cmp.Or(a.MimeType, "application/octet-stream")), int64(len(a.Content)),
			s.Sealer.bytes("artifacts.content", a.Content), encJSON(a.Metadata), orNow(a.CreatedAt),
		); err != nil {
			return mapErr(err)
		}
	}
	return nil
}

const artifactColumns = `artifact_id, tenant_id, session_id, run_id, task_id, step_id, producer, kind, name, version, mime_type, size_bytes, content, metadata, created_at`

// artifactListColumns are artifactColumns without the content, which lists leave out.
const artifactListColumns = `artifact_id, tenant_id, session_id, run_id, task_id, step_id, producer, kind, name, version, mime_type, size_bytes, NULL::bytea, metadata, created_at`

func (s *Store) scanArtifact(row rowScanner) (store.Artifact, error) {
	var (
		a                   store.Artifact
		tid, sid            string
		rid, taskID, stepID *string
		meta                []byte
	)
	if err := row.Scan(&a.ID, &tid, &sid, &rid, &taskID, &stepID, &a.Producer, &a.Kind, &a.Name, &a.Version, &a.MimeType, &a.Size, &a.Content, &meta, &a.CreatedAt); err != nil {
		return store.Artifact{}, mapErr(err)
	}
	var err error
	if a.Content, err = s.Sealer.openBytes("artifacts.content", a.Content); err != nil {
		return store.Artifact{}, err
	}
	a.TenantID, a.SessionID = core.TenantID(tid), core.SessionID(sid)
	if rid != nil {
		a.RunID = core.RunID(*rid)
	}
	if taskID != nil {
		a.TaskID = core.TaskID(*taskID)
	}
	if stepID != nil {
		a.StepID = core.StepID(*stepID)
	}
	if len(meta) > 0 {
		_ = json.Unmarshal(meta, &a.Metadata)
	}
	return a, nil
}

func (s *Store) GetArtifact(ctx context.Context, tenant core.TenantID, id string) (store.Artifact, error) {
	return s.scanArtifact(s.pool.QueryRow(ctx, `
		SELECT `+artifactColumns+` FROM artifacts WHERE artifact_id=$1 AND tenant_id=$2`, id, string(tenant)))
}

func (s *Store) ListRunArtifacts(ctx context.Context, tenant core.TenantID, run core.RunID) ([]store.Artifact, error) {
	return s.queryArtifacts(ctx, `
		SELECT `+artifactColumns+` FROM artifacts WHERE tenant_id=$1 AND run_id=$2 ORDER BY created_at, artifact_id`,
		string(tenant), string(run))
}

func (s *Store) ListArtifactVersions(ctx context.Context, tenant core.TenantID, session core.SessionID, name string) ([]store.Artifact, error) {
	return s.queryArtifacts(ctx, `
		SELECT `+artifactListColumns+` FROM artifacts WHERE tenant_id=$1 AND session_id=$2 AND name=$3 ORDER BY version`,
		string(tenant), string(session), name)
}

func (s *Store) queryArtifacts(ctx context.Context, q string, args ...any) ([]store.Artifact, error) {
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	out := []store.Artifact{}
	for rows.Next() {
		a, err := s.scanArtifact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, mapErr(rows.Err())
}

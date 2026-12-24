package pg

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/store"
)

func (s *Store) CreateSession(ctx context.Context, sess store.Session) (core.SessionID, error) {
	if sess.ID == "" {
		sess.ID = core.SessionID(core.NewID())
	}
	if sess.Status == "" {
		sess.Status = "active"
	}
	now := time.Now().UTC()
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = now
	}
	sess.UpdatedAt = now
	_, err := s.pool.Exec(ctx, `
		WITH created AS (
			INSERT INTO sessions (session_id, tenant_id, created_by, title, project, status, metadata, created_at, updated_at)
			VALUES ($1,$2,$3,$4,$9,$5,$6,$7,$8)
			RETURNING session_id, tenant_id, created_by, created_at)
		INSERT INTO session_participants (session_id, tenant_id, principal_id, role, joined_at)
		SELECT session_id, tenant_id, created_by, 'owner', created_at FROM created`,
		string(sess.ID), string(sess.TenantID), string(sess.CreatedBy),
		sess.Title, sess.Status, encJSON(sess.Metadata), sess.CreatedAt, sess.UpdatedAt, sess.Project,
	)
	if err != nil {
		return "", mapErr(err)
	}
	return sess.ID, nil
}

func (s *Store) GetSession(ctx context.Context, tenant core.TenantID, id core.SessionID) (store.Session, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT session_id, tenant_id, created_by, title, project, status, metadata, created_at, updated_at
		FROM sessions WHERE session_id=$1 AND tenant_id=$2`,
		string(id), string(tenant))
	var out store.Session
	var meta []byte
	var sid, tid, cb string
	if err := row.Scan(&sid, &tid, &cb, &out.Title, &out.Project, &out.Status, &meta, &out.CreatedAt, &out.UpdatedAt); err != nil {
		return store.Session{}, mapErr(err)
	}
	out.ID = core.SessionID(sid)
	out.TenantID = core.TenantID(tid)
	out.CreatedBy = core.PrincipalID(cb)
	if len(meta) > 0 {
		_ = json.Unmarshal(meta, &out.Metadata)
	}
	return out, nil
}

func (s *Store) ListSessions(ctx context.Context, tenant core.TenantID, participant core.PrincipalID) ([]store.Session, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT session_id, tenant_id, created_by, title, project, status, metadata, created_at, updated_at
		FROM sessions s WHERE tenant_id=$1
		  AND ($2::uuid IS NULL OR EXISTS (
		      SELECT 1 FROM session_participants p WHERE p.session_id = s.session_id AND p.principal_id = $2::uuid))
		ORDER BY created_at DESC`, string(tenant), nullableUUID(string(participant)))
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	out := []store.Session{}
	for rows.Next() {
		var sess store.Session
		var meta []byte
		var sid, tid, createdBy string
		if err := rows.Scan(&sid, &tid, &createdBy, &sess.Title, &sess.Project, &sess.Status, &meta, &sess.CreatedAt, &sess.UpdatedAt); err != nil {
			return nil, err
		}
		sess.ID = core.SessionID(sid)
		sess.TenantID = core.TenantID(tid)
		sess.CreatedBy = core.PrincipalID(createdBy)
		if len(meta) > 0 {
			_ = json.Unmarshal(meta, &sess.Metadata)
		}
		out = append(out, sess)
	}
	return out, nil
}

func (s *Store) PutParticipant(ctx context.Context, p store.Participant) error {
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO session_participants (session_id, tenant_id, principal_id, role)
		SELECT session_id, tenant_id, $3, $4 FROM sessions WHERE session_id=$1 AND tenant_id=$2
		ON CONFLICT (session_id, principal_id) DO UPDATE SET role = EXCLUDED.role`,
		string(p.SessionID), string(p.TenantID), string(p.PrincipalID), p.Role)
	if err != nil {
		return mapErr(err)
	}
	if tag.RowsAffected() == 0 {
		return core.ErrNotFound
	}
	return nil
}

const participantColumns = `tenant_id, session_id, principal_id, role, joined_at`

func scanParticipant(row rowScanner) (store.Participant, error) {
	var p store.Participant
	var tid, sid, pid string
	if err := row.Scan(&tid, &sid, &pid, &p.Role, &p.JoinedAt); err != nil {
		return store.Participant{}, mapErr(err)
	}
	p.TenantID, p.SessionID, p.PrincipalID = core.TenantID(tid), core.SessionID(sid), core.PrincipalID(pid)
	return p, nil
}

func (s *Store) GetParticipant(ctx context.Context, tenant core.TenantID, session core.SessionID, principal core.PrincipalID) (store.Participant, error) {
	return scanParticipant(s.pool.QueryRow(ctx, `
		SELECT `+participantColumns+` FROM session_participants
		WHERE session_id=$1 AND tenant_id=$2 AND principal_id=$3`, string(session), string(tenant), string(principal)))
}

func (s *Store) ListParticipants(ctx context.Context, tenant core.TenantID, session core.SessionID) ([]store.Participant, error) {
	if _, err := s.GetSession(ctx, tenant, session); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+participantColumns+` FROM session_participants
		WHERE session_id=$1 AND tenant_id=$2 ORDER BY joined_at, principal_id`, string(session), string(tenant))
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	out := []store.Participant{}
	for rows.Next() {
		p, err := scanParticipant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, mapErr(rows.Err())
}

func (s *Store) RemoveParticipant(ctx context.Context, tenant core.TenantID, session core.SessionID, principal core.PrincipalID) error {
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM session_participants WHERE session_id=$1 AND tenant_id=$2 AND principal_id=$3`,
		string(session), string(tenant), string(principal))
	if err != nil {
		return mapErr(err)
	}
	if tag.RowsAffected() == 0 {
		return core.ErrNotFound
	}
	return nil
}

func (s *Store) AddMessage(ctx context.Context, m store.MessageProjection) error {
	_, err := s.Commit(ctx, store.Change{Messages: []store.MessageProjection{m}})
	return err
}

func (s *Store) insertMessage(ctx context.Context, tx pgx.Tx, m store.MessageProjection) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO messages (message_id, session_id, run_id, event_id, role, visibility, content, created_at, for_run_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,coalesce($8, clock_timestamp()),$9)`,
		uuidOrNew(m.ID), string(m.SessionID), nullableUUID(string(m.RunID)), nullableUUID(string(m.EventID)),
		m.Role, string(m.Visibility), s.Sealer.text("messages.content", cleanText(m.Content)), nullableTime(m.CreatedAt), nullableUUID(string(m.For)),
	)
	return mapErr(err)
}

func (s *Store) ListMessages(ctx context.Context, tenant core.TenantID, id core.SessionID) ([]store.MessageProjection, error) {
	if _, err := s.GetSession(ctx, tenant, id); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT message_id, session_id, run_id, event_id, role, visibility, content, created_at, coalesce(for_run_id::text, '')
		FROM messages WHERE session_id=$1 ORDER BY created_at, message_id`, string(id))
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	out := []store.MessageProjection{}
	for rows.Next() {
		var m store.MessageProjection
		var sid string
		var rid, eid *string
		var vis string
		if err := rows.Scan(&m.ID, &sid, &rid, &eid, &m.Role, &vis, &m.Content, &m.CreatedAt, (*string)(&m.For)); err != nil {
			return nil, err
		}
		if m.Content, err = s.Sealer.openText("messages.content", m.Content); err != nil {
			return nil, err
		}
		m.SessionID = core.SessionID(sid)
		if rid != nil {
			m.RunID = core.RunID(*rid)
		}
		if eid != nil {
			m.EventID = core.EventID(*eid)
		}
		m.Visibility = core.Visibility(vis)
		out = append(out, m)
	}
	return out, nil
}

ALTER TABLE runs ADD COLUMN IF NOT EXISTS in_turn boolean NOT NULL DEFAULT false;

CREATE INDEX IF NOT EXISTS runs_session_unfinished_idx ON runs (session_id, queued_at) WHERE status IN ('queued', 'running', 'awaiting_approval');

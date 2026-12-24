ALTER TABLE runs ADD COLUMN IF NOT EXISTS wake_at timestamptz,
    ADD COLUMN IF NOT EXISTS workflow_name text NOT NULL DEFAULT '';

-- ->> fails on a workflow with an escaped NUL character anywhere in it.
UPDATE runs SET workflow_name = CASE WHEN position('\u0000' IN workflow::text) = 0 THEN coalesce(workflow->>'name', '') ELSE '' END
WHERE status IN ('queued', 'running', 'awaiting_approval', 'paused') AND workflow IS NOT NULL;

CREATE INDEX IF NOT EXISTS runs_unfinished_idx ON runs (queued_at) WHERE status IN ('queued', 'running', 'awaiting_approval');

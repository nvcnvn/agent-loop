ALTER TABLE runs ADD COLUMN IF NOT EXISTS lease_token bigint NOT NULL DEFAULT 0;
ALTER TABLE runs ADD COLUMN IF NOT EXISTS stalls integer NOT NULL DEFAULT 0;
ALTER TABLE runs ADD COLUMN IF NOT EXISTS agents json;

-- json keeps a document byte for byte, which replay and resume depend on;
-- jsonb reorders its keys and refuses \u0000.
ALTER TABLE runs
    ALTER COLUMN workflow TYPE json USING workflow::json,
    ALTER COLUMN input TYPE json USING input::json,
    ALTER COLUMN output TYPE json USING output::json;
ALTER TABLE tasks
    ALTER COLUMN input DROP DEFAULT,
    ALTER COLUMN input TYPE json USING input::json,
    ALTER COLUMN input SET DEFAULT '{}'::json,
    ALTER COLUMN output TYPE json USING output::json;
ALTER TABLE run_events
    ALTER COLUMN payload DROP DEFAULT,
    ALTER COLUMN payload TYPE json USING payload::json,
    ALTER COLUMN payload SET DEFAULT '{}'::json,
    ALTER COLUMN hidden_payload TYPE json USING hidden_payload::json;
ALTER TABLE artifacts
    ALTER COLUMN metadata DROP DEFAULT,
    ALTER COLUMN metadata TYPE json USING metadata::json,
    ALTER COLUMN metadata SET DEFAULT '{}'::json;
ALTER TABLE approvals
    ALTER COLUMN request DROP DEFAULT,
    ALTER COLUMN request TYPE json USING request::json,
    ALTER COLUMN request SET DEFAULT '{}'::json,
    ALTER COLUMN resolution TYPE json USING resolution::json;

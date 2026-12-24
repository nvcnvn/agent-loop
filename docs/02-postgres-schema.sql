-- The PostgreSQL schema, as the migrations in store/pg/migrations leave it; TestPg_SchemaDocMatchesMigrations
-- compares the two. It needs PostgreSQL 18 and pgvector; the migrations also install pgcrypto, which nothing uses.
--
-- - What a model or a tool said is json, not jsonb: json keeps a document byte for byte, which resuming
--   and re-execution depend on, while jsonb reorders its keys and refuses \u0000.
-- - With encryption at rest on, a sealed json column holds a JSON string "sealed:v1:<key id>:<base64>",
--   and a sealed text or bytea column holds that string itself.
-- - Tenants and principals are whatever the authenticator says; they have no tables.
-- - Statuses, visibilities and roles are text; the Go types in core and policy list the values.

CREATE EXTENSION IF NOT EXISTS vector;

CREATE TABLE sessions (
    session_id uuid PRIMARY KEY,
    tenant_id uuid NOT NULL,
    created_by uuid NOT NULL,
    title text NOT NULL DEFAULT '',
    project text NOT NULL DEFAULT '',       -- a label sessions share, which project memory follows
    status text NOT NULL DEFAULT 'active',
    metadata jsonb NOT NULL DEFAULT '{}',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX sessions_tenant_idx ON sessions (tenant_id, created_at DESC);

CREATE TABLE session_participants (
    session_id uuid NOT NULL REFERENCES sessions ON DELETE CASCADE,
    tenant_id uuid NOT NULL,
    principal_id uuid NOT NULL,
    role text NOT NULL CHECK (role IN ('owner', 'member', 'viewer')),
    joined_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (session_id, principal_id)
);
CREATE INDEX session_participants_principal_idx ON session_participants (tenant_id, principal_id);

-- A tenant's agents, as the runtime's JSON definition; the config file's agents are not stored.
CREATE TABLE agents (
    tenant_id uuid NOT NULL,
    name text NOT NULL,
    definition jsonb NOT NULL,
    version integer NOT NULL DEFAULT 1,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, name)
);

-- A run is also its place in the queue and its lease.
CREATE TABLE runs (
    run_id uuid PRIMARY KEY,
    tenant_id uuid NOT NULL,
    session_id uuid NOT NULL REFERENCES sessions ON DELETE CASCADE,
    parent_run_id uuid,                     -- the run this one re-executes
    started_by uuid,
    status text NOT NULL,
    failure_reason text NOT NULL DEFAULT '',
    limits jsonb NOT NULL DEFAULT '{}',
    usage_totals jsonb NOT NULL DEFAULT '{}',
    idempotency_key text,
    workflow json,                          -- the definition the run started with
    workflow_name text NOT NULL DEFAULT '', -- its name, without NUL characters
    agents json,                            -- the definitions of the agents it can reach
    input json,                             -- sealed
    output json,                            -- sealed
    queued_at timestamptz NOT NULL DEFAULT now(),
    started_at timestamptz,
    ended_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT now(),
    owner text,                             -- the process holding the run's lease
    lease_until timestamptz,
    lease_token bigint NOT NULL DEFAULT 0,  -- raised by each claim and release; a write of the run names it
    stalls integer NOT NULL DEFAULT 0,      -- how often it began running since it last got anywhere
    wake_at timestamptz,                    -- no process claims a run nobody holds before then
    in_turn boolean NOT NULL DEFAULT false, -- it begins when no other run of its session is going or came before it
    cancel_requested boolean NOT NULL DEFAULT false,
    UNIQUE (tenant_id, idempotency_key)
);
CREATE INDEX runs_session_idx ON runs (session_id, queued_at DESC);
CREATE INDEX runs_unfinished_idx ON runs (queued_at) WHERE status IN ('queued', 'running', 'awaiting_approval');
CREATE INDEX runs_session_unfinished_idx ON runs (session_id, queued_at) WHERE status IN ('queued', 'running', 'awaiting_approval');

CREATE TABLE tasks (
    task_id uuid PRIMARY KEY,
    tenant_id uuid NOT NULL,
    run_id uuid NOT NULL REFERENCES runs ON DELETE CASCADE,
    parent_task_id uuid,                    -- the task whose agent delegated this one
    agent_name text NOT NULL,
    status text NOT NULL,
    depth integer NOT NULL DEFAULT 0,
    attempt integer NOT NULL DEFAULT 1,
    input json NOT NULL DEFAULT '{}',       -- sealed
    output json,                            -- sealed
    error text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX tasks_run_idx ON tasks (run_id, created_at);

-- The append-only history everything else can be rebuilt from.
CREATE TABLE run_events (
    event_id uuid PRIMARY KEY,
    tenant_id uuid NOT NULL,
    session_id uuid NOT NULL,
    run_id uuid,                            -- none for what happened to the session outside a run
    sequence bigint NOT NULL DEFAULT 0,     -- within the run
    session_sequence bigint NOT NULL DEFAULT 0,
    event_type text NOT NULL,
    visibility text NOT NULL DEFAULT 'internal',
    actor_id uuid,
    task_id uuid,
    step_id uuid,
    parent_event_id uuid,
    correlation_id uuid NOT NULL,
    causation_id uuid,
    payload json NOT NULL DEFAULT '{}',     -- sealed
    hidden_payload json,                    -- sealed
    occurred_at timestamptz NOT NULL DEFAULT now(),
    recorded_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX run_events_run_seq_idx ON run_events (run_id, sequence) WHERE run_id IS NOT NULL;
CREATE UNIQUE INDEX run_events_session_seq_idx ON run_events (session_id, session_sequence) WHERE session_sequence > 0;
CREATE INDEX run_events_session_recorded_idx ON run_events (session_id, recorded_at);

-- The next sequence of each run and session, allocated by the transaction that stores the events.
CREATE TABLE event_counters (
    scope_type text NOT NULL,               -- run or session
    scope_id uuid NOT NULL,
    next_sequence bigint NOT NULL DEFAULT 1,
    PRIMARY KEY (scope_type, scope_id)
);

-- What people and agents said, as later runs of the session see it.
CREATE TABLE messages (
    message_id uuid PRIMARY KEY,
    session_id uuid NOT NULL REFERENCES sessions ON DELETE CASCADE,
    run_id uuid,                            -- the run that said it; none for a person
    for_run_id uuid,                        -- the run a person's message starts, answers a question of, or is read by
    event_id uuid,
    role text NOT NULL,
    visibility text NOT NULL DEFAULT 'participant',
    content text NOT NULL,                  -- sealed
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX messages_session_idx ON messages (session_id, created_at);

CREATE TABLE approvals (
    approval_id uuid PRIMARY KEY,
    tenant_id uuid NOT NULL,
    run_id uuid,
    step_id uuid,
    reason text NOT NULL DEFAULT '',
    status text NOT NULL DEFAULT 'requested',
    request json NOT NULL DEFAULT '{}',     -- sealed
    resolution json,                        -- sealed
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz,
    resolved_at timestamptz,
    resolved_by uuid
);
CREATE INDEX approvals_tenant_status_idx ON approvals (tenant_id, status, approval_id);
CREATE INDEX approvals_run_idx ON approvals (run_id, approval_id);

CREATE TABLE artifacts (
    artifact_id uuid PRIMARY KEY,
    tenant_id uuid NOT NULL,
    session_id uuid NOT NULL REFERENCES sessions ON DELETE CASCADE,
    run_id uuid,
    task_id uuid,
    step_id uuid,
    producer text NOT NULL DEFAULT '',      -- the tool that made it
    kind text NOT NULL DEFAULT 'json',
    name text NOT NULL,
    version integer NOT NULL DEFAULT 1,     -- counts the name's artifacts in the session
    mime_type text NOT NULL DEFAULT 'application/octet-stream',
    size_bytes bigint NOT NULL DEFAULT 0,
    content bytea,                          -- sealed
    metadata json NOT NULL DEFAULT '{}',
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX artifacts_run_idx ON artifacts (run_id, created_at);
CREATE UNIQUE INDEX artifacts_version_idx ON artifacts (session_id, name, version);

-- The vector column has no fixed dimension, so any embedding model fits. Searches compare only
-- vectors of the same embed_model, one after the other: there is no vector index.
CREATE TABLE memories (
    memory_id uuid PRIMARY KEY,
    tenant_id uuid NOT NULL,
    scope text NOT NULL CHECK (scope IN ('tenant', 'project', 'workflow', 'session')),
    session_id uuid,
    project text,
    workflow text,
    content text NOT NULL,                  -- sealed
    embedding vector NOT NULL,
    embed_model text NOT NULL,
    source jsonb NOT NULL DEFAULT '{}',     -- run_id, session_id, task_id, step_id, artifact_id, document, part, by
    created_at timestamptz NOT NULL DEFAULT now(),
    CHECK (scope <> 'session' OR session_id IS NOT NULL),
    CHECK (scope <> 'workflow' OR workflow IS NOT NULL),
    CHECK (scope <> 'project' OR coalesce(project, '') <> '')
);
CREATE INDEX memories_lookup_idx ON memories (tenant_id, embed_model, scope);

CREATE TABLE schema_migrations (
    version integer PRIMARY KEY,
    name text NOT NULL,
    applied_at timestamptz NOT NULL DEFAULT now()
);

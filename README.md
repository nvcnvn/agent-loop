# agent-loop

A Go-native runtime for long-running, tool-using, multi-agent workflows.
This repo contains both the design (under [docs/](docs/)) and a working
first-slice implementation that runs on `go test ./...` with no external
services.

## Hello, agent

An agent with one tool, from [cmd/hello/main.go](cmd/hello/main.go):

```go
type city struct{ Name string }

func main() {
	tools := tool.NewRegistry()
	weather := core.ToolDefinition{Name: "weather", Description: "The weather in a city.", SideEffect: core.SideReadExternal}
	if err := tool.Add(tools, weather, func(_ context.Context, _ tool.Call, in city) (string, error) {
		return "light rain in " + in.Name, nil
	}); err != nil {
		log.Fatal(err)
	}
	agent := runtime.Agent{Name: "assistant", Model: "qwen3-vl:2b", Provider: ollama.New("", nil), Tools: []string{"weather"}}
	o := runtime.NewOrchestrator(store.NewMemStore(), tools, []runtime.Agent{agent})
	for ev, err := range o.Run(context.Background(), runtime.Ask("assistant", "Do I need an umbrella in Hanoi?")) {
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(ev.Type, ev.Text())
	}
}
```

`Run` yields everything that happens as events, which are also stored: here in memory, and in
PostgreSQL with `pg.New` and `Migrate`. The run goes on when its reader leaves, and a workflow of several agents
is started the same way.

## Design docs

- [Requirements](requirement.md)
- [Domain model and state machines](docs/01-domain-model.md)
- [PostgreSQL schema sketch](docs/02-postgres-schema.sql)
- [Go interface contracts](docs/03-go-interfaces.md)
- [Contracts](docs/04-contracts.md)
- [Acceptance scenarios](docs/05-acceptance-scenarios.md)
- [Improvement checklist](docs/checklist.md)

## What is implemented

| Capability | Where |
| --- | --- |
| Core domain types, IDs, events, limits, usage, tool definitions | [core/types.go](core/types.go), [core/tool.go](core/tool.go) |
| Event-sourced in-memory store (sessions, runs, tasks, events, approvals, artifacts) with monotonic per-run sequence allocation under concurrency | [store/store.go](store/store.go) |
| PostgreSQL driver (pgx v5, pgxpool, versioned embedded migrations, run events and approval decisions pushed with `LISTEN/NOTIFY`, which needs a session-mode connection, not a transaction-mode pooler); needs the pgvector extension (`pgvector/pgvector:pg18`) | [store/pg/pg.go](store/pg/pg.go), [store/pg/notify.go](store/pg/notify.go) |
| Provider-agnostic model abstraction (`Provider` interface) | [model/model.go](model/model.go) |
| Mock provider for deterministic tests | [model/mock.go](model/mock.go) |
| Fixture recorder and request-matching replayer for real-model regression tests | [model/fixture.go](model/fixture.go) |
| Ollama provider (`/api/chat`) | [model/ollama/ollama.go](model/ollama/ollama.go) |
| OpenAI-compatible provider (`/chat/completions`; GLM, OpenAI, vLLM): tool-name mapping, reasoning, cached tokens, cost from configured prices | [model/openai/openai.go](model/openai/openai.go) |
| Retry with jittered backoff and `Retry-After` for transient provider errors | [model/retry.go](model/retry.go) |
| Streaming replies from both adapters; SSE `agent_message_delta` events with `?deltas=1` | [runtime/deltas.go](runtime/deltas.go), [api/server.go](api/server.go) |
| Go functions as tools, with the input schema taken from their types + builtin tools (`echo`, `uppercase`, `math.add`, `artifact.save`) | [tool/typed.go](tool/typed.go), [tool/builtin.go](tool/builtin.go) |
| Artifacts produced by tools and agents, linked to run, task, step and producing tool; versioned by name within a session; listed with `GET /v1/runs/{rid}/artifacts` and `GET /v1/artifacts/{aid}/versions`, downloaded with `GET /v1/artifacts/{aid}`; capped at `max_artifact_bytes` | [runtime/orchestrator.go](runtime/orchestrator.go), [api/server.go](api/server.go) |
| Agents defined per tenant over REST (`GET`/`PUT`/`DELETE /v1/agents`), next to the config file's | [runtime/agents.go](runtime/agents.go), [api/agents.go](api/agents.go) |
| Roles (`admin`, `operator`, `member`, `viewer`) on API keys, session participants (`owner`, `member`, `viewer`) and per-role event visibility | [policy/access.go](policy/access.go), [api/access.go](api/access.go) |
| Tool policy (allow / deny / approval, by tool name or side-effect level; per tenant (`tenant_tool_policies`); per-tool budgets and timeouts; `tool_policy` in the config file or a workflow) | [policy/policy.go](policy/policy.go) |
| Budget manager (model calls, tool calls, sub-agents, tokens, cost; per-tool calls, time and cost) | [policy/policy.go](policy/policy.go) |
| Tool credentials by name from a mounted secret directory or the environment (`tool.Call.Secrets`); secrets and secret-shaped values redacted from logs and trace errors | [tool/secrets.go](tool/secrets.go), [observe/redact.go](observe/redact.go) |
| Retention policy: idle sessions deleted with everything in them, and memories past an age (`retention` in the config file) | [runtime/retention.go](runtime/retention.go), [store/retention.go](store/retention.go), [store/pg/retention.go](store/pg/retention.go) |
| Optional encryption at rest of the Postgres columns holding conversation and tool data (`AGENT_LOOP_ENCRYPTION_KEYS`, AES-256-GCM, rotatable keys) | [store/pg/seal.go](store/pg/seal.go) |
| Prometheus metrics at `/metrics` (runs, model calls, tokens, cost, tools, queue depth, HTTP latency) | [observe/metrics.go](observe/metrics.go) |
| Loop / stall detector (identical tool calls, near-identical rejected answers, hand-back drafts and delegations, retry storms) that fails, pauses or asks approval for a run; approval past a cost threshold; idle-wait diagnostics (`idle_wait` events) | [policy/loop.go](policy/loop.go), [runtime/orchestrator.go](runtime/orchestrator.go) |
| Workflows as stage graphs (`depends_on`) with hand-backs to earlier stages, stop conditions, retries, stage/agent/tool timeouts, stage approval gates, and JSON Schema for input and stage outputs; agents delegating to child agents at runtime (`delegate` tool, depth-limited, waiting for the answer or in the background) and asking the session's people a question that the next posted message answers (`ask_human`); runs started by posting a message; agents and named workflow templates loaded from a JSON config | [runtime/workflow.go](runtime/workflow.go), [runtime/config.go](runtime/config.go) |
| Orchestrator with session history passed to every agent, sequential and parallel sub-agent stages, fan-in policies (`fail_fast`, `wait_all`, `best_effort`, `quorum`), parallel tool calls for read-safe tools, retries of idempotent tool calls that failed transiently, resuming interrupted runs after their last stored step without repeating a side effect (also on startup), a run queue shared by all processes with backpressure, runs that wait for a person without taking a process, concurrency limits per tenant/workflow/agent/tool, idempotent run start, cancellation | [runtime/orchestrator.go](runtime/orchestrator.go) |
| Long-term memory: `memory.save` / `memory.search` tools over embeddings (Ollama or OpenAI-compatible), scoped by session, project, workflow or tenant, with provenance; documents and text artifacts ingested over REST; pgvector in Postgres | [tool/memory/memory.go](tool/memory/memory.go), [api/memory.go](api/memory.go), [store/memory.go](store/memory.go), [store/pg/memory.go](store/pg/memory.go) |
| Compaction: summaries by a configured agent of older session messages at the start of a run, and of a task's older tool-loop rounds when they grow too long | [runtime/compaction.go](runtime/compaction.go) |
| Strict replay (rebuild terminal state from events) | [runtime/replay.go](runtime/replay.go) |
| Re-execution of a finished run from its recorded model requests/responses and tool results (`POST /v1/runs/{rid}/reexecute`) | [runtime/reexecute.go](runtime/reexecute.go) |
| REST + SSE API with `Last-Event-ID` resume and heartbeats; `/healthz` liveness and `/readyz` readiness (pings the store); read/idle timeouts and a 1 MiB request body limit (413) | [api/server.go](api/server.go) |
| OpenAPI 3.1 document served at `/v1/openapi.json`, each operation marked stable or internal | [api/openapi.json](api/openapi.json) |
| Embedded responsive debug console (served with `-debug`) for session resume, chat-style run testing, setup inspection, REST checkpoints, request logs, and HTTP SSE | [api/web/index.html](api/web/index.html) |
| MCP tools: servers over stdio or streamable HTTP, tools discovered and translated at startup and kept in step with the server, auth headers from the config file's `${VAR}`, reconnects, retries of idempotent calls, a circuit breaker; servers whose tools only one tenant sees (`tenant_mcp_servers`) | [tool/mcp/mcp.go](tool/mcp/mcp.go), [runtime/tenanttools.go](runtime/tenanttools.go) |
| OpenTelemetry traces of runs, stages, tasks (including delegated ones), model calls, tool calls and approval waits | [runtime/orchestrator.go](runtime/orchestrator.go) |
| HTTP server example: JSON logs (`log/slog`) to stdout, a run queue and leases so several replicas share one database and its work (`-owner`), graceful shutdown that hands runs over between steps on SIGINT/SIGTERM (`-shutdown-timeout`) | [cmd/agent-loop/main.go](cmd/agent-loop/main.go) |
| Programmatic example: planner -> parallel researchers -> synthesizer + replay | [cmd/example-workflow/main.go](cmd/example-workflow/main.go) |

Both the in-memory store and the PostgreSQL driver implement
the aggregate `store.Store` interface, so `runtime` and `api` are
driver-agnostic.

## Run it

Default test suite: unit tests, fuzz seeds and end-to-end scenarios
replayed from output recorded on `gemma4:e2b-it-qat`, `qwen3-vl:2b`,
`ministral-3:3b` and `z-ai/glm-5.3`, including image input. It needs no external
services and runs in CI:

```sh
make test   # go test -race -count=1 ./...
```

[.claude/skills/testing/SKILL.md](.claude/skills/testing/SKILL.md) explains
which tier a test belongs in, and how to fuzz (`make fuzz`) and re-record the
scenario fixtures from a live model (`make record-docker-ollama`,
`make record-host-ollama`, or `make record-openai` for a hosted API).

Programmatic workflow demo:

```sh
go run ./cmd/example-workflow
```

HTTP server with mock provider:

```sh
go run ./cmd/agent-loop -debug -trust-identity-headers
# open http://localhost:8080/ for the debug console
# then in another shell
curl -X POST http://localhost:8080/v1/sessions -d '{"title":"demo"}'
# -> {"session_id":"…"}
curl -X POST http://localhost:8080/v1/runs \
  -H 'Content-Type: application/json' \
  -d '{"session_id":"<id>","workflow":{"name":"wf","stages":[{"name":"reply","kind":"sequential","agents":[{"name":"echo","prompt":"Say hi"}]}]}}'
# subscribe to events
curl -N http://localhost:8080/v1/runs/<run_id>/stream
```

Without `-config` (or `AGENT_LOOP_CONFIG`) the server has one `echo` agent. `-config agents.json`
replaces it with the agents, named workflow templates and MCP servers in that file, which also sets
the tool policy, run limits, worker pool and the other deployment settings, with `${VAR}` read from
the environment; a run can then start a template by name:

```sh
curl -X POST http://localhost:8080/v1/runs \
  -H 'Content-Type: application/json' \
  -d '{"session_id":"<id>","template":"research","input":{"question":"Why is the sky blue?"}}'
```

The workflow and config formats are in
[docs/04-contracts.md](docs/04-contracts.md) §3 to §5. A failed, timed-out or
paused run can be resumed with `POST /v1/runs/<run_id>/resume`, with higher `limits` if a budget ran out.

To export traces, point the server at an OTLP/HTTP collector, for example a local Jaeger:

```sh
docker run -d --rm -p 16686:16686 -p 4318:4318 jaegertracing/jaeger:2.10.0
OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318 OTEL_SERVICE_NAME=agent-loop \
  go run ./cmd/agent-loop -trust-identity-headers
# traces at http://localhost:16686
```

The server refuses to start until you choose how `/v1` requests are
authenticated. In production set `AGENT_LOOP_API_KEYS` to comma-separated
`[<role>:]<tenant>:<principal>:<key>` entries, where tenant and principal are UUIDs and the role is
`admin`, `operator`, `member` (the default) or `viewer`; clients send `Authorization: Bearer
<key>` (SSE clients may pass `?access_token=<key>` instead), and the key alone
decides the tenant, principal and role. `-trust-identity-headers` takes them from
`X-Tenant-ID`, `X-Principal-ID` (UUIDs) and `X-Role` (default `admin`) unchecked, for local
development only. `/healthz`, `/readyz`, `/metrics`, `/v1/openapi.json` and, with `-debug`, the
console at `/` and `/ui/` need no key. Tools read their credentials by
name from the files of `AGENT_LOOP_SECRETS_DIR` (`<tenant>/<name>`, else `<name>`) or, without it,
from `AGENT_LOOP_SECRET_<NAME>` variables; those secrets, the API keys and other known credentials
are redacted from logs and trace errors, as are the config file's `redact` patterns.

Admins and operators act on every session of their tenant; members and viewers only on the
sessions they participate in. Whoever creates a session owns it and adds others as `owner`,
`member` or `viewer` (`PUT /v1/sessions/{sid}/participants/{pid}`). Each role reads the event
visibilities that `visibility` in the `-config` file gives it (members and viewers: `public` and
`participant`; operators also `internal` and `audit`; admins also `hidden_reasoning` and hidden
payloads). [docs/04-contracts.md](docs/04-contracts.md) §1 has the full rules.

The debug console is served by the same Go binary and has no separate
frontend build step. It can create or resume sessions, send human
messages, start agent runs, inspect current agent and tool setup, poll
run state, list run events, cancel runs, resolve approval IDs, call
`/healthz`, and subscribe to run events through HTTP SSE with
`Last-Event-ID` resume. When the server checks API keys, enter one in the
console's key field; it is kept in the browser's local storage. The console also includes REST/SSE checkpoint
coverage and an advanced log tab showing raw request headers, request
bodies, responses, and stream activity.

The console and the debug-only setup endpoints below are served only with
`-debug`, because they expose agent instructions:

```sh
curl http://localhost:8080/v1/debug/agents
curl http://localhost:8080/v1/debug/tools
```

PostgreSQL integration tests (behind the `pg` build tag):

```sh
docker run -d --rm --name agentloop-pg \
  -e POSTGRES_PASSWORD=postgres -e POSTGRES_DB=agentloop \
  -p 5432:5432 pgvector/pgvector:pg18

AGENT_LOOP_PG_DSN='postgres://postgres:postgres@localhost:5432/agentloop?sslmode=disable' \
  go test -tags=pg -race -count=1 ./store/pg/...
```

The driver embeds the numbered migrations in
[store/pg/migrations/](store/pg/migrations/). `Migrate(ctx)`, which
`cmd/agent-loop` runs at startup, applies the ones newer than the latest
version in `schema_migrations`. A schema change is a new numbered file;
applied files are never edited. Without `AGENT_LOOP_PG_DSN` set the tests
skip cleanly.

Docker Compose REST integration stack:

Quick shortcuts are available in [Makefile](Makefile): `make api-local-docker-ollama`,
`make api-local-host-ollama`, `make test-local`,
`make test-stack-docker-ollama`, and `make test-stack-host-ollama`.

```sh
# Host ports are prefixed with 4 to avoid common local conflicts:
# API http://localhost:48080, Postgres localhost:45432, Ollama localhost:41434
OLLAMA_MODEL=gemma4:e2b-it-qat \
   docker compose -f docker-compose.test.yml up --build \
   --abort-on-container-exit --exit-code-from rest-test rest-test

docker compose -f docker-compose.test.yml down
```

If `docker compose ps` does not show `api` immediately, check
`docker compose -f docker-compose.test.yml ps -a`: the API intentionally
stays in `Created` until `ollama-pull` exits successfully. Pulling
`gemma4:e2b-it-qat` can download a multi-GB model layer on first run.

The compose stack starts PostgreSQL 18, can talk to either the bundled
`ollama/ollama:latest` service or an external Ollama endpoint, pulls the
configured model, runs the API against Postgres and Ollama, and then
executes the REST integration test with the `rest` build tag.

Default bundled Ollama flow:

```sh
OLLAMA_MODEL=gemma4:e2b-it-qat \
   docker compose -f docker-compose.test.yml up --build \
   --abort-on-container-exit --exit-code-from rest-test ollama rest-test
```

On macOS, the bundled Dockerized Ollama instance runs inside Docker's Linux
VM and does not use Apple GPU acceleration. For faster local testing, run
Ollama natively on the host so it can use Metal, then point the test stack
at `host.docker.internal`:

```sh
ollama serve
ollama pull gemma4:e2b-it-qat

OLLAMA_MODEL=gemma4:e2b-it-qat \
OLLAMA_HOST=http://host.docker.internal:11434 \
OLLAMA_BASE_URL=http://host.docker.internal:11434 \
   docker compose -f docker-compose.test.yml up --build \
   --abort-on-container-exit --exit-code-from rest-test postgres ollama-pull rest-test
```

The API server also understands these local testing environment variables
outside Compose:

```sh
AGENT_LOOP_PG_DSN='postgres://postgres:postgres@localhost:45432/agentloop?sslmode=disable' \
OLLAMA_BASE_URL='http://localhost:41434' \
OLLAMA_MODEL='gemma4:e2b-it-qat' \
OLLAMA_TIMEOUT_SECONDS=900 \
go run ./cmd/agent-loop -addr :8080 -debug -trust-identity-headers

# or a hosted OpenAI-compatible API instead of Ollama (cp .env.example .env and fill it in;
# OLLAMA_EMBED_MODEL or LLM_EMBED_MODEL there also enables the memory.save/memory.search tools):
set -a && . ./.env && set +a && go run ./cmd/agent-loop -debug -trust-identity-headers

# encrypt conversation and tool data in Postgres; list new keys first and keep old ones listed:
AGENT_LOOP_ENCRYPTION_KEYS="k1:$(openssl rand -base64 32)" go run ./cmd/agent-loop -debug -trust-identity-headers

AGENT_LOOP_REST_URL='http://localhost:8080' \
AGENT_LOOP_REST_TIMEOUT=900 \
go test -tags=rest -count=1 ./api
```

## Continuous integration

[`.github/workflows/ci.yml`](.github/workflows/ci.yml) runs
[`scripts/check.sh`](scripts/check.sh) on every push to main and every PR; run it
before a commit. It covers formatting, vet, staticcheck, which package may import
which, file sizes, known vulnerabilities, the race-enabled tests, the example
workflow and the Postgres tests.

## Gaps closed vs the original docs

While implementing, the following gaps in `requirement.md` and `docs/`
were resolved in code:

1. **Concrete REST contract** — [api/openapi.json](api/openapi.json) is the REST contract
   ([docs/04](docs/04-contracts.md) §1).
2. **CI-friendly persistence** — an in-memory `EventStore` /
   `RunStore` / `TaskStore` / `ApprovalStore` / `ArtifactStore` that
   satisfies the same interfaces a Postgres driver would. Tests run
   without external services.
3. **Per-run sequence allocator** — sequence numbers are assigned
   atomically inside `Append`, so concurrent goroutines produce a
   strict total order. Verified by `TestEventSequenceIsMonotonicUnderConcurrency`.
4. **Loop / stall detector algorithm** — a counter on
   `(tool, hash(input))` per run; word-set similarity between the rejected
   answers of one agent task, the drafts a hand-back returns, and the tasks one
   agent delegates; and task and tool-call retries within a sliding window. Verified by
   `TestLoopDetectorTripsOnRepeats`, `TestNearIdenticalRepliesFailTheRun`,
   `TestNearIdenticalHandBackDraftsFailTheRun`, `TestRepeatedDelegationFailsTheRun`
   and `TestRetryStormFailsTheRun`.
5. **Replay scope** — strict replay rebuilds the terminal state from
   events; re-execution runs the run again on its recorded model and
   tool outputs and fails on the first request that was never recorded.
6. **Concurrent tool group ordering** — parallel-safe tool calls are
   dispatched concurrently but ordered by ordinal before reply messages
   are appended, so persisted history is deterministic.
7. **Single-tenant ergonomics** — `core.DefaultTenant` and
   `core.DefaultPrincipal` let single-tenant deployments ignore tenant
   headers; the data model still carries tenant IDs everywhere.

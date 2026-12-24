# Go Packages and Ports

What each package is for, what an implementation of a port must do, and what the runtime expects
from the code around it. Signatures are in the code: `go doc ./runtime Orchestrator`, for example.

## Packages

| Package | Holds |
| --- | --- |
| `core` | IDs, events, limits, usage and tool definitions, which every other package shares |
| `runtime` | Workflows and agents, and the `Orchestrator` that queues, runs, resumes and re-executes them |
| `store`, `store/pg` | The persistence ports with an in-memory store, and the PostgreSQL one |
| `store/storetest` | The conformance checks every store must pass |
| `model`, `model/ollama`, `model/openai` | The provider port with a scripted mock, recorded replies and retries, and its adapters |
| `tool`, `tool/mcp`, `tool/memory` | The tool registry, the tools of MCP servers, and the memory tools |
| `policy` | Roles, visibility, tool policies, budgets, concurrency bounds and loop detection |
| `api` | REST, SSE, authentication and the debug console |
| `observe` | Metrics, and redaction of secrets |

Dependencies point inward to `core` and the ports. `scripts/imports.sh` holds the map and fails on
an import outside it; only the binaries in `cmd/` know the adapters.

Everything that blocks takes a `context.Context` and returns when it is done.

## Orchestrator

`runtime.NewOrchestrator(store, tools, agents)` sets defaults; its fields are the deployment's
settings, which `Config.Apply` fills from a config file ([04-contracts.md](04-contracts.md) §4).

- `Run` starts a run and yields its events until it ends or is paused; `Ask` makes the input for one
  agent and one prompt. `StartRun` and `Wait` are the two halves for a caller that does not want the
  events. A run's limits are what it asks for, then `DefaultLimits`, then built-in defaults, capped
  at `MaxLimits`.
- `PostMessage` stores a person's message together with what it does: it answers the session's
  oldest open `ask_human` question, or else tells the agents of its unfinished run; with `Run` set it
  starts that run instead. An error means that nothing was stored, unless the connection to the store
  was lost during the commit; a run's idempotency key makes trying again safe.
- `Resume` continues a run that failed, timed out or was paused; the limits given replace the
  run's, capped at `MaxLimits`. `Cancel` stops one, wherever it executes. Both record who asked.
- `ReExecute` runs a finished run again as a child run, answering model and tool calls from its
  recorded outputs, and waits for the copy's result.
- `Serve` claims queued and abandoned runs, whichever process started them, until its context ends:
  every process of a deployment should call it. `Recover` does so once. `Shutdown` hands this
  process's runs over between two steps. `Owner` names the process in leases and must be unique
  among those running.
- `PutAgent`, `ListAgents` and `DeleteAgent` manage a tenant's own agents, which run on `Provider`
  and `Model` or one of `Providers`. `TenantTools` adds tools only a tenant's runs see, replacing
  shared ones of the same name, and `TenantPolicies` a tool policy on top of `Policy`.
- `Retention` sets how long idle sessions and memories are kept; `Purge` applies it once and
  `KeepPurging` periodically.

## Store

`store.Store` is what `runtime` and `api` need: the ports below and `Ping`, which `/readyz` calls.
A new store passes `store/storetest`.

- `Commit` stores one `Change`, a step of a run, whole or not at all, and returns its events with
  their sequences. `Token` is the writer's claim of the run: a change made with a claim that was
  lost stores nothing and gives `ErrClaimLost`. Token 0 is for writers that do not execute the run.
  A change that creates a run only `WhenIdle`, applies `WhileUnfinished`, gives the run up only
  `WhileOpen` approvals are undecided, or answers an approval that is no longer open is refused.
- Events get a sequence per run and one per session, and none is visible before one with a lower
  sequence. `Subscribe` delivers a run's events after a
  sequence in order until its context ends or it is stopped. A subscriber of the in-memory store
  that falls behind loses events and must read them with `ListRunEvents`.
- `NextRun` claims the run that is next for a worker: of the tenant with the fewest runs executing,
  the one queued longest, within the worker's caps. `WatchRuns` signals when there may be one.
  `ClaimRun` claims a given run unless a process's lease has not passed (`core.ErrConflict`). A claim
  says how many claims in a row before it ended without a release or a stored model or tool result.
  `RenewClaim` extends the lease and reports whether cancellation was requested. Leases follow the
  store's clock.
- `ResolveApproval` gives `core.ErrConflict` for an approval that is resolved or has expired.
  `ListApprovals` pages in creation order, and leaves expired ones out of the `requested`.
- `CreateSession` makes the creator the session's owner.
- `PutArtifact` numbers each artifact 1 + the latest of its name in the session. `PutMemories` stores
  all or none.
- `SearchMemories` returns the tenant's memories made with the query's embedding model that are
  tenant-scoped or in the query's session, project or workflow, nearest first by cosine similarity.
- `PurgeSessions` deletes every session idle since a time whose runs have ended or are paused, with
  everything in it.

`pg.Store.Sealer`, when set, encrypts what people, models and tools said (the columns marked sealed
in [02-postgres-schema.sql](02-postgres-schema.sql)) with AES-256-GCM under its first key, and opens
values sealed under any of its keys; without the key a read gives `pg.ErrSealed`.

## Model provider

A `model.Provider` answers a `ChatRequest` and says what a model can do, so that a request it
cannot serve fails before the call. One that is also a `Streamer` reports the reply while
generating it, and the runtime then streams. An `Embedder` turns texts into vectors.

- `Parameters` are `temperature`, `top_p`, `max_tokens`, `seed` and `stop`, which a provider maps to
  its own names; others go through as they are, on Ollama among its `options`.
- `Message.Thinking` is the model's reasoning; it never reaches a public event.
- `Usage` counts what the call used; the runtime charges it to the run's budget.
- A non-2xx answer is a `StatusError`. `WithRetry` retries transient ones, a stream only before its
  first fragment.
- `Recorder` saves a live provider's exchanges, and `Replayer` answers matching requests from them,
  ignoring IDs and the model name, so tests run on real model output without a model.

## Tools

`tool.Add` registers a Go function as a tool. The input schema comes from its input type, whose
fields are required unless `omitempty` and described by a `jsonschema:"..."` tag; other fields are
refused. `InputSchema` in the definition, when set, is used instead. A function that returns a
`tool.Result` can also store artifacts and report a cost. `Registry.Register` takes a definition and
an `Executor` as they are. Both refuse a schema that is invalid or references another document.

- `Call.IdempotencyKey` is the same each time a call is repeated, by a retry or after its process
  stopped: a tool that changes something outside should pass it on.
- `Call.Secrets` gives credentials by name for the call's tenant; what it returns is redacted from
  logs and traces. `DirSecrets` reads `<Dir>/<tenant>/<name>` or `<Dir>/<name>`, never outside `Dir`;
  `EnvSecrets` reads `<Prefix><NAME>`, where any character but a letter or digit becomes `_`.
- `ErrTransient` marks an error worth retrying.
- An `mcp.Client` registers its server's tools as `<server>.<tool>` and keeps them in step: when the
  list changes, and after each reconnect, it registers new and changed tools and unregisters the
  dropped ones. After repeated failures it refuses calls for a while with `ErrCircuitOpen`.

## Authentication

`api.Server.Auth` is an `Authenticator`: it resolves a request to an `Identity` (tenant, principal
and role), or an error, which answers 401. `APIKeys` reads `Authorization: Bearer <key>`, and
`HeaderIdentity` trusts headers, for local development. `policy.Access` combines the tenant role
with the caller's role in a session, and `Server.Visibility` says which events each role reads.

## Observability

Logs go to the `log/slog` loggers in `Orchestrator.Log` and `api.Server.Log`. An `observe.Redactor`
replaces registered secrets, unless they are under six bytes, and pattern matches with `[REDACTED]`
in logs, span errors and failed tool calls. Metrics go to an `*observe.Metrics`, of which a nil one
records nothing, and are served at `GET /metrics` in the Prometheus text format:

| Metric | Labels |
| --- | --- |
| `agentloop_runs_finished_total` | `status` |
| `agentloop_run_duration_seconds` | |
| `agentloop_runs_queued`, `agentloop_runs_executing` (gauges) | |
| `agentloop_model_calls_total` | `model`, `outcome` (`ok`, `error`) |
| `agentloop_model_call_duration_seconds` | `model` |
| `agentloop_tokens_total` | `model`, `type` (`prompt`, `completion`) |
| `agentloop_cost_units_total` | `model` |
| `agentloop_tool_calls_total` | `tool` (`unknown` for calls to unregistered tools), `outcome` (`ok`, `error`; refused calls are errors) |
| `agentloop_tool_call_duration_seconds` | `tool` |
| `agentloop_task_retries_total` | `agent` |
| `agentloop_http_request_duration_seconds` | `route` (mux pattern), `code` |

`runtime.Orchestrator.Tracer` (OpenTelemetry; `NewOrchestrator` takes the global provider, which
records nothing until one is set) records a span tree per run: `run <workflow>` > `stage <name>` >
`task <agent>` > `chat <model>` and `execute_tool <tool>`, plus `await_approval`. A delegated
task's span is a child of the caller's `execute_tool delegate` span. Spans carry the run, task and
step IDs, and model spans the token counts. `cmd/agent-loop` exports them over OTLP/HTTP when
`OTEL_EXPORTER_OTLP_ENDPOINT` or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` is set (the other standard
`OTEL_*` variables apply), and its run logs carry `trace_id`.

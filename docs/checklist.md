# Improvement Checklist

What to improve next in how agents are orchestrated, from comparing this framework with similar
projects (December 2026) and testing its behaviour against theirs. Finished items are deleted from
this list. An item is worth doing only if it keeps the core values: **simple**, **Go for
concurrency**, **PostgreSQL for everything it can do**.

## What the comparison shows

The shape is right. Agents called as tools (`delegate`), a small stage graph stored as data, an
append-only event log and leases in Postgres are where other projects arrived after trying more
complicated designs. The gaps are in what happens when a process stops, when a run waits for a
person, and when someone wants to change a run that is already going.

| Project | What it teaches |
| --- | --- |
| [LangGraph](https://docs.langchain.com/oss/python/langgraph/fault-tolerance.md) | An idempotency key must be stored before the side effect, or a retry charges twice. A session that already has a run needs a [stated rule](https://docs.langchain.com/langsmith/double-texting.md) for the next one. |
| [docker-agent](https://github.com/docker/docker-agent/blob/main/docs/guides/durable-runtime/index.md), [pi-durable](https://www.npmjs.com/package/@earendil-works/pi-durable) | Resume at the step. A tool call that started and has no result runs again only if it is idempotent; otherwise the model is told it was interrupted. Repeated crashes end the run. |
| [DBOS](https://docs.dbos.dev/explanations/concurrent-executions), [Absurd](https://earendil-works.github.io/absurd/) | Every claim gets a new token, checked in the same transaction as each write, so a stalled process cannot write over its successor. A sleeping task is only a row with a later start time. |
| [River](https://github.com/riverqueue/river/blob/master/CHANGELOG.md) | A Go queue on `FOR UPDATE SKIP LOCKED`. A `LISTEN` connection can go silent without an error, so it needs a ping with a timeout. |
| [OpenAI Agents SDK](https://github.com/openai/openai-agents-python/blob/main/docs/human_in_the_loop.md) | A run waiting for approval is stored data, not a blocked process. |
| [Anthropic's research system](https://www.anthropic.com/engineering/multi-agent-research-system), [Claude Managed Agents](https://platform.claude.com/docs/en/managed-agents/budgets) | A lead that blocks on its sub-agents is the bottleneck and cannot steer them. A spent budget pauses the run, and raising it continues. |
| [Genkit Go](https://github.com/firebase/genkit), [ADK Go](https://github.com/google/adk-go), [Eino](https://github.com/cloudwego/eino) | A tool is a typed Go function whose schema comes from its types. Eino now marks [agent transfer, workflow agents and the supervisor](https://www.cloudwego.io/docs/eino/release_notes_and_migration/eino_v0.9._agentic-runtime/eino_v0.9_migration_notes/) "not recommended". |
| [Scaling Agent Systems](https://arxiv.org/abs/2512.08296) | Several agents did up to 81% better than one on work that splits, and up to 70% worse on sequential work. Measure before adding agents. |

## Checklist

Do the groups in order; each relies on the ones before it. **Blocker** marks what must be done before
a production deployment. *Tested* means a throwaway test showed the behaviour; *read* means it was
found in the code. Sizes: S under a day of a person's work, M a few days, L a week or more.

### 1. A restart never loses or repeats work

- [ ] **Blocker: stop when an event cannot be stored** (S, tested). `appendEvent` logs a failed write
  and carries on: a run whose tool results were never stored still ended `succeeded`. A failed write
  must stop the run, and `tool_call_started` must be stored before the tool runs.
- [ ] **Blocker: fence every write of a run by its lease** (M, read). Only the final status is checked,
  so a stalled process can keep writing after another took its run over. Give each claim a new token
  and check it in the transaction of each event, task, message, artifact, approval and usage write.
- [ ] **Blocker: resume inside a task** (L, tested). An interrupted task starts again from its first
  model call, so an ordinary restart ran a refund tool twice. Rebuild the conversation from the stored
  model responses and tool results and continue after the last step that finished; compacted tasks
  continue from their summary.
- [ ] **Blocker: settle tool calls that were cut off** (M, tested). The repeated refund had a new
  idempotency key, so the payment service could not recognise it. On resume, a call that started and
  has no result runs again with its recorded key if the tool is idempotent or conditionally so;
  otherwise the model gets "interrupted, outcome unknown".
- [ ] Store what belongs together in one transaction (M, read). A finished task is four separate writes
  (event, message, task, event), and a run's status and its event are two; a crash between them
  repeats a message or leaves a status no event explains.
- [ ] Stop a run that keeps killing its process (S, read). Each takeover starts a new
  task, so only the sub-agent budget (16 by default) ends it, one dead process at a time; resuming
  inside a task removes even that. Count takeovers without progress, not counting graceful shutdowns,
  and fail the run at 5.
- [ ] Resume with the agents the run started with (S, read). The workflow is stored with the run but the
  agent definitions are not, so editing an agent changes runs already going.

### 2. Waiting for a person costs nothing

- [ ] **Blocker: keep approvals and questions across a restart** (M, tested). A restart, even a graceful
  one, cancels them: the person's approval is refused with a conflict and they are asked again.
- [ ] Park a waiting run (L, tested). It holds its goroutine, lease and slot, so with one slot the next
  run stayed queued. Release all three, and requeue the run in the transaction that stores the answer.
- [ ] Stop the run's clock while it waits (S, tested). `max_runtime` is 5 minutes by default and an
  approval stays open for 15, so the run times out before the person must answer.
- [ ] Ask for all the approvals of one model reply at once (S, tested). Two gated calls are asked one
  after the other, and calls that need no approval wait for them too.

### 3. Postgres is the queue

- [ ] Let any process take the next run (L, tested). Queues are in each process's memory: one replica
  refused a run as overloaded while another was idle. Queue on the `runs` table and claim with
  `FOR UPDATE SKIP LOCKED`; `NOTIFY` only wakes the claimers. `MaxQueuedRuns` counts the table.
- [ ] Make tenant and workflow limits hold across processes (M, read). `per_tenant: 8` on three replicas
  allows 24. Count running runs when claiming, and take tenants in turn so one cannot starve the rest.
- [ ] Recover only what needs it (S, read). Every process reads every unfinished run, its workflow and
  input included, each lease period, and no index on `runs` covers status. Select expired leases only,
  with a partial index.
- [ ] Hand runs over at a step boundary on shutdown (S, read). Shutdown waits for whole runs, then cuts
  off calls that are already paid for. Stop each run after its current model call or tool batch.
- [ ] Ping the `LISTEN` connection, with a timeout (S, read). If it goes silent without an error, events
  and approvals arrive only through the 5-second recheck and nothing reports it.

### 4. Steer a run that is going

- [ ] Deliver a message to a running run (M, tested). "STOP, wrong customer", posted while a run waited
  for approval, was stored but the model never saw it. Store it as input of the run and add it at the
  end of the conversation before the next model call, and once more before an answer is final.
- [ ] Delegate without blocking (L, read). Add `background` to `delegate`, returning a task ID, with
  tools to check, wait for, message and cancel that task. The answer reaches the parent as such a
  message, and a parked parent gives up its slot.
- [ ] Pause at a spent budget instead of failing (M, read). Use the existing `paused` status, record why
  it stopped, and let a resume raise the limits up to the server's maximum.
- [ ] Answer when the tool loops run out (S, tested). After `max_tool_loops` (4 by default) the task fails
  and its work is lost. Make one last model call without tools and mark the answer partial.
- [ ] Decide hand-backs on a field, not a regexp (S, read). "REJECTED" at the start of free text is
  fragile. Let `hand_back` and `stop_when` test a value of the stage's JSON output.
- [ ] Say what a second run in a busy session does (S, read). Today both run at once and neither sees
  the other. Add `on_active`: `parallel` (as now, the default), `enqueue`, `reject` or `interrupt`.

### 5. Less to write and less to read

- [ ] Typed tools (M, read). A tool needs hand-written JSON Schema and decodes its own JSON. Add
  `tool.New(name, description, func(ctx, In) (Out, error))`, deriving both schemas from the types; keep
  the raw form for MCP.
- [ ] Hello world in 30 lines (S, read). The example needs a store, registry, orchestrator, session and
  workflow. Add one call that runs one agent on a prompt and yields its events as an `iter.Seq2`.
- [ ] Durations as `"30s"` (S, read). Config, workflows and limits take nanoseconds
  (`"max_runtime": 1800000000000`). Accept strings everywhere, and keep reading stored numbers.
- [ ] Model settings per agent (M, read). `ChatRequest.Parameters` exists but the runtime never sets it,
  so no agent can choose a temperature or output cap, and all share one provider. Add `parameters` and
  named `providers` to the config, so a strong lead can use cheap workers.
- [ ] Split `runtime/orchestrator.go` (M, read). Its 2,559 lines hold the queue, leases, the agent loop,
  tools, approvals and events. Move each to its own file without changing behaviour, and build events
  in one helper. Do it just before the group that would otherwise add to it.
- [ ] Make the design docs match the code (M, read). 15 of the 26 tables in `02-postgres-schema.sql` are
  in no migration, `01-domain-model.md` describes entities that do not exist, `03-go-interfaces.md`
  lists interfaces such as `Scheduler`, and the README and `04` still tell the project's history.
  Describe only what exists.

### 6. Know that it works

- [ ] A small `eval` command (M). Run recorded cases several times against a live model, check the end
  state in code, and report success, tokens, cost and time for two configurations side by side, one of
  them a single agent. Whether to add agents then becomes a measurement.
- [ ] Store a model request once (M, tested). Each call stores the whole conversation again: 30 tool
  calls with 4 KB inputs stored 2.1 MB. Store what each call added.
- [ ] Tell a store failure from a bad request (S, read). `POST /v1/runs` answers both with 400, so clients
  do not retry an outage.
- [ ] A request ID on REST errors and logs (S, read).

## Waiting for evidence

| Item | Do it when |
| --- | --- |
| Batch `NOTIFY`s after commit | A load test shows its commit lock limits throughput; [DBOS measured it](https://dbos.dev/blog/postgres-listen-notify-scalability) on much busier servers. |
| Scheduled runs | Someone needs them. One table, and a run idempotency key of (schedule, tick), so no leader is needed. |
| Fork a run from an earlier step with changed input | Debugging needs more than re-execution. |
| A native Anthropic adapter with prompt-cache control | An agent runs on Claude; cached tokens are already counted. |
| MCP questions to the user (`input_required`) through `ask_human`; MCP tasks | A server we use needs them. |
| Object storage for large artifacts; partitions of `run_events`; a vector index on `memories` | The table's size becomes a measured problem. |
| An A2A adapter | Another organisation's agent must call ours, or ours theirs. |

## Decided against

| Not taking | Why |
| --- | --- |
| Redis, a broker or a separate workflow server | Leases, claims and wake-ups fit in Postgres. |
| Replaying workflow code (Temporal, DBOS) | It puts determinism and versioning rules on every user; a stage graph stored as data needs none. |
| Shared-state graphs with reducers (LangGraph) | Most of that machinery merges concurrent writes; stages with explicit outputs have none to merge. |
| A copy of the whole state at each step | Storage grows with the square of the run; the event log already holds the changes. |
| Swarms, agent-held locks, an LLM manager as the default | [Cursor dropped](https://cursor.com/blog/scaling-agents) peer agents, and [Mastra deprecated](https://mastra.ai/reference/migrations/network-to-supervisor) its LLM router. |
| Handoffs that share or rewrite the whole transcript | Eino advises against the first, and OpenAI reverted the second as a default. |
| Workflow scripts written by the model | They need an interpreter and a sandbox. A model can write our JSON stage graph instead. |

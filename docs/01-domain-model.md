# Domain Model

What the runtime stores and how each thing changes. Columns are in
[02-postgres-schema.sql](02-postgres-schema.sql); what clients and tools can rely on is in
[04-contracts.md](04-contracts.md).

## Tenant and principal

A tenant is the isolation boundary for everything below. A principal is whoever acts: a person, a
service, an agent or the runtime itself. Both are only IDs, which the authenticator gives with the
principal's role in the tenant; there are no tables of them.

## Session

A session is a long-lived conversation. It owns its messages, runs, artifacts, participants and
session memories. Its `project` is an optional label that sessions share and project-scoped memory
follows. That is not an access boundary: anyone who may create a session can give it any project
label, and so read and write that project's memory through its agents and ingestion.

A session's participants each have a role in it: `owner` (also manages participants), `member`
(posts messages, starts and steers runs, resolves approvals) or `viewer` (reads). Its creator is its
first owner. A principal's tenant role (`admin`, `operator`, `member`, `viewer`, fixed by its API
key) decides whether participation matters: admins and operators act on every session of the
tenant, members as their session role allows, viewers only read.

Sessions are never closed. The deployment's retention policy deletes them: `retention.sessions`
deletes a session in which nothing happened for that long (no event, no memory saved to it) and
whose every run has ended or is paused, with everything in it, and `retention.memories` deletes
memories that old. Nothing is kept of them, so their runs can no longer be replayed or audited.

## Agent

An agent is a configured reasoning unit, not an execution instance: a `name`, `role`,
`instructions`, `model` with its `provider` and `parameters`, the `tools` it may call, the
`children` it may delegate to (in the `background` if set), `max_tool_loops`, a per-attempt
`timeout` and whether it may `ask_human`.

Agents come from the server's config file, shared by every tenant and changed only by a restart,
or from a tenant: defined over the API by its admins, stored as JSON with a `version` that each
change increments, and visible to that tenant's runs only. A tenant's agent cannot take a
configured agent's name.

Rules:
- A run stores the definitions of the agents its workflow can reach when it starts, and resumes with
  them. Re-execution uses the current definitions.

## Workflow

A workflow is a graph of stages (see [04-contracts.md](04-contracts.md) §3). Each stage names its
agents and may declare its dependencies, a retry policy, a timeout, a hand-back to an earlier stage,
a stop condition, an output schema and approval gates. An agent can delegate further at runtime
within the limits of the run.

A client sends the definition with the run or names a template of the server's config file. Templates
have no version: a run stores the definition it started with.

## Run

A run is one execution of a workflow in a session, with its limits, its usage and who started it.

```text
queued -> running
running -> succeeded | failed | timed_out
running -> awaiting_approval -> running    # everything it does waits for people
running -> paused -> queued                # a loop or a spent budget; a person resumes it
queued | running | awaiting_approval | paused -> canceled
failed | timed_out -> queued               # a person resumes it
queued | running | awaiting_approval -> running   # another process goes on with it
```

Rules:
- A run is resumable when no process holds its lease and it is unfinished, paused, failed or timed
  out. Every process claims the unfinished runs that nobody holds, but leaves paused ones to a human.
  A run that only waits for people is held by nobody.
  Resuming reuses the outputs of its completed stages and tasks, continues interrupted and failed
  tasks after their last stored step under the same task ID, and keeps its open approvals.
  Succeeded and canceled runs are final.
- Each claim of a run has a token higher than the one before, and only the holder of the last one can
  write to the run.

## Task

A task is one agent working on one prompt. It is `running` from its start and ends `completed` or
`failed`; a canceled run fails its open tasks.

- A stage's agents are tasks at depth 0. A task an agent delegates has the calling task as its parent
  and one more level of depth, capped by the run's `max_depth`.
- A task ends after the tasks its agent delegated.
- A retry of a failed task is a new task with the next `attempt` number.

A step is one model call, tool call or approval within a task. It is only a `step_id` that its
events share, and the idempotency key of a tool call.

## Event and message

The events are the history of a run, append-only and the source of truth: runs, tasks and approvals
are projections of them, stored in the same transaction. A message is what a person or an agent
said, as later runs of the session see it.

Event types:
- `human_message_created`, `agent_message_created`
- `task_message_created`: from one agent of a run to another
- `model_call_started`, `model_call_completed`
- `tool_call_scheduled`, `tool_call_started`, `tool_call_completed`
- `approval_requested`, `approval_resolved`
- `task_spawned`, `task_completed`
- `run_state_changed`
- `snapshot_created`, `artifact_created`
- `system_event_recorded`: a decision of the runtime, such as a hand-back, named by its `event`
- `error_recorded`

Visibility classes, which the deployment's `visibility` setting gives to roles:
- `public`: what agents answered, and how the run goes
- `participant`: what people said, approvals, artifacts and why a run failed
- `internal`: the steps in between
- `audit`: who canceled a run, and detected loops
- `hidden_reasoning`: a role that reads it also gets the hidden payloads, which hold model requests,
  replies and tool output

Rules:
- Events of a run share the run ID as correlation ID; an agent task's events name its `task_spawned`
  event as parent, and a step's events name the step's previous event as cause.
- Every event names its actor: the principal behind a request, the agent whose task caused it, or
  the system principal for the runtime's own actions.
- Events are ordered by `sequence` within a run and by `session_sequence` within a session.

## Tool

A tool is a Go function or a tool of an MCP server. Its definition says how it may be used:
- `side_effect`: `none`, `read_external`, `write_internal`, `write_external` or `dangerous`, which
  tool policies decide by
- `idempotency`: `idempotent` and `conditionally_idempotent` calls may be repeated, after a transient
  failure or when their process stopped, with the same idempotency key
- `concurrency`: `parallel_read` and `parallel_isolated_write` calls of one model reply run side by
  side; `serial` and `external_side_effect` ones one after the other; `exclusive` ones one at a time
  across all runs of the process

A call is refused before it starts when the tool is not available to the agent, policy or budget
forbids it, or its input does not match the schema; the model is told why.

## Approval

An approval is a question to a person: may a tool call, a stage or an expensive run go on, or what
an agent asked with `ask_human`. It is `requested` until it is `approved`, `rejected`, `expired` or
`canceled`, once. The run waits without taking a process, and its running time stands still.

## Snapshot

A `snapshot` summarizes a session's earlier messages so agents see the summary plus the recent
messages instead of the whole history. It is a session message with role `snapshot` and `internal`
visibility, written by the run that made it, whose content is:
- `summary`: the text agents see first, as a user turn "Summary of the earlier conversation: …"
- `through_id`: the last summarized message; the messages after it, in the session's message order
  (their place in the history), follow the summary
- `through`: when that message was written, which snapshots without `through_id` are cut at
- `messages`: how many messages the summary covers, across every earlier snapshot

Rules:
- A run's history is what was said before it first began, and stays that when it is resumed or
  continued by another process. A person's message belongs to the run it starts, answers or tells
  something (`for_run_id`), and takes its place in the history when that run begins. A run that
  waited for its turn so sees the requests before its own, each followed by its answer, and not
  those that wait behind it.
- A run compacts when it starts, if the messages after the latest snapshot exceed
  `Compaction.MaxMessages` or `Compaction.MaxTokens` (characters / 4). The `Compaction.Agent`
  folds the previous summary and all but the last `KeepRecent` messages into a new summary.
- Within a task, before each model call after the first, when the tool-loop rounds since the task's
  prompt, with what the agent has heard, exceed `Compaction.TaskMaxTokens` (characters / 4), the
  `Compaction.Agent` summarizes every round but the latest. The model then sees the instructions,
  history and prompt, a user turn "Summary of your work on this task so far: …", the latest round
  and the turns after it; a later summary folds this one in. The summary is not a session message;
  its `snapshot_created` event has `scope: task` and the task's ID.
- Raw messages and events are never deleted because a snapshot exists.
- Generating a snapshot is a model call of the run, recorded like any other (request and response
  in `model_call_*` events, counted against the run's budget), followed by `snapshot_created` with
  the summary in its hidden payload. Re-executing the run replays it.
- Clients never see snapshot messages; agents see the latest one.

## Artifact

An `artifact` is a durable output beyond messages.

Artifact kinds: `input_image` (a run's input images), and what tools produce: `file`, `json`,
`report`, `patch`, `test_result`, or any other kind a tool names.

Rules:
- A tool produces artifacts by returning them with its result; agents save documents with the
  built-in `artifact.save` tool. Each links to its session, run, task and step, and names the tool
  that produced it (`producer`); the task gives the agent.
- An artifact has a name, kind, MIME type, size and metadata. Its bytes are stored inline in
  PostgreSQL, at most `Orchestrator.MaxArtifactBytes` (10 MiB by default) each.
- Saving a name again in the same session makes its next version: each artifact has a `version`,
  one more than the latest one of its name in the session, and every version stays readable.

## Memory

A `memory` is long-term retrievable state, separate from session messages: a statement an agent
saved or a part of an ingested document, its embedding and the embedding model, and where it came
from.

Fields:
- `memory_id`, `tenant_id`, `content`, `embedding`, `embed_model`, `created_at`
- `scope`: who can retrieve it. `tenant` (every run of the tenant), `project` (runs in sessions with
  the same project label), `workflow` (runs of the same workflow, by name) or `session` (runs in
  the same session, the default)
- `source`: provenance: the run, session, task and step that saved it, or the document or artifact
  ingested, which part of it, and who ingested it

Rules:
- Nothing becomes memory on its own. An agent writes one only by calling `memory.save`, which it
  has only when granted, and only at the deployment's write scope (`MEMORY_WRITE_SCOPE`); a person
  with write access to a session ingests documents and artifacts into it over REST.
- `memory.search` returns the tenant's memories visible from the run's session, project and workflow,
  nearest first by cosine similarity among those made with the same embedding model, each with its
  scope, source and time.

## Budget

A run's usage counts tokens, cost, model calls, tool calls, sub-agents and running time against its
limits. Calls are reserved before they start, so parallel ones cannot overspend together, and
tokens and cost are counted when a call returns. A spent budget pauses the run.

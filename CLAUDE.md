## Go
- Before every commit run `scripts/check.sh`, which is what CI runs: gofmt, vet, staticcheck, the
  module map, file sizes, known vulnerabilities, the race-enabled tests and the example workflow,
  plus the Postgres tests when `AGENT_LOOP_PG_DSN` is set (`make pg-up` gives one on
  `localhost:45432`). Fix the code rather than suppressing a finding; when a `//lint:ignore` is
  right, give its reason. A workflow step calls a script that runs the same on any machine.
- `-tags=rest` tests run against a live API (`make test-local`, `make test-stack-docker-ollama`).
  Run them when you change `api` or `cmd/agent-loop`.
- Layout: binaries in `cmd/`; shared domain types in `core`; orchestration, scheduling and replay
  in `runtime`; persistence ports in `store` with Postgres in `store/pg`; model providers in
  `model`; tools in `tool` with MCP servers in `tool/mcp` and the memory tools in `tool/memory`;
  authorization, budgets and approvals in `policy`; REST/SSE and the web UI in `api`. Tool metadata
  (`core.ToolDefinition`) lives in `core`; `tool` holds the registry and executors.
- Dependencies point inward to `core` and the ports, and only the binaries know the adapters.
  `scripts/imports.sh` holds the map and fails on an import outside it.
- One file per concern, named after it (`runtime/approval.go`, `store/pg/runs.go`), with its tests
  beside it. No Go file passes 1,000 lines and no Markdown file 60 KiB, tests included
  (`scripts/sizes.sh`): split by topic.
- The runtime is concurrency-safe and cancellation-aware: every blocking call takes a
  `context.Context` and returns when it is done. Protocol and state-machine logic goes in
  `runtime`/`policy`, never in `api`. A failed store or a corrupt payload is an event to handle;
  panic only on a broken invariant of our own state.
- Test tiers, fixtures and the test model are described in `.claude/skills/testing/SKILL.md`.
- Tests drive the real code through its ports and assert on stored events and results. Use the
  scripted `model.MockProvider` and `store.MemStore` rather than ad-hoc mocks. Fuzz every decoder of
  external input (model output, tool arguments, REST bodies). Each acceptance scenario in
  `docs/05-acceptance-scenarios.md` that a change implements gets a test in the same change, and a
  bug gets a failing regression test before the fix.

## Comments
- Default to no comments. Write code whose names and structure make intent clear.
- Only comment a constraint the code cannot express: a workaround for an external bug,
  a non-obvious invariant, a reason something that looks wrong is intentional.
- Never comment what the next line does, never leave "changed X to Y" or "added for task Z"
  notes. That history goes in the commit message.
- Exported identifiers get a one-line doc comment that starts with their name; nothing more.
- When editing existing code, don't add comments to lines you didn't need to change.

## Documents
- `requirement.md` is what the framework must do. Under `docs/`: `01-domain-model.md` the
  entities and state machines, `02-postgres-schema.sql` the schema (kept in step with the
  migrations in `store/pg/migrations/`), `03-go-interfaces.md` the package contracts,
  `04-contracts.md` the external contracts, `05-acceptance-scenarios.md` the scenarios the tests
  cover. `README.md` says what is implemented and how to run it.
- Docs say what the code can't: decisions and why, contracts in plain words, operating facts. They
  don't restate code steps. Evidence, timings and the reasoning behind a change go in its commit
  message.
- Docs and code state current facts, arranged so they are easiest to read and understand.
  Git history keeps the past; don't preserve it in the text. A reversed decision is rewritten
  as the new decision.
- When a doc needs updating, consider rewriting the whole doc or section instead of patching
  it or appending a block. Appended blocks drift into a changelog.
- Before adding content, check for duplication elsewhere in the doc (and related docs).
  Merge or remove duplicates, and rewrite when that gives a clearer result.

## Tech debt
- `docs/tech-debts.md` lists every workaround, version pin and pre-release dependency,
  each with why it exists and what must be true to remove it. Create it with the first entry.
- When you add one, add its entry in the same change. When you touch code or a dependency
  an entry covers, check whether its exit condition is met.
- When an entry is resolved, remove the workaround and delete the entry. Don't mark it
  done or move it to a "resolved" list; git history keeps that.

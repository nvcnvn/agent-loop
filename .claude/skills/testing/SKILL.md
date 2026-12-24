---
name: testing
description: How to test agent-loop. Covers which tier a test belongs in (unit, fuzz, fixture-replayed scenario, live Docker integration), whether to write the test first or spike, which cases matter most, how to record model fixtures with a small local model, and the commands for each tier. Use when writing or changing tests, adding a scenario, re-recording fixtures, fixing a bug (regression test first), or when asked how to run the slow integration tests.
---

# Testing agent-loop

Default `go test ./...` must never touch the network. Real model behaviour
reaches it as recorded fixtures; live services are opt-in through build tags
or the `-record` flag. Tests that call a paid API are named `TestLive*` and
skip unless `ALLOW_PAID_LLM=1` (`make test-paid` sets it and loads `.env`);
keep them few and short, since every run costs money.

A test documents a contract. If you can't state the contract yet, find it
first (a spike), then prove it at the cheapest tier that can.

## Classify the change

Stop at the first "yes".

1. **Does it depend on how a model, provider, MCP server, Postgres or client
   behaves?** Observe the real thing first and keep what you saw as a fixture
   or a `-tags=pg` test. What you only read in docs is unverified: say so.
2. **Is the contract unclear**, or are you tuning a constant? Spike in the
   scratchpad against real data. The output is a finding, not code: delete the
   spike, or come back to this list and write its tests.
3. **Is it pure logic with edge cases** (state machines, budgets, parsing,
   ordering)? Write the table first; each row name is a sentence of the rule.
4. **Is it wiring** (handlers, scheduler, recovery)? Drive it through the
   orchestrator or `httptest`. No per-function tests for glue.
5. **Is it a bug?** Reproduce it with a failing test at the lowest tier that
   can, then fix it.
6. **Trivial** (rename, log text, delegation)? The existing tests are enough.

## Which cases to write first

Stop when the next case wouldn't catch a realistic bug.

1. **Restarts and lost leases.** Stop the process at each step, take the run
   over, and check that no side effect happens twice and nothing stored is lost.
2. **Failing dependencies.** The store, the model or a tool fails, times out or
   answers garbage at that step; the run says so and never reports success.
3. **Concurrency.** Two callers race for the same slot, approval or run; a
   cancel arrives in the middle.
4. **Safety.** Another tenant is refused, a secret never reaches the log or an
   event, and a call that needs approval never runs without it.
5. **Boundaries.** Empty, exactly at the limit, one past it, and unknown as
   opposed to zero.
6. **The happy path**, usually covered by the cases above.

Skip getters, defaults, the standard library, exact wording of messages, and
tests written only for coverage.

## Pick the tier

| What changed | Tier | Where | Driven by |
|---|---|---|---|
| Logic-dense code: state machines, budgets, policy, loop detection, scheduling, replay, registries | Unit | `<pkg>/*_test.go` | `model.MockProvider`, `store.MemStore`, `httptest` |
| A decoder of external input: model output, tool arguments, REST bodies | Fuzz | `Fuzz*` next to the unit tests | seed corpus with real and hostile samples |
| How agents behave on real model output: prompts, tool-call loop, multi-stage workflows | Scenario | `scenario/` | `model.Replayer` over `scenario/testdata/<Test>.json` |
| Adapter wire format or a model upgrade | Record | `make record-docker-ollama`, `make record-openai` | live Ollama or hosted API, rewrites the fixtures |
| Postgres store | Integration | `store/pg`, `-tags=pg` | `make pg-up`, `AGENT_LOOP_PG_DSN` |
| Full REST/SSE stack | Integration | `api`, `-tags=rest` | `make test-stack-docker-ollama` |

Rules:
- Every test must be able to fail. When you write one for code that exists,
  break the code once and watch it go red.
- Don't sleep to wait for something: block on a channel, `Wait`, or poll a
  stored condition with a deadline. A flaky test is a bug; fix it, don't retry.
- A store behaviour both stores share is tested once, in `store/storetest`,
  which runs against `MemStore` and Postgres.
- Test names say the rule (`TestCancelQueuedRun`), so a reader learns the
  contract from the test file.
- Assert on stored events and results through the ports, not on internals.
  Use the scripted `model.MockProvider` and `store.MemStore`, never ad-hoc mocks.
- A bug gets a failing test before the fix. For decoders, add the crashing
  input as an `f.Add` seed so it runs on every `go test`.
- Each acceptance scenario in `docs/05-acceptance-scenarios.md` that a change
  implements gets a test in the same change.
- Only `cmd/` and `scenario/` may import `model/ollama` and `model/openai`.
  Everything else uses `model.Provider`.

## Commands

```sh
scripts/check.sh           # everything CI runs; needed before a commit
make test                  # unit + fuzz seeds + replayed scenarios, offline, -race
make fuzz FUZZTIME=1m      # fuzz every Fuzz* target in turn
make record-docker-ollama  # start Dockerized Ollama, pull the model, record scenarios
make record-host-ollama    # same against host Ollama (Metal on macOS, much faster)
make record-openai         # record the LLM_MODEL scenarios against LLM_BASE_URL from .env (paid)
make test-paid             # TestLive* tests against LLM_* from .env (paid; ALLOW_PAID_LLM=1)
make pg-up && AGENT_LOOP_PG_DSN=postgres://postgres:postgres@localhost:45432/agentloop?sslmode=disable go test -tags=pg ./store/pg
make test-stack-docker-ollama   # REST suite against API + Postgres + Ollama in Compose
```

## The test models

Every scenario runs once per model in `models` in `scenario/scenario_test.go`,
each with its own fixtures in `scenario/testdata/<model>/`. Small models from
different families catch prompts and runtime behaviour that only work with one
of them:

| Model | Size | Capabilities |
|---|---|---|
| `gemma4:e2b-it-qat` | ~4.3 GB | vision, audio, tools, thinking; miscounts shapes in most tries, so re-run the image scenarios when recording it |
| `qwen3-vl:2b` | ~1.9 GB | vision, tools, thinking |
| `ministral-3:3b` | ~3 GB | vision, tools |
| `z-ai/glm-5.3` | hosted (GreenNode, OpenAI-compatible) | tools, thinking; text only. A strong model, so its fixtures show what a correct run looks like. Recording all scenarios costs a few cents |

Hosted models are marked `openai` in `models` and recorded with
`make record-openai`, which loads `LLM_BASE_URL`, `LLM_API_KEY` and `LLM_MODEL`
from `.env` (see `.env.example`); narrow it with
`set -a && . ./.env && set +a && go test -run 'TestXxx/z-ai' ./scenario -args -record`.

Exact tags are pinned so fixtures are reproducible. Record one Ollama model at a
time and start host Ollama with a small context and a single loaded model:
`OLLAMA_CONTEXT_LENGTH=8192 OLLAMA_MAX_LOADED_MODELS=1 ollama serve`. Ollama
reserves memory for the model's whole context, so at its default 256K context
`qwen3-vl:2b` takes about 31 GB, and two loaded models can exhaust a laptop. Vision scenarios
(`forEachModel(t, true, ...)`) run only for models marked `vision`. Check what
a model supports with `curl localhost:11434/api/show -d '{"model":"<tag>"}'`.

## What the scenarios cover

The scenarios play a small support desk: deterministic native tools for a CRM,
orders (refunds need approval), inventory, prices, a knowledge base and a style
checker (`scenario/world_test.go`), and a notes MCP server over streamable
HTTP. Each guards features a real model must drive:

| Scenario | Features |
|---|---|
| `TestPlainAnswer` | one model call, instructions |
| `TestToolCallRoundTrip` | one tool call and its result |
| `TestParallelAgentsThenSynthesis` | parallel stage, stage outputs in a later prompt |
| `TestSupportRefund` | tool chain with IDs flowing between calls, approval-gated write tool (approved) |
| `TestRefundRejected` | rejected approval returned to the agent |
| `TestToolErrorRecovery` | tool error returned to the model, which retries with fixed input |
| `TestDelegatedResearch` | `delegate` tool, child task using its own tool |
| `TestDraftReviewHandBack` | `hand_back` with `{{feedback}}`; the first draft always goes back |
| `TestOrderExtractionThenQuote` | `output_schema`, parallel tool calls in one response |
| `TestTriageGraph` | enum output, `stop_when`, `depends_on` branches and join |
| `TestSessionMemory` | session history across runs |
| `TestMCPNotes` | MCP tool over streamable HTTP |
| `TestImageQuestion`, `TestImageCountThenTool`, `TestImageToJSONThenTool` | image input, alone and with tools and `output_schema` (vision models) |

`world.decision` sets how a scenario's approval requests are resolved; an
unexpected approval fails the scenario.

## Scenarios and fixtures

`scenario/scenario_test.go` runs real workflows through `runtime.Orchestrator`.
`forEachModel` gives each model's subtest a provider:
- by default, a `model.Replayer` loaded from
  `scenario/testdata/<model>/<TestName>.json`;
- with `-record`, the subtests of `OLLAMA_MODEL` get a `model.Recorder` around
  the live Ollama provider, which saves the fixture only if the scenario
  passed; the other models still replay.

The Replayer matches each request on its messages (including images and
thinking), tools, schema and parameters, ignoring IDs and the model name.
Identical requests are answered in recorded order, so parallel stages replay
safely. A scenario fails with `model.ErrNoFixture` when:
- the runtime sends a request that was never recorded (prompt or tool-spec
  drift), or
- the run ends with recorded responses unused (fewer model calls than before).

If the drift is intended, re-record every model whose fixtures it touches
(`make record-host-ollama OLLAMA_MODEL=<tag>`, or narrow it with
`OLLAMA_MODEL=<tag> go test -run 'TestXxx/<model>' ./scenario -args -record`),
re-save the run fixtures (below) and review the fixture diffs.

Adding a scenario:
1. Write `TestXxx` with `forEachModel`, calling `run` (or `runWithImages`).
   Assert on facts a correct agent must produce (tool outputs from events,
   key tokens in the answer), never on exact model wording.
2. Record it for every model: `make record-host-ollama OLLAMA_MODEL=<tag>`.
3. Run `make test` and commit the fixtures with the code.

## Run fixtures

`scenario/testdata/runs/<TestName>/<model>-<n>.json` are finished runs as a
store holds them (the run, its events, the session history it saw, its input
images) with the agents and tool definitions that ran them.
`TestRecordedRunsReExecute` loads each into a fresh store and re-executes it
from its recorded model and tool outputs, so a change that stops runs stored
by an earlier version from re-executing to the same result fails. Save them with
`go test ./scenario -args -record-runs=z-ai_glm-5.3` and, for the image
scenarios, `go test -run TestImage ./scenario -args -record-runs=qwen3-vl_2b`
(they read the model fixtures, so they cost nothing; a scenario's old files for
that model are replaced). Re-save them after re-recording model fixtures for an
intended change to the requests the runtime builds, or when the stored format
changes on purpose; otherwise a failure is the incompatibility they guard. They
are compact JSON because indenting would also re-indent the stored tool outputs
the replayed requests must match.

Adding a model: add it to `models`, then record all scenarios for it.

A small model can fail a live run that is otherwise correct. Re-run once; if it
keeps failing, tighten the agent instructions rather than loosening the
assertions, and re-record the other models, whose requests then change too.

## Before you report done

Say what was verified and at which tier, what was only read, and which tiers
did not run and why.

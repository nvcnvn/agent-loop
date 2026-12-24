# Acceptance Scenarios

## Agent Definition

1. Define agents over the API, use them in a tenant's runs only, and remove them
   (`TestTenantDefinedAgents`, `TestAgentsOverREST`, `storetest.Agents`).

## Session and Run Lifecycle

1. Create a session, post a human message, start a run, receive ordered SSE events, and finish successfully.
2. Start a run with an idempotency key twice and verify only one run is created.
3. Cancel a running run and verify in-flight model/tool calls receive cancellation.
4. Stop a process after any of a run's writes, or lose any one write: the next process finishes the run
   with every stage, task, model reply and tool call done once (`TestRunSurvivesDeathAtEveryStep`,
   `TestPg_ResumeAndReExecuteKeepToolOutput`), a call of unknown outcome is not repeated
   (`TestCutOffCallWithUnknownOutcomeIsNotRepeated`), the agents are the ones the run started with
   (`TestResumedRunKeepsTheAgentsItStartedWith`), a stage that ended with failed agents stays ended
   (`TestResumeDoesNotRepeatAPartlyFailedStage`), agents of a stage that differ only in their images
   keep their own work (`TestTwinsOfAStageKeepTheirOwnWorkAfterACrash`), and a run that keeps
   stopping its processes fails (`TestRunThatKeepsKillingItsProcessFails`), but not the runs queued
   behind it (`TestRunsBehindOneThatKillsItsProcessesAreNotBlamed`).
5. Resume a failed or timed-out run: it goes back to `queued`, completed tasks are reused and the
   failed task goes on with all its tool loops, whatever process executes it
   (`TestATaskResumedAfterAFailureHasAllItsToolLoops`). Succeeded and canceled runs cannot be resumed.
6. Agents see the session's earlier human messages (always as user turns) and earlier runs' answers
   (as assistant turns) between their instructions and the stage prompt.
7. Post a message that starts a run with it as input (`TestPostMessageStartsARun`).
8. An agent asks a question and the next human message continues its run; an unanswered question
   expires back to the agent (`TestAskHumanContinuesWithTheNextMessage`,
   `TestUnansweredQuestionGoesBackToTheAgent`).
9. A message to a run that is going reaches its agents before their next model call and before an
   answer counts, once, whatever process executes the run (`TestAgentHearsMessagesWhileItWorks`,
   `TestMessageWhileWaitingForApprovalIsHeardAfterwards`,
   `TestMessageToAQueuedRunIsHeardOnceAndByLaterRunsAsHistory`).
10. A run started while another of its session is going runs beside it, waits, is refused or takes its
    place, as asked (`TestStartInABusySession`, `storetest.Queue`).
11. A Go program runs one agent on one prompt and gets each of the run's events once, in order
    (`TestRunYieldsEveryEventOnce`).

## Sequential Multi-Agent Workflow

1. Execute `requirements -> code -> review -> test` as sequential tasks.
2. Force review failure and verify the workflow hands back to the code task.
3. Enforce max retry count and fail with a diagnostic reason.
4. Hand back or stop on one value of a stage's JSON answer, whatever else the answer says
   (`TestStageDecidesOnOneValueOfItsAnswer`, `TestStageStopsOnOneValueOfItsAnswer`).

## Concurrent Sub-Agent Workflow

1. Execute `planner -> research agents in parallel -> synthesizer`.
2. Verify child tasks run concurrently but persisted events have deterministic sequence.
3. Test `fail_fast`, `wait_all`, `quorum` (`TestParallelStageQuorum`), and `best_effort` fan-in
   policies.
4. Exhaust per-workflow concurrency and verify excess tasks wait rather than start.
5. An agent still calling tools at its `max_tool_loops` answers with what it has, once, also when its
   process dies meanwhile (`TestAgentOutOfToolLoopsAnswersWithWhatItHas`).
6. An agent goes on while tasks it delegated in the background run, hears each answer once, also
   when its process dies meanwhile, and finishes after the last
   (`TestAgentGoesOnWhileItsBackgroundTasksRun`).

## Tool Calling

1. Register a native Go tool and validate input schema before execution
   (`TestToolInputValidatedBeforeExecution`).
2. Reject a tool call denied by policy.
3. Require approval for an external side-effecting tool (`TestSideEffectPolicyRequiresApproval`).
4. Run parallel read-only tool calls and fan in results.
5. Serialize exclusive tools even when scheduled concurrently.
6. Cancel a parallel tool group and verify all in-flight calls observe context cancellation.

## MCP Integration

1. Discover tools from a mock MCP server.
2. Translate MCP schemas into internal tool definitions.
3. Invoke an MCP tool with timeout and retry policy.
4. Trip a circuit breaker after repeated MCP failures.
5. Pick up tools a server adds, changes or removes after startup, leaving other tools alone
   (`TestRegistryFollowsServerToolChanges`, `TestReconnectRefreshesTools`,
   `TestToolNamesOfOthersAreLeftAlone`).

## Model Abstraction

1. Run a workflow through a mock provider with deterministic responses.
2. Verify unsupported capabilities fail before model invocation.
3. Verify token accounting updates the budget ledger.
4. Stream model tokens into `agent_message_delta` SSE events (`TestSSEStreamDeltas`), and never
   retry a stream after its first delta (`TestRetryStreamOnlyBeforeFirstDelta`).

## Persistence and Replay

1. Store every model input/output, tool input/output, and policy decision for a run.
2. Replay from raw events and verify the same terminal state.
2a. Re-execute a run from its recorded model and tool outputs and reach the same result
    (`TestReExecuteReproducesRun`, and every scenario re-executes its runs); a changed prompt
    fails the copy (`TestReExecuteDetectsDivergence`).
2b. Re-execute runs stored by earlier versions to the same result: real runs of the scenarios,
    including image input, saved with their agents, tools, history, input images and events in
    `scenario/testdata/runs` (`TestRecordedRunsReExecute`).
3. Replay from snapshot plus tail events and verify the same terminal state.
4. Detect replay mismatch when a stored tool result differs from a recomputed result.
5. Retry a failed tool call only when the tool is idempotent (`TestTransientToolFailuresAreRetriedWhenSafe`,
   `TestTimedOutCallOfAnIdempotentToolIsRetried`), and re-execute a run that a tool's cost ended
   (`TestReExecuteToolCostOverrun`).

## Snapshot and Compaction

1. Trigger snapshot by message count (`TestCompactionSummarizesOlderHistory`).
2. Trigger snapshot by token count (`TestCompactionByTokens`).
3. Verify raw history remains available after snapshot.
4. Verify snapshot generation creates auditable events and model call records.
5. Fold the previous summary into the next (`TestCompactionFoldsTheLastSummaryIntoTheNext`).
6. Keep facts from early turns through two summaries on a hosted model
   (`TestLiveLongSessionCompaction`, paid: `make test-paid`).
7. Summarize a task's older tool-loop rounds once they pass `task_max_tokens`, keeping the latest,
   and re-execute the run alike (`TestCompactionWithinATask`); fold one task summary into the next
   without summarizing a summary alone (`TestTaskCompactionDoesNotResummarizeItsSummary`).

## Budget and Safety

1. Pause a run whose model-call, tool-call, sub-agent, token or cost budget is spent, and go on where it
   stopped once a person raises the limit (`TestRunPausesAtASpentBudgetAndGoesOnWithMore`).
2. Never raise a limit past the server's maximum (`TestResumeRaisesLimitsUpToTheServersMaximum`).
3. Pause or fail a run after repeated identical tool calls (`TestLoopDetectorTripsOnRepeats`,
   `TestLoopPausesRun`), or ask whether it may carry on (`TestLoopAsksForApproval`).
4. Pause or fail a run after repeated near-identical messages (`TestNearIdenticalRepliesFailTheRun`),
   hand-back drafts (`TestNearIdenticalHandBackDraftsFailTheRun`) or delegations
   (`TestRepeatedDelegationFailsTheRun`), and after a retry storm (`TestRetryStormFailsTheRun`).
5. Detect long idle wait and emit diagnostic event.
6. Limit a tool's calls, time and cost per run (`TestToolBudgets`, `TestEveryToolBudgetApplies`,
   `TestRejectedCallLeavesTheToolBudget`).

## Human Approval

1. Block a dangerous tool call until approval.
2. Approve asynchronously and resume the run.
3. Reject approval; the agent receives the rejection as the tool result and the run continues.
4. Expire approval and verify timeout handling, also while other calls work
   (`TestApprovalExpiresWhileAnEarlierCallWorks`).
5. Ask once before a run goes past its cost threshold (`TestCostThresholdAsksOnce`).
6. Stop a process while its run waits, whatever it asked for: the question stays open, is answered
   while no process runs or after, and is asked once (`TestQuestionsOutliveTheirProcess`,
   `TestAnswersSurviveDeathAtEveryStep`); a gate of a stage that runs again is asked again
   (`TestGateOfAStageThatRunsAgainIsAskedAgain`), and so is one whose output changed
   (`TestOutputApprovalCountsForThatOutputOnly`).
7. Waiting takes no running time (`TestClockStopsWhileARunWaitsForAPerson`), unless something else of
   the run works (`TestClockRunsWhileAnythingWorks`).
8. One reply's approvals are asked for together, and hold up only what comes after them
   (`TestApprovalsOfOneReplyAreAskedTogether`).
9. A run that only waits takes no slot, and goes on after an answer, an expiry or a cancel
   (`TestParkedRunLeavesItsPlaceToOthers`, `TestAnswerWhileParkingIsNotMissed`,
   `TestRunIsParkedAsOftenAsItAsks`); parking gives it no more running time
   (`TestParkingDoesNotGiveARunMoreTime`).
10. Withdraw what the rest of a failed run still asks, and nothing on a shutdown
   (`TestFailedCallWithdrawsTheQuestionsOfTheOthers`, `TestShutdownLeavesEveryQuestionOpen`).

## Memory and Retrieval

1. Write memory only through `memory.save`, at the configured scope
   (`TestWriteScopeLimitsWhoFindsAMemory`).
2. Retrieve memories scoped by tenant, project, session, and workflow, nearest first, on every store
   (`storetest.Memories`, run by `TestMemStoreMemories` and `TestPg_Memories`).
3. Return memory provenance with each hit (`TestSaveThenSearchAcrossSessions`).
4. Verify a rejected memory write creates no memory (`TestSaveRejectsEmptyAndOversizedMemories`).
5. A hosted model saves facts in one session and recalls them in another
   (`TestLiveMemoryAcrossSessions`, paid).
6. Share project memory between the sessions of a project only (`TestProjectScope`).
7. Ingest documents and text artifacts in parts with their provenance (`TestIngestDocument`,
   `TestIngestIntoMemory`).

## Observability and Operations

1. Emit traces across model calls, tool calls, and sub-agent boundaries.
2. Emit metrics for latency, token use, cost, queue depth, failures, retries, and tool usage.
3. Shut down between the steps of each run, without paying for a call twice, and go on after a restart
   (`TestShutdownHandsOverBetweenSteps`, `TestShutdownDuringAToolCallMakesNoFurtherModelCall`,
   `TestShutdownDoesNotWaitForPeople`).
4. Apply backpressure when queue depth exceeds configured limits.
5. Take limits, the worker pool and tool settings from the config file and environment
   (`TestConfigSetsLimitsPoolAndTools`).
6. Share the queue among processes (`TestProcessesShareTheQueue`, `storetest.Queue`).
7. Lease runs across processes sharing a store: one executes each, a cancel reaches it, a shutdown
   hands its runs over, a process that cannot renew stops, a finished run's lease is free when
   `Wait` returns, and a run canceled while unheld ends with its tasks and approvals closed
   (`TestRunsLeasedAcrossProcesses`, `TestLeaseReleasedBeforeWaitReturns`,
   `TestLocalCancelIsRecorded`, `TestRecoverCancelsRequestedRunCleanly`, `storetest.Leases`,
   `storetest.Commits`).
8. Survive injected failures: a model connection dropped before replying, or a reply cut off
   before its first delta over HTTP/1.1 or HTTP/2, is retried (`TestModelNetworkLossIsRetried`,
   `TestHTTP2StreamResetMidwayIsUnexpectedEOF`); a reply cut off later fails the call, since its
   start already reached the client. An MCP server's lost connection is reopened and its
   idempotent calls retried (`TestReconnectsAndRetriesIdempotentCalls`), a tool that times out
   returns the error to the model or is retried when idempotent
   (`TestToolTimeoutReturnsErrorToModel`, `TestTimedOutCallOfAnIdempotentToolIsRetried`), and a
   process that stops mid-run has the run finished by the next one (`TestRecoverResumesInterruptedRun`,
   `TestShutdownCheckpointsRunsForRecovery`, `TestRunsLeasedAcrossProcesses`).

## Security

1. Prevent cross-tenant reads for sessions, runs, events, tools, artifacts, and memory, and
   cross-tenant run cancellation; keep a tenant's own tools and tool policy to its runs
   (`TestTenantScopedTools`).
2. Redact secrets from logs, traces and stored errors (`TestToolSecretsAreRedacted`,
   `TestToolSecretsStayOutOfStoredEvents`, `TestRedactor`), and read tools' credentials per tenant
   (`TestSecrets`).
3. Verify audit records for user actions and approval decisions (`TestCancelRunIsAudited`,
   `TestResolveApprovalEndpoint`, `storetest.Approvals`).
4. Enforce the retention policy: idle sessions go with everything in them, sessions with recent
   activity or an unfinished run stay, and old memories go (`TestRetentionPurgesIdleSessions`,
   `storetest.Retention`); nothing is written into a purged session (`TestPg_NoWritesIntoAPurgedSession`).
5. Reject a request without a valid API key with 401; a valid key fixes the tenant and principal,
   whatever identity headers say.
6. Keep members and viewers to the sessions they participate in, and to what their session role
   allows; serve each role only the visibilities it may read (`TestRolesAndSessionMembership`,
   `TestListRunEventsFiltersInternalVisibility`, `storetest.Participants`).
7. Encrypt sensitive columns at rest, read them back, rotate keys and refuse to read without the key
   (`TestPg_SealedColumns`, `TestSealer`).

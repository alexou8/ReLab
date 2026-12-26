# Guarantee matrix

Every reliability claim ReLab makes in public, and the automated test that
proves it. If a row has no test, it says so rather than being left out — the
gaps at the bottom are the honest part of this document.

`docs/reliability.md` is the authority on what each guarantee *means*, including
its limits. This file answers a narrower question: what would fail if the
guarantee stopped holding.

Where a test needs a real PostgreSQL it is marked **[pg]**; where it spawns a
real binary and kills it, **[proc]**. Tests without a mark need neither.

## Delivery and recovery

| Claim | Proved by | Where | Run with |
|---|---|---|---|
| A task whose worker is `SIGKILL`ed is retried and the run still succeeds | `TestSIGKILLedWorkerLosesItsTaskAndTheRunStillSucceeds` **[pg, proc]** | `test/process/crash_test.go` | `make crash-tests` |
| An expired lease returns the task to the queue | `TestLeaseExpiryRequeuesTheTask` **[pg]** | `internal/engine/lease_test.go` | `make check` |
| A killed worker is declared `LOST` without reporting anything | `TestKilledWorkerIsDeclaredLost` **[pg, proc]** | `test/process/crash_test.go` | `make crash-tests` |
| A failing handler is retried, then dead-lettered, and the run fails | `TestFailingTaskRetriesThenDeadLettersAndFailsTheRun` **[pg]** | `internal/engine/engine_test.go` | `make check` |

## Side effects

| Claim | Proved by | Where | Run with |
|---|---|---|---|
| An effect recorded under a key survives a crash before acknowledgement, and the retry does not repeat it | `TestEffectSurvivesACrashBeforeAcknowledgement` **[pg, proc]** | `test/process/idempotency_test.go` | `make crash-tests` |
| Concurrent callers under one key leave one record and one result | `TestDoUnderConcurrencyPerformsTheEffectOnce` **[pg]** | `internal/idem/idem_test.go` | `make check` |
| A failed effect is not recorded, so it can be retried | `TestFailedEffectIsNotRecorded` **[pg]** | `internal/idem/idem_test.go` | `make check` |
| Duplicate effects are counted from real executions, whatever else the attempt did | `TestDuplicateEffectsAreMeasured` **[pg]** | `internal/cli/effects_test.go` | `make check` |
| A crash between an effect and its record is reported as a duplicate | `TestACrashBeforeRecordingIsMeasuredAsADuplicate` **[pg, proc]** | `test/process/idempotency_test.go` | `make crash-tests` |
| A slow measurement does not keep an effect out of the ledger | `TestASlowMeasurementCannotCauseTheDuplicateItMeasures` **[pg]** | `internal/engine/liveness_test.go` | `make check` |
| Nothing but an injected crash comes between an effect and its record, and the step's timeout does not apply to recording it | `TestNothingComesBetweenAnEffectAndItsRecord`, `TestAnEffectThatUsedUpItsTimeIsRecorded` **[pg]** | `internal/engine/executor_test.go` | `make check` |
| An effect performed as the lease was lost is still recorded | `TestAnEffectPerformedAsTheLeaseWentIsStillRecorded` **[pg]** | `internal/engine/fence_test.go` | `make check` |
| An execution with no recorded outcome counts as performed | `TestAnExecutionWithNoOutcomeCountsAsPerformed` **[pg]** | `internal/cli/effects_test.go` | `make check` |

Note what the second row does *not* say. It proves one surviving record and one
result, not that the effect body ran once: the window between performing an
effect and recording it is real, and `docs/reliability.md` describes it. This is
why the project says at-least-once and never exactly-once.

## Concurrent execution

| Claim | Proved by | Where | Run with |
|---|---|---|---|
| Two workers never execute the same *attempt* of a task | `TestConcurrentAttemptIsRefused`, `TestThreeWorkersProcessAFanOutWithoutDoubleExecution` **[pg]** | `internal/engine/lease_test.go` | `make check` |
| A worker that lost its lease, for any reason, can neither start, renew, complete nor fail the attempt | `TestAWorkerWithoutItsLeaseChangesNothing`, `TestACompletionWaitsForTheSweepThatDecidesIt` **[pg]** | `internal/engine/fence_test.go` | `make check` |
| A lease that runs out while the write waits for a lock has run out, and a success is dated after its wait | `TestAWaitForALockDoesNotReviveALease`, `TestASuccessIsDatedAfterItsWait` **[pg]** | `internal/engine/locks_test.go` | `make check` |
| Cancelling a run cannot deadlock with what its worker or a sweep is doing | `TestCancellingARunMeetsWhateverItsWorkerIsDoing` **[pg]** | `internal/engine/locks_test.go` | `make check` |
| A claimer steps over a busy run, and waits only when there is no other | `TestAClaimStepsOverABusyRun` **[pg]** | `internal/engine/locks_test.go` | `make check` |
| No transaction needs a second connection, so a pool of one is enough | `TestNoTransactionNeedsASecondConnection` **[pg]** | `internal/engine/contention_test.go` | `make check` |
| A run that stays locked costs neither other runs their leases nor the worker its heartbeat, and does not use up the pool | `TestABusyRunCostsOnlyItsOwnLeases`, `TestAWaitingWorkerStillReportsItself`, `TestCompletionsWaitingForOneRunLeaveThePoolToOthers` **[pg]** | `internal/engine/contention_test.go` | `make check` |
| Nor does it hold up a sweep, or hide the tasks of others from a claim | `TestASweepIsNotHeldUpByABusyRun`, `TestAClaimLooksPastTheTasksOfABusyRun`, `TestAClaimThatWaitsStillLooksAround` **[pg]** | `internal/engine/contention_test.go` | `make check` |
| All of it at once: several workers on two connections each, one run locked for more than a lease, every other run finishes on its first attempt | `TestOneStuckRunDoesNotStopTheRest` **[pg]** | `internal/worker/contention_test.go` | `make check` |
| A worker is not written off in the middle of a claim, which would leave it a lease | `TestAWorkerIsNotWrittenOffInTheMiddleOfAClaim` **[pg]** | `internal/engine/contention_test.go` | `make check` |
| A second delivery begins no effect once its run is cancelled or its worker lost | `TestADeliveryAfterTheRecordHasNoSayInAnEndedRun` **[pg]** | `internal/engine/locks_test.go` | `make check` |
| No fault strikes, or is recorded for, an attempt that has been revoked | `TestNoFaultStrikesAnAttemptThatWasRevoked` **[pg]** | `internal/engine/locks_test.go` | `make check` |
| Nor can it begin an effect through ReLab | `TestNoEffectBeginsWithoutTheLease` **[pg]** | `internal/engine/fence_test.go` | `make check` |
| An attempt's lease is renewed and given up without touching another attempt's | `TestARenewalIsForOneAttempt`, `TestAnAttemptGivesUpOnlyItsOwnLease` **[pg]** | `internal/engine/fence_test.go`, `internal/engine/executor_test.go` | `make check` |
| These hold while crashes, sub-second leases and live workers written off at random interleave | `TestNoInterleavingBreaksRecovery` **[pg, proc]** | `test/stress/stress_test.go` | `make stress` |
| A recovered run's journal contains no duplicate attempt | `assertNoDuplicateAttempt`, in `TestSIGKILLedWorkerLosesItsTaskAndTheRunStillSucceeds` and `TestEffectSurvivesACrashBeforeAcknowledgement` **[pg, proc]** | `test/process/` | `make crash-tests` |

The enforcement is the primary key on `task_attempts (task_id, attempt)`, not
timing. Two workers *may* run the same task under different attempt numbers when
a lease expires while the first is still going; that is the at-least-once
duplicate the idempotency ledger exists for.

## The event journal

| Claim | Proved by | Where | Run with |
|---|---|---|---|
| Sequence numbers are gapless under concurrent appends | `TestAppendConcurrentSeqIsGapless` (50 concurrent appends to one run) **[pg]** | `internal/event/log_test.go` | `make check` |
| A rolled-back append leaves no gap | `TestAppendRollbackReleasesSeq` **[pg]** | `internal/event/log_test.go` | `make check` |
| A run's terminal event is its last | `TestAppendRefusesAClosedRun` **[pg]** | `internal/event/log_test.go` | `make check` |
| A corrupt or unknown-version event is an error, not a guess | `TestCorruptedEventProducesACategoryNotACrash` **[pg]** | `internal/replay/integration_test.go` | `make check` |

## Replay

| Claim | Proved by | Where | Run with |
|---|---|---|---|
| Replaying a real run's journal reconstructs its state | `TestReplayOfRecordedRunsMatches` (ten runs, three with recovery) **[pg]** | `internal/replay/integration_test.go` | `make check` |
| An impossible history is reported at its first offending event | `TestAuditNamesTheFirstOffendingEvent` | `internal/replay/audit_test.go` | `make test-unit` |
| A completed run missing its terminal event, missing a task, or disagreeing with its state tables fails replay | `TestAuditRunFindsDamageInTheDatabase` **[pg]** | `internal/replay/audit_test.go` | `make check` |
| The reducer is deterministic | `TestReduceIsDeterministic` | `internal/replay/reduce_test.go` | `make test-unit` |

`Reduce` and `Audit` take events and return values: neither is given a
connection, so neither can consult the database. Only `internal/replay/load.go`
reads it, and it does so before they run.

## Recovery timing

| Claim | Proved by | Where | Run with |
|---|---|---|---|
| A worker is `SUSPECT` before it is `LOST` | `TestWorkerBecomesSuspectBeforeLost` **[pg]** | `internal/engine/lease_test.go` | `make check` |
| A `LOST` worker's leases are released immediately | `TestLostWorkerReleasesItsLeasesImmediately` **[pg]** | `internal/engine/lease_test.go` | `make check` |
| A worker that is `LOST` or `STOPPED` can neither claim nor renew | `TestAWorkerThatIsGoneHoldsNothing` **[pg]** | `internal/engine/liveness_test.go` | `make check` |
| A worker declared lost while alive stops its tasks and returns under a new id | `TestALostWorkerStopsAndComesBackAsANewOne` **[pg]** | `internal/worker/worker_test.go` | `make check` |
| A run executed in one process keeps its lease beside a running control plane | `TestAnInProcessRunKeepsItsLease` **[pg]** | `internal/engine/liveness_test.go` | `make check` |
| The lease does not bound how long a task may take | `TestLongTaskSurvivesManyLeasePeriods` **[pg, proc]** | `test/process/crash_test.go` | `make crash-tests` |
| One missed heartbeat never means failure; renewal is at most half the lease | `TestTimingValidate` | `internal/config/config_test.go` | `make test-unit` |
| A stopping worker keeps its leases until its tasks are through, so a redeploy neither repeats nor dead-letters one | `TestAStoppingWorkerKeepsWhatItIsExecuting`, `TestAClaimUnderWayIsExecuted` **[pg]** | `internal/worker/worker_test.go` | `make check` |
| `RELAB_DRAIN_TIMEOUT` ends that wait, and the task is handed back | `TestTheDrainTimeoutEndsTheWait` **[pg]** | `internal/worker/worker_test.go` | `make check` |
| It counts from the request to stop, a claim under way included | `TestTheDrainTimeoutCountsFromTheRequest` **[pg]** | `internal/worker/worker_test.go` | `make check` |
| Without it, a handler that ignores its own timeout is waited for no longer than that and two leases | `TestAStuckHandlerDoesNotKeepAWorkerForever` **[pg]** | `internal/worker/worker_test.go` | `make check` |
| A lost worker whose handler goes on ends with an error and does not register again | `TestALostWorkerDoesNotComeBackWhileItsHandlerRuns` **[pg]** | `internal/worker/worker_test.go` | `make check` |
| A clean shutdown does not strand in-flight work | `TestGracefulShutdownDoesNotStrandWork` **[pg, proc]** | `test/process/crash_test.go` | `make crash-tests` |

## Cancellation and restart

| Claim | Proved by | Where | Run with |
|---|---|---|---|
| Cancelling a run ends every unstarted task | `TestCancelRunEndsEveryUnstartedTask` **[pg]** | `internal/engine/cancel_test.go` | `make check` |
| A cancelled run's in-flight task is not requeued | `TestCancelledRunsInFlightTaskIsNotRequeued` **[pg]** | `internal/engine/cancel_test.go` | `make check` |
| A worker whose lab has died closes the run, then stops its handler, and ends the process if the handler will not | `TestAnAbandonedWorkerIsRevokedThenStopped` **[pg, proc]** | `internal/lab/serve_test.go` | `make check` |
| A run is dated from when its end was committed | `TestARunEndsWhenItsEndIsCommitted` **[pg]** | `internal/engine/fence_test.go` | `make check` |
| A restarted coordinator resumes from the database | `TestCoordinatorRestartResumesFromTheDatabase` **[pg]** | `internal/engine/cancel_test.go` | `make check` |

## Same crash, two outcomes

| Claim | Proved by | Where | Run with |
|---|---|---|---|
| One worker crash after a charge costs one charge through `Do` and two without it, and `duplicate_effects` passes the first and fails the second | `TestDemoShowsTwoOutcomes` **[pg, proc]** | `test/scenarios/demo_test.go` | `make scenarios` |
| The two runs differ only in how they charge | `TestTheExperimentChangesOneThing` | `internal/cli/demo_test.go` | `make test-unit` |
| A scenario that declares an expected failure is never reported as passing | `TestEvaluateExpectedFailures` | `internal/assert/assert_test.go` | `make test-unit` |

The charges are counted by the payment stand-in, which ReLab's assertion does
not read. The two agreeing is the evidence.

## Fault scenarios

Every file in `examples/scenarios/` is run by `make scenarios`, and CI discovers
them automatically: adding a scenario adds a test. A scenario asserts the run's
final state, lost tasks, duplicate effects and recovery time.

| Claim | Proved by | Where | Run with |
|---|---|---|---|
| A scenario whose fault never fired where it was aimed fails | `TestAScenarioWhoseFaultNeverFiredFails`, `TestShippedCrashScenariosFailWithoutTheirCrash` | `internal/assert/assert_test.go`, `test/scenarios/corpus_test.go` | `make test-unit` |
| Every fault that matches a trigger point is applied, not only the first in the file | `TestEveryMatchingFaultFires` | `internal/fault/plan_test.go` | `make test-unit` |
| A fault that could never fire is refused before a run exists | `TestScenarioRejectsFaultsThatCouldNeverFire`, `TestValidateForAWorkflow` | `internal/fault/plan_test.go` | `make test-unit` |
| The same seed gives the same fault draws and retry delays in a new run | `TestDrawsDoNotDependOnTheRun`, `TestTheSameSeedGivesTheSameRetryDelays` **[pg]** | `internal/fault/plan_test.go`, `internal/engine/isolation_test.go` | `make check` |

`worker-crash-unprotected.yaml` is a control and is meant to fail. It names the
assertion that must with `expect_failures`; `relab test` still exits non-zero,
and the corpus fails if any other assertion does, or if that one holds.

## Experiment isolation

| Claim | Proved by | Where | Run with |
|---|---|---|---|
| An ordinary worker cannot claim an experiment's tasks, nor a scenario run's without that exact scenario | `TestAnOrdinaryWorkerCannotTakeAnExperimentsWork` **[pg]** | `internal/engine/isolation_test.go` | `make check` |
| A worker bound to one run claims from no other | `TestABoundWorkerTakesNothingElse` **[pg]** | `internal/engine/isolation_test.go` | `make check` |
| An experiment's recovery sweep touches only its own run and workers | `TestReapingOneRunLeavesTheRestAlone` **[pg]** | `internal/engine/isolation_test.go` | `make check` |
| A scenario edited since the run was created is refused | `TestAnEditedScenarioIsNotSubstituted` **[pg]** | `internal/faultengine/source_test.go` | `make check` |
| A run that finishes after its time limit has not passed | `TestFinishingLateIsNotFinishing` **[pg, proc]**, `TestARunThatNeverFinishesFailsItsReport` **[pg]** | `test/process/lab_test.go`, `internal/lab/lab_test.go` | `make crash-tests` |
| Experiments and ordinary work share a database without interfering | `TestExperimentsShareADatabaseWithoutTouchingEachOther` **[pg, proc]** | `test/process/lab_test.go` | `make crash-tests` |

## Exploration

| Claim | Proved by | Where | Run with |
|---|---|---|---|
| Exploring the three versions of one charge reports the known window as a hazard, the unprotected charge as broken, and the deduplicated one as clean | `TestExploreTellsThreeWorkflowsApart` **[pg, proc]** | `test/process/explore_test.go` | `make crash-tests` |
| A scenario it writes fails against the workflow it came from and passes once that is fixed | `TestExploreTellsThreeWorkflowsApart` **[pg, proc]** | `test/process/explore_test.go` | `make crash-tests` |
| Only an effect whose every repeated execution went through `Do` and was cut off by the crash is a hazard; any other repeat is a failure | `TestTheKnownWindowIsAHazardOnlyWhenItIsTheKnownWindow`, `TestAHazardIsJudgedByWhatTheRunDid`, `TestADuplicateWithoutItsCrashIsNoHazard` | `internal/explore/explore_test.go` | `make test-unit` |
| The command a failure is reported with has the workers and the time limit it was found under | `TestAFailureIsReproducedUnderTheConditionsItWasFoundIn` | `internal/cli/run_test.go` | `make test-unit` |
| A failure is reduced to the faults that cause it, and not to a different failure | `TestMinimizeFindsTheFaultsThatMatter`, `TestMinimizeKeepsTheFailureItWasGiven`, `TestAFailureOnlyAPairShowsIsFoundAndIsMinimal` | `internal/explore/explore_test.go` | `make test-unit` |
| A bug is neither confirmed by nor reduced to the known window, though both repeat the same effect | `TestAFailureIsNotConfirmedOrReducedToAHazard` | `internal/explore/explore_test.go` | `make test-unit` |
| A failure that does not repeat is reported as unstable | `TestAFailureThatDoesNotRepeatIsUnstable` | `internal/explore/explore_test.go` | `make test-unit` |
| A fault that never fired is not counted as something the workflow survived | `TestAFaultThatNeverFiredProvesNothing` | `internal/explore/explore_test.go` | `make test-unit` |
| Handlers from another module are explored from `go test`, with real kills, through public packages only | `TestOrderSurvivesEveryCrash`, `TestExploringFindsTheBadReservation` **[pg, proc]** | `examples/bring-your-own/shop_test.go` | `make module-tests` |
| Workers end when the process that started them is killed | `TestWorkersDoNotOutliveWhoeverStartedThem` **[pg, proc]** | `test/process/lab_test.go` | `make crash-tests` |
| An exploration that was cut short says so and does not exit 0 | `TestTheReportSaysWhatWasNotDone`, `TestExploreSaysWhenItDidNotFinish` **[pg, proc]** | `internal/explore/explore_test.go`, `test/process/explore_test.go` | `make crash-tests` |

## What is not proved by a named test

Stated here because a matrix that only listed its wins would be an advertisement.

- **That a workflow is correct because exploring it found nothing.** The points
  are the boundaries ReLab can see, the pairs are capped, and
  `docs/explore.md` lists what is never looked at.
- **The published recovery-latency bound.** The worst case in
  `docs/reliability.md` — `LOST after` plus one reaper interval — is derived from
  the defaults and observed in the scenario corpus, not asserted by a test that
  fails if the bound is exceeded.
- **Two coordinators dividing work.** The restart test proves recovery from the
  database, not how several coordinators share the work of one busy database.
- **`queue-overload`.** Named in the code and deliberately not implemented; a
  scenario using it is rejected rather than run without it.
- **Anything under sustained load.** The stress test runs for a minute in CI and
  looks for broken interleavings, not for what hours of work do. There is no
  long-running result to point at.

These are the next things worth testing, in roughly that order.

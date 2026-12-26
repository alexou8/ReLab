# Reliability: what ReLab guarantees, and what it does not

This document is the authority on ReLab's guarantees. Where the README, the
package documentation and this file disagree, this file is correct and the
others are bugs.

Every claim here is backed by a test named in the text. A claim without a test
does not belong in this document. [`guarantees.md`](guarantees.md) is the same
mapping as a table, together with how to run each test and an explicit list of
what no test proves yet; `test/docs` fails the build if it cites a test that
does not exist.

---

## Delivery

**ReLab delivers at least once.** A task may execute more than once. There is no
configuration that makes it exactly-once, and there is no plan to add one,
because for external side effects it is not achievable.

A task executes a second time when:

- its handler failed and the retry policy has attempts remaining, or
- its lease expired while a worker still held it — because the worker crashed,
  or because it was alive but the coordinator could not tell.

The second case is the interesting one. A worker that is alive but unreachable
is indistinguishable from one that is dead, and the coordinator must choose
between leaving work stranded and running it twice. ReLab chooses to run it
twice, and bounds the damage with the idempotency ledger.

*Tested by:* `TestSIGKILLedWorkerLosesItsTaskAndTheRunStillSucceeds`,
`TestLeaseExpiryRequeuesTheTask`,
`TestFailingTaskRetriesThenDeadLettersAndFailsTheRun` for the retry case.

---

## Side effects

**An effect recorded under an idempotency key is performed at most once after it
has been recorded.**

`sdk.TaskContext.Do` performs an effect and records it in the `side_effects`
table under `run_id:task_name:operation`. A later attempt that finds a record
skips the effect, returns the recorded result, and emits `SIDE_EFFECT_SKIPPED`.

**The window this does not close.** The effect is external and the record is in
PostgreSQL. No transaction spans both, so a crash between performing the effect
and recording it produces a duplicate. The window is one `INSERT` wide. It is
real, and no amount of care inside ReLab closes it. The downstream can: send it
the effect's key, and a repeat it recognises does nothing. Tell ReLab so by
returning `sdk.Deduplicated(result)`, and that execution is not counted as a
duplicate. ReLab takes the handler's word for it. `crash-before-record.yaml` and
`crash-before-record-keyed.yaml` are the same crash with and without the key.

**Effects performed outside `Do` are not protected at all.** A handler that
calls an HTTP API directly gets no idempotency from ReLab.
`TaskContext.DoUnprotected` does not change that: it performs the effect every
time and only tells ReLab that it did.

**Duplicates are measured, not inferred.** Every execution that goes through `Do`
or `DoUnprotected` writes a row to `effect_executions` before it runs and marks
the outcome after, under the effect's own key. `duplicate_effects` counts
executions beyond the first per key, so an attempt that failed before reaching
its effect is not a duplicate, and an attempt with several effects does not hide
one. What this cannot see:

- **An effect ReLab is never told about.** A handler that calls an API directly,
  through neither method, leaves nothing to count. Two such charges report
  `duplicate_effects: 0`.
- **An effect that happened and reported failure.** It counts as not having
  happened, which is also how the ledger reads it.
- **Whether an execution with no outcome really happened.** A process killed
  inside an effect leaves one. It is counted as performed, so this can report a
  duplicate that did not occur; `unresolved_effects` in the report says how many
  executions that applies to.

**Nothing comes between an effect and its record.** Once a protected effect has
succeeded, recording it is the next thing that happens, on time of its own: a
step whose timeout ran out during the effect, or whose lease was lost, still has
the effect recorded. The outcome of the measurement is written beside the ledger
and waited for after it, for at most five seconds before the task is
acknowledged. A scenario can kill the worker in between, which is the window
above. Its other `after-effect` faults strike once the record is written.

**A failed effect is not recorded**, so the retry performs it again. This is
required for a retry to mean anything. It has a corollary: an effect that
succeeded externally but *reported* failure will be repeated. The external
API's own idempotency key is the only real answer, and a handler that has one
should pass it.

*Tested by:* `TestEffectSurvivesACrashBeforeAcknowledgement` (which SIGKILLs a
process between the effect and the acknowledgement),
`TestACrashBeforeRecordingIsMeasuredAsADuplicate` (which kills it inside the
window, and requires the duplicate to be reported),
`TestDoUnderConcurrencyPerformsTheEffectOnce`, `TestFailedEffectIsNotRecorded`,
`TestNothingComesBetweenAnEffectAndItsRecord`,
`TestAnEffectThatUsedUpItsTimeIsRecorded`,
`TestDuplicateEffectsAreMeasured`,
`TestAnExecutionWithNoOutcomeCountsAsPerformed`.

---

## Concurrent execution

**Two workers never execute the same attempt of the same task at the same time.**

This is enforced by the primary key on `task_attempts (task_id, attempt)`, not
by timing. A worker inserts a row when it begins executing; a second worker on
the same attempt gets a constraint violation and stops.

Note what this does *not* say. Two workers may execute the same *task* at once,
under different attempt numbers, when a lease expires while the first worker is
still running. That is the at-least-once duplicate described above, and it is
the case the idempotency ledger exists for.

*Tested by:* `TestThreeWorkersProcessAFanOutWithoutDoubleExecution`,
`TestConcurrentAttemptIsRefused`, and the `assertNoDuplicateAttempt` check in
`TestSIGKILLedWorkerLosesItsTaskAndTheRunStillSucceeds` and
`TestEffectSurvivesACrashBeforeAcknowledgement`.

---

## Who may write

**A worker changes an attempt only while it holds it.** Starting a task, renewing
its lease, completing it, failing it and beginning an effect all ask the same
thing first, in the transaction that makes the change: the attempt is the worker's
own, its lease has neither run out nor been revoked, the run is open, and the
worker has not been written off. A worker that comes back from a pause therefore
finds every one of these refused, whether or not anybody has taken the task over
yet. An injected fault asks as well: an attempt that has lost its task is not
struck any more.

**The question is answered after the waiting is over.** The transaction takes its
locks, then reads the database's clock and compares the lease with that. A lease
that ran out while the transaction stood in line has run out, and a task that
succeeded after a wait is dated after it. No process's own clock takes part.

**Locks are taken in one order:** the worker, its run, the run's tasks. A
cancellation, a completion and a recovery sweep that meet over one run line up at
the run and cannot deadlock. No transaction asks for a second connection while it
has one, since a pool that has run out is a deadlock PostgreSQL cannot see.

**A busy run costs only itself.** Its lock may be held for long, by a slow
transaction or by a process that was suspended in the middle of one. Whoever wants
it waits a tenth of a second, then gives up its connection and every other lock,
and asks again. A renewal, a sweep and a claim see to the other runs first and come
back to the busy one, and a worker that is waiting can still report itself. A lease
that could not be renewed for this reason is not taken for lost: the handler goes
on. But the lease does run out if its run stays locked for longer than it lasts,
and the attempt is then repeated like any other whose lease ran out.

**After the outcome is recorded** the lease is gone, and a scenario may still have
the task delivered again. Such a delivery begins no effect once the run is over or
the worker written off.

**What has already happened is recorded without asking**, and is the one exception.
The ledger's record of
an effect and the outcome of its measurement are not fenced. Each is written
under a key no other attempt overwrites, and refusing the record of an effect
that a worker performed as it lost its lease would only make the next attempt
perform it again. The exception is stated beside the helper that carries the rule,
`held` in `internal/engine/fence.go`.

*Tested by:* `TestAWorkerWithoutItsLeaseChangesNothing`,
`TestACompletionWaitsForTheSweepThatDecidesIt`,
`TestAWaitForALockDoesNotReviveALease`, `TestASuccessIsDatedAfterItsWait`,
`TestCancellingARunMeetsWhateverItsWorkerIsDoing`,
`TestADeliveryAfterTheRecordHasNoSayInAnEndedRun`,
`TestNoFaultStrikesAnAttemptThatWasRevoked`, `TestARenewalIsForOneAttempt`,
`TestNoEffectBeginsWithoutTheLease`,
`TestAnEffectPerformedAsTheLeaseWentIsStillRecorded`,
`TestNoTransactionNeedsASecondConnection`, `TestABusyRunCostsOnlyItsOwnLeases`,
`TestAWaitingWorkerStillReportsItself`,
`TestCompletionsWaitingForOneRunLeaveThePoolToOthers`,
`TestASweepIsNotHeldUpByABusyRun`, `TestAClaimLooksPastTheTasksOfABusyRun`,
`TestAClaimThatWaitsStillLooksAround`,
`TestAWorkerIsNotWrittenOffInTheMiddleOfAClaim`,
`TestOneStuckRunDoesNotStopTheRest`, and
`TestNoInterleavingBreaksRecovery`, which runs crash experiments with
sub-second leases while writing off live workers at random.

---

## The event journal

**A run's history is gapless, ordered, and closed.**

- Sequence numbers are allocated by incrementing a counter on the run row inside
  the appending transaction, so a rolled back append rolls back its number. A
  gap therefore means data loss, not a routine abort.
- No event may be appended to a run whose `completed_at` is set. A run's
  terminal event is its last one, so a finished run's story cannot change.
- Every payload carries a schema version. A payload the reading build does not
  understand is an error, not something to skip.

Reading a run verifies all three. `relab replay` refuses a journal that violates
any of them rather than reconstructing a plausible-looking wrong answer.

*Tested by:* `TestAppendConcurrentSeqIsGapless` (50 concurrent appends to one
run), `TestAppendRollbackReleasesSeq`, `TestAppendRefusesAClosedRun`,
`TestCorruptedEventProducesACategoryNotACrash`.

---

## Replay

**Replay reconstructs logical state. It does not re-execute handlers.**

Every `relab replay` audits what it read, because a journal can add up to a
state and still describe a history that could not have happened. The audit
reports an event the state machine does not allow at that point, an attempt that
was skipped, a finished run whose terminal event is missing, and any
disagreement with the `runs`, `tasks`, `task_attempts` and `artifacts` rows
written in the same transactions. Findings are in sequence order, the first
names the earliest event at fault, and the command exits non-zero. It is a check
for damage and for engine bugs: someone able to rewrite the journal and every
state table consistently can still produce a history it accepts.

What it reconstructs: which tasks ran, how many attempts each took, what they
produced, which artifacts they emitted (by content hash), which faults fired,
which effects were suppressed, and how the run ended.

What it does not reconstruct:

- Anything a handler did that was not recorded. If a handler wrote to a file and
  did not emit an artifact, replay does not know.
- External API responses. They are only reproducible when recorded through a
  fixture adapter, which ReLab does not ship in v1.
- Wall-clock timings. Two runs of the same workflow take different amounts of
  time, and `relab replay --diff` deliberately does not compare durations.

*Tested by:* `TestAuditNamesTheFirstOffendingEvent`,
`TestAuditRunFindsDamageInTheDatabase`, `TestReplayOfRecordedRunsMatches` (ten runs, three with recovery),
`TestReduceIsDeterministic`.

---

## Fault injection

**A scenario passes only if its faults happened.** A fault with an explicit
`at:` must be found in the journal, fired by that rule, at that point, on the
task and attempt it names; otherwise the `required_faults` check fails whatever
the scenario asserts. `optional: true` opts a fault out, and
probability-driven faults are never required, because not firing is one of their
outcomes.

What cannot fire is refused before a run is created: an unknown task or
workflow, an attempt beyond the step's `max_attempts`, a parameter the fault does
not read, and a fault type that would change nothing at its trigger point.

| Trigger point | When | Fault types |
|---|---|---|
| `after-task-lease` | claimed, not started | crash, latency, http-error, db-disconnect |
| `after-task-start` | started, handler not entered | crash, latency, http-error, db-disconnect |
| `after-effect` | an effect performed; a crash strikes before it is recorded, the others after. `target.effect` picks one by name | crash, latency, http-error, db-disconnect |
| `before-task-ack` | handler returned, outcome not recorded | all |
| `after-task-finish` | outcome recorded | crash, latency, duplicate-delivery |

`before-claim` is named in the code and refused: before a claim there is no task
for the fault to belong to.

**An experiment is isolated.** `relab test`, `relab demo` and `relab explore`
create a run only their own workers can claim, start workers that can claim
nothing else, and recover only that run, so they can share a database with each
other and with ordinary work. A worker is refused a run whose scenario it does
not hold in the version whose hash the run recorded. With `relab run --scenario
--detach` the run is instead open to any worker started with the same scenario.

**The same seed makes the same draws.** Probability draws and retry jitter are
derived from the run's seed and the place each is made, never from the run id,
so running again with the seed a report prints repeats them. It does not repeat
the interleaving: which worker claims what, and when, is the operating system's
decision.

**Exploring is not proving.** `relab explore` crashes a worker at every boundary
a clean run passed through, and at pairs of them. What it finds is real. What it
does not find it has not ruled out; [`explore.md`](explore.md) lists what it
never looks at.

*Tested by:* `TestAScenarioWhoseFaultNeverFiredFails`,
`TestExploreTellsThreeWorkflowsApart`,
`TestShippedCrashScenariosFailWithoutTheirCrash`, `TestEveryMatchingFaultFires`,
`TestValidateForAWorkflow`, `TestAnOrdinaryWorkerCannotTakeAnExperimentsWork`,
`TestAnEditedScenarioIsNotSubstituted`,
`TestExperimentsShareADatabaseWithoutTouchingEachOther`, `TestDrawsDoNotDependOnTheRun`,
`TestTheSameSeedGivesTheSameRetryDelays`.

---

## Recovery timing

These are the defaults. They are stated once, in `internal/config`, and every
process reads them from there.

| Setting | Default | What it controls |
|---|---|---|
| Lease duration | 30s | How long a claim is valid without renewal |
| Lease renewal | 10s | How often a worker extends its leases |
| Heartbeat | 5s | How often a worker reports liveness |
| SUSPECT after | 3 missed beats | When a worker is doubted |
| LOST after | 5 missed beats | When its leases are released |
| Reaper interval | 1s | How often expired leases are swept |
| Task timeout | 5m | How long one handler execution may take |

**Worst-case recovery latency** from a worker's death to its task being
claimable again is bounded by `LOST after` (25s) plus one reaper interval, or by
the lease duration plus one reaper interval, whichever comes first. In practice
the worker-lost path is faster, because a lost worker's leases are released
immediately rather than serving out their remainder.

**A clean shutdown takes nothing away from a task.** A worker asked to stop claims
no more and finishes what it has, renewing its leases and reporting itself alive
until it is through. A task longer than a lease is not taken from it, and one on
its last attempt is not dead-lettered by a redeploy. Each task's own timeout bounds
the wait, or `RELAB_DRAIN_TIMEOUT` if that is set and shorter. It counts from the
request to stop, and a claim that was under way comes out of the same time. What is
still going then is cancelled and handed back, and counts as an attempt like any
other that was cut off.

**A handler that ignores its timeout does not keep a stopping worker for ever.** A
lease duration after the last timeout has passed the worker cancels what is left,
gives it one more, and leaves with an error. Its lease is kept until then, because
nobody else should start on a task this process is still busy with.

**It is never load-bearing either.** Having finished, the worker records itself
`STOPPED` and releases any lease it still holds. None of that is relied on: a worker that is killed says nothing, and the reaper's `LOST` path
recovers its tasks exactly as it always has. The distinction exists so an
operator reading the worker table can tell an expected absence from a crash, not
so recovery gets faster.

Three constraints are enforced by `config.Timing.Validate` rather than left to
documentation:

- The renewal interval must be at most half the lease duration. A single failed
  renewal must not cost a worker its task.
- The SUSPECT threshold must be at least 2 beats. **One missed heartbeat never
  means failure** — a GC pause or a scheduling hiccup is common, and reclaiming
  work from a healthy worker turns a hiccup into duplicate execution.
- The LOST threshold must exceed the SUSPECT threshold.

**The lease does not bound how long a task may take.** It is a claim the
renewal loop keeps alive; the step's timeout bounds the work. Conflating the two
was a real bug, found by the process-level crash suite and recorded in
`docs/decisions/0004`.

**A worker that has been written off stays written off.** `LOST` and `STOPPED`
workers may not heartbeat, claim or renew. A process that finds itself declared
lost, after its machine was suspended for example, stops the tasks it was
executing and registers again as a new worker. If one of them does not stop within a
lease duration it exits with an error instead: only the end of the process ends that
handler, and a new worker in its place could be given the same task. The in-process runner behind
`relab run` heartbeats and renews like any other, and reports an error instead.

*Tested by:* `TestWorkerBecomesSuspectBeforeLost`,
`TestLostWorkerReleasesItsLeasesImmediately`,
`TestLongTaskSurvivesManyLeasePeriods`, `TestTimingValidate`,
`TestAWorkerThatIsGoneHoldsNothing`, `TestALostWorkerStopsAndComesBackAsANewOne`,
`TestAnInProcessRunKeepsItsLease`,
`TestAStoppingWorkerKeepsWhatItIsExecuting`, `TestAClaimUnderWayIsExecuted`,
`TestTheDrainTimeoutEndsTheWait`, `TestTheDrainTimeoutCountsFromTheRequest`,
`TestAStuckHandlerDoesNotKeepAWorkerForever`,
`TestALostWorkerDoesNotComeBackWhileItsHandlerRuns`,
`TestGracefulShutdownDoesNotStrandWork`.

---

## Cancellation

**Cancelling a run stops everything that has not started. A task already
executing is not interrupted.**

The coordinator has no channel to a worker's goroutine, and inventing one would
give a guarantee that only holds while the worker is reachable — which is when
it is least likely to be. Instead the task's lease is expired, the worker
discovers the loss when it tries to record its outcome, and its result is
discarded.

**Consequence:** a cancelled run may still have a handler running until its
worker next renews the lease, finds it gone and cancels the handler's context. An
effect it has begun still happens. It can begin no other through `Do` or
`DoUnprotected`.

**A handler that ignores its context cannot be stopped.** ReLab can refuse to
record what it returns and refuse it further effects through `Do`; what it does
by calling an API directly goes on until its process ends. `relab worker` does
not leave over one handler, since it may be executing others, unless it is stopping
or has been written off. The worker
processes of an experiment exist for nothing else: if whoever started them dies,
they cancel the run, then their handlers, and one whose handler has not stopped a
lease duration later is killed.

*Tested by:* `TestCancelRunEndsEveryUnstartedTask`,
`TestCancelledRunsInFlightTaskIsNotRequeued`,
`TestAnAbandonedWorkerIsRevokedThenStopped`.

---

## Coordinator restart

**A coordinator holds no state in memory, so there is nothing to resume.**

Recovery is a sweep over database rows. Any number of coordinators may run at
once — the sweep locks a run before it recovers anything in it and then looks
again, so the second of two finds nothing left to do — and one that restarts
simply sweeps again. A run that is busy, or cannot be recovered, does not keep a
sweep from the others.

*Tested by:* `TestCoordinatorRestartResumesFromTheDatabase`, which discards the
engine mid-run and builds a new one against the same database, and
`TestARunThatCannotBeRecoveredDoesNotStopTheSweep`.

---

## Metrics, and what to conclude from them

| Metric | Reading |
|---|---|
| `duplicate_executions_total` | Should always be 0. Non-zero is a scheduler bug, not load. |
| `task_lease_expirations_total` | Rising means workers are dying or overloaded. |
| `worker_lost_total` | Compare against deploys; a spike without one is a real problem. |
| `side_effects_skipped_total` | Non-zero is the ledger working, not a fault. |
| `task_retries_total` | Rising with no lease expirations means handlers are failing. |
| `queue_depth` | Rising means the pool is not keeping up. |
| `recovery_time_seconds` | Read the p95, not the mean. |

---

## What ReLab is not

- **Not a Temporal replacement.** No durable timers, no signals, no queries, no
  child workflows, no versioned workflow code with deterministic replay of
  handler logic.
- **Not exactly-once.** See above.
- **Not multi-region.** One PostgreSQL database is the whole system.
- **Authenticated only by shared bearer tokens.** Two roles, no accounts, no
  sessions, no expiry, and no per-token audit identity. A loopback deployment
  may run with no tokens at all; a non-loopback one has to configure them or
  declare itself insecure. See `SECURITY.md`.
- **`queue-overload` is not implemented.** It is named in the code and rejected
  at scenario-parse time, so no scenario can silently run without it.
- **Not a general-purpose task queue.** Throughput is bounded by one Postgres
  instance; see `docs/benchmarks.md` for measured numbers.

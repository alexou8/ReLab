# Reference

The commands, the SDK, the scenario format and how releases are cut. What ReLab
guarantees is in [`reliability.md`](reliability.md), which wins wherever the two
disagree.

- [CLI](#cli)
- [Reading a run](#reading-a-run)
- [SDK](#sdk)
- [Fault injection](#fault-injection)
- [Releases](#releases)

## CLI

```
relab server                                 # control plane: recovery sweep + HTTP API
relab worker --concurrency 4                 # a worker process
relab worker --scenario s.yaml               # a worker that injects a scenario's faults

relab workflow validate <file>               # no database needed
relab workflow register <file>
relab workflow list

relab run <workflow> [--scenario f.yaml]     # run it, in this process
relab run <workflow> --detach                # create it for a worker pool
relab run inspect <run-id>                   # the event timeline
relab run cancel <run-id>
relab runs list [--status] [--workflow]

relab replay <run-id> [--diff]               # reconstruct state; --diff exits non-zero on divergence
relab demo                                   # the whole story in one command
relab explore <workflow>                     # crash it at every point a clean run has; exit 0/1/2
relab explore <workflow> --minimize <file>   # reduce a failing scenario to the faults that matter
relab test <workflow> --scenario <file>      # exit 0/1, for CI
relab bench <workflow> --workers N --fault-rate P --runs M

relab workers                                # liveness
relab migrate
relab export [run-id...]                     # JSON snapshot in the read API's shapes
```

Every command takes `--json`.

`relab test` output:

```
PASS worker-crash-during-analyze
  recovery time      1.85s
  retries            0
  lost tasks         0
  duplicate effects  0
  faults injected    1
  final state        SUCCEEDED
```

`relab explore` and `relabtest`, which does the same for your own handlers from
`go test`, are described in [`explore.md`](explore.md).

## Reading a run

`relab run inspect <run-id>` prints the journal in order. After a worker dies
holding a task, these are the events to look for:

| Event | What it means |
|---|---|
| `TASK_LEASED attempt=1` | A worker won the claim |
| `TASK_STARTED attempt=1` | The handler was entered |
| *(the process dies, and writes nothing)* | |
| `WORKER_LOST leases_released=1` | The worker missed five heartbeats |
| `TASK_LEASE_EXPIRED attempt=1` | Nobody renewed the hold on the task |
| `TASK_REQUEUED next_attempt=2` | The task went back to the queue |
| `TASK_LEASED attempt=2` | A worker took it again |
| `SIDE_EFFECT_SKIPPED` | The retry found the effect recorded and did not repeat it |
| `RUN_SUCCEEDED` | Every task finished |

`WORKER_LOST` and `TASK_LEASE_EXPIRED` come from two independent clocks, the
heartbeat and the lease, so either can be recorded first, and a run can recover
before the worker is declared lost at all.

`relab replay <run-id> --diff` rebuilds the run's state from those events alone,
compares it with the tables, and exits non-zero on any difference.

## SDK

A workflow is YAML plus Go handlers. They are separate on purpose: the
definition is data that can be hashed, versioned, diffed and replayed, and a
handler is code that cannot.

```yaml
name: data-pipeline
version: 1
steps:
  - name: import
    handler: import_csv
    retry: {max_attempts: 3, initial_delay: 1s, multiplier: 2, max_delay: 30s, jitter: 0.2}
  - name: validate
    handler: validate_rows
    depends_on: [import]
```

```go
reg := sdk.NewRegistry()

reg.MustHandle("import_csv", func(ctx context.Context, tc *sdk.TaskContext) (any, error) {
    // Anything with an external effect goes through Do, which records it and
    // skips it on a retry. This is the only mechanism that does so.
    result, err := tc.Do(ctx, "charge", func(ctx context.Context) (any, error) {
        return billing.Charge(ctx, amount)
    })
    if err != nil {
        return nil, err
    }

    // Emit records an output by content hash, so replay can compare it.
    tc.Emit("imported.csv", "text/csv", data)

    return map[string]int{"rows": len(rows)}, nil
})
```

A failure that retrying cannot fix is marked, so the scheduler stops
immediately instead of spending its remaining attempts:

```go
return nil, sdk.Permanent(fmt.Errorf("malformed row %d: %w", i, err))
```

An effect that deliberately bypasses the ledger can still be measured.
`DoUnprotected` performs it every time and only tells ReLab that it did, which is
how the control half of `relab demo` is counted:

```go
result, err := tc.DoUnprotected(ctx, "charge", chargeCustomer)
```

## Fault injection

Five fault types, none of them a flag the scheduler consults — a fault the
scheduler knows about is one it can be written to survive without the recovery
path ever running. `worker-crash` and `latency` degrade the real system:
a real `SIGKILL`, and a real delay that pushes the task towards its lease.
`http-error`, `db-disconnect` and `duplicate-delivery` produce the failure the
dependency would have produced, at the point the task would have seen it.

| Type | What it does |
|---|---|
| `worker-crash` | `SIGKILL`s the worker process. No cleanup, no lease release |
| `duplicate-delivery` | Invokes the handler again after the task completed, as a re-delivered message would |
| `latency` | Really sleeps, pushing the task towards its lease and timeout |
| `http-error` | Fails the task as an outbound call would |
| `db-disconnect` | Fails the task as a dropped connection would. It reports the failure rather than closing the worker's shared pool, which would take out every other task on that worker and make the scenario test several things at once |

A sixth, `queue-overload`, is named in the code and **not implemented**. Queue
contention is a property of the whole pool rather than of one task, so it does
not fit the per-task trigger-point model the others use. A scenario using it is
**rejected** rather than run without it: silently accepting one would report a
passing reliability test that never ran.

```yaml
name: worker-crash-during-analyze
seed: 42
faults:
  - type: worker-crash
    target: {task: analyze, attempt: 1}
    at: after-task-start
assert:
  run_status: SUCCEEDED
  lost_tasks: 0
  duplicate_effects: 0
  max_recovery_time_ms: 5000
  faults_injected: 1
```

Assertions are answered from the event journal, never from counters the runtime
kept as it went: a counter records what the code that increments it noticed.
`faults_injected` exists so a scenario cannot pass because nothing happened, and
every fault with an explicit `at:` has to be found on the task and attempt it
names or the scenario fails. The trigger points, and which faults work at each,
are in [`reliability.md`](reliability.md#fault-injection).

`duplicate_effects` is the one that cannot be answered from the journal, because
an effect nobody suppressed leaves no event behind. It is measured instead: every
execution that goes through `Do` or `DoUnprotected` writes a row to
`effect_executions` before it runs, and the assertion counts executions beyond
the first per effect. [`reliability.md`](reliability.md#side-effects) says what
that can and cannot see. Everything else, from run status to faults injected,
comes from replaying the events.

### Scenarios that are supposed to fail

A control is only useful if its failure is checked. `expect_failures` names the
assertions a scenario must fail:

```yaml
assert:
  run_status: SUCCEEDED
  duplicate_effects: 0
expect_failures: [duplicate_effects]
```

`relab test` still prints FAIL and still exits non-zero for such a scenario. The
declaration never turns a failure into a pass; it lets the corpus test tell the
failure that was predicted from any other. A declared failure that does not
happen, or an undeclared one that does, breaks the corpus.
[`worker-crash-unprotected`](../examples/scenarios/worker-crash-unprotected.yaml)
is the one in use.

`relab test` refuses probability-driven scenarios unless `--allow-random` is
passed, because a corpus entry that passes or fails by luck is not a regression
test.

## Releases

Versions are tagged `vMAJOR.MINOR.PATCH` and cut by pushing the tag: the
[release workflow](../.github/workflows/release.yml) re-runs the unit, scenario
and process-level suites against the tagged commit, installs the module at the tag
and imports it from another one, and only then publishes binaries for
`linux/amd64`, `linux/arm64`, `darwin/amd64` and `darwin/arm64`, a SHA-256
checksum file, an SPDX SBOM, and a container image for both Linux architectures at
`ghcr.io/alexou8/relab`. A pull request that touches any of this rehearses all of
it but the publishing.

Go's module proxy keeps a version for good once anyone has asked for it. A tag is
therefore never moved: a broken release is followed by the next patch version, with
a `retract` directive for the broken one.

```bash
sha256sum -c --ignore-missing relab_<version>_SHA256SUMS
```

Until `v1.0.0` the API, the CLI, the file formats and the SDK may change in a
minor release, and every such change is listed in
[`CHANGELOG.md`](../CHANGELOG.md). It also says what `v1.0.0` waits on.

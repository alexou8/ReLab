# ReLab

**Kill real workers at the points where your workflow can crash, and get back a short scenario for what breaks.**

Kill a worker after it has charged a customer and before its task is acknowledged.
Charged through ReLab's ledger, which had recorded the charge by then, the
customer pays **once**. Charged directly, **twice**.

**[Live demo](https://relabca.vercel.app)** (a recording of real runs, no sign-up): [open one of the failures further down](https://relabca.vercel.app/?cell=effectful-unprotected/charge/1/before-ack#failure), with its journal, its scenario and the version that survives it.

[![The same worker crash in two workflows. The protected one is charged once and passes; the unprotected one is charged twice and fails.](docs/media/same-crash-two-outcomes.gif)](https://relabca.vercel.app/#experiment)

One window is left, and it is not the one shown: a crash after the charge and
before the ledger has recorded it. The retry then charges again, with the ledger
too. No bookkeeping on ReLab's side can close it; an idempotency key at the
provider can. `relab explore` reports it as [a hazard](docs/explore.md#the-hazard).

[![ci](https://github.com/alexou8/relab/actions/workflows/ci.yml/badge.svg)](https://github.com/alexou8/relab/actions/workflows/ci.yml)
[![license](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE)
[![go](https://img.shields.io/badge/go-1.26-blue)](go.mod)

```console
$ relab explore examples/effectful-unprotected.yaml

  task    after claim  after start  effect, no record  done, no ack  delivered twice
  import  pass         pass         -                  pass          pass
  charge  pass         pass         fail               fail          fail
  report  pass         pass         -                  pass          pass
```

`relab explore` runs a workflow once and reads the crash points from that run.
Then it kills a real worker process at one after the other, in a new run every
time, and tries pairs of those that survive, until a budget of runs is spent. A
run passes if it finishes, loses no task, repeats no effect and leaves a history
that checks out. A failure is repeated and written as a scenario file you can keep
as a regression test. One that took two faults and breaks the same way every time
is first reduced to those it needs; one that does not is reported as unstable, as
it was found. This is a bounded search: a clean report is evidence about the runs
that were made, not proof, and
[says what was not looked at](docs/explore.md#what-it-does-not-tell-you).
The table is the top of a report that took 36 seconds on a 16-core machine.

**It works on your handlers too**, from `go test` in your own module:

```go
func TestMain(m *testing.M) { relabtest.Main(m, registry) }

func TestOrderSurvivesCrashes(t *testing.T) {
	relabtest.Explore(t, "order.yaml", relabtest.Options{})
}
```

[`examples/bring-your-own`](examples/bring-your-own) is a complete module that
does this, and finds a bug in a handler that ReLab has never heard of.

## One of those crashes, up close

`relab demo` runs two versions of one workflow and kills the worker in both after
it has charged the customer and before it can say so. Both finish and report
success. Only one of them charged the customer once:

```text
Same crash, two outcomes           protected        unprotected
workflow finished                  SUCCEEDED        SUCCEEDED
tasks lost                         0                0
charges the payment stand-in saw   1                2
ReLab: duplicate_effects = 0       PASS (found 0)   FAIL (found 1)
```

The payment provider is a stand-in that counts charges; no money is involved.

- **The crash is real.** A separate worker process is killed with `SIGKILL`
  (`TerminateProcess` on Windows), with no cleanup and no lease release.
  [`test/process/crash_test.go`](test/process/crash_test.go)
- **A fault that did not happen fails the test.** Each one has to be found in the
  journal, on the task and attempt it was aimed at. [`internal/assert/assert_test.go`](internal/assert/assert_test.go)
- **The failing half is tested too.** CI requires the unprotected run to fail,
  and to fail on that assertion alone. [`test/scenarios/demo_test.go`](test/scenarios/demo_test.go)
- **Duplicates are counted from executions**, not worked out from attempts. An
  effect run through `Do` or `DoUnprotected` leaves a row before it starts. A row
  with no outcome, because the process died inside the effect, counts as having
  happened. An effect that happened and returned an error does not, and neither
  does one the receiver confirmed as a repeat (`DEDUPLICATED`), which rests on
  the handler reporting it with `sdk.Deduplicated`.
  [`internal/effect/effect.go`](internal/effect/effect.go)
- **The history can be checked.** `relab replay` rebuilds a run from its events
  and names the first one that could not have happened. [`internal/replay/audit_test.go`](internal/replay/audit_test.go)

ReLab is a reliability testing and replay tool. It is not a Temporal replacement:
it has no durable timers, no signals, no queries and no versioned workflow code.

## How it works

```text
  relab CLI ───────SQL──────►┌──────────────────┐
                             │  PostgreSQL 16   │
  relab worker × N ──SQL────►│                  │
    claim, heartbeat, renew  │  runs, tasks     │
                             │  events          │
  relab server ─────SQL─────►│  side_effects    │
    ▲  recovery sweep,       │  effect_         │
    │  read-only HTTP API    │    executions    │
   HTTP                      └──────────────────┘
    │
  dashboard
```

1. A worker claims a task by taking a **lease** on it, and renews it while it works.
2. A **scenario** says where to break things: kill this worker after this step,
   deliver this task twice, hold this upstream down.
3. A dead worker stops renewing. Another process sees the lease expire and puts
   the task back in the queue, which is also what has to happen when a machine
   loses power.
4. Every state change and the **event** describing it commit in one transaction,
   in a sequence without gaps.
5. **Assertions** read that history and exit 0 or 1, so a scenario can gate CI.

The processes coordinate only through the database. There is no message bus and
no RPC between them; the one HTTP hop is the dashboard reading the API.
[`docs/architecture.md`](docs/architecture.md) has the full picture.

## Quick start

With Docker and nothing else:

```bash
git clone https://github.com/alexou8/relab && cd relab
docker compose run --rm --build demo
```

CI runs that command on every push. The demo carries its workflow with it, starts
its own workers and stages the crash itself.

With Go 1.26 or later and a PostgreSQL 16 database, from any directory:

```bash
go install github.com/alexou8/relab/cmd/relab@latest

# A throwaway database. Give it a few seconds to start, or use one you have.
docker run -d --name relab-postgres -p 127.0.0.1:5432:5432 \
  -e POSTGRES_USER=relab -e POSTGRES_PASSWORD=relab postgres:16
export RELAB_DSN='postgres://relab:relab@localhost:5432/relab?sslmode=disable'

relab demo
```

`@latest` is the newest [release](https://github.com/alexou8/relab/releases),
which also has binaries for Linux and macOS, or the newest commit on `main` while
there is none.

The workflows to explore are files of this repository, so from a checkout:

```bash
relab explore examples/effectful-unprotected.yaml   # exits 1: it broke
```

**To break something by hand**, the full stack is PostgreSQL, the API, three
workers and the dashboard at <http://localhost:3000>:

```bash
docker compose up --build -d
docker compose exec api relab run /examples/data-pipeline.yaml --detach
docker compose kill worker-2          # no graceful shutdown
docker compose exec api relab runs list
docker compose exec api relab run inspect <run-id>
```

Whether `worker-2` was holding a task when it died is up to chance here, which is
what the other commands are for. They, the Go SDK and the scenario format are in
[`docs/reference.md`](docs/reference.md).

## Engineering decisions

- **[At least once, never exactly once.](docs/decisions/0005-at-least-once-not-exactly-once.md)**
  An external effect and the record of it cannot share a transaction. ReLab tests
  a crash between the two and reports the duplicate.
- **[PostgreSQL is the only datastore.](docs/decisions/0001-postgres-as-the-only-datastore.md)**
  It costs throughput and buys a journal that commits with the state it describes.
- **[A gapless sequence per run.](docs/decisions/0002-gapless-event-sequence.md)**
  A missing number means lost data, not a routine rollback.
- **[Leases are renewed, not extended up front.](docs/decisions/0004-lease-renewal-not-lease-deadline.md)**
  A slow task keeps its lease; a dead worker loses it quickly.
- **[The scheduler never knows about a fault.](docs/decisions/0007-faults-degrade-the-real-system.md)**
  A fault it could see is one it could be written to survive.

## Limitations

- Only effects that go through `TaskContext.Do` are protected, and only those
  through `Do` or `DoUnprotected` are measured. A handler that calls an API
  directly is invisible to both.
- Replay rebuilds state. It does not run handlers again or reproduce what an
  external API answered.
- One region and one database. If PostgreSQL is lost, everything is.
- The API has shared bearer tokens with two roles, and no accounts, expiry or
  audit trail. It refuses to listen beyond loopback without tokens unless told
  to. See [`SECURITY.md`](SECURITY.md).
- The journal has no retention policy and grows without bound.

[`docs/reliability.md`](docs/reliability.md) is the authority on what is
guaranteed, and [`docs/guarantees.md`](docs/guarantees.md) pairs each claim with
its test and lists what no test proves.

## Testing

```bash
make check          # vet, lint, go test -race ./..., and the separate module
make scenarios      # every file in examples/scenarios/
make crash-tests    # real worker binaries, killed with SIGKILL
make stress         # the same at random for a minute, with sub-second leases
npm --prefix web test   # the dashboard in a browser, after `npm run build`
```

Database tests get a fresh PostgreSQL database each, and skip when
`RELAB_TEST_DSN` is unset. No reliability claim rests on a mock. Measured throughput, with method and hardware, is in
[`docs/benchmarks.md`](docs/benchmarks.md).

## Roadmap

- A fixture adapter, so external API responses are reproducible under replay.
- Differential replay across workflow versions, and conditional edges (`when:`).
- Retention and archival for the journal.
- A broker in place of the PostgreSQL queue, for throughput beyond one instance.

## Documentation

| | |
|---|---|
| Use it | [Exploring](docs/explore.md), [reference](docs/reference.md), [deployment](docs/deployment.md), [operations](docs/operations.md), [HTTP API](docs/openapi.yaml) |
| Trust it | [Reliability](docs/reliability.md), [guarantees and their tests](docs/guarantees.md), [security](SECURITY.md), [benchmarks](docs/benchmarks.md) |
| Understand it | [Architecture](docs/architecture.md), [schema](docs/schema.md), [decisions](docs/decisions/), [requirements](docs/prd.md) |
| Change it | [Contributing](CONTRIBUTING.md), [conventions](CLAUDE.md), [changelog](CHANGELOG.md), [support](SUPPORT.md), [code of conduct](CODE_OF_CONDUCT.md) |

## License

[Apache License 2.0](LICENSE).

# ReLab

**Kill a worker mid-task and find out whether your workflow really recovered.**

[![ci](https://github.com/alexou8/relab/actions/workflows/ci.yml/badge.svg)](https://github.com/alexou8/relab/actions/workflows/ci.yml)
[![license](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE)
[![go](https://img.shields.io/badge/go-1.25-blue)](go.mod)

**[Live demo: relabca.vercel.app](https://relabca.vercel.app)** (a recording of
real runs, no sign-up)

<!-- gif: see web/scripts/capture-gif.mjs
[![The same worker crash in two workflows. The protected one is charged once and passes; the unprotected one is charged twice and fails.](docs/media/same-crash-two-outcomes.gif)](https://relabca.vercel.app/#experiment)
-->

One workflow, run twice. Both times the worker is killed after it has charged the
customer and before it can say so. Both workflows finish and report success. One
customer was charged once, the other twice, and only one of those runs passes:

```text
Same crash, two outcomes           protected        unprotected
workflow finished                  SUCCEEDED        SUCCEEDED
tasks lost                         0                0
charges the payment stand-in saw   1                2
ReLab: duplicate_effects = 0       PASS (found 0)   FAIL (found 1)
```

That is the output of `relab demo`. The payment provider is a stand-in that
counts the charges it receives; no money is involved.

- **The crash is real.** A separate worker process is killed with `SIGKILL`, with
  no cleanup and no lease release. [`test/process/crash_test.go`](test/process/crash_test.go)
- **The failing half is tested too.** CI requires the unprotected run to fail,
  and to fail on that assertion alone. [`test/scenarios/demo_test.go`](test/scenarios/demo_test.go)
- **Duplicates are counted, not inferred.** Each measured effect writes a row
  before it runs, so a crash in the middle still shows.
  [`internal/effect/effect.go`](internal/effect/effect.go)
- **The history can be checked.** A pure function rebuilds a run from its events
  and refuses a journal with a gap. [`internal/replay/reduce_test.go`](internal/replay/reduce_test.go)

ReLab is a reliability testing and replay tool. It is not a Temporal replacement:
it has no durable timers, no signals, no queries and no versioned workflow code.

<!-- Slot: crash-point matrix. -->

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

1. A worker claims a task by taking a **lease** on it, and renews the lease while
   it works.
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
[`ARCHITECTURE.md`](ARCHITECTURE.md) has the full picture.

## Quick start

`relab demo` needs an empty PostgreSQL 16 database and nothing else. It starts
its own workers and stages both crashes itself, so there is no timing to get
right. Point it at a database no other ReLab worker is using.

**With Docker:**

```bash
docker compose run --rm --build demo
```

**With Go 1.25+ and your own PostgreSQL:**

```bash
export RELAB_DSN='postgres://relab:relab@localhost:5432/relab?sslmode=disable'
go run ./cmd/relab demo
```

**Then break something by hand.** The full stack is PostgreSQL, the API, three
workers and the dashboard at <http://localhost:3000>:

```bash
docker compose up --build -d
docker compose exec api relab run /examples/data-pipeline.yaml --detach
docker compose kill worker-2          # no graceful shutdown
docker compose exec api relab runs list
docker compose exec api relab run inspect <run-id>
```

Whether `worker-2` was holding a task when it died is up to chance here, which is
why the demo comes first.

**Test a workflow of your own** with a scenario file, as in
[`examples/scenarios/`](examples/scenarios/). Commands, the Go SDK and the
scenario format are in [`docs/reference.md`](docs/reference.md).

## Engineering decisions

- **[At least once, never exactly once.](docs/decisions/0005-at-least-once-not-exactly-once.md)**
  An external effect and the record of it cannot share a transaction. ReLab
  narrows that window to one `INSERT`, tests a crash inside it, and reports the
  duplicate.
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
make check          # vet, lint, go test -race ./...
make scenarios      # every file in examples/scenarios/
make crash-tests    # real worker binaries, killed with SIGKILL
npm --prefix web test   # the dashboard in a browser, after `npm run build`
```

Database tests each get a fresh PostgreSQL database and skip when
`RELAB_TEST_DSN` is unset. There is no mock-only reliability claim: what is being
tested is PostgreSQL's behaviour and a dead process's, and a mock has neither.
Measured throughput, with method and hardware, is in
[`docs/benchmarks.md`](docs/benchmarks.md).

## Roadmap

- A broker in place of the PostgreSQL queue, for throughput beyond one instance.
- A fixture adapter, so external API responses are reproducible under replay.
- Conditional edges (`when:`) in workflow definitions.
- Differential replay across workflow versions.
- Retention and archival for the journal.

## Documentation

| | |
|---|---|
| Use it | [Reference](docs/reference.md), [deployment](docs/deployment.md), [operations](docs/operations.md), [HTTP API](docs/openapi.yaml) |
| Trust it | [Reliability](docs/reliability.md), [guarantees and their tests](docs/guarantees.md), [security](SECURITY.md), [benchmarks](docs/benchmarks.md) |
| Understand it | [Architecture](ARCHITECTURE.md), [schema](DATA.md), [decisions](docs/decisions/), [requirements](PRD.md) |
| Change it | [Contributing](CONTRIBUTING.md), [conventions](CLAUDE.md), [changelog](CHANGELOG.md), [support](SUPPORT.md), [code of conduct](CODE_OF_CONDUCT.md) |

## License

[Apache License 2.0](LICENSE).

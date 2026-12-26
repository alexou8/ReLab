# Changelog

All notable changes to ReLab are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and ReLab aims to
follow [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

Until `v1.0.0`, the public surfaces below may change in a minor release, and
each such change is listed here:

- the HTTP read API,
- the CLI's commands, flags and `--json` output,
- the workflow and scenario file formats,
- the `sdk` package,
- the database schema, which is migrated forward and never edited in place.

## [Unreleased]

### Fixed

- The live dashboard shows all of a run's tasks. It showed the first 100 and did
  not say there were more. It now loads up to 2,000, and says so when a run has
  more than that.
- The status and workflow filters of the dashboard's run list search every run,
  not the newest 100. Each count says which runs it was taken over.
- The dashboard no longer says a control plane "could not be reached" when it
  answered with an error, and a rejected token points at `RELAB_API_TOKEN`.

### Changed

- The README's GIF opens on the finished comparison.

## [0.1.0] - 2026-12-25

The first release: a workflow engine on PostgreSQL that records everything it
does, faults that really happen to it, and a search for the crashes a workflow
does not survive. It is for testing how workflows recover, on infrastructure you
run. "Fixed" and "Changed" below are relative to the repository before the
release, for those who used it from source.

### Added

- **`relab explore <workflow>`.** Reads the crash points from one clean run,
  kills a real worker at each of them in a run of its own, then tries pairs up
  to `--max-runs`. What breaks is repeated, reduced until no fault in it can be
  left out, and written as a scenario `relab test` runs. Exits 0, 1 or 2 for
  clean, broken and incomplete. See `docs/explore.md`.
- `relab version`, which also knows a binary made by `go install` at a version.
- A stress test that runs crash experiments with sub-second leases while writing
  off live workers at random, for a minute under the race detector in CI.
- CI fails on a known vulnerability in what is built or shipped. `SECURITY.md`
  says how an advisory that has no fix is accepted.

- The dashboard opens with one crash that ended two ways, and has a crash-point
  matrix from recorded explorations. A cell that did not pass opens the journal
  its run recorded, the same fault in the other workflows, and the scenario to
  copy or download, at an address that outlives the recording. The `record demo`
  workflow makes all of it. An old run link leads to the run that shows the same
  scenario now.
- `relab explore --json` has each failure's scenario in `scenario_yaml`, and
  `relab export <run-id>...` only the workers those runs had.

- **`relabtest`, a public package** for exploring and testing your own handlers
  from `go test` in your own module. Workers are the test binary started again,
  so the kills are real. `examples/bring-your-own` is a separate module that
  does it.

- **Isolated experiments** (migration 004). A scenario's run can be claimed only
  by the workers started for it, they can claim nothing else, and its compressed
  recovery windows no longer declare unrelated workers lost. A worker must hold
  the exact scenario, by hash, that a run was created under. `relab worker --run`
  serves one run and exits when it ends.
- `sdk.Deduplicated`, for an effect whose downstream recognised a repeat.
- `relab test` uses a two-second lease unless the environment sets one, so a
  crash scenario takes seconds instead of half a minute.

- **Scenarios prove their faults happened.** Every fault with an explicit `at:`
  must be found in the journal on the task and attempt it names, or the scenario
  fails; `optional: true` opts out. Task names, attempts, parameters and
  type/point combinations are validated before a run is created. `before-claim`,
  which was accepted and never evaluated, is refused.
- An `after-effect` trigger point, between an effect and its record, and
  `duplicate-delivery` at `before-task-ack`.

- **Replay audit.** `relab replay` now checks that the journal describes a
  possible history and agrees with the state tables, names the first offending
  sequence number, and exits non-zero when it does not. It used to compare the
  journal with itself, so a finished run missing its terminal event passed.

- **API authentication.** `RELAB_API_TOKENS` configures shared bearer tokens in
  two roles (`viewer`, `operator`); every `/api/v1` endpoint then requires one,
  while `/healthz` and `/readyz` stay open for probes. Tokens are compared as
  SHA-256 digests in constant time, and missing, malformed and unknown tokens
  are answered identically so a caller cannot learn which tokens exist.
- **Fail-closed exposure default.** A server asked to bind a non-loopback
  address with no tokens configured refuses to start, naming both ways out.
  `RELAB_INSECURE_NO_AUTH=true` is the deliberate opt-out, and the compose stack
  sets it because it is a development stack.
- **Bounded queries.** `/api/v1/runs/{id}/events` and `/api/v1/runs/{id}/tasks`
  are paginated by keyset — `after_seq` and `after_task`, with `has_more` in the
  body — so no single request can ask a deployment for an entire journal. The
  existing `events` and `tasks` keys are unchanged; the dashboard follows
  `has_more` to the end, because a partial journal produces a confident wrong
  verdict rather than an obviously missing one.
- **Request limits.** A body-size cap, a cap on the `limit` query parameter, and
  a token-bucket rate limit per token — or per source address where no tokens
  are configured — answering 429 with `Retry-After`.

- A glossary in the dashboard: every event type in plain language beside the
  type itself, the terms the overview uses, and what each status means.
- A recovery flow on the dashboard overview — the six stages from lease to
  `RUN_SUCCEEDED`, each naming the event that records it.
- "Who this is for" and "ReLab is not" on the overview, so the boundary appears
  in the first screen rather than in the README alone.
- `LICENSE` (Apache-2.0), `CONTRIBUTING.md`, `CODE_OF_CONDUCT.md`, `SUPPORT.md`,
  issue and pull-request templates, and a vulnerability reporting policy in
  `SECURITY.md`.
- `relab demo`: one command that registers a workflow, starts two worker
  processes, kills the one holding the charge step after it has charged and
  before it acknowledged, and narrates what the journal recorded. The workflow
  and scenario are embedded in the binary — the same two files the corpus runs,
  with a test that fails if the copies drift — so a first run needs a database
  and nothing else.
- A release workflow: pushing a `vX.Y.Z` tag re-runs the full gate against the
  tagged commit, then publishes binaries for linux and darwin on amd64 and
  arm64, a SHA-256 checksum file, an SPDX SBOM, and a multi-architecture
  container image at `ghcr.io/alexou8/relab`.
- `docs/operations.md`: what each exported instrument means, alerts worth having
  with the reasoning behind each threshold, backup and restore, and an explicit
  list of what is not measured.
- `docs/guarantees.md`: every public reliability claim beside the test that
  proves it, how to run it, and an explicit list of what no test proves yet.
  `test/docs` fails if the matrix cites a test that does not exist.
- `docs/openapi.yaml`: the read API described, including the health and
  readiness endpoints. `internal/api/openapi_test.go` compares it against the
  structs the handlers return, so a renamed field fails the build.
- `.codex/` orchestration configuration for the agents developing this
  repository, described in `docs/orchestration.md`.

- **Same crash, two outcomes.** `relab demo` runs one workflow twice and kills the
  worker at the same point both times. Charging through `TaskContext.Do` yields
  one charge; charging directly yields two, and `duplicate_effects` fails. The
  dashboard's landing page shows the two recorded runs side by side.
- `TaskContext.DoUnprotected`: performs an effect outside the ledger and reports
  that it did, so the duplicates it causes are measured.
- `expect_failures` in a scenario names the assertions it is supposed to fail.
  `relab test` still exits non-zero.
- `GET /api/v1/runs/{id}/effects`: each execution of an effect, and what the
  payment stand-in counted.
- Migration 003 adds `effect_executions` and `payment_sink_charges`.
- `docker compose run --rm --build demo`, against a database of its own.
- CI jobs for the process suite, the dashboard and a Windows build, and a
  workflow that records the public demo from a clean checkout.
- `docs/reference.md`: the CLI, SDK, scenario and release sections, moved out of
  the README.

### Fixed

- **An ordinary redeploy could repeat or dead-letter a task.** A worker told to
  stop finished its tasks and no longer renewed their leases, so one that took
  longer than a lease was taken from it. It now renews until they are through, or
  until `RELAB_DRAIN_TIMEOUT` has passed since it was told to stop. A handler that
  ignores its own timeout is not waited for for ever.
- **A worker could finish a task it had lost.** Starting, completing and failing
  a task did not check that the worker was still live and its lease not revoked,
  only that nobody had taken the task yet. Every write a worker makes about an
  attempt now asks one question first, and so does beginning an effect. It is
  answered with the database's clock, read once the locks are held, so waiting for
  one does not bring an expired lease back.
- **A few connections, or one busy run, could stop everything.** Completing, claiming
  and recovering a task each asked the pool for a second connection while holding
  locks, so a small pool could wait for itself for good. And whoever needed a run
  that was locked waited without a limit, the worker's heartbeat, its other leases
  and every coordinator along with it. A wait is now short and gives everything
  back, and the other runs are seen to first.
- A worker declared lost registered again while a handler that ignored its
  cancellation was still running. It now exits with an error, for a supervisor to
  start another.
- An experiment that failed right after creating its run left the run open.
- `GET /api/v1/runs/{id}/effects` could show a charge without its execution when
  one was made during the request.
- The dashboard compared the newest protected with the newest unprotected run,
  whether or not one `relab demo` had made both. The demo now marks its two runs as
  belonging together.
- Cancelling a run could deadlock with its worker or with the recovery sweep. Every
  transaction now locks a run before its tasks.
- A second delivery after a task's record could perform effects in a cancelled run,
  and an attempt that had lost its task could still be struck by a fault.
- **A fault meant for after an effect could cause the duplicate it was testing
  for.** A delay or an error at `after-effect` came before the ledger's record. Only a
  crash does now, and recording an effect no longer depends on the step's timeout.
- A worker's lease on a retry could be forgotten while the failed attempt before it
  was still busy, and a renewal could cancel work after the task was recorded.
- Workers whose driving process had died finished their task before closing the
  run. They now close it first, and a handler that will not stop is killed.
- A run that ended after its deadline could be dated from before it.
- `relab explore` excused a repeated effect as the known hazard when the crash it
  had asked for never fired or a retry had gone around `Do`, could confirm a bug by
  that hazard or reduce it to one, printed a command that
  left out the workers and the time limit a failure was found under, took two time-outs over different tasks for one
  failure, built every pair of crash points to try a few, and wrote over notes
  added to a scenario file.
- A configured API token lost its place in the rate limiter once it had been idle.
- The dashboard could report a run's last events missing while they were being
  written.
- A worker declared `LOST` could go on claiming tasks and renew the leases that
  had been released, after which nothing recovered its task. It now stops and
  registers again. The in-process runner sends heartbeats and renews.
- Recording an effect's outcome held up the ledger, and could cause a duplicate.
- `relab replay` missed a deleted task and a finished run whose row had been
  reopened. The dashboard called a journal complete that had lost its end.
- `relab test` accepted a run that finished after `--timeout`.
- `relab --json run` exited 0 for a failed run, and an interrupted
  `relab run --scenario` left a run nothing could execute.
- Two `duplicate-delivery` rules for one attempt caused one second delivery.

- `duplicate_effects` was inferred by comparing attempts with ledger rows, so it
  could blame an attempt that never reached its effect and miss a repeat inside
  one. It now counts effect executions.
- ReLab builds and runs on Windows, where a crash is `TerminateProcess` rather
  than SIGKILL.
- Two test processes could generate the same database name.
- The dashboard accepted an empty page that said more followed, or a reply
  without `has_more`, and judged a run from part of its journal. Both are errors.
- The dashboard set a failure beside whatever effect came first at the same crash
  point of another workflow, and its status line covered the foot of every page.
- A filtered timeline described the rows it hid as missing history.
- A malformed reply from a configured control plane took every dashboard page
  down with a 500. Response shapes are now checked at the API boundary, and a
  body the dashboard cannot read renders the error state instead — distinguished
  from a control plane that could not be reached at all.

### Changed

- Go 1.26 is required. Go 1.25 no longer gets security fixes.
- The architecture, schema, requirements, skills and progress documents moved from
  the root to `docs/`.
- Fault draws and retry jitter no longer mix in the run id, so the same seed
  reproduces them in a new run. A seed gives different draws than it did before.
- Workers claim runs started under a scenario only when started with it.
- `relab demo --json` is now `{protected, unprotected}`, each with `run_id`,
  `events`, `charges` and `report`.
- `relab export` adds the build's commit, platform and kill method, and each
  run's effects.
- The compose stack publishes its ports on `127.0.0.1` only.
- The dashboard sends `RELAB_API_TOKEN` as a bearer token when reading a live
  control plane. It is read on the server during rendering and never reaches the
  browser. A 401 is reported as a configuration problem here rather than as a
  broken control plane.
- Every document that said "v1 has no authentication" now describes what v1
  actually has, and what it still does not: no accounts, no sessions, no expiry,
  no per-token audit identity.

- `docs/reliability.md` said the duplicate-attempt check runs in every
  process-level crash test. Two of the five call it; corrected, and the retry
  path now cites its own test.
- Corrected claims the implementation does not support: `WORKER_REGISTERED`,
  `WORKER_HEARTBEAT` and `WORKER_SUSPECT` are defined types that are never
  written to a journal; `WORKER_LOST` also covers a deliberate shutdown holding
  a lease; a lease is per attempt, so two workers may run one task under
  different attempt numbers; `http-error` and `db-disconnect` report the failure
  a dependency would have produced rather than degrading a real dependency; and
  `duplicate_effects` is the one assertion that cannot be answered from the
  journal alone.

## Releases

`docs/reference.md` says how a version is released. `v1.0.0` waits on retention
for the journal, and on tested upgrades and rollbacks between versions.

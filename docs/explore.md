# Exploring crash points

`relab test` checks a crash somebody thought of. `relab explore` tries the ones
the workflow has.

```bash
relab explore examples/effectful-unprotected.yaml
```

It runs the workflow once with nothing injected and reads from that run which
tasks, attempts and effects there were. Then it runs the workflow again for each
point below, in a new run with its own worker processes, and kills the worker
there. The kills are real: `SIGKILL`, or `TerminateProcess` on Windows.

| Column | The worker dies | What it tests |
|---|---|---|
| after claim | holding the lease, before starting | the lease expires and someone else takes the task |
| after start | with the attempt recorded, before the handler | the attempt is abandoned and retried |
| effect, no record | an effect has happened, nothing says so | whether the downstream recognises a repeat |
| done, no ack | the handler has returned, nothing says so | the ledger suppresses the effect on the retry |
| delivered twice | it does not; the finished task is handed over again | a repeat with no crash to blame |

"Effect, no record" is tried once for each effect the attempt performed.

## What a run is held to

- The run completes, within `--timeout`.
- No accepted task is lost.
- No effect is performed twice. This is counted from a row written around each
  execution, not worked out from attempts.
- The journal has no gap, describes a history that could have happened, and
  agrees with the state tables when it is replayed.
- The faults fired, on the task and attempt they were aimed at. If one did not,
  the point is reported as `not-reached` and not as a pass.

## Reading the result

This is a real run of the example that charges without protection:

```text
effectful-unprotected v1, seed 1: 55 runs in 35.6s

  task    after claim  after start  effect, no record  done, no ack  delivered twice
  import  pass         pass         -                  pass          pass
  charge  pass         pass         fail               fail          fail
  report  pass         pass         -                  pass          pass

  pairs: 35 of 60 tried, 35 pass

Broken:
  worker-crash on charge attempt 1 at after-effect of external-charge
    no_duplicate_effects: external-charge of charge happened 2 times, in attempts [1 2]
    broke the same way in all 2 repeats
    timeline:  relab run inspect f3c33848-1222-465e-be7c-9b2d02538421
    reproduce: relab test examples/effectful-unprotected.yaml --scenario relab-failures/effectful-unprotected-charge-worker-crash-at-after-effect-external-charge-af466fc4.yaml --workers 2 --timeout 1m0s
  ...
```

| Verdict | Meaning |
|---|---|
| `pass` | every invariant held |
| `hazard` | the known window, described below |
| `fail` | an invariant broke, and broke the same way every time it was repeated |
| `unstable` | an invariant broke, and did not break the same way in every repeat |
| `not-reached` | a fault never fired, so nothing was learned |
| `not-run` | the run limit was used up first |
| `error` | the run could not be carried out |

| Exit code | Meaning |
|---|---|
| 0 | every single point was tried and nothing unexpected broke |
| 1 | something broke, or the workflow does not complete even undisturbed |
| 2 | nothing broke, but not every point was learned from |

`--json` prints the same result for a program, with each failure's scenario file
in `scenario_yaml`. `--strict` exits 1 on hazards.

### The hazard

A worker that dies after an effect and before its record leaves nobody who knows
the effect happened. The retry performs it again. `TaskContext.Do` cannot
prevent this, and neither can any other bookkeeping on ReLab's side, so for an
effect that went through `Do` it is reported as a hazard and not as a failure.

The verdict goes by the executions the run recorded. Every one that was repeated
has to have gone through `Do` and to have been followed by the crash, at that
attempt and at that effect. A retry that performs the same effect outside of `Do`,
or a repeat with no such crash before it, is a failure.

The other side can close it. Send the downstream the effect's idempotency key,
and return `sdk.Deduplicated` when it answers that it has seen the key before.
`examples/effectful.yaml` and `examples/effectful-keyed.yaml` are the same
charge without and with that. The first shows `hazard` in that column, the
second `pass`.

An effect performed through `DoUnprotected` gets no such allowance: `Do` would
have prevented most of its repeats.

## Pairs

Points that pass alone are then tried two at a time, for as long as `--max-runs`
lasts. A pair is two tasks each disturbed once, or one task disturbed again while
it recovers. Points that break something alone are left out, because every pair
containing one would only say so again. So are pairs that use up a task's
`max_attempts`, because such a run is meant to fail.

The order is fixed and spreads over the tasks, so a limited run repeats, and
touches every combination of tasks before it goes deeper into one.

## When something breaks

Each failure is repeated `--confirm` times, and written to `relab-failures/` as an
ordinary scenario, with the command that runs it again under the same number of
workers and the same time limit. A pair that broke the same way every time is
reduced before that: faults are left out for as long as the workflow still breaks in the same way, and the set
that is left is repeated again. If it does not hold up as well as the pair did, the
pair is what is written. The scenario fails until the bug is fixed. Moved to where a project keeps its scenarios, it is
a regression test after that. A file that is already there is never written over:
with notes added it is used as it is, and with the scenario changed it is an error.

"The same way" is the same invariant broken for the same thing: this effect
repeated, those tasks unfinished. Another effect repeated is another failure, and
so is running out of time over another task. So is the same effect repeated by the
crash that [the hazard](#the-hazard) is about: a bug is not confirmed by a run that
only shows the known window, and not reduced to one.

A failure that does not repeat is reported as unstable, with how often it did.
It still exits 1.

A reduced result is locally minimal: none of the remaining faults can be left out. A
different, smaller set may exist.

A scenario from elsewhere can be reduced the same way:

```bash
relab explore workflow.yaml --minimize noisy-scenario.yaml
```

A scenario that shows nothing but the hazard is reduced as well, and said to be one.
The exit code is 1 whenever there was something to reduce, the hazard included.
If it breaks nothing the exit code is 0, or 2 when not every fault in it fired.

## Your own handlers

`relab explore` knows the handlers compiled into it. For yours, write a Go test:

```go
func registry() (*sdk.Registry, error) {
	reg := sdk.NewRegistry()
	reg.MustHandle("reserve", reserve)
	reg.MustHandle("charge", charge)
	return reg, nil
}

func TestMain(m *testing.M) { relabtest.Main(m, registry) }

func TestOrderSurvivesCrashes(t *testing.T) {
	relabtest.Explore(t, "order.yaml", relabtest.Options{Strict: true})
}
```

```bash
RELAB_TEST_DSN='postgres://...' go test ./...
```

The workers are the test binary started again, which is what `relabtest.Main`
arranges, so the kills are as real as they are from the command line. A handler
therefore shares no memory with the test. Whatever it needs has to come from the
environment, which workers inherit, or from the function that builds the
registry.

Each test gets a database of its own on the server `RELAB_TEST_DSN` names, and
drops it afterwards. Without the variable the tests are skipped, so make sure CI
sets it.

`relabtest.RunScenario` runs one scenario file, which is how a failure `Explore`
wrote becomes a regression test. `relabtest.RunScenarioWith` does it with a number
of workers and a time limit, and is what the file suggests.

[`examples/bring-your-own`](../examples/bring-your-own) is a complete module that
imports only `sdk` and `relabtest`. One of its workflows has a bug ReLab knows
nothing about: a handler that takes its own earlier reservation for somebody
else's. Exploring finds it, because a worker that dies right after reserving
leaves a retry that gives up for good:

```text
worker-crash on reserve attempt 1 at after-effect of reserve
  run_completes: the run ended FAILED: tasks dead-lettered: 3 of 3 tasks did not succeed; reserve said: the goods are already reserved
```

## Cost

| Flag | Default | |
|---|---|---|
| `--max-runs` | 48 | points and pairs to try; repeating and reducing failures is extra |
| `--parallel` | 4 | runs in flight at once |
| `--workers` | 2 | worker processes for each run |
| `--timeout` | 1m | a run slower than this did not complete |
| `--no-pairs` | | single points only |

A crash costs about two seconds, most of it waiting for a lease to expire.
Experiments use a two-second lease instead of the production thirty; the
`RELAB_LEASE_DURATION` family of variables overrides that. The example workflows
take 30 to 40 seconds with the defaults on a 16-core machine. A workflow whose
handlers are slow takes proportionally longer, and `--parallel` is the way to
spend more of a machine on it.

It needs a database and nothing else. Its runs can only be claimed by their own
workers, so the database may be one that is in use. The runs are kept, which is
what makes `relab run inspect` work afterwards. Like `relab test`, `server` and
`worker`, it applies pending migrations first.

## What it does not tell you

A clean result is evidence about the runs that were made. It is not proof that
the workflow is correct, and every report ends with what was not looked at:

- Crashes at any other instant. The points are the boundaries ReLab can see. A
  worker that dies halfway through an effect, or between two of them, is not
  among them.
- Effects outside `TaskContext.Do` and `DoUnprotected`. ReLab never sees those.
- Failures of PostgreSQL, the network, or the coordinator.
- Three or more faults together, and the pairs there were no runs left for.
- Other inputs, and paths the clean run did not take.
- Other interleavings. The seed fixes retry delays. Which worker claims what,
  and when, is up to the operating system, so a race can still hide.

It also believes what it is told: `sdk.Deduplicated` is taken on trust.

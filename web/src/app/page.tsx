import Link from "next/link";
import {
  fetchEffects,
  fetchEvents,
  fetchRuns,
  fetchStats,
  fetchWorkers,
  mode,
  type Run,
} from "@/lib/api";
import { evidenceOf, storyOf } from "@/lib/events";
import {
  buildExperiment,
  PROTECTED_SCENARIO,
  UNPROTECTED_SCENARIO,
  type RecordedRun,
} from "@/lib/experiment";
import { recordedExplorations } from "@/lib/demo";
import { caseHref, readExplorations } from "@/lib/exploration";
import { firstFailure, investigate, openable } from "@/lib/investigation";
import { invitationFor } from "@/lib/invitation";
import { duration, short, time } from "@/lib/format";
import { ErrorState } from "./error-state";
import { Experiment } from "./experiment";
import { CrashMatrix } from "./crash-matrix";
import { InvestigationPanel } from "./investigation";
import { Status } from "./status";
import { RecoveryDiagram } from "./recovery-diagram";
import { Story } from "./story";

// The overview is the page someone leaves open while killing a worker, so it
// must reflect the database on every load rather than a cached render.
export const dynamic = "force-dynamic";

const REPO = "https://github.com/alexou8/relab";

export default async function Overview({
  searchParams,
}: {
  searchParams: Promise<{ cell?: string | string[] }>;
}) {
  const { cell } = await searchParams;
  let data;
  try {
    const [stats, runs, workers] = await Promise.all([
      fetchStats(),
      fetchRuns(50),
      fetchWorkers(),
    ]);
    data = { stats, allRuns: runs, runs: runs.slice(0, 10), workers };
  } catch (error) {
    return <ErrorState error={error} />;
  }

  const { stats, allRuns, runs, workers } = data;
  const live = workers.filter(
    (w) => w.Status === "HEALTHY" || w.Status === "SUSPECT",
  ).length;
  const running = stats.runs_by_status["RUNNING"] ?? 0;

  const experiment = await loadExperiment(allRuns);
  // Only beside the recording it was made with. A live control plane has no
  // endpoint for explorations, and showing recorded ones there would mix the two.
  const explorations = mode() === "demo" ? readExplorations(recordedExplorations()) : [];
  const found = typeof cell === "string" ? investigate(explorations, cell) : null;
  const canOpen = explorations.some((e) => e.rows.some((r) => r.cells.flat().some(openable)));

  // The run a first-time visitor should open. A run that was disrupted and
  // finished anyway is the whole argument in one page; without one, the newest
  // run is still better than nothing. The unprotected control also finishes, and
  // is never the one to hold up as a recovery.
  const headline =
    allRuns.find((r) => r.ScenarioName === PROTECTED_SCENARIO && r.Status === "SUCCEEDED") ??
    runs.find(
      (r) =>
        r.ScenarioName !== "" &&
        r.ScenarioName !== UNPROTECTED_SCENARIO &&
        r.Status === "SUCCEEDED",
    ) ??
    runs.find((r) => r.ScenarioName !== "") ??
    runs[0];

  // The worked example on this page is a real run, read from the same API the
  // rest of the dashboard reads. If it cannot be loaded the page still stands;
  // it just makes its argument in prose instead of in evidence.
  let example = null;
  let evidence = null;
  if (headline && !experiment) {
    try {
      const events = await fetchEvents(headline.ID);
      evidence = evidenceOf(events);
      const steps = storyOf(events);
      if (steps.length > 0) example = { events, steps, evidence };
    } catch {
      example = null;
    }
  }
  const failure = firstFailure(explorations);
  const invitation = invitationFor({
    failure,
    headline: headline ? { run: headline, evidence } : null,
  });

  return (
    <>
      {experiment ? (
        <section id="experiment">
          <h2 className="hero-title">Same crash, two outcomes</h2>
          <p className="hero-copy">
            ReLab kills real workers where a workflow can crash. Both of these died
            right after charging the customer. Only one retry charged again.
          </p>
          <Experiment recorded={experiment} />
          <p className="hero-actions">
            {failure && invitation ? (
              <Link className="cta" href={invitation.href}>
                {invitation.label}
              </Link>
            ) : (
              <Link className="cta" href={`/runs/${experiment.lanes[1].runId}`}>
                Open the run that charged twice
              </Link>
            )}
          </p>
          <p className="note">
            One workflow, run twice. The only difference is whether the charge went
            through ReLab&rsquo;s idempotency ledger, and both workflows report
            success. Recorded, not simulated: <code>#n</code> is a sequence number
            in that run&rsquo;s journal and <code>sink</code> is a row the payment
            provider kept. The provider is a stand-in that counts every charge it is
            sent, separately from the ledger, and no money is involved. Playback is
            paced for reading; the offsets are the recorded ones. Reproduce it with{" "}
            <code>relab demo</code>.
          </p>
        </section>
      ) : (
        <section className="hero">
          <h2 className="hero-title">Break it. Watch it recover.</h2>
          <p className="hero-copy">
            ReLab kills real workers where a workflow can crash, and records whether
            the workflow recovered.
          </p>
          {invitation ? (
            <p className="hero-actions">
              <Link className="cta" href={invitation.href}>
                {invitation.label}
              </Link>
            </p>
          ) : null}
        </section>
      )}

      {explorations.length > 0 ? (
        <section id="explore">
          <h2>Not only that crash point</h2>
          <p className="lead">
            <code>relab explore</code> reads the crash points from one clean run,
            then kills a worker at each of them and hands each finished task over a
            second time, in a new run every time. What survives is tried in pairs,
            until a budget of runs is spent. A workflow passes a point if it
            finishes, loses no task and repeats no effect.
            {canOpen ? " Open a cell that did not pass to see what its run recorded." : null}
          </p>
          <CrashMatrix explorations={explorations} opened={found?.selected.id ?? null}>
            {found ? (
              <InvestigationPanel found={found} />
            ) : cell !== undefined ? (
              <p className="notice" id="failure">
                This recording has nothing to open for that link.{" "}
                {failure ? <Link href={caseHref(failure.id)}>Open a failure it has</Link> : null}
              </p>
            ) : null}
          </CrashMatrix>
        </section>
      ) : null}

      {example && headline ? (
        <section>
          <h2>One real failure, start to finish</h2>
          <p className="lead">
            {headline.ScenarioName === "worker-crash-after-effect"
              ? "A worker ran the workflow's charge step — a recorded effect standing in for a payment — and was killed before it could acknowledge the task. Nobody told the system it had gone."
              : `Something went wrong in this run of the ${headline.WorkflowName} workflow, and the journal has what followed.`}{" "}
            Every step below is an event from that run&rsquo;s journal, at its
            real sequence number and its real time.
          </p>
          <Story steps={example.steps} />
          <Verdict
            recovered={headline.Status === "SUCCEEDED"}
            evidence={example.evidence}
            events={example.events.length}
          />
          <p className="note">
            <Link href={`/runs/${headline.ID}`}>
              Open the whole run, all {example.events.length} events
            </Link>{" "}
            <span className="detail">
              {headline.ScenarioName || headline.WorkflowName}
            </span>
          </p>
        </section>
      ) : null}

      <section>
        <h2>Why this exists</h2>
        <div className="explainer">
          <p>
            Workflow systems get tested on the path where nothing goes wrong.
            The paths that cost money are the ones that are hard to exercise on
            purpose:
          </p>
          <ul className="reasons">
            <li>A worker dies holding a task. Does the task come back?</li>
            <li>
              A hold on a task expires while its worker is still alive. Do two
              workers now run it?
            </li>
            <li>
              A retry repeats a step that already charged a customer. Does it
              charge twice?
            </li>
            <li>
              The coordinator restarts with work in flight. Does the work
              resume?
            </li>
          </ul>
          <p className="detail">
            &ldquo;We handle worker failure&rdquo; is either backed by a test
            that kills a real process, or it is a hope. ReLab is that test: a
            crash is a real <code>SIGKILL</code> to a real process, and a
            latency fault really delays the task towards its lease. The
            upstream-error and database-disconnect faults report the failure
            the dependency would have produced rather than taking the
            dependency down, so that a scenario tests what the scheduler does
            with one failed task and not what a shared pool does to its
            neighbours.
          </p>
        </div>
      </section>

      <section>
        <h2>Who this is for</h2>
        <div className="audience">
          <div>
            <h3>Use ReLab if you</h3>
            <ul>
              <li>
                Run <b>background jobs or multi-step workflows</b> and have said
                &ldquo;it retries&rdquo; without a test that proves it.
              </li>
              <li>
                Need to show a reviewer that <b>killing a worker mid-task</b> is
                survivable, on a real process rather than a mocked one.
              </li>
              <li>
                Want a <b>reproducible failure</b> — same seed, same break — to
                put in CI next to the happy-path tests.
              </li>
              <li>
                Care whether a retry <b>charges a customer twice</b>, and want
                the answer recorded rather than argued.
              </li>
            </ul>
          </div>
          <div>
            <h3>ReLab is not</h3>
            <ul>
              <li>
                <b>A production workflow engine.</b> No durable timers, no
                signals, no queries, no versioned workflow code. v1 is a
                self-hosted tool for development, staging and CI.
              </li>
              <li>
                <b>A Temporal replacement.</b> Different job: this one breaks a
                workflow on purpose and answers whether it recovered.
              </li>
              <li>
                <b>Exactly-once.</b> The guarantee is at-least-once, and an
                effect already recorded under a key is not performed again.
                There is a window between performing an effect and recording it{" "}
                — <Link href="/glossary">the glossary says where</Link>.
              </li>
              <li>
                <b>Multi-user.</b> The API takes shared bearer tokens in two
                roles, and refuses a non-loopback address without them unless
                told to. There are no accounts, no sessions, no expiry and no
                audit trail.
              </li>
            </ul>
          </div>
        </div>
      </section>

      <section>
        <h2>How a killed worker&rsquo;s task comes back</h2>
        <p className="lead">
          The mechanism, once, in order. Every stage names the event that
          records it, so the picture can be checked against a real journal
          rather than believed.
        </p>
        <RecoveryDiagram />
        <p className="detail note">
          Nothing in this sequence depends on the dying worker reporting
          anything, which is the point: a process that has been{" "}
          <code>SIGKILL</code>ed, or a machine that has lost power, gets no
          chance to. <Link href="/glossary">What each of these words means</Link>
          .
        </p>
      </section>

      <section>
        <h2>How a ReLab run works</h2>
        <ol className="pipeline">
          <PipelineStep n={1} title="Run a workflow">
            A multi-step workflow runs across worker processes, each task held
            by one worker at a time.
          </PipelineStep>
          <PipelineStep n={2} title="Break something">
            A scenario injects a real degradation from a fixed seed: a worker
            crash, a duplicate delivery, latency, an HTTP error, a database
            disconnect.
          </PipelineStep>
          <PipelineStep n={3} title="Record what happened">
            Every run and task state change, and the event describing it, are
            written in one transaction, in a gapless sequence.
          </PipelineStep>
          <PipelineStep n={4} title="Replay the history">
            A pure reducer rebuilds the run&rsquo;s state from the journal
            alone, with no access to the database it came from.
          </PipelineStep>
          <PipelineStep n={5} title="Verify the result">
            Assertions check the recovery: the task came back, the side effect
            was not repeated, the run reached the state the journal says it
            reached.
          </PipelineStep>
        </ol>
        <p className="detail note">
          Underneath: PostgreSQL as the only datastore and the coordination
          point, task leases renewed by the worker holding them, a reaper that
          releases the leases of workers that stopped answering, an idempotency
          ledger keyed per effect, and an append-only event log.{" "}
          <a href={`${REPO}/blob/main/docs/reliability.md`}>
            The guarantees, stated precisely
          </a>
          .
        </p>
      </section>

      <section>
        <h2>Now</h2>
        <div className="counts">
          <Count label="Running" value={running} />
          <Count label="Queue depth" value={stats.queue_depth} />
          <Count label="Live workers" value={live} />
          <Count label="Dead letters" value={stats.dead_letters} />
        </div>
        <p className="detail note">
          A live worker is one that is HEALTHY or SUSPECT: still heartbeating,
          or doubted but not yet reclaimed. A dead letter is a task that
          exhausted its attempts.
          {mode() === "demo"
            ? " Nothing here is running: these are the counters as they stood when the recording was made."
            : null}
        </p>
      </section>

      <section>
        <h2>Latest runs</h2>
        {runs.length === 0 ? (
          <p className="empty">
            Nothing has run yet. Start one with{" "}
            <code>relab run examples/data-pipeline.yaml</code>.
          </p>
        ) : (
          <div className="table-scroll">
            <table>
              <caption className="sr-only">
                The {runs.length} most recent runs, newest first.
              </caption>
              <thead>
                <tr>
                  <th scope="col">Status</th>
                  <th scope="col">Workflow</th>
                  <th scope="col">Run</th>
                  <th scope="col">What was broken</th>
                  <th scope="col" className="mono">
                    Started
                  </th>
                  <th scope="col" className="mono">
                    Duration
                  </th>
                </tr>
              </thead>
              <tbody>
                {runs.map((run) => (
                  <tr key={run.ID}>
                    <td>
                      <Status value={run.Status} />
                    </td>
                    <th scope="row" className="row-name">
                      {run.WorkflowName}{" "}
                      <span className="detail">v{run.WorkflowVer}</span>
                    </th>
                    <td className="mono">
                      <Link href={`/runs/${run.ID}`}>{short(run.ID)}</Link>
                    </td>
                    <td>
                      {run.ScenarioName || (
                        <span className="detail">nothing</span>
                      )}
                    </td>
                    <td className="mono">{time(run.CreatedAt)}</td>
                    <td className="mono">
                      {duration(run.CreatedAt, run.CompletedAt) ?? "·"}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>

      <section>
        <h2>Go deeper</h2>
        <ul className="links">
          <li>
            <a href={`${REPO}#readme`}>README</a>{" "}
            <span className="detail">what it is, and a demo you can run</span>
          </li>
          <li>
            <Link href="/glossary">Glossary</Link>{" "}
            <span className="detail">
              every event in a journal, in plain language
            </span>
          </li>
          <li>
            <a href={`${REPO}/blob/main/docs/architecture.md`}>Architecture</a>{" "}
            <span className="detail">
              engine, workers, replay, fault injection
            </span>
          </li>
          <li>
            <a href={`${REPO}/blob/main/docs/reliability.md`}>
              Reliability guarantees
            </a>{" "}
            <span className="detail">
              stated precisely, with the limitations kept
            </span>
          </li>
          <li>
            <a href={`${REPO}/blob/main/docs/benchmarks.md`}>Benchmarks</a>{" "}
            <span className="detail">measured, on stated hardware</span>
          </li>
          <li>
            <a href={`${REPO}/tree/main/docs/decisions`}>Decision records</a>{" "}
            <span className="detail">
              what was decided, and what was rejected
            </span>
          </li>
        </ul>
      </section>
    </>
  );
}

/**
 * The newest pair of runs that make up the experiment, or null when there is
 * not a complete one: a recording that predates it, or a control plane nobody
 * has run `relab demo` against.
 */
async function loadExperiment(runs: Run[]) {
  const load = async (scenario: string): Promise<RecordedRun | null> => {
    const run = runs.find((r) => r.ScenarioName === scenario && r.Status === "SUCCEEDED");
    if (!run) return null;
    const [events, effects] = await Promise.all([fetchEvents(run.ID), fetchEffects(run.ID)]);
    return effects ? { run, events, effects } : null;
  };
  try {
    const [guarded, direct] = await Promise.all([
      load(PROTECTED_SCENARIO),
      load(UNPROTECTED_SCENARIO),
    ]);
    return guarded && direct ? buildExperiment(guarded, direct) : null;
  } catch {
    // The rest of the page stands without it.
    return null;
  }
}

/**
 * The result of the worked example, said as plainly as the journal allows.
 *
 * Each line is a count of events, not a claim: "no duplicate effect" is the
 * absence of a second effect under the same key, which is what the ledger
 * records. It never says exactly-once, because the engine does not provide it.
 */
function Verdict({
  recovered,
  evidence,
  events,
}: {
  recovered: boolean;
  evidence: ReturnType<typeof evidenceOf>;
  events: number;
}) {
  return (
    <div className={recovered ? "verdict verdict-ok" : "verdict verdict-bad"}>
      <p className="verdict-head">
        <span className="verdict-word">
          {recovered ? "RECOVERED" : "DID NOT RECOVER"}
        </span>
        <span className="detail">from {events} recorded events</span>
      </p>
      <ul className="verdict-facts">
        <li>
          <span className="k">Workflow completed</span>
          <span className="v">{recovered ? "yes" : "no"}</span>
        </li>
        <li>
          <span className="k">Tasks abandoned</span>
          <span className="v">{evidence.deadLettered}</span>
        </li>
        <li>
          <span className="k">Duplicate effects prevented</span>
          <span className="v">{evidence.effectsSuppressed}</span>
        </li>
        <li>
          <span className="k">Attempts run</span>
          <span className="v">{evidence.attempts}</span>
        </li>
        <li>
          <span className="k">Time to recover</span>
          <span className="v">
            {evidence.recoveryMs === null
              ? "·"
              : `${(evidence.recoveryMs / 1000).toFixed(2)}s`}
          </span>
        </li>
      </ul>
    </div>
  );
}

function PipelineStep({
  n,
  title,
  children,
}: {
  n: number;
  title: string;
  children: React.ReactNode;
}) {
  return (
    <li className="pipeline-step">
      <span className="pipeline-n mono">{n}</span>
      <div>
        <h3>{title}</h3>
        <p>{children}</p>
      </div>
    </li>
  );
}

function Count({ label, value }: { label: string; value: number }) {
  return (
    <div className="count">
      <div className="value">{value}</div>
      <div className="label">{label}</div>
    </div>
  );
}

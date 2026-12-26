/**
 * "Same crash, two outcomes", assembled from two recorded runs.
 *
 * Every mark below is a row that exists: a journal event with its own sequence
 * number, or a charge in the payment stand-in's own table. If either run is
 * missing one of them there is no experiment, and the page says something else
 * instead. A comparison with a gap filled in would be an illustration.
 */

import type { Run, RunEffects, RunEvent } from "./api";

export const PROTECTED_SCENARIO = "worker-crash-after-effect";
export const UNPROTECTED_SCENARIO = "worker-crash-unprotected";

/** The task that charges, in both workflows. */
const CHARGE_TASK = "charge";

export interface RecordedRun {
  run: Run;
  events: RunEvent[];
  effects: RunEffects;
}

/** One recorded fact in one run. */
export interface Mark {
  /** "#11" for a journal event, "sink" for a charge the stand-in counted. */
  ref: string;
  /** The event type, or "charge 2". */
  what: string;
  /** Seconds since the run's first event. */
  at: string;
  /** What it means here, when the two runs differ. */
  note?: string;
  tone: "plain" | "break" | "ok" | "bad";
}

export interface Step {
  title: string;
  marks: [Mark, Mark];
  /** Charges the stand-in had counted by the end of this step, in each run. */
  charges: [number, number];
}

export interface Lane {
  runId: string;
  charges: number;
  duplicates: number;
}

export interface Experiment {
  steps: Step[];
  lanes: [Lane, Lane];
}

/**
 * The runs of the newest demo that both of its halves finished, or null.
 *
 * `relab demo` gives the two the same correlation id. Without one there is no
 * telling whether two runs belong together: the newest of each scenario may come
 * from different days and different builds, and what differs between them would
 * then not be the one thing the comparison is about.
 */
export function pairOf(runs: Run[]): [Run, Run] | null {
  const finished = (scenario: string) =>
    runs.filter((r) => r.ScenarioName === scenario && r.Status === "SUCCEEDED" && r.CorrelationID);
  const direct = finished(UNPROTECTED_SCENARIO);
  for (const guarded of finished(PROTECTED_SCENARIO)) {
    const other = direct.find((r) => r.CorrelationID === guarded.CorrelationID);
    if (other) return [guarded, other];
  }
  return null;
}

export function buildExperiment(
  guarded: RecordedRun,
  direct: RecordedRun,
): Experiment | null {
  const a = trace(guarded);
  const b = trace(direct);
  if (!a || !b) return null;
  // The premise: the first run charged once, the second more than once.
  if (!a.retry.skipped || b.retry.skipped) return null;

  const step = (
    title: string,
    marks: [Mark, Mark],
    charges: [number, number],
  ): Step => ({ title, marks, charges });

  return {
    steps: [
      step("A worker claims the charge", [a.claimed, b.claimed], [0, 0]),
      step("It charges the customer", [a.charged, b.charged], [1, 1]),
      step("It is killed before it can acknowledge", [a.killed, b.killed], [1, 1]),
      step("Its hold lapses and the task goes back", [a.requeued, b.requeued], [1, 1]),
      step("The task is attempted again", [a.restarted, b.restarted], [1, 1]),
      step("The retry reaches the charge", [a.retry.mark, b.retry.mark], [
        a.lane.charges,
        b.lane.charges,
      ]),
      step("The workflow reports success", [a.finished, b.finished], [
        a.lane.charges,
        b.lane.charges,
      ]),
    ],
    lanes: [a.lane, b.lane],
  };
}

function trace({ run, events, effects }: RecordedRun) {
  const start = events[0];
  if (!start) return null;
  const zero = Date.parse(start.OccurredAt);
  const offset = (at: string) => `+${((Date.parse(at) - zero) / 1000).toFixed(2)}s`;

  const event = (
    type: string,
    after: number,
    task?: string,
    extra: Partial<Mark> = {},
  ): (Mark & { seq: number }) | null => {
    const found = events.find(
      (e) =>
        e.Type === type && e.Seq > after && (!task || e.TaskName === task),
    );
    if (!found) return null;
    return {
      ref: `#${found.Seq}`,
      what: type,
      at: offset(found.OccurredAt),
      tone: "plain",
      ...extra,
      seq: found.Seq,
    };
  };
  const charge = (n: number, extra: Partial<Mark> = {}): Mark | null => {
    const found = effects.charges[n - 1];
    if (!found) return null;
    return {
      ref: "sink",
      what: `charge ${n}`,
      at: offset(found.ChargedAt),
      tone: "plain",
      ...extra,
    };
  };

  const claimed = event("TASK_LEASED", 0, CHARGE_TASK);
  const charged = charge(1);
  const killed = event("FAULT_INJECTED", 0, CHARGE_TASK, { tone: "break" });
  if (!claimed || !charged || !killed) return null;
  const requeued = event("TASK_REQUEUED", killed.seq, CHARGE_TASK);
  const restarted = event("TASK_STARTED", killed.seq, CHARGE_TASK);
  const finished = event("RUN_SUCCEEDED", killed.seq);
  if (!requeued || !restarted || !finished) return null;

  const suppressed = event("SIDE_EFFECT_SKIPPED", restarted.seq, CHARGE_TASK, {
    note: "already recorded, so not charged",
    tone: "ok",
  });
  const repeated = charge(2, { note: "charged a second time", tone: "bad" });
  const mark = suppressed ?? repeated;
  // Both, or neither, is not a run this comparison describes.
  if (!mark || (suppressed && repeated)) return null;

  return {
    claimed,
    charged,
    killed,
    requeued,
    restarted,
    finished,
    retry: { mark, skipped: suppressed !== null },
    lane: {
      runId: run.ID,
      charges: effects.charges.length,
      duplicates: effects.summary.Duplicates,
    },
  };
}

/**
 * Reads what `relab explore --json` recorded.
 *
 * Every cell of the matrix is a verdict from the file. If any part of the file
 * is not what this expects, the whole of it is refused and the page shows no
 * matrix: a table with a guess in it would be worse than none.
 */

/** The crash points, in the order a worker passes them. */
export const KINDS = [
  { id: "after-claim", label: "after claim" },
  { id: "after-start", label: "after start" },
  { id: "before-record", label: "effect, no record" },
  { id: "before-ack", label: "done, no ack" },
  { id: "duplicate", label: "delivered twice" },
] as const;

type Kind = (typeof KINDS)[number]["id"];

/** Verdicts from best to worst, which decides a cell that covers two effects. */
const VERDICTS = ["pass", "not-run", "not-reached", "error", "hazard", "unstable", "fail"] as const;

export type Verdict = (typeof VERDICTS)[number];

export interface Row {
  task: string;
  attempt: number;
  /** One per entry of KINDS. Null where the task has no such point. */
  cells: (Verdict | null)[];
  /** What is behind each cell, in the same places. */
  cases: (Case | null)[];
}

/** What one cell of the matrix stands for. */
export interface Case {
  /** Stable from one recording to the next, so that it can be linked to. */
  id: string;
  kind: Kind;
  verdict: Verdict;
  /** The recorded run that shows it. Null where the file names none. */
  runId: string | null;
  violations: string[];
  failure: Failure | null;
}

/** What `relab explore` wrote down about a failure, reduced and repeated. */
export interface Failure {
  faults: string[];
  reproduced: number;
  repeats: number;
  /** The scenario file. The name is where its command expects to find it. */
  path: string;
  yaml: string;
  command: string;
}

export interface Exploration {
  workflow: string;
  runs: number;
  seconds: number;
  rows: Row[];
  points: number;
  pairs: { tried: number; possible: number; counts: Partial<Record<Verdict, number>> };
  /** What was never looked at, in the words of the report. */
  notCovered: string[];
  recordedAt: string;
  version: string;
  killMethod: string;
}

export function readExplorations(raw: unknown): Exploration[] {
  if (!Array.isArray(raw)) return [];
  const read = raw.map(readOne);
  return read.every((e) => e !== null) ? read : [];
}

function readOne(raw: unknown): Exploration | null {
  const doc = record(raw);
  if (!doc) return null;
  const { workflow, runs, duration_ms, pairs_possible, recorded_at, relab_version, kill_method } = doc;
  if (
    typeof workflow !== "string" ||
    typeof runs !== "number" ||
    typeof duration_ms !== "number" ||
    typeof pairs_possible !== "number" ||
    typeof recorded_at !== "string" ||
    typeof relab_version !== "string" ||
    typeof kill_method !== "string"
  ) {
    return null;
  }
  const { points, pairs, not_covered: notCovered } = doc;
  if (!Array.isArray(points) || points.length === 0 || !Array.isArray(pairs)) return null;
  if (!Array.isArray(notCovered) || !notCovered.every((line) => typeof line === "string")) return null;

  const failures = Array.isArray(doc.failures) ? doc.failures : [];
  const rows: Row[] = [];
  for (const finding of points) {
    const verdict = verdictOf(finding);
    const point = record((record(finding)?.points as unknown[] | undefined)?.[0]);
    if (!verdict || typeof point?.task !== "string" || typeof point.attempt !== "number") return null;
    const column = KINDS.findIndex((k) => k.id === (point.kind as Kind));
    if (column < 0) return null;
    let row = rows.find((r) => r.task === point.task && r.attempt === point.attempt);
    if (!row) {
      row = {
        task: point.task,
        attempt: point.attempt,
        cells: KINDS.map(() => null),
        cases: KINDS.map(() => null),
      };
      rows.push(row);
    }
    const already = row.cells[column];
    if (!already || VERDICTS.indexOf(verdict) > VERDICTS.indexOf(already)) {
      row.cells[column] = verdict;
      const kind = KINDS[column]!.id;
      row.cases[column] = readCase(
        [workflow, point.task, point.attempt, kind].join("/"),
        kind,
        verdict,
        finding,
        failures,
      );
    }
  }

  const counts: Partial<Record<Verdict, number>> = {};
  for (const finding of pairs) {
    const verdict = verdictOf(finding);
    if (!verdict) return null;
    counts[verdict] = (counts[verdict] ?? 0) + 1;
  }
  return {
    workflow,
    runs,
    seconds: duration_ms / 1000,
    rows,
    points: points.length,
    pairs: { tried: pairs.length - (counts["not-run"] ?? 0), possible: pairs_possible, counts },
    notCovered,
    recordedAt: recorded_at,
    version: relab_version,
    killMethod: kill_method,
  };
}

function readCase(id: string, kind: Kind, verdict: Verdict, finding: unknown, failures: unknown[]): Case {
  const { points, trials } = record(finding) as { points: unknown[]; trials?: unknown };
  const trial = record(Array.isArray(trials) ? trials[0] : null);
  // The failure this point was the first to show. It names the run to look at.
  const failure = record(failures.find((f) => samePoints(record(f)?.found, points)));
  const violations = failure?.violations ?? trial?.violations;
  const runId = failure?.run_id ?? trial?.run_id;
  return {
    id,
    kind,
    verdict,
    runId: typeof runId === "string" && runId !== "" ? runId : null,
    violations: (Array.isArray(violations) ? violations : [])
      .map((v) => record(v)?.detail)
      .filter((d): d is string => typeof d === "string"),
    failure: failure ? readFailure(failure) : null,
  };
}

function readFailure(f: Record<string, unknown>): Failure | null {
  const { faults, reproduced, repeats, scenario: path, scenario_yaml: yaml, command } = f;
  if (
    !Array.isArray(faults) ||
    !faults.every((one) => typeof one === "string") ||
    typeof reproduced !== "number" ||
    typeof repeats !== "number" ||
    typeof path !== "string" ||
    typeof yaml !== "string" ||
    typeof command !== "string"
  ) {
    return null;
  }
  return { faults, reproduced, repeats, path, yaml, command };
}

function samePoints(a: unknown, b: unknown[]): boolean {
  const key = (points: unknown[]) =>
    JSON.stringify(points.map(record).map((p) => [p?.task, p?.attempt, p?.kind, p?.effect ?? ""]));
  return Array.isArray(a) && key(a) === key(b);
}

/** Whether a verdict is one there is something to investigate behind. */
export const broke = (verdict: Verdict) =>
  verdict === "fail" || verdict === "unstable" || verdict === "hazard";

/** The address of an opened cell. It outlives the recording: it names no run. */
export function caseHref(id: string): string {
  return `/?cell=${id.split("/").map(encodeURIComponent).join("/")}#failure`;
}

/** The matrix in words, one sentence for each thing that is not a pass. */
export function describe(e: Exploration): string[] {
  const lines: string[] = [];
  for (const verdict of [...VERDICTS].reverse()) {
    if (verdict === "pass") continue;
    for (const row of e.rows) {
      const where = KINDS.filter((_, i) => row.cells[i] === verdict).map((k) => `“${k.label}”`);
      if (where.length > 0) {
        const task = e.rows.some((r) => r.attempt > 1) ? `${row.task} (attempt ${row.attempt})` : row.task;
        lines.push(`${task} ${MEANING[verdict]} at ${list(where)}.`);
      }
    }
  }
  if (lines.length === 0) lines.push("Every invariant held at every crash point.");
  if (e.pairs.possible > 0) {
    const bad = VERDICTS.filter((v) => v !== "pass" && v !== "not-run" && e.pairs.counts[v]).map(
      (v) => `${e.pairs.counts[v]} ${v}`,
    );
    lines.push(
      `${e.pairs.tried} of ${e.pairs.possible} pairs tried, ${
        bad.length > 0 ? bad.join(", ") : e.pairs.tried > 0 ? "all passed" : "so nothing is known about them"
      }.`,
    );
  }
  return lines;
}

const MEANING: Record<Exclude<Verdict, "pass">, string> = {
  fail: "broke an invariant, every time it was repeated,",
  unstable: "broke an invariant, but not every time,",
  hazard: "repeated an effect in the window no ledger can close,",
  error: "could not be tried",
  "not-reached": "never got as far as the fault",
  "not-run": "was not tried",
};

function list(items: string[]): string {
  return items.length < 2 ? items.join("") : `${items.slice(0, -1).join(", ")} and ${items.at(-1)}`;
}

function verdictOf(finding: unknown): Verdict | null {
  const value = record(finding)?.verdict;
  return VERDICTS.find((v) => v === value) ?? null;
}

function record(value: unknown): Record<string, unknown> | null {
  return typeof value === "object" && value !== null && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : null;
}

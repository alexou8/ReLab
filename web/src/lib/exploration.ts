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

/** Verdicts from best to worst. */
const VERDICTS = ["pass", "not-run", "not-reached", "error", "hazard", "unstable", "fail"] as const;

export type Verdict = (typeof VERDICTS)[number];

export interface Row {
  task: string;
  attempt: number;
  /**
   * One cell per entry of KINDS. It is empty where the task has no such point,
   * and has several cases where the point is at an effect and the task has more
   * than one.
   */
  cells: Case[][];
}

/** One crash point of one workflow, and what came of it. */
export interface Case {
  /** Stable from one recording to the next, so that it can be linked to. */
  id: string;
  kind: Kind;
  /** The effect the point is at. Null for a point that is not at one. */
  effect: string | null;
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
    if (point.effect !== undefined && typeof point.effect !== "string") return null;
    const column = KINDS.findIndex((k) => k.id === (point.kind as Kind));
    if (column < 0) return null;
    let row = rows.find((r) => r.task === point.task && r.attempt === point.attempt);
    if (!row) {
      row = { task: point.task, attempt: point.attempt, cells: KINDS.map(() => []) };
      rows.push(row);
    }
    const kind = KINDS[column]!.id;
    const effect = point.effect || null;
    const cell = row.cells[column]!;
    // The same point twice is not something the command writes.
    if (cell.some((c) => c.effect === effect)) return null;
    const id = [workflow, point.task, point.attempt, kind, ...(effect ? [effect] : [])].join("/");
    cell.push(readCase({ id, kind, effect, verdict }, finding, failures));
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

function readCase(
  point: Pick<Case, "id" | "kind" | "effect" | "verdict">,
  finding: unknown,
  failures: unknown[],
): Case {
  const { points, trials } = record(finding) as { points: unknown[]; trials?: unknown };
  const trial = record(Array.isArray(trials) ? trials[0] : null);
  // The failure this point was the first to show. It names the run to look at.
  const failure = record(failures.find((f) => samePoints(record(f)?.found, points)));
  const violations = failure?.violations ?? trial?.violations;
  const runId = failure?.run_id ?? trial?.run_id;
  return {
    ...point,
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

/** A crash point that was asked for, and the same one in the other workflows. */
export interface Found {
  workflow: string;
  task: string;
  attempt: number;
  selected: Case;
  /** Whether the task has another effect at this point, so that it has to be named. */
  oneOfSeveral: boolean;
  elsewhere: { workflow: string; same: Case }[];
}

/**
 * The same point elsewhere is the same task, attempt, kind and effect. What
 * became of another effect is no comparison.
 */
export function findCase(explorations: Exploration[], id: string): Found | null {
  for (const { workflow, rows } of explorations) {
    for (const { task, attempt, cells } of rows) {
      for (const [column, cell] of cells.entries()) {
        // A link to a point at an effect used to leave the effect out. It still
        // leads somewhere where there is only one.
        const selected =
          cell.find((c) => c.id === id) ??
          (cell.length === 1 && cell[0]!.effect !== null ? cell.find((c) => c.id === `${id}/${c.effect}`) : undefined);
        if (!selected) continue;
        const elsewhere = explorations
          .filter((e) => e.workflow !== workflow)
          .flatMap((e) => {
            const row = e.rows.find((r) => r.task === task && r.attempt === attempt);
            const same = row?.cells[column]!.find((c) => c.effect === selected.effect);
            return same ? [{ workflow: e.workflow, same }] : [];
          });
        return { workflow, task, attempt, selected, oneOfSeveral: cell.length > 1, elsewhere };
      }
    }
  }
  return null;
}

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
      const where = row.cells.flatMap((cell, i) =>
        cell
          .filter((c) => c.verdict === verdict)
          // Named where the column alone does not say which.
          .map((c) => `“${KINDS[i]!.label}”${cell.length > 1 ? ` of ${c.effect}` : ""}`),
      );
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

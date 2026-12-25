/**
 * One cell of the crash-point matrix, opened: the run behind it, what it charged
 * and wrote down, and what the other workflows did at the same point.
 *
 * Everything here is looked up in the recording. A cell whose run was not kept
 * cannot be opened, and a workflow without a run there is left out of the
 * comparison.
 */

import type { Run, RunEffects, RunEvent } from "./api";
import { recordedRun } from "./demo";
import { broke, type Case, type Exploration, type Verdict } from "./exploration";

/** What sets each of the recorded example workflows apart. */
export const HOW: Record<string, string> = {
  "effectful-unprotected": "charge called directly",
  effectful: "charge through TaskContext.Do",
  "effectful-keyed": "through Do, and the provider checks a key",
};

export interface Side {
  workflow: string;
  verdict: Verdict;
  run: Run;
  charges: number;
  journal: Entry[];
}

/** A line of a run: an event of its journal, or a charge the provider counted. */
export interface Entry {
  /** "#11" for a journal event, "sink" for a charge. */
  ref: string;
  what: string;
  task: string;
  /** Seconds since the run's first event. */
  at: string;
  tone: "plain" | "break" | "ok" | "bad";
}

export interface Investigation {
  selected: Case;
  task: string;
  attempt: number;
  /** The one that was opened, then every other workflow at the same point. */
  sides: [Side, ...Side[]];
  /** The first of the others that came through the same fault. */
  survivor: Side | null;
}

/** Whether a cell can be opened. */
export function openable(c: Case | null): c is Case & { runId: string } {
  return c !== null && broke(c.verdict) && c.runId !== null && recordedRun(c.runId)?.effects !== undefined;
}

/** The first cell that shows a failure, rather than an expected hazard. */
export function firstFailure(explorations: Exploration[]): Case | null {
  const cases = explorations.flatMap((e) => e.rows.flatMap((r) => r.cases)).filter(openable);
  return cases.find((c) => c.verdict !== "hazard") ?? null;
}

export function investigate(explorations: Exploration[], id: string): Investigation | null {
  for (const exploration of explorations) {
    for (const row of exploration.rows) {
      const column = row.cases.findIndex((c) => c?.id === id);
      const selected = row.cases[column] ?? null;
      if (!openable(selected)) continue;
      const own = side(exploration.workflow, selected);
      if (!own) return null;
      const others = explorations
        .filter((e) => e !== exploration)
        .map((e) => {
          const same = e.rows.find((r) => r.task === row.task && r.attempt === row.attempt);
          const c = same?.cases[column];
          return c ? side(e.workflow, c) : null;
        })
        .filter((s) => s !== null);
      return {
        selected,
        task: row.task,
        attempt: row.attempt,
        sides: [own, ...others],
        survivor: others.find((s) => s.verdict === "pass") ?? null,
      };
    }
  }
  return null;
}

function side(workflow: string, c: Case): Side | null {
  const recorded = c.runId ? recordedRun(c.runId) : null;
  if (!recorded?.effects) return null;
  return {
    workflow,
    verdict: c.verdict,
    run: recorded.run,
    charges: recorded.effects.charges.length,
    journal: journalOf(recorded.events, recorded.effects),
  };
}

const TONES: Record<string, Entry["tone"]> = {
  FAULT_INJECTED: "break",
  WORKER_LOST: "break",
  TASK_FAILED: "break",
  TASK_DEAD_LETTERED: "break",
  RUN_FAILED: "break",
  SIDE_EFFECT_SKIPPED: "ok",
};

/**
 * A run's whole journal, with the charges the provider counted between its
 * events. The events stay in sequence order whatever their clocks say; only a
 * charge, which has no sequence number, is placed by its time.
 */
export function journalOf(events: RunEvent[], effects: RunEffects): Entry[] {
  const zero = Date.parse(events[0]?.OccurredAt ?? "");
  const offset = (at: string) => `+${((Date.parse(at) - zero) / 1000).toFixed(2)}s`;
  const charges = effects.charges.map((c, i) => ({
    time: Date.parse(c.ChargedAt),
    entry: {
      ref: "sink",
      what: `charge ${i + 1}`,
      task: c.TaskName,
      at: offset(c.ChargedAt),
      tone: i === 0 ? "plain" : "bad",
    } satisfies Entry,
  }));
  const lines: Entry[] = [];
  for (const e of events) {
    while (charges[0] && charges[0].time < Date.parse(e.OccurredAt)) lines.push(charges.shift()!.entry);
    lines.push({
      ref: `#${e.Seq}`,
      what: e.Type,
      task: e.TaskName,
      at: offset(e.OccurredAt),
      tone: TONES[e.Type] ?? "plain",
    });
  }
  return [...lines, ...charges.map((c) => c.entry)];
}

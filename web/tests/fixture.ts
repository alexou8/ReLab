/**
 * A SYNTHETIC snapshot, for tests only. Nothing here happened, and nothing here
 * is ever served in public: it is written to a git-ignored directory when the
 * tests start.
 *
 * The committed recording cannot play this part. It is replaced whenever it is
 * re-recorded, and a test that depends on what one particular run contained
 * would have to be edited along with it.
 */

import path from "node:path";
import type { Run, RunEffects, RunEvent } from "../src/lib/api";
import type { Snapshot } from "../src/lib/demo";

export const FIXTURE_FILE = path.join(__dirname, "..", "test-results", "fixture-snapshot.json");

export const EXPLORATIONS_FILE = path.join(__dirname, "..", "test-results", "fixture-explorations.json");

export const GUARDED_ID = "00000000-0000-4000-8000-000000000001";
export const DIRECT_ID = "00000000-0000-4000-8000-000000000002";
/** A run whose journal has lost sequence number 3. */
export const GAP_ID = "00000000-0000-4000-8000-000000000003";
/** A finished run whose journal has lost its last event, and so has no gap in it. */
export const CUT_ID = "00000000-0000-4000-8000-000000000004";

const at = (ms: number) => new Date(Date.UTC(2026, 0, 1) + ms).toISOString();

function journal(entries: [string, string, number][]): RunEvent[] {
  return entries.map(([Type, TaskName, ms], i) => ({
    Seq: i + 1,
    Type,
    TaskName,
    WorkerID: null,
    Payload: { v: 1 },
    OccurredAt: at(ms),
  }));
}

function run(ID: string, ScenarioName: string, EventSeq: number): Run {
  return {
    ID,
    WorkflowName: "effectful",
    WorkflowVer: 1,
    Status: "SUCCEEDED",
    ScenarioName,
    Seed: 1,
    EventSeq,
    FailureReason: "",
    CreatedAt: at(0),
    StartedAt: at(0),
    CompletedAt: at(3000),
  };
}

function effects(id: string, chargedAt: number[], guarded: boolean): RunEffects {
  const EffectKey = `${id}:charge:external-charge`;
  return {
    summary: {
      Executions: chargedAt.length,
      Unresolved: 0,
      Duplicates: chargedAt.length - 1,
    },
    executions: chargedAt.map((ms, i) => ({
      EffectKey,
      TaskName: "charge",
      Attempt: i + 1,
      Protected: guarded,
      Status: "PERFORMED",
      StartedAt: at(ms),
    })),
    charges: chargedAt.map((ms, i) => ({
      EffectKey,
      TaskName: "charge",
      Attempt: i + 1,
      ChargedAt: at(ms),
    })),
    has_more: false,
  };
}

const crash: [string, string, number][] = [
  ["RUN_CREATED", "", 0],
  ["RUN_STARTED", "", 100],
  ["TASK_LEASED", "charge", 200],
  ["TASK_STARTED", "charge", 210],
  ["FAULT_INJECTED", "charge", 300],
  ["TASK_LEASE_EXPIRED", "charge", 2300],
  ["TASK_REQUEUED", "charge", 2300],
  ["TASK_LEASED", "charge", 2400],
  ["TASK_STARTED", "charge", 2410],
];

export const guarded = () => ({
  run: run(GUARDED_ID, "worker-crash-after-effect", 12),
  tasks: [],
  events: journal([
    ...crash,
    ["SIDE_EFFECT_SKIPPED", "charge", 2420],
    ["TASK_SUCCEEDED", "charge", 2430],
    ["RUN_SUCCEEDED", "", 2500],
  ]),
  effects: effects(GUARDED_ID, [250], true),
});

export const direct = () => ({
  run: run(DIRECT_ID, "worker-crash-unprotected", 11),
  tasks: [],
  events: journal([
    ...crash,
    ["TASK_SUCCEEDED", "charge", 2430],
    ["RUN_SUCCEEDED", "", 2500],
  ]),
  effects: effects(DIRECT_ID, [250, 2420], false),
});

export function fixtureSnapshot(): Snapshot {
  const broken = guarded();
  return {
    recorded_at: at(5000),
    relab_version: "synthetic-test-fixture",
    kill_method: "nothing (synthetic fixture)",
    note: "SYNTHETIC. Built by web/tests/fixture.ts. Not a recording.",
    runs: [
      direct(),
      guarded(),
      {
        ...broken,
        run: run(GAP_ID, "", 12),
        events: broken.events.filter((e) => e.Seq !== 3),
      },
      {
        ...broken,
        run: run(CUT_ID, "", 12),
        events: broken.events.slice(0, -1),
      },
    ],
    workers: [],
    stats: {
      runs_by_status: { SUCCEEDED: 4 },
      tasks_by_status: {},
      workers_by_status: {},
      queue_depth: 0,
      dead_letters: 0,
    },
  };
}

/** A synthetic `relab explore --json`: one task per row, one verdict per kind. */
export function exploration(workflow: string, charge: string[]) {
  const kinds = ["after-claim", "after-start", "before-record", "before-ack", "duplicate"];
  const row = (task: string, verdicts: string[]) =>
    verdicts.flatMap((verdict, i) =>
      verdict ? [{ points: [{ task, attempt: 1, kind: kinds[i] }], verdict }] : [],
    );
  return {
    recorded_at: at(5000),
    relab_version: "synthetic-test-fixture",
    kill_method: "nothing (synthetic fixture)",
    workflow,
    runs: 20,
    duration_ms: 1000,
    points: [
      ...row("import", ["pass", "pass", "", "pass", "pass"]),
      ...row("charge", charge),
      ...row("report", ["pass", "pass", "", "pass", "pass"]),
    ],
    pairs: [{ points: [], verdict: "pass" }],
    pairs_possible: 9,
    not_covered: ["anything, because this is synthetic"],
  };
}

export const fixtureExplorations = () => [
  exploration("effectful-unprotected", ["pass", "pass", "fail", "fail", "fail"]),
  exploration("effectful", ["pass", "pass", "hazard", "pass", "pass"]),
  exploration("effectful-keyed", ["pass", "pass", "pass", "pass", "pass"]),
];

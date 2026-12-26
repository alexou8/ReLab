/**
 * The recording the dashboard serves when no control plane is configured.
 *
 * It is a real export of real runs, made by scripts/record-demo.sh against real
 * PostgreSQL and real worker processes, and not a fixture written to look
 * plausible. That matters: the whole claim of this project is that a run's
 * recorded history is a faithful account of what happened, and a demo built
 * from invented history would be an argument against it.
 *
 * The file is the exact output of `relab export`, so what the pages read here
 * is byte-for-byte the shape the live API serves. Nothing in the dashboard gets
 * a second code path that could quietly diverge.
 */

import { readFileSync } from "node:fs";
import explorations from "@/demo/explorations.json";
import exploredRuns from "@/demo/explored-runs.json";
import data from "@/demo/snapshot.json";
import type { Run, RunEffects, RunEvent, Stats, Task, Worker } from "./api";

export interface Snapshot {
  recorded_at: string;
  relab_version: string;
  /** Full revision of the build, and how it ends a process. Newer recordings only. */
  commit?: string;
  modified?: boolean;
  platform?: string;
  kill_method?: string;
  note?: string;
  runs: {
    run: Run;
    tasks: Task[];
    events: RunEvent[];
    /** Absent from a recording made before effects were measured. */
    effects?: RunEffects;
  }[];
  workers: Worker[];
  stats: Stats;
}

// The JSON is checked in and typed by hand at this one boundary. `relab export`
// writes the engine's own structures, and the mismatch that would matter — a
// field renamed in Go — shows up as a missing column on the page rather than as
// a type error either way, so a structural cast here buys nothing.
//
// RELAB_SNAPSHOT_FILE points at a recording outside the repository, for looking
// at one made locally. The status line reads its provenance from the file, so a
// private recording says what it is.
const loaded = (
  process.env.RELAB_SNAPSHOT_FILE
    ? JSON.parse(readFileSync(process.env.RELAB_SNAPSHOT_FILE, "utf8"))
    : data
) as unknown as Snapshot;

export function snapshot(): Snapshot {
  return loaded;
}

/**
 * What `relab explore --json` printed, once per workflow, recorded by the same
 * script. The committed file is an empty list until a recording is published,
 * and the page then says nothing about exploration. lib/exploration.ts checks
 * the contents.
 *
 * RELAB_EXPLORATIONS_FILE is RELAB_SNAPSHOT_FILE for this file. A private
 * snapshot without one gets no explorations, so two recordings never mix.
 */
const explored: unknown = process.env.RELAB_EXPLORATIONS_FILE
  ? JSON.parse(readFileSync(process.env.RELAB_EXPLORATIONS_FILE, "utf8"))
  : process.env.RELAB_SNAPSHOT_FILE
    ? []
    : explorations;

export function recordedExplorations(): unknown {
  return explored;
}

/**
 * The runs behind the cells of the matrix that can be opened. They are kept out
 * of the run list, which would otherwise be mostly deliberate failures, and
 * found by id like any other run. RELAB_EXPLORED_RUNS_FILE is the same override
 * again.
 */
const investigated = (
  process.env.RELAB_EXPLORED_RUNS_FILE
    ? JSON.parse(readFileSync(process.env.RELAB_EXPLORED_RUNS_FILE, "utf8"))
    : process.env.RELAB_SNAPSHOT_FILE || process.env.RELAB_EXPLORATIONS_FILE
      ? { runs: [] }
      : exploredRuns
) as unknown as Pick<Snapshot, "runs">;

/** The recorded run with this id, whichever part of the recording it is in. */
export function recordedRun(id: string): Snapshot["runs"][number] | null {
  return [...loaded.runs, ...investigated.runs].find((r) => r.run.ID === id) ?? null;
}

/**
 * Runs that were linked to publicly from recordings since replaced, and the
 * scenario each one showed. A new recording has new run ids, so an old link is
 * sent to the run that shows the same thing now.
 */
const RETIRED: Record<string, string> = {
  "96ea5bfd-1536-42c2-ac1b-72b7101efeb7": "worker-crash-after-effect",
};

export function successorOf(id: string): string | null {
  const scenario = RETIRED[id];
  if (!scenario || loaded.runs.some((r) => r.run.ID === id)) return null;
  return loaded.runs.find((r) => r.run.ScenarioName === scenario)?.run.ID ?? null;
}

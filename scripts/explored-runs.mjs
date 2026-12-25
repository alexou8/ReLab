/**
 * Prints the ids of the explored runs worth keeping, one to a line.
 *
 *   node scripts/explored-runs.mjs web/src/demo/explorations.json
 *
 * An exploration makes far more runs than anyone reads. The ones kept are those
 * that broke something, and beside each what every other workflow in the file
 * did under the same fault, so that the dashboard can set them side by side.
 */

import { readFileSync } from "node:fs";

const explorations = JSON.parse(readFileSync(process.argv[2], "utf8"));
const where = (finding) =>
  JSON.stringify(finding.points.map((p) => [p.task, p.attempt, p.kind, p.effect ?? ""]));

const broke = new Set();
const ids = new Set();
for (const { points, failures } of explorations) {
  for (const finding of points) {
    if (["fail", "unstable", "hazard"].includes(finding.verdict)) broke.add(where(finding));
  }
  // The run a failure is reported with is not always the one that found it.
  for (const failure of failures ?? []) ids.add(failure.run_id);
}
for (const { points } of explorations) {
  for (const finding of points) {
    const run = finding.trials?.[0]?.run_id;
    if (run && broke.has(where(finding))) ids.add(run);
  }
}
for (const id of ids) if (id) console.log(id);

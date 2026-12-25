import { mkdirSync, writeFileSync } from "node:fs";
import path from "node:path";
import {
  EXPLORATIONS_FILE,
  EXPLORED_RUNS_FILE,
  FIXTURE_FILE,
  fixtureExplorations,
  fixtureExploredRuns,
  fixtureSnapshot,
} from "./fixture";

export default function globalSetup() {
  mkdirSync(path.dirname(FIXTURE_FILE), { recursive: true });
  writeFileSync(FIXTURE_FILE, JSON.stringify(fixtureSnapshot()));
  writeFileSync(EXPLORATIONS_FILE, JSON.stringify(fixtureExplorations()));
  writeFileSync(EXPLORED_RUNS_FILE, JSON.stringify(fixtureExploredRuns()));
}

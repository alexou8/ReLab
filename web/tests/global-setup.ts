import { mkdirSync, writeFileSync } from "node:fs";
import path from "node:path";
import { FIXTURE_FILE, fixtureSnapshot } from "./fixture";

export default function globalSetup() {
  mkdirSync(path.dirname(FIXTURE_FILE), { recursive: true });
  writeFileSync(FIXTURE_FILE, JSON.stringify(fixtureSnapshot()));
}

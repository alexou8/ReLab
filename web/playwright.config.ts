import path from "node:path";
import { defineConfig } from "@playwright/test";
import { EXPLORATIONS_FILE, EXPLORED_RUNS_FILE, FIXTURE_FILE } from "./tests/fixture";
import { LIVE_API_PORT, LIVE_TOKEN } from "./tests/live";

/**
 * One build, served three times: with the committed recording, which is what the
 * public deployment serves; with a synthetic fixture whose contents the tests
 * control; and in live mode, reading an API that live.spec.ts stands in for.
 * `npm run build` first.
 */
const COMMITTED = 3202;
const FIXTURE = 3203;
const LIVE = 3206;

export default defineConfig({
  testDir: "./tests",
  outputDir: "./test-results",
  workers: 4,
  fullyParallel: true,
  forbidOnly: !!process.env.CI,
  retries: 0,
  reporter: "list",
  globalSetup: "./tests/global-setup.ts",
  projects: [
    { name: "unit", testMatch: "unit.spec.ts" },
    {
      name: "committed",
      testMatch: "committed.spec.ts",
      use: { baseURL: `http://127.0.0.1:${COMMITTED}` },
    },
    {
      name: "fixture",
      testMatch: ["experiment.spec.ts", "investigation.spec.ts", "matrix.spec.ts"],
      use: { baseURL: `http://127.0.0.1:${FIXTURE}` },
    },
    {
      name: "live",
      testMatch: "live.spec.ts",
      use: { baseURL: `http://127.0.0.1:${LIVE}` },
    },
  ],
  webServer: [
    {
      command: `npx next start -p ${COMMITTED}`,
      url: `http://127.0.0.1:${COMMITTED}/glossary`,
      env: { RELAB_API_URL: "", RELAB_SNAPSHOT_FILE: "", RELAB_EXPLORATIONS_FILE: "", RELAB_EXPLORED_RUNS_FILE: "" },
    },
    {
      command: `npx next start -p ${FIXTURE}`,
      url: `http://127.0.0.1:${FIXTURE}/glossary`,
      env: {
        RELAB_API_URL: "",
        RELAB_SNAPSHOT_FILE: path.resolve(FIXTURE_FILE),
        RELAB_EXPLORATIONS_FILE: path.resolve(EXPLORATIONS_FILE),
        RELAB_EXPLORED_RUNS_FILE: path.resolve(EXPLORED_RUNS_FILE),
      },
    },
    {
      command: `npx next start -p ${LIVE}`,
      url: `http://127.0.0.1:${LIVE}/glossary`,
      env: { RELAB_API_URL: `http://127.0.0.1:${LIVE_API_PORT}`, RELAB_API_TOKEN: LIVE_TOKEN },
    },
  ],
});

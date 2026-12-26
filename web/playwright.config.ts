import path from "node:path";
import { defineConfig } from "@playwright/test";
import { EXPLORATIONS_FILE, EXPLORED_RUNS_FILE, FIXTURE_FILE } from "./tests/fixture";

/**
 * One build, served twice: once with the committed recording, which is what the
 * public deployment serves, and once with a synthetic fixture whose contents the
 * tests control. `npm run build` first.
 */
const COMMITTED = 3202;
const FIXTURE = 3203;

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
  ],
});

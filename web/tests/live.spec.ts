import { createServer, type Server } from "node:http";
import { expect, test, type Page } from "@playwright/test";
import type { Run, Task } from "../src/lib/api";
import { LIVE_API_PORT, LIVE_TOKEN } from "./live";

/**
 * The dashboard in live mode, against an HTTP server these tests control. It
 * pages, clamps and filters the way internal/api/server.go does. Every run and
 * task in it is synthetic.
 */

// One server on one port, so one worker.
test.describe.configure({ mode: "default" });

const RUN_ID = "11111111-1111-4111-8111-111111111111";
const at = (minute: number) => new Date(Date.UTC(2026, 0, 1, 0, minute)).toISOString();

function run(i: number, over: Partial<Run> = {}): Run {
  return {
    ID: `22222222-2222-4222-8222-${String(i).padStart(12, "0")}`,
    WorkflowName: "nightly",
    WorkflowVer: 1,
    Status: "SUCCEEDED",
    ScenarioName: "",
    Seed: i,
    EventSeq: 0,
    CorrelationID: "",
    FailureReason: "",
    CreatedAt: at(i),
    StartedAt: at(i),
    CompletedAt: at(i + 1),
    ...over,
  };
}

const tasksNamed = (count: number): Task[] =>
  Array.from({ length: count }, (_, i) => ({
    ID: `33333333-3333-4333-8333-${String(i).padStart(12, "0")}`,
    Name: `task-${String(i).padStart(5, "0")}`,
    Status: "SUCCEEDED",
    Attempt: 1,
    MaxAttempts: 3,
    WorkerID: null,
    Error: "",
    StartedAt: at(0),
    CompletedAt: at(1),
  }));

/** What the server holds and how it behaves. Reset before each test. */
let api: { token: string; maxLimit: number; runs: Run[]; tasks: Task[]; failWith: number };
let requests: { url: URL; authorization: string | undefined }[];
let server: Server;

function answer(url: URL): [number, unknown] {
  const q = url.searchParams;
  const limit = (fallback: number) => Math.min(Number(q.get("limit") ?? fallback), api.maxLimit);
  switch (url.pathname) {
    case "/api/v1/stats": {
      const byStatus: Record<string, number> = {};
      for (const r of api.runs) byStatus[r.Status] = (byStatus[r.Status] ?? 0) + 1;
      return [200, { runs_by_status: byStatus, tasks_by_status: {}, workers_by_status: {}, queue_depth: 0, dead_letters: 0 }];
    }
    case "/api/v1/workers":
      return [200, { workers: [] }];
    case "/api/v1/runs": {
      const matching = api.runs.filter(
        (r) =>
          (!q.get("status") || r.Status === q.get("status")) &&
          (!q.get("workflow") || r.WorkflowName === q.get("workflow")),
      );
      return [200, { runs: matching.slice(0, limit(50)) }];
    }
    case `/api/v1/runs/${RUN_ID}`:
      return [200, run(0, { ID: RUN_ID })];
    case `/api/v1/runs/${RUN_ID}/tasks`: {
      const rest = api.tasks.filter((t) => t.Name > (q.get("after_task") ?? ""));
      return [200, { tasks: rest.slice(0, limit(100)), has_more: rest.length > limit(100) }];
    }
    case `/api/v1/runs/${RUN_ID}/events`:
      return [200, { events: [], has_more: false }];
    case `/api/v1/runs/${RUN_ID}/effects`:
      return [200, { summary: { Executions: 0, Unresolved: 0, Duplicates: 0 }, executions: [], charges: [], has_more: false }];
    default:
      return [404, { error: "not found" }];
  }
}

test.beforeAll(async () => {
  server = createServer((req, res) => {
    const url = new URL(req.url ?? "/", "http://api.invalid");
    requests.push({ url, authorization: req.headers.authorization });
    const [status, body] =
      req.headers.authorization !== `Bearer ${api.token}`
        ? [401, { error: "unauthorized" }]
        : api.failWith
          ? [api.failWith, { error: "internal error" }]
          : answer(url);
    res.writeHead(status, { "Content-Type": "application/json" }).end(JSON.stringify(body));
  });
  await new Promise<void>((resolve, reject) => {
    server.once("error", reject);
    server.listen(LIVE_API_PORT, "127.0.0.1", resolve);
  });
});

test.afterAll(async () => {
  server.closeAllConnections();
  await new Promise((resolve) => server.close(resolve));
});

test.beforeEach(() => {
  requests = [];
  api = { token: LIVE_TOKEN, maxLimit: 500, runs: [run(1)], tasks: tasksNamed(2), failWith: 0 };
});

const taskTable = (page: Page) => page.getByRole("table").filter({ hasText: "task-00000" });
const taskRows = (page: Page) => taskTable(page).locator("tbody tr");
const runRows = (page: Page) => page.locator("main table tbody tr");
const requestsTo = (path: string) => requests.filter((r) => r.url.pathname === path);

async function expectNoRecording(page: Page) {
  await expect(page.getByText("LIVE", { exact: true })).toBeVisible();
  await expect(page.getByText("RECORDING", { exact: true })).toHaveCount(0);
  await expect(page.getByRole("table")).toHaveCount(0);
}

test("every request carries the viewer token, and no page contains it", async ({ page }) => {
  for (const path of ["/", "/runs", `/runs/${RUN_ID}`, "/workers"]) {
    requests = [];
    const response = await page.goto(path);
    expect(response?.status()).toBe(200);
    await expect(page.getByText("LIVE", { exact: true })).toBeVisible();
    await expect(page.locator(".notice-bad")).toHaveCount(0);
    expect(requests.length, path).toBeGreaterThan(0);
    for (const r of requests) expect(r.authorization).toBe(`Bearer ${LIVE_TOKEN}`);
    expect(await response!.text()).not.toContain(LIVE_TOKEN);
  }
});

test("a run with several pages of tasks shows all of them", async ({ page }) => {
  // The operator of the API can lower its page size, so the dashboard cannot
  // count on getting as many as it asked for.
  api.maxLimit = 100;
  api.tasks = tasksNamed(250);
  await page.goto(`/runs/${RUN_ID}`);
  await expect(taskRows(page)).toHaveCount(250);
  await expect(taskTable(page).getByText("task-00249")).toBeVisible();
  expect(
    requestsTo(`/api/v1/runs/${RUN_ID}/tasks`).map((r) => r.url.searchParams.get("after_task") ?? ""),
  ).toEqual(["", "task-00099", "task-00199"]);
  await expect(page.getByText(/has more tasks/)).toHaveCount(0);
});

test("a run with more tasks than one page will hold says so", async ({ page }) => {
  api.tasks = tasksNamed(2_300);
  await page.goto(`/runs/${RUN_ID}`);
  await expect(taskRows(page)).toHaveCount(2_000);
  await expect(page.getByText("Only the first 2,000 tasks are shown. This run has more tasks")).toBeVisible();
});

test.describe("the run list", () => {
  // Newest first. The only failure, and the only run of "backfill", are older
  // than the newest hundred.
  test.beforeEach(() => {
    api.runs = [
      ...Array.from({ length: 120 }, (_, i) => run(500 - i)),
      run(2, { Status: "FAILED" }),
      run(1, { WorkflowName: "back fill&co" }),
    ];
  });

  test("a status filter finds a run older than the newest hundred", async ({ page }) => {
    await page.goto("/runs");
    await expect(runRows(page)).toHaveCount(100);
    await expect(page.getByText("The newest 100 of 122 runs.")).toBeVisible();

    const statuses = page.getByRole("navigation", { name: "Filter runs by status" });
    await expect(statuses.getByRole("link")).toHaveText(["All 122", "FAILED 1", "SUCCEEDED 121"]);
    await statuses.getByRole("link", { name: "FAILED" }).click();
    await expect(page).toHaveURL(/status=FAILED/);
    await expect(runRows(page)).toHaveCount(1);
    await expect(runRows(page)).toContainText("FAILED");
    await expect(statuses.getByRole("link", { name: "FAILED" })).toHaveAttribute("aria-current", "true");
    // Still the whole database, not what the filter left.
    await expect(statuses.getByRole("link")).toHaveText(["All 122", "FAILED 1", "SUCCEEDED 121"]);
  });

  test("a workflow filter finds a run older than the newest hundred", async ({ page }) => {
    await page.goto(`/runs?workflow=${encodeURIComponent("back fill&co")}`);
    await expect(runRows(page)).toHaveCount(1);
    await expect(runRows(page)).toContainText("back fill&co");
    const workflows = page.getByRole("navigation", { name: /Filter runs by workflow/ });
    // Counted over the newest hundred, where this workflow does not appear.
    await expect(page.getByText("Workflows, counted in the newest 100 runs")).toBeVisible();
    await expect(workflows.getByRole("link")).toHaveText(["back fill&co 0", "nightly 100"]);
    await expect(workflows.getByRole("link", { name: "back fill&co" })).toHaveAttribute("aria-current", "true");
  });

  test("both filters reach the API together", async ({ page }) => {
    await page.goto("/runs?status=FAILED&workflow=nightly");
    await expect(runRows(page)).toHaveCount(1);
    expect(
      requestsTo("/api/v1/runs").some(
        ({ url }) => url.searchParams.get("status") === "FAILED" && url.searchParams.get("workflow") === "nightly",
      ),
    ).toBe(true);
  });

  test("a filter that matches nothing says so", async ({ page }) => {
    await page.goto("/runs?status=CANCELLED");
    await expect(page.getByText(/No run matches that filter/)).toBeVisible();
    await expect(page.getByRole("link", { name: "CANCELLED 0" })).toHaveAttribute("aria-current", "true");
  });
});

test("an API that fails is reported as a failure, with nothing in place of the data", async ({ page }) => {
  api.failWith = 500;
  for (const path of ["/", "/runs", `/runs/${RUN_ID}`, "/workers"]) {
    await page.goto(path);
    const alert = page.locator("main").getByRole("alert");
    await expect(alert).toContainText("the API returned 500");
    // It was reached. Saying otherwise sends the reader to start a server that
    // is already running.
    await expect(alert).not.toContainText("could not be reached");
    await expect(alert.getByRole("heading")).toHaveText("The ReLab control plane answered with an error");
    await expectNoRecording(page);
  }
});

test("a rejected token is reported as one, without printing it", async ({ page }) => {
  api.token = "some-other-token";
  const response = await page.goto("/runs");
  const alert = page.locator("main").getByRole("alert");
  await expect(alert).toContainText("the control plane rejected this dashboard's token");
  await expect(alert).toContainText("RELAB_API_TOKEN");
  expect(await response!.text()).not.toContain(LIVE_TOKEN);
  await expectNoRecording(page);
});

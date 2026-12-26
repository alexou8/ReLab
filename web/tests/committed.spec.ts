import { readFileSync } from "node:fs";
import path from "node:path";
import { expect, test } from "@playwright/test";

/**
 * Smoke tests against the recording that is actually deployed. They assert what
 * has to be true of any recording, so replacing it does not mean editing them.
 */

test("the landing page features a recorded failure", async ({ page }) => {
  const errors: string[] = [];
  page.on("pageerror", (e) => errors.push(String(e)));

  await page.goto("/");
  await expect(page.getByRole("heading", { level: 2 }).first()).toBeVisible();
  await expect(page.getByText("RECORDING", { exact: true })).toBeVisible();
  // The comparison once the recording has one, the single recovered run before.
  await expect(
    page.getByRole("heading", { name: /Same crash, two outcomes|One real failure/ }),
  ).toBeVisible();
  expect(errors).toEqual([]);
});

test("the featured run opens, and its recovery filter explains itself", async ({ page }) => {
  await page.goto("/");
  await page.locator("main").getByRole("link", { name: /Open (this run|the whole run)/ }).first().click();
  await expect(page.getByRole("heading", { name: "Timeline" })).toBeVisible();

  const rows = page.locator("table.timeline tbody tr");
  const all = await rows.count();
  await expect(page.getByText(`All ${all} sequence numbers are present.`)).toBeVisible();

  await page.getByRole("link", { name: /Recovery \d+$/ }).click();
  await expect(page).toHaveURL(/events=recovery/);
  await expect(page.getByRole("link", { name: /Recovery \d+$/ })).toHaveAttribute("aria-current", "true");
  const shown = await rows.count();
  expect(shown).toBeGreaterThan(0);
  expect(shown).toBeLessThan(all);
  await expect(page.getByText(`This filter hides ${all - shown} of them`)).toBeVisible();
});

test("every section answers, and fits a phone", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  for (const path of ["/", "/runs", "/workers", "/glossary"]) {
    const response = await page.goto(path);
    expect(response?.status(), path).toBe(200);
    const overflow = await page.evaluate(
      () => document.documentElement.scrollWidth - window.innerWidth,
    );
    expect(overflow, `${path} scrolls sideways`).toBeLessThanOrEqual(0);
  }
  expect((await page.goto("/runs/00000000-0000-4000-8000-00000000dead"))?.status()).toBe(404);
});

test("a crash-point matrix appears only if one was recorded", async ({ page }) => {
  const recorded = JSON.parse(
    readFileSync(path.join(__dirname, "..", "src", "demo", "explorations.json"), "utf8"),
  ) as unknown[];
  await page.goto("/");
  await expect(page.locator(".cpm tbody")).toHaveCount(recorded.length);
});

test("every cell that did not pass opens, with its evidence", async ({ page }) => {
  // What there has to be a link for is read from the recording. Counting what the
  // page happens to link to would pass just as well over a page with no links.
  const recorded = JSON.parse(
    readFileSync(path.join(__dirname, "..", "src", "demo", "explorations.json"), "utf8"),
  ) as {
    workflow: string;
    points: { verdict: string; points: { task: string; attempt: number; kind: string; effect?: string }[] }[];
  }[];
  const broken = recorded.flatMap(({ workflow, points }) =>
    points
      .filter((f) => ["fail", "unstable", "hazard"].includes(f.verdict))
      .map(({ points: [p] }) => [workflow, p!.task, p!.attempt, p!.kind, ...(p!.effect ? [p!.effect] : [])].join("/")),
  );
  expect(broken, "the recording shows no failure to investigate").not.toEqual([]);

  await page.goto("/");
  const cells = await page.locator(".cpm a").evaluateAll((all) => all.map((a) => a.getAttribute("href")!));
  expect(cells.sort()).toEqual(broken.map((id) => `/?cell=${id}#failure`).sort());
  for (const cell of cells) {
    await page.goto(cell);
    const panel = page.locator(".inv");
    await expect(panel, cell).toBeVisible();
    await expect(panel.locator(".inv-bad"), `${cell} shows no repeated charge`).not.toHaveCount(0);
    // Two journals: the one that broke, and one that did not.
    await expect(panel.locator(".inv-journal"), cell).toHaveCount(2);
    const failed = (await panel.locator(".inv-sides tbody tr").first().textContent())!.includes("FAIL");
    await expect(panel.locator(".inv-yaml"), cell).toHaveCount(failed ? 1 : 0);
  }
});

test("the run linked to from the old README still opens on its recovery", async ({ page }) => {
  const response = await page.goto("/runs/96ea5bfd-1536-42c2-ac1b-72b7101efeb7?events=recovery");
  expect(response?.status()).toBe(200);
  await expect(page).toHaveURL(/events=recovery/);
  await expect(page.getByText("worker-crash-after-effect")).toBeVisible();
});

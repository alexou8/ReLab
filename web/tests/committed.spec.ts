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

test("the run linked to from the old README still opens on its recovery", async ({ page }) => {
  const response = await page.goto("/runs/96ea5bfd-1536-42c2-ac1b-72b7101efeb7?events=recovery");
  expect(response?.status()).toBe(200);
  await expect(page).toHaveURL(/events=recovery/);
  await expect(page.getByText("worker-crash-after-effect")).toBeVisible();
});

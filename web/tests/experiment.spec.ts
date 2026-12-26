import { expect, test } from "@playwright/test";
import { DIRECT_ID, GAP_ID, CUT_ID } from "./fixture";

test("opens on the outcome: one charge against two, pass against fail", async ({ page }) => {
  await page.goto("/");
  const exp = page.locator(".exp");
  await expect(exp.locator(".exp-number")).toHaveText(["1", "2"]);
  await expect(exp.locator(".exp-pass")).toBeVisible();
  await expect(exp.locator(".exp-fail")).toBeVisible();
});

test("the outcome does not need JavaScript", async ({ browser, baseURL }) => {
  const context = await browser.newContext({ javaScriptEnabled: false, baseURL });
  const page = await context.newPage();
  await page.goto("/");
  await expect(page.locator(".exp-number")).toHaveText(["1", "2"]);
  await expect(page.locator(".exp-fail")).toBeVisible();
  await context.close();
});

test("steps through the crash from the keyboard", async ({ page }) => {
  await page.goto("/");
  const exp = page.locator(".exp");
  const back = exp.getByRole("button", { name: "Back" });
  await back.focus();
  for (let i = 0; i < 7; i++) await page.keyboard.press("Enter");

  await expect(exp.locator(".exp-number")).toHaveText(["0", "0"]);
  await expect(back).toBeDisabled();
  // The ending is not given away before it is reached, on screen or read out.
  await expect(exp.getByText("SIDE_EFFECT_SKIPPED")).toBeHidden();
  await expect(exp.locator(".exp-fail")).toBeHidden();

  const next = exp.getByRole("button", { name: "Next" });
  for (let i = 0; i < 4; i++) await next.click();
  await expect(exp.getByRole("status")).toContainText("The task is attempted again");
  await expect(exp.locator(".exp-number")).toHaveText(["1", "1"]);
  await next.click();
  await expect(exp.locator(".exp-number")).toHaveText(["1", "2"]);
  await expect(exp.getByText("SIDE_EFFECT_SKIPPED")).toBeVisible();
});

test("plays from the start to the verdict and stops", async ({ page }) => {
  await page.goto("/");
  const exp = page.locator(".exp");
  await exp.getByRole("button", { name: "Replay the crash" }).click();
  await expect(exp.locator(".exp-number")).toHaveText(["0", "0"]);
  await expect(exp.getByRole("button", { name: "Pause" })).toBeVisible();
  await expect(exp.locator(".exp-fail")).toBeVisible({ timeout: 15_000 });
  await expect(exp.getByRole("button", { name: "Replay the crash" })).toBeVisible();
});

test("the unprotected run is not presented as a clean recovery", async ({ page }) => {
  await page.goto(`/runs/${DIRECT_ID}`);
  await expect(page.getByText("This run finished, and performed an effect it had already performed")).toBeVisible();
  await expect(page.getByRole("row", { name: /external-charge charge 2 none/ })).toBeVisible();
});

test("a journal with a real gap says so, whatever the filter", async ({ page }) => {
  for (const query of ["", "?events=recovery"]) {
    await page.goto(`/runs/${GAP_ID}${query}`);
    await expect(page.getByText("This journal has a gap")).toBeVisible();
    await expect(page.getByText("Sequence number 3 should exist and does not.")).toBeVisible();
    await expect(page.getByText(/sequence numbers are present/)).toHaveCount(0);
  }
});

test("a journal that lost its end does not count as complete", async ({ page }) => {
  await page.goto(`/runs/${CUT_ID}`);
  await expect(page.getByText("Sequence number 12 should exist and does not.")).toBeVisible();
  await expect(page.getByText(/sequence numbers are present/)).toHaveCount(0);
});

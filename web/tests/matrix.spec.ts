import { expect, test } from "@playwright/test";
import { GUARDED_ID } from "./fixture";

test("shows each recorded verdict in the cell it belongs to", async ({ page }) => {
  await page.goto("/");
  const matrix = page.getByRole("table", { name: /survived a disturbance/ });
  await expect(matrix.getByRole("columnheader")).toHaveCount(6);
  await expect(matrix.getByRole("row", { name: /^charge/ })).toHaveText([
    /pass.*pass.*FAIL.*FAIL.*FAIL/,
    /pass.*pass.*hazard.*pass.*pass/,
    /pass.*pass.*pass.*pass.*pass/,
  ]);
  await expect(matrix.getByRole("row", { name: /^import/ }).first()).toContainText("no such point");
});

test("says the same in sentences, with its limits", async ({ page }) => {
  await page.goto("/");
  const words = page.locator(".cpm-words");
  await expect(words).toContainText(
    "charge broke an invariant, every time it was repeated, at “effect, no record”, “done, no ack” and “delivered twice”.",
  );
  await expect(words).toContainText("Every invariant held at every crash point.");
  await expect(words).toContainText("1 of 9 pairs tried, all passed.");
  await page.getByText("What exploring did not look at").click();
  await expect(page.getByText("anything, because this is synthetic")).toBeVisible();
});

test("the whole matrix is on screen on a phone", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto("/");
  for (const cell of await page.locator(".cpm th, .cpm td").all()) {
    const fits = await cell.evaluate(
      (el) => el.scrollWidth <= el.clientWidth && el.getBoundingClientRect().right <= innerWidth,
    );
    expect(fits, (await cell.textContent()) ?? "").toBe(true);
  }
});

test("a retired run id leads to the run that shows the same thing", async ({ page }) => {
  await page.goto("/runs/96ea5bfd-1536-42c2-ac1b-72b7101efeb7?events=recovery");
  await expect(page).toHaveURL(new RegExp(`/runs/${GUARDED_ID}\\?events=recovery$`));
});

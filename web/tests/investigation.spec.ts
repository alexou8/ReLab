import { readFileSync } from "node:fs";
import { expect, test, type Page } from "@playwright/test";
import { EXPLORED, GUARDED_ID, SCENARIO_NAME, SCENARIO_YAML } from "./fixture";

const CELL = "/?cell=effectful-unprotected/charge/1/before-ack#failure";
const panel = (page: Page) => page.locator(".inv");

test("a failing cell opens its run from the keyboard, and has an address", async ({ page }) => {
  await page.goto("/");
  await expect(panel(page)).toHaveCount(0);
  const cell = page.getByRole("link", { name: /^FAIL.*charge, done, no ack, in effectful-unprotected/ });
  await cell.focus();
  await page.keyboard.press("Enter");

  const heading = page.getByRole("heading", { name: /charge, “done, no ack”, in effectful-unprotected/ });
  await expect(heading).toBeFocused();
  await expect(heading).toBeInViewport();
  await expect(page).toHaveURL(new RegExp(`${CELL.slice(2).replace("?", "\\?")}$`));
  await expect(cell).toHaveAttribute("aria-current", "true");

  await page.goBack();
  await expect(panel(page)).toHaveCount(0);
});

test("a linked failure shows its evidence without JavaScript", async ({ browser, baseURL }) => {
  const context = await browser.newContext({ javaScriptEnabled: false, baseURL });
  const page = await context.newPage();
  await page.goto(CELL);
  await expect(panel(page)).toContainText("happened 2 times (synthetic)");
  await expect(panel(page)).toContainText("It broke the same way in 2 of 2 repeats.");
  await expect(panel(page).getByRole("region", { name: "Scenario file" })).toHaveText(SCENARIO_YAML);

  // Every workflow under the same fault, counted by the provider.
  await expect(panel(page).locator(".inv-sides tbody tr")).toHaveText([
    /^effectful-unprotected.*2.*FAIL/,
    /^effectful(?!-).*1.*pass/,
    /^effectful-keyed.*1.*pass/,
  ]);
  await context.close();
});

test("the journal is the whole of it, beside a run that survived", async ({ page }) => {
  await page.goto(CELL);
  const [broken, protectedRun] = [0, 1].map((i) => page.locator(".inv-journal").nth(i));
  // Eleven events and two charges, against twelve events and one.
  await expect(broken!.getByRole("listitem")).toHaveCount(13);
  await expect(protectedRun!.getByRole("listitem")).toHaveCount(13);
  await expect(broken!.getByText("charge 2")).toBeVisible();
  await expect(protectedRun!.getByText("SIDE_EFFECT_SKIPPED")).toBeVisible();
  await expect(protectedRun!.getByText("charge 2")).toHaveCount(0);

  await panel(page).getByRole("link", { name: "Open the run of effectful-unprotected" }).click();
  await expect(page).toHaveURL(new RegExp(`/runs/${EXPLORED.unprotected}$`));
  await expect(page.getByText("All 11 sequence numbers are present.")).toBeVisible();
  // It can be opened, and is not listed among the runs of the recording.
  await page.goto("/runs");
  await expect(page.locator(`a[href$="${EXPLORED.unprotected}"]`)).toHaveCount(0);
});

test("the scenario can be copied and downloaded", async ({ page, context }) => {
  await context.grantPermissions(["clipboard-read", "clipboard-write"]);
  await page.goto(CELL);
  await page.getByRole("button", { name: "Copy scenario" }).click();
  await expect(panel(page).getByRole("status")).toHaveText("Copied.");
  const copied = await page.evaluate(() => navigator.clipboard.readText());
  // Windows puts its own line ends on the clipboard.
  expect(copied.replaceAll("\r\n", "\n")).toBe(SCENARIO_YAML);

  const waiting = page.waitForEvent("download");
  await page.getByRole("link", { name: "Download scenario" }).click();
  const download = await waiting;
  expect(download.suggestedFilename()).toBe(SCENARIO_NAME);
  expect(readFileSync(await download.path(), "utf8")).toBe(SCENARIO_YAML);
});

test("a hazard is compared with the workflow that closes it", async ({ page }) => {
  await page.goto("/?cell=effectful/charge/1/before-record/external-charge#failure");
  await expect(panel(page)).toContainText("there is none for this cell");
  const address = page.url();
  await expect(panel(page).getByRole("button", { name: "Copy scenario" })).toHaveCount(0);

  // Links from before the address named the effect still lead to it.
  await page.goto("/?cell=effectful/charge/1/before-record#failure");
  await expect(panel(page)).toContainText("there is none for this cell");
  await expect(page.locator(`.cpm a[aria-current]`)).toHaveAttribute("href", new URL(address).pathname + new URL(address).search + "#failure");
});

test("what to do about a failure comes before its journals", async ({ page }) => {
  for (const width of [1280, 390]) {
    await page.setViewportSize({ width, height: 844 });
    await page.goto(CELL);
    const copy = page.getByRole("button", { name: "Copy scenario" });
    await expect(copy, `at ${width}`).toBeInViewport({ ratio: 1 });
    const top = async (selector: string) => (await page.locator(selector).first().boundingBox())!.y;
    expect(await top(".inv-actions")).toBeGreaterThan(await top(".inv-lead"));
    expect(await top(".inv-actions")).toBeLessThan(await top(".inv-journal"));
  }
});

test("nothing is drawn over the page", async ({ page }) => {
  for (const width of [1280, 390]) {
    await page.setViewportSize({ width, height: 844 });
    for (const path of ["/", CELL, `/runs/${GUARDED_ID}`]) {
      await page.goto(path);
      await expect(page.locator(".statusline")).toBeVisible();
      const over = await page.locator("body *").evaluateAll((all) =>
        all
          .filter((el) => ["fixed", "sticky"].includes(getComputedStyle(el).position))
          .map((el) => el.outerHTML.slice(0, 80)),
      );
      expect(over, `${path} at ${width}`).toEqual([]);
    }
  }
});

test("on a phone the evidence is large enough to read", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  for (const path of ["/", CELL, `/runs/${GUARDED_ID}`, "/runs"]) {
    await page.goto(path);
    const small = await page.locator("main *").evaluateAll((all) =>
      all
        .filter((el) => [...el.childNodes].some((n) => n.nodeType === Node.TEXT_NODE && n.textContent!.trim()))
        .filter((el) => parseFloat(getComputedStyle(el).fontSize) < 13)
        .map((el) => `${getComputedStyle(el).fontSize} ${el.outerHTML.slice(0, 80)}`),
    );
    expect(small, path).toEqual([]);
  }
});

test("only a cell with a recorded run is a link", async ({ page }) => {
  await page.goto("/");
  await expect(page.locator(".cpm a")).toHaveCount(2);
  for (const id of ["effectful-unprotected/charge/1/duplicate", "effectful/charge/1/before-ack", "nothing", ""]) {
    await page.goto(`/?cell=${id}#failure`);
    await expect(panel(page)).toHaveCount(0);
    await expect(page.getByText("This recording has nothing to open for that link.")).toBeVisible();
  }
});

test("the first link leads to the recorded failure", async ({ page }) => {
  await page.goto("/");
  await page.getByRole("link", { name: "Open a recorded failure" }).click();
  await expect(panel(page)).toContainText("effectful-unprotected");
});

test("on a phone the outcome comes first, the navigation is one row, and a failure fits", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto("/");
  for (const number of await page.locator(".exp-number").all()) await expect(number).toBeInViewport({ ratio: 1 });
  const tops = await page.locator("nav.tabs a").evaluateAll((links) => links.map((a) => a.getBoundingClientRect().top));
  expect(new Set(tops).size).toBe(1);

  await page.goto(CELL);
  const wide = await page.locator(".inv *:not(pre)").evaluateAll((all) =>
    all.filter((el) => el.getBoundingClientRect().right > innerWidth).map((el) => el.outerHTML.slice(0, 80)),
  );
  expect(wide).toEqual([]);
  expect(await page.evaluate(() => document.documentElement.scrollWidth - innerWidth)).toBeLessThanOrEqual(0);
});

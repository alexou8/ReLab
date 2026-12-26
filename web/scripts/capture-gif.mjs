/**
 * Records the README's GIF from the real dashboard.
 *
 *   npm --prefix web run capture
 *
 * It builds the dashboard, serves the committed recording, holds the finished
 * comparison, presses "Replay the crash" in Chromium and writes what the browser
 * showed, at the speed it showed it, to docs/media/same-crash-two-outcomes.gif. The first time, it also swaps
 * the placeholder in README.md for the image.
 *
 * Needs ffmpeg on PATH and `npx playwright install chromium`. To try it on a
 * private recording without touching the repository:
 *
 *   RELAB_SNAPSHOT_FILE=/tmp/snapshot.json OUT=/tmp/demo.gif npm --prefix web run capture
 */

import { execFileSync, spawn } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "@playwright/test";

const web = path.join(path.dirname(fileURLToPath(import.meta.url)), "..");
const repo = path.join(web, "..");
const PORT = Number(process.env.PORT ?? 3204);
const COMMITTED = path.join(repo, "docs", "media", "same-crash-two-outcomes.gif");
const out = process.env.OUT ? path.resolve(process.env.OUT) : COMMITTED;
const MAX_BYTES = 4 * 1024 * 1024;

if (out === COMMITTED && process.env.RELAB_SNAPSHOT_FILE) {
  console.error("the README's GIF is made from the committed recording; unset RELAB_SNAPSHOT_FILE or set OUT");
  process.exit(1);
}

const next = path.join(web, "node_modules", "next", "dist", "bin", "next");
const env = { ...process.env, RELAB_API_URL: "" };
execFileSync(process.execPath, [next, "build"], { cwd: web, env, stdio: "inherit" });

const frames = mkdtempSync(path.join(tmpdir(), "relab-gif-"));
const server = spawn(process.execPath, [next, "start", "-p", String(PORT)], { cwd: web, env, stdio: "ignore" });
let browser;
try {
  const url = `http://127.0.0.1:${PORT}/`;
  await ready(url);
  browser = await chromium.launch();
  const page = await browser.newPage({ viewport: { width: 832, height: 1000 }, colorScheme: "light" });
  await page.goto(url, { waitUntil: "networkidle" });

  const experiment = page.locator(".exp");
  if ((await experiment.count()) === 0) {
    throw new Error("this recording does not contain the two-outcome experiment; record a new one first");
  }
  await page.addStyleTag({ content: ".exp button { outline: none }" });
  await experiment.scrollIntoViewIfNeeded();
  const clip = await page.evaluate(() => {
    const box = document.querySelector(".exp").getBoundingClientRect();
    return { x: box.x + scrollX, y: box.y + scrollY, width: box.width, height: box.height };
  });

  // The page opens on the finished comparison, and so does the GIF: its first
  // frame is all that some readers see.
  const OPEN_S = 2;
  const opening = path.join(frames, "opening.png");
  await page.screenshot({ path: opening, clip, fullPage: true });

  await page.getByRole("button", { name: "Replay the crash" }).click();
  const shots = [];
  for (let reached = 0; ; ) {
    const at = performance.now();
    const file = path.join(frames, `${String(shots.length).padStart(4, "0")}.png`);
    await page.screenshot({ path: file, clip, fullPage: true });
    shots.push({ file, at });
    const playing = await page.getByRole("button", { name: "Pause" }).count();
    if (!playing && ++reached === 2) break;
  }

  // Each frame lasts until the next was taken; the outcome is held to be read.
  const HOLD_S = 3;
  const lasting = (file, seconds) =>
    `file '${file.replaceAll("\\", "/")}'\nduration ${seconds.toFixed(3)}`;
  const list = [
    lasting(opening, OPEN_S),
    ...shots.map(({ file, at }, i) =>
      lasting(file, i + 1 < shots.length ? (shots[i + 1].at - at) / 1000 : 0.1),
    ),
  ];
  const listFile = path.join(frames, "frames.txt");
  writeFileSync(listFile, list.join("\n"));

  mkdirSync(path.dirname(out), { recursive: true });
  execFileSync("ffmpeg", [
    "-y", "-loglevel", "error", "-f", "concat", "-safe", "0", "-i", listFile,
    "-vf", `fps=10,tpad=stop_mode=clone:stop_duration=${HOLD_S},split[a][b];[a]palettegen=max_colors=64:stats_mode=full[p];[b][p]paletteuse=dither=none:diff_mode=rectangle`,
    "-loop", "0", out,
  ], { stdio: "inherit" });

  const { size } = statSync(out);
  if (size > MAX_BYTES) throw new Error(`${out} is ${size} bytes, over the 4 MB limit`);
  const played = (shots.at(-1).at - shots[0].at) / 1000 + OPEN_S + HOLD_S;
  console.log(`wrote ${out}: ${(size / 1024).toFixed(0)} KB, ${played.toFixed(1)} s, ${Math.round(clip.width)}x${Math.round(clip.height)}`);

  if (out === COMMITTED) {
    const readme = path.join(repo, "README.md");
    const text = readFileSync(readme, "utf8");
    // The placeholder is a comment holding the image, so uncommenting it is all
    // there is to do.
    const shown = text.replace(/<!-- gif: see web\/scripts\/capture-gif\.mjs\r?\n([\s\S]*?)-->\r?\n/, "$1");
    if (shown !== text) {
      writeFileSync(readme, shown);
      console.log("README.md now shows it");
    }
  }
} finally {
  await browser?.close();
  server.kill();
  if (existsSync(frames)) rmSync(frames, { recursive: true, force: true });
}

async function ready(url) {
  for (let i = 0; i < 100; i++) {
    try {
      if ((await fetch(url)).ok) return;
    } catch {
      // Not listening yet.
    }
    await new Promise((resolve) => setTimeout(resolve, 200));
  }
  throw new Error(`the dashboard did not start on ${url}`);
}

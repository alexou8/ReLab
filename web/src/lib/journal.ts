/**
 * Reading a whole journal through a paged API.
 *
 * Every page in the dashboard reasons about a whole run: the verdict counts
 * suppressed effects and abandoned tasks, and a partial journal would produce a
 * confident wrong answer rather than an obviously missing one. So this returns
 * everything or throws. It has no third outcome, and in particular no reply it
 * reads as "that must have been the end" without the API having said so.
 */

import type { RunEvent } from "./api";
import { ApiError } from "./errors";

/** One reply, as it arrived: nothing about it has been checked yet. */
export interface JournalPage {
  events?: unknown;
  has_more?: unknown;
}

/**
 * A ceiling on how much of a journal one page will assemble. A run this long is
 * not something to render in a browser, and looping until memory ran out would
 * be a worse failure than refusing.
 */
export const MAX_EVENTS = 20_000;

export async function readJournal(
  path: string,
  fetchPage: (afterSeq: number) => Promise<JournalPage>,
  maxEvents = MAX_EVENTS,
): Promise<RunEvent[]> {
  const unreadable = (message: string) =>
    new ApiError(message, path, false, true);

  const events: RunEvent[] = [];
  let after = 0;
  for (;;) {
    const page = await fetchPage(after);
    if (!Array.isArray(page.events)) {
      throw unreadable("the API returned a journal page with no list of events");
    }
    if (typeof page.has_more !== "boolean") {
      throw unreadable(
        "the API did not say whether the journal continues, so this may not be all of it",
      );
    }
    for (const event of page.events as RunEvent[]) {
      // Also what stops a cursor that does not advance from looping forever.
      if (typeof event?.Seq !== "number" || event.Seq <= after) {
        throw unreadable(
          "the API returned a page that does not advance the journal cursor",
        );
      }
      after = event.Seq;
      events.push(event);
    }
    if (!page.has_more) return events;
    if (page.events.length === 0) {
      throw unreadable(
        "the API returned an empty page and said the journal continues",
      );
    }
    if (events.length > maxEvents) {
      throw new ApiError(
        `this run has more than ${maxEvents} events, which this dashboard will not load in one page`,
        path,
      );
    }
  }
}

/**
 * Sequence numbers missing from a journal, at most a hundred. ReLab allocates
 * them gaplessly from 1, so anything returned here is lost history, and it has to
 * be computed over the whole journal: a filtered view is full of jumps that mean
 * nothing.
 *
 * last is the run's own count of its events, once it has ended. Without it a
 * journal that lost its end looks whole, because no later event shows the gap.
 */
export function missingSeqs(events: RunEvent[], last = 0): number[] {
  const missing: number[] = [];
  let expected = 1;
  for (const { Seq } of events) {
    for (; expected < Seq && missing.length < 100; expected++) {
      missing.push(expected);
    }
    expected = Seq + 1;
  }
  for (; expected <= last && missing.length < 100; expected++) {
    missing.push(expected);
  }
  return missing;
}

/**
 * Reads a run, and its journal only once the run has been read.
 *
 * A run that had ended by then has nothing more to write, so its journal is
 * complete and anything missing from it is lost. Read side by side, the journal
 * could be the older of the two, and the run's last events would be reported
 * missing while they were being written.
 */
export async function runThenJournal<Run, Journal>(
  run: () => Promise<Run>,
  journal: () => Promise<Journal>,
): Promise<[Run, Journal]> {
  const read = await run();
  return [read, await journal()];
}

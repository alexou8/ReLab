import { expect, test } from "@playwright/test";
import type { RunEvent, RunStatus, Task } from "../src/lib/api";
import { evidenceOf } from "../src/lib/events";
import { buildExperiment, pairOf } from "../src/lib/experiment";
import { type JournalPage, missingSeqs, readJournal, runThenJournal } from "../src/lib/journal";
import { describe as inWords, findCase, readExplorations } from "../src/lib/exploration";
import { invitationFor } from "../src/lib/invitation";
import { readTasks, type TaskPage } from "../src/lib/tasks";
import { direct, exploration, fixtureExplorations, guarded, pointAt } from "./fixture";

const events = (...seqs: number[]): RunEvent[] =>
  seqs.map((Seq) => ({
    Seq,
    Type: "TASK_STARTED",
    TaskName: "a",
    WorkerID: null,
    Payload: {},
    OccurredAt: "2026-01-01T00:00:00Z",
  }));

/** Serves pages in order and records the cursor each was asked for. */
function pages(...replies: JournalPage[]) {
  const cursors: number[] = [];
  return {
    cursors,
    fetch: async (after: number) => {
      cursors.push(after);
      const reply = replies[cursors.length - 1];
      if (!reply) throw new Error("asked for more pages than exist");
      return reply;
    },
  };
}

test.describe("reading a whole journal", () => {
  test("follows has_more to the end", async () => {
    const api = pages(
      { events: events(1, 2), has_more: true },
      { events: events(3), has_more: false },
    );
    const all = await readJournal("/events", api.fetch);
    expect(all.map((e) => e.Seq)).toEqual([1, 2, 3]);
    expect(api.cursors).toEqual([0, 2]);
  });

  test("an empty run is empty, not an error", async () => {
    expect(await readJournal("/events", pages({ events: [], has_more: false }).fetch)).toEqual([]);
  });

  // Each of these used to return what had arrived so far, or could have. The
  // page would then have computed a recovery verdict from part of a run.
  const refused: [string, JournalPage[], RegExp][] = [
    [
      "an empty page that says there is more",
      [{ events: events(1), has_more: true }, { events: [], has_more: true }],
      /empty page/,
    ],
    ["a reply with no has_more", [{ events: events(1) }], /did not say whether/],
    ["a has_more that is not a boolean", [{ events: events(1), has_more: "no" }], /did not say whether/],
    [
      "a cursor that does not advance",
      [{ events: events(1, 2), has_more: true }, { events: events(1, 2), has_more: true }],
      /does not advance/,
    ],
    ["events out of order", [{ events: events(2, 1), has_more: false }], /does not advance/],
    ["a reply with no events", [{ has_more: false }], /no list of events/],
  ];
  for (const [name, replies, message] of refused) {
    test(`refuses ${name}`, async () => {
      await expect(readJournal("/events", pages(...replies).fetch)).rejects.toThrow(message);
    });
  }

  test("refuses a journal too long to hold", async () => {
    const api = pages({ events: events(1, 2, 3), has_more: true });
    await expect(readJournal("/events", api.fetch, 2)).rejects.toThrow(/more than 2 events/);
  });

  test("finds sequence numbers that are missing", () => {
    expect(missingSeqs(events(1, 2, 3))).toEqual([]);
    expect(missingSeqs(events(1, 4, 5))).toEqual([2, 3]);
    expect(missingSeqs(events(2))).toEqual([1]);
    expect(missingSeqs(events(1, 2), 2)).toEqual([]);
    expect(missingSeqs(events(1, 2), 4)).toEqual([3, 4]);
  });

  test("a run that ends while its page loads has lost nothing", async () => {
    // The run's end is written while the first of the two answers is on its
    // way. Asked for together, the journal was read before it and the run after.
    let written = 2;
    const [run, journal] = await runThenJournal(
      async () => {
        await Promise.resolve();
        written = 3;
        return { EventSeq: written };
      },
      async () => events(...[1, 2, 3].slice(0, written)),
    );
    expect(missingSeqs(journal, run.EventSeq)).toEqual([]);
  });
});

test.describe("the two-outcome experiment", () => {
  test("is assembled from recorded facts", () => {
    const built = buildExperiment(guarded(), direct());
    expect(built?.lanes.map((l) => l.charges)).toEqual([1, 2]);
    expect(built?.lanes.map((l) => l.duplicates)).toEqual([0, 1]);
    const retry = built?.steps.find((s) => s.title === "The retry reaches the charge");
    expect(retry?.marks.map((m) => [m.ref, m.what])).toEqual([
      ["#10", "SIDE_EFFECT_SKIPPED"],
      ["sink", "charge 2"],
    ]);
  });

  test("compares the two runs of one demo, and no others", () => {
    const run = (half: () => ReturnType<typeof guarded>, ID: string, CorrelationID: string, Status: RunStatus = "SUCCEEDED") =>
      ({ ...half().run, ID, CorrelationID, Status });
    const ids = (runs: ReturnType<typeof run>[]) => pairOf(runs)?.map((r) => r.ID) ?? null;
    // Newest first, as the API lists them. The last demo was interrupted between
    // its halves, and the one before lost its second.
    const history = [
      run(guarded, "g3", "demo-3"),
      run(direct, "d2", "demo-2", "CANCELLED"),
      run(guarded, "g2", "demo-2"),
      run(direct, "d1", "demo-1"),
      run(guarded, "g1", "demo-1"),
    ];
    expect(ids(history)).toEqual(["g1", "d1"]);
    expect(ids(history.slice(0, 4))).toBeNull();
    // Two runs that say nothing about where they come from are not a pair.
    expect(ids([run(direct, "d", ""), run(guarded, "g", "")])).toBeNull();
  });

  test("is not shown when either run is missing a piece of it", () => {
    for (const type of ["FAULT_INJECTED", "TASK_REQUEUED", "SIDE_EFFECT_SKIPPED", "RUN_SUCCEEDED"]) {
      const partial = guarded();
      partial.events = partial.events.filter((e) => e.Type !== type);
      expect(buildExperiment(partial, direct()), type).toBeNull();
    }
    const uncharged = direct();
    uncharged.effects.charges.length = 1;
    expect(buildExperiment(guarded(), uncharged)).toBeNull();
    expect(buildExperiment(guarded(), guarded())).toBeNull();
  });
});

test.describe("the crash-point matrix", () => {
  const PASS = ["pass", "pass", "pass", "pass", "pass"];

  test("nothing recorded is nothing shown", () => {
    for (const raw of [[], null, undefined, {}, "[]"]) expect(readExplorations(raw)).toEqual([]);
  });

  test("a file with one unreadable part is refused whole", () => {
    const damage: [string, (e: ReturnType<typeof exploration>) => void][] = [
      ["an unknown verdict", (e) => (e.points[0]!.verdict = "probably")],
      ["an unknown crash point", (e) => (e.points[0]!.points[0]!.kind = "somewhere")],
      ["no points", (e) => (e.points = [])],
      ["an unknown pair verdict", (e) => (e.pairs[0]!.verdict = "")],
      ["no provenance", (e) => delete (e as Partial<typeof e>).kill_method],
      ["no limits", (e) => delete (e as Partial<typeof e>).not_covered],
    ];
    for (const [name, harm] of damage) {
      const all = fixtureExplorations();
      harm(all[1]!);
      expect(readExplorations(all), name).toEqual([]);
    }
  });

  const at = (doc: ReturnType<typeof exploration>, task: string) =>
    readExplorations([doc])[0]!.rows.find((r) => r.task === task)!;

  test("a cell that covers two effects shows both", () => {
    const doc = exploration("w", PASS);
    doc.points.push({ points: [pointAt("charge", "before-record", "receipt")], verdict: "hazard" });
    const cells = at(doc, "charge").cells.map((cell) => cell.map((c) => c.verdict));
    expect(cells).toEqual([["pass"], ["pass"], ["pass", "hazard"], ["pass"], ["pass"]]);
    expect(at(doc, "charge").cells[2]!.map((c) => c.id)).toEqual([
      "w/charge/1/before-record/external-charge",
      "w/charge/1/before-record/receipt",
    ]);
    expect(inWords(readExplorations([doc])[0]!)[0]).toBe(
      "charge repeated an effect in the window no ledger can close, at “effect, no record” of receipt.",
    );
  });

  test("the same point twice is refused", () => {
    const doc = exploration("w", PASS);
    doc.points.push({ points: [pointAt("charge", "before-record")], verdict: "hazard" });
    expect(readExplorations([doc])).toEqual([]);
  });

  test("a failure is compared only with the same effect elsewhere", () => {
    // Every workflow loses its worker at the record of an effect, and the second
    // tried its two in the other order.
    const all = readExplorations(
      Object.entries({ a: ["charge", "receipt"], b: ["receipt", "charge"], c: ["receipt"] }).map(([name, effects]) => {
        const doc = exploration(name, ["pass", "pass", "", "pass", "pass"]);
        for (const effect of effects) {
          doc.points.push({ points: [pointAt("charge", "before-record", effect)], verdict: "hazard" });
        }
        return doc;
      }),
    );
    const found = findCase(all, "a/charge/1/before-record/charge")!;
    expect(found.oneOfSeveral).toBe(true);
    expect(found.elsewhere.map((e) => e.same.id)).toEqual(["b/charge/1/before-record/charge"]);
    // Without the effect, which of the two was meant cannot be known.
    expect(findCase(all, "a/charge/1/before-record")).toBeNull();
    expect(findCase(all, "c/charge/1/before-record")?.selected.effect).toBe("receipt");
  });

  test("what was not tried is said to be so", () => {
    const doc = exploration("w", ["pass", "pass", "not-run", "pass", "pass"]);
    doc.pairs = [];
    expect(inWords(readExplorations([doc])[0]!)).toEqual([
      "charge was not tried at “effect, no record”.",
      "0 of 9 pairs tried, so nothing is known about them.",
    ]);
  });
});

test.describe("the first link on the page", () => {
  const over = (Status: RunStatus, without: string[]) => {
    const { run, events: all } = guarded();
    const kept = all.filter((e) => !without.includes(e.Type));
    return invitationFor({
      failure: null,
      headline: { run: { ...run, Status }, evidence: evidenceOf(kept) },
    })?.label;
  };

  test("says failure or recovery only when the journal shows one", () => {
    expect(over("SUCCEEDED", [])).toBe("Open a recorded recovery");
    // A scenario was given, and nothing in the journal says it did anything.
    expect(over("SUCCEEDED", ["FAULT_INJECTED", "TASK_LEASE_EXPIRED"])).toBe("Inspect the latest run");
    expect(over("RUNNING", [])).toBe("Inspect the latest run");
    expect(over("FAILED", [])).toBe("Open a recorded failure");
    expect(invitationFor({ failure: null, headline: null })).toBeNull();
    const unread = { run: guarded().run, evidence: null };
    expect(invitationFor({ failure: null, headline: unread })?.label).toBe("Inspect the latest run");
  });
});

test.describe("reading all of a run's tasks", () => {
  const named = (...names: string[]) => names.map((Name) => ({ Name }) as Task);
  const taskPages = (...replies: TaskPage[]) => {
    const cursors: string[] = [];
    return {
      cursors,
      fetch: async (after: string) => {
        cursors.push(after);
        const reply = replies[cursors.length - 1];
        if (!reply) throw new Error("asked for more pages than exist");
        return reply;
      },
    };
  };

  test("follows has_more to the end, in the order the API gives", async () => {
    // "b" before "B" is how a database may collate and not how JavaScript does.
    const api = taskPages(
      { tasks: named("a", "b"), has_more: true },
      { tasks: named("B", "c"), has_more: false },
    );
    const { tasks, truncated } = await readTasks("/tasks", api.fetch);
    expect(tasks.map((t) => t.Name)).toEqual(["a", "b", "B", "c"]);
    expect(truncated).toBe(false);
    expect(api.cursors).toEqual(["", "b"]);
  });

  test("stops at the bound and says it did", async () => {
    const more = taskPages({ tasks: named("a", "b"), has_more: true });
    expect(await readTasks("/tasks", more.fetch, 2)).toMatchObject({ truncated: true });
    // Exactly the bound, and nothing after it, is a whole list.
    const whole = taskPages({ tasks: named("a", "b"), has_more: false });
    expect(await readTasks("/tasks", whole.fetch, 2)).toMatchObject({ truncated: false });
  });

  const refused: [string, TaskPage[], RegExp][] = [
    ["a reply with no tasks", [{ has_more: false }], /no list of tasks/],
    ["a reply with no has_more", [{ tasks: named("a") }], /did not say whether/],
    ["an empty page that says there is more", [{ tasks: [], has_more: true }], /empty page/],
    [
      "a cursor that does not advance",
      [{ tasks: named("a"), has_more: true }, { tasks: named("a"), has_more: true }],
      /does not advance/,
    ],
  ];
  for (const [name, replies, message] of refused) {
    test(`refuses ${name}`, async () => {
      await expect(readTasks("/tasks", taskPages(...replies).fetch)).rejects.toThrow(message);
    });
  }
});

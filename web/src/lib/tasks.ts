/**
 * Reading a run's tasks through a paged API.
 *
 * A table of tasks can be cut and still be worth reading, provided it says so.
 * So unlike readJournal, which every verdict depends on, a run past the bound is
 * returned with `truncated` set rather than refused. Nothing else may end the
 * list early: a reply that leaves it open whether there is more is an error.
 */

import type { Task } from "./api";
import { ApiError } from "./errors";

/** One reply, as it arrived: nothing about it has been checked yet. */
export interface TaskPage {
  tasks?: unknown;
  has_more?: unknown;
}

export interface TaskList {
  tasks: Task[];
  /** The run has more tasks than these. */
  truncated: boolean;
}

/** How many tasks one page will show. */
export const MAX_TASKS = 2_000;

export async function readTasks(
  path: string,
  fetchPage: (afterTask: string) => Promise<TaskPage>,
  maxTasks = MAX_TASKS,
): Promise<TaskList> {
  const unreadable = (message: string) =>
    new ApiError(message, path, false, true);

  const tasks: Task[] = [];
  // Names are unique in a run and the API orders by them, but in the database's
  // collation, which is not how JavaScript compares strings. So a cursor that
  // does not advance shows as a name seen before, not as a smaller one.
  const seen = new Set<string>();
  let after = "";
  for (;;) {
    const page = await fetchPage(after);
    if (!Array.isArray(page.tasks)) {
      throw unreadable("the API returned a page with no list of tasks");
    }
    if (typeof page.has_more !== "boolean") {
      throw unreadable(
        "the API did not say whether the run has more tasks, so these may not be all of them",
      );
    }
    for (const task of page.tasks as Task[]) {
      if (typeof task?.Name !== "string" || seen.has(task.Name)) {
        throw unreadable(
          "the API returned a page that does not advance the task cursor",
        );
      }
      after = task.Name;
      seen.add(after);
      tasks.push(task);
    }
    if (!page.has_more) return { tasks, truncated: false };
    if (page.tasks.length === 0) {
      throw unreadable(
        "the API returned an empty page and said the run has more tasks",
      );
    }
    if (tasks.length >= maxTasks) return { tasks, truncated: true };
  }
}

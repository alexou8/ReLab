import Link from "next/link";
import { fetchRuns, fetchStats, mode, type Run } from "@/lib/api";
import { duration, short, time } from "@/lib/format";
import { ErrorState } from "../error-state";
import { Status } from "../status";

export const dynamic = "force-dynamic";

/** How many runs the page lists. */
const LISTED = 100;

export default async function Runs({
  searchParams,
}: {
  searchParams: Promise<{
    status?: string | string[];
    workflow?: string | string[];
  }>;
}) {
  const params = await searchParams;
  const status = first(params.status);
  const workflow = first(params.workflow);

  // The API filters, so a match older than the newest hundred is still found.
  // The unfiltered list is read as well, for the workflows to filter by.
  let data;
  try {
    const newest = fetchRuns(LISTED);
    const [runs, shown, stats] = await Promise.all([
      newest,
      status || workflow ? fetchRuns(LISTED, { status, workflow }) : newest,
      fetchStats(),
    ]);
    data = { runs, shown, stats };
  } catch (error) {
    return <ErrorState error={error} />;
  }

  const { runs, shown, stats } = data;

  if (runs.length === 0) {
    return (
      <>
        <h2>Runs</h2>
        <p className="empty">
          No runs recorded. Start one with{" "}
          <code>relab run examples/data-pipeline.yaml</code>, or a failing one
          with{" "}
          <code>
            relab test examples/data-pipeline.yaml --scenario
            examples/scenarios/worker-crash.yaml
          </code>
          .
        </p>
      </>
    );
  }

  // Live, the API counts every run it has. A recording's counts are of the
  // database it was made from, so its own runs are counted instead.
  const statuses =
    mode() === "demo"
      ? tally(runs.map((r) => r.Status))
      : new Map(Object.entries(stats.runs_by_status));
  const total = Math.max(sum(statuses), runs.length);

  // The API does not say when it cut a list. It did if it returned as many as
  // the unfiltered list got, and that one was cut.
  const cut = total > runs.length && shown.length >= runs.length;
  const matching = workflow
    ? null
    : status
      ? Math.max(statuses.get(status) ?? 0, shown.length)
      : total;
  const coverage =
    matching === null
      ? cut
        ? `The newest ${shown.length} runs that match. There may be older ones.`
        : `${plural(shown.length)} ${shown.length === 1 ? "matches" : "match"}.`
      : shown.length < matching
        ? `The newest ${shown.length} of ${plural(matching, status)}.`
        : `All ${plural(matching, status)}.`;

  return (
    <>
      <h2>Runs</h2>
      <FilterBar
        runs={runs}
        statuses={statuses}
        total={total}
        status={status}
        workflow={workflow}
      />

      {shown.length === 0 ? (
        <p className="empty">
          No run matches that filter. <Link href="/runs">Clear it</Link> to see
          the newest runs.
        </p>
      ) : (
        <>
          <p className="detail note">{coverage}</p>
          <div className="table-scroll">
            <table>
              <caption className="sr-only">Runs, newest first.</caption>
              <thead>
                <tr>
                  <th scope="col">Status</th>
                  <th scope="col">Workflow</th>
                  <th scope="col">Run</th>
                  <th scope="col">Scenario</th>
                  <th scope="col" className="mono">
                    Seed
                  </th>
                  <th scope="col" className="mono">
                    Started
                  </th>
                  <th scope="col" className="mono">
                    Duration
                  </th>
                </tr>
              </thead>
              <tbody>
                {shown.map((run) => (
                  <tr key={run.ID}>
                    <td>
                      <Status value={run.Status} />
                    </td>
                    <th scope="row" className="row-name">
                      {run.WorkflowName}{" "}
                      <span className="detail">v{run.WorkflowVer}</span>
                    </th>
                    <td className="mono">
                      <Link href={`/runs/${run.ID}`}>{short(run.ID, 12)}</Link>
                    </td>
                    <td>{run.ScenarioName || <span className="detail">·</span>}</td>
                    <td className="mono">{run.Seed}</td>
                    <td className="mono">{time(run.CreatedAt)}</td>
                    <td className="mono">
                      {duration(run.CreatedAt, run.CompletedAt) ?? "running"}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </>
      )}
    </>
  );
}

/**
 * The filters are links carrying counts, so the reader can see how many runs
 * failed before deciding to look at them, and so a filtered list is a URL
 * someone can be sent. The two rows are counted over different runs, because the
 * API counts by status and not by workflow, so each says what it covers.
 */
function FilterBar({
  runs,
  statuses,
  total,
  status,
  workflow,
}: {
  runs: Run[];
  statuses: Map<string, number>;
  total: number;
  status?: string;
  workflow?: string;
}) {
  const workflows = tally(runs.map((r) => r.WorkflowName));

  return (
    <>
      <p className="detail note">Statuses, counted over all runs</p>
      <nav className="filters" aria-label="Filter runs by status">
        <Link
          href="/runs"
          className={!status && !workflow ? "filter filter-on" : "filter"}
          aria-current={!status && !workflow ? "true" : undefined}
        >
          All <span className="filter-count">{total}</span>
        </Link>
        {choices(statuses, status).map(([value, count]) => (
          <Link
            key={value}
            href={`/runs?status=${encodeURIComponent(value)}`}
            className={status === value ? "filter filter-on" : "filter"}
            aria-current={status === value ? "true" : undefined}
          >
            {value} <span className="filter-count">{count}</span>
          </Link>
        ))}
      </nav>
      {workflows.size > 1 || workflow ? (
        <>
          <p className="detail note">
            Workflows, counted{" "}
            {total > runs.length
              ? `in the newest ${runs.length} runs`
              : "over all runs"}
          </p>
          <nav className="filters" aria-label="Filter runs by workflow">
            {choices(workflows, workflow).map(([value, count]) => (
              <Link
                key={value}
                href={`/runs?workflow=${encodeURIComponent(value)}`}
                className={workflow === value ? "filter filter-on" : "filter"}
                aria-current={workflow === value ? "true" : undefined}
              >
                {value} <span className="filter-count">{count}</span>
              </Link>
            ))}
          </nav>
        </>
      ) : null}
    </>
  );
}

/** What can be filtered by, and what is being, even if nothing counted has it. */
function choices(
  counts: Map<string, number>,
  current?: string,
): [string, number][] {
  const all = new Map(counts);
  if (current && !all.has(current)) all.set(current, 0);
  return [...all].sort(([a], [b]) => a.localeCompare(b));
}

function tally(values: string[]): Map<string, number> {
  const counts = new Map<string, number>();
  for (const v of values) counts.set(v, (counts.get(v) ?? 0) + 1);
  return counts;
}

function sum(counts: Map<string, number>): number {
  return [...counts.values()].reduce((a, b) => a + b, 0);
}

function plural(count: number, status = ""): string {
  return `${count} ${status ? `${status} ` : ""}${count === 1 ? "run" : "runs"}`;
}

function first(value?: string | string[]): string | undefined {
  return Array.isArray(value) ? value[0] : value;
}

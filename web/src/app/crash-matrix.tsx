import Link from "next/link";
import { caseHref, describe, KINDS, type Case, type Exploration, type Verdict } from "@/lib/exploration";
import { HOW, openable } from "@/lib/investigation";
import { VerdictWord } from "./verdict-word";

/**
 * Task by crash point, one block of rows for each explored workflow.
 *
 * It is a real table at every width. The columns are short enough for a phone,
 * and a cell is a word before it is a colour. The same result in sentences
 * follows it, for anyone the table does not serve.
 */
export function CrashMatrix({
  explorations,
  opened,
  children,
}: {
  explorations: Exploration[];
  /** The cell shown in the panel below, if there is one. */
  opened: string | null;
  /** The panel for that cell. It goes right under the table it belongs to. */
  children?: React.ReactNode;
}) {
  const first = explorations[0]!;
  const hazards = explorations.some((e) => e.rows.some((r) => r.cells.includes("hazard")));
  return (
    <>
      <table className="cpm">
        <caption className="sr-only">
          Whether each task survived a disturbance at each crash point. The same
          results are written out below the table.
        </caption>
        <thead>
          <tr>
            <th scope="col">Task</th>
            {KINDS.map((kind) => (
              <th key={kind.id} scope="col">
                {kind.label}
              </th>
            ))}
          </tr>
        </thead>
        {explorations.map((e) => (
          <tbody key={e.workflow}>
            <tr>
              <th scope="rowgroup" colSpan={KINDS.length + 1} className="cpm-group">
                <span className="cpm-name">{e.workflow}</span>{" "}
                {HOW[e.workflow] ? <span className="cpm-how">{HOW[e.workflow]}</span> : null}
              </th>
            </tr>
            {e.rows.map((row) => (
              <tr key={`${row.task}#${row.attempt}`}>
                <th scope="row">
                  {row.task}
                  {e.rows.some((r) => r.attempt > 1) ? ` #${row.attempt}` : null}
                </th>
                {row.cells.map((verdict, i) => (
                  <td key={KINDS[i]!.id}>
                    <Cell
                      verdict={verdict}
                      behind={row.cases[i]!}
                      name={`${row.task}, ${KINDS[i]!.label}, in ${e.workflow}`}
                      opened={opened}
                    />
                  </td>
                ))}
              </tr>
            ))}
          </tbody>
        ))}
      </table>
      {children}

      <dl className="cpm-words">
        {explorations.map((e) => (
          <div key={e.workflow}>
            <dt>{e.workflow}</dt>
            <dd>
              {describe(e).join(" ")}{" "}
              <span className="cpm-cost">
                {e.runs} runs in {e.seconds.toFixed(0)}s.
              </span>
            </dd>
          </div>
        ))}
      </dl>

      <p className="note">
        {hazards ? (
          <>
            A <b>hazard</b> is expected of at-least-once delivery. The worker
            died after the charge and before anything recorded it, so the retry
            charged again. Only the provider can recognise that repeat, by an
            idempotency key.{" "}
          </>
        ) : null}
        Recorded by <code>relab {first.version}</code> on{" "}
        <time dateTime={first.recordedAt}>{first.recordedAt.slice(0, 10)}</time>,
        crashes delivered by <code>{first.killMethod}</code>. This is evidence
        about the runs that were made, not proof.
      </p>
      <details className="cpm-limits">
        <summary>What exploring did not look at</summary>
        <ul>
          {first.notCovered.map((line) => (
            <li key={line}>{line}</li>
          ))}
        </ul>
      </details>
    </>
  );
}

function Cell({
  verdict,
  behind,
  name,
  opened,
}: {
  verdict: Verdict | null;
  behind: Case | null;
  name: string;
  opened: string | null;
}) {
  if (!verdict) {
    return (
      <span className="cpm-none">
        <span aria-hidden="true">·</span>
        <span className="sr-only">no such point</span>
      </span>
    );
  }
  if (!openable(behind)) return <VerdictWord verdict={verdict} />;
  // A link and not a button: it has an address, and works before any script.
  return (
    <Link
      className="cpm-open"
      href={caseHref(behind.id)}
      aria-current={behind.id === opened ? "true" : undefined}
    >
      <VerdictWord verdict={verdict} />
      <span className="sr-only">: open {name}</span>
    </Link>
  );
}

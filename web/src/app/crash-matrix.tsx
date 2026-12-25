import { describe, KINDS, type Exploration, type Verdict } from "@/lib/exploration";

/** What sets each of the recorded example workflows apart. */
const HOW: Record<string, string> = {
  "effectful-unprotected": "charge called directly",
  effectful: "charge through TaskContext.Do",
  "effectful-keyed": "through Do, and the provider checks a key",
};

const TONE: Record<Verdict, [tone: string, glyph: string]> = {
  pass: ["ok", "+"],
  hazard: ["warn", "!"],
  unstable: ["bad", "x"],
  fail: ["bad", "x"],
  error: ["idle", "·"],
  "not-reached": ["idle", "·"],
  "not-run": ["idle", "·"],
};

/**
 * Task by crash point, one block of rows for each explored workflow.
 *
 * It is a real table at every width. The columns are short enough for a phone,
 * and a cell is a word before it is a colour. The same result in sentences
 * follows it, for anyone the table does not serve.
 */
export function CrashMatrix({ explorations }: { explorations: Exploration[] }) {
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
                    <Cell verdict={verdict} />
                  </td>
                ))}
              </tr>
            ))}
          </tbody>
        ))}
      </table>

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

function Cell({ verdict }: { verdict: Verdict | null }) {
  if (!verdict) {
    return (
      <span className="cpm-none">
        <span aria-hidden="true">·</span>
        <span className="sr-only">no such point</span>
      </span>
    );
  }
  const [tone, glyph] = TONE[verdict];
  return (
    <span className={`cpm-cell cpm-${tone}`}>
      <span className="cpm-glyph" aria-hidden="true">
        {glyph}{" "}
      </span>
      {verdict === "fail" ? "FAIL" : verdict}
    </span>
  );
}

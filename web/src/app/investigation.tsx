import Link from "next/link";
import { KINDS, type Verdict } from "@/lib/exploration";
import { HOW, type Entry, type Investigation, type Side } from "@/lib/investigation";
import { VerdictWord } from "./verdict-word";
import { FocusWhenOpened, ScenarioActions } from "./scenario-actions";

/** What the fault did, said once and in the reader's terms. */
const WHAT_HAPPENED: Record<string, string> = {
  "after-claim": "The worker was killed after it claimed the task and before it started it.",
  "after-start": "The worker was killed as it started the task.",
  "before-record": "The worker was killed after the effect happened and before anything recorded it.",
  "before-ack": "The worker was killed after it finished the work and before it could say so.",
  duplicate: "The finished task was handed over a second time.",
};

/**
 * One failing cell, opened: what broke, the same fault in the other workflows,
 * the journals side by side, and the scenario that reproduces it.
 *
 * It is rendered on the server from the address, so it can be linked to, works
 * without JavaScript, and costs nothing until a cell is opened.
 */
export function InvestigationPanel({ found }: { found: Investigation }) {
  const { selected, task, attempt, effect, sides, survivor } = found;
  const own = sides[0];
  const { failure } = selected;
  const point = KINDS.find((k) => k.id === selected.kind)!.label;
  return (
    <section className="inv" aria-labelledby="failure">
      <div className="inv-head">
        <h3 id="failure" tabIndex={-1}>
          {task}
          {attempt > 1 ? ` (attempt ${attempt})` : null}, “{point}”{effect ? ` of ${effect}` : null}, in {own.workflow}
        </h3>
        <Link href="/#explore" className="inv-close">
          Back to the matrix
        </Link>
      </div>
      <FocusWhenOpened id="failure" opened={selected.id} />

      <p className="inv-lead">
        {WHAT_HAPPENED[selected.kind]}{" "}
        {selected.violations.map((v) => (
          <span key={v} className="mono">
            {v}.{" "}
          </span>
        ))}
        {failure && failure.repeats > 0
          ? `It broke the same way in ${failure.reproduced} of ${failure.repeats} repeats.`
          : null}
      </p>
      {failure ? <ScenarioActions name={nameOf(failure.path)} yaml={failure.yaml} /> : null}

      <h4>The same fault in each workflow</h4>
      <table className="inv-sides">
        <thead>
          <tr>
            <th scope="col">Workflow</th>
            <th scope="col">Charges received</th>
            <th scope="col">Verdict</th>
            <th scope="col">Run</th>
          </tr>
        </thead>
        <tbody>
          {sides.map((side) => (
            <tr key={side.workflow}>
              <th scope="row">
                {side.workflow}
                {HOW[side.workflow] ? <span className="cpm-how">{HOW[side.workflow]}</span> : null}
              </th>
              <td className={side.charges > 1 ? "inv-n inv-n-bad" : "inv-n"}>{side.charges}</td>
              <td>
                <VerdictWord verdict={side.verdict} />
              </td>
              <td>
                <Link href={`/runs/${side.run.ID}`} aria-label={`Open the run of ${side.workflow}`}>
                  Open
                </Link>
              </td>
            </tr>
          ))}
        </tbody>
      </table>

      <h4>What each run recorded</h4>
      <div className={survivor ? "inv-journals inv-two" : "inv-journals"}>
        <Journal side={own} task={task} />
        {survivor ? <Journal side={survivor} task={task} /> : null}
      </div>
      <p className="note">
        <code>#n</code> is an event of that run&rsquo;s journal, all of them, and{" "}
        <code>sink</code> is a charge the payment stand-in counted, placed by its time. Offsets
        are from each run&rsquo;s own start.
      </p>

      <h4>Reproduce it</h4>
      {failure ? (
        <Scenario path={failure.path} yaml={failure.yaml} command={failure.command} faults={failure.faults.length} />
      ) : (
        <p className="inv-lead">
          {selected.verdict === ("hazard" satisfies Verdict)
            ? "Exploring writes scenarios for failures. A hazard is what at-least-once delivery is expected to do here, so there is none for this cell. The same cell of effectful-unprotected has one."
            : "This recording has no scenario for it."}
        </p>
      )}
    </section>
  );
}

function Journal({ side, task }: { side: Side; task: string }) {
  return (
    <div className="inv-journal">
      <h5>
        {side.workflow} <VerdictWord verdict={side.verdict} />
      </h5>
      <ol>
        {side.journal.map((entry) => (
          <Line key={`${entry.ref} ${entry.what}`} entry={entry} aside={entry.task !== task} />
        ))}
      </ol>
    </div>
  );
}

function Line({ entry, aside }: { entry: Entry; aside: boolean }) {
  const tone = entry.tone === "plain" ? (aside ? "inv-aside" : "") : `inv-${entry.tone}`;
  return (
    <li className={tone || undefined}>
      <span className="inv-ref">{entry.ref}</span>
      <span className="inv-what">
        {entry.what} {entry.task && entry.ref !== "sink" ? <span className="inv-task">{entry.task}</span> : null}
      </span>
      <span className="inv-at">{entry.at}</span>
    </li>
  );
}

const nameOf = (path: string) => path.split(/[/\\]/).at(-1)!;

function Scenario({ path, yaml, command, faults }: { path: string; yaml: string; command: string; faults: number }) {
  return (
    <>
      <p className="inv-lead">
        {faults === 1
          ? "One fault is enough to break it. "
          : `Reduced to ${faults} faults, none of which can be left out. `}
        Save the file as <code className="wrap">{path.replaceAll("\\", "/")}</code> and run{" "}
        <code className="wrap">{command}</code>. It fails until the handler is fixed, and is a
        regression test after.
      </p>
      {/* Scrolls sideways on a phone, so the keyboard has to be able to reach it. */}
      <pre className="inv-yaml" tabIndex={0} role="region" aria-label="Scenario file">
        {yaml}
      </pre>
    </>
  );
}

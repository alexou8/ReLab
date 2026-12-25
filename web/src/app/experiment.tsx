"use client";

import Link from "next/link";
import { useEffect, useState } from "react";
import type { Experiment as Recorded, Mark } from "@/lib/experiment";

/** How long each step stays up while playing. Paced for reading, not to scale. */
const STEP_MS = 1300;

const LANES = [
  { name: "Protected", how: "via TaskContext.Do" },
  { name: "Unprotected", how: "called directly" },
] as const;

/**
 * The two recorded runs, side by side, step by step.
 *
 * It opens on the outcome rather than on step one: that is the thing worth
 * seeing in the first ten seconds, it is what a reader without JavaScript gets,
 * and it means nothing moves until someone asks for it. Steps not reached yet
 * keep their space, so playing never moves the page.
 */
export function Experiment({ recorded }: { recorded: Recorded }) {
  const { steps, lanes } = recorded;
  // The verdict is one step past the last recorded one.
  const end = steps.length + 1;
  const [at, setAt] = useState(end);
  const [playing, setPlaying] = useState(false);

  useEffect(() => {
    if (!playing) return;
    if (at >= end) {
      setPlaying(false);
      return;
    }
    const timer = setTimeout(() => setAt(at + 1), STEP_MS);
    return () => clearTimeout(timer);
  }, [playing, at, end]);

  const go = (next: number) => {
    setPlaying(false);
    setAt(Math.min(end, Math.max(1, next)));
  };
  const play = () => {
    if (at >= end) setAt(1);
    setPlaying(!playing);
  };

  const charges = at > steps.length ? [lanes[0].charges, lanes[1].charges] : steps[at - 1]!.charges;
  const title = at > steps.length ? "ReLab checks for duplicates" : steps[at - 1]!.title;

  return (
    <div className="exp" data-step={at}>
      <div className="exp-row exp-head">
        <p className="exp-title">Charges the payment provider received</p>
        <div className="exp-lanes">
          {LANES.map((lane, i) => (
            <div key={lane.name} className="exp-cell">
              <h3>{lane.name}</h3>
              <p className="exp-how">{lane.how}</p>
              <p className={charges[i]! > 1 ? "exp-number exp-number-bad" : "exp-number"}>
                {charges[i]}
              </p>
            </div>
          ))}
        </div>
      </div>

      <div className="exp-controls">
        <button type="button" className="exp-button exp-play" onClick={play}>
          {playing ? "Pause" : at >= end ? "Replay the crash" : "Play"}
        </button>
        <button type="button" className="exp-button" onClick={() => go(at - 1)} disabled={at <= 1}>
          Back
        </button>
        <button type="button" className="exp-button" onClick={() => go(at + 1)} disabled={at >= end}>
          Next
        </button>
        <p className="exp-where" role="status">
          <span className="exp-where-n">
            {at}/{end}
          </span>{" "}
          {title}
        </p>
      </div>

      <ol className="exp-steps">
        {steps.map((step, i) => (
          <li
            key={step.title}
            className={
              i + 1 === at ? "exp-row exp-step exp-now" : i + 1 > at ? "exp-row exp-step exp-later" : "exp-row exp-step"
            }
            aria-current={i + 1 === at ? "step" : undefined}
          >
            <p className="exp-title">
              <span>{step.title}</span>
            </p>
            <div className="exp-lanes">
              {step.marks.map((mark, lane) => (
                <MarkCell key={LANES[lane]!.name} lane={LANES[lane]!.name} mark={mark} />
              ))}
            </div>
          </li>
        ))}
        <li
          className={at === end ? "exp-row exp-step exp-verdict" : "exp-row exp-step exp-verdict exp-later"}
          aria-current={at === end ? "step" : undefined}
        >
          <p className="exp-title">
            <span>
              ReLab asserts <code>duplicate_effects: 0</code>
            </span>
          </p>
          <div className="exp-lanes">
            {lanes.map((lane, i) => (
              <div key={lane.runId} className="exp-cell">
                <span className="sr-only">{LANES[i]!.name}: </span>
                <span className={lane.duplicates === 0 ? "exp-pass" : "exp-fail"}>
                  {lane.duplicates === 0 ? "+ PASS" : "x FAIL"}
                </span>
                <span className="exp-note">
                  {lane.duplicates} {lane.duplicates === 1 ? "duplicate" : "duplicates"}
                </span>
                <Link className="exp-open" href={`/runs/${lane.runId}`}>
                  Open this run
                </Link>
              </div>
            ))}
          </div>
        </li>
      </ol>
    </div>
  );
}

function MarkCell({ lane, mark }: { lane: string; mark: Mark }) {
  return (
    <div className={`exp-cell exp-${mark.tone}`}>
      <span className="sr-only">{lane}: </span>
      <span className="exp-what">{mark.what}</span>
      <span className="exp-ref">
        {mark.ref} {mark.at}
      </span>
      {mark.note ? <span className="exp-note">{mark.note}</span> : null}
    </div>
  );
}

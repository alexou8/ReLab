/**
 * Where the first link on the page leads, and what it may call it.
 *
 * It says "failure" or "recovery" only over a run whose journal shows one. A
 * run that merely finished, or that was given a scenario whose fault never
 * fired, is the latest run and nothing more.
 */

import type { Run } from "./api";
import type { Evidence } from "./events";
import { caseHref, type Case } from "./exploration";

export interface Invitation {
  href: string;
  label: string;
}

export function invitationFor({
  failure,
  headline,
}: {
  failure: Case | null;
  headline: { run: Run; evidence: Evidence | null } | null;
}): Invitation | null {
  if (failure) return { href: caseHref(failure.id), label: "Open a recorded failure" };
  if (!headline) return null;
  const { run, evidence } = headline;
  const href = `/runs/${run.ID}`;
  const disrupted =
    evidence !== null &&
    (evidence.faultsInjected > 0 || evidence.workersLost > 0 || evidence.leaseExpiries > 0);
  if (run.Status === "FAILED") return { href, label: "Open a recorded failure" };
  if (run.Status === "SUCCEEDED" && disrupted) return { href, label: "Open a recorded recovery" };
  return { href, label: "Inspect the latest run" };
}

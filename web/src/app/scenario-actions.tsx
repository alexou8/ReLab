"use client";

import { useEffect, useState } from "react";

/** Copy and download, for the scenario that reproduces a failure. */
export function ScenarioActions({ name, yaml }: { name: string; yaml: string }) {
  const [said, setSaid] = useState("");

  const copy = async () => {
    try {
      await navigator.clipboard.writeText(yaml);
      setSaid("Copied.");
    } catch {
      // Refused by the browser, or served without TLS from another machine.
      setSaid("The browser did not allow it. Download the file, or select its text further down.");
    }
  };

  return (
    <div className="inv-actions">
      <button type="button" className="exp-button" onClick={copy}>
        Copy scenario
      </button>
      <a
        className="exp-button inv-download"
        href={`data:application/yaml;charset=utf-8,${encodeURIComponent(yaml)}`}
        download={name}
      >
        Download scenario
      </a>
      <span role="status">{said}</span>
    </div>
  );
}

/**
 * Moves focus to the heading of what was just opened. The browser does this for
 * a page load, and not when the router changes the page in place, which would
 * leave someone on a keyboard or a screen reader back at the matrix.
 */
export function FocusWhenOpened({ id, opened }: { id: string; opened: string }) {
  useEffect(() => {
    if (window.location.hash === `#${id}`) document.getElementById(id)?.focus();
  }, [id, opened]);
  return null;
}

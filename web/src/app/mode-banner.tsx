import { apiBase, mode } from "@/lib/api";
import { snapshot } from "@/lib/demo";

/**
 * States, once and at the top of every page, where the data below it came from.
 *
 * A dashboard showing recorded data without saying so is worse than one showing
 * nothing: a reader has no way to tell. So the recording announces itself, and
 * says when it was made and what made it.
 *
 * It is part of the page and not fixed to the window: a line that stays on
 * screen does so on top of what is being read.
 */
export function StatusLine() {
  if (mode() === "live") {
    return (
      <div className="statusline mode-live" role="status">
        <span className="mode-label">LIVE</span>
        <span>
          reading <code>{apiBase()}</code>
        </span>
        <span className="sep" aria-hidden="true">
          |
        </span>
        <span>every page reflects the database at load</span>
      </div>
    );
  }

  const { recorded_at, relab_version, kill_method, runs } = snapshot();
  return (
    <div className="statusline mode-demo" role="status">
      <span className="mode-label">RECORDING</span>
      <span>
        made <time dateTime={recorded_at}>{recorded_at.slice(0, 10)}</time> by relab {relab_version}
      </span>
      <span className="sep" aria-hidden="true">
        |
      </span>
      <span>
        {runs.length} real runs exported from real PostgreSQL by{" "}
        <code>scripts/record-demo.sh</code>, crashes delivered by{" "}
        {/* The first recordings predate the field, and were made on Linux. */}
        <code>{kill_method ?? "SIGKILL"}</code>
      </span>
    </div>
  );
}

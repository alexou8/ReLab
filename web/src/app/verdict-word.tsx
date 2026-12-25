import type { Verdict } from "@/lib/exploration";

const TONE: Record<Verdict, [tone: string, glyph: string]> = {
  pass: ["ok", "+"],
  hazard: ["warn", "!"],
  unstable: ["bad", "x"],
  fail: ["bad", "x"],
  error: ["idle", "·"],
  "not-reached": ["idle", "·"],
  "not-run": ["idle", "·"],
};

/** A verdict: a word first, then a glyph and a colour that say the same. */
export function VerdictWord({ verdict }: { verdict: Verdict }) {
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

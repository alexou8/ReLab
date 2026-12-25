#!/usr/bin/env bash
# Records the dashboard's demo snapshot by actually running the scenarios.
#
# The snapshot the deployed dashboard serves is a recording of real runs, not a
# fixture someone wrote by hand, and this script is how it is made. Running it
# again against the same PostgreSQL reproduces an equivalent recording, which is
# the only way the claim "this is what happened" stays checkable.
#
#   RELAB_DSN=postgres://... ./scripts/record-demo.sh
#
# It creates runs in the database it is pointed at. Point it at a scratch one.
#
# The recording served in public is made by .github/workflows/record-demo.yml,
# which runs this from a clean checkout on Linux. Run it by hand to look at the
# dashboard with data of your own:
#
#   RELAB_ALLOW_LOCAL=1 OUT=/tmp/snapshot.json RELAB_DSN=... ./scripts/record-demo.sh
#   RELAB_SNAPSHOT_FILE=/tmp/snapshot.json RELAB_EXPLORATIONS_FILE=/tmp/explorations.json \
#     RELAB_EXPLORED_RUNS_FILE=/tmp/explored-runs.json npm --prefix web run dev

set -euo pipefail
cd "$(dirname "$0")/.."

COMMITTED=web/src/demo/snapshot.json
OUT=${OUT:-$COMMITTED}
# What `relab explore` found, recorded beside the snapshot by the same build.
EXPLORATIONS=$(dirname "$OUT")/explorations.json
# The runs behind what it found, in the same shape as the snapshot.
EXPLORED=$(dirname "$OUT")/explored-runs.json

# A recording names the commit that made it. From a modified checkout that name
# is wrong, and nobody could reproduce the build from it.
if [ -z "${RELAB_ALLOW_LOCAL:-}" ] && [ -n "$(git status --porcelain)" ]; then
  echo "the checkout has uncommitted changes, so the recording could not name the build that made it" >&2
  echo "commit first, or set RELAB_ALLOW_LOCAL=1 and OUT=<somewhere else> for a private recording" >&2
  exit 1
fi
# Off Linux the crash is not a SIGKILL, and the public recording says it is.
if [ "$OUT" = "$COMMITTED" ] && { [ "$(uname -s)" != Linux ] || [ -n "${RELAB_ALLOW_LOCAL:-}" ]; }; then
  echo "$COMMITTED is only recorded from a clean checkout on Linux; set OUT to write elsewhere" >&2
  exit 1
fi

# The compressed timings the compose stack uses. Recovery in the recording then
# takes seconds rather than the 30s a production lease would, which is what
# makes the timeline readable on one screen. docs/reliability.md gives the
# production defaults and what they cost.
export RELAB_LEASE_DURATION=${RELAB_LEASE_DURATION:-2s}
export RELAB_LEASE_RENEW_INTERVAL=${RELAB_LEASE_RENEW_INTERVAL:-500ms}
export RELAB_HEARTBEAT_INTERVAL=${RELAB_HEARTBEAT_INTERVAL:-300ms}
export RELAB_REAPER_INTERVAL=${RELAB_REAPER_INTERVAL:-200ms}
export RELAB_LOG_LEVEL=${RELAB_LOG_LEVEL:-error}

relab="bin/relab$(go env GOEXE)"
go build -ldflags "-X main.version=$(git describe --tags --always --dirty)" -o "$relab" ./cmd/relab
"$relab" migrate

# Oldest first: the run list is newest first, so the headline scenario is
# recorded last and lands at the top.
echo "recording: clean baseline"
"$relab" run examples/data-pipeline.yaml >/dev/null

echo "recording: upstream never recovers, run dead-letters"
"$relab" run examples/data-pipeline.yaml \
  --scenario examples/scenarios/retry-exhaustion.yaml >/dev/null || true

echo "recording: duplicate delivery, effect suppressed"
"$relab" test examples/effectful.yaml \
  --scenario examples/scenarios/duplicate-delivery.yaml >/dev/null

echo "recording: worker killed mid-task, task recovered"
"$relab" test examples/data-pipeline.yaml \
  --scenario examples/scenarios/worker-crash.yaml >/dev/null

# Last, because it is the one the landing page opens with. The demo checks its
# own result: it fails unless the protected run was charged once and passed, and
# the unprotected one was charged twice and failed.
echo "recording: same crash, two outcomes"
"$relab" --json demo >/dev/null

mkdir -p "$(dirname "$OUT")"
"$relab" export --limit 10 \
  --note "Recorded by scripts/record-demo.sh against real PostgreSQL and real worker processes. The payment provider is a stand-in that counts charges; no money is involved." \
  > "$OUT.tmp"
mv "$OUT.tmp" "$OUT"
echo "wrote $OUT"

# After the export, which takes the newest runs and would otherwise take these.
# Each is held to the result it is there to show: a recording in which the
# unprotected charge survived, or a protected one did not, is not published.
explore() { # <expected exit code> <workflow>
  local code=0
  "$relab" --json explore "$2" --out "$failures" > "$EXPLORATIONS.one" || code=$?
  if [ "$code" != "$1" ]; then
    echo "exploring $2 exited $code, not $1" >&2
    cat "$EXPLORATIONS.one" >&2
    exit 1
  fi
  cat "$EXPLORATIONS.one" >> "$EXPLORATIONS.tmp"
}
failures=relab-failures
echo "[" > "$EXPLORATIONS.tmp"
echo "recording: every crash point, charge made directly"
explore 1 examples/effectful-unprotected.yaml
echo "," >> "$EXPLORATIONS.tmp"
echo "recording: every crash point, charge through the ledger"
explore 0 examples/effectful.yaml
echo "," >> "$EXPLORATIONS.tmp"
echo "recording: every crash point, charge the provider recognises"
explore 0 examples/effectful-keyed.yaml
echo "]" >> "$EXPLORATIONS.tmp"
rm -f "$EXPLORATIONS.one"
mv "$EXPLORATIONS.tmp" "$EXPLORATIONS"
echo "wrote $EXPLORATIONS"

# Word splitting is wanted: one argument for each id.
ids=$(node scripts/explored-runs.mjs "$EXPLORATIONS")
[ -n "$ids" ] || { echo "the explorations name no run to keep" >&2; exit 1; }
# shellcheck disable=SC2086
"$relab" export $ids \
  --note "The runs behind the crash-point matrix: each one that broke, and the other workflows under the same fault." \
  > "$EXPLORED.tmp"
mv "$EXPLORED.tmp" "$EXPLORED"
echo "wrote $EXPLORED"

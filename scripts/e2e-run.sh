#!/usr/bin/env bash
# End-to-end: bare run (one-shot) against a fake OpenAI-compatible model,
# on both backends. Verifies the full loop: model -> bash tool -> result ->
# model -> final text, plus transcript and token metering.
set -euo pipefail
cd "$(dirname "$0")/.."

WORK=$(mktemp -d "${TMPDIR:-/tmp}/bare-run-e2e.XXXXXX")
export XDG_DATA_HOME="$WORK/data"
NODEPID=""
cleanup() {
  if [ -n "$NODEPID" ]; then kill "$NODEPID" 2>/dev/null || true; fi
  rm -rf "$WORK"
}
trap cleanup EXIT

go build -o "$WORK/bare" ./cmd/bare

for B in dirfs fuse; do
  echo "================ run backend: $B ================"
  # Fresh fake model per case (its script counter is per-process).
  node scripts/fake-model.mjs > "$WORK/port-$B" &
  NODEPID=$!
  for _ in $(seq 1 100); do [ -s "$WORK/port-$B" ] && break; sleep 0.05; done
  PORT=$(cat "$WORK/port-$B")
  [ -n "$PORT" ] || { echo "FAIL: fake model never started"; exit 1; }

  CASE="$WORK/$B"
  mkdir -p "$CASE"
  (cd "$CASE" && "$WORK/bare" run -p "create the marker file" \
    -m openai/fake --base-url "http://127.0.0.1:$PORT" --api-key dummy \
    --backend "$B" --session "run-e2e-$B" > "$WORK/out-$B" 2> "$WORK/err-$B")
  grep -q "e2e done" "$WORK/out-$B" || { cat "$WORK/err-$B"; echo "FAIL: final text"; exit 1; }
  grep -q "bare-run-e2e" "$CASE/marker.txt" || { echo "FAIL: bash tool did not run"; exit 1; }
  grep -q "2 steps, 30 in / 8 out tokens" "$WORK/err-$B" || { cat "$WORK/err-$B"; echo "FAIL: metering"; exit 1; }
  kill "$NODEPID" 2>/dev/null || true
  wait "$NODEPID" 2>/dev/null || true
  NODEPID=""
  echo "CASE run-$B OK"
done
echo "RUN E2E OK (both backends)"

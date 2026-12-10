#!/usr/bin/env bash
# Context-guard e2e on real FUSE: dual write paths, snapshots, rollback,
# immutability, meter projection.
set -euo pipefail
cd "$(dirname "$0")/.."

WORK=$(mktemp -d "${TMPDIR:-/tmp}/bare-ctx.XXXXXX")
export XDG_DATA_HOME="$WORK/data"
MPID=""
cleanup() {
  if [ -n "$MPID" ]; then kill -TERM "$MPID" 2>/dev/null || true; fi
  wait 2>/dev/null || true
  rm -rf "$WORK"
}
trap cleanup EXIT

go build -o "$WORK/bare" ./cmd/bare
"$WORK/bare" mount --target "$WORK/mnt" --backend fuse \
  --middleware trace,context_guard --session ctx-e2e 2>"$WORK/log" &
MPID=$!
for _ in $(seq 1 200); do [ -d "$WORK/mnt/context" ] && break; sleep 0.05; done
[ -d "$WORK/mnt/context" ] || { cat "$WORK/log"; echo "FAIL: mount"; exit 1; }
T="$WORK/mnt/context/transcript.md"
S="$WORK/mnt/context/snapshots"

echo "== baseline snapshot =="
[ -f "$S/v0001.md" ] || { echo "FAIL: no baseline snapshot"; exit 1; }

echo "== valid append -> v0002 =="
printf '\n<!-- bare:turn id=1 role=user -->\nappended turn\n' >> "$T"
[ -f "$S/v0002.md" ] || { echo "FAIL: append not snapshotted"; exit 1; }

echo "== empty truncation rejected, original intact =="
if : > "$T" 2>/dev/null; then echo "note: shell did not surface EINVAL (expected sometimes)"; fi
grep -q "bare:context v1" "$T" || { echo "FAIL: truncation destroyed transcript"; exit 1; }
grep -q "empty truncation" "$WORK/mnt/context/last_error" || { echo "FAIL: last_error missing"; exit 1; }

echo "== sed -i valid edit -> v0003 =="
sed -i 's/appended turn/appended turn (edited)/' "$T"
[ -f "$S/v0003.md" ] || { echo "FAIL: sed -i rename path not snapshotted"; exit 1; }
grep -q "(edited)" "$T"

echo "== sed -i breaking header rejected =="
if sed -i '1d' "$T" 2>/dev/null; then echo "note: sed did not surface error"; fi
grep -q "bare:context v1" "$T" || { echo "FAIL: header-breaking edit landed"; exit 1; }

echo "== rollback via cp snapshot =="
cp "$S/v0001.md" "$T"
[ -f "$S/v0004.md" ] || { echo "FAIL: rollback not snapshotted"; exit 1; }
grep -q "bare:context v1" "$T"

echo "== transcript unlink protected =="
if rm "$T" 2>/dev/null; then echo "FAIL: transcript deletable"; exit 1; fi
echo "== snapshots immutable =="
if rm "$S/v0001.md" 2>/dev/null; then echo "FAIL: snapshot deletable"; exit 1; fi
if echo x >> "$S/v0001.md" 2>/dev/null; then echo "FAIL: snapshot writable"; exit 1; fi

echo "== meter context stats =="
grep -q '"snapshots": 4' "$WORK/mnt/meter" || { cat "$WORK/mnt/meter"; echo "FAIL: meter snapshots"; exit 1; }
grep -q '"prefix_breaks"' "$WORK/mnt/meter"

kill -TERM $MPID; wait $MPID 2>/dev/null || true; MPID=""
grep -q unmounted "$WORK/log"
echo "CONTEXT E2E OK"

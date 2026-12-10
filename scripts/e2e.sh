#!/usr/bin/env bash
# End-to-end check: bare mount with real MCP server + stubs, on both backends.
set -euo pipefail
cd "$(dirname "$0")/.."

WORK=$(mktemp -d "${TMPDIR:-/tmp}/bare-e2e.XXXXXX")
MPID=""
cleanup() {
  if [ -n "$MPID" ]; then kill -TERM "$MPID" 2>/dev/null || true; fi
  wait 2>/dev/null || true
  rm -rf "$WORK"
}
trap cleanup EXIT

go build -o "$WORK/bare" ./cmd/bare
go build -o "$WORK/echo-server" ./examples/echo-server
mkdir -p "$WORK/skills/demo"
printf '# demo skill\n\nSay hi with the echo tool.\n' > "$WORK/skills/demo/SKILL.md"
cat > "$WORK/mcp.json" <<JSON
{"mcpServers":{"echo":{"command":"$WORK/echo-server"}}}
JSON

run_case() {
  local B=$1
  local MNT="$WORK/mnt-$B"
  echo "================ backend: $B ================"
  "$WORK/bare" mount --target "$MNT" --backend "$B" --mcp "$WORK/mcp.json" \
    --skills "$WORK/skills" --middleware trace --session "e2e-$B" 2>"$WORK/mount-$B.log" &
  MPID=$!
  for _ in $(seq 1 200); do [ -d "$MNT/tools" ] && break; sleep 0.05; done
  [ -d "$MNT/tools" ] || { cat "$WORK/mount-$B.log"; echo "FAIL: mount never appeared"; exit 1; }
  local SOCK
  SOCK=$(sed -n 's/^bare: invoke socket \([^ ]*\).*/\1/p' "$WORK/mount-$B.log")
  for _ in $(seq 1 100); do [ -S "$SOCK" ] && break; sleep 0.05; done
  [ -S "$SOCK" ] || { cat "$WORK/mount-$B.log"; echo "FAIL: socket never appeared"; exit 1; }

  echo "== namespace =="; ls "$MNT"
  echo "== stub docs (cat) =="; head -4 "$MNT/tools/echo:echo"
  echo "== invoke: named args =="; "$MNT/tools/echo:echo" --message world
  echo "== invoke: stdin JSON pipe =="; echo '{"a":2,"b":3}' | "$MNT/tools/echo:add"
  echo "== invoke: --help =="; "$MNT/tools/echo:add" --help | head -2
  echo "== resource =="; cat "$MNT/resources/echo/data/greeting.txt"; echo
  echo "== skill =="; head -1 "$MNT/skills/demo/SKILL.md"
  echo "== local search =="
  "$MNT/tools/search" --tools add | grep -qx "tools/echo:add"
  "$MNT/tools/search" --resources greeting | grep -qx "resources/echo/data/greeting.txt"
  "$MNT/tools/search" --skills echo | grep -qx "skills/demo/SKILL.md"
  echo "== transcript append =="
  printf 'appended-line\n' >> "$MNT/context/transcript.md"
  grep -q appended-line "$MNT/context/transcript.md"
  echo "== meter =="; grep -o '"calls": [0-9]*' "$MNT/meter"
  echo "== trace =="; grep -o '"tool": "[^"]*"' "$MNT/trace/latest.json"
  echo "== deny path: unknown tool exits non-zero =="
  if "$WORK/bare" __invoke --sock "$SOCK" --tool echo:nope 2>/dev/null; then echo "FAIL: unknown tool should fail"; exit 1; fi

  kill -TERM "$MPID"; wait "$MPID" 2>/dev/null || true; MPID=""
  if [ "$B" = dirfs ]; then
    [ ! -d "$MNT" ] || { echo "FAIL: dirfs target not cleaned"; exit 1; }
  else
    [ ! -e "$MNT/tools" ] || { echo "FAIL: fuse not unmounted"; exit 1; }
  fi
  grep -q unmounted "$WORK/mount-$B.log"
  echo "CASE $B OK"
}

run_case dirfs
run_case fuse
echo "E2E OK (both backends)"
#!/usr/bin/env bash
# Governance e2e: in-pipeline attribution + approval + deny + circuit breaker.
set -euo pipefail
cd "$(dirname "$0")/.."

WORK=$(mktemp -d "${TMPDIR:-/tmp}/bare-gov.XXXXXX")
export XDG_DATA_HOME="$WORK/data"
NODEPID=""
MPID=""
cleanup() {
  if [ -n "$NODEPID" ]; then kill "$NODEPID" 2>/dev/null || true; fi
  if [ -n "$MPID" ]; then kill -TERM "$MPID" 2>/dev/null || true; fi
  wait 2>/dev/null || true
  rm -rf "$WORK"
}
trap cleanup EXIT

go build -o "$WORK/bare" ./cmd/bare
go build -o "$WORK/echo-server" ./examples/echo-server
cat > "$WORK/mcp.json" <<JSON
{"mcpServers":{"echo":{"command":"$WORK/echo-server"}}}
JSON
cat > "$WORK/policy-ask.yaml" <<'YAML'
ask: ["echo:add"]
deny: ["echo:echo"]
YAML
cat > "$WORK/policy-breaker.yaml" <<'YAML'
allow: ["echo:echo"]
max_calls_per_cmd: 2
YAML

start_model() {
  BODIES_LOG="$1" node scripts/fake-model.mjs "$2" > "$WORK/port" &
  NODEPID=$!
  for _ in $(seq 1 100); do [ -s "$WORK/port" ] && break; sleep 0.05; done
  PORT=$(cat "$WORK/port")
}
stop_model() { kill "$NODEPID" 2>/dev/null || true; wait "$NODEPID" 2>/dev/null || true; NODEPID=""; }

run_case() { # $1=name $2=stdin $3=bash command
  local D="$WORK/$1"
  mkdir -p "$D"
  start_model "$D/bodies.jsonl" "$3"
  (cd "$D" && printf '%s' "$2" | "$WORK/bare" run -p "do it" -m openai/fake \
    --base-url "http://127.0.0.1:$PORT" --api-key dummy --backend dirfs \
    --mcp "$WORK/mcp.json" --policy "$WORK/$4" --session "gov-$1" \
    > "$D/out" 2> "$D/err")
  stop_model
}

echo "== A: pipeline call hits ask, human approves =="
run_case a 'y
' '"$BARE_ROOT/tools/echo:add" --a 1 --b 2' policy-ask.yaml
grep -q "approval required: echo:add" "$WORK/a/err"
grep -q "turn=t0001 cmd=t0001-c0001" "$WORK/a/err"
grep -q "exit_code: 0" "$WORK/a/bodies.jsonl"
grep -q "e2e done" "$WORK/a/out"
echo "A OK"

echo "== B: human denies, pipeline gets non-zero =="
run_case b 'n
' '"$BARE_ROOT/tools/echo:add" --a 1 --b 2' policy-ask.yaml
grep -q "approval denied" "$WORK/b/bodies.jsonl"
grep -q "e2e done" "$WORK/b/out"
echo "B OK"

echo "== C: headless mount, ask defaults to deny; deny list enforced =="
"$WORK/bare" mount --target "$WORK/c-mnt" --backend dirfs --mcp "$WORK/mcp.json" \
  --policy "$WORK/policy-ask.yaml" --session gov-c 2>"$WORK/c.log" &
MPID=$!
for _ in $(seq 1 200); do [ -d "$WORK/c-mnt/tools" ] && break; sleep 0.05; done
SOCK=$(sed -n 's/^bare: invoke socket \([^ ]*\).*/\1/p' "$WORK/c.log")
for _ in $(seq 1 100); do [ -S "$SOCK" ] && break; sleep 0.05; done
if "$WORK/bare" __invoke --sock "$SOCK" --tool echo:add -- --json '{"a":1,"b":2}' 2>"$WORK/c.err"; then
  echo "FAIL: headless ask should deny"; exit 1
fi
grep -q "no approval client" "$WORK/c.err"
if "$WORK/bare" __invoke --sock "$SOCK" --tool echo:echo -- --json '{"message":"x"}' 2>/dev/null; then
  echo "FAIL: deny list should block"; exit 1
fi
kill -TERM $MPID; wait $MPID 2>/dev/null || true; MPID=""
echo "C OK"

echo "== D: runaway for-loop trips circuit breaker =="
run_case d '' 'for i in 1 2 3; do "$BARE_ROOT/tools/echo:echo" --message x >/dev/null 2>>breaker.err; done; echo loop-finished' policy-breaker.yaml
grep -q "circuit breaker" "$WORK/d/breaker.err"
grep -q "loop-finished" "$WORK/d/bodies.jsonl"
echo "D OK"

echo "== D: allow-list hides unauthorized tools at readdir layer =="
cat > "$WORK/policy-hide.yaml" <<'YAML'
deny: ["echo:echo"]
allow: ["echo:add"]
YAML
run_case d '' 'ls "$BARE_ROOT/tools" > tools.txt; ls "$BARE_ROOT/resources" > res.txt; "$BARE_ROOT/tools/echo:add" --a 1 --b 2 > sum.txt; "$BARE_ROOT/tools/echo:echo" --message x > hidden.txt 2> hidden.err; echo "rc=$?" >> hidden.err' policy-hide.yaml
grep -q "echo:add" "$WORK/d/tools.txt"
if grep -q "echo:echo" "$WORK/d/tools.txt"; then echo "FAIL: denied tool still visible"; exit 1; fi
grep -q "echo" "$WORK/d/res.txt"   # server still has a visible tool: resources stay
grep -q "3" "$WORK/d/sum.txt"
grep -q "rc=127" "$WORK/d/hidden.err"   # hidden stub not executable: lookup fails
echo "D OK"

echo "== E: fully denied server disappears with its resources =="
cat > "$WORK/policy-hideall.yaml" <<'YAML'
deny: ["echo:*"]
YAML
run_case e '' 'ls "$BARE_ROOT/tools" > tools.txt; ls "$BARE_ROOT/resources" > res.txt' policy-hideall.yaml
[ -s "$WORK/e/tools.txt" ] && { echo "FAIL: tools should be empty"; exit 1; }
[ -s "$WORK/e/res.txt" ] && { echo "FAIL: resources should be empty"; exit 1; }
echo "E OK"

echo "GOVERNANCE E2E OK"

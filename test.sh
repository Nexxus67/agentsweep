#!/bin/bash
# End-to-end test with real processes (no mocks). Build first; run: ./test.sh
# Orphans are started under `env -i` so the only markers they carry are the ones the test sets explicitly.
set -u
BIN=${BIN:-$PWD/agentsweep}
export T=$(mktemp -d) PY=$(command -v python3)
S=$T/snap.json
fail() { echo "FAIL: $*"; exit 1; }
pass() { echo "ok:   $*"; }
cleanup() {  # only processes this test started: pidfile + our unique $T tag in their command line
	for f in $T/*.pid; do p=$(cat "$f" 2>/dev/null); [ -n "$p" ] && ps -o command= -p "$p" 2>/dev/null | grep -q "$T" && kill -9 "$p"; done
	[ -n "${AG:-}" ] && kill "$AG" 2>/dev/null
	rm -rf "$T"
}
trap cleanup EXIT

port() { $PY -c 'import socket;s=socket.socket();s.bind(("127.0.0.1",0));print(s.getsockname()[1])'; }
listening() { lsof -nP -iTCP:"$1" -sTCP:LISTEN >/dev/null 2>&1; }
wait_for() { for _ in $(seq 50); do "$@" && return 0; sleep 0.1; done; return 1; }
orphaned() { [ "$(ps -o ppid= -p "$(cat "$T/$1.pid")" 2>/dev/null | tr -d ' ')" = 1 ]; }
alive() { kill -0 "$(cat "$T/$1.pid")" 2>/dev/null; }
pidof_() { cat "$T/$1.pid"; }

cat > $T/spawn.sh <<'EOF'
# spawn NAME listen PORT [ENV=VAL...] | spawn NAME spin 0 [ENV=VAL...]  (sourced; backgrounds an env -i child)
spawn() { n=$1; k=$2; a=$3; shift 3
	if [ "$k" = listen ]; then cmd="$PY -m http.server $a --bind 127.0.0.1 --directory $T"; else cmd="$PY -c 'while 1: pass' $T"; fi
	env -i PATH="$PATH" "$@" sh -c "echo \$\$ > $T/$n.pid; exec $cmd" >/dev/null 2>&1 &
}
EOF

PA=$(port); PU=$(port); PB=$(port); PC=$(port)

# ---- Scenario A: env linkage. Fake agent "claude" starts children with a verified marker, then exits.
mkdir $T/a; cat > $T/a/claude <<'EOF'
. $T/spawn.sh
spawn A listen $PA CLAUDECODE=1
spawn S spin 0 CLAUDECODE=1
EOF
PA=$PA sh $T/a/claude
( . $T/spawn.sh; spawn U listen $PU )   # unrelated orphan, no marker, no snapshot entry
wait_for listening $PA && wait_for listening $PU && wait_for orphaned A && wait_for orphaned S && wait_for orphaned U || fail "setup A"

OUT=$($BIN --snapshot-file $S 2>&1); echo "$OUT"
echo "$OUT" | grep "pid=$(pidof_ A) " | grep -q 'link=env(CLAUDECODE' || fail "A not listed with env evidence"
echo "$OUT" | grep "pid=$(pidof_ S) " | grep -q 'cpu ' || fail "CPU spinner (no port) not detected"
echo "$OUT" | grep -q "pid=$(pidof_ U) " && fail "unrelated process listed"
alive A && alive S && alive U && listening $PA || fail "dry run signalled something"
pass "A: dry run lists env-linked listener + cpu spinner, ignores unrelated, kills nothing"

OUT=$($BIN --kill --snapshot-file $S 2>&1); echo "$OUT"
alive A && fail "A still alive after --kill"; alive S && fail "spinner still alive"
listening $PA && fail "port $PA not freed"
alive U && listening $PU || fail "unrelated process was killed"
pass "A: --kill terminated listener and spinner, port freed, unrelated untouched"

OUT=$($BIN --snapshot-file $S 2>&1); echo "$OUT"
echo "$OUT" | grep -q '^summary: 0 candidate' || fail "second run still reports candidates"
pass "A: second run reports no candidates"

# ---- Scenario B: snapshot linkage. Children carry NO marker; agent stays alive while `snapshot` runs, then dies.
mkdir $T/b; cat > $T/b/claude <<'EOF'
. $T/spawn.sh
spawn B listen $PB
spawn C listen $PC
while :; do sleep 1; done
EOF
PB=$PB PC=$PC sh $T/b/claude & AG=$!
wait_for listening $PB && wait_for listening $PC || fail "setup B"
$BIN snapshot --snapshot-file $S
grep -q "\"pid\":$(pidof_ B)," $S && grep -q "\"pid\":$(pidof_ C)," $S || fail "live descendants not recorded in snapshot"
# corrupt C's recorded start time (simulates PID reuse)
$PY -I - "$S" "$(pidof_ C)" <<'EOF'
import json,sys
d=json.load(open(sys.argv[1]))
for e in d["entries"]:
    if e["pid"]==int(sys.argv[2]): e["start"]="Mon Jan  1 00:00:00 2001"
json.dump(d,open(sys.argv[1],"w"))
EOF
kill $AG; wait $AG 2>/dev/null; AG=
wait_for orphaned B && wait_for orphaned C || fail "B/C not orphaned"

OUT=$($BIN --snapshot-file $S 2>&1); echo "$OUT"
echo "$OUT" | grep "pid=$(pidof_ B) " | grep -q 'link=snapshot.*action=dry-run' || fail "B not linked via snapshot"
echo "$OUT" | grep "pid=$(pidof_ C) " | grep -q 'action=skipped: snapshot.*mismatch' || fail "C (mismatched start) not skipped"
pass "B: snapshot-linked; C with mismatched start time skipped"

OUT=$($BIN --kill --snapshot-file $S 2>&1); echo "$OUT"
alive B && fail "B survived"; listening $PB && fail "port $PB not freed"
alive C || fail "C (skipped) was killed"
pass "B: --kill killed snapshot-linked B, left mismatched C alone"
echo "ALL PASSED"

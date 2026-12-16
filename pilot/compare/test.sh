#!/usr/bin/env bash
# Negative checks for the Insights benchmark tooling (see docs/insights-bench.md). Offline; talks
# only to its own servers on 127.0.0.1. Needs `make build-core` and OKCORE_SDK (ok-compare).
#
#   pilot/compare/test.sh
#
# 1. run.sh refuses concurrency levels above the C pilot's 4 CLI slots.
# 2. go test of the Go baseline's fixture checks (same as the C pilot's) and argument checks.
# 3. The built Go baseline on a real pilot fixture: --state, a bare state dir, a symlinked root and
#    a service dir inside ROOT are refused before listening; a marker removed after startup turns
#    /api/insights into 503 fixture_invalid.
# 4. okguard: ok-compare alone times 200 {"core_error":...} answers as successes; with okguard
#    preloaded the same run fails.
set -u
REPO=$(cd "$(dirname "$0")/../.." && pwd -P) || exit 2
cd "$REPO" || exit 2
SDK=${OKCORE_SDK:-build/okcore-0.2.0}
COMPARE=$SDK/bin/ok-compare.mjs
CLI=$REPO/build/okdiskctl
[ -x "$CLI" ] && [ -f build/libokdisk.a ] || { echo "test.sh: run make build-core first" >&2; exit 2; }
[ -f "$COMPARE" ] || { echo "test.sh: $COMPARE missing (set OKCORE_SDK)" >&2; exit 2; }

mkdir -p build/insights-bench || exit 2
T=$(mktemp -d "$REPO/build/insights-bench/test.XXXXXX") || exit 2
PIDS=()
cleanup() {
  local p
  for p in "${PIDS[@]}"; do kill -TERM "$p" 2>/dev/null; wait "$p" 2>/dev/null; done
  rm -rf -- "$T"; rmdir -- build/insights-bench 2>/dev/null
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
FAILS=0 N=0
pass() { N=$((N + 1)); printf 'ok   %s\n' "$1"; }
bad() { N=$((N + 1)); FAILS=$((FAILS + 1)); printf 'FAIL %s\n' "$1"; }
expect() { # name want-status got-status
  if [ "$2" = "$3" ]; then pass "$1"; else bad "$1 (exit $3, want $2)"; fi
}

# ---- 1. concurrency limit ----
for c in 5 1,8 0 1,16; do
  out=$(CONCURRENCY=$c bash pilot/compare/run.sh --no-build 2>&1); st=$?
  case $out in *"4 CLI slots"*) expect "run.sh refuses CONCURRENCY=$c" 2 "$st" ;; *) bad "run.sh CONCURRENCY=$c: $out" ;; esac
done

# ---- 2. go test (cgo flags as linux/core.mk gives them) ----
VARS=$(make -s -f linux/core.mk --eval 'okcmp-vars: ; @printf "%s\n%s\n%s\n" "$(GO)" "$(CORE_CGO_CPPFLAGS)" "$(LDLIBS_CORE)"' okcmp-vars) || exit 2
GO=$(printf '%s\n' "$VARS" | sed -n 1p)
GOENV=(env GOPROXY=off GOTOOLCHAIN=local GOWORK=off GOFLAGS=-mod=readonly CGO_ENABLED=1
  CGO_CPPFLAGS="$(printf '%s\n' "$VARS" | sed -n 2p)"
  CGO_LDFLAGS="$REPO/build/libokdisk.a $(printf '%s\n' "$VARS" | sed -n 3p)")
if "${GOENV[@]}" "$GO" test -C pilot/compare/goinsights -count=1 . > "$T/gotest.log" 2>&1; then
  pass "go test (fixture and argument checks)"
else
  cat "$T/gotest.log"; bad "go test"
fi

# ---- 3. the built Go baseline on a real fixture ----
"${GOENV[@]}" "$GO" build -C pilot/compare/goinsights -o "$T/go-insights" . || { echo "test.sh: build failed" >&2; exit 2; }
sh pilot/fixture.sh "$T/fx" "$CLI" > /dev/null || { echo "test.sh: fixture failed" >&2; exit 2; }
ln -s "$T/fx" "$T/fxlink"
refuse() { # name args...
  local name=$1 st; shift
  "$T/go-insights" "$@" > "$T/out" 2> "$T/err" < /dev/null; st=$?
  if [ "$st" = 2 ] && [ ! -s "$T/out" ]; then pass "go refuses $name"; else bad "go refuses $name (exit $st, stdout $(head -c 80 "$T/out"))"; fi
}
refuse "--state (arbitrary state)" --state "$T/fx/state" --cli "$CLI" --service-dir "$T/svc"
refuse "a bare state dir as --fixture" --fixture "$T/fx/state" --cli "$CLI" --service-dir "$T/svc"
refuse "a symlinked fixture root" --fixture "$T/fxlink" --cli "$CLI" --service-dir "$T/svc"
refuse "a service dir inside ROOT" --fixture "$T/fx" --cli "$CLI" --service-dir "$T/fx/svc"
[ ! -e "$T/fx/svc" ] && [ ! -e "$T/svc" ] && pass "refusals created nothing" || bad "a refused start created a service dir"

"$T/go-insights" --fixture "$T/fx" --cli "$CLI" --service-dir "$T/svc" > "$T/go.out" 2> "$T/go.err" < /dev/null &
PIDS+=($!)
for _ in $(seq 100); do [ -s "$T/go.out" ] && break; sleep 0.1; done
PORT=$(sed -n 's|^http://127\.0\.0\.1:\([0-9]*\)/$|\1|p' "$T/go.out" | head -n 1)
if [ -n "$PORT" ]; then
  get() { node -e '
    const http = require("node:http"); const p = +process.argv[1];
    http.get({ host: "127.0.0.1", port: p, path: "/api/insights", agent: false,
      headers: { "X-OKDisk-Admin": "1" } }, (r) => { let b = ""; r.on("data", (c) => (b += c));
      r.on("end", () => console.log(r.statusCode, (JSON.parse(b).error ?? (JSON.parse(b).core?.ok ? "core_ok" : "?")))); })
      .on("error", (e) => { console.log("ERR", e.message); });' "$PORT"; }
  r=$(get); [ "$r" = "200 core_ok" ] && pass "go serves the valid fixture ($r)" || bad "go valid fixture: $r"
  mv "$T/fx/.okdisk-insights-pilot" "$T/marker"
  r=$(get); [ "$r" = "503 fixture_invalid" ] && pass "go refuses after the marker is removed ($r)" || bad "go marker removed: $r"
  mv "$T/marker" "$T/fx/.okdisk-insights-pilot"
else
  bad "go baseline did not start: $(cat "$T/go.err")"
fi

# ---- 4. okguard ----
# Two identical fake servers: the first 8 answers are successful Insights bodies, then 200 core_error
# (preflight 1 + warmup 4 requests succeed, so the bad answers land in the timing phase).
cat > "$T/fake.cjs" <<'EOF'
const http = require("node:http");
let n = 0;
const ok = JSON.stringify({ core: { ok: true, initialized: true, stores: [] } });
const err = JSON.stringify({ core_error: { error: "cli_failed", exit_code: 1, message: "x" } });
const s = http.createServer((q, r) => {
  const b = n++ < 8 ? ok : err;
  r.writeHead(200, { "Content-Type": "application/json", "Content-Length": Buffer.byteLength(b) });
  r.end(b);
});
s.listen(0, "127.0.0.1", () => console.log(s.address().port));
EOF
fake() { node "$T/fake.cjs" > "$T/$1.port" & PIDS+=($!); }
waitport() { for _ in $(seq 50); do [ -s "$T/$1.port" ] && break; sleep 0.1; done; cat "$T/$1.port"; }
printf '/api/insights\n' > "$T/paths"
cmp_args() { echo --paths "$T/paths" --rounds 1 --requests 20 --concurrency 1 --disk-admin; }
fake a1; fake b1; A=$(waitport a1) B=$(waitport b1)
node "$COMPARE" --c "$A" --go "$B" $(cmp_args) > /dev/null 2>&1
expect "ok-compare alone accepts 200 core_error while timing (the gap okguard closes)" 0 $?
fake a2; fake b2; A=$(waitport a2) B=$(waitport b2)
node --import "$REPO/pilot/compare/okguard.mjs" "$COMPARE" --c "$A" --go "$B" $(cmp_args) > /dev/null 2> "$T/guard.err"; st=$?
if [ "$st" = 1 ] && grep -q 'okguard: FAIL .*core_error' "$T/guard.err"; then pass "okguard stops ok-compare on a 200 core_error"; else bad "okguard (exit $st): $(cat "$T/guard.err")"; fi

printf '%s/%s passed\n' "$((N - FAILS))" "$N"
[ "$FAILS" = 0 ]

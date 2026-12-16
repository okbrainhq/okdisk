#!/usr/bin/env bash
# Offline Insights baseline: OkDisk C pilot (build/okdisk-insights) against the production Go
# admin handler (pilot/compare/goinsights), both on one fresh scratch fixture, both bound to
# ephemeral ports on 127.0.0.1. See docs/insights-bench.md.
#
#   pilot/compare/run.sh                       full comparison (needs `make okcore-pilot`,
#                                              pilot/fixture.sh and the okcore SDK)
#   pilot/compare/run.sh --go-only --fixture SCRIPT
#                                              Go baseline alone: launch checks + timing smoke
#
# Options:  --go-only            do not build or start the C pilot, skip ok-compare
#           --fixture SCRIPT     fixture script (default pilot/fixture.sh)
#           --no-build           do not run make (binaries must already be built)
#           --keep               keep the scratch directory (logs, fixture) for inspection
# Environment: OKCORE_SDK (default build/okcore-0.2.0), START_TIMEOUT seconds (default 60),
#              ROUNDS (6), REQUESTS (60), CONCURRENCY (1,4; each level 1..4, the C pilot's
#              4 CLI slots), BENCH_DIR (absolute scratch parent, default REPO/build/insights-bench)
#
# Exit status: 0 when every check and the comparison pass; otherwise the first failure's status
# (ok-compare's own status when the comparison is what failed; 2 for usage or setup errors).
set -u

usage() { sed -n '2,21p' "$0" | sed 's/^# \{0,1\}//' >&2; exit 2; }
say() { printf 'run.sh: %s\n' "$*"; }
die() { printf 'run.sh: error: %s\n' "$2" >&2; exit "$1"; }

GO_ONLY=0 KEEP=0 BUILD=1 FIXTURE=pilot/fixture.sh
while [ "$#" -gt 0 ]; do
  case $1 in
    --go-only) GO_ONLY=1 ;;
    --keep) KEEP=1 ;;
    --no-build) BUILD=0 ;;
    --fixture) [ "$#" -ge 2 ] || usage; FIXTURE=$2; shift ;;
    -h|--help) usage ;;
    *) printf 'run.sh: unknown argument %s\n' "$1" >&2; usage ;;
  esac
  shift
done

REPO=$(cd "$(dirname "$0")/../.." && pwd -P) || die 2 "cannot find the repository root"
cd "$REPO" || die 2 "cannot cd to $REPO"
[ -f linux/go.mod ] && [ -f pilot/compare/goinsights/main.go ] || die 2 "$REPO is not an okdisk checkout"

START_TIMEOUT=${START_TIMEOUT:-60}
ROUNDS=${ROUNDS:-6} REQUESTS=${REQUESTS:-60} CONCURRENCY=${CONCURRENCY:-1,4}
SDK=${OKCORE_SDK:-build/okcore-0.2.0}
case $START_TIMEOUT$ROUNDS$REQUESTS in *[!0-9]*|'') die 2 "START_TIMEOUT, ROUNDS and REQUESTS must be integers" ;; esac
# The C pilot runs at most 4 CLI calls at once (4 OkCore workers) and the Go baseline is given the
# same 4 slots; a higher level would only measure queueing, so it is refused.
case ,$CONCURRENCY, in *[!0-9,]*|*,,*) die 2 "CONCURRENCY must look like 1,4" ;; esac
for c in ${CONCURRENCY//,/ }; do
  case $c in [1-4]) ;; *) die 2 "CONCURRENCY level $c refused: levels must be 1..4 (the C pilot has 4 CLI slots)" ;; esac
done
CLI=$REPO/build/okdiskctl
CPILOT=$REPO/build/okdisk-insights
COMPARE=$SDK/bin/ok-compare.mjs
case $FIXTURE in /*) ;; *) FIXTURE=$REPO/$FIXTURE ;; esac

command -v node >/dev/null 2>&1 || die 2 "node is required"
command -v make >/dev/null 2>&1 || die 2 "make is required"

# ---- build (existing make targets only) ----
if [ "$BUILD" = 1 ]; then
  say "make build-core (okdiskctl, libokdisk.a for the Go baseline)"
  make build-core || die 2 "make build-core failed"
  if [ "$GO_ONLY" = 0 ]; then
    say "make okcore-pilot"
    make okcore-pilot || die 2 "make okcore-pilot failed"
  fi
fi
[ -x "$CLI" ] || die 2 "$CLI is missing (make build-core)"
[ -f build/libokdisk.a ] || die 2 "build/libokdisk.a is missing (make build-core)"
[ -f "$FIXTURE" ] || die 2 "fixture script $FIXTURE is missing"
if [ "$GO_ONLY" = 0 ]; then
  [ -x "$CPILOT" ] || die 2 "$CPILOT is missing (make okcore-pilot)"
  [ -f "$COMPARE" ] || die 2 "$COMPARE is missing (set OKCORE_SDK)"
fi

# Go toolchain and cgo flags exactly as linux/core.mk defines them for okdiskd.
VARS=$(make -s -f linux/core.mk --eval 'okcmp-vars: ; @printf "%s\n%s\n%s\n" "$(GO)" "$(CORE_CGO_CPPFLAGS)" "$(LDLIBS_CORE)"' okcmp-vars) \
  || die 2 "cannot read the Go and cgo settings from linux/core.mk"
GO=$(printf '%s\n' "$VARS" | sed -n 1p)
CGO_CPP=$(printf '%s\n' "$VARS" | sed -n 2p)
CGO_LIBS=$(printf '%s\n' "$VARS" | sed -n 3p)
[ -n "$GO" ] && [ -x "$GO" ] || die 2 "Go compiler not found (linux/core.mk looks in PATH and the usual places)"

# ---- scratch area: everything this run creates lives here ----
BENCH_DIR=${BENCH_DIR:-$REPO/build/insights-bench}
case $BENCH_DIR in /*) ;; *) die 2 "BENCH_DIR must be absolute" ;; esac
mkdir -p -- "$BENCH_DIR" || die 2 "cannot create $BENCH_DIR"
RUN=$(mktemp -d "$BENCH_DIR/okdisk-insights-bench.XXXXXX") || die 2 "mktemp failed"
case $RUN in /*/okdisk-insights-bench.??????) ;; *) die 2 "unexpected scratch path $RUN" ;; esac
RUN=$(cd "$RUN" && pwd -P)
ROOT=$RUN/fixture
GO_PID='' C_PID='' FG_PID='' STOPPED=0

# run_fg CMD...: run a step in the background and wait for it, so INT/TERM to this script act
# at once (bash defers traps while a foreground child runs); cleanup stops the step.
run_fg() {
  "$@" &
  FG_PID=$!
  wait "$FG_PID"
  local st=$?
  FG_PID=''
  return "$st"
}

stop_one() { # label pid accepted-statuses...
  local label=$1 pid=$2 i=0 st
  shift 2
  [ -n "$pid" ] || return 0
  if ! kill -0 "$pid" 2>/dev/null; then
    wait "$pid" 2>/dev/null; st=$?
    printf 'run.sh: error: %s had already exited (status %s) before shutdown\n' "$label" "$st" >&2
    return 1
  fi
  kill -TERM "$pid" 2>/dev/null
  while kill -0 "$pid" 2>/dev/null && [ "$i" -lt 150 ]; do sleep 0.1; i=$((i + 1)); done
  if kill -0 "$pid" 2>/dev/null; then
    printf 'run.sh: error: %s (pid %s) ignored SIGTERM for 15 s; killing it\n' "$label" "$pid" >&2
    kill -KILL "$pid" 2>/dev/null
    wait "$pid" 2>/dev/null
    return 1
  fi
  wait "$pid" 2>/dev/null; st=$?
  for ok in "$@"; do [ "$st" = "$ok" ] && return 0; done
  printf 'run.sh: error: %s exited %s on SIGTERM (want %s)\n' "$label" "$st" "$*" >&2
  return 1
}

stop_servers() {
  local rc=0
  [ "$STOPPED" = 1 ] && return 0
  STOPPED=1
  stop_one "C pilot" "$C_PID" 0 143 || rc=1
  stop_one "Go baseline" "$GO_PID" 0 || rc=1
  C_PID='' GO_PID=''
  return "$rc"
}

show_logs() {
  local f
  for f in "$RUN"/go.err "$RUN"/c.err; do
    [ -s "$f" ] && { printf -- '--- %s (last 20 lines)\n' "${f##*/}" >&2; tail -n 20 "$f" >&2; }
  done
}

cleanup() {
  local rc=$?
  trap - EXIT INT TERM
  if [ -n "$FG_PID" ]; then kill -TERM "$FG_PID" 2>/dev/null; wait "$FG_PID" 2>/dev/null; fi
  stop_servers || { [ "$rc" = 0 ] && rc=1; }
  [ "$rc" = 0 ] || show_logs
  if [ "$KEEP" = 1 ]; then
    say "kept $RUN"
  else
    case $RUN in */okdisk-insights-bench.??????) rm -rf -- "$RUN"; rmdir -- "$BENCH_DIR" 2>/dev/null ;; esac
  fi
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# wait_url LABEL PID OUTFILE -> prints the port; fails if the process exits or prints anything else.
wait_url() {
  local label=$1 pid=$2 out=$3 i=0 limit=$((START_TIMEOUT * 10)) line port
  while :; do
    if [ -s "$out" ] && [ "$(wc -l < "$out")" -ge 1 ]; then break; fi
    kill -0 "$pid" 2>/dev/null || { printf 'run.sh: error: %s exited before printing its URL\n' "$label" >&2; return 1; }
    [ "$i" -lt "$limit" ] || { printf 'run.sh: error: %s printed no URL within %s s\n' "$label" "$START_TIMEOUT" >&2; return 1; }
    sleep 0.1; i=$((i + 1))
  done
  line=$(head -n 1 "$out")
  case $line in
    http://127.0.0.1:[1-9]/|http://127.0.0.1:[1-9][0-9]/|http://127.0.0.1:[1-9][0-9][0-9]/|\
    http://127.0.0.1:[1-9][0-9][0-9][0-9]/|http://127.0.0.1:[1-9][0-9][0-9][0-9][0-9]/) ;;
    *) printf 'run.sh: error: %s first line is not http://127.0.0.1:PORT/: %s\n' "$label" "$line" >&2; return 1 ;;
  esac
  port=${line#http://127.0.0.1:}; port=${port%/}
  [ "$port" -le 65535 ] || { printf 'run.sh: error: %s port %s out of range\n' "$label" "$port" >&2; return 1; }
  kill -0 "$pid" 2>/dev/null || { printf 'run.sh: error: %s exited right after printing its URL\n' "$label" >&2; return 1; }
  printf '%s\n' "$port"
}

# ---- Go baseline binary (offline; benchmark-only module) ----
say "scratch $RUN"
mkdir -p "$RUN/bin" || exit 2
say "building Go baseline (production okdisk/server)"
env GOPROXY=off GOTOOLCHAIN=local GOWORK=off GOFLAGS=-mod=readonly \
  CGO_ENABLED=1 CGO_CPPFLAGS="$CGO_CPP" CGO_LDFLAGS="$REPO/build/libokdisk.a $CGO_LIBS" \
  "$GO" build -C pilot/compare/goinsights -o "$RUN/bin/okdisk-go-insights" . \
  || die 2 "Go baseline build failed"

# ---- fixture ----
say "fixture: sh ${FIXTURE#"$REPO"/} $ROOT $CLI"
run_fg sh "$FIXTURE" "$ROOT" "$CLI" > "$RUN/fixture.log" 2>&1 || { cat "$RUN/fixture.log" >&2; die 2 "fixture script failed"; }
[ -d "$ROOT/state" ] && [ -f "$ROOT/.okdisk-insights-pilot" ] || die 2 "fixture did not create $ROOT/state and the pilot marker"
BEFORE=$(node pilot/compare/check.mjs snapshot "$ROOT") || die 2 "cannot snapshot the fixture"

# ---- launch ----
"$RUN/bin/okdisk-go-insights" --fixture "$ROOT" --cli "$CLI" --service-dir "$RUN/go-service" \
  > "$RUN/go.out" 2> "$RUN/go.err" < /dev/null &
GO_PID=$!
GO_PORT=$(wait_url "Go baseline" "$GO_PID" "$RUN/go.out") || exit 1
say "Go baseline pid $GO_PID on 127.0.0.1:$GO_PORT"

if [ "$GO_ONLY" = 0 ]; then
  "$CPILOT" --fixture "$ROOT" --cli "$CLI" > "$RUN/c.out" 2> "$RUN/c.err" < /dev/null &
  C_PID=$!
  C_PORT=$(wait_url "C pilot" "$C_PID" "$RUN/c.out") || exit 1
  [ "$C_PORT" != "$GO_PORT" ] || die 1 "C pilot and Go baseline report the same port $C_PORT"
  say "C pilot pid $C_PID on 127.0.0.1:$C_PORT"
fi

# ---- first-launch checks ----
say "first-launch checks (Go production answers; with C, the paired gate + conformance report)"
if [ "$GO_ONLY" = 1 ]; then
  run_fg node pilot/compare/check.mjs probe --go "$GO_PORT" || exit $?
  run_fg node pilot/compare/check.mjs smoke --port "$GO_PORT" --requests "$REQUESTS" || exit $?
else
  run_fg node pilot/compare/check.mjs probe --go "$GO_PORT" --c "$C_PORT" || exit $?
  printf '/api/insights\n' > "$RUN/paths.txt"
  say "ok-compare: rounds $ROUNDS, requests $REQUESTS, concurrency $CONCURRENCY"
  # okguard stops the run on any 200 that is not a successful Insights answer (ok-compare's
  # warmup and timing accept any 200 JSON; its preflight already compares the whole payload).
  run_fg node --import "$REPO/pilot/compare/okguard.mjs" "$COMPARE" --c "$C_PORT" --go "$GO_PORT" --paths "$RUN/paths.txt" \
    --rounds "$ROUNDS" --requests "$REQUESTS" --concurrency "$CONCURRENCY" \
    --ignore-keys used_bytes,free_bytes,available_bytes --disk-admin
  st=$?
  [ "$st" = 0 ] || die "$st" "ok-compare failed (exit $st)"
fi

# ---- clean shutdown and read-only proof ----
stop_servers || die 1 "unclean shutdown"
AFTER=$(node pilot/compare/check.mjs snapshot "$ROOT") || die 2 "cannot snapshot the fixture"
[ "$BEFORE" = "$AFTER" ] || die 1 "the fixture under $ROOT changed during the run (expected read-only)"
say "clean shutdown; fixture unchanged ($BEFORE)"
say "matched: 4 CLI slots, 32 connections, same fixture, okdiskctl and environment, loopback, new connection per request"
say "not matched (production constants): CLI deadline Go 60 s vs C 10 s; CLI stdout cap Go 64 MiB vs C ~2 MiB;"
say "  I/O timeouts Go 30 s header read, no write limit vs C 15 s per phase; Go uses all CPUs, C 4 workers + 1 poll thread"
say "  (details: docs/insights-bench.md)"
say "PASS"

#!/bin/sh
# native/tests/jobhistory.sh - build/okdisk-native: the maintenance job history (ROOT/native/jobs.json)
# across restarts. A Go-shaped history (okdiskd's 7-digit float times, every Job field) is kept
# entry for entry and byte for byte; a job saved as running comes back failed/interrupted; a new
# job is added without losing the others. Damaged histories (truncated, wrong types, foreign or
# duplicate ids, oversize kind, non-finite time, directory, symlink, unreadable) and a history that
# cannot be rewritten make startup fail with exit status 2 and leave the file byte-identical; a
# save that fails while serving refuses the new job (500) and keeps the history.
#   BIN=/abs/okdisk-native CLI=/abs/okdiskctl sh native/tests/jobhistory.sh     (from the repository root)
# Disposable data only: a fresh pilot fixture in a mktemp directory under build/native/work
# (removed on success, kept on failure). curl to the daemon's own loopback URL only.
set -eu
umask 077

: "${BIN:?BIN=/abs/path/to/okdisk-native}" "${CLI:?CLI=/abs/path/to/okdiskctl}"
case $BIN$CLI in /*/*) ;; *) echo "jobhistory.sh: BIN and CLI must be absolute" >&2; exit 2 ;; esac
[ -f pilot/fixture.sh ] || { echo "jobhistory.sh: run from the repository root" >&2; exit 2; }
mkdir -p build/native/work
W=$(mktemp -d "$PWD/build/native/work/jobhistory.XXXXXX")
W=$(cd "$W" && pwd -P)
PASS=0 SRV_PID= URL=

cleanup() {
  rc=$?
  [ -z "$SRV_PID" ] || { kill -KILL "$SRV_PID" 2>/dev/null || :; wait "$SRV_PID" 2>/dev/null || :; }
  [ ! -e "$FX/native" ] || chmod 700 "$FX/native" 2>/dev/null || :
  [ ! -e "$W/fx/native/jobs.json" ] || chmod 600 "$W/fx/native/jobs.json" 2>/dev/null || :
  if [ "$rc" = 0 ]; then rm -rf "$W"; else echo "jobhistory.sh: FAILED (work dir kept: $W)" >&2; fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP

fail() { echo "FAIL: $*" >&2; [ ! -s "$W/srv.err" ] || sed 's/^/  server: /' "$W/srv.err" | tail -5 >&2; exit 1; }
ok() { PASS=$((PASS + 1)); echo "ok $PASS - $*"; }
gone() { case $(ps -o stat= -p "$1" 2>/dev/null) in "" | Z*) return 0 ;; *) return 1 ;; esac; }

FX=$W/fx
H=$FX/native/jobs.json
sh pilot/fixture.sh "$FX" "$CLI" > /dev/null

start() {
  : > "$W/srv.out"
  "$BIN" --fixture "$FX" --cli "$CLI" --port 0 > "$W/srv.out" 2> "$W/srv.err" &
  SRV_PID=$!
  i=0
  while [ "$(wc -l < "$W/srv.out")" -lt 1 ]; do
    i=$((i + 1))
    [ $i -le 100 ] || fail "server printed no URL"
    kill -0 "$SRV_PID" 2>/dev/null || fail "server exited early: $(cat "$W/srv.err")"
    sleep 0.05
  done
  URL=$(head -n 1 "$W/srv.out")
  printf '%s\n' "$URL" | grep -Eqx 'http://127\.0\.0\.1:[1-9][0-9]{0,4}/' || fail "bad URL line: $URL"
}
stop() {
  kill -TERM "$SRV_PID"
  i=0
  while kill -0 "$SRV_PID" 2>/dev/null && ! gone "$SRV_PID"; do
    i=$((i + 1))
    [ $i -le 200 ] || fail "server did not stop within 10 s"
    sleep 0.05
  done
  rc=0
  wait "$SRV_PID" || rc=$?
  SRV_PID=
  [ "$rc" = 0 ] || fail "server exit status $rc after SIGTERM"
}
api() {
  CODE=$(curl -q --noproxy '127.0.0.1' --globoff -sS --max-time 30 -X "$1" -o "$W/body" -w '%{http_code}' \
    -H 'X-OKDisk-Admin: 1' "$URL$2" 2>/dev/null) || CODE=000
}
has() { grep -qF -- "$1" "$2" || fail "$3: missing $1 in $(head -c 600 "$2")"; }
str() { grep -o "\"$1\":\"[^\"]*\"" "$W/body" | head -n 1 | sed "s/^\"$1\":\"//; s/\"\$//"; }
wait_job() {
  i=0
  while :; do
    api GET "api/jobs/$1"
    [ "$CODE" = 200 ] || fail "job $1: HTTP $CODE"
    grep -q '"state":"running"' "$W/body" || return 0
    i=$((i + 1))
    [ $i -le 200 ] || fail "job $1 still running after 10 s"
    sleep 0.05
  done
}
# refused WHY: startup must fail (exit 2, no URL, WHY on stderr) and leave $H as $W/before.
refused() {
  rc=0
  timeout -s KILL 10 "$BIN" --fixture "$FX" --cli "$CLI" --port 0 > "$W/srv.out" 2> "$W/srv.err" || rc=$?
  [ "$rc" = 2 ] || fail "$1: exit $rc, want 2 (stderr: $(cat "$W/srv.err"))"
  [ ! -s "$W/srv.out" ] || fail "$1: served anyway: $(cat "$W/srv.out")"
  grep -qF 'job history' "$W/srv.err" || fail "$1: no job history message: $(cat "$W/srv.err")"
  grep -qF 'cannot initialise the admin module' "$W/srv.err" || fail "$1: $(cat "$W/srv.err")"
  if [ -f "$W/before" ] && [ -f "$H" ] && [ -r "$H" ] && [ ! -L "$H" ]; then cmp -s "$W/before" "$H" || fail "$1: history changed"; fi
}

# ---- a Go-shaped history: kept as it is, running -> interrupted --------------------------------
A='{"id":"92efea7694c703d7","kind":"check","params":{},"state":"succeeded","started_at":1797415980.7861483,"finished_at":1797415980.78802,"progress":{"phase":"Finalizing","detail":"Consistency check passed","percent":100,"updated_at":1797415980.78802},"result":{"healthy":true,"ok":true,"warnings":[]},"error":null}'
B='{"id":"3d4aa0fc7fa7f9b7","kind":"repair","params":{"dir":"docs","dry_run":false},"state":"failed","started_at":1797415981,"finished_at":1797415983.1000001,"progress":{"phase":"Copying","current":3,"total":12,"updated_at":1797415982.0000002},"result":null,"error":{"error":"locked","message":"catalog is locked","payload":null}}'
C='{"id":"0123456789abcdef","kind":"rebalance","params":{},"state":"running","started_at":1797415990.1234567,"finished_at":null,"progress":{"phase":"Starting","detail":"Starting operation","percent":0,"updated_at":1797415990.1234567},"result":null,"error":null}'
mkdir -p "$FX/native" && chmod 700 "$FX/native"
printf '[%s,%s,%s]' "$A" "$B" "$C" > "$H"
start
has "$A" "$H" "rewritten history keeps A"
has "$B" "$H" "rewritten history keeps B"
has '{"id":"0123456789abcdef","kind":"rebalance","params":{},"state":"failed","started_at":1797415990.1234567,"finished_at":' "$H" "C failed"
has '"error":{"error":"interrupted","message":"daemon restarted while operation was running"}}]' "$H" "C interrupted"
[ ! -e "$H.tmp" ] && ! ls "$FX"/native/.tmp-* > /dev/null 2>&1 || fail "temporary file left behind"
api GET api/jobs
[ "$CODE" = 200 ] || fail "GET api/jobs: $CODE"
has "$A" "$W/body" "served A"
has "$B" "$W/body" "served B"
ok "Go-shaped history kept byte for byte (7-digit times, progress, params, error); running -> interrupted, saved"

api POST api/check
[ "$CODE" = 202 ] || fail "POST api/check: $CODE $(cat "$W/body")"
NEW=$(str id)
wait_job "$NEW"
has '"state":"succeeded"' "$W/body" "new check"
stop
cp "$H" "$W/good"
start
api GET api/jobs
for x in "$A" "$B" "\"id\":\"0123456789abcdef\"" "\"id\":\"$NEW\""; do has "$x" "$W/body" "after restart"; done
[ "$(grep -o '"id":"[0-9a-f]\{16\}"' "$H" | wc -l)" -eq 4 ] || fail "history has not 4 jobs: $(cat "$H")"
cmp -s "$W/good" "$H" || fail "an unchanged history was rewritten at startup"
stop
ok "a new job is added and every job survives a restart; an unchanged history is not rewritten"

# ---- damaged histories: refused, file untouched (each also holds a running job) ------------------
G=$(cat "$W/good")
RUN=$(printf "%s" "$C" | sed "s/0123456789abcdef/fedcba9876543210/")
# case_file NAME TEXT [MESSAGE]: refused for its own reason (default: an entry it cannot keep)
case_file() {
  printf '%s' "$2" > "$H"; cp "$H" "$W/before"; refused "$1"
  grep -qF -- "${3:-cannot keep}" "$W/srv.err" || fail "$1: wrong reason: $(cat "$W/srv.err")"
}
body=${G%]}
case_file "truncated" "$(printf '%s' "$G" | head -c 300)" "not a JSON array"
case_file "empty" "" "not a JSON array"
case_file "object" '{"jobs":[]}' "not a JSON array"
case_file "trailing garbage" "$G x" "not a JSON array"
case_file "foreign id" "${body},${RUN},{\"id\":\"X\",\"kind\":\"check\",\"state\":\"failed\"}]"
case_file "empty id" "${body},${RUN},{\"id\":\"\",\"kind\":\"check\",\"state\":\"failed\"}]"
case_file "entry not an object" "${body},${RUN},7]"
case_file "string time" "${body},${RUN},{\"id\":\"aaaaaaaaaaaaaaaa\",\"kind\":\"check\",\"state\":\"failed\",\"started_at\":\"1797415980\"}]"
case_file "huge time" "${body},${RUN},{\"id\":\"aaaaaaaaaaaaaaaa\",\"kind\":\"check\",\"state\":\"failed\",\"started_at\":1e999}]"
case_file "string error" "${body},${RUN},{\"id\":\"aaaaaaaaaaaaaaaa\",\"kind\":\"check\",\"state\":\"failed\",\"error\":\"boom\"}]"
case_file "array params" "${body},${RUN},{\"id\":\"aaaaaaaaaaaaaaaa\",\"kind\":\"check\",\"state\":\"failed\",\"params\":[]}]"
case_file "float percent" "${body},${RUN},{\"id\":\"aaaaaaaaaaaaaaaa\",\"kind\":\"check\",\"state\":\"failed\",\"progress\":{\"phase\":\"x\",\"percent\":1.5}}]"
case_file "long kind" "${body},${RUN},{\"id\":\"aaaaaaaaaaaaaaaa\",\"kind\":\"cccccccccccccccccccccccccccccc\",\"state\":\"failed\"}]"
case_file "missing state" "${body},${RUN},{\"id\":\"aaaaaaaaaaaaaaaa\",\"kind\":\"check\"}]"
case_file "duplicate id" "${body},${RUN},${A}]" "same job id twice"
ok "damaged histories (truncated, empty, object, garbage, ids, types, time, kind, duplicate) refused with exit 2, file untouched"

printf '%s' "$G" > "$W/before"
rm -f "$H"; mkdir "$H"; refused "directory"; rmdir "$H"
ln -s "$W/before" "$H"; refused "symlink"; [ -L "$H" ] || fail "symlink replaced"; rm -f "$H"
cp "$W/before" "$H"
if [ "$(id -u)" != 0 ]; then
  chmod 000 "$H"; refused "unreadable"; chmod 600 "$H"
  cmp -s "$W/before" "$H" || fail "unreadable: history changed"
fi
cmp -s "$W/before" "$W/good" || fail "the saved copy changed"
# an interrupted job must be recorded before serving: a history that cannot be rewritten is refused
if [ "$(id -u)" != 0 ]; then
  printf '%s' "${body},${RUN}]" > "$H"
  cp "$H" "$W/before"
  chmod 500 "$FX/native"
  refused "rewrite fails"
  grep -qF 'cannot record interrupted jobs' "$W/srv.err" || fail "rewrite message: $(cat "$W/srv.err")"
  chmod 700 "$FX/native"
fi
ok "directory, symlink, unreadable history and an impossible interrupted-job rewrite refused; nothing changed"

# ---- the original history is served again once the damage is gone --------------------------------
cp "$W/good" "$H"
rm -f "$W/before"
# a legacy jobs.json.tmp leftover must never be treated as authoritative
printf '[{"id":"aaaaaaaaaaaaaaaa","kind":"check","state":"succeeded"}]' > "$H.tmp"
start
api GET api/jobs
for x in "$A" "$B" "\"id\":\"0123456789abcdef\"" "\"id\":\"$NEW\""; do has "$x" "$W/body" "after repair"; done
! grep -qF '"id":"aaaaaaaaaaaaaaaa"' "$W/body" || fail "legacy jobs.json.tmp treated as authoritative"
rm -f "$H.tmp"
ok "after the refusals the same four jobs are served and legacy jobs.json.tmp is ignored"

# ---- a save that fails while serving: the job is refused, the history kept ----------------------
if [ "$(id -u)" != 0 ]; then
  chmod 500 "$FX/native"
  api POST api/check
  [ "$CODE" = 500 ] || fail "submit with a failing save: HTTP $CODE $(cat "$W/body")"
  has '"error":"internal_error","message":"cannot save the job history"' "$W/body" "save error"
  cmp -s "$W/good" "$H" || fail "history changed by a refused job"
  api GET api/jobs
  has '"running":null' "$W/body" "nothing running"
  [ "$(grep -o '"id":"[0-9a-f]\{16\}"' "$W/body" | wc -l)" -eq 4 ] || fail "refused job listed: $(head -c 600 "$W/body")"
  chmod 700 "$FX/native"
fi
api POST api/check
[ "$CODE" = 202 ] || fail "submit after the save works again: HTTP $CODE"
NEW2=$(str id)
wait_job "$NEW2"
[ ! -e "$H.tmp" ] && ! ls "$FX"/native/.tmp-* > /dev/null 2>&1 || fail "temp file left after save"
stop
start
api GET api/jobs
for x in "$A" "$B" "\"id\":\"$NEW\"" "\"id\":\"$NEW2\""; do has "$x" "$W/body" "final restart"; done
[ "$(grep -o '"id":"[0-9a-f]\{16\}"' "$H" | wc -l)" -eq 5 ] || fail "history has not 5 jobs"
stop
ok "a failing save refuses the new job (500) and keeps the history; the next job and restart keep all 5"

echo "jobhistory.sh: all $PASS checks passed"

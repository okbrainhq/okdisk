#!/bin/sh
# native/tests/existing.sh - okdisk-native --existing on okdiskd's own --state/--service-dir layout
# (native/EXISTING.md), with fresh synthetic stores only.
#   BIN=/abs/okdisk-native CLI=/abs/okdiskctl sh native/tests/existing.sh             (native-check: no Go)
#   BIN=... CLI=... OKDISKD=/abs/okdiskd sh native/tests/existing.sh                  (+ Go -> C -> Go)
# Without OKDISKD the okdiskd layout comes from native/compat/state/service (files okdiskd wrote,
# see the README there) and okdiskctl; nothing here runs or needs Go. With OKDISKD (an okdiskd
# built offline: GOPROXY=off GOTOOLCHAIN=local make build-server) the round trip runs the real Go
# daemon and the native one in turn on one state/service directory (lock exclusion both ways,
# bytes unchanged by a reading session, writes of each reopened by the other).
# Uses sh, curl (own loopback only, exact URL from the first stdout line, --noproxy, --globoff),
# sed, grep, find, sort, sha256sum, flock, cmp. Everything lives in a fresh mktemp directory under
# build/native/work, removed on success and kept for inspection on failure.
set -eu
umask 077

: "${BIN:?BIN=/abs/path/to/okdisk-native}" "${CLI:?CLI=/abs/path/to/okdiskctl}"
OKDISKD=${OKDISKD:-}
case $BIN$CLI in /*/*) ;; *) echo "existing.sh: BIN and CLI must be absolute" >&2; exit 2 ;; esac
case $OKDISKD in "" | /*) ;; *) echo "existing.sh: OKDISKD must be absolute" >&2; exit 2 ;; esac
COMPAT=$PWD/native/compat/state/service
[ -f "$COMPAT/.okdisk-service" ] && [ -f "$COMPAT/jobs.json" ] || { echo "existing.sh: run from the repository root" >&2; exit 2; }
mkdir -p build/native/work
W=$(mktemp -d "$PWD/build/native/work/existing.XXXXXX")
W=$(cd "$W" && pwd -P)
PASS=0 SRV_PID= GO_PID= HOLD_PID= URL=

cleanup() {
  rc=$?
  for p in $SRV_PID $GO_PID $HOLD_PID; do kill -KILL "$p" 2>/dev/null || :; wait "$p" 2>/dev/null || :; done
  if [ "$rc" = 0 ]; then rm -rf "$W"; else echo "existing.sh: FAILED (work dir kept: $W)" >&2; fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP

fail() {
  echo "FAIL: $*" >&2
  for f in srv.err go.err; do [ ! -s "$W/$f" ] || sed "s/^/  $f: /" "$W/$f" | tail -8 >&2; done
  exit 1
}
ok() { PASS=$((PASS + 1)); echo "ok $PASS - $*"; }
gone() { case $(ps -o stat= -p "$1" 2>/dev/null) in "" | Z*) return 0 ;; *) return 1 ;; esac; }

# snap DIR: every entry (type, mode, size, mtime) and the SHA-256 of every file, except */service/tmp
# (okdiskd's scratch directory, cleared by okdiskd itself at start).
snap() {
  (cd "$1" && find . -path '*service/tmp' -prune -o -printf '%p %y %m %s %T@\n' | LC_ALL=C sort &&
    find . -path '*service/tmp' -prune -o -type f -print | LC_ALL=C sort | while read -r f; do sha256sum "$f"; done)
}

# Native daemon. start_native ARGS...: okdisk-native --existing ARGS; URL from its first line.
start_native() {
  : > "$W/srv.out"
  "$BIN" --existing --cli "$CLI" --admin-port 0 "$@" > "$W/srv.out" 2> "$W/srv.err" &
  SRV_PID=$!
  i=0
  while [ "$(wc -l < "$W/srv.out")" -lt 1 ]; do
    i=$((i + 1))
    [ $i -le 200 ] || fail "native printed no URL"
    kill -0 "$SRV_PID" 2>/dev/null || fail "native exited early"
    sleep 0.05
  done
  line=$(head -n 1 "$W/srv.out")
  URL=$(printf '%s\n' "$line" | sed -n 's|^okdisk-native: admin site \(http://127\.0\.0\.1:[1-9][0-9]*\)/$|\1|p')
  [ -n "$URL" ] || fail "bad first line: $line"
}
# stop_pid VAR WANT: SIGTERM, then the exit status within 15 s.
stop_pid() {
  eval "pid=\$$1"
  kill -TERM "$pid"
  i=0
  while kill -0 "$pid" 2>/dev/null && ! gone "$pid"; do
    i=$((i + 1))
    [ $i -le 300 ] || fail "$1 did not stop within 15 s"
    sleep 0.05
  done
  rc=0
  wait "$pid" || rc=$?
  eval "$1="
  [ "$rc" = "$2" ] || fail "$1 exit status $rc, want $2"
}
stop_native() { stop_pid SRV_PID 0; }

# Go daemon (round trip only).
start_go() {
  : > "$W/go.out"
  "$OKDISKD" --cli "$CLI" --admin-port 0 "$@" > "$W/go.out" 2> "$W/go.err" &
  GO_PID=$!
  i=0
  while ! grep -q '^okdiskd: admin site ' "$W/go.out"; do
    i=$((i + 1))
    [ $i -le 200 ] || fail "okdiskd printed no URL"
    kill -0 "$GO_PID" 2>/dev/null || fail "okdiskd exited early"
    sleep 0.05
  done
  URL=$(sed -n 's|^okdiskd: admin site \(http://127\.0\.0\.1:[1-9][0-9]*\)/$|\1|p' "$W/go.out")
  [ -n "$URL" ] || fail "bad okdiskd line: $(cat "$W/go.out")"
}
stop_go() { stop_pid GO_PID 0; }

# req METHOD PATH [CURL_OPTS...]: body in $W/body, status in $CODE (admin header always sent).
req() {
  m=$1 p=$2
  shift 2
  CODE=$(curl -q --noproxy '127.0.0.1' --globoff --path-as-is -sS --max-time 30 -X "$m" -o "$W/body" \
    -w '%{http_code}' -H 'X-OKDisk-Admin: 1' "$@" "$URL$p" 2>/dev/null) || CODE=000
}
api() { if [ $# -ge 3 ]; then req "$1" "$2" -H 'Content-Type: application/json' --data-binary "$3"; else req "$1" "$2"; fi; }
want() { [ "$CODE" = "$1" ] || fail "$2: status $CODE, want $1: $(head -c 400 "$W/body")"; }
has() { grep -q -- "$1" "$W/body" || fail "$2: no $1 in $(head -c 600 "$W/body")"; }
field() { sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p" "$W/body" | head -n 1; }

# wait_job ID: poll /api/jobs/ID until it is no longer running; its JSON stays in $W/body.
wait_job() {
  i=0
  while :; do
    api GET "/api/jobs/$1"
    want 200 "job $1"
    grep -q '"state":"running"' "$W/body" || return 0
    i=$((i + 1))
    [ $i -le 300 ] || fail "job $1 still running after 15 s"
    sleep 0.05
  done
}

# layout DIR [service|default]: a fresh state (okdiskctl, two synthetic stores in DIR/disks) and an
# okdiskd service directory built from okdiskd's own files (native/compat/state/service).
layout() {
  d=$1
  mkdir -p "$d/disks/a" "$d/disks/b"
  "$CLI" --state "$d/state" register "$d/disks/a" > /dev/null
  "$CLI" --state "$d/state" register "$d/disks/b" > /dev/null
  case ${2:-service} in service) s=$d/service ;; *) s=$d/state.service ;; esac
  mkdir -m 700 "$s" "$s/candidates" "$s/tmp" "$s/tmp/uploads" "$s/tmp/downloads"
  cp "$COMPAT/.okdisk-service" "$COMPAT/service.json" "$COMPAT/jobs.json" "$s/"
  : > "$s/service.lock"
}

# refused NAME DIR PATTERN ARGS...: exit 2 with PATTERN on stderr, no stdout, and DIR (state,
# service, stores) unchanged entry by entry and byte by byte.
refused() {
  name=$1 d=$2 pat=$3
  shift 3
  snap "$d" > "$W/before"
  rc=0
  timeout -s KILL 60 "$BIN" --existing --cli "$CLI" --admin-port 0 "$@" > "$W/r.out" 2> "$W/r.err" < /dev/null || rc=$?
  [ "$rc" = 2 ] || fail "$name: exit $rc, want 2 ($(cat "$W/r.err"))"
  [ ! -s "$W/r.out" ] || fail "$name: printed $(cat "$W/r.out")"
  grep -q -- "$pat" "$W/r.err" || fail "$name: stderr lacks '$pat': $(cat "$W/r.err")"
  snap "$d" > "$W/after"
  cmp -s "$W/before" "$W/after" || fail "$name: something changed: $(diff "$W/before" "$W/after" | head -5)"
}

# ---- 1. command line: okdiskd's flags after the opt-in, the default mode untouched ----------------
# Without --existing, okdiskd's flags alone are the okdiskd-compatible start (existing_init.sh);
# here only that a state below a missing parent is refused with nothing created, and that no
# arguments still print the fixture usage.
rc=0; "$BIN" --cli "$CLI" --admin-port 0 --state "$W/none/state" > /dev/null 2> "$W/e" || rc=$?
[ "$rc" = 2 ] && grep -q 'only its last element may be missing' "$W/e" && [ ! -e "$W/none" ] ||
  fail "okdiskd's flags alone with a missing parent: exit $rc ($(cat "$W/e"))"
rc=0; "$BIN" > /dev/null 2> "$W/e" || rc=$?
[ "$rc" = 2 ] && grep -q -- '--fixture ROOT' "$W/e" || fail "no arguments must stay the fixture usage"
for args in "" "--state" "--bogus 1" "--state $W extra" "--admin-port 70000 --state $W" "--admin-port x --state $W" \
  "--cli-timeout nan --state $W" "--print-login-url=maybe --state $W"; do
  rc=0
  # shellcheck disable=SC2086
  "$BIN" --existing $args > "$W/o" 2> "$W/e" || rc=$?
  [ "$rc" = 2 ] && [ ! -s "$W/o" ] || fail "--existing $args: exit $rc, want 2"
done
rc=0; "$BIN" --existing -h > "$W/o" 2> "$W/e" || rc=$?
[ "$rc" = 0 ] && grep -q -- '--service-dir DIR' "$W/e" || fail "-h: exit $rc"
ok "command line: usage errors exit 2, -h exits 0, no arguments still the fixture usage"

mkdir -p "$W/nosvc/disk"
"$CLI" --state "$W/nosvc/state" register "$W/nosvc/disk" > /dev/null
refused "no service directory" "$W/nosvc" "creates none" --state "$W/nosvc/state"
[ ! -e "$W/nosvc/state.service" ] || fail "a service directory was created"
refused "relative --cli that does not exist" "$W/nosvc" "okdiskctl not found" --state "$W/nosvc/state" --service-dir "$W/nosvc/disk" --cli ./nope
ok "a missing service directory (default <state>.service) is refused, not created"

# ---- 2. layouts refused before anything is written ------------------------------------------------
L=$W/l
layout "$L"
S=$L/service
case_dir() { rm -rf "$W/c"; cp -a "$L" "$W/c"; C=$W/c; CS=$W/c/service; }
r() { refused "$1" "$W/c" "$2" --state "$W/c/state" --service-dir "$CS"; }

case_dir; rm "$CS/.okdisk-service"; r "no marker" "not an okdiskd service directory"
case_dir; printf 'something else\n' > "$CS/.okdisk-service"; r "foreign marker" "not an okdiskd service directory"
case_dir; mv "$CS/.okdisk-service" "$C/m"; ln -s "$C/m" "$CS/.okdisk-service"; r "marker symlink" "not an okdiskd service directory"
case_dir; chmod 750 "$CS"; r "service directory 0750" "private (0700)"
case_dir; rm "$CS/service.lock"; r "no service.lock" "cannot open okdiskd's lock"
case_dir; : > "$CS/admin.token"; r "admin.token (legacy)" "would migrate"
case_dir; printf '{"version":1}\n' > "$CS/service.json"; r "service.json version 1" "would migrate"
case_dir; printf '{"version":2,"user_tokens":[]}\n' > "$CS/service.json"; r "service.json user_tokens" "would migrate"
case_dir; printf '{"version":2,"user_listener":{"tls_cert":"x"}}\n' > "$CS/service.json"; r "service.json TLS" "TLS settings"
case_dir; printf '{"version":2' > "$CS/service.json"; r "service.json not JSON" "not valid JSON"
case_dir; : > "$CS/notes.txt"; r "unknown entry" "does not keep there"
case_dir; ln -s "$C" "$CS/jobs.json.tmp"; r "jobs.json.tmp symlink" "does not keep there"
case_dir; mkdir -m 700 "$CS/jobs.json.tmp"; r "jobs.json.tmp dir" "does not keep there"
case_dir; ln -s "$C" "$CS/.tmp-link"; r ".tmp symlink" "does not keep there"
case_dir; mkdir -m 700 "$CS/.tmp-dir"; r ".tmp dir" "does not keep there"
case_dir; printf '[{' > "$CS/jobs.json"; r "jobs.json not JSON" "not valid JSON"
case_dir; printf '[{"id":"X","kind":"check","state":"failed"}]' > "$CS/jobs.json"; r "jobs.json foreign id" "cannot keep"
case_dir; printf '{"version":2,"groups":[]}' > "$CS/pool-bin.json"; r "pool-bin.json version 2" "version 1 bin group file"
case_dir; printf '{"version":2,"pools":[]}' > "$CS/pools.json"; r "pools.json version 2" "version 1 registry"
case_dir; rm -rf "$CS/tmp"; ln -s "$C" "$CS/tmp"; r "tmp symlink" "symlink is refused"
case_dir; refused "state inside the service directory" "$W/c" "must not contain one another" --state "$W/c/state" --service-dir "$W/c"
mv "$L/disks" "$L/disks.real"; ln -s disks.real "$L/disks" # the copies' catalogs name L's stores
refused "store behind a symlink" "$L" "store this daemon does not accept" --state "$L/state" --service-dir "$S"
rm "$L/disks"; mv "$L/disks.real" "$L/disks"
case_dir
# the holder is one process (sleep, after exec) owning the locked descriptor: killing it frees the lock
sh -c 'exec 9<>"$1" && flock 9 && exec sleep 30' sh "$CS/service.lock" > /dev/null 2>&1 &
HOLD_PID=$!
i=0
while flock -n "$CS/service.lock" true 2> /dev/null; do
  i=$((i + 1)); [ $i -le 100 ] || fail "flock never took the lock"; sleep 0.05
done
r "service.lock held" "already using"
kill "$HOLD_PID"; wait "$HOLD_PID" 2> /dev/null || :; HOLD_PID=
ok "refused before any write: marker, mode, lock, legacy/TLS service.json, unknown names, jobs, pool files, symlinks, overlap, a held lock (19 cases)"

# default layout (<state>.service): the pool module keeps its files in the app's service directory
# (pool_uses_app_service), so pools are served there too; a registry it cannot use refuses the start
D=$W/d
layout "$D" default
printf '{"version":1,"pools":[{"id":"0123456789abcdef0123456789abcdef"}]}' > "$D/state.service/pools.json"
refused "default layout with an unusable pools.json" "$D" "cannot be served" --state "$D/state"
ok "default layout: a pools.json the pool module cannot use refuses the start before any write"

# ---- 3. serving an okdiskd layout ------------------------------------------------------------------
snap "$L" > "$W/s0"
start_native --state "$L/state" --service-dir "$S"
snap "$L" > "$W/s1"
cmp -s "$W/s0" "$W/s1" || fail "startup changed the layout: $(diff "$W/s0" "$W/s1" | head -5)"
ls -d "$S"/tmp/run.* > /dev/null 2>&1 || fail "no run directory in tmp/"
ok "startup writes nothing outside tmp/ (marker, service.json, jobs.json, lock, state, stores byte-identical)"

! flock -n "$S/service.lock" true 2> /dev/null || fail "service.lock is not held"
rc=0; "$BIN" --existing --cli "$CLI" --admin-port 0 --state "$L/state" --service-dir "$S" > "$W/o" 2> "$W/e" || rc=$?
[ "$rc" = 2 ] && grep -q "already using" "$W/e" || fail "a second daemon: exit $rc"
ok "okdiskd's own lock (flock on service.lock) is held; a second daemon is refused"

api GET /api/status
want 200 status
has "\"service_dir\":\"$S\"" status
has "\"state\":\"$L/state\"" status
has '"stores":\[' status
api GET /api/jobs
want 200 jobs
has '"id":"92efea7694c703d7"' "okdiskd's job history"
has '"id":"3d4aa0fc7fa7f9b7"' "okdiskd's job history"
req GET /
want 200 "UI"
ok "status names okdiskd's state and service directories; okdiskd's job history is served"

for p in /v1/dirs /dav/ /_okdisk/v1/stat; do req GET "$p"; want 404 "$p on the admin site"; done
req OPTIONS /api/status; want 405 OPTIONS
# okdiskd's listener settings, read from its service.json without conversion (both disabled there)
api GET /api/listener; want 200 "listener"
has '"config":{"enabled":false,"host":"127.0.0.1","port":8771,"max_upload_bytes":1073741824,"allowed_hosts":\["nas.lan"\]}' listener
has '"status":{"error":null,"running":false}' listener
api GET /api/share; want 200 "share"
has '"acl":\[{"client":"\*","dir":"\*","access":"ro","note":"golden"}\]' share
has '"status":{"backend":null,"error":null,"running":false}' share
ok "admin site only: /v1, /dav, /_okdisk are 404, OPTIONS 405; okdiskd's listener/share settings served as stored"

mkdir -p "$W/elsewhere/diskc" "$W/real/d"; ln -s "$W/real" "$W/elsewhere/link"
api POST /api/stores "{\"path\":\"$W/elsewhere/diskc\"}"; want 200 "store outside any fixture"
api POST /api/stores "{\"path\":\"$W/elsewhere/link/d\"}"; want 403 "store behind a symlink"
mkdir "$L/state/inner"
api POST /api/stores "{\"path\":\"$L/state/inner\"}"; want 403 "store inside the state"
rmdir "$L/state/inner"
api POST /api/stores "{\"path\":\"$S/candidates\"}"; want 403 "store inside the service directory"
ok "stores anywhere (canonical, no symlink, clear of state and service) are registered; others 403"

api POST /api/dirs '{"name":"fromc","replicas":1}'; want 200 mkdir
DIRC=$(field id)
api POST /api/dirs '{"name":"poolc","mode":"shared"}'
want 200 "shared directory"
POOLC=$(field id)
[ -f "$S/pools.json" ] || fail "no pools.json in the service directory"
grep -q "\"id\": \"$POOLC\"" "$S/pools.json" || fail "pools.json lacks $POOLC"
api POST /api/check '{}'; want 202 check
JOBC=$(field id)
wait_job "$JOBC"; has '"state":"succeeded"' "check job"
# admin.c rewrites the history with times at microsecond precision (okdiskd: shortest float);
# everything else of okdiskd's entries must stay byte-identical.
untime() { sed -E 's/"(started|finished|updated)_at":[0-9.]+/"\1_at":T/g'; }
for id in 92efea7694c703d7 3d4aa0fc7fa7f9b7; do
  sed 's/},{"id"/}\n{"id"/g' "$COMPAT/jobs.json" | grep "\"id\":\"$id\"" | sed 's/^\[//; s/\]$//; s/,$//' | untime > "$W/entry"
  untime < "$S/jobs.json" | grep -qF "$(cat "$W/entry")" || fail "okdiskd's job $id changed in jobs.json"
done
ok "writes land in okdiskd's files: catalog (dir, shared dir), pools.json, jobs.json (okdiskd's entries kept, times at us precision)"

stop_native
! ls -d "$S"/tmp/run.* > /dev/null 2>&1 || fail "run directory left behind"
for n in $(cd "$S" && ls -A); do
  case $n in .okdisk-service | service.lock | service.json | jobs.json | pools.json | pool-ops.json | candidates | tmp) ;;
  *) fail "unexpected entry in the service directory: $n" ;; esac
done
cmp -s "$COMPAT/service.json" "$S/service.json" && cmp -s "$COMPAT/.okdisk-service" "$S/.okdisk-service" ||
  fail "service.json or the marker changed"
ok "SIGTERM: exit 0, run directory removed, only okdiskd's names in the service directory"

start_native --state "$L/state" --service-dir "$S"
api GET /api/jobs; has "\"id\":\"$JOBC\"" "reopened history"
api GET /api/pools; want 200 pools; has "\"id\":\"$POOLC\"" "reopened pools"
api GET /admin/files/v1/dirs; want 200 "dirs"; has "\"id\":\"$DIRC\"" "reopened dirs"
stop_native
ok "reopened by the native daemon: history, pools, directories"

sed 's/"state":"succeeded"/"state":"running"/' "$COMPAT/jobs.json" > "$S/jobs.json"
start_native --state "$L/state" --service-dir "$S"
api GET /api/jobs/92efea7694c703d7; has '"state":"failed"' interrupted; has '"error":"interrupted"' interrupted
stop_native
ok "a job left running is recorded as interrupted, as okdiskd does"

layout "$W/d2" default
start_native --state "$W/d2/state"
api GET /api/status; has "\"service_dir\":\"$W/d2/state.service\"" "default service directory"
api POST /api/dirs '{"name":"plain","replicas":1}'; want 200 "mkdir (default layout)"
api POST /api/dirs '{"name":"p","mode":"shared"}'; want 200 "shared directory in the default layout"
api GET /api/pools; want 200 "pools in the default layout"; has '"name":"p"' "pools in the default layout"
grep -q '"name": "p"' "$W/d2/state.service/pools.json" || fail "pools.json not in <state>.service"
[ ! -e "$W/d2/service" ] || fail "a ROOT/service directory was created"
stop_native
ok "default layout (<state>.service) is served with shared directories kept in <state>.service"

# ---- 3b. crash recovery: legacy jobs.json.tmp & stale run.XXXXXX staging cleanup ------------------
# Legacy jobs.json.tmp (regular, user-owned) does not block restart and is never authoritative.
R1=$W/rec-jobs
layout "$R1"
printf '[{"id":"bbbbbbbbbbbbbbbb","kind":"check","state":"succeeded"}]' > "$R1/service/jobs.json.tmp"
printf 'partial-interrupted' > "$R1/service/.tmp-interrupted"
start_native --state "$R1/state" --service-dir "$R1/service"
api GET /api/jobs; want 200 "jobs with jobs.json.tmp"
has '"id":"92efea7694c703d7"' "authoritative jobs.json kept"
! grep -qF '"id":"bbbbbbbbbbbbbbbb"' "$W/body" || fail "jobs.json.tmp treated as authoritative"
api POST /api/check '{}'; want 202 "check with legacy tmp"; JOBR=$(field id); wait_job "$JOBR"
stop_native
rm "$R1/service/jobs.json"
printf '[{"id":"cccccccccccccccc","kind":"check","state":"succeeded"}]' > "$R1/service/jobs.json.tmp"
start_native --state "$R1/state" --service-dir "$R1/service"
api GET /api/jobs; want 200 "jobs when jobs.json missing"
has '"jobs":\[\]' "empty jobs when jobs.json absent despite jobs.json.tmp"
stop_native
ok "interrupted job save (.tmp-* and legacy jobs.json.tmp) never blocks restart or becomes authoritative"

# Crashed run.XXXXXX staging cleanup under exclusive lock: cleans only provably daemon-owned runs
# and known staging files; never follows symlinks or deletes unrelated/user/hardlinked files.
R2=$W/rec-stage
layout "$R2"
RS=$R2/service
start_native --state "$R2/state" --service-dir "$RS"
CRUN=$(ls -d "$RS"/tmp/run.* | head -n 1)
[ -d "$CRUN" ] && [ -f "$CRUN/.okdisk-native-run" ] || fail "run dir lacks ownership marker"
kill -KILL "$SRV_PID"; wait "$SRV_PID" 2> /dev/null || :; SRV_PID=
[ -d "$CRUN" ] || fail "crashed run dir vanished unexpectedly"
mkdir -m 700 -p "$CRUN/files/uploads" "$CRUN/files/downloads/dl-abc123" "$CRUN/files/downloads/xf-987654" \
  "$CRUN/dav" "$CRUN/pool"
printf 'stale-up' > "$CRUN/files/uploads/up-123456"
printf 'stale-patch' > "$CRUN/files/uploads/patch-0123456789abcdef0123456789abcdef"
printf 'stale-dl' > "$CRUN/files/downloads/dl-abc123/out"
printf 'stale-xf' > "$CRUN/files/downloads/xf-987654/out"
printf 'stale-dav1' > "$CRUN/dav/i.abcdef"
printf 'stale-dav2' > "$CRUN/dav/o.1234.5.67890"
printf 'stale-pool1' > "$CRUN/pool/x-0123456789abcdef0123456789abcdef"
printf 'stale-pool2' > "$CRUN/pool/xfer-0123456789abcdef0123456789abcdef"
# Safety decoys that MUST NOT be deleted or followed:
mkdir -m 700 "$RS/tmp/run.user01" && printf 'user-unmarked\n' > "$RS/tmp/run.user01/keep.txt"
mkdir -m 700 "$R2/outside-target" && printf 'okdisk-native staging run\n' > "$R2/outside-target/.okdisk-native-run" &&
  printf 'outside-secret\n' > "$R2/outside-target/secret.txt"
ln -s "$R2/outside-target" "$RS/tmp/run.symlnk"
printf 'keep-root\n' > "$RS/tmp/keep-me.txt"
printf 'outside-file\n' > "$R2/outside-file.txt"
mkdir -m 700 -p "$RS/tmp/run.mixed1/files/uploads"
printf 'okdisk-native staging run\n' > "$RS/tmp/run.mixed1/.okdisk-native-run"
printf 'clean-me' > "$RS/tmp/run.mixed1/files/uploads/up-654321"
printf 'user-note\n' > "$RS/tmp/run.mixed1/files/uploads/user-note.txt"
ln -s "$R2/outside-file.txt" "$RS/tmp/run.mixed1/files/uploads/up-symlnk"
ln "$R2/outside-file.txt" "$RS/tmp/run.mixed1/files/uploads/up-hardlk"
# Under a held lock, nothing is cleaned:
sh -c 'exec 9<>"$1" && flock 9 && exec sleep 30' sh "$RS/service.lock" > /dev/null 2>&1 &
HOLD_PID=$!
i=0; while flock -n "$RS/service.lock" true 2> /dev/null; do i=$((i + 1)); [ $i -le 100 ] || fail "flock"; sleep 0.05; done
rc=0; "$BIN" --existing --cli "$CLI" --admin-port 0 --state "$R2/state" --service-dir "$RS" > "$W/o" 2> "$W/e" || rc=$?
[ "$rc" = 2 ] && [ -d "$CRUN" ] && [ -f "$CRUN/files/uploads/up-123456" ] || fail "cleaned without service lock"
kill "$HOLD_PID"; wait "$HOLD_PID" 2> /dev/null || :; HOLD_PID=
# Restart acquires lock, cleans crashed CRUN and up-654321, preserves every decoy:
start_native --state "$R2/state" --service-dir "$RS"
[ ! -e "$CRUN" ] || fail "crashed daemon run dir was not cleaned: $CRUN"
[ ! -e "$RS/tmp/run.mixed1/files/uploads/up-654321" ] || fail "known staging file inside mixed run not cleaned"
[ "$(cat "$RS/tmp/run.user01/keep.txt")" = "user-unmarked" ] || fail "unmarked run.user01 touched"
[ -L "$RS/tmp/run.symlnk" ] && [ "$(cat "$R2/outside-target/secret.txt")" = "outside-secret" ] || fail "symlink run dir followed or removed"
[ "$(cat "$RS/tmp/keep-me.txt")" = "keep-root" ] || fail "tmp/keep-me.txt touched"
[ "$(cat "$RS/tmp/run.mixed1/files/uploads/user-note.txt")" = "user-note" ] || fail "user file inside run dir touched"
[ -L "$RS/tmp/run.mixed1/files/uploads/up-symlnk" ] && [ "$(cat "$R2/outside-file.txt")" = "outside-file" ] || fail "staging symlink followed or removed"
[ -f "$RS/tmp/run.mixed1/files/uploads/up-hardlk" ] && [ "$(cat "$R2/outside-file.txt")" = "outside-file" ] || fail "hardlinked file removed"
[ -d "$RS/tmp/uploads" ] && [ -d "$RS/tmp/downloads" ] || fail "okdiskd tmp/{uploads,downloads} removed"
stop_native
ok "stale daemon run.XXXXXX cleaned under lock; unmarked runs, symlinks, hardlinks and user files preserved"

# ---- 4. Go -> C -> Go (only with OKDISKD) ---------------------------------------------------------
if [ -z "$OKDISKD" ]; then
  echo "existing.sh: passed ($PASS checks; Go round trip skipped: set OKDISKD=/abs/okdiskd)"
  exit 0
fi
[ -x "$OKDISKD" ] || fail "OKDISKD is not executable: $OKDISKD"
G=$W/go
mkdir -p "$G/disks/a" "$G/disks/b"
GS=$G/service
GARGS="--state $G/state --service-dir $GS"
printf 'hello from go\n' > "$W/hello"
head -c 300000 /dev/urandom > "$W/blob"

# Go creates everything.
# shellcheck disable=SC2086
start_go $GARGS
api POST /api/stores "{\"path\":\"$G/disks/a\"}"; want 200 "go: store a"
api POST /api/stores "{\"path\":\"$G/disks/b\"}"; want 200 "go: store b"
api POST /api/dirs '{"name":"docs","replicas":2}'; want 200 "go: mkdir"
DOCS=$(field id)
api POST /api/dirs '{"name":"media","mode":"shared"}'; want 200 "go: shared"
MEDIA=$(field id)
req PUT "/admin/files/v1/dirs/$DOCS/files/hello.txt" --data-binary @"$W/hello"; want 201 "go: upload"
req PUT "/admin/files/v1/dirs/$MEDIA/files/a/blob.bin" --data-binary @"$W/blob"; want 201 "go: upload to shared"
api PUT /api/share '{"enabled":false,"host":"127.0.0.1","port":8773,"writable":false,"backend":"native"}'; want 200 "go: share config"
api POST /api/check '{}'; want 202 "go: check"; JOBG=$(field id); wait_job "$JOBG"; has '"state":"succeeded"' "go: check"
stop_go
ok "okdiskd made the layout: 2 stores, a replicated and a shared directory, files, service.json, a job"

# Lock, both ways.
# shellcheck disable=SC2086
start_go $GARGS
rc=0; "$BIN" --existing --cli "$CLI" --admin-port 0 $GARGS > "$W/o" 2> "$W/e" || rc=$?
[ "$rc" = 2 ] && grep -q "already using" "$W/e" || fail "native next to a running okdiskd: exit $rc ($(cat "$W/e"))"
stop_go
snap "$G" > "$W/g1"
# shellcheck disable=SC2086
start_native $GARGS
rc=0; "$OKDISKD" --cli "$CLI" --admin-port 0 $GARGS > "$W/o" 2> "$W/e" || rc=$?
[ "$rc" = 2 ] && grep -q "another okdiskd is already using" "$W/e" || fail "okdiskd next to native: exit $rc ($(cat "$W/e"))"
ok "service.lock excludes both ways: okdiskd running -> native exit 2; native running -> okdiskd exit 2"

# A reading native session changes no byte.
api GET /api/status; want 200 "c: status"; has "\"id\":\"$DOCS\"" "c: docs"
api GET /api/pools; want 200 "c: pools"; has "\"id\":\"$MEDIA\"" "c: media"; has '"loaded":true' "c: registry"
api GET /api/jobs; has "\"id\":\"$JOBG\"" "c: okdiskd's job"
api GET /admin/bin; want 200 "c: bin"
stop_native
snap "$G" > "$W/g2"
cmp -s "$W/g1" "$W/g2" || fail "a reading native session changed bytes: $(diff "$W/g1" "$W/g2" | head -5)"
ok "native reads okdiskd's catalog, pools, jobs and bin; every file byte-identical afterwards"

# Native writes.
# shellcheck disable=SC2086
start_native $GARGS
api POST /api/dirs '{"name":"fromc","replicas":1}'; want 200 "c: mkdir"; FROMC=$(field id)
api POST /api/dirs '{"name":"poolc","mode":"shared"}'; want 200 "c: shared"; POOLC=$(field id)
api POST /api/check '{}'; want 202 "c: check"; JOBC=$(field id); wait_job "$JOBC"; has '"state":"succeeded"' "c: check"
stop_native
ok "native wrote a directory, a shared directory (pools.json) and a job (jobs.json)"

# Go reopens, reads native's writes and writes on top of them.
# shellcheck disable=SC2086
start_go $GARGS
api GET /api/status; has "\"id\":\"$FROMC\"" "go: fromc"; has "\"id\":\"$POOLC\"" "go: poolc"
api GET /api/pools; want 200 "go: pools"; has "\"id\":\"$POOLC\"" "go: poolc registered"; has "\"id\":\"$MEDIA\"" "go: media"
grep -q '"pool_registry":{[^}]*"error"' "$W/body" && fail "go: registry error" || :
api GET /api/jobs; has "\"id\":\"$JOBC\"" "go: native's job"; has "\"id\":\"$JOBG\"" "go: own job"
req GET "/admin/files/v1/dirs/$DOCS/files/hello.txt"; want 200 "go: read"; cmp -s "$W/body" "$W/hello" || fail "go: hello.txt"
req GET "/admin/files/v1/dirs/$MEDIA/files/a/blob.bin"; want 200 "go: read blob"; cmp -s "$W/body" "$W/blob" || fail "go: blob"
req PUT "/admin/files/v1/dirs/$POOLC/files/x/again.txt" --data-binary @"$W/hello"; want 201 "go: write into native's pool"
api POST /api/check '{}'; want 202 "go: check 2"; JOBG2=$(field id); wait_job "$JOBG2"; has '"state":"succeeded"' "go: check 2"
stop_go
! grep -q "ERROR" "$W/go.err" || fail "okdiskd logged errors: $(grep ERROR "$W/go.err" | head -3)"
ok "okdiskd reopened native's writes (dirs, pools.json, jobs.json), read files, wrote into native's pool"

# Native reopens once more.
# shellcheck disable=SC2086
start_native $GARGS
api GET /api/jobs; has "\"id\":\"$JOBG2\"" "c: okdiskd's second job"
api GET /api/pools; has "\"id\":\"$POOLC\"" "c: poolc"
api GET /admin/files/v1/dirs; has "\"id\":\"$POOLC\"" "c: poolc listed"; has '"name":"poolc"' "c: poolc listed"
# Crash C (SIGKILL) leaving tmp/run.XXXXXX and plant jobs.json.tmp + .tmp-*; both C and Go recover.
GCRUN=$(ls -d "$GS"/tmp/run.* | head -n 1)
kill -KILL "$SRV_PID"; wait "$SRV_PID" 2> /dev/null || :; SRV_PID=
[ -d "$GCRUN" ] && [ -f "$GCRUN/.okdisk-native-run" ] || fail "Go roundtrip: crashed run dir missing"
mkdir -m 700 -p "$GCRUN/files/uploads" && printf 'crashed' > "$GCRUN/files/uploads/up-123456"
printf '[{"id":"dddddddddddddddd","kind":"check","state":"succeeded"}]' > "$GS/jobs.json.tmp"
printf 'partial' > "$GS/.tmp-crash1"
# shellcheck disable=SC2086
start_native $GARGS
[ ! -e "$GCRUN" ] || fail "Go roundtrip: C restart did not clean crashed run dir"
api GET /api/jobs; has "\"id\":\"$JOBG2\"" "c after crash"; ! grep -qF '"id":"dddddddddddddddd"' "$W/body" || fail "jobs.json.tmp authoritative"
GCRUN2=$(ls -d "$GS"/tmp/run.* | head -n 1)
kill -KILL "$SRV_PID"; wait "$SRV_PID" 2> /dev/null || :; SRV_PID=
[ -d "$GCRUN2" ] || fail "second crashed run dir missing"
# Go restarts cleanly after C crash + jobs.json.tmp + .tmp-*
# shellcheck disable=SC2086
start_go $GARGS
api GET /api/jobs; has "\"id\":\"$JOBG2\"" "go after c crash"; ! grep -qF '"id":"dddddddddddddddd"' "$W/body" || fail "go: jobs.json.tmp authoritative"
[ ! -e "$GCRUN2" ] || fail "go did not clear tmp"
stop_go
# C restarts cleanly after Go
# shellcheck disable=SC2086
start_native $GARGS
api GET /api/jobs; has "\"id\":\"$JOBG2\"" "c after go recovery"
stop_native
ok "native reopened okdiskd's writes and both C and Go recover cleanly after SIGKILL (staging + jobs temp)"

echo "existing.sh: passed ($PASS checks, Go round trip included)"

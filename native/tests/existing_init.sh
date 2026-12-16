#!/bin/sh
# native/tests/existing_init.sh - okdisk-native started with okdiskd's command line alone (no
# --existing; native/EXISTING.md "Same command line as okdiskd"), on fresh synthetic data only.
#   BIN=/abs/okdisk-native CLI=/abs/okdiskctl sh native/tests/existing_init.sh          (native-check: no Go)
#   BIN=... CLI=... OKDISKD=/abs/okdiskd sh native/tests/existing_init.sh               (+ okdiskd's own layout)
# Proves: a missing or empty service directory gets okdiskd's fresh layout (lock first), a missing
# state directory is created, okdiskctl reads what the daemon wrote and the daemon serves what
# okdiskctl wrote (no conversion), restart on the same port and a busy port, the lock, a half-made
# directory is completed, and every foreign or damaged directory is refused with every byte and
# mtime unchanged. With OKDISKD the fresh layouts of both daemons are compared and each opens the
# other's. Daemons listen on 127.0.0.1 only (numeric URL from their first line, --noproxy); no
# listener or share is enabled. Everything lives in a fresh mktemp directory under
# build/native/work, removed on success and kept for inspection on failure.
set -eu
umask 077

: "${BIN:?BIN=/abs/path/to/okdisk-native}" "${CLI:?CLI=/abs/path/to/okdiskctl}"
OKDISKD=${OKDISKD:-}
case $BIN$CLI in /*/*) ;; *) echo "existing_init.sh: BIN and CLI must be absolute" >&2; exit 2 ;; esac
case $OKDISKD in "" | /*) ;; *) echo "existing_init.sh: OKDISKD must be absolute" >&2; exit 2 ;; esac
COMPAT=$PWD/native/compat/state/service
[ -f "$COMPAT/.okdisk-service" ] || { echo "existing_init.sh: run from the repository root" >&2; exit 2; }
mkdir -p build/native/work
W=$(mktemp -d "$PWD/build/native/work/init.XXXXXX")
W=$(cd "$W" && pwd -P)
PASS=0 SRV_PID= HOLD_PID= PORT_PID= URL=

cleanup() {
  rc=$?
  for p in $SRV_PID $HOLD_PID $PORT_PID; do kill -KILL "$p" 2>/dev/null || :; wait "$p" 2>/dev/null || :; done
  if [ "$rc" = 0 ]; then rm -rf "$W"; else echo "existing_init.sh: FAILED (work dir kept: $W)" >&2; fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP

fail() {
  echo "FAIL: $*" >&2
  [ ! -s "$W/srv.err" ] || sed 's/^/  srv.err: /' "$W/srv.err" | tail -8 >&2
  exit 1
}
ok() { PASS=$((PASS + 1)); echo "ok $PASS - $*"; }
gone() { case $(ps -o stat= -p "$1" 2>/dev/null) in "" | Z*) return 0 ;; *) return 1 ;; esac; }

# tree DIR: every entry (type, mode, size) and every file's SHA-256, without this run's tmp/run.*
tree() {
  (cd "$1" && find . -path './tmp/run.*' -prune -o -printf '%p %y %m %s\n' | LC_ALL=C sort &&
    find . -path './tmp/run.*' -prune -o -type f -print | LC_ALL=C sort | while read -r f; do sha256sum "$f"; done)
}
# snap DIR: the same with mtimes, for "nothing changed" (service tmp/ left out: okdiskd clears it)
snap() {
  (cd "$1" && find . -path '*service/tmp' -prune -o -printf '%p %y %m %s %T@\n' | LC_ALL=C sort &&
    find . -path '*service/tmp' -prune -o -type f -print | LC_ALL=C sort | while read -r f; do sha256sum "$f"; done)
}

# The fresh layout okdiskd writes (linux/server/app.go NewService), as `tree` lists it.
FRESH='. d 700 4096
./.okdisk-service f 600 26
./candidates d 700 4096
./service.lock f 600 0
./tmp d 700 4096
./tmp/downloads d 700 4096
./tmp/uploads d 700 4096'
fresh_ok() { # NAME SERVICE_DIR
  printf '%s\n' "$FRESH" > "$W/want"
  # entries only (the hashes are checked below); a directory's size is the filesystem's business
  tree "$2" | grep -v '^[0-9a-f]\{64\} ' | sed 's/ d \([0-7]*\) [0-9]*$/ d \1 4096/' > "$W/tree2"
  cmp -s "$W/want" "$W/tree2" || fail "$1: not okdiskd's fresh layout: $(diff "$W/want" "$W/tree2" | head -8)"
  printf 'okdiskd service directory\n' | cmp -s - "$2/.okdisk-service" || fail "$1: marker bytes"
}

# start_c ARGS...: okdisk-native with okdiskd's flags alone; URL and PORT from its first line.
start_c() {
  : > "$W/srv.out"
  "$BIN" --cli "$CLI" --admin-port 0 "$@" > "$W/srv.out" 2> "$W/srv.err" < /dev/null &
  SRV_PID=$!
  wait_url "$SRV_PID" 'okdisk-native'
}
start_go() {
  : > "$W/srv.out"
  "$OKDISKD" --cli "$CLI" --admin-port 0 "$@" > "$W/srv.out" 2> "$W/srv.err" < /dev/null &
  SRV_PID=$!
  wait_url "$SRV_PID" 'okdiskd'
}
wait_url() {
  i=0
  while [ "$(wc -l < "$W/srv.out")" -lt 1 ]; do
    i=$((i + 1))
    [ $i -le 300 ] || fail "$2 printed no URL"
    kill -0 "$1" 2>/dev/null || fail "$2 exited early"
    sleep 0.05
  done
  line=$(head -n 1 "$W/srv.out")
  URL=$(printf '%s\n' "$line" | sed -n "s|^$2: admin site \(http://127\.0\.0\.1:[1-9][0-9]*\)/\$|\1|p")
  [ -n "$URL" ] || fail "bad first line: $line"
  PORT=${URL##*:}
}
stop() { # [WANT]: SIGTERM, then the exit status within 15 s
  kill -TERM "$SRV_PID"
  i=0
  while kill -0 "$SRV_PID" 2>/dev/null && ! gone "$SRV_PID"; do
    i=$((i + 1)); [ $i -le 300 ] || fail "daemon did not stop within 15 s"; sleep 0.05
  done
  rc=0; wait "$SRV_PID" || rc=$?
  SRV_PID=
  [ "$rc" = "${1:-0}" ] || fail "exit status $rc, want ${1:-0}"
}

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
locked() { ! flock -n "$1/service.lock" true 2>/dev/null; }

# refused NAME DIR PATTERN ARGS...: okdiskd's flags alone exit 2 with PATTERN on stderr, print
# nothing on stdout, and DIR is unchanged entry by entry, byte by byte, mtime by mtime.
refused() {
  name=$1 d=$2 pat=$3
  shift 3
  snap "$d" > "$W/before"
  rc=0
  timeout -s KILL 60 "$BIN" --cli "$CLI" --admin-port 0 "$@" > "$W/r.out" 2> "$W/r.err" < /dev/null || rc=$?
  [ "$rc" = 2 ] || fail "$name: exit $rc, want 2 ($(cat "$W/r.err"))"
  [ ! -s "$W/r.out" ] || fail "$name: printed $(cat "$W/r.out")"
  grep -q -- "$pat" "$W/r.err" || fail "$name: stderr lacks '$pat': $(cat "$W/r.err")"
  snap "$d" > "$W/after"
  cmp -s "$W/before" "$W/after" || fail "$name: something changed: $(diff "$W/before" "$W/after" | head -5)"
}

printf 'hello from the native daemon\n' > "$W/hello"
head -c 200000 /dev/urandom > "$W/blob"

# ---- 1. C first: nothing exists yet ---------------------------------------------------------------
A=$W/a
mkdir -p "$A/disks/1" "$A/disks/2"
start_c --state "$A/state"
P1=$PORT
fresh_ok "C first" "$A/state.service"
[ -d "$A/state" ] && [ "$(stat -c %a "$A/state")" = 700 ] || fail "state directory not created 0700"
locked "$A/state.service" || fail "service.lock not held"
grep -q '(new okdiskd layout)' "$W/srv.err" || fail "no 'new okdiskd layout' in the log"
api GET /api/status; want 200 status; has '"initialized":false' status; has "\"service_dir\":\"$A/state.service\"" status
ok "missing state and <state>.service: okdiskd's fresh layout (0700, marker, lock, candidates, tmp/uploads, tmp/downloads), lock held"

rc=0; "$BIN" --cli "$CLI" --admin-port 0 --state "$A/state" > "$W/o" 2> "$W/e" || rc=$?
[ "$rc" = 2 ] && grep -q "already using" "$W/e" || fail "second daemon: exit $rc ($(cat "$W/e"))"
rc=0; "$BIN" --existing --cli "$CLI" --admin-port 0 --state "$A/state" > "$W/o" 2> "$W/e" || rc=$?
[ "$rc" = 2 ] && grep -q "already using" "$W/e" || fail "second daemon (--existing): exit $rc"
ok "a second daemon (with or without --existing) is refused by the lock"

api POST /api/stores "{\"path\":\"$A/disks/1\"}"; want 200 "store 1"
api POST /api/stores "{\"path\":\"$A/disks/2\"}"; want 200 "store 2"
api POST /api/dirs '{"name":"docs","replicas":2}'; want 200 mkdir
DOCS=$(field id)
req PUT "/admin/files/v1/dirs/$DOCS/files/sub/hello.txt" --data-binary @"$W/hello"; want 201 upload
req PUT "/admin/files/v1/dirs/$DOCS/files/blob.bin" --data-binary @"$W/blob"; want 201 "upload blob"
stop
! ls -d "$A"/state.service/tmp/run.* > /dev/null 2>&1 || fail "run directory left behind"
ok "stores, a dir and files written through the admin site; SIGTERM: exit 0"

# okdiskctl (the CLI both daemons use) reads it all as it is: no conversion, no daemon needed
"$CLI" --state "$A/state" status > "$W/st.json" || fail "okdiskctl status"
grep -q '"initialized":true' "$W/st.json" && grep -q "\"$DOCS\"" "$W/st.json" || fail "okdiskctl status: $(head -c 300 "$W/st.json")"
"$CLI" --state "$A/state" get "$DOCS" sub/hello.txt "$W/got" > /dev/null || fail "okdiskctl get"
cmp -s "$W/got" "$W/hello" || fail "okdiskctl get: different bytes"
"$CLI" --state "$A/state" get "$DOCS" blob.bin "$W/got" > /dev/null && cmp -s "$W/got" "$W/blob" || fail "okdiskctl get blob"
"$CLI" --state "$A/state" check > "$W/check.json" || fail "okdiskctl check: $(head -c 300 "$W/check.json")"
printf 'from the cli\n' > "$W/cli.txt"
"$CLI" --state "$A/state" put "$DOCS" cli.txt "$W/cli.txt" > /dev/null || fail "okdiskctl put"
ok "okdiskctl reads (status, get, check) and writes (put) the daemon's catalog directly"

# ---- 2. restart on the same port, a busy port -----------------------------------------------------
snap "$A" > "$W/s0"
start_c --state "$A/state" --admin-port "$P1"
[ "$PORT" = "$P1" ] || fail "restart: port $PORT, want $P1"
! grep -q '(new okdiskd layout)' "$W/srv.err" || fail "restart: layout made again"
req GET "/admin/files/v1/dirs/$DOCS/files/cli.txt"; want 200 "read okdiskctl's file"; cmp -s "$W/body" "$W/cli.txt" || fail "cli.txt"
req GET "/admin/files/v1/dirs/$DOCS/files/sub/hello.txt"; want 200 "read back"; cmp -s "$W/body" "$W/hello" || fail "hello.txt"
stop
snap "$A" > "$W/s1"
cmp -s "$W/s0" "$W/s1" || fail "a reading restart changed bytes: $(diff "$W/s0" "$W/s1" | head -5)"
ok "restart on the same port $P1: the daemon serves okdiskctl's file; a reading session changes no byte"

B=$W/b
mkdir -p "$B"
start_c --state "$B/state"
PORT_PID=$SRV_PID SRV_PID=
BUSY=$PORT
snap "$A" > "$W/s0"
rc=0; "$BIN" --cli "$CLI" --state "$A/state" --admin-port "$BUSY" > "$W/o" 2> "$W/e" < /dev/null || rc=$?
[ "$rc" = 2 ] && grep -q "cannot listen on 127.0.0.1:$BUSY" "$W/e" || fail "busy port: exit $rc ($(cat "$W/e"))"
snap "$A" > "$W/s1"
cmp -s "$W/s0" "$W/s1" || fail "busy port changed bytes"
! ls -d "$A"/state.service/tmp/run.* > /dev/null 2>&1 || fail "busy port: run directory left behind"
SRV_PID=$PORT_PID PORT_PID=; stop
ok "a busy admin port: exit 2, nothing changed, no run directory left"

# ---- 3. other fresh starts ------------------------------------------------------------------------
E=$W/e1
mkdir -p "$E/svc"; chmod 755 "$E/svc"
start_c --state "$E/state" --service-dir "$E/svc"
fresh_ok "empty service directory" "$E/svc"
stop
ok "an empty service directory (0755) gets the fresh layout and mode 0700, as okdiskd"

H=$W/half
mkdir -m 700 "$H" "$H/svc"; : > "$H/svc/service.lock"; printf 'okdiskd service dir' > "$H/svc/.tmp-123"
start_c --state "$H/state" --service-dir "$H/svc"
stop
[ "$(cat "$H/svc/.tmp-123")" = 'okdiskd service dir' ] || fail "half made: .tmp leftover changed"
rm "$H/svc/.tmp-123"
fresh_ok "half made" "$H/svc"
ok "a half-made service directory (service.lock and a .tmp-* leftover only) is completed; the leftover kept"

# Marker-only leftover (interrupted empty-dir init between .okdisk-service and service.lock):
M=$W/markeronly
mkdir -m 700 "$M" "$M/svc"
printf 'okdiskd service directory\n' > "$M/svc/.okdisk-service"
start_c --state "$M/state" --service-dir "$M/svc"
stop
fresh_ok "marker-only" "$M/svc"
# Interrupted atomic sibling bootstrap (orphan .okdisk-init-* in parent while target is missing):
IB=$W/interrupted-boot
mkdir -m 700 "$IB" "$IB/.okdisk-init-abc123"
printf 'okdiskd service directory\n' > "$IB/.okdisk-init-abc123/.okdisk-service"
: > "$IB/.okdisk-init-abc123/service.lock"
start_c --state "$IB/state" --service-dir "$IB/svc"
stop
fresh_ok "after orphan sibling" "$IB/svc"
# No sibling temp directory left after normal fresh start:
! ls -d "$IB"/.okdisk-init-* > /dev/null 2>&1 || [ "$(ls -d "$IB"/.okdisk-init-*)" = "$IB/.okdisk-init-abc123" ] ||
  fail "extra .okdisk-init-* sibling left behind"
ok "interrupted bootstrap recovery: marker-only dir and orphan sibling both allow clean C restart"

# the CLI first: a catalog made with okdiskctl alone (no daemon yet), then the daemon
K=$W/cli
mkdir -p "$K/disks/1"
"$CLI" --state "$K/state" register "$K/disks/1" > /dev/null
"$CLI" --state "$K/state" mkdir photos 1 > "$W/mk.json"
PHOTOS=$(sed -n 's/.*"id":"\([0-9a-f]*\)".*/\1/p' "$W/mk.json" | head -n 1)
[ -n "$PHOTOS" ] || fail "okdiskctl mkdir: $(cat "$W/mk.json")"
"$CLI" --state "$K/state" put "$PHOTOS" a/b.bin "$W/blob" > /dev/null
db=$(sha256sum < "$K/state/okdisk.db")
start_c --state "$K/state"
fresh_ok "CLI first" "$K/state.service"
req GET "/admin/files/v1/dirs/$PHOTOS/files/a/b.bin"; want 200 "CLI first: read"; cmp -s "$W/body" "$W/blob" || fail "CLI first: bytes"
stop
[ "$(sha256sum < "$K/state/okdisk.db")" = "$db" ] || fail "CLI first: a reading session changed okdisk.db"
ok "okdiskctl first (register, mkdir, put): the daemon adds only the service layout and serves the files"

# okdiskd made the service directory but no store was ever registered (the state does not exist)
G=$W/gsvc
mkdir -m 700 "$G" "$G/service" "$G/service/candidates" "$G/service/tmp" "$G/service/tmp/uploads" "$G/service/tmp/downloads"
cp "$COMPAT/.okdisk-service" "$G/service/"; : > "$G/service/service.lock"
snap "$G" | grep -v "^\\.\\( \\|/state\\)\\| \\./state/" > "$W/s0"
start_c --state "$G/state" --service-dir "$G/service"
[ -d "$G/state" ] || fail "state directory not created"
stop
snap "$G" | grep -v "^\\.\\( \\|/state\\)\\| \\./state/" > "$W/s1"
cmp -s "$W/s0" "$W/s1" || fail "okdiskd's service directory changed: $(diff "$W/s0" "$W/s1" | head -5)"
ok "okdiskd's service directory without a state: the state directory is created, the service directory untouched"

# ---- 4. refused, nothing changed ------------------------------------------------------------------
R=$W/r
mkdir -p "$R/foreign" "$R/photos" "$R/disks/1"
printf 'mine\n' > "$R/foreign/notes.txt"
printf 'jpeg\n' > "$R/photos/img.jpg"
printf 'file\n' > "$R/file"
refused "foreign service directory" "$R" "is not empty and is not an okdiskd service directory" --state "$R/state" --service-dir "$R/foreign"
refused "service path is a file" "$R" "not a directory owned" --state "$R/state" --service-dir "$R/file"
refused "foreign state directory" "$R" "not an OKDisk state directory" --state "$R/photos"
refused "state below a missing parent" "$R" "only its last element may be missing" --state "$R/none/state"
refused "service below a missing parent" "$R" "only its last element may be missing" --state "$R/state" --service-dir "$R/none/svc"
refused "service inside the state" "$R" "must not contain one another" --state "$R/photos" --service-dir "$R/photos/svc"
[ ! -e "$R/state" ] && [ ! -e "$R/photos.service" ] && [ ! -e "$R/state.service" ] || fail "something was created"
cp -a "$A" "$R/a"
: > "$R/a/state.service/admin.token"
refused "marked, damaged (admin.token)" "$R" "would migrate" --state "$R/a/state"
rm "$R/a/state.service/admin.token"
printf 'something else\n' > "$R/a/state.service/.okdisk-service"
refused "foreign marker" "$R" "not an okdiskd service directory" --state "$R/a/state"
printf 'okdiskd service directory\n' > "$R/a/state.service/.okdisk-service"
: > "$R/a/state.service/notes.txt"
refused "unknown entry in a marked directory" "$R" "does not keep there" --state "$R/a/state"
rm "$R/a/state.service/notes.txt"
mkdir -m 700 "$R/marker-foreign"
printf 'okdiskd service directory\n' > "$R/marker-foreign/.okdisk-service"
: > "$R/marker-foreign/notes.txt"
refused "marker-only with foreign file (no lock)" "$R" "does not keep there" --state "$R/state" --service-dir "$R/marker-foreign"
ok "refused with every byte unchanged: foreign/file service dir, foreign state, missing parents, overlap, damaged okdiskd dirs"

mkdir -m 700 "$R/held"; : > "$R/held/service.lock"
sh -c 'exec 9<>"$1" && flock 9 && exec sleep 30' sh "$R/held/service.lock" > /dev/null 2>&1 &
HOLD_PID=$!
i=0
while flock -n "$R/held/service.lock" true 2> /dev/null; do
  i=$((i + 1)); [ $i -le 100 ] || fail "flock never took the lock"; sleep 0.05
done
refused "half made, lock held" "$R" "already using" --state "$R/state" --service-dir "$R/held"
kill "$HOLD_PID"; wait "$HOLD_PID" 2> /dev/null || :; HOLD_PID=
[ ! -e "$R/held/.okdisk-service" ] || fail "marker written without the lock"
ok "the lock comes first: a held service.lock refuses the start before the marker is written"

# a catalog with a shared directory never gets a new service directory (its registry is elsewhere)
S=$W/pool
mkdir -p "$S/disks/1" "$S/disks/2"
start_c --state "$S/state"
api POST /api/stores "{\"path\":\"$S/disks/1\"}"; want 200 "pool: store 1"
api POST /api/stores "{\"path\":\"$S/disks/2\"}"; want 200 "pool: store 2"
api POST /api/dirs '{"name":"media","mode":"shared"}'; want 200 "pool: shared directory"
stop
refused "shared directories, new service directory" "$S" "registry is in another service directory" --state "$S/state" --service-dir "$S/other"
[ ! -e "$S/other" ] || fail "a service directory was created for a catalog with shared directories"
start_c --state "$S/state"
api GET /api/pools; want 200 pools; has '"name":"media"' "pools reopened"
stop
ok "a catalog with shared directories is refused a new service directory; its own one still serves them"

# ---- 5. with okdiskd: the same fresh layout, each opens the other's -------------------------------
if [ -z "$OKDISKD" ]; then
  echo "existing_init.sh: passed ($PASS checks; okdiskd comparison skipped: set OKDISKD=/abs/okdiskd)"
  exit 0
fi
[ -x "$OKDISKD" ] || fail "OKDISKD is not executable: $OKDISKD"
X=$W/x
mkdir -p "$X/go" "$X/c"
start_go --state "$X/go/state"
stop
fresh_ok "okdiskd's own fresh layout" "$X/go/state.service"
tree "$X/go/state.service" > "$W/tgo"
start_c --state "$X/c/state"
stop
tree "$X/c/state.service" > "$W/tc"
cmp -s "$W/tgo" "$W/tc" || fail "fresh layouts differ: $(diff "$W/tgo" "$W/tc" | head -5)"
ok "okdiskd and okdisk-native make byte-identical fresh service layouts from the same flags"

start_c --state "$X/go/state"
mkdir -p "$X/disks/1"
api POST /api/stores "{\"path\":\"$X/disks/1\"}"; want 200 "C on okdiskd's layout: store"
api POST /api/dirs '{"name":"fromc","replicas":1}'; want 200 "C on okdiskd's layout: mkdir"; FROMC=$(field id)
req PUT "/admin/files/v1/dirs/$FROMC/files/hello.txt" --data-binary @"$W/hello"; want 201 "C: upload"
stop
start_go --state "$X/c/state"
mkdir -p "$X/disks/2"
api POST /api/stores "{\"path\":\"$X/disks/2\"}"; want 200 "okdiskd on C's layout: store"
api POST /api/dirs '{"name":"fromgo","replicas":1}'; want 200 "okdiskd on C's layout: mkdir"; FROMGO=$(field id)
stop
start_go --state "$X/go/state"
req GET "/admin/files/v1/dirs/$FROMC/files/hello.txt"; want 200 "okdiskd reads C's file"; cmp -s "$W/body" "$W/hello" || fail "bytes"
stop
start_c --state "$X/c/state"
api GET /api/status; has "\"id\":\"$FROMGO\"" "C reads okdiskd's dir"
stop
ok "okdisk-native opens okdiskd's fresh layout and okdiskd opens okdisk-native's; each reads the other's writes"

# Interrupted first initialization (SIGKILL during startup on missing and empty service dirs):
# C must NEVER leave a lock-only service directory that blocks Go from restarting.
IK=$W/ikill
mkdir -m 700 "$IK"
for n in 1 2 3 4 5; do
  T=$IK/m$n
  mkdir -m 700 "$T"
  "$BIN" --cli "$CLI" --admin-port 0 --state "$T/state" --service-dir "$T/svc" > "$W/k.out" 2> "$W/k.err" < /dev/null &
  KP=$!
  case $n in 1) ;; 2) sleep 0.005 ;; 3) sleep 0.015 ;; 4) sleep 0.03 ;; 5) sleep 0.06 ;; esac
  kill -KILL "$KP" 2> /dev/null || :
  wait "$KP" 2> /dev/null || :
  if [ -d "$T/svc" ] && [ -e "$T/svc/service.lock" ] && [ ! -e "$T/svc/.okdisk-service" ]; then
    fail "SIGKILL during missing-dir bootstrap $n left a lock-only service directory!"
  fi
  start_go --state "$T/state" --service-dir "$T/svc"
  stop
  start_c --state "$T/state" --service-dir "$T/svc"
  stop
done
# Also SIGKILL during pre-existing empty-dir bootstrap: never leaves lock-only dir
for n in 1 2 3; do
  T=$IK/e$n
  mkdir -m 700 "$T" "$T/svc"
  "$BIN" --cli "$CLI" --admin-port 0 --state "$T/state" --service-dir "$T/svc" > "$W/k.out" 2> "$W/k.err" < /dev/null &
  KP=$!
  case $n in 1) ;; 2) sleep 0.005 ;; 3) sleep 0.02 ;; esac
  kill -KILL "$KP" 2> /dev/null || :
  wait "$KP" 2> /dev/null || :
  if [ -e "$T/svc/service.lock" ] && [ ! -e "$T/svc/.okdisk-service" ]; then
    fail "SIGKILL during empty-dir bootstrap $n left a lock-only service directory!"
  fi
  start_go --state "$T/state" --service-dir "$T/svc"
  stop
  start_c --state "$T/state" --service-dir "$T/svc"
  stop
done
# Marker-only crash during empty-dir init: Go restarts cleanly, then C restarts cleanly
ME=$IK/marker-go
mkdir -m 700 "$ME" "$ME/svc"
printf 'okdiskd service directory\n' > "$ME/svc/.okdisk-service"
start_go --state "$ME/state" --service-dir "$ME/svc"
stop
start_c --state "$ME/state" --service-dir "$ME/svc"
stop
# Concurrent C + Go race on a missing service dir: never split-brain, both can reopen afterwards
RC=$IK/race
mkdir -m 700 "$RC"
: > "$W/rc_c.out"; : > "$W/rc_g.out"
"$BIN" --cli "$CLI" --admin-port 0 --state "$RC/state" --service-dir "$RC/svc" > "$W/rc_c.out" 2> "$W/rc_c.err" < /dev/null &
CP=$!
"$OKDISKD" --cli "$CLI" --admin-port 0 --state "$RC/state" --service-dir "$RC/svc" > "$W/rc_g.out" 2> "$W/rc_g.err" < /dev/null &
GP=$!
i=0
while [ $i -lt 200 ]; do
  if { [ -s "$W/rc_c.out" ] || [ -s "$W/rc_g.out" ]; } && { gone "$CP" || gone "$GP"; }; then break; fi
  i=$((i + 1)); sleep 0.05
done
c_up=0; g_up=0
[ -s "$W/rc_c.out" ] && c_up=1
[ -s "$W/rc_g.out" ] && g_up=1
for p in $CP $GP; do kill -TERM "$p" 2> /dev/null || :; done
for p in $CP $GP; do wait "$p" 2> /dev/null || :; done
[ $((c_up + g_up)) -eq 1 ] || fail "concurrent C+Go bootstrap: c_up=$c_up g_up=$g_up (want exactly 1)"
start_go --state "$RC/state" --service-dir "$RC/svc"
stop
start_c --state "$RC/state" --service-dir "$RC/svc"
stop
ok "interrupted bootstrap (SIGKILL + marker-only + concurrent C/Go race): never leaves lock-only dir, Go & C always restart"

echo "existing_init.sh: passed ($PASS checks, okdiskd comparison included)"

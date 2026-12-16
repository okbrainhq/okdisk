#!/bin/sh
# Focused safety tests of the native daemon's shared-directory (pool) module, against the real
# okdiskctl on a disposable pilot fixture (review of d8834c3):
#   1. start-up order and locks: pool_recover runs before the URL is printed; ROOT/service/
#      service.lock (okdiskd's lock) is held as well as ROOT/native/daemon.lock;
#   2. a registry/journal write whose rename happened but whose directory fsync failed: the new
#      state is adopted (memory = disk), nothing is rolled back, every later change is refused
#      until a restart, which recovers;
#   3. a drain's undo of a failed copy never removes the last good copy: the source must still
#      prove the copied size and SHA-256, a destination copy that predates the move is kept, and
#      a removed copy keeps its bin item;
#   and: /admin/bin rows of registered pool members go through the pool layer (by reserved name and by
#   registry), they and file writes wait for a pool operation holding a->data_mu, a missing
#   registry with member directories in the catalog is rebuilt from it, staging is the run's own.
#
#   BIN=/abs/okdisk-native CLI=/abs/okdiskctl sh native/tests/pool_safety.sh   (from the repo root)
#
# Faults come from the test hooks OKDISK_POOL_TEST_FAULT=POINT:N (reg_dirsync, jr_dirsync,
# drain_verify), OKDISK_POOL_TEST_HOLD=POINT:N:MARKER (waits until MARKER is removed) and
# OKDISK_POOL_TEST_PAUSE. Loopback only; the work directory is under build/ and removed on
# success (KEEP=1 keeps it). Needs sh, curl, sed, grep, cksum, flock.
set -u

die() { echo "pool_safety.sh: $*" >&2; FAILED=$((${FAILED:-0} + 1)); exit 2; }
[ -n "${BIN:-}" ] && [ -n "${CLI:-}" ] || die "set BIN and CLI (absolute paths)"
case $BIN in /*) ;; *) die "BIN must be absolute" ;; esac
case $CLI in /*) ;; *) die "CLI must be absolute" ;; esac
[ -x "$BIN" ] && [ -x "$CLI" ] || die "BIN and CLI must be executable files"
[ -f pilot/fixture.sh ] || die "run from the repository root"
command -v curl > /dev/null || die "curl is required"
command -v flock > /dev/null || die "flock (util-linux) is required"

mkdir -p build || die "cannot create build/"
BASE=$(cd build && pwd -P)
WORK=$(mktemp -d "$BASE/pool-safety.XXXXXX") || die "mktemp failed"
ROOT=$WORK/root
LOG=$WORK/server.log
PID=
URL=
N=0
FAILED=${FAILED:-0}
LOCKER=

cleanup() {
  if [ -n "$PID" ]; then kill -9 "$PID" 2> /dev/null; wait "$PID" 2> /dev/null; fi
  if [ -n "$LOCKER" ]; then rm -f "$WORK/holdlock"; kill "$LOCKER" 2> /dev/null; wait "$LOCKER" 2> /dev/null; fi
  if [ "$FAILED" = 0 ] && [ -z "${KEEP:-}" ]; then rm -rf "$WORK"; else echo "pool_safety.sh: kept $WORK for inspection" >&2; fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP

ok() { N=$((N + 1)); echo "ok $N - $1"; }
bad() { N=$((N + 1)); FAILED=$((FAILED + 1)); echo "not ok $N - $1"; [ -n "${BODY:-}" ] && echo "#   status $STATUS body: $(printf '%.600s' "$BODY")"; }
check() { if eval "$2"; then ok "$1"; else bad "$1"; fi; }

start() { # start [VAR=VALUE...]
  : > "$WORK/url"
  env "$@" OKDISK_POOL_RECONCILE_SECONDS=3600 OKDISK_POOL_DRAIN_RETRY_SECONDS=1 \
    "$BIN" --fixture "$ROOT" --cli "$CLI" --port 0 > "$WORK/url" 2>> "$LOG" &
  PID=$!
  i=0
  while [ $i -lt 100 ]; do
    URL=$(sed -n '1p' "$WORK/url")
    case $URL in http://127.0.0.1:[0-9]*/) return 0 ;; esac
    kill -0 "$PID" 2> /dev/null || break
    sleep 0.1
    i=$((i + 1))
  done
  die "the server did not print its URL (see $LOG)"
}

stop() { # stop [KILL]
  [ -n "$PID" ] || return 0
  kill -"${1:-TERM}" "$PID" 2> /dev/null
  i=0
  while kill -0 "$PID" 2> /dev/null && [ $i -lt 50 ]; do sleep 0.1; i=$((i + 1)); done
  kill -9 "$PID" 2> /dev/null
  wait "$PID" 2> /dev/null
  PID=
}

# req METHOD PATH [JSON_BODY] [curl args]: STATUS and BODY; /api/ and /admin/ get the admin header.
req() {
  m=$1 p=$2
  shift 2
  hdr=
  case $p in /api/* | /admin/*) hdr="X-OKDisk-Admin: 1" ;; esac
  if [ $# -gt 0 ] && [ -n "$1" ]; then
    b=$1
    shift
    STATUS=$(curl -s --noproxy 127.0.0.1 --globoff -m 30 -o "$WORK/body" -w '%{http_code}' -X "$m" \
      ${hdr:+-H "$hdr"} -H 'Content-Type: application/json' --data-binary "$b" "$@" "${URL%/}$p")
  else
    [ $# -gt 0 ] && shift
    STATUS=$(curl -s --noproxy 127.0.0.1 --globoff -m 30 -o "$WORK/body" -w '%{http_code}' -X "$m" \
      ${hdr:+-H "$hdr"} "$@" "${URL%/}$p")
  fi
  BODY=$(cat "$WORK/body" 2> /dev/null)
}

put() { # put POOL PATH CONTENT
  printf '%s' "$3" > "$WORK/upload"
  STATUS=$(curl -s --noproxy 127.0.0.1 --globoff -m 30 -o "$WORK/body" -w '%{http_code}' -X PUT \
    --data-binary @"$WORK/upload" "${URL%/}/v1/dirs/$1/files/$2")
  BODY=$(cat "$WORK/body" 2> /dev/null)
}

get() { # get POOL PATH
  STATUS=$(curl -s --noproxy 127.0.0.1 --globoff -m 30 -o "$WORK/body" -w '%{http_code}' "${URL%/}/v1/dirs/$1/files/$2")
  BODY=$(cat "$WORK/body" 2> /dev/null)
}

has() { case $BODY in *"$1"*) return 0 ;; esac; return 1; }
jstr() { printf '%s' "$BODY" | sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p" | sed -n 1p; }
core() { "$CLI" --state "$ROOT/state" "$@"; }
member_files() { core list "$1" | grep -o '"path":"[^"]*"' | sed 's/"path":"\(.*\)"/\1/'; }
# member POOL SEQ: the member's directory id (from the catalog's reserved name)
member() { core status | grep -o "\"id\":\"[0-9a-f]\{32\}\",\"name\":\"\.okdisk-pool/$1/$2/" | sed 's/"id":"\([0-9a-f]*\)".*/\1/' | sed -n 1p; }
plain_dir() { core status | grep -o "\"id\":\"[0-9a-f]\{32\}\",\"name\":\"$1\"" | sed 's/"id":"\([0-9a-f]*\)".*/\1/' | sed -n 1p; }
# bin_items DIR PATH: how many bin rows the core has for PATH of directory DIR
bin_items() { core trash-list | grep -o "\"dir\":\"$1\",\"dir_name\":\"[^\"]*\",\"path\":\"$2\"" | wc -l | tr -d ' '; }
bin_id() { core trash-list | grep -o "\"id\":\"[0-9a-f]*\",\"dir\":\"$1\",\"dir_name\":\"[^\"]*\",\"path\":\"$2\"" | sed 's/"id":"\([0-9a-f]*\)".*/\1/' | sed -n 1p; }
wait_file() { i=0; while [ ! -s "$1" ] && [ $i -lt 150 ]; do sleep 0.1; i=$((i + 1)); done; [ -s "$1" ]; }
poll() { t=$(($1 * 10)); i=0; while [ $i -lt $t ]; do eval "$2" && return 0; sleep 0.1; i=$((i + 1)); done; return 1; }
drain_state() { req GET "/api/pools/$1/drain"; jstr state; }
member_has() { member_files "$1" | grep -qx "$2"; }
member_bytes() { core get "$1" "$2" "$WORK/got" > /dev/null 2>&1 && cat "$WORK/got"; }

# ---------------- fixture ----------------

sh pilot/fixture.sh "$ROOT" "$CLI" > /dev/null || die "fixture.sh failed"
printf 'okdisk-dav-writable-fixture 1\n' > "$ROOT/.okdisk-dav-writable" && chmod 0600 "$ROOT/.okdisk-dav-writable"
DOCS=$(plain_dir docs)
[ -n "$DOCS" ] || die "no docs directory in the fixture"
mkdir -p "$ROOT/native/tmp" && chmod 0700 "$ROOT/native" "$ROOT/native/tmp" || die "cannot plant the staging canary"
printf 'predates the daemon\n' > "$ROOT/native/tmp/keep-me"

# ---------------- 1. locks and start-up order ----------------

start
check "the daemon holds ROOT/service/service.lock (okdiskd's lock) while it serves" \
  '[ -f "$ROOT/service/service.lock" ] && ! flock -n "$ROOT/service/service.lock" true'
check "and ROOT/native/daemon.lock" '! flock -n "$ROOT/native/daemon.lock" true'
stop
check "both locks are free after a clean stop" 'flock -n "$ROOT/service/service.lock" true && flock -n "$ROOT/native/daemon.lock" true'
: > "$WORK/holdlock"
flock -n "$ROOT/service/service.lock" sh -c 'echo held > "$1"; while [ -e "$2" ]; do sleep 0.1; done' sh "$WORK/locked" "$WORK/holdlock" &
LOCKER=$!
wait_file "$WORK/locked" || die "the test could not take service.lock"
"$BIN" --fixture "$ROOT" --cli "$CLI" --port 0 > "$WORK/url2" 2> "$WORK/err2"
code=$?
check "with service.lock held by another process (as okdiskd would) the daemon refuses to start (exit 2, no URL)" \
  '[ $code = 2 ] && [ ! -s "$WORK/url2" ] && grep -q "service directory" "$WORK/err2" && [ ! -e "$ROOT/service/pools.json" ]'
check "the refused start left daemon.lock free" 'flock -n "$ROOT/native/daemon.lock" true'
rm -f "$WORK/holdlock"
wait "$LOCKER" 2> /dev/null
LOCKER=

start
req POST /v1/dirs '{"name":"raw","mode":"shared"}'
POOL=$(jstr id)
check "create a pool (201)" '[ "$STATUS" = 201 ] && [ -n "$POOL" ]'
M1=$(member "$POOL" 1)
M2=$(member "$POOL" 2)
k=1
while [ $k -le 64 ]; do
  put "$POOL" "t/G$k.raw" "g $k"
  if [ $k -ge 4 ] && member_files "$M1" | grep -q '^t/' && member_files "$M2" | grep -q '^t/'; then break; fi
  k=$((k + 1))
done
check "folder t spans both members" 'member_files "$M1" | grep -q "^t/" && member_files "$M2" | grep -q "^t/"'
stop
start OKDISK_POOL_TEST_PAUSE="after_commit:1:$WORK/pause1"
req PATCH "/v1/dirs/$POOL/folders" '{"path":"t","new_path":"t2"}' -m 3
check "a folder rename stops after its first member commit" 'wait_file "$WORK/pause1"'
stop KILL
check "after the crash the rename is half applied on the members" \
  '{ member_files "$M1"; member_files "$M2"; } | grep -q "^t/" && { member_files "$M1"; member_files "$M2"; } | grep -q "^t2/"'
start
# No request yet: the URL is printed only after pool_recover (reconciler timer at 3600 s).
check "pool_recover replayed the rename before the daemon printed its URL (no request made)" \
  '! { member_files "$M1"; member_files "$M2"; } | grep -q "^t/" && [ "$(member_files "$M1" | grep -c "^t2/")$(member_files "$M2" | grep -c "^t2/")" != 00 ]'
req GET /api/pools/ops
check "and the journal has nothing pending" '[ "$STATUS" = 200 ] && has "\"pending\":0"'

# ---------------- 2. in-doubt registry and journal writes ----------------

stop
start OKDISK_POOL_TEST_FAULT="reg_dirsync:1"
req POST /v1/dirs '{"name":"fence","mode":"shared"}'
check "a pool creation whose registry rename was not made durable answers 500 in_doubt, not rolled back" \
  '[ "$STATUS" = 500 ] && has pool_registry_unavailable && has "\"in_doubt\":true" && has "\"rolled_back\":false"'
req GET /v1/dirs
FENCE=$(printf '%s' "$BODY" | sed -n 's/.*"id":"\([0-9a-f]\{32\}\)","name":"fence".*/\1/p')
check "pools.json holds the new pool and its member directories were kept in the catalog" \
  'grep -q "\"name\": \"fence\"" "$ROOT/service/pools.json" && [ -n "$(member "$FENCE" 1)" ] && [ -n "$(member "$FENCE" 2)" ]'
check "memory follows the file: the pool is listed" '[ "$STATUS" = 200 ] && [ -n "$FENCE" ] && ! has ".okdisk-pool"'
req GET /api/pools
check "GET /api/pools reports that writes are refused" '[ "$STATUS" = 200 ] && has "\"writes_refused\":true"'
regsum=$(cksum < "$ROOT/service/pools.json")
jrsum=$(cksum < "$ROOT/service/pool-ops.json" 2> /dev/null)
put "$POOL" fenced.txt "x"
check "a file write to another pool is refused while fenced (500)" '[ "$STATUS" = 500 ] && ! member_has "$M1" fenced.txt && ! member_has "$M2" fenced.txt'
req POST /v1/dirs '{"name":"other","mode":"shared"}'
check "a second pool creation is refused (500) and creates no member directory" \
  '[ "$STATUS" = 500 ] && ! core status | grep -q "/other\""'
req DELETE "/v1/dirs/$POOL"
check "a pool delete is refused (500)" '[ "$STATUS" = 500 ]'
check "neither file changed while fenced" \
  '[ "$(cksum < "$ROOT/service/pools.json")" = "$regsum" ] && [ "$(cksum < "$ROOT/service/pool-ops.json" 2> /dev/null)" = "$jrsum" ]'
get "$POOL" t2/G1.raw
check "reads are still served (200)" '[ "$STATUS" = 200 ] && [ "$BODY" = "g 1" ]'
stop
start
put "$FENCE" after.txt "after"
check "after a restart the adopted pool takes writes (201)" '[ "$STATUS" = 201 ]'
req GET /api/pools
check "and writes are no longer refused" '[ "$STATUS" = 200 ] && ! has writes_refused'

req POST "/v1/dirs/$POOL/folders" '{"path":"jf"}'
check "folder jf is created (201)" '[ "$STATUS" = 201 ]'
stop
start OKDISK_POOL_TEST_FAULT="jr_dirsync:1"
req POST "/v1/dirs/$POOL/rmdir" '{"path":"jf"}'
check "an rmdir whose journal rename was not made durable answers 500 pool_journal_unavailable" \
  '[ "$STATUS" = 500 ] && has pool_journal_unavailable'
req GET /api/pools/ops
check "memory follows the file: the entry is pending in both" \
  'grep -q "\"kind\": \"folder_rmdir\"" "$ROOT/service/pool-ops.json" && has "\"kind\":\"folder_rmdir\",\"state\":\"pending\"" && has "\"reconcile_interval_seconds\":3600,\"pending\":1"'
put "$POOL" fenced2.txt "x"
check "writes are refused while fenced (500)" '[ "$STATUS" = 500 ] && has pool_registry_unavailable'
stop
start
req GET "/v1/dirs/$POOL/browse?path=jf"
s1=$STATUS
req GET /api/pools/ops
check "after a restart recovery replays the recorded rmdir (jf gone, nothing pending)" '[ "$s1" = 404 ] && has "\"pending\":0"'
put "$POOL" fenced2.txt "y"
check "and writes work again (201)" '[ "$STATUS" = 201 ]'

# ---------------- 3. drain undo keeps the last good copy ----------------

req POST /v1/dirs '{"name":"dr","mode":"shared"}'
DR=$(jstr id)
D1=$(member "$DR" 1)
D2=$(member "$DR" 2)
check "a pool for the drains (201)" '[ "$STATUS" = 201 ] && [ -n "$D1" ] && [ -n "$D2" ]'
stage() { printf '%s' "$2" > "$WORK/stage"; core put "$1" "$3" "$WORK/stage" > /dev/null; }

# C: the destination already holds an equal copy; the verify fails: that copy is never removed.
stage "$D2" "same bytes C" x/c.bin
stage "$D1" "same bytes C" x/c.bin
stop
start OKDISK_POOL_TEST_FAULT="drain_verify:1"
req POST "/api/pools/$DR/drain" '{"member":2,"discard_bin":true}'
check "C: the drain starts (202)" '[ "$STATUS" = 202 ]'
check "C: the failed verify ends the move as a file error (stuck)" 'poll 20 "[ \"\$(drain_state "$DR")\" = stuck ]"'
check "C: the destination copy that predates the move is kept, with no bin row" \
  'member_has "$D1" x/c.bin && [ "$(member_bytes "$D1" x/c.bin)" = "same bytes C" ] && [ "$(bin_items "$D1" x/c.bin)" = 0 ]'
check "C: the source keeps the file and no transfer is recorded" 'member_has "$D2" x/c.bin && ! grep -q "\"phase\"" "$ROOT/service/pool-ops.json"'
req POST "/api/pools/$DR/drain/cancel" '{}'
check "C: the drain is cancelled (200)" '[ "$STATUS" = 200 ]'
core delete "$D2" x/c.bin > /dev/null

# A: the source still proves the copied size and SHA-256: the copy is removed into the bin.
stage "$D2" "alpha bytes A" x/a.bin
stop
start OKDISK_POOL_TEST_FAULT="drain_verify:1"
req POST "/api/pools/$DR/drain" '{"member":2,"discard_bin":true}'
check "A: the drain starts and ends stuck on the failed verify" '[ "$STATUS" = 202 ] && poll 20 "[ \"\$(drain_state "$DR")\" = stuck ]"'
check "A: the source keeps the file; the destination copy is gone but its bin row is left (not purged)" \
  'member_has "$D2" x/a.bin && ! member_has "$D1" x/a.bin && [ "$(bin_items "$D1" x/a.bin)" = 1 ]'
check "A: no transfer is recorded" '! grep -q "\"phase\"" "$ROOT/service/pool-ops.json"'
req POST "/api/pools/$DR/drain/cancel" '{}'
core delete "$D2" x/a.bin > /dev/null

# D: the source is deleted while the copy is in flight; the verify fails: the copy is the last one.
stage "$D2" "delta bytes D" x/d.bin
plainid=$(core mkdir plainz 1 "$(core status | sed -n 's/.*"stores":\[{"id":"\([0-9a-f]\{32\}\)".*/\1/p')" | sed -n 's/.*"id":"\([0-9a-f]*\)".*/\1/p')
stage "$plainid" "plain" p.txt
core delete "$plainid" p.txt > /dev/null
PLAINBIN=$(bin_id "$plainid" p.txt)
stop
start OKDISK_POOL_TEST_FAULT="drain_verify:1" OKDISK_POOL_TEST_HOLD="drain_copied:1:$WORK/hold1"
req POST "/api/pools/$DR/drain" '{"member":2,"discard_bin":true}'
check "D: the drain starts and holds after the copy" '[ "$STATUS" = 202 ] && wait_file "$WORK/hold1"'
core delete "$D2" x/d.bin > /dev/null
# While the drain holds a->data_mu: a bin restore and a plain file write must wait for it.
curl -s --noproxy 127.0.0.1 -m 30 -o /dev/null -w '%{http_code}' -X POST -H 'X-OKDisk-Admin: 1' -H 'Content-Type: application/json' \
  --data-binary "{\"id\":\"$PLAINBIN\"}" "${URL%/}/admin/bin/restore" > "$WORK/code_bin" &
cb=$!
printf 'w' > "$WORK/w"
curl -s --noproxy 127.0.0.1 -m 30 -o /dev/null -w '%{http_code}' -X PUT --data-binary @"$WORK/w" \
  "${URL%/}/v1/dirs/$DOCS/files/serial.txt" > "$WORK/code_put" &
cp=$!
sleep 1
check "a bin restore and a plain file write wait while a pool operation holds data_mu" \
  '[ ! -s "$WORK/code_bin" ] && [ ! -s "$WORK/code_put" ] && kill -0 $cb 2> /dev/null && kill -0 $cp 2> /dev/null'
rm -f "$WORK/hold1"
wait $cb
wait $cp
check "they complete once it is released (200, 201)" '[ "$(cat "$WORK/code_bin")" = 200 ] && [ "$(cat "$WORK/code_put")" = 201 ]'
check "D: the drain waits (the source changed), the copy is kept and the transfer stays recorded" \
  'poll 20 "[ \"\$(drain_state "$DR")\" = waiting ]" && member_has "$D1" x/d.bin && grep -q "\"phase\": \"copy\"" "$ROOT/service/pool-ops.json"'
req POST "/api/pools/$DR/drain/cancel" '{}'
s1=$STATUS
get "$DR" x/d.bin
check "D: after cancel (which settles the transfer) the kept copy is the file the pool serves" \
  '[ "$s1" = 200 ] && [ "$STATUS" = 200 ] && [ "$BODY" = "delta bytes D" ] && [ "$(bin_items "$D1" x/d.bin)" = 0 ]'

# B: the source is overwritten with other bytes of the same size: its SHA-256 no longer matches.
stage "$D2" "bravo bytes 1" x/b.bin
stop
start OKDISK_POOL_TEST_FAULT="drain_verify:1" OKDISK_POOL_TEST_HOLD="drain_copied:1:$WORK/hold2"
req POST "/api/pools/$DR/drain" '{"member":2,"discard_bin":true}'
check "B: the drain starts and holds after the copy" '[ "$STATUS" = 202 ] && wait_file "$WORK/hold2"'
stage "$D2" "bravo bytes 2" x/b.bin
rm -f "$WORK/hold2"
check "B: same size, other SHA-256: the copy is kept and the transfer stays recorded" \
  'poll 20 "[ \"\$(drain_state "$DR")\" = waiting ]" && [ "$(member_bytes "$D1" x/b.bin)" = "bravo bytes 1" ] && grep -q "\"phase\": \"copy\"" "$ROOT/service/pool-ops.json"'
req POST "/api/pools/$DR/drain/cancel" '{}'
s1=$STATUS
get "$DR" x/b.bin
check "B: settling drops the stale copy into the bin (row left) and the source's new bytes are served" \
  '[ "$s1" = 200 ] && ! member_has "$D1" x/b.bin && [ "$(bin_items "$D1" x/b.bin)" = 1 ] && [ "$STATUS" = 200 ] && [ "$BODY" = "bravo bytes 2" ]'

# ---------------- /admin/bin and pool members ----------------
# (admin.c runs Go's pool_bin.go through the pool module: a member row is an item of its pool,
# restored / purged by the pool layer under a->data_mu; superseded the earlier 409 refusal.)

AID=$(bin_id "$D1" x/a.bin)
req GET /admin/bin
check "the bin shows the member row as an item of its shared directory (mode shared, no member name)" \
  '[ "$STATUS" = 200 ] && printf "%s" "$BODY" | grep -o "{[^{}]*\"id\":\"$AID\"[^{}]*}" | grep -q "\"mode\":\"shared\"" && ! has ".okdisk-pool/"'
req POST /admin/bin/restore "{\"id\":\"$AID\"}"
check "a bin restore of a member row goes through the pool layer (200, mode shared, restored)" \
  '[ "$STATUS" = 200 ] && has "\"mode\":\"shared\"" && has "\"restored\":[\"$AID\"]" && member_has "$D1" x/a.bin'
req POST /admin/bin/purge "{\"id\":\"$AID\",\"confirm\":true}"
check "the restored row is no longer in the bin (404)" '[ "$STATUS" = 404 ]'
req POST /admin/bin/empty '{"confirm":true}'
check "empty purges the bin through the pool layer (200; no member row left)" \
  '[ "$STATUS" = 200 ] && [ "$(bin_items "$D1" x/b.bin)" = 0 ]'
# A registered member under a plain name (renamed by hand): the registry, not the name, decides.
core dir-rename "$D1" renamedmember > /dev/null
stage "$D1" "r" x/r.bin
core delete "$D1" x/r.bin > /dev/null
RID=$(bin_id "$D1" x/r.bin)
req POST /admin/bin/restore "{\"id\":\"$RID\"}"
check "a row of a registered member with a plain name is still the pool's (200, mode shared)" \
  '[ -n "$RID" ] && [ "$STATUS" = 200 ] && has "\"mode\":\"shared\"" && member_has "$D1" x/r.bin'
core dir-rename "$D1" ".okdisk-pool/$DR/1/dr" > /dev/null
stage "$plainid" "plain 2" q.txt
core delete "$plainid" q.txt > /dev/null
req POST /admin/bin/restore "{\"id\":\"$(bin_id "$plainid" q.txt)\"}"
check "a plain row is still restored (200)" '[ "$STATUS" = 200 ] && member_has "$plainid" q.txt'

# ---------------- a missing registry is rebuilt from the catalog ----------------
# (Go's tryRebuild, linux/pool/rebuild.go; superseded the earlier fail-closed refusal.)

regsig() { grep -o '"\(id\|dir_id\)": "[0-9a-f]\{32\}"' "$1" | sort | cksum; }
stop
mv "$ROOT/service/pools.json" "$WORK/pools.json.saved"
start
req GET /api/pools
check "pools.json missing with member directories in the catalog: rebuilt from the catalog at start" \
  '[ "$STATUS" = 200 ] && has "\"loaded\":true" && has "\"rebuilt\":{" && has "\"name\":\"dr\"" && [ -f "$ROOT/service/pools.json" ]'
check "the rebuilt pools.json holds the same pool ids and member directories as the lost one" \
  '[ "$(regsig "$ROOT/service/pools.json")" = "$(regsig "$WORK/pools.json.saved")" ]'
req GET /v1/dirs
check "plain directories are listed, members stay hidden" '[ "$STATUS" = 200 ] && has "\"name\":\"docs\"" && ! has ".okdisk-pool"'
stage "$plainid" "plain 3" m.txt
core delete "$plainid" m.txt > /dev/null
req POST /admin/bin/restore "{\"id\":\"$(bin_id "$plainid" m.txt)\"}"
check "a plain bin row is restored after the rebuild (200)" '[ "$STATUS" = 200 ] && member_has "$plainid" m.txt'
stop
mv "$WORK/pools.json.saved" "$ROOT/service/pools.json"
ls -d "$ROOT"/native/tmp/run.* 2> /dev/null | sort > "$WORK/runs_before"
start
req GET /api/pools
check "with the file back the registry loads again" '[ "$STATUS" = 200 ] && has "\"loaded\":true" && has "\"name\":\"dr\""'

# ---------------- staging ownership ----------------

ls -d "$ROOT"/native/tmp/run.* 2> /dev/null | sort > "$WORK/runs_now"
THISRUN=$(comm -13 "$WORK/runs_before" "$WORK/runs_now")
check "this run stages in its own new directory (0700); nothing is left in its pool staging" \
  '[ "$(printf "%s\n" "$THISRUN" | grep -c .)" = 1 ] && [ -d "$THISRUN/pool" ] && [ "$(stat -c %a "$THISRUN")" = 700 ] && [ -z "$(ls -A "$THISRUN/pool")" ]'
stop
ls -d "$ROOT"/native/tmp/run.* 2> /dev/null | sort > "$WORK/runs_after"
check "a clean stop removes only this run's staging directory; earlier ones and other files stay" \
  'cmp -s "$WORK/runs_before" "$WORK/runs_after" && [ ! -e "$THISRUN" ] && [ "$(cat "$ROOT/native/tmp/keep-me")" = "predates the daemon" ]'

echo "1..$N"
if [ "$FAILED" != 0 ]; then echo "pool_safety.sh: $FAILED of $N checks failed" >&2; exit 1; fi
echo "pool_safety.sh: all $N checks passed"

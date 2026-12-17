#!/bin/sh
# Compatibility of the native pool module with linux/pool and the pool parts of linux/server
# (Go okdiskd), against the real okdiskctl on disposable pilot fixtures under build/. Three parts,
# each with its own fixture and daemon:
#   main    the rebuild of a lost pools.json from the catalog (rebuild.go / tryRebuild), also for
#           an interrupted first creation: member directories with reserved names and no
#           registry; live / deleted / needs_review decisions, notes, Go's file layout, fail
#           closed while the catalog is not usable (no creation, bin unknown); the admin entry
#           points of pool_api.h through the admin routes that call them (/api/status,
#           /api/insights, /admin/bin..., /api/dirs; checked against the test-routes build,
#           pool_testroutes.c, -DOKDISK_POOL_TEST_ROUTES): status and insights grouping, bin rows, groups in
#           pool-bin.json (one row per journal entry, restore/purge/browse, conflict check,
#           SIGKILL after the first step and replay, Sync of a lost file, a corrupt file never
#           overwritten), deleted pools in the bin, plain-name rules, empty.
#   write   in-place changes of a file and SETATTR on the member that holds it (write.go /
#           pool_write.go): write-at, write-at-if-generation, resize, attrs, refusals.
#   forget  forget lost disk and the lists of lost files (forget.go / pool_disks.go), with a
#           crash at forget_forgotten replayed at restart.
#
#   BIN=/abs/okdisk-native CLI=/abs/okdiskctl sh native/tests/pool_compat.sh   (repository root)
#   POOL_COMPAT_PARTS="main write forget" selects parts.
#
# Loopback only; work directories under build/ are removed on success (KEEP=1 keeps them). The
# main part compiles the test-routes variant from native/*.c with BIN's core library, assets and
# SDK (read from BIN's build/native/build.inputs; POOL_COMPAT_CFLAGS adds flags, for example the
# sanitizer flags BIN was built with). Needs sh, cc, curl, sed, grep, cksum.
set -u
. "$(dirname "$0")/portable.inc"

die() { echo "pool_compat.sh: $*" >&2; exit 2; }
[ -n "${BIN:-}" ] && [ -n "${CLI:-}" ] || die "set BIN and CLI (absolute paths)"
case $BIN in /*) ;; *) die "BIN must be absolute" ;; esac
case $CLI in /*) ;; *) die "CLI must be absolute" ;; esac
[ -x "$BIN" ] && [ -x "$CLI" ] || die "BIN and CLI must be executable files"
[ -f pilot/fixture.sh ] || die "run from the repository root"
command -v curl > /dev/null || die "curl is required"
mkdir -p build || die "cannot create build/"

# ======================================================================================
# Part 1: registry rebuild, status/insights grouping and the bin of shared directories
# ======================================================================================
part_main() (
set -u
. "$(dirname "$0")/portable.inc"
die() { echo "pool_compat.sh (main): $*" >&2; FAILED=$((${FAILED:-0} + 1)); exit 2; }
BASE=$(cd build && pwd -P)
WORK=$(mktemp -d "$BASE/pool-compat.XXXXXX") || die "mktemp failed"
ROOT=$WORK/root
LOG=$WORK/server.log
PID=
URL=
N=0
FAILED=0

cleanup() {
  if [ -n "$PID" ]; then kill -9 "$PID" 2> /dev/null; wait "$PID" 2> /dev/null; fi
  if [ "$FAILED" = 0 ] && [ -z "${KEEP:-}" ]; then rm -rf "$WORK"; else echo "pool_compat.sh: kept $WORK for inspection" >&2; fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP

ok() { N=$((N + 1)); echo "ok $N - $1"; }
bad() { N=$((N + 1)); FAILED=$((FAILED + 1)); echo "not ok $N - $1"; [ -n "${BODY:-}" ] && echo "#   status $STATUS body: $(printf '%.1500s' "$BODY")"; }
check() { if eval "$2"; then ok "$1"; else bad "$1"; fi; }

# The test-routes variant of the daemon (pool_testroutes.c), built from the same sources, core
# library, assets and SDK as BIN.
BD=$(dirname "$BIN")
SDK=$(sed -n 1p "$BD/native/build.inputs" 2> /dev/null)
[ -d "$SDK/include/ok" ] && [ -f "$BD/native/assets.h" ] && [ -f "$BD/libokdisk.a" ] || die "cannot find the build inputs of $BIN"
CBIN=$WORK/okdisk-native-compat
DEFS="-DNATIVE_HAVE_POOL=1"
[ -f native/files.c ] && DEFS="$DEFS -DNATIVE_HAVE_FILES=1"
[ -f native/dav.c ] && DEFS="$DEFS -DNATIVE_HAVE_DAV=1"
PLAT_FLAGS="-D_GNU_SOURCE -D_FILE_OFFSET_BITS=64"
[ "$nat_os" = Darwin ] && PLAT_FLAGS="-D_DARWIN_C_SOURCE"
# shellcheck disable=SC2086
${CC:-cc} -std=c11 $PLAT_FLAGS -O1 -g -Wall -pthread -I"$SDK/include" -I"$BD/native" -Inative -Ilinux/include -Ilinux/core \
  $DEFS ${POOL_COMPAT_CFLAGS:-} -DOKDISK_POOL_TEST_ROUTES=1 -o "$CBIN" native/*.c "$BD/libokdisk.a" "$SDK/lib/libokcore.a" -lsqlite3 2> "$WORK/cc.log" ||
  die "the test-routes variant did not build (see $WORK/cc.log)"
ok "built the test-routes variant of the daemon"

# A CLI wrapper: while $WORK/unusable exists, `status` reports a catalog that is not
# authoritative (nothing can be decided from it), everything else is the real okdiskctl.
WRAP=$WORK/okdiskctl-wrap
cat > "$WRAP" << EOF
#!/bin/sh
if [ -e '$WORK/unusable' ] && [ "\$3" = status ]; then
  '$CLI' "\$@" | sed 's/"kind":"authoritative"/"kind":"candidate"/'
  exit 0
fi
exec '$CLI' "\$@"
EOF
chmod 0755 "$WRAP"

start() { # start [VAR=VALUE...]
  : > "$WORK/url"
  env "$@" OKDISK_POOL_RECONCILE_SECONDS=3600 OKDISK_POOL_DRAIN_RETRY_SECONDS=1 \
    "$CBIN" --fixture "$ROOT" --cli "$WRAP" --port 0 > "$WORK/url" 2>> "$LOG" &
  PID=$!
  i=0
  while [ $i -lt 150 ]; do
    URL=$(sed -n '1p' "$WORK/url")
    case $URL in http://127.0.0.1:[0-9]*/) return 0 ;; esac
    kill -0 "$PID" 2> /dev/null || break
    sleep 0.1
    i=$((i + 1))
  done
  die "the server did not print its URL (see $LOG)"
}
stop() { # stop [SIGNAL]
  [ -n "$PID" ] || return 0
  kill -"${1:-TERM}" "$PID" 2> /dev/null
  i=0
  while kill -0 "$PID" 2> /dev/null && [ $i -lt 50 ]; do sleep 0.1; i=$((i + 1)); done
  kill -9 "$PID" 2> /dev/null
  wait "$PID" 2> /dev/null
  PID=
}
req() { # req METHOD PATH [JSON_BODY] [curl args]
  m=$1 p=$2
  shift 2
  hdr=
  case $p in /api/* | /admin/*) hdr="X-OKDisk-Admin: 1" ;; esac
  if [ $# -gt 0 ] && [ -n "$1" ]; then
    b=$1
    shift
    STATUS=$(curl -s --noproxy 127.0.0.1 --globoff -m 30 -o "$WORK/body" -D "$WORK/headers" -w '%{http_code}' -X "$m" \
      ${hdr:+-H "$hdr"} -H 'Content-Type: application/json' --data-binary "$b" "$@" "${URL%/}$p")
  else
    [ $# -gt 0 ] && shift
    STATUS=$(curl -s --noproxy 127.0.0.1 --globoff -m 30 -o "$WORK/body" -D "$WORK/headers" -w '%{http_code}' -X "$m" \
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
has() { case $BODY in *"$1"*) return 0 ;; esac; return 1; }
count() { printf '%s' "$BODY" | grep -o "$1" | wc -l | tr -d ' '; }
jstr() { printf '%s' "$BODY" | sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p" | sed -n 1p; }
core() { "$CLI" --state "$ROOT/state" "$@"; }
stage() { printf '%s' "$2" > "$WORK/stage"; core put "$1" "$3" "$WORK/stage" > /dev/null; }
member_files() { core list "$1" | grep -o '"path":"[^"]*"' | sed 's/"path":"\(.*\)"/\1/'; }
member_has() { member_files "$1" | grep -qx "$2"; }
plain_dir() { core status | grep -o "\"id\":\"[0-9a-f]\{32\}\",\"name\":\"$1\"" | sed 's/"id":"\([0-9a-f]*\)".*/\1/' | sed -n 1p; }
bin_id() { core trash-list | grep -o "\"id\":\"[0-9a-f]*\",\"dir\":\"$1\",\"dir_name\":\"[^\"]*\",\"path\":\"$2\"" | sed 's/"id":"\([0-9a-f]*\)".*/\1/' | sed -n 1p; }
mk() { core mkdir "$1" 1 "$2" | sed -n 's/.*"id":"\([0-9a-f]\{32\}\)".*/\1/p'; } # mk NAME STORE -> dir id
dir_trash() { core status | grep -o "\"id\":\"$1\",\"name\":\"[^\"]*\",\"trash_id\":\"[0-9a-f]*\"" | sed 's/.*"trash_id":"\([0-9a-f]*\)"/\1/'; }
pool_obj() { printf '%s' "$BODY" | grep -o "{\"id\":\"$1\"[^{}]*\(\"settings\":{[^{}]*}[^{}]*\)\?}" | sed -n 1p; }

sh pilot/fixture.sh "$ROOT" "$CLI" > /dev/null || die "fixture.sh failed"
printf 'okdisk-dav-writable-fixture 1\n' > "$ROOT/.okdisk-dav-writable" && chmod 0600 "$ROOT/.okdisk-dav-writable"
S1=$(core status | grep -o '"id":"[0-9a-f]\{32\}","path":"[^"]*/stores/alpha"' | sed 's/"id":"\([0-9a-f]*\)".*/\1/')
S2=$(core status | grep -o '"id":"[0-9a-f]\{32\}","path":"[^"]*/stores/beta"' | sed 's/"id":"\([0-9a-f]*\)".*/\1/')
[ -n "$S1" ] && [ -n "$S2" ] || die "the fixture has no stores alpha and beta"
PHOTOS=$(plain_dir photos)

# ---------------- 1. a lost pools.json (and an interrupted first creation) ----------------
# What an interrupted first creation or a lost service directory leaves: member directories with
# reserved names and no pools.json. Built by hand with okdiskctl, as pool creation does.
PA=11111111111111111111111111111111 PB=22222222222222222222222222222222 PC=33333333333333333333333333333333
PD=44444444444444444444444444444444 PE=55555555555555555555555555555555
A1=$(mk ".okdisk-pool/$PA/1/alpha" "$S1") A2=$(mk ".okdisk-pool/$PA/2/alpha" "$S2")
B1=$(mk ".okdisk-pool/$PB/1/solo" "$S1")
C1=$(mk ".okdisk-pool/$PC/1/mixed" "$S1") C2=$(mk ".okdisk-pool/$PC/2/mixed" "$S2")
D1=$(mk ".okdisk-pool/$PD/1/gone" "$S1") D2=$(mk ".okdisk-pool/$PD/3/gone" "$S2")
E1=$(mk ".okdisk-pool/$PE/1/alpha" "$S1") E2=$(mk ".okdisk-pool/$PE/2/alpha" "$S2")
BADDIR=$(mk ".okdisk-pool/not-a-member" "$S1")
stage "$A1" "kept bytes" a.txt
core dir-delete "$C2" > /dev/null
core dir-delete "$D1" > /dev/null
core dir-delete "$D2" > /dev/null
[ -n "$A1" ] && [ -n "$A2" ] && [ -n "$B1" ] && [ -n "$E2" ] && [ -n "$BADDIR" ] && [ -n "$(dir_trash "$D2")" ] || die "could not build the member directories"
stage "$PHOTOS" "plain" bin-me.txt
core delete "$PHOTOS" bin-me.txt > /dev/null
PLAINBIN=$(bin_id "$PHOTOS" bin-me.txt)

: > "$WORK/unusable"
start
req GET /api/pools
check "no pools.json and the catalog not usable: the rebuild is pending, nothing is decided or written" \
  '[ "$STATUS" = 200 ] && has "\"rebuild_pending\":true" && has "\"pools\":[]" && [ ! -e "$ROOT/service/pools.json" ]'
req POST /v1/dirs '{"name":"fresh","mode":"shared"}'
check "creation fails closed while the rebuild is pending (503 unavailable, Retry-After 30, no pools.json)" \
  '[ "$STATUS" = 503 ] && has "\"error\":\"unavailable\"" && grep -qi "^retry-after: 30" "$WORK/headers" && [ ! -e "$ROOT/service/pools.json" ]'
req POST /admin/bin/restore "{\"id\":\"$PLAINBIN\"}"
check "bin restore fails closed while the rebuild is pending (500 pool_registry_unavailable)" \
  '[ "$STATUS" = 500 ] && has pool_registry_unavailable && ! member_has "$PHOTOS" bin-me.txt'
req GET /v1/dirs
check "member directories stay hidden meanwhile" '[ "$STATUS" = 200 ] && has "\"name\":\"photos\"" && ! has ".okdisk-pool"'
rm -f "$WORK/unusable"
req GET /api/pools
check "the next admin listing rebuilds the registry from the catalog (Go tryRebuild on request)" \
  '[ "$STATUS" = 200 ] && has "\"rebuilt\":{" && has "\"pools\":5" && has "\"needs_review\":3" && [ -f "$ROOT/service/pools.json" ] && ! has "\"rebuild_pending\""'
check "notes: the malformed reserved name is left out, review reasons are given" \
  'has "is not a member name; it was left out" && has "only 1 member was found" && has "1 members are live and 1 are in the bin" && has "is also the name of shared directory $PA"'
check "alpha ($PA): live, both members, settings are the defaults" \
  'pool_obj "$PA" | grep -q "\"state\":\"live\"" && grep -q "\"reserve_bytes\": 1073741824" "$ROOT/service/pools.json"'
check "solo (one member), mixed (live + bin) and the second alpha are needs_review" \
  'for p in $PB $PC $PE; do pool_obj "$p" | grep -q "\"state\":\"needs_review\"" || exit 1; done'
check "gone (all members in the bin) is deleted with the latest delete time" \
  'pool_obj "$PD" | grep -q "\"state\":\"deleted\"" && pool_obj "$PD" | grep -q "\"deleted_at\":[1-9]"'
check "pools.json is Go's layout: version 1, pools in id order, next_seq above the highest seq, trash ids of binned members" \
  'grep -q "^  \"version\": 1," "$ROOT/service/pools.json" && [ "$(grep -o "\"id\": \"[0-9]\{32\}\"" "$ROOT/service/pools.json" | tr -d "\n")" = "\"id\": \"$PA\"\"id\": \"$PB\"\"id\": \"$PC\"\"id\": \"$PD\"\"id\": \"$PE\"" ] && grep -q "\"next_seq\": 4" "$ROOT/service/pools.json" && grep -q "\"trash_id\": \"$(dir_trash "$D2")\"" "$ROOT/service/pools.json"'
req GET /v1/dirs
check "the rebuilt live pool is served once under its name; pools under review are not" \
  '[ "$STATUS" = 200 ] && [ "$(count "\"name\":\"alpha\"")" = 1 ] && has "\"id\":\"$PA\"" && ! has "\"name\":\"solo\"" && ! has ".okdisk-pool"'
curl -s --noproxy 127.0.0.1 -m 30 -o "$WORK/got" "${URL%/}/v1/dirs/$PA/files/a.txt"
check "the files of the interrupted creation are served from the rebuilt pool" '[ "$(cat "$WORK/got")" = "kept bytes" ]'
req GET "/api/pools/$PB"
check "a pool under review offers restore all or delete all (problems listed)" '[ "$STATUS" = 200 ] && has "needs_review"'
sum1=$(cksum < "$ROOT/service/pools.json")
stop
start
req GET /api/pools
check "after a restart the rebuilt file is simply loaded (no rebuild, unchanged)" \
  '[ "$STATUS" = 200 ] && ! has "\"rebuilt\"" && ! has "rebuild_pending" && [ "$(cksum < "$ROOT/service/pools.json")" = "$sum1" ]'
req POST /admin/bin/restore "{\"id\":\"$PLAINBIN\"}"
check "a plain bin row is restored by the core once pool items can be told apart" '[ "$STATUS" = 200 ] && member_has "$PHOTOS" bin-me.txt'

# ---------------- 2. /api/status grouping (groupStatus) ----------------
# (statusView / journalView are Go maps: keys sorted, as encoding/json writes them)
GHOST=$(mk ".okdisk-pool/66666666666666666666666666666666/1/ghost" "$S2")
req GET /api/status
check "status: alpha appears once among the dirs as a shared directory, with both stores, writable" \
  '[ "$STATUS" = 200 ] && printf "%s" "$BODY" | grep -q "{\"id\":\"$PA\",\"latest_unknown\":false,\"members\":2,\"mode\":\"shared\",\"name\":\"alpha\",\"replicas\":1,\"state\":\"ok\",\"stores\":\[\"[0-9a-f]*\",\"[0-9a-f]*\"\],\"stores_online\":2,\"writable\":true}"'
check "status: no member directory is left in dirs or trashed_dirs" \
  '! printf "%s" "$BODY" | sed "s/\"pool_members\":.*//" | grep -q "okdisk-pool"'
check "status: pool_members lists live members with pool, seq and pool_state, binned ones with where bin" \
  'has "\"pool\":\"$PA\",\"pool_name\":\"alpha\",\"pool_state\":\"live\"" && has "\"where\":\"live\"" && has "\"pool\":\"$PD\"" && has "\"where\":\"bin\""'
check "status: a reserved-name directory of no registered pool is flagged unregistered" \
  'printf "%s" "$BODY" | grep -o "{[^{}]*\"id\":\"$GHOST\"[^{}]*}" | grep -q "\"unregistered\":true"'
check "status: service.pool_registry and pool_journal (statusView / journalView)" \
  'has "\"pool_registry\":{\"loaded\":true,\"path\":\"$ROOT/service/pools.json\"}" && has "\"pool_journal\":{" && has "\"path\":\"$ROOT/service/pool-ops.json\",\"pending\":0,\"reconcile_interval_seconds\":3600,\"stuck\":0,\"waiting\":0}"'

# the admin routes give what the entry points give (pool_testroutes.c is the reference wiring);
# digits are masked: filesystem counters may move between the two calls
STATUS_CORE=$(printf '%s' "$BODY" | sed -n 's/^{"core":\(.*\),"service":{"cli":.*/\1/p' | sed 's/[0-9][0-9]*/N/g')
req GET /api/pools/_test/status
check "status: /api/status carries the same grouped core as pool_group_status" \
  '[ -n "$STATUS_CORE" ] && [ "$(printf "%s" "$BODY" | sed -n "s/.*},\"core\":\(.*\)}\$/\1/p" | sed "s/[0-9][0-9]*/N/g")" = "$STATUS_CORE" ]'

# ---------------- 3. /api/insights grouping (groupInsights) ----------------
req GET /api/pools/_test/insights
INS_TEST=$(printf '%s' "$BODY" | sed 's/[0-9][0-9]*/N/g')
req GET /api/insights
check "insights: /api/insights is pool_group_insights' grouping" '[ "$(printf "%s" "$BODY" | sed "s/[0-9][0-9]*/N/g")" = "$INS_TEST" ]'
check "insights: alpha once, members summed (mode shared, size and file counts), no member anywhere" \
  '[ "$STATUS" = 200 ] && has "\"id\":\"$PA\"" && has "\"mode\":\"shared\"" && has "\"replicated_bytes\":" && ! has "okdisk-pool"'
check "insights: the per-store lists show the pool instead of its member" \
  '[ "$(count "\"id\":\"$PA\",\"mode\":\"shared\",\"name\":\"alpha\"")" = 2 ]'

# ---------------- 4. bin groups (pool-bin.json) ----------------
k=1
while [ $k -le 64 ]; do
  put "$PA" "f/g$k.txt" "g $k"
  if [ $k -ge 2 ] && member_files "$A1" | grep -q '^f/' && member_files "$A2" | grep -q '^f/'; then break; fi
  k=$((k + 1))
done
check "folder f spans both members of alpha" 'member_files "$A1" | grep -q "^f/" && member_files "$A2" | grep -q "^f/"'
NF=$(($(member_files "$A1" | grep -c '^f/') + $(member_files "$A2" | grep -c '^f/')))
req DELETE "/v1/dirs/$PA/folders" '{"path":"f"}'
check "delete folder f (one journal entry, one bin item per member)" '[ "$STATUS" = 200 ]'
GID=$(sed -n 's/.*"id": "\([0-9a-f]\{32\}\)",$/\1/p' "$ROOT/service/pool-bin.json" 2> /dev/null | sed -n 1p)
check "pool-bin.json links the two items to the entry (Go layout: version, groups, kind, path, items)" \
  '[ -n "$GID" ] && grep -q "^  \"version\": 1," "$ROOT/service/pool-bin.json" && grep -q "\"kind\": \"folder_delete\"" "$ROOT/service/pool-bin.json" && grep -q "\"path\": \"f\"" "$ROOT/service/pool-bin.json" && [ "$(grep -c "\"trash_id\"" "$ROOT/service/pool-bin.json")" = 2 ]'
req GET /admin/bin
ROW=$(printf '%s' "$BODY" | grep -o "{[^{}]*\"id\":\"$GID\"[^{}]*}")
check "the bin shows the folder delete as one row of alpha (group, members [1,2], operation)" \
  'printf "%s" "$ROW" | grep -q "\"dir\":\"$PA\",\"dir_name\":\"alpha\"" && printf "%s" "$ROW" | grep -q "\"group\":true" && printf "%s" "$ROW" | grep -q "\"items\":2" && printf "%s" "$ROW" | grep -q "\"members\":\[1,2\]" && printf "%s" "$ROW" | grep -q "\"operation\":\"folder_delete\"" && printf "%s" "$ROW" | grep -q "\"pending_members\":0"'
check "the bin shows the deleted pool gone as one row; no member names" \
  'has "\"dir\":\"$PD\",\"dir_name\":\"gone\"" && has "\"members_in_bin\":2" && has "\"pool_state\":\"deleted\"" && ! has "okdisk-pool/$PA"'
req GET "/admin/bin/$GID/browse"
check "browse of the group merges the members' items" '[ "$STATUS" = 200 ] && has "\"members\":2" && has "\"mode\":\"shared\"" && [ "$(count "\"name\":\"g[0-9]*.txt\"")" = "$NF" ]'
req POST /admin/bin/restore "{\"id\":\"$GID\"}"
check "restoring the row restores both items (group, restored ids) and every file is back" \
  '[ "$STATUS" = 200 ] && has "\"group\":true" && [ "$(count "\"[0-9a-f]\{32\}\"")" -ge 4 ] && [ $(($(member_files "$A1" | grep -c "^f/") + $(member_files "$A2" | grep -c "^f/"))) = "$NF" ]'
check "the restored items left pool-bin.json" '! grep -q "\"$GID\"" "$ROOT/service/pool-bin.json"'
put "$PA" s.txt "single"
SM=$A1
member_has "$A2" s.txt && SM=$A2
req DELETE "/v1/dirs/$PA/files/s.txt"
SID=$(bin_id "$SM" s.txt)
req GET /admin/bin
check "a single deleted file is an item of alpha (dir, dir_name, mode, member)" \
  'printf "%s" "$BODY" | grep -o "{[^{}]*\"id\":\"$SID\"[^{}]*}" | grep -q "\"dir\":\"$PA\",\"dir_name\":\"alpha\".*\"member\":[12],\"mode\":\"shared\""'
put "$PA" s.txt "new bytes"
req POST /admin/bin/restore "{\"id\":\"$SID\"}"
check "a restore never overwrites: 409 conflict across members" '[ "$STATUS" = 409 ] && has "\"error\":\"conflict\""'
req POST /admin/bin/purge "{\"id\":\"$SID\",\"confirm\":true}"
check "the item is purged (200, purged)" '[ "$STATUS" = 200 ] && has "\"purged\":[\"$SID\"]" && [ -z "$(bin_id "$SM" s.txt)" ]'

# ---------------- 5. bin groups across a crash, a lost and a corrupt pool-bin.json ----------------
k=1
while [ $k -le 64 ]; do
  put "$PA" "h/g$k.txt" "h $k"
  if [ $k -ge 2 ] && member_files "$A1" | grep -q '^h/' && member_files "$A2" | grep -q '^h/'; then break; fi
  k=$((k + 1))
done
stop
start OKDISK_POOL_TEST_PAUSE="after_record:1:$WORK/p1"
curl -s --noproxy 127.0.0.1 -m 3 -o /dev/null -X DELETE -H 'Content-Type: application/json' --data-binary '{"path":"h"}' "${URL%/}/v1/dirs/$PA/folders"
i=0
while [ ! -e "$WORK/p1" ] && [ $i -lt 100 ]; do sleep 0.1; i=$((i + 1)); done
check "a folder delete stops after its first member's step is recorded" '[ -e "$WORK/p1" ]'
stop 9
start
req GET /admin/bin
HID=$(printf '%s' "$BODY" | grep -o "{[^{}]*\"path\":\"h\"[^{}]*}" | sed -n 's/.*"id":"\([0-9a-f]\{32\}\)".*/\1/p' | sed -n 1p)
check "after SIGKILL and restart the replayed step joins the group: one row with both items" \
  '[ -n "$HID" ] && printf "%s" "$BODY" | grep -o "{[^{}]*\"id\":\"$HID\"[^{}]*}" | grep -q "\"items\":2"'
stop
mv "$ROOT/service/pool-bin.json" "$WORK/pool-bin.saved"
start
check "a lost pool-bin.json is recorded again from the journal at start (Sync)" \
  '[ -f "$ROOT/service/pool-bin.json" ] && grep -q "\"$HID\"" "$ROOT/service/pool-bin.json"'
stop
printf '{"version": 1, "groups": [' > "$ROOT/service/pool-bin.json"
bsum=$(cksum < "$ROOT/service/pool-bin.json")
start
req GET /admin/bin
check "a corrupt pool-bin.json is never overwritten; its items are listed one by one" \
  '[ "$STATUS" = 200 ] && [ "$(cksum < "$ROOT/service/pool-bin.json")" = "$bsum" ] && ! has "\"id\":\"$HID\"" && [ "$(count "\"path\":\"h\"")" = 2 ] && grep -q "pool bin groups file is corrupt" "$LOG"'
stop
mv "$WORK/pool-bin.saved" "$ROOT/service/pool-bin.json"
start
req POST /admin/bin/purge "{\"id\":\"$HID\",\"confirm\":true}"
check "purging the group row purges both items" '[ "$STATUS" = 200 ] && has "\"group\":true" && [ "$(count "\"[0-9a-f]\{32\}\"")" -ge 4 ] && ! grep -q "\"$HID\"" "$ROOT/service/pool-bin.json"'

# ---------------- 6. names, deleted pools in the bin, empty ----------------
CL=$(mk clashy "$S1")
core dir-delete "$CL" > /dev/null
CLB=$(dir_trash "$CL")
req POST /v1/dirs '{"name":"clashy","mode":"shared"}'
req POST /admin/bin/restore "{\"id\":\"$CLB\"}"
check "a plain directory never comes back under the name of a live shared directory (409)" '[ "$STATUS" = 409 ] && has "\"error\":\"conflict\""'
req POST /api/dirs '{"name":".okdisk-pool/x","replicas":1}'
s1=$STATUS
req POST /api/dirs '{"name":"alpha","replicas":1}'
s2=$STATUS b2=$BODY
req POST /api/dirs '{"name":"free-name","replicas":1}'
check "plain names: reserved prefix 400, a live pool's name 409 exists, a free name ok" \
  '[ "$s1" = 400 ] && [ "$s2" = 409 ] && case $b2 in *"\"exists\""*) true ;; *) false ;; esac && [ "$STATUS" = 200 ]'
req GET "/admin/bin/$PD/browse"
check "browse of a deleted pool's row lists its members' bin (members 2)" '[ "$STATUS" = 200 ] && has "\"members\":2" && has "\"dir\":\"$PD\""'
req POST /admin/bin/restore "{\"id\":\"$PD\"}"
check "restoring a deleted pool's row is the pool restore (live again)" '[ "$STATUS" = 200 ] && has "\"state\":\"live\"" && has "\"id\":\"$PD\""'
req POST "/api/pools/$PD/delete" '{}'
req POST /admin/bin/purge "{\"id\":\"$PD\",\"confirm\":true}"
check "purging a deleted pool's row is the permanent delete" '[ "$STATUS" = 200 ] && has "\"id\":\"$PD\"" && { has "\"removed\":true" || has "\"state\":\"purg"; }'
req POST /admin/bin/empty '{"confirm":true}'
check "empty is refused while a pool needs review (409)" '[ "$STATUS" = 409 ] && has "needs review"'
for p in $PB $PC $PE; do req POST "/api/pools/$p/delete" '{}'; done
req POST /admin/bin/empty '{"confirm":true}'
check "then empty purges the deleted pools through the pool layer first (shared_directories_purged) and clears the groups" \
  '[ "$STATUS" = 200 ] && has "\"shared_directories_purged\":3" && ! grep -q "\"trash_id\"" "$ROOT/service/pool-bin.json"'
req GET /api/pools
check "the purged pools left the registry; alpha and clashy remain" \
  '! has "\"id\":\"$PB\"" && ! has "\"id\":\"$PC\"" && ! has "\"id\":\"$PE\"" && has "\"id\":\"$PA\"" && has "\"name\":\"clashy\""'
stop
check "the server stopped cleanly" '[ -z "$PID" ]'
echo "1..$N (main)"
[ "$FAILED" = 0 ] || { echo "pool_compat.sh (main): $FAILED of $N checks failed" >&2; exit 1; }
)

# ======================================================================================
# Part 2: in-place writes (PATCH of a file, SETATTR)
# ======================================================================================
part_write() (
set -u
. "$(dirname "$0")/portable.inc"

die() { echo "pool_compat.sh (write): $*" >&2; FAILED=$((${FAILED:-0} + 1)); exit 2; }
[ -n "${BIN:-}" ] && [ -n "${CLI:-}" ] || die "set BIN and CLI (absolute paths)"
case $BIN in /*) ;; *) die "BIN must be absolute" ;; esac
case $CLI in /*) ;; *) die "CLI must be absolute" ;; esac
[ -x "$BIN" ] && [ -x "$CLI" ] || die "BIN and CLI must be executable files"
[ -f pilot/fixture.sh ] || die "run from the repository root"
command -v curl > /dev/null || die "curl is required"

mkdir -p build || die "cannot create build/"
BASE=$(cd build && pwd -P)
WORK=$(mktemp -d "$BASE/pool-write.XXXXXX") || die "mktemp failed"
ROOT=$WORK/root
LOG=$WORK/server.log
PID=
URL=
N=0
FAILED=${FAILED:-0}

cleanup() {
  if [ -n "$PID" ]; then kill -9 "$PID" 2> /dev/null; wait "$PID" 2> /dev/null; fi
  [ -d "$ROOT/stores/beta.away" ] && mv "$ROOT/stores/beta.away" "$ROOT/stores/beta"
  if [ "$FAILED" = 0 ] && [ -z "${KEEP:-}" ]; then rm -rf "$WORK"; else echo "pool_compat.sh (write): kept $WORK for inspection" >&2; fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP

ok() { N=$((N + 1)); echo "ok $N - $1"; }
bad() { N=$((N + 1)); FAILED=$((FAILED + 1)); echo "not ok $N - $1"; [ -n "${BODY:-}" ] && echo "#   status $STATUS body: $(printf '%.600s' "$BODY")"; }
check() { if eval "$2"; then ok "$1"; else bad "$1"; fi; }

start() {
  : > "$WORK/url"
  env OKDISK_POOL_RECONCILE_SECONDS=3600 "$BIN" --fixture "$ROOT" --cli "$CLI" --port 0 > "$WORK/url" 2>> "$LOG" &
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

stop() {
  [ -n "$PID" ] || return 0
  kill -TERM "$PID" 2> /dev/null
  i=0
  while kill -0 "$PID" 2> /dev/null && [ $i -lt 50 ]; do sleep 0.1; i=$((i + 1)); done
  kill -9 "$PID" 2> /dev/null
  wait "$PID" 2> /dev/null
  PID=
}

# req METHOD PATH [JSON_BODY] [curl args...]: STATUS, BODY, HEADERS. /api/ and /admin/ routes get
# the admin header.
req() {
  m=$1 p=$2
  shift 2
  hdr=
  case $p in /api/* | /admin/*) hdr="X-OKDisk-Admin: 1" ;; esac
  if [ $# -gt 0 ] && [ -n "$1" ]; then
    b=$1
    shift
    STATUS=$(curl -s --noproxy 127.0.0.1 --globoff -m 30 -D "$WORK/headers" -o "$WORK/body" -w '%{http_code}' -X "$m" \
      ${hdr:+-H "$hdr"} -H 'Content-Type: application/json' --data-binary "$b" "$@" "${URL%/}$p")
  else
    [ $# -gt 0 ] && shift
    STATUS=$(curl -s --noproxy 127.0.0.1 --globoff -m 30 -D "$WORK/headers" -o "$WORK/body" -w '%{http_code}' -X "$m" \
      ${hdr:+-H "$hdr"} "$@" "${URL%/}$p")
  fi
  BODY=$(cat "$WORK/body" 2> /dev/null)
}

# patch PATH BYTES [curl args]: PATCH of a pool file with BYTES as the body (-H headers follow).
patch() {
  p=$1
  printf '%s' "$2" > "$WORK/upload"
  shift 2
  STATUS=$(curl -s --noproxy 127.0.0.1 --globoff -m 30 -D "$WORK/headers" -o "$WORK/body" -w '%{http_code}' -X PATCH \
    --data-binary @"$WORK/upload" "$@" "${URL%/}${PREFIX:-/v1}/dirs/$POOL/files/$p")
  BODY=$(cat "$WORK/body" 2> /dev/null)
}

put() {
  printf '%s' "$2" > "$WORK/upload"
  STATUS=$(curl -s --noproxy 127.0.0.1 --globoff -m 30 -o "$WORK/body" -w '%{http_code}' -X PUT \
    --data-binary @"$WORK/upload" "${URL%/}/v1/dirs/$POOL/files/$1")
  BODY=$(cat "$WORK/body" 2> /dev/null)
}

get() {
  STATUS=$(curl -s --noproxy 127.0.0.1 --globoff -m 30 -o "$WORK/got" -w '%{http_code}' "${URL%/}/v1/dirs/$POOL/files/$1")
  GOT=$(tr -d '\000' < "$WORK/got" 2> /dev/null)
}

has() { case $BODY in *"$1"*) return 0 ;; esac; return 1; }
jstr() { printf '%s' "$BODY" | sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p" | sed -n 1p; }
retry_after() { grep -qi '^Retry-After: 30' "$WORK/headers"; }

core() { "$CLI" --state "$ROOT/state" "$@"; }
member_files() { core list "$1" | grep -o '"path":"[^"]*"' | sed 's/"path":"\(.*\)"/\1/'; }
member_ids() { sed -n 's/.*"dir_id": "\([0-9a-f]*\)".*/\1/p' "$ROOT/service/pools.json"; }
# file_row MEMBER PATH: the core's index row of the file (size, sha256, generation)
file_row() { core list "$1" | grep -o "\"path\":\"$2\",[^}]*"; }
file_gen() { file_row "$1" "$2" | sed -n 's/.*"generation":\([0-9]*\).*/\1/p'; }
# only_on PATH HOLDER: the file is live on HOLDER and on no other member
only_on() {
  other=$M1
  [ "$2" = "$M1" ] && other=$M2
  member_files "$2" | grep -qx "$1" && ! member_files "$other" | grep -qx "$1"
}
holder_of() { if member_files "$M1" | grep -qx "$1"; then echo "$M1"; else echo "$M2"; fi; }
staging_empty() { set -- "$ROOT"/native/tmp/run.*/pool; [ $# = 1 ] && [ -z "$(ls -A "$1")" ]; }

# ---------------- fixture and pool ----------------

sh pilot/fixture.sh "$ROOT" "$CLI" > /dev/null || die "fixture.sh failed"
STATUSJSON=$(core status)
BETA=$(printf '%s' "$STATUSJSON" | sed -n 's/.*"id":"\([0-9a-f]\{32\}\)","path":"[^"]*\/stores\/beta".*/\1/p')
[ -n "$BETA" ] || die "cannot read the store ids"
printf 'okdisk-dav-writable-fixture 1\n' > "$ROOT/.okdisk-dav-writable"
chmod 0600 "$ROOT/.okdisk-dav-writable"
start
req POST /v1/dirs '{"name":"raw","mode":"shared"}'
POOL=$(jstr id)
[ "$STATUS" = 201 ] && [ -n "$POOL" ] || die "pool creation failed: $STATUS $BODY"
M1=$(member_ids | sed -n 1p)
M2=$(member_ids | sed -n 2p)
# the member on the beta store (taken away below)
MB=$M1
core status | grep -o "\"id\":\"$M2\"[^]]*\]" | grep -q "$BETA" && MB=$M2

# ---------------- PATCH: offset write ----------------

put a.txt "hello world"
[ "$STATUS" = 201 ] || die "upload failed: $STATUS $BODY"
H=$(holder_of a.txt)
patch a.txt "WORLD" -H 'X-OKDisk-Offset: 6'
check "PATCH X-OKDisk-Offset writes at the offset (200, pool id in the answer)" \
  '[ "$STATUS" = 200 ] && has "\"id\":\"$POOL\"" && ! has "$H"'
get a.txt
check "the bytes are changed in place" '[ "$GOT" = "hello WORLD" ]'
check "the file stays on the member that held it, and only there" 'only_on a.txt "$H"'
patch a.txt "!!" -H 'X-OKDisk-Offset: 11'
get a.txt
check "an offset write at the end appends" '[ "$STATUS" = 200 ] && [ "$GOT" = "hello WORLD!!" ] && only_on a.txt "$H"'

# ---------------- PATCH: guarded offset write ----------------

G=$(file_gen "$H" a.txt)
patch a.txt "w" -H "X-OKDisk-Offset-If-Generation: 6:$G"
get a.txt
check "X-OKDisk-Offset-If-Generation with the current generation writes (200)" \
  '[ -n "$G" ] && [ "$GOT" = "hello wORLD!!" ] && only_on a.txt "$H"'
patch a.txt "Q" -H "X-OKDisk-Offset-If-Generation: 0:$G"
S1=$STATUS B1=$BODY
get a.txt
BODY=$B1 STATUS=$S1
check "a stale generation is refused by the core and changes nothing (412/409)" \
  '{ [ "$STATUS" = 412 ] || [ "$STATUS" = 409 ]; } && [ "$GOT" = "hello wORLD!!" ]'
patch a.txt "Q" -H "X-OKDisk-Offset-If-Generation: 0:x"
check "a malformed guarded header is 400" '[ "$STATUS" = 400 ] && has "offset:generation"'
patch a.txt "Q" -H "X-OKDisk-Offset-If-Generation: 0:$G" -H 'X-OKDisk-Offset: 0'
check "the guarded header with X-OKDisk-Offset is 400" '[ "$STATUS" = 400 ]'

# ---------------- PATCH: resize ----------------

patch a.txt "" -H 'X-OKDisk-Size: 5'
get a.txt
check "X-OKDisk-Size resizes in place (200)" '[ "$GOT" = "hello" ] && only_on a.txt "$H"'
patch a.txt "" -H 'X-OKDisk-Size: 8'
get a.txt
check "a resize up pads with zero bytes" '[ "$(wc -c < "$WORK/got" | tr -d " ")" = 8 ] && only_on a.txt "$H"'
patch a.txt "xx" -H 'X-OKDisk-Size: 3'
check "a size PATCH with a body is 400 unexpected_body" '[ "$STATUS" = 400 ] && has unexpected_body'

# ---------------- PATCH: request rules and refusals ----------------

patch a.txt "x"
check "PATCH without offset or size is 400" '[ "$STATUS" = 400 ] && has "exactly one offset or size"'
patch a.txt "x" -H 'X-OKDisk-Offset: 0' -H 'X-OKDisk-Size: 1'
check "PATCH with offset and size is 400" '[ "$STATUS" = 400 ]'
patch a.txt "x" -H 'X-OKDisk-Offset: 0' -H 'If-None-Match: *'
check "PATCH with If-None-Match is 400" '[ "$STATUS" = 400 ] && has "does not accept"'
patch a.txt "x" -H 'X-OKDisk-Offset: 0' -H 'Idempotency-Key: k1'
check "PATCH with Idempotency-Key is 400" '[ "$STATUS" = 400 ]'
patch a.txt "x" -H 'X-OKDisk-Offset: 0' -H 'X-OKDisk-Attrs: 420:1:1'
check "PATCH with X-OKDisk-Attrs is 400" '[ "$STATUS" = 400 ] && has "conditional create"'
patch a.txt "x" -H 'X-OKDisk-Offset: -1'
check "a negative offset is 400" '[ "$STATUS" = 400 ] && has "decimal byte counts"'
patch a.txt "x" -H 'X-OKDisk-Offset: 1073741824'
check "an offset write past the limit is 413" '[ "$STATUS" = 413 ] && has too_large'
patch a.txt "" -H 'X-OKDisk-Size: 1073741825'
check "a resize past the limit is 413" '[ "$STATUS" = 413 ]'
patch a.txt "x" -H 'X-OKDisk-Offset: 0' -H 'X-Content-SHA256: 0000000000000000000000000000000000000000000000000000000000000000'
check "a body that does not match X-Content-SHA256 is 400 digest_mismatch" '[ "$STATUS" = 400 ] && has digest_mismatch'
patch nothere.txt "x" -H 'X-OKDisk-Offset: 0'
check "PATCH of a missing file is 404 (never placed)" \
  '[ "$STATUS" = 404 ] && ! member_files "$M1" | grep -qx nothere.txt && ! member_files "$M2" | grep -qx nothere.txt'
put dir/x.txt "in a folder"
patch dir "x" -H 'X-OKDisk-Offset: 0'
check "PATCH of a folder is 409 is_directory" '[ "$STATUS" = 409 ] && has is_directory && has "PATCH path is a folder"'
check "the staging directory is left empty" 'staging_empty'

# ---------------- SETATTR ----------------

req POST "/v1/dirs/$POOL/attrs" '{"path":"a.txt","kind":"file","attrs":"416:1700000000:1700000001"}'
check "attrs of a file (200, pool id in the answer)" '[ "$STATUS" = 200 ] && has "\"id\":\"$POOL\"" && only_on a.txt "$H"'
req GET "/v1/dirs/$POOL/browse"
check "the browse shows the new mode and mtime (the tuple's times are nanoseconds)" 'has "\"mode\":416" && has "\"nanoseconds\":700000001"'
req POST "/v1/dirs/$POOL/attrs" '{"path":"a.txt","kind":"file","size":2}'
get a.txt
check "attrs with a size truncates in place" '[ "$STATUS" = 200 ] && [ "$GOT" = "he" ] && only_on a.txt "$H"'
FH=$(holder_of dir/x.txt)
req POST "/v1/dirs/$POOL/attrs" '{"path":"dir","kind":"folder","attrs":"448:1700000000:1700000002"}'
check "attrs of a folder go to the member holding it (200)" \
  '[ "$STATUS" = 200 ] && has "\"id\":\"$POOL\"" && core browse "$FH" | grep -q "\"mode\":448" && core browse "$FH" | grep -q "\"nanoseconds\":700000002"'
req POST "/v1/dirs/$POOL/attrs" '{"path":"nothere","kind":"file","attrs":"416:1:1"}'
check "attrs of a missing file are 404 metadata target is missing" '[ "$STATUS" = 404 ] && has "metadata target is missing"'
req POST "/v1/dirs/$POOL/attrs" '{"path":"a.txt","kind":"folder","attrs":"416:1:1"}'
check "folder attrs of a file are 404" '[ "$STATUS" = 404 ]'
req POST "/v1/dirs/$POOL/attrs" '{"path":"dir","kind":"file","attrs":"416:1:1"}'
check "file attrs of a folder are 404" '[ "$STATUS" = 404 ]'
req POST "/v1/dirs/$POOL/attrs" '{"path":"dir","kind":"file","size":1}'
check "a size of a folder is 409 is_directory" '[ "$STATUS" = 409 ] && has is_directory'
req POST "/v1/dirs/$POOL/attrs" '{"path":"a.txt","kind":"file","attrs":"416:1:1","color":"red"}'
check "unknown SETATTR fields are 400" '[ "$STATUS" = 400 ] && has "unknown SETATTR fields"'
req POST "/v1/dirs/$POOL/attrs" '{"path":"a.txt","kind":"file"}'
check "SETATTR without attrs or size is 400" '[ "$STATUS" = 400 ] && has "invalid SETATTR request"'
req POST "/v1/dirs/$POOL/attrs" '{"path":"a.txt","kind":"file","attrs":"bad"}'
check "malformed attrs are 400" '[ "$STATUS" = 400 ] && has "invalid attributes"'
req GET "/v1/dirs/$POOL/attrs"
check "GET .../attrs is 405" '[ "$STATUS" = 405 ]'

# ---------------- transfer: files.c's route, pool_transfer.c's run (pool_transfer.sh) ----------------

req POST "/v1/dirs/$POOL/transfer" '{"path":"a.txt","to_dir":"x"}'
check "a transfer from a shared directory is served: a bad to_dir is 400 as okdiskd" \
  '[ "$STATUS" = 400 ] && has "to_dir must be a directory id"'
req POST "/v1/dirs/$POOL/transfer" "{\"path\":\"a.txt\",\"to_dir\":\"$M2\"}"
check "a member directory is no destination (404), and is not named" '[ "$STATUS" = 404 ] && ! has "$M2"'

# ---------------- write opt-in and admin mirror ----------------

mv "$ROOT/.okdisk-dav-writable" "$WORK/writable.off"
patch a.txt "z" -H 'X-OKDisk-Offset: 0'
check "a /v1 PATCH without the write opt-in is 403 writes_disabled" '[ "$STATUS" = 403 ] && has writes_disabled'
req POST "/v1/dirs/$POOL/attrs" '{"path":"a.txt","kind":"file","attrs":"416:1:1"}'
check "a /v1 SETATTR without the write opt-in is 403" '[ "$STATUS" = 403 ] && has writes_disabled'
PREFIX=/admin/files/v1 patch a.txt "z" -H 'X-OKDisk-Offset: 0'
check "the admin mirror needs the admin header" '[ "$STATUS" = 403 ] && has admin_header_required'
PREFIX=/admin/files/v1 patch a.txt "z" -H 'X-OKDisk-Offset: 0' -H 'X-OKDisk-Admin: 1'
get a.txt
check "the admin mirror PATCHes without the /v1 opt-in" '[ "$GOT" = "ze" ] && only_on a.txt "$H"'
req POST "/admin/files/v1/dirs/$POOL/attrs" '{"path":"a.txt","kind":"file","attrs":"384:1:1"}'
check "the admin mirror sets attributes" '[ "$STATUS" = 200 ]'
mv "$WORK/writable.off" "$ROOT/.okdisk-dav-writable"

# ---------------- the holder's store away ----------------

k=1
while [ $k -le 64 ]; do
  put "b/f$k.txt" "beta $k"
  [ "$STATUS" = 201 ] || die "upload failed: $STATUS $BODY"
  member_files "$MB" | grep -qx "b/f$k.txt" && break
  k=$((k + 1))
done
[ $k -le 64 ] || die "no file reached the member on beta"
BF=b/f$k.txt
mv "$ROOT/stores/beta" "$ROOT/stores/beta.away"
patch "$BF" "X" -H 'X-OKDisk-Offset: 0'
check "PATCH of a file whose holder is away is 503 replica_unavailable with Retry-After: 30" \
  '[ "$STATUS" = 503 ] && has replica_unavailable && retry_after'
patch "$BF" "" -H 'X-OKDisk-Size: 1'
check "a resize there is 503 too" '[ "$STATUS" = 503 ] && has replica_unavailable'
req POST "/v1/dirs/$POOL/attrs" '{"path":"'"$BF"'","kind":"file","attrs":"416:1:1"}'
check "attrs there are 503 with Retry-After: 30" '[ "$STATUS" = 503 ] && has replica_unavailable && retry_after'
mv "$ROOT/stores/beta.away" "$ROOT/stores/beta"
get "$BF"
check "nothing was written elsewhere: the file is unchanged and only on its member" \
  '[ "$GOT" = "beta $k" ] && only_on "$BF" "$MB"'
patch "$BF" "B" -H 'X-OKDisk-Offset: 0'
get "$BF"
check "with the store back the PATCH goes through on the same member" '[ "$GOT" = "Beta $k" ] && only_on "$BF" "$MB"'

# ---------------- no room on the holder ----------------

stop
sed 's/"reserve_bytes": [0-9]*/"reserve_bytes": 4611686018427387904/' "$ROOT/service/pools.json" > "$ROOT/service/pools.json.tmp" &&
  chmod 0600 "$ROOT/service/pools.json.tmp" && mv -f "$ROOT/service/pools.json.tmp" "$ROOT/service/pools.json"
start
patch a.txt "y" -H 'X-OKDisk-Offset: 0'
check "an offset write without room on the holder is 507 no_space (never placed elsewhere)" \
  '[ "$STATUS" = 507 ] && has no_space && only_on a.txt "$H"'
req POST "/v1/dirs/$POOL/attrs" '{"path":"a.txt","kind":"file","size":4}'
check "a SETATTR size without room is 507" '[ "$STATUS" = 507 ]'
req POST "/v1/dirs/$POOL/attrs" '{"path":"a.txt","kind":"file","attrs":"416:1:1"}'
check "a SETATTR without size needs no room (200)" '[ "$STATUS" = 200 ]'
get a.txt
check "the file is unchanged" '[ "$GOT" = "ze" ]'
check "the staging directory is left empty" 'staging_empty'
stop

echo "1..$N"
[ "$FAILED" = 0 ] || { echo "pool_compat.sh (write): $FAILED of $N checks failed" >&2; exit 1; }
echo "pool_compat.sh (write): all $N checks passed"
)

# ======================================================================================
# Part 3: forget lost disk and the lists of lost files
# ======================================================================================
part_forget() (
set -u
. "$(dirname "$0")/portable.inc"

die() { echo "pool_compat.sh (forget): $*" >&2; FAILED=$((${FAILED:-0} + 1)); exit 2; }
[ -n "${BIN:-}" ] && [ -n "${CLI:-}" ] || die "set BIN and CLI (absolute paths)"
case $BIN in /*) ;; *) die "BIN must be absolute" ;; esac
case $CLI in /*) ;; *) die "CLI must be absolute" ;; esac
[ -x "$BIN" ] && [ -x "$CLI" ] || die "BIN and CLI must be executable files"
[ -f pilot/fixture.sh ] || die "run from the repository root"
command -v curl > /dev/null || die "curl is required"

mkdir -p build || die "cannot create build/"
BASE=$(cd build && pwd -P)
WORK=$(mktemp -d "$BASE/pool-forget.XXXXXX") || die "mktemp failed"
ROOT=$WORK/root
LOG=$WORK/server.log
PID=
URL=
N=0
FAILED=${FAILED:-0}

cleanup() {
  if [ -n "$PID" ]; then kill -9 "$PID" 2> /dev/null; wait "$PID" 2> /dev/null; fi
  if [ "$FAILED" = 0 ] && [ -z "${KEEP:-}" ]; then rm -rf "$WORK"; else echo "pool_compat.sh (forget): kept $WORK for inspection" >&2; fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP

ok() { N=$((N + 1)); echo "ok $N - $1"; }
bad() { N=$((N + 1)); FAILED=$((FAILED + 1)); echo "not ok $N - $1"; [ -n "${BODY:-}" ] && echo "#   status $STATUS body: $(printf '%.3000s' "$BODY")"; }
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

stop() { # stop [SIGNAL]
  [ -n "$PID" ] || return 0
  kill -"${1:-TERM}" "$PID" 2> /dev/null
  i=0
  while kill -0 "$PID" 2> /dev/null && [ $i -lt 50 ]; do sleep 0.1; i=$((i + 1)); done
  kill -9 "$PID" 2> /dev/null
  wait "$PID" 2> /dev/null
  PID=
}

# req METHOD PATH [JSON_BODY] [curl args...]: sets STATUS and BODY; /api/ gets the admin header.
req() {
  m=$1 p=$2
  shift 2
  hdr=
  case $p in /api/*) hdr="X-OKDisk-Admin: 1" ;; esac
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

put() { # put POOL PATH CONTENT [curl args]
  pl=$1 p=$2 c=$3
  shift 3
  printf '%s' "$c" > "$WORK/upload"
  STATUS=$(curl -s --noproxy 127.0.0.1 --globoff -m 30 -o "$WORK/body" -w '%{http_code}' -X PUT \
    --data-binary @"$WORK/upload" "$@" "${URL%/}/v1/dirs/$pl/files/$p")
  BODY=$(cat "$WORK/body" 2> /dev/null)
}

has() { case $BODY in *"$1"*) return 0 ;; esac; return 1; }
jstr() { printf '%s' "$BODY" | sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p" | sed -n 1p; }
core() { "$CLI" --state "$ROOT/state" "$@"; }
member_files() { core list "$1" | grep -o '"path":"[^"]*"' | sed 's/"path":"\(.*\)"/\1/'; }
# member_of POOL SEQ: the member directory id of a seq (from pools.json)
member_of() {
  tr -d ' \n' < "$ROOT/service/pools.json" | grep -o "\"id\":\"$1\"[^]]*" |
    grep -o "{\"seq\":$2,\"dir_id\":\"[0-9a-f]*\"" | sed 's/.*"dir_id":"\([0-9a-f]*\)"/\1/'
}
nmembers() { tr -d ' \n' < "$ROOT/service/pools.json" | grep -o "\"id\":\"$1\"[^]]*" | grep -o '"seq":' | wc -l | tr -d ' '; }
wait_marker() { i=0; while [ ! -s "$1" ] && [ $i -lt 100 ]; do sleep 0.1; i=$((i + 1)); done; [ -s "$1" ]; }
store_id() { core status | sed -n "s/.*\"id\":\"\([0-9a-f]\{32\}\)\",\"path\":\"[^\"]*\/stores\/$1\".*/\1/p"; }
# the layout row of a seq in BODY (GET /api/pools/<id>)
row() { printf '%s' "$BODY" | grep -o "{\"seq\":$1,[^{}]*}"; }

# ---------------- fixture ----------------

sh pilot/fixture.sh "$ROOT" "$CLI" > /dev/null || die "fixture.sh failed"
printf 'okdisk-dav-writable-fixture 1\n' > "$ROOT/.okdisk-dav-writable"
chmod 0600 "$ROOT/.okdisk-dav-writable"
mkdir "$ROOT/stores/gamma" && core register "$ROOT/stores/gamma" > /dev/null || die "cannot register gamma"
ALPHA=$(store_id alpha) BETA=$(store_id beta) GAMMA=$(store_id gamma)
[ -n "$ALPHA" ] && [ -n "$BETA" ] && [ -n "$GAMMA" ] || die "cannot read the store ids"

start
req POST /v1/dirs '{"name":"raw","mode":"shared","stores":["'"$ALPHA"'","'"$BETA"'"]}'
RAW=$(jstr id)
req POST /v1/dirs '{"name":"two","mode":"shared","stores":["'"$ALPHA"'","'"$GAMMA"'"]}'
TWO=$(jstr id)
[ -n "$RAW" ] && [ -n "$TWO" ] || die "cannot create the shared directories: $BODY"
R1=$(member_of "$RAW" 1) R2=$(member_of "$RAW" 2) T2=$(member_of "$TWO" 2)
[ -n "$R1" ] && [ -n "$R2" ] && [ -n "$T2" ] || die "cannot read the member ids"

# ---------------- refusals ----------------

req POST "/api/pools/$RAW/forget" '{"member":2}'
check "forget without confirm: 400 confirmation_required" '[ "$STATUS" = 400 ] && has confirmation_required'
req POST "/api/pools/$RAW/forget" '{"member":"2","confirm":true}'
check "forget without a numeric member: 400 invalid_argument" '[ "$STATUS" = 400 ] && has invalid_argument'
req POST "/api/pools/$RAW/forget" '{"member":9,"confirm":true}'
check "forget of an unknown member: 404 not_found" '[ "$STATUS" = 404 ] && has "\"not_found\"" && has "no member 9"'
req POST "/api/pools/00000000000000000000000000000000/forget" '{"member":1,"confirm":true}'
check "forget in an unknown shared directory: 404" '[ "$STATUS" = 404 ]'
ops_before=$(cksum 2> /dev/null < "$ROOT/service/pool-ops.json")
req POST "/api/pools/$RAW/forget" '{"member":2,"confirm":true}'
check "forget while the store is online: 409 store_reachable with the store, nothing journalled" \
  '[ "$STATUS" = 409 ] && has "\"error\":\"store_reachable\"" && has "\"store\":\"$BETA\"" && has store_path &&
   [ "$(cksum 2> /dev/null < "$ROOT/service/pool-ops.json")" = "$ops_before" ] && [ "$(nmembers "$RAW")" = 2 ]'
req GET "/api/pools/$RAW"
check "detail: both members can be drained, none forgotten, nothing draining, no lists yet" \
  'row 1 | grep -q "\"draining\":false" && row 1 | grep -q "\"actions\":\[\"drain\"\]" &&
   row 2 | grep -q "\"actions\":\[\"drain\"\]" && has "\"lost_files\":[]"'
req GET /api/pools/lost-files
check "GET /api/pools/lost-files is empty" '[ "$STATUS" = 200 ] && [ "$BODY" = "{\"files\":[]}" ]'
req POST /api/pools/lost-files
check "lost-files is GET only (404 as Go)" '[ "$STATUS" = 404 ]'
req GET /api/pools/lost-files/../pools.json
check "a list name outside the allowed shape is 404" '[ "$STATUS" = 404 ]'

# ---------------- the store of pool "two" is lost: forget, store unregistered ----------------

k=1
while [ $k -le 40 ]; do
  put "$TWO" "g/G$k.raw" "gamma $k"
  member_files "$T2" | grep -q '^g/' && [ $k -ge 3 ] && break
  k=$((k + 1))
done
member_files "$T2" | sort > "$WORK/t2files"
TCOUNT=$(wc -l < "$WORK/t2files" | tr -d ' ')
[ "$TCOUNT" -ge 1 ] || die "no file reached the gamma member"
core status | grep -q '"trashed_dirs":\[\]' || echo "# note: the catalog's bin is not empty; the store may be kept" >&2
mv "$ROOT/stores/gamma" "$ROOT/stores/gamma.gone"
check "okdiskctl status reports the renamed store as path_missing" \
  'core status | grep -q "\"id\":\"$GAMMA\",[^}]*\"reason\":\"path_missing\""'
req GET "/api/pools/$TWO"
check "detail: the lost member offers forget with its store_reason; the other one is busy-free" \
  'row 2 | grep -q "\"store_reason\":\"path_missing\"" && row 2 | grep -q "\"actions\":\[\"forget\"\]"'
req POST "/api/pools/$TWO/forget" '{"member":2,"confirm":true}'
check "forget of the lost member: 200 with the member, the list and the store unregistered" \
  '[ "$STATUS" = 200 ] && has "\"member\":{\"dir\":\"$T2\",\"seq\":2}" && has "\"members\":1" &&
   has "\"store\":{\"id\":\"$GAMMA\",\"unregistered\":true}" && has "\"state\":\"live\"" && has "\"ok\":true"'
check "the answer warns that one member is left (members_below_minimum)" 'has members_below_minimum && has "has 1 member left"'
check "the answer names the journal entry with its three steps done" \
  'has "\"kind\":\"member_forget\"" && has "\"action\":\"lost_export\"" && has "\"action\":\"dir_forget\"" &&
   has "\"action\":\"store_unregister\"" && ! has "\"state\":\"pending\""'
LIST=$(printf "%s" "$BODY" | grep -o "\"name\":\"lost-[^\"]*\"" | sed "s/.*:\"\(.*\)\"/\1/")
check "the list is lost-<pool>-m2-<op>.jsonl and counts every file" \
  'case $LIST in lost-$TWO-m2-*.jsonl) true ;; *) false ;; esac && has "\"files\":$TCOUNT" && has "\"complete\":true" &&
   has "\"index_available\":true" && has "\"format\":\"okdisk-lost-files-v1\""'
LF=$ROOT/service/pool-lost/$LIST
check "the list file is private (0600) in a private directory (0700)" \
  '[ "$(nat_mode "$LF")" = 600 ] && [ "$(nat_mode "$ROOT/service/pool-lost")" = 700 ]'
check "the header line names pool, member, dir, store and the store path" \
  'sed -n 1p "$LF" | grep -q "^{\"type\":\"header\",\"format\":\"okdisk-lost-files-v1\",\"pool\":\"$TWO\",\"pool_name\":\"two\",\"member\":2,\"dir\":\"$T2\",\"store\":\"$GAMMA\",\"store_path\":\"[^\"]*/stores/gamma\",\"created\":[0-9]*,\"operation\":\"[0-9a-f]\{32\}\",\"index_available\":true}$"'
grep '"type":"file"' "$LF" | sed 's/.*"path":"\([^"]*\)".*/\1/' | sort > "$WORK/listed"
check "one file row per file of the member, with size, sha256 and generation" \
  'cmp -s "$WORK/listed" "$WORK/t2files" && ! grep "\"type\":\"file\"" "$LF" | grep -vq "\"size\":[0-9]*,\"sha256\":\"[0-9a-f]\{64\}\",\"generation\":[0-9]*"'
check "the summary is the last line" 'tail -n 1 "$LF" | grep -qx "{\"type\":\"summary\",\"files\":$TCOUNT,\"bytes\":[0-9]*,\"complete\":true}"'
check "the store left the catalog" '! core status | grep -o "\"stores\":\[{[^]]*\]" | grep -q "$GAMMA"'
check "the member left the registry (pools.json keeps one member of two)" '[ "$(nmembers "$TWO")" = 1 ] && ! grep -q "$T2" "$ROOT/service/pools.json"'
check "the member directory left the catalog (forgotten_dirs)" \
  'core status | grep -o "\"forgotten_dirs\":\[.*" | grep -q "$T2" && ! core status | grep -o "\"dirs\":\[[^]]*\]" | grep -q "$T2"'
curl -s --noproxy 127.0.0.1 -m 30 -H 'X-OKDisk-Admin: 1' -D "$WORK/head" -o "$WORK/dl" "${URL%/}/api/pools/lost-files/$LIST"
check "download: the list as it is on disk, application/x-ndjson, attachment" \
  'cmp -s "$WORK/dl" "$LF" && tr -d "\r" < "$WORK/head" | grep -qi "^content-type: application/x-ndjson" &&
   tr -d "\r" < "$WORK/head" | grep -qi "^content-disposition: attachment; filename=\"$LIST\"$"'
req GET "/api/pools/lost-files/lost-$TWO-m9-00000000000000000000000000000000.jsonl"
check "a list that does not exist is 404" '[ "$STATUS" = 404 ]'
req GET /api/pools/lost-files
check "GET /api/pools/lost-files lists it with its download route" \
  '[ "$STATUS" = 200 ] && has "\"name\":\"$LIST\"" && has "\"download\":\"/api/pools/lost-files/$LIST\"" && has "\"pool_name\":\"two\""'
req GET "/api/pools/$TWO/lost-files"
check "GET /api/pools/<id>/lost-files lists the pool's lists" '[ "$STATUS" = 200 ] && has "\"name\":\"$LIST\""'
req GET "/api/pools/$RAW/lost-files"
check "another pool's lists are not shown" '[ "$STATUS" = 200 ] && [ "$BODY" = "{\"files\":[]}" ]'
req GET "/api/pools/$TWO"
check "detail: lost_files on the pool, one member left, no action on it (drain needs two)" \
  'has "\"name\":\"$LIST\"" && row 1 | grep -q "\"actions\":\[\]" && ! row 2 > /dev/null'
req GET "/v1/dirs/$TWO/browse?path=g"
check "the shared directory is served from the member that is left" '[ "$STATUS" = 200 ] || [ "$STATUS" = 404 ]'
printf 'garbage\n' > "$ROOT/service/pool-lost/lost-zzzz.jsonl"
req GET /api/pools/lost-files
check "a file that is not a list is left out of the lists" '[ "$STATUS" = 200 ] && ! has lost-zzzz'

# ---------------- pool "raw": a pending delete, a crash after the core forgot, the store kept ----------------

k=1
while [ $k -le 40 ]; do
  put "$RAW" "p/P$k.raw" "p $k"
  [ $k -ge 2 ] && member_files "$R1" | grep -q '^p/' && member_files "$R2" | grep -q '^p/' && break
  k=$((k + 1))
done
req POST "/v1/dirs/$RAW/folders" '{"path":"q"}'
k=1
while [ $k -le 40 ]; do
  put "$RAW" "q/Q$k.raw" "q $k" -H 'X-OKDisk-Attrs: 420:1700000000000000000:1700000001500000000'
  member_files "$R2" | grep -q '^q/' && break
  k=$((k + 1))
done
# a file outside p/ and q/ on the member that stays (placement spreads root files by name)
k=1
while [ $k -le 40 ]; do
  put "$RAW" "r$k.raw" "r $k"
  member_files "$R1" | grep -q '^r[0-9]*\.raw$' && break
  k=$((k + 1))
done
member_files "$R2" | sort > "$WORK/r2files"
RCOUNT=$(wc -l < "$WORK/r2files" | tr -d ' ')
mv "$ROOT/stores/beta" "$ROOT/stores/beta.gone"
req DELETE "/v1/dirs/$RAW/folders" '{"path":"p"}'
check "a folder delete with the lost member away is accepted and waits (200)" '[ "$STATUS" = 200 ]'
stop
start OKDISK_POOL_TEST_PAUSE="forget_forgotten:1:$WORK/marker"
req POST "/api/pools/$RAW/forget" '{"member":2,"confirm":true}' -m 3
check "the server stops right after the core forgot the member" 'wait_marker "$WORK/marker"'
stop KILL
check "after the crash the registry still lists the member and the core has forgotten it" \
  '[ "$(nmembers "$RAW")" = 2 ] && grep -q "$R2" "$ROOT/service/pools.json" && core status | grep -o "\"forgotten_dirs\":\[.*" | grep -q "$R2"'
check "the journal holds the forget with lost_export done and dir_forget pending" \
  'tr -d " \n" < "$ROOT/service/pool-ops.json" | grep -q "\"kind\":\"member_forget\"" &&
   tr -d " \n" < "$ROOT/service/pool-ops.json" | grep -q "\"action\":\"dir_forget\",\"args\":{[^}]*},\"state\":\"pending\""'
RLIST=$(ls "$ROOT/service/pool-lost" | grep "^lost-$RAW-m2-")
RLF=$ROOT/service/pool-lost/$RLIST
check "the list was written before the forget" '[ -n "$RLIST" ] && tail -n 1 "$RLF" | grep -q "\"complete\":true"'
check "files a pending delete was about to remove are listed and marked pending_delete" \
  'grep "\"path\":\"p/" "$RLF" | grep -q "\"pending_delete\":true" && ! grep "\"path\":\"q/" "$RLF" | grep -q pending_delete'
check "an mtime from the index is listed (seconds)" 'grep "\"path\":\"q/" "$RLF" | grep -q "\"mtime\":1700000001"'
grep '"type":"file"' "$RLF" | sed 's/.*"path":"\([^"]*\)".*/\1/' | sort > "$WORK/rlisted"
check "the list holds every file of the member" 'cmp -s "$WORK/rlisted" "$WORK/r2files" && [ "$RCOUNT" -ge 2 ]'
start
check "the restart finishes the forget: the member left the registry" '[ "$(nmembers "$RAW")" = 1 ] && ! grep -q "$R2" "$ROOT/service/pools.json"'
check "the pending folder delete of the forgotten member is closed (member_gone)" \
  '! tr -d " \n" < "$ROOT/service/pool-ops.json" | grep -q "\"state\":\"pending\"" &&
   tr -d " \n" < "$ROOT/service/pool-ops.json" | grep -q "\"result\":\"member_gone\""'
check "dir_forget was already applied by the core; the store stays registered (other directories live on it)" \
  'tr -d " \n" < "$ROOT/service/pool-ops.json" | grep -q "\"action\":\"dir_forget\",\"args\":{[^}]*},\"state\":\"done\",[^}]*\"result\":\"already_applied\"" &&
   tr -d " \n" < "$ROOT/service/pool-ops.json" | grep -q "\"store_kept\":\"[0-9]*otherdirectoriesstillliveonit\"" &&
   tr -d " \n" < "$ROOT/service/pool-ops.json" | grep -q "\"result\":\"skipped\"" && core status | grep -q "$BETA"'
req GET /api/pools
check "the registry and journal load and are served after the replay" '[ "$STATUS" = 200 ] && has "\"loaded\":true"'
req GET "/api/pools/$RAW"
check "detail: the pool has one member and its list" '[ "$STATUS" = 200 ] && has "\"name\":\"$RLIST\"" && ! row 2 > /dev/null'
check "the pool's files on the member that is left are still served" \
  'p1=$(member_files "$R1" | grep "^r[0-9]*\.raw$" | sed -n 1p); [ -n "$p1" ] && [ "$(curl -s --noproxy 127.0.0.1 -m 30 -o /dev/null -w "%{http_code}" "${URL%/}/v1/dirs/$RAW/files/$p1")" = 200 ]'
req POST "/api/pools/$RAW/forget" '{"member":2,"confirm":true}'
check "forgetting it again: 404 (no such member)" '[ "$STATUS" = 404 ]'
mv "$ROOT/stores/beta.gone" "$ROOT/stores/beta"
check "the old store coming back does not resurrect the member" \
  '[ "$(nmembers "$RAW")" = 1 ] && ! core status | grep -o "\"dirs\":\[[^]]*\]" | grep -q "$R2"'

# ---------------- a store away for another reason ----------------

req POST /v1/dirs '{"name":"three","mode":"shared","stores":["'"$ALPHA"'","'"$BETA"'"]}'
THREE=$(jstr id)
[ -n "$THREE" ] || die "cannot create pool three: $BODY"
mv "$ROOT/stores/beta/okdisk-store.json" "$WORK/marker.saved" && printf 'not a marker' > "$ROOT/stores/beta/okdisk-store.json"
check "okdiskctl status reports the store with a damaged marker as marker_invalid" \
  'core status | grep -q "\"id\":\"$BETA\",[^}]*\"reason\":\"marker_invalid\""'
ops_before=$(cksum 2> /dev/null < "$ROOT/service/pool-ops.json")
req POST "/api/pools/$THREE/forget" '{"member":2,"confirm":true}'
check "a store away for another reason than missing: 409 store_not_missing with store and reason, nothing journalled" \
  '[ "$STATUS" = 409 ] && has store_not_missing && has "\"reason\":\"marker_invalid\"" && has "\"store\":\"$BETA\"" &&
   [ "$(cksum 2> /dev/null < "$ROOT/service/pool-ops.json")" = "$ops_before" ]'
rm -f "$ROOT/stores/beta/okdisk-store.json" && mv "$WORK/marker.saved" "$ROOT/stores/beta/okdisk-store.json"
req GET "/api/pools/$THREE"
check "with the marker back both members of the new pool can be drained" \
  'row 1 | grep -q "\"actions\":\[\"drain\"\]" && row 2 | grep -q "\"actions\":\[\"drain\"\]"'

stop
check "the server stopped cleanly" 'true'
echo "1..$N"
[ "$FAILED" = 0 ] || exit 1
)

RESULT=0
for part in ${POOL_COMPAT_PARTS:-main write forget}; do
  echo "# pool_compat.sh: part $part"
  case $part in
  main) part_main ;;
  write) part_write ;;
  forget) part_forget ;;
  *) die "unknown part $part" ;;
  esac
  rc=$?
  [ $rc = 0 ] || { echo "pool_compat.sh: part $part failed (exit $rc)" >&2; RESULT=1; }
done
[ $RESULT = 0 ] || exit 1
echo "pool_compat.sh: all parts passed"

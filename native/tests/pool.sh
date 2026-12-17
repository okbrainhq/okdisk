#!/bin/sh
# Focused tests of the shared-directory (pool) module, native/pool*.c, against the real okdiskctl
# on a disposable pilot fixture. Run from the repository root:
#
#   BIN=/abs/path/to/server CLI=/abs/path/to/okdiskctl sh native/tests/pool.sh
#
# BIN is started as `$BIN --fixture ROOT --cli CLI --port 0` and must print its URL
# (http://127.0.0.1:PORT/) as the first stdout line. ROOT is a fresh `pilot/fixture.sh` root
# under build/ (removed on success, kept for inspection on failure). Nothing else is touched:
# stores are taken offline by renaming their directory inside ROOT; crashes are SIGKILLs of the
# server at a pause point (OKDISK_POOL_TEST_PAUSE=POINT:N:MARKER). Needs sh, curl, sed, grep,
# cksum. Loopback only. KEEP=1 keeps the work directory (server log included) after a pass.
set -u

die() { echo "pool.sh: $*" >&2; FAILED=$((${FAILED:-0} + 1)); exit 2; }
[ -n "${BIN:-}" ] && [ -n "${CLI:-}" ] || die "set BIN and CLI (absolute paths)"
case $BIN in /*) ;; *) die "BIN must be absolute" ;; esac
case $CLI in /*) ;; *) die "CLI must be absolute" ;; esac
[ -x "$BIN" ] && [ -x "$CLI" ] || die "BIN and CLI must be executable files"
[ -f pilot/fixture.sh ] || die "run from the repository root"
command -v curl > /dev/null || die "curl is required"

mkdir -p build || die "cannot create build/"
BASE=$(cd build && pwd -P)
WORK=$(mktemp -d "$BASE/pool-test.XXXXXX") || die "mktemp failed"
ROOT=$WORK/root
LOG=$WORK/server.log
PID=
URL=
N=0
FAILED=${FAILED:-0}

cleanup() {
  if [ -n "$PID" ]; then kill -9 "$PID" 2> /dev/null; wait "$PID" 2> /dev/null; fi
  # stores renamed away by a failed step come back so the fixture stays inspectable
  [ -d "$ROOT/stores/beta.away" ] && mv "$ROOT/stores/beta.away" "$ROOT/stores/beta"
  if [ "$FAILED" = 0 ] && [ -z "${KEEP:-}" ]; then rm -rf "$WORK"; else echo "pool.sh: kept $WORK for inspection" >&2; fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP

ok() { N=$((N + 1)); echo "ok $N - $1"; }
bad() { N=$((N + 1)); FAILED=$((FAILED + 1)); echo "not ok $N - $1"; [ -n "${BODY:-}" ] && echo "#   status $STATUS body: $(printf '%.600s' "$BODY")"; }
check() { if eval "$2"; then ok "$1"; else bad "$1"; fi; }

# ---------------- server ----------------

start() { # start [VAR=VALUE...]
  : > "$WORK/url"
  env "$@" OKDISK_POOL_RECONCILE_SECONDS="${RECONCILE:-1}" OKDISK_POOL_DRAIN_RETRY_SECONDS=1 \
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

# req METHOD PATH [JSON_BODY] [extra curl args...]: sets STATUS and BODY. JSON bodies get
# Content-Type: application/json. /api/ routes get the admin header.
req() {
  m=$1 p=$2
  shift 2
  set -- "$@"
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

# put PATH CONTENT [curl args]: upload CONTENT to the pool.
put() {
  p=$1 c=$2
  shift 2
  printf '%s' "$c" > "$WORK/upload"
  STATUS=$(curl -s --noproxy 127.0.0.1 --globoff -m 30 -o "$WORK/body" -w '%{http_code}' -X PUT \
    --data-binary @"$WORK/upload" "$@" "${URL%/}/v1/dirs/$POOL/files/$p")
  BODY=$(cat "$WORK/body" 2> /dev/null)
}

get() { # get PATH: sets STATUS and BODY (the file's bytes)
  STATUS=$(curl -s --noproxy 127.0.0.1 --globoff -m 30 -o "$WORK/body" -w '%{http_code}' "${URL%/}/v1/dirs/$POOL/files/$1")
  BODY=$(cat "$WORK/body" 2> /dev/null)
}

has() { case $BODY in *"$1"*) return 0 ;; esac; return 1; }
jstr() { printf '%s' "$BODY" | sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p" | sed -n 1p; }
jint() { printf '%s' "$BODY" | sed -n "s/.*\"$1\":\([0-9-][0-9]*\).*/\1/p" | sed -n 1p; }
count() { printf '%s' "$BODY" | grep -o "$1" | wc -l | tr -d ' '; }

core() { "$CLI" --state "$ROOT/state" "$@"; }
# files of a member directory, one path per line
member_files() { core list "$1" | grep -o '"path":"[^"]*"' | sed 's/"path":"\(.*\)"/\1/'; }
member_ids() { sed -n 's/.*"dir_id": "\([0-9a-f]*\)".*/\1/p' "$ROOT/service/pools.json"; }
away() { mv "$ROOT/stores/beta" "$ROOT/stores/beta.away"; }
back() { mv "$ROOT/stores/beta.away" "$ROOT/stores/beta"; }
wait_marker() { i=0; while [ ! -s "$1" ] && [ $i -lt 100 ]; do sleep 0.1; i=$((i + 1)); done; [ -s "$1" ]; }

# spread FOLDER PREFIX MIN: uploads FOLDER/PREFIXk files (at least MIN) until both members hold
# one, so that a test of an operation spanning both members never depends on the hash.
spread() {
  k=1
  while [ $k -le 64 ]; do
    put "$1/$2$k.raw" "$2 $k"
    if [ $k -ge "$3" ] && member_files "$M1" | grep -q "^$1/" && member_files "$M2" | grep -q "^$1/"; then return 0; fi
    k=$((k + 1))
  done
  die "files under $1 never reached both members"
}

# poll SECONDS COMMAND: repeat COMMAND (eval) until it succeeds.
poll() { t=$(($1 * 10)); i=0; while [ $i -lt $t ]; do eval "$2" && return 0; sleep 0.1; i=$((i + 1)); done; return 1; }

# ---------------- fixture ----------------

sh pilot/fixture.sh "$ROOT" "$CLI" > /dev/null || die "fixture.sh failed"
STATUSJSON=$(core status)
ALPHA=$(printf '%s' "$STATUSJSON" | sed -n 's/.*"id":"\([0-9a-f]\{32\}\)","path":"[^"]*\/stores\/alpha".*/\1/p')
BETA=$(printf '%s' "$STATUSJSON" | sed -n 's/.*"id":"\([0-9a-f]\{32\}\)","path":"[^"]*\/stores\/beta".*/\1/p')
[ -n "$ALPHA" ] && [ -n "$BETA" ] || die "cannot read the store ids"

# Files that predate the daemon where staging lives (the old shared pool-tmp and the daemon's
# tmp): no run may unlink or replace them (each run stages in its own new mkdtemp directory).
mkdir -p "$ROOT/service/pool-tmp" "$ROOT/native/tmp" && chmod 0700 "$ROOT/service" "$ROOT/native" "$ROOT/native/tmp" ||
  die "cannot plant the staging canaries"
printf 'old pool staging file\n' > "$ROOT/service/pool-tmp/x-00000000000000000000000000000000"
printf 'old daemon tmp file\n' > "$ROOT/native/tmp/get-keep"
canaries() {
  [ "$(cat "$ROOT/service/pool-tmp/x-00000000000000000000000000000000" 2> /dev/null)" = "old pool staging file" ] &&
    [ "$(cat "$ROOT/native/tmp/get-keep" 2> /dev/null)" = "old daemon tmp file" ]
}

. "$(dirname "$0")/portable.inc"
start
check "pool staging is the run's own new directory (ROOT/native/tmp/run.*/pool)" \
  'set -- "$ROOT"/native/tmp/run.*/pool; [ $# = 1 ] && [ -d "$1" ] && [ "$(nat_mode "$1")" = 700 ]'

# ---------------- request checks ----------------

STATUS=$(curl -s --noproxy 127.0.0.1 -o "$WORK/body" -w '%{http_code}' "${URL%/}/api/pools"); BODY=$(cat "$WORK/body")
check "admin routes need X-OKDisk-Admin: 1" '[ "$STATUS" = 403 ] && has admin_header_required'
req GET /api/pools '' -H 'Sec-Fetch-Site: cross-site'
check "a cross-site admin request is refused" '[ "$STATUS" = 403 ] && has cross_site_request'
req GET /v1/dirs '' -H 'Sec-Fetch-Site: cross-site'
check "a cross-site files request is refused" '[ "$STATUS" = 403 ] && has cross_site_request'
req GET /api/pools
check "GET /api/pools answers with the registry and journal" '[ "$STATUS" = 200 ] && has "\"loaded\":true" && has "\"pools\":[]"'
# The host refuses a foreign Origin itself; the same-origin one reaches the app's user gate.
req GET /v1/dirs '' -H "Origin: ${URL%/}"
check "a /v1/dirs request with a browser Origin is refused (user gate)" '[ "$STATUS" = 403 ] && has origin_not_allowed'
req GET /v1/dirs '' -H 'Host: example.com'
check "a /v1/dirs request for a foreign Host is refused (host or user gate)" '[ "$STATUS" = 421 ] || [ "$STATUS" = 403 ]'

# ---------------- write opt-in ----------------
# /v1 pool mutations need the fixture's ROOT/.okdisk-dav-writable, as every other /v1 write.
req POST /v1/dirs '{"name":"raw","mode":"shared"}'
check "creating a pool through /v1 without the write opt-in is 403 writes_disabled (no registry)" \
  '[ "$STATUS" = 403 ] && has writes_disabled && [ ! -e "$ROOT/service/pools.json" ]'
printf 'okdisk-dav-writable-fixture 1\n' > "$ROOT/.okdisk-dav-writable"
chmod 0600 "$ROOT/.okdisk-dav-writable"

# ---------------- creation ----------------

req POST /v1/dirs '{"name":"docs","mode":"shared"}'
check "a pool cannot take a plain directory's name (409 exists)" '[ "$STATUS" = 409 ] && has "\"exists\""'
req POST /v1/dirs '{"name":"a/b","mode":"shared"}'
check "a pool name with / is refused (400)" '[ "$STATUS" = 400 ]'
req POST /v1/dirs '{"name":"raw","mode":"shared","replicas":2}'
check "replicas other than 1 are refused (400)" '[ "$STATUS" = 400 ]'
req POST /v1/dirs '{"name":"raw","stores":["'"$ALPHA"'","'"$BETA"'"]}'
check "stores without mode shared are refused (400)" '[ "$STATUS" = 400 ]'
req POST /v1/dirs '{"name":"raw","mode":"shared","stores":["'"$ALPHA"'"]}'
check "one store is not enough (400)" '[ "$STATUS" = 400 ]'
req POST /v1/dirs '{"name":"raw","mode":"shared","stores":["'"$ALPHA"'","'"$ALPHA"'"]}'
check "a repeated store is refused (400)" '[ "$STATUS" = 400 ]'
req POST /v1/dirs '{"name":"raw","mode":"shared"}'
POOL=$(jstr id)
check "create a pool over every online store (201)" '[ "$STATUS" = 201 ] && [ -n "$POOL" ] && has "\"members\":2" && has no_redundancy'
check "pools.json is written, private, and lists two members" \
  '[ "$(member_ids | wc -l | tr -d " ")" = 2 ] && [ "$(nat_mode "$ROOT/service/pools.json")" = 600 ]'
M1=$(member_ids | sed -n 1p)
M2=$(member_ids | sed -n 2p)
check "member directories carry the reserved name" \
  'core status | grep -q "\"name\":\".okdisk-pool/$POOL/1/raw\"" && core status | grep -q "\"name\":\".okdisk-pool/$POOL/2/raw\""'
req POST /v1/dirs '{"name":"raw"}'
check "a plain directory cannot take a pool's name (409)" '[ "$STATUS" = 409 ]'
req POST /v1/dirs '{"name":".okdisk-pool/x"}'
check "the reserved prefix is refused for plain directories (400)" '[ "$STATUS" = 400 ]'
req GET /v1/dirs
check "GET /v1/dirs lists the pool once and hides members" \
  '[ "$STATUS" = 200 ] && has "\"id\":\"$POOL\",\"name\":\"raw\",\"mode\":\"shared\"" && ! has ".okdisk-pool" && has "\"name\":\"photos\""'
req GET "/v1/dirs/$M1/browse"
check "a member directory is not addressable (404)" '[ "$STATUS" = 404 ]'
# The same member id with a percent-encoded first character: files.c decodes it, so the pool
# module must too, or the request would reach the hidden member through files.c.
M1ENC=%$(printf '%02x' "'$(printf '%.1s' "$M1")")${M1#?}
req GET "/v1/dirs/$M1ENC/browse"
check "an encoded member id is not addressable either (404)" '[ "$STATUS" = 404 ]'
req GET "/admin/files/v1/dirs/$M1ENC/files" '' -H 'X-OKDisk-Admin: 1'
check "nor through the admin mirror (404)" '[ "$STATUS" = 404 ]'
printf 'sneak' > "$WORK/upload"
STATUS=$(curl -s --noproxy 127.0.0.1 --globoff -m 30 -o "$WORK/body" -w '%{http_code}' -X PUT \
  --data-binary @"$WORK/upload" "${URL%/}/v1/dirs/$M1ENC/files/sneak.txt")
BODY=$(cat "$WORK/body")
check "an upload to an encoded member id is refused and writes nothing" \
  '[ "$STATUS" = 404 ] && ! member_files "$M1" | grep -q sneak'
req GET "/admin/files/v1/dirs/$M1/browse"
check "the admin mirror of a member needs the admin header (403)" '[ "$STATUS" = 403 ] && has admin_header_required'
req PROPFIND /dav/ '' -H 'Depth: 1'
check "the WebDAV root does not list member directories" '[ "$STATUS" = 207 ] && ! has okdisk-pool && has photos'

# ---------------- uploads and placement ----------------

okall=1
for k in 1 2 3 4 5 6 7 8 9 10 11 12; do
  put "shoot/IMG_$k.CR3" "raw $k" || true; [ "$STATUS" = 201 ] || okall=0
  put "shoot/IMG_$k.xmp" "xmp $k" || true; [ "$STATUS" = 201 ] || okall=0
done
check "24 uploads (201)" '[ $okall = 1 ]'
member_files "$M1" > "$WORK/m1"
member_files "$M2" > "$WORK/m2"
stem_ok=1
for k in 1 2 3 4 5 6 7 8 9 10 11 12; do
  a=$(grep -c "^shoot/IMG_$k\." "$WORK/m1"); b=$(grep -c "^shoot/IMG_$k\." "$WORK/m2")
  { [ "$a" = 2 ] && [ "$b" = 0 ]; } || { [ "$a" = 0 ] && [ "$b" = 2 ]; } || stem_ok=0
done
check "files of one stem land on one member" '[ $stem_ok = 1 ]'
check "new files spread over both members" '[ -s "$WORK/m1" ] && [ -s "$WORK/m2" ]'
get shoot/IMG_3.CR3
check "download serves the bytes" '[ "$STATUS" = 200 ] && [ "$BODY" = "raw 3" ]'
holder=$M1; grep -q '^shoot/IMG_5.CR3$' "$WORK/m2" && holder=$M2
put shoot/IMG_5.CR3 "raw 5 v2"
check "an overwrite stays on the member holding the file" \
  '[ "$STATUS" = 201 ] && member_files "$holder" | grep -q "^shoot/IMG_5.CR3$" && { get shoot/IMG_5.CR3; [ "$BODY" = "raw 5 v2" ]; }'
put shoot "x"
check "an upload onto a folder is a conflict (409)" '[ "$STATUS" = 409 ]'
put shoot/IMG_1.CR3/below "x"
check "an upload below a file is a conflict (409)" '[ "$STATUS" = 409 ]'
put shoot/IMG_1.CR3 "x" -H 'If-None-Match: *'
check "If-None-Match: * on an existing file is refused (412)" '[ "$STATUS" = 412 ]'
put top.txt "abc" -H 'X-Content-SHA256: 0000000000000000000000000000000000000000000000000000000000000000'
check "a wrong X-Content-SHA256 is refused (400 digest_mismatch)" '[ "$STATUS" = 400 ] && has digest_mismatch'
put once.txt "idem" -H 'Idempotency-Key: k-1'
s1=$STATUS
put once.txt "idem" -H 'Idempotency-Key: k-1'
check "an Idempotency-Key replay answers 200 replayed" '[ "$s1" = 201 ] && [ "$STATUS" = 200 ] && has "\"replayed\":true"'
pids=
for i in 1 2 3 4 5 6 7 8; do
  printf 'same %s' "$i" > "$WORK/par$i"
  curl -s --noproxy 127.0.0.1 -m 30 -o "$WORK/parout$i" -w '%{http_code}\n' -X PUT --data-binary @"$WORK/par$i" \
    "${URL%/}/v1/dirs/$POOL/files/race/one.bin" > "$WORK/parcode$i" &
  pids="$pids $!"
done
for p in $pids; do wait "$p"; done
held=0
for m in "$M1" "$M2"; do member_files "$m" | grep -q '^race/one.bin$' && held=$((held + 1)); done
check "8 parallel uploads of one new path: all succeed, one file on one member" \
  '[ "$(cat "$WORK"/parcode* | sort -u)" = 201 ] && [ $held = 1 ]'
put ../x "x" --path-as-is
check "an invalid path is refused (400)" '[ "$STATUS" = 400 ]'
put 'a%2Fb' "x"
check "an encoded / inside a segment is refused (400)" '[ "$STATUS" = 400 ]'
put 'sp%20ace.txt' "spaced"
check "percent-encoded names are decoded per segment (201)" '[ "$STATUS" = 201 ] && has "\"path\":\"sp ace.txt\""'
req GET "/v1/dirs/$POOL/browse?path=shoot"
check "browse merges the members (24 entries, all available)" \
  '[ "$STATUS" = 200 ] && [ "$(count "\"kind\":\"file\"")" = 24 ] && [ "$(count "\"available\":true")" = 24 ] && has "\"degraded\":false"'
req GET "/v1/dirs/$POOL/browse?path=shoot/IMG_1.CR3"
check "browse of a file is 400" '[ "$STATUS" = 400 ]'
req GET "/v1/dirs/$POOL/browse?path=nothere"
check "browse of a missing folder is 404" '[ "$STATUS" = 404 ]'
req GET "/v1/dirs/$POOL/files"
check "the file list has every file of every member" '[ "$STATUS" = 200 ] && [ "$(count "\"path\":")" = 27 ]'
req GET "/v1/dirs/$POOL/capacity"
check "capacity sums the members" '[ "$STATUS" = 200 ] && has "\"mode\":\"shared\"" && has "\"members_available\":2"'
req PATCH "/v1/dirs/$POOL/files/once.txt" '' -H 'X-OKDisk-Offset: 0' --data-binary x
check "changing a file in place goes to its member (200; more in native/tests/pool_compat_write.sh)" \
  '[ "$STATUS" = 200 ] && { get once.txt; [ "$BODY" = "xdem" ]; }'
req POST "/v1/dirs/$POOL/transfer" '{"path":"once.txt","to_dir":"x"}'
check "a transfer between directories is served (pool_transfer.sh): a bad to_dir is 400 as okdiskd" \
  '[ "$STATUS" = 400 ] && has "to_dir must be a directory id"'

# ---------------- folder operations ----------------

req POST "/v1/dirs/$POOL/folders" '{"path":"empty"}'
check "folder create (201)" '[ "$STATUS" = 201 ] && has "\"id\":\"$POOL\""'
req POST "/v1/dirs/$POOL/folders" '{"path":"empty"}'
check "folder create of an existing folder (409 exists)" '[ "$STATUS" = 409 ] && has "\"exists\""'
req POST "/v1/dirs/$POOL/rmdir" '{"path":"shoot"}'
check "rmdir of a folder with files (409 not_empty)" '[ "$STATUS" = 409 ] && has not_empty'
req POST "/v1/dirs/$POOL/rmdir" '{"path":"empty"}'
check "rmdir of an empty folder (200, journalled)" '[ "$STATUS" = 200 ] && has "\"kind\":\"folder_rmdir\"" && has "\"state\":\"done\""'
req PATCH "/v1/dirs/$POOL/folders" '{"path":"shoot","new_path":"trip"}'
check "folder rename across both members (200, one step per member)" \
  '[ "$STATUS" = 200 ] && has "\"kind\":\"folder_rename\"" && [ "$(count "\"action\":\"folder_rename\"")" = 2 ] && has "\"pending\":0"'
req GET "/v1/dirs/$POOL/browse?path=trip"
n=$(count '"kind":"file"')
req GET "/v1/dirs/$POOL/browse?path=shoot"
check "the renamed folder holds every file; the old one is gone" '[ "$n" = 24 ] && [ "$STATUS" = 404 ]'
member_files "$M1" > "$WORK/m1"; member_files "$M2" > "$WORK/m2"
A=$(grep '^trip/IMG_.*\.CR3$' "$WORK/m1" | sed -n 1p)
B=$(grep '^trip/IMG_.*\.CR3$' "$WORK/m2" | sed -n 1p)
get "$A"; acontent=$BODY
req POST "/v1/dirs/$POOL/move" '{"path":"'"$A"'","new_path":"'"$B"'"}'
check "a move over a file on the other member runs through the journal" \
  '[ "$STATUS" = 200 ] && has "\"kind\":\"move_overwrite\"" && has "\"state\":\"done\""'
get "$B"; bc=$BODY
get "$A"
check "the destination has the moved bytes; the source is gone" '[ "$bc" = "$acontent" ] && [ "$STATUS" = 404 ]'
req POST "/v1/dirs/$POOL/move" '{"path":"trip/nothere","new_path":"x"}'
check "move of a missing source (404)" '[ "$STATUS" = 404 ]'
req POST "/v1/dirs/$POOL/folders" '{"path":"gone"}'
put gone/f1 "1"; put gone/f2 "2"; put gone/f3 "3"; put gone/f4 "4"
req DELETE "/v1/dirs/$POOL/folders" '{"path":"gone"}'
check "folder delete: one bin item per member holding part of it" \
  '[ "$STATUS" = 200 ] && has "\"kind\":\"folder_delete\"" && [ "$(jint pending_members)" = 0 ]'

# A broken invariant (by hand with okdiskctl): a file on member 1 and a folder on member 2.
printf clash > "$WORK/clash"
core put "$M1" clash "$WORK/clash" > /dev/null
core folder-create "$M2" clash > /dev/null
ops_before=$(cksum < "$ROOT/service/pool-ops.json")
req POST "/v1/dirs/$POOL/rmdir" '{"path":"clash"}'
check "rmdir of a path whose lowest-seq holder has a file (409 not_directory), nothing journalled" \
  '[ "$STATUS" = 409 ] && has not_directory && [ "$(cksum < "$ROOT/service/pool-ops.json")" = "$ops_before" ]'
req GET /api/pools/check
check "pool check reports the file/folder clash" '[ "$STATUS" = 200 ] && has "\"ok\":false" && has file_folder_clash'
core delete "$M1" clash > /dev/null
core rmdir "$M2" clash > /dev/null
req GET /api/pools/check
check "pool check is clean again" '[ "$STATUS" = 200 ] && has "\"ok\":true"'

# ---------------- a store away ----------------

spread s F 8
member_files "$M2" > "$WORK/m2"
F2=$(grep '^s/' "$WORK/m2" | sed -n 1p)
away
req GET "/v1/dirs/$POOL/browse?path=s"
check "with a store away the listing is degraded and flags its files" \
  '[ "$STATUS" = 200 ] && has "\"degraded\":true" && has "\"available\":false" && has "\"seq\":2"'
get "$F2"
check "a file on the away member is not served (503)" '[ "$STATUS" = 503 ]'
curl -s --noproxy 127.0.0.1 --globoff -m 30 -D "$WORK/head" -o /dev/null "${URL%/}/v1/dirs/$POOL/files/$F2"
check "the 503 carries Retry-After: 30 (standard header)" 'tr -d "\r" < "$WORK/head" | grep -qx "Retry-After: 30"'
put "$F2" "overwrite"
check "an overwrite of a file on the away member is refused (503), never placed elsewhere" '[ "$STATUS" = 503 ]'
put s/NEW.raw "new"
check "a new file still lands on the member that is there (201)" '[ "$STATUS" = 201 ] && member_files "$M1" | grep -q "^s/NEW.raw$"'
req PATCH "/v1/dirs/$POOL/folders" '{"path":"s","new_path":"s2"}'
check "a folder rename with a holder away is refused (503), nothing changed" '[ "$STATUS" = 503 ]'
req DELETE "/v1/dirs/$POOL/folders" '{"path":"s"}'
check "a folder delete with a holder away is accepted and waits (200)" \
  '[ "$STATUS" = 200 ] && [ "$(jint pending_members)" = 1 ] && has "\"state\":\"waiting\"" && has "\"waiting_for\":\"unavailable\""'
req GET "/v1/dirs/$POOL/browse"
check "the deleted folder is hidden at once, also its part on the away member" '[ "$STATUS" = 200 ] && ! has "\"name\":\"s\""'
put s/F1.raw "again"
check "the name can be used again at once (201)" '[ "$STATUS" = 201 ]'
req GET /api/pools/ops
check "the journal shows the entry as waiting" '[ "$STATUS" = 200 ] && has "\"waiting\":1"'
back
check "the reconciler replays the step when the store is back" \
  'poll 15 "req GET /api/pools/ops; has \"\\\"reconcile_interval_seconds\\\":1,\\\"pending\\\":0\""'
check "the away member's part is gone from its store" '! member_files "$M2" | grep -q "^s/"'

# ---------------- crash in the middle of a folder rename ----------------

spread t G 6
tcount=$(member_files "$M1" | grep -c '^t/'); tcount=$((tcount + $(member_files "$M2" | grep -c '^t/')))
stop
start OKDISK_POOL_TEST_PAUSE="after_commit:1:$WORK/marker1"
req PATCH "/v1/dirs/$POOL/folders" '{"path":"t","new_path":"t2"}' -m 3
check "the server stops after the first member commit" 'wait_marker "$WORK/marker1"'
stop KILL
away
RECONCILE=3600
start
RECONCILE=1
req GET "/v1/dirs/$POOL/browse"
check "after the crash the rename is half applied in plain sight" '[ "$STATUS" = 200 ] && has "\"name\":\"t\"" && has "\"name\":\"t2\""'
put x.txt "x"
check "writes are refused while it is half applied (503)" '[ "$STATUS" = 503 ]'
back
put x.txt "x"
check "the next write completes the replay first, then succeeds (201)" '[ "$STATUS" = 201 ]'
req GET /api/pools/ops
check "the replayed step that had committed is recorded as already_applied" \
  'has "\"result\":\"already_applied\"" && has "\"kind\":\"folder_rename\""'
req GET "/v1/dirs/$POOL/browse?path=t2"
n=$(count '"kind":"file"')
req GET "/v1/dirs/$POOL/browse?path=t"
check "every file is under the new name" '[ "$n" = "$tcount" ] && [ "$STATUS" = 404 ]'
stop
start

# ---------------- drain with a crash ----------------

spread d D 8
member_files "$M2" > "$WORK/m2drain"
req GET "/v1/dirs/$POOL/files"
printf '%s' "$BODY" | grep -o '"path":"[^"]*","sha256":"[^"]*"' | sort > "$WORK/before"
req POST "/api/pools/$POOL/drain" '{"member":2}'
check "a drain is refused while the member's bin holds items (409 bin_not_empty)" '[ "$STATUS" = 409 ] && has bin_not_empty'
stop
start OKDISK_POOL_TEST_PAUSE="drain_copied:2:$WORK/marker2"
req POST "/api/pools/$POOL/drain" '{"member":2,"discard_bin":true}'
check "the drain starts (202)" '[ "$STATUS" = 202 ] && has "\"state\":\"moving\""'
check "the server stops in the middle of moving a file" 'wait_marker "$WORK/marker2"'
stop KILL
check "the journal names the file in transfer" 'grep -q "\"phase\": \"copy\"" "$ROOT/service/pool-ops.json"'
start
check "after the restart the drain settles the file and finishes" \
  'poll 30 "req GET /api/pools/$POOL/drain; has \"\\\"state\\\":\\\"done\\\"\""'
req GET "/v1/dirs/$POOL/files"
printf '%s' "$BODY" | grep -o '"path":"[^"]*","sha256":"[^"]*"' | sort > "$WORK/after"
check "every file is still there with the same content, each on one member" 'cmp -s "$WORK/before" "$WORK/after"'
check "the drained member left the registry" '[ "$(member_ids | wc -l | tr -d " ")" = 1 ] && [ "$(member_ids)" = "$M1" ]'
check "the drained member directory is purged from the catalog" 'core status | grep -q "\"purged_dirs\":\[.*$M2"'
DM=$(grep '^d/' "$WORK/m2drain" | sed -n 1p)
DK=${DM#d/D}
DK=${DK%.raw}
get "$DM"
check "a moved file is served from its new member" '[ "$STATUS" = 200 ] && [ "$BODY" = "D $DK" ] && member_files "$M1" | grep -qx "$DM"'
req POST "/api/pools/$POOL/members" '{"store":"'"$BETA"'"}'
check "the store is added back as a new member (seq 3)" '[ "$STATUS" = 200 ] && has "\"seq\":3"'
M3=$(member_ids | sed -n 2p)
req POST "/api/pools/$POOL/members" '{"store":"'"$BETA"'"}'
check "a second member on the same store is refused (400)" '[ "$STATUS" = 400 ]'
req POST "/api/pools/$POOL/forget" '{"member":1,"confirm":true}'
check "forgetting a member whose store is online is refused (409 store_reachable), nothing changed" \
  '[ "$STATUS" = 409 ] && has store_reachable && [ "$(member_ids | wc -l | tr -d " ")" = 2 ]'

# ---------------- the pool as a whole ----------------

for i in 1 2 3 4; do put "e/E$i.txt" "e$i"; done
away
req DELETE "/v1/dirs/$POOL"
check "a scheduled delete with a member away (200, deleted, 1 pending)" \
  '[ "$STATUS" = 200 ] && has "\"state\":\"deleted\"" && [ "$(jint pending_members)" = 1 ]'
req GET /v1/dirs
check "a deleted pool is not listed" '! has "\"id\":\"$POOL\""'
req GET "/v1/dirs/$POOL/browse"
check "a deleted pool is not served, also its part on the away member (404)" '[ "$STATUS" = 404 ]'
req DELETE "/v1/dirs/$POOL"
check "the user API cannot delete it twice (404)" '[ "$STATUS" = 404 ]'
check "its name is free at once" 'core mkdir raw 1 | grep -q "\"ok\":true"'
back
check "the reconciler bins the member that was away" \
  'poll 15 "req GET /api/pools/$POOL; has \"\\\"members_in_bin\\\":2\""'
req POST "/api/pools/$POOL/restore" '{}'
check "a restore never takes a name in use (409, suggested_name)" '[ "$STATUS" = 409 ] && has "\"suggested_name\":\"raw~"'
req POST "/api/pools/$POOL/restore" '{"name":"raw2"}'
check "restore under another name (200, live, renamed members)" \
  '[ "$STATUS" = 200 ] && has "\"state\":\"live\"" && has "\"old_name\":\"raw\"" && [ "$(jint pending_members)" = 0 ]'
get e/E3.txt
check "the restored pool serves its files" '[ "$STATUS" = 200 ] && [ "$BODY" = "e3" ]'
check "member directories carry the new name" 'core status | grep -q "\"name\":\".okdisk-pool/$POOL/3/raw2\""'
req POST "/api/pools/$POOL/purge" '{"confirm":true}'
check "a live pool cannot be purged (409)" '[ "$STATUS" = 409 ]'
req POST "/api/pools/$POOL/delete" '{}'
req POST "/api/pools/$POOL/purge" '{}'
check "purge needs confirm (400)" '[ "$STATUS" = 400 ] && has confirmation_required'
req POST "/api/pools/$POOL/purge" '{"confirm":true}'
check "purge removes the pool and its members (200, removed)" \
  '[ "$STATUS" = 200 ] && has "\"removed\":true" && ! grep -q "$POOL" "$ROOT/service/pools.json"'
req GET /api/pools/check
check "pool check finds nothing to report" '[ "$STATUS" = 200 ] && has "\"ok\":true"'

# ---------------- a journal that cannot be used ----------------

stop
printf '{"version":1,"ops":[{"bogus":1}]}' > "$ROOT/service/pool-ops.json"
sum=$(cksum < "$ROOT/service/pool-ops.json")
start
req POST /v1/dirs '{"name":"again","mode":"shared"}'
check "with a corrupt journal no pool is created (500 pool_journal_unavailable)" '[ "$STATUS" = 500 ] && has pool_journal_unavailable'
req GET /api/pools/check
check "pool check refuses too (500)" '[ "$STATUS" = 500 ]'
req GET /v1/dirs
check "plain directories are still listed, members still hidden" '[ "$STATUS" = 200 ] && has "\"name\":\"photos\"" && ! has ".okdisk-pool"'
check "the corrupt journal is never overwritten" '[ "$(cksum < "$ROOT/service/pool-ops.json")" = "$sum" ]'
stop
rm -f "$ROOT/service/pool-ops.json"
start
req POST /v1/dirs '{"name":"again","mode":"shared"}'
check "once the file is removed by hand pools work again (201)" '[ "$STATUS" = 201 ]'
stop

check "files that predate the runs were never unlinked or replaced by staging" canaries

echo "1..$N"
if [ "$FAILED" != 0 ]; then echo "pool.sh: $FAILED of $N checks failed" >&2; exit 1; fi
echo "pool.sh: all $N checks passed"

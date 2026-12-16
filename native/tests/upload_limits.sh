#!/bin/sh
# native/tests/upload_limits.sh - fast regressions for live upload/transfer/share limits across
# all Linux C okdisk-native paths: /v1 user listener, /admin/files/v1 admin mirror, plain and
# shared (pool) directories, PUT/PATCH/guarded PATCH/resize/SETATTR/download/transfer, WebDAV and
# /_okdisk/v1/ direct API, finite pre-spool ceilings, non-file JSON/marker caps, service.json
# persistence, staging cleanup, and fixture --max-upload.
#   BIN=/abs/okdisk-native CLI=/abs/okdiskctl sh native/tests/upload_limits.sh
set -eu
umask 077

: "${BIN:?BIN=/abs/path/to/okdisk-native}" "${CLI:?CLI=/abs/path/to/okdiskctl}"
case $BIN$CLI in /*/*) ;; *) echo "upload_limits.sh: BIN and CLI must be absolute" >&2; exit 2 ;; esac
[ -f pilot/fixture.sh ] || { echo "upload_limits.sh: run from the repository root" >&2; exit 2; }

mkdir -p build/native/work
W=$(mktemp -d "$PWD/build/native/work/upload-limits.XXXXXX")
W=$(cd "$W" && pwd -P)
mkdir -m 700 "$W/tmp" "$W/home"
export TMPDIR="$W/tmp"
export HOME="$W/home"
PASS=0 SRV_PID= URL=

cleanup() {
  rc=$?
  if [ -n "$SRV_PID" ]; then kill -KILL "$SRV_PID" 2>/dev/null || :; wait "$SRV_PID" 2>/dev/null || :; fi
  if [ "$rc" = 0 ] && [ -z "${KEEP:-}" ]; then rm -rf "$W"; else echo "upload_limits.sh: work dir kept: $W" >&2; fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP

fail() {
  echo "FAIL: $*" >&2
  [ ! -s "$W/srv.err" ] || sed 's/^/  srv.err: /' "$W/srv.err" | tail -12 >&2
  exit 1
}
ok() { PASS=$((PASS + 1)); echo "ok $PASS - $*"; }

free_port() {
  python3 -I -c 'import socket
s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()'
}

start_compat() { # start_compat MAX_TEMP_BYTES DISK_RESERVE
  : > "$W/srv.out"
  : > "$W/srv.err"
  "$BIN" --cli "$CLI" --state "$W/state" --service-dir "$W/service" --admin-port 0 \
    --max-temp-bytes "$1" --disk-reserve "$2" > "$W/srv.out" 2> "$W/srv.err" &
  SRV_PID=$!
  i=0
  while [ $i -lt 200 ]; do
    URL=$(sed -n 's|^okdisk-native: admin site \(http://127\.0\.0\.1:[1-9][0-9]*\)/$|\1|p' "$W/srv.out" | head -n 1)
    [ -z "$URL" ] || return 0
    kill -0 "$SRV_PID" 2>/dev/null || break
    sleep 0.05
    i=$((i + 1))
  done
  fail "daemon did not start"
}

start_fixture() { # start_fixture ROOT MAX_UPLOAD
  : > "$W/srv.out"
  : > "$W/srv.err"
  "$BIN" --fixture "$1" --cli "$CLI" --port 0 --max-upload "$2" > "$W/srv.out" 2> "$W/srv.err" &
  SRV_PID=$!
  i=0
  while [ $i -lt 200 ]; do
    URL=$(sed -n 's|^\(http://127\.0\.0\.1:[1-9][0-9]*\)/$|\1|p' "$W/srv.out" | head -n 1)
    [ -z "$URL" ] || return 0
    kill -0 "$SRV_PID" 2>/dev/null || break
    sleep 0.05
    i=$((i + 1))
  done
  fail "fixture daemon did not start"
}

stop_srv() {
  [ -n "$SRV_PID" ] || return 0
  kill -TERM "$SRV_PID" 2>/dev/null || :
  rc=0
  wait "$SRV_PID" || rc=$?
  SRV_PID=
  [ "$rc" = 0 ] || fail "daemon exited $rc on SIGTERM"
}

raw() {
  m=$1 u=$2
  shift 2
  CODE=$(curl -q --noproxy '127.0.0.1' --globoff --path-as-is -sS --max-time 30 -X "$m" \
    -o "$W/body" -D "$W/head" -w '%{http_code}' "$@" "$u" 2>/dev/null) || CODE=000
}
req() { m=$1 p=$2; shift 2; raw "$m" "$URL$p" -H 'X-OKDisk-Admin: 1' "$@"; }
api() { if [ $# -ge 3 ]; then req "$1" "$2" -H 'Content-Type: application/json' --data-binary "$3"; else req "$1" "$2"; fi; }
user() { m=$1 p=$2; shift 2; raw "$m" "http://127.0.0.1:$PU$p" "$@"; }
share() { m=$1 p=$2; shift 2; raw "$m" "http://127.0.0.1:$PS$p" "$@"; }
want() { [ "$CODE" = "$1" ] || fail "$2: status $CODE, want $1: $(head -c 400 "$W/body")"; }
has() { grep -q -- "$1" "$W/body" || fail "$2: missing '$1' in $(head -c 600 "$W/body")"; }
field() { sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p" "$W/body" | head -n 1; }
int_field() { sed -n "s/.*\"$1\":\([0-9][0-9]*\).*/\1/p" "$W/body" | head -n 1; }

# Payloads
python3 -I - "$W" <<'PY'
import os, sys
w = sys.argv[1]
for name, n in [
    ("b2048", 2048), ("b2049", 2049), ("b8", 8), ("b9", 9),
    ("b4096", 4096), ("b4097", 4097),
    ("b64k", 65536), ("b100k", 102400), ("b140k", 143360), ("b192k", 196608),
]:
    with open(os.path.join(w, name), "wb") as f:
        f.write(bytes(((i * 37 + n) & 0xff) for i in range(n)))
with open(os.path.join(w, "bigjson"), "wb") as f:
    f.write(b'{"name":"' + b'a' * 70000 + b'","replicas":1}')
with open(os.path.join(w, "bigmarker"), "wb") as f:
    f.write(b'{"format":"okphotos-root","version":1,"library_id":"0123456789abcdef0123456789abcdef","role":"working","pad":"' + b'x' * 70000 + b'"}')
with open(os.path.join(w, "marker"), "wb") as f:
    f.write(b'{"format":"okphotos-root","version":1,"library_id":"0123456789abcdef0123456789abcdef","role":"working"}')
PY

# ---- 1. Compat mode with --max-temp-bytes 131072 (128 KiB) ----
mkdir -p "$W/stores/s1" "$W/stores/s2"
PU=$(free_port)
PS=$(free_port)
while [ "$PS" = "$PU" ]; do PS=$(free_port); done

start_compat 131072 0
api POST /api/stores "{\"path\":\"$W/stores/s1\"}"; want 200 "add store 1"
api POST /api/stores "{\"path\":\"$W/stores/s2\"}"; want 200 "add store 2"
api POST /api/dirs '{"name":"docs","replicas":1}'; want 200 "mkdir docs"; DOCS=$(field id)
api POST /api/dirs '{"name":"docs2","replicas":1}'; want 200 "mkdir docs2"; DOCS2=$(field id)
api POST /api/dirs '{"name":"pool1","mode":"shared"}'; want 200 "mkdir pool1"; POOL=$(field id)

api GET /api/listener; want 200 "default listener"
has '"max_upload_bytes":1073741824' "default service.json max_upload_bytes is 1 GiB"
req GET "/admin/files/v1/dirs/$DOCS/browse"; want 200 "default browse"
has '"guarded_write_limit":65536' "default guarded_write_limit reflects effective --max-temp-bytes/2 (64 KiB)"
req GET "/admin/files/v1/dirs/$DOCS/capacity"; want 200 "default plain capacity"
[ "$(int_field available_bytes)" -gt 0 ] || fail "plain capacity available_bytes collapsed to 0"
req GET "/admin/files/v1/dirs/$POOL/capacity"; want 200 "default pool capacity"
[ "$(int_field available_bytes)" -gt 0 ] || fail "pool capacity available_bytes collapsed to 0"
ok "defaults preserve 1 GiB service.json while reporting effective guarded_write_limit and capacity"

# Enable user listener (limit 2048) and writable share
api PUT /api/listener "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PU,\"max_upload_bytes\":2048}"
want 200 "enable user listener at 2048"
api PUT /api/share "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PS,\"writable\":true}"
want 200 "enable writable share"

user GET "/v1/dirs/$DOCS/browse"; want 200 "user browse"
has '"guarded_write_limit":2048' "user browse reports live 2048 guarded_write_limit"
req GET "/admin/files/v1/dirs/$DOCS/browse"; want 200 "admin browse"
has '"guarded_write_limit":2048' "admin browse reports live 2048 guarded_write_limit"
ok "browse guarded_write_limit reflects live max_upload_bytes on user and admin ports"

# ---- 2. Non-file JSON limits intact even when max_upload_bytes is tiny (16 bytes) ----
api PUT /api/listener "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PU,\"max_upload_bytes\":16}"
want 200 "set tiny max_upload_bytes=16"
user POST /v1/dirs -H 'Content-Type: application/json' --data-binary '{"name":"tiny-limit-dir","replicas":1}'
want 201 "POST /v1/dirs JSON (>16 B) still succeeds when max_upload_bytes=16"
user POST /v1/dirs -H 'Content-Type: application/json' --data-binary @"$W/bigjson"
want 413 "POST /v1/dirs >64 KiB JSON still refused (413)"
ok "non-file 64 KiB JSON limit stays intact independent of max_upload_bytes"

# ---- 3. Enforce 2048 B limit without bypass across plain and pool (PUT, PATCH, guarded, resize, SETATTR) ----
api PUT /api/listener "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PU,\"max_upload_bytes\":2048}"
want 200 "restore max_upload_bytes=2048"

# Plain dir: user + admin mirror
user PUT "/v1/dirs/$DOCS/files/f.bin" --data-binary @"$W/b2048"; want 201 "plain user PUT 2048"
PGEN=$(int_field generation)
user PUT "/v1/dirs/$DOCS/files/over.bin" --data-binary @"$W/b2049"; want 413 "plain user PUT 2049 refused"; has too_large "plain user PUT too_large"
req PUT "/admin/files/v1/dirs/$DOCS/files/over.bin" --data-binary @"$W/b2049"; want 413 "plain admin PUT 2049 refused"; has too_large "plain admin PUT too_large"
user PATCH "/v1/dirs/$DOCS/files/f.bin" -H 'X-OKDisk-Offset: 2040' --data-binary @"$W/b9"; want 413 "plain PATCH offset overflow refused"; has too_large "plain PATCH overflow"
user PATCH "/v1/dirs/$DOCS/files/f.bin" -H "X-OKDisk-Offset-If-Generation: 2040:$PGEN" --data-binary @"$W/b9"; want 413 "plain guarded PATCH overflow refused"; has too_large "plain guarded overflow"
user PATCH "/v1/dirs/$DOCS/files/f.bin" -H 'X-OKDisk-Size: 2049' -H 'Content-Length: 0'; want 413 "plain PATCH resize 2049 refused"; has too_large "plain resize"
user POST "/v1/dirs/$DOCS/attrs" -H 'Content-Type: application/json' --data-binary '{"path":"f.bin","kind":"file","size":2049}'; want 413 "plain SETATTR size 2049 refused"; has too_large "plain setattrs"
user PATCH "/v1/dirs/$DOCS/files/f.bin" -H "X-OKDisk-Offset-If-Generation: 2040:$PGEN" --data-binary @"$W/b8"; want 200 "plain guarded PATCH at 2048 exact limit succeeds"
ok "plain dir enforces live 2048 B limit across PUT/PATCH/guarded/resize/SETATTR (user & admin)"

# Pool dir: user + admin mirror
user PUT "/v1/dirs/$POOL/files/p.bin" --data-binary @"$W/b2048"; want 201 "pool user PUT 2048"
PPOOLGEN=$(int_field generation)
user PUT "/v1/dirs/$POOL/files/over.bin" --data-binary @"$W/b2049"; want 413 "pool user PUT 2049 refused"; has too_large "pool user PUT too_large"
req PUT "/admin/files/v1/dirs/$POOL/files/over.bin" --data-binary @"$W/b2049"; want 413 "pool admin PUT 2049 refused"; has too_large "pool admin PUT too_large"
user PATCH "/v1/dirs/$POOL/files/p.bin" -H 'X-OKDisk-Offset: 2040' --data-binary @"$W/b9"; want 413 "pool PATCH offset overflow refused"; has too_large "pool PATCH overflow"
user PATCH "/v1/dirs/$POOL/files/p.bin" -H "X-OKDisk-Offset-If-Generation: 2040:$PPOOLGEN" --data-binary @"$W/b9"; want 413 "pool guarded PATCH overflow refused"; has too_large "pool guarded overflow"
user PATCH "/v1/dirs/$POOL/files/p.bin" -H 'X-OKDisk-Size: 2049' -H 'Content-Length: 0'; want 413 "pool PATCH resize 2049 refused"; has too_large "pool resize"
user POST "/v1/dirs/$POOL/attrs" -H 'Content-Type: application/json' --data-binary '{"path":"p.bin","kind":"file","size":2049}'; want 413 "pool SETATTR size 2049 refused"; has too_large "pool setattrs"
user PATCH "/v1/dirs/$POOL/files/p.bin" -H "X-OKDisk-Offset-If-Generation: 2040:$PPOOLGEN" --data-binary @"$W/b8"; want 200 "pool guarded PATCH at 2048 exact limit succeeds"
ok "shared dir enforces live 2048 B limit across PUT/PATCH/guarded/resize/SETATTR (user & admin)"

# Transfer & download enforce lowered limit (1024 B)
api PUT /api/listener "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PU,\"max_upload_bytes\":1024}"
want 200 "lower limit to 1024"
user POST "/v1/dirs/$DOCS/transfer" -H 'Content-Type: application/json' --data-binary "{\"path\":\"f.bin\",\"to_dir\":\"$DOCS2\",\"copy\":true}"
want 413 "plain transfer over 1024 refused"; has too_large "plain transfer too_large"
user POST "/v1/dirs/$POOL/transfer" -H 'Content-Type: application/json' --data-binary "{\"path\":\"p.bin\",\"to_dir\":\"$DOCS2\",\"copy\":true}"
want 413 "pool transfer over 1024 refused"; has too_large "pool transfer too_large"
user GET "/v1/dirs/$DOCS/files/f.bin"; want 507 "plain download over 1024 refused"; has staging_limit "plain dl staging_limit"
user GET "/v1/dirs/$POOL/files/p.bin"; want 507 "pool download over 1024 refused"; has staging_limit "pool dl staging_limit"
ok "transfer and download enforce lowered live limit on plain and shared dirs"

# ---- 4. Raise limit >1 GiB (2 GiB) & 1 TiB; verify effective limits, no rebind, capacity, JSON caps ----
# In-flight upload survives same-address max_upload_bytes change without closing/rebinding the socket
curl -q --noproxy '127.0.0.1' --globoff --path-as-is -sS --max-time 30 --limit-rate 1K -X PUT \
  -o "$W/inflight.body" -w '%{http_code}' --data-binary @"$W/b2048" \
  "http://127.0.0.1:$PU/v1/dirs/$DOCS/files/inflight.bin" > "$W/inflight.code" 2>/dev/null &
IFPID=$!
sleep 0.4
api PUT /api/listener "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PU,\"max_upload_bytes\":2147483648}"
want 200 "raise limit to 2 GiB on same port without rebind"
wait "$IFPID"
[ "$(cat "$W/inflight.code")" = "201" ] || fail "in-flight PUT failed across same-address max_upload_bytes update: $(cat "$W/inflight.code") $(cat "$W/inflight.body")"
ok "same-address max_upload_bytes update keeps in-flight /v1 upload alive without rebind"

api GET /api/listener; want 200 "listener preserves 2 GiB saved value"
has '"max_upload_bytes":2147483648' "saved max_upload_bytes preserved at 2 GiB"
user GET "/v1/dirs/$DOCS/browse"; want 200 "browse after >1 GiB raise"
has '"guarded_write_limit":65536' "guarded_write_limit stays bounded to effective 64 KiB under --max-temp-bytes 128 KiB"
user GET "/v1/dirs/$DOCS/capacity"; want 200 "plain capacity when max_upload_bytes > max_temp_bytes"
[ "$(int_field available_bytes)" -gt 0 ] || fail "plain capacity available_bytes must be >0 when max_upload_bytes > max_temp_bytes"
user GET "/v1/dirs/$POOL/capacity"; want 200 "pool capacity when max_upload_bytes > max_temp_bytes"
[ "$(int_field available_bytes)" -gt 0 ] || fail "pool capacity available_bytes must be >0 when max_upload_bytes > max_temp_bytes"

# 64 KiB fits within 128 KiB --max-temp-bytes (and exact 64 KiB guarded_write_limit) even when max_upload_bytes (2 GiB) > --max-temp-bytes
user PUT "/v1/dirs/$DOCS/files/k64.bin" --data-binary @"$W/b64k"; want 201 "plain PUT 64 KiB with 2 GiB limit"
K64GEN=$(int_field generation)
user GET "/v1/dirs/$DOCS/files/k64.bin"; want 200 "plain GET 64 KiB when limit > max_temp_bytes"
cmp -s "$W/body" "$W/b64k" || fail "plain GET 64 KiB content mismatch"
user PATCH "/v1/dirs/$DOCS/files/k64.bin" -H "X-OKDisk-Offset-If-Generation: 0:$K64GEN" --data-binary @"$W/b64k"; want 200 "plain full-file guarded PATCH at effective 64 KiB limit"
user PATCH "/v1/dirs/$DOCS/files/k64.bin" -H 'X-OKDisk-Size: 131073' -H 'Content-Length: 0'; want 413 "plain PATCH resize above effective 128 KiB limit refused"; has too_large "plain resize effective limit"
user POST "/v1/dirs/$DOCS/attrs" -H 'Content-Type: application/json' --data-binary '{"path":"k64.bin","kind":"file","size":131073}'; want 413 "plain SETATTR size above effective 128 KiB limit refused"; has too_large "plain setattrs effective limit"
user PUT "/v1/dirs/$POOL/files/k64.bin" --data-binary @"$W/b64k"; want 201 "pool PUT 64 KiB with 2 GiB limit"
user GET "/v1/dirs/$POOL/files/k64.bin"; want 200 "pool GET 64 KiB when limit > max_temp_bytes"
cmp -s "$W/body" "$W/b64k" || fail "pool GET 64 KiB content mismatch"
user PATCH "/v1/dirs/$POOL/files/k64.bin" -H 'X-OKDisk-Size: 131073' -H 'Content-Length: 0'; want 413 "pool PATCH resize above effective 128 KiB limit refused"; has too_large "pool resize effective limit"

# 192 KiB exceeds finite pre-spool ceiling (--max-temp-bytes 128 KiB) on user & admin
user PUT "/v1/dirs/$DOCS/files/too.bin" --data-binary @"$W/b192k"; want 413 "user listener pre-spool ceiling rejects 192 KiB"
req PUT "/admin/files/v1/dirs/$DOCS/files/too.bin" --data-binary @"$W/b192k"; want 413 "admin mirror pre-spool ceiling rejects 192 KiB"

# Larger upload limit (>1 GiB) never loosens 64 KiB JSON body caps on user, admin, or pool routes
user POST /v1/dirs -H 'Content-Type: application/json' --data-binary @"$W/bigjson"; want 413 "user POST /v1/dirs >64 KiB JSON refused with 2 GiB upload limit"
api POST /api/dirs @"$W/bigjson"; want 413 "admin POST /api/dirs >64 KiB JSON refused with 2 GiB upload limit"
api PUT /api/listener @"$W/bigjson"; want 413 "admin PUT /api/listener >64 KiB JSON refused with 2 GiB upload limit"
user POST "/v1/dirs/$POOL/folders" -H 'Content-Type: application/json' --data-binary @"$W/bigjson"; want 413 "pool POST folders >64 KiB JSON refused with 2 GiB upload limit"
api POST "/api/pools/$POOL/rename" @"$W/bigjson"; want 413 "pool admin rename >64 KiB JSON refused with 2 GiB upload limit"
ok "effective limits, capacity, finite pre-spool ceiling and 64 KiB JSON caps hold at >1 GiB setting"

# 1 TiB accepted, 1 TiB + 1 refused
api PUT /api/listener "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PU,\"max_upload_bytes\":1099511627776}"
want 200 "1 TiB max_upload_bytes accepted"
api PUT /api/listener "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PU,\"max_upload_bytes\":1099511627777}"
want 400 "1 TiB + 1 refused"; has invalid_argument "1 TiB + 1 invalid_argument"
ok "listener validation allows up to 1 TiB and refuses 1 TiB + 1"

# ---- 5. WebDAV & /_okdisk/v1/ share follow --max-temp-bytes (128 KiB) and preserve 64 KiB marker cap ----
share PUT "/docs/dav100.bin" --data-binary @"$W/b100k"; want 201 "WebDAV plain PUT 100 KiB"
share GET "/docs/dav100.bin"; want 200 "WebDAV plain GET 100 KiB"
cmp -s "$W/body" "$W/b100k" || fail "WebDAV plain content mismatch"
share PUT "/docs/dav140.bin" --data-binary @"$W/b140k"; want 413 "WebDAV plain PUT 140 KiB refused (>128 KiB)"
share PUT "/pool1/dav100.bin" --data-binary @"$W/b100k"; want 201 "WebDAV pool PUT 100 KiB"
share GET "/pool1/dav100.bin"; want 200 "WebDAV pool GET 100 KiB"
cmp -s "$W/body" "$W/b100k" || fail "WebDAV pool content mismatch"
share PUT "/pool1/dav140.bin" --data-binary @"$W/b140k"; want 413 "WebDAV pool PUT 140 KiB refused (>128 KiB)"

# Direct API /_okdisk/v1/: 64 KiB marker cap intact; file writes honor --max-temp-bytes
DAPI="X-OKDisk-API: 1"
DID="library=0123456789abcdef0123456789abcdef&role=working"
share POST "/_okdisk/v1/init?root=docs" -H "$DAPI" --data-binary @"$W/bigmarker"; want 400 "direct init >64 KiB marker refused"
share POST "/_okdisk/v1/init?root=docs" -H "$DAPI" --data-binary @"$W/marker"; want 204 "direct init plain"
share POST "/_okdisk/v1/put?root=docs&path=d100.bin&$DID" -H "$DAPI" --data-binary @"$W/b100k"; want 204 "direct plain PUT 100 KiB"
share GET "/_okdisk/v1/file?root=docs&path=d100.bin&$DID" -H "$DAPI"; want 200 "direct plain GET 100 KiB"
cmp -s "$W/body" "$W/b100k" || fail "direct plain content mismatch"
share POST "/_okdisk/v1/put?root=docs&path=d140.bin&$DID" -H "$DAPI" --data-binary @"$W/b140k"; want 413 "direct plain PUT 140 KiB refused"
share POST "/_okdisk/v1/init?root=pool1" -H "$DAPI" --data-binary @"$W/marker"; want 204 "direct init pool"
share POST "/_okdisk/v1/put?root=pool1&path=p100.bin&$DID" -H "$DAPI" --data-binary @"$W/b100k"; want 204 "direct pool PUT 100 KiB"
share GET "/_okdisk/v1/file?root=pool1&path=p100.bin&$DID" -H "$DAPI"; want 200 "direct pool GET 100 KiB"
cmp -s "$W/body" "$W/b100k" || fail "direct pool content mismatch"
share POST "/_okdisk/v1/put?root=pool1&path=p140.bin&$DID" -H "$DAPI" --data-binary @"$W/b140k"; want 413 "direct pool PUT 140 KiB refused"
ok "WebDAV and /_okdisk/v1/ enforce --max-temp-bytes (plain & pool) and preserve 64 KiB marker cap"

# ---- 5b. WebDAV / direct share shared transfer reservation (no staging exhaustion, no leak) ----
# WebDAV COPY of 100 KiB needs 200 KiB staged simultaneously (> 128 KiB --max-temp-bytes) -> refused 503 and released
share COPY "/docs/dav100.bin" -H "Destination: http://127.0.0.1:$PS/docs/dav100-copy.bin"
want 503 "WebDAV COPY exceeding shared 128 KiB staging budget refused with 503"
# Exact 64 KiB COPY needs 128 KiB (64+64 <= 128) -> succeeds (proves no leak and no double-count)
share COPY "/docs/k64.bin" -H "Destination: http://127.0.0.1:$PS/docs/k64-copy.bin"
want 201 "WebDAV COPY at exact 128 KiB combined budget succeeds"
# Direct batch of 100 KiB needs 100 KiB read + >100 KiB multipart staging (> 128 KiB) -> refused offline (503) and released
share POST "/_okdisk/v1/batch?root=docs&$DID" -H "$DAPI" -H 'Content-Type: application/json' \
  --data-binary '{"paths":["dav100.bin"]}'
want 503 "direct batch exceeding shared 128 KiB staging budget refused with 503"
# Small direct batch succeeds and reservation stays clean
share POST "/_okdisk/v1/batch?root=docs&$DID" -H "$DAPI" -H 'Content-Type: application/json' \
  --data-binary '{"paths":["f.bin"]}'
want 200 "direct batch within staging budget succeeds after refusal"
# Concurrent WebDAV + /v1 staging burst under 128 KiB budget: no 500/deadlock and full release afterward
PIDS=
for i in 1 2 3 4; do
  curl -q --noproxy '127.0.0.1' -sS --max-time 30 -o /dev/null -w '%{http_code}' -X PUT \
    --data-binary @"$W/b100k" "http://127.0.0.1:$PS/docs/conc-dav-$i.bin" > "$W/cdav$i.code" 2>/dev/null &
  PIDS="$PIDS $!"
  curl -q --noproxy '127.0.0.1' -sS --max-time 30 -o /dev/null -w '%{http_code}' -X PUT \
    --data-binary @"$W/b100k" "http://127.0.0.1:$PU/v1/dirs/$DOCS/files/conc-v1-$i.bin" > "$W/cv1$i.code" 2>/dev/null &
  PIDS="$PIDS $!"
done
for p in $PIDS; do wait "$p"; done
for f in "$W"/cdav*.code "$W"/cv1*.code; do
  c=$(cat "$f")
  case "$c" in 201|204|503) ;; *) fail "concurrent staging unexpected status $c in $f" ;; esac
done
# Immediately after concurrent burst, full 100 KiB PUT succeeds on both WebDAV and /v1 (no leaked reservation)
share PUT "/docs/after-conc-dav.bin" --data-binary @"$W/b100k"; want 201 "WebDAV 100 KiB PUT succeeds after concurrent burst"
user PUT "/v1/dirs/$DOCS/files/after-conc-v1.bin" --data-binary @"$W/b100k"; want 201 "/v1 100 KiB PUT succeeds after concurrent burst"
ok "WebDAV, direct share and /v1 share transfer staging reservation without leaks or deadlocks"

# ---- 6. Persistence across restart + raising --max-temp-bytes + clean staging dirs ----
stop_srv
left=$(find "$W/service/tmp" "$W/tmp" -type f 2>/dev/null || :)
[ -z "$left" ] || fail "leftover staged files after stop: $left"

start_compat 131072 0
api GET /api/listener; want 200 "listener after restart"
has '"max_upload_bytes":1099511627776' "explicit 1 TiB max_upload_bytes persisted across restart"
user GET "/v1/dirs/$DOCS/browse"; want 200 "browse after restart (128 KiB --max-temp-bytes)"
has '"guarded_write_limit":65536' "effective guarded_write_limit stays 64 KiB at 128 KiB --max-temp-bytes"
stop_srv

# Restarting with higher --max-temp-bytes (512 KiB) raises effective limits using persisted 1 TiB max_upload_bytes
start_compat 524288 0
api GET /api/listener; want 200 "listener after higher --max-temp-bytes restart"
has '"max_upload_bytes":1099511627776' "saved 1 TiB max_upload_bytes preserved"
user GET "/v1/dirs/$DOCS/browse"; want 200 "browse after 512 KiB --max-temp-bytes restart"
has '"guarded_write_limit":262144' "effective guarded_write_limit raised to 256 KiB"
user PUT "/v1/dirs/$DOCS/files/k192.bin" --data-binary @"$W/b192k"; want 201 "192 KiB PUT succeeds after raising --max-temp-bytes"
stop_srv
ok "explicit service.json limits persist across restart, --max-temp-bytes raises effective limits, staging is clean"

# ---- 7. Fixture mode --max-upload ----
FX=$W/fx
sh pilot/fixture.sh "$FX" "$CLI" > /dev/null 2>&1
printf 'okdisk-dav-writable-fixture 1\n' > "$FX/.okdisk-dav-writable"
chmod 0600 "$FX/.okdisk-dav-writable"
start_fixture "$FX" 4096
raw GET "$URL/v1/dirs"; want 200 "fixture list dirs"
FPHOTOS=$(sed -n 's/.*"id":"\([0-9a-f]\{32\}\)","name":"photos".*/\1/p' "$W/body")
raw GET "$URL/v1/dirs/$FPHOTOS/browse"; want 200 "fixture browse"
has '"guarded_write_limit":4096' "fixture guarded_write_limit reflects --max-upload 4096"
raw PUT "$URL/v1/dirs/$FPHOTOS/files/ok.bin" --data-binary @"$W/b4096"; want 201 "fixture /v1 PUT 4096"
raw PUT "$URL/v1/dirs/$FPHOTOS/files/no.bin" --data-binary @"$W/b4097"; want 413 "fixture /v1 PUT 4097 refused"
raw PUT "$URL/dav/photos/davok.bin" --data-binary @"$W/b4096"; want 201 "fixture /dav PUT 4096"
raw PUT "$URL/dav/photos/davno.bin" --data-binary @"$W/b4097"; want 413 "fixture /dav PUT 4097 refused"
stop_srv
left=$(find "$FX/native/tmp" "$W/tmp" -type f 2>/dev/null || :)
[ -z "$left" ] || fail "leftover fixture staged files: $left"
ok "fixture --max-upload governs /v1, /dav and guarded_write_limit with clean staging"

echo "upload_limits.sh: passed ($PASS checks)"

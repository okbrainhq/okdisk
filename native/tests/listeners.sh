#!/bin/sh
# native/tests/listeners.sh - the user API listener and the WebDAV network share of service.json
# served by okdisk-native --existing on okdiskd's own state/service directory (LISTENERS.md,
# EXISTING.md), on OkCore 0.4.1 service listeners, with fresh synthetic stores only.
#   BIN=/abs/okdisk-native CLI=/abs/okdiskctl sh native/tests/listeners.sh            (native-check)
#   BIN=... CLI=... OKDISKD=/abs/okdiskd sh native/tests/listeners.sh                 (+ Go -> C -> Go)
# Part 1 (no Go): the okdiskd layout from native/compat/state/service + okdiskctl; the native admin
# site configures both listeners (service.json in okdiskd's format); /v1 on the user port, WebDAV
# and the direct API on the share, a shared directory read through the share, writes across the
# three interfaces under one lock, the peer ACL with the real TCP peer (ok_req_peer_ipv4), the
# read-only share, the admin site's strict headers (OK_HTML_POLICY_FORM), shutdown.
# Part 2 (OKDISKD set): okdiskd makes the layout and turns both listeners on; the native daemon
# starts them from okdiskd's service.json (unchanged byte for byte), answers the same views and the
# same PROPFIND bodies as okdiskd's share, writes through both listeners; okdiskd reopens and reads
# those writes through its own listeners; the native daemon reopens okdiskd's later writes.
# Every listener binds a numeric 127.0.0.1 port picked free at run time; curl talks only to those
# (--noproxy, --globoff). Everything lives in a fresh mktemp directory under build/native/work,
# removed on success and kept for inspection on failure. Uses sh, curl, python3 -I (free ports),
# sed, grep, cmp, sha256sum.
set -eu
umask 077

: "${BIN:?BIN=/abs/path/to/okdisk-native}" "${CLI:?CLI=/abs/path/to/okdiskctl}"
OKDISKD=${OKDISKD:-}
case $BIN$CLI in /*/*) ;; *) echo "listeners.sh: BIN and CLI must be absolute" >&2; exit 2 ;; esac
case $OKDISKD in "" | /*) ;; *) echo "listeners.sh: OKDISKD must be absolute" >&2; exit 2 ;; esac
COMPAT=$PWD/native/compat/state/service
[ -f "$COMPAT/.okdisk-service" ] || { echo "listeners.sh: run from the repository root" >&2; exit 2; }
mkdir -p build/native/work
W=$(mktemp -d "$PWD/build/native/work/listeners.XXXXXX")
W=$(cd "$W" && pwd -P)
PASS=0 SRV_PID= GO_PID= URL= BG=

cleanup() {
  rc=$?
  for p in $SRV_PID $GO_PID $BG; do kill -KILL "$p" 2>/dev/null || :; wait "$p" 2>/dev/null || :; done
  if [ "$rc" = 0 ]; then rm -rf "$W"; else echo "listeners.sh: FAILED (work dir kept: $W)" >&2; fi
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

# A currently free 127.0.0.1 port (the kernel's pick, released at once).
free_port() {
  python3 -I -c 'import socket
s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()'
}

# raw METHOD URL [CURL_OPTS...]: body in $W/body, headers in $W/head, status in $CODE.
raw() {
  m=$1 u=$2
  shift 2
  CODE=$(curl -q --noproxy '127.0.0.1' --globoff --path-as-is -sS --max-time 30 -X "$m" -o "$W/body" \
    -D "$W/head" -w '%{http_code}' "$@" "$u" 2>/dev/null) || CODE=000
}
# admin site: req METHOD PATH [CURL_OPTS...] (admin header always sent); api METHOD PATH [JSON].
req() { m=$1 p=$2; shift 2; raw "$m" "$URL$p" -H 'X-OKDisk-Admin: 1' "$@"; }
api() { if [ $# -ge 3 ]; then req "$1" "$2" -H 'Content-Type: application/json' --data-binary "$3"; else req "$1" "$2"; fi; }
# user port (U) and share port (S): the client sends Host 127.0.0.1:PORT (curl's default).
user() { m=$1 p=$2; shift 2; raw "$m" "http://127.0.0.1:$PU$p" "$@"; }
share() { m=$1 p=$2; shift 2; raw "$m" "http://127.0.0.1:$PS$p" "$@"; }
want() { [ "$CODE" = "$1" ] || fail "$2: status $CODE, want $1: $(head -c 400 "$W/body")"; }
has() { grep -q -- "$1" "$W/body" || fail "$2: no $1 in $(head -c 600 "$W/body")"; }
lacks() { if grep -q -- "$1" "$W/body"; then fail "$2: unexpected $1 in $(head -c 600 "$W/body")"; fi; }
. "$(dirname "$0")/portable.inc"
hdr() { nat_hdr "$W/head" "$1"; }
field() { sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p" "$W/body" | head -n 1; }
same() { cmp -s "$W/body" "$1" || fail "$2: bytes differ"; }

# wait_job ID: poll the admin site until the job is no longer running.
wait_job() {
  i=0
  while :; do
    api GET "/api/jobs/$1"
    want 200 "job $1"
    grep -q '"state":"running"' "$W/body" || return 0
    i=$((i + 1)); [ $i -le 300 ] || fail "job $1 still running"; sleep 0.05
  done
}

start_native() {
  : > "$W/srv.out"
  "$BIN" --existing --cli "$CLI" --admin-port 0 "$@" > "$W/srv.out" 2> "$W/srv.err" &
  SRV_PID=$!
  i=0
  while [ "$(wc -l < "$W/srv.out")" -lt 1 ]; do
    i=$((i + 1)); [ $i -le 200 ] || fail "native printed no URL"
    kill -0 "$SRV_PID" 2>/dev/null || fail "native exited early"; sleep 0.05
  done
  URL=$(sed -n '1s|^okdisk-native: admin site \(http://127\.0\.0\.1:[1-9][0-9]*\)/$|\1|p' "$W/srv.out")
  [ -n "$URL" ] || fail "bad first line: $(head -n 1 "$W/srv.out")"
}
start_go() {
  : > "$W/go.out"
  "$OKDISKD" --cli "$CLI" --admin-port 0 "$@" > "$W/go.out" 2> "$W/go.err" &
  GO_PID=$!
  i=0
  while ! grep -q '^okdiskd: admin site ' "$W/go.out"; do
    i=$((i + 1)); [ $i -le 200 ] || fail "okdiskd printed no URL"
    kill -0 "$GO_PID" 2>/dev/null || fail "okdiskd exited early"; sleep 0.05
  done
  URL=$(sed -n 's|^okdiskd: admin site \(http://127\.0\.0\.1:[1-9][0-9]*\)/$|\1|p' "$W/go.out")
}
stop_pid() {
  eval "pid=\$$1"
  kill -TERM "$pid"
  i=0
  while kill -0 "$pid" 2>/dev/null && ! gone "$pid"; do
    i=$((i + 1)); [ $i -le 300 ] || fail "$1 did not stop"; sleep 0.05
  done
  rc=0; wait "$pid" || rc=$?
  eval "$1="
  [ "$rc" = 0 ] || fail "$1 exit status $rc"
}
stop_native() { stop_pid SRV_PID; }
stop_go() { stop_pid GO_PID; }
# closed PORT: nothing accepts there any more.
closed() { raw GET "http://127.0.0.1:$1/"; [ "$CODE" = 000 ] || fail "port $1 still answers ($CODE)"; }

# layout DIR: fresh state with two synthetic stores, okdiskd's service directory (compat files).
layout() {
  mkdir -p "$1/disks/a" "$1/disks/b"
  "$CLI" --state "$1/state" register "$1/disks/a" > /dev/null
  "$CLI" --state "$1/state" register "$1/disks/b" > /dev/null
  mkdir -m 700 "$1/service" "$1/service/candidates" "$1/service/tmp"
  cp "$COMPAT/.okdisk-service" "$COMPAT/jobs.json" "$1/service/"
  : > "$1/service/service.lock"
}

printf 'hello over the share\n' > "$W/hello"
head -c 200000 /dev/urandom > "$W/blob"
printf 'from webdav\n' > "$W/davfile"
printf 'from the user api\n' > "$W/userfile"
A='-H X-OKDisk-API:1'

# ==== 1. native only ==============================================================================
L=$W/l
layout "$L"
start_native --state "$L/state" --service-dir "$L/service"
api POST /api/dirs '{"name":"docs","replicas":2}'; want 200 mkdir; DOCS=$(field id)
api POST /api/dirs '{"name":"media","mode":"shared"}'; want 200 "shared directory"; MEDIA=$(field id)
req PUT "/admin/files/v1/dirs/$DOCS/files/hello.txt" --data-binary @"$W/hello"; want 201 "upload"
req PUT "/admin/files/v1/dirs/$MEDIA/files/a/blob.bin" --data-binary @"$W/blob"; want 201 "upload to shared"
[ ! -e "$L/service/service.json" ] || fail "service.json written without a listener change"
# the admin site's headers: okdiskd's AdminCSP on every reply (OK_HTML_POLICY_FORM), COOP, Date
CSP="default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; connect-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"
for p in / /api/status /nope; do
  req GET "$p"
  [ "$(hdr Content-Security-Policy)" = "$CSP" ] || fail "CSP on $p: $(hdr Content-Security-Policy)"
  [ "$(hdr Cross-Origin-Opener-Policy)" = same-origin ] && [ -n "$(hdr Date)" ] || fail "COOP/Date on $p"
done
ok "admin site: okdiskd's AdminCSP, COOP and Date on every reply (page, API, 404)"

PU=$(free_port); PS=$(free_port)
api PUT /api/listener "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PU}"; want 200 "enable user listener"
has "\"status\":{\"error\":null,\"host\":\"127.0.0.1\",\"port\":$PU,\"running\":true}" "user listener running"
api PUT /api/share "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PS,\"writable\":false}"; want 200 "enable share"
has "\"running\":true,\"writable\":false" "share running read-only"
grep -q "\"port\": $PU" "$L/service/service.json" && grep -q "\"port\": $PS" "$L/service/service.json" ||
  fail "service.json lacks the ports"
[ "$(nat_mode "$L/service/service.json")" = 600 ] || fail "service.json mode"
api GET /api/status; has "\"listener\":{\"error\":null,\"host\":\"127.0.0.1\",\"port\":$PU,\"running\":true}" status
has '"pool_registry":{"loaded":true' status
# groupStatus: the shared directory once among the dirs, its members only under pool_members
has "\"id\":\"$MEDIA\",\"latest_unknown\":false,\"members\":[0-9]*,\"mode\":\"shared\",\"name\":\"media\"" "status groups the pool"
sed 's/"pool_members":.*//' "$W/body" > "$W/dirs-part"; ! grep -q okdisk-pool "$W/dirs-part" || fail "status lists a member directory"
api GET /api/insights; want 200 insights; has "\"id\":\"$MEDIA\"" "insights groups the pool"; lacks okdisk-pool "insights members"
ok "admin PUT /api/listener and /api/share bind 127.0.0.1 service listeners and persist service.json (0600)"

# user listener: /v1 only, okdiskd's gate, writes allowed (okdiskd's user API is read-write)
user GET /v1/dirs; want 200 "user /v1/dirs"; has "\"id\":\"$DOCS\"" "user dirs"; has "\"id\":\"$MEDIA\"" "user pools"
user GET "/v1/dirs/$DOCS/files/hello.txt"; want 200 "user read"; same "$W/hello" "user read"
user PUT "/v1/dirs/$DOCS/files/u/user.txt" --data-binary @"$W/userfile"; want 201 "user write"
user PUT "/v1/dirs/$MEDIA/files/b/user.txt" --data-binary @"$W/userfile"; want 201 "user write into the shared directory"
LIB=0123456789abcdef0123456789abcdef PID_="library=$LIB&role=working"
printf '{"format":"okphotos-root","version":1,"library_id":"%s","role":"working"}' "$LIB" > "$W/marker"
user PUT "/v1/dirs/$MEDIA/files/.okphotos/root.json" --data-binary @"$W/marker"; want 201 "OKPhotos marker in the shared directory"
user GET /v1/dirs -H 'Host: evil.example'; want 421 "user Host"; has bad_host "user Host"
user GET /v1/dirs -H 'Origin: http://evil.example'; want 403 "user Origin (host)"
for p in / /index.html /api/status /admin/bin /admin/files/v1/dirs /static/app.js; do
  user GET "$p"; want 404 "user $p"
done
user OPTIONS /v1/dirs; want 405 "user OPTIONS"
user PUT "/v1/dirs/$DOCS/files/big.bin" -H 'Transfer-Encoding: chunked' --data-binary @"$W/blob"; want 411 "user chunked"
req GET "/admin/files/v1/dirs/$DOCS/files/u/user.txt"; want 200 "admin reads the user write"; same "$W/userfile" "admin read"
ok "user port: /v1 read/write (plain and shared), Host 421, Origin 403, no UI/API/admin routes, 411, admin sees the write"

# share, read-only
share PROPFIND / -H 'Depth: 1'; want 207 "share root"
has '<D:href>/docs/</D:href>' "root lists docs"; has '<D:href>/media/</D:href>' "root lists the shared directory"
lacks 'okdisk-pool' "member directories hidden"
share GET /docs/hello.txt; want 200 "share GET"; same "$W/hello" "share GET"
share GET /media/a/blob.bin; want 200 "share GET from the shared directory"; same "$W/blob" "pool GET"
share PROPFIND /media/ -H 'Depth: 1'; want 207 "pool PROPFIND"; has '<D:href>/media/a/</D:href>' "pool listing"
has '<D:href>/media/b/</D:href>' "pool listing (user write)"
share PUT /docs/x.txt --data-binary x; want 405 "read-only share PUT"
[ "$(hdr Allow)" = "OPTIONS, PROPFIND, HEAD, GET" ] || fail "read-only Allow: $(hdr Allow)"
share OPTIONS /docs/; want 200 "share OPTIONS"; [ "$(hdr DAV)" = 1 ] || fail "read-only DAV class"
share GET /dav/docs/hello.txt; want 404 "no /dav mount on the share"
share GET /docs/hello.txt -H 'Host: evil.example'; want 421 "share Host on a loopback share"
share GET '/_okdisk/v1/stat?root=docs' $A; want 200 "direct stat"; [ "$(hdr X-OKDisk-API)" = 1 ] || fail "direct header"
# the direct API reads a shared directory through the pool module (holder per item, merged walk)
share GET "/_okdisk/v1/stat?root=media&path=a/blob.bin&$PID_" $A; want 200 "direct stat (pool)"
has "\"dir\":false" "direct pool stat"; has "\"size\":$(wc -c < "$W/blob" | tr -d ' ')" "direct pool size"
share GET "/_okdisk/v1/file?root=media&path=a/blob.bin&$PID_" $A; want 200 "direct file (pool)"; same "$W/blob" "direct pool file"
share GET "/_okdisk/v1/walk?root=media&$PID_" $A; want 200 "direct walk (pool)"
has '"path":"a/blob.bin"' "pool walk a"; has '"path":"b/user.txt"' "pool walk b"; has '"done":true' "pool walk end"; lacks okdisk-pool "pool walk members"
share GET "/_okdisk/v1/stat?root=media&path=nope.bin&$PID_" $A; want 404 "direct pool missing"
share GET /api/status; want 404 "no admin API on the share"
ok "share read-only: root (plain + shared), GET, pool listing, 405 + Allow, DAV: 1, Host 421, direct API (plain + shared reads), no admin"

# share, writable: writes from three interfaces into one directory, concurrently
api PUT /api/share "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PS,\"writable\":true}"; want 200 "writable share"
share OPTIONS /docs/; [ "$(hdr DAV)" = "1, 2" ] || fail "writable DAV class"
share PUT /docs/dav/one.txt --data-binary @"$W/davfile"; want 409 "PUT without the parent"
share MKCOL /docs/dav; want 201 MKCOL
share PUT /docs/dav/one.txt --data-binary @"$W/davfile"; want 201 "share PUT"
req GET "/admin/files/v1/dirs/$DOCS/files/dav/one.txt"; want 200 "admin reads the DAV write"; same "$W/davfile" "admin read DAV"
user GET "/v1/dirs/$DOCS/files/dav/one.txt"; want 200 "user reads the DAV write"; same "$W/davfile" "user read DAV"
n=0; pids=
put_bg() { # put_bg TAG URL [CURL_OPTS...]: status into $W/cc.TAG
  t=$1 u=$2; shift 2
  curl -q --noproxy 127.0.0.1 -sS -o "$W/cc.$t.body" -w '%{http_code}' -X PUT "$@" --data-binary @"$W/blob" "$u" > "$W/cc.$t" &
  pids="$pids $!"
}
# 4 + 4 file-route uploads stay within okdiskd's --max-transfers (8; more answer 503 busy, as Go)
while [ $n -lt 4 ]; do
  put_bg "c$n" "http://127.0.0.1:$PS/docs/dav/c$n.bin"
  put_bg "u$n" "http://127.0.0.1:$PU/v1/dirs/$DOCS/files/dav/u$n.bin"
  put_bg "a$n" "$URL/admin/files/v1/dirs/$DOCS/files/dav/a$n.bin" -H 'X-OKDisk-Admin: 1'
  n=$((n + 1))
done
for p in $pids; do wait "$p" || fail "a concurrent upload failed"; done
for f in "$W"/cc.??; do
  case $(cat "$f") in 201) ;; *) fail "concurrent upload ${f##*.}: HTTP $(cat "$f"): $(cat "$f.body")" ;; esac
done
for f in c u a; do
  n=0
  while [ $n -lt 4 ]; do
    share GET "/docs/dav/$f$n.bin"; want 200 "concurrent $f$n"; same "$W/blob" "concurrent $f$n"; n=$((n + 1))
  done
done
api POST /api/check '{}'; want 202 check; J=$(field id); wait_job "$J"; has '"state":"succeeded"' "check after the writes"
share PUT /media/c.txt --data-binary x; want 201 "share write into a shared directory (pool_share_write.c)"
share POST "/_okdisk/v1/put?root=media&path=d.txt&$PID_" $A --data-binary x; want 204 "direct write into a shared directory"
share GET "/_okdisk/v1/stat?root=media&path=d.txt&$PID_" $A; want 200 "direct pool write landed"
user GET "/v1/dirs/$MEDIA/files/c.txt"; want 200 "user reads the DAV pool write"
share DELETE /docs/dav/c0.bin; want 204 "share DELETE"
req GET "/admin/files/v1/dirs/$DOCS/files/dav/c0.bin"; want 404 "deleted for the admin too"
ok "writable share: class 2, MKCOL/PUT/DELETE, writes into the shared directory (DAV, direct); 12 concurrent writes over DAV, /v1 and the admin site, check job succeeds"

# peer ACL with the real TCP peer (127.0.0.1): rw on docs only
api PUT /api/share "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PS,\"acl\":[{\"client\":\"127.0.0.1\",\"dir\":\"$DOCS\",\"access\":\"rw\"},{\"client\":\"*\",\"dir\":\"$MEDIA\",\"access\":\"none\"}]}"
want 200 "ACL"
share PROPFIND / -H 'Depth: 1'; want 207 "ACL root"; has '<D:href>/docs/</D:href>' "ACL root docs"
lacks '<D:href>/media/</D:href>' "ACL hides the shared directory"
share GET /media/a/blob.bin; want 403 "ACL none"
share PUT /docs/acl.txt --data-binary x; want 201 "ACL rw"
share GET '/_okdisk/v1/stat?root=media' $A; want 403 "direct ACL"; has readonly "direct ACL code"
share GET "/_okdisk/v1/file?root=media&path=a/blob.bin&$PID_" $A; want 403 "direct ACL on a pool file"; lacks okdisk-pool "direct ACL body"
api PUT /api/share "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PS,\"acl\":[{\"client\":\"10.0.0.0/8\",\"dir\":\"*\",\"access\":\"rw\"}]}"
share GET /docs/hello.txt; want 403 "ACL without a rule for this peer"
api PUT /api/share "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PS,\"acl\":[{\"client\":\"127.0.0.0/8\",\"dir\":\"*\",\"access\":\"ro\"}]}"
share GET /docs/hello.txt; want 200 "ACL ro"
share PUT /docs/ro.txt --data-binary x; want 403 "ACL ro write"
ok "peer ACL from ok_req_peer_ipv4: per-directory rw/none, hidden root entries, direct API, unmatched peer 403, ro"

# HTTP/1.1 connection reuse on macOS share listener only (never admin/user) + live ACL changes on reused socket
KA_WANT=0
if [ "$(uname -s)" = Darwin ] && nm "$BIN" 2>/dev/null | grep -q ok_app_set_service_keepalive; then
  KA_WANT=1
fi
ADMIN_PORT=${URL##*:}
python3 -I - "$ADMIN_PORT" "$PU" "$PS" "$DOCS" "$MEDIA" "$PID_" "$W/hello" "$KA_WANT" <<'PY' || fail "keep-alive scope / live ACL change check"
import http.client, json, sys

admin_p, user_p, share_p = int(sys.argv[1]), int(sys.argv[2]), int(sys.argv[3])
docs_id, media_id, pid_q, hello_path, ka_want = sys.argv[4], sys.argv[5], sys.argv[6], sys.argv[7], int(sys.argv[8])
with open(hello_path, "rb") as f:
    hello_bytes = f.read()

def admin_put(path, obj):
    c = http.client.HTTPConnection("127.0.0.1", admin_p, timeout=15)
    c.request("PUT", path, body=json.dumps(obj).encode(),
              headers={"X-OKDisk-Admin": "1", "Content-Type": "application/json"})
    r = c.getresponse(); data = r.read(); c.close()
    assert r.status == 200, f"PUT {path}: {r.status} {data!r}"

# Admin listener must NOT reuse connections
ca = http.client.HTTPConnection("127.0.0.1", admin_p, timeout=15)
ca.request("GET", "/api/status", headers={"X-OKDisk-Admin": "1"})
ra = ca.getresponse(); ra.read()
assert ra.status == 200 and ra.will_close and (ra.getheader("Connection") or "").lower() == "close", \
    f"admin listener did not close: status={ra.status} will_close={ra.will_close} conn={ra.getheader('Connection')!r}"
ca.close()

# User listener must NOT reuse connections
cu = http.client.HTTPConnection("127.0.0.1", user_p, timeout=15)
cu.request("GET", "/v1/dirs")
ru = cu.getresponse(); ru.read()
assert ru.status == 200 and ru.will_close and (ru.getheader("Connection") or "").lower() == "close", \
    f"user listener did not close: status={ru.status} will_close={ru.will_close} conn={ru.getheader('Connection')!r}"
cu.close()

# Enable rw ACL for 127.0.0.1 on docs and media
admin_put("/api/share", {
    "enabled": True, "host": "127.0.0.1", "port": share_p,
    "acl": [
        {"client": "127.0.0.1", "dir": docs_id, "access": "rw"},
        {"client": "127.0.0.1", "dir": media_id, "access": "rw"},
    ],
})

cs = http.client.HTTPConnection("127.0.0.1", share_p, timeout=15)
cs.request("GET", "/docs/hello.txt")
r1 = cs.getresponse(); b1 = r1.read()
assert r1.status == 200 and b1 == hello_bytes, f"share GET: {r1.status}"
if ka_want:
    assert not r1.will_close and (r1.getheader("Connection") or "").lower() != "close", \
        f"share GET closed unexpectedly: will_close={r1.will_close} conn={r1.getheader('Connection')!r}"
    local1 = cs.sock.getsockname()

    # PROPFIND, PUT, direct stat, direct put on the exact same TCP connection
    cs.request("PROPFIND", "/docs/", headers={"Depth": "1"})
    r2 = cs.getresponse(); r2.read()
    assert r2.status == 207 and not r2.will_close and cs.sock.getsockname() == local1, \
        f"share PROPFIND not reused: {r2.status} {r2.will_close}"

    cs.request("PUT", "/docs/ka_reuse.txt", body=b"reused-put-payload")
    r3 = cs.getresponse(); r3.read()
    assert r3.status == 201 and not r3.will_close and cs.sock.getsockname() == local1, \
        f"share PUT not reused: {r3.status} {r3.will_close}"

    cs.request("GET", f"/_okdisk/v1/stat?root=media&path=a/blob.bin&{pid_q}", headers={"X-OKDisk-API": "1"})
    r4 = cs.getresponse(); r4.read()
    assert r4.status == 200 and not r4.will_close and cs.sock.getsockname() == local1, \
        f"share direct stat not reused: {r4.status} {r4.will_close}"

    cs.request("POST", f"/_okdisk/v1/put?root=media&path=ka_direct.txt&{pid_q}", body=b"reused-direct-put",
               headers={"X-OKDisk-API": "1"})
    r5 = cs.getresponse(); r5.read()
    assert r5.status == 204 and not r5.will_close and cs.sock.getsockname() == local1, \
        f"share direct put not reused: {r5.status} {r5.will_close}"

    # Live ACL downgrade rw -> ro while cs is still open: GET stays 200/reused, PUT is 403 + Connection: close
    admin_put("/api/share", {
        "enabled": True, "host": "127.0.0.1", "port": share_p,
        "acl": [{"client": "127.0.0.1", "dir": docs_id, "access": "ro"}],
    })
    cs.request("GET", "/docs/ka_reuse.txt")
    r6 = cs.getresponse(); b6 = r6.read()
    assert r6.status == 200 and b6 == b"reused-put-payload" and not r6.will_close and cs.sock.getsockname() == local1, \
        f"share GET after ro downgrade: {r6.status}"
    cs.request("PUT", "/docs/ka_denied.txt", body=b"no")
    r7 = cs.getresponse(); r7.read()
    assert r7.status == 403 and r7.will_close and (r7.getheader("Connection") or "").lower() == "close", \
        f"share PUT after ro downgrade: status={r7.status} will_close={r7.will_close} conn={r7.getheader('Connection')!r}"
    cs.close()

    # Live ACL revocation while a persistent connection is open: next GET on same socket is 403 + close
    cs2 = http.client.HTTPConnection("127.0.0.1", share_p, timeout=15)
    cs2.request("GET", "/docs/hello.txt")
    r8 = cs2.getresponse(); r8.read()
    assert r8.status == 200 and not r8.will_close
    admin_put("/api/share", {
        "enabled": True, "host": "127.0.0.1", "port": share_p,
        "acl": [{"client": "10.0.0.0/8", "dir": "*", "access": "rw"}],
    })
    cs2.request("GET", "/docs/hello.txt")
    r9 = cs2.getresponse(); r9.read()
    assert r9.status == 403 and r9.will_close and (r9.getheader("Connection") or "").lower() == "close", \
        f"share GET after ACL revoke: status={r9.status} will_close={r9.will_close} conn={r9.getheader('Connection')!r}"
    cs2.close()
else:
    assert r1.will_close and (r1.getheader("Connection") or "").lower() == "close", \
        f"share kept alive when keep-alive is not enabled"
    cs.close()

# Restore ACL ro for the restart test below
admin_put("/api/share", {
    "enabled": True, "host": "127.0.0.1", "port": share_p,
    "acl": [{"client": "127.0.0.0/8", "dir": "*", "access": "ro"}],
})
PY
ok "keep-alive scope (share only when enabled, never admin/user) and live ACL downgrade/revocation on reused connection"

# a listener moved to another port closes the old one; shutdown closes both
PU2=$(free_port)
api PUT /api/listener "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PU2}"; want 200 "move user listener"
closed "$PU"
PU=$PU2
user GET /v1/dirs; want 200 "moved user listener"
cp "$L/service/service.json" "$W/svc.before"
stop_native
closed "$PU"; closed "$PS"
cmp -s "$W/svc.before" "$L/service/service.json" || fail "shutdown rewrote service.json"
start_native --state "$L/state" --service-dir "$L/service"
cmp -s "$W/svc.before" "$L/service/service.json" || fail "startup rewrote service.json"
user GET /v1/dirs; want 200 "user listener restarted from service.json"
share GET /docs/hello.txt; want 200 "share restarted from service.json (ACL ro)"
stop_native
ok "port move closes the old port; SIGTERM closes both; a restart serves service.json unchanged"

# ==== 2. Go -> C -> Go ===========================================================================
if [ -z "$OKDISKD" ]; then
  echo "listeners.sh: passed ($PASS checks; Go round trip skipped: set OKDISKD=/abs/okdiskd)"
  exit 0
fi
[ -x "$OKDISKD" ] || fail "OKDISKD is not executable: $OKDISKD"
G=$W/go
mkdir -p "$G/disks/a" "$G/disks/b"
GARGS="--state $G/state --service-dir $G/service"
PU=$(free_port); PS=$(free_port)
# shellcheck disable=SC2086
start_go $GARGS
api POST /api/stores "{\"path\":\"$G/disks/a\"}"; want 200 "go: store a"
api POST /api/stores "{\"path\":\"$G/disks/b\"}"; want 200 "go: store b"
api POST /api/dirs '{"name":"docs","replicas":2}'; want 200 "go: mkdir"; DOCS=$(field id)
api POST /api/dirs '{"name":"media","mode":"shared"}'; want 200 "go: shared"; MEDIA=$(field id)
api PUT /api/listener "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PU,\"allowed_hosts\":[\"127.0.0.1\"]}"; want 200 "go: listener"
api PUT /api/share "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PS,\"writable\":true,\"acl\":[{\"client\":\"127.0.0.1\",\"dir\":\"*\",\"access\":\"rw\",\"note\":\"loopback\"}]}"
want 200 "go: share"
user PUT "/v1/dirs/$DOCS/files/go/hello.txt" --data-binary @"$W/hello"; want 201 "go: user write"
user PUT "/v1/dirs/$MEDIA/files/a/blob.bin" --data-binary @"$W/blob"; want 201 "go: user write into the pool"
user PUT "/v1/dirs/$MEDIA/files/.okphotos/root.json" --data-binary @"$W/marker"; want 201 "go: marker in the pool"
share MKCOL /docs/gdav; want 201 "go: MKCOL"
share PUT /docs/gdav/g.txt -H 'X-OC-Mtime: 1700000000' --data-binary @"$W/davfile"; want 201 "go: DAV PUT"
api GET /api/listener; cp "$W/body" "$W/go.listener"
api GET /api/share; cp "$W/body" "$W/go.share"
for p in / /docs/ /docs/gdav/ /media/ /media/a/; do
  share PROPFIND "$p" -H 'Depth: 1'; want 207 "go: PROPFIND $p"; cp "$W/body" "$W/go.pf$(printf '%s' "$p" | tr / _)"
done
share GET '/_okdisk/v1/stat?root=docs' $A; want 200 "go: direct stat"; cp "$W/body" "$W/go.stat"
# the direct API on the shared directory and the grouped admin views, for the native side below
for q in "stat?root=media&path=a/blob.bin" "walk?root=media" "hash?root=media&path=a/blob.bin" "stat?root=media/a" "stat?root=media&path=zz"; do
  share GET "/_okdisk/v1/$q&$PID_" $A; echo "$CODE" >> "$W/body"; cp "$W/body" "$W/go.d.$(printf '%s' "$q" | tr -c 'a-z0-9\n' _)"
done
api GET /api/insights; sed 's/[0-9][0-9]*/N/g' "$W/body" > "$W/go.insights"
api GET /admin/bin; cp "$W/body" "$W/go.bin"
stop_go
cp "$G/service/service.json" "$W/go.svc"
ok "okdiskd made the layout with both listeners on (127.0.0.1, ACL), wrote over /v1 and WebDAV"

# shellcheck disable=SC2086
start_native $GARGS
cmp -s "$W/go.svc" "$G/service/service.json" || fail "native start changed okdiskd's service.json"
api GET /api/listener; cmp -s "$W/body" "$W/go.listener" || fail "listener view differs: $(cat "$W/body") vs $(cat "$W/go.listener")"
api GET /api/share; cmp -s "$W/body" "$W/go.share" || fail "share view differs: $(cat "$W/body") vs $(cat "$W/go.share")"
# pfnorm: one <D:response> per line (for a readable diff); nothing is normalised (the shared
# directory offers write locks on both sides now that the native share writes it).
pfnorm() { sed 's/<D:response>/\n<D:response>/g' "$1"; }
for p in / /docs/ /docs/gdav/ /media/ /media/a/; do
  share PROPFIND "$p" -H 'Depth: 1'; want 207 "c: PROPFIND $p"
  g=$W/go.pf$(printf '%s' "$p" | tr / _)
  cmp -s "$W/body" "$g" || [ "$p" = / ] || fail "PROPFIND $p differs from okdiskd's (bytes)"
  pfnorm "$g" > "$W/pf.go"; pfnorm "$W/body" > "$W/pf.c"
  cmp -s "$W/pf.go" "$W/pf.c" || fail "PROPFIND $p differs from okdiskd's: $(diff "$W/pf.go" "$W/pf.c" | head -c 600)"
done
share GET '/_okdisk/v1/stat?root=docs' $A; want 200 "c: direct stat"; cmp -s "$W/body" "$W/go.stat" || fail "direct stat differs"
for q in "stat?root=media&path=a/blob.bin" "walk?root=media" "hash?root=media&path=a/blob.bin" "stat?root=media/a" "stat?root=media&path=zz"; do
  share GET "/_okdisk/v1/$q&$PID_" $A; echo "$CODE" >> "$W/body"
  cmp -s "$W/body" "$W/go.d.$(printf '%s' "$q" | tr -c 'a-z0-9\n' _)" || fail "direct $q on the pool differs from okdiskd's: $(cat "$W/body")"
done
# insights: counters masked (free space moves); the shared directory grouped as okdiskd groups it
api GET /api/insights; sed 's/[0-9][0-9]*/N/g' "$W/body" > "$W/c.insights"
cmp -s "$W/c.insights" "$W/go.insights" || fail "insights differ from okdiskd's: $(diff "$W/go.insights" "$W/c.insights" | head -c 600)"
api GET /admin/bin; cmp -s "$W/body" "$W/go.bin" || fail "bin rows differ: $(cat "$W/body") vs $(cat "$W/go.bin")"
share GET /docs/gdav/g.txt; want 200 "c: read Go's DAV file"; same "$W/davfile" "c: Go DAV file"
[ "$(hdr Last-Modified)" = "Tue, 14 Nov 2023 22:13:20 GMT" ] || fail "X-OC-Mtime of Go's PUT: $(hdr Last-Modified)"
user GET "/v1/dirs/$MEDIA/files/a/blob.bin"; want 200 "c: read Go's pool file"; same "$W/blob" "c: pool blob"
ok "native started okdiskd's listeners from its service.json (unchanged): same views, PROPFIND bodies (byte-identical, shared directory included), direct reads of the pool, insights and bin as okdiskd, Go's files read"

share PUT /docs/gdav/c.txt -H 'X-OC-Mtime: 1600000000' --data-binary @"$W/userfile"; want 201 "c: DAV PUT"
share MOVE /docs/gdav/g.txt -H "Destination: http://127.0.0.1:$PS/docs/gdav/moved.txt"; want 201 "c: DAV MOVE"
user PUT "/v1/dirs/$MEDIA/files/c/from-native.txt" --data-binary @"$W/userfile"; want 201 "c: /v1 write into the pool"
share PROPFIND /docs/gdav/ -H 'Depth: 1'; cp "$W/body" "$W/c.pf"
stop_native
ok "native wrote through the share (PUT with mtime, MOVE) and the user API (shared directory)"

# shellcheck disable=SC2086
start_go $GARGS
share GET /docs/gdav/c.txt; want 200 "go: read native's DAV file"; same "$W/userfile" "go: native DAV file"
[ "$(hdr Last-Modified)" = "Sun, 13 Sep 2020 12:26:40 GMT" ] || fail "go: mtime of native's PUT: $(hdr Last-Modified)"
share GET /docs/gdav/moved.txt; want 200 "go: native's MOVE"; same "$W/davfile" "go: moved"
share GET /docs/gdav/g.txt; want 404 "go: MOVE source gone"
share PROPFIND /docs/gdav/ -H 'Depth: 1'; cmp -s "$W/body" "$W/c.pf" || fail "go lists native's folder differently"
user GET "/v1/dirs/$MEDIA/files/c/from-native.txt"; want 200 "go: native's pool write"; same "$W/userfile" "go: pool write"
share PROPFIND /media/c/ -H 'Depth: 1'; want 207 "go: pool folder over DAV"; has '/media/c/from-native.txt' "go: pool listing"
user PUT "/v1/dirs/$DOCS/files/go/later.txt" --data-binary @"$W/hello"; want 201 "go: later write"
api POST /api/check '{}'; want 202 "go: check"; J=$(field id); wait_job "$J"; has '"state":"succeeded"' "go: check"
stop_go
! grep -q "ERROR" "$W/go.err" || fail "okdiskd logged errors: $(grep ERROR "$W/go.err" | head -3)"
ok "okdiskd reopened native's writes through its own share and user API (bytes, mtimes, listing), check succeeds"

# shellcheck disable=SC2086
start_native $GARGS
share GET /docs/go/later.txt; want 200 "c: okdiskd's later write"; same "$W/hello" "c: later"
api GET /api/jobs; has "\"id\":\"$J\"" "c: okdiskd's job"
stop_native
ok "native reopened okdiskd's later writes (Go -> C -> Go -> C)"

echo "listeners.sh: passed ($PASS checks, Go round trip included)"

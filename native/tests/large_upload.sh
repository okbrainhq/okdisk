#!/bin/sh
# native/tests/large_upload.sh - opt-in real >1 GiB streaming HTTP upload/download test for
# okdisk-native (make native-check-large; excluded from fast make native-check).
#
# Exercises >1 GiB uploads (default 1 GiB + 2 MiB = 1075838976 bytes) with constant tiny RAM (~4 MiB)
# and bounded tmp disk under build/native/work (private TMPDIR so /tmp tmpfs is never used; no real
# storage or user data touched; ephemeral numeric 127.0.0.1 ports only):
#   1. Plain directory via /v1/ user listener (PUT >1 GiB + streaming GET SHA-256 verify + PATCH past 1 GiB)
#   2. Shared (pool) directory via /v1/ user listener (PUT >1 GiB + streaming GET SHA-256 verify)
#   3. WebDAV share on plain and shared directories (PUT >1 GiB + streaming GET SHA-256 verify)
#   4. /_okdisk/v1/ direct API on plain and shared directories (put >1 GiB + file SHA-256 verify)
#   5. Explicit 1 GiB limit rejection (413) and staging/TMPDIR cleanup verification.
#
# Requires OkCore 0.4.2 64-bit (OK_MAX_UPLOAD = 1 TiB). Against OkCore 0.4.1 (OK_MAX_UPLOAD = 1 GiB),
# the first >1 GiB upload is rejected by the host with 413 and this script exits nonzero cleanly.
#   BIN=/abs/okdisk-native CLI=/abs/okdiskctl [SIZE_BYTES=1075838976] sh native/tests/large_upload.sh
set -eu
umask 077

: "${BIN:?BIN=/abs/path/to/okdisk-native}" "${CLI:?CLI=/abs/path/to/okdiskctl}"
case $BIN$CLI in /*/*) ;; *) echo "large_upload.sh: BIN and CLI must be absolute" >&2; exit 2 ;; esac
SIZE_BYTES=${SIZE_BYTES:-1075838976} # 1 GiB + 2 MiB
[ "$SIZE_BYTES" -gt 1073741824 ] || { echo "large_upload.sh: SIZE_BYTES ($SIZE_BYTES) must be > 1 GiB" >&2; exit 2; }

mkdir -p build/native/work
# Disk-free precheck before allocating anything: need room for spool + staging + replica + margin.
NEED_BYTES=$(python3 -I -c "s=int('$SIZE_BYTES'); print(s * 4 + (1 << 30))")
FREE_BYTES=$(python3 -I -c "import os; st=os.statvfs('build/native/work'); print(st.f_bavail * st.f_frsize)")
if [ "$FREE_BYTES" -lt "$NEED_BYTES" ]; then
  echo "large_upload.sh: insufficient free disk under build/native/work: have $FREE_BYTES B, need $NEED_BYTES B" >&2
  exit 2
fi

W=$(mktemp -d "$PWD/build/native/work/large-upload.XXXXXX")
W=$(cd "$W" && pwd -P)
mkdir -m 700 "$W/tmp" "$W/home" "$W/stores" "$W/stores/s1" "$W/stores/s2"
export TMPDIR="$W/tmp"
export HOME="$W/home"
PASS=0 SRV_PID= URL=

cleanup() {
  rc=$?
  if [ -n "$SRV_PID" ]; then kill -KILL "$SRV_PID" 2>/dev/null || :; wait "$SRV_PID" 2>/dev/null || :; fi
  rm -rf "$W"
  if [ "$rc" != 0 ]; then echo "large_upload.sh: FAILED (scratch cleaned up)" >&2; fi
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

# Temp budget > 2 * SIZE_BYTES so upload + PATCH scratch fit cleanly while remaining finite.
MAX_TEMP=$(python3 -I -c "s=int('$SIZE_BYTES'); print(max(s * 2 + (128 << 20), 3 << 30))")
UPLOAD_LIM=$(python3 -I -c "s=int('$SIZE_BYTES'); print(s + (64 << 20))")

"$BIN" --cli "$CLI" --state "$W/state" --service-dir "$W/service" --admin-port 0 \
  --max-temp-bytes "$MAX_TEMP" --disk-reserve 67108864 > "$W/srv.out" 2> "$W/srv.err" &
SRV_PID=$!
i=0
while [ $i -lt 200 ]; do
  URL=$(sed -n 's|^okdisk-native: admin site \(http://127\.0\.0\.1:[1-9][0-9]*\)/$|\1|p' "$W/srv.out" | head -n 1)
  [ -z "$URL" ] || break
  kill -0 "$SRV_PID" 2>/dev/null || break
  sleep 0.05
  i=$((i + 1))
done
[ -n "$URL" ] || fail "daemon did not start"

PU=$(free_port)
PS=$(free_port)
while [ "$PS" = "$PU" ]; do PS=$(free_port); done

api() {
  CODE=$(curl -q --noproxy '127.0.0.1' --globoff -sS --max-time 60 -X "$1" \
    -H 'X-OKDisk-Admin: 1' -H 'Content-Type: application/json' --data-binary "$3" \
    -o "$W/body" -w '%{http_code}' "$URL$2" 2>/dev/null) || CODE=000
}
field() { sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p" "$W/body" | head -n 1; }

api POST /api/stores "{\"path\":\"$W/stores/s1\"}"; [ "$CODE" = 200 ] || fail "store 1: $CODE"
api POST /api/stores "{\"path\":\"$W/stores/s2\"}"; [ "$CODE" = 200 ] || fail "store 2: $CODE"
api POST /api/dirs '{"name":"plain","replicas":1}'; [ "$CODE" = 200 ] || fail "mkdir plain: $CODE"; PLAIN=$(field id)
api POST /api/dirs '{"name":"shared","mode":"shared"}'; [ "$CODE" = 200 ] || fail "mkdir shared: $CODE"; POOL=$(field id)
api PUT /api/listener "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PU,\"max_upload_bytes\":$UPLOAD_LIM}"
[ "$CODE" = 200 ] || fail "enable user listener: $CODE $(cat "$W/body")"
api PUT /api/share "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PS,\"writable\":true}"
[ "$CODE" = 200 ] || fail "enable share: $CODE $(cat "$W/body")"

# Streaming HTTP helper (constant ~2 MiB RAM, never buffers whole file)
cat > "$W/stream.py" <<'PY'
import hashlib, http.client, json, sys

CHUNK = 1 << 20

def make_block(seed):
    pat = bytes(((i * 31 + seed) & 0xff) for i in range(4096))
    return pat * (CHUNK // 4096)

def stream_upload(port, method, path, size, seed, headers=None):
    hdrs = {"Content-Length": str(size), "Host": f"127.0.0.1:{port}"}
    if headers:
        hdrs.update(headers)
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=600)
    conn.putrequest(method, path, skip_host=True)
    for k, v in hdrs.items():
        conn.putheader(k, v)
    conn.endheaders()
    blk = make_block(seed)
    h = hashlib.sha256()
    rem = size
    # If the server rejects early (e.g. 413 pre-spool), stop sending and read its reply.
    try:
        while rem > 0:
            n = CHUNK if rem >= CHUNK else rem
            mv = memoryview(blk)[:n]
            conn.send(mv)
            h.update(mv)
            rem -= n
    except (BrokenPipeError, ConnectionResetError, OSError):
        pass
    resp = conn.getresponse()
    body = resp.read(65536)
    conn.close()
    return resp.status, body, h.hexdigest()

def stream_verify(port, path, want_size, want_sha, headers=None):
    hdrs = {"Host": f"127.0.0.1:{port}"}
    if headers:
        hdrs.update(headers)
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=600)
    conn.request("GET", path, headers=hdrs)
    resp = conn.getresponse()
    if resp.status != 200:
        b = resp.read(1024)
        conn.close()
        raise SystemExit(f"GET {path}: status {resp.status}: {b!r}")
    h = hashlib.sha256()
    got = 0
    while True:
        chunk = resp.read(CHUNK)
        if not chunk:
            break
        h.update(chunk)
        got += len(chunk)
    conn.close()
    if got != want_size:
        raise SystemExit(f"GET {path}: size {got} != {want_size}")
    if h.hexdigest() != want_sha:
        raise SystemExit(f"GET {path}: sha256 {h.hexdigest()} != {want_sha}")

def req_small(port, method, path, data=b"", headers=None):
    hdrs = {"Host": f"127.0.0.1:{port}"}
    if headers:
        hdrs.update(headers)
    if data or method in ("PUT", "POST", "PATCH"):
        hdrs.setdefault("Content-Length", str(len(data)))
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=120)
    conn.request(method, path, body=data, headers=hdrs)
    resp = conn.getresponse()
    body = resp.read(65536)
    conn.close()
    return resp.status, body

def empty_bin(admin_port):
    st, b = req_small(admin_port, "POST", "/admin/bin/empty", b'{"confirm":true}',
                      {"X-OKDisk-Admin": "1", "Content-Type": "application/json"})
    if st not in (200, 204):
        raise SystemExit(f"empty bin: {st} {b!r}")

def main():
    cmd = sys.argv[1]
    if cmd == "upload":
        port, method, path, size, seed, want_st = int(sys.argv[2]), sys.argv[3], sys.argv[4], int(sys.argv[5]), int(sys.argv[6]), int(sys.argv[7])
        extra = {"X-OKDisk-API": "1"} if path.startswith("/_okdisk/v1/") else None
        st, body, sha = stream_upload(port, method, path, size, seed, headers=extra)
        if st == 413 and want_st != 413 and size > (1 << 30):
            raise SystemExit(f"HOST_CAP_413: {method} {path} ({size} B) got 413 (built with OkCore 0.4.1 1 GiB OK_MAX_UPLOAD; needs OkCore 0.4.2 64-bit): {body[:200]!r}")
        if st != want_st:
            raise SystemExit(f"{method} {path}: status {st}, want {want_st}: {body[:300]!r}")
        if want_st in (200, 201) and body.startswith(b"{"):
            doc = json.loads(body.decode("utf-8"))
            if "size" in doc and doc["size"] != size:
                raise SystemExit(f"{path}: json size {doc['size']} != {size}")
            if "sha256" in doc and doc["sha256"].lower() != sha:
                raise SystemExit(f"{path}: json sha256 {doc['sha256']} != {sha}")
        print(sha)
    elif cmd == "verify":
        port, path, size, sha = int(sys.argv[2]), sys.argv[3], int(sys.argv[4]), sys.argv[5]
        extra = {"X-OKDisk-API": "1"} if path.startswith("/_okdisk/v1/") else None
        stream_verify(port, path, size, sha, headers=extra)
    elif cmd == "patch_tail":
        port, path, offset, seed = int(sys.argv[2]), sys.argv[3], int(sys.argv[4]), int(sys.argv[5])
        tail = b"0123456789abcdef"
        st, body = req_small(port, "PATCH", path, tail, {"X-OKDisk-Offset": str(offset)})
        if st != 200:
            raise SystemExit(f"PATCH {path} offset={offset}: {st} {body[:300]!r}")
        # Expected digest = original stream + tail
        blk = make_block(seed)
        h = hashlib.sha256()
        rem = offset
        while rem > 0:
            n = CHUNK if rem >= CHUNK else rem
            h.update(memoryview(blk)[:n])
            rem -= n
        h.update(tail)
        want_sha = h.hexdigest()
        doc = json.loads(body.decode("utf-8"))
        if doc.get("size") != offset + len(tail) or doc.get("sha256") != want_sha:
            raise SystemExit(f"PATCH mismatch: {doc}")
        print(want_sha)
    elif cmd == "delete_and_purge":
        port, path, admin_port = int(sys.argv[2]), sys.argv[3], int(sys.argv[4])
        st, body = req_small(port, "DELETE", path)
        if st not in (200, 204):
            raise SystemExit(f"DELETE {path}: {st} {body[:300]!r}")
        empty_bin(admin_port)
    elif cmd == "init_direct":
        port, root = int(sys.argv[2]), sys.argv[3]
        marker = b'{"format":"okphotos-root","version":1,"library_id":"0123456789abcdef0123456789abcdef","role":"working"}'
        st, body = req_small(port, "POST", f"/_okdisk/v1/init?root={root}", marker, {"X-OKDisk-API": "1"})
        if st != 204:
            raise SystemExit(f"init {root}: {st} {body[:200]!r}")
    else:
        raise SystemExit(f"unknown cmd: {cmd}")

if __name__ == "__main__":
    main()
PY

ADMIN_PORT=${URL##*:}

# 1. Plain directory via /v1/ user listener (>1 GiB PUT, GET verify, PATCH past 1 GiB, delete & purge)
SHA=$(python3 -I "$W/stream.py" upload "$PU" PUT "/v1/dirs/$PLAIN/files/big.bin" "$SIZE_BYTES" 11 201)
python3 -I "$W/stream.py" verify "$PU" "/v1/dirs/$PLAIN/files/big.bin" "$SIZE_BYTES" "$SHA"
SHA2=$(python3 -I "$W/stream.py" patch_tail "$PU" "/v1/dirs/$PLAIN/files/big.bin" "$SIZE_BYTES" 11)
python3 -I "$W/stream.py" verify "$PU" "/v1/dirs/$PLAIN/files/big.bin" "$((SIZE_BYTES + 16))" "$SHA2"
python3 -I "$W/stream.py" delete_and_purge "$PU" "/v1/dirs/$PLAIN/files/big.bin" "$ADMIN_PORT"
ok "plain /v1/ >1 GiB PUT, exact SHA-256 GET and PATCH past 1 GiB"

# 2. Shared (pool) directory via /v1/ user listener (>1 GiB PUT, GET verify, delete & purge)
SHA=$(python3 -I "$W/stream.py" upload "$PU" PUT "/v1/dirs/$POOL/files/big.bin" "$SIZE_BYTES" 23 201)
python3 -I "$W/stream.py" verify "$PU" "/v1/dirs/$POOL/files/big.bin" "$SIZE_BYTES" "$SHA"
python3 -I "$W/stream.py" delete_and_purge "$PU" "/v1/dirs/$POOL/files/big.bin" "$ADMIN_PORT"
ok "shared (pool) /v1/ >1 GiB PUT and exact SHA-256 GET"

# 3. WebDAV share on plain and shared directories (>1 GiB PUT, GET verify, delete & purge)
SHA=$(python3 -I "$W/stream.py" upload "$PS" PUT "/plain/davbig.bin" "$SIZE_BYTES" 37 201)
python3 -I "$W/stream.py" verify "$PS" "/plain/davbig.bin" "$SIZE_BYTES" "$SHA"
python3 -I "$W/stream.py" delete_and_purge "$PS" "/plain/davbig.bin" "$ADMIN_PORT"
SHA=$(python3 -I "$W/stream.py" upload "$PS" PUT "/shared/davbig.bin" "$SIZE_BYTES" 41 201)
python3 -I "$W/stream.py" verify "$PS" "/shared/davbig.bin" "$SIZE_BYTES" "$SHA"
python3 -I "$W/stream.py" delete_and_purge "$PS" "/shared/davbig.bin" "$ADMIN_PORT"
ok "WebDAV share >1 GiB PUT and exact SHA-256 GET (plain & shared)"

# 4. /_okdisk/v1/ direct API on plain and shared directories (>1 GiB put, file verify, remove & purge)
DID="library=0123456789abcdef0123456789abcdef&role=working"
python3 -I "$W/stream.py" init_direct "$PS" "plain"
SHA=$(python3 -I "$W/stream.py" upload "$PS" POST "/_okdisk/v1/put?root=plain&path=dbig.bin&$DID" "$SIZE_BYTES" 53 204)
python3 -I "$W/stream.py" verify "$PS" "/_okdisk/v1/file?root=plain&path=dbig.bin&$DID" "$SIZE_BYTES" "$SHA"
python3 -I "$W/stream.py" delete_and_purge "$PS" "/plain/dbig.bin" "$ADMIN_PORT"

python3 -I "$W/stream.py" init_direct "$PS" "shared"
SHA=$(python3 -I "$W/stream.py" upload "$PS" POST "/_okdisk/v1/put?root=shared&path=dbig.bin&$DID" "$SIZE_BYTES" 59 204)
python3 -I "$W/stream.py" verify "$PS" "/_okdisk/v1/file?root=shared&path=dbig.bin&$DID" "$SIZE_BYTES" "$SHA"
python3 -I "$W/stream.py" delete_and_purge "$PS" "/shared/dbig.bin" "$ADMIN_PORT"
ok "/_okdisk/v1/ direct API >1 GiB put and exact SHA-256 file (plain & shared)"

# 5. Rejection at explicit 1 GiB limit + clean staging/TMPDIR
api PUT /api/listener "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PU,\"max_upload_bytes\":1073741824}"
[ "$CODE" = 200 ] || fail "lower limit to 1 GiB: $CODE"
python3 -I "$W/stream.py" upload "$PU" PUT "/v1/dirs/$PLAIN/files/rej.bin" "$SIZE_BYTES" 71 413 > /dev/null
kill -TERM "$SRV_PID"
rc=0; wait "$SRV_PID" || rc=$?; SRV_PID=
[ "$rc" = 0 ] || fail "daemon exited $rc on SIGTERM"
left=$(find "$W/service/tmp" "$W/tmp" -type f 2>/dev/null || :)
[ -z "$left" ] || fail "leftover staged/temp files after >1 GiB rejection: $left"
ok "explicit 1 GiB rejection (413) leaves zero staged/temp files"

echo "large_upload.sh: passed ($PASS checks, size=$SIZE_BYTES bytes)"

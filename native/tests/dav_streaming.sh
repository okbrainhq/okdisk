#!/bin/sh
# native/tests/dav_streaming.sh - regression tests for verified Merkle streaming, fallback,
# range/boundary handling, zero-stage PUT, direct API single-open reads (stat/file/hash/walk/batch),
# replica failover, corruption refusal, ACLs, concurrency and staging cleanup across both WebDAV
# and the okdisk:// direct API (/_okdisk/v1/).
#
#   BIN=/abs/okdisk-native CLI=/abs/okdiskctl sh native/tests/dav_streaming.sh
#
# Runs entirely inside a workspace scratch directory on ephemeral 127.0.0.1 ports; no live systems.
set -eu
umask 077

die() { echo "dav_streaming.sh: FAIL: $*" >&2; exit 1; }
[ -n "${BIN:-}" ] && [ -n "${CLI:-}" ] || die "set BIN and CLI (absolute paths)"
case $BIN$CLI in /*/*) ;; *) die "BIN and CLI must be absolute" ;; esac
[ -x "$BIN" ] && [ -x "$CLI" ] || die "BIN and CLI must be executables"
command -v python3 >/dev/null || die "python3 is required"

mkdir -p build
W=$(mktemp -d "$PWD/build/davstream.XXXXXX")
W=$(cd "$W" && pwd -P)
mkdir -m 700 "$W/tmp" "$W/stores" "$W/stores/s1" "$W/stores/s2"
export TMPDIR="$W/tmp"

SRV_PID=
cleanup() {
  rc=$?
  if [ -n "$SRV_PID" ]; then
    kill -INT "$SRV_PID" 2>/dev/null || true
    wait "$SRV_PID" 2>/dev/null || true
  fi
  if [ "$rc" = 0 ]; then
    rm -rf "$W"
  else
    echo "dav_streaming.sh: kept $W for inspection" >&2
    [ ! -s "$W/srv.err" ] || tail -n 30 "$W/srv.err" >&2
  fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP

STATE="$W/state"
SVC="$W/service"
ctl() { "$CLI" --state "$STATE" "$@"; }

ctl register "$W/stores/s1" >/dev/null
ctl register "$W/stores/s2" >/dev/null
DIR_JSON=$(ctl mkdir r2dir 2)
R2_ID=$(printf '%s' "$DIR_JSON" | sed -n 's/.*"id":"\([0-9a-f]\{32\}\)".*/\1/p')
[ -n "$R2_ID" ] || die "failed to create R=2 directory"
SEC_JSON=$(ctl mkdir secret 1)
SEC_ID=$(printf '%s' "$SEC_JSON" | sed -n 's/.*"id":"\([0-9a-f]\{32\}\)".*/\1/p')
[ -n "$SEC_ID" ] || die "failed to create secret directory"

"$BIN" --cli "$CLI" --state "$STATE" --service-dir "$SVC" --admin-port 0 \
  --max-temp-bytes 20971520 --disk-reserve 16777216 >"$W/srv.out" 2>"$W/srv.err" &
SRV_PID=$!

ADMIN_URL=
i=0
while [ "$i" -lt 200 ]; do
  ADMIN_URL=$(sed -n 's|^okdisk-native: admin site \(http://127\.0\.0\.1:[1-9][0-9]*\)/$|\1|p' "$W/srv.out" | head -n 1)
  [ -z "$ADMIN_URL" ] || break
  kill -0 "$SRV_PID" 2>/dev/null || die "daemon died: $(cat "$W/srv.err")"
  sleep 0.05
  i=$((i + 1))
done
[ -n "$ADMIN_URL" ] || die "daemon did not print admin URL"

python3 - "$W" "$STATE" "$ADMIN_URL" "$CLI" "$R2_ID" "$SEC_ID" <<'PY'
import concurrent.futures
import hashlib
import http.client
import json
import os
import re
import socket
import subprocess
import sys
import time
import urllib.parse

W, STATE, ADMIN_URL, CLI, R2_ID, SEC_ID = sys.argv[1:7]
ADMIN_PORT = int(ADMIN_URL.rsplit(":", 1)[1])

passed = 0
def ok(msg):
    global passed
    passed += 1
    print(f"ok {passed} - {msg}")

def free_port():
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    p = s.getsockname()[1]
    s.close()
    return p

def req(port, method, path, body=b"", headers=None):
    hdrs = {"Host": f"127.0.0.1:{port}"}
    if headers:
        hdrs.update(headers)
    if body or method in ("PUT", "POST"):
        hdrs.setdefault("Content-Length", str(len(body)))
    c = http.client.HTTPConnection("127.0.0.1", port, timeout=60)
    c.request(method, path, body=body, headers=hdrs)
    r = c.getresponse()
    data = r.read()
    res_hdrs = {k.lower(): v for k, v in r.getheaders()}
    c.close()
    return r.status, res_hdrs, data

def admin(method, path, payload):
    st, _, data = req(ADMIN_PORT, method, path, json.dumps(payload).encode(),
                      {"X-OKDisk-Admin": "1", "Content-Type": "application/json"})
    assert st == 200, f"admin {method} {path}: {st} {data!r}"
    return json.loads(data)

# Create a shared (pool) directory too
pool_resp = admin("POST", "/api/dirs", {"name": "shared", "mode": "shared"})
POOL_ID = pool_resp["id"]

# Enable writable share listener
PORT = free_port()
admin("PUT", "/api/share", {"enabled": True, "host": "127.0.0.1", "port": PORT, "writable": True})

API = {"X-OKDisk-API": "1"}
LIB = "abcdef0123456789abcdef0123456789"
IDQ = f"root=r2dir&library={LIB}&role=working"
MARK = json.dumps({"format": "okphotos-root", "version": 1, "library_id": LIB, "role": "working"}).encode()

def make_data(size, seed):
    out = bytearray(size)
    blk = bytes(((i * 73 + seed) & 0xff) for i in range(4096))
    for off in range(0, size, 4096):
        n = min(4096, size - off)
        out[off:off+n] = blk[:n]
        # Make each 64 KiB block distinct so wrong-offset reads are always caught
        if off % 65536 == 0 and n >= 8:
            out[off:off+8] = (off // 65536).to_bytes(8, "big")
    return bytes(out)

def sha256(b):
    return hashlib.sha256(b).hexdigest()

# Helper to locate replica object paths and range-v1 sidecars
status_json = json.loads(subprocess.check_output([CLI, "--state", STATE, "status"]))
CATALOG = status_json["catalog_id"]
S1 = os.path.join(W, "stores/s1")
S2 = os.path.join(W, "stores/s2")

def obj_path(store, digest):
    return os.path.join(store, "objects", digest[:2], digest)

def range_paths(digest):
    d = os.path.join(STATE, "range-v1", CATALOG, digest[:2])
    return os.path.join(d, digest + ".root"), os.path.join(d, digest + ".tree")

def corrupt_file(path, offset, xor_byte=0x55):
    mode = os.stat(path).st_mode
    os.chmod(path, 0o600)
    with open(path, "r+b") as f:
        f.seek(offset)
        b = f.read(1)
        f.seek(offset)
        f.write(bytes([b[0] ^ xor_byte]))
    os.chmod(path, mode & 0o777)

# ---- 1. Zero-stage PUT & boundary sizes (0B, 1B, 64KiB, 6*64KiB+137, 1MiB, >2MiB, 4MiB) ----
D0 = b""
D1 = b"Z"
D64K = make_data(65536, 3)
DMULTI = make_data(65536 * 6 + 137, 17)         # 393,353 bytes (> 256 KiB batch, unaligned tail)
D1M = make_data(1 << 20, 23)                    # exact 1 MiB streaming threshold
DBIG = make_data((2 << 20) + 131072 + 19, 29)   # 2,228,243 bytes (> OK_MAX_BYTES = 2 MiB)
D4M = make_data(4 << 20, 37)                    # 4 MiB (exceeds socket/pipe buffers for backpressure tests)

for name, payload in [("empty.bin", D0), ("one.bin", D1), ("exact64k.bin", D64K),
                      ("multi.bin", DMULTI), ("exact1m.bin", D1M), ("big.bin", DBIG), ("four.bin", D4M)]:
    st, _, _ = req(PORT, "PUT", f"/r2dir/{name}", payload, {"X-OC-Mtime": "1700000123"})
    assert st == 201, f"PUT {name}: {st}"
    st, h, data = req(PORT, "GET", f"/r2dir/{name}")
    assert st == 200 and data == payload, f"GET {name}: {st} len={len(data)}"
    assert h.get("etag") == f'"{sha256(payload)}"', f"ETag {name}: {h}"
    assert h.get("accept-ranges") == "bytes", f"Accept-Ranges {name}: {h}"
    assert "last-modified" in h, f"Last-Modified missing on {name}: {h}"
    st, h, hdata = req(PORT, "HEAD", f"/r2dir/{name}")
    assert st == 200 and hdata == b"" and h.get("content-length") == str(len(payload)), f"HEAD {name}: {st} {h}"
ok("WebDAV zero-stage PUT, GET (incl. >=1MiB ok_res_stream), HEAD, ETag and Last-Modified verified")

# Replace with X-OC-Mtime
st, _, _ = req(PORT, "PUT", "/r2dir/one.bin", b"Q", {"X-OC-Mtime": "1710000000"})
assert st == 204
st, h, data = req(PORT, "GET", "/r2dir/one.bin")
assert st == 200 and data == b"Q" and "2024" in h.get("last-modified", "")
D1 = b"Q"
ok("WebDAV PUT replace + X-OC-Mtime update verified")

# ---- 2. Exhaustive WebDAV Range & boundary cases (incl. Merkle block/batch edges & If-Range) ----
# 0-byte ranges -> 416
for r in ["bytes=0-0", "bytes=0-", "bytes=-1", "bytes=-0"]:
    st, _, _ = req(PORT, "GET", "/r2dir/empty.bin", headers={"Range": r})
    assert st == 416, f"empty Range {r}: got {st}"

# 1-byte ranges
st, h, data = req(PORT, "GET", "/r2dir/one.bin", headers={"Range": "bytes=0-0"})
assert st == 206 and data == b"Q" and h.get("content-range") == "bytes 0-0/1", f"1B range: {st} {h} {data!r}"
st, _, _ = req(PORT, "GET", "/r2dir/one.bin", headers={"Range": "bytes=1-1"})
assert st == 416

# Multi-block & >2MiB ranges across 64KiB and 256KiB boundaries
for name, payload in [("multi.bin", DMULTI), ("big.bin", DBIG)]:
    n = len(payload)
    cases = [
        ("bytes=0-0", 0, 1),
        (f"bytes={n-1}-{n-1}", n - 1, 1),
        ("bytes=65535-65536", 65535, 2),
        ("bytes=65536-131071", 65536, 65536),
        ("bytes=65500-327700", 65500, 327700 - 65500 + 1), # crosses 5 blocks & >256KiB batch!
        (f"bytes={n-137}-", n - 137, 137),
        ("bytes=-100", n - 100, 100),
        (f"bytes=-{n + 9999}", 0, n),
    ]
    for rhdr, start, length in cases:
        st, h, data = req(PORT, "GET", f"/r2dir/{name}", headers={"Range": rhdr})
        assert st == 206, f"{name} {rhdr}: status {st}"
        assert data == payload[start:start+length], f"{name} {rhdr}: byte mismatch (len={len(data)})"
        want_cr = f"bytes {start}-{start+length-1}/{n}"
        assert h.get("content-range") == want_cr, f"{name} {rhdr}: cr={h.get('content-range')} want={want_cr}"
        assert h.get("etag") == f'"{sha256(payload)}"'

    # Unsatisfiable / multi-range -> 416
    for bad_r in [f"bytes={n}-", "bytes=0-1,2-3", "bytes=-0"]:
        st, _, _ = req(PORT, "GET", f"/r2dir/{name}", headers={"Range": bad_r})
        assert st == 416, f"{name} bad range {bad_r}: {st}"

    # Leading whitespace on Range is trimmed by HTTP OWS -> valid 206 of exact verified slice
    st, _, data = req(PORT, "GET", f"/r2dir/{name}", headers={"Range": "   bytes=65536-131071"})
    assert st == 206 and data == payload[65536:131072], f"{name} OWS range: st={st} len={len(data)}"

    # If-Range (matching & stale), unknown unit, and >=128-byte Range MUST return full verified bytes, NEVER sparse zeros!
    long_range = "bytes=" + ("0" * 63) + "-" + ("0" * 61) + "10"
    for hdrs in [
        {"Range": "bytes=65536-131071", "If-Range": f'"{sha256(payload)}"'},
        {"Range": "bytes=65536-131071", "If-Range": '"stale"'},
        {"Range": "items=0-9"},
        {"Range": long_range},
    ]:
        st, _, data = req(PORT, "GET", f"/r2dir/{name}", headers=hdrs)
        assert st == 200 and data == payload, f"{name} fallback {hdrs}: st={st} match={data == payload}"

# Conditional 304 / 412
st, _, _ = req(PORT, "GET", "/r2dir/multi.bin", headers={"If-None-Match": f'"{sha256(DMULTI)}"'})
assert st == 304
st, _, _ = req(PORT, "GET", "/r2dir/multi.bin", headers={"If-Match": '"deadbeef"'})
assert st == 412
ok("WebDAV Range & boundary cases (block/batch edges, suffix, open-ended, 416, If-Range, 304/412)")

# ---- 3. Direct API init, put, stat, file (<=2MiB & >2MiB), hash, walk, batch ----
st, h, _ = req(PORT, "POST", "/_okdisk/v1/init?root=r2dir", MARK, API)
assert st == 204 and h.get("x-okdisk-api") == "1"

st, _, _ = req(PORT, "POST", f"/_okdisk/v1/mkdir?{IDQ}&path=sub/deep", b"", API)
assert st == 204
st, _, _ = req(PORT, "POST", f"/_okdisk/v1/put?{IDQ}&path=sub/deep/dmulti.bin", DMULTI, API)
assert st == 204
st, _, _ = req(PORT, "POST", f"/_okdisk/v1/put?{IDQ}&path=sub/deep/dbig.bin", DBIG, API)
assert st == 204
st, _, _ = req(PORT, "POST", f"/_okdisk/v1/put?{IDQ}&path=sub/empty.bin", b"", API)
assert st == 204

for p, payload in [("multi.bin", DMULTI), ("exact1m.bin", D1M), ("big.bin", DBIG), ("four.bin", D4M),
                   ("sub/deep/dmulti.bin", DMULTI), ("sub/deep/dbig.bin", DBIG), ("sub/empty.bin", b"")]:
    st, _, sd = req(PORT, "GET", f"/_okdisk/v1/stat?{IDQ}&path={urllib.parse.quote(p)}", headers=API)
    assert st == 200 and json.loads(sd)["size"] == len(payload)
    st, fh, fd = req(PORT, "GET", f"/_okdisk/v1/file?{IDQ}&path={urllib.parse.quote(p)}", headers=API)
    assert st == 200 and fd == payload and fh.get("x-content-sha256") == sha256(payload) and fh.get("x-okdisk-api") == "1"
    st, _, hd = req(PORT, "GET", f"/_okdisk/v1/hash?{IDQ}&path={urllib.parse.quote(p)}", headers=API)
    hj = json.loads(hd)
    assert st == 200 and hj["sha256"] == sha256(payload) and hj["size"] == len(payload)

# Direct walk across nested dirs
st, _, wd = req(PORT, "GET", f"/_okdisk/v1/walk?{IDQ}&path=sub", headers=API)
assert st == 200
wlines = [json.loads(line) for line in wd.decode().splitlines()]
assert wlines[-1] == {"done": True}
wpaths = {row["path"]: row["size"] for row in wlines[:-1]}
assert wpaths == {"sub/deep/dbig.bin": len(DBIG), "sub/deep/dmulti.bin": len(DMULTI), "sub/empty.bin": 0}, wpaths

# Direct batch: >2MiB payload (exercises non-fsync tmpfd multipart assembly!) + missing last + folder invalid
bbody = json.dumps({"paths": ["big.bin", "nope.bin", "sub", "multi.bin"]}).encode()
st, bh, bd = req(PORT, "POST", f"/_okdisk/v1/batch?{IDQ}", bbody, {**API, "Content-Type": "application/json"})
assert st == 200 and bh.get("x-okdisk-count") == "4"
assert sha256(DBIG).encode() in bd and sha256(DMULTI).encode() in bd
assert b"X-OKDisk-Error: invalid" in bd and bd.rstrip().endswith(b"--")
# Missing part must appear after non-missing parts
assert bd.index(b"X-OKDisk-Error: missing") > bd.index(sha256(DMULTI).encode())
ok("Direct API stat, file (<=2MiB & >2MiB), hash, walk and >2MiB batch verified")

# ---- 4. Merkle sidecar missing & corrupt fallbacks (root, internal node, mid-stream leaf, symlink) ----
MULTI_SHA = sha256(DMULTI)
rpath, tpath = range_paths(MULTI_SHA)
assert os.path.exists(rpath) and os.path.exists(tpath), "range-v1 sidecar not published on PUT"

# 4a. Missing sidecar -> fallback works AND lazily republishes sidecar
os.unlink(rpath)
os.unlink(tpath)
st, _, d = req(PORT, "GET", "/r2dir/multi.bin", headers={"Range": "bytes=196608-262143"})
assert st == 206 and d == DMULTI[196608:262144]
assert os.path.exists(rpath) and os.path.exists(tpath), "lazy range-v1 republish did not occur"
ok("Missing range-v1 sidecar falls back cleanly and lazily republishes")

# 4b. Corrupt .root anchor -> fallback works and repairs
corrupt_file(rpath, 0)
st, _, d = req(PORT, "GET", "/r2dir/multi.bin", headers={"Range": "bytes=65500-131100"})
assert st == 206 and d == DMULTI[65500:131101]
st, _, d = req(PORT, "GET", f"/_okdisk/v1/file?{IDQ}&path=multi.bin", headers=API)
assert st == 200 and d == DMULTI
ok("Corrupt range-v1 .root falls back cleanly and repairs")

# 4c. Corrupt .tree leaf at block 4 (block 0..3 stay valid -> triggers mid-stream Merkle fallback!)
# base = 8 for 7 blocks (393,353 B); node 1 is offset 0; leaves start at node base=8 -> offset 7*32; block 4 -> offset 11*32
corrupt_file(tpath, (7 + 4) * 32)
st, _, d = req(PORT, "GET", "/r2dir/multi.bin")
assert st == 200 and d == DMULTI, f"mid-stream corrupt tree full GET failed: {st}"
# Corrupt block 4 leaf again and test Range GET hitting block 4
corrupt_file(tpath, (7 + 4) * 32)
st, _, d = req(PORT, "GET", "/r2dir/multi.bin", headers={"Range": "bytes=262144-327679"})
assert st == 206 and d == DMULTI[262144:327680], f"corrupt tree range GET failed: {st}"
ok("Corrupt range-v1 .tree (mid-stream leaf) falls back cleanly and repairs")

# 4d. Truncated & symlinked .tree -> refused cleanly, fallback serves verified bytes
os.chmod(tpath, 0o600)
with open(tpath, "wb") as f:
    f.write(b"short")
st, _, d = req(PORT, "GET", "/r2dir/multi.bin", headers={"Range": "bytes=0-100"})
assert st == 206 and d == DMULTI[:101]
os.unlink(tpath)
os.symlink("/etc/hosts", tpath)
st, _, d = req(PORT, "GET", "/r2dir/multi.bin", headers={"Range": "bytes=0-100"})
assert st == 206 and d == DMULTI[:101]
ok("Truncated and symlinked range-v1 sidecars rejected; fallback verifies bytes")

# ---- 5. Replica failover & total corruption refusal (ZERO unverified bytes!) ----
# Corrupt replica 1 on block 0 AND block 4 -> replica 2 must seamlessly serve full GET, Range, file, hash, batch
corrupt_file(obj_path(S1, MULTI_SHA), 10)
corrupt_file(obj_path(S1, MULTI_SHA), 4 * 65536 + 10)

st, _, d = req(PORT, "GET", "/r2dir/multi.bin")
assert st == 200 and d == DMULTI, f"failover full GET: {st}"
st, _, d = req(PORT, "GET", "/r2dir/multi.bin", headers={"Range": "bytes=262144-327679"})
assert st == 206 and d == DMULTI[262144:327680], f"failover range GET: {st}"
st, _, d = req(PORT, "GET", f"/_okdisk/v1/file?{IDQ}&path=multi.bin", headers=API)
assert st == 200 and d == DMULTI, f"failover direct file: {st}"
st, _, hd = req(PORT, "GET", f"/_okdisk/v1/hash?{IDQ}&path=multi.bin", headers=API)
assert st == 200 and json.loads(hd)["sha256"] == MULTI_SHA, f"failover direct hash: {st}"
st, _, bd = req(PORT, "POST", f"/_okdisk/v1/batch?{IDQ}", json.dumps({"paths": ["multi.bin"]}).encode(),
                {**API, "Content-Type": "application/json"})
assert st == 200 and DMULTI in bd, f"failover direct batch: {st}"
ok("Single corrupt replica transparently fails over across WebDAV GET/Range and Direct file/hash/batch")

# Now corrupt replica 2 as well -> EVERY read MUST fail with ZERO unverified bytes leaked!
corrupt_file(obj_path(S2, MULTI_SHA), 4 * 65536 + 10)

st, _, d = req(PORT, "GET", "/r2dir/multi.bin")
assert st == 500 and d == b"", f"all-corrupt WebDAV GET: {st} len={len(d)}"
st, _, d = req(PORT, "GET", "/r2dir/multi.bin", headers={"Range": "bytes=262144-327679"})
assert st == 500 and d == b"", f"all-corrupt WebDAV Range: {st} len={len(d)}"
st, _, d = req(PORT, "GET", f"/_okdisk/v1/file?{IDQ}&path=multi.bin", headers=API)
assert st == 500 and json.loads(d) == {"error": "corrupt"}, f"all-corrupt direct file: {st} {d!r}"
st, _, d = req(PORT, "GET", f"/_okdisk/v1/hash?{IDQ}&path=multi.bin", headers=API)
assert st == 500 and json.loads(d) == {"error": "corrupt"}, f"all-corrupt direct hash: {st} {d!r}"
st, _, bd = req(PORT, "POST", f"/_okdisk/v1/batch?{IDQ}", json.dumps({"paths": ["multi.bin"]}).encode(),
                {**API, "Content-Type": "application/json"})
assert st == 200 and b"X-OKDisk-Error: corrupt" in bd and b"Content-Length: 0" in bd, f"all-corrupt batch: {st}"

# Corrupt .okphotos/root.json marker on both replicas -> direct API must return 503 offline
MARK_SHA = sha256(MARK)
corrupt_file(obj_path(S1, MARK_SHA), 2)
corrupt_file(obj_path(S2, MARK_SHA), 2)
st, _, d = req(PORT, "GET", f"/_okdisk/v1/stat?{IDQ}&path=one.bin", headers=API)
assert st == 503 and json.loads(d) == {"error": "offline"}, f"corrupt marker stat: {st} {d!r}"
st, _, d = req(PORT, "GET", f"/_okdisk/v1/file?{IDQ}&path=one.bin", headers=API)
assert st == 503 and json.loads(d) == {"error": "offline"}, f"corrupt marker file: {st} {d!r}"
corrupt_file(obj_path(S1, MARK_SHA), 2)
corrupt_file(obj_path(S2, MARK_SHA), 2)
st, _, d = req(PORT, "GET", f"/_okdisk/v1/stat?{IDQ}&path=one.bin", headers=API)
assert st == 200

# Restore both replicas so okdiskctl check passes later
corrupt_file(obj_path(S1, MULTI_SHA), 10)
corrupt_file(obj_path(S1, MULTI_SHA), 4 * 65536 + 10)
corrupt_file(obj_path(S2, MULTI_SHA), 4 * 65536 + 10)
st, _, d = req(PORT, "GET", "/r2dir/multi.bin")
assert st == 200 and d == DMULTI
ok("All replicas corrupt refuses with 500/corrupt and leaks zero unverified bytes across both protocols")

# ---- 6. Shared (pool) directory Range GET + >=1MiB streaming + Direct API reads ----
st, _, _ = req(PORT, "PUT", "/shared/pmulti.bin", DMULTI)
assert st == 201
st, _, _ = req(PORT, "PUT", "/shared/pbig.bin", DBIG)
assert st == 201
st, h, d = req(PORT, "GET", "/shared/pmulti.bin", headers={"Range": "bytes=65500-196650"})
assert st == 206 and d == DMULTI[65500:196651]
st, h, d = req(PORT, "GET", "/shared/pbig.bin")
assert st == 200 and d == DBIG and h.get("accept-ranges") == "bytes" and h.get("etag") == f'"{sha256(DBIG)}"'
st, _, _ = req(PORT, "POST", "/_okdisk/v1/init?root=shared", MARK, API)
assert st == 204
PIDQ = f"root=shared&library={LIB}&role=working"
st, fh, fd = req(PORT, "GET", f"/_okdisk/v1/file?{PIDQ}&path=pmulti.bin", headers=API)
assert st == 200 and fd == DMULTI and fh.get("x-content-sha256") == MULTI_SHA
st, fh, fd = req(PORT, "GET", f"/_okdisk/v1/file?{PIDQ}&path=pbig.bin", headers=API)
assert st == 200 and fd == DBIG and fh.get("x-content-sha256") == sha256(DBIG) and fh.get("x-okdisk-api") == "1"
st, _, hd = req(PORT, "GET", f"/_okdisk/v1/hash?{PIDQ}&path=pmulti.bin", headers=API)
assert st == 200 and json.loads(hd)["sha256"] == MULTI_SHA
ok("Shared (pool) directory Merkle Range GET, >=1MiB streaming and Direct API file/hash verified")

# ---- 6b. >=1MiB ok_res_stream: zero-staging concurrency, mid-stream failover/fail-closed,
#          missing-sidecar fallback, interrupted clients & concurrent producer cap ----
BIG_SHA = sha256(DBIG)
FOUR_SHA = sha256(D4M)

# 8 concurrent 4 MiB streaming GETs (32 MiB combined > 20 MiB --max-temp-bytes!) must all succeed
def stream_fetch(idx):
    if idx % 2 == 0:
        st, h, d = req(PORT, "GET", "/r2dir/four.bin")
        assert st == 200 and d == D4M and h.get("etag") == f'"{FOUR_SHA}"' and h.get("accept-ranges") == "bytes"
    else:
        st, h, d = req(PORT, "GET", f"/_okdisk/v1/file?{IDQ}&path=four.bin", headers=API)
        assert st == 200 and d == D4M and h.get("x-content-sha256") == FOUR_SHA and h.get("x-okdisk-api") == "1"

with concurrent.futures.ThreadPoolExecutor(max_workers=8) as ex:
    for fu in [ex.submit(stream_fetch, i) for i in range(8)]:
        fu.result()
ok("8 concurrent 4 MiB streaming GETs (32 MiB > 20 MiB --max-temp-bytes) succeed without staging")

# Missing sidecar on >=1MiB file -> falls back to staged SHA-NI and lazily republishes sidecar
brpath, btpath = range_paths(BIG_SHA)
assert os.path.exists(brpath) and os.path.exists(btpath)
os.unlink(brpath)
os.unlink(btpath)
st, h, d = req(PORT, "GET", "/r2dir/big.bin")
assert st == 200 and d == DBIG and h.get("accept-ranges") == "bytes"
assert os.path.exists(brpath) and os.path.exists(btpath), ">=1MiB fallback did not republish sidecar"
os.unlink(brpath)
os.unlink(btpath)
st, h, d = req(PORT, "GET", f"/_okdisk/v1/file?{IDQ}&path=big.bin", headers=API)
assert st == 200 and d == DBIG and h.get("x-content-sha256") == BIG_SHA
assert os.path.exists(brpath) and os.path.exists(btpath)
ok(">=1MiB missing sidecar falls back to staged verify and lazily republishes for both protocols")

# Pre-verified initial block (offset 16) corrupt on BOTH replicas -> 500 before any 200 body sent
corrupt_file(obj_path(S1, BIG_SHA), 16)
corrupt_file(obj_path(S2, BIG_SHA), 16)
st, _, d = req(PORT, "GET", "/r2dir/big.bin")
assert st == 500 and d == b"", f"initial-block corrupt WebDAV >=1MiB: {st} len={len(d)}"
st, _, d = req(PORT, "GET", f"/_okdisk/v1/file?{IDQ}&path=big.bin", headers=API)
assert st == 500 and json.loads(d) == {"error": "corrupt"}, f"initial-block corrupt direct >=1MiB: {st} {d!r}"
corrupt_file(obj_path(S1, BIG_SHA), 16)
corrupt_file(obj_path(S2, BIG_SHA), 16)

# Mid-stream failover (offset 768 KiB = block 12, well past initial 256 KiB batch): 1 replica bad -> 200 exact
MID_OFF = 12 * 65536 + 77
corrupt_file(obj_path(S1, BIG_SHA), MID_OFF)
st, _, d = req(PORT, "GET", "/r2dir/big.bin")
assert st == 200 and d == DBIG, f"mid-stream failover WebDAV >=1MiB: {st}"
st, _, d = req(PORT, "GET", f"/_okdisk/v1/file?{IDQ}&path=big.bin", headers=API)
assert st == 200 and d == DBIG, f"mid-stream failover direct >=1MiB: {st}"

# Mid-stream ALL replicas corrupt at block 12 -> MUST fail closed (short abort, ZERO unverified bytes!)
corrupt_file(obj_path(S2, BIG_SHA), MID_OFF)
def raw_read_all(path, extra_hdrs=None):
    s = socket.create_connection(("127.0.0.1", PORT), timeout=15)
    hdrs = f"GET {path} HTTP/1.1\r\nHost: 127.0.0.1:{PORT}\r\nConnection: close\r\n"
    if extra_hdrs:
        for k, v in extra_hdrs.items():
            hdrs += f"{k}: {v}\r\n"
    hdrs += "\r\n"
    s.sendall(hdrs.encode())
    chunks = []
    while True:
        try:
            b = s.recv(65536)
        except OSError:
            break
        if not b:
            break
        chunks.append(b)
    s.close()
    raw = b"".join(chunks)
    head, _, body = raw.partition(b"\r\n\r\n")
    status = int(head.split(b"\r\n", 1)[0].split()[1])
    return status, head, body

st, _, body = raw_read_all("/r2dir/big.bin")
assert st == 200 and len(body) < len(DBIG) and len(body) <= 12 * 65536 and body == DBIG[:len(body)], \
    f"mid-stream fail-closed WebDAV violated: st={st} got={len(body)}/{len(DBIG)}"
st, _, body = raw_read_all(f"/_okdisk/v1/file?{IDQ}&path=big.bin", API)
assert st == 200 and len(body) < len(DBIG) and len(body) <= 12 * 65536 and body == DBIG[:len(body)], \
    f"mid-stream fail-closed direct violated: st={st} got={len(body)}/{len(DBIG)}"
corrupt_file(obj_path(S1, BIG_SHA), MID_OFF)
corrupt_file(obj_path(S2, BIG_SHA), MID_OFF)

# Mid-stream corrupt .tree leaf at block 12 on >=1MiB stream -> MUST fail closed, zero unverified bytes
# DBIG = 2,228,243 B = 35 blocks -> base = 64 -> leaves start at (64 - 1) * 32; block 12 -> (63 + 12) * 32
corrupt_file(btpath, (63 + 12) * 32)
st, _, body = raw_read_all("/r2dir/big.bin")
assert st == 200 and len(body) < len(DBIG) and len(body) <= 12 * 65536 and body == DBIG[:len(body)], \
    f"mid-stream tree corrupt fail-closed violated: st={st} got={len(body)}/{len(DBIG)}"
corrupt_file(btpath, (63 + 12) * 32)
st, _, d = req(PORT, "GET", "/r2dir/big.bin")
assert st == 200 and d == DBIG
ok(">=1MiB pre-verify initial block, mid-stream replica failover and mid-stream fail-closed verified")

# Interrupted clients: 24 abrupt disconnects (> DAV_STREAM_MAX_PRODUCERS=16) across WebDAV & direct
def raw_open_partial(path, extra_hdrs=None, want_body=4096):
    s = socket.create_connection(("127.0.0.1", PORT), timeout=15)
    try:
        s.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 8192)
    except OSError:
        pass
    hdrs = f"GET {path} HTTP/1.1\r\nHost: 127.0.0.1:{PORT}\r\nConnection: close\r\n"
    if extra_hdrs:
        for k, v in extra_hdrs.items():
            hdrs += f"{k}: {v}\r\n"
    hdrs += "\r\n"
    s.sendall(hdrs.encode())
    buf = b""
    while b"\r\n\r\n" not in buf:
        b = s.recv(4096)
        if not b:
            break
        buf += b
    head, _, rest = buf.partition(b"\r\n\r\n")
    status = int(head.split(b"\r\n", 1)[0].split()[1])
    while len(rest) < want_body:
        b = s.recv(4096)
        if not b:
            break
        rest += b
    return s, status, rest

for i in range(24):
    if i % 2 == 0:
        s, st, rest = raw_open_partial("/r2dir/four.bin", want_body=4096)
    else:
        s, st, rest = raw_open_partial(f"/_okdisk/v1/file?{IDQ}&path=four.bin", API, want_body=4096)
    assert st == 200 and len(rest) >= 4096 and rest[:4096] == D4M[:4096], f"interrupted #{i}: st={st} len={len(rest)}"
    s.close()

# Verify full downloads immediately succeed after 24 interrupted clients (no leaked slots)
st, _, d = req(PORT, "GET", "/r2dir/four.bin")
assert st == 200 and d == D4M
st, _, d = req(PORT, "GET", f"/_okdisk/v1/file?{IDQ}&path=four.bin", headers=API)
assert st == 200 and d == D4M
ok("24 interrupted >=1MiB clients (WebDAV & Direct) cancel producers cleanly without leaking slots")

# Concurrent producer cap (16): hold 16 paused 4 MiB streams open -> 17th gets 503; small/HEAD/Range still work
held = []
try:
    for i in range(16):
        s, st, rest = raw_open_partial("/r2dir/four.bin", want_body=1)
        assert st == 200, f"cap holder #{i}: expected 200 got {st}"
        held.append(s)
    time.sleep(0.1)
    st, _, _ = req(PORT, "GET", "/r2dir/four.bin")
    assert st == 503, f"17th concurrent WebDAV stream expected 503 got {st}"
    st, _, d = req(PORT, "GET", f"/_okdisk/v1/file?{IDQ}&path=four.bin", headers=API)
    assert st == 503 and json.loads(d) == {"error": "offline"}, f"17th concurrent direct stream expected 503 offline got {st} {d!r}"
    # Small GET, HEAD and Range GET remain unaffected while all 16 stream slots are held
    st, _, d = req(PORT, "GET", "/r2dir/one.bin")
    assert st == 200 and d == D1
    st, h, _ = req(PORT, "HEAD", "/r2dir/four.bin")
    assert st == 200 and h.get("content-length") == str(len(D4M))
    st, _, d = req(PORT, "GET", "/r2dir/four.bin", headers={"Range": "bytes=0-1023"})
    assert st == 206 and d == D4M[:1024]
finally:
    for s in held:
        s.close()

# Wait briefly for cancelled producers to drain and verify slots are fully released
deadline = time.time() + 5.0
while True:
    st, _, d = req(PORT, "GET", "/r2dir/four.bin")
    if st == 200 and d == D4M:
        break
    assert time.time() < deadline, f"producer slots did not release after close: last st={st}"
    time.sleep(0.05)
ok("Concurrent producer cap (16) sheds 17th with 503, keeps HEAD/Range/small working, and recovers on cancel")

# ---- 7. Concurrent reads + writes snapshot consistency ----
V1 = make_data(131072, 41)
V2 = make_data(196608, 59)
S_V1, S_V2 = sha256(V1), sha256(V2)
st, _, _ = req(PORT, "PUT", "/r2dir/conc.bin", V1)
assert st == 201

errors = []
def reader_worker(idx):
    for k in range(15):
        if idx % 3 == 0:
            st, h, d = req(PORT, "GET", "/r2dir/conc.bin")
            if st != 200 or (d != V1 and d != V2) or h.get("etag") != f'"{sha256(d)}"':
                errors.append(f"dav get mismatch: st={st} len={len(d)} etag={h.get('etag')}")
        elif idx % 3 == 1:
            st, h, d = req(PORT, "GET", f"/_okdisk/v1/file?{IDQ}&path=conc.bin", headers=API)
            if st != 200 or (d != V1 and d != V2) or h.get("x-content-sha256") != sha256(d):
                errors.append(f"direct file mismatch: st={st} len={len(d)}")
        else:
            st, _, hd = req(PORT, "GET", f"/_okdisk/v1/hash?{IDQ}&path=conc.bin", headers=API)
            if st != 200 or json.loads(hd)["sha256"] not in (S_V1, S_V2):
                errors.append(f"direct hash mismatch: st={st} {hd!r}")

def writer_worker():
    for k in range(10):
        payload = V2 if (k % 2 == 0) else V1
        st, _, _ = req(PORT, "PUT", "/r2dir/conc.bin", payload)
        if st not in (201, 204):
            errors.append(f"writer put failed: {st}")

with concurrent.futures.ThreadPoolExecutor(max_workers=7) as ex:
    futs = [ex.submit(reader_worker, i) for i in range(6)]
    futs.append(ex.submit(writer_worker))
    for fu in futs:
        fu.result()
assert not errors, f"concurrency errors: {errors[:5]}"
ok("Concurrent WebDAV + Direct reads racing PUT writers always observe consistent snapshots")

# ---- 7b. DAV lock / If-header read concurrency & direct marker consistency (plain & pool) ----
LOCK_XML = (b'<?xml version="1.0" encoding="utf-8"?>'
            b'<D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope>'
            b'<D:locktype><D:write/></D:locktype><D:owner>test</D:owner></D:lockinfo>')
st, _, _ = req(PORT, "PUT", "/r2dir/lockrace.bin", b"lock-v1")
assert st == 201
st, lh, _ = req(PORT, "LOCK", "/r2dir/lockrace.bin", LOCK_XML,
                {"Content-Type": "application/xml", "Timeout": "Second-60"})
assert st == 200 and "lock-token" in lh
tok = lh["lock-token"].strip("<>")
st, _, d = req(PORT, "GET", "/r2dir/lockrace.bin", headers={"If": f"(<{tok}>)"})
assert st == 200 and d == b"lock-v1"
st, _, _ = req(PORT, "GET", "/r2dir/lockrace.bin",
               headers={"If": "(<opaquelocktoken:00000000-0000-0000-0000-000000000000>)"})
assert st == 412

lock_errs = []
def lock_churner():
    cur_tok = tok
    for k in range(12):
        st, _, _ = req(PORT, "UNLOCK", "/r2dir/lockrace.bin", headers={"Lock-Token": f"<{cur_tok}>"})
        if st != 204:
            lock_errs.append(f"unlock {k}: {st}")
            return
        body = b"lock-v2" if k % 2 == 0 else b"lock-v1"
        st, _, _ = req(PORT, "PUT", "/r2dir/lockrace.bin", body)
        if st not in (201, 204):
            lock_errs.append(f"put {k}: {st}")
            return
        st, lh2, _ = req(PORT, "LOCK", "/r2dir/lockrace.bin", LOCK_XML,
                         {"Content-Type": "application/xml", "Timeout": "Second-60"})
        if st != 200 or "lock-token" not in lh2:
            lock_errs.append(f"lock {k}: {st}")
            return
        cur_tok = lh2["lock-token"].strip("<>")
    req(PORT, "UNLOCK", "/r2dir/lockrace.bin", headers={"Lock-Token": f"<{cur_tok}>"})

def if_reader():
    for _ in range(25):
        st, _, d = req(PORT, "GET", "/r2dir/lockrace.bin",
                       headers={"If": f'(["{sha256(b"lock-v1")}"]) (["{sha256(b"lock-v2")}"])'})
        if st == 200:
            if d not in (b"lock-v1", b"lock-v2"):
                lock_errs.append(f"bad if-get data: {d!r}")
        elif st != 412:
            lock_errs.append(f"bad if-get status: {st}")
        st, _, _ = req(PORT, "PROPFIND", "/r2dir/lockrace.bin", b"",
                       {"Depth": "0", "If": f'(["{sha256(b"lock-v1")}"]) (["{sha256(b"lock-v2")}"])'})
        if st not in (207, 412):
            lock_errs.append(f"bad if-propfind status: {st}")

with concurrent.futures.ThreadPoolExecutor(max_workers=4) as ex:
    futs = [ex.submit(lock_churner)] + [ex.submit(if_reader) for _ in range(3)]
    for fu in futs:
        fu.result()
assert not lock_errs, f"DAV lock/If concurrency errors: {lock_errs[:5]}"

# Direct API marker consistency under concurrent marker delete/recreate (plain & pool)
mark_errs = []
for root_name, qstr, target_file in [("r2dir", IDQ, "one.bin"), ("shared", PIDQ, "pmulti.bin")]:
    expected_payload = D1 if root_name == "r2dir" else DMULTI
    def marker_flapper(rname=root_name):
        for _ in range(8):
            req(PORT, "DELETE", f"/{rname}/.okphotos/root.json")
            st, _, _ = req(PORT, "PUT", f"/{rname}/.okphotos/root.json", MARK)
            if st not in (201, 204):
                mark_errs.append(f"{rname} restore marker: {st}")
                return
    def direct_marker_reader(q=qstr, tf=target_file, want=expected_payload, rname=root_name):
        for _ in range(20):
            st, fh, d = req(PORT, "GET", f"/_okdisk/v1/file?{q}&path={tf}", headers=API)
            if st == 200:
                if d != want or fh.get("x-content-sha256") != sha256(want):
                    mark_errs.append(f"{rname} direct file mismatch")
            elif st == 503:
                if json.loads(d) != {"error": "offline"}:
                    mark_errs.append(f"{rname} direct 503 body: {d!r}")
            else:
                mark_errs.append(f"{rname} direct file unexpected status: {st} {d!r}")
            st, _, sd = req(PORT, "GET", f"/_okdisk/v1/stat?{q}&path=definitely-missing.bin", headers=API)
            if st not in (404, 503):
                mark_errs.append(f"{rname} direct stat unexpected: {st} {sd!r}")
    with concurrent.futures.ThreadPoolExecutor(max_workers=4) as ex:
        futs = [ex.submit(marker_flapper)] + [ex.submit(direct_marker_reader) for _ in range(3)]
        for fu in futs:
            fu.result()
assert not mark_errs, f"direct marker concurrency errors: {mark_errs[:5]}"
ok("DAV lock/If-header concurrency and plain/pool direct marker consistency verified")

# ---- 8. Per-directory ACL enforcement with optimized lazy-read path ----
admin("PUT", "/api/share", {
    "enabled": True, "host": "127.0.0.1", "port": PORT, "writable": True,
    "acl": [
        {"client": "127.0.0.1", "dir": R2_ID, "access": "ro"},
        {"client": "127.0.0.1", "dir": SEC_ID, "access": "none"},
    ],
})
st, _, _ = req(PORT, "GET", "/r2dir/multi.bin")
assert st == 200, f"ACL ro GET: {st}"
st, _, d = req(PORT, "GET", "/r2dir/four.bin")
assert st == 200 and d == D4M, f"ACL ro >=1MiB streaming GET: {st}"
st, _, _ = req(PORT, "GET", "/r2dir/multi.bin",
               headers={"If": f'<http://127.0.0.1:{PORT}/secret/x> (["{sha256(b"x")}"])'})
assert st == 403, f"ACL tagged If probing denied dir expected 403 got {st}"
st, _, _ = req(PORT, "PUT", "/r2dir/denied.bin", b"x")
assert st == 403, f"ACL ro PUT: {st}"
st, _, _ = req(PORT, "GET", "/secret/")
assert st == 403, f"ACL none GET: {st}"
st, _, _ = req(PORT, "GET", f"/_okdisk/v1/stat?root=secret", headers=API)
assert st == 403, f"ACL none direct stat: {st}"
st, _, _ = req(PORT, "POST", f"/_okdisk/v1/put?{IDQ}&path=denied.bin", b"x", API)
assert st == 403, f"ACL ro direct put: {st}"
ok("Per-directory ACL enforced on both WebDAV and Direct API")

# ---- 9. Staging cleanup & okdiskctl check ----
left_tmp = [os.path.join(dp, fn) for dp, _, fns in os.walk(os.path.join(W, "tmp")) for fn in fns]
left_svc = [os.path.join(dp, fn) for dp, _, fns in os.walk(os.path.join(W, "service/tmp"))
            for fn in fns if fn != ".okdisk-native-run"]
assert not left_tmp and not left_svc, f"leftover staging files: tmp={left_tmp} svc={left_svc}"
chk = json.loads(subprocess.check_output([CLI, "--state", STATE, "check"]))
assert chk.get("ok") is True and not chk.get("issues"), f"okdiskctl check failed: {chk}"
ok("Zero leftover staging files and okdiskctl check clean")

print(f"dav_streaming.sh: passed ({passed} checks)")
PY

kill -INT "$SRV_PID"
wait "$SRV_PID" || true
SRV_PID=
left_after=$(find "$SVC/tmp" "$W/tmp" -type f 2>/dev/null || true)
[ -z "$left_after" ] || die "leftover temp files after shutdown: $left_after"
if grep -Eq 'Sanitizer|runtime error' "$W/srv.err"; then
  die "sanitizer report: $(head -c 2000 "$W/srv.err")"
fi

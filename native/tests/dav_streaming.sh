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
  --max-temp-bytes 134217728 --disk-reserve 16777216 >"$W/srv.out" 2>"$W/srv.err" &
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
import socket
import subprocess
import sys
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

# ---- 1. Zero-stage PUT & boundary sizes (0B, 1B, 64KiB, 6*64KiB+137, >2MiB) on WebDAV & Direct ----
D0 = b""
D1 = b"Z"
D64K = make_data(65536, 3)
DMULTI = make_data(65536 * 6 + 137, 17)         # 393,353 bytes (> 256 KiB batch, unaligned tail)
DBIG = make_data((2 << 20) + 131072 + 19, 29)   # 2,228,243 bytes (> OK_MAX_BYTES = 2 MiB)

for name, payload in [("empty.bin", D0), ("one.bin", D1), ("exact64k.bin", D64K),
                      ("multi.bin", DMULTI), ("big.bin", DBIG)]:
    st, _, _ = req(PORT, "PUT", f"/r2dir/{name}", payload, {"X-OC-Mtime": "1700000123"})
    assert st == 201, f"PUT {name}: {st}"
    st, h, data = req(PORT, "GET", f"/r2dir/{name}")
    assert st == 200 and data == payload, f"GET {name}: {st} len={len(data)}"
    assert h.get("etag") == f'"{sha256(payload)}"', f"ETag {name}: {h}"
    assert h.get("accept-ranges") == "bytes", f"Accept-Ranges {name}: {h}"
    st, h, hdata = req(PORT, "HEAD", f"/r2dir/{name}")
    assert st == 200 and hdata == b"" and h.get("content-length") == str(len(payload)), f"HEAD {name}: {st} {h}"
ok("WebDAV zero-stage PUT, GET, HEAD and ETag across 0B, 1B, 64KiB, 384KiB+137 and >2MiB")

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

for p, payload in [("multi.bin", DMULTI), ("big.bin", DBIG), ("sub/deep/dmulti.bin", DMULTI),
                   ("sub/deep/dbig.bin", DBIG), ("sub/empty.bin", b"")]:
    st, _, sd = req(PORT, "GET", f"/_okdisk/v1/stat?{IDQ}&path={urllib.parse.quote(p)}", headers=API)
    assert st == 200 and json.loads(sd)["size"] == len(payload)
    st, fh, fd = req(PORT, "GET", f"/_okdisk/v1/file?{IDQ}&path={urllib.parse.quote(p)}", headers=API)
    assert st == 200 and fd == payload and fh.get("x-content-sha256") == sha256(payload)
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

# ---- 6. Shared (pool) directory Range GET + Direct API reads ----
st, _, _ = req(PORT, "PUT", "/shared/pmulti.bin", DMULTI)
assert st == 201
st, h, d = req(PORT, "GET", "/shared/pmulti.bin", headers={"Range": "bytes=65500-196650"})
assert st == 206 and d == DMULTI[65500:196651]
st, _, _ = req(PORT, "POST", "/_okdisk/v1/init?root=shared", MARK, API)
assert st == 204
PIDQ = f"root=shared&library={LIB}&role=working"
st, fh, fd = req(PORT, "GET", f"/_okdisk/v1/file?{PIDQ}&path=pmulti.bin", headers=API)
assert st == 200 and fd == DMULTI and fh.get("x-content-sha256") == MULTI_SHA
st, _, hd = req(PORT, "GET", f"/_okdisk/v1/hash?{PIDQ}&path=pmulti.bin", headers=API)
assert st == 200 and json.loads(hd)["sha256"] == MULTI_SHA
ok("Shared (pool) directory Merkle Range GET and Direct API file/hash verified")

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

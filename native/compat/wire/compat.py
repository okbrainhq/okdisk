#!/usr/bin/env python3
"""Differential wire compatibility suite: production Go okdiskd vs build/okdisk-native.

Both services run on fresh, independent pilot fixtures under build/compat-wire/run.*/ with a
disposable HOME, bound to 127.0.0.1 only. Every case is sent to both (Go first, then native, in
lockstep, so both stores evolve the same way) and the replies are compared: status, error code,
payload (JSON, WebDAV XML, NDJSON, multipart, raw bytes) and contract headers, after the
normalisations listed in NORMALISERS. Any mismatch is reported (grouped, prioritised) and makes
the run fail; nothing is skipped silently. See README.md next to this file.

Python standard library only. Run with: python3 -I native/compat/wire/compat.py [--help]
"""
import argparse
import hashlib
import http.client
import json
import os
import re
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time
import urllib.parse
import xml.etree.ElementTree as ET

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.abspath(os.path.join(HERE, "..", "..", ".."))
FORMAT = "okdisk-compat-wire/1"

# ---------------------------------------------------------------------------------------------
# Route catalog of the production Go service (linux/server, linux/dav), by family.
# Each case names the route it exercises; coverage is computed from these ids. `scan_go_routes`
# re-reads the Go sources and reports literals that are not in this catalog (route drift).
# ---------------------------------------------------------------------------------------------
ROUTES = {
    # admin site (okdiskd --admin-port; native: same port)
    "admin.static": ("admin", "GET", "/ /static/{app.js,browser.js,app.css,jetbrains-mono.woff2}"),
    "admin.guard": ("admin", "*", "Host/Origin/Sec-Fetch-Site/admin header/OPTIONS/framing guards"),
    "admin.notfound": ("admin", "*", "unknown paths (404)"),
    "api.status": ("admin", "GET", "/api/status"),
    "api.insights": ("admin", "GET", "/api/insights"),
    "api.stores": ("admin", "POST", "/api/stores"),
    "api.stores.remove": ("admin", "POST", "/api/stores/remove"),
    "api.dirs": ("admin", "POST", "/api/dirs"),
    "api.check": ("admin", "POST", "/api/check"),
    "api.repair": ("admin", "POST", "/api/repair"),
    "api.rebalance": ("admin", "POST", "/api/rebalance"),
    "api.cleanup.plan": ("admin", "POST", "/api/cleanup/plan"),
    "api.cleanup.apply": ("admin", "POST", "/api/cleanup/apply"),
    "api.recovery.rebuild": ("admin", "POST", "/api/recovery/rebuild"),
    "api.recovery.candidates": ("admin", "GET", "/api/recovery/candidates"),
    "api.recovery.promote": ("admin", "POST", "/api/recovery/promote"),
    "api.recovery.discard": ("admin", "POST", "/api/recovery/discard"),
    "api.jobs": ("admin", "GET", "/api/jobs"),
    "api.jobs.id": ("admin", "GET", "/api/jobs/<id>"),
    "api.jobs.cancel": ("admin", "POST", "/api/jobs/<id>/cancel"),
    "api.listener": ("admin", "GET PUT", "/api/listener"),
    "api.share": ("admin", "GET PUT", "/api/share"),
    "api.pools": ("pools", "GET", "/api/pools"),
    "api.pools.ops": ("pools", "GET", "/api/pools/ops"),
    "api.pools.check": ("pools", "GET", "/api/pools/check"),
    "api.pools.id": ("pools", "GET", "/api/pools/<id>"),
    "api.pools.rename": ("pools", "POST", "/api/pools/<id>/rename"),
    "api.pools.delete": ("pools", "POST", "/api/pools/<id>/delete"),
    "api.pools.restore": ("pools", "POST", "/api/pools/<id>/restore"),
    "api.pools.purge": ("pools", "POST", "/api/pools/<id>/purge"),
    "api.pools.members": ("pools", "POST", "/api/pools/<id>/members"),
    "api.pools.forget": ("pools", "POST", "/api/pools/<id>/forget"),
    "api.pools.drain": ("pools", "GET POST", "/api/pools/<id>/drain[/cancel]"),
    "api.pools.lostfiles": ("pools", "GET", "/api/pools/lost-files[/...] /api/pools/<id>/lost-files"),
    "admin.bin": ("admin", "GET", "/admin/bin"),
    "admin.bin.browse": ("admin", "GET", "/admin/bin/<id>/browse"),
    "admin.bin.restore": ("admin", "POST", "/admin/bin/restore"),
    "admin.bin.purge": ("admin", "POST", "/admin/bin/purge"),
    "admin.bin.empty": ("admin", "POST", "/admin/bin/empty"),
    "admin.files": ("admin", "*", "/admin/files/v1/... (admin mirror of the user API)"),
    # user API (Go: user listener on 127.0.0.1; native: same port as admin)
    "v1.guard": ("files", "*", "user listener Host/Origin/Sec-Fetch-Site/OPTIONS/framing"),
    "v1.health": ("files", "GET", "/v1/health"),
    "v1.dirs": ("files", "GET POST", "/v1/dirs"),
    "v1.dir": ("files", "PATCH DELETE", "/v1/dirs/<dir>"),
    "v1.browse": ("files", "GET", "/v1/dirs/<dir>/browse"),
    "v1.capacity": ("files", "GET", "/v1/dirs/<dir>/capacity"),
    "v1.folders": ("files", "POST PATCH DELETE", "/v1/dirs/<dir>/folders"),
    "v1.list": ("files", "GET", "/v1/dirs/<dir>/files"),
    "v1.file": ("files", "GET HEAD PUT PATCH DELETE", "/v1/dirs/<dir>/files/<path>"),
    "v1.move": ("files", "POST", "/v1/dirs/<dir>/move"),
    "v1.transfer": ("files", "POST", "/v1/dirs/<dir>/transfer"),
    "v1.rmdir": ("files", "POST", "/v1/dirs/<dir>/rmdir"),
    "v1.attrs": ("files", "POST", "/v1/dirs/<dir>/attrs"),
    "v1.pool": ("pools", "*", "/v1/dirs with mode shared and /v1/dirs/<pool>/..."),
    # WebDAV share (Go: share listener /<dir>/<path>; native: /dav/<dir>/<path>)
    "dav.options": ("dav", "OPTIONS", "/<dir>/<path>"),
    "dav.propfind": ("dav", "PROPFIND", "/ and /<dir>/<path>"),
    "dav.proppatch": ("dav", "PROPPATCH", "/<dir>/<path>"),
    "dav.get": ("dav", "GET HEAD", "/<dir>/<path>"),
    "dav.put": ("dav", "PUT", "/<dir>/<path>"),
    "dav.mkcol": ("dav", "MKCOL", "/<dir>/<path>"),
    "dav.delete": ("dav", "DELETE", "/<dir>/<path>"),
    "dav.move": ("dav", "MOVE", "/<dir>/<path>"),
    "dav.copy": ("dav", "COPY", "/<dir>/<path>"),
    "dav.lock": ("dav", "LOCK UNLOCK", "/<dir>/<path>"),
    "dav.guard": ("dav", "*", "share Host/Origin/Sec-Fetch-Site/method guards"),
    # OKPhotos direct API on the share (X-OKDisk-API: 1, marker .okphotos/root.json)
    "direct.stat": ("direct", "GET", "/_okdisk/v1/stat"),
    "direct.file": ("direct", "GET", "/_okdisk/v1/file"),
    "direct.hash": ("direct", "GET", "/_okdisk/v1/hash"),
    "direct.walk": ("direct", "GET", "/_okdisk/v1/walk"),
    "direct.batch": ("direct", "POST", "/_okdisk/v1/batch"),
    "direct.init": ("direct", "POST", "/_okdisk/v1/init"),
    "direct.mkdir": ("direct", "POST", "/_okdisk/v1/mkdir"),
    "direct.put": ("direct", "POST", "/_okdisk/v1/put"),
    "direct.replace": ("direct", "POST", "/_okdisk/v1/replace"),
    "direct.rename": ("direct", "POST", "/_okdisk/v1/rename"),
    "direct.remove": ("direct", "POST", "/_okdisk/v1/remove"),
    "direct.rmdir": ("direct", "POST", "/_okdisk/v1/rmdir"),
    "direct.guard": ("direct", "*", "opt-in header, unknown op, wrong method, identity"),
}

# Native-only routes (no Go counterpart; listed for the catalog, not compared).
NATIVE_ONLY = ["GET /api/events", "GET /api/okcore/jobs[/N]", "POST /api/okcore/jobs/N/cancel",
               "GET /api/okcore/events"]

NORMALISERS = [
    "JSON objects compared by key (key order ignored); arrays compared in order, an order-only "
    "difference is reported as info",
    "fixture root path -> <ROOT>; each side's ports -> <PORT>; ino/dev numbers -> <ino>; "
    "nanosecond fields -> <ns>; txid values (per-commit random ids) -> <txid>",
    "32-hex ids -> stable aliases (dir:<name>, store:<basename>, pool:<name>, catalog, else id#N "
    "in order of first appearance per JSON key, arrays visited in id-masked order; 16-hex job ids "
    "likewise; pool member directories are not named); 64-hex digests kept",
    "time-like keys (…_at, time, mtime, modified, started, finished, created, updated, deleted…) "
    "with a Unix time or ISO/HTTP date -> <time>; any other number that is a Unix time in s or ms "
    "(1.5e9..2.5e9, 1.5e12..2.5e12) -> <time>; elapsed/duration keys -> <dur>",
    "filesystem free/available/total byte counters of the scratch filesystem -> <fsbytes>",
    "DAV: native /dav prefix stripped from hrefs and Location/Destination-like values; "
    "getlastmodified/creationdate values -> <time>",
    "multipart boundary -> <boundary>; batch parts compared by X-OKDisk-Index; lock tokens and "
    "other UUIDs -> <uuid>; recovery candidate names -> cand-<time>-<rand>.db",
    "shared directories (v1.pool, api.pools routes): member seq/dir and generation -> <placement> "
    "(rendezvous hash over random member ids), also the seq in member names; layout/members lists "
    "compared as multisets; a ~<8 hex> name suffix -> ~<id8>",
    "cleanup-plan items (store records with random ids) -> sorted 'kind store path' strings, record "
    "ids masked, sizes dropped",
    "headers ignored: Date, Connection, Keep-Alive, Transfer-Encoding, Content-Length (except "
    "on HEAD and raw-byte bodies)",
]

IGNORED_HEADERS = {"date", "connection", "keep-alive", "transfer-encoding", "content-length"}

HEX32 = re.compile(r"(?<![0-9A-Za-z])(?:[0-9a-f]{32}|[0-9a-f]{16})(?![0-9A-Za-z])")
TIME_KEY = re.compile(r"(^|_)(at|time|mtime|ts|date|started|finished|created|updated|modified|"
                      r"deleted|since|when|last_seen|timestamp)$|^(started|finished|created|"
                      r"updated|modified|deleted)")
DUR_KEY = re.compile(r"(^|_)(elapsed|duration|took|ms|seconds|secs)$")
FS_KEY = re.compile(r"(free|avail|available|fs_size|fs_total|total_bytes|total_files|"
                    r"capacity_bytes|disk_bytes|reserve|^used_bytes$)")
CAND = re.compile(r"cand-\d{8}T\d{6}Z-[0-9a-f]{8}\.db")
UUID = re.compile(r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}")
# Inside a shared directory the member that takes a file is chosen by rendezvous hashing over the
# random member directory ids, so which member (seq/dir) and its generation counter differ from run
# to run and between the two services; they are masked, and per-member lists compared as multisets.
PLACEMENT_KEYS = {"seq", "generation", "member", "member_seq"}


def mask_placement(v, key=""):
    if isinstance(v, dict):
        return {k: ("<placement>" if k in PLACEMENT_KEYS or (k == "dir" and key in ("members", "layout"))
                    else mask_placement(x, k)) for k, x in v.items()}
    if isinstance(v, list):
        out = [mask_placement(x, key) for x in v]
        if key in ("layout", "members"):
            out.sort(key=lambda x: json.dumps(x, sort_keys=True))
        return out
    if isinstance(v, str):
        return re.sub(r"(\.okdisk-pool/[^/]+/)\d+/", r"\1<seq>/", v)
    return v


# Per-commit random ids: compared for presence and shape only (one extra commit on one side would
# otherwise shift every later ordinal alias).
MASKED_KEYS = {"txid"}
ISO = re.compile(r"^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d")
HTTPDATE = re.compile(r"^[A-Z][a-z]{2}, \d\d [A-Z][a-z]{2} \d{4} \d\d:\d\d:\d\d GMT$")

MARKER_LIB = "0123456789abcdef0123456789abcd01"
PREV_LIB = "0123456789abcdef0123456789abcd02"


def free_port():
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    p = s.getsockname()[1]
    s.close()
    return p


def sha256_file(p):
    h = hashlib.sha256()
    with open(p, "rb") as f:
        for b in iter(lambda: f.read(1 << 20), b""):
            h.update(b)
    return h.hexdigest()


# ---------------------------------------------------------------------------------------------
# One service under test
# ---------------------------------------------------------------------------------------------
class Resp:
    def __init__(self, status, headers, body, error=None):
        self.status = status
        self.headers = headers  # list of (name, value)
        self.body = body
        self.error = error
        self.json = None
        ct = self.header("content-type") or ""
        if "json" in ct and "ndjson" not in ct and body:
            try:
                self.json = json.loads(body)
            except ValueError:
                pass

    def header(self, name):
        for k, v in self.headers:
            if k.lower() == name:
                return v
        return None


class Side:
    def __init__(self, name, run, cli, env):
        self.name = name
        self.root = os.path.join(run, name, "root")
        self.cli = cli
        self.env = env
        self.proc = None
        self.ports = {}
        self.alias = {}
        self.counters = {}
        self.vars = {}
        self.log = os.path.join(run, name, "daemon.log")

    # -- request plumbing ---------------------------------------------------------------------
    def port_for(self, family):
        return self.ports[family]

    def target(self, family, path):
        if self.name == "native" and family == "dav":
            return "/dav" + path
        return path

    def url(self, family, path):
        return "http://127.0.0.1:%d%s" % (self.port_for(family), self.target(family, path))

    def request(self, family, method, path, headers=None, body=None, stream=False, host=None):
        port = self.port_for(family)
        conn = http.client.HTTPConnection("127.0.0.1", port, timeout=90)
        try:
            conn.putrequest(method, self.target(family, path), skip_host=True,
                            skip_accept_encoding=True)
            hdrs = list(headers or [])
            if not any(k.lower() == "host" for k, _ in hdrs):
                hdrs.insert(0, ("Host", host or "127.0.0.1:%d" % port))
            hdrs = [(k, v.replace("{port}", str(port))) for k, v in hdrs]
            if body is not None and not any(k.lower() in ("content-length", "transfer-encoding")
                                             for k, _ in hdrs):
                hdrs.append(("Content-Length", str(len(body))))
            for k, v in hdrs:
                conn.putheader(k, v)
            conn.endheaders()
            if body:
                conn.send(body)
            r = conn.getresponse()
            data = b"" if method == "HEAD" else r.read()
            return Resp(r.status, r.getheaders(), data)
        except (OSError, http.client.HTTPException) as e:
            return Resp(0, [], b"", error="%s: %s" % (type(e).__name__, e))
        finally:
            conn.close()

    def admin(self, method, path, obj=None):
        body = None if obj is None else json.dumps(obj).encode()
        h = [("X-OKDisk-Admin", "1")]
        if body is not None:
            h.append(("Content-Type", "application/json"))
        return self.request("admin", method, path, h, body)

    # -- aliasing -----------------------------------------------------------------------------
    def label_id(self, hexid, label):
        old = self.alias.get(hexid, "id#")
        if old.startswith("id#") or (label.startswith("pool:") and old.startswith("dir:")):
            self.alias[hexid] = label

    def seed(self):
        """Name-based aliases from the admin status, pools and bin (not a compared request)."""
        r = self.admin("GET", "/api/status")
        core = (r.json or {}).get("core") or {}
        if core.get("catalog_id"):
            self.label_id(core["catalog_id"], "catalog")
        for s in core.get("stores") or []:
            if s.get("id") and s.get("path"):
                self.label_id(s["id"], "store:" + os.path.basename(s["path"]))
        for d in core.get("dirs") or []:
            if d.get("id") and d.get("name") is not None and not d["name"].startswith(".okdisk-pool/"):
                self.label_id(d["id"], "dir:" + d["name"])
        r = self.admin("GET", "/api/pools")
        for p in (r.json or {}).get("pools") or []:
            if isinstance(p, dict) and p.get("id") and p.get("name") is not None:
                self.label_id(p["id"], "pool:" + p["name"])

    def name_id(self, kind, name):
        for k, v in self.alias.items():
            if v == kind + ":" + name:
                return k
        self.seed()
        for k, v in self.alias.items():
            if v == kind + ":" + name:
                return k
        raise KeyError("%s: no %s named %s" % (self.name, kind, name))

    def expand(self, s):
        if not isinstance(s, str):
            return s

        def rep(m):
            kind, _, arg = m.group(1).partition(":")
            if kind in ("dir", "store", "pool"):
                return self.name_id(kind, arg)
            if kind == "var":
                return self.vars.get(arg, "00000000000000000000000000000000")
            if kind == "root":
                return self.root
            if kind == "url":
                fam, _, p = arg.partition(":")
                return self.url(fam, p)
            raise KeyError(m.group(0))
        return re.sub(r"\{((?:dir|store|pool|var|root|url)(?::[^{}]*)?)\}", rep, s)

    def assign_ids(self, v, key="id"):
        if isinstance(v, dict):
            for k in sorted(v):
                self.assign_ids(v[k], k)
        elif isinstance(v, list):
            for item in sorted(v, key=lambda x: HEX32.sub("<id>", json.dumps(x, sort_keys=True))):
                self.assign_ids(item, key)
        elif isinstance(v, str):
            for m in HEX32.findall(v):
                if m not in self.alias:
                    ns = re.sub(r"[^a-z_]", "", key.lower()) or "id"
                    if len(m) == 16:
                        ns += "16"
                    self.counters[ns] = self.counters.get(ns, 0) + 1
                    self.alias[m] = "id#%s%d" % ("" if ns == "id" else ns + "#", self.counters[ns])

    def norm_str(self, s):
        s = s.replace(self.root, "<ROOT>")
        for p in set(self.ports.values()):
            s = re.sub(r"(127\.0\.0\.1|localhost):%d\b" % p, r"\1:<PORT>", s)
        if self.name == "native":
            s = re.sub(r"(:<PORT>|^)/dav(/|$)", r"\1\2", s)
        s = CAND.sub("cand-<time>-<rand>.db", s)
        s = re.sub(r"~[0-9a-f]{8}\b", "~<id8>", s)
        s = UUID.sub("<uuid>", s)
        return HEX32.sub(lambda m: "<" + self.alias.get(m.group(0), "?") + ">", s)

    def norm(self, v, key=""):
        if key == "items" and isinstance(v, list) and v and all(
                isinstance(x, dict) and {"kind", "path", "size", "store"} <= set(x) for x in v):
            # Cleanup-plan items: store records of this fixture (random record ids, sizes that vary
            # with them): compared as a sorted multiset of kind + store + path with ids masked.
            return sorted("%s %s %s" % (x["kind"], self.norm_str(x["store"]),
                                         re.sub(r"<id#[^>]*>", "<rec>", self.norm_str(x["path"])))
                          for x in v)
        if isinstance(v, dict):
            return {k: self.norm(x, k) for k, x in v.items()}
        if isinstance(v, list):
            return [self.norm(x, key) for x in v]
        if isinstance(v, bool) or v is None:
            return v
        lk = key.lower()
        if isinstance(v, (int, float)):
            if lk == "port" and v in self.ports.values():
                return "<PORT>"
            if (TIME_KEY.search(lk) and v > 1e9) or (not FS_KEY.search(lk) and (
                    1.5e9 < v < 2.5e9 or 1.5e12 < v < 2.5e12)):
                return "<time>"
            if DUR_KEY.search(lk) and not TIME_KEY.search(lk):
                return "<dur>"
            if FS_KEY.search(lk) and v > 1000000:
                return "<fsbytes>"
            if lk in ("ino", "inode", "dev", "st_ino", "st_dev"):
                return "<ino>"
            if lk in ("nanoseconds", "nanos", "nsec", "ns"):
                return "<ns>"
            return v
        if isinstance(v, str):
            if TIME_KEY.search(lk) and (ISO.match(v) or HTTPDATE.match(v)):
                return "<time>"
            if lk in MASKED_KEYS and HEX32.fullmatch(v):
                return "<%s>" % lk
            return self.norm_str(v)
        return v


# ---------------------------------------------------------------------------------------------
# Body canonicalisation
# ---------------------------------------------------------------------------------------------
def xml_canon(side, body):
    try:
        root = ET.fromstring(body)
    except ET.ParseError as e:
        return {"_xml_error": str(e).split(":")[0]}

    def local(t):
        return t.split("}", 1)[-1]

    def elem(e):
        kids = [elem(c) for c in e]
        txt = (e.text or "").strip()
        name = local(e.tag)
        if name in ("getlastmodified", "creationdate") and txt:
            txt = "<time>"
        if kids:
            return {name: sorted(kids, key=lambda k: json.dumps(k, sort_keys=True))}
        return {name: side.norm_str(txt)} if txt else name

    if local(root.tag) != "multistatus":
        return {"_root": elem(root)}
    out = {}
    order = []
    for resp in root:
        if local(resp.tag) != "response":
            out.setdefault("_other", []).append(elem(resp))
            continue
        href = None
        entry = {}
        for c in resp:
            n = local(c.tag)
            if n == "href":
                href = urllib.parse.unquote(side.norm_str((c.text or "").strip()))
            elif n == "propstat":
                st = None
                props = {}
                for pc in c:
                    if local(pc.tag) == "status":
                        st = (pc.text or "").strip()
                    elif local(pc.tag) == "prop":
                        for p in pc:
                            e = elem(p)
                            props[local(p.tag)] = e if isinstance(e, str) else e[local(p.tag)]
                for k, v in props.items():
                    entry[k] = {"status": st, "value": v}
            else:
                entry["_" + n] = elem(c)
        order.append(href)
        out[href or "?"] = entry
    return {"responses": out, "_order": order}


def multipart_canon(side, resp):
    ct = resp.header("content-type") or ""
    m = re.search(r"boundary=([^;\s]+)", ct)
    if not m:
        return {"_raw_sha256": hashlib.sha256(resp.body).hexdigest()}
    b = ("--" + m.group(1)).encode()
    parts = {}
    chunks = resp.body.split(b)
    closed = resp.body.rstrip().endswith(b + b"--")
    for ch in chunks[1:]:
        if ch.startswith(b"--"):
            break
        ch = ch[2:] if ch.startswith(b"\r\n") else ch
        head, _, data = ch.partition(b"\r\n\r\n")
        hd = {}
        for line in head.decode("utf-8", "replace").split("\r\n"):
            if ":" in line:
                k, v = line.split(":", 1)
                hd[k.strip().lower()] = side.norm_str(v.strip())
        if data.endswith(b"\r\n"):
            data = data[:-2]
        hd["_body_sha256"] = hashlib.sha256(data).hexdigest()
        hd["_body_len"] = len(data)
        parts[hd.get("x-okdisk-index", "?%d" % len(parts))] = hd
    return {"parts": parts, "closed": closed}


def body_canon(side, resp, method, placement=False):
    ct = (resp.header("content-type") or "").split(";")[0].strip().lower()
    if method == "HEAD" or not resp.body:
        return ("empty", None)
    if resp.json is not None:
        j = resp.json
        if isinstance(j, dict) and isinstance(j.get("id"), str) and isinstance(j.get("name"), str) \
                and HEX32.fullmatch(j["id"]) and not j["name"].startswith(".okdisk-pool/"):
            # A directory or shared directory created by this request: name it before comparing.
            side.label_id(j["id"], ("pool:" if j.get("mode") == "shared" else "dir:") + j["name"])
        side.assign_ids(j)
        out = side.norm(resp.json)
        return ("json", mask_placement(out) if placement else out)
    if ct.endswith("ndjson"):
        rows = []
        for line in resp.body.decode("utf-8", "replace").splitlines():
            try:
                rows.append(json.loads(line))
            except ValueError:
                rows.append({"_bad_line": line[:80]})
        side.assign_ids(rows)
        return ("ndjson", side.norm(rows))
    if ct in ("application/xml", "text/xml"):
        return ("xml", xml_canon(side, resp.body))
    if ct.startswith("multipart/"):
        return ("multipart", multipart_canon(side, resp))
    out = {"sha256": hashlib.sha256(resp.body).hexdigest(), "len": len(resp.body)}
    if len(resp.body) <= 200:
        out["text"] = side.norm_str(resp.body.decode("utf-8", "replace"))
        out.pop("sha256")
    return ("bytes", out)


# ---------------------------------------------------------------------------------------------
# Diffing
# ---------------------------------------------------------------------------------------------
MULTISET_KEYS = ("/layout", "/members")


def jdiff(a, b, path, out, limit=24):
    if len(out) >= limit:
        return
    if isinstance(a, dict) and isinstance(b, dict):
        for k in sorted(set(a) | set(b)):
            p = path + "/" + str(k)
            if k not in b:
                out.append(("missing_in_native", p, a[k], None))
            elif k not in a:
                out.append(("extra_in_native", p, None, b[k]))
            else:
                jdiff(a[k], b[k], p, out, limit)
        return
    if isinstance(a, list) and isinstance(b, list):
        if a == b:
            return
        ka = sorted(json.dumps(x, sort_keys=True) for x in a)
        kb = sorted(json.dumps(x, sort_keys=True) for x in b)
        if ka == kb:
            out.append(("order", path, None, None))
            return
        if len(a) != len(b) or path.endswith(MULTISET_KEYS):
            if len(a) != len(b):
                out.append(("length", path, len(a), len(b)))
            # diff the multiset difference compactly
            sa, sb = set(ka), set(kb)
            onlya = [json.loads(x) for x in ka if x not in sb][:3]
            onlyb = [json.loads(x) for x in kb if x not in sa][:3]
            if onlya or onlyb:
                out.append(("items", path, onlya, onlyb))
            return
        for i, (x, y) in enumerate(zip(a, b)):
            jdiff(x, y, "%s[%d]" % (path, i), out, limit)
        return
    if a != b:
        out.append(("value", path, a, b))


def clip(v, n=160):
    s = v if isinstance(v, str) else json.dumps(v, sort_keys=True)
    return s if len(s) <= n else s[:n] + "…"


def compare(case, gside, nside, g, n):
    diffs = []

    def add(prio, kind, where, gv, nv):
        diffs.append({"prio": prio, "kind": kind, "where": where, "go": gv, "native": nv})

    if g.error or n.error:
        if (g.error is None) != (n.error is None) or g.status != n.status:
            add(1, "transport", "", g.error or g.status, n.error or n.status)
    if g.status != n.status:
        add(1, "status", "", g.status, n.status)
    gcode = g.json.get("error") if isinstance(g.json, dict) else None
    ncode = n.json.get("error") if isinstance(n.json, dict) else None
    # Same error status, but Go sends no JSON code (WebDAV): only the error body format differs.
    err_fmt = g.status == n.status and g.status >= 400 and gcode is None
    if (gcode or ncode) and gcode != ncode:
        add(3 if err_fmt else 2, "error_code", "/error", gcode, ncode)
    # headers
    gh = {}
    nh = {}
    for side, src, dst in ((gside, g, gh), (nside, n, nh)):
        for k, v in src.headers:
            lk = k.lower()
            if lk in IGNORED_HEADERS:
                continue
            v = re.sub(r"boundary=[^;\s]+", "boundary=<boundary>", v)
            dst[lk] = side.norm_str(v) if dst.get(lk) is None else dst[lk] + ", " + side.norm_str(v)
    if case.get("method") == "HEAD" or case.get("raw_len"):
        gh["content-length"] = g.header("content-length")
        nh["content-length"] = n.header("content-length")
    for k in sorted(set(gh) | set(nh)):
        if gh.get(k) != nh.get(k):
            add(3, "header", k, gh.get(k), nh.get(k))
    # bodies
    pl = case["route"].startswith(("v1.pool", "api.pools"))
    gk, gb = body_canon(gside, g, case["method"], pl)
    nk, nb = body_canon(nside, n, case["method"], pl)
    if gk != nk:
        add(3 if err_fmt else 2, "body_kind", "", gk + ":" + clip(gb, 120), nk + ":" + clip(nb, 120))
    elif gb != nb:
        if gk == "xml":
            go_order = gb.pop("_order", None) if isinstance(gb, dict) else None
            na_order = nb.pop("_order", None) if isinstance(nb, dict) else None
            if go_order != na_order and sorted(map(str, go_order or [])) == sorted(map(str, na_order or [])):
                add(4, "order", "/href", None, None)
        out = []
        jdiff(gb, nb, "", out)
        for kind, where, gv, nv in out:
            if kind == "order":
                add(4, "order", where, None, None)
                continue
            prio = 2
            if (gcode is not None and where.startswith("/message")) or err_fmt:
                prio = 3
            add(prio, "body_" + kind, where, gv, nv)
    return diffs


# ---------------------------------------------------------------------------------------------
# The cases
# ---------------------------------------------------------------------------------------------
class C(dict):
    pass


def case(cid, route, family, method, path, headers=None, body=None, **kw):
    c = C(id=cid, route=route, family=family, method=method, path=path,
          headers=headers or [], body=body)
    c.update(kw)
    return c


def act(_action, **kw):
    a = C(action=_action)
    a.update(kw)
    return a


ADM = [("X-OKDisk-Admin", "1")]
JSONH = [("Content-Type", "application/json")]
DAPI = [("X-OKDisk-API", "1")]


def jb(o):
    return json.dumps(o).encode()


def A(cid, route, method, path, obj=None, headers=None, raw=None, **kw):
    h = list(ADM) + (list(JSONH) if obj is not None else []) + list(headers or [])
    return case(cid, route, "admin", method, path, h, jb(obj) if obj is not None else raw, **kw)


def V(cid, route, method, path, obj=None, headers=None, raw=None, **kw):
    h = (list(JSONH) if obj is not None else []) + list(headers or [])
    return case(cid, route, "files", method, path, h, jb(obj) if obj is not None else raw, **kw)


def D(cid, route, method, path, headers=None, body=None, **kw):
    return case(cid, route, "dav", method, path, headers, body, **kw)


def X(cid, route, method, op, query, body=None, headers=None, ctype=None, **kw):
    h = list(DAPI) + ([("Content-Type", ctype)] if ctype else []) + list(headers or [])
    q = urllib.parse.urlencode(query, quote_via=urllib.parse.quote, safe="")
    return case(cid, route, "direct", method, "/_okdisk/v1/" + op + ("?" + q if q else ""), h,
                body, **kw)


PF_ALL = b'<?xml version="1.0" encoding="utf-8"?><D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>'
PF_PROPS = (b'<?xml version="1.0" encoding="utf-8"?><D:propfind xmlns:D="DAV:"><D:prop>'
            b'<D:getcontentlength/><D:getetag/><D:resourcetype/><D:displayname/>'
            b'<D:getcontenttype/><D:quota-available-bytes/></D:prop></D:propfind>')
PF_NAMES = b'<?xml version="1.0" encoding="utf-8"?><D:propfind xmlns:D="DAV:"><D:propname/></D:propfind>'
PP_MTIME = (b'<?xml version="1.0" encoding="utf-8"?><D:propertyupdate xmlns:D="DAV:"><D:set><D:prop>'
            b'<D:getlastmodified>Mon, 01 Jan 2024 00:00:00 GMT</D:getlastmodified></D:prop></D:set>'
            b'</D:propertyupdate>')
PP_OTHER = (b'<?xml version="1.0" encoding="utf-8"?><D:propertyupdate xmlns:D="DAV:" xmlns:Z="urn:z">'
            b'<D:set><D:prop><Z:color>red</Z:color></D:prop></D:set></D:propertyupdate>')
LOCK = (b'<?xml version="1.0" encoding="utf-8"?><D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/>'
        b'</D:lockscope><D:locktype><D:write/></D:locktype><D:owner>compat</D:owner></D:lockinfo>')
XMLH = [("Content-Type", "application/xml; charset=utf-8")]


def marker(lib, role):
    return jb({"format": "okphotos-root", "version": 1, "library_id": lib, "role": role})


def cases():
    P = "/v1/dirs/{dir:photos}"
    Dc = "/v1/dirs/{dir:docs}"
    out = []
    add = out.extend
    # ---------------- admin: static files and guards ----------------
    add([
        A("static.index", "admin.static", "GET", "/", raw_len=True),
        A("static.app_js", "admin.static", "GET", "/static/app.js", raw_len=True),
        A("static.browser_js", "admin.static", "GET", "/static/browser.js", raw_len=True),
        A("static.app_css", "admin.static", "GET", "/static/app.css", raw_len=True),
        A("static.font", "admin.static", "GET", "/static/jetbrains-mono.woff2", raw_len=True),
        A("static.index_html", "admin.static", "GET", "/index.html"),
        A("static.head", "admin.static", "HEAD", "/"),
        case("guard.no_admin_header", "admin.guard", "admin", "GET", "/api/status"),
        case("guard.admin_header_0", "admin.guard", "admin", "GET", "/api/status",
             [("X-OKDisk-Admin", "0")]),
        case("guard.admin_header_twice", "admin.guard", "admin", "GET", "/api/insights",
             [("X-OKDisk-Admin", "1"), ("X-OKDisk-Admin", "1")]),
        A("guard.cross_site", "admin.guard", "GET", "/api/status",
          headers=[("Sec-Fetch-Site", "cross-site")]),
        A("guard.same_site", "admin.guard", "GET", "/api/status",
          headers=[("Sec-Fetch-Site", "same-site")]),
        A("guard.sfs_none", "admin.guard", "GET", "/api/insights",
          headers=[("Sec-Fetch-Site", "none")]),
        A("guard.origin_foreign", "admin.guard", "GET", "/api/status",
          headers=[("Origin", "http://evil.example")]),
        A("guard.origin_same", "admin.guard", "GET", "/api/insights",
          headers=[("Origin", "http://127.0.0.1:{port}")]),
        A("guard.host_foreign", "admin.guard", "GET", "/api/status",
          headers=[("Host", "evil.example:{port}")]),
        A("guard.host_localhost", "admin.guard", "GET", "/api/insights",
          headers=[("Host", "localhost:{port}")]),
        A("guard.options", "admin.guard", "OPTIONS", "/api/status"),
        A("guard.options_root", "admin.guard", "OPTIONS", "/"),
        A("guard.chunked", "admin.guard", "POST", "/api/dirs",
          headers=list(JSONH) + [("Transfer-Encoding", "chunked")], raw=b"0\r\n\r\n"),
        A("guard.get_body", "admin.guard", "GET", "/api/status", raw=b"{}"),
        A("notfound.root_path", "admin.notfound", "GET", "/nope"),
        A("notfound.api", "admin.notfound", "GET", "/api/nope"),
        A("notfound.api_post", "admin.notfound", "POST", "/api/status", obj={}),
        A("notfound.static", "admin.notfound", "GET", "/static/nope.js"),
        A("notfound.delete_status", "admin.notfound", "DELETE", "/api/status"),
    ])
    # ---------------- admin API ----------------
    add([
        A("status", "api.status", "GET", "/api/status", capture=[
            ("music_store", lambda j: [d for d in j["core"]["dirs"] if d["name"] == "music"][0]["stores"][0]),
            ("music_other", lambda j: [s["id"] for s in j["core"]["stores"] if s["id"] not in
                                       [d for d in j["core"]["dirs"] if d["name"] == "music"][0]["stores"]][0])]),
        A("insights", "api.insights", "GET", "/api/insights"),
        A("jobs.empty", "api.jobs", "GET", "/api/jobs"),
        A("stores.bad_json", "api.stores", "POST", "/api/stores", headers=JSONH, raw=b"{nope"),
        A("stores.array", "api.stores", "POST", "/api/stores", obj=[1]),
        A("stores.no_path", "api.stores", "POST", "/api/stores", obj={}),
        A("stores.path_int", "api.stores", "POST", "/api/stores", obj={"path": 5}),
        A("stores.relative", "api.stores", "POST", "/api/stores", obj={"path": "stores/x"}),
        A("stores.missing_dir", "api.stores", "POST", "/api/stores",
          obj={"path": "{root}/stores/missing"}),
        A("stores.again", "api.stores", "POST", "/api/stores", obj={"path": "{root}/stores/alpha"}),
        A("stores.unknown_field", "api.stores", "POST", "/api/stores",
          obj={"path": "{root}/stores/gamma", "x": 1}),
        A("stores.too_large", "api.stores", "POST", "/api/stores",
          obj={"path": "x" * 70000}),
        act("mkdir_store", name="gamma"),
        A("stores.register", "api.stores", "POST", "/api/stores", obj={"path": "{root}/stores/gamma"}),
        act("seed"),
        A("status.three_stores", "api.status", "GET", "/api/status"),
        A("stores.remove_bad", "api.stores.remove", "POST", "/api/stores/remove", obj={}),
        A("stores.remove_unknown", "api.stores.remove", "POST", "/api/stores/remove",
          obj={"store": "ffffffffffffffffffffffffffffffff"}),
        A("stores.remove", "api.stores.remove", "POST", "/api/stores/remove",
          obj={"store": "{store:gamma}"}),
        A("dirs.create", "api.dirs", "POST", "/api/dirs", obj={"name": "scratch", "replicas": 2}),
        act("seed"),
        A("dirs.duplicate", "api.dirs", "POST", "/api/dirs", obj={"name": "scratch", "replicas": 1}),
        A("dirs.no_name", "api.dirs", "POST", "/api/dirs", obj={"replicas": 1}),
        A("dirs.bad_replicas", "api.dirs", "POST", "/api/dirs", obj={"name": "x", "replicas": 0}),
        A("dirs.too_many_replicas", "api.dirs", "POST", "/api/dirs",
          obj={"name": "x3", "replicas": 9}),
        A("dirs.string_replicas", "api.dirs", "POST", "/api/dirs",
          obj={"name": "x4", "replicas": "1"}),
        A("dirs.bad_name", "api.dirs", "POST", "/api/dirs", obj={"name": "a/b", "replicas": 1}),
        A("dirs.bad_mode", "api.dirs", "POST", "/api/dirs",
          obj={"name": "x5", "replicas": 1, "mode": "weird"}),
        A("check.submit", "api.check", "POST", "/api/check", capture=("job_check", "id")),
        act("wait_jobs"),
        A("jobs.get_check", "api.jobs.id", "GET", "/api/jobs/{var:job_check}"),
        A("jobs.get_unknown", "api.jobs.id", "GET", "/api/jobs/ffffffffffffffffffffffffffffffff"),
        A("jobs.get_slash", "api.jobs.id", "GET", "/api/jobs/a/b"),
        A("jobs.cancel_unknown", "api.jobs.cancel", "POST", "/api/jobs/ffffffffffffffffffffffffffffffff/cancel"),
        A("jobs.cancel_done", "api.jobs.cancel", "POST", "/api/jobs/{var:job_check}/cancel"),
        A("repair.bad", "api.repair", "POST", "/api/repair", obj={"dir": 5}),
        A("repair.unknown_field", "api.repair", "POST", "/api/repair", obj={"zzz": 1}),
        A("repair.submit", "api.repair", "POST", "/api/repair", obj={"dir": "{dir:docs}"},
          capture=("job_repair", "id")),
        act("wait_jobs"),
        A("jobs.get_repair", "api.jobs.id", "GET", "/api/jobs/{var:job_repair}"),
        A("rebalance.bad", "api.rebalance", "POST", "/api/rebalance", obj={"dir": "nope"}),
        A("rebalance.missing", "api.rebalance", "POST", "/api/rebalance", obj={}),
        A("rebalance.submit", "api.rebalance", "POST", "/api/rebalance",
          obj={"dir": "{dir:music}", "old_store": "{var:music_store}", "new_store": "{var:music_other}"},
          capture=("job_rebal", "id")),
        act("wait_jobs"),
        A("jobs.get_rebalance", "api.jobs.id", "GET", "/api/jobs/{var:job_rebal}"),
        A("cleanup.plan", "api.cleanup.plan", "POST", "/api/cleanup/plan", capture=("job_plan", "id")),
        act("wait_jobs"),
        A("jobs.get_plan", "api.jobs.id", "GET", "/api/jobs/{var:job_plan}"),
        A("cleanup.apply_bad", "api.cleanup.apply", "POST", "/api/cleanup/apply", obj={}),
        A("cleanup.apply_badplan", "api.cleanup.apply", "POST", "/api/cleanup/apply",
          obj={"plan": "../../etc/passwd"}),
        A("rebuild.bad", "api.recovery.rebuild", "POST", "/api/recovery/rebuild", obj={}),
        A("rebuild.bad_paths", "api.recovery.rebuild", "POST", "/api/recovery/rebuild",
          obj={"store_paths": "x"}),
        A("rebuild.outside", "api.recovery.rebuild", "POST", "/api/recovery/rebuild",
          obj={"store_paths": ["{root}/stores/nope"]}),
        act("wait_jobs"),
        A("candidates", "api.recovery.candidates", "GET", "/api/recovery/candidates"),
        A("promote.bad", "api.recovery.promote", "POST", "/api/recovery/promote", obj={}),
        A("promote.unknown", "api.recovery.promote", "POST", "/api/recovery/promote",
          obj={"name": "nope"}),
        A("discard.bad", "api.recovery.discard", "POST", "/api/recovery/discard", obj={}),
        A("discard.unknown", "api.recovery.discard", "POST", "/api/recovery/discard",
          obj={"name": "nope"}),
        A("discard.traversal", "api.recovery.discard", "POST", "/api/recovery/discard",
          obj={"name": "../x"}),
        A("jobs.list", "api.jobs", "GET", "/api/jobs"),
        A("listener.get", "api.listener", "GET", "/api/listener"),
        A("listener.put_bad", "api.listener", "PUT", "/api/listener", obj={"bogus": 1}),
        A("share.get", "api.share", "GET", "/api/share"),
        A("share.put_bad", "api.share", "PUT", "/api/share", obj={"bogus": 1}),
        A("pools.list_empty", "api.pools", "GET", "/api/pools"),
        A("pools.ops", "api.pools.ops", "GET", "/api/pools/ops"),
        A("pools.check_empty", "api.pools.check", "GET", "/api/pools/check"),
        A("pools.unknown", "api.pools.id", "GET", "/api/pools/ffffffffffffffffffffffffffffffff"),
        A("pools.bad_id", "api.pools.id", "GET", "/api/pools/nope"),
        A("pools.lostfiles", "api.pools.lostfiles", "GET", "/api/pools/lost-files"),
        A("bin.list_empty", "admin.bin", "GET", "/admin/bin"),
        A("bin.list_slash", "admin.bin", "GET", "/admin/bin/"),
        case("bin.no_header", "admin.bin", "admin", "GET", "/admin/bin"),
        A("bin.empty_noconfirm", "admin.bin.empty", "POST", "/admin/bin/empty", obj={}),
        A("bin.restore_bad", "admin.bin.restore", "POST", "/admin/bin/restore", obj={}),
        A("bin.purge_noconfirm", "admin.bin.purge", "POST", "/admin/bin/purge",
          obj={"id": "ffffffffffffffffffffffffffffffff"}),
        A("bin.browse_unknown", "admin.bin.browse", "GET",
          "/admin/bin/ffffffffffffffffffffffffffffffff/browse"),
        A("bin.get_restore", "admin.bin.restore", "GET", "/admin/bin/restore"),
    ])
    # ---------------- user API (/v1) ----------------
    add([
        V("v1.health", "v1.health", "GET", "/v1/health"),
        V("v1.dirs", "v1.dirs", "GET", "/v1/dirs"),
        V("v1.dirs_slash", "v1.dirs", "GET", "/v1/dirs/"),
        V("v1.options", "v1.guard", "OPTIONS", "/v1/dirs"),
        V("v1.origin", "v1.guard", "GET", "/v1/dirs", headers=[("Origin", "http://127.0.0.1:{port}")]),
        V("v1.cross_site", "v1.guard", "GET", "/v1/dirs", headers=[("Sec-Fetch-Site", "cross-site")]),
        V("v1.host_foreign", "v1.guard", "GET", "/v1/dirs", headers=[("Host", "evil.example")]),
        V("v1.host_localhost", "v1.guard", "GET", "/v1/health", headers=[("Host", "localhost:{port}")]),
        V("v1.chunked", "v1.guard", "PUT", "/v1/dirs/{dir:empty}/files/chunk.bin",
          headers=[("Transfer-Encoding", "chunked")], raw=b"0\r\n\r\n"),
        V("v1.two_lengths", "v1.guard", "PUT", "/v1/dirs/{dir:empty}/files/two.bin",
          headers=[("Content-Length", "1"), ("Content-Length", "1")], raw=b"x"),
        V("v1.admin_header_ignored", "v1.dirs", "GET", "/v1/dirs", headers=ADM),
        V("v1.notfound", "v1.guard", "GET", "/v1/nope"),
        V("v1.api_on_user", "v1.guard", "GET", "/api/status"),
        V("v1.dirs_put", "v1.dirs", "PUT", "/v1/dirs", obj={}),
        V("v1.bad_dir_id", "v1.browse", "GET", "/v1/dirs/NOPE/browse"),
        V("v1.unknown_dir", "v1.browse", "GET", "/v1/dirs/ffffffffffffffffffffffffffffffff/browse"),
        V("v1.browse_root", "v1.browse", "GET", P + "/browse"),
        V("v1.browse_sub", "v1.browse", "GET", P + "/browse?path=2024"),
        V("v1.browse_deep", "v1.browse", "GET", P + "/browse?path=2024%2Ftrip"),
        V("v1.browse_missing", "v1.browse", "GET", P + "/browse?path=nope"),
        V("v1.browse_file", "v1.browse", "GET", P + "/browse?path=cover.png"),
        V("v1.browse_badq", "v1.browse", "GET", P + "/browse?path=..%2Fx"),
        V("v1.browse_unknownq", "v1.browse", "GET", P + "/browse?zzz=1"),
        V("v1.browse_post", "v1.browse", "POST", P + "/browse", obj={}),
        V("v1.capacity", "v1.capacity", "GET", P + "/capacity"),
        V("v1.capacity_docs", "v1.capacity", "GET", Dc + "/capacity"),
        V("v1.list", "v1.list", "GET", Dc + "/files"),
        V("v1.list_slash", "v1.list", "GET", Dc + "/files/"),
        V("v1.get", "v1.file", "GET", Dc + "/files/notes/todo.txt", raw_len=True),
        V("v1.head", "v1.file", "HEAD", Dc + "/files/notes/todo.txt"),
        V("v1.range", "v1.file", "GET", Dc + "/files/readme.txt", headers=[("Range", "bytes=0-9")], raw_len=True),
        V("v1.range_suffix", "v1.file", "GET", Dc + "/files/readme.txt", headers=[("Range", "bytes=-5")], raw_len=True),
        V("v1.range_open", "v1.file", "GET", Dc + "/files/readme.txt", headers=[("Range", "bytes=290-")], raw_len=True),
        V("v1.range_bad", "v1.file", "GET", Dc + "/files/readme.txt", headers=[("Range", "bytes=900-999")]),
        V("v1.range_multi", "v1.file", "GET", Dc + "/files/readme.txt", headers=[("Range", "bytes=0-1,3-4")], raw_len=True),
        V("v1.range_garbage", "v1.file", "GET", Dc + "/files/readme.txt", headers=[("Range", "pages=1")], raw_len=True),
        V("v1.get_missing", "v1.file", "GET", Dc + "/files/nope.txt"),
        V("v1.get_folder", "v1.file", "GET", Dc + "/files/notes"),
        V("v1.get_dotdot", "v1.file", "GET", Dc + "/files/notes/../readme.txt"),
        V("v1.get_encoded_slash", "v1.file", "GET", Dc + "/files/notes%2Ftodo.txt", raw_len=True),
        V("v1.get_bad_utf8", "v1.file", "GET", Dc + "/files/%ff"),
        V("v1.get_empty_seg", "v1.file", "GET", Dc + "/files/notes//todo.txt"),
        V("v1.file_post", "v1.file", "POST", Dc + "/files/readme.txt", obj={}),
        V("v1.put_new", "v1.file", "PUT", Dc + "/files/new/one.txt", raw=b"hello compat\n"),
        V("v1.put_existing", "v1.file", "PUT", Dc + "/files/new/one.txt", raw=b"hello again\n"),
        V("v1.put_if_none_match", "v1.file", "PUT", Dc + "/files/new/one.txt",
          headers=[("If-None-Match", "*")], raw=b"nope\n"),
        V("v1.put_sha_ok", "v1.file", "PUT", Dc + "/files/new/sha.txt",
          headers=[("X-Content-SHA256", hashlib.sha256(b"abc").hexdigest())], raw=b"abc"),
        V("v1.put_sha_bad", "v1.file", "PUT", Dc + "/files/new/shabad.txt",
          headers=[("X-Content-SHA256", "0" * 64)], raw=b"abc"),
        V("v1.put_idem", "v1.file", "PUT", Dc + "/files/new/idem.txt",
          headers=[("Idempotency-Key", "compat-key-1")], raw=b"idem"),
        V("v1.put_idem_replay", "v1.file", "PUT", Dc + "/files/new/idem.txt",
          headers=[("Idempotency-Key", "compat-key-1")], raw=b"idem"),
        V("v1.put_no_length", "v1.file", "PUT", Dc + "/files/new/nolen.txt"),
        V("v1.put_empty", "v1.file", "PUT", Dc + "/files/new/empty.txt", raw=b""),
        V("v1.put_on_folder", "v1.file", "PUT", Dc + "/files/notes", raw=b"x"),
        V("v1.put_attrs", "v1.file", "PUT", Dc + "/files/new/attrs.txt",
          headers=[("X-OKDisk-Attrs", '{"color":"red"}')], raw=b"attrs"),
        V("v1.get_new", "v1.file", "GET", Dc + "/files/new/one.txt", raw_len=True),
        V("v1.patch_offset", "v1.file", "PATCH", Dc + "/files/new/one.txt",
          headers=[("X-OKDisk-Offset", "0")], raw=b"HE"),
        V("v1.patch_size", "v1.file", "PATCH", Dc + "/files/new/one.txt",
          headers=[("X-OKDisk-Size", "4")], raw=b""),
        V("v1.patch_none", "v1.file", "PATCH", Dc + "/files/new/one.txt", raw=b"x"),
        V("v1.patch_missing", "v1.file", "PATCH", Dc + "/files/new/zzz.txt",
          headers=[("X-OKDisk-Offset", "0")], raw=b"x"),
        V("v1.get_patched", "v1.file", "GET", Dc + "/files/new/one.txt", raw_len=True),
        V("v1.folders_create", "v1.folders", "POST", Dc + "/folders", obj={"path": "made"}),
        V("v1.folders_exists", "v1.folders", "POST", Dc + "/folders", obj={"path": "made"}),
        V("v1.folders_noparent", "v1.folders", "POST", Dc + "/folders", obj={"path": "a/b/c"}),
        V("v1.folders_bad", "v1.folders", "POST", Dc + "/folders", obj={"path": ""}),
        V("v1.folders_rename", "v1.folders", "PATCH", Dc + "/folders",
          obj={"path": "made", "new_path": "made2"}),
        V("v1.folders_rename_missing", "v1.folders", "PATCH", Dc + "/folders",
          obj={"path": "nope", "new_path": "nope2"}),
        V("v1.folders_get", "v1.folders", "GET", Dc + "/folders"),
        V("v1.rmdir", "v1.rmdir", "POST", Dc + "/rmdir", obj={"path": "made2"}),
        V("v1.rmdir_nonempty", "v1.rmdir", "POST", Dc + "/rmdir", obj={"path": "notes"}),
        V("v1.rmdir_missing", "v1.rmdir", "POST", Dc + "/rmdir", obj={"path": "made2"}),
        V("v1.move", "v1.move", "POST", Dc + "/move", obj={"path": "new/sha.txt", "new_path": "new/sha2.txt"}),
        V("v1.move_missing", "v1.move", "POST", Dc + "/move", obj={"path": "new/zz.txt", "new_path": "new/zz2.txt"}),
        V("v1.move_bad", "v1.move", "POST", Dc + "/move", obj={"path": "new/sha2.txt"}),
        V("v1.move_folder", "v1.move", "POST", Dc + "/move", obj={"path": "new", "new_path": "renamed"}),
        V("v1.attrs_set", "v1.attrs", "POST", Dc + "/attrs",
          obj={"path": "readme.txt", "attrs": {"color": "blue"}}),
        V("v1.attrs_bad", "v1.attrs", "POST", Dc + "/attrs", obj={"path": "readme.txt"}),
        V("v1.attrs_missing", "v1.attrs", "POST", Dc + "/attrs",
          obj={"path": "nope.txt", "attrs": {"a": "b"}}),
        V("v1.browse_after", "v1.browse", "GET", Dc + "/browse?path=renamed"),
        V("v1.transfer_copy", "v1.transfer", "POST", Dc + "/transfer",
          obj={"path": "readme.txt", "to_dir": "{dir:music}", "copy": True}),
        V("v1.transfer_exists", "v1.transfer", "POST", Dc + "/transfer",
          obj={"path": "readme.txt", "to_dir": "{dir:music}", "copy": True}),
        V("v1.transfer_overwrite", "v1.transfer", "POST", Dc + "/transfer",
          obj={"path": "readme.txt", "to_dir": "{dir:music}", "copy": True, "overwrite": True}),
        V("v1.transfer_move", "v1.transfer", "POST", Dc + "/transfer",
          obj={"path": "renamed/idem.txt", "to_dir": "{dir:music}", "new_path": "transferred.txt"}),
        V("v1.transfer_bad", "v1.transfer", "POST", Dc + "/transfer", obj={"path": "readme.txt"}),
        V("v1.transfer_self", "v1.transfer", "POST", Dc + "/transfer",
          obj={"path": "readme.txt", "to_dir": "{dir:docs}"}),
        V("v1.delete", "v1.file", "DELETE", Dc + "/files/renamed/one.txt"),
        V("v1.delete_again", "v1.file", "DELETE", Dc + "/files/renamed/one.txt"),
        V("v1.folders_delete", "v1.folders", "DELETE", Dc + "/folders", obj={"path": "renamed"}),
        V("v1.folders_delete_missing", "v1.folders", "DELETE", Dc + "/folders", obj={"path": "renamed"}),
        V("v1.dirs_create", "v1.dirs", "POST", "/v1/dirs", obj={"name": "userdir", "replicas": 1}),
        act("seed"),
        V("v1.dirs_create_dup", "v1.dirs", "POST", "/v1/dirs", obj={"name": "userdir", "replicas": 1}),
        V("v1.dirs_create_bad", "v1.dirs", "POST", "/v1/dirs", obj={"name": ""}),
        V("v1.dir_rename", "v1.dir", "PATCH", "/v1/dirs/{dir:userdir}", obj={"name": "userdir2"}),
        V("v1.dir_rename_bad", "v1.dir", "PATCH", "/v1/dirs/{dir:userdir}", obj={}),
        V("v1.dir_get", "v1.dir", "GET", "/v1/dirs/{dir:userdir}"),
        V("v1.dir_delete", "v1.dir", "DELETE", "/v1/dirs/{dir:userdir}"),
        V("v1.dir_delete_again", "v1.dir", "DELETE", "/v1/dirs/{dir:userdir}"),
        V("v1.dirs_after", "v1.dirs", "GET", "/v1/dirs"),
        V("v1.list_music", "v1.list", "GET", "/v1/dirs/{dir:music}/files"),
    ])
    # ---------------- admin mirror and bin after deletions ----------------
    add([
        A("mirror.dirs", "admin.files", "GET", "/admin/files/v1/dirs"),
        case("mirror.no_header", "admin.files", "admin", "GET", "/admin/files/v1/dirs"),
        case("mirror.download_no_header", "admin.files", "admin", "GET",
             "/admin/files/v1/dirs/{dir:docs}/files/readme.txt", raw_len=True),
        A("mirror.download", "admin.files", "GET", "/admin/files/v1/dirs/{dir:docs}/files/readme.txt", raw_len=True),
        A("mirror.browse", "admin.files", "GET", "/admin/files/v1/dirs/{dir:photos}/browse?path=2024"),
        A("mirror.put", "admin.files", "PUT", "/admin/files/v1/dirs/{dir:docs}/files/admin.txt", raw=b"admin"),
        A("mirror.health", "admin.files", "GET", "/admin/files/v1/health"),
        A("mirror.origin", "admin.files", "GET", "/admin/files/v1/dirs",
          headers=[("Origin", "http://127.0.0.1:{port}")]),
        A("bin.list", "admin.bin", "GET", "/admin/bin",
          capture=[("bin_one", lambda j: [i["id"] for i in j["items"] if i.get("path") == "made2"][0]),
                   ("bin_folder", lambda j: [i["id"] for i in j["items"] if i.get("path") == "renamed"][0]),
                   ("bin_dir", lambda j: [i["id"] for i in j["items"] if i.get("kind") == "dir"][0])]),
        A("bin.browse_folder", "admin.bin.browse", "GET", "/admin/bin/{var:bin_folder}/browse"),
        A("bin.browse_dir", "admin.bin.browse", "GET", "/admin/bin/{var:bin_dir}/browse"),
        A("bin.browse_badq", "admin.bin.browse", "GET", "/admin/bin/{var:bin_folder}/browse?path=..%2Fx"),
        A("bin.browse_unknownq", "admin.bin.browse", "GET", "/admin/bin/{var:bin_folder}/browse?q=1"),
        A("bin.restore", "admin.bin.restore", "POST", "/admin/bin/restore", obj={"id": "{var:bin_one}"}),
        A("bin.restore_again", "admin.bin.restore", "POST", "/admin/bin/restore", obj={"id": "{var:bin_one}"}),
        A("bin.restore_dir", "admin.bin.restore", "POST", "/admin/bin/restore", obj={"id": "{var:bin_dir}"}),
        A("bin.purge", "admin.bin.purge", "POST", "/admin/bin/purge",
          obj={"id": "{var:bin_folder}", "confirm": True}),
        A("bin.list_after", "admin.bin", "GET", "/admin/bin"),
        A("bin.empty", "admin.bin.empty", "POST", "/admin/bin/empty", obj={"confirm": True}),
        A("bin.list_final", "admin.bin", "GET", "/admin/bin"),
        act("seed"),
        A("status.after_files", "api.status", "GET", "/api/status"),
    ])
    # ---------------- shared directories (pools) ----------------
    add([
        V("pool.create", "v1.pool", "POST", "/v1/dirs", obj={"name": "pooled", "mode": "shared"}),
        act("seed"),
        V("pool.create_dup", "v1.pool", "POST", "/v1/dirs", obj={"name": "pooled", "mode": "shared"}),
        V("pool.create_bad_stores", "v1.pool", "POST", "/v1/dirs",
          obj={"name": "pooled2", "mode": "shared", "stores": ["nope"]}),
        V("pool.dirs", "v1.pool", "GET", "/v1/dirs"),
        V("pool.put", "v1.pool", "PUT", "/v1/dirs/{pool:pooled}/files/a/x.txt", raw=b"pool bytes"),
        V("pool.folder", "v1.pool", "POST", "/v1/dirs/{pool:pooled}/folders", obj={"path": "b"}),
        V("pool.put2", "v1.pool", "PUT", "/v1/dirs/{pool:pooled}/files/b/y.txt", raw=b"more pool bytes"),
        V("pool.browse", "v1.pool", "GET", "/v1/dirs/{pool:pooled}/browse"),
        V("pool.browse_sub", "v1.pool", "GET", "/v1/dirs/{pool:pooled}/browse?path=a"),
        V("pool.list", "v1.pool", "GET", "/v1/dirs/{pool:pooled}/files"),
        V("pool.capacity", "v1.pool", "GET", "/v1/dirs/{pool:pooled}/capacity"),
        V("pool.get", "v1.pool", "GET", "/v1/dirs/{pool:pooled}/files/a/x.txt", raw_len=True),
        V("pool.range", "v1.pool", "GET", "/v1/dirs/{pool:pooled}/files/a/x.txt",
          headers=[("Range", "bytes=0-3")], raw_len=True),
        V("pool.move", "v1.pool", "POST", "/v1/dirs/{pool:pooled}/move",
          obj={"path": "a/x.txt", "new_path": "b/x.txt"}),
        V("pool.patch", "v1.pool", "PATCH", "/v1/dirs/{pool:pooled}/files/b/x.txt",
          headers=[("X-OKDisk-Offset", "0")], raw=b"P"),
        V("pool.delete", "v1.pool", "DELETE", "/v1/dirs/{pool:pooled}/files/b/y.txt"),
        V("pool.rmdir", "v1.pool", "POST", "/v1/dirs/{pool:pooled}/rmdir", obj={"path": "a"}),
        A("pools.list", "api.pools", "GET", "/api/pools"),
        A("pools.get", "api.pools.id", "GET", "/api/pools/{pool:pooled}"),
        A("pools.check", "api.pools.check", "GET", "/api/pools/check"),
        A("pools.ops_after", "api.pools.ops", "GET", "/api/pools/ops"),
        A("pools.drain_get", "api.pools.drain", "GET", "/api/pools/{pool:pooled}/drain"),
        A("pools.lostfiles_pool", "api.pools.lostfiles", "GET", "/api/pools/{pool:pooled}/lost-files"),
        A("pools.forget_bad", "api.pools.forget", "POST", "/api/pools/{pool:pooled}/forget", obj={}),
        A("pools.members_bad", "api.pools.members", "POST", "/api/pools/{pool:pooled}/members", obj={}),
        A("pools.members_dup", "api.pools.members", "POST", "/api/pools/{pool:pooled}/members",
          obj={"store": "{store:alpha}"}),
        A("pools.rename_bad", "api.pools.rename", "POST", "/api/pools/{pool:pooled}/rename", obj={}),
        A("pools.rename", "api.pools.rename", "POST", "/api/pools/{pool:pooled}/rename",
          obj={"name": "pooled2"}),
        V("pool.user_rename", "v1.pool", "PATCH", "/v1/dirs/{pool:pooled}", obj={"name": "pooled3"}),
        A("pools.purge_noconfirm", "api.pools.purge", "POST", "/api/pools/{pool:pooled}/purge", obj={}),
        A("pools.delete", "api.pools.delete", "POST", "/api/pools/{pool:pooled}/delete", obj={}),
        A("pools.get_deleted", "api.pools.id", "GET", "/api/pools/{pool:pooled}"),
        A("pools.restore", "api.pools.restore", "POST", "/api/pools/{pool:pooled}/restore", obj={}),
        V("pool.user_delete", "v1.pool", "DELETE", "/v1/dirs/{pool:pooled}"),
        A("pools.purge", "api.pools.purge", "POST", "/api/pools/{pool:pooled}/purge", obj={"confirm": True}),
        A("pools.list_final", "api.pools", "GET", "/api/pools"),
        A("pools.post_get", "api.pools.id", "POST", "/api/pools/{pool:pooled}", obj={}),
    ])
    # ---------------- WebDAV ----------------
    add([
        D("dav.options_root", "dav.options", "OPTIONS", "/"),
        D("dav.options_dir", "dav.options", "OPTIONS", "/docs/"),
        D("dav.options_file", "dav.options", "OPTIONS", "/docs/readme.txt"),
        D("dav.pf_root0", "dav.propfind", "PROPFIND", "/", [("Depth", "0")]),
        D("dav.pf_root1", "dav.propfind", "PROPFIND", "/", [("Depth", "1")]),
        D("dav.pf_dir1", "dav.propfind", "PROPFIND", "/docs/", [("Depth", "1")]),
        D("dav.pf_dir_noslash", "dav.propfind", "PROPFIND", "/docs", [("Depth", "0")]),
        D("dav.pf_folder1", "dav.propfind", "PROPFIND", "/docs/notes/", [("Depth", "1")]),
        D("dav.pf_file0", "dav.propfind", "PROPFIND", "/docs/readme.txt", [("Depth", "0")]),
        D("dav.pf_inf", "dav.propfind", "PROPFIND", "/photos/", [("Depth", "infinity")]),
        D("dav.pf_nodepth", "dav.propfind", "PROPFIND", "/photos/2024/"),
        D("dav.pf_missing", "dav.propfind", "PROPFIND", "/docs/nope", [("Depth", "0")]),
        D("dav.pf_missing_dir", "dav.propfind", "PROPFIND", "/nodir/", [("Depth", "0")]),
        D("dav.pf_allprop", "dav.propfind", "PROPFIND", "/docs/notes/", [("Depth", "1")] + XMLH, PF_ALL),
        D("dav.pf_props", "dav.propfind", "PROPFIND", "/docs/notes/", [("Depth", "1")] + XMLH, PF_PROPS),
        D("dav.pf_propname", "dav.propfind", "PROPFIND", "/docs/readme.txt", [("Depth", "0")] + XMLH, PF_NAMES),
        D("dav.pf_badxml", "dav.propfind", "PROPFIND", "/docs/", [("Depth", "0")] + XMLH, b"<nope"),
        D("dav.pf_baddepth", "dav.propfind", "PROPFIND", "/docs/", [("Depth", "2")]),
        D("dav.pf_encoded", "dav.propfind", "PROPFIND", "/docs/notes/ideas%2Emd", [("Depth", "0")]),
        D("dav.get", "dav.get", "GET", "/docs/readme.txt", raw_len=True),
        D("dav.head", "dav.get", "HEAD", "/docs/readme.txt"),
        D("dav.get_range", "dav.get", "GET", "/docs/readme.txt", [("Range", "bytes=10-19")], raw_len=True),
        D("dav.get_range_bad", "dav.get", "GET", "/docs/readme.txt", [("Range", "bytes=1000-")]),
        D("dav.get_inm", "dav.get", "GET", "/docs/readme.txt", [("If-None-Match", "{var:etag}")], raw_len=True),
        D("dav.get_folder", "dav.get", "GET", "/docs/notes/"),
        D("dav.get_root", "dav.get", "GET", "/"),
        D("dav.get_missing", "dav.get", "GET", "/docs/nope.txt"),
        D("dav.get_dotdot", "dav.get", "GET", "/docs/notes/../readme.txt"),
        D("dav.get_query", "dav.get", "GET", "/docs/readme.txt?x=1", raw_len=True),
        D("dav.get_bad_pct", "dav.get", "GET", "/docs/%zz"),
        D("dav.put_noparent", "dav.put", "PUT", "/docs/dav/new.txt", body=b"dav bytes"),
        D("dav.mkcol", "dav.mkcol", "MKCOL", "/docs/dav/"),
        D("dav.mkcol_again", "dav.mkcol", "MKCOL", "/docs/dav/"),
        D("dav.mkcol_noparent", "dav.mkcol", "MKCOL", "/docs/x/y/"),
        D("dav.mkcol_body", "dav.mkcol", "MKCOL", "/docs/withbody/", XMLH, b"<x/>"),
        D("dav.mkcol_root", "dav.mkcol", "MKCOL", "/newtop/"),
        D("dav.put_new2", "dav.put", "PUT", "/docs/dav/new.txt", body=b"dav bytes"),
        D("dav.put_replace", "dav.put", "PUT", "/docs/dav/new.txt", body=b"dav bytes 2"),
        D("dav.put_root", "dav.put", "PUT", "/rootfile.txt", body=b"x"),
        D("dav.put_folder", "dav.put", "PUT", "/docs/notes", body=b"x"),
        D("dav.put_if_match_bad", "dav.put", "PUT", "/docs/dav/new.txt", [("If-Match", '"nope"')], b"y"),
        D("dav.put_if_none_match", "dav.put", "PUT", "/docs/dav/new.txt", [("If-None-Match", "*")], b"y"),
        D("dav.put_empty", "dav.put", "PUT", "/docs/dav/empty.txt", body=b""),
        D("dav.put_chunked", "dav.put", "PUT", "/docs/dav/chunked.txt",
          [("Transfer-Encoding", "chunked")], b"3\r\nabc\r\n0\r\n\r\n"),
        D("dav.get_new", "dav.get", "GET", "/docs/dav/new.txt", raw_len=True),
        D("dav.proppatch", "dav.proppatch", "PROPPATCH", "/docs/dav/new.txt", XMLH, PP_MTIME),
        D("dav.proppatch_other", "dav.proppatch", "PROPPATCH", "/docs/dav/new.txt", XMLH, PP_OTHER),
        D("dav.proppatch_bad", "dav.proppatch", "PROPPATCH", "/docs/dav/new.txt", XMLH, b"<x"),
        D("dav.copy", "dav.copy", "COPY", "/docs/dav/new.txt", [("Destination", "{url:dav:/docs/dav/copy.txt}")]),
        D("dav.copy_no_overwrite", "dav.copy", "COPY", "/docs/dav/new.txt",
          [("Destination", "{url:dav:/docs/dav/copy.txt}"), ("Overwrite", "F")]),
        D("dav.copy_overwrite", "dav.copy", "COPY", "/docs/dav/new.txt",
          [("Destination", "{url:dav:/docs/dav/copy.txt}"), ("Overwrite", "T")]),
        D("dav.copy_collection", "dav.copy", "COPY", "/docs/dav/", [("Destination", "{url:dav:/docs/dav2/}")]),
        D("dav.copy_no_dest", "dav.copy", "COPY", "/docs/dav/new.txt"),
        D("dav.copy_foreign_dest", "dav.copy", "COPY", "/docs/dav/new.txt",
          [("Destination", "http://evil.example/docs/x.txt")]),
        D("dav.copy_cross", "dav.copy", "COPY", "/docs/dav/new.txt", [("Destination", "{url:dav:/music/fromdocs.txt}")]),
        D("dav.move", "dav.move", "MOVE", "/docs/dav/copy.txt", [("Destination", "{url:dav:/docs/dav/moved.txt}")]),
        D("dav.move_missing", "dav.move", "MOVE", "/docs/dav/copy.txt", [("Destination", "{url:dav:/docs/dav/m2.txt}")]),
        D("dav.move_into_folder", "dav.move", "MOVE", "/docs/dav/moved.txt", [("Destination", "{url:dav:/docs/notes/moved.txt}")]),
        D("dav.move_folder", "dav.move", "MOVE", "/docs/dav/", [("Destination", "{url:dav:/docs/dav3/}")]),
        D("dav.move_dir", "dav.move", "MOVE", "/music/", [("Destination", "{url:dav:/music2/}")]),
        D("dav.move_cross", "dav.move", "MOVE", "/docs/notes/moved.txt", [("Destination", "{url:dav:/music/moved.txt}")]),
        D("dav.pf_after", "dav.propfind", "PROPFIND", "/docs/", [("Depth", "1")]),
        D("dav.lock", "dav.lock", "LOCK", "/docs/readme.txt", XMLH + [("Timeout", "Second-60")], LOCK),
        D("dav.unlock", "dav.lock", "UNLOCK", "/docs/readme.txt", [("Lock-Token", "<opaquelocktoken:nope>")]),
        D("dav.delete", "dav.delete", "DELETE", "/docs/dav3/new.txt"),
        D("dav.delete_again", "dav.delete", "DELETE", "/docs/dav3/new.txt"),
        D("dav.delete_folder", "dav.delete", "DELETE", "/docs/dav3/"),
        D("dav.delete_dir", "dav.delete", "DELETE", "/music/"),
        D("dav.delete_root", "dav.delete", "DELETE", "/"),
        D("dav.unknown_method", "dav.guard", "FROB", "/docs/"),
        D("dav.post", "dav.guard", "POST", "/docs/readme.txt", body=b""),
        D("dav.origin", "dav.guard", "PROPFIND", "/", [("Depth", "0"), ("Origin", "http://evil.example")]),
        D("dav.cross_site", "dav.guard", "GET", "/docs/readme.txt", [("Sec-Fetch-Site", "cross-site")]),
        D("dav.host_foreign", "dav.guard", "GET", "/docs/readme.txt", [("Host", "evil.example")]),
        D("dav.no_direct_header", "dav.guard", "GET", "/_okdisk/v1/stat?root=docs"),
    ])
    # ---------------- OKPhotos direct API ----------------
    R = {"root": "photos"}
    ID = {"root": "photos", "library": MARKER_LIB, "role": "working"}
    add([
        X("x.stat_discovery_nomarker", "direct.stat", "GET", "stat", R),
        X("x.file_marker_missing", "direct.file", "GET", "file", dict(R, path=".okphotos/root.json")),
        X("x.stat_identified_nomarker", "direct.stat", "GET", "stat", ID),
        X("x.no_root", "direct.guard", "GET", "stat", {}),
        X("x.unknown_root", "direct.guard", "GET", "stat", {"root": "nodir"}),
        X("x.unknown_op", "direct.guard", "GET", "frob", R),
        X("x.wrong_method", "direct.guard", "POST", "stat", R, body=b""),
        case("x.repeated_key", "direct.guard", "direct", "GET", "/_okdisk/v1/stat?root=photos&root=photos", list(DAPI)),
        case("x.encoded_op", "direct.guard", "direct", "GET", "/_okdisk/v1/st%61t?root=photos", list(DAPI)),
        X("x.unknown_key", "direct.guard", "GET", "stat", dict(R, zzz="1")),
        X("x.bad_library", "direct.guard", "GET", "stat", dict(R, library="XYZ", role="working")),
        X("x.bad_role", "direct.guard", "GET", "stat", dict(R, library=MARKER_LIB, role="boss")),
        X("x.header_twice", "direct.guard", "GET", "stat", R, headers=[("X-OKDisk-API", "1")]),
        X("x.origin", "direct.guard", "GET", "stat", R, headers=[("Origin", "http://evil.example")]),
        X("x.init_bad", "direct.init", "POST", "init", R, body=b"{}", ctype="application/json"),
        X("x.init_with_identity", "direct.init", "POST", "init", ID, body=marker(MARKER_LIB, "working")),
        X("x.init", "direct.init", "POST", "init", R, body=marker(MARKER_LIB, "working")),
        X("x.init_again", "direct.init", "POST", "init", R, body=marker(MARKER_LIB, "working")),
        X("x.stat_discovery", "direct.stat", "GET", "stat", R),
        X("x.file_marker", "direct.file", "GET", "file", dict(R, path=".okphotos/root.json"), raw_len=True),
        X("x.stat_root", "direct.stat", "GET", "stat", ID),
        X("x.stat_file", "direct.stat", "GET", "stat", dict(ID, path="cover.png")),
        X("x.stat_folder", "direct.stat", "GET", "stat", dict(ID, path="2024/trip")),
        X("x.stat_missing", "direct.stat", "GET", "stat", dict(ID, path="nope.png")),
        X("x.stat_bad_path", "direct.stat", "GET", "stat", dict(ID, path="a//b")),
        X("x.stat_wrong_lib", "direct.stat", "GET", "stat", dict(ID, library=PREV_LIB)),
        X("x.stat_wrong_role", "direct.stat", "GET", "stat", dict(ID, role="backup")),
        X("x.file", "direct.file", "GET", "file", dict(ID, path="2024/cat.jpg"), raw_len=True),
        X("x.file_missing", "direct.file", "GET", "file", dict(ID, path="2024/dog.jpg")),
        X("x.file_folder", "direct.file", "GET", "file", dict(ID, path="2024")),
        X("x.file_range", "direct.file", "GET", "file", dict(ID, path="cover.png"),
          headers=[("Range", "bytes=0-9")], raw_len=True),
        X("x.hash", "direct.hash", "GET", "hash", dict(ID, path="cover.png")),
        X("x.hash_missing", "direct.hash", "GET", "hash", dict(ID, path="nope.png")),
        X("x.walk", "direct.walk", "GET", "walk", ID),
        X("x.walk_sub", "direct.walk", "GET", "walk", dict(ID, path="2024")),
        X("x.walk_file", "direct.walk", "GET", "walk", dict(ID, path="cover.png")),
        X("x.mkdir", "direct.mkdir", "POST", "mkdir", dict(ID, path="thumbs/ab")),
        X("x.mkdir_again", "direct.mkdir", "POST", "mkdir", dict(ID, path="thumbs/ab")),
        X("x.mkdir_marker", "direct.mkdir", "POST", "mkdir", dict(ID, path=".okphotos/root.json")),
        X("x.put", "direct.put", "POST", "put", dict(ID, path="thumbs/ab/one.jpg"), body=b"jpeg-ish"),
        X("x.put_again", "direct.put", "POST", "put", dict(ID, path="thumbs/ab/one.jpg"), body=b"jpeg-ish"),
        X("x.put_case", "direct.put", "POST", "put", dict(ID, path="thumbs/ab/ONE.jpg"), body=b"x"),
        X("x.put_noparent", "direct.put", "POST", "put", dict(ID, path="nope/one.jpg"), body=b"x"),
        X("x.put_marker", "direct.put", "POST", "put", dict(ID, path=".okphotos/root.json"), body=b"{}"),
        X("x.put_nolength", "direct.put", "POST", "put", dict(ID, path="thumbs/ab/nolen.jpg")),
        X("x.put_empty", "direct.put", "POST", "put", dict(ID, path="thumbs/ab/empty.jpg"), body=b""),
        X("x.put_chunked", "direct.put", "POST", "put", dict(ID, path="thumbs/ab/ch.jpg"),
          body=b"1\r\nx\r\n0\r\n\r\n", headers=[("Transfer-Encoding", "chunked")]),
        X("x.replace_not_previews", "direct.replace", "POST", "replace",
          dict(ID, path="thumbs/ab/one.jpg"), body=b"x"),
        X("x.batch_paths", "direct.batch", "POST", "batch", ID,
          body=jb({"paths": ["cover.png", "thumbs/ab/one.jpg", "nope.jpg", "2024"]}), ctype="application/json"),
        X("x.batch_names", "direct.batch", "POST", "batch", ID,
          body=jb({"directory": "2024", "names": ["cat.jpg", "zzz.jpg"]}), ctype="application/json"),
        X("x.batch_range", "direct.batch", "POST", "batch", ID,
          body=jb({"directory": "thumbs/ab", "from": "", "to": "z", "limit": 1}), ctype="application/json"),
        X("x.batch_bad", "direct.batch", "POST", "batch", ID, body=jb({"paths": []}), ctype="application/json"),
        X("x.batch_two_forms", "direct.batch", "POST", "batch", ID,
          body=jb({"paths": ["a"], "directory": ""}), ctype="application/json"),
        X("x.batch_with_path", "direct.batch", "POST", "batch", dict(ID, path="x"),
          body=jb({"paths": ["cover.png"]}), ctype="application/json"),
        X("x.batch_missing_dir", "direct.batch", "POST", "batch", ID,
          body=jb({"directory": "zz", "from": "", "to": "z", "limit": 3}), ctype="application/json"),
        X("x.batch_get", "direct.batch", "GET", "batch", ID),
        X("x.rename", "direct.rename", "POST", "rename", dict(ID, path="thumbs/ab/one.jpg", to="thumbs/ab/two.jpg")),
        X("x.rename_missing", "direct.rename", "POST", "rename", dict(ID, path="thumbs/ab/one.jpg", to="thumbs/ab/three.jpg")),
        X("x.rename_no_to", "direct.rename", "POST", "rename", dict(ID, path="thumbs/ab/two.jpg")),
        X("x.rename_exists", "direct.rename", "POST", "rename", dict(ID, path="thumbs/ab/two.jpg", to="thumbs/ab/empty.jpg")),
        X("x.rename_case", "direct.rename", "POST", "rename", dict(ID, path="thumbs/ab/two.jpg", to="thumbs/ab/TWO.jpg")),
        X("x.remove", "direct.remove", "POST", "remove", dict(ID, path="thumbs/ab/empty.jpg")),
        X("x.remove_missing", "direct.remove", "POST", "remove", dict(ID, path="thumbs/ab/empty.jpg")),
        X("x.remove_folder", "direct.remove", "POST", "remove", dict(ID, path="thumbs/ab")),
        X("x.rmdir_nonempty", "direct.rmdir", "POST", "rmdir", dict(ID, path="thumbs/ab")),
        X("x.rmdir_root", "direct.rmdir", "POST", "rmdir", ID),
        X("x.walk_after", "direct.walk", "GET", "walk", dict(ID, path="thumbs")),
        act("dav_mkcol", path="/music/lib/"),
        X("x.prev_init", "direct.init", "POST", "init", {"root": "music/lib"}, body=marker(PREV_LIB, "previews")),
        X("x.prev_mkdir", "direct.mkdir", "POST", "mkdir",
          {"root": "music/lib", "library": PREV_LIB, "role": "previews", "path": "thumbnails/" + "ab"}),
        X("x.replace_create", "direct.replace", "POST", "replace",
          {"root": "music/lib", "library": PREV_LIB, "role": "previews", "path": "thumbnails/ab/" + "ab" + "0" * 62 + ".jpg"},
          body=b"v1"),
        X("x.replace_again", "direct.replace", "POST", "replace",
          {"root": "music/lib", "library": PREV_LIB, "role": "previews", "path": "thumbnails/ab/" + "ab" + "0" * 62 + ".jpg"},
          body=b"version two"),
        X("x.replace_bad_name", "direct.replace", "POST", "replace",
          {"root": "music/lib", "library": PREV_LIB, "role": "previews", "path": "thumbnails/ab/x.jpg"}, body=b"x"),
        X("x.replace_file", "direct.file", "GET", "file",
          {"root": "music/lib", "library": PREV_LIB, "role": "previews", "path": "thumbnails/ab/" + "ab" + "0" * 62 + ".jpg"},
          raw_len=True),
        X("x.prev_walk", "direct.walk", "GET", "walk", {"root": "music/lib", "library": PREV_LIB, "role": "previews"}),
    ])
    # ---------------- read-only share / writes not opted in ----------------
    add([
        act("readonly", on=True),
        D("ro.options", "dav.options", "OPTIONS", "/docs/"),
        D("ro.put", "dav.put", "PUT", "/docs/ro.txt", body=b"x"),
        D("ro.mkcol", "dav.mkcol", "MKCOL", "/docs/ro/"),
        D("ro.delete", "dav.delete", "DELETE", "/docs/readme.txt"),
        D("ro.get", "dav.get", "GET", "/docs/readme.txt", raw_len=True),
        D("ro.propfind", "dav.propfind", "PROPFIND", "/docs/", [("Depth", "0")]),
        X("ro.x_put", "direct.put", "POST", "put", dict(ID, path="thumbs/ab/ro.jpg"), body=b"x"),
        X("ro.x_stat", "direct.stat", "GET", "stat", ID),
        X("ro.x_batch", "direct.batch", "POST", "batch", ID, body=jb({"paths": ["cover.png"]}),
          ctype="application/json"),
        act("readonly", on=False),
        D("rw.put_again", "dav.put", "PUT", "/docs/rw.txt", body=b"x"),
        A("status.final", "api.status", "GET", "/api/status"),
        A("jobs.final", "api.jobs", "GET", "/api/jobs"),
    ])
    return out


# ---------------------------------------------------------------------------------------------
# Lifecycle
# ---------------------------------------------------------------------------------------------
def start_go(side, args):
    os.makedirs(os.path.dirname(side.log), exist_ok=True)
    log = open(side.log, "wb")
    p = subprocess.Popen([args.okdiskd, "--state", side.root + "/state", "--service-dir",
                          side.root + "/service", "--cli", args.cli, "--admin-port", "0",
                          "--shutdown-grace", "5"],
                         stdout=subprocess.PIPE, stderr=log, env=side.env, cwd=side.root,
                         start_new_session=True)
    side.proc = p
    line = p.stdout.readline().decode()
    m = re.search(r"http://127\.0\.0\.1:(\d+)/", line)
    if not m:
        raise RuntimeError("okdiskd did not start: %r (see %s)" % (line, side.log))
    port = int(m.group(1))
    side.ports = {"admin": port}
    for fam, path, extra in (("files", "/api/listener", {}), ("dav", "/api/share", {"writable": True})):
        for _ in range(8):
            p2 = free_port()
            r = side.admin("PUT", path, dict({"enabled": True, "host": "127.0.0.1", "port": p2}, **extra))
            if r.status == 200 and ((r.json or {}).get("status") or {}).get("running"):
                side.ports[fam] = p2
                break
        else:
            raise RuntimeError("cannot enable %s on 127.0.0.1: %s" % (path, r.body[:300]))
    side.ports["direct"] = side.ports["dav"]


def start_native(side, args):
    os.makedirs(os.path.dirname(side.log), exist_ok=True)
    log = open(side.log, "wb")
    p = subprocess.Popen([args.native, "--fixture", side.root, "--cli", args.cli, "--port", "0",
                          "--shutdown-grace-ms", "5000"],
                         stdout=subprocess.PIPE, stderr=log, env=side.env, cwd=side.root,
                         start_new_session=True)
    side.proc = p
    line = p.stdout.readline().decode()
    m = re.match(r"http://127\.0\.0\.1:(\d+)/", line)
    if not m:
        raise RuntimeError("okdisk-native did not start: %r (see %s)" % (line, side.log))
    port = int(m.group(1))
    side.ports = {k: port for k in ("admin", "files", "dav", "direct")}


def set_native_writable(side, on):
    m = os.path.join(side.root, ".okdisk-dav-writable")
    if on:
        fd = os.open(m, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
        os.write(fd, b"okdisk-dav-writable-fixture 1\n")
        os.close(fd)
    elif os.path.lexists(m):
        os.unlink(m)


def stop(side):
    if not side.proc:
        return None
    if side.proc.poll() is None:
        side.proc.send_signal(signal.SIGTERM)
        try:
            side.proc.wait(20)
        except subprocess.TimeoutExpired:
            os.killpg(side.proc.pid, signal.SIGKILL)
            side.proc.wait(5)
            return "killed"
    return side.proc.returncode


def wait_jobs(side, timeout=120):
    end = time.time() + timeout
    while time.time() < end:
        r = side.admin("GET", "/api/jobs")
        if r.status == 200 and r.json and not r.json.get("running"):
            return True
        time.sleep(0.1)
    return False


def do_action(a, sides, results):
    g, n = sides
    if a["action"] == "seed":
        for s in sides:
            s.seed()
    elif a["action"] == "wait_jobs":
        for s in sides:
            if not wait_jobs(s):
                results["setup_errors"].append("%s: job did not finish" % s.name)
    elif a["action"] == "mkdir_store":
        for s in sides:
            os.mkdir(os.path.join(s.root, "stores", a["name"]), 0o700)
    elif a["action"] == "dav_mkcol":
        for s in sides:
            r = s.request("dav", "MKCOL", a["path"])
            if r.status != 201:
                results["setup_errors"].append("%s: MKCOL %s -> %s" % (s.name, a["path"], r.status))
    elif a["action"] == "readonly":
        r = g.admin("PUT", "/api/share", {"enabled": True, "host": "127.0.0.1",
                                         "port": g.ports["dav"], "writable": not a["on"]})
        if r.status != 200:
            results["setup_errors"].append("go: share writable toggle -> %s" % r.status)
        set_native_writable(n, not a["on"])
    else:
        raise KeyError(a["action"])


def run_case(c, sides, results):
    rs = []
    for s in sides:
        try:
            path = s.expand(c["path"])
            hdrs = [(k, s.expand(v)) for k, v in c["headers"]]
        except KeyError as e:
            # A placeholder this side cannot resolve (an earlier step diverged): reported, and
            # the request is not sent on this side.
            results["setup_errors"].append("%s: %s: %s" % (s.name, c["id"], e))
            rs.append(Resp(0, [], b"", error="unresolved %s" % e))
            continue
        body = c["body"]
        if isinstance(body, bytes) and b"{" in body:
            body = s.expand(body.decode("utf-8", "surrogateescape")).encode("utf-8", "surrogateescape")
        r = s.request(c["family"], c["method"], path, hdrs, body)
        rs.append(r)
        cap = c.get("capture")
        if cap and r.json is not None:
            caps = cap if isinstance(cap, list) else [cap]
            for name, getter in caps:
                try:
                    s.vars[name] = getter(r.json) if callable(getter) else r.json[getter]
                except (KeyError, IndexError, TypeError):
                    results["setup_errors"].append("%s: capture %s failed in %s" % (s.name, name, c["id"]))
        if c["id"] == "dav.get" and r.header("etag"):
            s.vars["etag"] = r.header("etag")
    g, n = rs
    if results.get("_raw"):
        for s, r in zip(sides, rs):
            with open(os.path.join(results["_raw"], "%s.%s.txt" % (c["id"], s.name)), "wb") as f:
                f.write(("%s %s\n%s %s\n" % (c["method"], c["path"], r.status, r.error or "")).encode())
                for k, v in r.headers:
                    f.write(("%s: %s\n" % (k, v)).encode())
                f.write(b"\n" + r.body[:65536])
    diffs = compare(c, sides[0], sides[1], g, n)
    return g, n, diffs


def gcode(r):
    if isinstance(r.json, dict):
        return r.json.get("error")
    return None


def scan_go_routes():
    """Literal routes in the Go sources that the catalog does not name (route drift)."""
    known = set()
    for _, _, p in ROUTES.values():
        known.update(re.findall(r"/(?:api|admin|v1|_okdisk)[A-Za-z0-9_/.<>-]*", p))
    found = {}
    src = os.path.join(REPO, "linux", "server")
    for fn in sorted(os.listdir(src)):
        if not fn.endswith(".go") or fn.endswith("_test.go"):
            continue
        text = open(os.path.join(src, fn), encoding="utf-8").read()
        for m in re.finditer(r'"(/(?:api|admin)/[A-Za-z0-9_/.-]*)"', text):
            found.setdefault(m.group(1).rstrip("/"), fn)
    actions = set()
    text = open(os.path.join(src, "pool_lifecycle.go"), encoding="utf-8").read() + \
        open(os.path.join(src, "pool_disks.go"), encoding="utf-8").read()
    for m in re.finditer(r'action == "([a-z/-]+)"', text):
        actions.add(m.group(1))
    kinds = set(re.findall(r'"([a-z]+)":\s*\{"', open(os.path.join(src, "files.go"), encoding="utf-8").read()))
    dtext = open(os.path.join(REPO, "linux", "dav", "direct.go"), encoding="utf-8").read()
    ops = set()
    sw = dtext[dtext.index("switch op {"):]
    sw = sw[:sw.index("default:")]
    for m in re.finditer(r'case ((?:"[a-z]+",?\s*)+):', sw):
        ops.update(re.findall(r'"([a-z]+)"', m.group(1)))
    unknown = []
    catalog_text = json.dumps(ROUTES)
    for lit, fn in sorted(found.items()):
        if lit.rstrip("/") and lit not in catalog_text and lit.rstrip("/") not in catalog_text:
            unknown.append("%s (%s)" % (lit, fn))
    for a in sorted(actions):
        if "/api/pools/<id>/" + a not in catalog_text and a not in ("", "drain/cancel") \
                and ("/" + a) not in catalog_text:
            unknown.append("/api/pools/<id>/%s (pool action)" % a)
    for k in sorted(kinds):
        if k not in ("health", "dirs", "dir", "browse", "capacity", "folders", "list", "file",
                     "move", "transfer", "rmdir", "attrs"):
            unknown.append("/v1 route kind %s (files.go)" % k)
    for o in sorted(ops):
        if "direct." + o not in ROUTES:
            unknown.append("/_okdisk/v1/%s (direct.go)" % o)
    return unknown


def git(*a):
    try:
        return subprocess.run(["git", "-C", REPO] + list(a), capture_output=True, text=True,
                              timeout=20).stdout.strip()
    except OSError:
        return ""


def main():
    ap = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    ap.add_argument("--build-dir", default=os.path.join(REPO, "build"))
    ap.add_argument("--out", help="results JSON (default: RUN/results.json)")
    ap.add_argument("--keep", action="store_true", help="keep the scratch run directory")
    ap.add_argument("--only", help="regex on case ids")
    ap.add_argument("--no-strict", action="store_true", help="exit 0 even with mismatches")
    ap.add_argument("--verbose", "-v", action="store_true")
    ap.add_argument("--raw", action="store_true", help="also write every reply to RUN/raw/")
    ap.add_argument("--compact", help="also write a compact summary JSON (no per-diff detail)")
    ap.add_argument("--baseline", help="earlier results JSON: report new and resolved diff groups")
    args = ap.parse_args()
    b = os.path.abspath(args.build_dir)
    args.cli = os.path.join(b, "okdiskctl")
    args.okdiskd = os.path.join(b, "okdiskd")
    args.native = os.path.join(b, "okdisk-native")
    for p in (args.cli, args.okdiskd, args.native):
        if not os.access(p, os.X_OK):
            sys.exit("compat: missing %s (build it first: see native/compat/wire/README.md)" % p)
    with open(args.native, "rb") as f:
        nb = f.read()
    if b"runtime.gopanic" in nb or b"go.buildid" in nb or b"\xff Go buildinf:" in nb:
        sys.exit("compat: %s contains Go" % args.native)

    base = os.path.join(b, "compat-wire")
    os.makedirs(base, exist_ok=True)
    run = tempfile.mkdtemp(prefix="run.", dir=base)
    home = os.path.join(run, "home")
    tmp = os.path.join(run, "tmp")
    os.mkdir(home, 0o700)
    os.mkdir(tmp, 0o700)
    env = {"HOME": home, "PATH": "/usr/bin:/bin", "LANG": "C.UTF-8", "LC_ALL": "C.UTF-8",
           "TMPDIR": tmp, "XDG_CONFIG_HOME": os.path.join(home, ".config"),
           "XDG_CACHE_HOME": os.path.join(home, ".cache"), "XDG_DATA_HOME": os.path.join(home, ".local/share")}
    sides = [Side("go", run, args.cli, env), Side("native", run, args.cli, env)]
    results = {"format": FORMAT, "setup_errors": []}
    if args.raw:
        results["_raw"] = os.path.join(run, "raw")
        os.mkdir(results["_raw"])
    t0 = time.time()
    exit_codes = {}
    try:
        for s in sides:
            os.mkdir(os.path.dirname(s.root), 0o700)
            subprocess.run(["sh", os.path.join(REPO, "pilot", "fixture.sh"), s.root, args.cli],
                           env=env, check=True, capture_output=True)
        set_native_writable(sides[1], True)
        start_go(sides[0], args)
        start_native(sides[1], args)
        for s in sides:
            s.seed()
        rows = []
        only = re.compile(args.only) if args.only else None
        for c in cases():
            if "action" in c:
                do_action(c, sides, results)
                continue
            if only and not only.search(c["id"]):
                continue
            g, n, diffs = run_case(c, sides, results)
            row = {"id": c["id"], "route": c["route"], "family": ROUTES[c["route"]][0],
                   "req": "%s %s" % (c["method"], c["path"]),
                   "go": [g.status, gcode(g)], "native": [n.status, gcode(n)]}
            fail = [d for d in diffs if d["prio"] <= 3]
            row["result"] = "match" if not diffs else ("mismatch" if fail else "info")
            if diffs:
                row["diffs"] = [{"p": d["prio"], "k": d["kind"], "at": d["where"],
                                 "go": clip(d["go"]), "native": clip(d["native"])} for d in diffs]
            rows.append(row)
            if args.verbose:
                print("%-8s %-34s go=%s native=%s" % (row["result"], c["id"], row["go"], row["native"]))
    finally:
        for s in sides:
            try:
                exit_codes[s.name] = stop(s)
            except Exception as e:  # noqa: BLE001 - report, never hide
                exit_codes[s.name] = "stop failed: %s" % e
    # ---- aggregate ----
    groups = {}
    for r in rows:
        for d in r.get("diffs", []):
            at = re.sub(r"\[\d+\]", "[]", d["at"])
            at = re.sub(r"^/responses/.*?/((?:[a-z-]+)(?:/status|/value)?)$", r"/responses/*/\1", at) \
                if r["family"] == "dav" and at.startswith("/responses/") else at
            if d["k"] == "header":
                key = (d["p"], "header", at, d["go"], d["native"])
            elif d["k"] in ("status", "error_code"):
                key = (d["p"], d["k"], r["route"], d["go"], d["native"])
            else:
                key = (d["p"], d["k"], r["route"] + " " + at, None, None)
            g = groups.setdefault(key, {"p": d["p"], "kind": d["k"], "where": key[2],
                                        "go": d["go"], "native": d["native"], "n": 0, "cases": []})
            g["n"] += 1
            if len(g["cases"]) < 6:
                g["cases"].append(r["id"])
    diffgroups = sorted(groups.values(), key=lambda x: (x["p"], -x["n"], x["kind"], x["where"]))
    fam = {}
    for r in rows:
        f = fam.setdefault(r["family"], {"cases": 0, "match": 0, "mismatch": 0, "info": 0,
                                         "status_match": 0})
        f["cases"] += 1
        f[r["result"]] += 1
        f["status_match"] += r["go"][0] == r["native"][0]
    covered = sorted({r["route"] for r in rows})
    counts = {"cases": len(rows), "match": sum(r["result"] == "match" for r in rows),
              "mismatch": sum(r["result"] == "mismatch" for r in rows),
              "info": sum(r["result"] == "info" for r in rows),
              "status_match": sum(r["go"][0] == r["native"][0] for r in rows),
              "no_p1_p2": sum(not any(d["p"] <= 2 for d in r.get("diffs", [])) for r in rows),
              "by_priority": {str(p): sum(1 for r in rows if any(d["p"] == p for d in r.get("diffs", [])))
                              for p in (1, 2, 3, 4)},
              "diff_groups": len(diffgroups)}
    results.update({
        "meta": {"commit": git("rev-parse", "HEAD"), "main": git("rev-parse", "main"),
                 "dirty": bool(git("status", "--porcelain", "--untracked-files=no")),
                 "date": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
                 "seconds": round(time.time() - t0, 1),
                 "binaries": {os.path.basename(p): sha256_file(p)[:16]
                              for p in (args.okdiskd, args.native, args.cli)},
                 "go_ports": sides[0].ports, "native_port": sides[1].ports.get("admin"),
                 "exit_codes": exit_codes, "run_dir": os.path.relpath(run, REPO)},
        "priorities": {"1": "status code differs", "2": "error code / payload differs",
                       "3": "header or error message differs", "4": "order only (info)"},
        "normalisers": NORMALISERS,
        "counts": counts,
        "families": fam,
        "coverage": {"routes": len(ROUTES), "covered": len(covered),
                     "uncovered": sorted(set(ROUTES) - set(covered)),
                     "uncataloged_go_routes": scan_go_routes(), "native_only": NATIVE_ONLY},
        "differences": diffgroups,
        "cases": rows,
    })
    if args.out and not args.keep:
        shutil.rmtree(run, ignore_errors=True)  # results live elsewhere; drop the scratch run
        results["meta"]["run_dir"] = None
    results.pop("_raw", None)

    def gkey(g):
        return "P%d|%s|%s|%s|%s" % (g["p"], g["kind"], g["where"], g["go"], g["native"])
    if args.baseline:
        with open(args.baseline) as f:
            base = {gkey(g) for g in json.load(f).get("differences", [])}
        now = {gkey(g) for g in diffgroups}
        results["baseline"] = {"file": args.baseline, "new": sorted(now - base),
                               "resolved": sorted(base - now)}
    out = args.out or os.path.join(run, "results.json")
    with open(out, "w") as f:
        json.dump(results, f, indent=1, sort_keys=False)
        f.write("\n")
    if args.compact:
        compact = {k: results[k] for k in ("format", "meta", "counts", "families", "coverage",
                                           "priorities", "setup_errors") if k in results}
        compact["baseline"] = results.get("baseline")
        compact["differences"] = [dict(g, go=clip(g["go"], 100), native=clip(g["native"], 100))
                                  for g in diffgroups]
        compact["cases"] = [[r["id"], r["route"], r["go"][0], r["go"][1], r["native"][0],
                             r["native"][1], r["result"], len(r.get("diffs", [])),
                             min([d["p"] for d in r.get("diffs", [])] or [0])] for r in rows]
        compact["case_columns"] = ["id", "route", "go_status", "go_error", "native_status",
                                   "native_error", "result", "diffs", "top_priority"]
        with open(args.compact, "w") as f:
            json.dump(compact, f, separators=(",", ":"))
            f.write("\n")
    # ---- console summary ----
    print("compat-wire: %d cases, %d match, %d mismatch, %d info; status equal in %d; "
          "no status/payload diff in %d; %d diff groups"
          % (counts["cases"], counts["match"], counts["mismatch"], counts["info"],
             counts["status_match"], counts["no_p1_p2"], counts["diff_groups"]))
    for k, v in sorted(fam.items()):
        print("  %-7s %3d cases  %3d match  %3d mismatch  status equal %d" %
              (k, v["cases"], v["match"], v["mismatch"], v["status_match"]))
    print("  coverage: %d/%d routes; uncataloged Go routes: %d; setup errors: %d"
          % (len(covered), len(ROUTES), len(results["coverage"]["uncataloged_go_routes"]),
             len(results["setup_errors"])))
    for g in diffgroups[:40]:
        print("  P%d %-11s %-44s x%-3d go=%s native=%s" % (g["p"], g["kind"], clip(g["where"], 44),
                                                          g["n"], clip(g["go"], 50), clip(g["native"], 50)))
    if args.baseline:
        print("  baseline: %d new, %d resolved diff groups" % (len(results["baseline"]["new"]),
                                                             len(results["baseline"]["resolved"])))
    print("results: %s" % os.path.relpath(out, os.getcwd()))
    bad = counts["mismatch"] or results["setup_errors"] or results["coverage"]["uncataloged_go_routes"]
    sys.exit(0 if (not bad or args.no_strict) else 1)


if __name__ == "__main__":
    main()

#!/usr/bin/env python3
"""Native DAV acceptance tests; only child listeners on 127.0.0.1 and scratch state.

Run from the repository root (Python stdlib only):
    make build-core native-dav
    python3 -I -B linux/tests/native_dav_writable.py -v

OKDISK_CLI and OKDISK_DAV can override the paths to locally built binaries.
FixtureSmokeTest can run with just okdiskctl. Missing server is an error, not
an acceptance pass. Protocol expectations follow RFC 4918 where applicable.
"""

from dataclasses import dataclass
from http.client import parse_headers
import os
from pathlib import Path
import re
import socket
import subprocess
import sys
import time
import unittest
from urllib.parse import unquote, urlsplit
import xml.etree.ElementTree as ET

sys.path.insert(0, str(Path(__file__).resolve().parent))
from core_cli_test import CLI, Env, sha  # noqa: E402

ROOT = Path(__file__).resolve().parents[2]
DAV = Path(os.environ.get("OKDISK_DAV", ROOT / "build/okdisk-dav")).resolve()
HOST = "127.0.0.1"
FILE = "/docs/report.txt"
ORIGINAL = b"original report\n"
NS = "{DAV:}"
TEST_NS = "{urn:okdisk:test}"
LOCK_INFO = (
    b'<D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope>'
    b'<D:locktype><D:write/></D:locktype><D:owner>loopback test</D:owner></D:lockinfo>'
)
XML = {"Content-Type": "application/xml; charset=utf-8"}
REFUSED = (403, 405)  # hiding a method or explicitly forbidding it are both safe


def patch(properties):
    return (f'<D:propertyupdate xmlns:D="DAV:" xmlns:T="urn:okdisk:test">{properties}'
            '</D:propertyupdate>').encode()


SET_NOTE = patch('<D:set><D:prop><T:note>First &amp; second</T:note></D:prop></D:set>')


@dataclass
class Response:
    status: int
    headers: object
    body: bytes = b""


def read_response(stream, method):
    # http.client normally consumes 100 on behalf of the caller. Read the
    # status line ourselves so the test can check it *before* sending a body.
    line = stream.readline(65537)
    match = re.fullmatch(rb"HTTP/1\.[01] ([1-5][0-9]{2})(?: [^\r\n]*)?\r\n", line)
    if not match:
        raise AssertionError(f"invalid or missing HTTP response: {line!r}")
    status = int(match[1])
    headers = parse_headers(stream)

    def exact(length):
        data = stream.read(length)
        if len(data) != length:
            raise AssertionError(f"truncated HTTP response: {len(data)} of {length} bytes")
        return data

    body = b""
    if status >= 200 and status not in (204, 304) and method != "HEAD":
        if headers.get("Transfer-Encoding", "").lower() == "chunked":
            chunks = []
            while True:
                size = int(stream.readline(65537).split(b";", 1)[0], 16)
                if not size:
                    parse_headers(stream)  # drain trailers, including the closing CRLF
                    break
                chunks.append(exact(size))
                if exact(2) != b"\r\n":
                    raise AssertionError("missing chunk terminator")
            body = b"".join(chunks)
        elif "Content-Length" in headers:
            body = exact(int(headers["Content-Length"]))
        else:
            body = stream.read()  # we request Connection: close
    return Response(status, headers, body)


class ReplicaFixture(unittest.TestCase):
    def setUp(self):
        if not os.access(CLI, os.X_OK):
            self.fail(f"Missing executable {CLI}; run make build-core or set OKDISK_CLI")
        self.env = Env(self, nstores=2)
        self.addCleanup(self.env.cleanup)
        self.env.register_all()
        self.dir_id = self.env.mkdir("docs", 2)["id"]
        self.env.mkdir("other", 2)
        self.env.put(self.dir_id, "report.txt", ORIGINAL, expect=True)

    def core_bytes(self, path, expected):
        code, doc, data = self.env.get(self.dir_id, path)
        self.assertEqual(code, 0, doc)
        self.assertEqual(data, expected)

    def bins(self):
        return self.env.ok("trash-list")["items"]

    def generation(self):
        return self.env.dir_status(self.dir_id)["generation"]


class FixtureSmokeTest(ReplicaFixture):
    def test_real_two_replica_fixture(self):
        self.assertCountEqual(self.env.dir_status(self.dir_id)["stores"], self.env.ids)
        for store in self.env.paths:
            self.assertEqual(Path(self.env.obj_path(store, sha(ORIGINAL))).read_bytes(), ORIGINAL)
        self.core_bytes("report.txt", ORIGINAL)
        self.assertEqual(self.bins(), [])
        self.assertTrue(self.env.ok("check")["healthy"])


class NativeDAV(ReplicaFixture):
    writable = False

    def setUp(self):
        if not DAV.is_file() or not os.access(DAV, os.X_OK):
            self.fail(f"Missing executable {DAV}; run make native-dav or set OKDISK_DAV")
        super().setUp()
        # Let the child bind its own ephemeral port. Use only the port announced
        # by this child; a reserve-and-release socket would race other listeners.
        argv = [str(DAV), "--state", self.env.state, "--host", HOST, "--port", "0"]
        if self.writable:
            argv.append("--writable")
        log = Path(self.env.root) / "native-dav.log"
        with log.open("wb") as output:
            self.proc = subprocess.Popen(argv, stdout=output, stderr=subprocess.STDOUT)
        self.addCleanup(self.stop_server)
        deadline = time.monotonic() + 8
        while time.monotonic() < deadline and self.proc.poll() is None:
            ready = re.search(r"^DAV listening on 127\.0\.0\.1:([1-9][0-9]*)$",
                              log.read_text(errors="replace"), re.MULTILINE)
            if ready:
                self.port = int(ready[1])
                self.authority = f"{HOST}:{self.port}"
                return
            time.sleep(0.03)
        self.fail(f"Native DAV did not start (exit={self.proc.poll()}): {log.read_text(errors='replace')}")

    def stop_server(self):
        if self.proc.poll() is None:
            self.proc.terminate()
        try:
            self.proc.wait(timeout=3)
        except subprocess.TimeoutExpired:
            self.proc.kill()
            self.proc.wait(timeout=3)

    def url(self, path):
        return f"http://{self.authority}{path}"

    def request(self, method, path, expected, *, headers=None, body=None, chunks=None, interim=None):
        """interim=True requires a 100; False withholds the body and requires a final rejection."""
        fields = {"Host": self.authority, "Connection": "close", "User-Agent": "okdisk-native-dav-test"}
        fields.update(headers or {})
        if chunks is not None:
            assert body is None
            fields["Transfer-Encoding"] = "chunked"
            payload = b"".join(f"{len(c):X}\r\n".encode() + c + b"\r\n" for c in chunks) + b"0\r\n\r\n"
        else:
            payload = body or b""
            fields["Content-Length"] = str(len(payload))
        if interim is not None:
            fields["Expect"] = "100-continue"
        head = (f"{method} {path} HTTP/1.1\r\n" + "".join(f"{k}: {v}\r\n" for k, v in fields.items())
                + "\r\n").encode("ascii")
        label = f"{method} {path} ({headers or {}})"
        try:
            with socket.create_connection((HOST, self.port), timeout=5) as conn, conn.makefile("rb") as stream:
                if interim is None:
                    conn.sendall(head + payload)
                else:
                    conn.sendall(head)
                response = read_response(stream, method)
                if interim is True:
                    self.assertEqual(response.status, 100, f"{label}: {response}")
                    conn.sendall(payload)
                    response = read_response(stream, method)
        except OSError as exc:
            self.fail(f"{label}: {exc}")
        if isinstance(expected, int):
            expected = (expected,)
        self.assertIn(response.status, expected, f"{label}: {response.status} {response.body[:400]!r}")
        return response

    def contents(self, path, expected):
        self.assertEqual(self.request("GET", path, 200).body, expected, path)

    def transfer(self, method, src, dst, expected, *, overwrite="T", **headers):
        fields = {"Destination": self.url(dst), "Overwrite": overwrite, **headers}
        return self.request(method, src, expected, headers=fields)

    def propfind(self, path, selector, depth="0"):
        body = f'<D:propfind xmlns:D="DAV:" xmlns:T="urn:okdisk:test">{selector}</D:propfind>'.encode()
        response = self.request("PROPFIND", path, 207, headers={**XML, "Depth": depth}, body=body)
        return ET.fromstring(response.body)

    def propstats(self, root, path):
        self.assertEqual(root.tag, NS + "multistatus")
        matches = [r for r in root.findall(NS + "response")
                   if unquote(urlsplit(r.findtext(NS + "href", "")).path).rstrip("/") == path.rstrip("/")]
        self.assertEqual(len(matches), 1, ET.tostring(root))
        result = {}
        for group in matches[0].findall(NS + "propstat"):
            status = int(group.findtext(NS + "status").split()[1])
            for prop in group.find(NS + "prop"):
                self.assertNotIn(prop.tag, result)
                result[prop.tag] = (status, prop)
        return result

    def lock(self, path, expected=200, timeout="Second-120"):
        response = self.request("LOCK", path, expected,
                                headers={**XML, "Depth": "0", "Timeout": timeout}, body=LOCK_INFO)
        token = response.headers.get("Lock-Token", "")
        self.assertRegex(token, r"^<[^<>:\s]+:[^<>\s]+>$")
        active = self.active_lock(response)
        self.assertEqual(active.findtext(f"{NS}locktoken/{NS}href"), token[1:-1])
        return token

    def active_lock(self, response):
        active = ET.fromstring(response.body).find(f".//{NS}activelock")
        self.assertIsNotNone(active, response.body)
        return active

    def assert_no_admin(self):
        # Use only the DAV child listener; no separate admin server is started.
        for path in ("/v1/admin", "/v1/admin/status"):
            with self.subTest(path=path):
                self.request("GET", path, (403, 404, 405))
                self.request("PROPFIND", path, (403, 404, 405), headers={"Depth": "0"})


class SafeDefaultTest(NativeDAV):
    def test_every_dav_write_method_refused_without_flag(self):
        generation = self.generation()
        requests = (
            ("PUT", FILE, {}, b"replaced"),
            ("PUT", "/docs/new.txt", {}, b"new"),
            ("MKCOL", "/docs/new-folder", {}, b""),
            ("DELETE", FILE, {}, b""),
            ("COPY", FILE, {"Destination": self.url("/docs/copy.txt")}, b""),
            ("MOVE", FILE, {"Destination": self.url("/docs/moved.txt")}, b""),
            ("LOCK", FILE, {**XML, "Depth": "0"}, LOCK_INFO),
            ("UNLOCK", FILE, {"Lock-Token": "<opaquelocktoken:11111111-1111-4111-8111-111111111111>"}, b""),
            ("PROPPATCH", FILE, XML, SET_NOTE),
        )
        for method, path, headers, body in requests:
            with self.subTest(method=method, path=path):
                r = self.request(method, path, REFUSED, headers=headers, body=body)
                self.assertNotIn("Lock-Token", r.headers)
        self.request("PUT", FILE, REFUSED, body=b"not sent", interim=False)
        self.contents(FILE, ORIGINAL)
        self.assertEqual(self.generation(), generation)
        self.assertEqual(self.bins(), [])
        self.assertEqual([e["name"] for e in self.env.ok("browse", self.dir_id, "")["entries"]], ["report.txt"])
        self.assert_no_admin()


class WritableTest(NativeDAV):
    writable = True

    def test_finder_temp_save_move_overwrites(self):
        tmp = "/docs/.report%20save%20temporary"
        edited = b"Finder replacement\x00\xff\n"
        self.request("PUT", tmp, 201, body=edited)
        self.contents(tmp, edited)
        self.contents(FILE, ORIGINAL)
        self.transfer("MOVE", tmp, FILE, 204)
        self.request("GET", tmp, 404)
        self.contents(FILE, edited)
        self.core_bytes("report.txt", edited)
        for store in self.env.paths:
            self.assertEqual(Path(self.env.obj_path(store, sha(edited))).read_bytes(), edited)

    def test_put_content_length_and_chunked_with_expect(self):
        path = "/docs/upload.bin"
        self.request("PUT", path, 201, body=b"\xff\x00first", interim=True)
        self.contents(path, b"\xff\x00first")
        chunks = [b"first\r\n", bytes(range(256)) * 17, b"last\x00\xff"]
        self.request("PUT", path, 204, chunks=chunks, interim=True)
        self.contents(path, b"".join(chunks))
        self.core_bytes("upload.bin", b"".join(chunks))
        generation = self.generation()
        self.request("PUT", path, 412, headers={"If-None-Match": "*"}, body=b"withheld", interim=False)
        self.contents(path, b"".join(chunks))
        self.assertEqual(self.generation(), generation)

    def test_nested_mkcol_and_delete_to_bin(self):
        self.request("MKCOL", "/docs/parent/child", 409)
        self.request("MKCOL", "/docs/parent", 201)
        self.request("MKCOL", "/docs/parent/child", 201)
        self.request("MKCOL", "/docs/parent/child", 405)
        nested = "/docs/parent/child/payload"
        self.request("PUT", nested, 201, body=b"nested payload")
        self.request("DELETE", FILE, 204)
        self.request("GET", FILE, 404)
        self.request("DELETE", "/docs/parent/", 204)
        self.request("GET", nested, 404)
        self.request("PROPFIND", "/docs/parent/", 404, headers={"Depth": "0"})
        items = {(it["kind"], it["path"]): it for it in self.bins()}
        self.assertEqual(set(items), {("file", "report.txt"), ("folder", "parent")})
        self.assertEqual(items[("folder", "parent")]["files"], 1)
        for it in items.values():
            self.env.ok("trash-restore", it["id"])
        self.contents(FILE, ORIGINAL)
        self.contents(nested, b"nested payload")

    def test_file_copy_and_move_overwrite(self):
        for method in ("COPY", "MOVE"):
            with self.subTest(method=method):
                src, dst, fresh = (f"/docs/{method}-{suffix}.txt" for suffix in ("src", "dst", "new"))
                self.request("PUT", src, 201, body=b"source")
                self.request("PUT", dst, 201, body=b"destination")
                generation = self.generation()
                self.transfer(method, src, dst, 412, overwrite="F")
                self.contents(src, b"source")
                self.contents(dst, b"destination")
                self.assertEqual(self.generation(), generation)
                self.transfer(method, src, dst, 204)
                self.contents(dst, b"source")
                if method == "COPY":
                    self.contents(src, b"source")
                else:
                    self.request("GET", src, 404)
                self.transfer(method, dst, fresh, 201, overwrite="F")
                self.contents(fresh, b"source")

    def test_collection_copy_and_move_overwrite(self):
        for method in ("COPY", "MOVE"):
            with self.subTest(method=method):
                src, dst, fresh = (f"/docs/{method}-{suffix}/" for suffix in ("tree", "target", "new"))
                for folder in (src, src + "sub/", src + "empty/", dst):
                    self.request("MKCOL", folder, 201)
                self.request("PUT", src + "sub/file", 201, body=b"nested source")
                self.request("PUT", dst + "obsolete", 201, body=b"only in destination")
                generation = self.generation()
                self.transfer(method, src, dst, 412, overwrite="F", Depth="infinity")
                self.contents(src + "sub/file", b"nested source")
                self.contents(dst + "obsolete", b"only in destination")
                self.assertEqual(self.generation(), generation)
                self.transfer(method, src, dst, 204, Depth="infinity")
                self.contents(dst + "sub/file", b"nested source")
                self.request("GET", dst + "obsolete", 404)
                self.propfind(dst + "empty/", "<D:propname/>")
                if method == "COPY":
                    self.contents(src + "sub/file", b"nested source")
                    self.transfer(method, src, fresh, 201, overwrite="F", Depth="0")
                    self.propfind(fresh, "<D:propname/>")
                    self.request("GET", fresh + "sub/file", 404)
                else:
                    self.request("PROPFIND", src, 404, headers={"Depth": "0"})
                    self.transfer(method, dst, fresh, 201, overwrite="F", Depth="infinity")
                    self.contents(fresh + "sub/file", b"nested source")

    def test_deep_collection_copy_and_move_overwrite(self):
        # Deeper than the store's 16 simultaneous listing reservations.
        nested = "d/" * 20 + "payload"
        body = b"deep payload"
        self.env.put(self.dir_id, "source/" + nested, body, expect=True)
        src, dst = "/docs/source/", "/docs/deep-target/"
        self.request("MKCOL", dst, 201)
        self.request("PUT", dst + "obsolete", 201, body=b"old target")
        self.transfer("COPY", src, dst, 204, Depth="infinity")
        self.contents(src + nested, body)
        self.contents(dst + nested, body)
        self.request("GET", dst + "obsolete", 404)
        self.transfer("MOVE", src, dst, 204, Depth="infinity")
        self.request("GET", src + nested, 404)
        self.contents(dst + nested, body)
        self.core_bytes("deep-target/" + nested, body)

    def test_invalid_destinations_have_no_side_effects(self):
        tree = "/docs/tree/"
        self.request("MKCOL", tree, 201)
        self.request("PUT", tree + "child", 201, body=b"child")
        generation = self.generation()
        for method in ("COPY", "MOVE"):
            for dest, expected in (
                (None, 400),
                # A different authority with no service endpoint even if
                # mistakenly treated as a URL to contact.
                ("http://127.0.0.1:0/docs/foreign.txt", (400, 403, 502)),
                (self.url("/other/cross-dir.txt"), (403, 409, 502)),
                (self.url("/docs/no-parent/target.txt"), 409),
                (self.url(FILE), 403),
            ):
                with self.subTest(method=method, destination=dest):
                    headers = {"Destination": dest} if dest is not None else {}
                    self.request(method, FILE, expected, headers=headers)
            self.transfer(method, tree, tree + "subtree/", (403, 409))
        self.contents(FILE, ORIGINAL)
        self.contents(tree + "child", b"child")
        self.request("GET", "/other/cross-dir.txt", 404)
        self.request("PROPFIND", tree + "subtree/", 404, headers={"Depth": "0"})
        self.assertEqual(self.generation(), generation)
        self.assertEqual(self.bins(), [])

    def test_top_dirs_immutable_and_no_admin(self):
        generation = self.generation()
        for method, path, headers, body, expected in (
            ("MKCOL", "/new-root", {}, b"", REFUSED),
            ("DELETE", "/docs/", {}, b"", REFUSED),
            ("PUT", "/docs/", {}, b"cannot change a directory into a file", (403, 405, 409)),
            ("MOVE", "/docs/", {"Destination": self.url("/renamed/")}, b"", (403, 405, 409)),
            ("COPY", "/docs/", {"Destination": self.url("/copied/")}, b"", (403, 405, 409)),
            ("MOVE", FILE, {"Destination": self.url("/docs/")}, b"", (403, 405, 409)),
            ("COPY", FILE, {"Destination": self.url("/docs/")}, b"", (403, 405, 409)),
        ):
            with self.subTest(method=method, path=path, headers=headers):
                self.request(method, path, expected, headers=headers, body=body)
        self.contents(FILE, ORIGINAL)
        root = self.propfind("/", "<D:propname/>", depth="1")
        paths = {urlsplit(r.findtext(NS + "href")).path.rstrip("/") for r in root.findall(NS + "response")}
        self.assertEqual(paths, {"", "/docs", "/other"})
        self.assertEqual(self.generation(), generation)
        self.assertEqual(self.bins(), [])
        self.assert_no_admin()

    def test_lock_contention_refresh_and_unlock(self):
        token = self.lock(FILE)
        generation = self.generation()
        self.request("LOCK", FILE, 423, headers={**XML, "Depth": "0"}, body=LOCK_INFO)
        self.request("PUT", FILE, 423, body=b"blocked")
        self.request("UNLOCK", FILE, 409, headers={"Lock-Token": "<opaquelocktoken:11111111-1111-4111-8111-111111111111>"})
        self.assertEqual(self.generation(), generation)
        refresh = self.request("LOCK", FILE, 200, headers={"If": f"({token})", "Timeout": "Second-13"})
        active = self.active_lock(refresh)
        self.assertEqual(active.findtext(f"{NS}locktoken/{NS}href"), token[1:-1])
        self.assertRegex(active.findtext(NS + "timeout", ""), r"^Second-1[23]$")
        self.request("PUT", FILE, 204, headers={"If": f"({token})"}, body=b"token accepted")
        self.request("UNLOCK", FILE, 204, headers={"Lock-Token": token})
        self.request("PUT", FILE, 204, body=b"unlocked")
        self.contents(FILE, b"unlocked")

    def test_lock_expires_without_unlock(self):
        token = self.lock(FILE, timeout="Second-2")
        # Prove the lock exists before checking that it expires. Poll LOCK to
        # avoid taking the disappearance of lockdiscovery alone as a pass.
        self.request("PUT", FILE, 423, body=b"too soon")
        deadline = time.monotonic() + 6
        while True:
            r = self.request("LOCK", FILE, (200, 423), headers={**XML, "Depth": "0", "Timeout": "Second-30"}, body=LOCK_INFO)
            if r.status == 200:
                new_token = r.headers.get("Lock-Token")
                self.assertTrue(new_token)
                self.assertNotEqual(new_token, token)
                self.request("UNLOCK", FILE, 204, headers={"Lock-Token": new_token})
                break
            self.assertLess(time.monotonic(), deadline, "Second-2 lock did not expire")
            time.sleep(0.1)
        self.contents(FILE, ORIGINAL)

    def test_lock_missing_name_then_put(self):
        path = "/docs/new-locked.txt"
        self.request("GET", path, 404)
        token = self.lock(path, 201)
        self.contents(path, b"")
        self.request("PUT", path, 423, body=b"no token")
        self.request("PUT", path, 204, headers={"If": f"({token})"}, body=b"created via lock")
        self.request("UNLOCK", path, 204, headers={"Lock-Token": token})
        self.core_bytes("new-locked.txt", b"created via lock")

    def test_tagged_if_destination_tokens_are_scoped(self):
        for method in ("COPY", "MOVE"):
            with self.subTest(method=method):
                src, dst = f"/docs/{method}-source", f"/docs/{method}-locked"
                self.request("PUT", src, 201, body=b"incoming")
                self.request("PUT", dst, 201, body=b"protected")
                token = self.lock(dst)
                generation = self.generation()
                self.transfer(method, src, dst, 423)
                self.transfer(method, src, dst, 412, If=f"<{self.url(src)}> ({token})")
                self.contents(dst, b"protected")
                self.contents(src, b"incoming")
                self.assertEqual(self.generation(), generation)
                self.transfer(method, src, dst, 204, If=f"<{self.url(dst)}> ({token})")
                self.contents(dst, b"incoming")
                if method == "MOVE":
                    self.request("GET", src, 404)
                else:
                    self.contents(src, b"incoming")

    def test_matching_and_stale_validators(self):
        initial = self.request("GET", FILE, 200)
        etag = initial.headers.get("ETag", "")
        self.assertRegex(etag, r'^"[^"\r\n]+"$')  # a strong validator for If-Match
        self.request("GET", FILE, 304, headers={"If-None-Match": etag})
        self.request("PUT", FILE, 204, headers={"If-Match": etag}, body=b"edited")
        fresh = self.request("GET", FILE, 200, headers={"If-None-Match": etag})
        self.assertEqual(fresh.body, b"edited")
        self.assertNotEqual(fresh.headers.get("ETag"), etag)
        generation = self.generation()
        self.request("PUT", FILE, 412, headers={"If-Match": etag}, body=b"stale write")
        self.request("DELETE", FILE, 412, headers={"If-Match": etag})
        self.request("PUT", FILE, 412, headers={"If": f"([{etag}])"}, body=b"stale DAV write")
        self.contents(FILE, b"edited")
        self.assertEqual(self.generation(), generation)
        self.assertEqual(self.bins(), [])
        new_etag = fresh.headers["ETag"]
        self.request("PUT", FILE, 204, headers={"If": f"([{new_etag}])"}, body=b"DAV edit")
        self.contents(FILE, b"DAV edit")

    def test_dead_property_roundtrip_and_protected_rollback(self):
        note = TEST_NS + "note"
        etag = NS + "getetag"
        missing = TEST_NS + "missing"
        selector = "<D:prop><T:note/><D:getetag/><T:missing/></D:prop>"

        def read(selector):
            return self.propstats(self.propfind(FILE, selector), FILE)

        before = read(selector)
        self.assertEqual(before[note][0], 404)
        self.assertEqual(before[etag][0], 200)
        original_etag = before[etag][1].text
        response = self.request("PROPPATCH", FILE, 207, headers=XML, body=SET_NOTE)
        self.assertEqual(self.propstats(ET.fromstring(response.body), FILE)[note][0], 200)
        named = read(selector)
        self.assertEqual(named[missing][0], 404)
        self.assertEqual(named[note][0], 200)
        self.assertEqual(named[note][1].text, "First & second")
        allprops = read("<D:allprop/>")
        self.assertEqual(allprops[note][0], 200)
        self.assertEqual(allprops[note][1].text, "First & second")
        names = read("<D:propname/>")
        for name in (note, etag):
            status, element = names[name]
            self.assertEqual(status, 200)
            self.assertFalse((element.text or "").strip() or len(element), ET.tostring(element))

        changes = patch('<D:set><D:prop><T:note>uncommitted</T:note><D:getetag>forged</D:getetag>'
                        '</D:prop></D:set>')
        response = self.request("PROPPATCH", FILE, 207, headers=XML, body=changes)
        failures = self.propstats(ET.fromstring(response.body), FILE)
        self.assertEqual(failures[etag][0], 403)
        self.assertEqual(failures[note][0], 424)
        after = read(selector)
        self.assertEqual(after[note][1].text, "First & second")
        self.assertEqual(after[etag][1].text, original_etag)
        self.contents(FILE, ORIGINAL)
        response = self.request("PROPPATCH", FILE, 207, headers=XML,
                                body=patch('<D:remove><D:prop><T:note/></D:prop></D:remove>'))
        self.assertEqual(self.propstats(ET.fromstring(response.body), FILE)[note][0], 200)
        self.assertEqual(read(selector)[note][0], 404)


if __name__ == "__main__":
    unittest.main()

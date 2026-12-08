#!/usr/bin/env python3
"""Service tests (admin site, user listener, CLI wrapper) against a fake okdiskctl.

Run: python3 -I linux/tests/service_test.py  (or `make test-service`).
Set OKDISK_CLI=build/okdiskctl to run the integration round-trip against the real core.
"""

import contextlib
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
import email.utils
import hashlib
import http.client
import json
import os
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time
from threading import Barrier
import unittest
from unittest.mock import patch
import urllib.parse
import xml.etree.ElementTree as ET

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(HERE))
sys.path.insert(0, os.path.join(ROOT, "linux", "service"))

from okdisk_service.admin import AdminServer  # noqa: E402
from okdisk_service.app import Service, ServiceSetupError  # noqa: E402
from okdisk_service.cli import Cli, CliError  # noqa: E402

FAKE = os.path.join(HERE, "service_fake_okdiskctl.py")

import logging  # noqa: E402
logging.getLogger("okdisk").setLevel(logging.ERROR)  # expected warnings (legacy upgrade etc.) are noise here


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


class Env:
    """A running service (admin + optional user listener) on temp dirs."""

    def __init__(self, cli_path=FAKE, service_dir=None, root=None):
        self.root = root or tempfile.mkdtemp(prefix="okdisk-svc-")
        self.state = os.path.join(self.root, "state")
        self.service_dir = service_dir or os.path.join(self.root, "service")
        self.cli = Cli(cli_path, self.state, timeout=20)
        self.app = Service(cli=self.cli, service_dir=self.service_dir, admin_port=0, disk_reserve=0)
        self.admin = AdminServer(self.app, 0)
        import threading
        threading.Thread(target=self.admin.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True).start()
        self.app.listener.start_from_config()
        self.app.share.start_from_config()
        self.port = self.admin.port

    def close(self):
        self.admin.shutdown()
        self.admin.server_close()
        self.app.close()

    def faults(self, **kw):
        os.makedirs(self.state, exist_ok=True)
        with open(os.path.join(self.state, "faults.json"), "w") as fh:
            json.dump(kw, fh)

    def argv_log(self):
        with open(os.path.join(self.state, "argv.log")) as fh:
            return [json.loads(line) for line in fh]

    # -- admin client --
    def admin_req(self, method, path, body=None, headers=None, admin_header=True, raw_body=None):
        """Tokenless admin call: no cookie, no credential, only the non-secret X-OKDisk-Admin."""
        conn = http.client.HTTPConnection("127.0.0.1", self.port, timeout=20)
        h = {}
        if admin_header:
            h["X-OKDisk-Admin"] = "1"
        data = None
        if body is not None:
            data = json.dumps(body).encode()
            h["Content-Type"] = "application/json"
        if raw_body is not None:
            data = raw_body
        h.update(headers or {})
        conn.request(method, path, body=data, headers=h)
        resp = conn.getresponse()
        payload = resp.read()
        conn.close()
        try:
            obj = json.loads(payload)
        except ValueError:
            obj = payload
        return resp.status, obj, resp

    def wait_job(self, job_id, timeout=20):
        deadline = time.time() + timeout
        while time.time() < deadline:
            _, job, _ = self.admin_req("GET", f"/api/jobs/{job_id}")
            if job["state"] != "running":
                return job
            time.sleep(0.05)
        raise AssertionError("job did not finish")

    def enable_listener(self, **kw):
        cfg = {"enabled": True, "host": "127.0.0.1", "port": free_port()}
        cfg.update(kw)
        status, obj, _ = self.admin_req("PUT", "/api/listener", cfg)
        return status, obj

    def enable_share(self, **kw):
        cfg = {"enabled": True, "host": "127.0.0.1", "port": free_port(), "writable": False}
        cfg.update(kw)
        status, obj, _ = self.admin_req("PUT", "/api/share", cfg)
        return status, obj


def user_req(port, method, path, body=None, headers=None):
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=20)
    h = {}
    if isinstance(body, dict):
        body = json.dumps(body).encode()
        h["Content-Type"] = "application/json"
    h.update(headers or {})
    conn.request(method, path, body=body, headers=h)
    resp = conn.getresponse()
    data = resp.read()
    conn.close()
    return resp.status, data, resp


def dav_req(port, method, path, body=None, headers=None):
    """A WebDAV request without any helper library (PROPFIND & friends included)."""
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=20)
    h = dict(headers or {})
    if isinstance(body, dict):
        body = json.dumps(body).encode()
        h["Content-Type"] = "application/json"
    elif isinstance(body, str):
        body = body.encode()
    conn.request(method, path, body=body, headers=h)
    resp = conn.getresponse()
    data = resp.read()
    conn.close()
    return resp.status, data, resp


def dav_xml(payload: bytes):
    return ET.fromstring(payload)


def dav_hrefs(root):
    return [node.text for node in root.iter("{DAV:}href")]


def jl(data):
    return json.loads(data)


def assert_partial(test, response, payload, start, end):
    st, body, resp = response
    test.assertEqual(st, 206, body if st != 206 else None)
    test.assertEqual(body, payload[start:end + 1])
    test.assertEqual(resp.getheader("Content-Range"), f"bytes {start}-{end}/{len(payload)}")
    test.assertEqual(resp.getheader("Content-Length"), str(end - start + 1))
    test.assertEqual(resp.getheader("Accept-Ranges"), "bytes")
    digest = hashlib.sha256(payload).hexdigest()
    test.assertEqual(resp.getheader("X-Content-SHA256"), digest)
    test.assertEqual(resp.getheader("ETag"), f'"{digest}"')
    return resp


def lan_ip():
    """A local non-loopback IPv4 address, or None (no packets are sent)."""
    try:
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as s:
            s.connect(("192.0.2.1", 9))  # TEST-NET-1: only selects the outgoing interface
            ip = s.getsockname()[0]
        with socket.socket() as s:
            s.bind((ip, 0))
        return None if ip.startswith("127.") or ip == "0.0.0.0" else ip
    except OSError:
        return None


def user_req_host(host, port, method, path, headers=None, body=None):
    conn = http.client.HTTPConnection(host, port, timeout=20)
    try:
        conn.request(method, path, body=body, headers=headers or {})
        r = conn.getresponse()
        return r.status, r.read(), r
    finally:
        conn.close()


class AdminTests(unittest.TestCase):
    def setUp(self):
        self.env = Env()

    def tearDown(self):
        self.env.close()
        shutil.rmtree(self.env.root, ignore_errors=True)

    def test_static_and_headers(self):
        status, body, resp = self.env.admin_req("GET", "/")
        self.assertEqual(status, 200)
        self.assertIn(b"OKDisk", body)
        self.assertIn("frame-ancestors 'none'", resp.getheader("Content-Security-Policy"))
        self.assertEqual(resp.getheader("X-Frame-Options"), "DENY")
        self.assertIn(b'href="./static/app.css"', body)
        self.assertIn(b'src="./static/app.js"', body)
        self.assertIn(b'src="./static/browser.js"', body)
        for name, mime in (("app.css", "text/css"), ("app.js", "text/javascript"), ("browser.js", "text/javascript")):
            status, asset, asset_resp = self.env.admin_req("GET", f"/static/{name}", admin_header=False)
            self.assertEqual(status, 200)
            self.assertEqual(asset_resp.getheader("Content-Type"), f"{mime}; charset=utf-8")
            with open(os.path.join(ROOT, "linux", "service", "okdisk_service", "static", name), "rb") as source:
                self.assertEqual(asset, source.read())
        status, _, _ = self.env.admin_req("GET", "/static/../admin.py")
        self.assertEqual(status, 404)

    def test_host_origin_fetch_site_guards(self):
        st, obj, _ = self.env.admin_req("GET", "/api/status", headers={"Host": "evil.example:%d" % self.env.port})
        self.assertEqual(st, 421)
        st, _, _ = self.env.admin_req("GET", "/", headers={"Host": "127.0.0.1:1"})
        self.assertEqual(st, 421)
        st, _, _ = self.env.admin_req("GET", "/api/status", headers={"Host": "localhost:%d" % self.env.port})
        self.assertEqual(st, 200)
        st, obj, _ = self.env.admin_req("POST", "/api/check", {}, headers={"Origin": "http://evil.example"})
        self.assertEqual((st, obj["error"]), (403, "origin_not_allowed"))
        st, obj, _ = self.env.admin_req("POST", "/api/check", {}, headers={"Sec-Fetch-Site": "cross-site"})
        self.assertEqual((st, obj["error"]), (403, "cross_site_request"))
        st, obj, _ = self.env.admin_req("POST", "/api/check", {},
                                        headers={"Origin": "http://127.0.0.1:%d" % self.env.port,
                                                 "Sec-Fetch-Site": "same-origin"})
        self.assertEqual(st, 202)

    def test_tokenless_admin_and_browser_guards(self):
        # No login, cookie or credential: the non-secret header alone gives access.
        st, obj, resp = self.env.admin_req("GET", "/api/status")
        self.assertEqual(st, 200, obj)
        self.assertIsNone(resp.getheader("Set-Cookie"))
        st, obj, _ = self.env.admin_req("POST", "/api/check", {})
        self.assertEqual(st, 202, obj)
        self.env.wait_job(obj["id"])
        # Without the custom header (what a cross-site form / simple request looks like): refused
        # for reads and for writes, and nothing reaches the CLI.
        before = len(self.env.argv_log())
        for method, path, body in (("GET", "/api/status", None), ("POST", "/api/check", {}),
                                   ("POST", "/api/dirs", {"name": "x", "replicas": 1}),
                                   ("PUT", "/api/listener", {"enabled": True, "host": "127.0.0.1", "port": 1}),
                                   ("GET", "/api/jobs", None)):
            st, obj, _ = self.env.admin_req(method, path, body, admin_header=False)
            self.assertEqual((st, obj["error"]), (403, "admin_header_required"), (method, path))
        st, obj, _ = self.env.admin_req("POST", "/api/check", {}, admin_header=False,
                                        headers={"X-OKDisk-Admin": "0"})
        self.assertEqual(st, 403)
        # A cross-site HTML form: form-encoded, no custom header, foreign Origin.
        st, obj, _ = self.env.admin_req("POST", "/api/stores", raw_body=b"path=/tmp", admin_header=False,
                                        headers={"Content-Type": "application/x-www-form-urlencoded",
                                                 "Origin": "http://evil.example", "Sec-Fetch-Site": "cross-site"})
        self.assertEqual(st, 403)
        # Even with the header, form-encoded bodies are refused.
        st, obj, _ = self.env.admin_req("POST", "/api/stores", raw_body=b"path=/tmp",
                                        headers={"Content-Type": "application/x-www-form-urlencoded"})
        self.assertEqual(st, 415)
        st, obj, _ = self.env.admin_req("POST", "/api/stores", raw_body=b'{"path": "/tmp"}',
                                        headers={"Content-Type": "text/plain"})
        self.assertEqual(st, 415)
        self.assertEqual(len(self.env.argv_log()), before)
        # CORS preflight is never granted, with or without a same-origin Origin.
        for origin in ("http://evil.example", "http://127.0.0.1:%d" % self.env.port, None):
            h = {"Access-Control-Request-Method": "POST", "Access-Control-Request-Headers": "x-okdisk-admin"}
            if origin:
                h["Origin"] = origin
            st, _, resp = self.env.admin_req("OPTIONS", "/api/check", admin_header=False, headers=h)
            self.assertIn(st, (403, 405), origin)
            self.assertFalse([k for k in resp.headers if k.lower().startswith("access-control-")], origin)
        # Normal responses never carry CORS headers either.
        st, _, resp = self.env.admin_req("GET", "/api/status", headers={"Origin": "http://127.0.0.1:%d" % self.env.port})
        self.assertEqual(st, 200)
        self.assertFalse([k for k in resp.headers if k.lower().startswith("access-control-")])

    def test_removed_auth_routes(self):
        for method, path, body in (("POST", "/api/login", {"token": "x"}), ("POST", "/api/logout", {}),
                                   ("GET", "/api/session", None), ("GET", "/api/tokens", None),
                                   ("POST", "/api/tokens", {"name": "t"}), ("DELETE", "/api/tokens/abc", None)):
            st, obj, _ = self.env.admin_req(method, path, body)
            self.assertEqual((st, obj["error"]), (404, "not_found"), (method, path))

    def test_static_ui_is_tokenless(self):
        _, html, _ = self.env.admin_req("GET", "/", admin_header=False)
        _, js, _ = self.env.admin_req("GET", "/static/app.js", admin_header=False)
        for text in (html, js):
            for word in (b"/api/login", b"/api/tokens", b"admin.token", b"#token", b"Bearer", b"X-CSRF"):
                self.assertNotIn(word, text)
        self.assertIn(b'"X-OKDisk-Admin": "1"', js)

    def test_no_credentials_in_service_dir(self):
        self.assertEqual(os.stat(self.env.service_dir).st_mode & 0o777, 0o700)
        self.assertFalse(os.path.exists(os.path.join(self.env.service_dir, "admin.token")))
        st, obj = self.env.enable_listener()
        self.assertEqual(st, 200, obj)
        self.assertNotIn("warning", obj)  # no "no authentication" warnings any more
        path = os.path.join(self.env.service_dir, "service.json")
        self.assertEqual(os.stat(path).st_mode & 0o777, 0o600)
        with open(path) as fh:
            saved = json.load(fh)
        self.assertEqual(saved["version"], 2)
        self.assertNotIn("user_tokens", saved)

    def test_enroll_status_and_argv_literal(self):
        weird = os.path.join(self.env.root, "disk; rm -rf $HOME `x`")
        st, obj, _ = self.env.admin_req("POST", "/api/stores", {"path": weird})
        self.assertEqual(st, 200, obj)
        self.assertIn([ "--state", self.env.state, "register", weird ], [a for a in self.env.argv_log()])
        st, obj, _ = self.env.admin_req("POST", "/api/stores", {"path": "relative/path"})
        self.assertEqual(st, 400)
        st, obj, _ = self.env.admin_req("POST", "/api/stores", {"path": weird})
        self.assertEqual((st, obj["error"]), (409, "exists"))
        st, obj, _ = self.env.admin_req("POST", "/api/dirs", {"name": "-rf", "replicas": 2})
        self.assertEqual(st, 400)
        st, obj, _ = self.env.admin_req("POST", "/api/dirs", {"name": "photos", "replicas": 2})
        self.assertEqual(st, 200)
        st, obj, _ = self.env.admin_req("GET", "/api/status")
        self.assertEqual(st, 200)
        self.assertEqual(obj["core"]["dirs"][0]["name"], "photos")
        self.assertEqual(len(obj["core"]["stores"]), 1)
        self.assertFalse(obj["service"]["listener"]["running"])

    def test_maintenance_jobs(self):
        _, d, _ = self.env.admin_req("POST", "/api/dirs", {"name": "a", "replicas": 1})
        st, job, _ = self.env.admin_req("POST", "/api/check", {})
        self.assertEqual(st, 202)
        self.assertEqual(self.env.wait_job(job["id"])["state"], "succeeded")
        _, job, _ = self.env.admin_req("POST", "/api/repair", {"dir": d["id"]})
        self.assertEqual(self.env.wait_job(job["id"])["state"], "succeeded")
        st, obj, _ = self.env.admin_req("POST", "/api/repair", {"dir": "../x"})
        self.assertEqual(st, 400)
        _, job, _ = self.env.admin_req("POST", "/api/repair", {"dir": "f" * 32})
        self.assertEqual(self.env.wait_job(job["id"])["error"]["error"], "not_found")
        st, obj, _ = self.env.admin_req("POST", "/api/rebalance", {"dir": d["id"], "old_store": "a" * 32, "new_store": "a" * 32})
        self.assertEqual(st, 400)
        _, job, _ = self.env.admin_req("POST", "/api/rebalance", {"dir": d["id"], "old_store": "a" * 32, "new_store": "b" * 32})
        self.assertEqual(self.env.wait_job(job["id"])["state"], "succeeded")
        _, job, _ = self.env.admin_req("POST", "/api/cleanup/plan", {})
        plan = self.env.wait_job(job["id"])["result"]
        st, obj, _ = self.env.admin_req("POST", "/api/cleanup/apply", {"plan_id": plan["plan_id"]})
        self.assertEqual((st, obj["error"]), (400, "confirmation_required"))
        _, job, _ = self.env.admin_req("POST", "/api/cleanup/apply", {"plan_id": plan["plan_id"], "confirm": True})
        self.assertEqual(self.env.wait_job(job["id"])["state"], "succeeded")
        _, jobs, _ = self.env.admin_req("GET", "/api/jobs")
        self.assertGreaterEqual(len(jobs["jobs"]), 6)

    def test_one_maintenance_job_at_a_time(self):
        self.env.faults(sleep=1)
        st, job, _ = self.env.admin_req("POST", "/api/check", {})
        self.assertEqual(st, 202)
        st, obj, _ = self.env.admin_req("POST", "/api/check", {})
        self.assertEqual((st, obj["error"]), (409, "busy"))
        self.env.wait_job(job["id"])

    def test_recovery_rebuild_promote(self):
        st, job, _ = self.env.admin_req("POST", "/api/recovery/rebuild", {"store_paths": ["/mnt/a", "/mnt/b"]})
        self.assertEqual(st, 202)
        self.assertEqual(self.env.wait_job(job["id"])["state"], "succeeded")
        _, c, _ = self.env.admin_req("GET", "/api/recovery/candidates")
        self.assertEqual(len(c["candidates"]), 1)
        name = c["candidates"][0]["name"]
        st, obj, _ = self.env.admin_req("POST", "/api/recovery/promote", {"candidate": name, "confirm": "yes"})
        self.assertEqual((st, obj["error"]), (400, "confirmation_required"))
        st, obj, _ = self.env.admin_req("POST", "/api/recovery/promote", {"candidate": "../../etc/passwd", "confirm": "PROMOTE"})
        self.assertEqual(st, 400)
        st, job, _ = self.env.admin_req("POST", "/api/recovery/promote", {"candidate": name, "confirm": "PROMOTE"})
        self.assertEqual(st, 202)
        self.assertEqual(self.env.wait_job(job["id"])["state"], "succeeded")
        promote_argv = [a for a in self.env.argv_log() if a[2] == "promote"][0]
        self.assertEqual(promote_argv[3], os.path.join(self.env.app.candidates_dir, name))
        st, _, _ = self.env.admin_req("POST", "/api/recovery/discard", {"candidate": name})
        self.assertEqual(st, 200)
        st, obj, _ = self.env.admin_req("POST", "/api/recovery/rebuild", {"store_paths": ["rel"]})
        self.assertEqual(st, 400)


class ListenerTests(unittest.TestCase):
    def setUp(self):
        self.env = Env()

    def tearDown(self):
        self.env.close()
        shutil.rmtree(self.env.root, ignore_errors=True)

    def saved(self):
        with open(os.path.join(self.env.service_dir, "service.json")) as fh:
            return json.load(fh)["user_listener"]

    def test_disabled_by_default(self):
        _, obj, _ = self.env.admin_req("GET", "/api/listener")
        self.assertFalse(obj["config"]["enabled"])
        self.assertFalse(obj["status"]["running"])

    def test_validation_and_no_tls_config(self):
        st, obj = self.env.enable_listener(host="not-an-ip")
        self.assertEqual(st, 400)
        st, obj = self.env.enable_listener(port=self.env.port)
        self.assertEqual(st, 400)
        # Non-loopback addresses no longer need (or accept) a certificate.
        st, obj = self.env.enable_listener(host="0.0.0.0", tls_cert="/etc/c.pem", tls_key="/etc/k.pem")
        self.assertEqual((st, obj["error"]), (400, "invalid_argument"), obj)
        self.assertIn("TLS is not supported", obj["message"])
        self.assertFalse(self.env.app.listener.status()["running"])
        # Empty TLS fields (what older admin pages send) are accepted and dropped.
        st, obj = self.env.enable_listener(tls_cert="", tls_key="")
        self.assertEqual(st, 200, obj)
        self.assertNotIn("tls_cert", obj["config"])
        self.assertNotIn("tls", obj["status"])
        self.assertNotIn("tls_cert", self.saved())

    def test_enable_then_bind_conflict_keeps_old(self):
        st, obj = self.env.enable_listener()
        self.assertEqual(st, 200, obj)
        old_port = obj["status"]["port"]
        self.assertEqual(user_req(old_port, "GET", "/v1/health")[0], 200)
        blocker = socket.socket()
        blocker.bind(("127.0.0.1", 0))
        blocker.listen(1)
        try:
            st, obj = self.env.enable_listener(port=blocker.getsockname()[1])
            self.assertEqual((st, obj["error"]), (400, "bind_failed"))
        finally:
            blocker.close()
        self.assertEqual(user_req(old_port, "GET", "/v1/health")[0], 200)
        self.assertEqual(self.saved()["port"], old_port)
        _, obj, _ = self.env.admin_req("GET", "/api/listener")
        self.assertEqual(obj["status"]["port"], old_port)

    def test_persist_failure_rolls_back(self):
        st, obj = self.env.enable_listener()
        old_port = obj["status"]["port"]
        before = self.saved()

        def boom(data):
            raise OSError("disk full")
        self.env.app.config._write = boom
        new_port = free_port()
        st, obj = self.env.enable_listener(port=new_port)
        self.assertEqual((st, obj["error"]), (400, "persist_failed"))
        # New port was released, old still serving, saved and in-memory config unchanged.
        with socket.socket() as s:
            s.bind(("127.0.0.1", new_port))
        self.assertEqual(user_req(old_port, "GET", "/v1/health")[0], 200)
        self.assertEqual(self.saved(), before)
        self.assertEqual(self.env.app.config.listener()["port"], old_port)
        # Same-address change with persist failure: old listener re-bound.
        st, obj = self.env.enable_listener(port=old_port, max_upload_bytes=5)
        self.assertEqual(st, 400)
        self.assertEqual(user_req(old_port, "GET", "/v1/health")[0], 200)
        self.assertEqual(self.env.app.config.listener()["max_upload_bytes"], before["max_upload_bytes"])

    def test_same_address_reconfigure_and_disable(self):
        st, obj = self.env.enable_listener()
        port = obj["status"]["port"]
        st, obj = self.env.enable_listener(port=port, max_upload_bytes=10)
        self.assertEqual(st, 200)
        self.assertEqual(self.saved()["max_upload_bytes"], 10)
        self.assertEqual(user_req(port, "GET", "/v1/health")[0], 200)
        st, obj, _ = self.env.admin_req("PUT", "/api/listener", {"enabled": False, "host": "127.0.0.1", "port": port})
        self.assertEqual(st, 200)
        self.assertFalse(obj["status"]["running"])
        with self.assertRaises(OSError):
            user_req(port, "GET", "/v1/health")

    def test_persisted_listener_starts_on_restart(self):
        st, obj = self.env.enable_listener()
        port = obj["status"]["port"]
        self.env.close()
        env2 = Env(service_dir=self.env.service_dir, root=self.env.root)
        try:
            self.assertEqual(user_req(port, "GET", "/v1/health")[0], 200)
        finally:
            env2.close()
        self.env = Env(root=tempfile.mkdtemp(prefix="okdisk-svc-"))  # for tearDown

    def test_keepalive_connections_retired_on_change(self):
        st, obj = self.env.enable_listener()
        port = obj["status"]["port"]

        def get(conn):
            conn.request("GET", "/v1/health")
            r = conn.getresponse()
            r.read()
            return r.status

        conn = http.client.HTTPConnection("127.0.0.1", port, timeout=10)
        self.assertEqual(get(conn), 200)
        # Failed reconfiguration: the open connection keeps working.
        self.env.app.config._write = lambda data: (_ for _ in ()).throw(OSError("disk full"))
        st, _ = self.env.enable_listener(port=port, max_upload_bytes=7)
        self.assertEqual(st, 400)
        self.assertEqual(get(conn), 200)
        del self.env.app.config._write
        # Successful same-address change: old connection is retired, new ones work.
        st, _ = self.env.enable_listener(port=port, max_upload_bytes=7)
        self.assertEqual(st, 200)
        self.assertEqual(get(conn), 503)
        conn.close()
        conn = http.client.HTTPConnection("127.0.0.1", port, timeout=10)
        self.assertEqual(get(conn), 200)
        # Disable: the open keep-alive connection gets no further service.
        st, _, _ = self.env.admin_req("PUT", "/api/listener", {"enabled": False, "host": "127.0.0.1", "port": port})
        self.assertEqual(st, 200)
        try:
            status = get(conn)
        except (http.client.HTTPException, OSError):
            status = None
        self.assertIn(status, (None, 503))
        conn.close()

    def test_plain_http_on_lan_address_without_cert(self):
        """A non-loopback (LAN) address is served over plain HTTP with no certificate."""
        host = lan_ip() or "0.0.0.0"
        port = free_port()
        st, obj = self.env.enable_listener(host=host, port=port)
        self.assertEqual(st, 200, obj)
        self.assertTrue(obj["status"]["running"])
        self.assertEqual((obj["status"]["host"], obj["status"]["port"]), (host, port))
        self.assertEqual(self.saved()["host"], host)
        connect = host if host != "0.0.0.0" else "127.0.0.1"
        lan_host = {"Host": f"{connect}:{port}"} if host != "0.0.0.0" else {"Host": f"192.168.1.10:{port}"}
        conn = http.client.HTTPConnection(connect, port, timeout=10)  # plain HTTP, no TLS
        try:
            conn.request("GET", "/v1/health", headers=lan_host)
            r = conn.getresponse()
            self.assertEqual((r.status, json.loads(r.read())), (200, {"ok": True}))
            conn.request("POST", "/v1/dirs", body=json.dumps({"name": "lan", "replicas": 1}),
                         headers=dict(lan_host, **{"Content-Type": "application/json"}))
            r = conn.getresponse()
            dir_id = json.loads(r.read())["id"]
            self.assertEqual(r.status, 201)
            conn.request("PUT", f"/v1/dirs/{dir_id}/files/a.txt", body=b"over lan", headers=lan_host)
            r = conn.getresponse()
            r.read()
            self.assertEqual(r.status, 201)
            conn.request("GET", f"/v1/dirs/{dir_id}/files/a.txt", headers=lan_host)
            r = conn.getresponse()
            self.assertEqual((r.status, r.read()), (200, b"over lan"))
            # Host/Origin controls are retained on a LAN address.
            conn.request("GET", "/v1/health", headers=dict(lan_host, Origin="http://evil.example"))
            r = conn.getresponse()
            r.read()
            self.assertEqual(r.status, 403)
        finally:
            conn.close()
        st, obj = self.env.enable_listener(host=host, port=port, allowed_hosts=["nas.lan"])
        self.assertEqual(st, 200, obj)
        st, _, _ = user_req_host(connect, port, "GET", "/v1/health", {"Host": f"other.lan:{port}"})
        self.assertEqual(st, 421)
        st, _, _ = user_req_host(connect, port, "GET", "/v1/health", {"Host": f"nas.lan:{port}"})
        self.assertEqual(st, 200)


PROPFIND_ALL = (b'<?xml version="1.0" encoding="utf-8"?>'
                b'<D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>')


class ShareTests(unittest.TestCase):
    """The optional WebDAV share (mount OKDisk from another Mac or Linux box)."""

    def setUp(self):
        self.env = Env()
        st, obj, _ = self.env.admin_req("POST", "/admin/files/v1/dirs", {"name": "photos", "replicas": 1})
        self.assertEqual(st, 201, obj)
        self.dir = obj["id"]
        self.payload = b"hello world"
        st, obj, _ = self.env.admin_req("PUT", f"/admin/files/v1/dirs/{self.dir}/files/hello.txt",
                                        raw_body=self.payload)
        self.assertEqual(st, 201, obj)
        st, obj = self.env.enable_share(writable=False, backend="python")
        self.assertEqual(st, 200, obj)
        self.port = obj["status"]["port"]
        self.assertTrue(obj["status"]["running"])
        self.assertFalse(obj["status"]["writable"])

    def tearDown(self):
        self.env.close()
        shutil.rmtree(self.env.root, ignore_errors=True)

    def dav(self, method, path, body=None, headers=None):
        return dav_req(self.port, method, path, body, headers)

    def propfind(self, path, depth="1"):
        return self.dav("PROPFIND", path, PROPFIND_ALL,
                        {"Depth": depth, "Content-Type": "application/xml; charset=utf-8"})

    def entry(self, root, href):
        for response in root.iter("{DAV:}response"):
            if href in dav_hrefs(response):
                return response
        raise AssertionError(f"{href} not in multistatus: {dav_hrefs(root)}")

    # ---- browsing -----------------------------------------------------
    def test_defaults_and_config_roundtrip(self):
        _, obj, _ = self.env.admin_req("GET", "/api/share")
        self.assertEqual(obj["config"], {"enabled": True, "host": "127.0.0.1", "port": self.port,
                                         "writable": False, "backend": "python"})
        self.assertTrue(obj["status"]["running"])
        # A second env (fresh service dir) still has the share off by default.
        other = Env()
        try:
            _, fresh, _ = other.admin_req("GET", "/api/share")
            self.assertFalse(fresh["config"]["enabled"])
            self.assertFalse(fresh["status"]["running"])
            self.assertEqual(fresh["config"]["port"], 8773)
        finally:
            other.close()
            shutil.rmtree(other.root, ignore_errors=True)

    def test_root_lists_dirs_and_dir_lists_files(self):
        st, data, resp = self.propfind("/", "1")
        self.assertEqual(st, 207, data)
        root = dav_xml(data)
        self.assertIn("/photos/", dav_hrefs(root))
        collection = self.entry(root, "/photos/")
        types = [n.tag for n in collection.iter()]
        self.assertIn("{DAV:}collection", types)

        st, data, _ = self.propfind("/photos/", "1")
        self.assertEqual(st, 207, data)
        root = dav_xml(data)
        hrefs = dav_hrefs(root)
        self.assertIn("/photos/", hrefs)
        self.assertIn("/photos/hello.txt", hrefs)
        file_entry = self.entry(root, "/photos/hello.txt")
        lengths = [n.text for n in file_entry.iter("{DAV:}getcontentlength")]
        self.assertEqual(lengths, [str(len(self.payload))])
        types = [n.tag for n in file_entry.iter("{DAV:}resourcetype")]
        self.assertEqual(types, ["{DAV:}resourcetype"])
        # Depth 0 returns only the resource itself.
        st, data, _ = self.propfind("/photos/", "0")
        self.assertEqual(dav_hrefs(dav_xml(data)), ["/photos/"])
        # Depth 1 on a file is still just the file (never a failed folder listing).
        st, data, _ = self.propfind("/photos/hello.txt", "1")
        self.assertEqual(st, 207, data)
        self.assertEqual(dav_hrefs(dav_xml(data)), ["/photos/hello.txt"])

    def test_unknown_props_and_missing_paths(self):
        body = (b'<?xml version="1.0"?><D:propfind xmlns:D="DAV:"><D:prop>'
                b'<D:getcontentlength/><D:no-such-prop/></D:prop></D:propfind>')
        st, data, _ = self.dav("PROPFIND", "/photos/hello.txt", body,
                               {"Depth": "0", "Content-Type": "application/xml"})
        self.assertEqual(st, 207, data)
        root = dav_xml(data)
        statuses = [n.text for n in root.iter("{DAV:}status")]
        self.assertIn("HTTP/1.1 200 OK", statuses)
        self.assertIn("HTTP/1.1 404 Not Found", statuses)
        self.assertEqual(self.propfind("/nosuch/", "0")[0], 404)
        self.assertEqual(self.propfind("/photos/missing.txt", "0")[0], 404)

    # ---- reading ------------------------------------------------------
    def test_get_head_and_range(self):
        st, body, resp = self.dav("GET", "/photos/hello.txt")
        self.assertEqual((st, body), (200, self.payload))
        self.assertEqual(resp.getheader("Content-Length"), str(len(self.payload)))
        self.assertEqual(resp.getheader("ETag"), '"%s"' % hashlib.sha256(self.payload).hexdigest())
        self.assertEqual(resp.getheader("Accept-Ranges"), "bytes")
        st, body, resp = self.dav("HEAD", "/photos/hello.txt")
        self.assertEqual((st, body), (200, b""))
        self.assertEqual(resp.getheader("Content-Length"), str(len(self.payload)))
        self.assertIn(self.dav("HEAD", "/photos/")[0], (200, 403, 405))  # never a download
        st, body, resp = self.dav("GET", "/photos/hello.txt", headers={"Range": "bytes=6-10"})
        self.assertEqual((st, body), (206, b"world"))
        self.assertEqual(resp.getheader("Content-Range"), "bytes 6-10/11")
        st, _, _ = self.dav("GET", "/photos/hello.txt", headers={"If-None-Match": "*"})
        self.assertEqual(st, 304)
        st, _, _ = self.dav("GET", "/photos/")
        self.assertIn(st, (403, 405))  # a collection is not a download

    # ---- writing ------------------------------------------------------
    def test_read_only_refuses_changes(self):
        for method, path, body in (("PUT", "/photos/new.txt", b"x"),
                                   ("MKCOL", "/photos/sub", None),
                                   ("DELETE", "/photos/hello.txt", None),
                                   ("MOVE", "/photos/hello.txt", None)):
            st, data, _ = self.dav(method, path, body)
            self.assertIn(st, (403, 405), (method, data))  # a read-only share hides write methods
        # Nothing reached the core: the file is still there.
        self.assertEqual(self.dav("GET", "/photos/hello.txt")[0], 200)

    def test_writable_upload_mkcol_move_delete(self):
        st, obj = self.env.enable_share(writable=True, port=self.port)
        self.assertEqual(st, 200, obj)
        self.assertTrue(obj["status"]["writable"])

        st, data, _ = self.dav("PUT", "/photos/new.txt", b"abc")
        self.assertEqual(st, 201, data)
        self.assertEqual(self.dav("GET", "/photos/new.txt")[1], b"abc")
        st, data, _ = self.dav("PUT", "/photos/new.txt", b"abcdef")
        self.assertEqual(st, 204, data)
        self.assertEqual(self.dav("GET", "/photos/new.txt")[1], b"abcdef")

        self.assertEqual(self.dav("MKCOL", "/photos/sub")[0], 201)
        self.assertEqual(self.dav("MKCOL", "/photos/sub")[0], 405)
        self.assertEqual(self.dav("PUT", "/photos/sub/x.txt", b"in folder")[0], 201)
        st, data, _ = self.propfind("/photos/sub/", "1")
        self.assertIn("/photos/sub/x.txt", dav_hrefs(dav_xml(data)))

        dest = {"Destination": f"http://127.0.0.1:{self.port}/photos/renamed.txt"}
        self.assertIn(self.dav("MOVE", "/photos/new.txt", headers=dest)[0], (201, 204))
        self.assertEqual(self.dav("GET", "/photos/new.txt")[0], 404)
        self.assertEqual(self.dav("GET", "/photos/renamed.txt")[1], b"abcdef")
        # Overwrite: F refuses an existing destination.
        dest_f = dict(dest, Overwrite="F", Destination=f"http://127.0.0.1:{self.port}/photos/hello.txt")
        self.assertEqual(self.dav("MOVE", "/photos/renamed.txt", headers=dest_f)[0], 412)
        # A move must stay inside the same directory.
        cross = {"Destination": f"http://127.0.0.1:{self.port}/other/file"}
        self.assertIn(self.dav("MOVE", "/photos/renamed.txt", headers=cross)[0], (409, 502))

        self.assertEqual(self.dav("COPY", "/photos/hello.txt",
                                  headers={"Destination": f"http://127.0.0.1:{self.port}/photos/copy.txt"})[0], 201)
        self.assertEqual(self.dav("GET", "/photos/copy.txt")[1], self.payload)

        self.assertEqual(self.dav("DELETE", "/photos/renamed.txt")[0], 204)
        self.assertEqual(self.dav("GET", "/photos/renamed.txt")[0], 404)
        self.assertEqual(self.dav("DELETE", "/photos/sub")[0], 204)
        self.assertEqual(self.dav("DELETE", "/photos/sub")[0], 404)
        # A whole dir can never be removed through the share.
        self.assertEqual(self.dav("DELETE", "/photos/")[0], 403)
        _, obj, _ = self.env.admin_req("GET", "/admin/bin")
        self.assertTrue(obj["items"], obj)
        self.assertFalse(self.env.app.listener.status()["running"])
        self.assertEqual(os.listdir(self.env.app.upload_dir) + os.listdir(self.env.app.download_dir), [])
        self.assertEqual((self.env.app.budget.active, self.env.app.budget.reserved), (0, 0))

    def test_lock_and_proppatch(self):
        st, obj = self.env.enable_share(writable=True, port=self.port)
        self.assertEqual(st, 200, obj)
        lockinfo = (b'<?xml version="1.0"?><D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/>'
                    b'</D:lockscope><D:locktype><D:write/></D:locktype><D:owner>tests</D:owner></D:lockinfo>')
        st, data, resp = self.dav("LOCK", "/photos/hello.txt", lockinfo, {"Timeout": "Second-3600"})
        self.assertEqual(st, 200, data)
        token = resp.getheader("Lock-Token")
        self.assertTrue(token and token.startswith("<opaquelocktoken:"), token)
        self.assertIn("opaquelocktoken:", data.decode())
        self.assertEqual(self.dav("UNLOCK", "/photos/hello.txt", headers={"Lock-Token": token})[0], 204)
        # A lock on a not-yet-existing file is accepted (clients then PUT it).
        self.assertIn(self.dav("LOCK", "/photos/not-yet.txt", lockinfo)[0], (200, 201))

        stamp = 1700000000
        body = (b'<?xml version="1.0"?><D:propertyupdate xmlns:D="DAV:"><D:set><D:prop>'
                b'<D:getlastmodified>%s</D:getlastmodified></D:prop></D:set></D:propertyupdate>'
                % email.utils.formatdate(stamp, usegmt=True).encode())
        st, data, _ = self.dav("PROPPATCH", "/photos/hello.txt", body)
        self.assertEqual(st, 207, data)
        self.assertIn(b"200 OK", data)
        # The modification time reaches the core as its nanosecond attribute tuple.
        call = [c for c in self.env.argv_log() if c[2] == "setattrs"][-1]
        self.assertEqual(call[3:], [self.dir, "hello.txt", "file",
                                    f"-1:-1:{stamp * 1_000_000_000}", ""])

    # ---- lifecycle ----------------------------------------------------
    def test_validation_and_bind_failure(self):
        st, obj = self.env.enable_share(host="share.local")
        self.assertEqual((st, obj["error"]), (400, "invalid_argument"), obj)
        st, obj = self.env.enable_share(port=self.env.port)
        self.assertEqual((st, obj["error"]), (400, "invalid_argument"), obj)
        st, obj = self.env.enable_share(writable="yes")
        self.assertEqual((st, obj["error"]), (400, "invalid_argument"), obj)
        st, obj = self.env.enable_share(nfs=True)
        self.assertEqual((st, obj["error"]), (400, "invalid_argument"), obj)

        blocker = socket.socket()
        blocker.bind(("127.0.0.1", 0))
        blocker.listen(1)
        try:
            st, obj = self.env.enable_share(port=blocker.getsockname()[1])
            self.assertEqual((st, obj["error"]), (400, "bind_failed"), obj)
        finally:
            blocker.close()
        # The running share is untouched.
        self.assertEqual(self.dav("GET", "/photos/hello.txt")[0], 200)
        self.assertEqual(self.env.app.config.share()["port"], self.port)

        st, obj = self.env.enable_share(enabled=False, port=self.port)
        self.assertEqual(st, 200, obj)
        self.assertFalse(obj["status"]["running"])
        with self.assertRaises(OSError):
            socket.create_connection(("127.0.0.1", self.port), timeout=2).close()

    def test_older_config_without_share_section_keeps_defaults(self):
        root = self.env.root
        self.env.close()
        cfg_path = os.path.join(root, "service", "service.json")
        listener = {"enabled": True, "host": "127.0.0.1", "port": free_port(),
                    "max_upload_bytes": 10, "allowed_hosts": []}
        with open(cfg_path, "w") as fh:
            json.dump({"version": 2, "user_listener": listener}, fh)
        self.env = Env(service_dir=os.path.join(root, "service"), root=root)
        self.assertEqual(self.env.app.config.share(),
                         {"enabled": False, "host": "127.0.0.1", "port": 8773, "writable": False,
                          "backend": os.environ.get("OKDISK_DAV_BACKEND", "native")})
        self.assertIsNone(self.env.app.config.notice())  # not an upgrade: the section is optional
        self.assertTrue(self.env.app.listener.status()["running"])

    def test_restart_from_saved_config(self):
        port = self.port
        self.env.close()
        self.env = Env(service_dir=os.path.join(self.env.root, "service"), root=self.env.root)
        status = self.env.app.share.status()
        self.assertTrue(status["running"], status)
        self.assertEqual(status["port"], port)
        self.assertEqual(dav_req(port, "GET", "/photos/hello.txt")[1], self.payload)

    def test_options_and_browser_guards(self):
        st, data, resp = self.dav("OPTIONS", "/")
        self.assertEqual(st, 200)
        self.assertIn("PROPFIND", resp.getheader("Allow"))
        self.assertIn("1", resp.getheader("DAV") or "")
        self.assertEqual(self.dav("PROPFIND", "/", PROPFIND_ALL,
                                  {"Depth": "0", "Origin": "http://evil.example"})[0], 403)
        self.assertEqual(self.dav("PROPFIND", "/", PROPFIND_ALL,
                                  {"Depth": "0", "Sec-Fetch-Site": "cross-site"})[0], 403)
        # A Host that is neither loopback nor the configured address is refused.
        self.assertEqual(dav_req(self.port, "PROPFIND", "/", PROPFIND_ALL,
                                 {"Depth": "0", "Host": "evil.example"})[0], 421)
        st, data, _ = self.dav("PROPFIND", "/", PROPFIND_ALL, {"Depth": "2"})
        self.assertEqual(st, 400)
        self.assertEqual(self.dav("POST", "/photos/hello.txt")[0], 405)


class UserApiTests(unittest.TestCase):
    def setUp(self):
        self.env = Env()
        st, obj = self.env.enable_listener(max_upload_bytes=1 << 20)
        assert st == 200, obj
        self.port = obj["status"]["port"]
        st, data, _ = user_req(self.port, "POST", "/v1/dirs", {"name": "docs", "replicas": 2})
        assert st == 201, data
        self.dir = jl(data)["id"]

    def tearDown(self):
        self.env.close()
        shutil.rmtree(self.env.root, ignore_errors=True)

    def fpath(self, p):
        return f"/v1/dirs/{self.dir}/files/{p}"

    def temp_files(self):
        out = []
        for d in (self.env.app.upload_dir, self.env.app.download_dir):
            out += os.listdir(d)
        return out

    def test_round_trip(self):
        data = os.urandom(300_000)
        st, body, _ = user_req(self.port, "PUT", self.fpath("a/b%20c.bin"), data)
        self.assertEqual(st, 201, body)
        res = jl(body)
        self.assertEqual(res["sha256"], hashlib.sha256(data).hexdigest())
        put_argv = [a for a in self.env.argv_log() if a[2] == "put"][0]
        self.assertEqual(put_argv[3:5], [self.dir, "a/b c.bin"])
        st, body, resp = user_req(self.port, "GET", self.fpath("a/b%20c.bin"))
        self.assertEqual(st, 200)
        self.assertEqual(body, data)
        self.assertEqual(resp.getheader("X-Content-SHA256"), hashlib.sha256(data).hexdigest())
        st, body, _ = user_req(self.port, "GET", f"/v1/dirs/{self.dir}/files")
        self.assertEqual(st, 200)
        self.assertEqual([f["path"] for f in jl(body)["files"]], ["a/b c.bin"])
        st, body, _ = user_req(self.port, "DELETE", self.fpath("a/b%20c.bin"))
        self.assertEqual(st, 200)
        st, body, _ = user_req(self.port, "GET", self.fpath("a/b%20c.bin"))
        self.assertEqual((st, jl(body)["error"]), (404, "not_found"))
        self.assertEqual(self.temp_files(), [])
        self.assertEqual((self.env.app.budget.active, self.env.app.budget.reserved), (0, 0))

    def test_download_single_ranges(self):
        payload = os.urandom(180_000)
        path = self.fpath("sub/range%20test.bin")
        st, body, _ = user_req(self.port, "PUT", path, payload)
        self.assertEqual(st, 201, body)
        generation = str(jl(body)["generation"])
        end = len(payload) - 1
        huge = "9" * 5000
        cases = [("bytes=0-65535", 0, 65535), ("bytes=65536-131071", 65536, 131071),
                 ("bytes=65530-65542", 65530, 65542), ("bytes=131072-", 131072, end),
                 ("Bytes=00179990-999999", 179990, end), ("bytes=-31", end - 30, end),
                 (f"bytes={end}-{huge}", end, end), (f"bytes=-{huge}", 0, end),
                 (f"bytes={'0' * 5000}1-1", 1, 1)]
        for value, start, stop in cases:
            with self.subTest(range=value[:48]):
                resp = assert_partial(self, user_req(self.port, "GET", path, headers={"Range": value}),
                                      payload, start, stop)
                self.assertEqual(resp.getheader("X-OKDisk-Generation"), generation)
                self.assertEqual(resp.getheader("Content-Type"), "application/octet-stream")
                self.assertEqual(resp.getheader("Content-Disposition"), "attachment; filename*=UTF-8''range%20test.bin")

    def test_download_range_bounds_and_ignored_ranges(self):
        path = self.fpath("bounds")
        self.assertEqual(user_req(self.port, "PUT", path, b"abc")[0], 201)
        empty = self.fpath("empty")
        self.assertEqual(user_req(self.port, "PUT", empty, b"")[0], 201)
        invalid = ("bytes=3-", "bytes=4-5", "bytes=2-1", "bytes=-0", "bytes=bad", "bytes=-",
                   "bytes=1 -2", "bytes=" + "9" * 5000 + "-")
        cases = [(path, 3, value) for value in invalid] + [(empty, 0, "bytes=0-"), (empty, 0, "bytes=-1")]
        for target, size, value in cases:
            with self.subTest(range=value[:48], size=size):
                st, body, resp = user_req(self.port, "GET", target, headers={"Range": value})
                self.assertEqual((st, jl(body)["error"]), (416, "range_not_satisfiable"))
                self.assertEqual(resp.getheader("Content-Range"), f"bytes */{size}")
                self.assertIsNone(resp.getheader("X-Content-SHA256"))
        for headers in ({}, {"Range": "items=0-1"}, {"Range": "bytes=0-0, 2-2"}):
            st, body, resp = user_req(self.port, "GET", path, headers=headers)
            self.assertEqual((st, body), (200, b"abc"))
            self.assertEqual(resp.getheader("Content-Length"), "3")
            self.assertEqual(resp.getheader("Accept-Ranges"), "bytes")
            self.assertIsNone(resp.getheader("Content-Range"))
        with contextlib.closing(http.client.HTTPConnection("127.0.0.1", self.port, timeout=20)) as conn:
            conn.putrequest("GET", path)
            conn.putheader("Range", "bytes=0-0")
            conn.putheader("Range", "bytes=1-1")
            conn.endheaders()
            resp = conn.getresponse()
            self.assertEqual((resp.status, resp.read()), (200, b"abc"))
        st, body, resp = user_req(self.port, "GET", empty)
        self.assertEqual((st, body, resp.getheader("Content-Length")), (200, b"", "0"))
        st, body, resp = user_req(self.port, "GET", self.fpath("missing"), headers={"Range": "bytes=4-"})
        self.assertEqual((st, jl(body)["error"]), (404, "not_found"))
        self.assertIsNone(resp.getheader("Content-Range"))
        self.assertEqual(self.temp_files(), [])
        self.assertEqual((self.env.app.budget.active, self.env.app.budget.reserved), (0, 0))

    def test_download_range_version(self):
        path = self.fpath("version")
        old, new = b"unchanged prefix / old", b"unchanged prefix / new"
        self.assertEqual(user_req(self.port, "PUT", path, old)[0], 201)
        h = {"Range": "bytes=0-8"}
        resp = assert_partial(self, user_req(self.port, "GET", path, headers=h), old, 0, 8)
        etag = resp.getheader("ETag")
        assert_partial(self, user_req(self.port, "GET", path, headers={**h, "If-Range": etag + " \t"}), old, 0, 8)
        self.assertEqual(user_req(self.port, "PUT", path, new)[0], 201)
        updated = assert_partial(self, user_req(self.port, "GET", path, headers=h), new, 0, 8)
        self.assertNotEqual(updated.getheader("ETag"), etag)
        for validator in (etag, "W/" + updated.getheader("ETag"), "Wed, 21 Oct 2015 07:28:00 GMT"):
            st, body, resp = user_req(self.port, "GET", path, headers={**h, "If-Range": validator})
            self.assertEqual((st, body), (200, new))
            self.assertEqual(resp.getheader("ETag"), updated.getheader("ETag"))
            self.assertIsNone(resp.getheader("Content-Range"))

    def test_idempotency(self):
        h = {"Idempotency-Key": "k-1"}
        st, b1, _ = user_req(self.port, "PUT", self.fpath("x"), b"one", headers=h)
        self.assertEqual(st, 201)
        st, b2, _ = user_req(self.port, "PUT", self.fpath("x"), b"one", headers=h)
        self.assertEqual(st, 200)
        self.assertTrue(jl(b2)["replayed"])
        self.assertEqual(jl(b1)["generation"], jl(b2)["generation"])
        st, b3, _ = user_req(self.port, "PUT", self.fpath("x"), b"two", headers=h)
        self.assertEqual((st, jl(b3)["error"]), (409, "idempotency_conflict"))
        st, _, _ = user_req(self.port, "PUT", self.fpath("x"), b"two", headers={"Idempotency-Key": "-bad"})
        self.assertEqual(st, 400)

    def test_tokenless_access_and_browser_guards(self):
        # No credential is needed (or looked at): a stale Authorization header is ignored.
        st, data, resp = user_req(self.port, "PUT", self.fpath("x"), b"hi")
        self.assertEqual(st, 201, data)
        self.assertIsNone(resp.getheader("WWW-Authenticate"))
        self.assertEqual(resp.getheader("Cross-Origin-Resource-Policy"), "same-origin")
        st, data, _ = user_req(self.port, "GET", self.fpath("x"), headers={"Authorization": "Bearer okd_old"})
        self.assertEqual((st, data), (200, b"hi"))
        puts = sum(1 for a in self.env.argv_log() if a[2] in ("put", "delete", "mkdir"))
        st, _, _ = user_req(self.port, "GET", self.fpath("x"), headers={"Origin": "https://evil.example"})
        self.assertEqual(st, 403)
        st, _, _ = user_req(self.port, "DELETE", self.fpath("x"), headers={"Origin": "null"})
        self.assertEqual(st, 403)
        st, _, _ = user_req(self.port, "PUT", self.fpath("x"), b"evil", headers={"Sec-Fetch-Site": "cross-site"})
        self.assertEqual(st, 403)
        st, _, _ = user_req(self.port, "GET", self.fpath("x"), headers={"Sec-Fetch-Site": "same-site"})
        self.assertEqual(st, 403)
        st, _, _ = user_req(self.port, "POST", "/v1/dirs", b'{"name": "x", "replicas": 1}',
                            headers={"Content-Type": "text/plain"})
        self.assertEqual(st, 415)
        st, _, resp = user_req(self.port, "OPTIONS", self.fpath("x"),
                               headers={"Origin": "https://evil.example", "Access-Control-Request-Method": "DELETE"})
        self.assertIn(st, (403, 405))
        self.assertFalse([k for k in resp.headers if k.lower().startswith("access-control-")])
        st, _, _ = user_req(self.port, "GET", self.fpath("x"), headers={"Host": "evil.example"})
        self.assertEqual(st, 421)
        self.assertEqual(sum(1 for a in self.env.argv_log() if a[2] in ("put", "delete", "mkdir")), puts)
        st, data, _ = user_req(self.port, "GET", self.fpath("x"), headers={"Sec-Fetch-Site": "none"})
        self.assertEqual((st, data), (200, b"hi"))

    def test_user_port_has_no_admin_routes(self):
        for path in ("/", "/api/status", "/api/listener", "/static/app.js"):
            st, _, _ = user_req(self.port, "GET", path, headers={"X-OKDisk-Admin": "1"})
            self.assertEqual(st, 404, path)
        st, _, _ = user_req(self.port, "PUT", "/api/listener", {"enabled": False, "host": "127.0.0.1", "port": 1},
                            headers={"X-OKDisk-Admin": "1"})
        self.assertNotIn(st, (200, 201))
        self.assertTrue(self.env.app.listener.status()["running"])

    def test_path_validation(self):
        for bad in ("../etc/passwd", "a/%2e%2e/b", "a//b", "-rf", "a/%00b", "%2Fetc", "a%5Cb",
                    "x" * 256, "/".join(["abcdefgh"] * 120)):
            st, body, _ = user_req(self.port, "PUT", self.fpath(bad), b"x")
            self.assertEqual(st, 400, (bad, body))
        st, _, _ = user_req(self.port, "GET", "/v1/dirs/..%2F/files/x")
        self.assertEqual(st, 400)
        st, _, _ = user_req(self.port, "GET", f"/v1/dirs/{self.dir.upper()}/files/x")
        self.assertEqual(st, 400)
        self.assertFalse([a for a in self.env.argv_log() if a[2] == "put"])

    def test_size_limits_and_framing(self):
        # Oversized declared length: answered with 413 before any body byte is read.
        s = socket.create_connection(("127.0.0.1", self.port), timeout=10)
        s.sendall((f"PUT {self.fpath('big')} HTTP/1.1\r\nHost: 127.0.0.1:{self.port}\r\n"
                   f"Content-Length: {(1 << 20) + 1}\r\n\r\n").encode())
        resp = b""
        while True:
            chunk = s.recv(65536)
            if not chunk:
                break
            resp += chunk
        s.close()
        self.assertTrue(resp.startswith(b"HTTP/1.1 413"), resp)
        # Chunked transfer encoding is refused.
        conn = http.client.HTTPConnection("127.0.0.1", self.port, timeout=10)
        conn.putrequest("PUT", self.fpath("c"))
        conn.putheader("Transfer-Encoding", "chunked")
        conn.endheaders()
        conn.send(b"3\r\nabc\r\n0\r\n\r\n")
        resp = conn.getresponse()
        self.assertEqual(resp.status, 411)
        conn.close()
        self.assertFalse([a for a in self.env.argv_log() if a[2] == "put"])

    def raw_expect(self, path, length, extra="", send_body=None):
        s = socket.create_connection(("127.0.0.1", self.port), timeout=10)
        hdr = (f"PUT {path} HTTP/1.1\r\nHost: 127.0.0.1:{self.port}\r\n"
               f"Content-Length: {length}\r\nExpect: 100-continue\r\n{extra}")
        s.sendall((hdr + "\r\n").encode())
        first = s.recv(65536)
        if not first.startswith(b"HTTP/1.1 100"):
            # Error responses close the connection: read the whole response.
            while True:
                chunk = s.recv(65536)
                if not chunk:
                    break
                first += chunk
        rest = b""
        if send_body is not None and first.startswith(b"HTTP/1.1 100"):
            s.sendall(send_body)
            s.settimeout(10)
            while True:
                chunk = s.recv(65536)
                if not chunk:
                    break
                rest += chunk
                if b"\r\n\r\n" in rest and b"}" in rest:
                    break
        s.close()
        return first, rest

    def test_expect_continue_preflight(self):
        first, _ = self.raw_expect(self.fpath("e"), 5, extra="Origin: https://evil.example\r\n")
        self.assertTrue(first.startswith(b"HTTP/1.1 403"), first)
        first, _ = self.raw_expect(self.fpath("e"), 10 << 20)
        self.assertTrue(first.startswith(b"HTTP/1.1 413"), first)
        self.env.faults(preflight="replica_unavailable")
        first, _ = self.raw_expect(self.fpath("e"), 5)
        self.assertTrue(first.startswith(b"HTTP/1.1 503"), first)
        self.assertIn(b"Retry-After: 30", first)
        self.assertIn(b"replica_unavailable", first)
        self.env.faults()
        pre = sum(1 for a in self.env.argv_log() if a[2] == "preflight")
        first, rest = self.raw_expect(self.fpath("e"), 5, send_body=b"hello")
        self.assertTrue(first.startswith(b"HTTP/1.1 100"), first)
        self.assertIn(b"201 Created", first + rest)
        self.assertEqual(sum(1 for a in self.env.argv_log() if a[2] == "preflight"), pre + 1)
        first, _ = self.raw_expect(f"/v1/dirs/{'0' * 32}/files/e", 5)
        self.assertTrue(first.startswith(b"HTTP/1.1 404"), first)

    def test_preflight_without_expect(self):
        self.env.faults(preflight="replica_unavailable")
        st, body, resp = user_req(self.port, "PUT", self.fpath("p"), b"data")
        self.assertEqual(st, 503)
        self.assertFalse([a for a in self.env.argv_log() if a[2] == "put"])

    def test_unavailable_maps_to_503(self):
        self.env.faults(put="replica_unavailable")
        st, body, resp = user_req(self.port, "PUT", self.fpath("p"), b"data")
        self.assertEqual((st, jl(body)["error"]), (503, "replica_unavailable"))
        self.assertEqual(resp.getheader("Retry-After"), "30")
        self.env.faults(put="read_only")
        st, body, resp = user_req(self.port, "PUT", self.fpath("p"), b"data")
        self.assertEqual(st, 503)
        self.assertIsNone(resp.getheader("Retry-After"))
        self.env.faults(get="in_doubt")
        st, body, _ = user_req(self.port, "GET", self.fpath("p"))
        self.assertEqual(st, 503)
        self.assertEqual(self.temp_files(), [])

    def test_verified_read(self):
        user_req(self.port, "PUT", self.fpath("v"), b"precious bytes")
        self.env.faults(get_corrupt=True)
        # The fake corrupts byte zero, outside the requested slice. Verification must still fail.
        for headers in ({}, {"Range": "bytes=1-7"}, {"Range": "bytes=999-"}):
            st, body, resp = user_req(self.port, "GET", self.fpath("v"), headers=headers)
            self.assertEqual((st, jl(body)["error"]), (500, "verification_failed"))
            self.assertNotIn(b"recious", body)
            self.assertIsNone(resp.getheader("Content-Range"))
        self.env.faults(get_no_sha=True)
        st, body, _ = user_req(self.port, "GET", self.fpath("v"), headers={"Range": "bytes=1-7"})
        self.assertEqual((st, jl(body)["error"]), (500, "verification_failed"))
        self.assertEqual(self.temp_files(), [])

    def test_put_verification(self):
        self.env.faults(put_wrong_sha=True)
        st, body, _ = user_req(self.port, "PUT", self.fpath("w"), b"abc")
        self.assertEqual((st, jl(body)["error"]), (500, "verification_failed"))
        self.env.faults()
        st, body, _ = user_req(self.port, "PUT", self.fpath("w"), b"abc",
                               headers={"X-Content-SHA256": "0" * 64})
        self.assertEqual((st, jl(body)["error"]), (400, "digest_mismatch"))

    def test_disconnect_mid_upload_cleans_up(self):
        s = socket.create_connection(("127.0.0.1", self.port), timeout=10)
        s.sendall((f"PUT {self.fpath('d')} HTTP/1.1\r\nHost: 127.0.0.1:{self.port}\r\n"
                   f"Content-Length: 100000\r\n\r\n").encode() + b"x" * 1000)
        time.sleep(0.2)
        s.close()
        deadline = time.time() + 5
        while time.time() < deadline and (self.temp_files() or self.env.app.budget.active):
            time.sleep(0.05)
        self.assertEqual(self.temp_files(), [])
        self.assertEqual((self.env.app.budget.active, self.env.app.budget.reserved), (0, 0))
        self.assertFalse([a for a in self.env.argv_log() if a[2] == "put"])

    def test_transfer_budget(self):
        self.env.app.budget.max_transfers = 0
        st, body, resp = user_req(self.port, "PUT", self.fpath("b"), b"x")
        self.assertEqual((st, jl(body)["error"]), (503, "busy"))
        self.env.app.budget.max_transfers = 8
        self.env.app.budget.max_temp_bytes = 10
        st, body, _ = user_req(self.port, "PUT", self.fpath("b"), b"x" * 11)
        self.assertEqual(st, 503)
        self.env.app.budget.max_temp_bytes = 1 << 30
        self.env.app.budget.disk_reserve = 1 << 62
        st, body, _ = user_req(self.port, "PUT", self.fpath("b"), b"x")
        self.assertEqual(st, 507)

    def test_download_budget_and_staging_limit(self):
        user_req(self.port, "PUT", self.fpath("f"), b"y" * 5000)
        budget = self.env.app.budget
        # One download reserves max_upload_bytes (1 MiB); budget fits exactly one.
        budget.max_temp_bytes = (1 << 20) + 10
        self.env.faults(sleep=1, sleep_cmd="get")
        import threading
        results = {}
        def read_range():
            return user_req(self.port, "GET", self.fpath("f"), headers={"Range": "bytes=4096-4096"})

        t = threading.Thread(target=lambda: results.setdefault("a", read_range()))
        t.start()
        try:
            deadline = time.time() + 5
            while budget.active == 0 and time.time() < deadline:
                time.sleep(0.01)
            st, body, _ = read_range()
            self.assertEqual((st, jl(body)["error"]), (503, "busy"))
            st, body, _ = user_req(self.port, "PUT", self.fpath("g"), b"z" * 100)
            self.assertEqual(st, 503)
        finally:
            t.join()
        assert_partial(self, results["a"], b"y" * 5000, 4096, 4096)
        budget.max_temp_bytes = 1 << 30
        # Keep the fake's cumulative argv log from hitting RLIMIT_FSIZE before the output does.
        os.unlink(os.path.join(self.env.state, "argv.log"))
        # Staged output larger than the per-file cap: CLI killed, 507, nothing left behind.
        self.env.faults()
        st, obj = self.env.enable_listener(port=self.port, max_upload_bytes=1000)
        self.assertEqual(st, 200, obj)
        st, body, resp = read_range()
        self.assertEqual((st, jl(body)["error"]), (507, "staging_limit"))
        self.assertIsNone(resp.getheader("Content-Range"))
        self.assertEqual(self.temp_files(), [])
        self.assertEqual((budget.active, budget.reserved), (0, 0))

    def raw(self, request_bytes):
        s = socket.create_connection(("127.0.0.1", self.port), timeout=10)
        s.sendall(request_bytes)
        data = b""
        while True:
            chunk = s.recv(65536)
            if not chunk:
                break
            data += chunk
        s.close()
        return data

    def test_framing(self):
        base = f"Host: 127.0.0.1:{self.port}\r\n"
        r = self.raw((f"PUT {self.fpath('a')} HTTP/1.1\r\n{base}Content-Length: 3\r\nContent-Length: 3\r\n\r\nabc").encode())
        self.assertTrue(r.startswith(b"HTTP/1.1 400"), r)
        self.assertIn(b"Connection: close", r)
        r = self.raw((f"PUT {self.fpath('a')} HTTP/1.1\r\n{base}Content-Length: -3\r\n\r\n").encode())
        self.assertTrue(r.startswith(b"HTTP/1.1 400"), r)
        r = self.raw((f"PUT {self.fpath('a')} HTTP/1.1\r\n{base}Content-Length: 0x10\r\n\r\n").encode())
        self.assertTrue(r.startswith(b"HTTP/1.1 400"), r)
        r = self.raw((f"GET {self.fpath('a')} HTTP/1.1\r\n{base}Content-Length: 5\r\n\r\nhello"
                      f"GET /v1/health HTTP/1.1\r\nHost: 127.0.0.1:{self.port}\r\n\r\n").encode())
        self.assertTrue(r.startswith(b"HTTP/1.1 400"), r)
        self.assertEqual(r.count(b"HTTP/1.1 "), 1)  # smuggled second request not served
        r = self.raw((f"PUT {self.fpath('a')} HTTP/1.1\r\n{base}Transfer-Encoding: chunked\r\n"
                      "Expect: 100-continue\r\n\r\n").encode())
        self.assertTrue(r.startswith(b"HTTP/1.1 411"), r)
        self.assertNotIn(b"100 Continue", r)
        r = self.raw((f"PUT {self.fpath('a')} HTTP/1.1\r\n{base}Content-Length: 3\r\nTransfer-Encoding: chunked\r\n\r\n").encode())
        self.assertTrue(r.startswith(b"HTTP/1.1 411"), r)
        self.assertFalse([a for a in self.env.argv_log() if a[2] == "put"])

    def test_mkdir_validation(self):
        for body in ({"name": "x"}, {"name": "x", "replicas": True}, {"name": "-x", "replicas": 1},
                     {"name": "x", "replicas": 0}):
            st, data, _ = user_req(self.port, "POST", "/v1/dirs", body)
            self.assertEqual(st, 400, body)


def write_legacy_service_dir(service_dir, listener, tokens=True):
    """A service dir as written by the token-authenticated versions (config version 1)."""
    os.makedirs(service_dir, mode=0o700)
    with open(os.path.join(service_dir, ".okdisk-service"), "w") as fh:
        fh.write("okdiskd service directory\n")
    with open(os.path.join(service_dir, "admin.token"), "w") as fh:
        fh.write("legacy-admin-token-" + "x" * 40 + "\n")
    cfg = {"version": 1, "user_listener": listener,
           "user_tokens": [{"id": "abc123", "name": "laptop", "created_at": "2026-01-01T00:00:00Z",
                            "sha256": "0" * 64}] if tokens else []}
    with open(os.path.join(service_dir, "service.json"), "w") as fh:
        json.dump(cfg, fh)


def port_open(port):
    try:
        with socket.create_connection(("127.0.0.1", port), timeout=1):
            return True
    except OSError:
        return False


class LegacyUpgradeTests(unittest.TestCase):
    """Upgrading from the token-authenticated versions never reopens their listener unauthenticated."""

    def setUp(self):
        self.root = tempfile.mkdtemp(prefix="okdisk-upg-")
        self.addCleanup(shutil.rmtree, self.root, True)
        self.svc = os.path.join(self.root, "service")
        self.uport = free_port()
        self.envs = []
        self.addCleanup(self._close_all)

    def _close_all(self):
        for env in self.envs:
            try:
                env.close()
            except Exception:
                pass

    def start(self):
        env = Env(service_dir=self.svc, root=self.root)
        self.envs.append(env)
        return env

    def stop(self, env):
        env.close()
        self.envs.remove(env)

    def saved(self):
        with open(os.path.join(self.svc, "service.json")) as fh:
            return json.load(fh)

    def test_enabled_legacy_listener_stays_closed_until_reenabled(self):
        write_legacy_service_dir(self.svc, {"enabled": True, "host": "127.0.0.1", "port": self.uport,
                                            "max_upload_bytes": 4096, "allowed_hosts": []})
        env = self.start()
        self.assertFalse(env.app.listener.status()["running"])
        self.assertFalse(port_open(self.uport))
        saved = self.saved()
        self.assertEqual(saved["version"], 2)
        self.assertNotIn("user_tokens", saved)
        self.assertFalse(saved["user_listener"]["enabled"])
        self.assertEqual(saved["user_listener"]["port"], self.uport)  # other settings kept
        self.assertEqual(saved["user_listener"]["max_upload_bytes"], 4096)
        self.assertFalse(os.path.lexists(os.path.join(self.svc, "admin.token")))
        st, obj, _ = env.admin_req("GET", "/api/listener")
        self.assertEqual(st, 200)
        self.assertIn("disabled during the upgrade", obj["notice"])
        _, status, _ = env.admin_req("GET", "/api/status")
        self.assertIn("disabled during the upgrade", status["service"]["notice"])
        # Restarts keep it closed (the migrated config is stable).
        self.stop(env)
        env = self.start()
        self.assertFalse(env.app.listener.status()["running"])
        self.assertFalse(port_open(self.uport))
        _, obj, _ = env.admin_req("GET", "/api/listener")
        self.assertIsNotNone(obj["notice"])
        # A request without the admin header cannot re-enable it.
        cfg = dict(obj["config"], enabled=True)
        st, _, _ = env.admin_req("PUT", "/api/listener", cfg, admin_header=False)
        self.assertEqual(st, 403)
        self.assertFalse(port_open(self.uport))
        # Explicit local re-enable: opens, clears the notice, serves tokenless requests.
        st, obj, _ = env.admin_req("PUT", "/api/listener", cfg)
        self.assertEqual(st, 200, obj)
        self.assertTrue(obj["status"]["running"])
        self.assertIsNone(obj["notice"])
        self.assertEqual(user_req(self.uport, "GET", "/v1/health")[0], 200)
        st, data, _ = user_req(self.uport, "POST", "/v1/dirs", {"name": "after", "replicas": 1})
        self.assertEqual(st, 201, data)
        self.assertNotIn("notice", self.saved())
        # ... and from then on restarts bring it back up.
        for _ in range(2):
            self.stop(env)
            env = self.start()
            self.assertTrue(env.app.listener.status()["running"])
            self.assertEqual(user_req(self.uport, "GET", "/v1/health")[0], 200)
            _, obj, _ = env.admin_req("GET", "/api/listener")
            self.assertIsNone(obj["notice"])

    def test_disabled_legacy_listener_drops_tokens_without_notice(self):
        write_legacy_service_dir(self.svc, {"enabled": False, "host": "127.0.0.1", "port": self.uport})
        env = self.start()
        self.assertFalse(env.app.listener.status()["running"])
        saved = self.saved()
        self.assertEqual(saved["version"], 2)
        self.assertNotIn("user_tokens", saved)
        self.assertNotIn("notice", saved)
        self.assertFalse(os.path.lexists(os.path.join(self.svc, "admin.token")))

    def test_unversioned_or_token_only_dirs(self):
        # No service.json at all (listener was never configured): only the stale token file goes.
        write_legacy_service_dir(self.svc, {}, tokens=False)
        os.unlink(os.path.join(self.svc, "service.json"))
        env = self.start()
        self.assertFalse(os.path.lexists(os.path.join(self.svc, "admin.token")))
        self.assertFalse(env.app.listener.status()["running"])
        self.stop(env)
        # A config without a version is treated as legacy too.
        with open(os.path.join(self.svc, "service.json"), "w") as fh:
            json.dump({"user_listener": {"enabled": True, "host": "127.0.0.1", "port": self.uport}}, fh)
        env = self.start()
        self.assertFalse(env.app.listener.status()["running"])
        self.assertFalse(port_open(self.uport))
        self.assertFalse(self.saved()["user_listener"]["enabled"])

    def test_admin_token_symlink_removed_not_followed(self):
        write_legacy_service_dir(self.svc, {"enabled": False, "host": "127.0.0.1", "port": self.uport})
        target = os.path.join(self.root, "elsewhere.txt")
        with open(target, "w") as fh:
            fh.write("keep me")
        os.unlink(os.path.join(self.svc, "admin.token"))
        os.symlink(target, os.path.join(self.svc, "admin.token"))
        self.start()
        self.assertFalse(os.path.lexists(os.path.join(self.svc, "admin.token")))
        with open(target) as fh:
            self.assertEqual(fh.read(), "keep me")

    def test_migration_save_failure_keeps_listener_closed(self):
        from okdisk_service.config import ServiceConfig
        write_legacy_service_dir(self.svc, {"enabled": True, "host": "127.0.0.1", "port": self.uport})
        with open(os.path.join(self.svc, "service.json")) as fh:
            original = fh.read()
        real_write = ServiceConfig._write

        def boom(self, data):
            raise OSError("disk full")
        ServiceConfig._write = boom
        try:
            env = self.start()
        finally:
            ServiceConfig._write = real_write
        self.assertFalse(env.app.listener.status()["running"])
        self.assertFalse(port_open(self.uport))
        self.assertIn("disk full", env.app.config.migration_error)
        _, obj, _ = env.admin_req("GET", "/api/listener")
        self.assertIn("disk full", obj["migration_error"])
        self.assertFalse(obj["config"]["enabled"])
        # Nothing on disk was changed: the token file is only removed after a successful save.
        with open(os.path.join(self.svc, "service.json")) as fh:
            self.assertEqual(fh.read(), original)
        self.assertTrue(os.path.exists(os.path.join(self.svc, "admin.token")))
        # The next start completes the migration, still without opening the listener.
        self.stop(env)
        env = self.start()
        self.assertIsNone(env.app.config.migration_error)
        self.assertFalse(port_open(self.uport))
        self.assertEqual(self.saved()["version"], 2)
        self.assertFalse(os.path.lexists(os.path.join(self.svc, "admin.token")))

    def test_daemon_process_upgrade(self):
        """The real okdiskd entry point on a legacy service dir (with the obsolete flag)."""
        write_legacy_service_dir(self.svc, {"enabled": True, "host": "127.0.0.1", "port": self.uport})
        port = free_port()
        argv = [sys.executable, "-I", os.path.join(ROOT, "linux", "service", "okdiskd.py"),
                "--state", os.path.join(self.root, "state"), "--service-dir", self.svc, "--cli", FAKE,
                "--admin-port", str(port), "--print-login-url"]
        for _ in range(2):  # upgrade start, then a plain restart
            proc = subprocess.Popen(argv, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
            try:
                line = proc.stdout.readline()
                self.assertIn(f"http://127.0.0.1:{port}/", line)
                self.assertFalse(port_open(self.uport))
                conn = http.client.HTTPConnection("127.0.0.1", port, timeout=5)
                conn.request("GET", "/api/listener", headers={"X-OKDisk-Admin": "1"})
                resp = conn.getresponse()
                obj = json.loads(resp.read())
                conn.close()
                self.assertEqual(resp.status, 200)
                self.assertFalse(obj["status"]["running"])
                self.assertIn("disabled during the upgrade", obj["notice"])
            finally:
                proc.send_signal(signal.SIGTERM)
                self.assertEqual(proc.wait(timeout=10), 0)
                err = proc.stderr.read()
                proc.stdout.close()
                proc.stderr.close()
            self.assertNotIn("legacy-admin-token", err)
            self.assertNotIn("NO login", err)
        self.assertFalse(os.path.lexists(os.path.join(self.svc, "admin.token")))


def write_tls_service_dir(service_dir, listener):
    """A service dir as written by the TLS-capable, tokenless version (config version 2)."""
    os.makedirs(service_dir, mode=0o700)
    with open(os.path.join(service_dir, ".okdisk-service"), "w") as fh:
        fh.write("okdiskd service directory\n")
    with open(os.path.join(service_dir, "service.json"), "w") as fh:
        json.dump({"version": 2, "user_listener": listener}, fh)


class LegacyTlsConfigTests(unittest.TestCase):
    """Configs that still carry tls_cert/tls_key keep starting: TLS is dropped, plain HTTP serves."""

    def setUp(self):
        self.root = tempfile.mkdtemp(prefix="okdisk-tls-")
        self.addCleanup(shutil.rmtree, self.root, True)
        self.svc = os.path.join(self.root, "service")
        self.uport = free_port()
        self.envs = []
        self.addCleanup(lambda: [e.close() for e in self.envs])

    def start(self):
        env = Env(service_dir=self.svc, root=self.root)
        self.envs.append(env)
        return env

    def saved(self):
        with open(os.path.join(self.svc, "service.json")) as fh:
            return json.load(fh)

    def tls_listener(self, host="127.0.0.1", cert=None):
        cert = cert or os.path.join(self.root, "gone-cert.pem")  # need not exist any more
        return {"enabled": True, "host": host, "port": self.uport, "tls_cert": cert,
                "tls_key": os.path.join(self.root, "gone-key.pem"), "max_upload_bytes": 4096,
                "allowed_hosts": []}

    def test_enabled_tls_listener_restarts_as_plain_http(self):
        write_tls_service_dir(self.svc, self.tls_listener())
        env = self.start()
        status = env.app.listener.status()
        self.assertTrue(status["running"], status)
        self.assertIsNone(status["error"])
        self.assertEqual(user_req(self.uport, "GET", "/v1/health")[0], 200)  # plain HTTP
        saved = self.saved()
        self.assertEqual(saved["version"], 2)
        self.assertNotIn("tls_cert", saved["user_listener"])
        self.assertNotIn("tls_key", saved["user_listener"])
        self.assertTrue(saved["user_listener"]["enabled"])
        self.assertEqual(saved["user_listener"]["max_upload_bytes"], 4096)
        self.assertNotIn("notice", saved)
        _, obj, _ = env.admin_req("GET", "/api/listener")
        self.assertNotIn("tls_cert", obj["config"])
        self.assertIsNone(obj["notice"])
        # The admin UI round-trips the config it was given: accepted.
        st, obj, _ = env.admin_req("PUT", "/api/listener", obj["config"])
        self.assertEqual(st, 200, obj)

    def test_lan_tls_listener_restarts_as_plain_http(self):
        host = lan_ip() or "0.0.0.0"
        write_tls_service_dir(self.svc, self.tls_listener(host=host))
        env = self.start()
        status = env.app.listener.status()
        self.assertTrue(status["running"], status)
        self.assertEqual(status["host"], host)
        connect = host if host != "0.0.0.0" else "127.0.0.1"
        st, body, _ = user_req_host(connect, self.uport, "GET", "/v1/health", {"Host": f"nas.lan:{self.uport}"})
        self.assertEqual(st, 200, body)

    def test_rewrite_failure_does_not_break_startup(self):
        from okdisk_service.config import ServiceConfig
        write_tls_service_dir(self.svc, self.tls_listener())
        real_write = ServiceConfig._write

        def boom(self, data):
            raise OSError("read-only fs")
        ServiceConfig._write = boom
        try:
            env = self.start()
        finally:
            ServiceConfig._write = real_write
        self.assertTrue(env.app.listener.status()["running"])
        self.assertNotIn("tls_cert", env.app.config.listener())
        self.assertIn("tls_cert", self.saved()["user_listener"])  # unchanged on disk, retried later
        env.close()
        self.envs.remove(env)
        env = self.start()
        self.assertTrue(env.app.listener.status()["running"])
        self.assertNotIn("tls_cert", self.saved()["user_listener"])

    def test_daemon_process_starts_with_tls_config(self):
        write_tls_service_dir(self.svc, self.tls_listener())
        port = free_port()
        proc = subprocess.Popen([sys.executable, "-I", os.path.join(ROOT, "linux", "service", "okdiskd.py"),
                                 "--state", os.path.join(self.root, "state"), "--service-dir", self.svc,
                                 "--cli", FAKE, "--admin-port", str(port)],
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        try:
            line = proc.stdout.readline()
            self.assertIn(f"http://127.0.0.1:{port}/", line)
            deadline = time.time() + 5
            while not port_open(self.uport) and time.time() < deadline:
                time.sleep(0.05)
            self.assertEqual(user_req(self.uport, "GET", "/v1/health")[0], 200)
        finally:
            proc.send_signal(signal.SIGTERM)
            self.assertEqual(proc.wait(timeout=10), 0)
            err = proc.stderr.read()
            proc.stdout.close()
            proc.stderr.close()
        self.assertNotIn("WITHOUT authentication", err)
        self.assertNotIn("listener error", err)


class DirFolderApiTests(unittest.TestCase):
    """Client dir/folder/browse routes (shared with the admin mirror)."""

    def setUp(self):
        self.env = Env()
        st, obj = self.env.enable_listener(max_upload_bytes=1 << 20)
        assert st == 200, obj
        self.port = obj["status"]["port"]
        self.dir = self.mkdir("docs")

    def tearDown(self):
        self.env.close()
        shutil.rmtree(self.env.root, ignore_errors=True)

    def req(self, method, path, body=None, headers=None):
        st, data, resp = user_req(self.port, method, path, body, headers)
        try:
            return st, jl(data), resp
        except ValueError:
            return st, data, resp

    def mkdir(self, name):
        st, obj, _ = self.req("POST", "/v1/dirs", {"name": name, "replicas": 1})
        assert st == 201, obj
        return obj["id"]

    def put(self, path, data=b"x"):
        st, obj, _ = self.req("PUT", f"/v1/dirs/{self.dir}/files/{path}", data)
        self.assertEqual(st, 201, obj)

    def browse(self, path=None):
        q = "" if path is None else "?path=" + urllib.parse.quote(path, safe="")
        return self.req("GET", f"/v1/dirs/{self.dir}/browse{q}")

    def calls(self, *cmds):
        return [a[2:] for a in self.env.argv_log() if a[2] in cmds]

    def test_list_rename_delete_dirs(self):
        other = self.mkdir("photos")
        st, obj, _ = self.req("GET", "/v1/dirs")
        self.assertEqual(st, 200, obj)
        self.assertEqual(sorted(d["name"] for d in obj["dirs"]), ["docs", "photos"])
        for d in obj["dirs"]:
            self.assertEqual(set(d) - {"id", "name", "replicas", "generation", "state", "latest_unknown"}, set())
        st, obj, _ = self.req("PATCH", f"/v1/dirs/{other}", {"name": "pictures"})
        self.assertEqual(st, 200, obj)
        self.assertIn(["dir-rename", other, "pictures"], self.calls("dir-rename"))
        st, obj, _ = self.req("PATCH", f"/v1/dirs/{other}", {"name": "docs"})
        self.assertEqual((st, obj["error"]), (409, "exists"))
        for bad in ({}, {"name": ""}, {"name": 5}, {"name": "-rf"}, {"name": "a/b"}, {"name": "x" * 256},
                    {"name": "a\nb"}):
            st, obj, _ = self.req("PATCH", f"/v1/dirs/{other}", bad)
            self.assertEqual(st, 400, bad)
        st, obj, _ = self.req("DELETE", f"/v1/dirs/{other}")
        self.assertEqual(st, 200, obj)
        self.assertEqual(self.calls("dir-delete"), [["dir-delete", other]])
        st, obj, _ = self.req("GET", "/v1/dirs")
        self.assertEqual([d["name"] for d in obj["dirs"]], ["docs"])
        st, obj, _ = self.req("DELETE", f"/v1/dirs/{other}")
        self.assertEqual((st, obj["error"]), (404, "not_found"))
        st, obj, _ = self.req("DELETE", f"/v1/dirs/{'0' * 32}")
        self.assertEqual(st, 404)
        st, obj, _ = self.req("DELETE", "/v1/dirs/NOTHEX")
        self.assertEqual(st, 400)
        # Wrong methods are 405 with an Allow header.
        st, obj, resp = self.req("PUT", f"/v1/dirs/{self.dir}", {"name": "x"})
        self.assertEqual((st, obj["error"]), (405, "method_not_allowed"))
        self.assertEqual(resp.getheader("Allow"), "PATCH, DELETE")
        st, obj, _ = self.req("DELETE", "/v1/dirs")
        self.assertEqual(st, 405)

    def test_folders_and_browse(self):
        self.put("top.txt", b"12345")
        self.put("a/b/deep.bin")
        st, obj, _ = self.req("POST", f"/v1/dirs/{self.dir}/folders", {"path": "empty dir"})
        self.assertEqual(st, 201, obj)
        st, obj, _ = self.req("POST", f"/v1/dirs/{self.dir}/folders", {"path": "empty dir"})
        self.assertEqual((st, obj["error"]), (409, "exists"))
        st, obj, _ = self.browse()
        self.assertEqual(st, 200, obj)
        self.assertEqual(obj["path"], "")
        self.assertEqual(obj["entries"], [
            {"name": "a", "path": "a", "kind": "folder"},
            {"name": "empty dir", "path": "empty dir", "kind": "folder"},
            {"name": "top.txt", "path": "top.txt", "kind": "file", "size": 5,
             "sha256": "5994471abb01112afcc18159f6cc74b4f511b99806da59b3caf5a9c173cacfc5"}])
        self.assertEqual(self.calls("browse")[-1], ["browse", self.dir])  # root: no PATH argument
        st, obj, _ = self.browse("a/b")
        self.assertEqual([e["path"] for e in obj["entries"]], ["a/b/deep.bin"])
        self.assertEqual(self.calls("browse")[-1], ["browse", self.dir, "a/b"])
        st, obj, _ = self.browse("/a/")  # surrounding slashes are tolerated
        self.assertEqual([e["path"] for e in obj["entries"]], ["a/b"])
        st, obj, _ = self.browse("nope")
        self.assertEqual((st, obj["error"]), (404, "not_found"))
        # rename
        st, obj, _ = self.req("PATCH", f"/v1/dirs/{self.dir}/folders", {"path": "a", "new_path": "z/a2"})
        self.assertEqual(st, 200, obj)
        self.assertEqual(self.calls("folder-rename"), [["folder-rename", self.dir, "a", "z/a2"]])
        st, data, _ = user_req(self.port, "GET", f"/v1/dirs/{self.dir}/files/z/a2/b/deep.bin")
        self.assertEqual((st, data), (200, b"x"))
        st, obj, _ = self.req("PATCH", f"/v1/dirs/{self.dir}/folders", {"path": "z", "new_path": "top.txt"})
        self.assertEqual((st, obj["error"]), (409, "exists"))
        # delete: DELETE with a JSON body
        st, obj, _ = self.req("DELETE", f"/v1/dirs/{self.dir}/folders", {"path": "z"})
        self.assertEqual(st, 200, obj)
        self.assertEqual(self.calls("folder-delete"), [["folder-delete", self.dir, "z"]])
        st, obj, _ = self.browse()
        self.assertEqual([e["name"] for e in obj["entries"]], ["empty dir", "top.txt"])
        st, obj, _ = self.req("DELETE", f"/v1/dirs/{self.dir}/folders", {"path": "z"})
        self.assertEqual((st, obj["error"]), (404, "not_found"))

    def test_folder_and_browse_validation(self):
        before = len(self.env.argv_log())
        fpath = f"/v1/dirs/{self.dir}/folders"
        for body in ({}, {"path": ""}, {"path": "/"}, {"path": 3}, {"path": "../x"}, {"path": "a//b"},
                     {"path": "-rf"}, {"path": "a\x00b"}, {"path": "a\\b"}, {"path": "x" * 256},
                     {"path": "/".join(["abcdefgh"] * 120)}):
            st, obj, _ = self.req("POST", fpath, body)
            self.assertEqual(st, 400, (body, obj))
            st, obj, _ = self.req("DELETE", fpath, body)
            self.assertEqual(st, 400, (body, obj))
        for body in ({"path": "a"}, {"path": "a", "new_path": "a"}, {"path": "a", "new_path": "../b"},
                     {"new_path": "b"}):
            st, obj, _ = self.req("PATCH", fpath, body)
            self.assertEqual(st, 400, (body, obj))
        for q in ("?path=..", "?path=a/../b", "?path=-x", "?path=a&path=b", "?other=1", "?path=%ff",
                  "?path=a%00"):
            st, obj, _ = self.req("GET", f"/v1/dirs/{self.dir}/browse{q}")
            self.assertEqual(st, 400, (q, obj))
        # JSON only; DELETE without a body is refused (411), GET with a body is still refused.
        st, _, _ = self.req("POST", fpath, b'{"path": "a"}', headers={"Content-Type": "text/plain"})
        self.assertEqual(st, 415)
        st, _, _ = self.req("DELETE", fpath)
        self.assertEqual(st, 411)
        st, _, _ = self.req("GET", f"/v1/dirs/{self.dir}/browse", b"{}")
        self.assertEqual(st, 400)
        st, _, _ = self.req("GET", fpath)
        self.assertEqual(st, 405)
        self.assertEqual(len(self.env.argv_log()), before)

    def test_delete_body_only_on_folders_route(self):
        self.put("f")
        st, obj, _ = self.req("DELETE", f"/v1/dirs/{self.dir}/files/f", {"path": "f"})
        self.assertEqual((st, obj["error"]), (400, "unexpected_body"))
        st, obj, _ = self.req("DELETE", f"/v1/dirs/{self.dir}", {"x": 1})
        self.assertEqual((st, obj["error"]), (400, "unexpected_body"))
        self.assertEqual(self.calls("delete", "dir-delete"), [])

    def test_browser_guards_on_new_routes(self):
        before = len(self.env.argv_log())
        for method, path, body in (("GET", "/v1/dirs", None), ("PATCH", f"/v1/dirs/{self.dir}", {"name": "x"}),
                                   ("DELETE", f"/v1/dirs/{self.dir}", None),
                                   ("GET", f"/v1/dirs/{self.dir}/browse", None),
                                   ("POST", f"/v1/dirs/{self.dir}/folders", {"path": "x"}),
                                   ("DELETE", f"/v1/dirs/{self.dir}/folders", {"path": "x"})):
            st, _, _ = self.req(method, path, body, headers={"Origin": "https://evil.example"})
            self.assertEqual(st, 403, (method, path))
            st, _, _ = self.req(method, path, body, headers={"Sec-Fetch-Site": "cross-site"})
            self.assertEqual(st, 403, (method, path))
            st, _, _ = self.req(method, path, body, headers={"Host": "evil.example"})
            self.assertEqual(st, 421, (method, path))
        self.assertEqual(len(self.env.argv_log()), before)


class NoBinOnClientTests(unittest.TestCase):
    """The bin (deleted items) is admin-only; the user API never exposes it."""

    def setUp(self):
        self.env = Env()
        st, obj = self.env.enable_listener()
        assert st == 200, obj
        self.port = obj["status"]["port"]
        st, data, _ = user_req(self.port, "POST", "/v1/dirs", {"name": "docs", "replicas": 1})
        self.dir = jl(data)["id"]

    def tearDown(self):
        self.env.close()
        shutil.rmtree(self.env.root, ignore_errors=True)

    def test_no_bin_routes_or_data_on_client(self):
        user_req(self.port, "PUT", f"/v1/dirs/{self.dir}/files/f.txt", b"bye")
        user_req(self.port, "DELETE", f"/v1/dirs/{self.dir}/files/f.txt")
        st, data, _ = user_req(self.port, "POST", "/v1/dirs", {"name": "gone", "replicas": 1})
        gone = jl(data)["id"]
        user_req(self.port, "DELETE", f"/v1/dirs/{gone}")
        _, items, _ = self.env.admin_req("GET", "/admin/bin")
        self.assertEqual(len(items["items"]), 2)
        item_id = items["items"][0]["id"]
        before = len(self.env.argv_log())
        for method, path, body in (("GET", "/admin/bin", None), ("POST", "/admin/bin/restore", {"id": item_id}),
                                   ("GET", "/v1/bin", None), ("GET", "/v1/trash", None),
                                   ("POST", "/v1/bin/restore", {"id": item_id}),
                                   ("GET", f"/v1/dirs/{self.dir}/bin", None),
                                   ("GET", f"/v1/dirs/{self.dir}/trash", None),
                                   ("POST", f"/v1/dirs/{self.dir}/restore", {"id": item_id}),
                                   ("GET", "/admin/files/v1/dirs", None),
                                   ("GET", f"/v1/dirs/{gone}/files/x", None)):
            st, data, _ = user_req(self.port, method, path, body, headers={"X-OKDisk-Admin": "1"})
            self.assertIn(st, (404, 405), (method, path, data))
        self.assertEqual([a for a in self.env.argv_log()[before:] if a[2].startswith("trash")], [])
        # Deleted dirs are not listed, and listings/browse carry nothing about the bin.
        st, data, _ = user_req(self.port, "GET", "/v1/dirs")
        self.assertEqual([d["id"] for d in jl(data)["dirs"]], [self.dir])
        for path in ("/v1/dirs", f"/v1/dirs/{self.dir}/browse", f"/v1/dirs/{self.dir}/files"):
            st, data, _ = user_req(self.port, "GET", path)
            self.assertEqual(st, 200)
            self.assertNotIn(b"bin", data, path)
            self.assertNotIn(b"trash", data, path)
            self.assertNotIn(b"f.txt", data, path)
        # Even if the core reported extra (bin) data, browse passes only file/folder entries.
        user_req(self.port, "PUT", f"/v1/dirs/{self.dir}/files/kept.txt", b"k")
        self.env.faults(browse_extra=True)
        st, data, _ = user_req(self.port, "GET", f"/v1/dirs/{self.dir}/browse")
        obj = jl(data)
        self.assertEqual(obj["entries"], [{"name": "kept.txt", "path": "kept.txt", "kind": "file", "size": 1,
                                           "sha256": hashlib.sha256(b"k").hexdigest()}])
        self.assertNotIn("bin", obj)
        self.assertNotIn(b"/secret/store", data)

    def test_dir_listing_hides_binned_dirs_reported_by_core(self):
        # A core that reports deleted dirs in status (flagged) never leaks them to clients.
        st, data, _ = user_req(self.port, "GET", "/v1/dirs")
        self.assertEqual(len(jl(data)["dirs"]), 1)
        with open(os.path.join(self.env.state, "fake.json")) as fh:
            db = json.load(fh)
        db["dirs"]["f" * 32] = {"name": "old", "replicas": 1, "gen": 0, "files": {}, "keys": {}, "state": "deleted"}
        db["dirs"]["e" * 32] = {"name": "old2", "replicas": 1, "gen": 0, "files": {}, "keys": {}, "state": "ok"}
        with open(os.path.join(self.env.state, "fake.json"), "w") as fh:
            json.dump(db, fh)
        st, data, _ = user_req(self.port, "GET", "/v1/dirs")
        self.assertEqual(sorted(d["name"] for d in jl(data)["dirs"]), ["docs", "old2"])
        _, status, _ = self.env.admin_req("GET", "/api/status")
        self.assertEqual(len(status["core"]["dirs"]), 3)  # the admin still sees everything


class AdminFilesTests(unittest.TestCase):
    """The admin mirror of the client routes, with the user listener OFF."""

    def setUp(self):
        self.env = Env()
        self.assertFalse(self.env.app.listener.status()["running"])
        self.P = "/admin/files/v1"

    def tearDown(self):
        self.env.close()
        shutil.rmtree(self.env.root, ignore_errors=True)

    def a(self, method, path, body=None, **kw):
        return self.env.admin_req(method, self.P + path, body, **kw)

    def raw(self, method, path, data, headers=None, admin_header=True):
        h = {"X-OKDisk-Admin": "1"} if admin_header else {}
        h.update(headers or {})
        return self.env.admin_req(method, self.P + path, raw_body=data, admin_header=False, headers=h)

    def test_full_flow_with_listener_off(self):
        st, obj, _ = self.a("POST", "/dirs", {"name": "docs", "replicas": 1})
        self.assertEqual(st, 201, obj)
        d = obj["id"]
        st, obj, _ = self.a("GET", "/dirs")
        self.assertEqual([x["name"] for x in obj["dirs"]], ["docs"])
        st, obj, _ = self.a("PATCH", f"/dirs/{d}", {"name": "papers"})
        self.assertEqual(st, 200, obj)
        st, obj, _ = self.a("POST", f"/dirs/{d}/folders", {"path": "2026"})
        self.assertEqual(st, 201, obj)
        data = os.urandom(5000)
        st, obj, _ = self.raw("PUT", f"/dirs/{d}/files/2026/r%C3%A9sum%C3%A9.pdf", data,
                              {"Idempotency-Key": "adm-1", "Content-Type": "application/pdf",
                               "X-Content-SHA256": hashlib.sha256(data).hexdigest()})
        self.assertEqual(st, 201, obj)
        st, obj, _ = self.raw("PUT", f"/dirs/{d}/files/2026/r%C3%A9sum%C3%A9.pdf", data, {"Idempotency-Key": "adm-1"})
        self.assertEqual((st, obj["replayed"]), (200, True))
        st, obj, _ = self.a("GET", f"/dirs/{d}/browse?path=2026")
        self.assertEqual(obj["entries"], [{"name": "résumé.pdf", "path": "2026/résumé.pdf", "kind": "file",
                                           "size": 5000, "sha256": hashlib.sha256(data).hexdigest()}])
        st, body, resp = self.a("GET", f"/dirs/{d}/files/2026/r%C3%A9sum%C3%A9.pdf")
        self.assertEqual((st, body), (200, data))
        self.assertEqual(resp.getheader("X-Content-SHA256"), hashlib.sha256(data).hexdigest())
        self.assertEqual(resp.getheader("Content-Disposition"), "attachment; filename*=UTF-8''r%C3%A9sum%C3%A9.pdf")
        self.assertIn("frame-ancestors 'none'", resp.getheader("Content-Security-Policy"))
        st, obj, _ = self.a("GET", f"/dirs/{d}/files")
        self.assertEqual([f["path"] for f in obj["files"]], ["2026/résumé.pdf"])
        st, obj, _ = self.a("PATCH", f"/dirs/{d}/folders", {"path": "2026", "new_path": "old"})
        self.assertEqual(st, 200, obj)
        st, obj, _ = self.a("DELETE", f"/dirs/{d}/files/old/r%C3%A9sum%C3%A9.pdf")
        self.assertEqual(st, 200, obj)
        st, obj, _ = self.a("DELETE", f"/dirs/{d}/folders", {"path": "old"})
        self.assertEqual(st, 200, obj)
        st, obj, _ = self.a("DELETE", f"/dirs/{d}")
        self.assertEqual(st, 200, obj)
        st, obj, _ = self.a("GET", "/dirs")
        self.assertEqual(obj["dirs"], [])
        st, obj, _ = self.a("GET", "/health")
        self.assertEqual((st, obj), (200, {"ok": True}))
        self.assertFalse(self.env.app.listener.status()["running"])
        self.assertEqual(os.listdir(self.env.app.upload_dir) + os.listdir(self.env.app.download_dir), [])
        self.assertEqual((self.env.app.budget.active, self.env.app.budget.reserved), (0, 0))

    def test_admin_header_and_browser_guards(self):
        st, obj, _ = self.a("POST", "/dirs", {"name": "docs", "replicas": 1})
        d = obj["id"]
        self.raw("PUT", f"/dirs/{d}/files/f.txt", b"hello")
        before = len(self.env.argv_log())
        for method, path, body in (("GET", "/dirs", None), ("POST", "/dirs", {"name": "x", "replicas": 1}),
                                   ("PATCH", f"/dirs/{d}", {"name": "y"}), ("DELETE", f"/dirs/{d}", None),
                                   ("GET", f"/dirs/{d}/browse", None), ("GET", f"/dirs/{d}/files", None),
                                   ("POST", f"/dirs/{d}/folders", {"path": "x"}),
                                   ("PATCH", f"/dirs/{d}/folders", {"path": "x", "new_path": "y"}),
                                   ("DELETE", f"/dirs/{d}/folders", {"path": "x"}),
                                   ("DELETE", f"/dirs/{d}/files/f.txt", None)):
            st, obj, _ = self.a(method, path, body, admin_header=False)
            self.assertEqual((st, obj["error"]), (403, "admin_header_required"), (method, path))
        st, obj, _ = self.raw("PUT", f"/dirs/{d}/files/g.txt", b"evil", admin_header=False)
        self.assertEqual((st, obj["error"]), (403, "admin_header_required"))
        # Host / Origin / Sec-Fetch-Site still apply, header or not.
        for h in ({"Host": "evil.example:%d" % self.env.port}, {"Origin": "http://evil.example"},
                  {"Sec-Fetch-Site": "cross-site"}, {"Sec-Fetch-Site": "same-site"}):
            st, _, _ = self.a("GET", "/dirs", headers=h)
            self.assertIn(st, (403, 421), h)
            st, _, _ = self.a("GET", f"/dirs/{d}/files/f.txt", admin_header=False, headers=h)
            self.assertIn(st, (403, 421), h)
            st, _, _ = self.raw("PUT", f"/dirs/{d}/files/g.txt", b"evil", h)
            self.assertIn(st, (403, 421), h)
        self.assertEqual(len(self.env.argv_log()), before)
        # A download link (no custom header, same-origin navigation) works.
        st, body, _ = self.a("GET", f"/dirs/{d}/files/f.txt", admin_header=False,
                             headers={"Sec-Fetch-Site": "same-origin"})
        self.assertEqual((st, body), (200, b"hello"))
        path = f"/dirs/{d}/files/f.txt"
        assert_partial(self, self.a("GET", path, admin_header=False, headers={"Range": "bytes=-2"}),
                       b"hello", 3, 4)
        st, body, resp = self.a("GET", path, admin_header=False, headers={"Range": "bytes=5-"})
        self.assertEqual((st, body["error"]), (416, "range_not_satisfiable"))
        self.assertEqual(resp.getheader("Content-Range"), "bytes */5")
        # CORS preflights are never granted.
        st, _, resp = self.a("OPTIONS", f"/dirs/{d}/files/f.txt", admin_header=False,
                             headers={"Origin": "http://evil.example", "Access-Control-Request-Method": "PUT"})
        self.assertIn(st, (403, 405))
        self.assertFalse([k for k in resp.headers if k.lower().startswith("access-control-")])
        # JSON bodies must be JSON.
        st, _, _ = self.raw("POST", f"/dirs/{d}/folders", b"path=x",
                            {"Content-Type": "application/x-www-form-urlencoded"})
        self.assertEqual(st, 415)

    def test_upload_limits_and_expect_continue(self):
        st, obj, _ = self.a("POST", "/dirs", {"name": "docs", "replicas": 1})
        d = obj["id"]
        # The listener's saved max_upload_bytes applies while it is off.
        st, obj, _ = self.env.admin_req("PUT", "/api/listener", {"enabled": False, "host": "127.0.0.1",
                                                                 "port": free_port(), "max_upload_bytes": 10})
        self.assertEqual(st, 200, obj)
        st, obj, _ = self.raw("PUT", f"/dirs/{d}/files/big", b"x" * 11)
        self.assertEqual((st, obj["error"]), (413, "too_large"))
        st, obj, _ = self.raw("PUT", f"/dirs/{d}/files/ok", b"x" * 10)
        self.assertEqual(st, 201, obj)

        def expect(extra, length=5):
            s = socket.create_connection(("127.0.0.1", self.env.port), timeout=10)
            s.sendall((f"PUT {self.P}/dirs/{d}/files/e HTTP/1.1\r\nHost: 127.0.0.1:{self.env.port}\r\n"
                       f"Content-Length: {length}\r\nExpect: 100-continue\r\n{extra}\r\n").encode())
            first = s.recv(65536)
            rest = b""
            if first.startswith(b"HTTP/1.1 100"):
                s.sendall(b"hello")
            while True:
                chunk = s.recv(65536)
                if not chunk:
                    break
                rest += chunk
                if b"}" in rest:
                    break
            s.close()
            return first, rest
        first, _ = expect("")
        self.assertTrue(first.startswith(b"HTTP/1.1 403"), first)  # no admin header
        first, _ = expect("X-OKDisk-Admin: 1\r\n", length=11)
        self.assertTrue(first.startswith(b"HTTP/1.1 413"), first)
        self.env.faults(preflight="replica_unavailable")
        first, _ = expect("X-OKDisk-Admin: 1\r\n")
        self.assertTrue(first.startswith(b"HTTP/1.1 503"), first)
        self.env.faults()
        first, rest = expect("X-OKDisk-Admin: 1\r\n")
        self.assertTrue(first.startswith(b"HTTP/1.1 100"), first)
        self.assertIn(b"201 Created", first + rest)
        # Errors are mapped like on the user API.
        self.env.faults(put="replica_unavailable")
        st, obj, resp = self.raw("PUT", f"/dirs/{d}/files/u", b"data")
        self.assertEqual((st, obj["error"]), (503, "replica_unavailable"))
        self.assertEqual(resp.getheader("Retry-After"), "30")
        st, obj, _ = self.raw("PUT", f"/dirs/{d}/files/..%2Fx", b"data")
        self.assertEqual(st, 400)


class AdminBinTests(unittest.TestCase):
    def setUp(self):
        self.env = Env()
        st, obj, _ = self.env.admin_req("POST", "/admin/files/v1/dirs", {"name": "docs", "replicas": 1})
        self.dir = obj["id"]

    def tearDown(self):
        self.env.close()
        shutil.rmtree(self.env.root, ignore_errors=True)

    def test_list_and_restore(self):
        P = f"/admin/files/v1/dirs/{self.dir}"
        self.env.admin_req("PUT", P + "/files/a/x.txt", raw_body=b"x")
        self.env.admin_req("PUT", P + "/files/y.txt", raw_body=b"y")
        st, obj, _ = self.env.admin_req("DELETE", P + "/folders", {"path": "a"})
        self.assertEqual(st, 200, obj)
        self.env.admin_req("DELETE", P + "/files/y.txt")
        st, obj, _ = self.env.admin_req("GET", "/admin/bin")
        self.assertEqual(st, 200, obj)
        items = obj["items"]
        self.assertEqual(sorted((i["kind"], i["dir"], i["path"]) for i in items),
                         [("file", self.dir, "y.txt"), ("folder", self.dir, "a")])
        for i in items:
            self.assertTrue({"id", "dir", "path", "kind"} <= set(i))
        folder = next(i for i in items if i["kind"] == "folder")
        st, obj, _ = self.env.admin_req("POST", "/admin/bin/restore", {"id": folder["id"]})
        self.assertEqual(st, 200, obj)
        self.assertIn(["trash-restore", folder["id"]], [a[2:] for a in self.env.argv_log()])
        st, obj, _ = self.env.admin_req("GET", P + "/browse")
        self.assertEqual([e["path"] for e in obj["entries"]], ["a"])
        st, obj, _ = self.env.admin_req("POST", "/admin/bin/restore", {"id": folder["id"]})
        self.assertEqual((st, obj["error"]), (404, "not_found"))
        # A deleted dir is restored the same way.
        self.env.admin_req("DELETE", P)
        _, obj, _ = self.env.admin_req("GET", "/admin/bin")
        d = next(i for i in obj["items"] if i["kind"] == "dir")
        st, obj, _ = self.env.admin_req("POST", "/admin/bin/restore", {"id": d["id"]})
        self.assertEqual(st, 200, obj)
        _, obj, _ = self.env.admin_req("GET", "/admin/files/v1/dirs")
        self.assertEqual([x["id"] for x in obj["dirs"]], [self.dir])

    def test_guards_and_validation(self):
        before = len(self.env.argv_log())
        for method, path, body in (("GET", "/admin/bin", None), ("POST", "/admin/bin/restore", {"id": "abc"})):
            st, obj, _ = self.env.admin_req(method, path, body, admin_header=False)
            self.assertEqual((st, obj["error"]), (403, "admin_header_required"))
            st, obj, _ = self.env.admin_req(method, path, body, headers={"Origin": "http://evil.example"})
            self.assertEqual(st, 403)
            st, obj, _ = self.env.admin_req(method, path, body, headers={"Host": "evil.example:%d" % self.env.port})
            self.assertEqual(st, 421)
        for body in ({}, {"id": ""}, {"id": 5}, {"id": "-rf"}, {"id": "a b"}, {"id": "x" * 200}):
            st, obj, _ = self.env.admin_req("POST", "/admin/bin/restore", body)
            self.assertEqual(st, 400, body)
        st, _, _ = self.env.admin_req("POST", "/admin/bin/restore", raw_body=b"id=abc",
                                      headers={"Content-Type": "application/x-www-form-urlencoded"})
        self.assertEqual(st, 415)
        st, _, _ = self.env.admin_req("POST", "/admin/bin", {})
        self.assertEqual(st, 405)
        st, _, _ = self.env.admin_req("GET", "/admin/bin/restore")
        self.assertEqual(st, 405)
        self.assertEqual(len(self.env.argv_log()), before)
        self.env.faults(**{"trash-list": "locked"})
        st, obj, resp = self.env.admin_req("GET", "/admin/bin")
        self.assertEqual((st, obj["error"]), (503, "locked"))


class ServiceSetupTests(unittest.TestCase):
    def setUp(self):
        self.root = tempfile.mkdtemp(prefix="okdisk-setup-")

    def tearDown(self):
        shutil.rmtree(self.root, ignore_errors=True)

    def svc(self, state, service_dir):
        return Service(cli=Cli(FAKE, state), service_dir=service_dir, admin_port=0)

    def test_second_daemon_refused_without_purging(self):
        svc_dir = os.path.join(self.root, "svc")
        first = self.svc(os.path.join(self.root, "state"), svc_dir)
        try:
            active = os.path.join(first.upload_dir, "up-active")
            with open(active, "wb") as fh:
                fh.write(b"in flight")
            with self.assertRaises(ServiceSetupError):
                self.svc(os.path.join(self.root, "state"), svc_dir)
            self.assertTrue(os.path.exists(active))
        finally:
            first.close()
        second = self.svc(os.path.join(self.root, "state"), svc_dir)  # lock released
        second.close()

    def test_overlapping_dirs_refused_without_deleting(self):
        svc_dir = os.path.join(self.root, "svc")
        keep = os.path.join(svc_dir, "tmp", "state", "okdisk.db")
        os.makedirs(os.path.dirname(keep))
        with open(keep, "w") as fh:
            fh.write("db")
        with self.assertRaises(ServiceSetupError):
            self.svc(os.path.join(svc_dir, "tmp", "state"), svc_dir)
        self.assertTrue(os.path.exists(keep))
        with self.assertRaises(ServiceSetupError):
            self.svc(self.root, os.path.join(self.root, "inner-svc"))
        link = os.path.join(self.root, "link-svc")
        os.symlink(os.path.join(svc_dir, "tmp"), link)
        with self.assertRaises(ServiceSetupError):
            self.svc(os.path.join(svc_dir, "tmp", "state"), link)
        self.assertTrue(os.path.exists(keep))

    @unittest.skipUnless(sys.platform == "darwin", "case-insensitive macOS path aliases")
    def test_case_aliased_state_refused_before_temp_cleanup(self):
        svc_dir = os.path.join(self.root, "Service")
        alias = os.path.join(self.root, "service")
        self.svc(os.path.join(self.root, "separate"), svc_dir).close()
        if not os.path.isdir(alias):
            self.skipTest("scratch volume is case-sensitive")
        state = os.path.join(alias, "tmp", "state")
        os.mkdir(state)
        keep = os.path.join(state, "okdisk.db")
        with open(keep, "wb") as fh:
            fh.write(b"keep me")
        with self.assertRaisesRegex(ServiceSetupError, "must not contain"):
            self.svc(state, svc_dir)
        with open(keep, "rb") as fh:
            self.assertEqual(fh.read(), b"keep me")
        # Also refuse when only the common parent exists.
        with self.assertRaisesRegex(ServiceSetupError, "must not contain"):
            self.svc(os.path.join(self.root, "Future"), os.path.join(self.root, "future", "nested"))
        self.assertFalse(os.path.exists(os.path.join(self.root, "Future")))

    def test_foreign_nonempty_service_dir_refused(self):
        foreign = os.path.join(self.root, "home-ish")
        os.makedirs(os.path.join(foreign, "tmp"))
        keep = os.path.join(foreign, "tmp", "important.txt")
        with open(keep, "w") as fh:
            fh.write("x")
        os.chmod(foreign, 0o755)
        with self.assertRaises(ServiceSetupError):
            self.svc(os.path.join(self.root, "state"), foreign)
        self.assertTrue(os.path.exists(keep))
        self.assertEqual(os.stat(foreign).st_mode & 0o777, 0o755)
        self.assertEqual(os.listdir(foreign), ["tmp"])
        # An empty existing dir is adopted.
        empty = os.path.join(self.root, "empty")
        os.makedirs(empty)
        self.svc(os.path.join(self.root, "state"), empty).close()
        self.svc(os.path.join(self.root, "state"), empty).close()  # restart with marker


class CliWrapperTests(unittest.TestCase):
    def setUp(self):
        self.root = tempfile.mkdtemp(prefix="okdisk-cli-")
        self.state = os.path.join(self.root, "state")

    def tearDown(self):
        shutil.rmtree(self.root, ignore_errors=True)

    def script(self, body):
        p = os.path.join(self.root, "cli.sh")
        with open(p, "w") as fh:
            fh.write("#!/bin/sh\n" + body + "\n")
        os.chmod(p, 0o755)
        return Cli(p, self.state, timeout=1)

    def test_errors(self):
        with self.assertRaises(CliError) as cm:
            self.script("echo garbage; exit 1").run("status")
        self.assertEqual(cm.exception.code, "cli_failed")
        with self.assertRaises(CliError) as cm:
            self.script("echo garbage; exit 0").run("status")
        self.assertEqual(cm.exception.code, "cli_bad_output")
        with self.assertRaises(CliError) as cm:
            self.script('echo \'{"ok":false,"error":"locked"}\'; exit 4').run("status")
        self.assertEqual((cm.exception.code, cm.exception.http_status), ("locked", 503))
        with self.assertRaises(CliError) as cm:
            self.script("sleep 5").run("status")
        self.assertEqual(cm.exception.code, "timeout")
        with self.assertRaises(CliError) as cm:
            Cli(os.path.join(self.root, "missing"), self.state).run("status")
        self.assertEqual(cm.exception.code, "cli_unavailable")
        self.assertEqual(self.script('echo \'{"ok":true,"x":1}\'').run("status")["x"], 1)

    def test_output_is_bounded(self):
        import okdisk_service.cli as climod
        old = climod.MAX_STDOUT
        climod.MAX_STDOUT = 1000
        try:
            with self.assertRaises(CliError) as cm:
                self.script("head -c 5000000 /dev/zero").run("status")
            self.assertEqual(cm.exception.code, "cli_output_too_large")
        finally:
            climod.MAX_STDOUT = old
        with self.assertRaises(CliError) as cm:
            self.script("head -c 5000000 /dev/zero >&2; exit 3").run("status")
        self.assertEqual(cm.exception.code, "cli_failed")
        self.assertLessEqual(len(cm.exception.payload["message"]), 500)

    def test_staging_cap_enforced_at_write_time(self):
        stage = os.path.join(self.root, "stage")
        os.makedirs(stage)
        # The writer process itself overruns (like the C core writing OUTPUTFILE.tmp).
        cli = self.script(f'exec head -c 300000 /dev/zero > "{stage}/out.tmp"')
        with self.assertRaises(CliError) as cm:
            cli.run("get", watch_dir=stage, watch_limit=1000)
        self.assertEqual(cm.exception.code, "staging_limit")
        self.assertEqual(os.path.getsize(os.path.join(stage, "out.tmp")), 1000)
        os.unlink(os.path.join(stage, "out.tmp"))
        ok = self.script(f'head -c 300000 /dev/zero > "{stage}/out.tmp"; echo \'{{"ok":true}}\'')
        self.assertEqual(ok.run("get", watch_dir=stage, watch_limit=1 << 20), {"ok": True})

    def test_download_refused_without_limiter(self):
        import okdisk_service.cli as climod
        stage = os.path.join(self.root, "stage")
        os.makedirs(stage)
        marker = os.path.join(self.root, "invoked")
        cli = self.script(f'touch "{marker}"; head -c 5000 /dev/zero > "{stage}/out.tmp"; echo \'{{"ok":true}}\'')
        limiter = "MACOS_FSIZE_HELPER" if sys.platform == "darwin" else "PRLIMIT"
        old = getattr(climod, limiter)
        setattr(climod, limiter, os.path.join(self.root, "missing-helper") if sys.platform == "darwin" else None)
        try:
            with self.assertRaises(CliError) as cm:
                cli.run("get", watch_dir=stage, watch_limit=1 << 20)
            self.assertEqual((cm.exception.code, cm.exception.http_status), ("staging_unenforceable", 503))
            self.assertFalse(os.path.exists(marker))
            self.assertEqual(os.listdir(stage), [])
            self.assertEqual(cli.run("status"), {"ok": True})  # non-download commands unaffected
        finally:
            setattr(climod, limiter, old)

    @unittest.skipUnless(sys.platform == "darwin", "exercises the macOS limit launcher")
    def test_macos_download_refused_when_limit_cannot_be_set(self):
        stage = os.path.join(self.root, "stage")
        os.makedirs(stage)
        cli = self.script(f'touch "{stage}/invoked"')
        with self.assertRaises(CliError) as cm:
            cli.run("get", watch_dir=stage, watch_limit=1 << 100)
        self.assertEqual((cm.exception.code, cm.exception.http_status), ("staging_unenforceable", 503))
        self.assertEqual(os.listdir(stage), [])

    def test_environment_is_minimal(self):
        os.environ["OKDISK_SECRET_TEST"] = "leak"
        try:
            cli = self.script('printf \'{"ok":true,"v":"%s"}\' "$OKDISK_SECRET_TEST"')
            self.assertEqual(cli.run("status")["v"], "")
        finally:
            del os.environ["OKDISK_SECRET_TEST"]


class DaemonSmokeTest(unittest.TestCase):
    def test_daemon_starts_and_stops(self):
        root = tempfile.mkdtemp(prefix="okdisk-daemon-")
        port = free_port()
        proc = subprocess.Popen([sys.executable, "-I", os.path.join(ROOT, "linux", "service", "okdiskd.py"),
                                 "--state", os.path.join(root, "state"), "--cli", FAKE,
                                 "--admin-port", str(port), "--print-login-url"],  # obsolete flag: ignored
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        try:
            line = proc.stdout.readline()
            self.assertIn(f"http://127.0.0.1:{port}/", line)
            conn = http.client.HTTPConnection("127.0.0.1", port, timeout=5)
            conn.request("GET", "/")
            self.assertEqual(conn.getresponse().status, 200)
            conn.close()
            self.assertFalse(os.path.exists(os.path.join(root, "state.service", "admin.token")))
            self.assertNotIn("login", line.lower())  # no "no login" warnings any more
            self.assertNotIn("token", line)
        finally:
            proc.send_signal(signal.SIGTERM)
            self.assertEqual(proc.wait(timeout=10), 0)
            proc.stdout.close()
            proc.stderr.close()
            shutil.rmtree(root, ignore_errors=True)

    def test_service_dir_inside_state_refused(self):
        root = tempfile.mkdtemp(prefix="okdisk-daemon-")
        try:
            r = subprocess.run([sys.executable, "-I", os.path.join(ROOT, "linux", "service", "okdiskd.py"),
                                "--state", root, "--service-dir", os.path.join(root, "svc"),
                                "--cli", FAKE, "--admin-port", str(free_port())],
                               capture_output=True, text=True, timeout=10)
            self.assertEqual(r.returncode, 2)
        finally:
            shutil.rmtree(root, ignore_errors=True)


@unittest.skipUnless(os.environ.get("OKDISK_CLI"), "set OKDISK_CLI=build/okdiskctl for the real-core round trip")
class RealCoreIntegrationTest(unittest.TestCase):
    """Create/upload/read/delete through the user API against the real C core."""

    def test_round_trip(self):
        env = Env(cli_path=os.path.abspath(os.environ["OKDISK_CLI"]))
        try:
            stores = []
            for i in range(2):
                p = os.path.join(env.root, f"store{i}")
                os.makedirs(p)
                st, obj, _ = env.admin_req("POST", "/api/stores", {"path": p})
                self.assertEqual(st, 200, obj)
                stores.append(p)
            st, obj = env.enable_listener()
            self.assertEqual(st, 200, obj)
            port = obj["status"]["port"]
            st, data, _ = user_req(port, "POST", "/v1/dirs", {"name": "it", "replicas": 2})
            self.assertEqual(st, 201, data)
            d = jl(data)["id"]
            payload = os.urandom(200_000)
            st, data, _ = user_req(port, "PUT", f"/v1/dirs/{d}/files/sub/f.bin", payload,
                                   headers={"Idempotency-Key": "it-1"})
            self.assertEqual(st, 201, data)
            st, data, _ = user_req(port, "PUT", f"/v1/dirs/{d}/files/sub/f.bin", payload,
                                   headers={"Idempotency-Key": "it-1"})
            self.assertEqual(st, 200, data)
            st, data, _ = user_req(port, "GET", f"/v1/dirs/{d}/files/sub/f.bin")
            self.assertEqual((st, data), (200, payload))
            path = f"/v1/dirs/{d}/files/sub/f.bin"
            for value, start, end in (("bytes=65528-131080", 65528, 131080),
                                      ("bytes=199990-300000", 199990, 199999), ("bytes=-10", 199990, 199999)):
                with self.subTest(range=value):
                    assert_partial(self, user_req(port, "GET", path, headers={"Range": value}), payload, start, end)
            st, data, resp = user_req(port, "GET", path, headers={"Range": "bytes=200000-"})
            self.assertEqual((st, jl(data)["error"]), (416, "range_not_satisfiable"))
            self.assertEqual(resp.getheader("Content-Range"), "bytes */200000")
            st, data, _ = user_req(port, "GET", f"/v1/dirs/{d}/files")
            self.assertEqual(st, 200, data)
            self.assertIn("sub/f.bin", [f["path"] for f in jl(data)["files"]])
            # Even a one-byte read is subject to the real core writer's full staging cap.
            st, obj = env.enable_listener(port=port, max_upload_bytes=1000)
            self.assertEqual(st, 200, obj)
            for headers in ({}, {"Range": "bytes=0-0"}):
                st, data, resp = user_req(port, "GET", path, headers=headers)
                self.assertEqual((st, jl(data)["error"]), (507, "staging_limit"))
                self.assertIsNone(resp.getheader("Content-Range"))
            self.assertEqual(os.listdir(env.app.download_dir), [])
            st, obj = env.enable_listener(port=port, max_upload_bytes=1 << 20)
            self.assertEqual(st, 200, obj)
            st, data, _ = user_req(port, "DELETE", f"/v1/dirs/{d}/files/sub/f.bin")
            self.assertEqual(st, 200, data)
            st, data, _ = user_req(port, "GET", f"/v1/dirs/{d}/files/sub/f.bin")
            self.assertEqual(st, 404, data)
            _, job, _ = env.admin_req("POST", "/api/check", {})
            self.assertEqual(env.wait_job(job["id"])["state"], "succeeded")
            _, job, _ = env.admin_req("POST", "/api/cleanup/plan", {})
            plan = env.wait_job(job["id"])
            self.assertEqual(plan["state"], "succeeded", plan)
            for item in plan["result"]["items"]:
                self.assertNotIn("..", item.get("path", ""))
                self.assertNotIn("okdisk-store", item.get("path", ""))
            _, job, _ = env.admin_req("POST", "/api/cleanup/apply",
                                      {"plan_id": plan["result"]["plan_id"], "confirm": True})
            self.assertEqual(env.wait_job(job["id"])["state"], "succeeded")
            _, job, _ = env.admin_req("POST", "/api/check", {})
            check = env.wait_job(job["id"])
            self.assertTrue(check["result"]["healthy"], check)
            st, obj, _ = env.admin_req("GET", "/api/status")
            self.assertEqual(st, 200)
            self.assertIn("core", obj, obj)
            self.assertTrue(all(s["online"] for s in obj["core"]["stores"]))
        finally:
            env.close()
            shutil.rmtree(env.root, ignore_errors=True)


@unittest.skipUnless(os.environ.get("OKDISK_CLI"), "set OKDISK_CLI=build/okdiskctl for the real-core round trip")
class RealCoreDirFolderTest(unittest.TestCase):
    """Dirs, folders, browse and the admin bin against the real core."""

    def setUp(self):
        self.env = Env(cli_path=os.path.abspath(os.environ["OKDISK_CLI"]))
        self.addCleanup(shutil.rmtree, self.env.root, True)
        self.addCleanup(self.env.close)
        for i in range(2):
            p = os.path.join(self.env.root, f"store{i}")
            os.makedirs(p)
            st, obj, _ = self.env.admin_req("POST", "/api/stores", {"path": p})
            self.assertEqual(st, 200, obj)

    def native_fixture(self, limit=256):
        st, obj = self.env.enable_listener(max_upload_bytes=limit)
        self.assertEqual(st, 200, obj)
        port = obj["status"]["port"]
        st, data, _ = user_req(port, "POST", "/v1/dirs", {"name": "native", "replicas": 2})
        self.assertEqual(st, 201, data)
        d = jl(data)["id"]
        return port, d, f"/v1/dirs/{d}"

    def native_race(self, first, second):
        barrier = Barrier(2)

        def run(call):
            barrier.wait(timeout=5)
            return call()

        with ThreadPoolExecutor(2) as pool:
            a, b = pool.submit(run, first), pool.submit(run, second)
            return a.result(), b.result()

    def test_native_same_file_races_across_listeners(self):
        port, d, base = self.native_fixture()
        url = base + "/files/file"
        admin = "/admin/files" + url

        def check_read(want):
            self.assertEqual(user_req(port, "GET", url)[:2], (200, want))
            self.assertEqual(self.env.admin_req("GET", admin)[:2], (200, want))

        conditional = {"If-None-Match": "*"}
        a, b = self.native_race(lambda: user_req(port, "PUT", url, b"abcdefgh", conditional),
                                lambda: self.env.admin_req("PUT", admin, raw_body=b"WXYZ1234", headers=conditional))
        self.assertEqual(sorted([a[0], b[0]]), [201, 412])
        winner = a[0] == 201
        self.assertEqual((b[1] if winner else jl(a[1]))["error"], "precondition_failed")
        check_read(b"abcdefgh" if winner else b"WXYZ1234")
        self.assertEqual(user_req(port, "PUT", url, b"abcdefgh")[0], 201)

        def write(offset, data):
            return user_req(port, "PATCH", url, data, {"X-OKDisk-Offset": str(offset)})

        def admin_patch(header, n, data=b""):
            return self.env.admin_req("PATCH", admin, raw_body=data, headers={header: str(n)})

        a, b = self.native_race(lambda: write(1, b"XY"), lambda: admin_patch("X-OKDisk-Offset", 5, b"UV"))
        self.assertEqual((a[0], b[0]), (200, 200), (a[1], b[1]))
        check_read(b"aXYdeUVh")
        a, b = self.native_race(lambda: write(6, b"Z"), lambda: admin_patch("X-OKDisk-Size", 4))
        self.assertEqual((a[0], b[0]), (200, 200), (a[1], b[1]))
        check_read(b"aXYd" if jl(a[1])["generation"] < b[1]["generation"] else b"aXYd\0\0Z")
        self.assertEqual(admin_patch("X-OKDisk-Size", 0)[0], 200)
        a = write(5, b"x")
        self.assertEqual(a[0], 200, a[1])
        data = bytes(5) + b"x"
        check_read(data)
        self.assertEqual((jl(a[1])["size"], jl(a[1])["sha256"]), (6, hashlib.sha256(data).hexdigest()))
        self.assertEqual(user_req(port, "PUT", base + "/files/replacement", b"old")[0], 201)
        a, b = self.native_race(lambda: write(0, b"p"),
                                lambda: self.env.admin_req("POST", "/admin/files" + base + "/move",
                                                           {"path": "file", "new_path": "replacement"}))
        self.assertEqual(b[0], 200, b[1])
        self.assertIn(a[0], (200, 404), a[1])
        if a[0] == 200:
            self.assertLess(jl(a[1])["generation"], b[1]["generation"])
        self.assertEqual(user_req(port, "GET", url)[0], 404)
        want = (b"p" + data[1:]) if a[0] == 200 else data
        self.assertEqual(user_req(port, "GET", base + "/files/replacement")[:2], (200, want))
        self.assertTrue(self.env.cli.run("check")["healthy"])

    def test_native_exclusive_replay_and_rmdir_races(self):
        port, d, base = self.native_fixture()
        files = base + "/files/"
        admin = "/admin/files"
        key = {"If-None-Match": "*", "Idempotency-Key": "exclusive-1"}

        def create(path, headers=key):
            return user_req(port, "PUT", files + path, b"", headers)

        def admin_create(path, headers=key):
            return self.env.admin_req("PUT", admin + files + path, raw_body=b"", headers=headers)

        a, b = self.native_race(lambda: create("f"), lambda: admin_create("f"))
        self.assertEqual(sorted([a[0], b[0]]), [200, 201], (a[1], b[1]))
        self.assertEqual(jl(a[1])["generation"], b[1]["generation"])
        self.assertTrue((jl(a[1]) if a[0] == 200 else b[1])["replayed"])
        a = user_req(port, "PATCH", files + "f", b"xyz", {"X-OKDisk-Offset": "1"})
        self.assertEqual(a[0], 200, a[1])
        st, replay, _ = admin_create("f")
        self.assertEqual(st, 200, replay)
        _, body, _ = user_req(port, "GET", base + "/browse")
        current = jl(body)["entries"][0]
        for field in ("generation", "size", "sha256"):
            self.assertEqual(replay[field], current[field])
        self.assertEqual(create("f", dict(key, **{"Idempotency-Key": "different"}))[0], 412)
        # A replay racing DELETE may linearize before or after it, but never restores the name.
        a, b = self.native_race(lambda: create("f"),
                                lambda: self.env.admin_req("DELETE", admin + files + "f"))
        self.assertIn(a[0], (200, 412), a[1])
        self.assertEqual(b[0], 200, b[1])
        self.assertEqual(create("f")[0], 412)
        self.assertEqual(user_req(port, "GET", files + "f")[0], 404)
        self.assertEqual(create("dest")[0], 201)
        self.assertEqual(user_req(port, "PUT", files + "plain", b"replacement")[0], 201)
        a, b = self.native_race(lambda: create("dest"),
                                lambda: self.env.admin_req("POST", admin + base + "/move",
                                                           {"path": "plain", "new_path": "dest"}))
        self.assertIn(a[0], (200, 412), a[1])
        self.assertEqual(b[0], 200, b[1])
        self.assertEqual(create("dest")[0], 412)
        self.assertEqual(user_req(port, "GET", files + "dest")[:2], (200, b"replacement"))
        self.assertEqual(user_req(port, "POST", base + "/folders", {"path": "empty"})[0], 201)
        rmdir = admin + base + "/rmdir"
        a, b = self.native_race(lambda: create("empty/child"),
                                lambda: self.env.admin_req("POST", rmdir, {"path": "empty"}))
        if a[0] == 201:
            self.assertEqual((b[0], b[1]["error"]), (409, "not_empty"))
            self.assertEqual(user_req(port, "DELETE", files + "empty/child")[0], 200)
        else:
            self.assertEqual((a[0], jl(a[1])["error"], b[0]), (404, "not_found", 200))
            self.assertEqual(user_req(port, "POST", base + "/folders", {"path": "empty"})[0], 201)
        store = os.path.join(self.env.root, "store0")
        os.rename(store, store + ".offline")
        try:
            st, body, _ = self.env.admin_req("POST", rmdir, {"path": "empty"})
            self.assertEqual((st, body["error"]), (503, "replica_unavailable"))
            self.assertEqual(create("offline")[0], 503)
        finally:
            os.rename(store + ".offline", store)
        self.assertEqual(user_req(port, "POST", base + "/rmdir", {"path": "empty"})[0], 200)
        self.assertEqual(create("offline")[0], 201)
        self.assertTrue(self.env.cli.run("check")["healthy"])

    def test_native_caps_errors_folder_move_and_replica_failure(self):
        port, d, base = self.native_fixture(limit=32)
        url = base + "/files/branch/file"
        self.assertEqual(user_req(port, "PUT", url, b"abc")[0], 201)
        self.assertEqual(user_req(port, "POST", base + "/folders", {"path": "empty"})[0], 201)
        for headers, body, status, error in (
            ({}, b"", 400, "invalid_argument"),
            ({"X-OKDisk-Offset": "-1"}, b"X", 400, "invalid_argument"),
            ({"X-OKDisk-Size": "0", "X-OKDisk-Offset": "0"}, b"", 400, "invalid_argument"),
            ({"X-OKDisk-Size": "0"}, b"X", 400, "unexpected_body"),
            ({"X-OKDisk-Offset": "32"}, b"X", 413, "too_large"),
            ({"X-OKDisk-Size": "9" * 100}, b"", 413, "too_large"),
            ({"X-OKDisk-Offset": "0", "X-Content-SHA256": "0" * 64}, b"X", 400, "digest_mismatch"),
        ):
            st, body, _ = user_req(port, "PATCH", url, body, headers)
            self.assertEqual((st, jl(body)["error"]), (status, error), body)
        with socket.create_connection(("127.0.0.1", port), timeout=5) as sock, sock.makefile("rb") as r:
            sock.sendall((f"PATCH {url} HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 1\r\n"
                          "X-OKDisk-Offset: 0\r\nX-OKDisk-Offset: 1\r\nExpect: 100-continue\r\n\r\n").encode())
            self.assertTrue(r.readline().startswith(b"HTTP/1.1 400"))
        # A one-byte upload fits alone, but not alongside its bounded PATCH scratch reservation.
        budget = self.env.app.budget
        old_budget, budget.max_temp_bytes = budget.max_temp_bytes, 32
        try:
            st, body, _ = user_req(port, "PATCH", url, b"X", {"X-OKDisk-Offset": "0"})
            self.assertEqual((st, jl(body)["error"]), (503, "busy"))
        finally:
            budget.max_temp_bytes = old_budget
        def move(source, target):
            return user_req(port, "POST", base + "/move", {"path": source, "new_path": target})

        st, body, _ = move("empty", "branch")
        self.assertEqual((st, jl(body)["error"]), (409, "not_empty"))
        self.assertEqual(move("branch", "empty")[0], 200)
        url = base + "/files/empty/file"
        self.assertEqual(user_req(port, "GET", url)[:2], (200, b"abc"))
        self.assertEqual(self.env.admin_req("PATCH", "/admin/files" + url, raw_body=b"x",
                                          headers={"X-OKDisk-Offset": "0"}, admin_header=False)[0], 403)
        store = os.path.join(self.env.root, "store1")
        g = self.env.cli.run("list", d)["generation"]
        os.rename(store, store + ".offline")
        try:
            for method, path, body, headers in (
                ("PATCH", url, b"", {"X-OKDisk-Size": "0"}),
                ("PUT", base + "/files/new", b"", {"If-None-Match": "*"}),
                ("POST", base + "/move", {"path": "empty", "new_path": "gone"}, {}),
            ):
                st, data, _ = user_req(port, method, path, body, headers)
                self.assertEqual((st, jl(data)["error"]), (503, "replica_unavailable"))
        finally:
            os.rename(store + ".offline", store)
        digest = hashlib.sha256(b"abc").hexdigest()
        obj = os.path.join(store, "objects", digest[:2], digest)
        os.chmod(obj, 0o600)
        with open(obj, "wb") as f:
            f.write(b"abd")
        self.assertEqual(user_req(port, "GET", url)[:2], (200, b"abc"))
        # A no-op still checks both current copies; a real resize can use the healthy source.
        st, data, _ = self.env.admin_req("PATCH", "/admin/files" + url, raw_body=b"",
                                         headers={"X-OKDisk-Size": "3"})
        self.assertEqual((st, data["error"]), (500, "corrupt"))
        self.assertEqual(self.env.cli.run("list", d)["generation"], g)
        st, data, _ = self.env.admin_req("PATCH", "/admin/files" + url, raw_body=b"",
                                         headers={"X-OKDisk-Size": "2"})
        self.assertEqual((st, data["generation"]), (200, g + 1))
        self.assertEqual(user_req(port, "GET", url)[:2], (200, b"ab"))
        updated = hashlib.sha256(b"ab").hexdigest()
        for replica in (store, os.path.join(self.env.root, "store0")):
            with open(os.path.join(replica, "objects", updated[:2], updated), "rb") as f:
                self.assertEqual(f.read(), b"ab")
        with open(obj, "rb") as f:
            self.assertEqual(f.read(), b"abd")
        # The bytes can reach the client just before the worker releases the download reservation.
        until = time.monotonic() + 2
        while budget.active and time.monotonic() < until:
            time.sleep(0.01)
        self.assertEqual(os.listdir(self.env.app.upload_dir), [])
        self.assertEqual((budget.reserved, budget.active), (0, 0))

    def test_dirs_folders_browse_and_bin(self):
        env = self.env
        st, obj = env.enable_listener()
        self.assertEqual(st, 200, obj)
        port = obj["status"]["port"]
        st, data, _ = user_req(port, "POST", "/v1/dirs", {"name": "it", "replicas": 2})
        self.assertEqual(st, 201, data)
        d = jl(data)["id"]
        st, data, _ = user_req(port, "POST", f"/v1/dirs/{d}/folders", {"path": "docs"})
        self.assertEqual(st, 201, data)
        st, data, _ = user_req(port, "PUT", f"/v1/dirs/{d}/files/docs/a.txt", b"alpha")
        self.assertEqual(st, 201, data)
        st, data, _ = user_req(port, "GET", f"/v1/dirs/{d}/browse")
        self.assertEqual(st, 200, data)
        self.assertEqual([(e["name"], e["kind"]) for e in jl(data)["entries"]], [("docs", "folder")])
        st, data, _ = user_req(port, "GET", f"/v1/dirs/{d}/browse?path=docs")
        self.assertEqual([(e["path"], e["kind"], e.get("size")) for e in jl(data)["entries"]],
                         [("docs/a.txt", "file", 5)])
        st, data, _ = user_req(port, "PATCH", f"/v1/dirs/{d}/folders", {"path": "docs", "new_path": "papers"})
        self.assertEqual(st, 200, data)
        st, body, _ = env.admin_req("GET", f"/admin/files/v1/dirs/{d}/files/papers/a.txt")
        self.assertEqual((st, body), (200, b"alpha"))
        st, data, _ = user_req(port, "DELETE", f"/v1/dirs/{d}/folders", {"path": "papers"})
        self.assertEqual(st, 200, data)
        st, data, _ = user_req(port, "GET", f"/v1/dirs/{d}/browse")
        self.assertEqual(jl(data)["entries"], [])
        st, obj, _ = env.admin_req("GET", "/admin/bin")
        self.assertEqual(st, 200, obj)
        item = next(i for i in obj["items"] if i["kind"] == "folder" and i["dir"] == d)
        self.assertEqual((item["dir_name"], item["path"], item["files"], item["size"]), ("it", "papers", 1, 5))
        st, obj, _ = env.admin_req("POST", "/admin/bin/restore", {"id": item["id"]})
        self.assertEqual(st, 200, obj)
        st, data, _ = user_req(port, "GET", f"/v1/dirs/{d}/files/papers/a.txt")
        self.assertEqual((st, data), (200, b"alpha"))
        st, data, _ = user_req(port, "PATCH", f"/v1/dirs/{d}", {"name": "renamed"})
        self.assertEqual(st, 200, data)
        st, data, _ = user_req(port, "GET", "/v1/dirs")
        self.assertEqual([x["name"] for x in jl(data)["dirs"]], ["renamed"])
        st, data, _ = user_req(port, "DELETE", f"/v1/dirs/{d}")
        self.assertEqual(st, 200, data)
        st, data, _ = user_req(port, "GET", "/v1/dirs")
        self.assertEqual(jl(data)["dirs"], [])
        self.assertNotIn(b"renamed", data)
        st, obj, _ = env.admin_req("GET", "/admin/bin")
        item = next(i for i in obj["items"] if i["kind"] == "dir" and i["dir"] == d)
        st, obj, _ = env.admin_req("POST", "/admin/bin/restore", {"id": item["id"]})
        self.assertEqual(st, 200, obj)
        st, data, _ = user_req(port, "GET", "/v1/dirs")
        self.assertEqual([x["id"] for x in jl(data)["dirs"]], [d])


@unittest.skipUnless(os.environ.get("OKDISK_CLI"), "set OKDISK_CLI=build/okdiskctl for the real-core uncertainty tests")
class RealCoreUncertaintyTest(unittest.TestCase):
    """How the real core's read uncertainty reaches HTTP clients (CATALOG-FIX.md "get"/"list").

    latest_unknown is about *currency*, not integrity: response bytes are always verified,
    but with X-OKDisk-Latest-Unknown: 1 the server could not prove it is the newest
    acknowledged version. A catalog that is provably behind is never
    served (409 conflict), and an absence that cannot be proven is 503, never 404."""

    def setUp(self):
        self.env = Env(cli_path=os.path.abspath(os.environ["OKDISK_CLI"]))
        self.addCleanup(shutil.rmtree, self.env.root, True)
        self.addCleanup(self.env.close)
        self.stores = []
        for i in range(3):
            p = os.path.join(self.env.root, f"store{i}")
            os.makedirs(p)
            st, obj, _ = self.env.admin_req("POST", "/api/stores", {"path": p})
            self.assertEqual(st, 200, obj)
            self.stores.append((obj.get("id") or obj.get("store", {}).get("id"), p))
        st, obj = self.env.enable_listener()
        self.assertEqual(st, 200, obj)
        self.port = obj["status"]["port"]
        st, data, _ = self.req("POST", "/v1/dirs", {"name": "unc", "replicas": 2})
        self.assertEqual(st, 201, data)
        self.d = jl(data)["id"]
        self.payload = {"a.bin": os.urandom(50_000), "b.txt": b"second file"}
        for k, v in self.payload.items():
            st, data, _ = self.req("PUT", f"/v1/dirs/{self.d}/files/{k}", v, headers={"Idempotency-Key": k})
            self.assertEqual(st, 201, data)

    def req(self, method, path, body=None, headers=None):
        return user_req(self.port, method, path, body, headers=headers)

    def member_paths(self):
        st = self.env.cli.run("status")
        ids = [x for x in st["dirs"] if x["id"] == self.d][0]["stores"]
        paths = {s["id"]: s["path"] for s in st["stores"]}
        return [os.path.realpath(paths[i]) for i in ids]

    def assert_proven(self):
        for k, v in self.payload.items():
            st, data, resp = self.req("GET", f"/v1/dirs/{self.d}/files/{k}")
            self.assertEqual((st, data), (200, v))
            self.assertIsNone(resp.getheader("X-OKDisk-Latest-Unknown"))
            self.assertIsNone(resp.getheader("X-OKDisk-Degraded"))
        st, data, _ = self.req("GET", f"/v1/dirs/{self.d}/files")
        doc = jl(data)
        self.assertEqual(st, 200, doc)
        self.assertEqual((doc["latest_unknown"], doc["index_verified"], doc["head_proven"]), (False, True, True), doc)

    def test_proven_read_has_no_uncertainty_headers(self):
        self.assert_proven()

    def test_member_offline_is_degraded_but_current(self):
        m = self.member_paths()
        os.rename(m[0], m[0] + ".off")
        try:
            for k, v in self.payload.items():
                st, data, resp = self.req("GET", f"/v1/dirs/{self.d}/files/{k}")
                self.assertEqual((st, data), (200, v))
                self.assertEqual(resp.getheader("X-OKDisk-Degraded"), "1")
                # the other member still proves the head: degraded, but provably current
                self.assertIsNone(resp.getheader("X-OKDisk-Latest-Unknown"))
                part = assert_partial(self, self.req("GET", f"/v1/dirs/{self.d}/files/{k}",
                                                     headers={"Range": "bytes=2-4"}), v, 2, 4)
                self.assertEqual(part.getheader("X-OKDisk-Degraded"), "1")
                self.assertEqual(part.getheader("X-OKDisk-Range-Verification"), "blocks-v1")
                self.assertEqual(part.getheader("X-OKDisk-Generation"), resp.getheader("X-OKDisk-Generation"))
                self.assertIsNone(part.getheader("X-OKDisk-Latest-Unknown"))
        finally:
            os.rename(m[0] + ".off", m[0])
        self.assert_proven()

    def test_unprovable_currency_is_signalled(self):
        m = self.member_paths()
        commits = [os.path.join(p, "dirs", self.d, "commits") for p in m]
        for c in commits:
            self.assertTrue(os.path.isdir(c), c)
            os.chmod(c, 0o300)  # not listable: no member can prove the head
        try:
            for k, v in self.payload.items():
                st, data, resp = self.req("GET", f"/v1/dirs/{self.d}/files/{k}")
                self.assertEqual((st, data), (200, v))  # bytes are still verified
                self.assertEqual(resp.getheader("X-Content-SHA256"), hashlib.sha256(v).hexdigest())
                self.assertEqual(resp.getheader("X-OKDisk-Latest-Unknown"), "1")
                self.assertEqual(resp.getheader("X-OKDisk-Degraded"), "1")
                part = assert_partial(self, self.req("GET", f"/v1/dirs/{self.d}/files/{k}",
                                                     headers={"Range": "bytes=2-4"}), v, 2, 4)
                self.assertEqual(part.getheader("X-OKDisk-Latest-Unknown"), "1")
                self.assertEqual(part.getheader("X-OKDisk-Degraded"), "1")
            st, data, _ = self.req("GET", f"/v1/dirs/{self.d}/files")
            doc = jl(data)
            self.assertEqual(st, 200, doc)
            self.assertTrue(doc["latest_unknown"], doc)
            self.assertFalse(doc["head_proven"], doc)
            self.assertIn("currency_unproven", [w["code"] for w in doc["warnings"]], doc)
            # absence cannot be proven: 503, never 404
            st, data, resp = self.req("GET", f"/v1/dirs/{self.d}/files/missing")
            self.assertEqual((st, jl(data)["error"]), (503, "replica_unavailable"))
            self.assertIsNotNone(resp.getheader("Retry-After"))
            st, data, _ = self.req("DELETE", f"/v1/dirs/{self.d}/files/missing")
            self.assertEqual((st, jl(data)["error"]), (503, "replica_unavailable"))
            # no write is accepted on an unproven head
            st, data, _ = self.req("PUT", f"/v1/dirs/{self.d}/files/new", b"x")
            self.assertIn(st, (409, 503), data)
            self.assertIn(jl(data)["error"], ("replica_stale", "replica_unavailable", "conflict"), data)
        finally:
            for c in commits:
                os.chmod(c, 0o700)
        self.assert_proven()

    def test_range_rejects_corruption_in_unreturned_part_of_covering_block(self):
        payload = self.payload["a.bin"]
        digest = hashlib.sha256(payload).hexdigest()
        path = f"/v1/dirs/{self.d}/files/a.bin"
        headers = {"Range": "bytes=10-19"}
        for index, member in enumerate(self.member_paths()):
            obj = os.path.join(member, "objects", digest[:2], digest)
            os.chmod(obj, 0o600)
            with open(obj, "r+b") as fh:
                fh.write(bytes([payload[0] ^ 0xFF]))
            res = self.req("GET", path, headers=headers)
            if index == 0:
                resp = assert_partial(self, res, payload, 10, 19)
                self.assertEqual(resp.getheader("X-OKDisk-Degraded"), "1")
            else:
                st, body, resp = res
                self.assertEqual((st, jl(body)["error"]), (503, "replica_unavailable"))
                self.assertIsNone(resp.getheader("Content-Range"))
                self.assertIsNone(resp.getheader("X-Content-SHA256"))
        self.assertEqual(os.listdir(self.env.app.download_dir), [])

    def publish_range_fixture(self, name="media.wav", payload=None):
        payload = os.urandom(3 * 65536 + 37) if payload is None else payload
        path = f"/v1/dirs/{self.d}/files/{name}"
        st, data, _ = self.req("PUT", path, payload)
        self.assertEqual(st, 201, data)
        digest = hashlib.sha256(payload).hexdigest()
        tree, = Path(self.env.state).glob(f"range-v1/*/{digest[:2]}/{digest}.tree")
        copies = [Path(member, "objects", digest[:2], digest) for member in self.member_paths()]
        return path, payload, digest, tree, copies

    @staticmethod
    def flip_byte(path, offset):
        orig = path.stat()
        path.chmod(0o600)
        with path.open("r+b") as fh:
            fh.seek(offset)
            v = fh.read(1)
            fh.seek(offset)
            fh.write(bytes([v[0] ^ 0xff]))
        path.chmod(0o400)
        os.utime(path, ns=(orig.st_atime_ns, orig.st_mtime_ns))

    def test_indexed_first_seek_and_slice_accounting(self):
        path, payload, digest, _, _ = self.publish_range_fixture()
        header = {"Range": "bytes=0-4095", "If-Range": f'"{digest}"'}
        part = assert_partial(self, self.env.admin_req("GET", "/admin/files" + path, headers=header), payload, 0, 4095)
        self.assertEqual(part.getheader("X-OKDisk-Range-Verification"), "blocks-v1")
        tail = assert_partial(self, self.req("GET", path, headers={"Range": "bytes=-37"}),
                              payload, len(payload) - 37, len(payload) - 1)
        self.assertEqual(tail.getheader("X-OKDisk-Range-Verification"), "blocks-v1")
        cross = assert_partial(self, self.req("GET", path, headers={"Range": "bytes=65535-65536"}),
                               payload, 65535, 65536)
        self.assertEqual(cross.getheader("X-OKDisk-Range-Verification"), "blocks-v1")
        out = Path(self.env.root, "slice")
        report = self.env.cli.run("get-range", self.d, "media.wav", str(out), "", "37", "", "999999")
        self.assertEqual((report["range_verification"], report["object_bytes_read"]), ("blocks-v1", 37))
        self.assertLess(report["range_index_bytes_read"], 1024)
        self.assertEqual(out.read_bytes(), payload[-37:])
        self.assertEqual(report["slice_sha256"], hashlib.sha256(payload[-37:]).hexdigest())

    def test_missing_index_and_corrupt_proof_or_anchor_backfill_only_after_whole_hash(self):
        path, payload, _, tree, _ = self.publish_range_fixture()
        anchor = tree.with_suffix(".root")
        def remove_index():
            tree.unlink()
            anchor.unlink()

        for damage in (remove_index, lambda: self.flip_byte(tree, (4 - 1) * 32),
                       lambda: self.flip_byte(tree, (5 - 1) * 32), lambda: self.flip_byte(anchor, 7)):
            with self.subTest(damage=damage):
                damage()
                for mode in ("whole-sha256", "blocks-v1"):
                    part = assert_partial(self, self.req("GET", path, headers={"Range": "bytes=1-17"}), payload, 1, 17)
                    self.assertEqual(part.getheader("X-OKDisk-Range-Verification"), mode)
        self.assertEqual(os.listdir(self.env.app.download_dir), [])

    def test_forged_tree_and_corrupt_replicas_cannot_replace_trusted_anchor(self):
        path, payload, _, tree, copies = self.publish_range_fixture()
        wrong = bytes([payload[0] ^ 255]) + payload[1:]
        _, _, _, other_tree, _ = self.publish_range_fixture("other.wav", wrong)
        for replica in copies:
            self.flip_byte(replica, 0)
        # Replace the sidecar with a structurally valid tree which really authenticates the wrong
        # payload. Even copying its trusted root file under the target name cannot rebind it.
        for src, dst in ((other_tree, tree), (other_tree.with_suffix(".root"), tree.with_suffix(".root"))):
            dst.unlink()
            shutil.copyfile(src, dst)
        original = tree.read_bytes()
        status, body, resp = self.req("GET", path, headers={"Range": "bytes=0-63"})
        self.assertEqual((status, jl(body)["error"]), (503, "replica_unavailable"))
        self.assertIsNone(resp.getheader("Content-Range"))
        self.assertEqual(tree.read_bytes(), original)  # no backfill from a corrupt stream

    def test_daemon_reverifies_staged_slice_before_headers(self):
        path, _, _, _, _ = self.publish_range_fixture()
        original = self.env.cli.run

        def tamper(command, *args, **kwargs):
            result = original(command, *args, **kwargs)
            if command == "get-range":
                self.flip_byte(Path(args[2]), 0)
            return result

        self.env.cli.run = tamper
        self.addCleanup(setattr, self.env.cli, "run", original)
        status, body, resp = self.req("GET", path, headers={"Range": "bytes=2-8"})
        self.assertEqual((status, jl(body)["error"]), (500, "verification_failed"))
        self.assertIsNone(resp.getheader("Content-Range"))
        self.assertIsNone(resp.getheader("X-Content-SHA256"))

    def test_block_damage_falls_back_even_with_same_mtime_full_get_still_checks_all(self):
        path, payload, _, _, copies = self.publish_range_fixture()
        self.flip_byte(copies[0], len(payload) - 1)
        headers = {"Range": "bytes=-10"}
        part = assert_partial(self, self.req("GET", path, headers=headers), payload, len(payload) - 10, len(payload) - 1)
        self.assertEqual(part.getheader("X-OKDisk-Degraded"), "1")
        self.assertEqual(part.getheader("X-OKDisk-Range-Verification"), "blocks-v1")
        self.flip_byte(copies[1], len(payload) - 1)
        for query in (headers, {}, {"Range": "bytes=0-9", "If-Range": '"' + '0' * 64 + '"'}):
            st, data, resp = self.req("GET", path, headers=query)
            self.assertEqual((st, jl(data)["error"]), (503, "replica_unavailable"))
            self.assertIsNone(resp.getheader("X-Content-SHA256"))
        part = assert_partial(self, self.req("GET", path, headers={"Range": "bytes=0-9"}), payload, 0, 9)
        self.assertEqual(part.getheader("X-OKDisk-Range-Verification"), "blocks-v1")

    def test_catalog_behind_is_refused_not_served(self):
        db = os.path.join(self.env.state, "okdisk.db")
        with open(db, "rb") as fh:
            old = fh.read()
        st, data, _ = self.req("PUT", f"/v1/dirs/{self.d}/files/b.txt", b"newer bytes")
        self.assertEqual(st, 201, data)
        st, data, _ = self.req("DELETE", f"/v1/dirs/{self.d}/files/a.bin")
        self.assertEqual(st, 200, data)
        with open(db, "wb") as fh:  # F1: the STATE DB replaced by an older copy
            fh.write(old)
        for k in ("a.bin", "b.txt", "nope"):
            for headers in ({}, {"Range": "bytes=0-1"}):
                st, data, resp = self.req("GET", f"/v1/dirs/{self.d}/files/{k}", headers=headers)
                self.assertEqual((st, jl(data)["error"]), (409, "conflict"), data)
                self.assertNotIn(b"second file", data)
                self.assertIsNone(resp.getheader("Content-Range"))
        st, data, _ = self.req("GET", f"/v1/dirs/{self.d}/files")
        self.assertEqual((st, jl(data)["error"]), (409, "conflict"), data)


@unittest.skipUnless(os.environ.get("OKDISK_CLI"), "set OKDISK_CLI for the real daemon restart test")
class RealDaemonRestartTest(unittest.TestCase):
    def test_sigkill_during_upload_then_restart(self):
        with tempfile.TemporaryDirectory(prefix="okdisk-restart-") as root:
            state, service, store = (os.path.join(root, name) for name in ("state", "service", "store"))
            os.mkdir(store)
            cli = Cli(os.environ["OKDISK_CLI"], state, timeout=10)
            cli.run("register", store)
            dir_id = cli.run("mkdir", "docs", "1")["id"]
            files = f"/v1/dirs/{dir_id}/files"
            upload_dir = os.path.join(service, "tmp", "uploads")
            admin_port = free_port()
            daemon = os.path.join(ROOT, "linux", "service", "okdiskd.py")
            argv = [sys.executable, "-IB", daemon, "--cli", cli.binary, "--state", state,
                    "--service-dir", service, "--admin-port", str(admin_port), "--disk-reserve", "0"]

            def wait_for(predicate, what):
                deadline = time.monotonic() + 8
                while time.monotonic() < deadline:
                    if predicate():
                        return
                    time.sleep(0.02)
                self.fail(f"timed out waiting for {what}")

            def listening(port):
                try:
                    with socket.create_connection(("127.0.0.1", port), timeout=0.2):
                        return True
                except OSError:
                    return False

            @contextlib.contextmanager
            def start():
                with open(os.path.join(root, "daemon.log"), "w+") as log:
                    proc = subprocess.Popen(argv, stdin=subprocess.DEVNULL, stdout=log, stderr=log)
                    try:
                        wait_for(lambda: proc.poll() is not None or listening(admin_port), "admin port")
                        if proc.poll() is not None:
                            log.seek(0)
                            self.fail(log.read())
                        yield proc
                    finally:
                        if proc.poll() is None:
                            proc.kill()
                        proc.wait(timeout=10)

            with start() as first:
                user_port = free_port()
                code, body, _ = user_req(admin_port, "PUT", "/api/listener",
                                         {"enabled": True, "host": "127.0.0.1", "port": user_port},
                                         {"X-OKDisk-Admin": "1"})
                self.assertEqual(code, 200, body)
                committed = b"verified bytes before restart\x00" * 128
                code, body, _ = user_req(user_port, "PUT", files + "/committed", committed)
                self.assertTrue(200 <= code < 300, body)
                with socket.create_connection(("127.0.0.1", user_port), timeout=4) as conn:
                    conn.sendall((f"PUT {files}/interrupted HTTP/1.1\r\nHost: 127.0.0.1:{user_port}\r\n"
                                  "Content-Length: 16384\r\n\r\npartial").encode())
                    wait_for(lambda: os.listdir(upload_dir), "the partial upload staging file")
                    first.kill()
                    self.assertEqual(first.wait(timeout=8), -signal.SIGKILL)
            self.assertTrue(os.listdir(upload_dir), "SIGKILL should leave staging for restart to purge")

            with start() as second:
                wait_for(lambda: listening(user_port), "persisted user listener")
                self.assertEqual(os.listdir(upload_dir), [])
                code, body, _ = user_req(user_port, "GET", files + "/interrupted")
                self.assertEqual((code, jl(body)["error"]), (404, "not_found"))
                code, body, _ = user_req(user_port, "GET", files + "/committed")
                self.assertEqual((code, body), (200, committed))
                second.terminate()
                self.assertEqual(second.wait(timeout=8), 0)


class NativeShareLifecycleTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory(prefix="okdisk-native-svc-")
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name).resolve()
        self.binary = root / "okdisk-dav"
        fake = Path(HERE, "service_fake_okdisk_dav.py").read_text()
        self.binary.write_text(f"#!{sys.executable}\n" + fake)
        self.binary.chmod(0o700)
        env = patch.dict(os.environ, {"OKDISK_DAV_BACKEND": "native", "OKDISK_DAV_BINARY": ""})
        env.start()
        self.addCleanup(env.stop)
        self.env = Env(cli_path=str(root / "okdiskctl"), root=str(root))
        self.addCleanup(self.env.close)
        Path(self.env.state).mkdir()
        self.share = self.env.app.share

    def cfg(self, **kw):
        return dict({"enabled": True, "writable": False, "backend": "native", "host": "127.0.0.1", "port": free_port()}, **kw)

    def path(self, cfg, suffix):
        return Path(self.env.state, f"{cfg['port']}.{suffix}")

    def events(self, cfg):
        return [json.loads(line) for line in self.path(cfg, "log").read_text().splitlines()]

    def wait_for(self, condition):
        deadline = time.monotonic() + 5
        while not condition():
            self.assertLess(time.monotonic(), deadline, "timed out waiting for native child")
            time.sleep(0.01)

    def test_admin_boundary_sibling_and_same_socket_toggles(self):
        cfg = self.cfg()
        self.assertEqual(self.env.admin_req("PUT", "/api/share", cfg, admin_header=False)[0], 403)
        st, user = self.env.enable_listener()
        self.assertEqual(st, 200, user)
        self.assertEqual(user_req(user["status"]["port"], "GET", "/api/share")[0], 404)
        self.assertFalse(self.path(cfg, "log").exists())
        st, result, _ = self.env.admin_req("PUT", "/api/share", cfg)
        self.assertEqual(st, 200, result)
        self.assertTrue(result["status"]["running"])
        [spawn] = self.events(cfg)
        self.assertEqual(spawn, {"pid": spawn["pid"], "state": self.env.state, "ctl": self.env.cli.binary,
                                "max_bytes": self.env.app.budget.max_temp_bytes, "host": cfg["host"],
                                "tmpdir": self.env.app.budget.tmp_dir, "writable": False})
        for mode in (True, False):
            st, result, _ = self.env.admin_req("PUT", "/api/share", dict(cfg, writable=mode))
            self.assertEqual(st, 200, result)
            self.assertIs(result["status"]["writable"], mode)
        self.assertEqual(self.events(cfg), [spawn, "W", "R"])

    def test_start_failure_never_persists_or_replaces_and_releases_port(self):
        old = self.cfg(writable=True)
        self.share.apply(old)
        self.assertTrue(self.events(old)[0]["writable"])
        with socket.socket() as occupied:
            occupied.bind(("127.0.0.1", 0))
            occupied.listen()
            st, error, _ = self.env.admin_req("PUT", "/api/share", self.cfg(port=occupied.getsockname()[1]))
            self.assertEqual((st, error["error"]), (400, "bind_failed"))
        for mode in ("exit", "bad-ready", "no-ready"):
            with self.subTest(mode=mode):
                candidate = self.cfg()
                self.path(candidate, "mode").write_text(mode)
                with patch("okdisk_service.native_dav.READY_TIMEOUT", 0.25 if mode == "no-ready" else 5):
                    st, error, _ = self.env.admin_req("PUT", "/api/share", candidate)
                self.assertEqual((st, error["error"]), (400, "start_failed"))
                self.assertEqual(self.env.app.config.share(), old)
                self.assertEqual(self.share.status()["port"], old["port"])
                with socket.socket() as probe:
                    probe.bind((candidate["host"], candidate["port"]))

    def test_persist_failure_does_not_send_mode_or_switch(self):
        old, candidate = self.cfg(), self.cfg()
        self.share.apply(old)
        with patch.object(self.env.app.config, "set_share", side_effect=OSError("disk full")):
            for cfg in (dict(old, writable=True), candidate, dict(old, enabled=False)):
                st, error, _ = self.env.admin_req("PUT", "/api/share", cfg)
                self.assertEqual((st, error["error"]), (400, "persist_failed"))
        self.assertEqual(self.env.app.config.share(), old)
        self.assertEqual(self.share.status()["port"], old["port"])
        self.assertEqual(len(self.events(old)), 1)
        self.wait_for(lambda: self.events(candidate)[-1] == "EOF")
        self.assertEqual(self.events(candidate)[1:], ["D", "EOF"])

    def test_missing_mode_ack_fails_closed_and_rolls_back(self):
        old = self.cfg(writable=True)
        self.path(old, "mode").write_text("no-ack")
        self.share.apply(old)
        st, error, _ = self.env.admin_req("PUT", "/api/share", dict(old, writable=False))
        self.assertEqual((st, error["error"]), (400, "reconfigure_failed"))
        self.assertEqual(self.env.app.config.share(), old)
        self.assertEqual(self.events(old)[1:], ["R"])
        status = self.share.status()
        self.assertFalse(status["running"])
        self.assertFalse(status["writable"])
        self.assertIn("command R", status["error"])
        with socket.socket() as probe:
            probe.bind((old["host"], old["port"]))

    def test_unexpected_exit_status_and_explicit_recovery(self):
        cfg = self.cfg()
        self.share.apply(cfg)
        pid = self.events(cfg)[0]["pid"]
        os.kill(pid, signal.SIGKILL)
        self.wait_for(lambda: not self.share.status()["running"])
        self.assertIn("exited", self.share.status()["error"])
        self.assertEqual(self.env.app.config.share(), cfg)
        self.assertTrue(self.share.apply(cfg)["running"])
        self.assertNotEqual(self.events(cfg)[-1]["pid"], pid)

    def test_rebind_disable_and_daemon_drain_include_retired_children(self):
        old = self.cfg()
        self.path(old, "mode").write_text("slow-drain")
        self.share.apply(old)
        new = self.cfg()
        self.assertEqual(self.share.apply(new)["port"], new["port"])
        self.assertEqual(self.events(old)[1], "D")
        with socket.socket() as probe:
            probe.bind((old["host"], old["port"]))
        self.assertFalse(self.share.apply(dict(new, enabled=False))["running"])
        self.wait_for(lambda: self.events(new)[-1] == "EOF")
        self.wait_for(lambda: self.events(old)[-1] == "EOF")
        draining = self.share.drain()
        self.assertTrue(any(s.active_requests() for s in draining))
        self.path(old, "release").touch()
        self.wait_for(lambda: not any(s.active_requests() for s in draining))

    def test_drain_uses_eof_if_child_does_not_acknowledge_d(self):
        cfg = self.cfg()
        self.path(cfg, "mode").write_text("eof-drain")
        with patch("okdisk_service.native_dav.ACK_TIMEOUT", 0.15):
            self.share.apply(cfg)
        self.assertFalse(self.share.apply(dict(cfg, enabled=False))["running"])
        self.wait_for(lambda: self.events(cfg)[-1] == "EOF")
        self.assertEqual(self.events(cfg)[1:], ["D", "EOF"])

    def test_close_reaps_child_that_does_not_finish_draining(self):
        cfg = self.cfg()
        self.path(cfg, "mode").write_text("slow-drain")
        self.share.apply(cfg)
        [server] = self.share.drain()
        self.wait_for(lambda: self.events(cfg)[-1] == "EOF")
        self.share.stop()  # final cleanup after daemon grace expired
        self.assertEqual(server.active_requests(), 0)

    def test_switch_waits_for_native_exit_not_just_drain_ack(self):
        old = self.cfg(writable=True)
        self.path(old, "mode").write_text("slow-drain")
        self.share.apply(old)
        new = dict(old, backend="python")
        with ThreadPoolExecutor(1) as pool:
            switch = pool.submit(self.share.apply, new)
            try:
                self.wait_for(lambda: self.events(old)[-1] == "EOF")
                self.assertFalse(switch.done())
                self.assertEqual(self.env.app.config.share(), old)
                with self.assertRaises(OSError):
                    socket.create_connection((old["host"], old["port"]), timeout=1).close()
            finally:
                self.path(old, "release").touch()
            self.assertEqual(switch.result(timeout=5)["backend"], "python")

    def test_drain_timeout_and_retry_do_not_bypass_old_writer(self):
        old = self.cfg(writable=True)
        self.path(old, "mode").write_text("slow-drain")
        self.share.apply(old)
        new = dict(old, backend="python")
        with patch("okdisk_service.share.SWITCH_DRAIN_TIMEOUT", 0.1):
            for _ in range(2):  # retry when the listener is gone but the child is not
                st, error, _ = self.env.admin_req("PUT", "/api/share", new)
                self.assertEqual((st, error["error"]), (400, "share_busy"))
                self.assertEqual(self.env.app.config.share(), old)
                self.assertIsNone(self.share.status()["backend"])
        self.path(old, "release").touch()
        self.assertEqual(self.share.apply(new)["backend"], "python")

    def test_shutdown_interrupts_switch_without_restarting(self):
        old = self.cfg(writable=True)
        self.path(old, "mode").write_text("slow-drain")
        self.share.apply(old)
        with ThreadPoolExecutor(1) as pool:
            switch = pool.submit(self.env.admin_req, "PUT", "/api/share", dict(old, backend="python"))
            self.wait_for(lambda: self.events(old)[-1] == "EOF")
            self.share.drain()
            self.assertEqual(switch.result()[1]["error"], "shutting_down")
        self.assertEqual(self.env.app.config.share(), old)
        self.assertIsNone(self.share.status()["backend"])
        self.assertEqual(self.env.admin_req("PUT", "/api/share", old)[1]["error"], "shutting_down")

    def test_exact_backend_validation_and_legacy_put(self):
        old = self.cfg(enabled=False, backend="python")
        self.share.apply(old)
        for bad in ("Python", "native ", "auto", "", None, True, [], {}):
            with self.subTest(bad=bad):
                status, result, _ = self.env.admin_req("PUT", "/api/share", dict(old, backend=bad))
                self.assertEqual((status, result["error"]), (400, "invalid_argument"))
        _, result, _ = self.env.admin_req("PUT", "/api/share", {"enabled": False})
        self.assertEqual(result["config"]["backend"], "python")
        self.assertIsNone(result["status"]["backend"])
        self.assertEqual(result["config"]["port"], 8773)  # only backend is sticky

    def test_persisted_enable_and_operator_override(self):
        replacement = self.binary.with_name("custom-dav")
        self.binary.rename(replacement)
        cfg = self.cfg()
        self.env.app.config.set_share(cfg)
        from okdisk_service.share import ShareListener
        self.share.start_from_config()
        self.assertFalse(self.share.status()["running"])
        self.assertIn(str(self.binary), self.share.status()["error"])
        with patch.dict(os.environ, {"OKDISK_DAV_BINARY": str(replacement)}):
            share = ShareListener(self.env.app, 0)
        self.addCleanup(share.stop)
        share.start_from_config()
        self.assertTrue(share.status()["running"])


class ShareBackendDefaultsTest(unittest.TestCase):
    def test_initial_default_only_when_no_saved_selection(self):
        from okdisk_service.config import ServiceConfig
        with tempfile.TemporaryDirectory() as root, patch.dict(os.environ):
            os.environ.pop("OKDISK_DAV_BACKEND", None)
            self.assertEqual(ServiceConfig(root).share()["backend"], "native")
            path = Path(root, "service.json")
            path.write_text(json.dumps({"version": 2, "share": {"port": 12345}}))
            self.assertEqual(ServiceConfig(root).share()["backend"], "native")
            os.environ["OKDISK_DAV_BACKEND"] = "python"
            cfg = ServiceConfig(root)
            self.assertEqual((cfg.share()["backend"], cfg.share()["port"]), ("python", 12345))
            cfg.set_listener(cfg.listener())
            self.assertNotIn("backend", json.loads(path.read_text())["share"])
            cfg.set_share(dict(cfg.share(), backend="native"))
            self.assertEqual(ServiceConfig(root).share()["backend"], "native")


@unittest.skipUnless(os.environ.get("OKDISK_NATIVE_DAV_TEST_BINARY"), "requires a managed native DAV build")
class NativeShareRealIntegrationTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory(prefix="okdisk-native-real-")
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name).resolve()
        binary = Path(os.environ["OKDISK_NATIVE_DAV_TEST_BINARY"]).resolve()
        ctl = os.environ.get("OKDISK_CLI", str(binary.with_name("okdiskctl")))
        with patch.dict(os.environ, {"OKDISK_DAV_BACKEND": "native", "OKDISK_DAV_BINARY": str(binary)}):
            self.env = Env(cli_path=ctl, root=str(root))
        self.addCleanup(lambda: self.env.close())
        store = root / "store"
        store.mkdir()
        self.env.cli.run("register", str(store))
        self.env.cli.run("mkdir", "docs", "1")
        self.port = free_port()

    def enable(self, **kwargs):
        st, result = self.env.enable_share(port=self.port, **kwargs)
        self.assertEqual(st, 200, result)
        return result["status"]

    def test_admin_managed_native_guards_reads_and_writable_toggle(self):
        self.assertTrue(self.enable()["running"])
        for headers, expected in (({"Origin": "null"}, 403), ({"Sec-Fetch-Site": "cross-site"}, 403),
                                  ({"Host": "foreign.invalid"}, 421)):
            self.assertEqual(dav_req(self.port, "OPTIONS", "/", headers=headers)[0], expected)
        self.assertEqual(dav_req(self.port, "PROPFIND", "/", headers={"Depth": "1"})[0], 207)
        for writable in (False, True, False):
            self.assertEqual(self.enable(writable=writable)["writable"], writable)
            st, _, response = dav_req(self.port, "OPTIONS", "/")
            self.assertEqual(st, 200)
            methods = response.getheader("Allow").replace(" ", "").split(",")
            self.assertEqual("MKCOL" in methods, writable)
            if not writable:
                self.assertIn(dav_req(self.port, "MKCOL", "/docs/folder")[0], (403, 405))
        self.assertFalse(self.enable(enabled=False)["running"])

    def test_same_address_switch_restart_and_legacy_put(self):
        self.assertEqual(self.enable(writable=True)["backend"], "native")
        native = self.env.app.share._server
        self.assertEqual(dav_req(self.port, "PUT", "/docs/a", b"native")[0], 201)
        self.assertEqual(self.enable(backend="python", writable=True)["backend"], "python")
        self.assertEqual(native.active_requests(), 0)  # original process actually exited
        self.assertEqual(dav_req(self.port, "GET", "/docs/a")[1], b"native")
        self.assertEqual(dav_req(self.port, "PUT", "/docs/b", b"python")[0], 201)
        self.env.close()
        with patch.dict(os.environ, {"OKDISK_DAV_BACKEND": "native", "OKDISK_DAV_BINARY":
                                     os.environ["OKDISK_NATIVE_DAV_TEST_BINARY"]}):
            self.env = Env(cli_path=self.env.cli.binary, root=self.env.root)
        _, view, _ = self.env.admin_req("GET", "/api/share")
        self.assertEqual((view["config"]["backend"], view["status"]["backend"]), ("python", "python"))
        self.assertEqual(self.enable()["backend"], "python")  # old client, read-only
        self.assertIn(dav_req(self.port, "PUT", "/docs/c", b"x")[0], (403, 405))
        self.assertEqual(self.enable(backend="native")["backend"], "native")
        self.assertEqual(dav_req(self.port, "GET", "/docs/b")[1], b"python")
        self.assertIsNone(self.enable(enabled=False)["backend"])

    def test_python_upload_survives_busy_switch(self):
        self.enable(backend="python", writable=True)
        with contextlib.closing(http.client.HTTPConnection("127.0.0.1", self.port, timeout=10)) as conn:
            conn.putrequest("PUT", "/docs/slow")
            conn.putheader("Content-Length", "4")
            conn.endheaders(b"ab")
            deadline = time.monotonic() + 5
            while not self.env.app.share._server.active_requests():
                self.assertLess(time.monotonic(), deadline)
                time.sleep(0.01)
            st, error = self.env.enable_share(port=self.port, backend="native", writable=True)
            self.assertNotEqual(st, 200)
            self.assertEqual(error["error"], "share_busy")
            conn.send(b"cd")
            self.assertEqual(conn.getresponse().status, 201)
        self.assertEqual(self.enable(backend="native")["backend"], "native")
        self.assertEqual(dav_req(self.port, "GET", "/docs/slow")[1], b"abcd")

    def test_switch_failures_restore_saved_config_and_real_writer(self):
        self.enable(backend="python", writable=True)
        config = self.env.app.config
        before = Path(config.path).read_bytes()
        missing = str(Path(self.env.root, "missing-okdisk-dav"))
        # Fail after atomic rename (directory fsync), not just before the write.
        fsync = os.fsync
        calls = []
        def fail_second(fd):
            calls.append(fd)
            if len(calls) == 2:
                raise OSError("cannot sync config directory")
            fsync(fd)

        for fault, code, message in (
                (patch.object(self.env.app.share, "_native_binary", missing), "start_failed", missing),
                (patch("os.fsync", side_effect=fail_second), "persist_failed", "cannot sync config directory")):
            with fault:
                st, error = self.env.enable_share(port=self.port, backend="native", writable=False)
            self.assertEqual((st, error["error"]), (400, code))
            self.assertIn(message, error["message"])
            self.assertEqual(Path(config.path).read_bytes(), before)
            _, result, _ = self.env.admin_req("GET", "/api/share")
            self.assertEqual(result["config"], json.loads(before)["share"])
            self.assertEqual((result["status"]["backend"], result["status"]["writable"]), ("python", True))
            self.assertEqual(dav_req(self.port, "PUT", "/docs/" + code, b"restored")[0], 201)

    def test_native_restored_if_python_switch_cannot_be_saved(self):
        self.enable(backend="native", writable=True)
        config = self.env.app.config
        before = Path(config.path).read_bytes()
        with patch.object(config, "_write", side_effect=OSError("disk full")):
            st, error = self.env.enable_share(port=self.port, backend="python")
        self.assertEqual((st, error["error"]), (400, "persist_failed"))
        self.assertEqual(Path(config.path).read_bytes(), before)
        _, result, _ = self.env.admin_req("GET", "/api/share")
        self.assertEqual(result["status"]["backend"], "native")
        self.assertTrue(result["status"]["writable"])
        self.assertEqual(dav_req(self.port, "MKCOL", "/docs/restored")[0], 201)

    def test_native_writable_create_collection(self):
        self.assertTrue(self.enable(writable=True)["writable"])
        self.assertEqual(dav_req(self.port, "MKCOL", "/docs/folder")[0], 201)


if __name__ == "__main__":
    unittest.main(verbosity=1)

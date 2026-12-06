#!/usr/bin/env python3
"""Service tests (admin site, user listener, CLI wrapper) against a fake okdiskctl.

Run: python3 -I linux/tests/service_test.py  (or `make test-service`).
Set OKDISK_CLI=build/okdiskctl to run the integration round-trip against the real core.
"""

import hashlib
import http.client
import json
import os
import shutil
import signal
import socket
import ssl
import subprocess
import sys
import tempfile
import time
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(HERE))
sys.path.insert(0, os.path.join(ROOT, "linux", "service"))

from okdisk_service.admin import AdminServer  # noqa: E402
from okdisk_service.app import Service, ServiceSetupError  # noqa: E402
from okdisk_service.cli import Cli, CliError  # noqa: E402

FAKE = os.path.join(HERE, "service_fake_okdiskctl.py")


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
        self.port = self.admin.port
        self.cookie = None
        self.csrf = None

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
    def admin_req(self, method, path, body=None, headers=None, csrf=True, raw_body=None):
        conn = http.client.HTTPConnection("127.0.0.1", self.port, timeout=20)
        h = {}
        if self.cookie:
            h["Cookie"] = self.cookie
        if csrf and self.csrf and method != "GET":
            h["X-CSRF-Token"] = self.csrf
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

    def login(self):
        status, obj, resp = self.admin_req("POST", "/api/login", {"token": self.app.config.admin_token})
        assert status == 200, obj
        self.cookie = resp.getheader("Set-Cookie").split(";")[0]
        self.csrf = obj["csrf"]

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

    def user_token(self):
        status, obj, _ = self.admin_req("POST", "/api/tokens", {"name": "test"})
        assert status == 201, obj
        return obj["token"]


def user_req(port, method, path, body=None, token=None, headers=None, tls_ctx=None):
    if tls_ctx is not None:
        conn = http.client.HTTPSConnection("127.0.0.1", port, timeout=20, context=tls_ctx)
    else:
        conn = http.client.HTTPConnection("127.0.0.1", port, timeout=20)
    h = {}
    if token:
        h["Authorization"] = f"Bearer {token}"
    if isinstance(body, dict):
        body = json.dumps(body).encode()
        h["Content-Type"] = "application/json"
    h.update(headers or {})
    conn.request(method, path, body=body, headers=h)
    resp = conn.getresponse()
    data = resp.read()
    conn.close()
    return resp.status, data, resp


def jl(data):
    return json.loads(data)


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
        status, _, _ = self.env.admin_req("GET", "/static/app.js")
        self.assertEqual(status, 200)
        status, _, _ = self.env.admin_req("GET", "/static/../admin.py")
        self.assertEqual(status, 404)

    def test_host_origin_fetch_site_guards(self):
        self.env.login()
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

    def test_login_session_csrf(self):
        st, obj, _ = self.env.admin_req("GET", "/api/status")
        self.assertEqual(st, 401)
        st, obj, _ = self.env.admin_req("POST", "/api/login", {"token": "wrong"})
        self.assertEqual(st, 401)
        st, obj, _ = self.env.admin_req("GET", "/api/session")
        self.assertFalse(obj["authenticated"])
        self.env.login()
        st, obj, resp = self.env.admin_req("GET", "/api/session")
        self.assertTrue(obj["authenticated"])
        # Cookie attributes
        _, _, resp = self.env.admin_req("POST", "/api/login", {"token": self.env.app.config.admin_token})
        cookie = resp.getheader("Set-Cookie")
        self.env.login()
        self.assertIn("HttpOnly", cookie)
        self.assertIn("SameSite=Strict", cookie)
        # Missing / wrong CSRF
        st, obj, _ = self.env.admin_req("POST", "/api/check", {}, csrf=False)
        self.assertEqual((st, obj["error"]), (403, "csrf_failed"))
        st, obj, _ = self.env.admin_req("POST", "/api/check", {}, csrf=False, headers={"X-CSRF-Token": "nope"})
        self.assertEqual(st, 403)
        # Form-encoded body (a "simple" cross-site request type) is refused
        st, obj, _ = self.env.admin_req("POST", "/api/stores", raw_body=b"path=/tmp",
                                        headers={"Content-Type": "application/x-www-form-urlencoded"})
        self.assertEqual(st, 415)
        # Logout invalidates
        st, _, _ = self.env.admin_req("POST", "/api/logout", {})
        self.assertEqual(st, 200)
        st, _, _ = self.env.admin_req("GET", "/api/status")
        self.assertEqual(st, 401)

    def test_admin_token_file_permissions(self):
        mode = os.stat(self.env.app.config.token_path).st_mode & 0o777
        self.assertEqual(mode, 0o600)
        self.assertEqual(os.stat(self.env.service_dir).st_mode & 0o777, 0o700)

    def test_enroll_status_and_argv_literal(self):
        self.env.login()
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
        self.env.login()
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
        self.env.login()
        self.env.faults(sleep=1)
        st, job, _ = self.env.admin_req("POST", "/api/check", {})
        self.assertEqual(st, 202)
        st, obj, _ = self.env.admin_req("POST", "/api/check", {})
        self.assertEqual((st, obj["error"]), (409, "busy"))
        self.env.wait_job(job["id"])

    def test_recovery_rebuild_promote(self):
        self.env.login()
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

    def test_tokens(self):
        self.env.login()
        tok = self.env.user_token()
        self.assertTrue(tok.startswith("okd_"))
        _, obj, _ = self.env.admin_req("GET", "/api/tokens")
        self.assertEqual(len(obj["tokens"]), 1)
        self.assertNotIn("sha256", obj["tokens"][0])
        with open(os.path.join(self.env.service_dir, "service.json")) as fh:
            self.assertNotIn(tok, fh.read())
        self.assertIsNotNone(self.env.app.config.check_user_token(tok))
        st, _, _ = self.env.admin_req("DELETE", "/api/tokens/" + obj["tokens"][0]["id"])
        self.assertEqual(st, 200)
        self.assertIsNone(self.env.app.config.check_user_token(tok))


class ListenerTests(unittest.TestCase):
    def setUp(self):
        self.env = Env()
        self.env.login()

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

    def test_tls_required_off_loopback(self):
        st, obj = self.env.enable_listener(host="0.0.0.0")
        self.assertEqual((st, obj["error"]), (400, "tls_required"))
        st, obj = self.env.enable_listener(host="not-an-ip")
        self.assertEqual(st, 400)
        st, obj = self.env.enable_listener(port=self.env.port)
        self.assertEqual(st, 400)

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

    def test_invalid_certificate_keeps_old(self):
        st, obj = self.env.enable_listener()
        old_port = obj["status"]["port"]
        bad = os.path.join(self.env.root, "bad.pem")
        with open(bad, "w") as fh:
            fh.write("not a cert")
        st, obj = self.env.enable_listener(port=old_port, tls_cert=bad, tls_key=bad)
        self.assertEqual((st, obj["error"]), (400, "tls_invalid"))
        self.assertEqual(user_req(old_port, "GET", "/v1/health")[0], 200)
        self.assertEqual(self.saved()["tls_cert"], "")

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
        tok = self.env.user_token()

        def get(conn):
            conn.request("GET", "/v1/health", headers={"Authorization": f"Bearer {tok}"})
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

    @unittest.skipUnless(shutil.which("openssl"), "openssl not installed")
    def test_tls_listener(self):
        cert = os.path.join(self.env.root, "cert.pem")
        key = os.path.join(self.env.root, "key.pem")
        subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-keyout", key, "-out", cert,
                        "-days", "1", "-subj", "/CN=127.0.0.1", "-addext", "subjectAltName=IP:127.0.0.1"],
                       check=True, capture_output=True)
        st, obj = self.env.enable_listener(tls_cert=cert, tls_key=key)
        self.assertEqual(st, 200, obj)
        self.assertTrue(obj["status"]["tls"])
        port = obj["status"]["port"]
        ctx = ssl.create_default_context(cafile=cert)
        tok = self.env.user_token()
        st, data, _ = user_req(port, "POST", "/v1/dirs", {"name": "t", "replicas": 1}, token=tok, tls_ctx=ctx)
        self.assertEqual(st, 201, data)
        # Plain HTTP to a TLS port does not get served.
        with self.assertRaises((http.client.HTTPException, OSError)):
            user_req(port, "GET", "/v1/health")


class UserApiTests(unittest.TestCase):
    def setUp(self):
        self.env = Env()
        self.env.login()
        st, obj = self.env.enable_listener(max_upload_bytes=1 << 20)
        assert st == 200, obj
        self.port = obj["status"]["port"]
        self.tok = self.env.user_token()
        st, data, _ = user_req(self.port, "POST", "/v1/dirs", {"name": "docs", "replicas": 2}, token=self.tok)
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
        st, body, _ = user_req(self.port, "PUT", self.fpath("a/b%20c.bin"), data, token=self.tok)
        self.assertEqual(st, 201, body)
        res = jl(body)
        self.assertEqual(res["sha256"], hashlib.sha256(data).hexdigest())
        put_argv = [a for a in self.env.argv_log() if a[2] == "put"][0]
        self.assertEqual(put_argv[3:5], [self.dir, "a/b c.bin"])
        st, body, resp = user_req(self.port, "GET", self.fpath("a/b%20c.bin"), token=self.tok)
        self.assertEqual(st, 200)
        self.assertEqual(body, data)
        self.assertEqual(resp.getheader("X-Content-SHA256"), hashlib.sha256(data).hexdigest())
        st, body, _ = user_req(self.port, "GET", f"/v1/dirs/{self.dir}/files", token=self.tok)
        self.assertEqual(st, 200)
        self.assertEqual([f["path"] for f in jl(body)["files"]], ["a/b c.bin"])
        st, body, _ = user_req(self.port, "DELETE", self.fpath("a/b%20c.bin"), token=self.tok)
        self.assertEqual(st, 200)
        st, body, _ = user_req(self.port, "GET", self.fpath("a/b%20c.bin"), token=self.tok)
        self.assertEqual((st, jl(body)["error"]), (404, "not_found"))
        self.assertEqual(self.temp_files(), [])
        self.assertEqual((self.env.app.budget.active, self.env.app.budget.reserved), (0, 0))

    def test_idempotency(self):
        h = {"Idempotency-Key": "k-1"}
        st, b1, _ = user_req(self.port, "PUT", self.fpath("x"), b"one", token=self.tok, headers=h)
        self.assertEqual(st, 201)
        st, b2, _ = user_req(self.port, "PUT", self.fpath("x"), b"one", token=self.tok, headers=h)
        self.assertEqual(st, 200)
        self.assertTrue(jl(b2)["replayed"])
        self.assertEqual(jl(b1)["generation"], jl(b2)["generation"])
        st, b3, _ = user_req(self.port, "PUT", self.fpath("x"), b"two", token=self.tok, headers=h)
        self.assertEqual((st, jl(b3)["error"]), (409, "idempotency_conflict"))
        st, _, _ = user_req(self.port, "PUT", self.fpath("x"), b"two", token=self.tok, headers={"Idempotency-Key": "-bad"})
        self.assertEqual(st, 400)

    def test_auth_origin_host(self):
        st, _, resp = user_req(self.port, "GET", self.fpath("x"))
        self.assertEqual(st, 401)
        self.assertEqual(resp.getheader("WWW-Authenticate"), "Bearer")
        st, _, _ = user_req(self.port, "GET", self.fpath("x"), token="okd_wrong")
        self.assertEqual(st, 401)
        st, _, _ = user_req(self.port, "GET", self.fpath("x"), token=self.tok, headers={"Origin": "https://evil.example"})
        self.assertEqual(st, 403)
        st, _, _ = user_req(self.port, "GET", self.fpath("x"), token=self.tok, headers={"Host": "evil.example"})
        self.assertEqual(st, 421)

    def test_user_port_has_no_admin_routes(self):
        for path in ("/", "/api/status", "/api/login", "/static/app.js"):
            st, _, _ = user_req(self.port, "GET", path, token=self.tok)
            self.assertEqual(st, 404, path)
        st, _, _ = user_req(self.port, "POST", "/api/login", {"token": self.env.app.config.admin_token}, token=self.tok)
        self.assertEqual(st, 404)

    def test_path_validation(self):
        for bad in ("../etc/passwd", "a/%2e%2e/b", "a//b", "-rf", "a/%00b", "%2Fetc", "a%5Cb",
                    "x" * 256, "/".join(["abcdefgh"] * 120)):
            st, body, _ = user_req(self.port, "PUT", self.fpath(bad), b"x", token=self.tok)
            self.assertEqual(st, 400, (bad, body))
        st, _, _ = user_req(self.port, "GET", "/v1/dirs/..%2F/files/x", token=self.tok)
        self.assertEqual(st, 400)
        st, _, _ = user_req(self.port, "GET", f"/v1/dirs/{self.dir.upper()}/files/x", token=self.tok)
        self.assertEqual(st, 400)
        self.assertFalse([a for a in self.env.argv_log() if a[2] == "put"])

    def test_size_limits_and_framing(self):
        # Oversized declared length: answered with 413 before any body byte is read.
        s = socket.create_connection(("127.0.0.1", self.port), timeout=10)
        s.sendall((f"PUT {self.fpath('big')} HTTP/1.1\r\nHost: 127.0.0.1:{self.port}\r\n"
                   f"Authorization: Bearer {self.tok}\r\nContent-Length: {(1 << 20) + 1}\r\n\r\n").encode())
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
        conn.putheader("Authorization", f"Bearer {self.tok}")
        conn.putheader("Transfer-Encoding", "chunked")
        conn.endheaders()
        conn.send(b"3\r\nabc\r\n0\r\n\r\n")
        resp = conn.getresponse()
        self.assertEqual(resp.status, 411)
        conn.close()
        self.assertFalse([a for a in self.env.argv_log() if a[2] == "put"])

    def raw_expect(self, path, length, token=None, send_body=None):
        s = socket.create_connection(("127.0.0.1", self.port), timeout=10)
        hdr = (f"PUT {path} HTTP/1.1\r\nHost: 127.0.0.1:{self.port}\r\n"
               f"Content-Length: {length}\r\nExpect: 100-continue\r\n")
        if token:
            hdr += f"Authorization: Bearer {token}\r\n"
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
        first, _ = self.raw_expect(self.fpath("e"), 5)
        self.assertTrue(first.startswith(b"HTTP/1.1 401"), first)
        first, _ = self.raw_expect(self.fpath("e"), 10 << 20, token=self.tok)
        self.assertTrue(first.startswith(b"HTTP/1.1 413"), first)
        self.env.faults(preflight="replica_unavailable")
        first, _ = self.raw_expect(self.fpath("e"), 5, token=self.tok)
        self.assertTrue(first.startswith(b"HTTP/1.1 503"), first)
        self.assertIn(b"Retry-After: 30", first)
        self.assertIn(b"replica_unavailable", first)
        self.env.faults()
        pre = sum(1 for a in self.env.argv_log() if a[2] == "preflight")
        first, rest = self.raw_expect(self.fpath("e"), 5, token=self.tok, send_body=b"hello")
        self.assertTrue(first.startswith(b"HTTP/1.1 100"), first)
        self.assertIn(b"201 Created", first + rest)
        self.assertEqual(sum(1 for a in self.env.argv_log() if a[2] == "preflight"), pre + 1)
        first, _ = self.raw_expect(f"/v1/dirs/{'0' * 32}/files/e", 5, token=self.tok)
        self.assertTrue(first.startswith(b"HTTP/1.1 404"), first)

    def test_preflight_without_expect(self):
        self.env.faults(preflight="replica_unavailable")
        st, body, resp = user_req(self.port, "PUT", self.fpath("p"), b"data", token=self.tok)
        self.assertEqual(st, 503)
        self.assertFalse([a for a in self.env.argv_log() if a[2] == "put"])

    def test_unavailable_maps_to_503(self):
        self.env.faults(put="replica_unavailable")
        st, body, resp = user_req(self.port, "PUT", self.fpath("p"), b"data", token=self.tok)
        self.assertEqual((st, jl(body)["error"]), (503, "replica_unavailable"))
        self.assertEqual(resp.getheader("Retry-After"), "30")
        self.env.faults(put="read_only")
        st, body, resp = user_req(self.port, "PUT", self.fpath("p"), b"data", token=self.tok)
        self.assertEqual(st, 503)
        self.assertIsNone(resp.getheader("Retry-After"))
        self.env.faults(get="in_doubt")
        st, body, _ = user_req(self.port, "GET", self.fpath("p"), token=self.tok)
        self.assertEqual(st, 503)
        self.assertEqual(self.temp_files(), [])

    def test_verified_read(self):
        user_req(self.port, "PUT", self.fpath("v"), b"precious bytes", token=self.tok)
        self.env.faults(get_corrupt=True)
        st, body, resp = user_req(self.port, "GET", self.fpath("v"), token=self.tok)
        self.assertEqual(st, 500)
        self.assertEqual(jl(body)["error"], "verification_failed")
        self.assertNotIn(b"recious", body)
        self.env.faults(get_no_sha=True)
        st, body, _ = user_req(self.port, "GET", self.fpath("v"), token=self.tok)
        self.assertEqual((st, jl(body)["error"]), (500, "verification_failed"))
        self.assertEqual(self.temp_files(), [])

    def test_put_verification(self):
        self.env.faults(put_wrong_sha=True)
        st, body, _ = user_req(self.port, "PUT", self.fpath("w"), b"abc", token=self.tok)
        self.assertEqual((st, jl(body)["error"]), (500, "verification_failed"))
        self.env.faults()
        st, body, _ = user_req(self.port, "PUT", self.fpath("w"), b"abc", token=self.tok,
                               headers={"X-Content-SHA256": "0" * 64})
        self.assertEqual((st, jl(body)["error"]), (400, "digest_mismatch"))

    def test_disconnect_mid_upload_cleans_up(self):
        s = socket.create_connection(("127.0.0.1", self.port), timeout=10)
        s.sendall((f"PUT {self.fpath('d')} HTTP/1.1\r\nHost: 127.0.0.1:{self.port}\r\n"
                   f"Authorization: Bearer {self.tok}\r\nContent-Length: 100000\r\n\r\n").encode() + b"x" * 1000)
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
        st, body, resp = user_req(self.port, "PUT", self.fpath("b"), b"x", token=self.tok)
        self.assertEqual((st, jl(body)["error"]), (503, "busy"))
        self.env.app.budget.max_transfers = 8
        self.env.app.budget.max_temp_bytes = 10
        st, body, _ = user_req(self.port, "PUT", self.fpath("b"), b"x" * 11, token=self.tok)
        self.assertEqual(st, 503)
        self.env.app.budget.max_temp_bytes = 1 << 30
        self.env.app.budget.disk_reserve = 1 << 62
        st, body, _ = user_req(self.port, "PUT", self.fpath("b"), b"x", token=self.tok)
        self.assertEqual(st, 507)

    def test_download_budget_and_staging_limit(self):
        user_req(self.port, "PUT", self.fpath("f"), b"y" * 5000, token=self.tok)
        budget = self.env.app.budget
        # One download reserves max_upload_bytes (1 MiB); budget fits exactly one.
        budget.max_temp_bytes = (1 << 20) + 10
        self.env.faults(sleep=1, sleep_cmd="get")
        import threading
        results = {}
        t = threading.Thread(target=lambda: results.setdefault("a", user_req(self.port, "GET", self.fpath("f"), token=self.tok)))
        t.start()
        deadline = time.time() + 5
        while budget.active == 0 and time.time() < deadline:
            time.sleep(0.01)
        st, body, _ = user_req(self.port, "GET", self.fpath("f"), token=self.tok)
        self.assertEqual((st, jl(body)["error"]), (503, "busy"))
        st, body, _ = user_req(self.port, "PUT", self.fpath("g"), b"z" * 100, token=self.tok)
        self.assertEqual(st, 503)
        t.join()
        self.assertEqual(results["a"][0], 200)
        self.assertEqual(results["a"][1], b"y" * 5000)
        budget.max_temp_bytes = 1 << 30
        # Staged output larger than the per-file cap: CLI killed, 507, nothing left behind.
        self.env.faults()
        st, obj = self.env.enable_listener(port=self.port, max_upload_bytes=1000)
        self.assertEqual(st, 200, obj)
        st, body, _ = user_req(self.port, "GET", self.fpath("f"), token=self.tok)
        self.assertEqual((st, jl(body)["error"]), (507, "staging_limit"))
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
        base = f"Host: 127.0.0.1:{self.port}\r\nAuthorization: Bearer {self.tok}\r\n"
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
            st, data, _ = user_req(self.port, "POST", "/v1/dirs", body, token=self.tok)
            self.assertEqual(st, 400, body)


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
        import okdisk_service.cli as climod
        stage = os.path.join(self.root, "stage")
        os.makedirs(stage)
        # The writer process itself overruns (like the C core writing OUTPUTFILE.tmp).
        cli = self.script(f'exec head -c 300000 /dev/zero > "{stage}/out.tmp"')
        with self.assertRaises(CliError) as cm:
            cli.run("get", watch_dir=stage, watch_limit=1000)
        self.assertEqual(cm.exception.code, "staging_limit")
        if climod.PRLIMIT:
            self.assertLessEqual(os.path.getsize(os.path.join(stage, "out.tmp")), 1000)
        os.unlink(os.path.join(stage, "out.tmp"))
        ok = self.script(f'head -c 300000 /dev/zero > "{stage}/out.tmp"; echo \'{{"ok":true}}\'')
        self.assertEqual(ok.run("get", watch_dir=stage, watch_limit=1 << 20), {"ok": True})

    def test_download_refused_without_prlimit(self):
        import okdisk_service.cli as climod
        stage = os.path.join(self.root, "stage")
        os.makedirs(stage)
        marker = os.path.join(self.root, "invoked")
        cli = self.script(f'touch "{marker}"; head -c 5000 /dev/zero > "{stage}/out.tmp"; echo \'{{"ok":true}}\'')
        old = climod.PRLIMIT
        climod.PRLIMIT = None
        try:
            with self.assertRaises(CliError) as cm:
                cli.run("get", watch_dir=stage, watch_limit=1 << 20)
            self.assertEqual((cm.exception.code, cm.exception.http_status), ("staging_unenforceable", 503))
            self.assertFalse(os.path.exists(marker))
            self.assertEqual(os.listdir(stage), [])
            self.assertEqual(cli.run("status"), {"ok": True})  # non-download commands unaffected
        finally:
            climod.PRLIMIT = old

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
                                 "--admin-port", str(port)],
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        try:
            line = proc.stdout.readline()
            self.assertIn(f"http://127.0.0.1:{port}/", line)
            conn = http.client.HTTPConnection("127.0.0.1", port, timeout=5)
            conn.request("GET", "/")
            self.assertEqual(conn.getresponse().status, 200)
            conn.close()
            self.assertTrue(os.path.isfile(os.path.join(root, "state.service", "admin.token")))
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
            env.login()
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
            tok = env.user_token()
            st, data, _ = user_req(port, "POST", "/v1/dirs", {"name": "it", "replicas": 2}, token=tok)
            self.assertEqual(st, 201, data)
            d = jl(data)["id"]
            payload = os.urandom(200_000)
            st, data, _ = user_req(port, "PUT", f"/v1/dirs/{d}/files/sub/f.bin", payload, token=tok,
                                   headers={"Idempotency-Key": "it-1"})
            self.assertEqual(st, 201, data)
            st, data, _ = user_req(port, "PUT", f"/v1/dirs/{d}/files/sub/f.bin", payload, token=tok,
                                   headers={"Idempotency-Key": "it-1"})
            self.assertEqual(st, 200, data)
            st, data, _ = user_req(port, "GET", f"/v1/dirs/{d}/files/sub/f.bin", token=tok)
            self.assertEqual((st, data), (200, payload))
            st, data, _ = user_req(port, "GET", f"/v1/dirs/{d}/files", token=tok)
            self.assertEqual(st, 200, data)
            self.assertIn("sub/f.bin", [f["path"] for f in jl(data)["files"]])
            # Download staging cap enforced against the real core's writer.
            st, obj = env.enable_listener(port=port, max_upload_bytes=1000)
            self.assertEqual(st, 200, obj)
            st, data, _ = user_req(port, "GET", f"/v1/dirs/{d}/files/sub/f.bin", token=tok)
            self.assertEqual((st, jl(data)["error"]), (507, "staging_limit"))
            self.assertEqual(os.listdir(env.app.download_dir), [])
            st, obj = env.enable_listener(port=port, max_upload_bytes=1 << 20)
            self.assertEqual(st, 200, obj)
            st, data, _ = user_req(port, "DELETE", f"/v1/dirs/{d}/files/sub/f.bin", token=tok)
            self.assertEqual(st, 200, data)
            st, data, _ = user_req(port, "GET", f"/v1/dirs/{d}/files/sub/f.bin", token=tok)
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


@unittest.skipUnless(os.environ.get("OKDISK_CLI"), "set OKDISK_CLI=build/okdiskctl for the real-core uncertainty tests")
class RealCoreUncertaintyTest(unittest.TestCase):
    """How the real core's read uncertainty reaches HTTP clients (CATALOG-FIX.md "get"/"list").

    latest_unknown is about *currency*, not integrity: the bytes of a 200 are always hash-verified
    (X-Content-SHA256 matches the body), but with X-OKDisk-Latest-Unknown: 1 the server could not
    prove they are the newest acknowledged version. A catalog that is provably behind is never
    served (409 conflict), and an absence that cannot be proven is 503, never 404."""

    def setUp(self):
        self.env = Env(cli_path=os.path.abspath(os.environ["OKDISK_CLI"]))
        self.addCleanup(shutil.rmtree, self.env.root, True)
        self.addCleanup(self.env.close)
        self.env.login()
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
        self.tok = self.env.user_token()
        st, data, _ = self.req("POST", "/v1/dirs", {"name": "unc", "replicas": 2})
        self.assertEqual(st, 201, data)
        self.d = jl(data)["id"]
        self.payload = {"a.bin": os.urandom(50_000), "b.txt": b"second file"}
        for k, v in self.payload.items():
            st, data, _ = self.req("PUT", f"/v1/dirs/{self.d}/files/{k}", v, headers={"Idempotency-Key": k})
            self.assertEqual(st, 201, data)

    def req(self, method, path, body=None, headers=None):
        return user_req(self.port, method, path, body, token=self.tok, headers=headers)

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
            st, data, resp = self.req("GET", f"/v1/dirs/{self.d}/files/{k}")
            self.assertEqual((st, jl(data)["error"]), (409, "conflict"), data)
            self.assertNotIn(b"second file", data)
        st, data, _ = self.req("GET", f"/v1/dirs/{self.d}/files")
        self.assertEqual((st, jl(data)["error"]), (409, "conflict"), data)


if __name__ == "__main__":
    unittest.main(verbosity=1)

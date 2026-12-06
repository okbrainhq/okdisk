#!/usr/bin/env python3
"""okdiskd lifetime: start-up and shutdown races (linux/testing/JOURNAL-FIX.md, part 2).

Real daemon (linux/service/okdiskd.py) + real C core (`OKDISK_CLI`, default build/okdiskctl). Slow CLI
calls are produced by a generated wrapper script that sleeps before exec'ing the real binary.
Everything runs in fresh mkdtemp dirs below the system temp dir; only loopback listeners are used;
only processes started here are signalled.

Run:  OKDISK_CLI=build/okdiskctl python3 -I linux/tests/daemon_lifetime_test.py -v
      DLIFE_ROUNDS=40 ...   (more SIGTERM-under-load rounds; default 12)
"""

import hashlib
import http.client
import json
import os
import random
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(HERE))
sys.path.insert(0, os.path.join(ROOT, "linux", "service"))
CLI = os.path.abspath(os.environ.get("OKDISK_CLI", os.path.join(ROOT, "build", "okdiskctl")))
DAEMON = os.path.join(ROOT, "linux", "service", "okdiskd.py")
TMP = os.path.realpath(tempfile.gettempdir())
ROUNDS = int(os.environ.get("DLIFE_ROUNDS", "12"))
SEED = os.environ.get("DLIFE_SEED", "20261206")


def setUpModule():
    if not os.access(CLI, os.X_OK):
        raise unittest.SkipTest("okdiskctl not built: make -f linux/core.mk core")


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def connectable(port):
    try:
        socket.create_connection(("127.0.0.1", port), 0.2).close()
        return True
    except OSError:
        return False


def wait_for(fn, timeout=20.0, what="condition"):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        v = fn()
        if v:
            return v
        time.sleep(0.01)
    raise AssertionError("timed out waiting for " + what)


def procs_using(state):
    """pids of processes (other than us) whose argv mentions this STATE dir: okdiskctl children."""
    needle = state.encode()
    out = []
    for name in os.listdir("/proc"):
        if not name.isdigit() or int(name) == os.getpid():
            continue
        try:
            with open("/proc/%s/cmdline" % name, "rb") as f:
                argv = f.read().split(b"\0")
        except OSError:
            continue
        if needle in argv and not any(a.endswith(b"okdiskd.py") for a in argv):
            out.append(int(name))
    return out


def sigcgt_has(pid, sig):
    try:
        with open("/proc/%d/status" % pid) as f:
            for line in f:
                if line.startswith("SigCgt:"):
                    return bool(int(line.split()[1], 16) & (1 << (sig - 1)))
    except OSError:
        pass
    return False


class Lab:
    def __init__(self, sleeps=None):
        self.root = os.path.realpath(tempfile.mkdtemp(prefix="okdisk-dlife-"))
        assert self.root.startswith(TMP + os.sep), self.root
        self.state = os.path.join(self.root, "state")
        self.svc = os.path.join(self.root, "service")
        os.mkdir(os.path.join(self.root, "A"))
        self.cli(["register", os.path.join(self.root, "A")])
        self.dir = self.cli(["mkdir", "docs", "1"])["id"]
        self.wrapper = os.path.join(self.root, "okdiskctl-slow")
        self.set_sleeps(sleeps or {})
        self.admin_port, self.user_port = free_port(), free_port()
        self.proc = None
        self.token = None
        self.admin_h = None

    def set_sleeps(self, sleeps):
        """sleeps: {command: seconds} applied by the wrapper before exec'ing the real CLI."""
        lines = ["#!/bin/sh", "# test-only: delay selected okdiskctl commands"]
        for cmd, secs in sleeps.items():
            lines.append('if [ "$3" = %s ]; then sleep %s; fi' % (cmd, secs))
        lines.append("exec '%s' \"$@\"" % CLI)
        with open(self.wrapper + ".tmp", "w") as f:
            f.write("\n".join(lines) + "\n")
        os.chmod(self.wrapper + ".tmp", 0o700)
        os.rename(self.wrapper + ".tmp", self.wrapper)

    def cli(self, args):
        p = subprocess.run([CLI, "--state", self.state, *args], capture_output=True, text=True, timeout=60)
        doc = json.loads(p.stdout)
        assert p.returncode == 0, doc
        return doc

    def file_sha(self, path):
        out = os.path.join(self.root, "out-get")
        p = subprocess.run([CLI, "--state", self.state, "get", self.dir, path, out], capture_output=True, text=True)
        if p.returncode != 0:
            return None
        with open(out, "rb") as f:
            data = f.read()
        os.unlink(out)
        return hashlib.sha256(data).hexdigest()

    # ---- daemon ----
    def spawn(self, *extra):
        self.log = os.path.join(self.root, "daemon.log")
        logf = open(self.log, "ab")
        self.proc = subprocess.Popen([sys.executable, "-I", DAEMON, "--state", self.state, "--cli", self.wrapper,
                                      "--service-dir", self.svc, "--admin-port", str(self.admin_port),
                                      "--disk-reserve", "0", "--log-level", "INFO", *extra],
                                     stdout=logf, stderr=logf, stdin=subprocess.DEVNULL, start_new_session=True)
        logf.close()
        return self.proc

    def start(self, *extra, tls=None):
        self.spawn(*extra)
        wait_for(lambda: self.proc.poll() is not None or connectable(self.admin_port), what="admin port")
        assert self.proc.poll() is None, self.read_log()
        self.login()
        if self.token is None:
            cfg = {"enabled": True, "host": "127.0.0.1", "port": self.user_port, "max_upload_bytes": 1 << 20}
            if tls:
                cfg.update(tls_cert=tls[0], tls_key=tls[1])
            st, obj, _ = self.admin("PUT", "/api/listener", cfg)
            assert st == 200, obj
            st, obj, _ = self.admin("POST", "/api/tokens", {"name": "t"})
            assert st == 201, obj
            self.token = obj["token"]
        wait_for(lambda: connectable(self.user_port), what="user port")

    def login(self):
        with open(os.path.join(self.svc, "admin.token")) as f:
            tok = f.read().strip()
        st, obj, hdr = self.req(self.admin_port, "POST", "/api/login", json.dumps({"token": tok}).encode(),
                                {"Content-Type": "application/json"})
        assert st == 200, obj
        self.admin_h = {"Cookie": hdr["set-cookie"].split(";")[0], "X-CSRF-Token": obj["csrf"],
                        "Content-Type": "application/json"}

    @staticmethod
    def req(port, method, path, body=None, headers=None, timeout=60):
        conn = http.client.HTTPConnection("127.0.0.1", port, timeout=timeout)
        try:
            conn.request(method, path, body=body, headers=headers or {})
            r = conn.getresponse()
            raw = r.read()
            try:
                obj = json.loads(raw)
            except ValueError:
                obj = raw
            return r.status, obj, {k.lower(): v for k, v in r.getheaders()}
        finally:
            conn.close()

    def admin(self, method, path, body=None):
        return self.req(self.admin_port, method, path, json.dumps(body).encode() if body is not None else None,
                        self.admin_h)

    def user(self, method, path, body=None, headers=None, timeout=60):
        h = {"Authorization": "Bearer " + self.token}
        h.update(headers or {})
        return self.req(self.user_port, method, path, body, h, timeout)

    def fpath(self, p):
        return "/v1/dirs/%s/files/%s" % (self.dir, p)

    def terminate(self, sig=signal.SIGTERM, timeout=20.0):
        """Send sig; return (rc, seconds). rc is 'HANG' if the daemon did not exit in time."""
        t0 = time.monotonic()
        self.proc.send_signal(sig)
        try:
            rc = self.proc.wait(timeout=timeout)
        except subprocess.TimeoutExpired:
            rc = "HANG"
            os.killpg(self.proc.pid, signal.SIGKILL)
            self.proc.wait()
        return rc, time.monotonic() - t0

    def read_log(self):
        try:
            with open(self.log, errors="replace") as f:
                return f.read()
        except OSError:
            return ""

    def cleanup(self):
        if self.proc and self.proc.poll() is None:
            os.killpg(self.proc.pid, signal.SIGKILL)
            self.proc.wait()
        for pid in procs_using(self.state):
            try:
                os.kill(pid, signal.SIGKILL)
            except OSError:
                pass
        shutil.rmtree(self.root, ignore_errors=True)


class LifetimeBase(unittest.TestCase):
    def lab(self, sleeps=None):
        lab = Lab(sleeps)
        self.addCleanup(lab.cleanup)
        return lab

    def assert_clean_exit(self, lab, rc, secs, limit):
        self.assertEqual(rc, 0, "rc=%s after %.2fs\n%s" % (rc, secs, lab.read_log()[-2000:]))
        self.assertLess(secs, limit, lab.read_log()[-2000:])
        self.assertFalse(connectable(lab.admin_port), "admin port still open")
        if lab.token:
            self.assertFalse(connectable(lab.user_port), "user port still open")
        self.assertEqual(procs_using(lab.state), [], "okdiskctl children left behind")


class StartupSignalTest(LifetimeBase):
    def test_signal_at_any_point_of_startup_is_an_orderly_exit(self):
        lab = self.lab()
        lab.start()  # persist a listener config, so start-up also binds the user listener
        rc, secs = lab.terminate()
        self.assert_clean_exit(lab, rc, secs, 5)
        for sig in (signal.SIGTERM, signal.SIGINT):
            for offset in (0, 0.001, 0.003, 0.006, 0.01, 0.02, 0.04, 0.07, 0.1, 0.15, 0.25, 0.4):
                with self.subTest(sig=sig.name, offset=offset):
                    p = lab.spawn()
                    # From the moment okdiskd.py has its handler installed (before its imports)
                    wait_for(lambda: p.poll() is not None or sigcgt_has(p.pid, signal.SIGTERM), timeout=10,
                             what="handler installed")
                    time.sleep(offset)
                    rc, secs = lab.terminate(sig)
                    # Exit 0 and everything released: the next iteration reuses the same service dir
                    # (its flock) and ports, which proves nothing was left bound or locked.
                    self.assert_clean_exit(lab, rc, secs, 5)
        self.assertNotIn("Traceback", lab.read_log())


class DrainTest(LifetimeBase):
    def test_inflight_put_is_answered_before_exit(self):
        lab = self.lab({"put": 1.5})
        lab.start()
        res = {}
        th = threading.Thread(target=lambda: res.update(r=lab.user("PUT", lab.fpath("a"), b"hello",
                                                                    {"Idempotency-Key": "k1"})))
        th.start()
        wait_for(lambda: procs_using(lab.state), what="CLI child running")
        rc, secs = lab.terminate()
        th.join(10)
        self.assertEqual(res["r"][0], 201, res)
        self.assert_clean_exit(lab, rc, secs, 10)
        self.assertEqual(lab.file_sha("a"), hashlib.sha256(b"hello").hexdigest())

    def test_new_requests_refused_while_draining(self):
        lab = self.lab({"put": 2})
        lab.start()
        keep = http.client.HTTPConnection("127.0.0.1", lab.user_port, timeout=20)
        keep.request("GET", "/v1/health")
        self.assertEqual(keep.getresponse().read(), b'{"ok": true}')
        res = {}
        th = threading.Thread(target=lambda: res.update(r=lab.user("PUT", lab.fpath("b"), b"bee")))
        th.start()
        wait_for(lambda: procs_using(lab.state), what="CLI child running")
        lab.proc.send_signal(signal.SIGTERM)
        t0 = time.monotonic()
        wait_for(lambda: not connectable(lab.user_port), timeout=5, what="listener closed")
        keep.request("GET", lab.fpath("b"), headers={"Authorization": "Bearer " + lab.token})
        r = keep.getresponse()
        body = json.loads(r.read())
        self.assertEqual((r.status, body["error"]), (503, "shutting_down"))
        self.assertEqual(r.getheader("Connection"), "close")
        self.assertIsNotNone(r.getheader("Retry-After"))
        keep.close()
        with self.assertRaises(ConnectionRefusedError):
            socket.create_connection(("127.0.0.1", lab.admin_port), 1).close()
        rc = lab.proc.wait(timeout=20)
        th.join(10)
        self.assertEqual(res["r"][0], 201, res)
        self.assert_clean_exit(lab, rc, time.monotonic() - t0, 10)

    def test_slow_upload_body_is_cut_off(self):
        lab = self.lab()
        lab.start()
        s = socket.create_connection(("127.0.0.1", lab.user_port), timeout=20)
        s.sendall(("PUT %s HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer %s\r\nContent-Length: 100000\r\n\r\n"
                   % (lab.fpath("slow"), lab.token)).encode() + b"x" * 1000)
        time.sleep(0.3)
        rc, secs = lab.terminate()
        resp = s.recv(65536).decode()
        s.close()
        self.assertTrue(resp.startswith("HTTP/1.1 503"), resp)
        self.assertIn("shutting_down", resp)
        self.assert_clean_exit(lab, rc, secs, 3)
        self.assertIsNone(lab.file_sha("slow"))

    @unittest.skipUnless(shutil.which("openssl"), "openssl not installed")
    def test_slow_upload_body_is_cut_off_over_tls(self):
        import ssl
        lab = self.lab()
        cert, key = os.path.join(lab.root, "c.pem"), os.path.join(lab.root, "k.pem")
        subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-keyout", key, "-out", cert,
                        "-days", "1", "-subj", "/CN=127.0.0.1"], check=True, capture_output=True)
        lab.start(tls=(cert, key))
        ctx = ssl.create_default_context(cafile=cert)
        ctx.check_hostname = False
        raw = socket.create_connection(("127.0.0.1", lab.user_port), timeout=20)
        s = ctx.wrap_socket(raw)
        s.sendall(("PUT %s HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer %s\r\nContent-Length: 100000\r\n\r\n"
                   % (lab.fpath("slow"), lab.token)).encode() + b"x" * 1000)
        time.sleep(0.3)
        rc, secs = lab.terminate()
        # A TLS session cannot carry a 503 after its read side was cut: the upload is dropped
        # (never applied) and the client sees the connection end, never plaintext.
        try:
            resp = s.recv(65536)
        except (ssl.SSLError, OSError):
            resp = b""
        s.close()
        self.assertEqual(resp, b"")
        self.assert_clean_exit(lab, rc, secs, 3)
        self.assertIsNone(lab.file_sha("slow"))

    def test_running_job_is_waited_for(self):
        lab = self.lab({"check": 1.5})
        lab.start()
        st, job, _ = lab.admin("POST", "/api/check", {})
        self.assertEqual(st, 202, job)
        wait_for(lambda: procs_using(lab.state), what="job CLI running")
        rc, secs = lab.terminate()
        self.assert_clean_exit(lab, rc, secs, 10)
        self.assertGreater(secs, 0.5)  # it really waited for the job

    def test_idle_keepalive_does_not_delay_exit(self):
        lab = self.lab()
        lab.start()
        keep = http.client.HTTPConnection("127.0.0.1", lab.user_port, timeout=20)
        keep.request("GET", "/v1/health")
        keep.getresponse().read()
        rc, secs = lab.terminate()
        keep.close()
        self.assert_clean_exit(lab, rc, secs, 1.5)

    def test_grace_expiry_is_bounded(self):
        lab = self.lab({"put": 3})
        lab.start("--shutdown-grace", "0.5")
        res = {}

        def client():
            try:
                res["r"] = lab.user("PUT", lab.fpath("late"), b"late", {"Idempotency-Key": "kl"})
            except Exception as exc:  # noqa: BLE001 - connection dropped by the abandoned request
                res["exc"] = repr(exc)
        th = threading.Thread(target=client)
        th.start()
        wait_for(lambda: procs_using(lab.state), what="CLI child running")
        rc, secs = lab.terminate()
        th.join(10)
        self.assertEqual(rc, 1, lab.read_log()[-1500:])
        self.assertLess(secs, 2.5)
        self.assertIn("abandoning 1 in-flight request", lab.read_log())
        self.assertIn("exc", res)  # the acknowledgement is lost ...
        wait_for(lambda: not procs_using(lab.state), timeout=15, what="orphaned CLI to finish")
        # ... but the orphaned CLI completed the write (crash-safe core); a same-key retry replays it
        self.assertEqual(lab.file_sha("late"), hashlib.sha256(b"late").hexdigest())

    def test_second_signal_skips_the_drain(self):
        lab = self.lab({"put": 4})
        lab.start()
        th = threading.Thread(target=lambda: self._swallow(lambda: lab.user("PUT", lab.fpath("x"), b"x")))
        th.start()
        wait_for(lambda: procs_using(lab.state), what="CLI child running")
        t0 = time.monotonic()
        lab.proc.send_signal(signal.SIGTERM)
        time.sleep(0.3)
        rc, _ = lab.terminate(signal.SIGINT, timeout=5)
        self.assertEqual(rc, 1)
        self.assertLess(time.monotonic() - t0, 2.0)
        th.join(10)
        wait_for(lambda: not procs_using(lab.state), timeout=15, what="orphaned CLI to finish")

    def test_two_quick_signals_skip_the_drain(self):
        lab = self.lab({"put": 4})
        lab.start()
        th = threading.Thread(target=lambda: self._swallow(lambda: lab.user("PUT", lab.fpath("y"), b"y")))
        th.start()
        wait_for(lambda: procs_using(lab.state), what="CLI child running")
        t0 = time.monotonic()
        lab.proc.send_signal(signal.SIGTERM)
        # Both land within one 0.2 s poll, i.e. before drain() starts. (A gap is needed: two
        # identical signals still pending at the same moment are merged by the kernel into one.)
        time.sleep(0.05)
        rc, _ = lab.terminate(signal.SIGTERM, timeout=5)
        self.assertEqual(rc, 1)
        self.assertLess(time.monotonic() - t0, 2.0)
        th.join(10)
        wait_for(lambda: not procs_using(lab.state), timeout=15, what="orphaned CLI to finish")

    def test_requests_on_a_retired_listener_are_awaited(self):
        for change in ("rebind", "disable"):
            with self.subTest(change=change):
                lab = self.lab({"put": 2})
                lab.start()
                res = {}
                th = threading.Thread(target=lambda: res.update(r=lab.user("PUT", lab.fpath("r"), b"retired",
                                                                            {"Idempotency-Key": "kr"})))
                th.start()
                wait_for(lambda: procs_using(lab.state), what="CLI child running")
                cfg = {"enabled": change == "rebind", "host": "127.0.0.1", "port": free_port(),
                       "max_upload_bytes": 1 << 20}
                st, obj, _ = lab.admin("PUT", "/api/listener", cfg)
                self.assertEqual(st, 200, obj)
                self.assertFalse(connectable(lab.user_port))  # the old listener is retired
                rc, secs = lab.terminate()
                th.join(10)
                self.assertEqual(res["r"][0], 201, res)  # answered on the retired listener
                self.assertEqual(rc, 0, lab.read_log()[-1500:])
                self.assertEqual(procs_using(lab.state), [])
                self.assertEqual(lab.file_sha("r"), hashlib.sha256(b"retired").hexdigest())

    @unittest.skipUnless(shutil.which("openssl"), "openssl not installed")
    def test_inflight_put_over_tls_is_answered(self):
        import ssl
        lab = self.lab({"put": 1.5})
        cert, key = os.path.join(lab.root, "c.pem"), os.path.join(lab.root, "k.pem")
        subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-keyout", key, "-out", cert,
                        "-days", "1", "-subj", "/CN=127.0.0.1"], check=True, capture_output=True)
        lab.start(tls=(cert, key))
        ctx = ssl.create_default_context(cafile=cert)
        ctx.check_hostname = False
        res = {}

        def client():
            conn = http.client.HTTPSConnection("127.0.0.1", lab.user_port, timeout=30, context=ctx)
            conn.request("PUT", lab.fpath("t"), body=b"tls body", headers={"Authorization": "Bearer " + lab.token})
            r = conn.getresponse()
            res["r"] = (r.status, r.read())
            conn.close()
        th = threading.Thread(target=client)
        th.start()
        wait_for(lambda: procs_using(lab.state), what="CLI child running")
        rc, secs = lab.terminate()
        th.join(10)
        self.assertEqual(res["r"][0], 201, res)
        self.assert_clean_exit(lab, rc, secs, 10)

    @staticmethod
    def _swallow(fn):
        try:
            fn()
        except Exception:  # noqa: BLE001
            pass


class SigtermUnderLoadTest(LifetimeBase):
    """Regression for the shutdown hang: before the fix, SIGTERM under concurrent load left the main
    thread blocked in stop.wait() (threading.Event without timeout) in 2 of 15 rounds."""

    def test_sigterm_under_load(self):
        rng = random.Random(SEED)
        lab = self.lab()
        lab.start()
        history = {}  # path -> list of (content_sha, outcome) in issue order (one writer per path)
        stats = {"ok": 0, "refused": 0, "uncertain": 0}
        for rnd in range(ROUNDS):
            with self.subTest(round=rnd):
                if rnd:
                    lab.start()
                stop = threading.Event()

                def worker(i):
                    n = 0
                    path = "w%d" % i
                    while not stop.is_set():
                        n += 1
                        kind = n % 4
                        try:
                            if kind == 0:
                                lab.admin("GET", "/api/status")
                            elif kind == 1:
                                lab.user("GET", "/v1/dirs/%s/files" % lab.dir, timeout=20)
                            else:
                                data = ("%d/%d/%d" % (rnd, i, n)).encode() * (1 + n % 50)
                                h = hashlib.sha256(data).hexdigest()
                                try:
                                    st, _, _ = lab.user("PUT", lab.fpath(path), data, timeout=20)
                                except ConnectionRefusedError:
                                    outcome = "refused"  # never sent
                                except (OSError, http.client.HTTPException):
                                    outcome = "uncertain"
                                else:
                                    outcome = "ok" if st in (200, 201) else "refused"
                                history.setdefault(path, []).append((h, outcome))
                                stats[outcome] += 1
                        except (OSError, http.client.HTTPException):
                            pass
                ths = [threading.Thread(target=worker, args=(i,), daemon=True) for i in range(10)]
                for t in ths:
                    t.start()
                time.sleep(rng.uniform(0.05, 0.8))
                rc, secs = lab.terminate(timeout=20)
                stop.set()
                for t in ths:
                    t.join(30)
                self.assert_clean_exit(lab, rc, secs, 10)
                self.assertNotIn("abandoning", lab.read_log())
        # every acknowledged write is the final state unless a later write's outcome is uncertain
        for path, ops in history.items():
            acked = [i for i, (_, o) in enumerate(ops) if o == "ok"]
            final = lab.file_sha(path)
            allowed = set()
            last = acked[-1] if acked else -1
            if last >= 0:
                allowed.add(ops[last][0])
            else:
                allowed.add(None)
            allowed.update(h for h, o in ops[last + 1:] if o == "uncertain")
            self.assertIn(final, allowed, "%s: final %s, history %s" % (path, final, ops[-5:]))
        self.assertGreater(stats["ok"], 0)
        sys.stderr.write("\n[sigterm_under_load] %d rounds, puts %s\n" % (ROUNDS, stats))


class InProcessLifetimeTest(unittest.TestCase):
    """Service-object pieces of the drain, against the fake CLI."""

    def test_listener_and_jobs_stay_closed_during_shutdown(self):
        from okdisk_service.app import Service
        from okdisk_service.cli import Cli
        from okdisk_service.jobs import BusyError
        from okdisk_service.listener import ListenerError
        root = tempfile.mkdtemp(prefix="okdisk-dlife-unit-")
        try:
            app = Service(cli=Cli(os.path.join(HERE, "service_fake_okdiskctl.py"), os.path.join(root, "state")),
                          service_dir=os.path.join(root, "svc"), admin_port=1, disk_reserve=0)
            port = free_port()
            app.listener.apply({"enabled": True, "host": "127.0.0.1", "port": port})
            self.assertTrue(connectable(port))
            servers = app.listener.drain()
            self.assertEqual(len(servers), 1)
            self.assertTrue(servers[0].draining)
            self.assertFalse(connectable(port))
            with self.assertRaises(ListenerError) as cm:
                app.listener.apply({"enabled": True, "host": "127.0.0.1", "port": free_port()})
            self.assertEqual(cm.exception.code, "shutting_down")
            app.listener.start_from_config()
            self.assertFalse(app.listener.status()["running"] and connectable(port))
            app.jobs.close()
            with self.assertRaises(BusyError):
                app.jobs.submit("check", {}, lambda: None)
            app.close()
        finally:
            shutil.rmtree(root, ignore_errors=True)


class UploadCutAtomicityTest(unittest.TestCase):
    """A drain either cuts an upload before its put may start, or not at all (BoundedServer)."""

    def test_cut_and_completion_are_mutually_exclusive(self):
        from okdisk_service.httpbase import BaseHandler, BoundedServer
        for order in ("complete_first", "drain_first"):
            with self.subTest(order=order):
                srv = BoundedServer(("127.0.0.1", 0), BaseHandler)
                a, b = socket.socketpair()
                try:
                    self.assertTrue(srv.body_receiving(a))
                    if order == "complete_first":
                        self.assertTrue(srv.body_received(a))   # may start the put ...
                        srv.begin_drain()                        # ... and the drain leaves it alone
                        b.sendall(b"still readable")
                        self.assertEqual(a.recv(100), b"still readable")
                    else:
                        srv.begin_drain()                        # cut while receiving ...
                        self.assertFalse(srv.body_received(a))  # ... so the put must not start
                        self.assertEqual(a.recv(100), b"")       # read side shut down
                        a.sendall(b"503")                        # a response can still be written
                        self.assertEqual(b.recv(100), b"503")
                    self.assertFalse(srv.body_receiving(socket.socket()))  # no new bodies once draining
                finally:
                    a.close()
                    b.close()
                    srv.server_close()


if __name__ == "__main__":
    unittest.main()

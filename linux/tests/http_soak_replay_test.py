#!/usr/bin/env python3
"""Focused fault tests for the HTTP soak's idempotent-replay probe (Worker.verify_replay).

The transport (durability_http_soak.http_req) is replaced by a scripted fake so that a
dropped response, a refused connect and wrong replies can be injected deterministically.
No daemon, CLI or store is involved.

  python3 -I linux/tests/http_soak_replay_test.py
"""

import hashlib
import importlib.util
import json
import os
import random
import tempfile
import threading
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
spec = importlib.util.spec_from_file_location("soak", os.path.join(HERE, "durability_http_soak.py"))
soak = importlib.util.module_from_spec(spec)
spec.loader.exec_module(soak)

D, P = "dir1", "w0/日本/文件-45"
BODY = b"payload-bytes" * 7
SHA = hashlib.sha256(BODY).hexdigest()
SIZE = len(BODY)
KEY = "s4-w3-o99"
HDR = {"Idempotency-Key": KEY, "X-Content-SHA256": SHA, "Content-Type": "application/octet-stream"}
FIRST = {"id": D, "path": P, "generation": 17, "size": SIZE, "sha256": SHA, "replayed": False}


def good(**over):
    o = {"id": D, "path": P, "generation": 17, "size": SIZE, "sha256": SHA, "replayed": True}
    o.update(over)
    return (200, json.dumps(o).encode(), {})


def err(status, code):
    return (status, json.dumps({"error": code}).encode(), {})


DROP = soak.Uncertain("RemoteDisconnected: Remote end closed connection without response")
REFUSED = soak.NotSent("[Errno 111] Connection refused")


class FakeRun:
    def __init__(self, tmp):
        self.metrics = soak.Metrics()
        self.workload = soak.ActiveClock()
        self.failed = threading.Event()
        self.journal = soak.Journal(os.path.join(tmp, "journal.jsonl"))


class FakeEpoch:
    """Only the attributes verify_replay/timed/record touch."""

    def __init__(self, tmp):
        self.run = FakeRun(tmp)
        self.index = 4
        self.uport, self.utoken = 1, "t"
        self.daemon_up = threading.Event()
        self.daemon_up.set()
        self.oracle = soak.Oracle()
        self.olock = threading.Lock()
        self.repairs = []
        self.repair_hook = None

    record = soak.Epoch.record
    uheaders = soak.Epoch.uheaders
    upath = soak.Epoch.upath

    def repair(self, d, timeout=None):
        self.repairs.append((d, timeout))
        if self.repair_hook:
            self.repair_hook(d, timeout)


class Base(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.ep = FakeEpoch(self.tmp.name)
        # oracle holds the checked, acknowledged entry exactly as Worker.put recorded it
        self.ep.record({"t": "dir", "dir": D, "name": "d", "replicas": 2, "stores": ["a", "b"]})
        for g in range(16):
            self.ep.record({"t": "ack", "op": "delete", "dir": D, "path": f"x{g}", "gen": g + 2})
        self.ep.record({"t": "ack", "op": "put", "dir": D, "path": P, "sha": SHA, "size": SIZE, "cseed": 1,
                        "gen": 17, "key": KEY, "replayed": False})
        self.before = self.ep.oracle.snapshot()
        self.w = object.__new__(soak.Worker)
        self.w.ep, self.w.idx, self.w.m = self.ep, 3, self.ep.run.metrics
        self.w.rng = random.Random(0)
        self.calls = []
        self.orig = soak.http_req
        self.orig_sleep = soak.time.sleep
        soak.time.sleep = lambda s: None

    def tearDown(self):
        soak.http_req = self.orig
        soak.time.sleep = self.orig_sleep
        self.ep.run.journal.close()
        self.tmp.cleanup()

    def script(self, *steps):
        steps = list(steps)

        def fake(port, method, path, body=None, headers=None, timeout=300.0):
            self.calls.append((method, path, body, dict(headers or {})))
            step = steps.pop(0)
            if callable(step):
                step = step()
            if isinstance(step, Exception):
                raise step
            return step
        soak.http_req = fake

    def verify(self):
        return self.w.verify_replay(D, P, BODY, HDR, SHA, SIZE, FIRST)

    def ev(self, name):
        return self.w.m.events[name]

    def assert_same_key_and_body(self):
        for method, path, body, h in self.calls:
            self.assertEqual(method, "PUT")
            self.assertEqual(path, self.ep.upath(D, P))
            self.assertEqual(body, BODY)
            self.assertEqual(h["Idempotency-Key"], KEY)
            self.assertEqual(h["X-Content-SHA256"], SHA)

    def assert_oracle_unchanged(self):
        self.assertEqual(self.ep.oracle.snapshot(), self.before)
        self.assertEqual(self.ep.oracle.paths[(D, P)]["gen"], 17)

    def fake_clock(self):
        clock = [1000.0]
        orig_now = soak.now_s
        soak.now_s = lambda: clock[0]
        self.addCleanup(setattr, soak, "now_s", orig_now)
        self.ep.daemon_up.wait = lambda t: True
        return clock


class ReplayTest(Base):
    # ---- baseline behaviour (unchanged)
    def test_clean_replay_verified(self):
        self.script(good())
        self.assertTrue(self.verify())
        self.assertEqual(self.ev("idempotent_replays_verified"), 1)
        self.assertEqual(self.ev("put_replay_uncertain"), 0)
        self.assert_oracle_unchanged()

    def test_wrong_reply_without_drop_fails(self):
        for bad in (good(generation=18), good(replayed=False), good(sha256="0" * 64), good(size=SIZE - 1),
                    (201, good(replayed=False)[1], {}), err(409, "idempotency_conflict"), err(404, "not_found"),
                    err(507, "insufficient_storage")):
            self.calls.clear()
            self.script(bad)
            with self.assertRaises(soak.SeriousFailure) as cm:
                self.verify()
            self.assertIn("idempotent replay mismatch", str(cm.exception))
        self.assertEqual(self.ev("idempotent_replays_verified"), 0)
        self.assert_oracle_unchanged()

    def test_transient_on_first_try_is_not_a_verdict(self):
        self.script(err(503, "busy"))
        self.assertFalse(self.verify())
        self.assertEqual(self.w.m.errors["put_replay:busy"], 1)
        self.assertEqual(self.ev("idempotent_replays_verified"), 0)

    # ---- dropped response (the run-1 failure) is resolved, not fatal
    def test_dropped_response_then_same_key_replay_resolves(self):
        self.script(DROP, REFUSED, REFUSED, good())
        self.assertTrue(self.verify())
        self.assertEqual(len(self.calls), 4)
        self.assert_same_key_and_body()
        self.assertEqual(self.ev("put_replay_uncertain"), 1)
        self.assertEqual(self.ev("put_replay_uncertain_resolved"), 1)
        self.assertEqual(self.ev("idempotent_replays_verified"), 1)
        self.assert_oracle_unchanged()
        recs = [json.loads(l) for l in open(self.ep.run.journal.path)]
        unc = [r for r in recs if r["t"] == "uncertain"]
        self.assertEqual(len(unc), 1)
        self.assertEqual((unc[0]["op"], unc[0]["key"], unc[0]["epoch"]), ("put_replay", KEY, 4))
        # a journal replay ignores the uncertain record: oracle is identical
        self.assertEqual(soak.Oracle.replay(self.ep.run.journal.path, 4).snapshot(), self.before)

    def test_repeated_drops_then_transients_then_ok(self):
        self.script(DROP, DROP, err(503, "locked"), err(503, "in_doubt"), good())
        self.assertTrue(self.verify())
        self.assertEqual(self.ev("put_replay_uncertain"), 2)
        self.assertEqual(self.ev("put_replay_uncertain_resolved"), 1)
        self.assertEqual([r[0] for r in self.ep.repairs], [D])
        self.assertIsNotNone(self.ep.repairs[0][1])
        self.assert_same_key_and_body()
        self.assert_oracle_unchanged()

    # ---- dropped response followed by a wrong reply still fails
    def test_dropped_response_then_wrong_reply_fails(self):
        cases = {
            "new generation (replay applied as a new write)": (201, good(generation=18, replayed=False)[1], {}),
            "same status, other generation": good(generation=16),
            "not marked replayed": good(replayed=False),
            "different hash": good(sha256=hashlib.sha256(b"other").hexdigest()),
            "different size": good(size=SIZE + 1),
            "key forgotten / conflict": err(409, "idempotency_conflict"),
            "path gone": err(404, "not_found"),
            "garbage body": (200, b"<html>oops</html>", {}),
            "507 is not a replay transient": err(507, "insufficient_storage"),
        }
        for name, bad in cases.items():
            with self.subTest(name):
                self.calls.clear()
                self.script(DROP, bad)
                with self.assertRaises(soak.SeriousFailure) as cm:
                    self.verify()
                self.assertIn("idempotent replay mismatch", str(cm.exception))
                self.assertTrue(cm.exception.detail["uncertain"])
                self.assertEqual(cm.exception.detail["first"]["generation"], 17)
        self.assertEqual(self.ev("idempotent_replays_verified"), 0)
        self.assertEqual(self.ev("put_replay_uncertain_resolved"), 0)
        self.assert_oracle_unchanged()

    def test_unresolvable_times_out(self):
        self.w.REPLAY_DEADLINE = 0.2
        self.ep.daemon_up.clear()
        soak.time.sleep = self.orig_sleep
        self.ep.daemon_up.wait = lambda t: self.orig_sleep(0.01)

        def always_drop(*a, **k):
            raise DROP
        soak.http_req = always_drop
        with self.assertRaises(soak.SeriousFailure) as cm:
            self.verify()
        self.assertIn("could not be resolved", str(cm.exception))
        self.assertEqual(self.ev("idempotent_replays_verified"), 0)

    def test_request_timeout_bounded_by_deadline(self):
        seen = []

        def fake(port, method, path, body=None, headers=None, timeout=300.0):
            seen.append(timeout)
            if len(seen) == 1:
                raise DROP
            return good()
        soak.http_req = fake
        self.w.REPLAY_DEADLINE = 30.0
        self.assertTrue(self.verify())
        self.assertEqual(len(seen), 2)
        self.assertTrue(all(0 < t <= 30.0 for t in seen), seen)

    def test_valid_reply_after_deadline_is_not_verified(self):
        clock = [1000.0]
        orig_now = soak.now_s
        soak.now_s = lambda: clock[0]
        self.addCleanup(setattr, soak, "now_s", orig_now)
        self.w.REPLAY_DEADLINE = 10.0
        timeouts = []

        def fake(port, method, path, body=None, headers=None, timeout=300.0):
            timeouts.append(timeout)
            if len(timeouts) == 1:
                clock[0] += 4.0
                raise DROP
            clock[0] += 7.0          # a correct reply that arrives 1 s after the deadline
            return good()
        soak.http_req = fake
        self.ep.daemon_up.wait = lambda t: True
        with self.assertRaises(soak.SeriousFailure) as cm:
            self.verify()
        self.assertIn("could not be resolved", str(cm.exception))
        self.assertEqual(timeouts, [10.0, 6.0])
        self.assertEqual(self.ev("idempotent_replays_verified"), 0)
        self.assertEqual(self.ev("put_replay_uncertain_resolved"), 0)

    def test_in_doubt_repair_bounded_by_deadline(self):
        clock = self.fake_clock()
        self.w.REPLAY_DEADLINE = 10.0

        def blocked_repair(d, timeout):
            self.assertEqual(timeout, 7.0)       # remaining budget, not the 900 s default
            clock[0] += timeout                  # repair lock/job consumed the whole budget
            raise TimeoutError("repair: lock wait exceeded")
        self.ep.repair_hook = blocked_repair

        def step1(*a, **k):
            clock[0] += 3.0
            raise DROP
        self.script(step1, err(503, "in_doubt"), good())
        with self.assertRaises(soak.SeriousFailure) as cm:
            self.verify()
        self.assertIn("repair exceeded deadline", str(cm.exception))
        self.assertEqual(len(self.calls), 2)     # no further PUT after the repair expired
        self.assertEqual(self.ev("idempotent_replays_verified"), 0)
        self.assertEqual(self.ev("put_replay_uncertain_resolved"), 0)

    def test_slow_repair_then_no_further_put(self):
        clock = self.fake_clock()
        self.w.REPLAY_DEADLINE = 10.0
        self.ep.repair_hook = lambda d, timeout: clock.__setitem__(0, clock[0] + 11.0)
        self.script(DROP, err(503, "in_doubt"), good())
        with self.assertRaises(soak.SeriousFailure) as cm:
            self.verify()
        self.assertIn("could not be resolved", str(cm.exception))
        self.assertEqual(len(self.calls), 2)
        self.assertEqual(self.ev("idempotent_replays_verified"), 0)
        self.assertEqual(self.ev("put_replay_uncertain_resolved"), 0)

    def test_stops_when_run_already_failed(self):
        self.script(DROP, good())
        self.ep.run.failed.set()
        with self.assertRaises(soak.SeriousFailure):
            self.verify()
        self.assertEqual(len(self.calls), 0)



class RealRepairDeadlineTest(Base):
    """Uses the real Epoch.repair and Daemon.job loops; only the transport and clock are fake."""

    def setUp(self):
        super().setUp()
        self.clock = self.fake_clock()
        dmn = object.__new__(soak.Daemon)
        dmn.admin_port, dmn.cookie, dmn.csrf = 2, "c", "x"
        dmn.alock = threading.Lock()
        self.ep.daemon = dmn
        self.ep.repair_lock = threading.Lock()
        self.ep.repair = soak.Epoch.repair.__get__(self.ep)
        self.admin_calls = []

    def transport(self, user_steps, admin_fn):
        user_steps = list(user_steps)

        def fake(port, method, path, body=None, headers=None, timeout=300.0):
            if port == 2:
                self.admin_calls.append((method, path, timeout))
                return admin_fn(method, path, timeout)
            self.calls.append((method, path, body, dict(headers or {})))
            step = user_steps.pop(0)
            if callable(step):
                step = step()
            if isinstance(step, Exception):
                raise step
            return step
        soak.http_req = fake

    def test_daemon_job_busy_exhausts_budget_no_resubmit(self):
        def admin(method, path, timeout):
            self.clock[0] += 5.0                  # busy answer arrives after the whole budget
            return err(409, "busy")
        self.transport([], admin)
        with self.assertRaises(RuntimeError) as cm:
            self.ep.daemon.job("/api/repair", {"dir": D}, timeout=4.0)
        self.assertIn("timed out", str(cm.exception))
        self.assertEqual(self.admin_calls, [("POST", "/api/repair", 4.0)])

    def test_daemon_job_poll_bounded(self):
        def admin(method, path, timeout):
            self.clock[0] += 2.0
            if method == "POST":
                return (202, json.dumps({"id": "j1"}).encode(), {})
            return (200, json.dumps({"state": "running"}).encode(), {})
        self.transport([], admin)
        with self.assertRaises(RuntimeError):
            self.ep.daemon.job("/api/repair", {"dir": D}, timeout=5.0)
        self.assertEqual([c[2] for c in self.admin_calls], [5.0, 3.0, 1.0])

    def test_daemon_job_admin_request_cut_off(self):
        def admin(method, path, timeout):
            self.clock[0] += timeout              # socket timeout = remaining budget
            raise soak.Uncertain("timed out")
        self.transport([], admin)
        with self.assertRaises(TimeoutError):
            self.ep.repair(D, timeout=6.0)
        self.assertEqual(self.admin_calls, [("POST", "/api/repair", 6.0)])

    def test_replay_in_doubt_real_repair_busy_past_deadline(self):
        self.w.REPLAY_DEADLINE = 10.0

        def admin(method, path, timeout):
            self.clock[0] += 4.0
            return err(409, "busy")

        def drop():
            self.clock[0] += 3.0
            return DROP
        self.transport([drop, err(503, "in_doubt"), good()], admin)
        with self.assertRaises(soak.SeriousFailure) as cm:
            self.verify()
        self.assertIn("repair exceeded deadline", str(cm.exception))
        self.assertEqual([c[0] for c in self.admin_calls], ["POST", "POST"])
        self.assertEqual([c[2] for c in self.admin_calls], [7.0, 3.0])
        self.assertEqual(len(self.calls), 2)      # no PUT after the expired repair
        self.assertEqual(self.ev("idempotent_replays_verified"), 0)
        self.assertEqual(self.ev("put_replay_uncertain_resolved"), 0)

    def test_replay_in_doubt_real_repair_succeeds(self):
        self.w.REPLAY_DEADLINE = 60.0

        def admin(method, path, timeout):
            self.clock[0] += 1.0
            if method == "POST":
                return (202, json.dumps({"id": "j1"}).encode(), {})
            return (200, json.dumps({"state": "succeeded", "result": {}}).encode(), {})
        self.transport([DROP, err(503, "in_doubt"), good()], admin)
        self.assertTrue(self.verify())
        self.assertEqual(self.ev("repair_jobs"), 1)
        self.assertEqual(self.ev("put_replay_uncertain_resolved"), 1)
        self.assert_oracle_unchanged()


if __name__ == "__main__":
    unittest.main(verbosity=2)

"""Driver-free unit tests. No cases mount a volume or run Finder."""

from contextlib import redirect_stderr, redirect_stdout
from dataclasses import replace
import hashlib
import io
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import Mock, patch

import benchmark as bench
import run


class NativeIdentityTests(unittest.TestCase):
    point = Path("/private/scratch/Volume (test)")
    source = "macfuse://12345678-1234-1234-abcd-123456789abc"
    fsid = (147, -3)

    def test_requires_fskit_owner_flags_exact_path_and_both_identity_fields(self):
        volume = run.Volume(self.point, self.source, "macfuse", 501, True, True, self.fsid)
        expected = self.source, self.fsid
        self.assertEqual(run.native_identity([volume], self.point, 501, expected), volume)
        for fake in ([], [volume, volume], [replace(volume, point=self.point.parent)],
                     [replace(volume, kind="nfs")], [replace(volume, kind="macfuse_okdisk")],
                     [replace(volume, kind="apfs")], [replace(volume, fskit=False)],
                     [replace(volume, owner=502)], [replace(volume, flags_ok=False)],
                     [replace(volume, source="macfuse://not-a-uuid")],
                     [replace(volume, source=self.source[:-1] + "0")],
                     [replace(volume, fsid=(148, -3))], [replace(volume, fsid=(147, -4))]):
            with self.subTest(fake=fake), self.assertRaises(RuntimeError):
                run.native_identity(fake, self.point, 501, expected)

    def test_mount_observer_wire_format(self):
        point = Path("/tmp/strange on path\n")
        raw = b"\0".join((str(point).encode(), self.source.encode(), b"macfuse", b"501", b"1", b"1", b"147", b"-3", b""))
        entries = run.parse_mount_table(raw)
        self.assertEqual(entries, [run.Volume(point, self.source, "macfuse", 501, True, True, self.fsid)])
        self.assertEqual(run.native_identity(entries, point, 501).identity, (self.source, self.fsid))
        old_schema = b"/tmp/path\0source\0macfuse\0" + b"501\x000\x000\0"
        for bad in (b"", old_schema, raw[:-1], raw.replace(b"501", b"?"), raw.replace(b"1\0", b"2\0"),
                    raw.replace(b"-3", b"NaN")):
            with self.subTest(bad=bad), self.assertRaises(RuntimeError):
                run.parse_mount_table(bad)

    def test_packaged_probe_distinguishes_unavailable_runtime_from_failure(self):
        helper, env = Path("/scratch/helpers/okdisk-mount"), {"HOME": "/scratch/home"}
        with patch.object(run.subprocess, "run", return_value=Mock(returncode=0, stderr=b"")) as call:
            run.require_native_runtime(helper, env)
            call.assert_called_once_with([helper, "--check-runtime"], env=env, capture_output=True, timeout=30, check=False)
            call.return_value = Mock(returncode=3, stderr=b"FSKit unavailable")
            with self.assertRaisesRegex(run.RuntimeUnavailable, "FSKit unavailable"):
                run.require_native_runtime(helper, env)
            call.return_value = Mock(returncode=-9, stderr=b"")
            with self.assertRaisesRegex(RuntimeError, "probe failed"):
                run.require_native_runtime(helper, env)

    @unittest.skipUnless(sys.platform == "darwin", "requires the Darwin SDK")
    def test_simulated_statfs_on_active_c_controller(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            worker = root / "fixture-controller"
            source = Path(__file__).with_name("test_mount_controller.c").resolve()
            subprocess.run(["xcrun", "clang", "-std=c11", "-D_DARWIN_C_SOURCE", "-Wall", "-Wextra", "-Werror",
                            source, "-o", worker], check=True, timeout=30)
            key = hashlib.sha256(f"{worker}\n127.0.0.1\n43210\n{'0123456789abcdef' * 2}\nparent/Test folder".encode()).hexdigest()
            point = root / key / f"OKDisk - Test folder - {key[:16]}"
            subprocess.run([worker, root, point], check=True, timeout=15)
            self.assertEqual(list(root.iterdir()), [worker])

    def test_mount_workflow_accepts_controller_schema_and_pins_kernel_identity(self):
        with tempfile.TemporaryDirectory() as tmp:
            temp = Path(tmp).resolve()
            helper = temp / "helpers/okdisk-mount"
            namespace = temp / ("okdisk-fskit-" + hashlib.sha256(bytes(helper)).hexdigest())
            self.assertEqual(run.volume_namespace(temp, helper), namespace)
            harness = Mock(volume_root=namespace, mount_helper=helper)
            harness.mount_table.return_value = []
            local = Mock()
            local.upstream.port = 43210
            directory, remote = "0123456789abcdef" * 2, "parent/nested folder"
            mount = run.ManagedMount(harness, local, {"X-OKDisk-UI-Token": "scratch"}, directory, remote)
            slot = hashlib.sha256(f"{helper}\n127.0.0.1\n43210\n{directory}\n{remote}".encode()).hexdigest()
            name = f"OKDisk - nested folder - {slot[:16]}"
            point = namespace / slot / name
            record = dict(id=1, host="127.0.0.1", port=43210, dir=directory, path=remote, mountpoint=str(point),
                          volume_name=name, status="mounted", can_eject=True, message="", diagnostic="")
            mount.control = Mock()
            mount.control.json.return_value = {"mounts": [record]}
            volume = run.Volume(point, self.source, "macfuse", 501, True, True, self.fsid)
            harness.mount_table.return_value = [volume]
            with patch.object(run.os, "geteuid", return_value=501), patch.object(run, "post_form", return_value={"id": 1}) as post:
                mount.start()
                post.assert_called_once_with(local, "/ui/mounts", {"dir": directory, "path": remote, "name": "nested folder"},
                                             mount.ui, status=202)
                self.assertEqual(mount.assert_native_rw(), volume)
                harness.mount_table.return_value = [replace(volume, fsid=(0, 0))]
                with self.assertRaisesRegex(RuntimeError, "identity changed"):
                    mount.assert_native_rw()
                for change in ({"mountpoint": str(point).replace("okdisk-fskit-", "okdisk-native-")},
                               {"mountpoint": str(namespace / ("f" * 64) / name)}, {"path": "other"}, {"port": 43211}):
                    mount.control.json.return_value = {"mounts": [{**record, **change}]}
                    with self.subTest(change=change), self.assertRaises(RuntimeError):
                        mount.read_record()
                harness.mount_table.return_value = []
                mount.control.json.return_value = {"mounts": [{**record, "status": "stopped", "can_eject": False}]}
                mount.eject()
                post.assert_called_with(mount.control, "/ui/unmount", {"id": 1}, mount.ui, status=(200, 202))
                self.assertIsNone(mount.id)


class ReleaseGateTests(unittest.TestCase):
    def invoke(self, flags, failure=None):
        # Exercise exit handling only; no mocks are used by the release command.
        harness = Mock(mount_release_verified=False, children=[])
        harness.scenario.side_effect = failure
        harness.cleanup.return_value = ([], True)
        out, err = io.StringIO(), io.StringIO()
        with patch.object(run, "Run", return_value=harness), patch.object(run.sys, "platform", "darwin"), \
                patch.object(run.os, "geteuid", return_value=501), patch.object(run.os, "access", return_value=True), \
                patch.object(run.os, "umask"), patch.object(run.signal, "signal"), \
                redirect_stdout(out), redirect_stderr(err):
            code = run.main(flags)
        harness.cleanup.assert_called_once_with()
        return code, out.getvalue(), err.getvalue()

    def test_missing_runtime_is_failure_in_release_mode_only(self):
        failure = run.RuntimeUnavailable("FSKit runtime disabled")
        code, out, err = self.invoke(["--mount-release-gate"], failure)
        self.assertEqual(code, 1)
        self.assertIn("runtime unavailable", err)
        self.assertIn("FSKit runtime disabled", err)
        self.assertNotIn("PASS:", out)
        self.assertNotIn("SKIP:", err)
        code, _, err = self.invoke(["--live-mount"], failure)
        self.assertEqual(code, run.SKIP)
        self.assertIn("SKIP:", err)

    def test_release_fails_closed_if_native_checks_do_not_complete(self):
        code, out, err = self.invoke(["--mount-release-gate"])
        self.assertEqual(code, 1)
        self.assertNotIn("PASS:", out)
        self.assertIn("native mount release checks did not complete", err)


class BenchmarkTests(unittest.TestCase):
    def test_upstream_counters_ignore_other_logs_and_keep_unavailable_sizes_null(self):
        line = b'2026 127.0.0.1 "GET /v1/dirs/a/files/x HTTP/1.1" 206 18\n'
        data = line + b'"GET /api/status HTTP/1.1" 200 510\n'
        self.assertEqual(bench.summarize_access(data)["upstream_reported_response_bytes"], 18)
        data += b'"GET /v1/dirs/a/browse?path=x HTTP/1.1" 200 -\n"GET /v1x HTTP/1.1" 200 1\n'
        self.assertEqual(bench.summarize_access(data), {"upstream_logged_requests": 2,
                                                        "upstream_by_route_status": {"GET file 206": 1, "GET browse 200": 1},
                                                        "upstream_reported_response_bytes": None})
        self.assertIsNone(bench.summarize_access(b"")["upstream_reported_response_bytes"])

    def test_range_reads_verify_and_account_for_partial_or_full_http_delivery(self):
        data = b"abcdefghijkl"
        for code, transferred in ((200, 24), (206, 8)):
            with self.subTest(code=code), patch.multiple(bench, MEDIA_SIZE=len(data), PROBE=4):
                arm = bench.BrowserHTTP(Mock(), "/v1/dirs/test", "root")
                arm.range_file_digest = hashlib.sha256(data).hexdigest()
                conns = []
                for offset in (0, 8):
                    conn = Mock()
                    chunk = data if code == 200 else data[offset:offset + 4]
                    reply = Mock(status=code)
                    reply.getheader.side_effect = {"Content-Length": str(len(chunk)), "Content-Range":
                                                  f"bytes {offset}-{offset+3}/12" if code == 206 else None}.get
                    reply.read = io.BytesIO(chunk).read
                    conn.getresponse.return_value = reply
                    conns.append(conn)
                arm.endpoint.owner.process.poll.return_value = None
                arm.endpoint.upstream.owner.process.poll.return_value = None
                with patch.object(bench.http.client, "HTTPConnection", side_effect=conns):
                    self.assertEqual(list(arm.ranges()), [b"abcd", b"ijkl"])
                self.assertEqual((arm.body_bytes, arm.requests, arm.range_codes), (transferred, 2, [code, code]))
                self.assertEqual([conn.request.call_args.kwargs["headers"]["Range"] for conn in conns],
                                 ["bytes=0-3", "bytes=8-11"])

    def test_native_benchmark_worker_refuses_bare_path(self):
        with tempfile.TemporaryDirectory() as tmp:
            scratch = Path(tmp)
            with self.assertRaisesRegex(RuntimeError, "not a distinct mounted filesystem"):
                bench.volume_worker(scratch, scratch / "manifest", scratch / "log")


if __name__ == "__main__":
    unittest.main()

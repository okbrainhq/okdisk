"""Driver-free unit tests. No cases mount a volume or run Finder."""

from dataclasses import replace
import hashlib
import io
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, patch

import benchmark as bench
import run


class NativeIdentityTests(unittest.TestCase):
    point = Path("/private/scratch/Volume (test)")

    def test_requires_real_mactype_owner_rw_browsable_and_unique_path(self):
        volume = run.Volume(self.point, "OKDisk source", "macfuse", 501, False, False)
        self.assertEqual(run.native_identity([volume], self.point, 501), volume)
        self.assertTrue(run.native_identity([replace(volume, kind="macfuse_okdisk")], self.point, 501))
        for fake in ([], [volume, volume], [replace(volume, point=self.point.parent)],
                     [replace(volume, kind="nfs", source="macfuse")], [replace(volume, kind="fuse")],
                     [replace(volume, kind="smbfs")], [replace(volume, kind="apfs")],
                     [replace(volume, kind="fuse-t")], [replace(volume, kind="macfuseLookalike")],
                     [replace(volume, owner=0)], [replace(volume, readonly=True)], [replace(volume, hidden=True)]):
            with self.subTest(fake=fake), self.assertRaises(RuntimeError):
                run.native_identity(fake, self.point, 501)

    def test_mount_observer_wire_format(self):
        raw = b"\0".join((b"/tmp/strange on path\n", b"source (test)", b"macfuse", b"501", b"0", b"1", b""))
        self.assertEqual(run.parse_mount_table(raw), [run.Volume(Path("/tmp/strange on path\n"), "source (test)",
                                                                  "macfuse", 501, False, True)])
        for bad in (b"", raw[:-1], raw.replace(b"501", b"?"), raw.replace(b"1\0", b"2\0")):
            with self.assertRaises(RuntimeError):
                run.parse_mount_table(bad)

    def test_runtime_presence_check_is_read_only(self):
        with tempfile.TemporaryDirectory() as tmp:
            bundle = Path(tmp) / "macfuse.fs"
            self.assertFalse(run.macfuse_installed(bundle))
            bundle.mkdir()
            with patch.object(run.os, "access", return_value=True) as access:
                self.assertTrue(run.macfuse_installed(bundle))
                access.assert_called_once_with(bundle / "Contents/Resources/mount_macfuse", run.os.X_OK)

    def test_mount_workflow_sends_no_local_path(self):
        harness = Mock(volume_root=Path("/scratch/volumes"))
        harness.mount_table.return_value = []
        local = Mock()
        mount = run.ManagedMount(harness, local, {"X-OKDisk-UI-Token": "scratch"}, "dir-id", "nested folder")
        with patch.object(mount, "await_status") as status, patch.object(run, "post_form", return_value={"id": 1}) as post:
            mount.start()
            post.assert_called_once_with(local, "/ui/mounts", {"dir": "dir-id", "path": "nested folder", "name": mount.name},
                                         mount.ui, status=202)
            status.assert_called_once_with("mounted")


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

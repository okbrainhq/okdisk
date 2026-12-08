"""Driver-free unit tests. No cases mount a volume or run Finder."""

from contextlib import redirect_stderr, redirect_stdout
from dataclasses import replace
import hashlib
import io
import os
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import Mock, patch

import benchmark as bench
import run


class NativeIdentityTests(unittest.TestCase):
    point = Path("/private/scratch/Test space/Volume (test)")
    nonce = "12345678-1234-4234-abcd-123456789abc.okdisk-session"
    fsid = (147, -3)

    def test_requires_fskit_owner_flags_exact_path_and_both_identity_fields(self):
        source = str(self.point.parent / self.nonce)
        volume = run.Volume(self.point, source, "okdisk", 501, True, True, self.fsid)
        expected = source, self.fsid
        self.assertEqual(run.native_identity([volume], self.point, 501, expected), volume)
        for fake in ([], [volume, volume], [replace(volume, point=self.point.parent)],
                     [replace(volume, kind="nfs")], [replace(volume, kind="macfuse")],
                     [replace(volume, kind="apfs")], [replace(volume, fskit=False)],
                     [replace(volume, owner=502)], [replace(volume, flags_ok=False)],
                     [replace(volume, source="/different/" + self.nonce)],
                     [replace(volume, source=source.replace("9abc", "9abd"))],
                     [replace(volume, fsid=(148, -3))], [replace(volume, fsid=(147, -4))]):
            with self.subTest(fake=fake), self.assertRaises(RuntimeError):
                run.native_identity(fake, self.point, 501, expected)

    def test_source_allows_only_local_exact_slot_and_uuid_v4(self):
        source = self.point.parent / self.nonce
        for value in (str(source), source.as_uri(), source.as_uri() + "/"):
            self.assertEqual(run.session_path(value, self.point.parent), source)
        for value in (source.as_uri() + "?x", source.as_uri() + "#x", "file://localhost" + str(source),
                      str(source).replace("/Test space/", "/./Test space/"),
                      str(source).replace("-4234-", "-1234-"), str(source).replace("-abcd-", "-7bcd-"),
                      str(source) + "/", source.as_uri().replace("%20", "%2q")):
            with self.subTest(value=value), self.assertRaises(RuntimeError):
                run.session_path(value, self.point.parent)

    def test_mount_observer_wire_format(self):
        point = Path("/tmp/strange on path\n")
        source = str(point.parent / self.nonce)
        raw = b"\0".join((os.fsencode(point), os.fsencode(source), b"okdisk", b"501", b"1", b"1", b"147", b"-3", b""))
        entries = run.parse_mount_table(raw)
        self.assertEqual(entries, [run.Volume(point, source, "okdisk", 501, True, True, self.fsid)])
        self.assertEqual(run.native_identity(entries, point, 501).identity, (source, self.fsid))
        for bad in (b"", raw[:-1], raw.replace(b"501", b"?"), raw.replace(b"1\0", b"2\0"), raw.replace(b"-3", b"NaN")):
            with self.subTest(bad=bad), self.assertRaises(RuntimeError):
                run.parse_mount_table(bad)

    def test_packaged_probe_distinguishes_unavailable_runtime_from_failure(self):
        client = Path("/scratch/OKDisk Client.app/Contents/Helpers/okdisk-client")
        root, env = Path("/scratch"), {"HOME": "/scratch/home"}
        ready = b"macOS reports this bundled FSKit module enabled (okdisk); no mount was attempted.\n"
        with patch.object(run.subprocess, "run", return_value=Mock(returncode=0, stdout=ready, stderr=b"")) as call:
            run.require_native_runtime(client, root, env)
            self.assertEqual(call.call_args.args, ([client, "--check-filesystem"],))
            self.assertEqual(call.call_args.kwargs["env"], env)
            call.return_value = Mock(returncode=1, stderr=b"FSKit unavailable")
            with self.assertRaisesRegex(run.RuntimeUnavailable, "FSKit unavailable"):
                run.require_native_runtime(client, root, env)
            for code, out in ((-9, b""), (0, ready.replace(b"okdisk", b"macfuse"))):
                call.return_value = Mock(returncode=code, stdout=out, stderr=b"")
                with self.assertRaisesRegex(RuntimeError, "preflight failed"):
                    run.require_native_runtime(client, root, env)

    def test_controller_selection_and_private_session_are_both_required(self):
        with tempfile.TemporaryDirectory() as tmp:
            temp = Path(tmp).resolve()
            client = temp / "OKDisk Client.app/Contents/Helpers/okdisk-client"
            namespace = temp / ("okdisk-native-fskit-v1-" + hashlib.sha256(os.fsencode(client)).hexdigest())
            self.assertEqual(run.volume_namespace(temp, client), namespace)
            namespace.mkdir(mode=0o700)
            st = namespace.stat()
            harness = run.Run(None, temp)
            harness.volume_root, harness.namespace_identity = namespace, (st.st_dev, st.st_ino)
            local = Mock()
            local.upstream.port = 43210
            directory, remote = "0123456789abcdef" * 2, "parent/nested folder"
            mount = run.ManagedMount(harness, local, {}, directory, remote)
            slot = hashlib.sha256(f"127.0.0.1\n43210\n{directory}\n{remote}".encode()).hexdigest()
            name = f"OKDisk - nested folder - {slot[:16]}"
            point = namespace / slot / name
            self.assertEqual(mount.expected_point, point)
            record = dict(id=1, host="127.0.0.1", port=43210, dir=directory, path=remote, mountpoint=str(point),
                          volume_name=name, status="mounted", can_eject=True, message="", diagnostic="")
            mount.id, mount.baseline, mount.control = 1, set(), Mock()
            mount.control.json.return_value = {"mounts": [record]}
            self.assertEqual(mount.read_record(), record)
            for change in ({"mountpoint": str(point).replace("okdisk-native-", "other-")}, {"path": "other"}, {"port": 43211}):
                mount.control.json.return_value = {"mounts": [{**record, **change}]}
                with self.subTest(change=change), self.assertRaises(RuntimeError):
                    mount.read_record()
            point.parent.mkdir(mode=0o700)
            source = point.parent / self.nonce
            fields = (b"OKDisk-FSKit-session-v1", b"127.0.0.1", b"43210", directory.encode(), remote.encode(), name.encode())
            raw = b"".join(value.ljust(width, b"\0") for value, width in zip(fields, run.SESSION_FIELDS))
            source.touch(mode=0o600)
            source.write_bytes(raw)
            volume = run.Volume(point, source.as_uri(), "okdisk", os.geteuid(), True, True, self.fsid)
            self.assertEqual(mount.assert_session(volume), source)
            source.write_bytes(raw.replace(b"43210", b"43211"))
            with self.assertRaisesRegex(RuntimeError, "does not belong"):
                mount.assert_session(volume)
            source.write_bytes(raw)
            alias = source.with_name("linked")
            os.link(source, alias)
            with self.assertRaisesRegex(RuntimeError, "not a private session"):
                mount.assert_session(volume)
            source.unlink()
            source.symlink_to(alias)
            with self.assertRaises(OSError):
                mount.assert_session(volume)


class CleanupTests(unittest.TestCase):
    def test_retains_scratch_when_mount_remains_or_namespace_changes(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            harness = run.Run(None, root)
            volume_root = root / "owned"
            volume_root.mkdir(mode=0o700)
            info = volume_root.stat()
            harness.volume_root, harness.namespace_identity = volume_root, (info.st_dev, info.st_ino)
            harness.mount_table = Mock(return_value=[Mock(point=volume_root / "slot" / "volume")])
            problems, safe = harness.cleanup()
            self.assertFalse(safe)
            self.assertIn("not forcing detach", problems[0])
            self.assertTrue(volume_root.is_dir())
            harness.mount_table.return_value = []
            volume_root.rename(root / "old")
            volume_root.mkdir(mode=0o700)
            problems, safe = harness.cleanup()
            self.assertFalse(safe)
            self.assertIn("namespace changed", problems[0])
            self.assertTrue(volume_root.is_dir())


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
        failure = run.RuntimeUnavailable("FSKit provisioning profile required")
        code, out, err = self.invoke(["--mount-release-gate"], failure)
        self.assertEqual(code, 1)
        self.assertIn("first-party OKDisk FSKit prerequisites unavailable", err)
        self.assertIn("FSKit provisioning profile required", err)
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

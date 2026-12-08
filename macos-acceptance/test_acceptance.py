#!/usr/bin/env python3
"""No-process unit checks for bundle layout and HTTP benchmark accounting."""

import hashlib
import io
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, patch

import benchmark as bench
from bundle_layout import CLIENT_DIRS, CLIENT_FILES, verify_client_layout


class ClientLayoutTests(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.app = Path(scratch.name) / "OKDisk Client.app"
        for path in sorted(CLIENT_DIRS, key=lambda name: name.count("/")):
            (self.app / path).mkdir(parents=True, exist_ok=True)
        for path in CLIENT_FILES:
            (self.app / path).touch()

    def test_exact_layout(self):
        verify_client_layout(self.app)

    def test_rejects_stale_items(self):
        for path in ("Contents/PlugIns", "Contents/Frameworks", "Contents/Helpers/mount_okdisk",
                     "Contents/Resources/legacy.js", "Contents/embedded.provisionprofile"):
            with self.subTest(path=path):
                entry = self.app / path
                entry.touch()
                with self.assertRaisesRegex(RuntimeError, "unexpected Client bundle entry"):
                    verify_client_layout(self.app)
                entry.unlink()

    def test_rejects_symlinks_even_to_internal_files(self):
        helper = self.app / "Contents/Helpers/okdisk-client"
        helper.unlink()
        helper.symlink_to("../MacOS/OKDiskClient")
        with self.assertRaisesRegex(RuntimeError, "expected a regular file"):
            verify_client_layout(self.app)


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



if __name__ == "__main__":
    unittest.main()

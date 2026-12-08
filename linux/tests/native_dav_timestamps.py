#!/usr/bin/env python3
"""Native DAV timestamp tests over loopback with real, disposable replicas.

Run with python3 -IB linux/tests/native_dav_timestamps.py -v after building
okdisk-dav and okdiskctl (or set OKDISK_DAV and OKDISK_CLI).
"""
from email.utils import formatdate
from pathlib import Path
import sys
import unittest
import xml.etree.ElementTree as ET

sys.path.insert(0, str(Path(__file__).resolve().parent))
import native_dav_writable as wire

DAV = wire.NS
NOTE = wire.TEST_NS + "note"
WIN = "{urn:schemas-microsoft-com:}Win32LastModifiedTime"
MTIME = DAV + "getlastmodified"
FILE = wire.FILE


def set_props(props):
    return f"<D:set><D:prop>{props}</D:prop></D:set>"


def time_prop(value):
    return f"<D:getlastmodified>{value}</D:getlastmodified>"


class TimestampTest(wire.NativeDAV):
    writable = True

    def patch(self, path, changes, codes):
        reply = self.request("PROPPATCH", path, 207, headers=wire.XML, body=wire.patch(changes))
        props = self.propstats(ET.fromstring(reply.body), path)
        self.assertEqual({k: status for k, (status, _) in props.items()}, codes)

    def entry(self, name):
        entries = self.env.ok("browse", self.dir_id)["entries"]
        return next(e for e in entries if e["name"] == name)

    def assert_mtime(self, path, sec, ns=0, *, file=True):
        date = formatdate(sec, usegmt=True)
        root = self.propfind(path, "<D:prop><D:getlastmodified/></D:prop>")
        status, value = self.propstats(root, path)[MTIME]
        self.assertEqual((status, value.text), (200, date))
        if file:
            self.assertEqual(self.request("HEAD", path, 200).headers["Last-Modified"], date)
        self.assertEqual(self.entry(path.rstrip("/").rsplit("/", 1)[1])["attrs"]["mtime"],
                         {"seconds": sec, "nanoseconds": ns})

    def assert_note(self, expected):
        root = self.propfind(FILE, "<D:prop><T:note/></D:prop>")
        status, value = self.propstats(root, FILE)[NOTE]
        self.assertEqual((status, value.text), (200, expected))

    def test_live_mtime_updates_catalog_not_payload_or_other_attrs(self):
        self.env.ok("setattrs", self.dir_id, "report.txt", "file",
                    "416:1599999999000000031:1600000000000000000", "")
        before = self.entry("report.txt")
        etag = self.request("HEAD", FILE, 200).headers["ETag"]
        sec = 1700000001
        self.patch(FILE, set_props(time_prop(formatdate(sec, usegmt=True)) + "<T:note>saved</T:note>"),
                   {MTIME: 200, NOTE: 200})
        self.assert_mtime(FILE, sec)
        self.assert_note("saved")
        reply = self.request("GET", FILE, 200)
        self.assertEqual((reply.body, reply.headers["ETag"]), (wire.ORIGINAL, etag))
        after = self.entry("report.txt")
        for attr in ("mode", "atime"):
            self.assertEqual(after["attrs"][attr], before["attrs"][attr])

    def test_windows_alias_and_document_order_write_one_timestamp(self):
        start = self.generation()
        win = ('<W:Win32LastModifiedTime xmlns:W="urn:schemas-microsoft-com:">'
               'Tue, 14 Nov 2023 23:13:20 +0100</W:Win32LastModifiedTime>')
        self.patch(FILE, set_props(time_prop("1")) + set_props(win), {MTIME: 200, WIN: 200})
        self.assert_mtime(FILE, 1700000000)
        self.assertEqual(self.generation(), start + 1)
        self.patch(FILE, set_props(win) + set_props(time_prop("1700000000.123456789")), {MTIME: 200, WIN: 200})
        self.assert_mtime(FILE, 1700000000, 123456789)
        # This is a write alias, not a fake stored dead property.
        result = self.propfind(FILE, '<D:prop><W:Win32LastModifiedTime xmlns:W="urn:schemas-microsoft-com:"/></D:prop>')
        self.assertEqual(self.propstats(result, FILE)[WIN][0], 404)

    def test_failed_patches_do_not_touch_generation_attrs_or_dead_props(self):
        self.patch(FILE, set_props(time_prop("1700000000") + "<T:note>kept</T:note>"), {MTIME: 200, NOTE: 200})
        before = self.entry("report.txt")
        gen = self.generation()
        change = set_props(time_prop("1700000001") + "<T:note>discarded</T:note>")
        self.patch(FILE, change + set_props("<D:getetag/>"), {MTIME: 424, NOTE: 424, DAV + "getetag": 403})
        for value in ("Thu, 30 Feb 2023 00:00:00 GMT", "Thu, 29 Feb 2024 24:00:00 GMT",
                      "Tue, 14 Nov 2023 22:13:20 GMT junk", "4294967296", "NaN", "<T:not-text/>"):
            with self.subTest(value=value):
                self.patch(FILE, change + set_props(time_prop(value)), {MTIME: 400, NOTE: 424})
        self.patch(FILE, "<D:remove><D:prop><D:getlastmodified/><T:note/></D:prop></D:remove>",
                   {MTIME: 403, NOTE: 424})
        for path in ("/", "/docs/"):
            self.patch(path, change, {MTIME: 403, NOTE: 424})
        self.assertEqual(self.generation(), gen)
        self.assertEqual(self.entry("report.txt"), before)
        self.assert_note("kept")

    def test_put_and_mkcol_mtime_and_bad_headers(self):
        f, d = "/docs/upload.txt", "/docs/new-folder"
        self.request("PUT", f, 201, headers={"x-oc-mtime": "0"}, body=b"first")
        self.assert_mtime(f, 0)
        self.request("PUT", f, 204, headers={"X-OC-Mtime": "1700000002"}, body=b"second")
        self.assert_mtime(f, 1700000002)
        self.request("MKCOL", d, 201, headers={"X-OC-Mtime": "4294967295"})
        self.assert_mtime(d + "/", 4294967295, file=False)
        self.patch(d + "/", set_props(time_prop("Thu, 29 Feb 2024 00:00:00 GMT")), {MTIME: 200})
        self.assert_mtime(d + "/", 1709164800, file=False)

        before = self.generation()
        missing = "/docs/not-created"
        for value in ("", "-1", "+1", "1.5", "1, 2", "4294967296", "99999999999999999999"):
            with self.subTest(value=value):
                hdr = {"X-OC-Mtime": value}
                self.request("PUT", f, 400, headers=hdr, body=b"do not overwrite")
                self.request("PUT", missing, 400, headers=hdr, body=b"do not create")
                self.request("MKCOL", missing, 400, headers=hdr)
        self.assertEqual(self.generation(), before)
        self.request("HEAD", missing, 404)
        self.assertEqual(self.request("GET", f, 200).body, b"second")
        self.assert_mtime(f, 1700000002)


if __name__ == "__main__":
    unittest.main()

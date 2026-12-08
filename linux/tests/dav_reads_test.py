"""Writable DAV regression tests: make build-core && python3 -I linux/tests/dav_reads_test.py."""
import hashlib
import os
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch
from wsgiref.util import setup_testing_defaults
from xml.etree import ElementTree

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / 'linux/service'))
from okdisk_service.app import Service
from okdisk_service.cli import Cli
from okdisk_service.dav import OkdiskProvider
from wsgidav.wsgidav_app import WsgiDAVApp


class DavReads(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name).resolve()
        self.cli = Cli(os.environ.get('OKDISK_CLI', str(ROOT / 'build/okdiskctl')), str(self.root / 'state'))
        self.app = Service(cli=self.cli, service_dir=str(self.root / 'service'), admin_port=0, disk_reserve=0)
        self.addCleanup(self.app.close)
        self.provider = OkdiskProvider(self.app, writable=True)
        self.dav = WsgiDAVApp({'provider_mapping': {'/': self.provider}, 'verbose': 0, 'block_size': 8192,
                               'simple_dc': {'user_mapping': {'*': True}}})
        store = self.root / 'store'
        store.mkdir()
        self.cli.run('register', str(store))
        self.dir = self.cli.run('mkdir', 'share', '1')['id']
        self.data = os.urandom(3 * 65536 + 37)
        self.source = self.root / 'source'
        self.source.write_bytes(self.data)
        self.put()
        self.etag = '"' + hashlib.sha256(self.data).hexdigest() + '"'
        self.staged = []
        self.run_cli = self.cli.run

        def record(command, *args, **kwargs):
            report = self.run_cli(command, *args, **kwargs)
            if command in ('get', 'get-range') and Path(args[2]).exists():
                self.assertEqual(kwargs['watch_dir'], str(Path(args[2]).parent))
                self.assertEqual(kwargs['watch_limit'], self.app.budget.reserved)
                self.assertEqual(self.app.budget.active, 1)
                self.staged.append((command, Path(args[2]).stat().st_size, report))
            return report
        self.cli.run = record

    def put(self):
        self.cli.run('put', self.dir, 'file', str(self.source))

    def request(self, method='GET', path='/share/file', **headers):
        env = dict(REQUEST_METHOD=method, SCRIPT_NAME='', PATH_INFO=path, **{'HTTP_' + k: v for k, v in headers.items()})
        setup_testing_defaults(env)
        response = []
        self.staged.clear()
        it = self.dav(env, lambda status, fields, exc_info=None: response.extend([int(status[:3]), dict(fields)]))
        try:
            body = b''.join(it)
        finally:
            it.close()
        self.assertEqual(list(Path(self.app.download_dir).iterdir()), [])
        self.assertEqual((self.app.budget.active, self.app.budget.reserved), (0, 0))
        status, fields = response
        return status, fields, body

    def partial(self, spec, start, end, command='get-range', **headers):
        status, fields, body = self.request(RANGE=spec, **headers)
        self.assertEqual(status, 206, body[:200])
        self.assertEqual(fields['Content-Range'], f'bytes {start}-{end}/{len(self.data)}')
        self.assertEqual(fields['ETag'], self.etag)
        self.assertEqual(int(fields['Content-Length']), end - start + 1)
        self.assertEqual(body, self.data[start:end + 1])
        (cmd, size, report), = self.staged
        self.assertEqual((cmd, size), (command, len(body) if command == 'get-range' else len(self.data)))
        return report

    def test_indexed_and_missing_index(self):
        report = self.partial('bytes=65535-65536', 65535, 65536, IF_RANGE=self.etag)
        self.assertEqual(report['range_verification'], 'blocks-v1')
        self.assertLess(report['object_bytes_read'], len(self.data))
        n = len(self.data)
        self.partial(f'bytes={n-1}-', n-1, n-1)
        self.partial('bytes=0-68000', 0, 68000)
        tree, = (self.root / 'state/range-v1').rglob('*.tree')
        tree.unlink()
        tree.with_suffix('.root').unlink()
        report = self.partial('bytes=-1', n-1, n-1)
        self.assertEqual((report['range_verification'], report['object_bytes_read']), ('whole-sha256', n))
        self.assertEqual(self.partial('bytes=-1', n-1, n-1)['range_verification'], 'blocks-v1')

    def test_vendor_conditional_decisions(self):
        self.cli.run('setattrs', self.dir, 'file', 'file', '-1:-1:1600000000000000000', '')
        status, fields, body = self.request('HEAD', RANGE='bytes=7-11')
        self.assertEqual((status, body, self.staged), (206, b'', []))
        self.partial('bytes=7-11', 7, 11, IF_RANGE=fields['Last-Modified'], IF=f'([{self.etag}])')
        for headers in ({}, {'RANGE': 'bytes=7-11', 'IF_RANGE': '"obsolete"'},
                        {'RANGE': 'bytes=7-11', 'IF_RANGE': 'Sun, 01 Jan 1995 00:00:00 GMT'}):
            with self.subTest(headers=headers):
                status, fields, body = self.request(**headers)
                self.assertEqual((status, fields.get('Content-Range')), (200, None))
                self.assertEqual(body, self.data)
                self.assertEqual([s[:2] for s in self.staged], [('get', len(self.data))])
        for header, value, want in [('IF_NONE_MATCH', self.etag, 304), ('IF_MATCH', '"old"', 412),
                                    ('IF', '([invalid])', 412)]:
            with self.subTest(header=header):
                self.assertEqual(self.request(RANGE='bytes=0-1', **{header: value})[0], want)
                self.assertFalse(self.staged)

    def test_vendor_multipart_and_invalid_range(self):
        # WsgiDAV picks one of the intervals, not a multipart response; its parser is lenient.
        self.partial('bytes=0-2,8-12', 8, 12, 'get')
        self.partial('garbage=7-9', 7, 9, 'get')
        for spec in ('bytes=bad', 'bytes=999999-'):
            self.assertEqual(self.request(RANGE=spec)[0], 416)
            self.assertFalse(self.staged)

    def test_empty_file_and_interrupted_stream(self):
        env = dict(REQUEST_METHOD='GET', SCRIPT_NAME='', PATH_INFO='/share/file', HTTP_RANGE='bytes=100-20000')
        setup_testing_defaults(env)
        it = self.dav(env, lambda *args: None)
        try:
            self.assertEqual(next(it), self.data[100:100+8192])
            self.assertEqual(self.app.budget.active, 1)
        finally:
            it.close()  # client disconnected midway through the verified response
        self.assertEqual(list(Path(self.app.download_dir).iterdir()), [])
        self.assertEqual((self.app.budget.active, self.app.budget.reserved), (0, 0))
        self.source.write_bytes(b'')
        self.put()
        status, fields, body = self.request(RANGE='bytes=0-1')
        self.assertEqual((status, fields.get('Content-Range'), body), (200, None, b''))
        self.assertEqual([s[:2] for s in self.staged], [('get', 0)])

    def test_reject_changed_snapshot_and_corrupt_stage(self):
        for headers in ({'RANGE': 'bytes=3-17'}, {}):
            for replacement in (self.data, self.data[::-1], b'short'):
                with self.subTest(headers=headers, size=len(replacement)):
                    self.source.write_bytes(self.data)
                    self.put()
                    original = self.cli.run

                    def race(command, *args, **kwargs):
                        if command in ('get', 'get-range'):
                            self.source.write_bytes(replacement)
                            self.run_cli('put', self.dir, 'file', str(self.source))
                        return original(command, *args, **kwargs)

                    with patch.object(self.cli, 'run', race):
                        status, fields, _ = self.request(**headers)
                    self.assertEqual((status, fields.get('Content-Range')), (409, None))
        original = self.cli.run

        def corrupt(command, *args, **kwargs):
            report = original(command, *args, **kwargs)
            if command == 'get-range':
                Path(args[2]).write_bytes(b'XX')
            return report

        with patch.object(self.cli, 'run', corrupt):
            self.assertEqual(self.request(RANGE='bytes=0-1')[0], 500)

    def test_transfer_cap_and_budget_failure_cleanup(self):
        with patch.object(self.provider, 'transfer_limit', return_value=8192):
            for headers in ({}, {'RANGE': 'bytes=0-1'}):
                self.assertEqual(self.request(**headers)[0], 507)
        self.app.budget.max_transfers = 0
        self.assertEqual(self.request(RANGE='bytes=-1')[0], 503)

    def test_children_are_indexed_per_request_and_invalidated_on_write(self):
        names = {'file'} | {f'f{i}' for i in range(32)}
        for name in sorted(names - {'file'}):
            self.cli.run('folder-create', self.dir, name)
        probes = browses = 0

        class Entry(dict):
            def get(self, key, *args):
                nonlocal probes
                probes += key == 'name'
                return super().get(key, *args)

        def count(command, *args, **kwargs):
            nonlocal browses
            report = self.run_cli(command, *args, **kwargs)
            if command == 'browse':
                browses += 1
                report['entries'] = [Entry(e) for e in report['entries']]
            return report

        with patch.object(self.cli, 'run', count):
            status, _, xml = self.request('PROPFIND', '/share/', DEPTH='1')
            self.assertEqual(status, 207)
            hrefs = {e.text.rstrip('/') for e in ElementTree.fromstring(xml).iter('{DAV:}href')}
            self.assertEqual(hrefs, {'/share'} | {'/share/' + name for name in names})
            self.assertEqual(browses, 1)
            self.assertLessEqual(probes, 4 * len(names))  # not one sibling scan per href
            env = {'wsgidav.provider': self.provider}
            parent = self.provider.get_resource_inst('/share', env)
            self.assertIsNone(parent.get_member('new'))
            self.assertEqual(browses, 2)  # new request, fresh snapshot
            child = parent.create_collection('new')
            self.assertIn('new', parent.get_member_names())
            child.delete()
            self.assertIsNone(parent.get_member('new'))


if __name__ == '__main__':
    unittest.main()

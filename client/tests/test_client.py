#!/usr/bin/env python3
"""Scratch-only HTTP tests; the fixture helper never creates an OS mount."""
import hashlib
import http.client
import http.server
import json
import os
from pathlib import Path
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from urllib.parse import quote, urlencode

WEBKIT = os.environ.get('OKDISK_TEST_WEBKIT')
BIN = Path(sys.argv.pop(1)).resolve() if len(sys.argv) > 1 else Path('build/okdisk-client').resolve()
ROOT = Path(__file__).resolve().parents[2]
WEB_THEME = ROOT / 'linux/service/okdisk_service/static/app.css'
DIR = '0123456789abcdef' * 2
PREFIX = '/v1/dirs/' + DIR
DATA = bytes(range(256)) * 512
SHA = hashlib.sha256(DATA).hexdigest()
HELPER = r'''
import ctypes, json, os, sys, time
args = sys.argv[1:]
assert args[::2] == ['--host', '--port', '--dir', '--path', '--mountpoint', '--managed-by'], args
class Lease(ctypes.Structure):
    _fields_ = [("magic", ctypes.c_char * len(b"okdisk-fskit-lease-v1\0")),
                ("host", ctypes.c_char * 46), ("dir", ctypes.c_char * 33),
                ("path", ctypes.c_char * 1025), ("name", ctypes.c_char * 72),
                ("token", ctypes.c_char * 33), ("source", ctypes.c_char * 47),
                ("fsid", ctypes.c_int32 * 2), ("dev", ctypes.c_uint64),
                ("ino", ctypes.c_uint64), ("port", ctypes.c_uint),
                ("request", ctypes.c_uint8), ("status", ctypes.c_uint8), ("acknowledged", ctypes.c_uint8)]
assert os.fstat(0).st_size == ctypes.sizeof(Lease)
lease = Lease.from_buffer_copy(os.pread(0, ctypes.sizeof(Lease), 0))
with open(os.environ['OKDISK_TEST_ARGV'], 'w') as f:
    json.dump(args, f)
path = args[7]
def report(status, generation=0):
    os.pwrite(0, bytes([status, generation]), Lease.status.offset)
def stop_if_requested():
    request, = os.pread(0, 1, Lease.request.offset)
    if request:
        with open(os.environ['OKDISK_TEST_STOP'], 'w') as f:
            f.write(str(os.getpid()))
        if path == 'dirty' and request == 1:
            report(4, request)
            return
        report(7, request)
        sys.exit(0)
if path == 'fail':
    print('fixture refused mount', file=sys.stderr)
    report(5)
    sys.exit(1)
if path == 'runtime':
    print('fixture: no .dylib found', file=sys.stderr)
    report(6)
    sys.exit(3)
if path == 'protocol':
    print('READY ' + '0' * 32, flush=True)
elif path not in ('silent', 'dirty'):
    while not os.path.exists(os.environ['OKDISK_TEST_GATE']):
        stop_if_requested()
        time.sleep(0.03)
    sys.stdout.write('REA'); sys.stdout.flush()
    time.sleep(0.05)
    sys.stdout.write('DY ' + lease.token.decode() + '\n'); sys.stdout.flush()
    report(1)
while True:
    stop_if_requested()
    time.sleep(0.03)
'''


class Upstream(http.server.BaseHTTPRequestHandler):
    protocol_version = 'HTTP/1.1'

    def log_message(self, *_):
        pass

    def send_data(self, status, kind, body, size=None, headers=None):
        self.send_response(status)
        self.send_header('Content-Type', kind)
        self.send_header('Content-Length', str(len(body) if size is None else size))
        self.send_header('Connection', 'close')
        self.send_header('Cache-Control', 'public, max-age=9999')
        for key, value in (headers or {}).items():
            self.send_header(key, value)
        self.end_headers()
        try:
            self.wfile.write(body)
        except (BrokenPipeError, ConnectionResetError):
            pass
        self.close_connection = True

    def j(self, result, status=200, headers=None):
        self.send_data(status, 'application/json; charset=utf-8', json.dumps(result).encode(), headers=headers)

    def do_GET(self):
        self.server.requests.append((self.path, dict(self.headers)))
        if self.path == '/v1/health':
            self.j({'ok': True})
        elif self.path == '/v1/dirs':
            self.j({'dirs': [{'id': DIR, 'name': self.server.share_name, 'replicas': 2}]})
        elif self.path == PREFIX + '/browse?path=nested%2Fcaf%C3%A9%20%2B%25':
            self.j({'dir': DIR, 'path': 'nested/café +%', 'entries': [{'name': 'a #%.bin',
                'path': 'nested/café +%/a #%.bin', 'kind': 'file', 'size': len(DATA)}]})
        elif self.path == PREFIX + '/browse?path=':
            self.j({'dir': DIR, 'path': '', 'entries': [{'name': 'nested', 'path': 'nested', 'kind': 'folder'}]})
        elif self.path == PREFIX + '/files':
            self.j({'files': []})
        elif self.path.startswith(PREFIX + '/files/'):
            case = self.path.split('/')[-1]
            if case == 'gone':
                self.j({'error': 'not_found'}, 404)
                return
            if case == 'busy':
                self.j({'error': 'busy'}, 503, {'Retry-After': '7'})
                return
            if case == 'redirect':
                self.j({}, 302, {'Location': '/api/admin'})
                return
            data = b'' if case == 'empty' else DATA
            digest = hashlib.sha256(data).hexdigest()
            if case == 'bad-digest':
                digest = 'f' * 64
            headers = {'X-OKDisk-Generation': '72', 'X-OKDisk-Degraded': '1',
                       'X-OKDisk-Latest-Unknown': '1', 'Content-Disposition': 'inline',
                       'Set-Cookie': 'upstream=bad'}
            if case != 'no-digest':
                headers['X-Content-SHA256'] = digest
            size = len(data) + 10 if case == 'truncated' else 1024 ** 3 + 1 if case == 'oversize' else len(data)
            self.send_data(200, 'application/octet-stream', data, size, headers)
        else:
            self.j({'error': 'not_found'}, 404)


class UpstreamV6(http.server.ThreadingHTTPServer):
    address_family = socket.AF_INET6


def reserve_port():
    with socket.socket() as s:
        s.bind(('127.0.0.1', 0))
        return s.getsockname()[1]


class ClientTest(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory(prefix='okdisk-client-test-')
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name).resolve()
        self.client = self.root / 'okdisk-client'
        self.helper = self.root / 'okdisk-mount'
        self.record = self.root / 'argv.json'
        self.gate = self.root / 'gate'
        self.stopped = self.root / 'stopped'
        self.state = self.root / 'private-state'
        self.env = dict(os.environ, OKDISK_TEST_ARGV=str(self.record), OKDISK_TEST_GATE=str(self.gate),
                        OKDISK_TEST_STOP=str(self.stopped))
        shutil.copy2(BIN, self.client)
        self.port = reserve_port()
        self.origin = f'http://127.0.0.1:{self.port}'
        self.fake = self.upstream()
        volume_root = Path(subprocess.check_output(['/usr/bin/getconf', 'DARWIN_USER_TEMP_DIR'],
                                                  text=True).strip()).resolve()
        volume_root /= 'okdisk-fskit-' + hashlib.sha256(os.fsencode(self.helper)).hexdigest()
        self.volume_root = volume_root
        self.addCleanup(lambda: volume_root.rmdir() if volume_root.exists() else None)
        self.start()

    def upstream(self, ipv6=False):
        s = (UpstreamV6 if ipv6 else http.server.ThreadingHTTPServer)(('::1' if ipv6 else '127.0.0.1', 0), Upstream)
        s.requests = []
        s.share_name = '<test share>'
        t = threading.Thread(target=s.serve_forever, daemon=True)
        t.start()
        self.addCleanup(s.server_close)
        self.addCleanup(s.shutdown)
        return s

    def start(self):
        self.proc = subprocess.Popen([self.client, '--port', str(self.port), '--state', self.state],
                                     cwd=self.root, env=self.env, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        self.addCleanup(self.stop, self.proc)
        end = time.monotonic() + 4
        while True:
            try:
                status, _, raw = self.request('/ui/config')
                if status == 200:
                    self.token = json.loads(raw)['token']
                    return
            except OSError:
                pass
            if self.proc.poll() is not None:
                self.fail(f'client did not start: {self.proc.communicate()}')
            self.assertLess(time.monotonic(), end, 'client did not listen')
            time.sleep(.03)

    def stop(self, proc):
        if proc.poll() is None:
            proc.terminate()
        stdout, stderr = proc.communicate(timeout=16)
        self.assertEqual(proc.returncode, 0, (stdout, stderr))

    def request(self, path, method='GET', body=None, headers=None):
        conn = http.client.HTTPConnection('127.0.0.1', self.port, timeout=5)
        try:
            conn.request(method, path, body=body, headers=headers or {})
            response = conn.getresponse()
            return response.status, {k.lower(): v for k, v in response.getheaders()}, response.read()
        finally:
            conn.close()

    def get(self, path, expected=200):
        status, headers, raw = self.request(path)
        self.assertEqual(status, expected, raw[:400])
        self.assertIn('no-store', headers['cache-control'])
        return json.loads(raw)

    def post(self, path, fields, expected=200, headers=None):
        defaults = {'Origin': self.origin, 'X-OKDisk-UI-Token': self.token,
                    'Content-Type': 'application/x-www-form-urlencoded; charset=UTF-8',
                    'Sec-Fetch-Site': 'same-origin'}
        defaults.update(headers or {})
        status, _, raw = self.request(path, 'POST', urlencode(fields), defaults)
        self.assertEqual(status, expected, raw)
        return json.loads(raw)

    def configure(self, host='127.0.0.1', port=None):
        return self.post('/ui/config', {'host': host, 'port': self.fake.server_address[1] if port is None else port})

    def install_helper(self):
        self.helper.write_text('#!' + sys.executable + '\n' + HELPER)
        self.helper.chmod(0o700)

    def mount(self, path='', name=None, expected=202):
        fields = {'dir': DIR, 'path': path}
        if name is not None:
            fields['name'] = name
        return self.post('/ui/mounts', fields, expected)

    def current(self, id):
        return next(m for m in self.get('/ui/mounts')['mounts'] if m['id'] == id)

    def await_state(self, id, wanted):
        end = time.monotonic() + 4
        while True:
            m = self.current(id)
            if m['status'] == wanted:
                return m
            self.assertLess(time.monotonic(), end, m)
            time.sleep(.03)

    def test_embedded_resources_and_atomic_persistence(self):
        self.assertEqual(self.get('/v1/dirs', 503)['error'], 'not_configured')
        for path, source, mime in [
            ('/', BIN.parent / 'client-obj/index.html', 'text/html; charset=utf-8'),
            ('/app.js', BIN.parent / 'client-obj/app.js', 'text/javascript; charset=utf-8'),
            ('/style.css', WEB_THEME, 'text/css; charset=utf-8'),
        ]:
            status, headers, raw = self.request(path)
            self.assertEqual(status, 200)
            self.assertEqual(raw, source.read_bytes())
            self.assertEqual(headers['content-type'], mime)
            if path == '/':
                self.assertIn(b'href="/style.css"', raw)
                self.assertIn(b'src="/app.js"', raw)
                self.assertEqual(headers['referrer-policy'], 'same-origin')
            self.assertIn('frame-ancestors', headers['content-security-policy'])
        for bad in ('example.com', 'localhost.', 'https://localhost', '0.0.0.0', '127.000.0.1'):
            self.post('/ui/config', {'host': bad, 'port': self.fake.server_address[1]}, 400)
        for host in ('127.0.0.1', 'localhost'):
            self.post('/ui/config', {'host': host, 'port': self.port}, 400)
        self.assertEqual(self.configure('LOCALHOST')['host'], '127.0.0.1')
        f = self.state / 'endpoint'
        self.assertEqual(f.read_text(), f'127.0.0.1\n{self.fake.server_address[1]}\n')
        self.assertEqual(f.stat().st_mode & 0o777, 0o600)
        self.assertEqual((self.state.stat().st_mode & 0o777), 0o700)
        old_token = self.token
        self.stop(self.proc)
        self.start()
        self.assertNotEqual(self.token, old_token)
        config = self.get('/ui/config')
        self.assertEqual((config['host'], config['port']), ('127.0.0.1', self.fake.server_address[1]))
        self.assertEqual(self.get('/v1/health'), {'ok': True})

    def test_allowlisted_gets_fetch_fresh_immediate_entries(self):
        self.configure()
        self.assertEqual(self.get('/v1/dirs')['dirs'][0]['name'], '<test share>')
        self.fake.share_name = 'new name'
        self.assertEqual(self.get('/v1/dirs')['dirs'][0]['name'], 'new name')
        self.assertEqual(self.get(PREFIX + '/browse')['entries'][0]['name'], 'nested')
        self.assertEqual(self.get(PREFIX + '/browse?path=%2Fnested%2Fcaf%C3%A9+%2B%25%2F')['entries'][0]['name'], 'a #%.bin')
        self.assertEqual(self.get(PREFIX + '/files'), {'files': []})
        headers = self.fake.requests[-1][1]
        self.assertEqual(headers['Host'], '127.0.0.1:' + str(self.fake.server_address[1]))
        self.assertNotIn('Origin', headers)
        self.assertNotIn('X-OKDisk-UI-Token', headers)
        before = len(self.fake.requests)
        cases = [('/api/listener', 'GET', 404), ('/admin/files/v1/dirs', 'GET', 404),
                 (PREFIX + '/browse', 'POST', 405), (PREFIX + '/bin', 'POST', 404),
                 (PREFIX + '/browse?path=a&path=b', 'GET', 400),
                 (PREFIX + '/browse?path=%FF', 'GET', 400), (PREFIX + '/files/%2e%2e/a', 'GET', 400),
                 (PREFIX + '/files/a%2Fb', 'GET', 400), (PREFIX + '/files/%00a', 'GET', 400),
                 (PREFIX + '/files/%', 'GET', 400), ('/v1/dirs/invalid/browse', 'GET', 400)]
        for url, method, expected in cases:
            with self.subTest(url=url, method=method):
                status, headers, _ = self.request(url, method)
                self.assertEqual(status, expected)
                if expected == 405:
                    self.assertEqual(headers['allow'], 'GET')
        self.assertEqual(len(self.fake.requests), before)

    def test_downloads_are_verified_and_errors_never_return_file_bytes(self):
        self.configure()
        test_file = PREFIX + '/files/' + quote('nested/café +%/a #%.bin')
        status, headers, data = self.request(test_file)
        self.assertEqual((status, data), (200, DATA))
        self.assertEqual(headers['x-content-sha256'], SHA)
        self.assertEqual(headers['x-okdisk-generation'], '72')
        self.assertEqual(headers['x-okdisk-degraded'], '1')
        self.assertEqual(headers['x-okdisk-latest-unknown'], '1')
        self.assertEqual(headers['content-disposition'], "attachment; filename*=UTF-8''a%20%23%25.bin")
        self.assertNotIn('set-cookie', headers)
        self.assertIn('no-store', headers['cache-control'])
        self.assertEqual(self.request(PREFIX + '/files/empty')[2], b'')
        for error, status in [('bad-digest', 502), ('no-digest', 502), ('truncated', 502), ('oversize', 413),
                              ('gone', 404), ('busy', 503), ('redirect', 502)]:
            with self.subTest(error=error):
                code, headers, payload = self.request(PREFIX + '/files/' + error)
                self.assertEqual(code, status)
                self.assertIn('error', json.loads(payload))
                self.assertNotIn('content-disposition', headers)
                self.assertNotIn('location', headers)
                if error == 'busy':
                    self.assertEqual(headers.get('retry-after'), '7')
        self.assertFalse(list(self.state.glob('.transfer-*')))
        self.fake.shutdown()
        self.fake.server_close()
        self.assertEqual(self.get('/v1/health', 502)['error'], 'upstream_unavailable')

    @unittest.skipUnless(WEBKIT, 'run make -f client/client.mk test-browser for the WebKit test')
    def test_browser_settings_save(self):
        for ui_host, setting in [('localhost', '127.0.0.1'), ('127.0.0.1', 'localhost')]:
            with self.subTest(ui_host=ui_host):
                fake = self.upstream()
                port = fake.server_address[1]
                result = subprocess.run([WEBKIT, f'http://{ui_host}:{self.port}/', setting, str(port)],
                                        capture_output=True, text=True, cwd=self.root, timeout=30)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertEqual(result.stdout.splitlines()[-1], fake.share_name)
                config = self.get('/ui/config')
                self.assertEqual((config['host'], config['port']), ('127.0.0.1', port))
                expected_headers = {'Host': f'127.0.0.1:{port}', 'Accept': 'application/json',
                                    'Accept-Encoding': 'identity', 'Cache-Control': 'no-cache', 'Connection': 'close'}
                self.assertEqual(fake.requests, [(path, expected_headers)
                                 for path in ('/v1/dirs', PREFIX + '/browse?path=')])

    def test_browser_guards_bind_mutations(self):
        for headers, expected in [({'Host': f'not-local:{self.port}'}, 421), ({'Host': '127.0.0.1:1'}, 421),
                                  ({'Origin': 'http://external.invalid'}, 403), ({'Origin': 'null'}, 403),
                                  ({'Sec-Fetch-Site': 'same-site'}, 403), ({'Sec-Fetch-Site': 'cross-site'}, 403),
                                  ({'Host': f'localhost:{self.port}'}, 200)]:
            status, received, _ = self.request('/ui/config', headers=headers)
            self.assertEqual(status, expected, headers)
            self.assertNotIn('access-control-allow-origin', received)
        fields = {'host': '127.0.0.1', 'port': self.fake.server_address[1]}
        for headers in [{'X-OKDisk-UI-Token': 'bad'}, {'Origin': f'http://localhost:{self.port}'},
                        {'Origin': 'null'}, {'Origin': 'http://external.invalid'}, {'Sec-Fetch-Site': 'cross-site'}]:
            self.post('/ui/config', fields, 403, headers)
        self.assertEqual(self.request('/ui/config', 'POST', urlencode(fields), {'X-OKDisk-UI-Token': self.token})[0], 403)
        self.assertEqual(self.request('/ui/config', 'OPTIONS')[0], 405)
        self.assertEqual(self.get('/ui/config')['port'], 0)
        self.assertFalse(self.fake.requests)

    def test_mount_owns_named_point_and_refuses_false_readiness(self):
        self.configure('localhost')
        self.install_helper()
        path = '/some/with space; &/é/'
        r = self.mount(path, '../fancy ./ name: 2')
        self.assertEqual(r['status'], 'starting')
        m = self.await_state(r['id'], 'starting')
        self.assertEqual(m['path'], 'some/with space; &/é')
        point = Path(m['mountpoint'])
        self.assertRegex(m['volume_name'], r'^OKDisk - fancy name 2 - [0-9a-f]{16}$')
        self.assertEqual(point.name, m['volume_name'])
        self.assertEqual(point.stat().st_mode & 0o777, 0o700)
        self.mount(m['path'], 'different hint', expected=409)
        self.gate.touch()
        end = time.monotonic() + 3
        while not self.record.exists():
            self.assertLess(time.monotonic(), end)
            time.sleep(.03)
        self.assertEqual(json.loads(self.record.read_text()), [
            '--host', '127.0.0.1', '--port', str(self.fake.server_address[1]), '--dir', DIR,
            '--path', m['path'], '--mountpoint', str(point), '--managed-by', str(self.proc.pid)])
        # The stub sent READY but hasn't mounted anything. It is never accepted.
        time.sleep(.30)
        self.assertEqual(self.current(m['id'])['status'], 'starting')
        self.assertEqual(self.post('/ui/unmount', {'id': m['id']}, 202)['status'], 'stopping')
        self.await_state(m['id'], 'stopped')
        self.assertFalse(point.exists())
        self.assertTrue(self.stopped.exists())
        self.post('/ui/unmount', {'id': m['id']})
        # A failed launch/cancel does not keep claiming this selection across restart.
        self.stop(self.proc)
        self.start()
        self.assertFalse(self.get('/ui/mounts')['mounts'])
        r = self.mount()
        self.await_state(r['id'], 'starting')
        self.stop(self.proc)

    def test_mount_rejects_local_path_and_surfaces_helper_failures(self):
        self.configure()
        self.post('/ui/mounts', {'dir': DIR, 'path': '', 'mountpoint': str(self.root)}, 400)
        self.post('/ui/mounts', {'dir': DIR}, 400)
        self.post('/ui/mounts', [('dir', DIR), ('path', ''), ('name', 'a'), ('name', 'b')], 400)
        self.mount(expected=502)
        self.assertIn('Could not start sibling', self.get('/ui/mounts')['mounts'][0]['message'])
        self.install_helper()
        r = self.mount('fail')
        m = self.await_state(r['id'], 'failed')
        self.assertIn('fixture refused mount', m['diagnostic'])
        self.assertFalse(Path(m['mountpoint']).exists())
        r = self.mount('protocol')
        self.assertIn('Unexpected native helper', self.await_state(r['id'], 'failed')['message'])
        r = self.mount('silent')
        self.await_state(r['id'], 'starting')
        self.post('/ui/unmount', {'id': r['id']}, 202)
        end = time.monotonic() + 4
        while True:
            m = self.current(r['id'])
            if m['status'] in ('failed', 'stopped'):
                break
            self.assertEqual(m['status'], 'stopping')
            self.assertLess(time.monotonic(), end)
            time.sleep(.03)
        self.assertFalse(Path(m['mountpoint']).exists())

    def test_missing_runtime_and_dirty_eject_have_distinct_status(self):
        self.configure()
        self.install_helper()
        missing = self.mount('runtime')
        m = self.await_state(missing['id'], 'failed')
        self.assertIn('macfuse.github.io', m['message'])
        self.assertFalse(m['can_eject'])
        pending = self.mount('dirty')
        self.await_state(pending['id'], 'starting')
        self.post('/ui/unmount', {'id': pending['id']}, 202)
        m = self.await_state(pending['id'], 'failed')
        self.assertIn('Writes are not confirmed', m['message'])
        self.assertTrue(m['can_eject'])
        self.assertTrue(Path(m['mountpoint']).is_dir())
        self.post('/ui/unmount', {'id': pending['id']}, 202)
        self.await_state(pending['id'], 'stopped')

    def test_legacy_namespace_left_alone(self):
        self.stop(self.proc)
        legacy = self.volume_root.with_name(self.volume_root.name.replace('okdisk-fskit-', 'okdisk-native-'))
        legacy.mkdir(mode=0o700)
        self.addCleanup(shutil.rmtree, legacy)
        slot = legacy / ('f' * 64)
        slot.mkdir(mode=0o700)
        lease = slot / 'lease'
        lease.write_bytes(b'okdisk-native-volume-v1\0' + bytes(2048))
        lease.chmod(0o600)
        before = lease.read_bytes()
        self.start()
        self.assertFalse(self.get('/ui/mounts')['mounts'])
        self.configure()
        self.install_helper()
        pending = self.mount('silent')
        self.post('/ui/unmount', {'id': pending['id']}, 202)
        self.await_state(pending['id'], 'stopped')
        self.assertEqual(lease.read_bytes(), before)

    def test_ipv6_numeric_upstream(self):
        try:
            fake = self.upstream(ipv6=True)
        except OSError as e:
            self.skipTest(str(e))
        self.configure('::1', fake.server_address[1])
        self.assertEqual(self.get('/v1/health'), {'ok': True})
        self.assertEqual(fake.requests[-1][1]['Host'], f'[::1]:{fake.server_address[1]}')


if __name__ == '__main__':
    unittest.main(verbosity=2)

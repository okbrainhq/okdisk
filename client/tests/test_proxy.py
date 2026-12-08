#!/usr/bin/env python3
"""Scratch tests for the loopback public file proxy (fixture or real daemon/core)."""
import argparse
import hashlib
import http.client
import http.server
import json
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from urllib.parse import quote, urlencode

ROOT = Path(__file__).resolve().parents[2]
DIR = '0123456789abcdef' * 2
PREFIX = '/v1/dirs/' + DIR
FILE = PREFIX + '/files/caf%C3%A9/a%23%25.bin'
BLOCK = bytes(range(256)) * 256
BINARY = BLOCK * 65 + b'\x00\xff\r\n\r\nend'  # >4 MiB; includes NULs, all octets and header-like bytes


def request(port, method, path, body=None, headers=None):
    conn = http.client.HTTPConnection('127.0.0.1', port, timeout=8)
    try:
        conn.request(method, path, body, headers or {})
        response = conn.getresponse()
        return response.status, dict((k.lower(), v) for k, v in response.getheaders()), response.read()
    finally:
        conn.close()


def free_port():
    with socket.socket() as sock:
        sock.bind(('127.0.0.1', 0))
        return sock.getsockname()[1]


class ProxyHarness:
    def setUp(self):
        scratch = tempfile.TemporaryDirectory(prefix='okdisk-proxy-')
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name).resolve()
        self.port = free_port()
        self.origin = f'http://127.0.0.1:{self.port}'
        self.client = self.launch('client', [BIN, '--state', self.root / 'client-state', '--port', str(self.port)])
        self.wait_for(lambda: self.listening(self.port), 'loopback client', self.client)
        self.token = self.json('GET', '/ui/config')['token']
        self.guard = {'Origin': self.origin, 'Sec-Fetch-Site': 'same-origin', 'X-OKDisk-UI-Token': self.token}

    def launch(self, name, argv):
        output = (self.root / f'{name}.log').open('w+')
        self.addCleanup(output.close)
        proc = subprocess.Popen(argv, cwd=self.root, stdin=subprocess.DEVNULL, stdout=output, stderr=output)

        def stop():
            if proc.poll() is None:
                proc.terminate()
            try:
                proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait(timeout=5)
                raise
        self.addCleanup(stop)
        proc.logfile = output
        return proc

    def wait_for(self, probe, what, proc=None):
        deadline = time.monotonic() + 8
        while time.monotonic() < deadline:
            if proc is not None and proc.poll() is not None:
                proc.logfile.seek(0)
                self.fail(proc.logfile.read())
            if probe():
                return
            time.sleep(.02)
        self.fail(f'timed out waiting for {what}')

    @staticmethod
    def listening(port):
        try:
            with socket.create_connection(('127.0.0.1', port), timeout=.2):
                return True
        except OSError:
            return False

    def json(self, method, path, body=None, status=200, headers=None):
        sent = dict(self.guard) if method != 'GET' else {}
        sent.update(headers or {})
        if isinstance(body, dict):
            sent['Content-Type'] = 'application/json; charset=utf-8'
            body = json.dumps(body).encode()
        elif isinstance(body, bytes):
            sent['Content-Type'] = 'application/octet-stream'
        actual, received, raw = request(self.port, method, path, body, sent)
        self.assertEqual(actual, status, raw[:300])
        self.assertEqual(received['content-type'], 'application/json; charset=utf-8')
        self.assertIn('no-store', received['cache-control'])
        return json.loads(raw)

    def configure(self, port):
        form = urlencode({'host': '127.0.0.1', 'port': port})
        got = self.json('POST', '/ui/config', form, headers={'Content-Type': 'application/x-www-form-urlencoded'})
        self.assertEqual(got['port'], port)

    def partial(self, path, body=BLOCK, length=3 * len(BLOCK), extra=''):
        sock = socket.create_connection(('127.0.0.1', self.port), timeout=6)
        self.addCleanup(sock.close)
        headers = ''.join(f'{key}: {value}\r\n' for key, value in self.guard.items())
        sock.sendall((f'PUT {path} HTTP/1.1\r\nHost: 127.0.0.1:{self.port}\r\n{headers}'
                      f'Content-Type: application/octet-stream\r\nContent-Length: {length}\r\n{extra}\r\n').encode() + body)
        return sock

    def response(self, sock, status):
        with http.client.HTTPResponse(sock) as response:
            response.begin()
            raw = response.read()
            self.assertEqual(response.status, status, raw)
            return response.headers, json.loads(raw)


class Fixture(http.server.BaseHTTPRequestHandler):
    protocol_version = 'HTTP/1.1'

    def log_message(self, *_):
        pass

    def handle_public(self):
        self.close_connection = True
        server = self.server
        server.requests.append((self.command, self.path, {k.lower(): v for k, v in self.headers.items()}))
        if self.command == 'GET' and self.path in server.downloads:
            status, headers, body = server.downloads[self.path]
            self.send_response(status)
            for k, v in headers:
                self.send_header(k, v)
            self.end_headers()
            try:
                if server.release_download is not None:
                    self.wfile.write(body[:32])
                    if not server.release_download.wait(5):
                        return
                    body = body[32:]
                self.wfile.write(body)
            except (BrokenPipeError, ConnectionResetError):
                pass  # The proxy may reject the headers and close before consuming bytes.
            return
        if self.path.endswith('/refused') or self.path.endswith('/redirect'):
            status = 503 if self.path.endswith('/refused') else 307
            self.reply(status, {'error': 'catalog_outcome_unknown', 'generation': 19},
                       {'Retry-After': '7', 'Location': '/admin/bin', 'Set-Cookie': 'x=y',
                        'Access-Control-Allow-Origin': '*', 'X-Arbitrary': 'not forwarded'})
            return
        length = int(self.headers.get('Content-Length', '0'))
        if self.path in server.started:
            chunk = self.rfile.read(len(BLOCK))
            server.started[self.path].set()
            if self.path.endswith('/network-drop'):
                self.connection.shutdown(socket.SHUT_RDWR)
                return
            rest = self.rfile.read(length - len(chunk))
            server.cancellations.append((self.path, len(chunk) + len(rest)))
            if len(chunk) + len(rest) != length:
                return
        else:
            body = self.rfile.read(length)
            server.bodies.append(body)
            if self.path.endswith('/partial-response'):
                self.reply(201, {'ok': True}, extra_length=100)
                return
        self.reply(201 if self.command in ('POST', 'PUT') else 200, {'ok': True})

    def reply(self, status, payload, headers=None, extra_length=0):
        body = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header('Content-Type', 'application/json')
        self.send_header('Content-Length', str(len(body) + extra_length))
        self.send_header('Connection', 'close')
        for k, v in (headers or {}).items():
            self.send_header(k, v)
        self.end_headers()
        self.wfile.write(body)

    do_GET = do_POST = do_PATCH = do_DELETE = do_PUT = handle_public


class FixtureTests(ProxyHarness, unittest.TestCase):
    def setUp(self):
        super().setUp()
        server = self.server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Fixture)
        server.requests, server.bodies, server.cancellations = [], [], []
        server.downloads, server.release_download = {}, None
        server.started = {PREFIX + '/files/' + case: threading.Event() for case in ('network-drop', 'paused', 'paused2')}
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        self.configure(server.server_port)

    def file_reply(self, status, body, content_range=None, **overrides):
        headers = {'Content-Type': 'application/octet-stream', 'Content-Length': str(len(body)),
                   'X-Content-SHA256': hashlib.sha256(BINARY).hexdigest()}
        if content_range is not None:
            headers['Content-Range'] = content_range
        headers.update(overrides)
        self.server.downloads[FILE] = status, list(headers.items()), body

    def test_range_is_allowlisted_and_streamed_without_local_hashing(self):
        offset = 137
        body = BINARY[offset:offset + len(BLOCK)]
        interval = f'bytes {offset}-{offset + len(body) - 1}/{len(BINARY)}'
        self.file_reply(206, body, interval, **{'X-OKDisk-Generation': '19', 'Set-Cookie': 'x=y',
                        'Content-Disposition': 'inline; filename=wrong', 'Location': '/admin/bin',
                        'ETag': '"whole-object"', 'Access-Control-Allow-Origin': '*'})
        release = self.server.release_download = threading.Event()
        self.addCleanup(release.set)
        with socket.create_connection(('127.0.0.1', self.port), timeout=4) as sock:
            sock.sendall((f'GET {FILE} HTTP/1.1\r\nHost: 127.0.0.1:{self.port}\r\n'
                          f'Origin: {self.origin}\r\nSec-Fetch-Site: same-origin\r\n'
                          'rAnGe:  BYTES=00137-065672\t\r\nX-OKDisk-Admin: 1\r\n'
                          'Cookie: x=y\r\nAuthorization: hidden\r\nX-OKDisk-UI-Token: hidden\r\n'
                          'X-Noise: hidden\r\n\r\n').encode())
            with http.client.HTTPResponse(sock) as response:
                try:
                    response.begin()
                    self.assertEqual(response.status, 206)
                    self.assertEqual(response.getheader('Content-Range'), interval)
                    self.assertEqual(response.getheader('Content-Length'), str(len(body)))
                    self.assertEqual(response.getheader('Accept-Ranges'), 'bytes')
                    self.assertEqual(response.getheader('X-OKDisk-Generation'), '19')
                    self.assertEqual(response.getheader('Content-Disposition'), "attachment; filename*=UTF-8''a%23%25.bin")
                    for name in ('X-Content-SHA256', 'ETag', 'Set-Cookie', 'Location', 'Access-Control-Allow-Origin'):
                        self.assertIsNone(response.getheader(name))
                    self.assertEqual(response.read(32), body[:32])  # Upstream hasn't released the tail yet.
                finally:
                    release.set()
                self.assertEqual(response.read(), body[32:])
        self.assertEqual(self.server.requests, [('GET', FILE, {
            'host': f'127.0.0.1:{self.server.server_port}', 'accept': 'application/octet-stream, application/json',
            'accept-encoding': 'identity', 'connection': 'close', 'cache-control': 'no-cache',
            'range': f'bytes={offset}-{offset + len(body) - 1}',
        })])

    def test_unsupported_ranges_stay_on_verified_full_path(self):
        self.file_reply(200, BINARY)
        for headers in ({}, {'Range': 'items=0-10'}, {'Range': 'bytes=0-1,3-4'},
                        {'Range': 'bytes=0-9', 'If-Range': '"unmatched"'},
                        {'Range': 'bytes=0-9', 'Connection': 'keep-alive, rAnGe'}):
            with self.subTest(headers=headers):
                status, received, body = request(self.port, 'GET', FILE, headers=headers)
                self.assertEqual((status, body), (200, BINARY))
                self.assertEqual(received['x-content-sha256'], hashlib.sha256(BINARY).hexdigest())
                self.assertNotIn('content-range', received)
                self.assertNotIn('range', self.server.requests[-1][2])
                self.assertNotIn('if-range', self.server.requests[-1][2])
        with socket.create_connection(('127.0.0.1', self.port), timeout=6) as sock:
            sock.sendall((f'GET {FILE} HTTP/1.1\r\nHost: 127.0.0.1:{self.port}\r\n'
                          'Range: bytes=0-1\r\nrange: bytes=3-4\r\n\r\n').encode())
            with http.client.HTTPResponse(sock) as response:
                response.begin()
                self.assertEqual(response.read(), BINARY)
                self.assertEqual(response.status, 200)
                self.assertNotIn('range', self.server.requests[-1][2])
        self.assertEqual(self.json('GET', PREFIX + '/browse', headers={'Range': 'bytes=0-1'}), {'ok': True})
        self.assertNotIn('range', self.server.requests[-1][2])
        calls = len(self.server.requests)
        for headers, status in (({'Host': 'foreign.invalid'}, 421), ({'Origin': 'http://foreign.invalid'}, 403),
                                ({'Sec-Fetch-Site': 'cross-site'}, 403)):
            self.assertEqual(request(self.port, 'GET', FILE, headers=headers | {'Range': 'bytes=0-1'})[0], status)
        self.assertEqual(self.json('GET', '/admin/files' + FILE, status=404,
                                   headers={'Range': 'bytes=0-1', 'X-OKDisk-Admin': '1'})['error'], 'not_found')
        for bad in ('bytes=-', 'bytes=0- 1', 'bytes=0-18446744073709551616'):
            self.assertEqual(self.json('GET', FILE, status=400, headers={'Range': bad})['error'], 'invalid_range')
        self.assertEqual(len(self.server.requests), calls)
        # If an upstream ignores an allowed Range, the 200 still requires full SHA verification.
        self.file_reply(200, BINARY[:-1] + b'x')
        self.assertEqual(self.json('GET', FILE, status=502, headers={'Range': 'bytes=0-1'})['error'], 'verification_failed')
        self.assertEqual(self.server.requests[-1][2]['range'], 'bytes=0-1')

    def test_bad_range_responses_and_truncated_stream(self):
        headers = {'Range': 'bytes=2-4'}
        interval = 'bytes 2-4/9'
        cases = ((None, {}), ('bytes 3-5/9', {}), ('bytes 2-4/4', {}), (interval, {'Content-Length': '4'}),
                 (interval, {'Content-Encoding': 'gzip'}), (interval, {'Transfer-Encoding': 'chunked'}),
                 (interval, {'Content-Type': 'multipart/byteranges; boundary=x'}),
                 (interval, {'content-range': interval}), (interval, {'X-Content-SHA256': 'bad'}))
        for content_range, extras in cases:
            with self.subTest(content_range=content_range, extras=extras):
                self.file_reply(206, b'abc', content_range, **extras)
                self.assertEqual(self.json('GET', FILE, status=502, headers=headers)['error'], 'bad_upstream_response')
        self.file_reply(416, b'{}', 'bytes 2-4/9', **{'Content-Type': 'application/json'})
        self.assertEqual(self.json('GET', FILE, status=502, headers=headers)['error'], 'bad_upstream_response')
        self.file_reply(206, b'abc', interval)
        self.assertEqual(self.json('GET', FILE, status=502)['error'], 'bad_upstream_response')
        self.file_reply(206, b'ab', interval, **{'Content-Length': '3'})
        with self.assertRaises(http.client.IncompleteRead) as interrupted:
            request(self.port, 'GET', FILE, headers=headers)
        self.assertEqual(interrupted.exception.partial, b'ab')

    def test_public_write_matrix_and_synthesized_headers(self):
        cases = [
            ('POST', '/v1/dirs', {'name': 'test', 'replicas': 1}, 201),
            ('PATCH', PREFIX, {'name': 'new'}, 200), ('DELETE', PREFIX, None, 200),
            ('POST', PREFIX + '/folders', {'path': 'a'}, 201),
            ('PATCH', PREFIX + '/folders', {'path': 'a', 'new_path': 'b'}, 200),
            ('DELETE', PREFIX + '/folders', {'path': 'b'}, 200),
            ('PUT', FILE, BINARY, 201), ('PUT', FILE, b'', 201), ('DELETE', FILE, None, 200),
        ]
        for method, path, body, expected in cases:
            with self.subTest(method=method, path=path):
                noise = {'Cookie': 'secret=1', 'Authorization': 'not-forwarded', 'X-OKDisk-Admin': '1',
                         'Range': 'bytes=0-9', 'If-Range': 'a', 'Connection': 'keep-alive, X-Noise',
                         'X-Noise': 'x', 'Accept-Encoding': 'gzip'}
                if method == 'PUT':
                    noise.update({'Idempotency-Key': 'proof.1', 'X-Content-SHA256': hashlib.sha256(body).hexdigest()})
                self.assertEqual(self.json(method, path, body, expected, noise), {'ok': True})
                actual_method, actual_path, headers = self.server.requests[-1]
                self.assertEqual((actual_method, actual_path), (method, path))
                wanted = {'host': f'127.0.0.1:{self.server.server_port}', 'accept': 'application/json',
                          'accept-encoding': 'identity', 'connection': 'close', 'cache-control': 'no-cache'}
                payload = json.dumps(body).encode() if isinstance(body, dict) else body
                if body is not None:
                    wanted.update({'content-length': str(len(payload)), 'content-type':
                                   'application/json' if isinstance(body, dict) else 'application/octet-stream'})
                if method == 'PUT':
                    wanted.update({'idempotency-key': noise['Idempotency-Key'], 'x-content-sha256': noise['X-Content-SHA256']})
                self.assertEqual(headers, wanted)
                self.assertEqual(self.server.bodies[-1], payload or b'')

    def test_writes_rejected_before_upstream(self):
        operations = [('POST', '/v1/dirs'), ('PATCH', PREFIX), ('DELETE', PREFIX),
                      ('POST', PREFIX + '/folders'), ('PATCH', PREFIX + '/folders'),
                      ('DELETE', PREFIX + '/folders'), ('PUT', FILE), ('DELETE', FILE)]
        for method, route in operations:
            for bad in [{'Origin': None}, {'Origin': 'null'}, {'Origin': self.origin.replace('127.0.0.1', 'localhost')},
                        {'X-OKDisk-UI-Token': None}, {'X-OKDisk-UI-Token': '0' * 64}, {'Sec-Fetch-Site': 'cross-site'}]:
                headers = {k: v for k, v in (self.guard | bad).items() if v is not None}
                with self.subTest(method=method, route=route, bad=bad):
                    self.assertEqual(request(self.port, method, route, headers=headers)[0], 403)
        for method, route, status in [('PUT', '/api/listener', 404), ('POST', '/admin/files/v1/dirs', 404),
                                      ('POST', '/admin/bin/restore', 404), ('DELETE', PREFIX + '/bin', 404),
                                      ('DELETE', PREFIX + '/files', 405), ('PUT', PREFIX + '/files/a%2Fb', 400),
                                      ('PUT', PREFIX + '/files/%2e%2e/hidden', 400), ('PUT', FILE + '?other=1', 400),
                                      ('OPTIONS', PREFIX + '/folders', 405)]:
            actual, headers, _ = request(self.port, method, route, headers=self.guard)
            self.assertEqual(actual, status)
            self.assertNotIn('access-control-allow-origin', headers)
            if method == 'OPTIONS':
                self.assertEqual(headers['allow'], 'POST, PATCH, DELETE')
        for method, route, body, extra, status in [
            ('PUT', FILE, b'', {'Host': 'bad.invalid'}, 421),
            ('PUT', FILE, b'', {'Content-Type': 'text/plain'}, 415),
            ('PUT', FILE, b'', {'Content-Length': str(2**30 + 1)}, 413),
            ('PUT', FILE, b'', {'Content-Encoding': 'gzip'}, 400),
            ('PUT', FILE, b'', {'Transfer-Encoding': 'chunked'}, 400),
            ('PUT', FILE, b'', {'Expect': '100-continue'}, 417),
            ('PUT', FILE, b'', {'Idempotency-Key': 'a/b'}, 400),
            ('PUT', FILE, b'', {'X-Content-SHA256': 'garbage'}, 400),
            ('DELETE', FILE, b'x', {}, 400),
            ('PATCH', PREFIX, b'', {'Content-Type': 'application/json', 'Content-Length': '65537'}, 413),
        ]:
            headers = self.guard | {'Content-Type': 'application/octet-stream'} | extra
            with self.subTest(method=method, route=route, extra=extra):
                self.assertEqual(request(self.port, method, route, body, headers)[0], status)
        with socket.create_connection(('127.0.0.1', self.port), timeout=6) as sock:
            headers = ''.join(f'{k}: {v}\r\n' for k, v in self.guard.items())
            sock.sendall((f'PUT {FILE} HTTP/1.1\r\nHost: 127.0.0.1:{self.port}\r\n{headers}'
                          'Content-Type: application/octet-stream\r\n\r\n').encode())
            self.assertEqual(self.response(sock, 411)[1]['error'], 'length_required')
        for extra, tail in [('Content-Length: 3\r\n', b'ab'), ('', BLOCK)]:
            sock = self.partial(FILE, tail, length=0, extra=extra)
            self.response(sock, 400)
            sock.close()
        self.assertEqual(self.server.requests, [])

    def test_streaming_cancellation_and_independent_network_loss(self):
        path = PREFIX + '/files/paused'
        peer = self.partial(path)
        self.assertTrue(self.server.started[path].wait(5), 'upstream must receive bytes before the browser finishes')
        # Cancellation before the declared length must close upstream, not complete a PUT.
        peer.shutdown(socket.SHUT_WR)
        self.assertEqual(self.response(peer, 400)[1]['error'], 'incomplete_body')
        peer.close()
        self.wait_for(lambda: self.server.cancellations, 'upstream cancellation')
        self.assertEqual(self.server.cancellations, [(path, len(BLOCK))])

        path = PREFIX + '/files/network-drop'
        peer = self.partial(path)
        self.assertTrue(self.server.started[path].wait(5))
        self.assertEqual(self.response(peer, 502)[1]['error'], 'bad_upstream_response')
        peer.close()
        self.assertEqual(self.json('GET', '/ui/config')['token'], self.token)
        self.assertEqual(self.json('PUT', FILE, BINARY, 201), {'ok': True})

    def test_upload_slots_do_not_block_local_settings_and_recover(self):
        pending = []
        for case in ('paused', 'paused2'):
            path = PREFIX + '/files/' + case
            pending.append(self.partial(path))
            self.assertTrue(self.server.started[path].wait(5))
        self.assertEqual(self.json('PUT', FILE, b'', 503)['error'], 'busy')
        self.assertEqual(self.json('GET', '/ui/config')['token'], self.token)
        for peer in pending:
            peer.shutdown(socket.SHUT_WR)
            self.response(peer, 400)
            peer.close()
        self.wait_for(lambda: len(self.server.cancellations) == 2, 'both upstream cancellations')
        self.assertEqual(self.json('PUT', FILE, b'', 201), {'ok': True})

    def test_early_error_passthrough_and_invalid_upstream_responses(self):
        peer = self.partial(PREFIX + '/files/refused', BLOCK, length=100 * len(BLOCK))
        headers, result = self.response(peer, 503)
        self.assertEqual(result, {'error': 'catalog_outcome_unknown', 'generation': 19})
        self.assertEqual(headers['Retry-After'], '7')
        for name in ('Location', 'Set-Cookie', 'Access-Control-Allow-Origin', 'X-Arbitrary'):
            self.assertNotIn(name, headers)
        peer.close()
        for case in ('redirect', 'partial-response'):
            result = self.json('PUT', PREFIX + '/files/' + case, b'', 502)
            self.assertEqual(result['error'], 'bad_upstream_response')
        self.assertEqual(len(self.server.requests), 3)  # no redirect follow or automatic retry


class RealTests(ProxyHarness, unittest.TestCase):
    def test_public_roundtrip_cancellation_and_offline_recovery(self):
        state = self.root / 'core-state'
        work = self.root / 'service'
        store = self.root / 'store'
        store.mkdir()
        init = subprocess.run([CORE, '--state', state, 'register', store], capture_output=True, timeout=10)
        self.assertEqual(init.returncode, 0, (init.stdout, init.stderr))
        admin_port, user_port = free_port(), free_port()
        while len({self.port, admin_port, user_port}) != 3:
            admin_port, user_port = free_port(), free_port()
        argv = [sys.executable, '-IB', ROOT / 'linux/service/okdiskd.py', '--cli', CORE, '--state', state,
                '--service-dir', work, '--admin-port', str(admin_port), '--disk-reserve', '0']
        daemon = self.launch('server', argv)
        self.wait_for(lambda: self.listening(admin_port), 'admin listener', daemon)
        status, _, raw = request(admin_port, 'PUT', '/api/listener', json.dumps({
            'enabled': True, 'host': '127.0.0.1', 'port': user_port, 'max_upload_bytes': 8 * 2**20}),
            {'X-OKDisk-Admin': '1', 'Content-Type': 'application/json'})
        self.assertEqual(status, 200, raw)
        self.configure(user_port)
        self.assertEqual(self.json('GET', '/v1/health'), {'ok': True})
        # The browser cannot write to the daemon directly, even from the loopback UI origin.
        self.assertEqual(request(user_port, 'POST', '/v1/dirs', b'{}', self.guard | {'Content-Type': 'application/json'})[0], 403)
        for route in ('/api/listener', '/admin/bin', '/admin/files/v1/dirs'):
            self.assertEqual(self.json('GET', route, status=404)['error'], 'not_found')

        dirs = '/v1/dirs'
        directory = dirs + '/' + self.json('POST', dirs, {'name': 'scratch', 'replicas': 1}, 201)['id']
        self.json('PATCH', directory, {'name': 'renamed'})
        self.assertEqual([d['name'] for d in self.json('GET', dirs)['dirs']], ['renamed'])
        folders, files = directory + '/folders', directory + '/files/'
        self.json('POST', folders, {'path': 'café +'}, 201)
        invalid = self.json('PATCH', folders, {'path': 'café +', 'new_path': 'café +'}, 400)
        self.assertEqual(invalid['error'], 'invalid_argument')
        name = quote('café +', safe='') + '/' + quote('a #%.bin', safe='')
        too_large = self.partial(files + name, BLOCK, length=8 * 2**20 + 1)
        _, refusal = self.response(too_large, 413)
        self.assertEqual(refusal['error'], 'too_large')
        too_large.close()
        first = self.json('PUT', files + name, BINARY, 201)
        self.assertEqual(first['sha256'], hashlib.sha256(BINARY).hexdigest())
        self.assertEqual(first['size'], len(BINARY))
        size = len(BINARY)
        target = files + name
        for spec, start, stop in [('0-65535', 0, 65536), (f'{size - 65536}-', size - 65536, size),
                                  ('-65536', size - 65536, size), (f'{size - 5}-{size + 10}', size - 5, size)]:
            with self.subTest(spec=spec):
                status, headers, data = request(self.port, 'GET', target, headers={'Range': 'bytes=' + spec})
                self.assertEqual(status, 206)
                self.assertEqual(headers['content-length'], str(stop - start))
                self.assertEqual(headers['content-range'], f'bytes {start}-{stop - 1}/{size}')
                self.assertEqual(data, BINARY[start:stop])
        for spec in (f'{size}-', '-0', '3-2'):
            status, headers, data = request(self.port, 'GET', target, headers={'Range': 'bytes=' + spec})
            self.assertEqual(status, 416)
            self.assertEqual(headers['content-range'], f'bytes */{size}')
            self.assertEqual(headers['content-length'], str(len(data)))
            self.assertEqual(json.loads(data)['error'], 'range_not_satisfiable')
        status, headers, data = request(self.port, 'GET', target)
        self.assertEqual((status, data), (200, BINARY))
        self.assertEqual(headers['x-content-sha256'], first['sha256'])
        self.assertNotIn('content-range', headers)
        self.json('PATCH', folders, {'path': 'café +', 'new_path': 'moved'})
        browse = self.json('GET', directory + '/browse?path=moved')
        self.assertEqual([(e['name'], e['kind'], e['size']) for e in browse['entries']], [('a #%.bin', 'file', len(BINARY))])
        file = files + 'moved/' + quote('a #%.bin', safe='')
        repeat = {'Idempotency-Key': 'replace.1', 'X-Content-SHA256': hashlib.sha256(b'').hexdigest()}
        self.assertEqual(self.json('PUT', file, b'', 201, repeat)['size'], 0)
        self.assertTrue(self.json('PUT', file, b'', 200, repeat)['replayed'])
        code, headers, data = request(self.port, 'GET', file)
        self.assertEqual((code, data), (200, b''))
        self.assertEqual(headers['x-content-sha256'], repeat['X-Content-SHA256'])
        self.assertIn('attachment;', headers['content-disposition'])
        code, headers, data = request(self.port, 'GET', file, headers={'Range': 'bytes=0-'})
        self.assertEqual((code, headers['content-range'], json.loads(data)['error']),
                         (416, 'bytes */0', 'range_not_satisfiable'))
        self.assertEqual(self.json('PUT', file, b'not empty', 400, repeat)['error'], 'digest_mismatch')

        cancelled = files + 'moved/cancelled.bin'
        uploads = work / 'tmp' / 'uploads'
        peer = self.partial(cancelled)
        self.wait_for(lambda: list(uploads.iterdir()), 'real daemon receiving partial upload')
        peer.close()
        self.wait_for(lambda: not list(uploads.iterdir()), 'real daemon cleanup after cancellation')
        self.assertEqual(self.json('GET', cancelled, status=404)['error'], 'not_found')

        # Stop/restart the real daemon independently of the client, with no endpoint or token refresh.
        daemon.terminate()
        self.assertEqual(daemon.wait(timeout=8), 0)
        self.assertEqual(self.json('PUT', file, b'not stored', 502)['error'], 'upstream_unavailable')
        self.assertEqual(self.json('GET', dirs, status=502)['error'], 'upstream_unavailable')
        self.assertEqual(self.json('GET', '/ui/config')['token'], self.token)
        restarted = self.launch('restarted', argv)
        self.wait_for(lambda: self.listening(user_port), 'persisted public listener', restarted)
        self.assertEqual(request(self.port, 'GET', file)[2], b'')
        self.json('DELETE', file)
        self.assertEqual(self.json('GET', file, status=404)['error'], 'not_found')
        self.json('DELETE', folders, {'path': 'moved'})
        self.assertEqual(self.json('GET', directory + '/browse')['entries'], [])
        self.json('DELETE', directory)
        self.assertEqual(self.json('GET', dirs)['dirs'], [])


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('client', type=Path)
    parser.add_argument('--core', type=Path)
    args, rest = parser.parse_known_args()
    BIN = args.client.resolve()
    CORE = args.core.resolve() if args.core else None
    unittest.main(argv=[__file__, *(rest or (['RealTests'] if CORE else ['FixtureTests']))], verbosity=2)

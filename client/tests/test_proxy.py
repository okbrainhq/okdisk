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
        server.started = {PREFIX + '/files/' + case: threading.Event() for case in ('network-drop', 'paused', 'paused2')}
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        self.configure(server.server_port)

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
        self.assertEqual(request(self.port, 'GET', files + name)[2], BINARY)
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

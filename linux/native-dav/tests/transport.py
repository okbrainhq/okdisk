"""Black-box transport checks against a fresh, private store and an ephemeral loopback port."""
import contextlib
import os
from pathlib import Path
import select
import socket
import subprocess
import tempfile
import time
import unittest

BUILD = Path(os.environ.get('ND_BUILD', 'build')).resolve()
DAV = BUILD / 'okdisk-dav'
HOST = b'Host: localhost\r\n'


def request(method=b'OPTIONS', headers=b'', target=b'/'):
    return method + b' ' + target + b' HTTP/1.1\r\n' + HOST + headers + b'\r\n'


def response(f, head=False):
    line = f.readline(8192)
    assert line.startswith(b'HTTP/1.1 '), line
    status = int(line.split()[1])
    headers = {}
    while True:
        line = f.readline(16384)
        if line == b'\r\n':
            break
        k, v = line.split(b':', 1)
        headers[k.lower()] = v.strip()
    if not head and status not in (100, 204, 304):
        n = int(headers[b'content-length'])
        assert len(f.read(n)) == n
    return status, headers


@contextlib.contextmanager
def session(port):
    with socket.create_connection(('127.0.0.1', port), timeout=4) as s:
        with s.makefile('rb') as f:
            yield s, f


class Transport(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory(prefix='okdisk-dav-transport-')
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name).resolve()
        store = root / 'store'
        store.mkdir(mode=0o700)
        state = str(root / 'state')
        subprocess.run([BUILD / 'okdiskctl', '--state', state, 'register', store],
                       check=True, capture_output=True, timeout=10)
        self.server = subprocess.Popen([DAV, '--state', state, '--port', '0'], stderr=subprocess.PIPE)
        self.addCleanup(self.stop)
        self.assertTrue(select.select([self.server.stderr], [], [], 5)[0], 'no startup message')
        line = self.server.stderr.readline()
        self.assertRegex(line, rb'^DAV listening on 127\.0\.0\.1:\d+\n$')
        self.port = int(line.rsplit(b':', 1)[1])

    def stop(self):
        try:
            if self.server.poll() is None:
                self.server.terminate()
            self.assertEqual(self.server.wait(4), 0)
        finally:
            if self.server.poll() is None:
                self.server.kill()
                self.server.wait()
            self.server.stderr.close()

    def test_preflight(self):
        for method in (b'PUT', b'DELETE', b'LOCK', b'MOVE', b'MKCOL', b'PROPPATCH', b'POST'):
            with self.subTest(method=method), session(self.port) as (s, f):
                s.sendall(request(method, b'Expect: 100-continue\r\nContent-Length: 20\r\n'))
                status, headers = response(f)
                self.assertEqual(status, 405)  # final, without waiting for body
                self.assertEqual(set(headers[b'allow'].replace(b' ', b'').split(b',')),
                                 {b'OPTIONS', b'HEAD', b'GET', b'PROPFIND'})
                self.assertEqual(f.read(1), b'')

    def test_reject_and_close(self):
        cases = [
            (request(b'PROPFIND', b'Content-Length: 65537\r\nExpect: 100-continue\r\n'), 413),
            (request(b'PROPFIND', b'Transfer-Encoding: chunked\r\n'), 501),
            (request(b'PROPFIND', b'Transfer-Encoding: chunked\r\nContent-Length: 0\r\n'), 400),
            (request(b'GET', b'Content-Length: 1\r\n'), 400),
            (request(headers=b'Content-Length: +1\r\n'), 400),
            (request(headers=b'Content-Length: 0\r\ncontent-length: 0\r\n'), 400),
            (request(headers=b'Expect: other\r\n'), 417),
            (request(headers=b'Origin: null\r\n'), 403),
            (request(headers=b'Sec-Fetch-Site: cross-site\r\n'), 403),
            (request().replace(HOST, b'Host: invalid.test\r\n'), 421),
            (request().replace(HOST, b''), 400),
            (request().replace(b'\r\n', b'\n'), 400),
            (request(headers=b'X: ok\r\n more\r\n'), 400),
            (request().replace(b'1.1', b'1.0'), 505),
            (request(headers=b'X: ' + b'x' * 16384 + b'\r\n'), 431),
        ]
        for wire, expected in cases:
            with self.subTest(expected=expected, wire=wire[:90]), session(self.port) as (s, f):
                s.sendall(wire)
                status, headers = response(f)
                self.assertEqual(status, expected)
                self.assertEqual(headers[b'connection'], b'close')
                try:
                    self.assertEqual(f.read(1), b'')
                except ConnectionResetError:  # server closed with unread surplus bytes
                    pass

    def test_body_and_pipeline(self):
        xml = b'<D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>'
        headers = b'Depth: 0\r\nContent-Type: application/xml\r\nContent-Length: %d\r\n' % len(xml)
        for expect in (False, True):
            with self.subTest(expect=expect), session(self.port) as (s, f):
                msg = request(b'PROPFIND', headers + (b'Expect: 100-continue\r\n' if expect else b''))
                s.sendall(msg[:7])
                s.sendall(msg[7:])
                if expect:
                    self.assertEqual(response(f)[0], 100)
                s.sendall(xml + request(b'HEAD', target=b'/absent') + request(headers=b'Connection: close\r\n'))
                self.assertEqual(response(f)[0], 207)
                self.assertEqual(response(f, head=True)[0], 404)
                self.assertIn(response(f)[0], (200, 204))
                self.assertEqual(f.read(1), b'')

    def test_request_cap(self):
        with session(self.port) as (s, f):
            s.sendall(request() * 101)
            for i in range(100):
                status, headers = response(f)
                self.assertIn(status, (200, 204))
                self.assertEqual(headers.get(b'connection') == b'close', i == 99)
            self.assertEqual(f.read(1), b'')

    def test_capacity_and_shutdown(self):
        with contextlib.ExitStack() as stack:
            for _ in range(8):
                s, f = stack.enter_context(session(self.port))
                s.sendall(request())
                self.assertIn(response(f)[0], (200, 204))  # worker assigned
                s.sendall(b'PROPFIND /')
            with session(self.port) as (_, f):
                self.assertEqual(response(f)[0], 503)
            self.server.terminate()
            self.assertEqual(self.server.wait(3), 0)

    def test_absolute_request_deadline(self):
        with session(self.port) as (s, f):
            start = time.monotonic()
            s.sendall(request(b'PROPFIND', b'Content-Length: 32\r\nExpect: 100-continue\r\n'))
            self.assertEqual(response(f)[0], 100)
            time.sleep(4)
            s.sendall(b'<')  # progress must not grant another 10 s
            s.settimeout(8.5)
            self.assertEqual(response(f)[0], 408)
            self.assertLess(time.monotonic() - start, 13)


if __name__ == '__main__':
    unittest.main(verbosity=2)

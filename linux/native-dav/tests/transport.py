"""Black-box transport checks against a fresh, private store and an ephemeral loopback port."""
import contextlib
import os
from pathlib import Path
import select
import socket
import stat
import subprocess
import tempfile
import time
import unittest

BUILD = Path(os.environ.get('ND_BUILD', 'build')).resolve()
DAV = BUILD / 'okdisk-dav'
HOST = b'Host: localhost\r\n'


def request(method=b'OPTIONS', headers=b'', target=b'/'):
    return method + b' ' + target + b' HTTP/1.1\r\n' + HOST + headers + b'\r\n'


def response(f, head=False, payload=None):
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
        body = f.read(n)
        assert len(body) == n
        if payload is not None:
            payload.append(body)
    return status, headers


@contextlib.contextmanager
def session(port, host='127.0.0.1'):
    with socket.create_connection((host, port), timeout=4) as s:
        with s.makefile('rb') as f:
            yield s, f


class Fixture(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory(prefix='okdisk-dav-transport-')
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name).resolve()
        store = root / 'store'
        store.mkdir(mode=0o700)
        self.scratch = root / 'scratch'
        self.scratch.mkdir(mode=0o700)
        self.state = str(root / 'state')
        self.cli('register', store)

    def cli(self, *args):
        return subprocess.run([BUILD / 'okdiskctl', '--state', self.state, *args],
                              check=True, capture_output=True, timeout=10)

    def start(self, *args, pass_fds=()):
        self.server = subprocess.Popen([DAV, '--state', self.state, *args], stderr=subprocess.PIPE,
                                       env={**os.environ, 'TMPDIR': str(self.scratch)}, pass_fds=pass_fds)
        self.addCleanup(self.stop)

    def standalone(self, *args, host='127.0.0.1'):
        self.start('--host', host, '--port', '0', *args)
        self.assertTrue(select.select([self.server.stderr], [], [], 5)[0], 'no startup message')
        line = self.server.stderr.readline()
        self.assertRegex(line, rb'^DAV listening on (127\.0\.0\.1|\[::1\]):\d+\n$')
        self.port = int(line.rsplit(b':', 1)[1])

    def stop(self):
        try:
            if self.server.poll() is None:
                self.server.terminate()
            rc = self.server.wait(4)
            self.assertEqual(rc, 0)
        finally:
            if self.server.poll() is None:
                self.server.kill()
                self.server.wait()
            self.server.stderr.close()

    def uploads(self):
        return list(self.scratch.glob('okdisk-dav.*/put-*'))

    def wait_for_cleanup(self):
        deadline = time.monotonic() + 2
        while self.uploads() and time.monotonic() < deadline:
            time.sleep(0.01)
        self.assertFalse(self.uploads())


class Transport(Fixture):
    def setUp(self):
        super().setUp()
        self.standalone()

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
            (request(b'PROPFIND', b'Transfer-Encoding: gzip, chunked\r\nExpect: 100-continue\r\n'), 501),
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
        chunked = b'%x\r\n%s\r\n0\r\n\r\n' % (len(xml), xml)
        for framing, wire, expect in ((headers, xml, False), (headers, xml, True),
                                      (b'Depth: 0\r\nContent-Type: application/xml\r\nTransfer-Encoding: chunked\r\n', chunked, True)):
            with self.subTest(framing=framing, expect=expect), session(self.port) as (s, f):
                msg = request(b'PROPFIND', framing + (b'Expect: 100-continue\r\n' if expect else b''))
                s.sendall(msg[:7])
                s.sendall(msg[7:])
                if expect:
                    self.assertEqual(response(f)[0], 100)
                s.sendall(wire + request(b'HEAD', target=b'/absent') + request(headers=b'Connection: close\r\n'))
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


EXPECT = b'Expect: 100-continue\r\n'
CHUNKED = b'Transfer-Encoding: chunked\r\n'
TARGET = b'/share/file'
LIMIT = 512 * 1024


def length(n):
    return b'Content-Length: %d\r\n' % n


class Writable(Fixture):
    def setUp(self):
        super().setUp()
        self.cli('mkdir', 'share', '1')
        self.standalone('--writable', '--ctl', str(BUILD / 'okdiskctl'), '--max-bytes', str(LIMIT))

    def test_stream_put_and_pipeline(self):
        body = bytes(range(256)) * 1024
        chunks = (body[:73269], body[73269:])
        chunk_wire = (b'%x;ext="test"\r\n%s\r\n%x\r\n%s\r\n0\r\n\r\n' %
                      (len(chunks[0]), chunks[0], len(chunks[1]), chunks[1]))
        for idx, (headers, wire, expected) in enumerate(((length(len(body)), body, body),
                                                         (CHUNKED, chunk_wire, body),
                                                         (length(0), b'', b''))):
            target = TARGET + str(idx).encode()
            with self.subTest(headers=headers), session(self.port) as (s, f):
                s.sendall(request(b'PUT', headers + (EXPECT if wire else b''), target))
                if wire:
                    self.assertEqual(response(f)[0], 100)
                    s.sendall(wire[:3])
                s.sendall(wire[3:] + request(b'GET', b'Connection: close\r\n', target))
                self.assertIn(response(f)[0], (200, 201, 204))
                payload = []
                self.assertEqual(response(f, payload=payload)[0], 200)
                self.assertEqual(payload, [expected])
            self.wait_for_cleanup()

    def test_rejection_before_continue(self):
        cases = [(b'PUT', TARGET, length(LIMIT + 1), {413}),
                 (b'PUT', TARGET, b'If-Match: *\r\n' + length(1), {412}),  # DAV peer, not transport
                 (b'PUT', TARGET, CHUNKED + length(0), {400}),
                 (b'PUT', TARGET, b'Content-Range: bytes 0-0/2\r\n' + length(1), {400}),
                 (b'PUT', TARGET, length(1) + b'Origin: null\r\n', {403}),
                 (b'MKCOL', TARGET, length(1), {400}),
                 (b'DELETE', TARGET, CHUNKED, {400}),
                 (b'PROPPATCH', TARGET, length(65537), {413}),
                 (b'LOCK', TARGET, b'Trailer: X\r\n' + CHUNKED, {400})]
        for method, target, headers, expected in cases:
            with self.subTest(method=method, headers=headers), session(self.port) as (s, f):
                s.sendall(request(method, headers + EXPECT, target))
                status, headers = response(f)
                self.assertIn(status, expected)
                self.assertEqual(headers[b'connection'], b'close')
                self.assertFalse(self.uploads())

    def test_chunk_bounds_and_cleanup(self):
        for wire, status in ((b'80001\r\n', 413), (b'1\r\naX', 400),
                             (b'0\r\nX-Test: ignored\r\n\r\n', 400),
                             (b'1;' + b'a' * 1024 + b'\r\n', 400)):
            with self.subTest(wire=wire[:30]), session(self.port) as (s, f):
                s.sendall(request(b'PUT', CHUNKED + EXPECT, TARGET))
                self.assertEqual(response(f)[0], 100)
                s.sendall(wire)
                self.assertEqual(response(f)[0], status)
            self.wait_for_cleanup()
        with session(self.port) as (s, f):
            s.sendall(request(b'PROPFIND', CHUNKED + EXPECT))
            self.assertEqual(response(f)[0], 100)
            s.sendall(b'10001\r\n')
            self.assertEqual(response(f)[0], 413)

    def test_aggregate_reservation_abort_and_private_scratch(self):
        with session(self.port) as (s, f):
            s.sendall(request(b'PUT', length(LIMIT - 2) + EXPECT, TARGET))
            self.assertEqual(response(f)[0], 100)
            staged, = self.uploads()
            self.assertEqual(stat.S_IMODE(staged.stat().st_mode), 0o600)
            self.assertEqual(stat.S_IMODE(staged.parent.stat().st_mode), 0o700)
            with session(self.port) as (other, reply):
                other.sendall(request(b'PUT', length(3) + EXPECT, TARGET + b'2'))
                self.assertEqual(response(reply)[0], 507)
            with session(self.port) as (other, reply):
                other.sendall(request(b'PUT', CHUNKED + EXPECT, TARGET + b'2'))
                self.assertEqual(response(reply)[0], 100)
                other.sendall(b'3\r\n')
                self.assertEqual(response(reply)[0], 507)
            s.sendall(b'abort')
        self.wait_for_cleanup()
        with session(self.port) as (s, f):
            s.sendall(request(b'PUT', length(LIMIT) + EXPECT, TARGET))
            self.assertEqual(response(f)[0], 100)
        self.wait_for_cleanup()

    def test_upload_idle_timeout(self):
        with session(self.port) as (s, f):
            s.sendall(request(b'PUT', length(20) + EXPECT, TARGET))
            self.assertEqual(response(f)[0], 100)
            s.sendall(b'partial')
            s.settimeout(13)
            self.assertEqual(response(f)[0], 408)
        self.wait_for_cleanup()


class Managed(Fixture):
    def managed(self, host='127.0.0.1'):
        with socket.socket(socket.AF_INET6 if ':' in host else socket.AF_INET) as listener:
            try:
                listener.bind((host, 0))
            except OSError as exc:
                if host == '::1':
                    self.skipTest(f'IPv6 loopback unavailable: {exc}')
                raise
            listener.listen()
            self.port = listener.getsockname()[1]
            control, child = socket.socketpair()
            self.addCleanup(control.close)
            control.settimeout(5)
            with child:
                lfd, cfd = listener.fileno(), child.fileno()
                self.start('--listen-fd', str(lfd), '--control-fd', str(cfd), pass_fds=(lfd, cfd))
        self.assertEqual(control.recv(1), b'!')
        return control

    def test_control_mode_and_drain(self):
        self.cli('mkdir', 'share', '1')
        control = self.managed()
        with session(self.port) as (s, f):
            s.sendall(request(b'PUT', length(2) + EXPECT, TARGET))
            self.assertEqual(response(f)[0], 405)
        control.sendall(b'W')
        self.assertEqual(control.recv(1), b'=')
        with session(self.port) as (s, f):
            s.sendall(request(b'PUT', length(2) + EXPECT, TARGET))
            self.assertEqual(response(f)[0], 100)
            control.sendall(b'R')
            self.assertEqual(control.recv(1), b'=')
            with session(self.port) as (other, reply):
                other.sendall(request(b'PUT', length(1) + EXPECT, TARGET + b'2'))
                self.assertEqual(response(reply)[0], 405)
            control.sendall(b'W')
            self.assertEqual(control.recv(1), b'=')
            s.sendall(b'xx')
            self.assertEqual(response(f)[0], 405)
        self.wait_for_cleanup()
        with session(self.port) as (s, f):
            s.sendall(request(b'PUT', CHUNKED + EXPECT, TARGET))
            self.assertEqual(response(f)[0], 100)
            control.sendall(b'D')
            self.assertEqual(control.recv(1), b'=')
            self.assertEqual(control.recv(1), b'')
            self.assertEqual(self.server.wait(4), 0)
        self.assertFalse(list(self.scratch.glob('okdisk-dav.*')))
        with self.assertRaises(ConnectionRefusedError):
            with session(self.port):
                pass

    def test_nonlistening_descriptor_never_ready(self):
        with socket.socket() as bound:
            bound.bind(('127.0.0.1', 0))
            control, child = socket.socketpair()
            with control, child:
                control.settimeout(4)
                lfd, cfd = bound.fileno(), child.fileno()
                proc = subprocess.Popen([DAV, '--state', self.state, '--listen-fd', str(lfd),
                                         '--control-fd', str(cfd)], pass_fds=(lfd, cfd),
                                        stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
                with proc:
                    child.close()
                    _, err = proc.communicate(timeout=4)
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertIn(b'DAV inherited sockets', err)
                    self.assertEqual(control.recv(1), b'')

    def test_control_eof_and_ipv6_host_guard(self):
        control = self.managed('::1')
        for host, status in ((b'[::1]:8787', 200), (b'[0:0:0:0:0:0:0:1]', 200),
                             (b'127.0.0.2', 200), (b'outside.test', 421), (b'[::1]:bad', 421)):
            with self.subTest(host=host), session(self.port, '::1') as (s, f):
                s.sendall(request().replace(HOST, b'Host: ' + host + b'\r\n'))
                self.assertIn(response(f)[0], (200, 204) if status == 200 else (status,))
        control.close()
        self.assertEqual(self.server.wait(4), 0)
        self.assertFalse(list(self.scratch.glob('okdisk-dav.*')))


if __name__ == '__main__':
    unittest.main(verbosity=2)

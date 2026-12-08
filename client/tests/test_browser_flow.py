#!/usr/bin/env python3
"""Run WebKit directly against scratch Admin and C client servers."""
import http.client
import json
from pathlib import Path
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import unittest
from urllib.parse import urlencode

CLIENT, WEBKIT, CORE, DAEMON = (Path(arg).resolve() for arg in sys.argv[1:])
FLOW = Path(__file__).with_name('browser_flow.js')


def free_port():
    with socket.socket() as sock:
        sock.bind(('127.0.0.1', 0))
        return sock.getsockname()[1]


def request(port, method, route, body=None, headers=None):
    headers = dict(headers or {})
    if isinstance(body, dict):
        body = json.dumps(body).encode()
        headers['Content-Type'] = 'application/json'
    conn = http.client.HTTPConnection('127.0.0.1', port, timeout=10)
    try:
        conn.request(method, route, body=body, headers=headers)
        response = conn.getresponse()
        return response.status, response.read()
    finally:
        conn.close()


class BrowserFlow(unittest.TestCase):
    def test_shared_browser(self):
        scratch = tempfile.TemporaryDirectory(prefix='okdisk-web-flow-')
        self.addCleanup(scratch.cleanup)
        root = Path(scratch.name).resolve()
        def launch(args):
            proc = subprocess.Popen(args, cwd=root)

            def stop():
                if proc.poll() is None:
                    proc.terminate()
                try:
                    proc.wait(timeout=16)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait()

            self.addCleanup(stop)
            return proc

        def wait_ready(proc, port, route):
            for _ in range(100):
                self.assertIsNone(proc.poll(), f'server startup failed: {proc.args}')
                try:
                    status, data = request(port, 'GET', route)
                    if status == 200:
                        return data
                except OSError:
                    time.sleep(.03)
            self.fail(f'server did not become ready: {proc.args}')

        admin_port = free_port()
        daemon = launch([DAEMON, '--cli', CORE, '--state', root / 'core-state',
                         '--admin-port', str(admin_port), '--disk-reserve', '0'])
        wait_ready(daemon, admin_port, '/')
        admin = {'X-OKDisk-Admin': '1'}
        for i in range(2):
            store = root / f'store{i}'
            store.mkdir()
            status, raw = request(admin_port, 'POST', '/api/stores', {'path': str(store)}, admin)
            self.assertEqual(status, 200, raw)
        upstream = free_port()
        status, raw = request(admin_port, 'PUT', '/api/listener', {
            'enabled': True, 'host': '127.0.0.1', 'port': upstream, 'max_upload_bytes': 16 << 20,
        }, admin)
        self.assertEqual(status, 200, raw)

        def seed(method, route, body=None, headers=None):
            status, raw = request(upstream, method, route, body, headers)
            self.assertEqual(status, 201, raw)
            return json.loads(raw)

        samples = seed('POST', '/v1/dirs', {'name': 'Samples', 'replicas': 2})['id']
        seed('POST', '/v1/dirs', {'name': 'Spare', 'replicas': 2})
        seed('POST', f'/v1/dirs/{samples}/folders', {'path': 'First folder'})
        seed('PUT', f'/v1/dirs/{samples}/files/First%20folder/seed.bin', b'seed', {'Content-Type': 'application/octet-stream'})
        seed('PUT', f'/v1/dirs/{samples}/files/z.txt', b'z', {'Content-Type': 'application/octet-stream'})

        client_port = free_port()
        local = root / 'okdisk-client'
        shutil.copy2(CLIENT, local)
        proc = launch([local, '--port', str(client_port), '--state', root / 'client-state'])
        token = json.loads(wait_ready(proc, client_port, '/ui/config'))['token']
        status, data = request(client_port, 'POST', '/ui/config', urlencode({'host': '127.0.0.1', 'port': upstream}),
                               {'X-OKDisk-UI-Token': token, 'Origin': f'http://127.0.0.1:{client_port}',
                                'Content-Type': 'application/x-www-form-urlencoded'})
        self.assertEqual(status, 200, data)

        reports = {}
        for mode, url in [('admin', f'http://127.0.0.1:{admin_port}/#files'),
                          ('client', f'http://127.0.0.1:{client_port}/')]:
            run = subprocess.run([WEBKIT, url, mode, FLOW], cwd=root, text=True, capture_output=True, timeout=75)
            self.assertEqual(run.returncode, 0, f'{mode}: {run.stderr}\n{run.stdout}')
            reports[mode] = json.loads(run.stdout)
        self.assertEqual(reports['admin'], reports['client'])


if __name__ == '__main__':
    unittest.main(argv=[sys.argv[0]], verbosity=2)

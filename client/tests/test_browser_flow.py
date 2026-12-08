#!/usr/bin/env python3
"""Run scratch WebKit directly against Admin and the C client; fixture successful mount UI states and check real attach errors."""
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import time
import unittest
from urllib.parse import urlencode

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / 'linux/tests'))
from service_test import Env, free_port, user_req  # noqa: E402

CLIENT, WEBKIT, CORE = (Path(arg).resolve() for arg in sys.argv[1:])
FLOW = Path(__file__).with_name('browser_flow.js')


class BrowserFlow(unittest.TestCase):
    def test_shared_browser(self):
        scratch = tempfile.TemporaryDirectory(prefix='okdisk-web-flow-')
        self.addCleanup(scratch.cleanup)
        root = Path(scratch.name).resolve()
        env = Env(cli_path=str(CORE), root=str(root))
        self.addCleanup(env.close)
        for i in range(2):
            store = root / f'store{i}'
            store.mkdir()
            status, obj, _ = env.admin_req('POST', '/api/stores', {'path': str(store)})
            self.assertEqual(status, 200, obj)
        status, obj = env.enable_listener()
        self.assertEqual(status, 200, obj)
        upstream = obj['status']['port']

        def seed(method, route, body=None, headers=None):
            status, raw, _ = user_req(upstream, method, route, body, headers)
            self.assertEqual(status, 201, raw)
            return json.loads(raw)

        samples = seed('POST', '/v1/dirs', {'name': 'Samples', 'replicas': 2})['id']
        spare = seed('POST', '/v1/dirs', {'name': 'Spare', 'replicas': 2})['id']
        seed('POST', f'/v1/dirs/{samples}/folders', {'path': 'First folder'})
        seed('PUT', f'/v1/dirs/{samples}/files/First%20folder/seed.bin', b'seed', {'Content-Type': 'application/octet-stream'})
        seed('PUT', f'/v1/dirs/{samples}/files/z.txt', b'z', {'Content-Type': 'application/octet-stream'})

        client_port = free_port()
        local = root / 'okdisk-client'
        shutil.copy2(CLIENT, local)
        helper_digest = hashlib.sha256(os.fsencode(root / 'okdisk-mount')).hexdigest()
        temp = Path(subprocess.check_output(['/usr/bin/getconf', 'DARWIN_USER_TEMP_DIR'], text=True).strip()).resolve()
        volume_root = temp / f'okdisk-fskit-{helper_digest}'
        self.addCleanup(lambda: volume_root.rmdir() if volume_root.exists() else None)
        proc = subprocess.Popen([local, '--port', str(client_port), '--state', root / 'client-state'], cwd=root)

        def stop():
            if proc.poll() is None:
                proc.terminate()
            proc.wait(timeout=16)
        self.addCleanup(stop)
        token = None
        for _ in range(100):
            self.assertIsNone(proc.poll(), 'client startup failure')
            try:
                status, data, _ = user_req(client_port, 'GET', '/ui/config')
                if status == 200:
                    token = json.loads(data)['token']
                    break
            except OSError:
                time.sleep(.03)
        self.assertTrue(token)
        status, data, _ = user_req(client_port, 'POST', '/ui/config', urlencode({'host': '127.0.0.1', 'port': upstream}),
                                   {'X-OKDisk-UI-Token': token, 'Origin': f'http://127.0.0.1:{client_port}',
                                    'Content-Type': 'application/x-www-form-urlencoded'})
        self.assertEqual(status, 200, data)

        reports = {}
        for mode, url in [('admin', f'http://127.0.0.1:{env.port}/#files'),
                          ('client', f'http://127.0.0.1:{client_port}/')]:
            run = subprocess.run([WEBKIT, url, mode, FLOW], cwd=root, text=True, capture_output=True, timeout=75)
            self.assertEqual(run.returncode, 0, f'{mode}: {run.stderr}\n{run.stdout}')
            reports[mode] = json.loads(run.stdout)
        client_dir = reports['client'].pop('mountedDir')
        reports['admin'].pop('mountedDir')
        self.assertRegex(client_dir, r'^[0-9a-f]{32}$')
        mounts = reports['client'].pop('mountRequests')
        self.assertEqual(reports['admin'].pop('mountRequests'), [])
        self.assertEqual(reports['admin'], reports['client'])
        self.assertEqual(mounts, [
            ['/ui/mounts', {'dir': client_dir, 'name': 'café +%', 'path': 'café +%'}],
            ['/ui/unmount', {'id': '1'}],
            ['/ui/mounts', {'dir': spare, 'name': 'Spare', 'path': ''}],
            ['/ui/unmount', {'id': '2'}],
            ['/ui/unmount', {'id': '2'}],
        ])
        status, data, _ = user_req(client_port, 'GET', '/ui/mounts')
        self.assertEqual(status, 200, data)
        [record] = json.loads(data)['mounts']
        self.assertEqual((record['dir'], record['path'], record['status']), (spare, '', 'failed'))
        self.assertRegex(record['volume_name'], r'^OKDisk - Spare - [0-9a-f]{16}$')
        self.assertFalse(Path(record['mountpoint']).exists(), record)


if __name__ == '__main__':
    unittest.main(argv=[sys.argv[0]], verbosity=2)

#!/usr/bin/env python3
"""Opt-in macOS VFS, volume discovery, writable I/O, restart and eject acceptance.

No installed build, live server, user settings, or existing data is used. A
blocking/denied eject fails the test and leaves the exact mount path for review;
never recurse under the mount, force unmount, or kill its bridge for cleanup.
"""
import argparse
import hashlib
import os
from pathlib import Path
import shutil
import socket
import subprocess
import sys
import tempfile
import time

from test_real_mount import daemon, enable_listener, json_request, request


def until(action, predicate, seconds=40):
    limit = time.monotonic() + seconds
    while True:
        value = action()
        if predicate(value):
            return value
        assert time.monotonic() < limit, value
        time.sleep(.15)


def mount_line(path):
    table = subprocess.check_output(['/sbin/mount'], timeout=5, text=True)
    return next((line for line in table.splitlines() if f' on {path} (' in line), None)


class Client:
    def __init__(self, scratch):
        self.scratch = scratch
        self.client = Path(shutil.copy2('build/okdisk-client', scratch))
        self.helper = Path(shutil.copy2('build/okdisk-mount', scratch))
        tmp = Path(subprocess.check_output(['/usr/bin/getconf', 'DARWIN_USER_TEMP_DIR'], text=True).strip()).resolve()
        self.volume_root = tmp / ('okdisk-native-' + hashlib.sha256(os.fsencode(self.helper)).hexdigest())
        with socket.socket() as sock:
            sock.bind(('127.0.0.1', 0))
            self.port = sock.getsockname()[1]
        self.proc = None
        self.log = (scratch / 'client.log').open('wb')

    def start(self):
        self.proc = subprocess.Popen([self.client, '--port', str(self.port), '--state', self.scratch / 'private-state'],
                                     stdout=subprocess.DEVNULL, stderr=self.log)

        def config():
            try:
                return json_request(self.port, 'GET', '/ui/config', 200)
            except OSError:
                assert self.proc.poll() is None
                return {}

        self.token = until(config, lambda v: bool(v.get('token')), 5)['token']

    def post(self, route, fields, expected):
        from urllib.parse import urlencode
        import json
        status, _, body = request(self.port, 'POST', route, urlencode(fields), {
            'Origin': f'http://127.0.0.1:{self.port}', 'X-OKDisk-UI-Token': self.token,
            'Content-Type': 'application/x-www-form-urlencoded', 'Sec-Fetch-Site': 'same-origin',
        })
        assert status == expected, (route, status, body)
        return json.loads(body)

    def list(self):
        return json_request(self.port, 'GET', '/ui/mounts', 200)['mounts']

    def stop(self):
        if self.proc and self.proc.poll() is None:
            self.proc.terminate()
            self.proc.wait(timeout=20)
        if self.proc:
            assert self.proc.returncode == 0, (self.proc.returncode, (self.scratch / 'client.log').read_text())
        self.log.close()
        if self.volume_root.exists():
            self.volume_root.rmdir()


def exercise(scratch, args):
    with daemon(scratch) as (_, admin, _):
        store = scratch / 'store'
        store.mkdir()
        json_request(admin, 'POST', '/api/stores', 200, {'path': str(store)})
        port = enable_listener(admin)
        remote = json_request(port, 'POST', '/v1/dirs', 201, {'name': 'scratch-native-attach', 'replicas': 1})
        dir_id = remote['id']
        status, headers, _ = request(port, 'GET', f'/v1/dirs/{dir_id}/move')
        assert status == 405 and 'POST' in headers.get('Allow', ''), 'writable v2 server API required'
        seed = f'/v1/dirs/{dir_id}/files/seed.txt'
        initial = b'0123456789 zero one two\n'
        assert request(port, 'PUT', seed, initial)[0] == 201
        client = Client(scratch)
        point = None
        try:
            client.start()
            client.post('/ui/config', {'host': '127.0.0.1', 'port': port}, 200)
            fields = {'dir': dir_id, 'path': '', 'name': '../Scratch / Native : Volume'}
            record = client.post('/ui/mounts', fields, 202)
            m = until(lambda: next(m for m in client.list() if m['id'] == record['id']),
                      lambda m: m['status'] in ('mounted', 'failed'))
            point, name = Path(m['mountpoint']), m['volume_name']
            privacy_blocked = m['status'] == 'failed' and 'attached browsable volume' in m['diagnostic']
            if args.expect_denied or args.expect_privacy_blocked or privacy_blocked:
                assert m['status'] == 'failed' and 'Operation not permitted' in m['diagnostic'], m
                assert mount_line(point) is None and not point.exists(), (m, mount_line(point))
                if privacy_blocked or args.expect_privacy_blocked:
                    assert privacy_blocked and not args.expect_denied, m
                    print('Verified kernel attach and named volume discovery, then ordinary eject and cleanup', flush=True)
                    if not args.expect_privacy_blocked:
                        raise PermissionError('macOS denied access to the attached Network Volume; native I/O was not tested')
                else:
                    assert 'mount_nfs exited' in m['diagnostic'], m
                    print('PASS sandbox failure: native attach denied, no false mounted status, private directory removed')
                return
            assert m['status'] == 'mounted', m
            print(f'Native scratch mount: {name} at {point}', flush=True)
            assert name.startswith('OKDisk - Scratch Native Volume - ')
            line = mount_line(point)
            assert line and line.startswith('127.0.0.1:/') and ' (nfs,' in line, line
            client.post('/ui/mounts', fields | {'name': 'duplicate'}, 409)
            subprocess.run(['build/okdisk-test-volume-discovery', point, name], check=True, timeout=15)
            work = '''
import os, pathlib, sys
root = pathlib.Path(sys.argv[1]); seed = root / 'seed.txt'
assert seed.read_bytes() == b'0123456789 zero one two\\n'
with seed.open('r+b', buffering=0) as f:
    f.seek(11); assert f.write(b'ZERO') == 4; os.fsync(f.fileno())
with (root / 'scratch.txt').open('xb', buffering=0) as f:
    assert f.write(b'created through the kernel\\n') == 27; os.fsync(f.fileno())
'''
            subprocess.run([sys.executable, '-c', work, point], check=True, timeout=30)
            assert request(port, 'GET', seed)[2] == initial.replace(b'zero', b'ZERO')
            assert request(port, 'GET', seed.replace('seed.txt', 'scratch.txt'))[2] == b'created through the kernel\n'
            print('PASS native reads/writes: create, offset update, fsync, and independent HTTP read-back')

            # A cwd inside the mount must make ordinary eject busy. Preserve the
            # same bridge after loss of the parent process, not a blank remount.
            with subprocess.Popen(['/bin/cat'], cwd=point, stdin=subprocess.PIPE, stdout=subprocess.DEVNULL) as hold:
                try:
                    client.post('/ui/unmount', {'id': m['id']}, 202)
                    until(lambda: client.list()[0], lambda m: m['status'] == 'mounted' and 'busy' in m['message'].lower(), 18)
                    assert mount_line(point) == line
                    client.proc.kill()  # Only the HTTP client, never its still-serving bridge.
                    client.proc.wait(timeout=5)
                    client.start()
                    m = until(lambda: next((m for m in client.list() if m['mountpoint'] == str(point)), {}),
                              lambda m: m.get('status') == 'mounted')
                    assert mount_line(point) == line
                    client.post('/ui/mounts', fields, 409)
                finally:
                    hold.stdin.close()
                    hold.wait(timeout=5)
            print('PASS busy/restart: volume survived without force-unmount and was recovered by the new client')
            if args.finder_eject:
                print(f'In Finder → Locations, verify the named volume {name!r}, open it, then eject it there.')
                assert input('Type the exact Finder volume name after eject: ') == name
            else:
                subprocess.run(['/usr/sbin/diskutil', 'unmount', point], check=True, timeout=15)
            until(lambda: next(m for m in client.list() if m['mountpoint'] == str(point)),
                  lambda m: m['status'] == 'stopped', 15)
            assert mount_line(point) is None and not point.exists()
            print('PASS external eject: bridge retired and private mountpoint removed' +
                  (' (Finder operator check)' if args.finder_eject else ' (Disk Arbitration, not Finder)'))
        finally:
            try:
                client.stop()
            except Exception:
                if point is not None and mount_line(point):
                    print(f'Scratch mount still attached at {point}; eject normally in Finder. Do not delete it.', file=sys.stderr)
                raise


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument('--finder-eject', action='store_true', help='also check the actual Finder Locations sidebar and eject there')
    mode.add_argument('--expect-denied', action='store_true', help='assert failure/cleanup in a known mount-denying sandbox')
    mode.add_argument('--expect-privacy-blocked', action='store_true', help='assert attachment/name and safe cleanup when Network Volumes policy blocks access')
    with tempfile.TemporaryDirectory(prefix='okdisk-native-acceptance-') as directory:
        exercise(Path(directory).resolve(), parser.parse_args())

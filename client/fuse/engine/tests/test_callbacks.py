"""Direct C callbacks -> real HTTP daemon -> real C core, with two scratch replicas."""
import contextlib
import http.client
import json
import os
from pathlib import Path
import re
import select
import socket
import subprocess
import sys
import tempfile
from urllib.parse import quote

HOST = "127.0.0.1"
ROOT = "mount & scope"
MEDIA = "cafe\u0301 + ? # %.bin"
BLOCK = 256 * 1024
MEDIA_SIZE = 9 * BLOCK + 421


def request(port, method, route, status, body=None):
    headers = {"X-OKDisk-Admin": "1"} if route.startswith("/api/") else {}
    if isinstance(body, dict):
        body = json.dumps(body).encode()
        headers["Content-Type"] = "application/json"
    elif body is not None:
        headers["Content-Type"] = "application/octet-stream"
    connection = http.client.HTTPConnection(HOST, port, timeout=25)
    try:
        connection.request(method, route, body=body, headers=headers)
        response = connection.getresponse()
        payload = response.read()
        assert response.status == status, (method, route, response.status, payload[:1000])
        return json.loads(payload) if response.headers["Content-Type"].startswith("application/json") else payload
    finally:
        connection.close()


@contextlib.contextmanager
def daemon(scratch, cli, service, tag):
    logs = scratch / (tag + ".log")
    with logs.open("wb") as log:
        args = [sys.executable, "-I", __file__, "--instrument", str(service),
                "--admin-port", "0", "--cli", str(cli), "--state", str(scratch / "state"),
                "--service-dir", str(scratch / "service"), "--shutdown-grace", "3",
                "--cli-timeout", "20", "--disk-reserve", "0", "--log-level", "INFO"]
        with subprocess.Popen(args, stdout=subprocess.PIPE, stderr=log, text=True) as proc:
            try:
                assert select.select([proc.stdout], [], [], 10)[0], "daemon startup timed out"
                line = proc.stdout.readline().strip()
                match = re.fullmatch(r"okdiskd: admin site http://127\.0\.0\.1:(\d+)/", line)
                assert match, line
                yield int(match[1]), logs
            except Exception:
                print(logs.read_text(), file=sys.stderr, end="")
                raise
            finally:
                if proc.poll() is None:
                    proc.terminate()
                    try:
                        proc.wait(timeout=10)
                    except subprocess.TimeoutExpired:
                        proc.kill()
                        proc.wait(timeout=5)
            assert proc.returncode == 0, proc.returncode


def enable_listener(admin):
    with socket.socket() as s:
        s.bind((HOST, 0))
        port = s.getsockname()[1]
    request(admin, "PUT", "/api/listener", 200, {"enabled": True, "host": HOST, "port": port})
    return port


def instrument(service):
    sys.path.insert(0, service)
    from okdisk_service.daemon import main
    from okdisk_service.userapi import UserApiHandler

    original_status = UserApiHandler.send_response
    original_header = UserApiHandler.send_header
    original_json = UserApiHandler.send_json

    def send_response(self, status, *args, **kwargs):
        print(f"ENGINE_HTTP {self.command} {self.path} {self.headers.get('Range', '-')} {status}",
              file=sys.stderr, flush=True)
        return original_status(self, status, *args, **kwargs)

    def send_header(self, key, value):
        if self.command == "GET" and self.headers.get("Range") and key == "Content-Length":
            print(f"ENGINE_BYTES {value}", file=sys.stderr, flush=True)
        return original_header(self, key, value)

    def send_json(self, code, *args, **kwargs):
        if self.command == "PATCH" and self.path.endswith("/disconnect") and code == 200:
            # The original handler has committed on both replicas. Lose only its response.
            print("ENGINE_LOST_REPLY", file=sys.stderr, flush=True)
            self.close_connection = True
            return None
        return original_json(self, code, *args, **kwargs)

    UserApiHandler.send_response = send_response
    UserApiHandler.send_header = send_header
    UserApiHandler.send_json = send_json
    sys.argv = ["okdiskd.py", *sys.argv[3:]]
    raise SystemExit(main())


def exercise(scratch, callbacks, cli, service):
    def run(phase):
        subprocess.run([callbacks, phase, str(port), did, ROOT], check=True, timeout=50)

    with daemon(scratch, cli, service, "initial") as (admin, log):
        for name in ("replica-a", "replica-b"):
            (scratch / name).mkdir()
            request(admin, "POST", "/api/stores", 200, {"path": str(scratch / name)})
        port = enable_listener(admin)
        did = request(port, "POST", "/v1/dirs", 201, {"name": "Engine tests", "replicas": 2})["id"]
        prefix = f"/v1/dirs/{did}"
        files = prefix + "/files/" + quote(ROOT) + "/"
        for path in (ROOT, ROOT + "/folder"):
            request(port, "POST", prefix + "/folders", 201, {"path": path})
        media = bytes((i * 17 + (i >> 15)) % 251 for i in range(MEDIA_SIZE))
        request(port, "PUT", files + quote(MEDIA), 201, media)
        request(port, "PUT", files + "sibling", 201, b"sibling")

        offset = log.stat().st_size
        run("browse")
        delta = log.read_text()[offset:]
        rows = re.findall(r"^ENGINE_HTTP (\S+) (\S+) (\S+) (\d+)$", delta, re.M)
        assert len(rows) == 5, rows
        assert rows[0] == ("GET", prefix + "/browse?path=" + quote(ROOT), "-", "200"), rows
        assert [row[2:] for row in rows[1:]] == [
            (f"bytes={i}-{end}", "206") for i, end in (
                (0, BLOCK - 1), (9 * BLOCK, MEDIA_SIZE - 1),
                (2 * BLOCK, 3 * BLOCK - 1), (3 * BLOCK, 4 * BLOCK - 1))], rows
        assert all(row[0:2] == ("GET", files + quote(MEDIA)) for row in rows[1:]), rows
        sizes = [int(n) for n in re.findall(r"^ENGINE_BYTES (\d+)$", delta, re.M)]
        assert sizes == [BLOCK, 421, BLOCK, BLOCK], sizes
        print(f"cold/warm browse+seek: one Browse, four aligned 206s, {sum(sizes):,} payload bytes", flush=True)
        run("write")
        request(port, "PUT", files + "conflict", 201, b"x")
        with subprocess.Popen([callbacks, "conflict", str(port), did, ROOT],
                              stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True) as handle:
            assert select.select([handle.stdout], [], [], 10)[0]
            assert handle.stdout.readline().strip() == "open"
            request(port, "PUT", files + "conflict", 201, b"y")
            handle.communicate("go\n", timeout=25)
            assert handle.returncode == 0, handle.returncode
        assert request(port, "GET", files + "conflict", 200) == b"y"
        request(port, "PUT", files + "disconnect", 201, b"old")
        run("ambiguous")
        assert log.read_text().count("ENGINE_LOST_REPLY") == 1
        assert request(port, "GET", files + "disconnect", 200) == bytes((0, 255, 128, 7, 13, 10, 0, 47, 99, 15))

    with daemon(scratch, cli, service, "restarted") as (admin, _log):
        port = request(admin, "GET", "/api/listener", 200)["status"]["port"]
        run("restarted")
    print("two-replica callback, persistence, conflict and lost-reply checks passed", flush=True)


if __name__ == "__main__":
    if sys.argv[1] == "--instrument":
        instrument(sys.argv[2])
    else:
        with tempfile.TemporaryDirectory(prefix="okfs-direct-") as tmp:
            exercise(Path(tmp).resolve(), *(Path(arg).resolve() for arg in sys.argv[1:]))

#!/usr/bin/env python3
"""Scratch-only, real packaged-backend acceptance test; see README.md."""

import argparse
import contextlib
import hashlib
import http.client
import json
import os
from pathlib import Path
import plistlib
import re
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time
from urllib.parse import quote, urlencode

LOOPBACK = "127.0.0.1"
DEFAULT_PORTS = {8770, 8771, 8772}
ADMIN = {"X-OKDisk-Admin": "1"}
LSOF = "/usr/sbin/lsof"
MOUNT = "/sbin/mount"
UMOUNT = "/sbin/umount"


def check(condition, message):
    if not condition:
        raise RuntimeError(message)


def stage(message):
    print(f"==> {message}", flush=True)


def lease(port=0):
    """Hold a loopback port without listening; also fence the planned outage."""
    while True:
        sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        try:
            sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            sock.bind((LOOPBACK, port))
            if sock.getsockname()[1] not in DEFAULT_PORTS:
                return sock
            check(port == 0, "refusing an OKDisk default port")
        except BaseException:
            sock.close()
            raise
        sock.close()


def tail(path, limit=4000):
    with path.open("rb") as src:
        src.seek(max(0, path.stat().st_size - limit))
        return src.read()


class Child:
    def __init__(self, name, command, root, env):
        self.name = name
        self.stdout = root / f"{name}.stdout"
        self.stderr = root / f"{name}.stderr"
        with self.stdout.open("wb") as out, self.stderr.open("wb") as err:
            self.process = subprocess.Popen(
                [str(arg) for arg in command], cwd=root, env=env,
                stdin=subprocess.DEVNULL, stdout=out, stderr=err, start_new_session=True,
            )

    def stop(self, require_zero=False):
        p = self.process
        if p.poll() is None:
            p.terminate()
            try:
                p.wait(timeout=30 if self.name == "mount" else 15)
            except subprocess.TimeoutExpired:
                # Escalate only against the session started by this harness.
                with contextlib.suppress(ProcessLookupError):
                    os.killpg(p.pid, signal.SIGKILL)
                p.wait(timeout=5)
                raise RuntimeError(f"{self.name} did not stop on SIGTERM; killed its process group")
        if require_zero:
            check(p.returncode == 0, f"{self.name} exit status {p.returncode}, expected 0")

    def owns(self, port):
        if self.process.poll() is not None:
            return False
        result = subprocess.run(
            [LSOF, "-nP", "-a", "-p", str(self.process.pid), f"-iTCP:{port}", "-sTCP:LISTEN", "-Fn"],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=3, check=False,
        )
        names = {line for line in result.stdout.splitlines() if line.startswith(b"n")}
        if names:
            check(names == {f"n{LOOPBACK}:{port}".encode()}, f"{self.name} not loopback-only: {names}")
        return result.returncode == 0 and bool(names) and self.process.poll() is None

    def await_listener(self, port):
        deadline = time.monotonic() + 15
        while time.monotonic() < deadline:
            check(self.process.poll() is None, f"{self.name} exited: {self.process.returncode}")
            if self.owns(port):
                return
            time.sleep(0.1)
        raise RuntimeError(f"cannot verify that {self.name} owns loopback port {port}; no HTTP probe sent")


class Endpoint:
    def __init__(self, owner, port, headers=None, upstream=None):
        self.owner = owner
        self.port = port
        self.headers = headers or {}
        self.upstream = upstream

    def request(self, method, path, *, body=None, headers=None, status=200):
        check(self.owner.owns(self.port), f"{self.owner.name} no longer owns loopback port {self.port}")
        if self.upstream:
            check(self.upstream.owner.owns(self.upstream.port), "refusing to proxy to an unowned upstream")
        request_headers = {**self.headers, **(headers or {})}
        if isinstance(body, dict):
            body = json.dumps(body).encode()
            request_headers["Content-Type"] = "application/json"
        conn = http.client.HTTPConnection(LOOPBACK, self.port, timeout=20)
        try:
            conn.request(method, path, body=body, headers=request_headers)
            response = conn.getresponse()
            data = response.read(1024 * 1024 + 1)
            check(len(data) <= 1024 * 1024, f"{method} {path}: unexpected response size")
            wanted = (status,) if isinstance(status, int) else status
            check(response.status in wanted,
                  f"{self.owner.name} {method} {path}: HTTP {response.status}, expected {wanted}: {data[:600]!r}")
            return {k.lower(): v for k, v in response.getheaders()}, data
        finally:
            conn.close()

    def json(self, method, path, **kwargs):
        headers, data = self.request(method, path, **kwargs)
        check(headers.get("content-type", "").split(";", 1)[0] == "application/json",
              f"{self.owner.name} {method} {path}: expected JSON, got {headers.get('content-type')}")
        obj = json.loads(data)
        check(isinstance(obj, dict), f"{method} {path}: expected a JSON object")
        return obj


def artifact(bundle, path, executable=False):
    candidate = (bundle / path).resolve(strict=True)
    check(bundle in candidate.parents and candidate.is_file(), f"missing or external bundle artifact: {candidate}")
    if executable:
        check(os.access(candidate, os.X_OK), f"not executable: {candidate}")
    return candidate


def outputs(command, timeout=10):
    return subprocess.run(command, capture_output=True, timeout=timeout, check=False)


def verify_bundle(app, role, helpers, resources):
    check(app.suffix == ".app", f"expected a packaged .app: {app}")
    signed = outputs(["/usr/bin/codesign", "--verify", "--deep", "--strict", str(app)], timeout=20)
    check(signed.returncode == 0, f"bundle verification failed for {app}: {signed.stderr!r}")
    executable = f"OKDisk{role}"
    icon = f"{executable}.icns"
    with artifact(app, "Contents/Info.plist").open("rb") as f:
        info = plistlib.load(f)
    check(info.get("CFBundleExecutable") == executable, f"wrong main executable in {app}")
    check(info.get("CFBundleIdentifier") == f"org.okdisk.v2.{role.lower()}", f"wrong bundle ID in {app}")
    check("OKDiskRole" not in info, f"runtime role selector present in {app}")
    check(info.get("CFBundleIconFile") == icon, f"wrong CFBundleIconFile in {app}: expected {icon}")
    for directory, expected in (("MacOS", {executable}), ("Helpers", helpers), ("Resources", resources | {icon})):
        path = app / "Contents" / directory
        names = {entry.name for entry in path.iterdir()} if path.exists() else set()
        check(names == expected, f"unexpected {directory} in {app}: expected {sorted(expected)}, got {sorted(names)}")
    artifact(app, f"Contents/Resources/{icon}")
    binary = artifact(app, f"Contents/MacOS/{executable}", executable=True)
    # Signatures can differ even if both bundles wrap the same compiled executable.
    result = outputs(["/usr/bin/xcrun", "dwarfdump", "--uuid", str(binary)])
    uuids = set(re.findall(rb"^UUID: ([0-9A-Fa-f-]+) ", result.stdout, re.MULTILINE))
    check(result.returncode == 0 and uuids, f"cannot read Mach-O UUID from {binary}: {result.stderr!r}")
    return uuids


def mounted_at(point):
    result = outputs([MOUNT])
    check(result.returncode == 0, f"mount table could not be read: {result.stderr!r}")
    marker = f" on {point} (".encode()
    return [line for line in result.stdout.splitlines() if marker in line]


def await_unmount(point, seconds):
    deadline = time.monotonic() + seconds
    while mounted_at(point):
        if time.monotonic() >= deadline:
            return False
        time.sleep(0.1)
    return True


def client_configure(client, user_port):
    config = client.json("GET", "/ui/config")
    check(config["host"] == "" and config["port"] == 0, "fresh client is already configured")
    token = config.get("token")
    check(isinstance(token, str) and token, "no client UI session token")
    configured = client.json(
        "POST", "/ui/config", body=urlencode({"host": LOOPBACK, "port": user_port}).encode(),
        headers={"Origin": f"http://{LOOPBACK}:{client.port}", "X-OKDisk-UI-Token": token,
                 "Content-Type": "application/x-www-form-urlencoded"},
    )
    check((configured["host"], configured["port"]) == (LOOPBACK, user_port), "client did not save endpoint")


def verified(endpoint, route, expected, *, degraded=False):
    headers, body = endpoint.request("GET", route)
    check(body == expected, f"{endpoint.owner.name}: wrong download bytes (length {len(body)})")
    check(headers.get("x-content-sha256") == hashlib.sha256(expected).hexdigest(),
          f"{endpoint.owner.name}: wrong SHA-256 header")
    check((headers.get("x-okdisk-degraded") == "1") == degraded, f"wrong degraded marker: {headers}")
    check(headers.get("x-okdisk-latest-unknown") != "1", "server could not prove current generation")
    generation = headers.get("x-okdisk-generation", "")
    check(generation.isdecimal(), "download is missing a numeric generation")
    return int(generation)


def live_mount(run, upstream, dir_id, folder, filename, expected):
    point = run.mountpoint
    point.mkdir()
    check(not mounted_at(point), f"scratch mountpoint already mounted: {point}")
    check(upstream.owner.owns(upstream.port), "upstream not owned before mount")
    proc = run.start("mount", [run.mount, "--host", LOOPBACK, "--port", upstream.port,
                               "--dir", dir_id, "--path", folder, "--mountpoint", point])
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline:
        if proc.process.poll() is not None or b"READY\n" in tail(proc.stdout).splitlines(keepends=True):
            break
        time.sleep(0.1)
    ready = tail(proc.stdout) == b"READY\n"
    if run.args.live_mount == "expect-denied":
        check(proc.process.poll() is not None and proc.process.returncode > 0,
              "expected a nonzero helper exit, not a running, successful or killed helper")
        check(not tail(proc.stdout), "denied helper must not announce readiness")
        check(re.search(rb"permission denied|operation not permitted|not supported|not privileged",
                        tail(proc.stderr), re.IGNORECASE), "missing native permission/unsupported diagnostic")
        check(not mounted_at(point) and not any(point.iterdir()), "denied mount left a mount or local files")
        return
    check(ready and proc.process.poll() is None, "mount helper did not signal READY and remain alive")
    entries = mounted_at(point)
    check(len(entries) == 1 and b"read-only" in entries[0], f"expected actual read-only mount: {entries}")
    ls = outputs(["/bin/ls", "-1", str(point)])
    check(ls.returncode == 0 and filename.encode() in ls.stdout.splitlines(), f"mounted ls failed: {ls}")
    cat = outputs(["/bin/cat", str(point / filename)])
    check(cat.returncode == 0 and cat.stdout == expected, f"mounted read returned wrong bytes: {cat.stderr!r}")
    proc.stop(require_zero=True)
    check(await_unmount(point, 5) and not any(point.iterdir()), "helper exit left a mount or local files")


class Run:
    def __init__(self, args, root):
        self.args, self.root = args, root
        self.children = []
        self.mountpoint = root / "mountpoint" if args.live_mount else None
        self.env = {"PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "LC_ALL": "C",
                    "HOME": str(root / "home"), "TMPDIR": str(root / "tmp")}
        for name in ("home", "tmp", "client-state", "store-a", "store-b"):
            (root / name).mkdir()

    def start(self, name, command):
        child = Child(name, command, self.root, self.env)
        self.children.append(child)
        return child

    def scenario(self):
        args, root = self.args, self.root
        server = args.server_app.resolve(strict=True)
        client = args.client_app.resolve(strict=True)
        stage("Verify signed app identities, distinct Mach-O executables and role-only bundle contents")
        server_uuids = verify_bundle(server, "Server", {"okdiskctl"}, {"service"})
        client_uuids = verify_bundle(client, "Client", {"okdisk-client", "okdisk-mount"}, set())
        check(server_uuids.isdisjoint(client_uuids), "Server and Client share a compiled main executable")
        daemon = artifact(server, "Contents/Resources/service/okdiskd.py")
        core = artifact(server, "Contents/Helpers/okdiskctl", executable=True)
        client_bin = artifact(client, "Contents/Helpers/okdisk-client", executable=True)
        self.mount = artifact(client, "Contents/Helpers/okdisk-mount", executable=True)
        # Never use bare build products or ambient state/config. -I/-B match the bundle launcher's Python mode.
        with lease() as admin_lease, lease() as user_lease, lease() as client_lease:
            admin_port = admin_lease.getsockname()[1]
            user_port = user_lease.getsockname()[1]
            client_port = client_lease.getsockname()[1]
            check(len({admin_port, user_port, client_port}) == 3, "port allocations must be distinct")
            server_command = [sys.executable, "-I", "-B", "-u", daemon, "--cli", core,
                              "--state", root / "core-state", "--service-dir", root / "service-state",
                              "--admin-port", admin_port, "--cli-timeout", 12, "--shutdown-grace", 8]
            client_command = [client_bin, "--port", client_port, "--state", root / "client-state"]
            admin_lease.close()
            stage("Start packaged daemon and register two empty stores")
            s = self.start("server", server_command)
            s.await_listener(admin_port)
            admin, upstream = Endpoint(s, admin_port, ADMIN), Endpoint(s, user_port)
            service = admin.json("GET", "/api/status")["service"]
            check(service["cli_available"] and Path(service["cli"]).resolve() == core and
                  service["state"] == str(root / "core-state") and
                  service["service_dir"] == str(root / "service-state"),
                  f"unexpected post-launch service paths: {service}")
            listener = admin.json("GET", "/api/listener")
            check(listener["config"]["enabled"] is False and not listener["status"]["running"],
                  "fresh state unexpectedly has a user listener")
            store_a, store_b = root / "store-a", root / "store-b"
            ids = [admin.json("POST", "/api/stores", body={"path": str(p)})["id"] for p in (store_a, store_b)]
            check(len(set(ids)) == 2, "stores did not register independently")

            def assert_stores(api, online):
                stores = api.json("GET", "/api/status")["core"]["stores"]
                actual = {s["id"]: (s["path"], s["online"]) for s in stores}
                expected = dict(zip(ids, zip(map(str, (store_a, store_b)), online)))
                check(len(stores) == 2 and actual == expected, f"unexpected scratch store state: {actual}")

            assert_stores(admin, (True, True))
            stage("Enable loopback user API, create a replicated tree, and upload binary data")
            user_lease.close()
            status = admin.json("PUT", "/api/listener", body={"enabled": True, "host": LOOPBACK,
                                "port": user_port, "max_upload_bytes": 1048576})["status"]
            check(status["running"] and status["host"] == LOOPBACK and status["port"] == user_port,
                  f"unexpected user listener: {status}")
            check(upstream.json("GET", "/v1/health").get("ok") is True, "bad user health response")
            name, folder, filename = "Acceptance tree", "Test folder", "data + proof.bin"
            dir_id = upstream.json("POST", "/v1/dirs", body={"name": name, "replicas": 2}, status=201)["id"]
            check(re.fullmatch(r"[0-9a-f]{32}", dir_id), f"invalid directory ID: {dir_id}")
            base = f"/v1/dirs/{dir_id}"
            file_route = f"{base}/files/{quote(folder, safe='')}/{quote(filename, safe='')}"
            browse = f"{base}/browse?{urlencode({'path': folder}, quote_via=quote)}"
            upstream.json("POST", f"{base}/folders", body={"path": folder}, status=201)
            v1, v2 = bytes(range(256)) * 31, b"revision 2\0" + bytes(reversed(range(256))) * 37

            def upload(data):
                upstream.json("PUT", file_route, body=data, status=201,
                              headers={"Content-Type": "application/octet-stream",
                                       "X-Content-SHA256": hashlib.sha256(data).hexdigest()})

            def assert_dirs(api):
                dirs = api.json("GET", "/v1/dirs")["dirs"]
                check(len(dirs) == 1 and dirs[0]["id"] == dir_id and dirs[0]["name"] == name and
                      dirs[0]["replicas"] == 2, f"unexpected dirs: {dirs}")

            def assert_browse(api, data):
                entries = api.json("GET", f"{base}/browse")["entries"]
                check([(e["path"], e["kind"]) for e in entries] == [(folder, "folder")],
                      f"wrong root tree: {entries}")
                entries = api.json("GET", browse)["entries"]
                check([(e["path"], e["kind"], e["size"]) for e in entries] ==
                      [(f"{folder}/{filename}", "file", len(data))], f"wrong nested tree: {entries}")

            upload(v1)
            stage("Configure packaged C client; list, browse and verify exact downloaded bytes")
            client_lease.close()
            c = self.start("client", client_command)
            c.await_listener(client_port)
            local = Endpoint(c, client_port, upstream=upstream)
            client_configure(local, user_port)
            assert_dirs(local)
            assert_browse(local, v1)
            generation1 = verified(local, file_route, v1)

            stage("Overwrite upstream, verify fresh browse/download through the same client")
            upload(v2)
            assert_browse(local, v2)
            generation2 = verified(local, file_route, v2)
            check(generation2 > generation1, "overwrite did not advance the visible generation")

            stage("Hide one store, verify degraded read, restore store and verify normal read")
            hidden = root / "store-a.offline"
            store_a.rename(hidden)
            try:
                assert_stores(admin, (False, True))
                check(verified(local, file_route, v2, degraded=True) == generation2,
                      "degraded read did not return the updated generation")
            finally:
                hidden.rename(store_a)
            assert_stores(admin, (True, True))
            verified(local, file_route, v2)

            stage("Stop owned upstream; client must return an error, not cached content")
            s.stop(require_zero=True)
            # A non-listening reservation keeps other local programs from taking this port
            # during the outage assertion. If anything already took it, fail without proxying.
            with lease(user_port), lease(admin_port):
                offline = Endpoint(c, client_port)
                for route in ("/v1/dirs", file_route):
                    headers, data = offline.request("GET", route, status=(502, 504))
                    check(headers.get("content-type", "").split(";", 1)[0] == "application/json",
                          f"outage response was not JSON: {headers}")
                    error = json.loads(data)
                    check(error.get("error") in ("upstream_unavailable", "upstream_timeout"),
                          f"wrong outage error: {error}")

            stage("Restart server and client on the same scratch state; verify persisted data/config")
            s = self.start("server-restart", server_command)
            s.await_listener(admin_port)
            s.await_listener(user_port)
            upstream = Endpoint(s, user_port)
            assert_stores(Endpoint(s, admin_port, ADMIN), (True, True))
            local = Endpoint(c, client_port, upstream=upstream)
            assert_dirs(local)
            verified(local, file_route, v2)
            c.stop(require_zero=True)
            with lease(client_port):
                pass
            c = self.start("client-restart", client_command)
            c.await_listener(client_port)
            local = Endpoint(c, client_port, upstream=upstream)
            assert_dirs(local)
            assert_browse(local, v2)
            verified(local, file_route, v2)

            if args.live_mount:
                stage(f"Live native mount ({args.live_mount})")
                # The server does not guarantee HTTP Range; use a single tiny whole-file read.
                tiny_name, tiny = "mount.txt", b"OKDisk native read\n"
                upstream.json("PUT", f"{base}/files/{quote(folder, safe='')}/{tiny_name}",
                              body=tiny, status=201)
                live_mount(self, upstream, dir_id, folder, tiny_name, tiny)
            else:
                stage("Live mount skipped (opt in with --live-mount)")

    def cleanup(self):
        problems = []
        for child in reversed(self.children):
            try:
                child.stop(require_zero=child.process.poll() is None)
            except Exception as exc:
                problems.append(str(exc))
        safe_to_remove = not problems and all(child.process.poll() is not None for child in self.children)
        if self.mountpoint:
            try:
                if mounted_at(self.mountpoint):
                    problems.append(f"helper leaked its scratch mount: {self.mountpoint}")
                    result = outputs([UMOUNT, str(self.mountpoint)])
                    if result.returncode:
                        problems.append(f"non-privileged fallback unmount failed: {result.stderr!r}")
                safe_to_remove &= not mounted_at(self.mountpoint)
            except Exception as exc:
                problems.append(f"cannot confirm unmount: {exc}")
                safe_to_remove = False
        return problems, safe_to_remove


def interrupted(signum, _frame):
    raise InterruptedError(f"interrupted by signal {signum}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--server-app", type=Path, default=Path("build/OKDisk Server.app"))
    parser.add_argument("--client-app", type=Path, default=Path("build/OKDisk Client.app"))
    parser.add_argument("--live-mount", nargs="?", const="require", choices=("require", "expect-denied"),
                        help="require a real mount, or assert a native denial explicitly")
    parser.add_argument("--keep-scratch", action="store_true", help="retain scratch state and logs")
    args = parser.parse_args()
    if sys.platform != "darwin" or os.geteuid() == 0:
        parser.error("run on macOS as a regular user (no sudo)")
    if not os.access(LSOF, os.X_OK):
        parser.error(f"{LSOF} is required to verify listener ownership")
    os.umask(0o077)
    root = Path(tempfile.mkdtemp(prefix="okdisk-acceptance-")).resolve()
    print(f"Scratch: {root}", flush=True)
    run = None
    error = None
    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, interrupted)
    try:
        run = Run(args, root)
        run.scenario()
    except Exception as exc:
        error = exc
    finally:
        # Don't let a second terminal signal interrupt owned-process/mount teardown.
        for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
            signal.signal(sig, signal.SIG_IGN)
        problems, safe = run.cleanup() if run else ([], True)
        if error or problems:
            print(f"FAIL: {error!r}" if error else "FAIL: cleanup", file=sys.stderr)
            for problem in problems:
                print(problem, file=sys.stderr)
            for child in run.children if run else ():
                for log in (child.stdout, child.stderr):
                    text = tail(log).decode(errors="replace").strip()
                    if text:
                        print(f"--- {log.name} (tail) ---\n{text}", file=sys.stderr)
        if safe and not args.keep_scratch:
            shutil.rmtree(root)
        else:
            print(f"Scratch retained: {root}", file=sys.stderr)
    if error or problems:
        return 1
    print("PASS: packaged macOS OKDisk acceptance", flush=True)
    return 0


if __name__ == "__main__":
    sys.exit(main())

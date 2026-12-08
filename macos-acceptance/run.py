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

import benchmark as bench
from bundle_layout import verify_client_layout, verify_client_links


LOOPBACK = "127.0.0.1"
DEFAULT_PORTS = {8770, 8771, 8772}
ADMIN = {"X-OKDisk-Admin": "1"}
LSOF = "/usr/sbin/lsof"
FORM = "application/x-www-form-urlencoded"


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
                p.wait(timeout=15)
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


def bundle_info(bundle):
    with artifact(bundle, "Contents/Info.plist").open("rb") as f:
        return plistlib.load(f)


def verify_bundle(app, role, helpers, resources, bundle_id):
    check(app.suffix == ".app", f"expected a packaged .app: {app}")
    signed = outputs(["/usr/bin/codesign", "--verify", "--deep", "--strict", str(app)], timeout=20)
    check(signed.returncode == 0, f"bundle verification failed for {app}: {signed.stderr!r}")
    executable = f"OKDisk{role}"
    icon = f"{executable}.icns"
    info = bundle_info(app)
    check(info.get("CFBundleExecutable") == executable, f"wrong main executable in {app}")
    check(info.get("CFBundleIdentifier") == bundle_id, f"wrong bundle ID in {app}")
    check("OKDiskRole" not in info, f"runtime role selector present in {app}")
    check(info.get("CFBundleIconFile") == icon, f"wrong CFBundleIconFile in {app}: expected {icon}")
    for directory, expected in (("MacOS", {executable}), ("Helpers", helpers), ("Resources", resources | {icon})):
        path = app / "Contents" / directory
        names = {entry.name for entry in path.iterdir()} if path.exists() else set()
        check(names == expected, f"unexpected {directory} in {app}: expected {sorted(expected)}, got {sorted(names)}")
    if role == "Client":
        verify_client_layout(app)
        verify_client_links(app)
    else:
        check(not os.path.lexists(app / "Contents/PlugIns"), "unexpected Server plug-in directory")
    artifact(app, f"Contents/Resources/{icon}")
    binary = artifact(app, f"Contents/MacOS/{executable}", executable=True)
    # Signatures can differ even if both bundles wrap the same compiled executable.
    result = outputs(["/usr/bin/xcrun", "dwarfdump", "--uuid", str(binary)])
    uuids = set(re.findall(rb"^UUID: ([0-9A-Fa-f-]+) ", result.stdout, re.MULTILINE))
    check(result.returncode == 0 and uuids, f"cannot read Mach-O UUID from {binary}: {result.stderr!r}")
    return uuids


def client_token(client, expected_endpoint):
    config = client.json("GET", "/ui/config")
    check((config["host"], config["port"]) == expected_endpoint, "unexpected client endpoint")
    token = config.get("token")
    check(isinstance(token, str) and token, "no client UI session token")
    return {"Origin": f"http://{LOOPBACK}:{client.port}", "X-OKDisk-UI-Token": token}


def post_form(client, route, fields, ui, *, status=200):
    return client.json("POST", route, body=urlencode(fields).encode(), status=status,
                       headers={**ui, "Content-Type": FORM})


def file_route(base, path):
    return f"{base}/files/{quote(path, safe='/')}"


def browse(endpoint, base, path=""):
    route = f"{base}/browse"
    if path:
        route += "?" + urlencode({"path": path}, quote_via=quote)
    return endpoint.json("GET", route)["entries"]


class Replicas:
    def __init__(self, stores, ids):
        self.stores = stores
        self.ids = ids

    def commit(self, dir_id, generation, op, path=None):
        records = [p / "dirs" / dir_id / "commits" / f"{generation:020}.json" for p in self.stores]
        a, b = (record.read_bytes() for record in records)
        check(a == b, f"generation {generation} differs across stores: {records}")
        obj = json.loads(a)
        check(obj["generation"] == generation and obj["dir_id"] == dir_id and obj["op"] == op and
              obj["replicas"] == 2 and set(obj["stores"]) == set(self.ids), f"unexpected replica commit: {obj}")
        if path is not None:
            check(obj["path"] == path, f"generation {generation} committed the wrong path: {obj}")

    def payload(self, data):
        digest = hashlib.sha256(data).hexdigest()
        for store in self.stores:
            obj = store / "objects" / digest[:2] / digest
            check(obj.read_bytes() == data, f"wrong replicated payload on {store}: {digest}")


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


class Run:
    def __init__(self, args, root):
        self.args, self.root = args, root
        self.children = []
        self.env = {"PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "LC_ALL": "C",
                    "HOME": str(root / "home"), "TMPDIR": str(root / "tmp")}
        for name in ("home", "tmp", "client-state", "store-a", "store-b"):
            (root / name).mkdir()

    def start(self, name, command):
        child = Child(name, command, self.root, self.env)
        self.children.append(child)
        return child

    def benchmark(self, local, upstream, base, folder):
        for round_id in range(1, self.args.bench_rounds + 1):
            trial = f"Benchmark {round_id}"
            parent = f"{folder}/{trial}"
            stage(f"Benchmark round {round_id}: seed a fresh tree outside timing")
            expected = bench.seed(upstream, base, parent, trial)
            check(local.owner.owns(local.port) and upstream.owner.owns(upstream.port),
                  "refusing to benchmark unowned listeners")
            for row in bench.measure(bench.BrowserHTTP(local, base, parent), expected, upstream.owner.stderr):
                print("BENCH " + json.dumps({"round": round_id, **row}), flush=True)

    def scenario(self):
        args, root = self.args, self.root
        server = args.server_app.resolve(strict=True)
        client = args.client_app.resolve(strict=True)
        stage("Verify signed app identities, distinct Mach-O executables and role-only bundle contents")
        server_uuids = verify_bundle(server, "Server", {"okdiskctl"}, {"service"}, "org.okdisk.v2.server")
        client_uuids = verify_bundle(client, "Client", {"okdisk-client"}, set(), "org.okdisk.v2.client")
        check(server_uuids.isdisjoint(client_uuids), "Server and Client share a compiled main executable")
        # Run both backends from intact, relocated copies of the signed bundles.
        for app, name in ((server, "OKDisk Server.app"), (client, "OKDisk Client.app")):
            copy = root / name
            result = outputs(["/usr/bin/ditto", app, copy], timeout=30)
            check(result.returncode == 0, f"cannot stage intact bundle: {result.stderr!r}")
        server, client = root / "OKDisk Server.app", root / "OKDisk Client.app"
        verify_bundle(server, "Server", {"okdiskctl"}, {"service"}, "org.okdisk.v2.server")
        verify_bundle(client, "Client", {"okdisk-client"}, set(), "org.okdisk.v2.client")
        daemon = artifact(server, "Contents/Resources/service/okdiskd.py")
        core = artifact(server, "Contents/Helpers/okdiskctl", executable=True)
        client_bin = artifact(client, "Contents/Helpers/okdisk-client", executable=True)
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
            stage("Enable the owned loopback user API and configure the packaged C client")
            user_lease.close()
            status = admin.json("PUT", "/api/listener", body={"enabled": True, "host": LOOPBACK,
                                "port": user_port, "max_upload_bytes": bench.MEDIA_SIZE
                                if args.benchmark_http_only else 1048576})["status"]
            check(status["running"] and status["host"] == LOOPBACK and status["port"] == user_port,
                  f"unexpected user listener: {status}")
            check(upstream.json("GET", "/v1/health").get("ok") is True, "bad user health response")
            client_lease.close()
            c = self.start("client", client_command)
            c.await_listener(client_port)
            local = Endpoint(c, client_port, upstream=upstream)
            stage("Verify the browser assets are served by the packaged C helper")
            for path, mime, markers in (
                    ("/", "text/html", (b"OKDisk Client", b"/app.js", b"/style.css")),
                    ("/app.js", "text/javascript", (b"/ui/config",)),
                    ("/style.css", "text/css", ())):
                headers, data = local.request("GET", path)
                check(headers.get("content-type", "").split(";", 1)[0] == mime and data and
                      all(marker in data for marker in markers), f"missing or invalid browser asset: {path}")
            ui = client_token(local, ("", 0))
            configured = post_form(local, "/ui/config", {"host": LOOPBACK, "port": user_port}, ui)
            check((configured["host"], configured["port"]) == (LOOPBACK, user_port), "client did not save endpoint")
            ui = client_token(local, (LOOPBACK, user_port))
            replicas = Replicas((store_a, store_b), ids)

            stage("Create a two-replica dir and folder through the token-protected C proxy")
            name, folder, filename = "Acceptance tree", "Test folder", "data + proof.bin"
            dir_body = {"name": name, "replicas": 2}
            local.request("POST", "/v1/dirs", body=dir_body, headers={"Origin": ui["Origin"]}, status=403)
            check(upstream.json("GET", "/v1/dirs")["dirs"] == [], "tokenless write reached server")
            dir_id = local.json("POST", "/v1/dirs", body=dir_body, headers=ui, status=201)["id"]
            check(re.fullmatch(r"[0-9a-f]{32}", dir_id), f"invalid directory ID: {dir_id}")
            base = f"/v1/dirs/{dir_id}"
            relative = f"{folder}/{filename}"
            route = file_route(base, relative)

            def assert_dirs(api):
                dirs = api.json("GET", "/v1/dirs")["dirs"]
                check(len(dirs) == 1 and dirs[0]["id"] == dir_id and dirs[0]["name"] == name and
                      dirs[0]["replicas"] == 2 and dirs[0]["latest_unknown"] is False, f"unexpected dirs: {dirs}")
                return dirs[0]["generation"]

            replicas.commit(dir_id, assert_dirs(upstream), "create")
            local.json("POST", f"{base}/folders", body={"path": folder}, headers=ui, status=201)
            replicas.commit(dir_id, assert_dirs(upstream), "folder_create", folder)
            check(browse(upstream, base, folder) == [], "created folder is not empty on server")
            if args.benchmark_http_only:
                self.benchmark(local, upstream, base, folder)
                return

            v1 = hashlib.shake_256(b"proxy upload").digest(96 * 1024 + 7)
            v2 = hashlib.shake_256(b"proxy overwrite").digest(128 * 1024 + 3)

            def assert_browse(api, data):
                entries = browse(api, base)
                check([(e["path"], e["kind"]) for e in entries] == [(folder, "folder")],
                      f"wrong root tree: {entries}")
                entries = browse(api, base, folder)
                check([(e["path"], e["kind"], e["size"]) for e in entries] ==
                      [(relative, "file", len(data))], f"wrong nested tree: {entries}")

            def upload_and_verify(data):
                local.json("PUT", route, body=data, status=201,
                           headers={**ui, "Content-Type": "application/octet-stream",
                                    "X-Content-SHA256": hashlib.sha256(data).hexdigest()})
                assert_browse(upstream, data)
                generation = verified(upstream, route, data)
                replicas.commit(dir_id, generation, "put", relative)
                replicas.payload(data)
                assert_browse(local, data)
                check(verified(local, route, data) == generation, "proxy and server generations differ")
                return generation

            stage("Upload binary data through the proxy and verify the real server and both stores")
            assert_dirs(local)
            generation1 = upload_and_verify(v1)
            stage("Overwrite through the same proxy and verify an advanced generation on both stores")
            generation2 = upload_and_verify(v2)
            check(generation2 > generation1, "overwrite did not advance the visible generation")

            stage("Hide one store, verify degraded read, restore store and verify normal read")
            hidden = root / "store-a.offline"
            store_a.rename(hidden)
            try:
                assert_stores(admin, (False, True))
                check(verified(local, route, v2, degraded=True) == generation2,
                      "degraded read did not return the updated generation")
            finally:
                hidden.rename(store_a)
            assert_stores(admin, (True, True))
            verified(local, route, v2)

            stage("Stop owned upstream; client must return an error, not cached content")
            s.stop(require_zero=True)
            # A non-listening reservation keeps other local programs from taking this port
            # during the outage assertion. If anything already took it, fail without proxying.
            with lease(user_port), lease(admin_port):
                offline = Endpoint(c, client_port)
                for offline_route in ("/v1/dirs", route):
                    headers, data = offline.request("GET", offline_route, status=(502, 504))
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
            admin = Endpoint(s, admin_port, ADMIN)
            assert_stores(admin, (True, True))
            local = Endpoint(c, client_port, upstream=upstream)
            assert_dirs(local)
            verified(local, route, v2)
            c.stop(require_zero=True)
            with lease(client_port):
                pass
            c = self.start("client-restart", client_command)
            c.await_listener(client_port)
            local = Endpoint(c, client_port, upstream=upstream)
            assert_dirs(local)
            assert_browse(local, v2)
            verified(local, route, v2)

            ui = client_token(local, (LOOPBACK, user_port))

            def assert_deleted(kind, path, op):
                items = admin.json("GET", "/admin/bin")["items"]
                matches = [item for item in items if (item["dir"], item["kind"], item["path"]) == (dir_id, kind, path)]
                check(len(matches) == 1 and matches[0]["latest_unknown"] is False,
                      f"server bin did not confirm {kind} deletion: {items}")
                replicas.commit(dir_id, matches[0]["deleted_generation"], op, path)

            stage("Delete the file, folder and managed dir through the proxy; verify server bin and replicas")
            local.json("DELETE", route, headers=ui)
            for api in (upstream, local):
                api.request("GET", route, status=404)
                check(relative not in {e["path"] for e in browse(api, base, folder)}, "deleted file still listed")
            assert_deleted("file", relative, "trash")
            local.json("DELETE", f"{base}/folders", body={"path": folder}, headers=ui)
            check(browse(upstream, base) == [], "deleted folder still listed on server")
            assert_deleted("folder", folder, "trash_folder")
            local.json("DELETE", base, headers=ui)
            for api in (upstream, local):
                check(api.json("GET", "/v1/dirs")["dirs"] == [], "deleted dir still listed")
            assert_deleted("dir", "", "dir_trash")

    def cleanup(self):
        problems = []
        for child in reversed(self.children):
            try:
                child.stop(require_zero=True)
            except Exception as exc:
                problems.append(str(exc))
        return problems, not problems


def interrupted(signum, _frame):
    raise InterruptedError(f"interrupted by signal {signum}")


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--server-app", type=Path, default=Path("build/OKDisk Server.app"))
    parser.add_argument("--client-app", type=Path, default=Path("build/OKDisk Client.app"))
    parser.add_argument("--benchmark-http-only", action="store_true",
                        help="measure packaged browser HTTP routes instead of the default write scenario")
    parser.add_argument("--bench-rounds", type=int, help="number of HTTP benchmark rounds (default: 2)")
    parser.add_argument("--keep-scratch", action="store_true", help="retain scratch state and logs")
    args = parser.parse_args(argv)
    if args.bench_rounds is not None and (not args.benchmark_http_only or not 1 <= args.bench_rounds <= 10):
        parser.error("--bench-rounds must be between 1 and 10 and requires --benchmark-http-only")
    args.bench_rounds = 2 if args.bench_rounds is None else args.bench_rounds
    if sys.platform != "darwin" or os.geteuid() == 0:
        parser.error("run on macOS as a regular user (no sudo)")
    if not os.access(LSOF, os.X_OK):
        parser.error(f"{LSOF} is required to verify listener ownership")
    os.umask(0o077)
    root = Path(tempfile.mkdtemp(prefix="okdisk-acceptance-")).resolve()
    print(f"Scratch: {root}", flush=True)
    run, error = None, None
    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, interrupted)
    try:
        run = Run(args, root)
        run.scenario()
    except Exception as exc:
        error = exc
    finally:
        # Do not interrupt teardown of owned child processes with a second signal.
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
    print("PASS: packaged browser HTTP benchmark" if args.benchmark_http_only else
          "PASS: packaged macOS OKDisk browser and replication acceptance", flush=True)
    return 0


if __name__ == "__main__":
    sys.exit(main())

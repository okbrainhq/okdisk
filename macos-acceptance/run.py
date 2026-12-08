#!/usr/bin/env python3
"""Scratch-only, real packaged-backend acceptance test; see README.md."""

import argparse
import contextlib
from dataclasses import dataclass
import fcntl
import hashlib
import http.client
import json
import os
from pathlib import Path
import plistlib
import re
import select
import shutil
import signal
import socket
import stat
import subprocess
import sys
import tempfile
import time
from urllib.parse import quote, unquote_to_bytes, urlencode

import benchmark as bench
import finder_copy as fc
from mount_io import COPY, EDIT, FINAL, NESTED, REPLACEMENT, TRUNCATED
from mount_io import ORIGINAL as MOUNT_FILE, RENAMED as MOUNT_RENAMED, TEMP as MOUNT_TEMP

MOUNT_IO = Path(__file__).with_name("mount_io.py").resolve()
OBSERVER = Path(__file__).with_name("volume_observer.m").resolve()
VOLUME_NAMESPACE = "okdisk-native-fskit-v1-"
FS_TYPE = "okdisk"
FS_EXECUTABLE = "OKDiskFilesystem"
SESSION_NAME = re.compile(r"[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}\.okdisk-session")
SESSION_MAGIC = b"OKDisk-FSKit-session-v1"
SESSION_FIELDS = (len(SESSION_MAGIC) + 1, 46, 6, 33, 1025, 72)
SKIP = 77

LOOPBACK = "127.0.0.1"
DEFAULT_PORTS = {8770, 8771, 8772}
ADMIN = {"X-OKDisk-Admin": "1"}
LSOF = "/usr/sbin/lsof"
MOUNT_WAIT = 45
FS_WAIT = 60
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

    def stop(self, require_zero=False, *, allow_kill=True):
        p = self.process
        if p.poll() is None:
            p.terminate()
            try:
                p.wait(timeout=15 if allow_kill else MOUNT_WAIT)
            except subprocess.TimeoutExpired:
                if not allow_kill:
                    raise RuntimeError(f"{self.name} (PID {p.pid}) did not stop; refusing to kill a mount owner")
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
    if role == "Server":
        check(not os.path.lexists(app / "Contents/PlugIns"), "unexpected Server plug-in directory")
    artifact(app, f"Contents/Resources/{icon}")
    binary = artifact(app, f"Contents/MacOS/{executable}", executable=True)
    # Signatures can differ even if both bundles wrap the same compiled executable.
    result = outputs(["/usr/bin/xcrun", "dwarfdump", "--uuid", str(binary)])
    uuids = set(re.findall(rb"^UUID: ([0-9A-Fa-f-]+) ", result.stdout, re.MULTILINE))
    check(result.returncode == 0 and uuids, f"cannot read Mach-O UUID from {binary}: {result.stderr!r}")
    return uuids


def verify_extension(client, client_id):
    plugins = client / "Contents/PlugIns"
    check(plugins.is_dir() and plugins.resolve() == plugins, "Client has no internal PlugIns directory")
    entries = list(plugins.iterdir())
    check(len(entries) == 1 and entries[0].suffix == ".appex" and entries[0].is_dir() and
          entries[0].resolve() == entries[0], "expected exactly one internal Client .appex")
    extension = entries[0]
    expected_id = f"{client_id}.filesystem"
    info = bundle_info(extension)
    check((info.get("CFBundleIdentifier"), info.get("CFBundleExecutable"), info.get("CFBundlePackageType")) ==
          (expected_id, FS_EXECUTABLE, "XPC!"), f"expected first-party FSKit extension {expected_id}: {extension}")
    attributes = info.get("EXAppExtensionAttributes", {})
    check(attributes.get("EXExtensionPointIdentifier") == "com.apple.fskit.fsmodule" and
          attributes.get("FSShortName") == FS_TYPE and attributes.get("FSSupportsPathURLs") is True and
          attributes.get("FSRequiresSecurityScopedPathURLResources") is True and
          not attributes.get("FSSupportsBlockResources") and not attributes.get("FSSupportsGenericURLResources"),
          f"wrong first-party FSKit resource metadata: {extension}")
    artifact(extension, f"Contents/MacOS/{FS_EXECUTABLE}", executable=True)
    signed = outputs(["/usr/bin/codesign", "--verify", "--strict", f'-R=identifier "{expected_id}"', extension], timeout=20)
    check(signed.returncode == 0, f"invalid first-party nested signature: {signed.stderr!r}")
    stage(f"Verified signed first-party FSKit extension: {expected_id} ({FS_TYPE})")
    return extension


@dataclass(frozen=True)
class Volume:
    point: Path
    source: str
    kind: str
    owner: int
    fskit: bool
    flags_ok: bool
    fsid: tuple[int, int]

    @property
    def identity(self):
        return self.source, self.fsid


def parse_mount_table(data):
    fields = data.split(b"\0")
    width = 8
    check(fields[-1] == b"" and len(fields) > 1 and (len(fields) - 1) % width == 0,
          "invalid Darwin mount-table observer output")
    entries = []
    for i in range(0, len(fields) - 1, width):
        point, source, kind, owner, fskit, flags_ok, fsid0, fsid1 = fields[i:i + width]
        check(point.startswith(b"/") and owner.isdigit() and fskit in (b"0", b"1") and flags_ok in (b"0", b"1")
              and all(re.fullmatch(rb"-?[0-9]+", part) for part in (fsid0, fsid1)), "invalid mount metadata")
        entries.append(Volume(Path(os.fsdecode(point)), os.fsdecode(source), os.fsdecode(kind), int(owner),
                              fskit == b"1", flags_ok == b"1", (int(fsid0), int(fsid1))))
    return entries


def session_path(source, slot):
    # The controller accepts the absolute resource path or a local file URL.
    # Compare the decoded path lexically: never resolve a path taken from statfs.
    if source.startswith("file:///"):
        encoded = source[len("file://"):]
        check(not any(c in encoded for c in "?#") and not re.search(r"%(?![0-9a-fA-F]{2})", encoded),
              f"invalid kernel session URL: {source!r}")
        source = os.fsdecode(unquote_to_bytes(encoded.removesuffix("/")))
    prefix = f"{slot}/"
    check(source.startswith(prefix) and SESSION_NAME.fullmatch(source[len(prefix):]),
          f"kernel source is not a fresh OKDisk FSKit session in {slot}: {source!r}")
    return Path(source)


def native_identity(entries, point, uid, expected=None):
    exact = [entry for entry in entries if entry.point == point]
    check(len(exact) == 1, f"no unique kernel mount at {point}: {exact}")
    volume = exact[0]
    check(volume.kind == FS_TYPE and volume.fskit and volume.owner == uid and volume.flags_ok,
          f"expected a user-owned, browsable RW OKDisk FSKit mount at {point}, got {volume}")
    session_path(volume.source, point.parent)
    check(expected is None or volume.identity == expected,
          f"kernel mount identity changed at {point}: expected {expected}, got {volume.identity}")
    return volume


def read_session(slot_fd, filename, uid):
    fd = os.open(filename, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=slot_fd)
    with os.fdopen(fd, "rb") as stream:
        info = os.fstat(stream.fileno())
        check(stat.S_ISREG(info.st_mode) and stat.S_IMODE(info.st_mode) == 0o600 and
              info.st_uid == uid and info.st_nlink == 1, "FSKit source is not a private session file")
        size = sum(SESSION_FIELDS)
        raw = stream.read(size + 1)
    check(len(raw) == size, "wrong FSKit session file size")
    fields = []
    offset = 0
    for width in SESSION_FIELDS:
        value, nul, padding = raw[offset:offset + width].partition(b"\0")
        check(nul and not any(padding), "invalid FSKit session field")
        fields.append(value)
        offset += width
    check(fields[0] == SESSION_MAGIC, "wrong OKDisk FSKit session protocol")
    return tuple(fields[1:])


class RuntimeUnavailable(Exception):
    pass


def require_native_runtime(client, root, env):
    result = subprocess.run([client, "--check-filesystem"], cwd=root, env=env,
                            stdin=subprocess.DEVNULL, capture_output=True, timeout=30, check=False)
    detail = result.stderr.decode(errors="replace").strip()
    if result.returncode == 1:
        raise RuntimeUnavailable(detail or "packaged Client did not confirm its bundled FSKit module is enabled")
    check(result.returncode == 0 and result.stdout.strip() ==
          f"macOS reports this bundled FSKit module enabled ({FS_TYPE}); no mount was attempted.".encode(),
          f"packaged FSKit preflight failed ({result.returncode}): {detail or result.stdout!r}")


def volume_namespace(temp, client):
    return temp.resolve(strict=True) / (VOLUME_NAMESPACE + hashlib.sha256(os.fsencode(client)).hexdigest())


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


class ManagedMount:
    def __init__(self, run, client, ui, dir_id, folder):
        self.run = run
        self.client = client
        # Eject and query the local session even if the upstream has gone away.
        self.control = Endpoint(client.owner, client.port)
        self.ui = ui
        self.dir_id, self.folder = dir_id, folder
        self.name = folder.rsplit("/", 1)[-1]  # Matches the Browse Mount action for a folder.
        check(re.fullmatch(r"[A-Za-z0-9]+(?: [A-Za-z0-9]+)*", self.name) and len(self.name) <= 40,
              "test folder uses a name that would require client-side volume label sanitization")
        self.id = self.point = None
        self.record = self.identity = None
        self.used_sources = set()
        self.host, self.port = LOOPBACK, client.upstream.port
        key_input = f"{self.host}\n{self.port}\n{dir_id}\n{folder}"
        self.slot = hashlib.sha256(os.fsencode(key_input)).hexdigest()
        self.volume_name = f"OKDisk - {self.name} - {self.slot[:16]}"
        self.expected_point = run.volume_root / self.slot / self.volume_name

    def read_record(self):
        records = self.control.json("GET", "/ui/mounts")["mounts"]
        self.record = next((r for r in records if r["id"] == self.id), None)
        check(self.record is not None, f"managed mount {self.id} disappeared: {records}")
        check((self.record["host"], self.record["port"], self.record["dir"], self.record["path"]) ==
              (self.host, self.port, self.dir_id, self.folder), f"wrong managed mount selection: {self.record}")
        check(self.record["mountpoint"] == str(self.expected_point) and self.expected_point not in self.baseline and
              self.record["volume_name"] == self.volume_name, f"refusing an unowned mountpoint: {self.record}")
        self.point = self.expected_point
        return self.record

    def attached(self):
        if not self.point:
            return []
        return [entry for entry in self.run.mount_table() if entry.point == self.point]

    def assert_native_rw(self):
        check(self.identity is not None, "no kernel identity captured for this mounted session")
        volume = native_identity(self.attached(), self.point, os.geteuid(), self.identity)
        self.assert_session(volume)
        return volume

    def assert_session(self, volume):
        source = session_path(volume.source, self.point.parent)
        expected = tuple(os.fsencode(value) for value in
                         (self.host, str(self.port), self.dir_id, self.folder, self.volume_name))
        with self.run.namespace_fd() as root_fd:
            slot_fd = os.open(self.slot, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=root_fd)
            try:
                slot = os.fstat(slot_fd)
                check(slot.st_uid == os.geteuid() and stat.S_IMODE(slot.st_mode) == 0o700, "unsafe FSKit session slot")
                check(read_session(slot_fd, source.name, os.geteuid()) == expected,
                      "FSKit session source does not belong to this scratch selection")
            finally:
                os.close(slot_fd)
        return source

    def assert_catalog(self):
        self.assert_native_rw()
        result = outputs([self.run.observer, self.point, self.record["volume_name"]], timeout=15)
        check(result.returncode == 0, f"OS volume catalog check failed for {self.point}: {result.stderr!r}")
        self.assert_native_rw()
        print(result.stdout.decode().strip(), flush=True)

    def await_status(self, expected):
        deadline = time.monotonic() + MOUNT_WAIT
        while time.monotonic() < deadline:
            record = self.read_record()
            check(record["status"] != "failed", f"managed mount failed: {record}")
            if record["status"] == expected:
                if expected == "mounted":
                    check(record["can_eject"] is True, f"mounted session has no live eject owner: {record}")
                    volume = native_identity(self.attached(), self.point, os.geteuid())
                    source = self.assert_session(volume)
                    check(source not in self.used_sources, f"reused FSKit session resource: {source}")
                    self.used_sources.add(source)
                    self.identity = volume.identity
                    print(f"  verified owned {FS_TYPE} FSKit mount: {self.point} (session {self.id}, fsid {volume.fsid})",
                          flush=True)
                    return
                if record["can_eject"] is False and not self.attached() and not os.path.lexists(self.point.parent):
                    with self.run.namespace_fd():
                        pass
                    return
            time.sleep(0.2)
        raise RuntimeError(f"mount did not reach {expected!r} in {MOUNT_WAIT}s: {self.record}")

    def start(self):
        self.run.require_namespace_owner(self.client.owner)
        self.baseline = {entry.point for entry in self.run.mount_table()}
        check(not any(point == self.expected_point.parent or self.expected_point.parent in point.parents
                      for point in self.baseline) and not os.path.lexists(self.expected_point.parent),
              f"refusing an existing mount or slot: {self.expected_point.parent}")
        result = post_form(self.client, "/ui/mounts",
                           {"dir": self.dir_id, "path": self.folder, "name": self.name}, self.ui, status=202)
        self.id = result["id"]
        self.point = self.identity = None
        check(type(self.id) is int and self.id > 0, f"bad managed mount ID: {result}")
        self.await_status("mounted")

    def eject(self):
        self.run.require_namespace_owner(self.control.owner)
        if self.identity is not None and self.attached():
            self.assert_native_rw()
        post_form(self.control, "/ui/unmount", {"id": self.id}, self.ui, status=(200, 202))
        self.await_status("stopped")
        self.id = None

    def io_command(self, action, fixture):
        volume = self.assert_native_rw()
        return [sys.executable, "-I", "-B", MOUNT_IO, self.point, action, fixture, self.run.observer,
                volume.source, volume.kind, *map(str, volume.fsid)]

    def io(self, action, fixture):
        try:
            result = outputs(self.io_command(action, fixture), timeout=FS_WAIT)
        except subprocess.TimeoutExpired as exc:
            raise RuntimeError(f"filesystem {action} timed out at {self.point}") from exc
        check(result.returncode == 0,
              f"filesystem {action} failed at {self.point}: {result.stderr.decode(errors='replace')}")
        self.assert_native_rw()


    @contextlib.contextmanager
    def hold_fsynced_edit(self, fixture):
        # Check remote visibility after fsync but before close can flush anything.
        with subprocess.Popen(self.io_command("edit-hold", fixture), stdin=subprocess.PIPE,
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE, bufsize=0) as worker:
            try:
                ready, _, _ = select.select([worker.stdout], [], [], FS_WAIT)
                check(ready, f"timed out waiting for native fsync at {self.point}")
                if os.read(worker.stdout.fileno(), 16) != b"FSYNCED\n":
                    _, err = worker.communicate(timeout=5)
                    raise RuntimeError(f"native edit did not reach fsync: {err.decode(errors='replace')}")
                self.assert_native_rw()
                yield
                _, err = worker.communicate(b"1", timeout=FS_WAIT)
                check(worker.returncode == 0, f"native edit close failed: {err.decode(errors='replace')}")
                self.assert_native_rw()
            finally:
                if worker.poll() is None:
                    worker.kill()  # Only the scratch file worker, never the volume owner.
                    worker.wait(timeout=5)


def attach_only(run, local, ui, upstream, dir_id, base, folder):
    mount = run.managed_mount = ManagedMount(run, local, ui, dir_id, folder)
    check(mount.control.json("GET", "/ui/mounts")["mounts"] == [], "fresh client has mount records")
    log = upstream.owner.stderr
    browse_request = re.compile(rb'"GET ' + re.escape(f"{base}/browse?path={quote(folder, safe='')}".encode()) +
                                rb' HTTP/\d\.\d" 200 ')

    def attach():
        with log.open("rb") as src:
            src.seek(0, os.SEEK_END)
            mount.start()
            check(browse_request.search(src.read()), "attach did not perform a live upstream folder browse")
        mount.assert_catalog()
        return mount.id, mount.point, mount.record["volume_name"]

    stage("Attach through the packaged C API; verify live browse, kernel identity and OS catalog")
    first, point, name = attach()
    stage("Eject through the C API; verify detach and private-slot cleanup")
    mount.eject()

    stage("Remount the same selection; verify a new session and eject through the C API")
    second, again, remount_name = attach()
    check(second != first and (again, remount_name) == (point, name), "remount did not preserve volume identity")
    mount.eject()


def live_mount(run, local, ui, upstream, replicas, dir_id, base, folder, *, cold_restart=None):
    mount = run.managed_mount = ManagedMount(run, local, ui, dir_id, folder)
    check(mount.control.json("GET", "/ui/mounts")["mounts"] == [], "fresh client has mount records")
    fixture = run.root / "native-copy.bin"
    fixture.write_bytes(COPY)
    sub = f"{folder}/{NESTED}"
    original, renamed, temp = (file_route(base, f"{sub}/{name}") for name in (MOUNT_FILE, MOUNT_RENAMED, MOUNT_TEMP))

    def server_bytes(route, data):
        generation = verified(upstream, route, data)
        replicas.payload(data)
        return generation

    stage("Request a named Mount through the C client; verify a real browsable RW OKDisk FSKit mount")
    mount.start()
    if cold_restart:
        mount.assert_catalog()
    stage("Native mkdir and binary copy; confirm server folder, bytes and both store objects")
    mount.io("mkdir", fixture)
    check((sub, "folder") in [(e["path"], e["kind"]) for e in browse(upstream, base, folder)],
          "native mkdir not visible on server")
    mount.io("copy", fixture)
    server_bytes(original, COPY)

    stage("Native seek/read, in-place edit, truncate and atomic replacement")
    with mount.hold_fsynced_edit(fixture):
        server_bytes(original, EDIT)
    for action, data in (("truncate", TRUNCATED), ("replace", REPLACEMENT)):
        mount.io(action, fixture)
        server_bytes(original, data)
    upstream.request("GET", temp, status=404)

    stage("Native rename, list and read; verify exact server bytes and that the old path is gone")
    mount.io("rename", fixture)
    upstream.request("GET", original, status=404)
    generation = server_bytes(renamed, FINAL)
    replicas.commit(dir_id, generation, "move", f"{sub}/{MOUNT_FILE}")
    check([(e["path"], e["kind"]) for e in browse(upstream, base, sub)] == [(f"{sub}/{MOUNT_RENAMED}", "file")],
          "wrong server listing after native rename")
    mount.io("read", fixture)

    stage("Verify eject, cold remount the same selection, read persisted bytes and verify final eject")
    first = mount.id
    mount.eject()
    if cold_restart:
        cold_restart()
    mount.start()
    check(mount.id != first, "remount reused the prior session ID")
    if cold_restart:
        mount.assert_catalog()
    mount.io("read", fixture)
    check(server_bytes(renamed, FINAL) == generation, "cold read changed the durable generation")
    mount.eject()
    if cold_restart:
        run.mount_release_verified = True


def finder_copy(run, local, ui, upstream, replicas, dir_id, base, folder):
    args, root = run.args, run.root
    scratch = args.finder_copy_scratch
    stage("Build the macOS copyfile worker")
    tools = fc.CopyTools(run)
    profiles = ("data", "preserve") if args.copy_profile == "both" else (args.copy_profile,)
    mount = None
    if scratch:
        data_root = root / "copy-unmounted"
        data_root.mkdir()
    else:
        mount = run.managed_mount = ManagedMount(run, local, ui, dir_id, folder)
        check(mount.control.json("GET", "/ui/mounts")["mounts"] == [], "fresh client has mount records")

    def put(relative, data):
        upstream.request("PUT", file_route(base, relative), body=data, status=201,
                         headers={"Content-Type": "application/octet-stream",
                                  "X-Content-SHA256": hashlib.sha256(data).hexdigest()})

    def mkdir(relative):
        upstream.json("POST", f"{base}/folders", body={"path": relative}, status=201)

    for name in (fc.PROBE, fc.NFC):
        put(f"{folder}/{name}", fc.PROBE_BYTES)
        if scratch:
            (data_root / name).write_bytes(fc.PROBE_BYTES)

    def attach(label):
        if scratch:
            stage(f"{label}: ordinary scratch directory (no mount or remount requested)")
            tools.worker("scratch reader probe", "probe", data_root)
            return data_root, None
        stage(f"{label}: attach packaged RW OKDisk FSKit")
        try:
            mount.start()
        except (RuntimeError, OSError) as exc:
            raise RuntimeError(f"NATIVE ATTACH failed before the reader probe: {exc}") from exc
        print(f"  attached: {mount.point} (session {mount.id})", flush=True)
        stage(f"{label}: native reader probe (directory listing and server-seeded file)")
        try:
            tools.worker("NATIVE READER after successful attach", "probe", mount.point)
        except RuntimeError as exc:
            raise RuntimeError(f"{exc}\nVolume attached; do not report a copy pass or retry mounting. "
                               "Check reader access from an already-authorized desktop Terminal. "
                               f"Attach diagnostic: {mount.record.get('diagnostic', '')!r}") from exc
        return mount.point, mount.id

    def eject():
        if mount:
            mount.eject()

    def server_tree(name, number, profile):
        selected = f"{folder}/{name}"
        for relative in fc.DIRS:
            dir_path = f"{selected}/{relative}" if relative else selected
            prefix = f"{relative}/" if relative else ""
            expected = {(f"{dir_path}/{child}", "folder" if prefix + child in fc.DIRS else "file")
                        for child in fc.children(relative)}
            entries = browse(upstream, base, dir_path)
            actual = {(e["path"], e["kind"]) for e in entries
                      if not (args.finder_manual and e["path"].endswith("/.DS_Store"))}
            check(actual == expected, f"server browse {dir_path!r}: missing={sorted(expected-actual)!r}, "
                  f"unexpected={sorted(actual-expected)!r}")
        for relative in fc.FILES:
            path = f"{selected}/{relative}"
            data = fc.payload(relative, number, profile)
            try:
                verified(upstream, file_route(base, path), data)
                replicas.payload(data)
            except (RuntimeError, OSError) as exc:
                raise RuntimeError(f"server GET/replica check {path!r}: {exc}") from exc

    for number in range(1, args.copy_rounds + 1):
        label = f"Copy round {number}/{args.copy_rounds}"
        source_root, warm, cold = (root / f"round-{number}-{p}" for p in ("source", "warm-out", "cold-out"))
        for path in (source_root, warm, cold):
            path.mkdir()
        for profile in profiles:
            fc.make_fixture(source_root / f"{profile.title()} round {number:02d}", number, profile)

        point, session = attach(label)
        if number == 1:
            try:
                tools.worker("alternate-name probe", "unicode", point, timeout=15)
            except RuntimeError as exc:
                print(f"NFC/NFD diagnostic unavailable: {exc}", flush=True)
        for profile in profiles:
            name = f"{profile.title()} round {number:02d}"
            source, mounted, output = source_root / name, point / name, warm / name
            stage(f"{label} [{profile}]: copy in, verify server bytes and replicas, then copy back out")
            tools.worker("source fixture", "verify", source, number, profile, False)
            if mount:
                mount.assert_native_rw()
            tools.copy("copy-in", source, mounted, profile)
            if scratch:
                # Exercise the independent verifier with bytes read back from the scratch copy.
                for relative in fc.DIRS:
                    mkdir(f"{folder}/{name}" + (f"/{relative}" if relative else ""))
                for relative in fc.FILES:
                    file = mounted / relative
                    put(f"{folder}/{name}/{relative}", fc.fs("scratch read for server seed", file, file.read_bytes))
            server_tree(name, number, profile)
            if mount:
                mount.assert_native_rw()
            tools.copy("warm copy-out", mounted, output, profile)
            tools.worker("warm mounted tree" if mount else "warm scratch tree", "verify", mounted,
                         number, profile, args.finder_manual)
            tools.worker("warm local output", "verify", output, number, profile, args.finder_manual)

        stage(f"{label}: {'new scratch readers' if scratch else 'eject and remount'}")
        eject()
        point, fresh = attach(f"{label} {'scratch reread' if scratch else 'remount check'}")
        if mount:
            check(fresh != session, "remount did not replace the mount session")
        for profile in profiles:
            name = f"{profile.title()} round {number:02d}"
            mounted, output = point / name, cold / name
            stage(f"{label} [{profile}]: verify persisted tree and server bytes, then repeat copy-out")
            tools.worker("remounted tree" if mount else "scratch reread", "verify", mounted,
                         number, profile, args.finder_manual)
            server_tree(name, number, profile)
            if mount:
                mount.assert_native_rw()
            tools.copy("scratch repeat copy-out" if scratch else "post-remount copy-out", mounted, output, profile)
            tools.worker("cold local output", "verify", output, number, profile, args.finder_manual)
        eject()


class Run:
    def __init__(self, args, root):
        self.args, self.root = args, root
        self.children = []
        self.managed_mount = None
        self.mount_release_verified = False
        self.volume_root = self.namespace_identity = None
        self.observer = root / "volume-observer"
        self.env = {"PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "LC_ALL": "C",
                    "HOME": str(root / "home"), "TMPDIR": str(root / "tmp")}
        for name in ("home", "tmp", "client-state", "store-a", "store-b"):
            (root / name).mkdir()

    def start(self, name, command):
        child = Child(name, command, self.root, self.env)
        self.children.append(child)
        return child

    def mount_table(self):
        result = outputs([self.observer])
        check(result.returncode == 0, f"Darwin mount-table observation failed: {result.stderr!r}")
        return parse_mount_table(result.stdout)

    @contextlib.contextmanager
    def namespace_fd(self):
        fd = os.open(self.volume_root, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        try:
            info = os.fstat(fd)
            check((info.st_dev, info.st_ino) == self.namespace_identity and info.st_uid == os.geteuid() and
                  stat.S_IMODE(info.st_mode) == 0o700, f"private volume namespace changed: {self.volume_root}")
            yield fd
        finally:
            os.close(fd)

    def require_namespace_owner(self, child):
        check(child.process.poll() is None, "scratch mount controller is not running")
        with self.namespace_fd() as fd:
            result = outputs([LSOF, "-nP", "-a", "-p", str(child.process.pid), "-Ffi", self.volume_root])
            inode = f"i{os.fstat(fd).st_ino}".encode()
            fields = result.stdout.splitlines()
            check(result.returncode == 0 and inode in fields and any(re.fullmatch(rb"f[0-9]+", v) for v in fields),
                  f"scratch client does not hold the private volume namespace: {self.volume_root}")
            try:
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                pass  # The packaged controller locks this directory for its lifetime.
            else:
                raise RuntimeError(f"scratch client has not locked the private volume namespace: {self.volume_root}")

    def benchmark(self, local, ui, upstream, dir_id, base, root_folder):
        compare = self.args.benchmark
        for round_id in range(1, self.args.bench_rounds + 1):
            modes = ["browser_http", "okdisk_fskit"] if compare else ["browser_http"]
            if round_id % 2 == 0:
                modes.reverse()
            fixtures = {}
            stage(f"Benchmark round {round_id}: seed distinct, equal-size trees outside timing")
            # Seed in a fixed order, independently of the measured arm order.
            for index, mode in enumerate(sorted(modes), start=1):
                trial = f"Benchmark {round_id} {index}"
                parent = f"{root_folder}/{trial}"
                fixtures[mode] = parent, bench.seed(upstream, base, parent, trial)
            for mode in modes:
                parent, expected = fixtures[mode]
                stage(f"Benchmark round {round_id}: {mode}")
                check(local.owner.owns(local.port) and upstream.owner.owns(upstream.port),
                      "refusing to benchmark unowned listeners")
                if mode == "browser_http":
                    rows = bench.measure(bench.BrowserHTTP(local, base, parent), expected, upstream.owner.stderr)
                else:
                    mount = self.managed_mount = ManagedMount(self, local, ui, dir_id, parent)
                    attach_start = time.perf_counter()
                    mount.start()
                    attach_ms = bench.ms(time.perf_counter() - attach_start)
                    print("BENCH " + json.dumps({"round": round_id, "arm": mode, "phase": "attach",
                                                 "elapsed_ms": attach_ms}), flush=True)
                    # No catalog inspection or filesystem pre-read on a measured target.
                    manifest = self.root / f"benchmark-expectation-{round_id}.json"
                    manifest.write_text(json.dumps(expected))
                    result = outputs([sys.executable, "-I", "-B", Path(bench.__file__).resolve(), mount.point,
                                      manifest, upstream.owner.stderr], timeout=180)
                    check(result.returncode == 0, f"benchmark native read failed: {result.stderr!r}")
                    mount.assert_native_rw()
                    rows = json.loads(result.stdout)
                    mount.eject()
                check(local.owner.owns(local.port) and upstream.owner.owns(upstream.port),
                      "packaged listener was lost during benchmark")
                for row in rows:
                    print("BENCH " + json.dumps({"round": round_id, **row}, sort_keys=True), flush=True)

    def scenario(self):
        args, root = self.args, self.root
        server = args.server_app.resolve(strict=True)
        client = args.client_app.resolve(strict=True)
        native = args.mount_release_gate or args.attach_only or args.live_mount or args.finder_copy or args.benchmark
        stage("Verify signed app identities, distinct Mach-O executables and role-only bundle contents")
        server_uuids = verify_bundle(server, "Server", {"okdiskctl"}, {"service"}, "org.okdisk.v2.server")
        client_uuids = verify_bundle(client, "Client", {"okdisk-client"}, set(), args.client_bundle_id)
        extension = verify_extension(client, args.client_bundle_id)
        check(server_uuids.isdisjoint(client_uuids), "Server and Client share a compiled main executable")
        daemon = artifact(server, "Contents/Resources/service/okdiskd.py")
        core = artifact(server, "Contents/Helpers/okdiskctl", executable=True)
        if not native:
            # No-mount runs never share the namespace of the input Client. Copy
            # the entire sealed bundle, not the executable or extension alone.
            copy = root / "OKDisk Client.app"
            result = outputs(["/usr/bin/ditto", client, copy], timeout=30)
            check(result.returncode == 0, f"cannot stage intact Client bundle: {result.stderr!r}")
            verify_bundle(copy, "Client", {"okdisk-client"}, set(), args.client_bundle_id)
            client = copy
        client_bin = artifact(client, "Contents/Helpers/okdisk-client", executable=True)
        if native:
            # FSClient identifies an enabled extension by both ID and exact URL.
            # Never relocate or register the native bundle for the operator.
            stage("Check that macOS has enabled this exact signed Client's FSKit extension (read-only)")
            require_native_runtime(client_bin, root, self.env)
            info = bundle_info(extension)
            if info.get("OKDiskFSKitPrototype") or info.get("OKDiskFSKitCompileOnly"):
                raise RuntimeUnavailable("the embedded OKDisk FSKit artifact is prototype or compile-only")
            artifact(extension, "Contents/embedded.provisionprofile")
            signed = outputs(["/usr/bin/codesign", "--verify", "--strict", "-R=anchor apple generic", extension], timeout=20)
            check(signed.returncode == 0, f"FSKit extension does not have an Apple-backed signature: {signed.stderr!r}")
        result = outputs(["/usr/bin/xcrun", "clang", "-Wall", "-Wextra", "-Werror", "-fobjc-arc",
                          "-framework", "Foundation", OBSERVER, "-o", self.observer], timeout=30)
        check(result.returncode == 0, f"cannot build the Darwin volume observer: {result.stderr!r}")
        temp = outputs(["/usr/bin/getconf", "DARWIN_USER_TEMP_DIR"])
        check(temp.returncode == 0 and temp.stdout.strip(), f"no per-user temp directory: {temp.stderr!r}")
        volume_root = volume_namespace(Path(os.fsdecode(temp.stdout.rstrip(b"\n"))), client_bin)
        check(not any(entry.point in (self.root, volume_root) or self.root in entry.point.parents or
                      volume_root in entry.point.parents for entry in self.mount_table()),
              "scratch volume namespace unexpectedly contains mounted filesystems")
        try:
            volume_root.mkdir(mode=0o700)
        except FileExistsError as exc:
            raise RuntimeError(f"refusing an existing Client volume namespace: {volume_root}; use a dedicated test bundle") from exc
        info = volume_root.lstat()
        self.volume_root, self.namespace_identity = volume_root, (info.st_dev, info.st_ino)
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
                                if (args.benchmark or args.benchmark_http_only) else 1048576})["status"]
            check(status["running"] and status["host"] == LOOPBACK and status["port"] == user_port,
                  f"unexpected user listener: {status}")
            check(upstream.json("GET", "/v1/health").get("ok") is True, "bad user health response")
            client_lease.close()
            c = self.start("client", client_command)
            c.await_listener(client_port)
            local = Endpoint(c, client_port, upstream=upstream)
            self.require_namespace_owner(c)
            with self.namespace_fd() as fd:
                check(not os.listdir(fd), "scratch Client namespace is not empty")
            check(local.json("GET", "/ui/mounts")["mounts"] == [], "fresh client has mount records")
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
            if args.benchmark or args.benchmark_http_only:
                self.benchmark(local, ui, upstream, dir_id, base, folder)
                return
            if args.attach_only:
                attach_only(self, local, ui, upstream, dir_id, base, folder)
                return
            if args.finder_copy or args.finder_copy_scratch:
                finder_copy(self, local, ui, upstream, replicas, dir_id, base, folder)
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
            self.require_namespace_owner(c)
            local = Endpoint(c, client_port, upstream=upstream)
            assert_dirs(local)
            assert_browse(local, v2)
            verified(local, route, v2)

            ui = client_token(local, (LOOPBACK, user_port))
            if args.mount_release_gate or args.live_mount:
                def restart_after_eject():
                    nonlocal s
                    stage("Restart the owned scratch server before reading through a new FSKit session")
                    s.stop(require_zero=True)
                    with lease(user_port), lease(admin_port):
                        pass
                    s = self.start("server-cold-restore", server_command)
                    s.await_listener(admin_port)
                    s.await_listener(user_port)
                    upstream.owner = admin.owner = s
                    assert_stores(admin, (True, True))

                live_mount(self, local, ui, upstream, replicas, dir_id, base, folder,
                           cold_restart=restart_after_eject if args.mount_release_gate else None)
            else:
                stage("Native mount skipped (opt in with --attach-only, --live-mount, --finder-copy or --benchmark)")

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
        mount = self.managed_mount
        if mount and type(mount.id) is int and mount.id > 0:
            try:
                record = mount.read_record()
                if record["can_eject"] is True:
                    # Even on failure, only ask the controller to eject a
                    # verified session; let its own guarded shutdown handle pending ones.
                    if mount.identity is None:
                        volume = native_identity(mount.attached(), mount.point, os.geteuid())
                        mount.assert_session(volume)
                        mount.identity = volume.identity
                    mount.eject()
                elif record["status"] in {"stopping", "stopped"}:
                    mount.await_status("stopped")
            except Exception as exc:
                problems.append(f"managed eject during cleanup: {exc}")
        for child in reversed(self.children):
            try:
                mount_owner = mount and child is mount.control.owner
                child.stop(require_zero=child.process.poll() is None, allow_kill=not mount_owner)
            except Exception as exc:
                problems.append(str(exc))
        if self.volume_root is not None:
            try:
                # A failed start might not have returned an ID. Check the entire
                # owned namespace and never traverse it or remove it recursively.
                suspect = [entry.point for entry in self.mount_table()
                           if entry.point in (self.root, self.volume_root) or self.root in entry.point.parents or
                           self.volume_root in entry.point.parents]
                if suspect:
                    problems.append(f"mount still attached; not forcing detach: {suspect}")
                elif not problems:
                    with self.namespace_fd() as fd:
                        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                        self.volume_root.rmdir()
            except Exception as exc:
                problems.append(f"cannot confirm native volume cleanup at {self.volume_root}: {exc}")
        safe_to_remove = not problems and all(child.process.poll() is not None for child in self.children)
        return problems, safe_to_remove


def interrupted(signum, _frame):
    raise InterruptedError(f"interrupted by signal {signum}")


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--server-app", type=Path, default=Path("build/OKDisk Server.app"))
    parser.add_argument("--client-app", type=Path, default=Path("build/OKDisk Client.app"))
    parser.add_argument("--client-bundle-id", default="org.okdisk.v2.client",
                        help="expected Client bundle ID if built with OKDISK_CLIENT_BUNDLE_ID")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--mount-release-gate", action="store_true",
                      help="strict release check: require OS attachment, native write/read, cold remount and eject; no skips")
    mode.add_argument("--live-mount", action="store_true",
                      help="also require a native read/write mount and file I/O round trip")
    mode.add_argument("--attach-only", action="store_true",
                      help="run the packaged attach/eject lifecycle without native file I/O")
    mode.add_argument("--finder-copy", action="store_true",
                      help="desktop copyfile regression gate on a real, disposable OKDisk FSKit mount")
    mode.add_argument("--finder-copy-scratch", action="store_true",
                      help="check the copy worker and server verifier without requesting any mount")
    mode.add_argument("--benchmark", action="store_true",
                      help="compare packaged browser HTTP routes with real OKDisk FSKit volumes")
    mode.add_argument("--benchmark-http-only", action="store_true",
                      help="measure only packaged browser HTTP routes (no volume comparison)")
    parser.add_argument("--bench-rounds", type=int, help="number of benchmark pairs (default: 2)")
    parser.add_argument("--copy-rounds", type=int, help="number of copy/remount rounds (default: 2)")
    parser.add_argument("--copy-profile", choices=("both", "data", "preserve"),
                        help="exercise both copyfile profiles (default) or isolate one")
    parser.add_argument("--copy-timing", action="store_true", help="print copyfile wall time per direction")
    parser.add_argument("--finder-manual", action="store_true",
                        help="pause for manual Finder copies instead of the preserve-profile copyfile calls")
    parser.add_argument("--keep-scratch", action="store_true", help="retain scratch state and logs")
    args = parser.parse_args(argv)
    if not re.fullmatch(r"[A-Za-z0-9.-]+", args.client_bundle_id):
        parser.error("invalid expected Client bundle ID")
    if not (args.finder_copy or args.finder_copy_scratch) and (
            args.copy_rounds is not None or args.copy_profile or args.copy_timing or args.finder_manual):
        parser.error("copy options require --finder-copy or --finder-copy-scratch")
    if args.finder_manual and (not args.finder_copy or args.copy_profile == "data" or not sys.stdin.isatty()):
        parser.error("--finder-manual requires --finder-copy with the preserve profile and interactive Terminal stdin")
    if args.copy_rounds is not None and not 1 <= args.copy_rounds <= 20:
        parser.error("--copy-rounds must be between 1 and 20")
    if args.bench_rounds is not None and (not (args.benchmark or args.benchmark_http_only) or
                                          not 1 <= args.bench_rounds <= 10):
        parser.error("--bench-rounds must be between 1 and 10 and requires a benchmark mode")
    args.bench_rounds = 2 if args.bench_rounds is None else args.bench_rounds
    args.copy_rounds = 2 if args.copy_rounds is None else args.copy_rounds
    args.copy_profile = args.copy_profile or "both"
    if sys.platform != "darwin" or os.geteuid() == 0:
        parser.error("run on macOS as a regular user (no sudo)")
    if not os.access(LSOF, os.X_OK):
        parser.error(f"{LSOF} is required to verify listener ownership")
    os.umask(0o077)
    root = Path(tempfile.mkdtemp(prefix="okdisk-acceptance-")).resolve()
    print(f"Scratch: {root}", flush=True)
    run = None
    error = skipped = None
    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, interrupted)
    try:
        run = Run(args, root)
        run.scenario()
        if args.mount_release_gate:
            check(run.mount_release_verified is True, "native mount release checks did not complete")
    except RuntimeUnavailable as exc:
        if args.mount_release_gate:
            error = RuntimeError(f"first-party OKDisk FSKit prerequisites unavailable (no mount or install attempted): {exc}")
        else:
            skipped = exc
    except Exception as exc:
        error = exc
    finally:
        # Don't let a second terminal signal interrupt owned-process/mount teardown.
        for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
            signal.signal(sig, signal.SIG_IGN)
        problems, safe = run.cleanup() if run else ([], True)
        if args.mount_release_gate and not safe and not problems:
            problems.append("could not confirm scratch teardown")
        if error or problems:
            if error and (args.finder_copy or args.finder_copy_scratch):
                print(f"FAIL: {type(error).__name__}: {error}", file=sys.stderr)
            else:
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
    if skipped is not None:
        print(f"SKIP: native FSKit gate not run: {str(skipped).rstrip('.')}. No mount or install attempted.", file=sys.stderr)
        return SKIP
    if args.benchmark or args.benchmark_http_only:
        print("PASS: " + ("packaged browser HTTP vs OKDisk FSKit benchmark" if args.benchmark else
                          "packaged browser HTTP benchmark only (no native comparison)"), flush=True)
    elif args.finder_copy_scratch:
        print("PASS: copyfile scratch and server verification (no native mount tested)", flush=True)
    elif args.finder_copy:
        print(f"PASS: native OKDisk FSKit copy gate ({args.copy_rounds} rounds, profile={args.copy_profile}, "
              f"{'manual Finder for preserve' if args.finder_manual else 'copyfile, not Finder'})", flush=True)
    elif args.attach_only:
        print("PASS: packaged OKDisk FSKit attachment and eject lifecycle (no native file I/O tested)", flush=True)
    elif args.mount_release_gate:
        print("PASS: macOS mount release gate (OS attachment, native write/read, cold remount and eject)", flush=True)
    elif args.live_mount:
        print("PASS: packaged macOS acceptance and native OKDisk FSKit file I/O", flush=True)
    else:
        print("PASS: packaged macOS OKDisk acceptance (no native mount tested)", flush=True)
    return 0


if __name__ == "__main__":
    sys.exit(main())

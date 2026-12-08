#!/usr/bin/env python3
"""End-to-end read-only DAV smoke, using two real replicas in a private fixture."""
from contextlib import closing
from email.utils import formatdate
import hashlib
from pathlib import Path
import socket
import subprocess
import sys
from tempfile import TemporaryDirectory
from urllib.parse import unquote

from native_dav_fixture import (
    ALLPROP, CROSS_END, CROSS_START, DAV, DIR, DIR_URL, ESCAPED_URL, ESCAPED, FOLDER,
    FOLDER_URL, HOST, MEDIA, MEDIA_URL, MTIME, NESTED, NESTED_URL, PAYLOAD, Fixture,
    backends, check, common_args, connection, expect, listing, multistatus, propfind,
    request, server, target, verify_range,
)

FILE_ETAG = '"' + hashlib.sha256(PAYLOAD).hexdigest() + '"'
NAMED = (b'<d:propfind xmlns:d="DAV:" xmlns:t="urn:okdisk:smoke"><d:prop>'
         b'<d:resourcetype/><d:displayname/><d:getetag/><d:getcontentlength/>'
         b'<t:unknown/></d:prop></d:propfind>')
PROPNAME = b'<d:propfind xmlns:d="DAV:"><d:propname/></d:propfind>'


def metadata(conn, fixture, backend):
    options = expect(request(conn, "OPTIONS", DIR_URL), 200, 204)
    methods = {m.strip() for m in (options.header("Allow") or "").split(",")}
    check({"OPTIONS", "GET", "HEAD", "PROPFIND"} <= methods
          and not methods.intersection({"PUT", "DELETE", "LOCK", "MKCOL", "MOVE", "COPY", "PROPPATCH"}), methods)
    check("1" in {x.strip() for x in (options.header("DAV") or "").split(",")}, "missing DAV class 1")
    listing(propfind(conn, "/"), {"/": True, unquote(DIR_URL): True})
    listing(propfind(conn, DIR_URL), {unquote(DIR_URL): True, unquote(FOLDER_URL): True})
    listing(propfind(conn, FOLDER_URL, "0"), {unquote(FOLDER_URL): True})
    resources = listing(propfind(conn, FOLDER_URL), fixture.folder_listing)
    check(resources[unquote(MEDIA_URL)][DAV + "getcontentlength"][1].text == str(fixture.size),
          "wrong file size in folder listing")
    listing(propfind(conn, NESTED_URL), {unquote(NESTED_URL): True,
            unquote(target(DIR, FOLDER, NESTED, "grandchild.txt")): False})
    listing(propfind(conn, ESCAPED_URL), {unquote(ESCAPED_URL): False})  # Depth 1 on a file
    expect(propfind(conn, target(DIR, FOLDER, "does-not-exist"), "0"), 404)
    if backend == "native":
        expect(propfind(conn, FOLDER_URL, "infinity"), 400, 403)
        expect(propfind(conn, FOLDER_URL, "2"), 400)

    props = multistatus(propfind(conn, ESCAPED_URL, "0", NAMED))
    check(props.keys() == {unquote(ESCAPED_URL)}, "named PROPFIND returned wrong resources")
    props = props[unquote(ESCAPED_URL)]
    wanted = {DAV + "resourcetype": None, DAV + "displayname": ESCAPED,
              DAV + "getetag": FILE_ETAG, DAV + "getcontentlength": str(len(PAYLOAD))}
    check(props.keys() == wanted.keys() | {"{urn:okdisk:smoke}unknown"}, f"unexpected named properties: {props}")
    for name, value in wanted.items():
        code, element = props[name]
        allowed = (value, value.strip('"')) if backend == "python" and name == DAV + "getetag" else (value,)
        check(code == 200 and element.text in allowed and not list(element), f"named property mismatch: {name}")
    check(props["{urn:okdisk:smoke}unknown"][0] == 404, "unknown property not in a 404 propstat")
    # This vendored WsgiDAV recognizes <name/> rather than RFC <propname/>.
    if backend == "native":
        propnames = multistatus(propfind(conn, ESCAPED_URL, "0", PROPNAME))[unquote(ESCAPED_URL)]
        check(wanted.keys() <= propnames.keys()
              and all(code == 200 and not (node.text or list(node)) for code, node in propnames.values()),
              "propname did not return names only")


def downloads(conn, fixture):
    head = expect(request(conn, "HEAD", ESCAPED_URL), 200)
    check(head.body == b"" and head.header("Content-Length") == str(len(PAYLOAD))
          and head.header("ETag") == FILE_ETAG and head.header("Accept-Ranges") == "bytes"
          and head.header("Last-Modified") == formatdate(MTIME, usegmt=True), f"wrong HEAD metadata: {head}")
    match = expect(request(conn, "GET", ESCAPED_URL, headers={"If-None-Match": FILE_ETAG}), 304)
    check(not match.body, "304 advertised a body")
    expect(request(conn, "GET", ESCAPED_URL, headers={"If-Modified-Since": formatdate(MTIME + 1, usegmt=True)}), 304)
    changed = expect(request(conn, "GET", ESCAPED_URL, headers={"If-None-Match": '"different"'}), 200)
    check(changed.body == PAYLOAD and changed.header("ETag") == FILE_ETAG, "wrong conditional GET body or ETag")

    media_etag = f'"{fixture.sha}"'
    whole = expect(request(conn, "GET", MEDIA_URL, limit=fixture.size), 200)
    check(len(whole.body) == fixture.size and whole.header("ETag") == media_etag
          and hashlib.sha256(whole.body).hexdigest() == fixture.sha, "wrong full-media GET")
    for first, last, range_header in (
        (CROSS_START, CROSS_END, f"bytes={CROSS_START}-{CROSS_END}"),
        (fixture.size - 997, fixture.size - 1, "bytes=-997"),
        (fixture.size - 4097, fixture.size - 1, f"bytes={fixture.size - 4097}-"),
    ):
        reply = request(conn, "GET", MEDIA_URL, headers={"Range": range_header})
        verify_range(reply, fixture, first, last)
        check(reply.header("ETag") == media_etag, "wrong ranged ETag")
    reply = request(conn, "GET", MEDIA_URL, headers={"Range": f"bytes={fixture.size}-"})
    expect(reply, 416)
    content_range = reply.header("Content-Range")
    check(content_range == f"bytes */{fixture.size}",
          f"wrong 416 Content-Range: {content_range!r}")


def read_only(port, fixture):
    missing = target(DIR, FOLDER, "denied")
    depth1_before = fixture.core("browse", fixture.dir_id, FOLDER)
    for method, path, body, headers in (
        ("PUT", ESCAPED_URL, b"must not overwrite", {}),
        ("PUT", missing, b"must not create", {}),
        ("MKCOL", missing, None, {}),
        ("DELETE", ESCAPED_URL, None, {}),
        ("MOVE", ESCAPED_URL, None, {"Destination": f"http://{HOST}:{port}{missing}"}),
        ("COPY", ESCAPED_URL, None, {"Destination": f"http://{HOST}:{port}{missing}"}),
        ("PROPPATCH", ESCAPED_URL,
         b'<d:propertyupdate xmlns:d="DAV:" xmlns:t="urn:okdisk:smoke"><d:set><d:prop>'
         b'<t:note>no</t:note></d:prop></d:set></d:propertyupdate>', {"Content-Type": "application/xml"}),
    ):
        with closing(connection(port)) as conn:
            expect(request(conn, method, path, body, headers), 403, 405)
    with closing(connection(port)) as conn:
        check(expect(request(conn, "GET", ESCAPED_URL), 200).body == PAYLOAD, "refusals changed content")
        expect(request(conn, "GET", missing), 404)
        listing(propfind(conn, FOLDER_URL), fixture.folder_listing)
    check(fixture.core("browse", fixture.dir_id, FOLDER) == depth1_before, "refusal changed the core listing")


def empty_body_on_wire(port):
    # HTTPResponse suppresses HEAD and 304 bodies even if a server writes one.
    for method, status, validator in (("HEAD", "200", ""),
                                      ("GET", "304", f"If-None-Match: {FILE_ETAG}\r\n")):
        message = (f"{method} {ESCAPED_URL} HTTP/1.1\r\nHost: {HOST}:{port}\r\n"
                   f"Connection: close\r\n{validator}\r\n")
        with socket.create_connection((HOST, port), timeout=10) as sock:
            sock.sendall(message.encode("ascii"))
            raw = bytearray()
            while True:
                chunk = sock.recv(4096)
                if not chunk:
                    break
                raw.extend(chunk)
                check(len(raw) <= 8192, f"unexpected wire bytes after {method}")
        headers, sep, body = raw.partition(b"\r\n\r\n")
        check(sep and headers.splitlines()[0].split()[1:2] == [status.encode()] and not body,
              f"expected {method} {status} with zero wire body bytes, got {raw[:400]!r}")


def keepalive(port):
    # HTTPConnection normally reconnects transparently. Pin the actual socket and
    # fail if it attempts even one reconnect.
    with closing(connection(port)) as conn:
        conn.connect()
        sock = conn.sock

        def unexpected_connect():
            raise AssertionError("DAV server did not keep the original HTTP/1.1 socket open")

        conn.connect = unexpected_connect
        for method, status, body, headers in (
            ("PROPFIND", 207, ALLPROP, {"Depth": "0", "Content-Type": "application/xml"}),
            ("HEAD", 200, None, {}),
            ("GET", 304, None, {"If-None-Match": FILE_ETAG}),
            ("GET", 200, None, {}),
        ):
            reply = expect(request(conn, method, ESCAPED_URL, body, headers), status)
            check(conn.sock is sock and not reply.response.will_close, f"closed socket after {method} {status}")
            if status == 207:
                listing(reply, {unquote(ESCAPED_URL): False})
            else:
                check(reply.body == (PAYLOAD if status == 200 and method == "GET" else b""),
                      f"wrong body on reused socket after {method} {status}")


def macos_mount(port, fixture, backend):
    from native_dav_macos_mount import mounted_dav, supported

    if not supported():
        print(f"SKIP {backend} mount: requires unprivileged macOS with mount_webdav and umount")
        return False
    with mounted_dav(port, backend) as node:
        # A separate bounded process prevents a wedged mounted read hanging the harness.
        reader = '''
import hashlib, os, sys
folder, name, first, size = sys.argv[1:]
if name not in os.listdir(folder):
    raise SystemExit("mounted list is missing media")
with open(os.path.join(folder, name), "rb") as file:
    file.seek(int(first))
    data = file.read(int(size))
print(hashlib.sha256(data).hexdigest())
'''
        span = fixture.span(CROSS_START, CROSS_END)
        digest = subprocess.check_output([sys.executable, "-IB", "-c", reader, str(node / DIR / FOLDER),
                                          MEDIA, str(CROSS_START), str(len(span))], text=True, timeout=35)
        check(digest.strip() == hashlib.sha256(span).hexdigest(), f"{backend} mount: wrong seek bytes")

    print(f"PASS {backend} macOS scratch mount/list/read/unmount", flush=True)
    return True


def mount_with_control(port, fixture, backend, native, python_mount):
    from native_dav_macos_mount import MountError

    try:
        return macos_mount(port, fixture, backend)
    except MountError as exc:
        if backend == "native" and python_mount is None:
            with server(fixture, "python", native, label="mount-control") as control_port:
                try:
                    macos_mount(control_port, fixture, "python")
                except MountError as control_error:
                    raise RuntimeError(f"{exc}; Python control also failed: {control_error}") from exc
        raise


def main():
    parser = common_args(__doc__, "both")
    parser.add_argument("--macos-mount", action="store_true", help="also try unprivileged read-only WebDAV mount")
    args = parser.parse_args()
    names = backends(parser, args)
    with TemporaryDirectory(prefix="okd-dav-smoke-") as tmp:
        fixture = Fixture(Path(tmp), args.cli, args.entries, args.media_mib)
        print(f"fixture: two replicas, {len(fixture.folder_listing)} listing responses, "
              f"{fixture.size} media bytes, indexed range: {fixture.core_probe}", flush=True)
        python_mount = None
        for backend in names:
            with server(fixture, backend, args.native) as port:
                with closing(connection(port)) as conn:
                    metadata(conn, fixture, backend)
                    downloads(conn, fixture)
                read_only(port, fixture)
                keepalive(port)
                empty_body_on_wire(port)
                print(f"PASS {backend} HTTP smoke (properties, bytes, validators, ranges, read-only, keep-alive)",
                      flush=True)
                if backend == "native":
                    # Run the standalone protocol suite against this same live scratch daemon.
                    subprocess.run([sys.executable, "-B", str(Path(__file__).with_name("native_dav_protocol_cases.py")),
                                    str(port), ESCAPED_URL], check=True, timeout=60)
                if args.macos_mount:
                    result = mount_with_control(port, fixture, backend, args.native, python_mount)
                    if backend == "python":
                        python_mount = result
    if not args.macos_mount:
        print("SKIP macOS mount: opt-in via --macos-mount")


if __name__ == "__main__":
    main()

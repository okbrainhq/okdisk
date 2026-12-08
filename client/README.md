# OKDisk client for macOS

From the repository root, using the macOS SDK:

```sh
make -f client/client.mk
build/okdisk-client --port 8772 --state "$HOME/Library/Application Support/OKDisk/Client"
```

Open `http://127.0.0.1:8772/`. Both options are optional; the command above shows the defaults. The program runs in the foreground and serves embedded HTML, CSS and JavaScript; it does not need a resource directory or a browser runtime dependency beyond the browser itself. It binds **only IPv4 loopback**. The state directory is created if needed (0700) and must be private, owned by the current effective user, and not a symlink at its final component. A lock prevents two instances from sharing the state. Settings atomically save the numeric address and port; a new state starts with no upstream configured. Input accepts `localhost` (a fixed alias for `127.0.0.1`, with no DNS lookup), IPv4 canonical dotted decimal and IPv6 literals (no brackets, other DNS names, zone IDs or scoped/link-local IPv6). The alias is stored and passed to mount helpers as `127.0.0.1`. The client sends plain HTTP directly, without proxies or redirects. The upstream must accept its numeric `Host`. Manually enable the user listener in the server's **Admin UI → API → Enable user API** or via the [local Admin API](../linux/service/API.md#user-listener-configuration). Choose loopback for same-Mac use or a specific address on a trusted LAN only; anyone who can reach this unauthenticated HTTP listener can read and write files.

Use **Browse** to open a managed directory, follow its immediate folder entries, and create, rename or remove directories and folders. You can also create empty files, upload, replace, download or delete files. No whole-tree walk, background prefetch, HTTP cache or retained file cache is used. The browser makes all file requests to the same-origin loopback client, which proxies only the public file API. Whole-file downloads are first staged in an unlinked, private file, bounded and verified against the upstream `Content-Length` and `X-Content-SHA256`; the local server sends neither the success status nor file bytes until verification passes. It generates its own attachment filename from the requested path. The hash detects inconsistent transfer bytes; since the LAN service does not authenticate or encrypt HTTP, it does not authenticate the file or the server. Use a trusted network and endpoint.

## Local HTTP contract

The client-side browser adapter uses same-origin `/v1/...` URLs. The client maps only these routes to the corresponding [public LAN endpoints](../linux/service/API.md):

| Method and path | Request body |
| --- | --- |
| `GET /v1/health`, `GET /v1/dirs` | None (`health` checks the upstream, not the client) |
| `POST /v1/dirs` | JSON `{name, replicas}` |
| `PATCH /v1/dirs/<dir>` | JSON `{name}` |
| `DELETE /v1/dirs/<dir>` | None |
| `GET /v1/dirs/<dir>/browse?path=<relative subpath>` | None (omit `path` or leave it empty for root) |
| `POST /v1/dirs/<dir>/folders` | JSON `{path}` |
| `PATCH /v1/dirs/<dir>/folders` | JSON `{path, new_path}` |
| `DELETE /v1/dirs/<dir>/folders` | JSON `{path}` |
| `GET /v1/dirs/<dir>/files` | None (flat list for API callers; not used by Browse) |
| `GET /v1/dirs/<dir>/files/<path>` | None (verified whole-file download by default; single byte range supported) |
| `PUT /v1/dirs/<dir>/files/<path>` | Raw `application/octet-stream` bytes, including `Content-Length: 0` for an empty file. Creates or overwrites. |
| `DELETE /v1/dirs/<dir>/files/<path>` | None |

- Use a 32-character lowercase hex directory ID, percent-encode each file URL path segment separately, and encode the browse subpath as one query parameter. For JSON writes use `application/json`; for uploads pass a `File` or `Blob` directly, not multipart data or a chunked stream. The proxy validates and relays optional upload `Idempotency-Key` and `X-Content-SHA256` headers.
- Requests need `Host: 127.0.0.1:<port>` or `localhost:<port>` (the default HTTP port may be omitted). If present, `Origin` must match exactly; a supplied `Sec-Fetch-Site` must be `same-origin` or `none`. **Every write** requires the matching `Origin` and `X-OKDisk-UI-Token` from `GET /ui/config`; use same-origin fetch so the browser supplies `Origin`. There is no CORS. None of the browser's origin, token, cookies or admin headers are sent upstream. These are browser protections, **not OS-user authentication**: software able to connect to this machine's loopback can use the client. Do not expose it through a tunnel/proxy or treat it as an isolation boundary on a shared host.
- The renderer gets upstream `200`/`201` successes and framed JSON `4xx`/`5xx` errors without rewriting their bodies; numeric `Retry-After` is retained on `429`/`503`. Socket failures surface as local `502`/`504` JSON errors. Redirects, cookies and arbitrary response headers are not forwarded. Verified downloads also carry the digest and generation/degraded/latest-unknown headers when valid. Unknown routes return 404; wrong methods on supported routes return 405. There are no `/api`, admin, bin or arbitrary proxy routes. All responses are `no-store`.
- Up to 12 concurrent local requests, 64 KiB per JSON request, and 8 MiB per JSON response. Up to two concurrent uploads and two concurrent verified downloads, each capped at 1 GiB; the server can enforce a lower cap. Uploads stream in bounded 64 KiB blocks without local staging. The upload body deadline is 5 min total, with a 30 s idle timeout. Downloads have up to 5 min each for verification and delivery, subject to available temporary space. Headers, local JSON bodies and upstream connect have 5 s deadlines; upstream JSON responses normally have 90 s. In-flight transfers keep their endpoint snapshot. Fixed `Content-Length` only: no upstream redirects, automatic retries, or browser `Expect`/chunked uploads.
- If the browser aborts before the complete upload reaches the upstream, the proxy closes the upstream connection and the server discards the incomplete body. Once all bytes have been sent, cancellation or a lost response is **not** a rollback; refresh and verify the result before retrying. This also applies to other writes after they have been sent.
- Local UI state endpoints: `GET /ui/config` gives `{host,port,token}` (empty host and port 0 when unset); `POST /ui/config` accepts `host`, `port`. `GET /ui/mounts` reports volume records, including `volume_name` and the output-only `mountpoint`; `POST /ui/mounts` accepts `dir`, `path` (empty for root), and optional `name` (display hint), never a local path; `POST /ui/unmount` accepts the record's `id`. These local POSTs use `application/x-www-form-urlencoded`; field names are case sensitive.

### Browser byte-range reads

Only file GETs can send one `Range: bytes=START-END`, `bytes=START-`, or `bytes=-SUFFIX`
upstream. The proxy parses unsigned 64-bit values and builds the header itself. Malformed or
overflowing single byte ranges return local `400`; unknown units, multiple ranges, repeated
headers, or a hop-by-hop `Range` fall back to a full GET. `If-Range` is not forwarded; any
request with it falls back to a full GET rather than risk combining different file versions.

The proxy streams a valid `206` without local staging, with `Content-Range`, the exact slice
`Content-Length`, and `Accept-Ranges: bytes`. It validates the returned interval against the
request; a truncated stream ends early and is not a complete response. An upstream `416`
retains its JSON error and `Content-Range: bytes */TOTAL`. A `200` (including when an older
server ignores `Range`) still goes through whole-file SHA-256 verification before any file
bytes are sent. The Browse UI's normal download still uses that full GET.

For newly written objects with a usable block index, the server authenticates just the
64 KiB blocks covering the requested bytes and stages only the slice. Unindexed objects
or unusable indexes fall back to whole-file verification. See the
[server range contract](../linux/service/API.md#byte-range-downloads) for `blocks-v1` and
`whole-sha256`. This is server-side verification: the proxy does not forward the
verification marker or use the whole-file SHA-256 to verify a slice. Independent proxy-side
verification would need a trusted digest or proof bound to the exact file version and
range. Plain HTTP does not authenticate either the bytes or the server.

## Native volume lifetime

Select a folder in **Browse** and choose **Mount**. OKDisk creates a private local mountpoint and sanitizes the display hint or folder name, appending a stable per-selection suffix. The foreground `okdisk-mount` helper uses the read/write macFUSE FSKit backend and talks directly to the configured OKDisk user API. There is no alternate mount transport. The Client still builds and Browse still works without macFUSE. To mount, install a compatible release from [macfuse.github.io](https://macfuse.github.io/) and enable its file system extension yourself. `okdisk-mount --check-runtime` checks the runtime without attempting a mount; a successful probe does not prove macOS will allow mounting.

A successful `POST /ui/mounts` returns `202`/`starting`. Poll `GET /ui/mounts` for `starting`, `mounted`, `stopping`, `stopped`, or `failed`, plus `message`, `diagnostic`, and `can_eject`. Duplicate selections get `409`. Changes to Settings do not retarget existing volumes. **Attached to macOS** requires both the child readiness record and a matching entry in the OS mount table. It does not guarantee Finder sidebar visibility or that a different app can access the files.

Use **Eject** in OKDisk for the write-drain check. If the volume is busy, close files and retry. If writes are unconfirmed, restore the server connection and retry without killing the worker. An external eject is not initiated by OKDisk; the controller reports it as clean only after the worker confirms the write drain. OKDisk never force-ejects; it does not adopt, signal, or unmount volumes from older releases. Eject an older volume with the version that created it or in Finder.

## Scratch tests

```sh
make -f client/client.mk test
make -f client/client.mk test-proxy-real
make -f client/client.mk test-browser test-browser-flow
make test-mount-control  # no app launch or real mounts
```

The client tests use Python's standard library, scratch loopback ports, and fresh private state. The fixture suites check settings, browser guards, request framing, public mutations, verified/corrupt downloads, streamed and malformed range responses, mid-upload network loss, and the helper's readiness/stop protocol; the stub never mounts a filesystem. `test-proxy-real` builds the core and runs a separate real daemon against a temporary store, covering file management, binary and empty uploads, byte ranges and `416`, cancellation, and daemon stop/restart while the client stays running. The mount-control target also checks FSKit mount-table identity matching without mounting.

The WebKit Settings test uses the actual C server at both loopback UI names. `test-browser-flow`
compares directory options, breadcrumbs, table rows, actions, and computed styles against the
actual Admin site. It opens the C client directly and runs all file reads and writes through the
real C proxy to the scratch service, including binary uploads and downloads. It uses a fixture
for the successful mount/eject display and also sends an actual named request to the C backend
to verify that a missing helper is reported without a false mount. Neither flow uses any installed
app, default listener port, or user state.

## Shared file browser

The admin browser and client share the same browser and dialog markup from
[`static/index.html`](../linux/service/okdisk_service/static/index.html), browser logic from
[`static/browser.js`](../linux/service/okdisk_service/static/browser.js), and stylesheet from
[`static/app.css`](../linux/service/okdisk_service/static/app.css). The client build assembles
its shell and shared fragments into `/`, `/app.js`, and `/style.css` embedded in `okdisk-client`.
Rebuild the binary after changing these assets. The Server bundle serves the same shared files
from `okdisk_service/static` and keeps its admin-only views, including the Recycle bin.

Browse's **Mount** button submits immediately for the current folder. The **Mounts** tab also
lets you select a managed directory or the currently browsed folder. The UI sends
`POST /ui/mounts` as URL-encoded `{dir, path, name}`, where the relative `path` is empty for the
root and the suggested `name` comes from the selected directory or the leaf folder name. It sends
no local mountpoint. The list uses `GET /ui/mounts` (`mountpoint` and optional `volume_name`,
plus the existing lifecycle fields); Eject uses the existing URL-encoded `POST /ui/unmount`
with `{id}`. Both form POSTs use the same local UI token.

`client/tests/http_range_fixture.py` provides a reusable loopback Browse and ranged-read fixture for engine tests, including malformed listings, invalid range responses, and digest mismatches. It does not attach a filesystem.

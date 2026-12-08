# OKDisk client for macOS

From the repository root, using the macOS SDK:

```sh
make -f client/client.mk
build/okdisk-client --port 8772 --state "$HOME/Library/Application Support/OKDisk/Client"
```

Open `http://127.0.0.1:8772/`. Both options are optional; the command above shows the defaults. The program runs in the foreground and serves embedded HTML, CSS and JavaScript; it does not need a resource directory or a browser runtime dependency beyond the browser itself. It binds **only IPv4 loopback**. The state directory is created if needed (0700) and must be private, owned by the current effective user, and not a symlink at its final component. A lock prevents two instances from sharing the state. Settings atomically save the numeric address and port; a new state starts with no upstream configured. Input accepts `localhost` (a fixed alias for `127.0.0.1`, with no DNS lookup), IPv4 canonical dotted decimal and IPv6 literals (no brackets, other DNS names, zone IDs or scoped/link-local IPv6). The alias is stored and passed to mount helpers as `127.0.0.1`. The client sends plain HTTP directly, without proxies or redirects. The upstream must accept its numeric `Host`. Manually enable the user listener in the server's **Admin UI → API → Enable user API** or via the [local Admin API](../linux/service/API.md#user-listener-configuration). Choose loopback for same-Mac use or a specific address on a trusted LAN only; anyone who can reach this unauthenticated HTTP listener can read and write files.

Use **Browse** to open a managed directory, follow its immediate folder entries, and create, rename or remove directories and folders. You can also create empty files, upload, replace, download or delete files. No whole-tree walk, background prefetch, HTTP cache or retained file cache is used. The browser makes all file requests to the same-origin loopback client, which proxies only the public file API. Downloads are first staged in an unlinked, private file, bounded and verified against the upstream `Content-Length` and `X-Content-SHA256`; the local server sends neither the success status nor file bytes until verification passes. It generates its own attachment filename from the requested path. The hash detects inconsistent transfer bytes; since the LAN service does not authenticate or encrypt HTTP, it does not authenticate the file or the server. Use a trusted network and endpoint.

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
| `GET /v1/dirs/<dir>/files/<path>` | None (verified whole-file download) |
| `PUT /v1/dirs/<dir>/files/<path>` | Raw `application/octet-stream` bytes, including `Content-Length: 0` for an empty file. Creates or overwrites. |
| `DELETE /v1/dirs/<dir>/files/<path>` | None |

- Use a 32-character lowercase hex directory ID, percent-encode each file URL path segment separately, and encode the browse subpath as one query parameter. For JSON writes use `application/json`; for uploads pass a `File` or `Blob` directly, not multipart data or a chunked stream. The proxy validates and relays optional upload `Idempotency-Key` and `X-Content-SHA256` headers.
- Requests need `Host: 127.0.0.1:<port>` or `localhost:<port>` (the default HTTP port may be omitted). If present, `Origin` must match exactly; a supplied `Sec-Fetch-Site` must be `same-origin` or `none`. **Every write** requires the matching `Origin` and `X-OKDisk-UI-Token` from `GET /ui/config`; use same-origin fetch so the browser supplies `Origin`. There is no CORS. None of the browser's origin, token, cookies or admin headers are sent upstream. These are browser protections, **not OS-user authentication**: software able to connect to this machine's loopback can use the client. Do not expose it through a tunnel/proxy or treat it as an isolation boundary on a shared host.
- The renderer gets upstream `200`/`201` successes and framed JSON `4xx`/`5xx` errors without rewriting their bodies; numeric `Retry-After` is retained on `429`/`503`. Socket failures surface as local `502`/`504` JSON errors. Redirects, cookies and arbitrary response headers are not forwarded. Verified downloads also carry the digest and generation/degraded/latest-unknown headers when valid. Unknown routes return 404; wrong methods on supported routes return 405. There are no `/api`, admin, bin or arbitrary proxy routes. All responses are `no-store`.
- Up to 12 concurrent local requests, 64 KiB per JSON request, and 8 MiB per JSON response. Up to two concurrent uploads and two concurrent verified downloads, each capped at 1 GiB; the server can enforce a lower cap. Uploads stream in bounded 64 KiB blocks without local staging. The upload body deadline is 5 min total, with a 30 s idle timeout. Downloads have up to 5 min each for verification and delivery, subject to available temporary space. Headers, local JSON bodies and upstream connect have 5 s deadlines; upstream JSON responses normally have 90 s. In-flight transfers keep their endpoint snapshot. Fixed `Content-Length` only: no ranges/resume, upstream redirects, automatic retries, or browser `Expect`/chunked uploads.
- If the browser aborts before the complete upload reaches the upstream, the proxy closes the upstream connection and the server discards the incomplete body. Once all bytes have been sent, cancellation or a lost response is **not** a rollback; refresh and verify the result before retrying. This also applies to other writes after they have been sent.
- Local UI state endpoints: `GET /ui/config` gives `{host,port,token}` (empty host and port 0 when unset); `POST /ui/config` accepts `host`, `port`. `GET /ui/mounts` reports volume records, including `volume_name` and the output-only `mountpoint`; `POST /ui/mounts` accepts `dir`, `path` (empty for root), and optional `name` (display hint), never a local path; `POST /ui/unmount` accepts the record's `id`. These local POSTs use `application/x-www-form-urlencoded`; field names are case sensitive.

## Native volume lifetime

Select a folder in Browse and attach it without choosing a local directory. OKDisk sanitizes the optional display hint (or uses the selected folder's last path component), adds a stable per-selection suffix, and creates a private volume directory automatically. The kernel mount is read/write NFSv3. It is published as a network volume in macOS, not as a folder shortcut. Finder decides whether to list network volumes under **Locations** based on its own settings. Use the app in a signed-in desktop session with existing Network Volumes access; restricted shells can fail even if macOS attached the volume.

A successful `POST /ui/mounts` returns `202`/`starting`. Poll `GET /ui/mounts` for `starting`, `mounted`, `stopping`, `stopped`, or `failed` and display `message`/`diagnostic` when present. A second attach of the same configured host, port, directory ID and normalized folder returns `409`, irrespective of the name hint. Changing the endpoint does not retarget existing volumes. The sibling `okdisk-mount` is an internal helper: both its readiness record and the expected native mount-table entry are required before the status becomes `mounted` (shown as **Attached to macOS**). That status confirms OS attachment, not permission to read or write files. Finder and other apps use their own macOS permissions; the helper does not open the volume to test reader access.

Eject in Finder or in OKDisk. Close open files and retry if macOS says the volume is busy. The bridge stays up during eject and after a refused eject; OKDisk does not force-unmount or kill it to make shutdown appear successful. A restarted client using the same executable path can recover its volume leases, not arbitrary mounts. See [ownership, cleanup, and OS limitations](mount/README.md#native-volume-lifetime).

## Scratch tests

```sh
make -f client/client.mk test
make -f client/client.mk test-proxy-real
make -f client/client.mk test-browser test-browser-flow
make -f client/mount/mount.mk test-e2e
```

The client tests use Python's standard library, scratch loopback ports, and fresh private state. The fixture suites check settings, browser guards, request framing, public mutations, verified/corrupt downloads, mid-upload network loss, and the helper's readiness/stop protocol; the stub never mounts a filesystem. `test-proxy-real` builds the core and runs a separate real daemon against a temporary store, covering file management, binary and empty uploads, cancellation, and daemon stop/restart while the client stays running. The separate [mount tests](mount/README.md#tests) cover the real daemon/core over loopback NFS without a kernel mount, plus an opt-in native smoke test.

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

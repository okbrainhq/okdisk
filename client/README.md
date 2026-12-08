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
- Local UI state endpoints: `GET /ui/config` gives `{host,port,token}` (empty host and port 0 when unset); `POST /ui/config` accepts `host`, `port`. `GET /ui/mounts` reports session records; `POST /ui/unmount` accepts the record's `id`. The current C mount handler expects `dir`, `path` (empty for root), and `mountpoint` on `POST /ui/mounts`; the browser uses the named-mount contract below, which needs a separate C mount-handler update. These local POSTs use `application/x-www-form-urlencoded`; field names are case sensitive.

## Mount helper contract

For direct API calls to the current C mount handler, supply an existing, empty, user-owned local directory with mode `0700`. For a scratch mountpoint, run `mktemp -d /private/tmp/okdisk-mount.XXXXXXXX` and use the printed path. Use an absolute path with no symlink, `.` or `..` component. Group/world-writable directories and unsafe ancestors are rejected (root-owned sticky ancestors such as `/private/tmp` are allowed), as are active/overlapping managed mountpoints. The client checks and holds the directory through spawn, but cannot prevent the same OS user from modifying or replacing it before the helper mounts it; do not move or write to it during mount setup. The client creates no mountpoint and never invokes a shell, sudo or a global unmount command.

The foreground helper must be installed beside the **actual** client executable as `okdisk-mount` (normally `build/okdisk-mount`). The client starts it with the literal argument vector:

```text
okdisk-mount --host IP --port PORT --dir DIRID --path REMOTE_SUBPATH --mountpoint LOCAL_EXISTING_EMPTY_DIR
```

Use unbracketed numeric IP and a decoded, relative `REMOTE_SUBPATH` (empty argument for root). When and only when the real filesystem mount succeeds, the helper must write and flush **one `READY` line with a newline** on stdout. Stdout is reserved for that record; use stderr for diagnostics. The helper stays in the foreground, owns the mount, cleans it up on `SIGTERM`, and exits zero after successful cleanup or nonzero on failure. There is no positive readiness inference from a PID, a delay, or filesystem probes. The client trusts this sibling contract; it will not tell the UI a mount succeeded before receiving the record from a live helper.

A successful start request returns `202`/`starting`. The UI polls the process result and exposes `starting`, `mounted`, `stopping`, `stopped` or `failed`, with a bounded tail of helper stderr. The client requests stop after 30 s without readiness, on Unmount, or on client `SIGINT`/`SIGTERM`. It checks for helper exit and absence from the macOS mount table before reporting `stopped`; if a helper will not exit, it gives up waiting at shutdown after about 12 s, reports the unresolved PID/path and exits nonzero. It does not forcibly kill a worker that might still be serving a mount or claim cleanup after a crash. Session records and the endpoint used for each running helper are kept only in memory; the client does not adopt other processes or mounts on restart. macOS may deny **Network Volumes** access (TCC) to the app or the Terminal running the CLI. Use a local session that already has access; the client and helper do not change privacy settings. The [mount helper](mount/README.md#io-and-isolation) does not prefetch or cache file contents, but macOS and apps can cache pages or directory entries, so upstream changes may not appear immediately. Endpoint changes do not disturb already-running mounts.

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
real C proxy to the scratch service, including binary uploads and downloads. Only mount status,
start, and eject are intercepted in the browser to avoid a native mount. Neither flow uses any
installed app, default listener port, or user state.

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
with `{id}`. Both form POSTs use the same local UI token. The browser-only flow tests this
contract with a fixture until the named-mount handler is integrated.

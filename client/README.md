# OKDisk client for macOS

From the repository root, using the macOS SDK:

```sh
make -f client/client.mk
build/okdisk-client --port 8772 --state "$HOME/Library/Application Support/OKDisk/Client"
```

Open `http://127.0.0.1:8772/`. Both options are optional; the command above shows the defaults. The program runs in the foreground and serves embedded HTML, CSS and JavaScript; it does not need a resource directory or a browser runtime dependency beyond the browser itself. It binds **only IPv4 loopback**. The state directory is created if needed (0700) and must be private, owned by the current effective user, and not a symlink at its final component. A lock prevents two instances from sharing the state. Settings atomically save the numeric address and port; a new state starts with no upstream configured. Input accepts `localhost` (a fixed alias for `127.0.0.1`, with no DNS lookup), IPv4 canonical dotted decimal and IPv6 literals (no brackets, other DNS names, zone IDs or scoped/link-local IPv6). The alias is stored and passed to mount helpers as `127.0.0.1`. The client sends plain HTTP directly, without proxies or redirects. The upstream must accept its numeric `Host`. Manually enable the user listener in the server's **Admin UI → API → Enable user API** or via the [local Admin API](../linux/service/API.md#user-listener-configuration). Choose loopback for same-Mac use or a specific address on a trusted LAN only; anyone who can reach this unauthenticated HTTP listener can read and write files.

Use **Browse** to open a directory, follow its immediate folder entries and download files. No whole-tree walk, background prefetch, HTTP cache or retained file cache is used. Downloads are first staged in an unlinked, private file, bounded and verified against the upstream `Content-Length` and `X-Content-SHA256`; the local server sends neither the success status nor file bytes until verification passes. It generates its own attachment filename from the requested path. The hash detects inconsistent transfer bytes; since the LAN service does not authenticate or encrypt HTTP, it does not authenticate the file or the server. Use a trusted network and endpoint.

## Client tests

From the repository root, `make -f client/client.mk test` runs the scratch HTTP suite. On macOS, `make -f client/client.mk test-browser` also exercises Settings → Save and the resulting Browse view at both loopback UI names in an ephemeral WebKit view. Neither test uses the installed app, its state or the default listener ports.

## Local HTTP contract

The allowlist maps these GETs to the corresponding [LAN endpoints](../linux/service/API.md):

- `/v1/health` (upstream health, not process health), `/v1/dirs`
- `/v1/dirs/<dir>/browse?path=<relative subpath>` (root if omitted or empty)
- `/v1/dirs/<dir>/files` (explicit flat list for API callers; not used by Browse)
- `/v1/dirs/<dir>/files/<path>` (encode each path segment separately; whole-file downloads only)

The upstream status and bounded JSON metadata/errors are relayed for the allowlisted routes; the upstream's redirect, cookies and arbitrary headers are not. Verified file responses also carry the digest and the upstream generation/degraded/latest-unknown headers, when present and valid. There are no remote mutations, `/api`, admin, bin, or arbitrary proxy routes. Unknown routes return 404; wrong methods on supported routes return 405. All resources are served with `Cache-Control: no-store`.

- Requests need `Host: 127.0.0.1:<port>` or `localhost:<port>` (the default HTTP port may be omitted). If present, `Origin` must match exactly; a supplied `Sec-Fetch-Site` must be `same-origin` or `none`. There is no CORS. The default open URL uses `127.0.0.1`.
- Local UI state endpoints: `GET /ui/config` gives `{host,port,token}` (empty host and port 0 when unset); `POST /ui/config` accepts `host`, `port`. `GET /ui/mounts` reports session records; `POST /ui/mounts` accepts `dir`, `path` (empty for root), `mountpoint`; `POST /ui/unmount` accepts the record's `id`. Every POST requires `Origin` and `X-OKDisk-UI-Token` from the same client session, plus `application/x-www-form-urlencoded`; body fields are case sensitive. These are browser protections, **not OS-user authentication**: software able to connect to this machine's loopback can use the client. Do not expose it through a tunnel/proxy to other machines or treat it as an isolation boundary on a shared host.
- Limits: up to 12 concurrent local requests, 16 mount records/active helpers, up to 8 MiB per JSON response, two concurrent verified downloads up to 1 GiB each and subject to available temporary space. Plain HTTP/1.x with `Content-Length`, identity encoding, no ranges/resume, no redirect or chunked forwarding, no automatic retries. Socket deadlines: 5 s local request and upstream connect, 90 s for upstream metadata, 5 min each for staging a file and delivering it to the browser. Transfers already started retain their endpoint snapshot.

## Mount helper contract

Choose **Mount this folder** from the current Browse location. Provide an existing, empty, user-owned local directory with mode `0700`. For a scratch mountpoint, run `mktemp -d /private/tmp/okdisk-mount.XXXXXXXX` and use the printed path. Use an absolute path with no symlink, `.` or `..` component. Group/world-writable directories and unsafe ancestors are rejected (root-owned sticky ancestors such as `/private/tmp` are allowed), as are active/overlapping managed mountpoints. The client checks and holds the directory through spawn, but cannot prevent the same OS user from modifying or replacing it before the helper mounts it; do not move or write to it during mount setup. The client creates no mountpoint and never invokes a shell, sudo or a global unmount command.

The foreground helper must be installed beside the **actual** client executable as `okdisk-mount` (normally `build/okdisk-mount`). The client starts it with the literal argument vector:

```text
okdisk-mount --host IP --port PORT --dir DIRID --path REMOTE_SUBPATH --mountpoint LOCAL_EXISTING_EMPTY_DIR
```

Use unbracketed numeric IP and a decoded, relative `REMOTE_SUBPATH` (empty argument for root). When and only when the real filesystem mount succeeds, the helper must write and flush **one `READY` line with a newline** on stdout. Stdout is reserved for that record; use stderr for diagnostics. The helper stays in the foreground, owns the mount, cleans it up on `SIGTERM`, and exits zero after successful cleanup or nonzero on failure. There is no positive readiness inference from a PID, a delay, or filesystem probes. The client trusts this sibling contract; it will not tell the UI a mount succeeded before receiving the record from a live helper.

A successful start request returns `202`/`starting`. The UI polls the process result and exposes `starting`, `mounted`, `stopping`, `stopped` or `failed`, with a bounded tail of helper stderr. The client requests stop after 30 s without readiness, on Unmount, or on client `SIGINT`/`SIGTERM`. It checks for helper exit and absence from the macOS mount table before reporting `stopped`; if a helper will not exit, it gives up waiting at shutdown after about 12 s, reports the unresolved PID/path and exits nonzero. It does not forcibly kill a worker that might still be serving a mount or claim cleanup after a crash. Session records and the endpoint used for each running helper are kept only in memory; the client does not adopt other processes or mounts on restart. macOS may deny **Network Volumes** access (TCC) to the app or the Terminal running the CLI. Use a local session that already has access; the client and helper do not change privacy settings. The [mount helper](mount/README.md#io-and-isolation) does not prefetch or cache file contents, but macOS and apps can cache pages or directory entries, so upstream changes may not appear immediately. Endpoint changes do not disturb already-running mounts.

## Scratch tests

```sh
make -f client/client.mk test
make -f client/mount/mount.mk test-e2e
```

The integration suite uses Python's standard library only, listens on scratch loopback ports and copies the client into a fresh private directory. It exercises settings persistence, security checks, real HTTP request framing to a fake LAN API, immediate remote entries, verified and corrupt downloads, refusal of admin and mutation forwarding, safe mountpoint validation, and the foreground helper's readiness/stop protocol (including an absent, nonzero, malformed or silent helper). The stub does **not** mount a filesystem. The separate [mount tests](mount/README.md#tests) cover the real daemon/core over loopback NFS without a kernel mount, plus an opt-in native smoke test.

### Web theme

The canonical CSS lives in [`linux/service/okdisk_service/static/app.css`](../linux/service/okdisk_service/static/app.css).
Admin serves it from its own Python package (including in the macOS Server bundle);
the client build embeds the same bytes in `okdisk-client` and serves them at `/style.css`.
Theme changes require rebuilding the client binary, not running or installing the server next to it.
Server-only deployments should keep the `okdisk_service/static` directory with the Python package.

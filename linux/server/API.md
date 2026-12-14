# okdiskd service API

`okdiskd` (`linux/cmd/okdiskd` / `linux/server/`) is a Go daemon that serves three HTTP listeners in
front of the C core (`okdiskctl` / `libokdisk.a`):

| Listener | Address | Purpose |
|---|---|---|
| Admin site | `127.0.0.1:<admin-port>` only (default 8770) | Admin UI, `/api/…` maintenance, `/admin/files/…` file management, `/admin/bin` |
| User API | configured IP and port (off by default) | Client routes `/v1/…` |
| Network share (WebDAV) | configured IP and port (off by default) | Mountable file view of every dir |

None of them has a login, token or TLS. The admin site is reachable only from the local host (or an
SSH tunnel). The user API is plain HTTP on the configured address, which can be loopback or a LAN
IP. Every client that can reach it gets full access to the files.

## Store registration (admin only)

`POST /api/stores` registers an empty store directory by absolute `path`.
`POST /api/stores/remove` takes `{ "id": "<store ID>", "confirm": true }` and returns `200`
with the removed `id`. Both use the [admin guards](#admin-mirror-adminfilesv1).

Removal requires an authoritative catalog. It is refused for a store assigned to a live
directory, for a store participating in an unfinished rebalance, or while any directory
operation is in doubt. For an online store, restorable directories in the Recycle Bin must be
restored or permanently deleted first; if the store is missing from disk (`path_missing` or
`marker_missing`), any Recycle Bin directories assigned to it are permanently deleted during
removal (publishing `dir_purge` to any remaining online members, or detaching them in the catalog
when all members are missing). A verified, permanently deleted directory is not a blocker.
Successful removal deletes the registration and unapplied cleanup plans in one transaction.
Directory, rebalance and retirement history and all on-disk data are left intact.

## User listener configuration

`GET /api/listener` returns `{config, status, notice, migration_error}`.
`PUT /api/listener` applies a new config:

```json
{"enabled": true, "host": "192.168.1.10", "port": 8771,
 "max_upload_bytes": 1073741824, "allowed_hosts": ["nas.lan"]}
```

- `host` must be an IP literal: `127.0.0.1`, a LAN address, `0.0.0.0` or an IPv6 address. Every
  address is served over plain HTTP, with no certificate.
- `tls_cert`/`tls_key` were removed. If they are sent empty, as older admin pages do, they are
  ignored. If they are sent non-empty, the request is refused with
  `400 invalid_argument` ("TLS is not supported").
- `max_upload_bytes` caps upload bodies, both the input and resulting file size for PATCH, and
  download staging. It applies to admin file routes as well, including while the user listener is off.
- The new socket is bound before the config is saved. If the bind or save fails, the previous
  listener keeps running and the saved config does not change. A change that keeps the same address
  retires keep-alive connections opened under the old settings (`503 listener_reconfigured`).
- `status` is `{running, error, host?, port?}`.

### Upgrades

- **Token-era configs** (`version` 1, `user_tokens`, `admin.token`): the credentials are dropped.
  A listener that was enabled is saved as disabled, with a `notice`, and stays off until an admin
  re-enables it.
- **TLS-era configs** (`version` 2 with `tls_cert`/`tls_key`): the TLS keys are dropped when the
  config loads. The listener keeps its address and enabled state and starts on plain HTTP. Startup
  never fails because of these keys, even if the certificate files no longer exist. If the cleaned
  config cannot be written, the daemon logs a warning and runs with the cleaned config in memory,
  then retries the rewrite at the next start.

## Network share (WebDAV)

The share is how other Macs and Linux machines mount OKDisk as a network drive. It is off by
default and read-only by default.

`GET /api/share` returns `{config, status}`.
`PUT /api/share` applies a new config:

```json
{"enabled": true, "host": "192.168.1.10", "port": 8773, "writable": false, "backend": "native",
 "acl": [
   {"client": "*", "dir": "*", "access": "none"},
   {"client": "*", "dir": "*", "access": "ro"},
   {"client": "192.168.1.50", "dir": "*", "access": "rw", "note": "Admin Mac"},
   {"client": "192.168.1.60", "dir": "0123456789abcdef0123456789abcdef", "access": "rw"}
 ]}
```

- `host` must be an IP literal; `port` must be 1-65535 and may not collide with the admin port.
- `backend` selects `native` (the in-process Go WebDAV engine).
- `acl` (optional list of up to 256 ordered rules) enforces IP/CIDR-based access control per directory using the direct TCP peer IP (`r.RemoteAddr`; forwarded headers are ignored):
  - Each rule has `client` (`"*"`, IPv4/IPv6 literal, or CIDR prefix), `dir` (`"*"` or 32-char lowercase hex directory ID), `access` (`"none"`, `"ro"`, or `"rw"`), and optional `note`.
  - Rules are evaluated top to bottom and the **last matching rule wins**; unmatched clients/directories default to `"none"`.
  - When `acl` is non-empty, it governs read/write permissions directly (ignoring `writable`): denied clients receive `403`, root `PROPFIND /` hides inaccessible directories, and per-directory `OPTIONS` / `current-user-privilege-set` reflect that client's effective access. Updating `acl` on the same `host:port` hot-reloads in place and aborts in-flight uploads whose policy generation changed.
  - When `acl` is omitted or empty, every reachable client gets `"rw"` when `writable` is `true` and `"ro"` otherwise.
- `writable` allows `PUT`, `MKCOL`, `DELETE`, `MOVE`, `COPY` and modification-time changes when no ACL rules are configured. Whole dirs can never be deleted or
  renamed from the share, and deletes go to the bin.
- A replacement listener must bind and start before the config is saved. Bind/start failure or a
  failed config save leaves the previous listener in place. Disabling saves first, then drains.
- `status` is `{running, error, host?, port?, writable?, acl_rules?}`.
- With the Python backend, an upload uses the user listener's `max_upload_bytes` per-file
  limit. Bodies may be `Content-Length` or `Transfer-Encoding: chunked`; an upload that grows past
  the limit is aborted with `413`.
- Browsers are refused (`403`) on `Origin` or a cross-site `Sec-Fetch-Site`, and when the share is
  bound to loopback a foreign `Host` gets `421`, exactly like the other listeners.

The share itself speaks WebDAV (RFC 4918), not SMB: macOS only serves SMB as a system-wide daemon
running as root over a real filesystem tree, and OKDisk has no such tree to export. The share runs
in-process inside `okdiskd` via the Go stdlib `linux/dav` package linked directly against
`libokdisk.a` with hardware-accelerated SHA-256 streaming.

| Method | Path | Behaviour |
|---|---|---|
| `OPTIONS` | any | `Allow`, `DAV` and `MS-Author-Via: DAV` |
| `PROPFIND` | `/` | Depth 0/1 (infinite depth is answered level by level); every live dir is a collection |
| `PROPFIND` | `/<dir>/<path>` | Depth 0/1; folders are collections, files carry size, type and a SHA-256 `getetag` |
| `PROPPATCH` | `/<dir>/<path>` | Sets `getlastmodified` / `Win32LastModifiedTime` via `setattrs`; other props get `403` |
| `GET`, `HEAD` | `/<dir>/<path>` | Verified bytes (`get`), single byte ranges, `ETag`, `If-None-Match` |
| `PUT` | `/<dir>/<path>` | Whole file (`put`); `201` on create, `204` on replace |
| `MKCOL` | `/<dir>/<path>` | `folder-create`; `201`, or `405` if it exists |
| `DELETE` | `/<dir>/<path>` | `delete` / `folder-delete` (to the bin); a whole dir is refused |
| `MOVE` | `/<dir>/<path>` | `move` within one dir; `Destination` may point at a folder to move into it. Into another top-level dir: see [Moving and copying between directories](#moving-and-copying-between-directories-server-side-promote) |
| `COPY` | `/<dir>/<path>` | `get` + `put` for files; collections are `501`. Into another top-level dir: see the same section |

A shared directory (see "Shared directories (pools)") is one top-level collection too. Paths
inside it take the same methods, folders included; what differs is listed there.
| `LOCK`, `UNLOCK` | any | Exclusive locks with `opaquelocktoken:` tokens (Finder requires them); locking a name that does not exist yet is allowed |

Errors carry a short context message; WebDAV clients only look at the status code. The method
matrix above describes the Python backend; it is not a native parity claim.

Shared directories appear in the share as one collection each;
see [Shared directories](#shared-directories-pools).

### Native backend

- If native cannot start (for example, a missing executable or runtime dependency, or no
  readiness acknowledgement), the share reports an error; it never silently falls back to Python.
  On startup this leaves the share stopped, not the admin or user API. A failed replacement does
  not replace the saved choice or the working listener.
- A nonempty `OKDISK_DAV_BINARY` supplies an operator-trusted executable path (relative paths are
  resolved against the daemon's startup working directory). Otherwise the path is `okdisk-dav`
  in the directory of the configured `--cli` path. Nothing is searched on `PATH`. Both executable
  paths and the daemon's environment must be writable only by trusted operators; neither API nor
  the service config can choose an executable. Restart `okdiskd` to change the executable override.
- `enabled`, `writable`, `host`, `port`, and the status response are unchanged. The parent binds
  the requested IP literal and passes the listening socket and a private control socket to the
  child; it waits for `!` before marking the share running. On the same socket, the service saves
  the config before applying `R`/`W` and expects `=`. If it cannot confirm the mode, it stops the
  child rather than leaving it writable, attempts to restore the prior saved config, and reports
  the error. A crashed child is shown as stopped; it is not restarted automatically. Re-apply the
  settings or restart `okdiskd` after correcting the failure.
- On disable, rebind, or shutdown, the parent sends `D` (stop admission, acknowledge and drain)
  and closes the control socket. EOF also requests drain if the parent disappears. Normal daemon
  shutdown waits within `--shutdown-grace`, or less on a second signal; it kills any child still
  running at the end. While the daemon continues running, a retired child has up to 180 seconds
  to exit before it is killed.
- Neither backend adds TLS or authentication: any process that can reach the share can read all
  live dirs, and writable mode permits mutations. The native HTTP daemon implements the browser
  and loopback Host guards itself, not through the Python admin/API middleware. Those guards
  are not authentication. Use loopback or a specific IPv4 or IPv6 address on a trusted LAN,
  never a public address. The native daemon refuses wildcard binds. The share is not an admin
  or user API endpoint.
- `okdiskd` passes `--max-temp-bytes` as the child's `--max-bytes` and sets `TMPDIR` to the
  service-owned temp directory. The native daemon applies that value to separate staging limits
  (including upload and download pools), not as a combined cap. It does not share Python's
  transfer slots, byte reservations, free-disk-reserve check or the user API's `max_upload_bytes`
  setting. Size the filesystem for Python **plus** native staging, including overlapping children
  during a rebind. Use Python if you require its shared budget policy.

## OKPhotos direct API

`okdisk://host:8773/Share[/prefix]` is a client location, not an HTTP route. Enable the
[native network share](#network-share-webdav) in **Admin UI → Sharing**. Use its configured
address and port (normally `8773`), not the admin or user listener. `Share` is an existing
visible directory or pool **name**, not an ID or disk path; the optional folder must already
exist. For example, `okdisk://192.168.1.10:8773/Photos/Family` maps to `root=Photos%2FFamily`.
No mount, new listener or separate user API configuration is required.

**Trusted LAN or loopback only.** The transport is plain HTTP, without TLS or login. The
opt-in header and library ID are not credentials. The share's peer-IP ACL applies (pool ID
for a pool); grant `rw` for writes. With no ACL the global `writable` switch applies to
all clients. `okdiskd` saves the share configuration in `service.json` across restarts.
The marker and data live in the normal OKDisk tree and survive disconnects and disabling
the share. There is no separate direct-API database or session.

### Routing and request format

Send HTTP/1.1 to the share with `Host` and exactly one `X-OKDisk-API: 1`. For example:

```http
GET /_okdisk/v1/stat?root=Photos%2FFamily HTTP/1.1
Host: 192.168.1.10:8773
X-OKDisk-API: 1
```

The raw target is `/_okdisk/v1/<operation>` with one literal operation segment, no escaping
or trailing slash. Direct responses, including errors, carry `X-OKDisk-API: 1` and
`Cache-Control: no-store`. Check the echo before interpreting a result. Without this opt-in
or outside that route, normal WebDAV routing still applies, even for a share named `_okdisk`.
A direct request with an unknown operation or wrong method is invalid. DAV and direct clients
see the same files, including the marker. DAV locks constrain direct writes; DAV tokens,
overwrite headers and range requests do not change direct operation semantics. Avoid concurrent
library edits via other interfaces: the marker protection below is specific to direct writes.

- Use URL-encoded UTF-8 query values (encode literal `+` as `%2B`). Unknown or repeated keys
  are invalid. `root=Share[/prefix]` is required on **every** request.
- `path` and rename's `to` are relative to `root`, not the share or the source folder.
  Use `/` separators, no leading/trailing slash, empty component, `.` or `..`, backslash or
  control bytes. Components are at most 255 bytes; share-relative paths including the prefix
  and the marker path must each fit in 1024 bytes. Use exact stored spelling for lookups.
- Supply both `library` (32 lowercase hex digits) and `role` (`working`, `picked`, `backup`
  or `previews`). They must match the stored marker. Only root `stat` and `file` of `.okphotos/root.json`
  may omit the pair for discovery. `init` **must** omit both. A missing or unverifiable
  marker on an identified request means `offline`, not an empty library.
- Only `init`, `put` and `replace` accept raw bodies: bytes with explicit `Content-Length`
  (including `0` for an empty file). `batch` takes a JSON body, also with explicit
  `Content-Length`. No chunked transfer, compression, trailers or upgrade in a request.
  `Expect: 100-continue` is optional. The share's Host and browser guards apply: no `Origin`, and
  `Sec-Fetch-Site` must be absent, `none` or `same-origin`.

### Reads (GET, 200)

JSON responses use `application/json`. Sizes are bytes and `mtime` is Unix time in seconds.

| Operation | `path` | Result |
|---|---|---|
| `stat` | File or folder; omitted/empty for root | JSON object with `size`, `mtime`, `dir` (boolean). |
| `file` | File | Entire verified `application/octet-stream`, `Content-Length` and `X-Content-SHA256` (lowercase hex). Check length and digest, including for empty files. |
| `hash` | File | Reads and hashes verified bytes, compares with the stored digest, returns JSON `size` and `sha256` (lowercase hex). |
| `walk` | Folder; omitted/empty for root | Recursive `application/x-ndjson`: one object per file with root-relative `path`, `size`, `mtime`, including the marker if under the start folder. No directory rows. Ends with `{"done":true}`. |

A walk is not a snapshot. A stream may be aborted after headers if a read fails or a member
goes offline. Discard incomplete downloads and walks without the final `done` record. Never
infer deletions from a partial listing.

### Batch read (POST, 200 `multipart/mixed`)

`POST /_okdisk/v1/batch` returns up to **128** whole files of one root in one streamed
response. It is a read: read access is enough, it works on a read-only share and it changes
nothing. Send `root`, `library` and `role` as for any identified read; `path` must be omitted
or empty. The body is `application/json` (a `charset` parameter is accepted) with an explicit
`Content-Length` of at most 1 MiB, valid UTF-8, and **exactly one** of these objects. Other,
repeated, missing or `null` members are `invalid`:

| Body | Files |
|---|---|
| `{"paths":["rel", …]}` | 1 to 128 root-relative paths. A path may repeat; each entry is its own part. |
| `{"directory":"rel","names":["basename", …]}` | 1 to 128 names in one folder. |
| `{"directory":"rel","from":"a","to":"z","limit":32}` | The files directly in one folder whose name `n` satisfies `from <= n <= to` in byte order, sorted ascending, cut after `limit` (integer 1 to 128). Subfolders are never part of a range. |

`directory` is root-relative and `""` means the root. Paths, the directory and names follow the
path rules above (names have no `/`). `from` and `to` need not exist; `from` may be `""` (start at
the first name), `to` must be a valid name and not sort before `from`. One bad entry makes the
whole request `invalid` and nothing is read.

A failure before the response starts is a JSON error as [below](#direct-errors): the root or
marker (`offline`), the body (`invalid`), or for a range its `directory` (`missing`, or `invalid`
for a file). Otherwise the answer is `200` without `Content-Length` (chunked):

```http
HTTP/1.1 200 OK
X-OKDisk-API: 1
Cache-Control: no-store
Content-Type: multipart/mixed; boundary=okdisk-0f1e2d3c4b5a69788796a5b4c3d2e1f0
X-OKDisk-Count: 2
X-OKDisk-More: false

--okdisk-0f1e2d3c4b5a69788796a5b4c3d2e1f0
X-OKDisk-Index: 0
X-OKDisk-Path: thumbnails%2Fab%2Fab54…e1.jpg
Content-Type: application/octet-stream
Content-Length: 5
X-Content-SHA256: 2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824

hello
--okdisk-0f1e2d3c4b5a69788796a5b4c3d2e1f0
X-OKDisk-Index: 1
X-OKDisk-Path: thumbnails%2Fab%2Fab99…07.jpg
Content-Length: 0
X-OKDisk-Error: missing

--okdisk-0f1e2d3c4b5a69788796a5b4c3d2e1f0--
```

- **Parts.** One per file, lines end in CRLF, the boundary is random per response. A body is
  the raw file bytes (no transfer encoding or escaping) followed by CRLF. Read exactly
  `Content-Length` bytes per part: a parser that searches for the boundary also works, but it
  sees the end of a part only when the next one starts.
- **`X-OKDisk-Index`** is the 0-based position in `paths` or `names`, or in the sorted result of
  a range. **`X-OKDisk-Path`** is the root-relative path encoded as Go's `url.PathEscape` of the
  whole path, so `/` is `%2F`; decode the whole value.
- **Success** carries `Content-Length` and `X-Content-SHA256` (lowercase hex). The file was read
  and verified completely before its part was sent, so a part is the whole file or an error,
  never a short body. Check length and digest anyway.
- **Failure** of one file is its own part with `Content-Length: 0` and `X-OKDisk-Error`:
  `missing`, `offline`, `corrupt`, `io`, `invalid` (the path is a folder) or `too_large`, with
  the meanings below. Treat a code you do not know as a failure. The other parts are unaffected.
- **Order.** Each part is sent and flushed as soon as its file is ready, in completion order, not
  index order. `missing` parts come last: they are sent after the root and marker were verified
  once more, and say `offline` instead if that check fails.
- **`X-OKDisk-Count`** is the number of parts. **`X-OKDisk-More`** is only sent for a range:
  `true` when the range holds more files than `limit`. Continue with `from` set to the last name
  received; bounds are inclusive, so that file is sent again.
- **Payload cap.** The file contents of one response total at most **16 MiB (16,777,216
  bytes)**. The cap is handed out in index order: a file larger than what is left gets
  `too_large` and uses none of it, and a later smaller file can still be sent. A file that
  was admitted and then fails to read keeps its share. The same request on the same files
  always admits the same parts. A single file above 16 MiB (or above the
  share's size limit, if lower) is always `too_large`: use `file`. Ask again for `too_large`
  files in a later batch.
- **Flow.** The server reads at most 4 files ahead of what the client has taken, plus the part
  being sent, and holds them in memory; all batch responses together hold at most 64 MiB, and
  a request beyond that waits for its turn. No server lock is held while a part is sent, so a
  slow client does not hold up other requests. A send that makes no progress for 60 s, or a
  closed connection, ends the request and stops its reads.
- **Incomplete responses.** The response ends with the closing `--boundary--` line. Without it
  (the connection was aborted) the files that have no part are unknown, never missing. If the
  listener starts draining or the share policy changes during a response, the files not yet read
  are reported `offline`.
- **Not a snapshot.** Each part is one complete version of its file, also while it is being
  replaced, but the files are read at different moments, and a range is listed once at the
  start. A range reads the listing of its whole folder: when the names are known, `names` is
  cheaper.

### Writes (POST, 204 with no body)

| Operation | Parameters and effect |
|---|---|
| `init` | Omit `path` or use empty/`.okphotos/root.json`. Create `.okphotos` if needed and publish the supplied JSON marker once, without replacing an existing entry. |
| `mkdir` | Create `path` and missing ancestors. Exact existing folders succeed; earlier components can remain after failure. |
| `put` | Create a file at `path` under an existing folder. Stage and hash the raw body, check the root again and publish without overwriting. Normal share size and staging limits apply. |
| `replace` | Create **or atomically replace** one generated rendition in a `previews` root. Same request as `put`; see [Replacing generated previews](#replacing-generated-previews-replace). |
| `rename` | Move a file from `path` to required `to` within this root; destination parent must exist. No overwrite, directory move or cross-root operation. |
| `remove` | Delete the file at `path` through the normal OKDisk bin. Not recursive. |
| `rmdir` | Remove only an empty folder at `path`; never the root. |

Except for `init`, writes need a nonempty `path` and cannot target a `.okphotos/root.json`
marker, including nested or case-variant names. New names are checked against case-folded
siblings, including known offline entries. A case-only rename in the same folder may ignore
**only** the source itself, not another colliding entry. Writes use share policy, DAV lock
checks and normal pool placement. Policy changes or draining can invalidate a staged upload.
After an interrupted write, check the resulting state before retrying.

For setup, inspect the root and read the marker without identity parameters. Only initialize
an intentionally new root after confirming the marker is missing. Example `init` body:

```json
{"format":"okphotos-root","version":1,"library_id":"0123456789abcdef0123456789abcdef","role":"working"}
```

The entire marker is limited to **64 KiB (65,536 bytes)** on initialization and verification,
including whitespace and extra fields. The four keys above are required; additional fields
are preserved. Duplicate keys and case aliases of the required keys are rejected. Reuse the
same `library_id` as `library` and the stored `role` on subsequent requests.

### Replacing generated previews (`replace`)

A root whose marker has `"role":"previews"` holds renditions a client generated from its
originals. `init` creates it like any other root, and every operation above works in it with
`role=previews`. `POST /_okdisk/v1/replace` exists for such a root only. It takes the same query,
raw body, explicit `Content-Length` and `204` answer as `put`, and differs in this:

- **Only a verified previews root.** The request must say `role=previews` (any other role is
  `invalid`), and the stored marker must be a `previews` marker of the same library, checked
  before the body is received and again at the commit (`offline` otherwise).
- **Only rendition names.** `path` is exactly `thumbnails/<aa>/<sha>.jpg` or
  `previews/<aa>/<sha>.jpg`: `<sha>` is 64 lowercase hex digits and `<aa>` its first two. Every
  other path is `invalid`, so a marker, an original or any other file cannot be replaced, in a
  previews root or anywhere else.
- **Create or replace in one commit.** If a file with exactly this name exists, the new content
  takes its place in a single commit of the directory; otherwise the file is created as by
  `put`. The file is never deleted first: a reader gets the complete old or the complete new
  version, a download that already started finishes with the old bytes, and a failed or
  interrupted `replace` leaves the old version in place.
- **The same checks as `put`.** The folder must exist (`mkdir` it once; `missing` otherwise).
  Write access, DAV locks (`readonly`), staging and size limits, and the recheck after a policy
  change or drain apply. A folder with this name, or a sibling that differs only by case, is
  `exists`. In a shared directory the member that holds the file takes the new version: if it
  is away the answer is `offline`, if it has no room `io`, and no second copy is written to
  another member.
- **No ordering between writers.** Concurrent `replace` requests for one path each commit
  whole, and the last commit wins. The server does not compare versions: serialize per asset in
  the client and keep the freshness information inside the JPEG. As for `put`, no modification
  time is stored (`stat` and `walk` report `mtime` `-1`).

`put` stays create-only under every role, including on these paths.

**Retention.** A replaced version does **not** go to the bin and cannot be restored from it
(the same as an overwriting WebDAV `PUT`). Its bytes stay in the stores as an unreferenced
object until an administrator runs cleanup (`cleanup-plan` / `cleanup-apply`), and the commit
history keeps the record of every replace (path, size and digest, not the content). A share has
no version history, expiry or quota for previews: frequent replaces use store space until
cleanup runs. Identical content is stored once.

### Direct errors

Before streaming begins, direct errors are JSON, e.g. `{"error":"missing"}`. These codes
are separate from the WebDAV and user API status conventions. A `batch` part reports the
same codes for one file in `X-OKDisk-Error`.

| HTTP | `error` | Meaning |
|---|---|---|
| 400 | `invalid` | Malformed request, wrong operation/method, invalid identity syntax, bad or oversized init marker, or wrong object type. |
| 403 | `readonly` | Access policy, browser guard, policy change or DAV lock denies the operation. |
| 404 | `missing` | Requested entry absent, including a missing marker during discovery. |
| 409 | `exists` | Destination or folded-name collision, nonempty folder or other conflict. |
| 500 | `corrupt` | Integrity or digest verification failed. |
| 500 | `io` | Other transfer, storage or resource-limit failure. |
| — | `too_large` | Only as `X-OKDisk-Error` of a `batch` part: the file does not fit in what is left of the response's payload cap. |
| 503 | `offline` | Root unavailable, identified marker missing, oversized, invalid or mismatched, unavailable member or draining listener. Do not treat as absence. |

## Client routes (user listener)

All bodies and results are JSON unless noted. `<dir>` is a 32-character lowercase hex id.

| Method & path | Body | Result (core command) |
|---|---|---|
| `GET /v1/health` | — | `{"ok":true}` |
| `GET /v1/dirs` | — | `{"dirs":[{"id","name","replicas","generation","state","latest_unknown"}]}` (from `status`; dirs in the bin are never listed). A shared directory appears once, with `"mode":"shared"` (see [Shared directories](#shared-directories-pools)) |
| `POST /v1/dirs` | `{"name","replicas"}` | `201` (`mkdir NAME R`) |
| `POST /v1/dirs` | `{"name","mode":"shared","stores"?}` | `201`: creates a shared directory (see [Shared directories](#shared-directories-pools)) |
| `PATCH /v1/dirs/<dir>` | `{"name"}` | `200` (`dir-rename DIR NAME`). A shared directory: see [The shared directory as a whole](#the-shared-directory-as-a-whole) |
| `DELETE /v1/dirs/<dir>` | — | `200` (`dir-delete DIR`). A shared directory: scheduled delete, see [The shared directory as a whole](#the-shared-directory-as-a-whole) |
| `GET /v1/dirs/<dir>/browse?path=P` | — | `{"dir","path","entries":[{"name","path","kind":"file"\|"folder","size"?}]}` (`browse DIR [PATH]`; leave `path` out or empty for the root) |
| `GET /v1/dirs/<dir>/capacity` | — | Six integer counters (see below) |
| `POST /v1/dirs/<dir>/folders` | `{"path"}` | `201` (`folder-create DIR PATH`) |
| `PATCH /v1/dirs/<dir>/folders` | `{"path","new_path"}` | `200` (`folder-rename DIR PATH NEWPATH`) |
| `DELETE /v1/dirs/<dir>/folders` | `{"path"}` (JSON body) | `200` (`folder-delete DIR PATH`, recursive) |
| `POST /v1/dirs/<dir>/rmdir` | `{"path"}` | `200` (`rmdir DIR PATH`, empty only) |
| `POST /v1/dirs/<dir>/move` | `{"path","new_path"}` | `200` (`move DIR PATH NEWPATH`) |
| `POST /v1/dirs/<dir>/transfer` | `{"path","to_dir","new_path"?,"copy"?,"overwrite"?}` | `200`: move or copy to another directory (see [Moving and copying between directories](#moving-and-copying-between-directories-server-side-promote)) |
| `GET /v1/dirs/<dir>/files` | — | `{"files":[…]}` (`list DIR`) |
| `PUT /v1/dirs/<dir>/files/<path>` | raw bytes; `Content-Length` required; optional `If-None-Match: *`, `Idempotency-Key`, `X-Content-SHA256`, `Expect: 100-continue` | `201`, or `200` with `"replayed":true` (`put` / `put-if-absent`) |
| `PATCH /v1/dirs/<dir>/files/<path>` | raw bytes with `X-OKDisk-Offset`, or empty body with `X-OKDisk-Size` | `200` (`write-at` / `resize`) |
| `GET /v1/dirs/<dir>/files/<path>` | no body; optional `Range` and `If-Range` headers | verified bytes: full `200` or single-range `206` (`get`) |
| `DELETE /v1/dirs/<dir>/files/<path>` | — | `200` (`delete`) |

- **Paths:** segments are separated by `/`. A path is at most 1024 bytes and a segment at most 255
  bytes. Empty, `.` and `..` segments, backslashes, control characters and a leading `-` are
  refused (`400 invalid_path`). In URL paths, percent-encode each segment. In JSON bodies and the
  `browse` query, one leading or trailing `/` is tolerated. Dir names are at most 255 bytes,
  contain no `/` and do not start with `-`.
- **Methods:** a known path called with the wrong method gets `405 method_not_allowed` with an
  `Allow` header.
- **Bodies:** `DELETE …/folders` is the only DELETE that takes a body. A body on any other
  DELETE, or on a GET, gets `400 unexpected_body`. JSON bodies need
  `Content-Type: application/json` (`415` otherwise). Chunked bodies get `411`.
- **Browser guards:** a request with an `Origin` header, or with a `Sec-Fetch-Site` other than
  `none`/`same-origin`, is refused (`403`). CORS preflights get `405`, and no
  `Access-Control-Allow-*` header is ever sent. On a loopback listener the `Host` must be loopback,
  and `allowed_hosts` restricts `Host` on any address (`421 bad_host`).
- **No bin:** the user listener has no bin or restore route, and no `/admin/…` or `/api/…` route.
  `GET /v1/dirs` lists only live dirs. Browse returns only `file`/`folder` entries, and only the
  fields above plus `sha256`, `generation` and `modified`.
- **Uploads and downloads:** a body over `max_upload_bytes` gets `413` before any of it is read.
  Before the body is read (and before `100 Continue`), the service checks the transfer and
  temp-space budget and runs core `preflight DIR`. The body is streamed to a private temp file and
  hashed as it arrives. Downloads are staged under a kernel file-size limit (`prlimit --fsize` on
  Linux, a Python stdlib `RLIMIT_FSIZE` launcher on macOS). A missing limiter, or failure to set
  the limit in the macOS launcher, gives `503 staging_unenforceable`; exceeding the staging cap
  gives `507 staging_limit`. Staged bytes are re-hashed against the core's digest and length for that download (whole or slice) before any are sent;
  a mismatch gets `500 verification_failed`.

### Directory capacity

`GET /v1/dirs/<dir>/capacity` takes no query parameters. The `200` body contains exactly
`total_bytes`, `free_bytes`, `available_bytes`, `total_files`, `free_files`, and `available_files`.
All are nonnegative integers, at most `2^63 - 1`; no paths, store IDs, or topology are returned.
The response is not cacheable. The `/admin/files` mirror uses the ordinary admin header.

- Totals and free counters are logical replica ceilings, not sums or a per-directory quota.
  The core groups required replicas on the same mounted filesystem and divides each group's
  counters by its number of copies, then takes the minimum across groups. File counters are
  further discounted for the object, its possible hash-bucket directory, and transaction records.
- Available counters use unprivileged filesystem space and account for service disk reserve,
  ongoing transfer reservations, the remaining staging budget and slots, and PATCH scratch
  headroom. If staging shares the replica filesystem, the upload and replicas draw from the
  same pool. The estimate is zero for new writes when allocation is blocked (e.g. read-only
  target or exhausted headroom); unverified or missing required replicas invalidate the estimate.
- This is a snapshot, not an allocation guarantee, an upload size limit, or a substitute for
  checking write errors. It does not probe writes, predict future I/O failures, or account for
  quotas and shared backing pools not reflected in the per-filesystem counters. Probing never
  creates a lock, recovers a journal, or updates the catalog, proof cache, or stores.
- A proven unknown or binned directory returns `404 dir_not_found`. An older core without the
  command returns `501 not_supported`. Request errors never include underlying storage paths.
- A shared directory answers with the same six counters summed over its members, plus five
  fields of its own: see "Capacity" under [Shared directories](#shared-directories-pools).

## Shared directories (pools)

A **shared directory** keeps one copy of each file and spreads its files over several stores
(design: `linux/SHARED-MODE-PLAN.md`). Internally it is a set of ordinary `R=1` core directories,
one per store ("members"), named `.okdisk-pool/<pool id>/<seq>/<name>`. The daemon keeps the list
in `<service-dir>/pools.json` and presents the members as one directory. Its id has the shape of a
directory id (32 lowercase hex), so it is used in the same routes.

**What works.** Creating a shared directory, listing, browsing and downloading; upload (with every
option of the plain upload), overwrite, delete of a file, rename or move of a file, folder
creation, attribute changes, folder delete, `rmdir`, and folder rename or move, on the user API,
the admin mirror and the WebDAV share (which also has `COPY` of files); and the shared directory
as a whole: rename, scheduled delete, restore, permanent delete, adding a store, capacity, the bin,
and recovery of the registry; taking a disk out of it (forgetting a lost disk, draining a disk;
admin only: the admin API and the admin site); moving and copying files and folders to and from other top-level directories on
the server (see "Moving and copying between directories"); and the `X-OkDisk-Group` upload
header. Operations that take a commit on more than one store run through a journal (see "Folder
operations and the journal" and "The shared directory as a whole"). Writing to a member directory
with `okdiskctl` by hand bypasses the rules below and is unsupported.

**Limits to know.** There is one copy of each file: a disk that dies takes its files with it, and
a damaged file is detected on read but cannot be repaired. Folder operations that span disks are
one commit per disk, not atomic: another client can briefly see one half applied (see "Folder
operations and the journal"). Files on a disk that is away are listed, not hidden, because a
mirror-style sync tool would take a hidden file for a deleted one. Every listing proves the
catalog of each member (one read proof per member), and every upload adds one placement probe
of all members: cheap while the proofs are cached, but a cold proof digests every index row of
the member, so the cost grows with the number of files on each disk, as every lookup in a plain
directory does (measured: about 15 ms per probe for two members of 10,000 files, see
`linux/SHARED-MODE-PLAN.md` §7). Over WebDAV, `COPY` of a collection inside a shared directory is
refused (`405`).

### Create

`POST /v1/dirs` (user API and `/admin/files` mirror, `201`) and `POST /api/dirs` (admin, `200`)
take `{"name": NAME, "mode": "shared", "stores": [STORE_ID, …]}`.

- `stores` is optional; without it every online store gets a member. `replicas` may be left out
  or be `1`. `"mode": "replicated"` (or no `mode`) creates a plain directory as before; `stores`
  is refused without `"mode": "shared"`.
- At least 2 online stores, otherwise `503 insufficient_stores`. Stores on one filesystem are
  allowed: a chosen store that shares its filesystem with another store (`insights` `fs_dev`,
  `shares_filesystem`) adds a `stores_share_filesystem` warning. Fewer than 2 requested ids, a repeated or malformed id:
  `400 invalid_argument`; an unregistered id: `404 not_found`; an offline one:
  `503 replica_unavailable`.
- The name is at most 180 bytes, without `/`, `\` or control characters, and must not be used by
  another shared directory or a plain directory (`409 exists`). Both kinds share one namespace:
  creating or renaming a plain directory to the name of a shared directory is `409 exists` too.
- One member is created per store with `mkdir <member name> 1 <store>`. If a later one fails, the
  members already created are removed again (`dir-delete`, then `trash-purge`) and the error of
  the failed `mkdir` is returned with `"rolled_back": true` and `"failed_member": {"seq","store"}`.
  Members that could not be removed are listed in `"leftover_members"` (`rolled_back` is then
  `false`); they stay hidden and are never served. `pools.json` is written only after every member
  exists.
- Result: `{"id","name","mode":"shared","replicas":1,"members":N,"state":"ok","stores":[…],
  "layout":[{"seq","store"}],"settings":{"group_depth","reserve_bytes"},"warnings":[{"code","message"}]}`.
  `warnings` always contains `no_redundancy`.

Directory names starting with `.okdisk-pool/` are reserved: `POST /v1/dirs`, `PATCH /v1/dirs/<dir>`
and `POST /api/dirs` answer `400 invalid_argument` for them.

### Listing directories

Member directories are never listed. A shared directory appears once:

- `GET /v1/dirs` (user API and admin mirror): `{"id","name","mode":"shared","replicas":1,
  "members":N,"state":"ok"|"degraded","latest_unknown"}`. `state` is `degraded` when a member is
  unavailable (its store is offline, the member is not healthy in `status`, or it is still in the
  bin after a restore of the shared directory); `latest_unknown` is then `true`. `members` counts
  every member. Only **live** shared directories are listed: one that is deleted, being deleted
  permanently or under review is not (the admin sees those with `GET /api/pools`). Plain
  directories are listed exactly as before and carry no `mode`.
- `GET /api/status`: `core.dirs` holds plain directories and one entry per shared directory (the
  fields above plus `stores`, `stores_online` and `writable`, which is `true` when every member is
  writable; with a member away the others still take new files). Member directories are
  moved out of `dirs`, `trashed_dirs` and `purged_dirs` into `core.pool_members`: the core's own
  object plus `pool`, `pool_name`, `seq`, `where` (`live`, `bin` or `purged`) and, for a directory
  with the reserved name that no registry entry claims, `"unregistered": true`. Maintenance
  (`/api/repair`, `/api/rebalance`) keeps working on member ids. `service.pool_registry` is
  `{"path","loaded"}` plus `"error"` and `"corrupt"` when the file could not be used,
  `"rebuild_pending": true` while a lost registry waits for a readable catalog, and
  `"rebuilt": {"at","pools","needs_review","notes":[…]}` after one was rebuilt (see "Registry file
  and recovery"); `service.pool_journal` describes the journal the same way (see "Journal file
  and admin view"). `core.dirs` is the list the access-rule editor of the share offers: a shared
  directory is in it once, by its id, and a member never is.
- `GET /api/insights`: a shared directory is one entry of `core.dirs`, the sum of its members
  (`size_bytes`, `replicated_bytes`, `file_count`, trash counters, `stores`, `stores_online`,
  merged `top_entries` and `largest_files`, plus `mode`, `members` and `state`). In
  `core.stores[].dirs` the member a store holds is shown as the shared directory, and
  `core.largest_files` names the shared directory. `summary.dir_count` counts it once.
- If a plain directory with the same name turns up later (created with `okdiskctl` by hand), the
  shared directory is listed and served as `<name>~<first 8 characters of its id>` and a warning is
  logged.

### Read routes

| Route | Result |
|---|---|
| `GET /v1/dirs/<pool>/browse?path=P` | `{"dir","path","mode":"shared","degraded","unavailable_members":[{"seq","store"}],"entries":[…]}`: the union of all members, folders merged. Each entry has `name`, `path`, `kind`, `"available"` and, as for a plain directory, `size`, `sha256`, `generation`, `attrs`. A folder's `generation` and `attrs` are those of the lowest-`seq` member that holds it explicitly. |
| `GET /v1/dirs/<pool>/files` | `{"id","name","mode":"shared","replicas":1,"degraded","unavailable_members","files":[{"path","size","sha256","generation","available"}]}` (`list` of every member) |
| `GET /v1/dirs/<pool>/files/<path>` | The download of a plain directory (`Range`, `If-Range`, the same headers), served from the member that holds the file |
| `GET /v1/dirs/<pool>/capacity` | The six counters of a plain directory, summed over the members, plus `mode`, `largest_file_bytes`, `members`, `members_available`, `reserve_bytes` (see "Capacity") |

- A file on a member whose store is offline is **listed** from the catalog index (name, size,
  mtime) with `"available": false`; `degraded` is then `true` and `unavailable_members` names the
  member and its store. Reading such a file answers `503 replica_unavailable` with
  `Retry-After: 30`. Bytes are never served from a member that cannot be proven: a download also
  refuses a result the core read from an index it could not prove current (a plain directory
  serves such a read with `X-OKDisk-Degraded: 1`; a shared directory answers `503`). A folder is
  `"available": false` when every member holding part of it is unavailable.
- `browse` of a file is `400 invalid_argument`, of a missing folder `404 not_found`; a download of
  a folder or of a missing path is `404 not_found`, like the core's `get`.
- If the same path exists on two members (possible only through `okdiskctl` by hand), the member
  with the lowest `seq` is listed and read.
- A member that fails its proof hard (`conflict`, `corrupt`) or is missing from the catalog makes
  every route of that shared directory answer `500 member_error`: nothing is decided on rows that
  cannot be trusted.

### Writes

Every write does two things: it asks all members about the path in one read-only probe, and then
runs the ordinary operation of a plain directory on **one** member directory. Upload options,
verification, results and the core's error codes are therefore those of a plain directory. A path
is live on at most one member, and is never a file on one member and a folder on another.

**Which member.**

1. The path is a live file on a member: that member. It is overwritten or changed in place and
   never written anywhere else.
2. Otherwise, for a new file, among the members whose store is online and writable and has room
   (`available_bytes − reserve_bytes ≥ size`; `available_bytes` is the store's value in `insights`,
   `reserve_bytes` the pool setting, 1 GiB by default): the member holding a file with the same
   **stem** in the same folder (the name up to its first `.`: `IMG_1.CR3`, `IMG_1.xmp` and
   `IMG_1.CR3.xmp` belong together); else one of the members with the **most room**. Members
   within 10% of the most available bytes count as having the same room; among them a hash of the
   file's folder and stem picks one, so new files spread about evenly over disks with similar free
   space, and the files of one stem pick the same disk even when they are uploaded at the same
   time. The files of one folder are therefore spread over the members; the member's copy of the
   folder is created when the file needs it. Only with the pool setting `group_depth` N above 0
   (or the `X-OkDisk-Group` header, see "Placement group of an upload") is the **folder** used
   too, before the room: the member holding the most live files under the first N segments of the
   file's folder, else a member holding that folder explicitly.
3. A member that is preferred but has no room is passed over (the file "spills"); a member that is
   offline is skipped, so uploads of new paths continue while a store is away.
4. A new folder is an explicit folder on one member, chosen by rule 2 without the stem: one of
   the members with the most room (by a hash of the folder's path). The files uploaded into it
   are placed one by one like any other new file.
5. A renamed or moved file stays on its member. It is not migrated to match its new folder.

| Route | In a shared directory |
|---|---|
| `PUT …/files/<path>` | Placed as above, then `put`, `put-if-absent` or `create-with-attrs` on that member: `Idempotency-Key`, `If-None-Match: *`, `X-OKDisk-Attrs` and `X-Content-SHA256` work as in a plain directory, with the same `201`/`200 replayed` answers |
| `PATCH …/files/<path>` | `X-OKDisk-Offset`, `X-OKDisk-Offset-If-Generation` and `X-OKDisk-Size` change the file on the member that holds it; a missing file is `404 not_found`, a folder `409 is_directory` |
| `DELETE …/files/<path>` | `delete` on the member that holds the file: one bin item. A missing path or a folder is `404 not_found` |
| `POST …/move` | A file: one `move` inside the member that holds it, no copy. A file at the destination on the same member is replaced; one on another member is binned there first, through the journal. A folder: see "Folder operations and the journal" |
| `POST …/folders` | `folder-create` on the chosen member, `201`. `409 exists` if **any** member has a file or folder there, available or not |
| `PATCH …/folders`, `DELETE …/folders`, `POST …/rmdir` | Folder rename, folder delete and removal of an empty folder across the members: see "Folder operations and the journal" |
| `POST …/attrs` | A file: on the member that holds it. A folder: on the lowest-`seq` member that holds it explicitly (the row `browse` shows), else on the lowest-`seq` member holding part of it. A missing target or the wrong `kind` is `404 not_found` |

Status codes that come from the shared directory itself, before anything is written:

| Situation | User API and admin mirror | WebDAV |
|---|---|---|
| The path (or the destination of a move) is live on a member whose store is offline or not writable | `503 replica_unavailable`, `Retry-After: 30` | `503`, `Retry-After: 30` |
| No member is online and writable | `503 replica_unavailable`, `Retry-After: 30` | `503`, `Retry-After: 30` |
| Upload where a member has a folder at the path, or a file at a parent of the path | `409 conflict`; for an absent-only create `412 precondition_failed` and `409 not_directory`, as in a plain directory | `405` (`PUT` on a collection), `409` (a parent is a file) |
| No usable member has room for a new file, or the member holding the path has no room for the new version | `507 no_space` | `507` |
| New folder where any member has a file or folder | `409 exists` | `405` |
| New folder below a file | `409 conflict` | `409` |
| Move of a file onto a file that lives on **another** member | `200`, through the journal | `204` (`412` with `Overwrite: F`) |
| Move of a file onto a folder | `409 is_directory` | `204`: the folder goes into the bin first, through the journal (`412` with `Overwrite: F`) |
| Any write while an earlier folder rename or cross-member move is half applied (see below) | `503 replica_unavailable`, `Retry-After: 30` | `503`, `Retry-After: 30` |
| Any write while the move of one file by a drain was interrupted and cannot be settled yet (see "Draining a disk") | `503 replica_unavailable`, `Retry-After: 30` | `503`, `Retry-After: 30` |
| A member fails its proof hard, or is missing from the catalog | `500 member_error` | `500` |

- A path that exists on an offline member is refused whatever the upload option, and **nothing is
  created on another member**: the index rows of the offline member are what the conflict checks
  and the `503` are decided on. Uploads, moves and folder creations that do not touch such a path
  work as usual.
- Replacing a file on another member takes a commit on each of two disks: the destination goes
  into the bin of its member, then the source is moved on its own. The two commits run through the
  journal, in that order. If the member holding the destination is not available the move is
  refused with `503` and nothing changes.
- Results name the shared directory: `id` is its id, never a member's. `generation` values are
  those of the member that holds the path. Compare and guard them (`X-OKDisk-Offset-If-Generation`,
  `"generation"` in `…/attrs`) only for the same path; they come from `browse` of the shared
  directory.
- The core wants the parent folder of an absent-only create (`If-None-Match: *`, with or without
  `X-OKDisk-Attrs`) and of a move destination in the directory it commits to. In a shared directory
  the parent must exist in the pool, on any member (`404 not_found` otherwise, as in a plain
  directory). If it lives on other members only, the daemon first creates it on the chosen member
  as an explicit folder: one extra commit, and still one folder in every listing.
- The replay of an `Idempotency-Key` is answered by the member that holds the path, also when
  that member is full. After the file was deleted or moved away, a retry with the same key is a
  new upload: it is placed again and may land on a member that has never seen the key.
- An upload is placed twice: once before its body is read, without a lock, so that a `503`, `409`
  or `507` costs no upload and the right member is preflighted; and again once the body is staged,
  which is the decision that counts. `PATCH`, `…/attrs` with `size` and overwrites need room for
  the whole new version on the member holding the file (`507 no_space` otherwise). Deletes, moves,
  attribute changes and new folders need no room.
- **Serialisation.** The daemon holds one mutex per shared directory from the probe to the end of
  the commit it justifies. The user API, the admin mirror and the WebDAV share (inside its own
  write lock) take the same mutex, so two uploads of one new path arriving on different surfaces
  yield one file on one member. Bodies are received before the mutex is taken. While a commit to
  a shared directory runs, other writes to that shared directory wait, and so do the other writes
  of the WebDAV share.
- There is no copy route inside one directory on the files API, as for plain directories. The
  WebDAV share has `COPY`. Copying (and moving) to **another** directory is `POST …/transfer`.

### Folder operations and the journal

A folder has no single home in a shared directory. It can be explicit on several members, and it
can outlive its files on a member, so an operation on a folder is one commit **on every member that
holds part of it**, explicitly or implied. Such an operation is not atomic across stores (another
client can briefly see it half applied). It is made restartable by a journal,
`<service-dir>/pool-ops.json`:

1. The operation is decided from probes of all members, as every write is.
2. Its entry, with one step per member, is written to the journal (atomically, fsynced) **before**
   the first member commit, and updated after each one.
3. A step that cannot run (its store is away, the daemon died, the commit failed) stays pending and
   is replayed by the **reconciler**: when the daemon starts, before any listener serves a request;
   every 30 seconds (`OKDISK_POOL_RECONCILE_SECONDS`); and before any request that touches the
   shared directory is served. A step whose store is still away costs one probe and no command.
   Replays are idempotent: a step the core answers `not_found` to, on a member that no longer holds
   the source path, was already committed and is recorded as done (`already_applied`).

The journal only rolls forward. Once the entry is written the operation will be completed.

| Route | In a shared directory |
|---|---|
| `DELETE …/folders` `{"path"}` | `folder-delete` on every member that holds part of the folder: one bin item per member. `200`. The folder is gone on every surface from the moment the entry is written, **including the part on a member whose store is away**; that member's step stays pending behind a hide filter and runs when the store returns |
| `POST …/rmdir` `{"path"}` | Emptiness is checked across **all** members. Empty: `rmdir` on every member that holds the folder, `200`; a holder that is away stays pending like a delete |
| `PATCH …/folders` `{"path","new_path"}` | `folder-rename` on every member that holds part of the folder, `200`. Nothing may be at `new_path` on any member (never merged or overwritten). The explicit rows travel with each member's rename, so the folder keeps its attributes |
| `POST …/move` `{"path","new_path"}` of a folder | The same per-member `folder-rename`, with the rules of the core's `move`: the parent of `new_path` must exist in the shared directory, an **empty** folder at `new_path` is removed first (`rmdir` on every member that holds it), anything else there is refused. `200` with `"kind": "folder"` |

Results: `{"id": POOL, "mode": "shared", "path", ["new_path"], ["kind"], "trash_ids": […],
"pending_members": N, "operation": {…}}`. `trash_ids` are the bin items created so far (one per
member for a folder delete). `operation` is the journal entry: `{"id", "kind": "folder_delete" |
"folder_rmdir" | "folder_rename" | "move_overwrite", "state": "done" | "pending" | "waiting" |
"stuck", "pending": N, "members": [{"seq", "action", "state": "done" | "pending", "trash_id"?,
"waiting_for"?}]}`. Members are named by `seq`, never by their directory id. There is no single
`generation` or `txid`: every member has its own.

| Situation | User API and admin mirror | WebDAV |
|---|---|---|
| Folder delete, a member holding part of it is away | `200`, `pending_members` ≥ 1, `operation.state` `waiting` | `204` |
| Folder delete of a missing path / of a file | `404 not_found` / `400 invalid_argument` | `404` / (a file is deleted as a file) |
| `rmdir`: a child exists on an available member | `409 not_empty` | — |
| `rmdir`: the only children are on a member that is away | `503 replica_unavailable`, `Retry-After: 30`; nothing is removed | — |
| `rmdir` of a missing path / of a file | `404 not_found` / `409 not_directory` | — |
| Folder rename or move, **a member holding part of the folder is not available** | `503 replica_unavailable`, `Retry-After: 30`; nothing is changed | `503`, `Retry-After: 30` |
| Folder rename or move, a member involved still has a pending journal step | `503 replica_unavailable`, `Retry-After: 30` | `503`, `Retry-After: 30` |
| Folder rename (`PATCH …/folders`): something exists at `new_path` on any member, available or not | `409 conflict` | — |
| Folder move (`POST …/move`): a file at `new_path` / a folder with children / no parent folder | `409 not_directory` / `409 not_empty` / `404 not_found` | — |
| `MOVE` of a collection: something exists at the destination | — | `Overwrite: F`: `412`. Otherwise it goes into the bin of the members holding it first, then `204`; `503` if one of them is away |
| `MOVE` of a collection: the destination has no parent collection | — | `409` |
| Rename or move below a file of any member | `409 conflict` | `409` |
| Rename or move of a missing folder / of a file with `PATCH …/folders` / into itself or to the same path | `404 not_found` / `400 invalid_argument` / `400 invalid_argument` | `404` / — / `403` |
| The entry was written but a member did not take its commit in this request | `503 replica_unavailable` or `500 member_error`, with `"operation"` in the body | `503` or `500` |

- **Why a rename is refused and a delete is not.** A delete can be completed later without harm:
  what the absent member holds is hidden meanwhile. A rename cannot: new files could be written
  under the new name while a store still holds the old one. It is therefore only started when every
  member holding part of the folder (and of what a `MOVE` replaces) can take its commit.
- **Hide filters.** A pending delete or `rmdir` step carries a hide filter: its member and the
  path. While the step is pending, nothing of that member at or below the path is served on any
  surface: not in `browse`, `…/files`, `PROPFIND`, not by a download (`404`), and not in the facts
  placement and conflict checks decide on. The name can therefore be used again at once: new files
  land on the other members, and the member with the pending step takes no new file below that
  path until its step has run (the replay would remove it again). A parent of a hidden folder
  stays a folder, as it does in the core after a folder delete.
- **Half-applied renames block writes.** The steps of a folder rename and of a cross-member move
  run in order and carry no hide filter. If one does not complete (the daemon died between two
  member commits, a store went away at that moment), the shared directory is half renamed in plain
  sight. Until the reconciler has finished the entry, every write to that shared directory answers
  `503 replica_unavailable` with `Retry-After: 30`; reads go on. Each write first tries to finish
  the entry itself, so in the usual case (the daemon was restarted, the stores are there) the
  first request after the restart already finds it done.
- A folder delete is accepted (`200`/`204`) as soon as its entry is durable, also when a member's
  `folder-delete` fails for another reason than an absent store. The folder is hidden, the entry is
  `stuck`, the step is retried on the timer, and the admin sees it (below).
- Two requests for the same folder never interleave: journalled operations hold the mutex of the
  shared directory like every other write.

### Journal file and admin view

`<service-dir>/pool-ops.json` holds every entry that still has pending steps and the last 100
finished ones:

```json
{"version": 1, "ops": [{
  "id": "<32 hex>", "kind": "folder_delete", "pool": "<pool id>", "args": {"path": "shoot-a"},
  "created": 1765324800, "finished": 0, "ordered": false,
  "steps": [
    {"dir_id": "<member>", "action": "folder_delete", "args": {"path": "shoot-a"}, "hide": "shoot-a",
     "state": "done", "trash_id": "<32 hex>", "result": "applied", "attempts": 1},
    {"dir_id": "<member>", "action": "folder_delete", "args": {"path": "shoot-a"}, "hide": "shoot-a",
     "state": "pending", "error_code": "unavailable", "error": "the member's store is not available"}]
}]}
```

- Replay is driven by the steps (`action`, `args`, `ordered`), not by `kind`. Actions on a path:
  `folder_delete`, `rmdir`, `folder_rename`, `file_delete`, `file_move`. Actions on a member
  directory as a whole (kinds `pool_delete`, `pool_restore`, `pool_purge`, `pool_rename`):
  `dir_delete` (with `"hide": ""`, the whole member), `trash_restore` and `trash_purge` (`args`:
  `{"trash_id"}`), `dir_rename` (`args`: `{"name"}`; the replay renames to the name the registry
  holds at that moment). These never hold up other writes, are run only while the registry asks
  for them, and read a `not_found` answer with `status`: a member that is already where the step
  wants it is recorded as `already_applied`. An entry with an action this build does not know is
  kept as it is and reported as stuck.
- A step can be closed without running: `"state": "done", "result": "cancelled"` (a restore
  cancelled a pending delete, a later rename replaced an earlier one, a bin restore brought a
  folder back) or `"result": "member_gone"` (the shared directory was deleted permanently). The
  file format is the same.
- `error_code` of a pending step: `unavailable` (the store is away) and `pool_state` (the member
  is in the bin, or the shared directory is not in the state the step belongs to) mean the entry
  is `waiting`; anything else (`error`, `member_missing`, `unsupported`, …) means `stuck`.
- The file is loaded when `okdiskd` starts. A file that exists but cannot be used (unreadable JSON,
  unknown keys, an unsupported version, invalid content) is **never overwritten**. Without it nobody
  knows what a pending delete hides, so no shared directory is served: the daemon logs the reason,
  reports it in `service.pool_journal`, answers `500 pool_journal_unavailable` to a create request
  and to `pool check`, and keeps member directories hidden. Repair or remove the file by hand and
  restart.
- `GET /api/status` → `service.pool_journal`: `{"path", "loaded", "reconcile_interval_seconds",
  "pending", "waiting", "stuck", "last_reconcile"?}`, or `"error"` and `"corrupt"` when it could
  not be loaded.
- `GET /api/pools/ops` (admin): `{"journal": {…as above…}, "ops": [{"id", "kind", "state", "pending",
  "pool", "pool_name", "args", "created", "finished"?, "ordered", "members": [{"seq", "dir", "action",
  "args", "state", "hide"?, "trash_id"?, "result"?, "attempts", "waiting_for"?, "error"?,
  "updated"?}]}]}`, newest first. `state` is `done`; `pending` (not tried yet); `waiting` (a step
  waits for a store that is away: nothing to do but bring the store back); or `stuck` (a step failed
  for another reason, or cannot be replayed: it is retried, but look at `error`). The Logs page of
  the admin site lists these entries; finished and failed entries are also written to the daemon's
  log.

### `pool check`

`GET /api/pools/check` (admin, read-only) looks for what breaks the rules above. It reads `status`,
the journal, and one listing of all members per folder of every live shared directory; it changes
and repairs nothing. The Maintenance page has a button for it.

Result: `{"ok", "pools", "folders", "truncated", "findings": [{"kind", "pool", "pool_name", "path"?,
"members"?: [seq…], "files"?, "folders"?, "dir"?, "dir_name"?, "op"?, "detail"}], "pending_ops",
"waiting_ops", "stuck_ops", "checked_at", "seconds"}`.

| `kind` | Meaning |
|---|---|
| `duplicate_file` | One path is a live file on more than one member (`members`). Reads use the lowest `seq`; nothing is deleted automatically |
| `file_folder_clash` | One path is a file on some members (`files`) and a folder, explicit or implied, on others (`folders`) |
| `member_missing` | A member of the registry is not a live directory of the catalog (`detail` says whether it is in the bin) |
| `unregistered_member` | A catalog directory, live or in the bin, has the reserved name but is in no shared directory of the registry (for example a leftover of a failed creation) |
| `stuck_operation` | A journal entry in state `stuck` (`op`, `detail` with the step and its error) |
| `member_unreadable` | A member failed its proof, so its part of the tree was not compared |
| `pool_needs_review` | A shared directory in state `needs_review`: restore all of it or delete all of it |
| `member_state_mismatch` | A member is not where the state of its shared directory wants it and no journal step is on its way: a live member of a deleted shared directory, a member purged under a deleted one, a member the registry holds as binned although it is live |
| `member_unhealthy` | A member of a live shared directory is a live directory but not `ok` (for example `partial` after a rebuild that did not see all of its history) |
| `member_name_stale` | The name of a member directory does not carry the shared directory's id, `seq` and current name, and no rename step is pending for it (`dir_name`). Serving does not use the name; a registry rebuild would |
| `name_clash` | A live shared directory has the name of a plain directory (it is served under its fallback name) |
| `members_share_store` | Two members of one shared directory are on the same store (`rebalance` by hand can do that) |

`member_missing` now covers a live shared directory only; a member in the bin whose restore is
pending in the journal is not a finding. `ok` is `true` when there are no findings and the walk
was complete. Entries that only wait for a store (or for a restore) are counted in `waiting_ops`
and are not findings. What a pending delete hides is not
compared. The walk costs one listing of all members per folder and stops after 50,000 folders
(`truncated`). While the registry or the journal cannot be loaded the answer is
`500 pool_registry_unavailable` / `500 pool_journal_unavailable`.

### The shared directory as a whole

The registry (`<service-dir>/pools.json`) is the single source of truth. Every shared directory
has a **state** that says where its member directories belong:

| State | Members | Served |
|---|---|---|
| `live` | live directories | yes |
| `deleted` | in the bin (`dir-delete`) | no, on no surface |
| `purging` | being purged (`trash-purge`); then the registry entry is removed | no |
| `needs_review` | some live, some in the bin (only after a registry rebuild, below) | no; the admin decides |

An operation is **one atomic write of the registry** (the state, or the name) followed by one
commit per member directory. Those commits run through the journal of "Folder operations and the
journal": the daemon compares every member with the catalog (`status`) and writes and runs the
steps that are still owed (`dir_delete`, `trash_restore`, `trash_purge`, `dir_rename`). A member
whose store is away keeps its step pending; the reconciler runs it when the store returns (at
start before any listener serves, every 30 seconds, and before a request that touches the shared
directory). Because the steps are derived from the registry and the catalog, a daemon that dies
between the registry write and the journal write loses nothing. A step is only run while the
registry still asks for it: a `dir_delete` of a shared directory that was restored meanwhile is
cancelled, never run. All of this happens under the mutex of the shared directory, the one every
write takes.

| Route | Where | Body | Result |
|---|---|---|---|
| `PATCH /v1/dirs/<pool>` | user API, admin mirror | `{"name"}` | Rename, `200` |
| `POST /api/pools/<pool>/rename` | admin | `{"name"}` | Rename, `200` |
| `DELETE /v1/dirs/<pool>` | user API, admin mirror | — | Scheduled delete, `200` |
| `POST /api/pools/<pool>/delete` | admin | — | Scheduled delete, `200`; also "delete all" of a shared directory under review |
| `POST /api/pools/<pool>/restore` | admin | `{"name"?}` | Restore, `200`; also "restore all" of a shared directory under review |
| `POST /api/pools/<pool>/purge` | admin | `{"confirm": true}` | Permanent delete, `200` |
| `POST /api/pools/<pool>/members` | admin | `{"store": STORE_ID}` | Add a store, `200` |
| `GET /api/pools` | admin | — | Every shared directory of the registry, in any state |
| `GET /api/pools/<pool>` | admin | — | One shared directory with its members, capacity and journal entries |

As for plain directories, the user listener can rename and delete; restoring and deleting
permanently are for the admin (the user listener has no bin). The bin routes
(`POST /admin/bin/restore`, `/admin/bin/purge` with the id of the shared directory) do the same as
`…/restore` and `…/purge`; see [Bin](#bin-admin-only).

Result of every operation: `{"ok": true, "id": POOL, "mode": "shared", "name", "state": "live" |
"deleted" | "purging" | "purged", "members": N, "deleted_at"?, "pending_members": N,
"operations": [{…journal entry…}], "warnings"?, "deferred"?}`. `pending_members` counts the member
commits that have not run yet. `operations` are the journal entries the request wrote (the shape of
`operation` in "Folder operations and the journal": members by `seq`; the admin routes add the
member directory ids, `args`, `result` and so on as in `GET /api/pools/ops`). `"deferred"` is set
when the registry was changed but the members could not be worked on now (the catalog could not be
read, or the journal not written): the change stands and the reconciler completes it.

**Rename.** The rename is the registry write: from then on every surface serves the shared
directory under the new name and no longer under the old one, with the same id. `old_name` is in
the result. Each member directory is then renamed (`dir-rename`) to carry the new name, best
effort; a member that is away stays pending, and nothing waits for it (member names are never used
for serving; the registry rebuild reads them). A second rename closes what the first one still
owed.

| Situation | Answer |
|---|---|
| The name is used by another live shared directory or by a plain directory | `409 exists`, nothing changed |
| The name is empty, longer than 180 bytes, contains `/`, `\` or control characters, or starts with `.okdisk-pool/` | `400 invalid_argument` |
| The same name | `200`, nothing changed, `operations` empty |
| A member is away | `200`, `pending_members` ≥ 1 |
| An earlier folder rename is half applied, or a member is still in the bin (below) | `503 replica_unavailable`, `Retry-After: 30` |
| The id is not a live shared directory (a member id, a deleted shared directory) | `404 not_found` |

**Scheduled delete.** The registry write makes the shared directory `deleted`. From that write on
**no surface serves it**: it is not listed, its id answers `404 not_found` on every files route,
its name is not a collection of the share, and that includes the part on a store that is away.
Every member that is there goes into the bin of the core (`dir-delete`, one bin item per member;
`trash_ids` in the result) and its bin item id is recorded in the registry. A member whose store is
away keeps a pending step and is deleted by the reconciler when the store returns, before anything
of that store is served. **The name is free at once**, for a plain directory and for a new shared
directory, also while the delete is pending. A delete does not wait for an earlier half-applied
operation; what is pending for the members stays in the journal and runs if the shared directory
is restored.

| Situation | Answer |
|---|---|
| Every member is there | `200`, `state: "deleted"`, `pending_members: 0` |
| A member is away | `200`, `state: "deleted"`, `pending_members` ≥ 1; the shared directory is gone everywhere all the same |
| Already deleted (admin route) | `200`; the pending steps are carried on |
| Already deleted (`DELETE /v1/dirs/<pool>`) | `404 not_found` |
| Being deleted permanently | `409 conflict` |

**Restore.** The registry write makes it `live` again. Pending delete steps are **cancelled**: those
members were never binned and simply stay as they are. Every binned member is restored
(`trash-restore`). A member that cannot be restored now (its store is away) keeps a pending step,
and until it is back the shared directory is served **degraded and read-only**: reads and listings
come from the members that are there (what the member in the bin holds is not visible), and every
write answers `503 replica_unavailable` with `Retry-After: 30`, because a new file could take a
path that is live on the member in the bin. `GET /v1/dirs` shows `state: "degraded"`.

A restore never takes a name that is in use, the rule of the core's `trash-restore` of a directory
("never overwrites"). If a live shared directory or a plain directory has the name meanwhile, the
answer is `409 conflict` with `"suggested_name": "<name>~<first 8 characters of the id>"` and
nothing changes; send `{"name": NEW}` to restore it under another name (`old_name` is then in the
result, and the members are renamed to carry the new name).

| Situation | Answer |
|---|---|
| Every binned member is there | `200`, `state: "live"`, `pending_members: 0` |
| A binned member's store is away | `200`, `state: "live"`, `pending_members` ≥ 1; served degraded and read-only |
| The name is in use | `409 conflict`, `suggested_name` |
| `name` is invalid | `400 invalid_argument` |
| The shared directory is live, or being deleted permanently | `409 conflict` |
| Unknown id | `404 not_found` |

**Permanent delete.** Only a deleted shared directory can be deleted permanently (`409 conflict`
otherwise; `400 confirmation_required` without `"confirm": true`). The registry write makes it
`purging`; every member's bin item is purged (`trash-purge`; a member that never reached the bin is
deleted first); when no member is left the registry entry is removed and the answer is `state:
"purged"`, `"removed": true`. A member the core cannot purge now keeps a pending step, the state
stays `purging` and the entry is removed when the reconciler has finished. Space returns only
after `cleanup`, as for any purged directory. The core purges a directory whose store is **missing
from disk** in the catalog only (see [Bin](#bin-admin-only)); that holds for a member too.

**Add a store.** `POST /api/pools/<pool>/members {"store": STORE_ID}` creates one more member
directory on that store (`mkdir <member name> 1 <store>`) and adds it to the registry. No data
moves; the new member takes new files by placement (it usually has the most room). Result fields:
`"member": {"seq", "store", "dir"}`, `"members": N`, `"warnings"`.

| Situation | Answer |
|---|---|
| `store` missing or malformed | `400 invalid_argument` |
| The store is not registered / is offline | `404 not_found` / `503 replica_unavailable` |
| The shared directory already has a member on that store | `400 invalid_argument` |
| The store is on the filesystem of a store that already holds a member | Added, with a `stores_share_filesystem` warning |
| Not a live shared directory | `404 not_found` |

The member's `seq` is reserved in the registry before its directory is created. A daemon that dies
in between leaves a member directory no registry entry claims (hidden, reported by `pool check`
as `unregistered_member`) and a `seq` that is not used again.

**Admin views.** `GET /api/pools`: `{"registry": {…service.pool_registry…}, "journal":
{…service.pool_journal…}, "pools": [{"id", "name", "mode": "shared", "replicas": 1, "state":
"live" | "deleted" | "purging" | "needs_review", "created", "deleted_at"?, "settings":
{"group_depth", "reserve_bytes"}, "members": N, "members_live", "members_in_bin",
"members_missing", "health"?: "ok" | "degraded", "served_name"?, "pending_operations",
"waiting_operations", "stuck_operations", "actions": [...]}]}`, ordered by name. `health` and
`served_name` are those of a live shared directory (`served_name` is `null` when its name and its
fallback name are both taken). `actions` are the operations its state allows: `["rename",
"delete", "add_member"]` (live), `["restore", "purge"]` (deleted), `["restore", "delete"]`
(needs_review), `[]` (purging). If `status` cannot be read, `core_error` is set and the
`members_*` and `health` fields are missing.

`GET /api/pools/<pool>` is the same object plus:

- `"layout"`: one entry per member, by `seq`: `{"seq", "dir", "dir_name", "where": "live" | "bin" |
  "purged" | "absent", "health": "ok" | "degraded" | "unavailable" | "pending_delete" | "in_bin" |
  "pending_restore" | "missing", "pending_steps": ["dir_delete", …], "trash_id"?, "state",
  "writable", "latest_unknown", "store", "store_path", "store_online", "store_writable",
  "store_total_bytes", "store_available_bytes", "size_bytes", "file_count", "trash_bytes",
  "trash_file_count"}`. The store and usage fields are there for a member that is a live directory
  (`status` does not report the store of a directory in the bin); usage comes from `insights`.
- `"capacity"`: the object of `GET /v1/dirs/<pool>/capacity` for a live shared directory, or
  `null` when it cannot be read.
- `"operations"`: the journal entries of this shared directory, newest first: every pending one
  and the latest 20 finished ones (the shape of `GET /api/pools/ops`).
- `"problems"`: a list of sentences about members that are away, not healthy, missing, or still in
  the bin.

A member id, or an id that is no shared directory, answers `404 not_found` on every
`/api/pools/<id>…` route.

### Capacity

`GET /v1/dirs/<pool>/capacity` (user API and admin mirror): `{"total_bytes", "free_bytes",
"available_bytes", "total_files", "free_files", "available_files", "mode": "shared",
"largest_file_bytes", "members": N, "members_available": M, "reserve_bytes"}`.

- Every member directory is asked with the core's `capacity DIR …`, the command the route runs for
  a plain directory. `total_*`, `free_*` and `available_files` are the sums over the members that
  answered.
- `available_bytes` is what the shared directory can still take in all: on every member whose
  store is online and writable, the store's available bytes (the value placement decides on, the
  store's `available_bytes` in `insights`) minus the pool's `reserve_bytes`, summed. Placement stops
  at the reserve, so the reserve is not capacity.
- `largest_file_bytes` is the largest single file that still fits. A file lives on one store, so
  this is the room of the member with the most, and never more than the core's `available_bytes`
  for that member directory (the limit of one upload: staging budget, reserve and scratch space of
  the service). `available_bytes` is therefore not an upload size limit; `largest_file_bytes` is
  the estimate of one.
- A member whose store is away adds nothing (`members_available` counts the members that can take
  a file now). A member still in the bin counts in `members` only. With no store there at all:
  `503 capacity_unavailable` with `Retry-After: 30`. A query string is `400 invalid_argument`.
- Two members on one filesystem are counted twice.

### Taking a disk out of a shared directory

Two operations take a member, and with it a disk, out of a shared directory for good. Both are
**admin only** (like adding a store: the user API has neither), both are journal entries that a
restarted daemon carries on, and one runs at a time per shared directory (`409
operation_in_progress` otherwise). The one exception: a disk that is lost can be forgotten while
a drain is pending, because a disk that dies in the middle of a drain would otherwise hold the
drain, and with it the shared directory, up for good (see "Draining a disk").

| The disk is … | Operation | What happens to its files |
|---|---|---|
| gone for good | **forget** | They are lost. The list of them is written first |
| working, and should leave | **drain** | They are moved to the other members, one by one |

A working disk that is to be **replaced** by another store needs neither: `POST /api/rebalance
{"dir": MEMBER_DIR_ID, "old_store", "new_store"}` moves its member like any `R=1` directory (the
old store must be online), and the registry does not change, because a member's store is read
from `status`. The member ids are in `core.pool_members` of `GET /api/status`.

The registry has no state for a member that is gone: the member simply leaves `pools.json`, and
`members` counts what is left. A shared directory is created with at least two members but may
shrink below that: with one member it is served as before, on one disk; with none (the last
member was forgotten) it holds nothing and every files route answers `503` until a store is
added. `pool check` reports both as `members_below_minimum`. (A registry that is later rebuilt
from the catalog brings a shared directory with one member back as `needs_review`, see "Registry
file and recovery".)

### Forgetting a lost disk

`POST /api/pools/<pool>/forget {"member": SEQ, "confirm": true}` forgets the member with this
`seq`. It is for a member whose store is **missing from disk**: the store's `reason` in `status`
is `path_missing` or `marker_missing` (`layout[].store_reason` in `GET /api/pools/<pool>`, where
such a member has `"actions": ["forget"]`). The core cannot tell an unplugged disk from a dead
one; `confirm` is the statement that the disk will not come back.

The journal entry (`kind: "member_forget"`) has three steps, run in this order:

1. `lost_export`: the list of the member's files is written to
   `<service-dir>/pool-lost/` ([Lists of lost files](#lists-of-lost-files)). The catalog still
   has the member's index while its store is away; after the next step it does not.
2. `dir_forget`: the core drops the member directory (`dir-forget DIR`, `FORMAT.md` §4b), then
   the registry drops the member. The step looks for the list once more and refuses without it.
   Pending journal steps of other operations on that member are closed (`member_gone`).
3. `store_unregister`: the store is removed from the catalog (`unregister STORE_ID`) **when
   nothing else is on it**. It stays registered when another live directory is assigned to it,
   when it can be reached again, or when the catalog holds any directory in the bin (the core's
   `unregister` of a missing store permanently deletes the binned directories on it, and `status`
   does not say which those are; that decision is left to the admin, who removes the store with
   `POST /api/stores/remove` afterwards).

Result: `{"ok": true, "id", "name", "mode": "shared", "state", "members": N (left), "member":
{"seq", "dir"}, "lost_files": {…one entry of the list below…}, "store": {"id", "unregistered":
bool, "kept"?: "why it stays registered", "pending"?: true, "message"?}, "operation": {…the
journal entry…}, "warnings"?: [{"code": "members_below_minimum", …}]}`. `store.pending` means the
store could not be unregistered now (for example a pending core operation); the member is
forgotten all the same and the daemon retries. A shared directory that was being deleted
permanently and waited for exactly this member answers `"state": "purged", "removed": true`.

| Situation | Answer |
|---|---|
| `member` missing or not a positive integer | `400 invalid_argument` |
| No `"confirm": true` | `400 confirmation_required` |
| Not a shared directory / no member with that `seq` | `404 not_found` |
| The member's store is online | `409 store_reachable` (`store`, `store_path`). Drain it instead |
| The store is away but not missing from disk (`marker_invalid`, `store_id_mismatch`, …) | `409 store_not_missing` (`store`, `reason`): a damaged or swapped disk is not forgotten |
| The member directory is in the bin (its shared directory is deleted) | `409 member_in_bin`: delete the shared directory permanently; the core purges a binned directory on a missing store by itself |
| Another forget of this shared directory has not finished | `409 operation_in_progress` (`operation`, `kind`: the journal entry that runs; a pending drain does not refuse a forget) |
| The core refuses `dir-forget` (for example another store holds a retired copy of the directory) | `409 forget_refused` with the core's message |
| The list cannot be written, or the core fails for another reason | the error of that step (`500`, or `503` for an unavailable catalog) |

**A refusal changes nothing.** Whenever the member was not forgotten, the entry is closed
(`cancelled` steps), the list is removed again and the member stays what it was, its files listed
with `"available": false`.

**Restart.** A daemon that dies after any step replays the entry when it starts, before it
serves anything. The list is written under a temporary name and renamed when complete, and its
name is the entry's, so a replay rewrites the same file. Nothing is forgotten twice: a repeated
`dir-forget` answers `not_found` from the core's receipt, and the step then reads `status` to see
that the directory is gone (`result: "already_applied"`). If the disk is back when the daemon
restarts and the core now refuses, the forget is abandoned as above.

**The pool afterwards.** The paths of the lost member disappear from every listing; nothing
answers `503` for them any more, and a new file may be written at such a path. The other members
are untouched. A member that the catalog no longer knows at all (it vanished under the shared
directory, every route answers `500 member_error`) is forgotten the same way: only the registry
changes, and the list says `"index_available": false`.

**Never brought back.** The forgotten directory is in no shared directory and in no catalog. If
the disk is plugged in again (or its store registered again), the core's `check` reports the
directory under `unknown_dirs` with `"forgotten": true` and is not healthy; no surface serves it,
the daemon never adopts it, and `pool check` reports `forgotten_member_returned`. Remove
`dirs/<dir id>` from that store by hand, or unregister the store.

### Lists of lost files

- `GET /api/pools/lost-files`: `{"files": [{"name", "pool", "pool_name", "member", "dir",
  "store"?, "store_path"?, "created", "operation", "files", "bytes", "complete",
  "index_available", "size_bytes", "format": "okdisk-lost-files-v1", "download"}]}`, newest
  first. `GET /api/pools/<pool>/lost-files` is the same for one shared directory (it also answers
  for a shared directory that is gone), and `GET /api/pools/<pool>` carries it as `lost_files`.
- `GET /api/pools/lost-files/<name>` downloads one list (`Content-Type: application/x-ndjson`,
  `Content-Disposition: attachment`). Any other name is `404 not_found`.

The lists are kept in `<service-dir>/pool-lost/lost-<pool id>-m<seq>-<journal entry id>.jsonl`
until the admin deletes them by hand. Format: JSON Lines, UTF-8, one object per line.

```
{"type":"header","format":"okdisk-lost-files-v1","pool":"<id>","pool_name":"raw","member":2,
 "dir":"<member directory id>","store":"<store id>","store_path":"/mnt/b","created":1765324800,
 "operation":"<journal entry id>","index_available":true}
{"type":"file","path":"shoot-a/IMG_1.CR3","size":25361920,"sha256":"…","generation":7,"mtime":1765324800}
…
{"type":"summary","files":2,"bytes":50723840,"complete":true}
```

`path` is the path inside the shared directory; `size`, `sha256` and `generation` are the index
row; `mtime` (Unix seconds) is present when the index has a modification time for the file.
`"pending_delete": true` marks a file a client had already deleted while the disk was away (the
delete was still waiting for the disk). The summary is always the last line.

### Draining a disk

`POST /api/pools/<pool>/drain {"member": SEQ, "discard_bin": false}` starts to move every file of
the member with this `seq` to the other members; when the member is empty, its directory is
deleted and purged and the member leaves the shared directory. **The store stays registered.**
The answer is `202` with `{"ok": true, "id", "mode": "shared", "drain": {…}}` as soon as the
journal entry (`kind: "member_drain"`) is written; the moving runs in the background and goes on
after a restart of the daemon.

`GET /api/pools/<pool>/drain` returns `{"id", "drain": {…} | null}`: the drain that is running,
or else the last one the journal still has. `GET /api/pools/<pool>` carries the same object as
`drain`.

```
{"operation": "<journal entry id>", "member": 2, "dir": "<member directory id>", "store"?: "<id>",
 "state": "moving" | "waiting" | "stuck" | "removing" | "done" | "cancelled",
 "files_total", "bytes_total",          // on the member when the drain started
 "files_done", "bytes_done", "files_remaining", "bytes_remaining", "folders_created",
 "current"?: "path of the file in transfer",
 "error"?, "error_code"?,               // why it waits or is stuck
 "started", "updated"?, "finished"?,    // Unix seconds
 "active": bool,                        // a runner is working on it in this daemon right now
 "can_cancel": bool}
```

`waiting`: a store is away, or the shared directory is deleted (the drain goes on when it is
restored). `stuck`: it failed for another reason and is retried (every 15 s;
`OKDISK_POOL_DRAIN_RETRY_SECONDS`): a file fits on no member, a copy did not verify, the member's
bin holds something (below). `removing`: every file is moved and the empty member is being
removed.

**Moving one file** is copy, verify, delete: a verified read of the source into the staging
directory (the bytes must have the size and SHA-256 of the index, and the transfer budget of
uploads applies), an absent-only create on the destination with the source's attributes (mode,
access and modification time), a read-back of the copy from the destination's disk compared
against the SHA-256, and only then the delete of the source, whose bin item is purged at once.
The destination is chosen by placement among the other members, as for an upload: a sidecar
follows its raw file (same stem), other files go to the members with the most room, and the
pool's reserve is kept on every store, so stems stay together where there is room and spill where
there is not.

**One path, one member, at every moment.** The journal names the file in transfer. While its
copy is written and verified, the destination's copy is hidden from every listing, read and
placement decision; one journal write then flips that, and the source's copy is hidden while it
is deleted. A client therefore never sees a file twice, and never finds it missing. The whole of
one file runs under the mutex of the shared directory, which is released between files.

**Reads during a drain** take no mutex and do not wait for the file that is being moved. A read
looks at the members and at the journal's hide filters as one state: if the journal changed
while the members were looked at, the look is repeated, so a file is never found on two members
or on none because the move went from one step to the next in between. A download that resolved
the file on the source and finds it gone there, because the move finished in that moment,
resolves the path again and is served from the destination. A request that still names a member
that has just left (drained and removed, or forgotten) reads that member as away and empty
instead of failing.

**Writes during a drain keep working** on every surface; they wait at most for the file that is
in transfer, like for any other upload. Nothing new is placed on the member that is being
drained: new files, new folders and copies go to the other members, also when the draining
member holds the rest of their folder. A file that is still on the member is read, overwritten,
renamed and deleted in place until its turn comes. Things to know:

- A file a client **deletes from the draining member** goes into that member's bin, and a bin
  item cannot be moved. The drain therefore does not remove a member whose bin holds anything:
  it stays `stuck` (`error` names the count) until the items are restored (they are then moved
  with the rest) or purged. With `"discard_bin": true` the member is removed with its bin.
- The generation of a moved file changes (it is the generation of its new member directory), and
  an idempotency key is known to the member that took the upload only: a retry after the move is
  placed like a new upload of the same path.
- Folders travel with their files. A folder only the drained member holds (an empty folder) is
  created on another member, with its modification time. A folder that other members hold too
  keeps the attributes those members have for it.
- `GET /v1/dirs/<pool>/capacity` no longer counts the room of the draining member.
- **A move that was interrupted is settled before the next write.** While a drain runs, no other
  write sees a file half moved (the mutex). A write can meet one that was *left* half moved: the
  daemon died in it and could not settle it at its start, or a store went away in the middle of
  the copy. Every write therefore first completes or undoes that move (the write gate does it,
  the way it replays the journal), so that no write ever acts on one of two copies: a delete, a
  folder rename or a transfer to another directory that took the visible copy would otherwise
  leave the hidden one to come back later. While the move cannot be settled, because a store it
  needs is away, every write to the shared directory answers `503 replica_unavailable` with
  `Retry-After: 30`, like behind a half-applied folder rename; reads and copies out of the
  shared directory go on. This is the one case in which a drain holds up writes for longer than
  one file. What is needed to settle: the destination's store; and, once the copy has reached
  it, the source's store too (a copy that landed is never removed while the source cannot be
  seen, and never served before it was compared with it).
- **A disk that is lost during a drain** is forgotten like any other lost disk (`POST
  …/forget`), also while the drain is pending. Forgetting the member that is being drained ends
  the drain (`"state": "cancelled"`); a file whose copy had already reached another member is
  kept there. Forgetting the member a file was being moved to drops that one move (the source
  still has the file) and the drain goes on with the members that are left; the list of lost
  files of that member names the copy that had reached it, although that file is not lost.

**Restart and crash.** Whatever is interrupted, the next start settles the file in transfer
before anything is served: a copy that never reached the destination is forgotten; a copy that
did is verified and the move completed (that includes a copy whose `okdiskctl` finished after the
daemon was killed); a copy that does not verify is removed and the source kept. A file is never
deleted from the source before its copy was read back, and never while the destination does not
hold it. Then the drain goes on where it was.

`POST /api/pools/<pool>/drain/cancel` (no body) stops the runner, settles the file in transfer
the same way and closes the entry. Every file is on exactly one member: what was moved stays
moved, the rest stays on the member, which remains in the shared directory and takes new files
again. Answer: `{"ok": true, "id", "mode": "shared", "drain": {…"state": "cancelled"…}}`.

| Situation | Answer |
|---|---|
| `member` missing or not a positive integer, `discard_bin` not a boolean | `400 invalid_argument` |
| Not a live shared directory / no member with that `seq` | `404 not_found` |
| A forget or another drain of this shared directory has not finished | `409 operation_in_progress` (`operation`, `kind`: the journal entry that runs) |
| A move that an earlier run of this or another drain left half done cannot be settled now | `503 replica_unavailable` with `Retry-After: 30` |
| No other member would be left | `409 last_member` (a shared directory of two members can be drained to one) |
| The member's bin holds something and `discard_bin` is not set | `409 bin_not_empty` (`bin_items`, `member`) |
| The other members that are available have no room for the member's files, each store counted minus the reserve, or its largest file fits on no single one | `507 no_space` with `needed_bytes`, `available_bytes`, `files`, `largest_file_bytes`, `largest_room_bytes`, `reserve_bytes`, `members_available` |
| The member's store is offline or read-only, or the member still owes a step of an earlier operation | `503 replica_unavailable` with `Retry-After: 30` (a disk that is gone is forgotten, not drained) |
| An earlier operation is half applied, or a member is still in the bin after a restore | `503 replica_unavailable` (the write gate of every write) |
| Cancel: no drain is pending / everything is moved already | `409 not_draining` / `409 drain_finishing` |
| Cancel: the file in transfer cannot be settled now (a store went away) | `503`; the drain is still there and its runner goes on. If that store is gone for good, forget its member: that settles it |

**In the detail of a shared directory** (`GET /api/pools/<pool>`): `"drain"` and `"lost_files"`
as above, and per `layout` entry `"draining": bool`, `"store_reason"` (why the store is offline)
and `"actions"`: `["forget"]` for a member whose store is missing from disk (or that the catalog
no longer knows), `["drain"]` for a member on a store that is online while another member exists,
`[]` otherwise and while a forget or a drain is running.

**`pool check`** has three more finding kinds:

| `kind` | Meaning |
|---|---|
| `members_below_minimum` | A live shared directory has fewer than two members. It is served |
| `drain_unfinished` | A member is being drained (`members`, `op`); `detail` says how far it is and, if it cannot go on, why. A drain that is `stuck` is a `stuck_operation` as well |
| `forgotten_member_returned` | A registered store that is online holds `dirs/<dir id>` of a member directory that was forgotten (`dir`, `dir_name`, `members`). It is not served and never adopted |

**Journal.** The two entry kinds and their step actions (`GET /api/pools/ops`): `member_forget`
with `lost_export`, `dir_forget`, `store_unregister`; `member_drain` with `drain_move` (its
`args` carry the progress and, while a file is in transfer, `current`, `dest`, `phase`: `copy` or
`delete`) and `drain_remove`. They hold up no other write. A build that does not know these
actions keeps the entries and reports them as stuck.

### Not addressable

- The id of a member directory is not addressable on any files route (user API and admin mirror)
  or `/api/pools/…` route: `404 not_found`, whatever the method. That holds for every directory
  with the reserved name, whether the registry lists it or not (a member left behind by a failed
  roll-back, for example). If the catalog cannot be read to tell, the request is refused with that
  read's error.
- The id of a shared directory that is not live (`deleted`, `purging`, `needs_review`) answers
  `404 not_found` on every files route. The admin works on it with `/api/pools/<pool>/…` and the
  bin.

### WebDAV share

- The root lists a shared directory once, under its name, and never a member (a member name
  contains `/`, so no WebDAV path can address one).
- `PROPFIND` (depth 0 and 1), `GET`, `HEAD` and single byte ranges work on shared directory paths;
  folders are the union of the members. A file on an offline store is listed with its size and
  modification time, and `GET`/`HEAD` of it answer `503` with `Retry-After: 30`.
- On a writable share (or with an ACL rule granting `rw`), `PUT` (`201` on create, `204` on
  replace), `DELETE` of a file or a collection, `MOVE` of a file or a collection and `COPY` of a
  file inside the shared directory, `MKCOL`, `PROPPATCH` (`getlastmodified` /
  `Win32LastModifiedTime` and dead properties), `LOCK` (also of a name that does not exist yet) and
  `UNLOCK` work on shared directory paths. They are placed and refused by the rules and status
  codes of "Writes" and "Folder operations and the journal" above. `OPTIONS` advertises the same class 2
  method set as for a plain directory and `current-user-privilege-set` contains `write`.
- The parent collection of a `PUT`, `MKCOL`, `MOVE` or `COPY` target must exist in the shared
  directory (`409` otherwise). If it lives on other members only, it is created on the member that
  takes the file.
- A `PUT` with a `Content-Length` of 1 MiB or more is placed once before its body is read: a
  refusal (`503`, `405`, `409`, `507`) is answered without `100 Continue`. Smaller and chunked
  uploads are checked when they are committed.
- `MOVE` of a file is a rename inside the member that holds the file. A destination file on the
  same member is replaced in that commit (`204`). A destination file on another member, or a
  destination collection, goes into the bin of the members holding it first, then the file is
  moved (`204`); `412` with `Overwrite: F`; `503` if a member holding the destination is away.
  `COPY` reads the source and stores the bytes through placement, like a `PUT` of them; an
  existing destination file is replaced in place on the member that holds it.
- `DELETE` of a collection (`204`; `400` with a `Depth` other than `infinity`) deletes it on every
  member; with a member away it still answers `204` and the collection is gone at once. `MOVE` of
  a collection (`201`, or `204` when it replaced something; `400` with `Depth: 0`) renames it on
  every member and is refused with `503` and `Retry-After: 30` when a member holding part of it is
  away.
- `COPY` of a collection, and a `COPY` that would replace a collection, answer `405` with `Allow:
  OPTIONS, PROPFIND, HEAD, GET, PUT, DELETE, MKCOL, MOVE, PROPPATCH, LOCK, UNLOCK` and change
  nothing. The shared directory itself is as immutable as any top-level directory over WebDAV
  (`403`): it is renamed and deleted through the API.
- The share reads the registry on every request, so a rename, a delete and a restore take effect
  at once: a renamed shared directory is a collection under its new name only, a deleted one is
  no collection at all (`404`, and `409` for a `PUT` or `MKCOL` below it, as below any name that
  does not exist), also while members wait for their store. A request that was authorised under a
  name the shared directory no longer has when the request reaches its commit (an upload whose
  body took a while) is answered `404` and writes nothing: the name may by then belong to another
  directory.
- A restored shared directory with a member still in the bin is served without that member;
  every write answers `503` with `Retry-After: 30` until the member is back.
- `MOVE` and `COPY` between a shared directory and a plain one (and between two shared
  directories) are served: see
  [Moving and copying between directories](#moving-and-copying-between-directories-server-side-promote).
- `PUT` takes the optional `X-OkDisk-Group` header (see "Placement group of an upload").
- Access rules name the shared directory's id (`acl[].dir`). Member ids are never matched: a rule
  naming one grants nothing. A rule follows the shared directory through a rename (it names the
  id), grants nothing while the shared directory is deleted, and applies again after a restore.
  The user API has no access rules; it takes the id of the shared directory on every route.
- The standalone `okdisk-dav` has no registry and serves no shared directory; members stay
  invisible there too.

### Registry file and recovery

`<service-dir>/pools.json` is loaded when `okdiskd` starts and rewritten atomically when a shared
directory is created, renamed, deleted, restored, purged or grows by a member, and when a member
enters or leaves the bin (`members[].trash_id`). Writes to files and folders never touch it: where
a path lives is read from the catalog on every request.

```json
{"version": 1, "pools": [{
  "id": "<32 hex>", "name": "raw", "created": 1765324800,
  "state": "live",
  "deleted_at": null,
  "settings": {"group_depth": 0, "reserve_bytes": 1073741824},
  "next_seq": 3,
  "members": [{"seq": 1, "dir_id": "<32 hex>", "state": "active", "trash_id": ""},
              {"seq": 2, "dir_id": "<32 hex>", "state": "active", "trash_id": ""}]
}]}
```

`state` is `live`, `deleted`, `purging` or `needs_review`; `deleted_at` is set while it is
deleted. A member with a `trash_id` is in the bin under that bin item: in a deleted shared
directory that is where it belongs, in a live one it is a member a restore has not reached yet,
which takes no part in serving.

**The catalog was rebuilt, the service directory is intact** (STATE lost; `rebuild`, `promote`).
The registry is outside STATE, so shared directories, their states and pending steps survive; the
members come back from their own histories like any directory. While the catalog is not
initialised or not authoritative the daemon decides nothing about members (none is taken for
gone). When it starts on a usable catalog it compares every member with `status`, logs members
that are missing or not healthy (`partial` after a rebuild that did not see all of a member's
history), and brings members whose bin state differs from the registry in line: a live member of
a deleted shared directory is deleted, a binned member of a live one is restored (journal entries
`pool_delete`, `pool_restore`).

**The service directory was lost** (no `pools.json`). As soon as the catalog can be read (at
start, on the reconciler's timer, on `GET /api/pools`, and before a shared directory is created)
the registry is rebuilt from the member directories of the catalog and written:

- the live directories and those in the bin are grouped by the reserved name prefix; the id of the
  shared directory and each member's `seq` come from the member name, and the name of the shared
  directory from the member with the highest generation (after a rename that did not reach every
  member, the newest commit knows the newest name);
- every member live: `live`. Every member in the bin: `deleted`. Some live and some in the bin:
  `needs_review`. Such a shared directory is hidden from the user API and the share; the admin
  decides with `POST /api/pools/<pool>/restore` ("restore all") or `…/delete` ("delete all", which
  bins the members that are still live; it is then an ordinary deleted shared directory);
- also `needs_review`: a shared directory that would be live with fewer than two members (what a
  failed creation can leave behind), and the second of two that would be live under one name;
- `next_seq` is one above the highest `seq`; `settings` are the defaults (the old ones are lost),
  `created` is the time of the rebuild; a permanently deleted member is left out.

The journal and the bin groups of a lost service directory are gone: operations that were pending
are not resumed (a deleted shared directory with a live member is `needs_review`), and bin items
of one operation are listed one by one. `service.pool_registry.rebuilt` in `GET /api/status` and
the log say what was found. Nothing is rebuilt while `pools.json` exists, whatever it holds. A file that exists but cannot be used (unreadable JSON, unknown keys, an
unsupported version, invalid content) is **never overwritten**: the daemon logs the reason, reports
it in `GET /api/status` (`service.pool_registry`), serves no shared directory and answers
`500 pool_registry_unavailable` to a create request. Member directories stay hidden in that state
(they are recognised by their reserved name). Repair or remove the file by hand and restart.

`OKDISK_POOL_RECONCILE_SECONDS=N` sets the interval of the reconciler's timer (default 30).
`OKDISK_POOL_TEST_PAUSE=POINT:N:MARKER` is a test hook: the daemon stops for good at the N-th
`before_commit`, `after_commit` or `after_record` of a journal step and creates the file MARKER,
so that a test can kill it exactly there. Never set it on a real service.

## Moving and copying between directories (server-side promote)

A file or a folder can be moved or copied from one top-level directory to another without the
bytes passing through the client (design: `linux/SHARED-MODE-PLAN.md`, Phase 6). The case it is
made for: picks are moved from a shared directory to a plain replicated directory. All four
combinations work, on every surface:

| From → to | How the destination is written |
|---|---|
| shared → replicated (the "promote") | `put` into the replicated directory, with its `R` replicas as usual |
| replicated → shared | through placement, with the one-path-one-member checks of "Writes" |
| shared → shared | read from the members of one, placed on the members of the other |
| replicated → replicated | `put` into the destination directory |

Only live shared directories take part. A shared directory that is deleted (in the bin), being
deleted permanently or under review is not found: `404 not_found` on the files API, as source
and as `to_dir`; on WebDAV `404` as a source and `409` as a destination, because its name is no
collection. The same holds on WebDAV for a name the shared directory no longer has after a
rename. A restored shared directory with a member still in the bin is read-only and incomplete
("The shared directory as a whole"); what a transfer answers then is in the table of status
codes below. A member directory is never a source or a destination (`404` on the files API; not
addressable on WebDAV).

**Surfaces.**

- **User API and admin mirror:** `POST /v1/dirs/<dir>/transfer` (and
  `/admin/files/v1/dirs/<dir>/transfer`) with `{"path": P, "to_dir": DIR_ID, "new_path": Q,
  "copy": false, "overwrite": false}`. `<dir>` is the source directory, `to_dir` the destination
  (a different directory; the same one is `400 invalid_argument`, use `move`). `new_path`
  defaults to `path`. Without `"copy": true` it is a move. Unknown fields are `400`.
- **WebDAV:** `MOVE` and `COPY` whose `Destination` lies in another top-level directory. Before,
  these answered `409`. `Overwrite: F` is `"overwrite": false`; without the header a differing
  file is replaced, as inside one directory. `COPY` with `Depth: 0` of a collection copies the
  collection itself only; `MOVE` of a collection with `Depth: 0` is `400`. This also works between
  the plain directories of the standalone `okdisk-dav`.
- **Admin site:** the Files page has "Move to another directory" on every row (with a "keep the
  original" box). It calls the route above.

**One file is one unit of three steps, in this order.**

1. **Copy.** The source is read through the core's verified read (every block is checked against
   the object's hash, and the whole stream against the catalog's `sha256` and size) and stored at
   the destination with the core's ordinary `put`, which re-reads and verifies every replica before
   it commits. The `sha256` and size the core stored must be the source's.
2. **Verify** (move only). The destination is read back in full through the verified read and its
   `sha256` and size are compared with the source's again.
3. **Delete the source** (move only), after a last look that the source is still the file that was
   copied (same `sha256`, size and generation). It goes into the bin of its directory (of its
   member, for a shared directory), like any delete.

Nothing is deleted at the source before step 2 has succeeded. If the copy cannot be confirmed
(`500 verification_failed`, or the read-back fails) the source stays. A daemon that dies anywhere
in between leaves either both copies or only the destination, never neither. The file's
modification time is carried over (whole seconds); `mode` and `atime` are not.

**What is at the destination.** A transfer never removes anything at the destination.

| At the destination path | Files API | WebDAV |
|---|---|---|
| Nothing; the parent folder exists | `200` | `201` |
| Nothing; no parent folder (or no such directory, on WebDAV) | `404 not_found` | `409` |
| A parent of the path is a file | `409 conflict` | `409` |
| A file with **the same bytes** (`sha256` and size) | `200`, `already_present`: nothing is written; a move verifies it and deletes the source. With and without `overwrite` | `204`, also with `Overwrite: F` |
| A file with other bytes | `409 exists`; with `"overwrite": true` it is replaced (`200`, `dest_existed`) | `204`; `412` with `Overwrite: F` |
| A folder, and the source is a file | `409 is_directory` | `409`; `412` with `Overwrite: F` |
| A file, and the source is a folder | `409 not_directory` | `409`; `412` with `Overwrite: F` |
| A folder, and the source is a folder | **merged into**: each file by the rows above | the same; `204` |
| Destination in a shared directory: the path lives on a member that is away, or no member has room | `503 replica_unavailable` / `507 no_space` | `503` / `507` |

The "same bytes" rule is what makes a retry safe: a move that was cut short after the copy is
finished by sending the same request again, whatever its overwrite setting, and the bytes are not
written twice. Two deliberate differences from a `MOVE`/`COPY` inside one directory follow from
"nothing is removed at the destination": a folder is merged into an existing folder instead of
replacing it, and a file never replaces a folder (nor a folder a file), also with `Overwrite: T`.

**Folders.** A folder is walked first (at most 65,536 entries and 256 levels; more is `413
too_large`) and then transferred file by file, parents first. Explicit empty folders are created
at the destination too.

- **Refused up front, with nothing changed** (`503 replica_unavailable`, `Retry-After: 30`): any
  member holding part of the folder is away (for a move: or cannot take a commit, or still owes a
  step to the journal); a member holding part of the destination folder that is merged into is
  away; the plain destination (or the plain source of a move) fails the core's `preflight` (files
  API) or cannot be proven. The reasoning is the one of a folder rename: half a folder is not
  moved while a disk that holds the rest is away.
- **A file that is refused for what is at its destination** (`exists`, `is_directory`,
  `not_directory`, `conflict`, `too_large`) is skipped and the others go on. **Any other failure
  stops the run** (a store went away, the destination is full, a verification failed).
- In both cases every file that was verified is at the destination (and, for a move, gone from the
  source), and everything else is still at the source, untouched. The answer says which:
  - Files API: the status and code of the first failure, with `"transfer"` in the error body.
  - WebDAV: `207 Multi-Status` with one `<D:response>` per **source** resource that was not
    transferred: the status that refused or stopped it, and `424 Failed Dependency` for those not
    tried because the run stopped (at most 500 are listed; `<D:responsedescription>` says how many
    more). `Retry-After` is set when a `503` is among them.
- After a complete move the source folder itself is removed. In a shared directory that is one
  journalled `folder-delete`, so the folder shells go into the bin as one item per member. Before
  it, every member is looked through by itself, under the mutex: only when none holds a file
  below the folder is it deleted. (The members are asked one by one because the merged listing
  shows a path once: a file one member holds where another holds a folder, a state `pool check`
  reports, would otherwise be deleted with the folder without having been transferred.) In a
  plain directory it is one `rmdir` per folder, children first; a folder somebody put a file into
  meanwhile stays.
- If the emptied source folder cannot be removed, the transfer itself is still complete: every
  file is at the destination. The files API answers `200` with `"source_removed": false` and the
  reason in `"source_left"`; WebDAV answers `207` with the source collection as the one resource
  that was not moved. Sending the request again removes the folder once the reason is gone.
- Sending the same request again continues where the first one stopped.

**Result of the files API** (`200`, and `"transfer"` in an error body): `{"id": SOURCE_DIR,
"to_dir", "path", "new_path", "operation": "move"|"copy", "kind": "file"|"folder", "complete",
"files", "copied", "bytes_copied", "already_present", "source_deleted", "folders_created",
"dest_existed", "source_removed"?, "source_left"?, "failed"?: [{"path", "new_path", "error", "message"}],
"failed_count"?, "remaining"?: [path…], "remaining_count"?}`. `files` counts the source files
the request covers; `copied` + `already_present` of them are at the destination; `failed` and
`remaining` (at most 200 each are listed) are still at the source. `source_removed` is present
for a folder move. Ids are those of the two directories, never a member's.

**Other status codes.**

| Situation | Files API | WebDAV |
|---|---|---|
| The source does not exist | `404 not_found` | `404` |
| The source file is on a member whose store is away (for a move: or not writable) | `503 replica_unavailable`, `Retry-After: 30`; nothing changed | `503`, `Retry-After: 30` |
| A file is larger than the listener's `max_upload_bytes` / the share's staging limit | `413 too_large` | `413` |
| An earlier folder rename or cross-member move of a shared directory that is **written to** (the destination; the source of a move) is half applied | `503 replica_unavailable`, `Retry-After: 30` | `503`, `Retry-After: 30` |
| A shared directory that is **written to** has a disk that is being drained, and the move of one file was interrupted and cannot be settled now (see "Draining a disk") | `503 replica_unavailable`, `Retry-After: 30`; nothing changed | `503`, `Retry-After: 30` |
| A restored shared directory with a member still in the bin is the destination, the source of a move, or the source of a **folder** copy (the part on that member cannot be seen) | `503 replica_unavailable`, `Retry-After: 30`; nothing changed | `503`, `Retry-After: 30` |
| The same shared directory is the source of a **file** copy | as a download: `200` for a file on a member that is back, `404 not_found` for one on the member in the bin | `201`/`204`, `404` |
| The source changed between the copy and the delete | `409 conflict`; both copies stay | `409` |
| The request ended (client gone) between two files | `503 cancelled`; the run stops after the file in progress | — |

- **Access (WebDAV).** The client needs read access to the source directory and write access to
  the destination directory; a `MOVE` also needs write access to the source. Otherwise `403`,
  before anything is read. A shared directory is matched by its pool id (`acl[].dir`), never by a
  member id. Without access rules the share must be writable (`405` otherwise). The files API has
  no per-directory access rules, here as on its other routes.
- **Locks and dead properties (WebDAV).** A locked destination needs its token in `If` (`423`
  otherwise), and so does a locked source of a `MOVE`. The dead properties of each transferred
  resource go with it (they are copied by a `COPY`), and a `MOVE` drops the locks of each path it
  vacates, file by file, also when the transfer stops half way. Only transferred resources are
  touched: a collection that is merged into keeps the properties of everything else in it.
- **Serialisation.** The transfer holds a mutex for each of its two directories for its whole
  run, always taken in the order of the directory ids, so two transfers in opposite directions
  cannot block each other. For a shared directory it is the mutex of all its writes, and the
  transfer also passes the write gate of every shared directory it writes to. For a plain
  directory it is a mutex only transfers take: it orders them among themselves (two opposite
  moves of the same bytes end with one copy, not none). On WebDAV the share's write lock is held
  as well, like for every other mutation there. A large folder therefore holds up other writes
  to the shared directories involved until it is done.
- **Other writers of a plain directory** are not held up by that mutex, as before. The
  absent-only create at the destination and the look at the source right before its delete
  (same `sha256`, size and generation) cover them, except for one small window: a file that
  another client overwrites at the source between that look and the delete is deleted in its
  new version. It is in the bin of the source directory then, not at the destination. Do not
  write to the source of a move while it runs; in a shared directory the mutex excludes it.
- **No journal entry.** A transfer needs none, for a folder either: every file is its own
  copy-verify-delete unit, a half-done folder breaks no rule of either directory, and the "same
  bytes" rule lets a repeated request finish it. Nothing is replayed at daemon start; if the
  daemon died mid-transfer, send the request again. (The removal of an emptied source folder of
  a shared directory is an ordinary journalled folder delete.)
- **Space and time.** The source of a move goes into the bin, so a shared directory's space is
  released only when the bin item is purged and `cleanup` has run, as for any delete. A moved
  file is read twice (copy and read-back) and written once.
- **While a disk of a shared directory is being drained** ("Draining a disk"). The drain moves
  one file at a time under the same mutex, so a transfer and the move of a file never overlap. A
  transfer sees every file on exactly one member, like every read: it reads the shared directory
  through the same hide filters. Whatever a transfer brings into the shared directory (files, and
  the folders it creates) is placed like an upload and so never lands on the member that is
  leaving; a destination file that is still on that member is replaced there, in place. A file
  that is still on the draining member is moved out from there, and its source copy goes into
  that member's bin: the drain then keeps the member (`stuck`, the error names the bin) until
  the item is purged or restored, unless it was started with `discard_bin`. A move of the drain
  that was interrupted is settled by the write gate before a transfer that **writes** to the
  shared directory looks at anything, so a transfer never takes one of two copies; while it
  cannot be settled such a transfer answers `503` with `Retry-After: 30`. A **copy out of** the
  shared directory only reads it and is not held up.
- `OKDISK_POOL_TEST_PAUSE` also takes the points `promote_after_copy`, `promote_after_verify`
  and `promote_after_delete` (counted per file).

### Placement group of an upload (`X-OkDisk-Group`)

An upload into a shared directory may name its **placement group** with the header
`X-OkDisk-Group: <folder path>`. It turns on the folder group of rule 2 in "Which member" for
that upload, with that folder: the file goes to the member holding the most live files under it
(else one holding that folder explicitly, else one of the members with the most room), instead of
being spread over the members by room. A custom client uses it to keep one shoot on one disk
although it uploads into several folders.

- It changes **which member** is chosen and nothing else. The file's path is the one of the
  request; the group folder is not created and need not exist (an unknown group is a new group).
- The other rules stay: a path that is already live is overwritten where it lives, a file with
  the same stem in its own folder still goes with that file, the conflict checks and the room
  rule apply, and a group member that is full or away is passed over.
- Accepted on WebDAV `PUT` and on `PUT …/files/<path>` of the user API and the admin mirror. A
  `PATCH` changes a file where it lives, so the header has no effect there.
- The value is written like a folder path relative to the shared directory: no leading or
  trailing `/`, no empty, `.` or `..` segment, no backslash or control character, valid UTF-8,
  at most 1024 bytes (255 per segment). Anything else is `400` (`invalid_argument` on the files
  API), before the body is read. Sent more than once: `400`.
- For a plain directory the header is ignored, whatever it holds.

## Writable mount operations

- **PATCH an existing file:** send exactly one of `X-OKDisk-Offset`, `X-OKDisk-Size`, or
  `X-OKDisk-Offset-If-Generation`, once,
  as ASCII decimal bytes (no sign). An offset is zero-based and requires `Content-Length`.
  The write preserves bytes outside the written interval and zero-fills a gap beyond EOF.
  A size request has no body (`Content-Length: 0` or omitted); it truncates or zero-extends the file.
  A zero-byte offset write and a resize to the current size do not commit a new generation.
  Success returns `path`, `size`, `sha256` and the file's `generation`. Optional `X-Content-SHA256`
  describes the **request body**, not the final file. PATCH does not accept an idempotency key.
  `X-OKDisk-Offset-If-Generation` takes `offset:generation`; the generation must
  be positive. The core checks the live file's generation under its exclusive
  mutation lock and returns `412 precondition_failed` on a mismatch. Browse
  advertises support as `guarded_write_limit`, the currently configured byte
  limit; a guarded request sent without either legacy header cannot silently
  become an unconditional write on an older daemon.
- **Conditional create:** `If-None-Match: *` requires an existing parent folder and creates only an
  absent path, returning `201`. An existing file or folder returns `412 precondition_failed`. With
  `Idempotency-Key`, the key is an EXCLUSIVE create verifier scoped to `(dir, path)`. If that exact
  creation is still live at the path, replay returns `200` and `replayed: true` with the **current**
  size, hash and file generation (the same generation as browse), even after content writes.
  Replay never applies its body again. Delete, move away, or replacement by move retires the
  verifier; a stale verifier gets `412` even when the name is absent. An ordinary overwrite PUT
  (without `If-None-Match`) updates content without changing the file's incarnation and still
  supports its separate body-bound idempotency behavior.
- **Move:** file-over-file or folder-over-empty-folder replacement is allowed, within the same
  OKDisk dir. The destination parent must exist. Mixed-type replacement is `409 is_directory` or
  `not_directory`; a nonempty target folder is `409 not_empty`. Moving a folder into its subtree
  is `400 invalid_argument`. Moving an existing path to itself succeeds without a new generation.
  Replaced files are not sent to the bin (same as overwrite PUT). The move publishes one generation
  without transferring file content.
- **Rmdir:** `POST …/rmdir` removes only an empty folder, as one recoverable bin item. An explicit
  empty subfolder counts as a child, and files or subfolders beneath the path give `409 not_empty`
  without changing the tree. This route does not call recursive folder DELETE.

All decisions above use the same core locks on both listeners. PATCH checks whole base objects,
including bytes that will be discarded. With a verified base on at least one assigned store, a
missing, unreadable or corrupt base object on another store is not used: the new object is
written there from the verified source. No-op PATCHes still verify every current copy. All
assigned stores must remain writable and participate in the transaction; every new copy is
synced and verified in full before commit. This does not repair older versions. An oversized
original, result or write end gives `413`. The transfer budget reserves
the request body plus at most one resulting file (the configured file cap for offset writes;
the requested size for resize), even when the file is sparse. After `in_doubt`, a timeout or an
ambiguous disconnect, reconcile state before resubmitting a non-verifier mutation.

### Byte-range downloads

Both file GET routes advertise `Accept-Ranges: bytes` on successful downloads. A single
`Range: bytes=START-END`, `bytes=START-`, or `bytes=-SUFFIX` returns `206 Partial Content`,
with `Content-Range: bytes START-END/TOTAL` and `Content-Length` equal to the returned slice size.
Offsets are zero-based and inclusive. An end past EOF is clipped; a suffix larger than the file
returns the entire file as a `206`.

- A malformed single `bytes` range, a reversed interval, a start at or past EOF, a zero suffix,
  or a single `bytes` range on an empty file returns JSON `416 range_not_satisfiable` with
  `Content-Range: bytes */TOTAL` (where `TOTAL` is the verified file size).
- No `Range`, an unknown unit, or a multi-range/repeated `Range` header returns the normal full
  `200` without `Content-Range`. If `If-Range` is supplied, only the exact strong `ETag` honors
  the range; a stale or weak tag or a date validator falls back to the full `200`.
- On `200` and `206`, `X-Content-SHA256` and `ETag` describe the **entire file**, not the slice.
  Both responses retain `Content-Disposition` and the applicable `X-OKDisk-Generation`,
  `X-OKDisk-Degraded`, and `X-OKDisk-Latest-Unknown` headers.
- `206` includes `X-OKDisk-Range-Verification`: `blocks-v1` means the server authenticated
  every 64 KiB block covering the range (including any unreturned bytes in those blocks),
  without scanning the rest of the object. `whole-sha256` means the request verified the
  entire object. This is a per-response indication; it is not a claim about other blocks,
  replicas, or future requests. Only the requested slice is staged by the new range path.
- Unindexed objects and unusable indexes fall back to whole-file verification. A verified
  fallback may build the index for later requests; it does not claim block verification on
  the first access. Ordinary `200` downloads still stage and verify the complete file. The
  existing per-file size cap, transfer reservation, and replica/error semantics still apply.

## Admin mirror (`/admin/files/v1/…`)

Every client route above is also served on the admin site, under the prefix `/admin/files`, with
the same bodies, results, validation and upload/download behaviour. For example:
`PUT /admin/files/v1/dirs/<dir>/files/a/b.txt` or
`DELETE /admin/files/v1/dirs/<dir>/folders {"path":"a"}`. These routes call the core directly, so
they work while the user listener is off.

Admin guards, unchanged from `/api/…`:

- `Host` must be `127.0.0.1:<port>` or `localhost:<port>` (`421`). A foreign `Origin`, or a
  `Sec-Fetch-Site` other than `same-origin`/`none`, is refused (`403`).
- Every request must carry the header `X-OKDisk-Admin: 1` (`403 admin_header_required`), including
  uploads and `Expect: 100-continue` uploads. The one exception is a file download,
  `GET /admin/files/v1/dirs/<dir>/files/<path>`. It works from a plain link because it has no side
  effects, and the Host/Origin/Sec-Fetch-Site checks still apply to it.
- JSON bodies must be `application/json`. Upload bodies are raw bytes of any content type.

## Bin (admin only)

| Method & path | Body | Result (core command) |
|---|---|---|
| `GET /admin/bin` | — | `{"items":[{"id","dir","dir_name","path","kind",…}]}` (`trash-list`) |
| `GET /admin/bin/ID/browse?path=…` | — | `{id,dir,dir_name,kind,original_path,deleted_generation,deleted_at,path,entries:[{name,path,kind,size?,sha256?,generation?}]}` (`trash-browse ID [PATH]`) |
| `POST /admin/bin/restore` | `{"id"}` (`"name"?` for a shared directory) | `200` (`trash-restore ID`) |
| `POST /admin/bin/purge` | `{"id":"…","confirm":true}` | `200` (`trash-purge ID`) |
| `POST /admin/bin/empty` | `{"confirm":true}` | `200 {"ok":true,"purged":N,…}` (`trash-empty`) |

Purge and empty make items unrestorable. Cleanup reclaims unreferenced payloads separately. Empty
verifies the inventory across available stores (skipping stores missing from disk), then commits one
directory at a time under the catalog write lock. When some assigned members of a directory are
missing from disk (`path_missing` or `marker_missing`), purge commits to the available online
members so cleanup can reclaim their space; when all assigned members are missing from disk, purge
clears the bin entries in the catalog (and records a detached purge receipt for whole directories).
If a later commit fails, the error includes `purged` (confirmed top-level bin items removed so far)
and, for an in-doubt decision, transaction details when available. A whole directory counts as one item.

All routes need `X-OKDisk-Admin: 1` and pass the same Host/Origin checks. Browse uses the
32-character lowercase hex ID from `GET /admin/bin`. Omit `path` for the root; otherwise it is
relative to the bin item. Browse shows what will be restored, not separate bin items. A missing
item or subfolder returns `404 not_found`. Restore never overwrites an existing target.

### Shared directories in the bin

Bin items stay per member directory in the core. The bin never shows a member: with at least one
shared directory in the registry, `GET /admin/bin` rewrites the core's list (without any, nothing
is looked up and the bin behaves exactly as before).

| Row | Fields |
|---|---|
| An item of a member of a live shared directory | The core's item with `"dir"`: the id of the shared directory, `"dir_name"`: its name, `"mode": "shared"`, `"member"`: the `seq` |
| The items **one operation** created (a folder delete makes one bin item on every member that held part of the folder) | **One row**: `{"id": GROUP, "group": true, "dir", "dir_name", "mode": "shared", "path", "kind", "operation": "folder_delete" \| …, "items": N, "trash_ids": […], "members": [seq…], "pending_members": N, "files", "size", "deleted_at", "latest_unknown"}`. `GROUP` is the id of the journal entry. `files` and `size` are sums; `pending_members` counts members that have not taken their part of the delete yet |
| A deleted shared directory | **One row**: `{"id": POOL, "dir": POOL, "dir_name", "path": "", "kind": "dir", "mode": "shared", "pool_state": "deleted", "deleted_at", "members": N, "members_in_bin", "pending_members", "files", "size", "latest_unknown"}`. Its member directories are not listed |
| Items of members of a shared directory that is not live, or of a member that is itself in the bin | Not listed: they come back with the shared directory |
| A directory with the reserved name that no registry entry claims | The core's item plus `"pool_member_unregistered": true` |

The link between the items of one operation is kept in `<service-dir>/pool-bin.json`
(`{"version": 1, "groups": [{"id", "pool", "kind", "path", "created", "items": [{"dir_id",
"trash_id"}]}]}`), written after every member commit that made a bin item and brought up to date
from the journal when the daemon starts. It does not depend on the journal's history (the last 100
finished entries). An operation that touched one member only makes one item and no group. A file
that cannot be used is never overwritten; the items are then listed one by one.

`POST /admin/bin/restore {"id"}` and `POST /admin/bin/purge {"id", "confirm": true}` take any id
of the list, and the id of one item of a group restores or purges the whole group:

| `id` | Restore | Purge |
|---|---|---|
| A deleted shared directory | The restore of "The shared directory as a whole" (`"name"` to restore it under another name) | Its permanent delete |
| A group, or an item of a member of a live shared directory | `200 {"ok", "id", "dir", "mode": "shared", "group", "path", "kind", "restored": [trash ids]}` | `200 {"ok", "id", "dir", "mode": "shared", "group", "purged": [trash ids]}` |
| The bin item of a member directory itself, or an item of a member of a shared directory that is not live | `409 conflict`: restore or delete the shared directory | `409 conflict` |
| Anything else | The core's `trash-restore` / `trash-purge`, as before | as before |

- **Conflict check.** Before a restore the daemon asks **all** members about the item's path, the
  check every write makes. If the shared directory holds anything there on any member (a file, an
  explicit or implied folder), or a file at a parent of the path, the answer is `409 conflict` and
  nothing is restored, the outcome a restore has in a plain directory, where it never overwrites.
  The core alone would restore the item into its own member directory and one path would be live
  on two members.
- Every member that holds one of the items must be available: `503 replica_unavailable` with
  `Retry-After: 30` otherwise, nothing restored. A half-applied folder rename refuses it the same
  way.
- A group whose folder delete is still pending for a member that is away can be restored: the
  pending step is cancelled, so the part that was never removed comes back with the rest.
- If a restore fails after the first item (an I/O error), the answer is the error with
  `"restored": [...]`; the other items stay in the bin as rows of their own. They answer
  `409 conflict` while the restored part of the folder exists (a restore never merges).
- A plain directory in the bin is not restored under the name of a live shared directory:
  `409 conflict`.
- `GET /admin/bin/ID/browse` of a group or of a deleted shared directory lists the union of the
  members' bin items, folders merged: `{"id", "dir", "dir_name", "mode": "shared", "path", "kind",
  "original_path", "deleted_at", "entries", "members": N, "incomplete"}`. `incomplete` is `true`
  when a member has not reached the bin yet or could not be read.
- `POST /admin/bin/empty` first deletes every deleted shared directory permanently through the
  registry (`"shared_directories_purged": N` in the result), then runs `trash-empty`. It is
  refused with `409 conflict` while a shared directory is under review or still being restored
  from the bin, because the empty would remove member directories the bin does not show.

## Errors

Every error is JSON: `{"error": CODE, "message": …}`. Core store failures add `cause`, `txid`
and `generation`.

| HTTP | Codes |
|---|---|
| 400 | `usage`, `invalid_argument`, `invalid_path`, `unsafe_path`, `digest_mismatch`, `unexpected_body` |
| 403 / 405 / 421 | `origin_not_allowed`, `cross_site_request`, `admin_header_required` / `method_not_allowed` / `bad_host` |
| 404 | `not_found` |
| 409 | `exists`, `not_empty`, `is_directory`, `not_directory`, `conflict`, `idempotency_conflict`, … |
| 412 | `precondition_failed` |
| 411 / 413 / 415 / 507 | `length_required` / `too_large` / `unsupported_media_type` / `insufficient_storage`, `staging_limit`, `no_space` |
| 503 + `Retry-After` | `replica_unavailable`, `replica_stale`, `insufficient_stores`, `locked`, `in_doubt`, `frozen`, `busy`, `timeout`, `listener_reconfigured`, `shutting_down`, `cancelled`, `capacity_unavailable` (a shared directory with no store there) |
| 503 (no `Retry-After`) | `read_only`, `not_initialized`, `staging_unenforceable` |
| 500 | `corrupt`, `io_error`, `verification_failed`, `cli_bad_output`, `cli_failed`, `member_error`, `pool_registry_unavailable`, `pool_journal_unavailable`, … |
| 501 | `not_supported` |

## Core CLI commands used

`status`, `insights`, `register`, `unregister STORE_ID`, `mkdir NAME R`, `mkdir NAME 1 STORE_ID` (one
per member of a shared directory), `capacity DIR STAGING RESERVE BUDGET SCRATCH`, `preflight DIR`, `list DIR`,
`put DIR PATH FILE [KEY]`, `put-if-absent DIR PATH FILE [VERIFIER]`,
`write-at DIR PATH OFFSET MAX_BYTES SCRATCH_DIR FILE`, `resize DIR PATH SIZE MAX_BYTES SCRATCH_DIR`,
`move DIR PATH NEWPATH`, `rmdir DIR PATH`, `get DIR PATH OUT`, `delete DIR PATH`, `dir-rename DIR NAME`,
`dir-delete DIR`, `dir-forget DIR` (forgetting a lost member of a shared directory),
`folder-create DIR PATH [ATTRS]`, `folder-rename DIR PATH NEWPATH`,
`folder-delete DIR PATH`, `create-with-attrs DIR PATH FILE ATTRS` and `setattrs DIR PATH KIND ATTRS GUARD`
(also to carry a modification time across a transfer), `browse DIR [PATH]`, `trash-list`, `trash-browse ID [PATH]`, `trash-restore ID`, `trash-purge ID`, `trash-empty`, and the
maintenance commands (`check`, `repair`, `rebalance`, `cleanup-plan`, `cleanup-apply`, `rebuild`,
`promote`). Arguments are always passed as a literal argv, never through a shell.

## Tests

`linux/tests/service_test.py` runs against a fake core (`service_fake_okdiskctl.py`). The new
coverage is:

- `ListenerTests.test_plain_http_on_lan_address_without_cert`: a LAN IP (or `0.0.0.0`) is bound
  over plain HTTP with no certificate, and the Host/Origin checks still apply.
- `LegacyTlsConfigTests`: configs with TLS keys start as plain HTTP, both in-process and through
  the real `okdiskd`, and a failed rewrite does not stop startup.
- `DirFolderApiTests`: dirs, folders and browse, with validation, 405s and the DELETE-body rule.
- `NoBinOnClientTests`: no bin routes or bin data on the user listener.
- `AdminFilesTests`: the admin mirror with the listener off, header and browser guards, and upload
  limits including `Expect: 100-continue`.
- `AdminBinTests`: bin list and restore, guards and validation.
- `ShareTests`: the WebDAV share against the fake core — root/dir listings, byte ranges, the
  read-only refusals, upload/MKCOL/MOVE/COPY/delete-to-bin, locks, `PROPPATCH` modification time,
  the browser/Host guards, validation, bind failures and restart from the saved config.

`make test-integration` runs `RealCoreDirFolderTest` against the built core along with the other
real-core HTTP tests. Missing `browse`, `folder-*` or `trash-*` support fails the suite.

Shared directories are covered by Go tests that run in `make test` against the built core:
`linux/pool` (registry, names, placement, store choice, create with roll-back, read resolution and
listing merge, all without a core), `linux/dav/pool_bridge_test.go` (probe facts and merged listing
against a real catalog, one store offline), `linux/dav/pool_dav_test.go` (WebDAV root, reads,
ranges, refusals, access rules by pool id, name clash, no registry) and
`linux/server/pools_test.go` (create and list on both APIs, member hiding, roll-back, reserved
names, read-only serving, one store offline, corrupt registry). Folder operations and the journal:
`linux/pool` (`journal_test.go`: round trip, corrupt file, unknown actions kept; `hide_test.go`;
`engine_test.go`: every operation and the reconciler against a model of the core, with a simulated
crash at each point between member commits; `check_test.go`), `linux/dav/pool_folder_test.go` and
`linux/server/pool_folder_test.go` (the same flows against the real core on WebDAV, the user API
and the admin mirror: one store offline, refusals, crash and restart, corrupt journal,
`pool check`). `linux/tests/nativedav/pool_folder_test.go` runs the real `okdiskd`, stops it
between the two member commits of a folder delete and of a folder rename, kills it with SIGKILL and
checks that a new daemon completes the operation; it is not part of `make test`
(`OKDISK_CLI=… OKDISK_DAEMON=… go test ./tests/nativedav -run TestPool`).

The shared directory as a whole: `linux/pool/lifecycle_test.go` (against the model of the core:
delete with a member away, a crash between the registry and the journal and between a commit and
its record, restore cancelling a pending delete, a delete step never run in a live pool, restore
with a member away, name clash on restore, permanent delete with pending members, an unusable
catalog, rename with a pending member, add a member, bin groups and the restore conflict check,
the registry rebuild with mixed bin state, capacity numbers, the new check findings),
`linux/server/pool_lifecycle_test.go` (the same on the user API, the admin mirror, the admin API,
the bin and the daemon's share against the real core, plus: name reuse while a delete is pending,
STATE deleted then `rebuild` and `promote`, the service directory deleted and the registry
rebuilt, `needs_review` with "restore all" and "delete all", bin state changed by hand while the
daemon was down, access rules by id through rename, delete and restore), and
`linux/dav/pool_lifecycle_test.go` (the share through rename, delete and restore; a request under
a name the shared directory no longer has; a restored shared directory with a member still in the
bin). `linux/tests/nativedav/pool_lifecycle_test.go` runs the real `okdiskd`: a delete with a store
away, SIGKILL, the store back, a new daemon that finishes the delete before serving, then restore;
and a delete and a permanent delete each killed between their two member commits.

Transfers between directories and the upload group: `linux/pool` (`promote_test.go`: every rule
against a model of the core with real content hashes, a simulated kill at each point of each file,
verification mismatches, partial failures, all four combinations, lock order; `group_test.go`: the
pure placement tests of the group override), `linux/dav/pool_promote_test.go` (WebDAV `MOVE` and
`COPY` against the real core: promote of files and folders, destination rules, a store offline,
access rules, locks, a kill between copy and delete with the retry, a copy damaged on disk before
the read-back, the standalone server, `X-OkDisk-Group`), `linux/server/pool_promote_test.go` (the
same on the user API and the admin mirror, and shared to shared over the daemon's share) and `linux/tests/nativedav/pool_promote_test.go` (the
real `okdiskd`: `MOVE` and `COPY` over the wire, and a daemon killed with SIGKILL between "copied
and verified" and "source deleted", then the retry). The two together: a shared directory that
is deleted, under review, renamed, or restored with a member still in the bin, as source and as
destination (`TestTransferOnlyTakesLivePoolsThatAreWhole` in `linux/pool`,
`TestPromoteWebDAVOnlyTakesALiveSharedDirectoryThatIsWhole` in `linux/dav`,
`TestTransferOnlyTakesALiveSharedDirectoryThatIsWholeOnBothAPIs` in `linux/server`).

Lost and shrinking disks: `linux/pool/forget_test.go` and `drain_test.go` (against the model of
the core: the list written before the forget, every refusal, a daemon that dies at each hook
point of a forget and of a drain, a copy that lands after the daemon died, a copy that does not
verify, cancel at each point of a file, not enough room, placement during a drain, stems and
spill, a store that goes away, the member's bin), `linux/server/pool_disks_test.go` (the admin
routes against the real core: forget with the store directory renamed away, the returning disk
reported by the core's `check` and by `pool check` and served by nothing, a store kept because a
plain directory lives on it, crash and restart at every step of a forget and of a drain, drain
of one of three members with content, attributes and folders compared, cancel, refusals, writes
on the user API, the admin mirror and the share during a drain) and `linux/dav/pool_drain_test.go`
(WebDAV placement during a drain; a file in transfer served from exactly one member).
`linux/pool/drain_writes_test.go` has a write that meets a move left half done (settled first at
every point of the file, refused while a store of the move is away), a disk lost in the middle
of a drain forgotten, as the drained member and as the destination, and the reads that race with
a drain (the facts of the members and the hide filters taken as one state; a request that still
names a member that has left).
`linux/server/pool_disks_promote_test.go` (the transfers of "Moving and copying between
directories" during a drain, on the user API and over the daemon's share: a promote of the file
in transfer at every point, a copy of it, the refusal while the move cannot be settled, and
files and folders brought into the shared directory, none of which land on the draining member).
`linux/tests/nativedav/pool_disks_test.go` runs the real `okdiskd`: a drain stopped inside the
move of a file (and once inside the removal of the member), SIGKILL, and a new daemon that
settles the file and finishes; and the forget of a member whose store directory was removed,
killed between the core's commit and the registry's.

Members under the core's maintenance: `linux/server/pool_maint_test.go` (against the real core:
`check`, `repair` of each member and `cleanup` after a purge, with everything still served; a
member moved to a new store with `rebalance` through the admin API, `pools.json` unchanged and the
old store then taken away; a path live on two members, read from the lowest `seq` on both APIs
and the share and reported by `pool check`; a member dropped by hand with `dir-forget`, which
makes every route answer `500 member_error` until the daemon's forget). Rebuild and promote are in
`TestPoolIsServedAgainAfterStateIsLostRebuiltAndPromoted` above.

### Optional per-path attributes

Browse entries may include `attrs`: `mode` is an integer (ordinary `0777` bits), and
`atime`, `mtime`, and `ctime` are `{ "seconds": N, "nanoseconds": N }`. Mode and atime
may be absent. ctime is assigned by the core and is not settable. Folder entries
with a catalog row also expose `generation`.

- Conditional file `PUT` (`If-None-Match: *`, no idempotency key) accepts
  `X-OKDisk-Attrs`. `POST …/folders` accepts an optional JSON `attrs` string. In
  both cases attributes commit with creation, not in a follow-up operation.
- `POST /v1/dirs/<id>/attrs` takes `path`, `kind` (`file` or `folder`), optional
  `attrs`, optional integer `size` (files only), and optional positive integer
  `generation`. At least `attrs` or `size` is required. Size and attributes commit
  together. A generation mismatch returns HTTP 412 `not_sync`. GET on this route
  returns the usual 405 `method_not_allowed` and can be used as a capability probe
  before sending attributes to a daemon that may predate their support.
- Request `attrs` is the canonical decimal tuple `mode:atime:mtime`. `-1` leaves
  a field unchanged; `-2` requests server time (atime/mtime only). Nonnegative
  times are `seconds * 1000000000 + nanoseconds`, with seconds fitting uint32.
  For example, `"493:-1:1600123456123456789"` sets mode `0755` and the exact mtime.
  UID, GID, ctime and extra fields are not accepted. Range writes retain mode and
  atime and set a fresh mtime; plain whole-file PUT is replacement and continues
  to create without optional attributes.

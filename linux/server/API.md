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
| `MOVE` | `/<dir>/<path>` | `move` within one dir; `Destination` may point at a folder to move into it |
| `COPY` | `/<dir>/<path>` | `get` + `put` for files; collections are `501` |
| `LOCK`, `UNLOCK` | any | Exclusive locks with `opaquelocktoken:` tokens (Finder requires them); locking a name that does not exist yet is allowed |

Errors carry a short context message; WebDAV clients only look at the status code. The method
matrix above describes the Python backend; it is not a native parity claim.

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

## Client routes (user listener)

All bodies and results are JSON unless noted. `<dir>` is a 32-character lowercase hex id.

| Method & path | Body | Result (core command) |
|---|---|---|
| `GET /v1/health` | — | `{"ok":true}` |
| `GET /v1/dirs` | — | `{"dirs":[{"id","name","replicas","generation","state","latest_unknown"}]}` (from `status`; dirs in the bin are never listed) |
| `POST /v1/dirs` | `{"name","replicas"}` | `201` (`mkdir NAME R`) |
| `PATCH /v1/dirs/<dir>` | `{"name"}` | `200` (`dir-rename DIR NAME`) |
| `DELETE /v1/dirs/<dir>` | — | `200` (`dir-delete DIR`) |
| `GET /v1/dirs/<dir>/browse?path=P` | — | `{"dir","path","entries":[{"name","path","kind":"file"\|"folder","size"?}]}` (`browse DIR [PATH]`; leave `path` out or empty for the root) |
| `GET /v1/dirs/<dir>/capacity` | — | Six integer counters (see below) |
| `POST /v1/dirs/<dir>/folders` | `{"path"}` | `201` (`folder-create DIR PATH`) |
| `PATCH /v1/dirs/<dir>/folders` | `{"path","new_path"}` | `200` (`folder-rename DIR PATH NEWPATH`) |
| `DELETE /v1/dirs/<dir>/folders` | `{"path"}` (JSON body) | `200` (`folder-delete DIR PATH`, recursive) |
| `POST /v1/dirs/<dir>/rmdir` | `{"path"}` | `200` (`rmdir DIR PATH`, empty only) |
| `POST /v1/dirs/<dir>/move` | `{"path","new_path"}` | `200` (`move DIR PATH NEWPATH`) |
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
| `POST /admin/bin/restore` | `{"id"}` | `200` (`trash-restore ID`) |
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
| 503 + `Retry-After` | `replica_unavailable`, `replica_stale`, `insufficient_stores`, `locked`, `in_doubt`, `frozen`, `busy`, `timeout`, `listener_reconfigured`, `shutting_down` |
| 503 (no `Retry-After`) | `read_only`, `not_initialized`, `staging_unenforceable` |
| 500 | `corrupt`, `io_error`, `verification_failed`, `cli_bad_output`, `cli_failed`, … |

## Core CLI commands used

`status`, `register`, `unregister STORE_ID`, `mkdir NAME R`, `preflight DIR`, `list DIR`,
`put DIR PATH FILE [KEY]`, `put-if-absent DIR PATH FILE [VERIFIER]`,
`write-at DIR PATH OFFSET MAX_BYTES SCRATCH_DIR FILE`, `resize DIR PATH SIZE MAX_BYTES SCRATCH_DIR`,
`move DIR PATH NEWPATH`, `rmdir DIR PATH`, `get DIR PATH OUT`, `delete DIR PATH`, `dir-rename DIR NAME`,
`dir-delete DIR`, `folder-create DIR PATH`, `folder-rename DIR PATH NEWPATH`,
`folder-delete DIR PATH`, `browse DIR [PATH]`, `trash-list`, `trash-browse ID [PATH]`, `trash-restore ID`, `trash-purge ID`, `trash-empty`, and the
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

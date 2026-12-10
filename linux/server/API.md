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

## Client routes (user listener)

All bodies and results are JSON unless noted. `<dir>` is a 32-character lowercase hex id.

| Method & path | Body | Result (core command) |
|---|---|---|
| `GET /v1/health` | — | `{"ok":true}` |
| `GET /v1/dirs` | — | `{"dirs":[{"id","name","replicas","generation","state","latest_unknown"}]}` (from `status`; dirs in the bin are never listed). A shared directory appears once, with `"mode":"shared"` (see [Shared directories](#shared-directories-pools)) |
| `POST /v1/dirs` | `{"name","replicas"}` | `201` (`mkdir NAME R`) |
| `POST /v1/dirs` | `{"name","mode":"shared","stores"?}` | `201`: creates a shared directory (see [Shared directories](#shared-directories-pools)) |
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

## Shared directories (pools)

A **shared directory** keeps one copy of each file and spreads its files over several stores
(design: `linux/SHARED-MODE-PLAN.md`). Internally it is a set of ordinary `R=1` core directories,
one per store ("members"), named `.okdisk-pool/<pool id>/<seq>/<name>`. The daemon keeps the list
in `<service-dir>/pools.json` and presents the members as one directory. Its id has the shape of a
directory id (32 lowercase hex), so it is used in the same routes.

**This version serves reads, single-path writes and folder operations.** Creating a shared
directory, listing, browsing and downloading work, and so do upload (with every option of the plain
upload), overwrite, delete of a file, rename or move of a file, folder creation, attribute changes,
folder delete, `rmdir`, and folder rename or move, on the user API, the admin mirror and the WebDAV
share (which also has `COPY` of files). Operations that take a commit on more than one store run
through a journal (see "Folder operations and the journal"). Operations on the shared directory
itself (rename, delete) are still refused (below). Writing to a member directory with `okdiskctl`
by hand bypasses the rules below and is unsupported.

### Create

`POST /v1/dirs` (user API and `/admin/files` mirror, `201`) and `POST /api/dirs` (admin, `200`)
take `{"name": NAME, "mode": "shared", "stores": [STORE_ID, …]}`.

- `stores` is optional; without it every online store gets a member. `replicas` may be left out
  or be `1`. `"mode": "replicated"` (or no `mode`) creates a plain directory as before; `stores`
  is refused without `"mode": "shared"`.
- At least 2 stores, on at least 2 distinct filesystems (`insights` `fs_dev`), otherwise
  `503 insufficient_stores`. A chosen store that shares its filesystem with another store adds a
  `stores_share_filesystem` warning. Fewer than 2 requested ids, a repeated or malformed id:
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
  unavailable (its store is offline, or the member is not healthy in `status`); `latest_unknown`
  is then `true`. Plain directories are listed exactly as before and carry no `mode`.
- `GET /api/status`: `core.dirs` holds plain directories and one entry per shared directory (the
  fields above plus `stores`, `stores_online` and `writable`, which is `true` when every member is
  writable; with a member away the others still take new files). Member directories are
  moved out of `dirs`, `trashed_dirs` and `purged_dirs` into `core.pool_members`: the core's own
  object plus `pool`, `pool_name`, `seq`, `where` (`live`, `bin` or `purged`) and, for a directory
  with the reserved name that no registry entry claims, `"unregistered": true`. Maintenance
  (`/api/repair`, `/api/rebalance`) keeps working on member ids. `service.pool_registry` is
  `{"path","loaded"}` plus `"error"` and `"corrupt"` when the file could not be used;
  `service.pool_journal` describes the journal the same way (see "Journal file and admin view").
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
| `GET /v1/dirs/<pool>/capacity` | `501 not_supported` in this version |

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
   `IMG_1.CR3.xmp` belong together); else the member holding the most live files under the file's
   **folder** (with the pool setting `group_depth` N above 0: under the first N segments of the
   folder's path); else a member holding that folder explicitly; else the member with the most
   available bytes.
3. A member that is preferred but has no room is passed over (the file "spills"); a member that is
   offline is skipped, so uploads of new paths continue while a store is away.
4. A new folder is an explicit folder on one member, chosen by rule 2 without the stem. With the
   default `group_depth` 0 a new folder has no files yet, so it starts on the member with the most
   available bytes, and the files uploaded into it follow.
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
- There is no copy route on the files API, as for plain directories. The WebDAV share has `COPY`.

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

- Replay is driven by the steps (`action`, `args`, `ordered`), not by `kind`. Actions: `folder_delete`,
  `rmdir`, `folder_rename`, `file_delete`, `file_move`. An entry with an action this build does not
  know is kept as it is and reported as stuck.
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

`ok` is `true` when there are no findings and the walk was complete. Entries that only wait for a
store are counted in `waiting_ops` and are not findings. What a pending delete hides is not
compared. The walk costs one listing of all members per folder and stops after 50,000 folders
(`truncated`). While the registry or the journal cannot be loaded the answer is
`500 pool_registry_unavailable` / `500 pool_journal_unavailable`.

### Refused in this version

- Operations on the shared directory itself answer `403 pool_read_only` before any body is read:
  `PATCH` and `DELETE /v1/dirs/<pool>`. They come with the plan's Phase 4. Nothing is passed on to
  a member.
- The id of a member directory is not addressable on any files route (user API and admin mirror):
  `404 not_found`, whatever the method. That holds for every directory with the reserved name,
  whether the registry lists it or not (a member left behind by a failed roll-back, for example).
  If the catalog cannot be read to tell, the request is refused with that read's error.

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
  nothing. The shared directory itself is as immutable as any top-level directory (`403`).
- A move or copy between a plain directory and a shared one is `409`, like any move across
  top-level directories.
- Access rules name the shared directory's id (`acl[].dir`). Member ids are never matched: a rule
  naming one grants nothing.
- The standalone `okdisk-dav` has no registry and serves no shared directory; members stay
  invisible there too.

### Registry file

`<service-dir>/pools.json` is loaded when `okdiskd` starts and rewritten atomically when a shared
directory is created. Writes to files and folders never touch it: where a path lives is read from
the catalog on every request. A file that exists but cannot be used (unreadable JSON, unknown keys, an
unsupported version, invalid content) is **never overwritten**: the daemon logs the reason, reports
it in `GET /api/status` (`service.pool_registry`), serves no shared directory and answers
`500 pool_registry_unavailable` to a create request. Member directories stay hidden in that state
(they are recognised by their reserved name). Repair or remove the file by hand and restart.

`OKDISK_POOL_ALLOW_SHARED_FS=1` in the daemon's environment turns the distinct-filesystem
requirement of creation into a warning. It exists for tests and single-disk development machines;
such a shared directory loses everything with that one disk.

`OKDISK_POOL_RECONCILE_SECONDS=N` sets the interval of the reconciler's timer (default 30).
`OKDISK_POOL_TEST_PAUSE=POINT:N:MARKER` is a test hook: the daemon stops for good at the N-th
`before_commit`, `after_commit` or `after_record` of a journal step and creates the file MARKER,
so that a test can kill it exactly there. Never set it on a real service.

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
| 403 / 405 / 421 | `origin_not_allowed`, `cross_site_request`, `admin_header_required`, `pool_read_only` / `method_not_allowed` / `bad_host` |
| 404 | `not_found` |
| 409 | `exists`, `not_empty`, `is_directory`, `not_directory`, `conflict`, `idempotency_conflict`, … |
| 412 | `precondition_failed` |
| 411 / 413 / 415 / 507 | `length_required` / `too_large` / `unsupported_media_type` / `insufficient_storage`, `staging_limit`, `no_space` |
| 503 + `Retry-After` | `replica_unavailable`, `replica_stale`, `insufficient_stores`, `locked`, `in_doubt`, `frozen`, `busy`, `timeout`, `listener_reconfigured`, `shutting_down` |
| 503 (no `Retry-After`) | `read_only`, `not_initialized`, `staging_unenforceable` |
| 500 | `corrupt`, `io_error`, `verification_failed`, `cli_bad_output`, `cli_failed`, `member_error`, `pool_registry_unavailable`, `pool_journal_unavailable`, … |
| 501 | `not_supported` |

## Core CLI commands used

`status`, `insights`, `register`, `unregister STORE_ID`, `mkdir NAME R`, `mkdir NAME 1 STORE_ID` (one
per member of a shared directory), `preflight DIR`, `list DIR`,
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

# OKDisk

OKDisk keeps your files on several ordinary disks at once and checks that every copy is still
intact. It runs on Linux as two parts:

- **`okdiskctl`**, a C storage core (`linux/core/`) that writes, verifies, repairs and rebuilds the
  data, and
- **`okdiskd`**, a Go daemon (`linux/server/` and `linux/dav/`, standard library only, zero external Go modules) that embeds the Admin Web UI on `127.0.0.1`, serves the HTTP User API, and hosts the native WebDAV share in-process linked directly against `libokdisk.a`.

The daemon never touches storage itself: every operation is an `okdiskctl` call.

> OKDisk v2 has only been tested with injected faults on one host, not on real failing hardware
> ([known limitations](linux/FORMAT.md#9-known-limitations-honest-list)). Keep an independent copy
> of anything you put in it.

## What a store is

A **store** is an empty directory, usually the mount point of its own disk, that you register with
OKDisk. Registration writes a marker that binds the store to one catalog; after that, OKDisk owns
everything inside it. Do not edit store contents by hand.

- Files live in **dirs**. Each dir is pinned to **R** stores (its replica count) when it is created,
  and every file in it is written to all R of them. Inside a dir, paths are `/`-separated, so
  folders can be nested.
- File contents are stored by their SHA-256 and verified on every read. Each change is a new commit
  in the dir's history, replicated to all of its stores.
- The catalog (`STATE/okdisk.db`) records which version is current. If it is lost, it can be rebuilt
  from the stores alone.
- Stores on the same physical disk are allowed but give no real redundancy.

The full model and on-disk layout are in [`linux/FORMAT.md`](linux/FORMAT.md) §1–§2.

## macOS menu bar app

Build from a standalone clone with the Xcode Command Line Tools and Go 1.22+. The native C daemon
uses the vendored, SHA256SUMS-pinned OkCore 0.4.2 SDK under `third_party/okcore/<os>-<arch>/`
(override with `OKCORE_SDK=/abs/path` or `NATIVE_SDK=/abs/path`; see
[`third_party/okcore/README.md`](third_party/okcore/README.md) for pins and refresh instructions).
The menu bar app uses system Cocoa and ships self-contained native binaries (zero Python runtime or
Homebrew dylib dependencies). Build from the repository root:

```bash
make build                                  # dual-backend OKDisk Server.app (Go okdiskd + C okdisk-native)
open 'build/OKDisk Server.app'
```

`make build` detects the OS: it builds the dual-backend `OKDisk Server.app` on macOS, the server
helpers on Linux (`BACKEND=go` default), and reports an error on other systems. On macOS, use
`make build BACKEND=go` for an explicit Go-only bundle (no OkCore SDK required) or
`make build BACKEND=c` for an explicit C-only bundle (no Go required; uses the vendored in-tree SDK
by default, or pass `OKCORE_SDK=/abs/path` / `NATIVE_SDK=/abs/path` to override). Use
`make build-core` for just `build/okdiskctl` on either supported OS, or `make build-macos-server`
for the macOS app and its dependencies.

The locally signed bundle can be moved out of the checkout. It has its own `OKDiskServer`
executable and bundles and signs `okdiskctl`, `okdiskd` (Go), and `okdisk-native` (C) in
`Contents/Helpers` (with the Admin UI assets, HTTP User API, and WebDAV server embedded).

Look for the **drive icon** (OKDisk Server) in the menu bar. Hover over the icon to see the app
name, active backend, and service status. The app automatically starts its selected backend on
launch (defaulting to **Go (okdiskd)**). Once ready, choose **Open Admin UI** (127.0.0.1:8770) to
open the local site in your default browser. You can **Stop** and **Start** the service, or switch
between **Go (okdiskd)** and **C (okdisk-native)** from the **Backend** submenu at any time:

- The active backend is checkmarked in **Backend** and persisted per app state root in
  `~/Library/Application Support/OKDisk Server/backend` (mode `0600`, defaulting to `go`). Both
  backends share the exact same `state/` and `service/` directories, flags, and port without
  conversion.
- When the service is **running** (or starting), choosing the other backend prompts for restart
  confirmation, gracefully stops only the app's own daemon (`SIGTERM` with graceful wait), persists
  the selection, and starts the new backend; racing actions are disabled during the switch and
  errors are surfaced visibly.
- When the service is **stopped**, choosing the other backend saves the selection immediately
  without prompting and keeps the service stopped until you choose **Start**.
- In explicit single-backend builds (`BACKEND=go` or `BACKEND=c`), the unbundled backend item is
  disabled.

The browser action is enabled only after the app's own child is listening and has answered HTTP. A
busy port is reported, not adopted or stopped. **Stop** and **Quit** request graceful shutdown and
wait for the owned child to exit; if it has not exited after 40 seconds, the launcher terminates
only that child. Quit the normal way rather than Force Quit, which bypasses this cleanup. Use
**Show Service Log** to locate startup or shutdown errors.

On Start, the app uses its own private folder under `~/Library/Application Support/OKDisk Server`.
This does not reuse CLI `var/` state or the legacy app's data. To try a copy of the app safely
without touching its normal state, choose a free port and an unused scratch state root, for
example:

```bash
scratch=$(mktemp -d "${TMPDIR:-/tmp}/okdisk-menu.XXXXXXXX")
open -n 'build/OKDisk Server.app' --args --state-root "$scratch/server" --port 18770
```

For a manual check, Start, open the UI, Stop and Start again, then Quit while running. Verify the
browser action is disabled while stopped and the scratch port is closed after Quit. Delete the
scratch folder only after the app has quit. `make test-macos` builds the real bundle and checks
icon-only accessibility, icons, relocation, private state, busy ports, readiness, stop/restart and
failures with temporary folders and ports without opening the app. To run just the status button
check, use `make test-macos-menu`. [Packaged acceptance](macos-acceptance/README.md) separately
checks the signed bundle, verifies the embedded Admin UI and exercises file operations through the
User HTTP API against two scratch stores. `make test-macos-launcher` tests launcher behavior with
temporary stand-ins instead of the real backend.

### Mount OKDisk on another Mac or Linux machine

To mount OKDisk as a normal Finder/Explorer-style drive, start the **network share** under
**Admin UI → Sharing**. It is a WebDAV server (off by default, read-only unless you also allow
changes) that serves every live dir as a folder:

- **macOS:** Finder → Go → **Connect to Server…** → `http://<server-ip>:8773/` → Connect as Guest.
- **Linux (GNOME/KDE):** `gvfs-mount dav://<server-ip>:8773/`
- **Linux (davfs2):** `mount -t davfs http://<server-ip>:8773/ /mnt/okdisk` (add the share to
  `/etc/davfs2/secrets` if you want it mounted at boot).

Reads are re-verified against their SHA-256 like every other read, uploads become new versions, and
deletes move items to the recycle bin. A whole dir can never be deleted or renamed from the share.

There is deliberately no SMB server: macOS only runs SMB as a system-wide daemon with root over a
real filesystem tree, and OKDisk keeps content-addressed replicas instead of a tree. WebDAV is the
mountable protocol those clients speak natively, and it needs no extra privileges.

The WebDAV engine runs in-process inside `okdiskd` in pure Go stdlib linked directly against
`libokdisk.a` (with hardware-accelerated SHA-256 streaming). See the
[share API](linux/server/API.md#network-share-webdav) for details.
The share is plain HTTP without a login: bind it only to loopback or a trusted LAN address.

For standalone use (no `okdiskd`, admin UI, or service config), use a separate private store:

```sh
build/okdisk-dav --state /path/to/scratch/state --ctl build/okdiskctl \
  --host 127.0.0.1 --port 8773 --max-bytes 1073741824
```

It is read-only unless `--writable` is supplied. `--listen-fd` and `--control-fd` are only for
managed mode. Do not expose either mode to the public internet or an untrusted LAN.

Shared directories (single-copy directories spread over several stores, see
[`linux/SHARED-MODE-PLAN.md`](linux/SHARED-MODE-PLAN.md)) need `okdiskd`: the standalone
`okdisk-dav` has no pool registry, so it serves none and keeps their member directories hidden.

### Connect OKPhotos directly (no mount)

1. In **Admin UI → Sharing**, enable the existing **network share** on loopback or a
   **trusted LAN** address (default port `8773`). It is plain HTTP, with no TLS or login.
   Restrict access to trusted clients. Give the client `rw` on the target directory to
   initialize or modify a library; without ACLs, enabling writes affects every reachable client.
2. Choose an existing top-level directory or pool by its displayed share name. Create any
   prefix folder first. In OKPhotos use `okdisk://host:8773/Share[/prefix]`, for example
   `okdisk://192.168.1.10:8773/Photos/Family`. The brackets denote an optional part.
   Use the share port, not the admin or user API port. No second listener is needed.
3. Initialize a new root once or reconnect to the existing library with its original role.
   The service saves share settings in `service.json`. The library marker
   (`.okphotos/root.json`) and photos persist as ordinary OKDisk files, not in a mount or
   client cache. Disabling sharing stops access without deleting them.

WebDAV clients can still mount the same tree. Avoid editing the marker or changing library
files from another client during a sync. See the [direct API](linux/server/API.md#okphotos-direct-api)
for discovery, integrity checks, operations and errors.

#### Build and package the server

- **Development:** `make build-server` and `make run` build `okdiskctl`, `okdiskd`, and standalone
  `okdisk-dav` on either supported OS. Override `BUILD` for an isolated output directory.
- **Linux:** `bash linux/package-server.sh build/okdisk-server.tar.gz` (create `build/` first)
  creates a relocatable archive with `bin/okdiskctl` and `bin/okdiskd` (zero Python dependency).
  Build with Go 1.22+ (zero third-party Go modules; links against `libokdisk.a` and system SQLite).
- **macOS:** `make build-macos-server` builds and signs `okdiskd` (Go) and `okdisk-native` (C)
  beside `okdiskctl` in `Contents/Helpers` (or a single daemon with explicit `BACKEND=go` /
  `BACKEND=c`). All helpers link only against Apple system libraries, not Homebrew dylibs.

## Linux requirements

- Linux with `make`, a C11 compiler, SQLite development headers, and Go 1.22+ (zero external Go modules; no Python runtime required)

Go does not have to be on `PATH`: the build also looks in `/usr/local/go/bin`, `~/.local/go/bin`
and `~/.local/bin`, or pass `GO=/path/to/go`.

## Linux quick start

```bash
make build   # build/okdiskctl, build/okdiskd, and build/okdisk-dav on Linux
make test    # quick functional baseline (C core + Go server & WebDAV tests)
make run     # build, then start the daemon with its state in ./var/
```

`make test-integration` includes the real managed native WebDAV smoke tests in a normal server build.

### Choosing the Linux backend (`BACKEND=go|c`)

Both backends are kept. On Linux, `make build` takes `BACKEND=go` (the default, same outputs as
above) or `BACKEND=c` (the existing `make native` target: `build/okdisk-native`, no Go needed,
using the vendored OkCore 0.4.2 SDK under `third_party/okcore/<os>-<arch>/`, or explicit
`OKCORE_SDK` / `NATIVE_SDK`; see `native/README.md` and `third_party/okcore/README.md`):

```bash
make run                 # Go (default): build, then serve ./var/state on 127.0.0.1:8770
make run BACKEND=c       # C: the same state, service directory and port, no Go needed
make run                 # back to Go on the same data; no make clean, no conversion
make build BACKEND=c     # build and select only; OKCORE_SDK=/abs/path to override the vendored SDK
```

Or launch either built binary directly on the exact same state, service directory and port:

```bash
./build/okdiskd       --cli ./build/okdiskctl --state ./var/state --service-dir ./var/state.service --admin-port 8770
./build/okdisk-native --cli ./build/okdiskctl --state ./var/state --service-dir ./var/state.service --admin-port 8770
```

Stop the daemon with Ctrl-C before switching: both use the same lock, so only one runs at a time
(the second is refused with "already using"). `make run` accepts the usual `STATE=`,
`SERVICE_DIR=`, `ADMIN_PORT=` and `-j` for either backend, and runs `build/selected/okdiskd` with
exactly okdiskd's flags. On a first run either daemon creates the same fresh state and service
directory; the C one never converts or migrates a file and refuses (exit 2, nothing changed) a
service directory it cannot serve as it is, a foreign non-empty one, or a state directory that is
neither empty nor an OKDisk catalog (native/EXISTING.md "Same command line as okdiskd").

Each backend keeps its usual output paths. Only after a successful build is the stable path
`build/selected/` (relative symlink to `selected.d/<backend>/`: `okdiskd`, `okdiskctl`, `BACKEND`)
switched with one atomic rename; a failed build keeps the previous selection. Real files, foreign
links and symlinked `selected.d` directories are refused, never overwritten. An empty or unknown
`BACKEND` is an error. `make build` starts nothing. `make test-backend` (opt-in, scratch `BUILD`
and data only, 127.0.0.1) checks go -> c -> go switching, also with `-j`, then both daemons through
`make run` on one scratch state (C first -> Go -> C, Go first -> C, lock, busy port, foreign
directory). On macOS, `make build` / `make build-macos-server` defaults to bundling both Go
`okdiskd` and C `okdisk-native` in `OKDisk Server.app` (`BACKEND=both`, defaulting to Go at
runtime via the **Backend** submenu, using the vendored `third_party/okcore/<os>-<arch>/` SDK or
an explicit `OKCORE_SDK` / `NATIVE_SDK` override); explicit `make build BACKEND=go` (no
OkCore SDK) and `make build BACKEND=c` (no Go) build single-backend app bundles, while `make run`
keeps `BACKEND=go` (default, `build/okdiskd`) and `BACKEND=c` (`build/okdisk-native`).

**C backend limitations (Linux candidate, OkCore 0.4.2).** Go stays the default and the reference.
The C daemon takes okdiskd's flags and serves the same admin UI/API, `/v1` user listener and
WebDAV/OKPhotos share (reads and writes for both plain and shared directories, plus verified
`/v1/…/transfer` between shared and plain directories) on okdiskd's own state and service
directory (`--existing` opens only an existing one and never creates anything), with these precise
limits:

- **Shared directories over WebDAV/direct API and transfers:** writing inside a shared directory
  works over WebDAV (`PUT`, `MKCOL`, `DELETE`, `MOVE`, file `COPY`, `PROPPATCH` mtime, `LOCK` of an
  unmapped name) and the OKPhotos direct API (`init`, `mkdir`, `put`, `replace`, `rename`,
  `remove`, `rmdir`), matching `okdiskd` (including `405` for WebDAV `COPY` of a folder inside a
  shared directory). WebDAV `MOVE`/`COPY` *across* top-level directories with a shared directory on
  either side is refused (`405` after preconditions and lock checks; use `/v1/…/transfer` or the
  admin UI's "Move to another directory" instead). Share writes and `/v1/…/transfer` involving a
  shared directory probe every member per decision and hold the single in-process write lock
  (`a->data_mu`) throughout; PUT pre-check before the body is not done.
- **Upload and staging limits:** `service.json` `user_listener.max_upload_bytes` (default 1 GiB,
  configurable up to 1 TiB via the admin UI / `PUT /api/listener`) is preserved as saved and applied
  live across `/v1` and `/admin/files/v1` plain and pool file routes without closing or rebinding a
  running user listener on the same address. Effective single-file limits are bounded by
  `min(max_upload_bytes, --max-temp-bytes, OK_MAX_UPLOAD)` (and `guarded_write_limit` / capacity
  write-scratch by `--max-temp-bytes / 2` for 2× full-file PATCH staging). WebDAV and `/_okdisk/v1/`
  share staging shares the same `--max-temp-bytes` (default 8 GiB, clamped to `OK_MAX_UPLOAD`: 1 TiB
  on 64-bit OkCore 0.4.2, 1 GiB on 32-bit or 0.4.1) and `--disk-reserve` reservation budget with
  `/v1` and pool transfers; JSON routes keep their 64 KiB cap (1 MiB for direct `batch`). To stage
  files above 8 GiB (or full-file PATCH writes above 4 GiB), restart with a higher
  `--max-temp-bytes` in addition to raising `max_upload_bytes`.
- **OkCore host behaviour that differs from Go on the wire:** a foreign `Host` is `403` (Go `421`),
  Origin refusals read `forbidden`, a duplicated header (for example `X-OKDisk-Admin`) or two equal
  `Content-Length` headers are refused, replies carry OkCore's fixed security headers, a request
  with `If-Range` gets the whole file, `416` has no `Content-Range`, and the admin site sends no
  `Retry-After: 5` while shutting down.
- **Process-local state and startup:** WebDAV locks and dead properties are kept in memory and lost
  at restart (as Go); the write lock ordering admin, `/v1`, WebDAV and direct-API changes is
  in-process only; `--state` / `--service-dir` parents must already exist (no `MkdirAll`), and
  legacy service directories needing migration (`admin.token`, version 1 `service.json`, TLS keys)
  are refused (start `okdiskd` once to migrate first).
- The paired wire suite (`sh native/compat/wire/run.sh`) still reports differences and exits 1 by
  design; `native/compat/wire/README.md` lists each remaining one and its cause.

Open the admin UI at `http://127.0.0.1:8770/`. To use another state directory or port:
`make run STATE=/srv/okdisk/state ADMIN_PORT=8780` (add `BACKEND=c` for the C daemon).

## Setting up in the admin UI

The admin UI listens on `127.0.0.1` only. From another machine, use an SSH tunnel with the same port
(`ssh -L 8770:127.0.0.1:8770 server`), then open `http://127.0.0.1:8770/`.

| Section | Use it to |
|---|---|
| **Insights** | Explore interactive directory size charts, biggest items, store color assignments, and store fullness. |
| **Stores** | Register an empty disk or folder, check availability, or remove a store. |
| **Files** | Create dirs (replicated or shared), browse their nested folders and files, look after shared directories, and manage the bin. |
| **Maintenance** | Run check, repair, rebalance and cleanup, and recover the catalog from a candidate. |
| **API** | Turn the HTTP LAN API on or off and choose its address and port. |
| **Sharing** | Start a read-only or read-write WebDAV share and mount it on other computers. |
| **Logs** | Follow maintenance jobs and other operations. |

A typical first setup:

1. **Stores:** register two or more empty directories, ideally on different disks.
2. **Files:** create a dir and choose how many stores hold each file.
3. **API:** enable the listener on a LAN address so other machines can read and write files.
4. **Sharing:** optionally start a WebDAV share so other Macs and Linux machines can mount the dirs.
5. **Maintenance:** run **check** regularly. **Repair** fixes missing or damaged copies from good
   ones. **Cleanup** is planned first, then applied exactly as reviewed.

To remove a store, choose **Stores → Remove** beside it and confirm. Rebalance any active directories
assigned to that store, even if they contain no files. Restore directories still in the Recycle Bin
before rebalancing them, or permanently delete them. Verified, permanently deleted directory histories
do not block removal. Removing a store unregisters it from the catalog and discards unapplied cleanup
plans; it does not erase the disk.

**Deleting and retention.** Deleting a file, folder or dir through the UI or HTTP API moves it to the
bin. A folder goes in as one item with its live contents and previously deleted items from inside it.
Conflicting versions stay separate in the bin; nothing is overwritten. In the admin UI, open
**Files → Recycle bin** and click a deleted folder to browse its contents. **Restore folder** brings
back the grouped items. A deleted managed directory previews what will return to Files; its
separately deleted items return to the bin. Use **Delete permanently** for one item or **Empty
Recycle Bin** for everything. Both require confirmation and cannot be undone. Permanently deleting a
managed directory also deletes its separately binned items. This does not immediately reclaim disk
space: use **Maintenance → Cleanup** to reclaim storage no longer referenced. The client listener
cannot access the bin. Bin contents do not expire automatically. See the [bin API](linux/server/API.md#bin-admin-only) and
[retention rules](linux/FORMAT.md#4b-folders-the-bin-and-directory-rename-catalog-schema-v2).

**Shared directories.** A shared directory spreads its files over several disks to use their
combined space, and keeps **one copy** of each file. In **Files → New directory**, choose **Shared**
and tick the stores to use: every online store is ticked by default and at least 2 are needed.
Stores on the same filesystem are allowed (the list shows each store's free space and marks stores
that share a filesystem, which are one physical disk and fail together). Know what you are choosing:

- **A disk that dies takes its files with it.** The files on the other disks stay readable and the
  shared directory keeps taking new files. A damaged file is detected on read but cannot be
  repaired, because there is no second copy. Keep there only what you can afford to lose or still
  have elsewhere; put what must survive in a replicated directory.
- While a disk is offline, the files on it are still listed, marked **Unavailable**, and cannot be
  opened or changed until it returns. (They are listed on purpose: a sync tool would take a hidden
  file for a deleted one.)
- A file is stored whole on one disk, so it must fit on a single disk. The page of a shared
  directory shows both numbers: the space available in all and the largest file that still fits.
- New files spread over the disks, so the files of one folder end up on several of them. Each new
  file goes to one of the disks with the most free space (disks within 10% of each other share
  the files about evenly). Files whose names match up to the first dot (`IMG_1.CR3`, `IMG_1.xmp`,
  `IMG_1.jpg`) stay on one disk. Files already stored do not move.
- Renaming or deleting a folder takes one step per disk and is not atomic: another client can
  briefly see it half done. If a step cannot run (a disk is away, the service was stopped), it is
  finished automatically later. A half-finished rename blocks changes to that shared directory
  until then; reads go on.
- Every listing and every upload reads the catalog of each disk of the shared directory (one
  proof per disk, and placement facts for an upload): with a warm cache that is cheap, but it
  grows with the number of files on each disk, as every lookup in a plain directory does.
- Shared directories need `okdiskd`; the standalone `okdisk-dav` does not serve them. Their
  per-disk member directories are ordinary directories to `okdiskctl`: reading them is safe,
  writing to them by hand can put one path on two disks and is unsupported.
- Over WebDAV, `COPY` of a folder inside a shared directory is refused (`405`); copy its files, or
  use `MOVE`, which works for folders.

**Files → Shared** lists every shared directory with its state (OK, Degraded, In Recycle bin, Needs
review). Its page shows each disk (store, usage, online or offline, in the bin, missing), the
capacity, and the operations that are still pending, with the error of a stuck one; from there you
rename it, add a disk (no files are moved; new files go to the disk with the most room), delete it
and check it for problems. Deleting is scheduled: it disappears everywhere at once and goes to the
**Recycle bin** as one row, where it can be restored (under another name if its name was taken
meanwhile) or deleted permanently, which asks for an explicit confirmation. A folder deleted from
several disks is one row in the bin too, and a restore never overwrites or merges into what exists.
After the service directory was lost, a shared directory whose parts disagree is shown as **Needs
review** and stays hidden from clients until you choose **Restore all** or **Delete all**. In
Insights, the file browser and the access rules of the share a shared directory appears once; its
per-disk member directories are never listed. To keep something safe, use **Move to another
directory** on its row in the file browser and choose a replicated directory: the service copies
it, verifies the copy and only then removes the original.

**Disks of a shared directory.** To *grow* one, add a disk on its page; nothing moves, new files
go to the disk with the most room. To *replace a healthy disk*, use **Maintenance → Rebalance** on
its member (listed as "name · disk N"): the copy moves to the new store and nothing else changes.
To *shrink* one, or to give up a disk that is gone, use the buttons on that disk's row on the page
of the shared directory; each row offers only what fits that disk (the service decides which):

- **Drain disk**, for a disk that works: its files are moved to the other disks one at a time
  (placed like new files, see above; each file is copied, read back and verified, and only then
  removed from the disk), then the empty disk leaves the shared directory.
  Its store stays registered. Files stay readable and writable meanwhile, nothing new is put on that
  disk, and a drain carries on after a restart of the service. The row shows the progress (files and
  bytes moved and still to go, the file in transfer, why it waits or is stuck) and has **Cancel
  drain**: what was moved stays moved, the rest stays on the disk, which takes new files again. A
  drain is refused when the other disks have no room for the files (the message says how much is
  needed and how much there is), and while the Recycle bin holds items deleted from that disk:
  restore what you need first, or tick **Drain anyway** to delete them for good with the disk.
- **Forget disk**, only for a disk that is lost for good (its store is missing: its folder or its
  store marker is gone; the row says why the disk is offline): its files are given up. The service
  cannot tell an unplugged disk from a dead one, so this needs a confirmation, which says how many
  files are lost. Before anything changes, the service saves a list of the lost files (path, size
  and SHA-256 of each) in `<service-dir>/pool-lost/`; then it drops the disk from the shared
  directory and, where nothing else needs it, unregisters the store. The rest of the shared
  directory is served as before. Download the list from the page of the shared directory, or from
  **Files → Shared** under **Lists of lost files**, which keeps the lists of every shared
  directory. A disk that is offline but not missing (another disk mounted at its path, a damaged
  marker) is not forgotten, and a forgotten disk that is plugged in again is reported by **Check**
  and never brought back.

One drain or forget runs at a time per shared directory; a disk that is lost during a drain can
still be forgotten. Both are also admin API calls (`POST /api/pools/<id>/drain`, `…/forget`, see
[Taking a disk out of a shared directory](linux/server/API.md#taking-a-disk-out-of-a-shared-directory)).

**Recovery.** If the catalog is lost or damaged, use **Maintenance → Catalog recovery**: build a candidate
catalog from the stores (the live catalog is not touched), review it, then promote it. Promoting
backs up the current catalog first. Never restore `okdisk.db` by copying an old file; rebuild and
promote instead. See [`linux/FORMAT.md` §6](linux/FORMAT.md#6-db-less-rebuild-and-promotion).

## HTTP LAN API

Enable it under **API**. It is plain HTTP with JSON errors (`{"error": CODE, "message": …}`) and
never serves admin routes. See the [HTTP API reference](linux/server/API.md) for all routes,
listener settings (including upload limits), headers and errors.

| Method and path | Purpose |
|---|---|
| `GET /v1/health` | Liveness check |
| `POST /v1/dirs` | Create a dir: `{"name": "photos", "replicas": 2}` |
| `GET /v1/dirs/<id>/files` | List the files in a dir |
| `PUT /v1/dirs/<id>/files/<path>` | Upload a file (raw body, `Content-Length` required) |
| `GET /v1/dirs/<id>/files/<path>` | Download verified bytes |
| `DELETE /v1/dirs/<id>/files/<path>` | Delete a file (it goes to the bin) |

```bash
U=http://192.168.1.10:8771
curl -H 'Content-Type: application/json' -d '{"name":"photos","replicas":2}' $U/v1/dirs
curl -H 'Idempotency-Key: img-001' -T ./img.jpg "$U/v1/dirs/$DIR/files/2026/img.jpg"
curl -o img.jpg "$U/v1/dirs/$DIR/files/2026/img.jpg"
```

- **Uploads** may send `X-Content-SHA256` and an `Idempotency-Key`. Retrying with the same key is
  safe. A `503 in_doubt` answer means: run repair, then retry with the same key.
- **Downloads** are re-hashed before they are sent. Check two headers, each sent as `1` only when it
  applies:
  - `X-OKDisk-Degraded`: the bytes are correct, but at least one copy was missing or unreadable.
    Run check and repair.
  - `X-OKDisk-Latest-Unknown`: the bytes are a verified version, but the server could not prove
    that no newer version or deletion exists. Do not treat it as the latest version.
- **`503`** with `Retry-After` is temporary (a store is offline, the service is busy). A catalog
  that is provably older than the stores is refused with `409 conflict` until it is rebuilt and
  promoted.

The precise semantics of each field are in [`linux/FORMAT.md` §4a](linux/FORMAT.md#4a-catalog-proof-and-read-currency).

## Running as a service

Build with `make build-server` (or use the packaged binaries) before starting the daemon.

```bash
build/okdiskd --state /var/lib/okdisk/state \
  --service-dir /var/lib/okdisk/service --cli /opt/okdisk/build/okdiskctl
```

| Option | Default | Meaning |
|---|---|---|
| `--state DIR` | (required) | Catalog state directory, passed to `okdiskctl --state` |
| `--service-dir DIR` | `<state>.service` | Daemon settings, temp files and recovery candidates; must not overlap `--state` |
| `--cli PATH` | `build/okdiskctl` | Core CLI binary |
| `--admin-port N` | `8770` | Admin UI port on `127.0.0.1` |
| `--cli-timeout S` | `3600` | Maximum seconds per CLI call |
| `--max-transfers N` | `8` | Concurrent uploads and downloads |
| `--max-temp-bytes N` | 8 GiB | Temp space reserved by in-flight transfers |
| `--disk-reserve N` | 256 MiB | Free space to keep on the temp filesystem |
| `--shutdown-grace S` | `30` | Seconds to let in-flight work finish on `SIGTERM` |

A minimal systemd unit:

```ini
[Service]
User=okdisk
ExecStart=/opt/okdisk/build/okdiskd \
  --state /var/lib/okdisk/state --service-dir /var/lib/okdisk/service \
  --cli /opt/okdisk/build/okdiskctl
Restart=on-failure
UMask=0077

[Install]
WantedBy=multi-user.target
```

## Documentation

- **Using OKDisk:** model, store layout and write protocol in [`linux/FORMAT.md`](linux/FORMAT.md)
  §1–§4; check, repair, rebalance and cleanup in [§5](linux/FORMAT.md#5-maintenance).
- **Restoring:** DB-less rebuild and promotion in [§6](linux/FORMAT.md#6-db-less-rebuild-and-promotion).
- **Safety:** what is and is not guaranteed in [§9](linux/FORMAT.md#9-known-limitations-honest-list).
- **CLI contract:** every `okdiskctl` command and error code in [§7](linux/FORMAT.md#7-cli-contract).
- **Shared directories:** the design and its as-built notes in
  [`linux/SHARED-MODE-PLAN.md`](linux/SHARED-MODE-PLAN.md); the behaviour (create, list, read,
  writes placed by path, folder delete and rename through a journal, the shared directory as a
  whole: rename, delete into the bin, restore, permanent delete, adding a store, capacity; and
  taking a disk out: forgetting a lost disk, draining a disk) in the
  [service API](linux/server/API.md#shared-directories-pools). The admin site covers all of it
  (see "Shared directories" under [Setting up in the admin UI](#setting-up-in-the-admin-ui)).
- **Moving between directories:** a file or folder is moved or copied to another top-level
  directory on the server (copy, verify, then delete the source), for example picks from a shared
  directory to a replicated one: WebDAV `MOVE`/`COPY` and `POST …/transfer`, in the
  [service API](linux/server/API.md#moving-and-copying-between-directories-server-side-promote).
- **Testing:** [§8](linux/FORMAT.md#8-tests) and the evidence in [`linux/testing/`](linux/testing/),
  starting with [`INTEGRATION.md`](linux/testing/INTEGRATION.md).
- **OkCore Insights pilot (opt-in):** a C/OkCore read-only Insights page over a scratch fixture,
  separate from the daemon: [`pilot/README.md`](pilot/README.md) (`make okcore-check`).

## Tests and durability gates

`make test` is a quick functional baseline: C core unit/CLI tests and Go server + WebDAV tests
against the real core (including folders, range downloads, PATCH, attributes, admin bin, jobs,
listener lifecycle, and in-process WebDAV). It says nothing about durability.

The strict gates use scratch directories only and exit nonzero on any failure:

| Target | Runs | Evidence |
|---|---|---|
| `make durability-fault` | the fault matrix, media, catalog-proof, interaction and STATE-DB fault suites | [`FAULTS.md`](linux/testing/FAULTS.md), [`MEDIA-FIX.md`](linux/testing/MEDIA-FIX.md), [`CATALOG-FIX.md`](linux/testing/CATALOG-FIX.md) |
| `make journal-recovery` | `SIGKILL` inside SQLite transactions | [`JOURNAL-FIX.md`](linux/testing/JOURNAL-FIX.md) |
| `make daemon-lifetime` | daemon signal, drain and shutdown races | [`JOURNAL-FIX.md`](linux/testing/JOURNAL-FIX.md) |
| `make crash-matrix` | the full crash matrix, `CRASH_REPS` times (default 2) | [`CRASH.md`](linux/testing/CRASH.md) |
| `make durability-gate` | `make test` plus all of the above, `GATE_REPS` times | [`INTEGRATION.md`](linux/testing/INTEGRATION.md) |

The 30-minute HTTP soak (`go run -C linux ./tests/soak/cmd`) runs separately; see
[`HTTP-SOAK.md`](linux/testing/HTTP-SOAK.md). The `Makefile` header lists every target.

The admin UI has a browser pass of its own, outside `make test`:
`node linux/tests/admin_ui_visual.cjs OUTDIR` drives the real pages in Chromium against a fixture of
the admin API, checks the requests, keyboard focus and page overflow at desktop and phone widths, and
writes screenshots to `OUTDIR` (`--shared-only` runs the shared directory flows alone). It needs
Playwright and a Chromium build, which are not shipped: point `PLAYWRIGHT_MODULE` and `CHROMIUM_PATH`
at installed ones (see the script header).

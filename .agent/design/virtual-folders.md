# Virtual Folders

> **M3–M5 status:** on-demand mounts have superseded the mirrored-directory "local mount" described
> below. Since M3, `mount` is a REAL WebDAV filesystem (`/sbin/mount_webdav -S` against a loopback DAV
> gateway, no initial copy); since M5 a long-lived **mount broker** owns the sessions and the mounts
> survive the initiating CLI/app. The mirrored behavior below is retained ONLY as the explicitly named
> **legacy mirror** (`mirror-mount`/`mirror-watch`/`mirror-unmount`/`mirror-mounts`), and
> `IMPLEMENTATION_TICKETS.md` is the authoritative execution plan. See "## On-demand mounts" at the
> bottom of this file for the current design.

Virtual folders are OKDisk's **live, replicated folder** primitive — a complement to the rsync-style
backup of source folders. Where a backup converges a source folder into per-destination `tree/`
mirrors on a schedule, a virtual folder is a real folder on disk that is kept consistent across
destinations **synchronously, on every write**.

## What a virtual folder is

A virtual folder named `<name>` is a real directory at `<destRoot>/virtual/<name>/` on a **primary**
destination, with optional **replicas** at the same relative path on other destinations.

- **The folder on disk is the source of truth.** There is **no per-file database** and **no mirror
  pass**. Folder-level config (name, primary store, replica stores, timestamps) lives in the local
  DB's `virtual_folders` table; the payload is the files themselves.
- **Primary.** The source of truth. Chosen deterministically at creation as the smallest online store
  ID. **Reads always come from the primary.** A write fails if the primary is offline.
- **Replicas.** Every store that holds a copy, *including* the primary (`replicaStoreIDs`). At creation
  the folder is pinned to up to `--replicas N` online stores (a shortfall is allowed and later reported
  by skipping).

## Replica semantics (writes fan out)

Every mutating operation — `writeFile`, `mkdir`, `delete`, `rename` — fans out **synchronously** to the
primary plus every **online** replica:

- Each target is applied **atomically** (tmp + rename + fsync) after relative-path validation, while
  holding the destinations' exclusive `.okdisk.lock` files (so virtual-folder mutations serialize with
  other OKDisk writers on the same destinations).
- **Offline non-primary replicas are skipped and reported** in the operation result
  (`skippedOfflineStoreIDs`) rather than failing the whole operation ("skip + report").
- The primary always participates; if it is offline the operation fails.

Reads (`readFile`, `listTree`) come from the **primary** only.

## On-disk layout

```
<destRoot>/virtual/<name>/            # content directory (the source of truth on the primary)
<destRoot>/virtual/<name>.virtual.json  # self-describing marker, a SIBLING of the content dir
```

The marker is written **beside** the content directory (never inside it), mirroring the `folder.json`
marker pattern used by backups — so `listTree`/`readFile` never see it, and a lost local database can be
rebuilt by scanning destinations. Markers are written atomically on every pinned store at creation.

## Local mount (mirrored directory, write-through)

Real FUSE is impractical in OKDisk's sandboxed environment, so a **local mount** is a real directory
that mirrors the virtual folder and stays in sync:

- **Mounting** (`mount <name> --at <path>`) requires an absent/empty directory and does an *initial
  sync* — a full copy of the tree from the primary into the mount directory.
- **Write-through**: every mutating operation through the mount is applied to the primary + online
  replicas via `VirtualFolderManager` **first**, and only then mirrored into the mount directory. If the
  fan-out fails, the mount directory is left untouched — it can never diverge ahead of the source of
  truth.
- **Reads** are served from the local mount directory.
- **Unmount** empties the mount directory (its contents are removed; the directory itself is kept,
  FUSE-like); nothing is pending at unmount because every write is synchronous write-through.

Because the core mount registry is in-memory and a CLI command is short-lived, the CLI persists a tiny
mount registry (`okdisk-vfolder-mounts.json`, beside the DB) so separate invocations can re-attach a
mount (`attachExisting`) for write-through file operations.

## Live sync (direct filesystem operations propagate)

Write-through only covers operations made *through the mount API*. To make a mounted folder **behave
like a real folder**, each mount also runs a **live-sync watcher** that propagates DIRECT changes —
anything created/pasted/edited/deleted/renamed in the mount directory by Finder, the terminal, or any
app — to the primary + replicas automatically.

- **Watcher.** A single recursive **FSEvents** stream per mount (`kFSEventStreamCreateFlagFileEvents`,
  on a private serial queue). FSEvents is the right tool on macOS: one kernel-managed stream watches
  the whole tree with no per-file descriptors and coalesces bursts via its `latency` parameter. The
  watcher only needs to know *that* something changed — it re-snapshots the tree and diffs.
- **Debounce / coalesce.** Activity is settled (`settleDelay` after the last event) before propagating,
  so editor atomic-save `tmp + rename` sequences and multi-file pastes apply as one settled batch, not
  a storm of intermediate events. The transient tmp file never reaches the replicas.
- **Diff-based propagation.** The watcher keeps a `baseline` snapshot (the mount-dir state known to be
  in sync). On settle it diffs `baseline` → current and applies the ordered batch: deletes deepest-first
  (redundant descendants of a deleted directory dropped), then directory creates, then file
  creates/updates (a file is "changed" when kind/size/mtime differ). A rename surfaces as
  delete + create, which is identical on the replicas. Symlinks are not propagated (matching the
  remote initial-sync behavior). On success `baseline` adopts the new state and the status is `saved`.
- **Finder junk is propagated too.** `.DS_Store`, `.localized`, and similar files a real folder
  accumulates are treated like any other change and replicated — deliberately: the mount behaves like
  a real folder, and filtering them would let the mount and the replicas diverge. (Tests use temp dirs
  with no Finder involvement, so this adds no test noise.)
- **No feedback loops.** Changes OKDisk itself makes must not re-propagate:
  - *Initial sync* — the watcher starts only AFTER the initial sync, with `baseline` = the synced tree.
  - *Unmount emptying* — the watcher is stopped (and any in-flight propagation drained) BEFORE the
    mount directory is emptied, so the emptying's deletes are never fanned out.
  - *Write-through mirror* — each mount API op calls `absorbPaths` **synchronously** after mirroring,
    folding the mirrored paths (and ancestors/descendants as appropriate) into `baseline`. This targeted
    absorption is race-free: a concurrent genuine user edit still shows up as a diff and propagates.
- **Remote mounts.** The same watcher drives a `RemoteVirtualFolderPropagator` that sends each change
  to the server over the LAN; the server performs the primary + replica fan-out.
- **Errors never crash the watcher.** A failed propagation (e.g. the primary offline) sets the `error`
  status and schedules a retry; offline non-primary replicas are skipped + reported by the manager as
  usual. A recovered destination is picked up automatically.
- **Sync status.** Each mount exposes an observable `VirtualFolderSyncStatus`:
  `idle` / `syncing(pendingCount)` / `saved(timestamp)` / `error(message)`. The app's Virtual Folders
  tab shows it per mount as the "saved" marker ("Syncing… N pending" → "✓ All changes saved"); native
  Finder copy progress comes free because the mount is a real folder.

Because a watcher needs a long-lived process, the CLI exposes `watch <name> --at <path>`: it mounts and
runs the watcher in the foreground (like `serve`) until SIGINT/SIGTERM, then unmounts. The short-lived
one-shot CLI commands run with live sync off (write-through only). The app enables live sync for every
mount it creates.

## LAN server / client

A `VirtualFolderServer` exposes a `VirtualFolderManager` over TCP using a small JSON-RPC wire protocol
(Network.framework `NWListener`, 4-byte length-prefixed JSON frames, **no auth**). Each connection is
handled on its own serial queue and dispatched synchronously to the manager, whose operations already
fan out to the primary + replicas under the destination locks — so the server adds no new concurrency
hazards.

A `VirtualFolderClient` speaks the same protocol over a single connection (request/response correlated
by id). A **remote mount** (`RemoteVirtualFolderMountManager`) is the network analogue of the local
mount:

- **Mounting** does an initial sync over the LAN (`listTree`, then `readFile` per regular file).
- **Write-through** sends each mutation to the server first (which fans out to primary + replicas),
  then mirrors it into the local mount directory.
- **Reads** are served from the local mount directory.

In the CLI, `serve [--port N]` runs the server in the foreground (port 0 picks a free port and the bound
port is printed; SIGINT/SIGTERM stop it cleanly). Client mode offers `connect`, `remote-mount`,
`remote-unmount`, and `remote-mounts`. The CLI's remote mount is **sync-only**: the server performs the
replica fan-out for writes, and a client re-syncs (remote-unmount + remote-mount) to observe server-side
changes. Remote write-through fan-out is exercised at the API level by `OKDiskCoreTests`
(`testVirtualFolderRemoteMountOverLAN`).

## On-demand mounts (M3–M5; supersedes the legacy mirror above)

An on-demand mount is a **real WebDAV filesystem** (uppercase `-S` `mount_webdav`, loopback DAV
gateway, no initial tree copy). M3 added the mount session + foreground CLI; M4 added the LAN RPC
backend; **M5 added the long-lived broker**:

- **Broker.** `OKDiskMountBroker` is the sole owner of background DAV gateways, caches, RPC clients,
  and mount sessions. The CLI/app talk to it over a private per-user Unix-domain control socket
  (`<db-dir>/okdisk-vfolder-broker.sock`, mode 0600, 4-byte-BE-length + JSON frames; methods
  `ping`/`mountLocal`/`mountRemote`/`unmount`/`list`/`doctor`/`shutdown`). Lifecycle changes are
  serialized in an actor. Registry v3 entries add broker PID/start time (identity, never PID alone),
  socket path, backend kind/identity, and skipped replicas.
- **Reconciliation.** On startup the broker validates every entry against PID + process start time,
  the control-socket path, the capability hash of the live mount source, and `getmntinfo`; it prunes
  dead-owner entries whose mount is gone, marks dead-owner-but-still-mounted filesystems `stale` for
  `unmount --force`, and never kills a reused PID.
- **Stop order invariant (T3.1).** Unmount (and poll the mount table) BEFORE stopping any gateway.
  Broker shutdown and app quit unmount every session first; the app never terminates a gateway under
  a live mount.
- **`/Volumes` fallback (macOS 26.4+).** `--actual-path direct|volumes|auto`; `volumes` mounts under
  `/Volumes/OKDisk <name>[-N]` and symlinks the requested path (symlink removed only after unmount,
  and only while it points at the volume). Interactive; needs a logged-in GUI session.
- **Doctor.** `mount-doctor` reports broker/helper presence, OS version, GUI session, path
  ownership/emptiness, direct-path policy, server reachability/auth, and stale mounts.

The legacy mirror types remain explicitly named (`MirroredVirtualFolderMount*`, `mirror-*` commands)
for migration only; a type or command named simply "mount" means the on-demand WebDAV mount.

## CLI surface (`okdisk-vfolder`, product `OKDiskVirtualCLI`)

Global options: `--config <path>` (anchor for the local DB + mount registry), `--json`.

- Destinations: `dest-attach <path>`, `dest-list`, `dest-remove <path>`
- Virtual folders: `add <name> [--replicas N]`, `list`, `remove <name>` (deletes the folder and its
  data on every destination: content dir + marker removed on the primary and every online replica
  under the destination locks, offline non-primary replicas skipped + reported, then the DB row is
  dropped; a local-mount registry entry, if any, is unmounted/emptied first)
- Local mounts: `mount <name> --at <path>`, `unmount <name>`, `mounts`,
  `watch <name> --at <path>` (mount + run the live-sync watcher in the foreground)
- File ops (through a local mount; fan out to primary + replicas):
  `write <name> <rel> (--text <s> | --from <file> | --stdin)`, `read <name> <rel>`, `ls <name>`,
  `mkdir <name> <rel>`, `rm <name> <rel>`
- LAN server: `serve [--port N]`
- Client mode: `connect <host> --port N`,
  `remote-mount <name> --at <path> --host <h> --port N`, `remote-unmount <name>`, `remote-mounts`

## Testing

- **Unit/integration (API):** `OKDiskCoreTests` covers creation/listing, write fan-out to all replicas
  on disk, mkdir/rename/delete propagation, reads-from-primary, `listTree` hiding the marker,
  offline-replica skip + offline-primary failure, name/path validation, delete (DB row gone, content
  dir + marker removed on every destination, offline replica skipped + reported, offline primary fails
  leaving everything intact, delete-again throws), local-mount initial sync +
  write-through + reads + unmount-empties-dir + double-mount rejection, the LAN server's RPC surface and
  error propagation, and remote mount over LAN (sync + fan-out to primary + replicas).
  **Live sync** is covered by writing/deleting/renaming DIRECTLY into a mounted directory with plain
  `FileManager` operations (not the mount API) and asserting the changes land on disk in the primary +
  all replicas: direct write/mkdir propagation, direct delete + rename, debounce/coalescing of an
  atomic-save `tmp + rename` and a multi-file burst (the transient tmp never reaches the replicas),
  no-feedback-loop quiescence after a write-through op, observable `syncing → saved` status
  transitions, and remote-mount live sync over localhost. Tests poll with a timeout (no fixed sleeps).
- **End-to-end (real CLI):** `scripts/e2e-virtual-folders.sh` builds `okdisk-vfolder` and drives the
  real binary on localhost through the local-mount flow, the LAN server/client flow, a
  **live-sync flow** — a background `watch` process whose mount directory receives direct shell
  writes/mkdirs/deletes that are asserted on disk in the primary + all replicas — and a **delete
  flow** — `remove <name>` through the real CLI with the content dir + marker asserted absent on every
  destination root and `list` no longer showing the folders. Run it directly:

  ```bash
  ./scripts/e2e-virtual-folders.sh
  # In a sandbox where SwiftPM's own sandbox is blocked:
  OKDISK_BUILD_FLAGS="--disable-sandbox" ./scripts/e2e-virtual-folders.sh
  ```

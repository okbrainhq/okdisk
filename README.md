# OKDisk

OKDisk is a SwiftPM implementation of a reliable, rsync-like folder backup/restore system for macOS,
built around a single local SQLite database and ordinary destination folders.

## Architecture (local DB redesign)

OKDisk is reduced to its rsync-like core:

- **One local database is the only state.** `okdisk.db` (SQLite) knows the destinations, source
  folders, replica pinning, schedules, and run history. There is no per-destination event log, no
  replay, and no cross-destination coordination.
- **Destinations hold only payloads + tiny markers.** Each replica is a plain mirror at
  `data/hosts/<hostname>/<folder_id>/tree/`, with a self-describing `folder.json` marker as a sibling
  of `tree/`.
- **Backup converges source → tree.** Size+mtime fast path, full-hash fallback, atomic tmp+rename,
  delete propagation. An offline pinned destination is skipped and reported (`destination_missing`),
  never blocking the rest of the backup.
- **Verify is a deep backup** (`useFastPath: false`): one hashing pass that both detects and repairs
  drift.
- **Lost DB? Rebuild from disk.** `rebuildDatabaseFromDestinations()` reconstructs folders and pins by
  scanning the destinations' `folder.json` markers.

State model: a destination is simply `online` or `offline`. The redesign removed conflict detection,
reconciliation, compaction, the repair operation, and the JSONL metadata log entirely.

## What is implemented

- `OKDiskCore` — `LocalStore` (SQLite), destination store initialization, rsync-style `tree/`
  mirroring (`FileMirror`), `folder.json` markers, backup/restore/verify/prune, rebuild-from-destinations,
  and the in-process scheduler.
- `OKDiskService` / `OperationCoordinator` — one protocol-shaped async service surface that serializes
  mutating jobs for menu bar/CLI callers.
- `OKDiskApp` — native SwiftUI menu bar app that starts the engine, exposes the XPC status endpoint
  (`com.okdisk.service.xpc`), and provides dashboard tabs for status, destinations (incl. **Rebuild
  from Destinations**), folders, restore, and recent activity.
- `OKDiskCoreTests` / `OKDiskE2ETests` — executable temp-folder test runners covering backup,
  incremental mirroring, restore scopes, verify-as-deep-backup, fault recovery, offline-destination
  handling, orphan-sweep prune, deterministic replica pinning, rebuild-from-markers, and config
  isolation.
- `OKDiskVirtualCLI` (`okdisk-vfolder`) — a dependency-free CLI for **virtual folders** (see below):
  destination setup, virtual-folder lifecycle, on-demand WebDAV mounts via the long-lived mount
  broker (with a `--foreground` inline mode), `mount-doctor`, legacy mirror mounts, and a LAN
  server/client for mounting a folder hosted on another machine.
- `OKDiskMountBroker` — the long-lived on-demand mount broker: owns every background DAV gateway,
  cache, RPC client, and mount session; serves a private per-user control socket to the CLI and the
  app; reconciles the persisted registry on startup (PID + start time + mount-table validation, never
  PID alone); unmounts everything before exiting.

## Virtual Folders

A **virtual folder** is a real folder on disk at `<destRoot>/virtual/<name>/` on a PRIMARY
destination (the source of truth), with optional **replicas** at the same path on other destinations.
Unlike a backed-up source folder, there is **no per-file database and no mirror pass** — the folder on
disk *is* the source of truth.

- **Replica semantics.** Every mutating operation (`write`/`mkdir`/`rm`/rename) fans out
  **synchronously** to the primary plus every *online* replica, each applied atomically (tmp + rename +
  fsync) under the destinations' `.okdisk.lock`. Offline non-primary replicas are skipped and reported,
  never failing the whole operation. **Reads always come from the primary.**
- **On-disk layout.** Content lives at `<destRoot>/virtual/<name>/`; a self-describing
  `<destRoot>/virtual/<name>.virtual.json` marker is written as a **sibling** of the content dir (never
  inside it, so listings never see it). Folder-level config lives in the local DB's `virtual_folders`
  table; the primary is chosen deterministically (smallest online store ID).
- **Local mount.** `mount <name> --at <path>` creates a local mirror directory (initial sync from the
  primary) and registers it. File operations through the mount are **write-through**: they fan out to
  the primary + replicas FIRST, then mirror into the mount dir, so the mount can never diverge ahead of
  the source of truth. `unmount` keeps the directory and its content.

### On-demand mounts (M3–M5)

An **on-demand mount** is a *real WebDAV filesystem* — `/sbin/mount_webdav -S` against a loopback
DAV gateway — with **no initial copy**: `ls` issues PROPFIND only, and opening a file GETs only that
file. Since M3, `mount` (and `remote-mount`) mount the virtual folder for real:

- **Broker-owned (M5, default).** `mount <name> --at <path>` (no `--foreground`) hands the mount to the
  long-lived **`OKDiskMountBroker`** process and returns — the mount survives the CLI. The broker owns
  every background DAV gateway, cache, RPC client, and mount session, and serves a private
  per-user control socket (`<db-dir>/okdisk-vfolder-broker.sock`, mode 0600) that the CLI and the app
  talk to. On startup it reconciles the persisted registry against PID + process start time, the
  capability hash of the live mount source, and the kernel mount table — stale entries are pruned,
  dead-owner-but-still-mounted filesystems are reported for `unmount --force`, and a reused PID is
  never killed or trusted. SIGINT/SIGTERM (or the app quitting) unmounts every session **before**
  stopping any gateway.
- **Foreground (M3 inline).** `mount ... --foreground` keeps the original behavior: this CLI process
  owns the gateway until Ctrl-C/SIGTERM, then unmounts before gateway teardown.
- **`unmount <name> [--force]`** asks the broker to unmount (unmount FIRST, poll the mount table, then
  gateway teardown); when the broker is dead it falls back to the direct M3 path, so stale mounts stay
  cleanable. **`mounts [--verbose]`** lists sessions via the broker (requested path reported separately
  from the discovered actual path — macOS may append `-1` under `/Volumes`).
- **`mount-doctor [--at <path>] [--host <h> --port N] [--token-file <path>]`** reports broker
  presence/alive, `/sbin/mount_webdav` presence, OS version, active GUI session, path
  existence/ownership/emptiness, RPC server reachability/auth, mount records, and stale mounted
  filesystems.
- **`/Volumes` fallback (macOS 26.4+).** `--actual-path direct|volumes|auto` chooses the placement
  (`auto` is the default: direct unless the requested path already lives under `/Volumes`). On macOS
  26.4+ a direct custom mount path may be denied or prompt: `volumes` mounts under
  `/Volumes/OKDisk <name>[-N]` and exposes the requested path as a **symlink** (removed only after the
  volume is unmounted, and only when it still points at that volume). This fallback is interactive and
  needs a logged-in GUI session.
- **Legacy mirror.** The pre-M3 copy-on-mount behavior remains available, explicitly named:
  `mirror-mount` / `mirror-watch` / `mirror-unmount` / `mirror-mounts` (see below). A type or command
  named simply "mount" always means the on-demand WebDAV mount.

- **Delete.** `remove <name>` deletes the folder and its data on every destination: the content dir and
  its `<name>.virtual.json` marker are removed on the primary and every *online* replica (offline
  non-primary replicas are skipped and reported), then the DB row is dropped. In the app, a mounted
  folder cannot be deleted (the Delete button stays disabled until you unmount it); the CLI's `remove`
  auto-unmounts (empties + deregisters) any local mount before deleting.
- **LAN server/client.** `serve [--port N]` exposes the folders over TCP (JSON-RPC, length-prefixed
  frames, no auth). From another config/machine: `connect <host> --port N` lists the server's folders,
  and `remote-mount <name> --at <path> --host <h> --port N` does an initial sync over the LAN. The CLI's
  remote mount is **sync-only** — the server performs the replica fan-out for writes; a client re-syncs
  (remote-unmount + remote-mount) to observe server-side changes. (Remote write-through fan-out is
  covered at the API level by `OKDiskCoreTests`.)

```bash
okdisk-vfolder --config /tmp/vf/config dest-attach /tmp/vf/dest1
okdisk-vfolder --config /tmp/vf/config add notes --replicas 2
okdisk-vfolder --config /tmp/vf/config mount notes --at /tmp/vf/mnt            # broker-owned (M5)
okdisk-vfolder --config /tmp/vf/config mount notes --at /tmp/vf/mnt --foreground  # M3 inline
okdisk-vfolder --config /tmp/vf/config mounts --verbose
okdisk-vfolder --config /tmp/vf/config mount-doctor --at /tmp/vf/mnt
okdisk-vfolder --config /tmp/vf/config unmount notes
okdisk-vfolder --config /tmp/vf/config mirror-mount notes --at /tmp/vf/mnt-mirror  # legacy
okdisk-vfolder --config /tmp/vf/config write notes hello.txt --text "hi"
okdisk-vfolder --config /tmp/vf/config remove notes
okdisk-vfolder --config /tmp/vf/config serve --port 9555
okdisk-vfolder --config /tmp/vf2/config remote-mount notes --at /tmp/vf2/mnt --host 127.0.0.1 --port 9555
```

## Scripts

```bash
./scripts/build.sh          # builds OKDisk-Dev.app
./scripts/build.sh --prod   # builds OKDisk.app
./scripts/run.sh            # opens the dev menu bar app
./scripts/test.sh           # runs tests and builds the dev app
./scripts/test-e2e.sh       # runs just the E2E suite
./scripts/e2e-virtual-folders.sh   # end-to-end test of virtual folders via the real CLI
./scripts/e2e-virtual-mounts.sh    # REAL WebDAV mount e2e (interactive macOS session; M3+M5 broker phases)
```

`e2e-virtual-folders.sh` builds `okdisk-vfolder` if needed, then drives the real binary on localhost
through the local-mount flow, the LAN server/client flow, a live-sync flow, and the delete flow,
asserting on CLI output and on-disk state in the primary + all replicas. Set
`OKDISK_BUILD_FLAGS="--disable-sandbox"` if SwiftPM's own sandbox is blocked in your environment (e.g.
some CI/agent sandboxes); it is empty by default.

## Programmatic smoke flow

```swift
// The local database (okdisk.db) is created beside `configPath`.
let service = OKDiskService(configPath: "/tmp/okdisk/state/config", environment: .test)
try await service.attachDestination(.init(rootPath: "/tmp/okdisk/dest-a"))
try await service.attachDestination(.init(rootPath: "/tmp/okdisk/dest-b"))
let folder = try await service.addFolder(.init(sourcePath: "/tmp/okdisk/src/Documents", replicaCount: 2))
let backupID = try await service.startBackup(folderID: folder.folderID)
let verifyID = try await service.startVerification(.init())   // deep backup: detects + repairs drift
```

`configPath` is only an anchor for locating the local database, which lives beside it
(`<dir>/okdisk.db`); the retired `destinations.json` is no longer written. Payloads are mirrored
under `data/hosts/<hostname>/<folder_id>/tree/` on each destination, with a `folder.json` marker as a
sibling of `tree/`.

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

No CLI is included yet.

## Scripts

```bash
./scripts/build.sh          # builds OKDisk-Dev.app
./scripts/build.sh --prod   # builds OKDisk.app
./scripts/run.sh            # opens the dev menu bar app
./scripts/test.sh           # runs tests and builds the dev app
./scripts/test-e2e.sh       # runs just the E2E suite
```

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

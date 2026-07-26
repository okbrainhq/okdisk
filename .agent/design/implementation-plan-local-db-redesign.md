# Implementation Plan — Local DB Redesign (Simplified rsync-like Core)

> Status: **approved direction, not yet implemented**. This document supersedes the
> multi-destination log-coordination design (§9 of `design-spec.md`) and the related
> implementation plans wherever they conflict. The file-mirroring, atomic-write, and
> restore sections of `design-spec.md` remain authoritative.

## 1. Goal

Reduce OKDisk to its rsync-like core:

- A local database knows: destinations, source folders, replica settings, schedules, run history.
- Backup = mirror each source folder into `tree/` on its assigned destinations (size+mtime fast path, hash fallback, atomic tmp+rename, delete propagation). **This already works — keep `FileMirror.swift` almost as-is.**
- Destinations hold only payload trees + tiny self-describing marker files. No JSONL event log, no replay, no cross-destination coordination.
- If the local DB is lost, it can be rebuilt by scanning the destinations.

Explicitly removed: per-destination `okdisk.metadata.jsonl`, state signatures, conflict
detection (healthy/stale/diverged/corrupted), reconciliation, compaction, metadata-log
stats, and the repair operation (re-running backup self-heals a mirror).

## 2. Target architecture

```
LOCAL (per Mac, one file):
  ~/Library/Application Support/OKDisk/<env>/okdisk.db     ← SQLite, the ONLY state
    (dev env: .agent/data/okdisk.db as today for config)

DESTINATION (per attached disk/folder):
  <dest>/okdisk.store.json                                 ← identity guard (unchanged)
  <dest>/data/hosts/<hostname>/<folder_id>/tree/           ← plain mirror (unchanged)
  <dest>/data/hosts/<hostname>/<folder_id>/folder.json     ← NEW: self-describing marker
```

- `folder_id = sha256(hostname + "|" + sourcePath)` — unchanged.
- Destination state is now just `online` / `offline`. No other states exist.
- Only the local app ever writes to destinations, so last-write-wins is sufficient; there are no conflicts by construction.

## 3. Local database schema (SQLite)

One DB replaces: `destinations.json`, `ScheduleLogStore`'s SQLite, and the entire JSONL log system.

```sql
CREATE TABLE destinations (
  store_id      TEXT PRIMARY KEY,        -- UUID from okdisk.store.json
  root_path     TEXT NOT NULL UNIQUE,
  attached_at   TEXT NOT NULL            -- ISO-8601 UTC
);

CREATE TABLE folders (
  folder_id         TEXT PRIMARY KEY,    -- sha256(hostname|sourcePath)
  source_path       TEXT NOT NULL,
  excluded_patterns TEXT NOT NULL DEFAULT '[]',   -- JSON array
  replica_count     INTEGER NOT NULL DEFAULT 1,
  schedule          TEXT NOT NULL DEFAULT '{"kind":"disabled"}', -- JSON
  created_at        TEXT NOT NULL,
  updated_at        TEXT NOT NULL
);

-- Which stores currently hold this folder's replica (the pinning).
CREATE TABLE folder_replicas (
  folder_id  TEXT NOT NULL REFERENCES folders(folder_id) ON DELETE CASCADE,
  store_id   TEXT NOT NULL REFERENCES destinations(store_id) ON DELETE CASCADE,
  PRIMARY KEY (folder_id, store_id)
);

-- Informational history only; never used to derive state. Replaces ScheduleLogStore.
CREATE TABLE runs (
  id           TEXT PRIMARY KEY,
  kind         TEXT NOT NULL,            -- backup | restore | verify | prune | rebuild
  trigger_kind TEXT,                     -- manual | scheduled
  folder_id    TEXT,
  started_at   TEXT NOT NULL,
  finished_at  TEXT,
  outcome      TEXT,                     -- succeeded | failed | cancelled
  summary_json TEXT                      -- BackupRunSummary / error message
);
```

Notes:
- All state is derivable by reading these tables directly — no replay, no compaction.
- `runs` is purely diagnostic; prune old rows opportunistically (e.g. keep last 500) with a plain `DELETE`, no ceremony.
- Migration from the current prototype is **not required** — existing config can be recreated, and old destination trees are adopted via the rebuild tool (§6). Do not build a migrator.

## 4. Marker file spec (`folder.json`)

Written atomically (tmp + rename) **after** each successful mirror of a folder to a store, as a *sibling* of `tree/` — never inside it, so restore/verify never see it:

```json
{
  "version": 1,
  "folder_id": "d087a62a…",
  "source_path": "/Users/x/Music",
  "hostname": "Aruns-MacBook-Pro",
  "excluded_patterns": [".git", "node_modules"],
  "replica_count": 2,
  "last_synced_at": "2026-07-26T04:30:00Z"
}
```

Also write/refresh the marker on `addFolder`/`updateFolder` if the destination is online (cheap), so markers exist even before the first backup.

## 5. Core flows (engine changes)

### 5.1 Attach destination
Unchanged behavior (create/read `okdisk.store.json`, register in `destinations` table), minus any log initialization. Then: **adopt pass** — scan for `folder.json` markers; for any `folder_id` already in the local DB whose `folder_replicas` includes this store, nothing to do; orphans are ignored until `prune` (§5.6).

### 5.2 Add / update / remove folder
- `addFolder(request)`: insert into `folders`; **pick replica stores immediately** = up to `replica_count` online destinations (deterministic: sort by `store_id`, take first N; or keep the existing random choice — deterministic is easier to test), insert into `folder_replicas`, write markers.
- `updateFolder`: update row; if `replica_count` increased, pin additional online stores; if decreased, unpin extras (their trees become orphans → prunable). Update markers on next sync.
- `removeFolder`: delete row (+ cascaded replica pins). Ask caller whether to delete trees; if yes, delete `tree/` + `folder.json` from each pinned store; if no, they become orphans (prunable later).

### 5.3 Backup (manual or scheduled)
For each folder (or the requested one), for each pinned store:
1. Store offline → record `destination_missing` in the run summary; continue with other stores. **No blocking.**
2. `FileMirror.mirrorSource(...)` — unchanged (fast path size+mtime, tmp+rename, deletes).
3. On success, rewrite `folder.json` marker (atomically) with fresh `last_synced_at`.
4. Insert a `runs` row.

If a pinned store was removed from the app entirely, its row in `folder_replicas` is already gone (cascade) — the tree on that disk is an orphan.

Replica shortfall handling (fewer online stores than `replica_count`): report `insufficient_replicas` in the summary, do not fail the backup, do not re-pin automatically. Re-pinning only happens via `updateFolder` or an explicit future "rebalance".

### 5.4 Restore
Unchanged: pick any **online pinned** store holding the folder (prefer… any; trees are identical mirrors), `FileMirror.copySubset` to a timestamped output dir, never overwrite without confirmation. The full/subfolder/single-file scopes stay — they are cheap filters on top of `copySubset`.

### 5.5 Verify = deep backup
`verify(folderID?)` is implemented as **backup with `useFastPath: false`** (the flag already exists in `FileMirror`). One pass both detects and fixes drift. No compare/issue-report pipeline. `runs` row with `kind = verify`.

### 5.6 Prune = orphan sweep
For each online destination, list `data/hosts/<hostname>/*/`. A folder dir is an **orphan** if its `folder_id` is not in `folder_replicas` for this store. Return the list (with sizes, marker info if present); on confirmation, delete `tree/` + `folder.json`. This replaces today's log-driven prune and also covers trees left behind by `removeFolder`.

### 5.7 Scheduler
Behavior unchanged (interval/daily per folder, disabled by default), but storage moves into the `runs` table and `folders.schedule`. **Delete `ScheduleLogStore` / `ScheduleLog.swift` entirely** (including the HMAC-ish integrity checking — overkill for a local diagnostic log).

## 6. Rebuild tool ("Rebuild local DB from destinations")

Service method `rebuildDatabaseFromDestinations()` + a button in the Destinations window:

1. Confirm with the user that the current DB will be replaced (or: only run when DB is empty/missing — simplest: allow both, always confirm).
2. For each attached destination root (re-attach by scanning `okdisk.store.json` if the `destinations` table is empty):
   - Scan `data/hosts/<this-hostname>/*/folder.json`.
   - For each marker: upsert into `folders` (latest `last_synced_at` wins if two destinations disagree) and insert the pin into `folder_replicas`.
3. Markers from *other* hostnames are shown in the summary as "belongs to another Mac" — not imported.
4. **Legacy fallback (one small concession):** if a tree dir has no `folder.json` but has an old `okdisk.metadata.jsonl`, parse just the latest `folder.upsert` event to recover `source_path`/`excluded_patterns`/`replica_count`. This adopts pre-redesign backups. If neither exists, list as unknown orphan.

Edge cases: a folder whose source path no longer exists locally → import anyway, mark `source_missing` at next backup; user can remove it.

## 7. Deletion list (the point of the redesign)

| Remove | Where |
|---|---|
| JSONL log write + replay | `Engine.swift` (`appendMetadataEventLocked`, `loadState`, reference-selection, sync_run.start/end events), `Metadata.swift` (whole file) |
| Conflict detection + reconcile | `Engine.stateConflicts`, `confirmUpdateDestinationsToLatest`, `DestinationStateConflict`, blocking preflights; GUI `ConflictList` + conflict notifications |
| Compaction + log stats | `Engine.startCompaction`, `compactMetadataLogs`, `metadataLogStats`, `CompactReport`; GUI `MetadataLogHealthCard`, `MetadataLogStatRow` |
| Repair operation | `Engine.startRepair` + GUI entry points (document: "re-run backup") |
| `ScheduleLog.swift` | merged into `runs` table |
| `destinations.json` config | replaced by DB (keep env-based path resolution helper) |
| Operation kinds | drop `repair`, `reconcile`, `compaction` from `OperationKind` |
| Fault injection | **keep** (test-only, tiny) — retarget to marker-write failures |

Keep untouched where possible: `FileMirror.swift`, `okdisk.store.json` handling, locking (flock per destination), progress reporting, restore window.

## 8. Phased working order

Each phase must build and pass tests before moving on. Run `./scripts/test.sh`.

**Phase 1 — Local DB + marker writes (additive)**
- New `LocalStore.swift`: SQLite open/migrate, CRUD for the four tables.
- Engine reads/writes folders+destinations+replica pins through the DB instead of `destinations.json`.
- Backup writes `folder.json` markers (atomic) after each successful mirror.
- Keep old log writing temporarily if it makes the phase smaller — it gets deleted in Phase 2 anyway.
- Acceptance: all existing backup/restore E2E tests pass with config served from the DB; markers appear on destinations.

**Phase 2 — Delete the log machinery**
- Remove everything in the §7 deletion list above the scheduler row.
- Engine state derivation becomes: destination online/offline + DB lookups.
- GUI: remove Conflicts tab, log-health cards, compaction/repair/reconcile buttons.
- Acceptance: test suite green after deleting log-related tests; app builds; manual smoke: backup → quit → relaunch → status correct.

**Phase 3 — Prune as orphan sweep + scheduler merge**
- Implement §5.6 prune; move schedule storage into DB; delete `ScheduleLog.swift`.
- Acceptance: orphan detection test (remove folder keeping data → prune lists it → confirm → gone); schedule tests pass against `runs` table.

**Phase 4 — Rebuild tool + verify-as-deep-backup**
- Implement §6 (with legacy `okdisk.metadata.jsonl` fallback) and §5.5.
- GUI: "Rebuild from Destinations…" button; Verify button calls deep backup.
- Acceptance: E2E — backup 2 folders to 2 destinations, delete the DB, rebuild → folders + pins restored, source paths correct; verify detects+fixes a corrupted payload file.

**Phase 5 — Docs + test cleanup**
- Rewrite `design-spec.md` (or write `design-spec-v2.md`) to match; update `README.md`, retire conflicting implementation plans.
- Prune test suite to the new surface; keep fault-injection tests aimed at marker-write and mirror failures.
- Acceptance: `./scripts/test.sh` green; docs describe what the code does.

Out of scope (do not build): XPC listener removal, CLI, multi-host support, rebalancing, per-folder destination allowlists. Keep the existing in-process service + coordinator as-is.

## 9. Testing strategy updates

- Port the valuable existing E2E scenarios: basic backup, incremental mirror, deletes propagate, restore scopes, fault mid-backup recovery, multi-destination with one offline (`destination_missing` instead of conflict flow).
- New tests: marker written/updated; orphan sweep; rebuild from scratch (incl. legacy-log fallback); replica pinning stability across runs; replica_count increase/decrease re-pinning.
- Delete tests for: conflicts, reconcile, compaction, log stats, repair-as-separate-op, schedule-log integrity.
- Keep the executable-test-runner pattern (XCTest is unavailable — see project tricks).

## 10. Expected result

- `Sources/` shrinks from ~7,000 to roughly **2,500–3,000 lines**.
- Mental model: *"the DB says what should be where; `tree/` is the truth; backup converges them; markers let you rebuild the DB."*

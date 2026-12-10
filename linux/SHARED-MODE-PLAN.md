# Shared mode (pooled, single-copy directories): implementation plan

Status: every phase of §5 is built and on `main`. Phase 0: explicit placement in `mkdir`.
Phase 1: the `linux/pool` package, the bridge probe and listing, creating and listing shared
directories, member hiding, reads. Phase 2: single-path writes placed by path on the WebDAV share,
the user API and its admin mirror, serialised by one mutex per pool. Phase 3: folder delete,
`rmdir`, folder rename and move and a file move over a file on another disk, through the
pending-operation journal with its reconciler and hide filters, plus `pool check`. Phase 4: pool
rename, scheduled delete, restore, permanent delete, adding a disk, the bin (mapping, grouping,
restore conflict check), capacity, the admin views, the comparison of the registry with the
catalog at start, the rebuild of a lost registry, and the admin UI for all of it. Phase 5: the
core's `dir-forget` (`FORMAT.md` §4b, "Forgetting a lost directory") and, in the daemon, "forget
lost disk" and "drain disk" on the admin API, and their admin UI (the buttons on each disk's row
of a shared directory, the progress and cancel of a drain, the lists of lost files). Phase 6:
server-side promote (WebDAV `MOVE`/`COPY` across top-level directories and `POST …/transfer` on
the user API and the admin mirror) and `X-OkDisk-Group`. What the service does is
described in `linux/server/API.md` ("Shared directories (pools)", "Moving and copying between
directories") and in the README. The "As built" notes under each phase in §5 record where the
code differs from the text above them; what a phase left for a later one was picked up there,
apart from the limits those notes name (for example `COPY` of a collection inside a shared
directory is still `405` on WebDAV). The tests ran on Linux only: macOS runs the same `okdiskd`
and has no code of its own for shared directories, but no run there is recorded. The
real-process tests in `linux/tests/nativedav` are not part of `make test` and are run by hand.
Every statement about existing code in §1 to §4 was checked against the tree at `d367d49` when the
plan was written; where a later phase changed what they describe, the text says so. The
placement probe was measured (§7).

## 1. Goal

Add a second kind of top-level directory, a **shared directory** (internally a **pool**):

- each file has **one copy**, on one disk;
- the files of one shared directory are **spread over several disks**, so it can use their combined
  capacity;
- losing a disk loses only the files on that disk; the rest stay readable and the pool stays
  writable;
- related files land on the same disk, chosen **from the file's path** (same folder, same filename
  stem), so no client has to send tags.

Intended use: bulk raw photos. Picks get moved to a normal replicated directory; the rest stay in
the pool, where occasional loss is acceptable.

### Non-goals

- No striping, parity or erasure coding. One file lives on one disk.
- No change to the core write protocol, commit record format, fences, proof, repair, rebalance,
  cleanup or rebuild (`FORMAT.md` §3 to §6).
- No atomic cross-disk folder operations. A folder rename or delete that spans disks is one commit
  per disk (accepted by the owner).
- No parallel write speed-up. Writes stay serialised by `STATE/okdisk.lock` (`FORMAT.md` §9).
- Standalone `okdisk-dav` does not serve pools in this plan (see §3.9).

## 2. Approach

A pool is a set of ordinary **R=1 core directories, one per disk** ("members"). The Go daemon
presents them as one tree and decides which member receives each new file. The core keeps treating
every member as a normal directory, so check, repair, cleanup, rebuild and rebalance work per member
without changes.

```
client view            daemon (new pool layer)              core (unchanged model)
/raw/shoot-a/IMG1.CR3  -> member on disk A   ->  R=1 dir ".okdisk-pool/<pool>/1/raw" on store A
/raw/shoot-a/IMG1.xmp  -> member on disk A   ->  same dir
/raw/shoot-b/IMG9.CR3  -> member on disk B   ->  R=1 dir ".okdisk-pool/<pool>/2/raw" on store B
```

Two rules hold the design together:

1. **Resolve, then delegate.** For any single-file operation the pool layer only answers "which
   member directory?" and then calls the existing handler with that member's `dir_id`. Upload
   options (idempotency keys, offset patches, attributes), verified reads and range reads are reused
   as they are.
2. **One path, one member.** A logical path is live on at most one member, and a path is never a
   file on one member and a folder on another. The pool layer enforces this before every write.

## 3. Design

### 3.1 Core change: explicit placement in `mkdir`

`op_mkdir` (`linux/core/ops.c:730`) always picks the stores itself (distinct filesystem, then least
loaded). A pool needs a member on one specific store, so:

- extend the command to `mkdir NAME R [STORE_ID...]` (`linux/core/cli.c:25`);
- when store ids are given: exactly R ids, no duplicates, each registered and online, otherwise
  `invalid_argument` / `not_found` / `replica_unavailable`; skip the automatic choice;
- with no ids the behaviour is unchanged.

The commit record already carries `stores`, so the record format, the proof and rebuild are
untouched. This is the only core change needed for Phases 1 to 4.

### 3.2 Pool registry (daemon state)

New file `<service-dir>/pools.json`, written with `AtomicWrite` (`linux/server/config.go:76`).

```json
{"version": 1, "pools": [{
  "id": "<32 hex>", "name": "raw", "created": 1765324800,
  "state": "live",                      // live | deleted | purging | needs_review
  "deleted_at": null,
  "settings": {"group_depth": 0, "reserve_bytes": 1073741824},
  "next_seq": 3,
  "members": [{"seq": 1, "dir_id": "<32 hex>", "state": "active", "trash_id": ""},
              {"seq": 2, "dir_id": "<32 hex>", "state": "active", "trash_id": ""}]
}]}
```

- **Pool id** has the same shape as a directory id (32 lowercase hex), so existing routes and ACL
  rules that take a directory id accept it.
- **Member store** is not stored. It is read from `status.dirs[].stores`, so a `rebalance` of a
  member needs no registry update.
- **Member directory name** is `.okdisk-pool/<pool_id>/<seq>/<pool name>`. The name contains `/`,
  so the WebDAV root listing already skips it (`linux/dav/core_bridge.c:249`) and no DAV path can
  address it. The embedded pool name exists only so the registry can be rebuilt (§3.8). Pool names
  are limited to 180 bytes.
- The daemon refuses user directory names that start with `.okdisk-pool/`
  (`handleMkdir`, `handleRenameDir` in `linux/server/files.go`, `apiMkdir` in
  `linux/server/admin.go`).
- Pool names and plain directory names share one namespace. Creation and rename check both. If a
  clash is found at load time (someone used `okdiskctl` by hand), the pool is served as
  `<name>~<first 8 of pool id>` and a warning is logged.

### 3.3 Pending-operation journal

New file `<service-dir>/pool-ops.json`: one entry per multi-member operation that has not finished
on every member.

```json
{"id": "<32 hex>", "kind": "folder_delete", "pool": "<id>", "args": {"path": "shoot-a"},
 "created": 1765324800,
 "steps": [{"dir_id": "...", "state": "done", "trash_id": "..."},
           {"dir_id": "...", "state": "pending"}]}
```

- The entry is written **before** the first member commit and updated after each one.
- A reconciler replays pending steps at daemon start, and whenever a member's store changes from
  offline to online (poll `status` on a timer, default 30 s, and before serving any request that
  touches a member with pending steps).
- Replays are idempotent. The core has no idempotency for tree commands (`FORMAT.md` §9), so a step
  that answers `not_found` on replay is recorded as done.
- **Do not reuse `JobManager` for this.** It runs one job at a time and marks a job that was running
  at restart as failed instead of resuming it (`linux/server/jobs.go:117`). The journal is separate;
  completed and stuck entries should be shown under Logs.
- A pending delete step carries a **hide filter**: `(member, path prefix)`. Entries of that member
  under that prefix are not served. The filter cannot hide new files, because the member is offline
  for as long as the step is pending.

As built (Phase 3), the entry is a little richer than the sketch above: every step names its
`action` and `args` and may carry `hide`, and the entry says whether its steps are `ordered`, so
that replay never has to look at `kind`. The exact format is in `linux/pool/journal.go` and
`linux/server/API.md`; the differences from this section are listed under "Phase 3" in §5.

### 3.4 Placement by path

A pure function in the new package (§4), fully unit-tested without a core:

```
place(pool settings, path, size, members[], facts) -> member | error
```

`facts` come from one probe (§3.5). Steps, first match wins:

1. **Existing path.** The path is live on a member: use that member (overwrite in place). If that
   member is unavailable: `503` with `Retry-After`. Never write it elsewhere.
2. **Conflict check.** Any member has a folder at the path, or a file at an ancestor of the path:
   `409`, same rule the core applies inside one directory (`FORMAT.md` §4b, "Tree model").
3. **Filename stem.** Stem = file name up to its first `.` (a name starting with `.` is its own
   stem). `IMG_1234.CR3`, `IMG_1234.xmp`, `IMG_1234.CR3.xmp` and `IMG_1234.JPG` share a stem. If a
   member holds a live file with the same stem in the same folder and has room, use it.
4. **Folder group** (only with `group_depth = N > 0` or the `X-OkDisk-Group` header). Group
   folder = the first N segments of the parent path (so a whole shoot tree can be one group). Use
   the member with the most live files under the group folder that has room. If none holds files
   there but one holds the explicit folder, use that one. With the default `group_depth = 0` this
   step is skipped: the files of a folder spread over the members (changed 2026-12-10; it used to
   keep each parent folder on one member).
5. **Spread.** Among the online, writable members with room, those within 10% of the most
   available bytes; of those, the one a hash of the file's folder and stem picks (rendezvous
   hashing over the member dir ids). Similar disks share new files about evenly, and the files of
   one stem pick the same member even when they arrive together.
6. **Spill.** If the chosen member lacks room, fall to step 5. If no member has room: `507`.

Details:

- "Has room" means `available_bytes - reserve_bytes >= size`. Available bytes per store come from
  `insights` (`linux/core/capacity.c`, `stores[].available_bytes`). The upload size is known at
  commit time on both surfaces, because the body is fully received before the commit.
- Unavailable members are skipped in steps 3 to 5, so uploads continue while a disk is offline;
  such files may land away from their group.
- Ties in steps 1 to 4 are broken by member `seq`; step 5 is a pure function of the path and the
  members. The result is deterministic.
- "Same disk" is best effort, not a guarantee (a full disk forces a spill).
- A file renamed or moved stays on its member; it is not migrated to match its new folder.
- `MKCOL` of an empty folder creates the explicit folder on the member chosen by steps 4 to 5
  (step 5 hashes the folder's path).

### 3.5 Pool probe (bridge)

Add one read-only function to the WebDAV C glue, `linux/dav/core_bridge.c` (this is the daemon's
bridge, not the storage core), exported through `linux/dav/core.go` for both surfaces:

```
okd_dav_pool_probe(state_dir, member_ids[], n, rel_path, stem_prefix, group_prefix, json_out)
```

In a single catalog open it returns, per member:

- `proven`: `proof_dir(PROOF_READ)` succeeded with the index verified and the head proven (the same
  test `okd_dav_lookup` uses at `core_bridge.c:293`);
- `unavailable`: the proof was uncertain (store offline). Facts below are then read from the index
  and flagged unproven;
- `error`: the proof failed hard (`conflict`, `corrupt`). Operations touching this member fail
  closed;
- `kind_at_path` (none / file / folder), with size, sha256, generation and mtime for a file;
- `file_at_ancestor`, `stem_files`, `group_files`, `explicit_group_folder`.

The index key is `(dir_id, path)`, so the stem and group facts are range scans:
stem `[folder/STEM., folder/STEM/)` plus a point lookup of `folder/STEM`; group
`[group/, group0)`. Cap the group count (for example `LIMIT 1000`), because only the largest holder
matters.

A second function returns the merged children of a folder across members for listings, with each
child tagged by member and availability.

**Using unproven index rows.** Today a directory whose only store is offline is not served by WebDAV
at all (`503`). In a pool, rows of an unavailable member are used for two things only: refusing
writes to paths that exist there, and listing them as unavailable. Bytes are never served from an
unproven member.

### 3.6 Behaviour of each operation

| Operation | Pool behaviour |
| --- | --- |
| List / browse / `PROPFIND` | Union of all members. Folders merge. Files on an unavailable member are **listed** (name, size, mtime from the index) and reads of them return `503` + `Retry-After`. HTTP and admin browse add `"available": false` per entry and `degraded`, `unavailable_members[]` at the top. |
| Read (`GET`, range) | Resolve member, delegate. Unavailable member: `503`. |
| Upload (`PUT`, patch, attrs) | Probe, place (§3.4), delegate with the member `dir_id`. |
| Delete file | Resolve member, delegate. One bin item. |
| Rename / move file | Same member `move` (no copy). If the destination exists on another member and overwrite is allowed: journal, bin the destination, then move. |
| Create folder | Explicit folder on one member (§3.4). `exists` if any member has it. |
| Delete folder | Journal; `folder-delete` on each member that holds part of it. Unavailable members stay pending behind a hide filter. |
| `rmdir` (only if empty) | Check emptiness across all members first; if an unavailable member holds live files there, `503`. |
| Rename / move folder | Journal; per-member `folder-rename`. **Refused with `503` if any member holding part of the folder is unavailable**, because new files could be written under the new name while an offline disk still holds the old one. |
| Copy | Read source, upload to the destination through placement. |
| Move / copy to another top-level directory | Was `409` (`linux/dav/dav.go:505` at `d367d49`); served since Phase 6 (copy, verify, then delete the source). |

**Serialisation.** The probe and the commit it justifies must not interleave with another pool
write. Add one mutex per pool in the pool layer, taken by WebDAV (inside `writeMu`), the user API
and the admin mirror. Upload bodies are received before the mutex is taken, as today. Writing to a
member directory with `okdiskctl` by hand bypasses this and is unsupported.

**If the invariant is broken anyway** (hand edits, a restored catalog): reads use the member with
the lowest `seq`; `pool check` (below) reports the duplicate; nothing is deleted automatically.

**`pool check`** (admin API, shown on the Maintenance page): duplicates, file/folder clashes across
members, registry members missing from the catalog, catalog directories with the reserved name
prefix that are missing from the registry, and stuck journal entries. Read-only.

### 3.7 Whole-pool operations

- **Create.** `POST /v1/dirs {"name": "...", "mode": "shared", "stores": ["<id>", ...]}` (stores
  optional: default all online stores). Requires at least 2 stores; stores on one filesystem are
  allowed with a warning (`shares_filesystem`). One `mkdir <member name> 1 <store>` per store. If a later `mkdir` fails,
  `dir-delete` + `trash-purge` the members already created and report the error. The registry entry
  is written only after all members exist.
- **Rename.** Change `name` in the registry (one atomic file write, so the rename itself is a
  single step). Then best-effort `dir-rename` of each member to refresh the embedded name;
  unavailable members stay pending in the journal. Member names are never used for serving.
- **Delete (scheduled, as agreed).**
  1. Registry: `state = deleted`, plus a journal entry with every member pending. From this write
     on, no surface serves the pool, including the part on an offline disk.
  2. `dir-delete` each online member; record its `trash_id`.
  3. Offline members stay pending; the reconciler deletes them when their store returns, before
     anything from that store is served.
  4. The name is free for reuse at once, because members are tracked by id.
- **Restore.** Registry `state = live`; cancel pending delete steps (those members were never
  binned and simply stay live); `trash-restore` each binned member. Members that cannot be restored
  now go to the journal and the pool is served degraded.
- **Permanent delete.** `state = purging`; `trash-purge` each member's `trash_id`; pending steps for
  unavailable members; the registry entry is removed when all are done. Space returns only after
  `cleanup`, as today.
- **Add a disk.** One new member on the new store; registry update. No data moves.
- **Replace a healthy disk.** Existing `rebalance MEMBER OLD NEW` (R=1 requires OLD online,
  `FORMAT.md` §5). No registry change, since stores are read from `status`.
- **Bin.** Bin items stay per member in the core. The admin bin (`handleBinList`,
  `linux/server/admin.go:690`) maps a member to its pool: `dir` = pool id, `dir_name` = pool name.
  Items created by one journal entry are shown as one row and restored or purged together. Before a
  restore, run the conflict check of §3.4 across all members and answer `conflict` instead of
  breaking the invariant. Member directories of a deleted pool appear as one pool row.
- **ACL.** Rules name a directory id (`linux/dav/acl.go:38`). A rule naming a pool id applies to the
  pool. `allowReadDir` / `allowWriteDir` are called with the pool id for pool paths; member ids are
  never matched.
- **Capacity.** Pool capacity = sum of the members' available bytes on online, writable stores;
  also report the largest single file that fits (the largest member). Reuse `capacity DIR ...` per
  member (`linux/server/capacity.go`).
- **Listing directories.** `GET /v1/dirs`, the DAV root, the admin Files page and Insights hide
  member directories and show the pool once, with `"mode": "shared"`, `replicas: 1`, a member count
  and a state (`ok`, `degraded` when a member is unavailable).

### 3.8 Recovery

- **Catalog rebuilt, service directory intact.** The registry is outside `STATE`, so pools and
  pending deletes survive. Members come back from their own histories like any directory. At start
  the daemon reconciles the registry with `status` (members missing, members `partial` after a
  partial rebuild, members whose bin state differs from the registry).
- **Service directory lost.** `pools.json` is rebuilt from the catalog: group `status.dirs` and
  `status.trashed_dirs` by the reserved name prefix, take pool id and `seq` from the name, and the
  pool name from the member with the highest generation. If the members of a pool disagree about
  being in the bin, the pool is rebuilt as `needs_review`: hidden from the share and the user API,
  shown in the admin UI with "restore all" and "delete all".
- **Disk lost for good.** Today the core cannot remove a **live** R=1 directory whose only store is
  missing: `dir-delete` needs the store online (`linux/core/tree.c:498`), and `unregister` refuses a
  store that holds a live directory (`linux/core/ops.c:591`). This gap already exists for plain R=1
  directories; pools make it routine. It is handled in Phase 5 (built: the core's `dir-forget`
  removes such a directory from the catalog, and the daemon's "forget lost disk" runs it for a
  member, after it has written the list of the member's files).

### 3.9 Surfaces not covered

- **Standalone `okdisk-dav`** has no registry. Members are invisible there (names contain `/`).
  Document that pools need `okdiskd`.
- **`okdiskctl` by hand** sees members as ordinary directories. Reads are safe; writes can break the
  one-path-one-member invariant and are unsupported.

## 4. Code layout

| Where | What |
| --- | --- |
| `linux/core/ops.c`, `linux/core/cli.c`, `FORMAT.md` §7 | `mkdir NAME R [STORE_ID...]` |
| `linux/pool/` (new package, no dependency on `server` or `dav`) | registry, journal, placement, stem and group helpers, the `MemberOps` interface the two surfaces implement |
| `linux/dav/core_bridge.c`, `core_bridge.h`, `core.go` | pool probe and merged listing |
| `linux/dav/dav.go`, `propfind.go`, `meta.go`, `acl.go` | pool-aware path resolution for every method; ACL by pool id |
| `linux/server/files.go`, `userapi.go`, `admin.go`, `capacity.go`, `app.go` | pool routes, member hiding, bin mapping, reconciler start-up (as built: `pools.go`, `pool_write.go`, `pool_ops.go`, `pool_lifecycle.go`, `pool_bin.go`) |
| `linux/server/static/app.js`, `browser.js`, `index.html` | create dialog, pool detail, bin grouping, Insights grouping |
| `linux/server/API.md`, `README.md`, `FORMAT.md` | documentation |

`server` already imports `dav` and both link `libokdisk.a`, so the user API can call the probe
in-process.

## 5. Phases

Each phase is shippable on its own and ends with `make test` green on Linux and macOS.

### Phase 0: core explicit placement

- Implement §3.1 and update `FORMAT.md` §7.
- Tests in `linux/tests/core/core_cli_test.go`: pinned store is honoured; wrong count, duplicate,
  unknown and offline ids are refused with nothing written; no ids behaves as before; a rebuild
  reproduces the pinned assignment.
- Add the pinned form to the `mkdir` sweep in `linux/tests/maintdbfault`.
- Gate: `make durability-gate`, because core code changed.

### Phase 1: registry, placement, read path

- `linux/pool`: registry load/save/validate, name rules, placement function, stem and group helpers.
- Bridge probe and merged listing.
- Create and list pools (user API and admin); hide members everywhere (§3.7 "Listing directories").
- Read-only pool serving over WebDAV and the user API, including degraded listings and `503` reads.
- Tests: table-driven placement tests (every step of §3.4, ties, spill, offline members, full
  disks); registry round-trip and corrupt-file handling; listing merge; a read with one store
  offline.

### Phase 2: single-file writes

- Upload, overwrite, delete, file rename, copy, `MKCOL`, attributes, on both surfaces.
- Per-pool mutex; invariant checks before every write.
- Tests in `linux/dav/dav_test.go`, `linux/server/server_test.go`, `linux/tests/nativedav`:
  sidecars land with their raw file; a folder stays on one disk; spill when full; `507` when all are
  full; upload of a path that exists on an offline member is `503` and creates nothing; uploads of
  new paths succeed with one member offline; concurrent uploads of the same path from DAV and the
  user API yield one file.

As built, and what the later phases need to know:

- The decisions are in `linux/pool/write.go` (`Planner`: `Upload`, `NewFolder`, `File`, `Folder`,
  `Move`, `Parent`), shared by both surfaces. Each one is one probe followed by a pure function.
  The surfaces only delegate: `linux/dav/pool_write.go` and `linux/server/pool_write.go`.
- The mutex is `pool.Locks`, held by the registry `Store` (`Store.Lock(poolID)`), so the WebDAV
  server (inside `writeMu`), the user API and the admin mirror share it. Whatever writes to
  members later (journal replay, reconciler, drain) must take it too.
- **Cross-member overwrite on move is refused**, as planned for Phase 3: `PlanMove` answers
  `ErrCrossMember` (`409 pool_cross_member_overwrite` on the API, `409` on WebDAV) when the
  destination is a file on another member. Phase 3 replaces that refusal with the journalled "bin
  the destination, then move". Folder sources answer `ErrFolderOperation` (`403 pool_read_only`
  on the API, `405` on WebDAV), and so does every folder route; both are the hooks for Phase 3.
- **Parent folders.** The core requires the parent of an absent-only create (`put-if-absent`,
  `create-with-attrs`, the WebDAV create) and of a move destination in the directory it commits
  to. When the pool has the parent on other members only, the surface first creates it on the
  chosen member as an explicit folder (`ParentState.NeedsCreate`). A folder can therefore be
  explicit on several members, and an explicit folder can outlive its files on a member. Folder
  delete, `rmdir` and folder rename must treat every member that holds the folder, explicitly or
  implied, as a holder (the listing already merges them).
- Folder attributes go to the lowest-seq member that holds the folder explicitly, else to the
  lowest-seq holder (`ResolveFolder`); a folder rename must carry the explicit rows along.
- Capacity comes from the probe: its `available_bytes` is the same store sample `insights`
  reports (`okd_sample_fd`), so no separate `insights` run is made per upload.
- The replay of an idempotency key is per member (the core's `idem` table is per directory). It
  works while the path is live; after a delete, a retry is placed afresh.
- The pool is read from the registry again under the mutex before each commit, by id. Once a pool
  can be renamed or deleted (Phase 4), the WebDAV side must also check that the request's
  top-level name still names it (`poolCurrent` in `linux/dav/pool_write.go`).
- The admin Files page offers upload, new file, new folder and file delete for a shared directory;
  folder rename and delete stay hidden until Phase 3.

### Phase 3: folder operations and the journal

- Journal, reconciler, hide filters.
- Folder delete, `rmdir`, folder rename/move, cross-member overwrite on move.
- `pool check`.
- Tests: kill the daemon between member commits of a folder delete and of a folder rename, restart,
  and verify the operation completes; folder delete with one member offline hides that part and
  finishes when the store returns; folder rename with an involved member offline is refused;
  replay of an already applied step is a no-op.

As built, and what Phase 4 needs to know:

- **Where.** `linux/pool/journal.go` (file format, `Journal`), `engine.go` (`Engine`: filtered
  reads, step execution, reconciler, `BeforeRequest`, `WriteGate`), `folderops.go` (the four
  operations), `hide.go` (`Hides`), `check.go` (`Check`). The daemon side is
  `linux/server/pool_ops.go` (loading, timer, admin views, `GET /api/pools/check`) and the folder
  handlers in `linux/server/pool_write.go` and `linux/dav/pool_write.go`. Both surfaces call the
  same `Engine`; the WebDAV server gets it through `dav.PoolSource.Engine()`, which the
  `PoolManager` implements.
- **Journal format.** Replay is driven by the steps alone: `{"dir_id","action","args","hide",
  "state",…}` plus the entry's `"ordered"`. `kind` is informative. A later kind (`pool_delete`,
  `pool_rename`, `pool_purge`, `drain`) therefore only adds step actions (`dir_delete`,
  `dir_rename`, `trash_restore`, `trash_purge`, a copy step) to `actionArgs` in `journal.go` and to
  `Engine.apply`; the file format does not change. `"hide": ""` already means "the whole member".
  A file with an action this build does not know loads, is kept across saves and is reported as
  stuck. Unknown **keys** are refused like in `pools.json` (a load and save would drop them).
- **Roll forward only.** Nothing is rolled back and there is no cancel. "Restore cancels pending
  delete steps" (§3.7) needs a new journal call that closes an entry without running it.
- **Hide filters** are applied to the raw facts of a probe or a listing (`Hides.FilterFacts`,
  `FilterListFacts`) before anything is decided on them: `Engine.Probe`, `Engine.List`,
  `Engine.Planner`, and the WebDAV server's own in-process probes. `MemberOps.Probe` and
  `MemberOps.ListFacts` (which replaced `List`) answer raw; no surface may decide on them directly.
  A member whose probed path is hidden is marked `MemberFacts.Held` and takes no new data there.
  This closes a gap of §3.3: the filter can also be pending on a member that is back (its step
  failed for another reason), and then new files below the prefix must not land on it.
- **A parent of a hidden prefix stays a folder.** The core keeps the parent of a removed folder as
  an explicit folder (`FORMAT.md` §4b), so the filter hides exactly the prefix and nothing above.
- **Two kinds of pending.** A pending step behind a hide filter (delete, `rmdir`) blocks nothing.
  A pending step without one (rename, cross-member move) means the pool is half-changed in plain
  sight: `Engine.WriteGate`, which every write calls under the pool's mutex, replays what it can
  and otherwise refuses the write with `503`. Whole-pool operations must call it too.
- **A member that still owes a step takes no part in a rename or a cross-member move** (`503`):
  the pending step names paths, and the rename would move what it is about.
- **`not_found` on replay** is recorded as done only after a probe showed the member proven and
  the source path gone. The core answers `not_found` for other things too (a missing parent folder
  of `move`, a directory that is not live).
- **A member that is not a live directory** (`member_missing`), is not in the pool
  (`not_a_member`), or whose pool is not in the registry (`pool_missing`) keeps its step pending
  and the entry stuck; nothing is assumed done. Pool delete, permanent delete and "forget lost
  disk" must close the pending steps of the members they remove. `reconcileLocked` already replays
  entries of a pool in any state, using all members of the registry entry.
- **The reconciler** takes `Store.Lock(poolID)` per pool. It runs in `NewService` before any
  listener starts, on a timer (30 s, `OKDISK_POOL_RECONCILE_SECONDS`), and from `BeforeRequest`,
  which both surfaces call before serving a pool request: without pending steps that is a map
  lookup, with pending steps one probe, and a replay only if a store is back. A step that failed
  for another reason than an absent store is retried by requests at most every 5 s and by every
  timer pass.
- **Member commits of journalled steps run through `MemberOps` (okdiskctl)**, also when the
  request came in over WebDAV. They are detached from the request's context: a client that goes
  away does not leave a step half-tried.
- **Bin.** A folder delete makes one bin item per member; their ids are in the entry
  (`steps[].trash_id`, `trash_ids` in the API answer). That is the link Phase 4's bin grouping
  needs ("items created by one journal entry are shown as one row"). Finished entries are kept as
  history only (the last 100), so the grouping must not depend on the journal alone.
- **A corrupt `pool-ops.json`** is never overwritten and stops all pool serving (the hide filters
  are unknown); members stay hidden by their reserved name.
- **Admin UI.** The Files page now offers folder rename and delete for a shared directory; the
  Logs page lists the journal (`GET /api/pools/ops`); the Maintenance page has the check.

Decisions taken while building it that differ from, or add to, the text above:

- A folder delete answers success as soon as its entry is durable, also when a member that is
  there fails its `folder-delete` for another reason than an absent store: the folder is hidden,
  the entry is `stuck`, the timer retries. The alternative, an error with the folder already
  hidden, would be worse.
- `rmdir` with a holder away that holds only the (empty) folder itself is accepted and left
  pending behind a hide filter, like a delete. `503` is kept for the case §3.6 names: the only
  children are on a member that is away. A child on an available member is `409 not_empty`.
- A folder rename is also refused (`503`) when a member holding something at the destination that
  would be replaced is away, and when a member involved has a pending step.
- The `move` route and WebDAV `MOVE` on a folder follow the rules the same request has in a plain
  directory (`move`: parent required, an empty destination folder is replaced; WebDAV
  `Overwrite: T`: the destination goes into the bin first), each as extra ordered steps of the
  same entry. `PATCH …/folders` keeps the core's `folder-rename` rule (the destination must be
  free). A file `MOVE` with `Overwrite: T` onto a collection is journalled the same way.
- `COPY` of a collection, and `COPY` over a collection, are still refused on WebDAV (`405`). They
  are not in the list of this phase; a folder copy is a tree walk through placement and can be
  added without the journal.
- `pool check` compares the trees with one listing of all members per folder (the listing of
  §3.5), so it also sees explicit empty folders and the rows of a member that is away. Its cost is
  one read proof of every member per folder; it stops after 50,000 folders and says so
  (`truncated`).
- "Stuck" is defined by the last error of a pending step, not by age: an entry that waits for a
  store is `waiting` however long that takes.

### Phase 4: whole-pool lifecycle, bin, recovery, UI

- Pool rename, scheduled delete, restore, permanent delete, add disk.
- Bin mapping and grouping; restore conflict check.
- ACL by pool id; capacity; Insights grouping.
- Registry reconciliation at start; registry rebuild from the catalog (§3.8).
- Admin UI: mode choice and store checklist in the create dialog; pool detail with per-disk usage,
  member state and pending operations.
- Tests: delete with an offline member hides everything at once and completes on return; restore
  cancels a pending delete; name reuse while a delete is pending; delete `STATE`, rebuild and
  promote, and the pool is served again; delete the service directory and the registry is rebuilt;
  mixed bin state gives `needs_review`. Extend `linux/tests/admin_ui_visual.cjs`.

As built (backend), and what the UI chat and Phase 5 need to know:

- **Where.** `linux/pool/lifecycle.go` (`Engine.RenamePool`, `DeletePool`, `RestorePool`,
  `PurgePool`, `AddMember`, `Converge`, `RestoreBinItems`, `PurgeBinItems`), `catalog.go`
  (`Catalog`: the directories of `status`; `MemberOps.Catalog`), `bingroups.go` (`BinGroups`,
  `pool-bin.json`), `rebuild.go` (`RebuildRegistry`), `capacity.go` (`PoolCapacity`), `check.go`
  (the new findings), and `Journal.Cancel` in `journal.go`. The daemon side is
  `linux/server/pool_lifecycle.go` (the operations, start-up, capacity, `GET /api/pools…`) and
  `pool_bin.go` (the bin). On WebDAV only `poolCurrent` changed (`linux/dav/pool_write.go`), plus
  one line in `dav.go` that re-reads the pool after `BeforeRequest`.
- **The registry is the truth; the journal steps are derived.** An operation is one registry
  write (`state`, or `name`) followed by `Engine.Converge`: it reads `status`, cancels the pending
  directory-level steps the state no longer asks for, records in the registry what the catalog
  says about each member (`members[].trash_id`), writes the steps that are owed and not in the
  journal yet (`dir_delete`, `trash_restore`, `trash_purge`) and runs them. That replaces "write
  the journal entry with every member pending together with the registry" of §3.7: a daemon that
  dies between the two files loses nothing, because the next `Converge` writes the steps again.
  The reconciler converges every pool at start and, on the timer, the pools `Unsettled` names.
- **Steps on a member directory as a whole** (`DirLevel`): `dir_delete`, `trash_restore`,
  `trash_purge`, `dir_rename`. They are not gated by a probe (a probe cannot see a directory in
  the bin), never hold up writes (`Op.Blocking`), run only while the registry asks for them
  (`Engine.applyDir`: a `dir_delete` in a live pool waits with `pool_state` and is cancelled by
  the next `Converge`), and read a `not_found` answer with `status`.
- **"Close an entry without running it"** is `Journal.Cancel(id, now, result, match)`: the
  matching pending steps become `done` with `result: "cancelled"` (or `member_gone`). The file
  format is unchanged.
- **`members[].trash_id` is a serving flag.** `ActiveMembers` leaves out a member with a
  `trash_id`. In a live pool that is a member a restore has not reached yet: the pool is served
  without it, `Engine.WriteGate` refuses every write (`503`), and `BinnedMembers` names it. This
  is what "served degraded" of §3.7 means here; the files of that member are not listed until it
  is back (its rows cannot be read while it is in the bin), so the pool is read-only meanwhile.
- **Bin.** The items of one journal entry are linked in `pool-bin.json`, written after every step
  that made a bin item and brought up to date from the journal at start, so the row survives the
  journal's 100-entry history. Only entries with more than one step that can bin something get a
  group. The row id is the journal entry's id; a deleted pool is one row whose id is the pool id.
  The restore check is the blanket rule of a plain directory (nothing may exist at the item's
  path on any member), not a tree comparison: a restore never merges into a folder that exists.
- **Deviations from §3.7 and §3.8, and why.**
  - *Restore name clash*: a restore never takes a name in use and answers `409 conflict` with a
    `suggested_name` (`<name>~<id8>`); the caller restores under another name. That is the core's
    rule for a directory (`trash-restore` never overwrites, and takes a target name). The
    fallback name of §3.2 stays what it was: the answer to a clash found at load time.
  - *A delete does not go through `WriteGate`*: a pool with a stuck or half-applied operation can
    still be deleted. Its pending steps stay in the journal, wait (`pool_state`) while the members
    are in the bin, and run if the pool is restored; a permanent delete closes them.
  - *Permanent delete with a store missing from disk*: the core purges such a directory in the
    catalog only (`FORMAT.md` §4b), so the step does not stay pending. It stays pending for a
    member the core refuses to purge, and for a member that never reached the bin (it needs its
    `dir-delete` first, which needs the store).
  - *Capacity*: `available_bytes` is the sum over usable members of the store's available bytes
    minus the pool's reserve (the numbers placement decides on, from the probe), not the sum of
    the core's `capacity` answers. The core's `available_bytes` for a directory is capped by the
    service's staging budget, a limit per upload; summing it over members would multiply that
    limit. `capacity DIR …` per member gives the totals, the free and file counters and the cap
    of `largest_file_bytes`.
  - *Registry rebuild*: besides mixed bin state, a pool that would be live with fewer than two
    members and the second of two pools that would be live under one name are `needs_review`.
    The rebuild runs only when `pools.json` is missing, and waits for a usable catalog.
  - *The user API has no bin* (as before, by design of the service), so restore and permanent
    delete are admin routes; rename and scheduled delete are on the user API and the mirror.
  - *"Delete all"* of a pool under review is a scheduled delete (the live members go into the
    bin), not a permanent one; the pool can then be purged like any deleted one.
- **For the UI chat.** Everything is on the admin API (`linux/server/API.md`, "The shared
  directory as a whole", "Capacity", "Shared directories in the bin"): `GET /api/pools` (list,
  with `state`, `health`, `actions`), `GET /api/pools/<id>` (`layout` per member with store,
  usage, `where`, `health`, `pending_steps`; `capacity`; `operations`; `problems`),
  `POST /api/pools/<id>/rename|delete|restore|purge|members`, the create route with `mode` and
  `stores` (Phase 1), `GET /admin/bin` with `group` rows and pool rows, and
  `GET /api/pools/check` with the new finding kinds. The existing pages keep working unchanged:
  the bin page restores and purges the new rows by their `id`.
- **For Phase 5 (forget lost disk, drain).**
  - Forgetting a member must remove it from the registry (there is no member state for "gone"
    yet: `MemberState` has only `active`, and a new value would make older builds refuse the
    file) and close its pending steps with `Journal.Cancel(…, ResultMemberGone, …)`.
  - A pool that is `purging` with a **live** member on a lost disk waits for a `dir-delete` that
    can never run. `dir-forget` on that member lets `Converge` finish: the member is then absent
    from the catalog, which counts as gone. The same holds for a `deleted` pool: a member that is
    absent or purged keeps its `trash_id` empty, the pool stays `Unsettled` and is looked at on
    every timer pass until it is purged.
  - A member that vanished from the catalog under a live pool still makes every route of the pool
    answer `500 member_error` (Phase 1); `pool check` and `GET /api/pools/<id>` report it.
  - Drain adds a copy step to `actionArgs` and `Engine.apply` (a step on a path, so it is gated by
    the probe and, without a hide filter, blocks writes). It must take the pool's mutex and pass
    `WriteGate`, which also refuses while a member is in the bin.
  - `Engine.AddMember` is the place a drained or forgotten pool grows again; it reserves the seq
    before `mkdir`.

As built (UI), and where Phase 5 hooks in:

- **Where.** `linux/server/static/app.js` (create dialog, the "Shared" view of the Files page with
  the list and the page of one shared directory, the bin rows, Insights and access-rule labels),
  `browser.js` (the file browser inside a shared directory), `index.html`, `app.css`. No backend
  change was needed. Covered by `linux/tests/admin_ui_visual.cjs` (`--shared-only` runs these
  flows alone): its fixture answers the routes of `API.md` with four shared directories (ok,
  degraded with a waiting and a stuck operation, `needs_review`, deleted) and a bin with grouped
  rows.
- **Create.** "New directory" has a mode choice. Replicated is the dialog as it was and still
  posts to the files mirror; Shared shows the one-copy warning and a checklist of the stores from
  `GET /api/insights` (free space, offline ones disabled, `shares_filesystem` marked) with every
  online store ticked, and posts `{"name","mode":"shared","stores"}` to `POST /api/dirs`. Fewer
  than 2 stores is refused in the page; stores on one filesystem are only warned about.
- **Errors.** A refusal of the service is shown as one plain sentence chosen by its code
  (`replica_unavailable`, `no_space`, `insufficient_stores`, `member_error`, …) followed by the
  service's own message in brackets, word for word (`explainShared` in `app.js`). The same
  wrapper is on the file browser's requests when the open directory is shared; requests for a
  plain directory report errors exactly as before.
- **Lists.** The file browser's picker shows `name · Shared · N disks · state`, with badges and a
  link to the shared directory's page beside it; Insights shows a "Shared" badge and `N disks`
  where a replicated directory shows its replicas (the grouping itself is the backend's:
  `groupInsights`); `Files → Shared` (`#files/shared`) lists every entry of `GET /api/pools`, in
  any state, which is the only place a `deleted`, `purging` or `needs_review` one is listed.
- **The page of one shared directory** (`#files/shared/<id>`, `renderPool`): state, problems,
  capacity (available, largest file that fits, in use, reserve), one row per disk, the journal
  entries (pending ones first, a stuck one highlighted with its error; finished ones folded), the
  check (the findings of `GET /api/pools/check` for this id), and one button per entry of
  `actions`. Restore offers the `suggested_name` of a `409 conflict`; permanent delete needs a
  ticked checkbox besides the button.
- **Bin.** A `group` row and the row of a deleted shared directory are one row each; restore and
  purge send the row's `id` to `/admin/bin/restore|purge`, and browsing uses
  `GET /admin/bin/<id>/browse` (with a note when the answer is `incomplete`). A `409 conflict` of a
  restore says that the place is taken and that a restore never merges.
- **With Phase 6.** "Move to another directory" (`transferEntry` in `browser.js`, Phase 6) is on
  every row a shared directory can serve; its picker names shared directories like the file
  browser's. A refusal of a transfer that has a shared directory at either end goes through
  `explainTransfer` in `app.js`, which reads the `transfer` report of the error body, so the
  sentence says how many files arrived instead of "nothing was changed"; between two plain
  directories the service's message is shown as it is.
- **Not in the page.** The file browser has no rename of a single file and no move inside one
  directory, for any kind of directory (it never had them); they were not added. A
  member in the bin is shown without its store: `status` does not report the stores of a
  directory in the bin, so `layout[].store` is missing there (a core change, left alone).
- **For Phase 5.** `poolMemberActions(pool, member)` in `app.js` returns the buttons of one disk's
  row and returns none today: "forget lost disk" and "drain disk" go there (a `missing` or
  `unavailable` member for forget, a healthy one for drain), each with a dialog like
  `deletePool`. The row already prints what the journal still owes that disk
  (`layout[].pending_steps`, labels in `POOL_STEP_LABELS`), and a drain entry appears under
  "Pending operations" once `POOL_OP_LABELS` names its kind; a progress figure belongs in the
  row's note line (`.pool-member-note`). The disks are one CSS grid (`.pool-members`, rows as
  subgrids), so a wider last column does not break the alignment. If forget and drain are reported
  in `actions` per member rather than per shared directory, read them in `poolMemberActions`.
  (Done since: Phase 5, "As built (UI)".)

### Phase 5: lost and shrinking disks (touches durability-sensitive core code)

- Core (built: `dir-forget DIR`, `FORMAT.md` §4b "Forgetting a lost directory" and §7): a way to
  drop a live directory whose members are **all** missing from disk (`path_missing` /
  `marker_missing`). It is modelled on the all-members-missing purge path and keeps the refusal
  whenever any member is reachable. The daemon calls it for "forget lost disk" (below).
- Daemon: "forget lost disk" for a pool. First export the list of lost files from the index (the
  catalog still has that member's file list), then forget the member, then `unregister` the store.
- Daemon: "drain disk" to shrink a pool: for each file, copy to the member chosen by placement,
  verify, then delete the source. Restartable through the journal.
- Tests: fault and crash coverage for the new core command (built with it, see `FORMAT.md` §8); a
  returning "lost" disk is reported by `check` as an unknown directory and never resurrected; drain
  interrupted at every step resumes without loss or duplicates.
- Gate: `make durability-gate` plus new cases in the fault and crash matrices.

As built (daemon), and what the UI chat and Phase 6 need to know:

- **Where.** `linux/pool/disks.go` (what the two operations share: `DiskOps`, the step actions,
  `DiskError`, taking a member out of the registry), `forget.go` (`Engine.ForgetMember`, the list
  of lost files), `drain.go` (`Engine.StartDrain`, `RunDrain`, `CancelDrain`, `SettleDrains`),
  and the new findings in `check.go`. The daemon side is `linux/server/pool_disks.go`: the core
  commands behind `DiskOps`, the runner of a drain, the routes and the views. Nothing under
  `linux/core` changed; `dir-forget` was there.
- **Both are journal entries of directory-level steps**, so no probe gates them and they hold up
  no other write. `member_forget`: `lost_export`, `dir_forget`, `store_unregister`, in order.
  `member_drain`: `drain_move`, `drain_remove`, in order. `drain_move` is the one step no replay
  runs (`backgroundAction`): it takes hours and has its own runner in the daemon, which calls
  `Engine.RunDrain` until the entry is over and starts again for every unfinished drain when the
  daemon starts. The file format of `pool-ops.json` did not change.
- **The member leaves the registry.** There is still no member state for "gone": a forgotten or
  drained member is removed from `pools.json` (`Engine.dropMember`), its pending steps in other
  entries are closed with `member_gone`, and its bin groups are pruned. `pools.json` is unchanged
  in format, so an older build reads it.
- **What the journal means for serving goes through the hide filters**, which every surface
  already applies before it decides anything (`Journal.Hides`, `Hides.FilterFacts`). Three things
  were added there, as marks and prefixes of the same map, so that the WebDAV server needed no
  change: a member with a pending drain step takes nothing new (`MemberFacts.NoNew`, skipped by
  placement steps 3 to 5; what it holds is still changed in place); the file a drain is moving
  is hidden on the destination until its copy is verified and on the source from the flip on;
  and a member with a pending `dir_forget` that the catalog no longer knows is read as away and
  empty, which closes the moment between the core's commit and the registry's.
- **One path, one member during a drain** is therefore kept by a hidden destination, not by
  timing: intent (journal) → copy → read-back → flip (journal) → delete of the source → purge of
  its bin item, all under the pool's mutex, two journal writes per file. The mutex is released
  between files. `SettleDrains` runs at start before any listener: a copy that never landed is
  forgotten, one that landed is verified and completed, one that does not verify is removed.
  Because `okdiskctl` is not killed with the daemon, a copy can also land after the new daemon
  looked; the drain takes a file that is already on another member with the same size and
  SHA-256 as its copy and verifies it instead of writing it again.
- **Writes during a drain keep working.** `WriteGate` is not closed by a drain; a write waits for
  the mutex for at most one file, as it does behind any other upload. The alternative of the task
  (`503` for the whole drain) was not needed. One case is refused (added when the tree was
  combined with Phase 6): a move that was *left* half done, because the daemon died in it and
  could not settle it at its start, or a store went away during the copy. `WriteGate` settles it
  before any write decides anything (`settleInterrupted`; a writer that holds the mutex and finds
  a file named in the journal has by definition found an interrupted move), and answers `503`
  with `Retry-After` while it cannot. Without that a write acted on the one visible copy and the
  hidden one came back later: a client's delete, a folder rename (which carried the hidden copy
  out from under its hide filter) and the promote of Phase 6 all had this hole. The drain itself
  passes the same gate without the settling (`writeGate`) and settles its file with its own error
  handling.
- **A disk lost in the middle of a drain can be forgotten.** `ForgetMember` is no longer refused
  by a pending drain (only by another forget). Before, a store that died for good while a file
  was on its way to it left a drain that could neither go on nor be cancelled, and a disk that
  could not be forgotten. Forgetting the drained member ends the drain (`dropMember` closes its
  steps with `member_gone`; a copy that had reached another member is un-hidden and kept);
  forgetting the destination of the file in transfer drops that move (`settleTransfer`: the
  destination is no longer a member) and the drain goes on.
- **What settling needs.** Before the flip, a destination that is proven and holds nothing at
  the path settles the move by itself (the copy never landed), whatever the state of the
  source's store. A copy that landed is not removed while the source cannot be seen (it may be
  all that is left) and not served before it was compared with it, so that state waits for the
  source. After the flip both stores are needed.
- **Decisions the plan left open.**
  - *Below two members*: allowed for both operations. The shared directory stays served on one
    member; `pool check` reports `members_below_minimum`. Forgetting the last member is allowed
    too (it is the only way out for a pool that is being deleted permanently with a member on a
    lost disk, which `ForgetMember` then lets `Converge` finish); a live pool without members
    answers `503` until a disk is added. A drain needs one other member (`409 last_member`).
  - *Forget is refused unless the core would accept it*: the member's stores must be
    `path_missing` or `marker_missing` (`409 store_reachable`, `409 store_not_missing`), and the
    request needs `confirm`. If the core still refuses (`refused`), or the export or the forget
    fails, the entry is closed, the list is removed and nothing changed; that is also what a
    replay does when the disk is back at the next start.
  - *Unregistering the store* is skipped when a live directory is on it, when it is reachable
    again, and **when any directory is in the bin**: `unregister` of a missing store permanently
    deletes the binned directories assigned to it, and `status` does not report the stores of a
    directory in the bin, so the daemon cannot know that it would delete none. The answer says
    why the store stayed (`store.kept`).
  - *The list of lost files* is JSON Lines in `<service-dir>/pool-lost/` (header, one line per
    file with path, size, SHA-256, generation and, where the index has it, the modification
    time, then a summary), written under a temporary name and renamed after `fsync`. It is read
    with the listing of the bridge, which answers from the index for a member that is away; the
    raw listing names an explicit folder that also has children twice, which the walk folds.
  - *The bin of a drained member* cannot be moved. A drain is refused while it holds anything
    (`409 bin_not_empty`) unless `discard_bin` is set, and a drain that is running does not
    remove the member while its bin holds anything (a client's delete of a file that was still
    on the member lands there); it is `stuck` until the items are restored or purged.
  - *Verification* is a read-back of the copy through the verified stream, hashed again in the
    daemon, on top of the core's own checks of `get` and of the absent-only create.
  - *Room* is checked up front against the members that are available: the sum of
    `available_bytes - reserve_bytes`, and the largest file against the largest single member.
    It is not a bin-packing proof; a file that fits nowhere later leaves the drain `stuck` with
    everything else moved.
- **Reads race with a drain, and are made consistent without a mutex** (found by the
  real-process test, which failed about one run in six with a `500` on a `GET` while a drain
  finished). A read holds no mutex, so three things could happen to it. (1) It took the facts of
  the members in one step of a move and the hide filters in the next: `Engine.StableHides` now
  repeats the look when the journal's change counter (`Journal.Seq`) moved meanwhile; `Probe`,
  `List`, the WebDAV lookups and the flat list of the API use it. (2) It resolved the file on
  the source and the move finished before it opened it: WebDAV `GET` and the API's download
  resolve again when the open fails and the journal changed (`heldErrorWriter` holds the
  refusal back on the API). (3) It read the registry a moment before the drained member was
  removed (or a member forgotten) and probed a directory the catalog no longer knew, which was a
  hard proof error: the hide filters now read such a member as away and empty, during the
  removal (`drain_remove` carries the mark `dir_forget` already had) and for as long as the
  journal keeps the finished entry (`Step.memberLeft`).
- **Reads do not wait for a forget or a drain.** `Engine.BeforeRequest` leaves their steps alone
  (the operation itself, its runner, the daemon's start and the timer carry them on), so a read
  never queues behind the pool's mutex while a list of lost files is written or a file is moved.
- **Limits.** A member that is in the bin (a restore of its shared directory has not reached it,
  and never will if its disk is lost) is not forgotten: `status` does not report the store of a
  directory in the bin, so the daemon cannot check that the store is missing (`409
  member_in_bin`). The generation of a moved file changes and an idempotency key does not travel with
  it. A folder that other members hold too keeps their attributes; only a folder the drain
  creates gets the source's. A file at the root whose name starts with `-` is not moved (the
  daemon's argument check for journalled commands refuses such a path) and leaves the drain
  `stuck`. A registry rebuilt after the loss of the service directory brings a pool of one
  member back as `needs_review`, and knows nothing of the lists of lost files, which were in
  that directory.
- **For the UI chat.** `linux/server/API.md`, "Taking a disk out of a shared directory",
  "Forgetting a lost disk", "Lists of lost files", "Draining a disk": `POST
  /api/pools/<id>/forget {"member", "confirm": true}`, `POST /api/pools/<id>/drain {"member",
  "discard_bin"?}` (`202`), `GET /api/pools/<id>/drain`, `POST /api/pools/<id>/drain/cancel`,
  `GET /api/pools/lost-files`, `GET /api/pools/<id>/lost-files`, `GET
  /api/pools/lost-files/<name>`. `GET /api/pools/<id>` gained `drain`, `lost_files` and, per
  `layout` entry, `draining`, `store_reason` and `actions` (`["forget"]`, `["drain"]` or `[]`).
  The pool-level `actions` of `GET /api/pools` are unchanged.
- **For Phase 6.** `DiskOps.CopyFile` and `VerifyFile` in `linux/server/pool_disks.go` copy one
  file between two core directories by id (a verified `get` into the staging directory under
  the transfer budget, an absent-only create with attributes, a read-back); they do not care
  whether a directory is a member. A promote must not take its source from, or count on, a file
  that a drain has in transfer: go through `Engine.Probe`, which applies the filters. Anything
  new that Phase 6 places in a pool goes through `Place`, which already skips a draining member.
- **With Phase 6** (checked on the combined tree). `pool.Transfer` reads a pool through
  `Engine.Probe` and `Engine.List`, and places through `Planner.Upload` and `Planner.NewFolder`
  (on WebDAV through `poolPlanner`, which applies the same filters), so it sees every path once
  and puts nothing on a draining member; `PlaceInGroup` of `X-OkDisk-Group` runs through the same
  `choose`. It holds the pool's mutex for its whole run, so it never overlaps the move of a
  file. Reading through the filters was not enough for a move left half done, though: the
  promote deleted the visible copy and the other one stayed behind, to be served again when the
  drain settled. That is what the settling in `WriteGate` (above) closes, for the promote and for
  every other write; `Transfer.Run` already passed the gate of every pool it writes to. A copy
  out of a pool passes no gate and reads the one visible copy. The source of a promote from the
  draining member goes into that member's bin, which keeps the member until the item is purged,
  as for a client's delete. A folder move out of a pool is not refused during a drain: the
  drain's steps are directory-level and do not count as "owing" (`Journal.PendingMembers`).
  Tests: `linux/pool/drain_writes_test.go`, `linux/server/pool_disks_promote_test.go`.

As built (UI):

- **Where.** `linux/server/static/app.js` (`poolMemberActions`, `forgetDiskDialog`,
  `drainDiskDialog`, `cancelDrainDialog`, `drainBlock`/`watchDrain`, `lostFilesList`), `app.css`.
  No backend change; `API.md` gained the error fields the UI reads (`operation`, `kind` of
  `operation_in_progress`; `member` of `bin_not_empty`). Covered by step 9 of
  `linux/tests/admin_ui_visual.cjs` (`--shared-only`), whose fixture answers the forget, drain,
  cancel and lost-file routes the way `pool_disks.go` does.
- **Buttons** come from `layout[].actions` only. A row also shows why its disk is offline
  (`store_reason` in words), a "Draining" badge, and, for a drain that runs, its progress in the
  row: state, files and bytes moved and to go, the file in transfer, the error of a waiting or stuck
  drain, and **Cancel drain** while `can_cancel`. `GET …/drain` is polled every 2 s (5 s while
  waiting or stuck, or after a failed read); the poll stops when the drain is over, the page is
  drawn again or left. A new state redraws the page (the journal entry and problems change with
  it) and keeps the keyboard focus on the drain. A drain that is over stays as one line above the
  disks while the journal has it.
- **Forget** needs a ticked box and says what is lost (`size_bytes`/`file_count` of the row, when
  known). Its answer stays on the page as a notice (files and bytes lost, `store.kept` or
  `store.pending`, `members_below_minimum`) with a download button; a pool removed by the forget
  sends the notice to the list page. **Drain** never sends `discard_bin: true` unless the box that
  appears after `409 bin_not_empty` is ticked; `507 no_space` is worded from its fields
  (total room, or the largest file against the largest room).
- **Lists of lost files**: on the page of a shared directory (`lost_files`) and, for every shared
  directory including those that are gone, on `Files → Shared` (`GET /api/pools/lost-files`).
  Downloads go through `fetch` because every `/api/` route needs `X-OKDisk-Admin`; a plain link
  would get `403`.

### Phase 6 (optional): server-side promote

- Move or copy from a pool to a replicated directory without a client round trip (copy, verify,
  delete source), exposed as an admin/user API call and as WebDAV `MOVE` across top-level
  directories, which was `409` (`linux/dav/dav.go:505` at `d367d49`). This directly serves the "move picks
  to the redundant store" workflow.
- Optional `X-OkDisk-Group` upload header that overrides the folder group for custom clients.

As built:

- **Where.** `linux/pool/promote.go` (`Transfer`, `TransferIO`, `LockPools`) holds the whole
  rule set, shared by every surface; `linux/pool/group.go` the group override. The surfaces only
  supply the storage operations and their own framing: `linux/dav/pool_promote.go` (WebDAV `MOVE`
  and `COPY` across top-level directories, replacing the `409` in `dav.go`; access rules, lock
  tokens, `207` for a partial folder) and `linux/server/pool_promote.go` (the route
  `POST /v1/dirs/<dir>/transfer` of the user API and the admin mirror). `linux/server/API.md`,
  "Moving and copying between directories", is the reference for the behaviour.
- **Combinations.** All four work on every surface: shared → replicated (the promote),
  replicated → shared (through placement and the one-path-one-member checks), shared → shared,
  replicated → replicated. The last one also works in the standalone `okdisk-dav`. A plain
  directory is read with the same bridge probe and listing as a member (they work on any live
  directory), as a tree with one holder, so there is one code path, not four.
- **One file = copy, verify, delete.** Copy: the core's verified read of the source into a
  staging file, then the core's `put` (which verifies every replica before it commits); the
  stored `sha256` and size must be the source's. Verify (move only): the destination is read back
  in full through the verified read. Delete (move only): after a last probe that the source is
  still the copied file. The delete is the last commit, so a kill in between leaves both copies
  or only the destination.
- **Destination rules, and two deliberate differences from a move inside one directory.** A
  transfer removes nothing at the destination. (1) A file with the same bytes (`sha256`, size)
  counts as already transferred, with or without overwrite: nothing is written, a move verifies
  it and deletes the source. That is what lets the same request, sent again, finish a move that
  was cut short. (2) A folder merges into a folder that is there, instead of replacing it (WebDAV
  `Overwrite: T`) or requiring it to be empty (the API's `move`): replacing would put the files
  an interrupted first attempt had already promoted into the bin on the retry. (3) A file never
  replaces a folder, nor a folder a file, also with `Overwrite: T` (`409`). Everything else
  follows the surface: overwrite flag / `Overwrite:` header, `412` on WebDAV when overwriting is
  forbidden, the parent must exist (`409` on WebDAV, `404` on the API).
- **Folders and partial failure.** The tree is listed first; the transfer is refused up front
  (`503`, nothing changed) when a member holding part of the source folder, or of a destination
  folder that is merged into, is unavailable (for a move also: not writable, or owing a journal
  step), and on the API when the plain destination fails the core's `preflight`. Then file by
  file, parents first. A file refused for what is at its destination is skipped; any other
  failure stops the run. The answer lists what failed and what was not tried (all still at the
  source); everything else is at the destination. After a complete move the emptied source folder
  is removed: one journalled `folder-delete` in a pool, one `rmdir` per folder in a plain
  directory. Before the pool's `folder-delete` every member is listed by itself (not merged):
  the merged listing shows a path once, so a file one member holds where another holds a folder
  (a broken invariant) would otherwise be deleted with the folder without having been
  transferred. A folder that cannot be removed is reported (`source_left`, `207` on WebDAV) and
  is not an error of the transfer.
- **No journal kind was added, on purpose.** The journal exists for operations whose half-applied
  state breaks a rule or hides data until every member has taken its commit (a rename on one disk
  only, a delete behind a hide filter). A half-done transfer breaks nothing: every file is live
  at the source, at the destination or, for a moment, at both, and both directories stay fully
  usable. A journalled transfer would also have cost more than it gives: a pending step without a
  hide filter blocks every write to the pool through `WriteGate` (so a full or offline
  *destination* would freeze uploads into the *source* pool), the reconciler would copy data
  under the pool mutex at daemon start, a replay would have to decide again about files that
  appeared meanwhile, the journal has no cancel, and a transfer between two plain directories has
  no pool to journal under. The retry rule above gives the same end state with none of that; the
  price is that the daemon does not finish an interrupted transfer by itself. The request has to
  be sent again (it is reported as incomplete, never as done).
- **Serialisation.** The caller takes a mutex for each of the two directories with
  `pool.LockPools` (sorted by id, so two opposite transfers cannot deadlock), inside `writeMu` on
  WebDAV. They live in the same `pool.Locks` as the pool mutexes: for a pool it is the mutex of
  all its writes; for a plain directory, keyed by its directory id, nothing else takes it, so it
  only orders transfers among themselves. That is needed: two opposite moves of the same bytes
  between two plain directories would otherwise each find "already there" and each delete its
  source. `Transfer.Run` passes `Engine.WriteGate` for every pool it writes to (the destination;
  the source of a move). The pools are read from the registry again under the mutexes, and only
  `live` ones take part. A copy out of a pool with a half-applied rename is a read and goes on.
  Other writers of a plain directory are not excluded (the core has no guarded delete): a file
  overwritten at the source between the last probe and the delete loses its new version to the
  bin. `lock.go` says who holds two mutexes.
- **WebDAV metadata.** Dead properties and locks are moved per transferred resource
  (`Transfer.OnTransferred`, `MetaStore.transferMeta`), not for the whole subtree at the end, so
  a merge keeps the properties of what was already at the destination and a partial move leaves
  no lock on a vacated path.
- **ACL.** WebDAV: read on the source directory, write on the destination, write on the source
  for a `MOVE`; a pool is matched by its pool id. A `COPY` across directories is the one mutation
  whose request path is only authorised for reading (`copiesAcrossTopLevel` in `ServeHTTP`). The
  files API has no per-directory rules.
- **Bridge.** One function was added to the WebDAV C glue, `okd_dav_rmdir` (the core's
  `op_rmdir`), for the removal of emptied source folders of a plain directory. Nothing under
  `linux/core` changed.
- **`X-OkDisk-Group`.** `pool.ParseGroup` validates it like a relative folder path (`400`
  otherwise); `Planner.UploadInGroup` probes with `FileProbeArgsInGroup` and places with
  `PlaceInGroup`. Only the group facts of step 4 change: existing path, conflict checks and stem
  come first as before, and the path of the file is untouched. Accepted on WebDAV `PUT` and the
  API's `PUT`; ignored for plain directories.
- **Limits to know.** The modification time is carried over in whole seconds; `mode` and `atime`
  are not. A moved file is read twice. The source goes into the bin (one item per file), so space
  returns only after a purge and `cleanup`. One folder transfer covers at most 65,536 entries. A
  transfer holds the pool mutexes (and `writeMu` on WebDAV) for its whole run.
- **With Phase 4** (checked on the merged tree). Only a pool in state `live` is a source or a
  destination: `Transfer.Run` checks the state itself and the surfaces re-read both pools under
  the mutexes (`livePool`; `poolCurrent`, whose name check also covers the WebDAV destination),
  so a pool that is `deleted`, `purging` or `needs_review`, or that was renamed or deleted
  between the request and the lock, is not found (`404`; on WebDAV `409` as a destination: its
  name is no collection). The whole-pool operations take the same pool mutex, so none of them
  runs in the middle of a transfer. A live pool with a member still in the bin (restored while a
  store was away) is read-only: as a destination and as the source of a move it is refused by
  `WriteGate` like every other write (`503`, `Retry-After: 30`); as the source of a **folder
  copy** it is refused by `Transfer.Run` with the same answer, because the member in the bin is
  not served and the copy would leave out its part without a word; a **file copy** out of it
  works like a download (a file on the member in the bin is `404`, as for `GET`). The admin Files
  page has "Move to another directory" on each row.

## 6. Acceptance for the feature

- A pool over N stores accepts uploads until the sum of its members is full (minus reserve).
- With one store unplugged: files on the other stores read and write normally; files on the missing
  store are listed and answer `503`; no path ever becomes live on two members.
- A raw file and its sidecars share a store whenever that store has room.
- `check`, `repair`, `cleanup`, `rebuild` + `promote` behave for members exactly as for plain R=1
  directories; `make durability-gate` passes unchanged apart from the Phase 0 and Phase 5 additions.
- Plain replicated directories behave exactly as before.

## 7. Risks and limits to state in the docs

- One copy: a dead disk loses its files, and a bad sector is detected but cannot be repaired.
- Cross-disk folder operations are not atomic; another client can briefly see a half-applied state.
- Listing a pool costs one proof per member; cached proofs make this cheap, a cold cache does not.
- The placement probe adds index reads to every upload. Measured in Phase 2
  (`BenchmarkPoolPlacementProbe` in `linux/dav/pool_write_test.go`; a pool of two members holding
  10,000 files in one folder, tmpfs, one machine): about 15 ms per probe (12 to 15 ms over three
  runs), and the same for the whole placement decision of a `PUT`, which needs one probe. Almost
  all of it is the read proof of each member, which digests every index row of the member: a
  probe without the stem and group scans costs the same, a probe of a 10-file pool in the same
  catalog 0.4 ms, and the two lookups a `PUT` into a plain directory of 10,000 files already makes
  cost about 23 ms (23 to 28 ms). The cost therefore grows with the number of files in the pool
  exactly as every lookup of a plain directory grows with its files. A cache of placement facts
  would not remove the proof, so none was added.
- Mirror-style sync tools would treat hidden files as deletions; this is why files on an offline
  disk are listed and fail on read, not hidden.

## 8. Decisions taken here that the owner may want to flip

| Decision | Chosen default | Alternative |
| --- | --- | --- |
| Group for placement | The file's parent folder (`group_depth = 0`) | First N path segments, so `shoot/raw` and `shoot/jpg` stay together |
| Files on an offline disk | Listed, reads answer `503` | Hidden until the disk returns |
| Folder rename with an involved disk offline | Refused | Left pending like delete |
| Folder delete when a disk that is there fails its part | Accepted, hidden, entry `stuck` and retried | Answer an error (the folder would be hidden anyway) |
| Writes while a folder rename is half applied | Refused (`503`) for the whole shared directory until the journal finished it | Refuse only paths under the old and new name |
| Minimum stores in a pool | 2 (one filesystem allowed, with a warning) | Allow 1 and grow later |
| Reserve per disk | 1 GiB, fixed at creation | Editable later in the pool's settings |

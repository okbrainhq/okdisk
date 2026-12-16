# Native pool module: parity with Go `okdiskd`

The shared-directory (pool) module of `build/okdisk-native` (`native/pool*.c`) ports
`linux/pool` and the pool parts of `linux/server` (`pools.go`, `pool_write.go`,
`pool_lifecycle.go`, `pool_ops.go`, `pool_disks.go`, `pool_bin.go`) onto `okdiskctl`. This file
lists what matches Go, where the native module deliberately fails closed instead, what
`admin.c` has to call, and what is still missing. Linux only.

## State files (`a->service`: `ROOT/service`, or okdiskd's `--service-dir` with `--existing`)

The module keeps its files in the app's service directory (`pool_state.c`, `const int
pool_uses_app_service = 1`), whatever its name (okdiskd's default `STATE.service` included), under
the `service.lock` the caller holds.

| File | Go | Native |
|---|---|---|
| `pools.json` | `registry.go` (version 1) | `pool_reg.c`: same strict decoding, same `MarshalIndent` layout |
| `pool-ops.json` | `journal.go` (version 1) | `pool_journal.c`: actions this build cannot run are kept and reported stuck |
| `pool-bin.json` | `bingroups.go` (version 1) | `pool_bin.c`: same strict decoding (`id`, `pool`, `kind`, optional `path`, `created`, `items[{dir_id,trash_id}]`), same layout |
| `pool-lost/lost-<pool>-m<seq>-<op>.jsonl` | `forget.go` (`okdisk-lost-files-v1`) | `pool_forget.c`: header / file / summary lines, temp file + fsync + rename + dir fsync |

No conversion: every file written here decodes in `linux/pool`, and the other way round. A file
that exists but cannot be used is never overwritten (registry and journal: pools are not served;
`pool-bin.json`: the bin lists items one by one, as Go). Registry and journal writes whose rename
happened but whose directory `fsync` failed are adopted in memory and fence every later change
until a restart (README, Safety).

## What matches Go

- **Lost `pools.json`** (`pool_rebuild.c`, `RebuildRegistry` + `tryRebuild`). A missing file at
  start sets "rebuild pending"; the rebuild runs as soon as `status` is readable and usable
  (initialised, authoritative): at start, on the reconciler's timer, on `GET /api/pools` and
  before a creation. Member directories (live and binned; purged ones left out) are grouped by
  the pool id in their reserved name; seq from the name; the name of the member with the highest
  generation; all live = `live` (fewer than 2 = `needs_review`, a live-name clash with a smaller
  pool id = `needs_review`), all binned = `deleted` (latest `deleted_at`), mixed = `needs_review`;
  duplicate seqs / ids are left out with a note; `next_seq` above the highest seq; default
  settings; written only when at least one pool was found. `GET /api/pools` and the status view
  show `rebuild_pending` and `rebuilt {at, needs_review, notes, pools}` as Go. This covers an
  **interrupted first creation** too: its members carry reserved names and no registry exists.
- **Needs review**: hidden from `/v1` and every listing, `actions: ["restore","delete"]`, the
  `pool_needs_review` finding of `/api/pools/check`, restore all / delete all.
- **Bin groups** (`pool_bin.c`, `BinGroups.Record/Sync/RemoveItems/RemovePool/Prune`): recorded
  after every step that made a bin item of an entry with more than one delete-like step, synced
  from the whole journal at start (a crash between the journal write and the link loses
  nothing), pruned on restore/purge, on a permanent delete of the pool, when a member is dropped
  (forget / drain) and after `empty`.
- **The bin of shared directories** (`binRows`, `resolveBin`, `binRestore`, `binPurge`,
  `binEmptyPrepare`, `binEmptyDone`, `binBrowse`; `RestoreBinItems`, `PurgeBinItems`): member
  items shown as items of their pool, one row per journal entry, one row per deleted pool;
  restore with the conflict check across members (`409 conflict`, `503` when the holder is away),
  cancelling the pending rest of the entry; purge (already gone counts); a deleted pool's row is
  the pool restore / permanent delete; `empty` refused while a pool needs review or is still
  being restored, deleted pools purged through the pool layer first
  (`shared_directories_purged`); a plain directory never restored under a live pool's name.
- **Status and insights grouping** (`pool_status.c`, `groupStatus`, `groupInsights`,
  `statusView`, `journalView`, `checkPlainDirName`).
- **In-place writes** (`pool_write.c`): `PATCH` of a file (write-at, write-at-if-generation,
  resize) and `POST .../attrs` on the one member that holds the path; resolve, never place.
- **Forget lost disk** (`pool_forget.c`): the ordered `member_forget` entry (`lost_export`,
  `dir_forget`, `store_unregister`), every refusal of `ForgetMember`, the lists of lost files and
  their routes, the layout `actions` / `store_reason` / `draining` of `GET /api/pools/<id>`.

## Writes through the share (`pool_share_write.c`, WebDAV and the OKPhotos direct API)

Go: `linux/dav/pool_write.go` and `direct_write.go` over `linux/pool/write.go` and the journalled
folder operations of `pool.Engine`. Resolve, then delegate: `pool_sw_*` (`pool_api.h` "share
writes") only decide which member directory takes a single-path change, from one fresh probe of
every member (`view_open`), and `dav.c` / `dav_direct.c` then make the same engine call a plain
directory uses with that member's id. What spans members goes through the journal here (entry
first, then the members, the reconciler for a member away). The share holds `a->data_mu` from its
preconditions and lock checks to the commit (Go: `writeMu`, then the pool's mutex), the same mutex
`/v1` takes, so a decision stays true until its commit; `pool_share_before_request` replays what
can run before that (Go `BeforeRequest`).

| Operation (WebDAV / direct) | Go | Native |
|---|---|---|
| every write | `poolBegin`: live, still served under the request's name, `WriteGate` | `pool_sw_begin` (404, 503 + `Retry-After`) |
| PUT / `put`, `init`, `replace` | `Planner.UploadInGroup` (`X-OkDisk-Group`), `UploadParent`, `Core.Put` on the member | `pool_sw_place`, `pool_sw_parent` (creates the parent on the member when it lives elsewhere only), `de_put_mtime` / `de_put_fd`; an existing file is overwritten on its holder only |
| MKCOL / `mkdir` | `NewFolder` (405 for anything there on any member), `Parent` (409) | `pool_sw_new_folder`, `pool_sw_parent`, `de_folder_create` |
| DELETE / `remove` | `File` + `Core.Delete`; a folder: `Engine.DeleteFolder` | `pool_sw_file` + `de_delete`; `pool_sw_delete_folder` (a member away: its step waits behind a hide filter, the folder is gone for every client at once) |
| `rmdir` | `Engine.RemoveEmptyFolder` | `pool_sw_rmdir` |
| MOVE / `rename` | `Move` (PlanMove); one `move` in the holder; `MoveFileOver(replaceFolder)`; `MoveFolder` (DestReplace / DestMustBeFree, parent required) | `pool_sw_plan_move`; `de_cmd move`; `pool_sw_move_file_over` (`engine_move_file_over_ex`); `pool_sw_move_folder` (`DEST_REPLACE` / `DEST_FREE`) |
| COPY of a file | `Locate`, `Upload`, verified read from the holder, `Put` | `pool_sw_locate`, `pool_sw_place`, `de_get` (sha/size checked, 409 when changed), `de_put_mtime` |
| PROPPATCH mtime | `File` / `Folder` (ResolveFolder: the explicit row), `SetMtime` | `pool_sw_file` / `pool_sw_folder`, `de_setattrs` |
| LOCK of an unmapped name | `Upload(rel, 0)`, empty `Put` | `pool_sw_place`, `de_put_mtime` (create only) |

Statuses follow Go (`poolWriteStatus`, `poolPutStatus`, `destClashStatus`, `journalStatus`): a
collection at a PUT path is 405, COPY of or onto a collection is 405 with Go's pool `Allow`
(`OPTIONS, PROPFIND, HEAD, GET, PUT, DELETE, MKCOL, MOVE, PROPPATCH, LOCK, UNLOCK`), or 412 with
`Overwrite: F`; a journalled move without the parent is 409; every 503 carries `Retry-After: 30`.
The direct API maps them with `directStatus` and checks the destination against the merged listing
(catalog names on a member away included: "offline"). ACLs are evaluated on the pool id, never a
member id; no reply names a member directory. `engine_move_folder` gained `DEST_REPLACE` and
`engine_move_file_over_ex` the folder replacement and `dest_existed` (`pool_engine.c`; the `/v1`
callers are unchanged).

Tests: `native/tests/pool_share_write.sh` (part of `make native-check`; `OKDISKD=` adds the Go
parts): every operation above on two real stores with the member directories checked through
`okdiskctl` (no second copy, nothing else changed), a read-only pool (ACL `ro` by pool id, a
read-only share) and an authorised one (ACL `rw` by pool id), a store taken away (503 +
`Retry-After`, nothing changed; a folder DELETE waits for it and runs when it returns), restart;
the photo lifecycle of the direct API (working and previews roots with their markers) written by
the native daemon and read by `okdiskd` and back (C -> Go -> C -> Go, identical `walk`, `stat` and
PROPFIND bodies, check job); and 58 WebDAV and direct requests sent to `okdiskd` and to the
native daemon on identical fresh layouts with the same statuses, `Allow`, `Retry-After`, direct
codes and resulting tree. `listeners.sh` now writes into the pool through both and compares the
pool's PROPFIND with `okdiskd` byte for byte (no normalisation).

## Where the native module fails closed instead

- While a lost `pools.json` cannot be rebuilt yet (catalog unreadable or not usable), `okdiskd`
  serves an empty registry and lets a creation proceed (which then makes the later rebuild
  impossible). Here creation answers `503 unavailable` (`Retry-After: 30`),
  `pool_registered_member` answers `-1`, and bin restore / purge / empty answer
  `500 pool_registry_unavailable`.
- While the registry or journal cannot be used, Go's bin treats every id as plain; here restore,
  purge and empty are refused (`500 pool_registry_unavailable`), since nothing tells member
  items apart.

## Entry points for `admin.c` (`pool_api.h`)

| Go call in `admin.go` | Native |
|---|---|
| `apiStatus`: `Pools.statusView()`, `journalView()`, `groupStatus(core)` | `pool_status_registry_json()`, `pool_status_journal_json()`, `pool_group_status(text, len)` |
| `apiInsights`: `groupInsights(core)` | `pool_group_insights(text, len)` |
| `apiMkdir` / plain renames: `checkPlainDirName` | `pool_check_plain_dir_name(name, res)` |
| `handleBinList`: `binRows` | `pool_bin_rows(trash_list_text, len)` |
| `handleBinBrowse`: `binBrowse` | `pool_bin_browse(a, id, path, res)` (1 = run `trash-browse`) |
| `handleBinMutation` restore / purge | `pool_bin_restore(a, id, name, res)`, `pool_bin_purge(a, id, res)` (1 = run the core command) |
| `handleBinMutation` empty | `pool_bin_empty_prepare(a, res, &n)` then `trash-empty`, then `pool_bin_empty_done()` |

Contract: strings in, malloc'd JSON out (NULL on OOM / unusable input); route helpers set the
reply and return 0, return 1 for "plain, the caller runs the core command", -1 on failure. The
bin mutations and browse are called **with `a->data_mu` held** (admin.c already holds it around
its bin guard and core call), and the core command for a `1` answer runs under the same hold.
`pool_testroutes.c` (built only with `-DOKDISK_POOL_TEST_ROUTES`) is a working reference of that
wiring under `/api/pools/_test/...`. Once `admin.c` uses these, `bin_pool_guard` goes away and
one `pool_safety.sh` check changes meaning: a row of a registered member with a plain name is
then restored through the pool layer (conflict-checked) rather than refused.

## Tests

`native/tests/pool_compat.sh` (part of `make native-check`), three parts on fresh fixtures:

- **main** (48 checks): builds the test-routes variant from the same sources and build inputs as
  `BIN`; rebuild after an interrupted first creation (5 pools: live, needs_review ×3, deleted;
  notes; Go layout; data served), fail closed while `status` is not authoritative (a CLI wrapper),
  status/insights grouping, bin rows and groups (restore, purge, browse, conflict), SIGKILL after
  the first step of a folder delete with replay, `pool-bin.json` lost (Sync) and corrupt (never
  overwritten), deleted pools in the bin, plain names, `empty`.
- **write** (52 checks): in-place writes and SETATTR, refusals, the transfer route served (bad
  `to_dir` 400, a member id 404 and never named).
- **forget** (50 checks): refusals, forget of a missing store, the lost-files list and routes,
  crash at `forget_forgotten` replayed at restart.

`pool.sh` and `pool_safety.sh` were updated only where Go's behaviour superseded a "not built"
answer (forget is now `409 store_reachable` for an online store; a missing `pools.json` is now
rebuilt). `POOL_COMPAT_PARTS="main"` runs one part.

## Transfers (`pool_transfer.c`)

`POST /v1/dirs/<dir>/transfer` and its admin mirror (the admin UI's "Move to another directory",
with "Keep the original") between a shared directory and a plain one, or two shared directories:
a port of `pool.Transfer` (`linux/pool/promote.go`) as `handleTransfer`
(`linux/server/pool_promote.go`) runs it. `files.c` owns the route and its body rules for every
pair of directories (`pool.c` leaves `transfer` to it); when an end is a live shared directory it
calls `pool_transfer_run` (`pool_transfer.h`).

- One file is one unit: the core's verified `get` of the source (only from a store proven current,
  re-hashed against the core's digest and the listing's size and SHA-256), an absent-only create
  (`create-with-attrs` with the modification time, or `put-if-absent`) or, with `overwrite`, a
  `put` on the member placement chooses (`view_place`: holder of an existing file, else stem,
  group, spread, room and reserve, parent folder made on that member when it is on another one
  only), then for a move a full read-back of the destination and, after a fresh look that the
  source is the same file on the same usable store, the `delete` into the bin. Nothing is deleted
  before the read-back matched; a destination holding the same bytes counts as transferred, so a
  retry after any crash finishes. No journal of its own (as Go); the emptied source folder of a
  complete pool move goes away in one journalled `folder_delete` after each member was read alone.
- Pools must be live with no member in the bin; the write gate runs for the destination pool and
  the source pool of a move; reads apply the journal's hide filters; any store needed and away is
  `503 replica_unavailable` (`Retry-After: 30`) before anything is written. Member ids are
  replaced by their pool's id in every answer.
- Locks: `ptx_order_mu` (shared with `files.c`'s plain-to-plain runs) then `a->data_mu` for the
  whole run (Go: `LockPools`).
- Same answers as `okdiskd` (sorted keys, Go's messages, the `transfer` report in errors), checked
  by `native/tests/pool_transfer.sh` (with `OKDISKD=` the same script runs on `okdiskd` and every
  answer must be equal), which also kills the daemon at `promote_after_copy`, `_verify`, `_delete`
  and inside a folder move and restarts it, injects copy / read-back / delete failures
  (`OKDISK_POOL_TEST_FAULT=promote_copy|promote_verify|promote_delete`) and holds a run
  (`OKDISK_POOL_TEST_HOLD`) to show other writers wait.
- Differences from Go: no `503 cancelled` (a run always finishes when the client goes away); a
  pool member whose `list` fails outright (not merely offline) refuses every folder transfer out of
  that pool, since it cannot say what it holds.

## Gaps

- WebDAV MOVE/COPY across top-level directories with a shared directory on either side (Go
  `pool_promote.go` over `pool.Transfer`, the same engine as `/v1/.../transfer`): `405` after the
  preconditions and lock checks, nothing changes (use `/v1/.../transfer` or the admin UI's "Move to
  another directory" instead).
- Share writes inside a pool are serialised with every other write under `a->data_mu` (Go: one
  mutex per pool); each decision probes every member (`VIEW_LIST`), so large pools pay one
  listing per member per request. The PUT pre-check before the body (Go `poolPutPrecheck`) has no
  counterpart: the host has the body already; the commit decides.
- Transfers (above) re-read both sides through okdiskctl for every file (one `list` per member,
  plus `insights` for a pool, per decision), so a folder of many files is slower than okdiskd; and
  the run holds `a->data_mu` throughout, so every other write of the process waits for it.
- `admin.c` now calls every entry point: `/api/status` and `/api/insights` are grouped
  (`pool_group_status` / `pool_group_insights`), `/admin/bin` lists `pool_bin_rows`, browse,
  restore, purge and empty go through `pool_bin_*` under `a->data_mu`, and `POST /api/dirs`
  checks `pool_check_plain_dir_name` (`pool_compat.sh` drives these admin routes and checks them
  against the test routes; `listeners.sh` compares insights and the bin with `okdiskd`). In
  existing mode they apply only when the pools of that directory are served.
- Pool file uploads, downloads, transfers and in-place writes (`PATCH` offset/guarded/resize and
  `POST .../attrs` size) enforce live effective limits (`app_transfer_limit` /
  `app_guarded_write_limit`: `service.json` `max_upload_bytes` up to 1 TiB, clamped by
  `--max-temp-bytes` and `OK_MAX_UPLOAD`, and half `--max-temp-bytes` for full-file PATCH /
  capacity write-scratch) and share the transfer reservation budget (`--max-transfers`,
  `--max-temp-bytes`, `--disk-reserve`) across `/v1`, pool, WebDAV and direct share. Pool JSON
  control endpoints enforce a 64 KiB body cap (matching Go `MaxJSONBody`).
- Lists of lost files are compared with Go by format, not byte for byte; the download refuses a
  symlinked list (`O_NOFOLLOW`).
- The rebuild's creation time is the rebuild time and the settings are the defaults (as Go:
  neither is in the catalog).

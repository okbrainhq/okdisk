# OKDisk v2 C core: on-disk format, protocols and CLI contract

This document covers the portable C storage core (`linux/core/`, public header `linux/include/okdisk.h`) and its machine CLI, `build/okdiskctl`.

Build and test it from the repository root:

```
make -f linux/core.mk core          # build/okdiskctl, build/libokdisk.a
make -f linux/core.mk core-test     # unit tests + CLI integration tests (temporary stores)
make -f linux/core.mk core-asan     # same tests under ASan/UBSan
```

Dependencies are a C11 compiler, `libsqlite3` and Go 1.22+ (tests only). SHA-256 and JSON are implemented in-tree.

## 1. Model

- A **store** is an ordinary directory managed by the OS (a mounted disk, a folder, …). It becomes a store only through `register` on an empty directory. Registration writes a marker that binds the store to one catalog.
- A **directory** (`mkdir NAME R`) is pinned to exactly **R** stores, chosen when it is created (by the core, or named by the caller: `mkdir NAME R STORE_ID...`, §7). The assignment never changes implicitly. Only `rebalance` changes it, one store at a time.
- Each directory has a **commit chain** (generations 1, 2, 3, …). Every record names its parent's hash, the assignment (epoch and store ids), the operation and any idempotency key.
  - Deletions are recorded as tombstones and are never removed.
  - The chain is replicated to every assigned store.
- **File contents** are immutable, content-addressed objects named by their SHA-256. Each object is verified after it is written.
- Inside a directory, files live at logical paths; **folders** are explicit (`folder-create`) or implied by the paths below them. `delete` and `folder-delete` move files and folders into the catalog's **bin**, and `dir-delete` moves a whole directory there; `trash-restore` brings them back without ever overwriting (§4b). Every one of these is a commit of the directory's own chain, so it is atomic and survives the loss of `okdisk.db`. The one exception is `dir-forget`, which drops a live directory whose stores are all missing from disk: there is no store to commit to, so it changes the catalog only and leaves a receipt there (§4b).
- The **STATE directory** (`--state STATE`) holds `okdisk.db`, a SQLite index that is authoritative for "which generation is current". It also holds `okdisk.lock` and `backups/`.
  - The stores alone can rebuild a candidate index without this database (§6).
- A matching hash proves the bytes belong to some revision. It does not prove that revision is current. Currency comes from the authoritative index, or, after a DB-less rebuild, from seeing every assigned store.
- The index has no page checksums, so it is never trusted on its own: before a command answers from it, the **catalog proof** (§4a) checks it against the hash-verified on-store history.

## 2. Store layout

```
STORE/
  okdisk-store.json                      {"format":"okdisk-store-v1","store_id","catalog_id","created"}
  okdisk-store.lock                      flock target for writers on this store
  objects/<aa>/<sha256>                  immutable payloads, mode 0400
  dirs/<dir_id>/commits/<gen:020>.json   commit records (never deleted)
  dirs/<dir_id>/prepare/<txid>.json      prepare records (cleanup removes them once decided)
  dirs/<dir_id>/freeze.json              rebalance fence on survivors (removed at the end)
  dirs/<dir_id>/retired.json             retirement fence on a replaced store
  catalog/<dir_id>.json                  advisory hint: lets a rebuild report dirs whose stores are absent
  tmp/  quarantine/  trash/<plan_id>/
```

Every file is published the same way:

1. Write a temp file in `tmp/`.
2. `fsync` it.
3. Use `linkat` to put it in place. This never replaces an existing file.
4. `fsync` the parent directory.

If an `fsync` fails, the operation fails. Failed `fsync`s are never retried.

If the target already exists with identical bytes, the publish succeeds (this makes retries idempotent). If it exists with different bytes, the result is `conflict`.

All store I/O goes through a directory fd opened with `O_NOFOLLOW` (`openat`, `linkat`, …), so a disk unmounted mid-operation cannot redirect writes to the root filesystem.

### Store identity checks

A store is reported online only if all of these hold:

- the marker exists and parses;
- `store_id` matches the catalog;
- `catalog_id` matches;
- the root directory inode matches the value recorded at registration.

Otherwise the store is unavailable with a `reason`:

| `reason` | What it means |
| --- | --- |
| `path_missing` | The store path does not exist. |
| `marker_missing` | Typically a bare mountpoint. It is never re-initialised or written to. |
| `marker_invalid` | The marker does not parse as expected. |
| `store_id_mismatch` | The marker names a different store. |
| `catalog_mismatch` | The marker belongs to another catalog. |
| `identity_changed` | A byte copy of the store was put in place of the original. |

`register` refuses:

- `/`;
- symlinks;
- non-empty directories;
- a path already registered (`exists`);
- a path nested inside or around another store or the STATE directory (`unsafe_path`);
- a directory that already carries a marker (`exists`). The one exception is an interrupted registration of the same catalog, which is adopted.

"Empty" is strict. Without a marker, the only entry allowed is `lost+found` (a real directory).

Our own skeleton (`tmp`, `objects`, `dirs` and `catalog` as real, **empty** directories, plus regular lock and marker files) is accepted only for a verified retry: the directory must carry a marker of this catalog whose store id is not yet registered.

Anything else is refused (`unsafe_path`) before anything is written. That includes an empty `tmp/`, a stray lock file, or user files inside skeleton-named directories, and it keeps cleanup from ever treating user data as garbage.

A registration interrupted before its marker was written leaves a partial skeleton. You must remove that skeleton by hand before registering again.

Stores on the same filesystem are **allowed, with a warning** (`stores_share_filesystem`).

## 3. Commit record

The record is canonical single-line JSON followed by `\n`. Its hash is the SHA-256 of the exact file bytes.

```
{"format":"okdisk-commit-v1","catalog_id","dir_id","generation","parent",
 "txid","epoch","replicas","stores":[...R ids...],"op":"create|put|delete|assign|trash|trash_folder|
 folder_create|folder_rename|move|rmdir|put_excl|restore|dir_rename|dir_trash|dir_restore|trash_subtree|rmdir_grouped",
 "name","path","object","size","idempotency_key","prepare","old_store","new_store",
 "transition","time"[,"new_path"][,"trash"]}
```

`new_path` (on `folder_rename` and `move`) and `trash` (only on `restore` / `dir_restore`: the bin item id) were added with catalog schema v2. They are serialized only on the records that use them, so every v1 record keeps its exact bytes and hash. A v1 `delete` record (permanent tombstone) is still folded as before; `delete` now writes `trash` (§4b).

Parsing treats the record as untrusted. The parser:

- enforces size and depth bounds;
- rejects duplicate keys;
- checks that ids are hex;
- requires `len(stores) == replicas` with no duplicate stores;
- rejects logical paths with `..`, `.`, empty segments, control characters or backslashes;
- requires `parent` to be empty exactly when `generation == 1`;
- per operation, requires its fields (`folder_rename`: two valid paths, neither inside the other; `move`: two valid paths, target not in source subtree; `put_excl`: path, object, verifier; `rmdir`: path and no payload; `restore`: a hex `trash` id and a valid path; `dir_rename` / `dir_restore`: a valid name) and refuses `new_path` / `trash` on any other operation.

Logical paths never become filesystem paths, because objects are content-addressed.

## 4. Write protocol (`put`, `delete`, `mkdir`)

1. **Single writer.** Take an exclusive `flock` on `STATE/okdisk.lock`. This works across processes; on timeout the result is `locked`. Then take an exclusive lock on each assigned store.
2. **Preflight / fence.** Every one of the R assigned stores must:
   - be online and pass the identity check;
   - hold exactly the DB head record (same hash) in slot `head_gen`;
   - have an empty slot `head_gen + 1`;
   - carry no active `freeze.json` and no current `retired.json`.

   If any store fails, the command refuses with `replica_unavailable`, `replica_stale`, `conflict` or `frozen`. Nothing is written, there is **no fallback** to another store, and the R requirement is never weakened.
3. **Payload.** Stream the input once into a temp file on all R stores while hashing. `fsync` each copy, re-read and verify it, then link it into `objects/`.
4. **Prepare.** Publish `prepare/<txid>.json` durably on all R stores.
5. **Decision.** Insert a `pending` row into SQLite with the exact commit bytes (`synchronous=FULL`). This is the commit decision. Before this point, a failure is a clean refusal; leftovers are unreferenced and invisible.
6. **Publication.** Publish `commits/<gen>.json` on all R stores.
7. **Finalize.** In one SQLite transaction, apply the record to the index and delete the `pending` row.

A success response therefore means the record and the payload are durable on all R stores. Any failure after step 5 is reported as **`in_doubt`** with `txid` and `generation`, and is never rolled back. The directory blocks writes until `repair DIR` rolls the decision forward; that needs every target store to be reachable. Retrying `put` with the same `IDEMPOTENCY_KEY` then returns the original result (`replayed: true`) without creating a second generation.

## 4a. Catalog proof and read currency

Full design and test evidence: `linux/testing/CATALOG-FIX.md`. Code: `linux/core/proof.c`.

Before `get`, `list`, `put`, `delete`, `preflight`, `repair`, `rebalance` and cleanup answer from the index, the core proves two things:

1. **Currency.** No reachable registered store that holds the directory has a commit generation beyond the catalog head. The only exception is slot `head+1` holding exactly the catalog's own `pending` (in-doubt) record. Any other newer generation means the catalog is behind (for example, an older `okdisk.db` was restored) and the command fails with `conflict`; it is never downgraded to `latest_unknown`. The head is **proven** when a reachable member holds exactly the head record and every reachable store holding the directory could be listed. An unreadable listing or a probe error other than `ENOENT` is uncertainty, not proof.
2. **Agreement.** The directory's index rows (head, ordered members, entries including tombstones, idempotency rows, retirements) equal the fold of the verified chain `1..head`. A difference or a scan error is `corrupt`. A digest of a verified replay is cached in `STATE/proof/<dir_id>`, keyed by the head hash. The cache is advisory: a missing, damaged or unreadable cache, or a failure writing it, only costs a replay.

Outcome for reads:

| situation | `get` / `list` |
| --- | --- |
| index verified and head proven | served; `latest_unknown:false` (`degraded` only reflects replica failures) |
| a member offline, another member proves the head | served; `degraded:true`, `latest_unknown:false` |
| head or index cannot be proven (every member offline with a cold cache, unlistable commits, an unreadable record, an unreadable non-member store) | served with `latest_unknown:true`, `degraded:true`, `index_verified`/`head_proven` false and warning `currency_unproven`; an absent path or directory is `replica_unavailable`, never `not_found` |
| directory `partial` / `unavailable` after a rebuild | served with `latest_unknown:true` |
| a store holds newer history, or a member holds a different record at the head | `conflict` |
| index disagrees with the history | `corrupt` |
| write in doubt (`pending`) | the previous generation is served with `latest_unknown:false`: the in-doubt write was never acknowledged |

**Meaning of `latest_unknown`.** It is a statement about *currency*, not integrity. The returned bytes are always hash-verified and were committed at the reported `generation`. With `latest_unknown:true` the core could not prove that no newer acknowledged version, or a later deletion, exists. Writes are refused in every case where reads are flagged. The HTTP service passes it on as `X-OKDisk-Latest-Unknown: 1` (and `degraded` as `X-OKDisk-Degraded: 1`) on file downloads, and as the JSON fields on listings (README, "Read uncertainty").

**Catalog read errors fail closed.** A failed SQLite read of the live catalog is never an empty answer. An unreadable `stores`, `dirs`, `members`, `pending` or idempotency row is reported as `io_error` (or `corrupt` / `locked`), never as "no stores", `not_found` or "new key". Opening the catalog maps read failures, including EIO while SQLite rolls back a hot journal, to `io_error` / `corrupt` / `locked` / `no_space`; `candidate_invalid` is reserved for a readable catalog with an unsupported schema version. Hot-journal recovery itself is described in `linux/testing/JOURNAL-FIX.md`.

## 4b. Folders, the bin and directory rename (catalog schema v2)

Code: `linux/core/tree.c` (commands) and `fold_*` in `linux/core/catalog.c` (index effect). Tests: `linux/tests/core/core_tree_test.go`.

**Every operation below is one commit record** (except `dir-forget`, which writes no record and is specified after the table), written with exactly the protocol of §4 (single writer, all R members online and fenced, write proof, prepare, decision, publication, `in_doubt` + roll-forward `repair`). A folder rename or delete of any size is therefore one generation: a crash before the decision changes nothing, after it the whole operation rolls forward. Nothing is ever written to a fallback store, and every refusal of `put` (offline member, `replica_stale`, `frozen`, `read_only`, `partial`, `in_doubt`, …) refuses these too.

The index effect of each record is a pure function of the directory's index rows and the record (`db_apply_record`), so the live index, the proof replay (§4a), rebuild and promote all derive the same rows. The proof digest covers the new rows (`folders`, `trash`, `trash_items`, and the directory's name and bin state); a lost or altered row is `corrupt` exactly like a lost file row.

**Tree model.** A *file* is a live entry. An *explicit folder* is a `folders` row. An *implied folder* is any proper prefix of a live file or explicit folder. A path is never made both a file and a folder: `put` refuses (`conflict`) a path where a folder exists or below a file (overwriting an existing file is unchanged). Removing or moving something out of a folder keeps that folder (its parent becomes explicit), so deleting the last file of a folder never makes the folder vanish.

| command | record | effect / refusals |
| --- | --- | --- |
| `folder-create DIR PATH` | `folder_create` | explicit folder. `exists` if a file or folder (explicit or implied) is there, `conflict` below a file |
| `folder-rename DIR PATH NEWPATH` | `folder_rename` | moves every live file and explicit folder below PATH (and PATH itself) to NEWPATH; old paths become tombstones. PATH must be a folder (`not_found`; a file is `invalid_argument`). NEWPATH must not exist as file or folder and must not lie below a file (`conflict`, never merged or overwritten); moving a folder into itself or onto its own parent chain is `invalid_argument` |
| `folder-delete DIR PATH` | `trash_subtree` | the live subtree and compatible previously binned descendants go into the bin as **one** item |
| `rmdir DIR PATH` | `rmdir_grouped` | same grouping, but only if the folder has no live children |
| `delete DIR PATH` | `trash` | the file goes into the bin (previously a permanent tombstone; v1 `delete` records keep that meaning) |
| `dir-rename DIR NAME` | `dir_rename` | new name; `exists` if a live directory has it; the same name is a no-op (`unchanged:true`) |
| `dir-delete DIR` | `dir_trash` | the directory goes into the bin: it disappears from `status.dirs` (listed in `status.trashed_dirs`), every user command on it is `not_found` (answered only from a proven index, like a read), its name is free for `mkdir` / `dir-rename`. Maintenance (`check`, `repair`, `rebalance`, `cleanup`, `rebuild`) treats it like any directory |
| `dir-forget DIR` | — (catalog only) | drops a **live** directory whose assigned stores are **all** missing from disk (`path_missing` / `marker_missing`) and records a receipt; refused whenever anything of the directory is or might be reachable. See "Forgetting a lost directory" below |
| `trash-list` | — | every bin item: `items[{id,dir,dir_name,path,kind: file/folder/dir,deleted_generation,deleted_at,files,size,latest_unknown}]`. Items inside a directory that is itself in the bin are listed with it once it is restored |
| `trash-browse ID [PATH]` | — | immediate children of a binned folder or managed directory, with paths relative to that item; a verified catalog head is required |
| `trash-restore ID [TARGET]` | `restore` / `dir_restore` | puts the item back at its original path (or TARGET); a directory gets its name back (or TARGET as name). **Never overwrites:** if anything exists at the target (a file, an explicit or implied folder, a file as a parent) or a live directory has the name, the result is `conflict` and nothing changes. An item of a directory in the bin is `refused` until the directory is restored |
| `trash-purge ID` | `trash_purge` / `dir_purge` | permanently removes one bin item without touching a live replacement at the same path. A whole directory purge also clears its separately binned items |
| `trash-empty` | `trash_empty` / `dir_purge` | proves the bin inventory and purges it, one commit per affected directory; reports the number of top-level items successfully purged, including on partial failure |
| `browse DIR [PATH]` | — | immediate children of PATH (root when omitted or empty): `entries[{name,path,kind: file/folder,size?,sha256?,generation?}]`, folders first, then files, each sorted bytewise; plus `generation`, `latest_unknown`, `index_verified`, `head_proven` exactly as `list` (§4a). A missing folder is `not_found` only when proven, else `replica_unavailable`; a file is `invalid_argument` |

Purge commits release references, not bytes. Cleanup can reclaim now-unreferenced objects without
removing shared content still in use. A whole-directory purge leaves a non-restorable history and
its historical replica assignment (`status.purged_dirs`) for rebuild and maintenance. After verifying
that history, `unregister` can remove the store registration without changing the historical assignment.
Removing the last registered member records the verified catalog digest in the same transaction,
so Empty Recycle Bin can skip that permanently deleted directory without relying on the proof cache.
When a store is missing from disk (`path_missing` or `marker_missing`), `trash-purge` and
`trash-empty` commit purges to any remaining online members (so cleanup can reclaim space there) or
clear the catalog bin entries and record a detached purge receipt when all assigned members are
missing; `unregister` on a missing store permanently deletes any Recycle Bin directories assigned to
it before removing the registration.

*Catalog-only purges when every assigned member is missing and later returns.* The history on the
missing stores still holds the purged bin item(s) or binned directory. The purging transaction
invalidates `STATE/proof/<dir_id>` and writes durable receipt(s) in `meta` atomically with clearing
the index rows:

- **Bin items of a live directory:** one receipt per item, `meta` row
  `detached_purge/<dir_id>/<trash_id>` (value: the delete generation from `trash_items.generation`).
  When a member returns, the index must equal the replayed history **minus exactly the items with a
  matching receipt** (id and delete generation, on a live directory); any other difference, or a
  missing, malformed, mismatched, or unmatched receipt, is `corrupt` as before. Reads publish
  nothing. The first write, `trash-purge`, `trash-empty` (whether or not other bin items remain),
  `rebalance`, or complete `repair` publishes the purge as an ordinary `trash_empty` or
  `trash_purge` commit before anything else extends the history, and the transaction that folds that
  commit removes the receipts. `dir-forget` drops the receipts with the directory.
- **Whole directory in the bin:** existing `meta` row `detached_purge/<dir_id>` (value: the
  post-purge `okdisk-proof-v3` digest of the directory's index rows). When a member returns, if the
  catalog marks the directory `purged` and the replayed store history still holds it in the bin, the
  receipt must match the catalog's post-purge digest exactly (a live directory in store history is
  never treated as purged, even with a receipt); any other difference, or a missing or mismatched
  receipt, is `corrupt`. Reads publish nothing. `trash-empty`, `rebalance`, `unregister` of an
  assigned store, or complete `repair` publishes an ordinary `dir_purge` commit for the binned
  directory id and removes the receipt in the folding transaction (removing the last registered
  member then records the usual zero-member `detached_purge/<dir_id>` receipt at the new head).

While any detached purge receipt exists for a directory, the advisory proof cache
(`STATE/proof/<dir_id>`) is neither trusted nor populated for that directory, so receipt loss or
tampering cannot be masked by a warm cache. Until the purge is published to the stores, cleanup
retains the payloads referenced by the store history (because a rebuild from the stores alone,
without the live catalog, lists those items or directory again); `promote` carries matching receipts
of the live catalog over so purged items and directories stay purged, and emits `purge_not_carried`
(leaving the entry in the bin) if a receipt does not match the candidate. A crash or commit failure
before the catalog-only purge commits rolls back cleanly; a crash while publishing after stores
return leaves either the receipt intact (before decision) or an `in_doubt` purge commit that
`repair` rolls forward.

*Compatibility and downgrade constraints.* No on-store record type, catalog schema version, CLI
command, or JSON API changes. **Before downgrading** to a core binary from before detached-purge
reconciliation, settle any pending catalog-only purges while their stores are online (via
`trash-empty`, `repair`, or a write on a live directory). An older binary does not reconcile
`detached_purge/<dir_id>/<trash_id>` receipts or `detached_purge/<dir_id>` against a returning store
whose history still holds the directory in the bin, so it will report such a directory as `corrupt`
until the purge is published; once published, the receipts are removed and older binaries work
normally with the resulting standard purge history.

Cleanup verifies the history on remaining registered members. After the final removal it keeps references
from any remaining copies and does not reclaim objects or quarantine on registered former replicas.
Keep the purge records on the original stores if you need to recover that history from disk. Upgrade all readers
and writers before using purge commands; older binaries do not understand these records.

**Forgetting a lost directory (`dir-forget DIR`).** `dir-delete` is a commit, so it needs every
member online, and `unregister` refuses a store that still holds a live directory. A live directory
whose stores are gone for good could therefore never leave the catalog. `dir-forget` closes that gap
for the one case where nothing of the directory can be reached. It is modelled on the
all-members-missing purge above and uses the same test for "missing".

*Precondition.* All of these must hold, otherwise the command refuses and writes nothing:

- the catalog is authoritative, and the directory is live (not in the bin), `ok`, not in doubt and
  not being rebalanced: the refusals of every other mutation (`read_only`, `in_doubt`, `frozen`,
  `conflict`, `replica_stale`). A directory in the bin is not forgotten: purge it with `trash-purge`,
  which has its own all-members-missing path;
- **every** assigned store fails the identity check (§2) with `path_missing` or `marker_missing`.
  One member that is online refuses (`refused`, with `store`): the directory is not lost, remove it
  with `dir-delete` and `trash-purge`. A member that is unavailable for any other reason
  (`marker_invalid`, `store_id_mismatch`, `catalog_mismatch`, `identity_changed`,
  `path_unreadable`, ...) refuses (`replica_unavailable`): that is a damaged or swapped disk, not a
  missing one. This holds for R=1 and for R>1;
- every **other** registered store is either missing from disk too (it cannot be asked; a
  `store_missing` warning names it) or is reachable and holds no `dirs/<dir_id>`. A reachable store
  that holds history of the directory, for example the retired copy left by a `rebalance`, refuses
  (`refused`, with `store`); one that is unavailable for another reason, or cannot be probed,
  refuses (`replica_unavailable`);
- the index is not known to disagree with the recorded proof of the history (`corrupt`).

The core cannot tell a disk that is unplugged for a while from one that is lost for good: both are
`path_missing` or `marker_missing`, exactly as for the catalog-only purge. Running `dir-forget` is
the operator's statement that the disk will not come back. The core limits what a wrong statement
can cost: no store is written, and a directory is never merged back by itself (below).

*Effect.* One SQLite transaction removes every row of the directory (`dirs`, `members`, `entries`,
`folders`, `idem`, `trash`, `trash_items`, `retired`, `transitions`, `rebuild_report`), discards
unapplied cleanup plans like `unregister` does, and inserts the receipt: `meta` row
`forgotten_dir/<dir_id>` with the value

```
{"format":"okdisk-forget-v1","dir_id","name","replicas","epoch","generation","head",
 "stores":[...the R assigned store ids...],"time","digest"}
```

where `generation` / `head` are the catalog head that was dropped and `digest` is the proof digest
(§4a) of the dropped index rows. A failure or a crash before the commit of that transaction leaves
the catalog exactly as it was; after it the directory is forgotten completely. No store is touched,
present or absent, and nothing is written to a bare mountpoint. The directory's name is free again.

*Afterwards.*

- `status` no longer lists the directory under `dirs`, `trashed_dirs` or `purged_dirs`; it is
  listed under `forgotten_dirs`. Every command on its id, including a repeated `dir-forget`, is
  `not_found`, answered from the receipt.
- `unregister` of the lost store works once it holds no other live directory (rebalance or forget
  those first; directories in the bin are purged by `unregister` itself, as before).
- The hint `catalog/<dir_id>.json` that `mkdir` broadcast to the other stores stays where it is.
  With the receipt, `check`, `trash-empty` and cleanup treat that hint as expected. Without the
  receipt it is, as before, a directory the catalog has lost.
- **History is never covered by a receipt.** If a registered store holds `dirs/<dir_id>` again (the
  lost disk came back, or a store that was missing at the time returns with a retired copy), `check`
  reports it under `unknown_dirs` with `"forgotten":true` and is not healthy, `trash-empty` refuses
  (`conflict`), and cleanup keeps every object those records reference, as for any unknown
  directory. No command adopts the directory. The way out is to `unregister` that store (its bytes
  stay) or to remove the leftover directory from it by hand.
- **`rebuild` and `promote`.** `rebuild` never reads the catalog, so its candidate can list the
  directory again: from a hint alone (`unavailable`, no history), or with its history when the
  returned disk was supplied. `promote` reads the receipts of the live catalog: a hint-only entry
  is left out of the installed catalog, a candidate that holds history of a forgotten directory is
  refused (`refused`), and the receipts are carried into the installed catalog unchanged. A
  forgotten directory therefore stays forgotten for as long as its receipt exists. The receipt
  lives in `okdisk.db`: a rebuild promoted into a state directory without it lists the hinted
  directory as `unavailable` again (§9), and that is also the only way to bring a directory back
  on purpose after its disk returned.
- A receipt that cannot be read, does not parse, or names another directory is `io_error` or
  `corrupt` for every command that needs it; it is never read as "not forgotten".

Grouped deletes match only strict descendants in the same managed directory. The live snapshot wins,
then previously deleted items are considered newest-first. Shared folder paths can merge; a file
collision (including a file replacing a folder or blocking a descendant) leaves the conflicting item
under its own bin ID. Legacy `trash_folder` and `rmdir` records replay exactly as before, without
grouping. Readers must support the new record names before opening stores with grouped deletions.
Managed-directory previews show the live snapshot only; items binned separately within the directory
become visible again in the bin when the managed directory is restored.

**Native mount mutations.** Offset PUT-style patching and resize stage from verified base bytes
under the same exclusive state lock and member fences as publication, and commit normal `put`
records. The capped scratch file is private and unlinked before streaming; zero runs can remain
holes on filesystems that preserve them. Hashing and verification still cover all logical bytes.
`move` folds the tree change (including replacement) without copying payloads. `rmdir` validates
live emptiness during both write and replay, then bins the folder with compatible deleted descendants.
Keyed conditional creates use `put_excl` records. Their folded rows in the existing `idem` table
keep historical verifiers plus a marker for the live creation at a path. Reserved prefixes cannot
collide with ordinary keys; these rows are covered by the existing proof and reconstructed by
rebuild. Content writes do not change the marker; path removal/replacement removes the live
marker while retaining the historical key so a stale retry cannot create the file again.
The schema version is unchanged, but a server/core that predates these record types cannot replay
a history containing them. Upgrade the service and core together before enabling writable mounts.

**Bin ids.** A bin item's id is the `txid` of the commit that put it there (32 hex). It is unique, recorded in the chain, and therefore identical after a rebuild.

**The bin keeps payload.** Files in the bin are *retained*: the set of objects a directory must keep is its live files plus the files in its bin (`OKD_Q_RETAINED`). `cleanup` never plans them, `repair` restores them, `rebalance` stages them on NEW before cutover, `rebuild` counts a bin file without a verified copy like a live one (`needs_repair`), and `check` hashes them (`problem` paths `bin:<id>:<path>`). Purging a bin item stops retaining its payload unless the same content is still referenced.

**Access.** The core has no ACL: `trash-list` / `trash-restore` are ordinary commands. Restricting the bin to administrators is the HTTP service's job.

**Schema v2 and the one-time upgrade.** v2 adds the `folders`, `trash` and `trash_items` tables and the `trash_id`, `trashed_gen`, `trashed_at` columns of `dirs`, and drops the `UNIQUE` constraint on directory names (names are unique among live directories, checked by `mkdir`, `dir-rename` and `trash-restore`; a directory in the bin keeps its name). See §4c for the current migration and rebuild version.

**Proof cache after tree operations.** `put` advances the cached digest in O(1) as before. A tree operation copies the directory's proven index rows into a private in-memory index before the decision (while the write proof holds), folds the record into it and caches that digest, so the next read needs no replay; it never reads the index back after the commit.

## 4c. Optional replicated attributes (catalog schema v3)

The upgrade from schema v1 or v2 is one SQLite transaction under the exclusive
state lock. It adds an empty-default `attrs` column to entries, folders and bin
rows. The first successful opener reports `catalog_upgraded`, including read-only
commands (which reopen read-only after migration). A failed upgrade rolls back.
The proof cache version is `okdisk-proof-v3`; prior cache lines are misses.
Rebuild produces v3 candidates; rebuild an older candidate before promotion.

Only records carrying attributes use `okdisk-commit-v2`. They contain a canonical
`attrs` tuple `mode:atime:mtime:ctime` in the hash-linked record (and prepare).
Mode and atime may be `-1` (absent). Times are decimal packed nanoseconds with
uint32 seconds; request-only server-time sentinels never enter the log. Metadata-only
`file_attrs` and `folder_attrs` do not reference a new content object. A changed
size and explicit timestamps are published in one `put` record. The index and its
proof include attrs after move, bin/restore, and rebuild; no object path, store
marker or public C ABI changes. On a managed folder, child namespace changes
advance the folder mtime in the same fold. Existing records and objects remain
readable, with no rewrite or inventing metadata for legacy entries.

Do not downgrade a v3 catalog. An older engine refuses the catalog schema, and
will not interpret v2 commit records as compatible v1 commits. Use a matching
engine to rebuild metadata-bearing histories; an old prefix is not a valid
promotion while a supplied store contains a newer slot.

## 5. Maintenance

- **`check`** is read-only. It opens the DB read-only, takes a shared lock and opens stores read-only. For every member it verifies:
  - the full hash-linked chain;
  - the head fence;
  - every live object (by hashing it).

  It also reports retired stores that are not yet fenced (and fenced retirees that lost their fence), directories on stores that the catalog does not know (the broadcast hint of a directory dropped with `dir-forget` is expected and not reported; its history on a store is, with `"forgotten":true`), `database_integrity` (`PRAGMA integrity_check`), `orphan_rows`, and per directory `index_consistent` / `index_problems` / `catalog_behind`. Live and bin objects are verified from the *replayed* history, and read errors count as `unreadable_objects`. It returns `healthy`, exits 0, and changes no bytes; a test verifies this.
- **`repair DIR`** rolls forward only.
  1. It resolves an in-doubt publication.
  2. It copies missing commit records from a member whose chain verifies against the authoritative head. Every slot is classified before anything changes (`linux/testing/MEDIA-FIX.md`, F3): a divergent record (a real fork) refuses the store (`conflict`) and nothing moves; proven damage (unparseable, or the same transaction with different bytes) is moved to `quarantine/` and replaced; a record that cannot be *read* (EIO) is left in place and reported as `io_error`.
  3. It restores missing or proven-corrupt objects (live files and files in the bin) from a verified copy, writing and re-verifying the replacement before the damaged copy is moved to `quarantine/`. A copy that cannot be read is left in place (`unreadable_objects`); with no verified source nothing changes (`unrecoverable_objects`). A read error is never treated as corruption (F2).
  4. It fences retired stores that are reachable again: they receive history up to their retirement plus `retired.json`. A store recorded as fenced that has lost its fence (for example, restored from an old snapshot) is re-fenced (F4).

  It never changes the assignment. It refuses directories in `partial`, `unavailable` or `conflict` state, and refuses (`conflict` / `corrupt`) when the catalog is behind the stores or disagrees with the verified history; the fix for that is rebuild and promote.
- **`rebalance DIR OLD NEW`** is an explicit, restartable handoff that replaces one store.
  1. **Preconditions.** The catalog is authoritative, the directory is `ok` with no in-doubt write, and **every survivor** (the assigned stores other than OLD) is online and holds exactly the head. Otherwise the result is `unprovable`.
     - OLD may be missing: the survivors' fence proves that no newer generation can exist, because every write needs all R stores.
     - With R=1 there are no survivors, so OLD itself must be online, hold the head, and accept the freeze. If OLD is missing, the result is `unprovable`.
  2. **Freeze.** Record the transition in the DB (dir state `frozen`), then durably write `freeze.json` on all survivors, and on OLD if it is reachable.
  3. **Stage.** Copy the verified history and every retained object (live files and the bin) to NEW, then verify them. Staged copies do not count toward R.
  4. **Cutover decision.** Write a `pending` row with the `assign` record (generation +1, epoch +1, NEW in OLD's slot) and set phase `cutover`. From here on the handoff only rolls forward.
  5. **Publish.** Write the record to OLD first if it is reachable (best effort), then the survivors, then NEW.
  6. **Fence OLD.** If OLD is reachable, write the `assign` record plus `retired.json` to it. Otherwise it stays `fenced=0`, and `check` and `repair` handle it when it returns.
  7. **Finish.** Remove the freezes and set phase `done`.

  Re-running the same command resumes from the recorded phase. Before cutover, a rebalance with a different NEW aborts the unfinished transition. After cutover, only the same transition can continue.
- **`cleanup-plan`** is a dry run that writes nothing to the stores. It locks every store first. It refuses if:
  - the catalog is not authoritative;
  - any directory is not `ok`, or is in doubt or rebalancing;
  - any registered store is unavailable (a partial view);
  - any store holds a generation newer than this catalog's head (`conflict`), so an older or cloned catalog can never trash objects a newer catalog committed;
  - a member's head fence fails, or a member lacks the directory;
  - a store carries a freeze that no finished transition accounts for;
  - a history or prepare record that must be scanned is unreadable.

  Objects named by a prepare record that this catalog has not seen decided (`base_generation >= head`) are always kept. For a directory this catalog does not know, every prepare counts as undecided (that includes history of a directory dropped with `dir-forget` that is found on a store again; only its broadcast hint is ignored). Another copy of the catalog may hold that decision in doubt, and `repair` must still find the payload. Cleanup is refused whenever the reference scan is incomplete:
  - a directory enumeration (open or `readdir`) fails;
  - a SQL scan does not finish;
  - a prepare record is unreadable;
  - a directory that is not releasable has a gap or an unreadable record anywhere in its history `1..max`.

  Candidate items are:
  - objects that no live entry and no bin entry of an assigned directory references. A directory is released on a store only if the store is a member, or was retired with a durable `retired.json`. Any other directory found there (unknown, unfenced retiree, staged leftovers) keeps every object its records reference;
  - `tmp/` leftovers;
  - prepare records of decided transactions;
  - leftover freezes;
  - trash of earlier plans (purge).

  Commit records and tombstones are **never** candidates. The plan stores a fingerprint of all heads and stores, and expires after 24 h.

  Since the catalog proof, plan and apply also require `PRAGMA integrity_check` = `ok`, no orphan rows, every member holding the complete hash-verified chain, and the replay equal to the index. The keep-set is built from the verified replay, not the SQL join alone; unknown directories are reconciled across all stores; and a retiree's copy is released only while every current holder of that hash has a verified copy. Details: `linux/testing/CATALOG-FIX.md`, "Cleanup (F5)".
- **`cleanup-apply PLAN_ID`** revalidates before acting. It requires the gates, the fingerprint (otherwise `plan_stale`) and each item's current deletability and inode/size; items that changed are `skipped`. It recomputes the deletable set on every store before the first move. It then **moves** items into `trash/<plan_id>/`. Trash is purged only by a later plan and apply, and only if it contains nothing but names cleanup puts there and no object some store must keep.

## 6. DB-less rebuild and promotion

**`rebuild CANDIDATE_DB STOREPATH...`** uses only the stores given on the command line and opens them read-only. It never touches STATE.

It refuses:
- duplicate store ids (clones);
- nested paths;
- mixed catalogs;
- paths without a marker;
- an existing candidate path;
- a candidate path inside a store or STATE.

For each directory it reads every store's chain, keeping the verified prefix (contiguous, hash-linked, same catalog). The longest chain is the head. Every other chain must be a prefix of it, otherwise the directory is `conflict`. The head's assignment then decides the state:

| state | meaning | writes |
| --- | --- | --- |
| `ok` | all assigned stores supplied, consistent, all live objects verified | allowed after promotion |
| `needs_repair` | all assigned stores supplied; some lag, are damaged or lack verified objects | blocked until `repair` |
| `partial` | some assigned store not supplied: **verified at generation G; latest unknown** | blocked (sticky) |
| `unavailable` | known only from a hint; no supplied store holds it | blocked (sticky) |
| `conflict` | diverging histories | blocked (sticky) |

Fence files are evidence too. The directory is reported `partial` (latest unknown) when:
- a `freeze.json` at the head generation names a NEW store that was not supplied; or
- a `retired.json` names a generation beyond the head; or
- either fence file is unreadable (an I/O error or a malformed record).

Without this, a single old replica that missed a cutover would claim to be current.

Scan order does not affect the result; a test checks this.

Directory names are taken from the folded history (a `dir_rename` / `dir_restore` changes them) and are no longer de-duplicated with a `~id` suffix: the name is part of the proof. Two live directories can only share a name after a rebuild of diverged catalogs; `status` then lists both. Folders, bin items and a directory's bin state come back from the chain like files. Bin files without a verified copy among the supplied stores make the directory `needs_repair`, like live files.

Reads from a `partial` directory work and return `latest_unknown: true`. The state is **sticky**: a missing store that reappears does not clear it. Only promoting a new rebuild that includes every assigned store clears it.

**`promote CANDIDATE_DB`** first copies the candidate once into `STATE/okdisk.db.promote`. Every check below runs on that private snapshot, and the snapshot is exactly what gets installed:

- `PRAGMA integrity_check`, schema version and kind `candidate`;
- that every recorded store path still carries the same marker identity and root inode;
- against the live DB, if one exists:
  - it must have no in-doubt decision and no unfinished rebalance (`refused`: resolve those instead);
  - it must have the same catalog, or be empty;
  - no directory may be missing from the candidate, be behind, or diverge at the same generation (`regression_refused`);
  - where the candidate is ahead, a recorded store must prove that the live head is an ancestor of the candidate's head;
  - no hot journal may be present;
  - a directory the live catalog dropped with `dir-forget` (§4b) is not brought back: the candidate may list it from a hint only (that entry is left out of the installed copy), but not with history (`refused`). The forget receipts are copied into the installed copy.

To install, it:

1. backs up the live DB to `STATE/backups/okdisk-<time>-<rand>.db`, fsyncing the file and directory and aborting on failure;
2. marks the snapshot `authoritative`;
3. **validates the snapshot**:
   - it runs an integrity check;
   - it checks the current store heads, applying the same fence rules as rebuild:
     - no recorded store may hold a generation beyond the head;
     - members of an `ok` directory must still hold exactly the head;
     - no fence may be unreadable;
     - no freeze may point at or beyond the head toward a store the candidate does not record;
     - no retirement may point beyond the head;
   - it re-derives every directory (entries including tombstones, members, head, epoch, idempotency rows) from a verified on-store chain and compares the result;
4. fsyncs the copy and renames it over `okdisk.db`;
5. fsyncs STATE. If this last sync fails, the result is `in_doubt` and the backup is kept.

## 7. CLI contract

```
okdiskctl --state STATE COMMAND [ARGS...]
```

Only `--state` (and `--version`) may appear before COMMAND. Everything after COMMAND is positional and literal; a file can be named `--state`. stdout carries exactly one JSON line:

```
{"ok":true, ...fields..., "warnings":[{"code","message"}...]}
{"ok":false,"error":"<code>","message":"...", ...context fields..., "warnings":[...]}
```

| command | result fields (success) |
| --- | --- |
| `status` | `initialized`, `catalog_id`, `kind`, `stores[{id,path,online,reason?,shares_filesystem}]`, `dirs[{id,name,replicas,generation,epoch,state,latest_unknown,writable,catalog_behind,newer_generation_seen?,stores,stores_online,pending_txid?}]` (directories in the bin excluded), `trashed_dirs[{id,name,trash_id,deleted_generation,deleted_at,replicas}]`, `purged_dirs[{id,name,state,stores}]`, and, only once a directory has been forgotten, `forgotten_dirs[{id,name,replicas,generation,stores,forgotten_at}]` |
| `register STOREPATH` | `id`, `path`, `adopted` |
| `unregister STORE_ID` | `id`; removes a store without live or restorable assignments from the catalog, not from disk. A lost store that still holds a live directory needs `dir-forget` (or `rebalance`, where a survivor exists) first |
| `mkdir NAME R [STORE_ID...]` | `id`, `name`, `replicas`, `generation`, `stores` |
| `put DIR PATH INPUTFILE [KEY]` | `id`, `path`, `generation`, `txid`, `size`, `sha256`, `replayed` |
| `get DIR PATH OUTPUTFILE` | `size`, `sha256`, `generation`, `verified_at_generation`, `degraded`, `failed_replicas[{store,reason}]`, `latest_unknown`, `index_verified`, `head_proven`, `source_store`; warning `currency_unproven` when not proven (§4a) |
| `delete DIR PATH` | `id`, `path`, `generation`, `txid`, `trash_id` (the file goes into the bin, §4b) |
| `browse DIR [PATH]` | `id`, `name`, `path`, `generation`, `latest_unknown`, `index_verified`, `head_proven`, `entries[{name,path,kind,size?,sha256?,generation?}]` |
| `folder-create DIR PATH` | `id`, `path`, `generation`, `txid` |
| `folder-rename DIR PATH NEWPATH` | `id`, `path`, `new_path`, `generation`, `txid` |
| `folder-delete DIR PATH` | `id`, `path`, `generation`, `txid`, `trash_id` |
| `dir-rename DIR NAME` | `id`, `name`, `old_name`, `generation`, `txid` (or `unchanged:true`) |
| `dir-delete DIR` | `id`, `name`, `generation`, `txid`, `trash_id` |
| `dir-forget DIR` | `id`, `name`, `replicas`, `generation` (the head that was dropped), `stores`; warning `store_missing`. Catalog only, see §4b |
| `trash-list` | `items[{id,dir,dir_name,path,kind,deleted_generation,deleted_at,files,size,latest_unknown}]` |
| `trash-restore ID [TARGET]` | `id`, `trash_id`, `kind`, `generation`, `txid`; files/folders `path`, `original_path`; directories `name` |
| `list DIR` | `files[{path,size,sha256,generation}]`, `generation`, `latest_unknown`, `index_verified`, `head_proven` (§4a) |
| `preflight DIR` | read-only write-readiness check (same errors as `put`) |
| `capacity DIR STAGING_DIR RESERVE BUDGET WRITE_SCRATCH` | Read-only logical replica/transfer snapshot; the final three arguments are byte counts. See the [HTTP capacity semantics](service/API.md#directory-capacity). |
| `check` | `healthy`, `database_integrity`, `orphan_rows`, per-store and per-member details (`index_consistent`, `index_problems`, `catalog_behind`, `unreadable_objects`), `unknown_dirs[{store,dir_id,source?,forgotten?}]` |
| `repair DIR` | `complete`, `resolved_in_doubt`, `records_copied`, `objects_copied`, `retired_fenced`, `members[{…,unreadable_objects,unrecoverable_objects,error_code?,error?}]` |
| `rebalance DIR OLD NEW` | `transition`, `generation`, `epoch`, `stores`, `old_store_fenced` |
| `cleanup-plan` | `plan_id`, `items[{store,kind,path,size,ino}]`, `notes`, `dry_run` |
| `cleanup-apply PLAN_ID` | `moved_to_trash`, `purged`, `skipped` (count), `skipped_items[]` |
| `rebuild CANDIDATE STORE...` | `candidate`, `catalog_id`, `complete`, `dirs[{id,name,state,generation,head,latest_unknown,missing_stores,detail}]`, `stores` (`--state` optional) |
| `promote CANDIDATE` | `backup`, `database`, `catalog_id` |

How specific commands handle their files:

- `get` writes `OUTPUTFILE.okdisk-<rand>.tmp` next to OUTPUTFILE and renames it into place only after the SHA-256 and size match. It tries assigned stores in order, so corrupt or missing copies fall back to the next store. If no verified copy exists, the result is `replica_unavailable` and no file is produced.
- `put` copies INPUTFILE and never links or renames it.
- `mkdir NAME R` chooses the R stores itself: distinct filesystems first, then least loaded, then registration order. `mkdir NAME R STORE_ID...` names them instead (explicit placement): exactly R ids, used in the order given, with no automatic choice and no fallback to another store.
  - A wrong number of ids, a malformed id or a repeated id is `invalid_argument` (more than 16 ids is `usage`).
  - An id that is not a registered store is `not_found`; a registered store that is not online is `replica_unavailable`.
  - A refused `mkdir` writes nothing. The warnings (`no_redundancy`, `stores_share_filesystem`) are the same in both forms.
  - Both forms write the same `create` record (§3), so the proof, `repair`, `rebalance`, `cleanup` and `rebuild` do not distinguish them.
- OUTPUTFILE and INPUTFILE may not lie inside a store (`unsafe_path`); OUTPUTFILE may not lie inside STATE either.

Ids are 32 lowercase hex characters. Paths are at most 1024 bytes with segments of at most 255 bytes.

**Error codes and exit status**

| exit | codes |
| --- | --- |
| 2 | `usage`, `unknown_command`, `invalid_argument`, `invalid_path`, `unsafe_path` |
| 3 | `not_found`, `not_initialized` |
| 4 | `replica_unavailable`, `replica_stale`, `insufficient_stores`, `locked`, `no_space` |
| 5 | `in_doubt` |
| 6 | `conflict`, `exists`, `read_only`, `frozen`, `idempotency_conflict`, `unprovable`, `regression_refused`, `plan_stale`, `plan_invalid`, `candidate_invalid`, `refused` |
| 1 | `io_error`, `corrupt`, `internal` |

Store failures before a write decision add `cause` (`no_space` / `io_error`); `in_doubt` carries `txid`, `generation` and, when known, `cause`. Warnings that may appear on any command include `catalog_recovered` (a hot journal left by a killed process was rolled back) and, on reads, `currency_unproven`.

Test hooks, which are inert unless set:

| variable | effect |
| --- | --- |
| `OKDISK_CRASH=point[:n]` | `_exit(86)` at the named point |
| `OKDISK_FAIL=point[:n]` | injected I/O failure |
| `OKDISK_FAIL_STORE=<id>` | injected write failure on that store |
| `OKDISK_TEST_HOLD_LOCK_MS` | hold the state lock for that long |
| `OKDISK_LOCK_TIMEOUT_MS` | lock wait timeout (default 30 s) |

Running as root is refused unless `OKDISK_ALLOW_ROOT=1`. The CLI sets `umask 077`.

## 8. Tests

`linux/tests/core_unit.c` covers:

- SHA-256 vectors, including chunked input;
- JSON bounds, duplicate keys and escapes;
- path and id validation;
- commit record round-trips and rejections.

`linux/tests/core/core_tree_test.go` (also part of `core-test`) covers §4b against the real CLI: browse of implied and empty folders, file/folder collision refusals, folder rename in one generation, delete/folder-delete into the bin and restore (also to another path), restore never overwriting a file, a folder or a used directory name, directory rename/trash/restore and `not_found` while in the bin, an offline member refusing every tree mutation with all other stores and the catalog byte-identical, `read_only` after a partial rebuild, crash points before the decision (nothing visible) and after it (`in_doubt`, roll-forward repair), the proof catching altered folder/bin/name rows, a complete store-only rebuild + promote after deleting STATE (bin, folders, names and a trashed directory come back; cleanup on the rebuilt catalog keeps every bin payload; everything restores), a damaged bin payload making rebuild `needs_repair` and repair restoring it, rebalance staging bin payloads on NEW (restores then read from NEW alone), and the v1 -> v2 upgrade (read-only and writer paths, and an injected upgrade failure leaving the v1 file byte-identical). `linux/tests/crashmatrix/durability_crash_test.go` (`make crash-matrix`) additionally SIGKILLs `folder-rename` and `folder-delete` at every durability boundary (`sigkill_folder_rename`, `sigkill_folder_delete`): the directory always shows the complete old or the complete new tree, a decided operation rolls forward, a retry after an applied one is `not_found`, and the bin item restores the folder exactly. Results: `linux/testing/TREE-BIN.md`.

`linux/tests/core/core_cli_test.go` drives the real CLI against temporary stores:

- **CLI contract:** JSON on every error, binary round-trip, literal arguments, idempotency.
- **Placement:** exact R, refusal of R larger than the available stores, same-filesystem warning; explicit placement (`mkdir NAME R STORE_ID...`) is honoured in the order given, a wrong count and duplicate, unknown or offline ids are refused with stores and catalog byte-identical, the automatic choice is unchanged without ids, and a store-only rebuild reproduces the pinned assignment.
- **Store identity:**
  - marker, clone, nesting, root, symlink and identity-change protections;
  - pre-populated skeleton directories, an empty `tmp/` and a stray lock file are refused, and the store is left byte-identical;
  - `lost+found` is accepted;
  - an interrupted registration is adopted.
- **No fallback writes:** unassigned and surviving stores are compared byte-for-byte after refused writes.
- **Unmounted disks:** an empty mountpoint is never written.
- **Failure injection:** injected store failures leave nothing visible.
- **Concurrency:** competing writers get `locked`; a cloned state directory is stopped by the fences.
- **Reads, check and repair:**
  - verified degraded reads; when every copy is corrupt the read is refused;
  - read-only `check`, compared byte-for-byte;
  - repair of history and objects;
  - a store rolled back to a snapshot cannot resurrect a tombstone.
- **Crash points:**
  - before the decision (`after_objects`, `after_prepare`): nothing becomes visible;
  - after it (`after_pending`, the 1st and 2nd `after_commit_store`, `before_finalize`, and a DB commit failure): `in_doubt`, then roll-forward repair, then a same-key retry without a second generation;
  - an in-doubt write with a member missing stays in doubt.
- **Rebalance:**
  - with OLD present;
  - with OLD missing, then a deletion, then OLD reconnects: no resurrection, and repair fences it;
  - refusals: survivor missing, R=1 with its replica missing;
  - R=1 with OLD present, crashed before and after publication: rebuilding from OLD alone is `partial`;
  - interruption at every phase, then resume;
  - redirecting a transition before cutover.
- **Rebuild:**
  - every subset of 4 stores in two scan orders, with R=2 and R=3 directories;
  - full rebuild equals the live index;
  - partial promotion is sticky and read-only;
  - clone and divergence detection;
  - unreadable freeze and retirement fences give `partial`;
  - rebuild is read-only.
- **Promotion:**
  - the backup is restorable;
  - regression and non-ancestor refusal;
  - tampered or resurrected entries and tampered idempotency rows in the candidate are refused;
  - a candidate whose stores have moved on since the rebuild is refused;
  - refusal while the live DB has an in-doubt decision;
  - foreign-catalog and moved-store refusal;
  - crash before rename.
- **Cleanup:**
  - dry run is byte-for-byte unchanged;
  - trash, then purge;
  - history is retained;
  - store identity files are never planned;
  - an older or cloned catalog cannot trash newer objects, or the payload of another copy's in-doubt write;
  - an injected partial reference scan, or a history gap in an unknown directory, refuses cleanup and leaves the payloads in place;
  - each item is revalidated at apply time;
  - stale plans and gates (offline store, in-doubt) are refused.
- **Forget (`dir-forget`):**
  - a live R=1 directory whose store is gone is dropped with a receipt, every row of it leaves the catalog, no store (present or absent) changes, the name is free again, and `unregister` of the lost store then works with `check` healthy;
  - R=2: refused while either member is online, forgotten once one is `path_missing` and the other a bare mountpoint (`marker_missing`), which is never written;
  - refused, with the catalog and every store byte-identical: a member online (R=1 and R=2), a member with an invalid or foreign marker, a replaced root or an unreadable path, another store holding a retired copy or being unverifiable, a directory in the bin, in doubt or frozen, and bad arguments;
  - a replay is `not_found` and changes nothing; an injected commit failure and a crash before the commit change nothing, a crash after it leaves the directory forgotten completely;
  - a rebuild of the remaining stores lists the hinted directory, but promoting it (twice) keeps the directory out and carries the receipt; without the receipt (fresh state directory) it is `unavailable` again;
  - a returning lost disk is reported by `check` as an unknown directory (`forgotten:true`), is not modified, is not adopted by any command, keeps its payload through cleanup, and a candidate rebuilt with it is refused by `promote`;
  - a damaged receipt is `corrupt` for every command that needs it; a deleted one makes the hints unexplained again (reported, cleanup refused).

Durability suites outside `core-test` (all strict; run from the repository root; see the `Makefile` header and README "Tests and durability gates"):

| suite | target | document |
| --- | --- | --- |
| `durability_fault_test.py` | `make fault-matrix` | `linux/testing/FAULTS.md` |
| `media_fault_test.py` | `make media-fault` | `linux/testing/MEDIA-FIX.md` |
| `catalog_proof_test.py` | `make catalog-proof` | `linux/testing/CATALOG-FIX.md` |
| `interaction_test.py` | `make interaction` | `linux/testing/INTEGRATION.md` |
| `journal_recovery_test.py`, `daemon_lifetime_test.py` | `make journal-recovery`, `make daemon-lifetime` | `linux/testing/JOURNAL-FIX.md` |
| `durability_crash_test.py` | `make crash-matrix` | `linux/testing/CRASH.md` |
| all of the above plus `make test` | `make durability-gate` | `linux/testing/INTEGRATION.md` |

`dir-forget` is covered in the same suites as the other maintenance commands: STATE DB EIO/ENOSPC sweeps of the command, of its replay, and of `check` and `promote` after it (`linux/tests/maintdbfault`, `TestForget_*`); the marker variants that must refuse it (`linux/tests/faultmatrix`, `TestMarkerDirForgetOnlyWhenTheStoreIsMissingFromDisk`); and a SIGKILL at every durability boundary plus its two named crash points, `forget_before_commit` and `forget_after_commit` (`linux/tests/crashmatrix`, `sigkill_dir_forget`, `named_dir_forget`).

## 9. Known limitations (honest list)

- **All durability evidence comes from injected faults on one host.** EIO, ENOSPC and EDQUOT come from an `LD_PRELOAD` shim; crashes are `SIGKILL`s at syscall boundaries; bitrot and rollbacks are edited files. No real failing device, enclosure, controller or network filesystem has been tested. The results show what the code does with the errors it receives, not what real hardware will report.
- **Currency is proven from reachable stores only.** A catalog *and* every member rolled back together to the same older state cannot be told apart from a current one. With every member offline, reads are served from the index and flagged `latest_unknown`.

- **Crash testing kills the process; it does not simulate power loss.** The tests do not drop un-fsynced page-cache data. The design relies on `fsync` of files and parent directories and on SQLite `synchronous=FULL`. That reliance is only as good as the filesystem and device. Network and FUSE filesystems, exFAT and FAT, and devices with volatile write caches that ignore flushes are **not supported**, and the core does not yet detect or refuse them.
- **flock is local.** Single-writer safety across hosts, for example a STATE or a store on NFS, is not provided. On-store commit-slot fences still stop a second catalog copy from overwriting history: it gets `conflict`. They cannot make two concurrent writers on different hosts safe.
- **Same-disk stores are allowed** (with a warning) and give no real redundancy.
- **A store restored in place from an old snapshot** has the same root inode, so the identity check cannot catch it. It is caught by the head fence (`replica_stale`) and fixed by `repair`. A snapshot that includes newer generations than the catalog yields `conflict`.
- **Partial is permanent without the missing store.** If the DB is lost *and* an assigned store is permanently gone, a rebuild can only prove "verified at generation G; latest unknown". Such directories stay read-only. There is deliberately no override that would let you assert the latest state; copy the data out, for example into a new directory.
- **One store per rebalance.** Changing R is not supported. With R=1 the old store must be online. A transition blocks writes to that directory until it completes, and must be resumed with the same arguments after cutover.
- **History grows forever.** Commit records and tombstones are retained. Rebuild and `check` read the whole chain and hash every live object, so they are O(history + data). The index holds one row per path ever written, tombstones included.
- **`delete` has no idempotency key.** After a successful delete, a retry returns `not_found`. The same holds for the tree commands of §4b (a retried `folder-create` is `exists`, a retried rename `not_found`, a retried restore `not_found`).
- **The bin is not purged automatically.** Restorable files count against store space. After manual purge, cleanup can reclaim unreferenced payloads; permanent deletion is not secure erasure, and commit history remains. Empty fails closed if the store inventory cannot be verified.
- **Tree operations cost O(rows of the directory)** in the catalog (validation queries, and the private copy that keeps the proof cache warm); a folder rename or delete also writes one tombstone per moved file. History still grows with every operation.
- **`trash-list` / `trash-restore ID` look items up in the index.** A restore is fully proven (write protocol); an unknown id is `not_found` from the index alone. Items inside a directory in the bin are not listed until the directory is restored.
- **Directory names are unique among live directories only by command checks** (no index constraint since v2). After a rebuild of diverged catalogs two live directories may share a name.
- **The v1 -> v2 upgrade needs a writable `okdisk.db`**, also for read-only commands; until it succeeds, every command reports why.
- **The whole catalog has one writer lock.** All mutations are serialized. Reads (`get`, `list`, `status`, `check`) share the lock, so a long write delays them up to the lock timeout.
- **Catalog hints are best effort.** If no supplied store holds a hint, a directory whose stores are all missing does not appear in a rebuild at all.
- **`dir-forget` cannot tell an unplugged disk from a lost one.** Both are `path_missing` / `marker_missing`; the command acts on the operator's decision. It writes to no store, and a directory that reappears is reported as unknown and never adopted, but the catalog's index of the directory (the file list) is gone once it succeeds: export what you need from `list` / `browse` first. Bringing a forgotten directory back on purpose needs a rebuild promoted into a state directory without the receipt.
- **`dir-forget` refuses what it cannot be sure of.** A directory with an in-doubt write (for example a disk that died during the write) or an unfinished rebalance stays blocked, as it is for every other command, and so does its store in `unregister`. A reachable store that still holds a retired copy of the directory (the OLD store of an earlier `rebalance`) also refuses it; unregister that store or remove its `dirs/<dir_id>` by hand first.
- **Forget receipts live in `okdisk.db`.** They survive `promote`, but not the loss of the state directory: a rebuild from the stores alone then lists the directory from its hint as `unavailable` (read-only, no data), like any directory whose stores are all missing.
- **The promotion regression check needs the live DB.** If the live DB is unreadable, promotion proceeds with a warning; it is backed up first.
- **Retired-store data needs repair, then cleanup.** A retired store keeps its objects until it is fenced (`repair` once it is reachable). After that, cleanup may trash objects nothing else references; its records stay as history.

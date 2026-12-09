# OKDisk v2: folders, the admin bin and directory rename / trash / restore (branch 017)

Design and contract: `linux/FORMAT.md` §4b (plus the record fields in §3 and the CLI table in §7).
Code: `linux/core/tree.c` (commands), `fold_*` in `linux/core/catalog.c` (index effect, schema v2 and
the v1 -> v2 upgrade), `linux/core/proof.c` (digest sets, snapshot-derived cache), `OKD_Q_RETAINED`
users in `maint.c` / `rebuild.c`. Base: `de75ce1`.

## 1. What was built

| requirement | how |
| --- | --- |
| nested folder create / rename / delete, incl. empty and implied folders | `folder-create`, `folder-rename`, `folder-delete`, `browse`; explicit folders are index rows folded from `folder_create` records, implied folders are derived from paths; removing the last item keeps its folder |
| top-level directory rename / trash / restore | `dir-rename`, `dir-delete`, `trash-restore ID [NAME]`; records `dir_rename`, `dir_trash`, `dir_restore` in the directory's own chain |
| file delete into an admin-only recoverable bin | `delete` now writes a `trash` record (payload kept); `trash-list`, `trash-restore`. The core has no ACL (as requested): admin-only is enforced by the HTTP worker |
| atomic tree mutations | every operation is exactly one commit through the unchanged §4 protocol; SIGKILL sweeps below |
| bin survives SQLite loss / rebuild and cleanup | bin rows are folded from the chain (ids = txid of the trashing commit); bin payload is part of every keep-set (`OKD_Q_RETAINED`) |
| replication fences | same fences, proof and refusals as `put` (all R members online and at the head, no freeze/retirement, no partial/in-doubt state) |
| rebalance copies retained payload | staging copies live **and** bin objects to NEW |
| conflict-safe restore never overwrites | the command refuses (`conflict`) any existing file/folder/parent-file at the target or a used directory name; the fold itself also never replaces a live file |

## 2. Deviations and decisions to review

- **`delete` changed meaning**: it now moves the file into the bin (`trash` record, extra output field `trash_id`). v1 `delete` records keep their permanent-tombstone meaning when folded. HTTP callers see the same success/`not_found` behaviour.
- **`put` refuses new file/folder collisions** (`conflict`): a path where a folder exists, or below a file. Overwriting an existing file is unchanged (also for legacy data that already has both).
- **Catalog schema v2 with a one-time upgrade** of v1 catalogs (drops `UNIQUE(name)` so a directory in the bin keeps its name and replay order can never collide; names are unique among live directories by command checks). The upgrade needs a writable `okdisk.db`, also for read-only commands (warning `catalog_upgraded`).
- **The directory name is now part of the proof**, and rebuild no longer appends `~id` to colliding names. A v1 catalog that a rebuild had promoted with a `~id` rename (only possible after diverged catalogs) is reported `corrupt` by the proof; rebuild + promote with this version fixes it.
- **`status.dirs` excludes directories in the bin**; they are listed in the new `status.trashed_dirs`.
- **No bin purge**: deleted payload is retained until restored; cleanup never reclaims it. A purge command needs its own design (it must remove `trash` rows through a commit so rebuild agrees).
- **`trash-restore` takes an optional TARGET** (another path, or another directory name) so a conflict can be resolved without overwriting; not in the requested contract, additive.
- **`trash-list` lists items in the index** (each directory proven like a read, `latest_unknown` per item); items inside a directory that is itself in the bin are hidden until it is restored; restoring one of them first is `refused`.
- **Tree commands have no idempotency key**: a retried `folder-create` is `exists`, a retried rename/restore/delete `not_found`, a retried `dir-rename` to the same name `unchanged:true`.
- Touched existing tests (meaning preserved): `durability_crash_test.py` (independent fold understands `trash`/tree records; two new sweeps), `catalog_proof_test.py` HygieneTest (the garbage-only store now comes from a put that crashed before its decision, because a deleted file's payload is no longer garbage).

## 3. Test evidence (2026-12-07, Linux 7.3.6-arch1-1, gcc 16.2.1, SQLite 3.54.1, Python 3.14.10)

All on the final tree of this branch, from a clean `build/`:

| run | result |
| --- | --- |
| `make -f linux/core.mk core-asan` (ASan + UBSan) | core_unit 72 checks, core_cli_test 38, core_tree_test 21: all pass, no sanitizer report |
| `make test` | core 72 + 38 + 21, service 56 (5 skipped), migration 31 (1 skipped), real-core integration 5 + 1: all pass |
| `make durability-fault` | fault-matrix 32, media-fault 27, catalog-proof 36, interaction 11, maint-db-fault 13: all suites passed |
| `make journal-recovery daemon-lifetime` | 12 + 15 pass |
| `make crash-matrix CRASH_REPS=1` | 23 tests, **0 violations** in every sweep, including the new ones below |

New crash sweeps (every durability boundary, before and after, fresh lab per point):

| sweep | points | outcomes | violations |
| --- | --- | --- | --- |
| `sigkill_folder_rename` (`f` -> `g/moved`, 2 files incl. a subfolder) | 178 | not_applied 73, rolled_forward 98, committed 7 | 0 |
| `sigkill_folder_delete` (`f` into the bin, then restored) | 218 | not_applied 73, rolled_forward 138, committed 7 | 0 |
| `sigkill_delete` (now a bin record) | 218 | not_applied 73, rolled_forward 138, committed 7 | 0 |

Checked at every point: the listing is exactly the old or exactly the new tree (never part of a move), it matches the index generation, writes are fenced while in doubt, a decided operation is never rolled back, an undecided one never appears, a retry after an applied one is `not_found`, the independent fold of the on-store chain equals the model, `check` is healthy, and (delete) the single bin item restores the whole folder byte-exactly.

`linux/tests/core_tree_test.py` (21 tests, in `core-test`) covers the functional contract, the
fences (offline member and injected store failure: refused, every other store and the catalog
byte-identical), named crash points before/after the decision for every tree command including
restores, the proof catching altered `folders` / `trash` / `trash_items` / name rows, a **complete
store-only rebuild after deleting STATE** (bin, folders, renamed and trashed directories come back;
cleanup on the rebuilt catalog keeps every bin payload; everything restores; a second rebuild is
complete), a damaged bin payload (rebuild `needs_repair`, repair restores it), rebalance staging bin
payloads on NEW (restores then served by NEW alone), and the v1 -> v2 upgrade (read-only path, writer
path, injected failure leaves the v1 file byte-identical). A mutation check (bin rows dropped from
`OKD_Q_RETAINED`) made 6 of these tests fail, so they are not vacuous.

## 4. Not done / limits

- No HTTP routes (owned by the HTTP worker); `linux/service` and its fake CLI are unchanged.
- No bin purge (above). Tree operations are O(rows of the directory) in the catalog.
- The HTTP soak and a real-hardware run were not repeated for this branch.
- Same honest limits as FORMAT.md §9: injected faults and SIGKILLs on one host, no power-loss simulation.

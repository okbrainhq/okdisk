# OKDisk v2 durability fault matrix

This file records what was tested against the real v2 `okdiskctl` (C core, `linux/core/`), how to reproduce it, and what was found. Tested at commit `89355fa` on Linux 7.3.6, SQLite 3.54.1, GCC 16.2.1, Python 3.14.

- Test code: `linux/tests/durability_fault_test.py`
- Fault shim: `linux/tests/durability_fault_shim.c`
- No production code was changed.
- Gate: `make fault-matrix` (this file's suite alone, strict), or `make durability-fault`, which runs it together with the media, catalog-proof and interaction suites. It **exits nonzero while any blocker below still reproduces**. `make test` is only a quick functional baseline and does not run this matrix.

> **Status at integration (v2 `8d106a0` + integration branch 013, see [`INTEGRATION.md`](INTEGRATION.md)):** every finding below is fixed. F2, F3 and F6 were fixed in [`MEDIA-FIX.md`](MEDIA-FIX.md); F1, F4, F5 and F7 in [`CATALOG-FIX.md`](CATALOG-FIX.md). No `@known_blocker` marker remains. The strict suite gives `Ran 32 tests … OK`, as do `make durability-fault` and the composite `make durability-gate`. Everything below the "Release blockers" heading is the **historical record** of what was found at `89355fa`/`e47fea6`, kept as evidence. The ❌ rows describe the old behaviour. This is injected-fault evidence on one host, not hardware validation (README warning).

## Release blockers (historical: all fixed, see the status note above)

| id | severity | what happens | test |
| --- | --- | --- | --- |
| **F5** | **BLOCKER: permanent data loss** | One bad page in `STATE/okdisk.db` makes the index look empty. Examples: a lost write that reverts the page, or zeroed sectors. With that page bad, `check` still reports `healthy:true`, `put` still succeeds, and `cleanup-plan`/`cleanup-apply` move **every live object on every replica** to trash. The next cleanup purges them, so the bytes are gone from all stores. A DB-less rebuild then reports `needs_repair`, and `repair` cannot recover them. | `DatabaseTest.test_db_entries_index_page_fault_cleanup_destroys_live_data`, `DatabaseTest.test_db_partial_corruption_every_page` |
| **F1** | **BLOCKER: stale success** | Restore `STATE/okdisk.db` from an older copy, such as a file backup or `STATE/backups/okdisk-*.db` written by `promote`. `get` then returns superseded bytes, and serves files deleted since that copy, with `ok:true, degraded:false, latest_unknown:false`. `status` shows the directory as `ok`. Writes, cleanup and `check` do detect the newer generations on the stores. | `DatabaseTest.test_db_rolled_back_to_older_copy_serves_stale_success` |
| **F2** | **BLOCKER (proposed): loss of access** | Suppose every replica has a transient read error (EIO) while `repair` runs, for example a USB hub hiccup. `repair` then treats each intact copy as corrupt and moves it to `quarantine/`. Once the fault clears, `get` fails with `replica_unavailable`. The bytes still exist in `quarantine/`, but no CLI path brings them back, so recovery is manual. `repair` does report `complete:false`, so this is not silent. | `BitrotTest.test_transient_read_eio_on_every_copy_during_repair` |

### Other defects (not data loss or stale success)

| id | severity | what happens |
| --- | --- | --- |
| F3 | high (availability) | One bit flip inside a commit record that still parses (for example a digit of `time`), on one replica only, is treated as divergent history. `repair` refuses with "holds a divergent generation"; `check` stays unhealthy. If the rot is in the head record, the directory refuses every write (`conflict`) and nothing in the CLI clears it. A DB-less rebuild classifies the whole directory as `conflict` (sticky). Reads stay correct. Unparseable rot (the `format` field) is quarantined and repaired correctly. Test: `BitrotTest.test_commit_record_rot_parseable_one_copy`. |
| F4 | low | A retired store that was fenced (`retired.json`), then rolled back in place to a pre-rebalance snapshot, loses its fence. The live catalog's `check` stays `healthy:true` because the DB still says `fenced=1`, and `repair` does not re-fence it. Only a fresh DB-less recovery notices; `repair` then re-fences it. A rebuild from the rolled-back old store plus one survivor correctly reports `partial`. Evidence step in `StaleReplicaTest.test_stale_old_store_after_rebalance_fenced`. |
| F6 | low (diagnostics) | An ENOSPC/EDQUOT/EIO on a payload write is reported as `replica_unavailable` with an **empty** `message`. The re-tagging in `mutate()` formats `c->err.msg` into itself. An ENOSPC while staging a rebalance is reported as `unprovable` with a garbled, repeated message. The user cannot tell from either that a disk is full. |
| F7 | low (hygiene) | `cleanup-apply` emits the key `skipped` twice in one JSON object (`"skipped":[]` and `"skipped":0`). Separately, under `-fsanitize=undefined` with `halt_on_error=1`, `check` and `cleanup-plan` abort at `maint.c:82` (`qsort(NULL, 0, …)` in `ss_has` on an empty set). That second issue is undefined behaviour, but harmless with glibc. |

Known blockers are written as assertions of the correct behaviour and wrapped in `@known_blocker`:

- **Default run (strict; `DFAULT_STRICT` unset or `1`; `make durability-fault`):** a reproduced blocker is a test **failure** whose message starts with `BLOCKER <id>`, and the run exits nonzero. Missing prerequisites also fail rather than skip, so the run cannot go green without having run: `okdiskctl` not built, the fault shim failing to compile, or running as root.
- **Report-only (`DFAULT_STRICT=0`; `make durability-fault-report`):** blockers are reported as skips whose reason starts with `KNOWN RELEASE BLOCKER reproduced:` (or `KNOWN DEFECT` for F3), followed by the observed values, and the run exits 0. Missing prerequisites are skips too. An `OK (skipped=N)` result in this mode is **not** a pass; use it only to read evidence.
- **When fixed:** in strict mode the test simply passes. In report-only mode it fails with "no longer reproduces" until the marker is removed.

## How to run

From the repository root. Builds go to `build/` (git-ignored), and every scenario lives in its own `mkdtemp` root that is deleted afterwards.

```
# strict gate: builds build/fault/okdiskctl, runs the matrix, exits nonzero on any reproduced blocker
make durability-fault
# report-only (blockers as skips, exit 0; not a pass)
make durability-fault-report

# by hand (strict by default)
make -f linux/core.mk core BUILD=build/fault
OKDISK_CLI=build/fault/okdiskctl python3 -I linux/tests/durability_fault_test.py -v
# evidence: one JSON object per test (CLI replies, fault-log lines, per-case tables).
# The file is created exclusively (O_EXCL|O_NOFOLLOW), so point it into a fresh private directory.
EV=$(mktemp -d); OKDISK_CLI=build/fault/okdiskctl DFAULT_EVIDENCE=$EV/faults.jsonl python3 -I linux/tests/durability_fault_test.py
# report-only by hand
DFAULT_STRICT=0 OKDISK_CLI=build/fault/okdiskctl python3 -I linux/tests/durability_fault_test.py
# sanitizer build (ASan needs to tolerate the preloaded shim)
make -f linux/core.mk core BUILD=build/fault-asan OPT="-O1 -g" EXTRA_CFLAGS="-fsanitize=address,undefined -fno-omit-frame-pointer"
ASAN_OPTIONS=verify_asan_link_order=0:detect_leaks=0 OKDISK_CLI=build/fault-asan/okdiskctl python3 -I linux/tests/durability_fault_test.py
```

Historical results at `e47fea6` (strict default; release build; core unchanged since `89355fa`). For current results see [`INTEGRATION.md`](INTEGRATION.md):

- **`make durability-fault`:** `Ran 32 tests … FAILED (failures=5)`, python exit 1 (make exit 2), about 2.3 s. That is 27 passes and **5 reproduced defects**, each failing with its `BLOCKER` message:
  - F5: `DatabaseTest.test_db_entries_index_page_fault_cleanup_destroys_live_data`, `DatabaseTest.test_db_partial_corruption_every_page`
  - F1: `DatabaseTest.test_db_rolled_back_to_older_copy_serves_stale_success`
  - F2: `BitrotTest.test_transient_read_eio_on_every_copy_during_repair`
  - F3: `BitrotTest.test_commit_record_rot_parseable_one_copy`
- **`make durability-fault-report` (`DFAULT_STRICT=0`):** `OK (skipped=5)`, exit 0: the same 5 shown as skips.
- **No false green:** with `OKDISK_CLI` pointing at a missing binary, the strict run gives `FAILED (failures=32)`, exit 1. (Report-only mode gives `OK (skipped=32)`, which is why it must never be read as a pass.)
- **`make test`** (the quick baseline) still passes, exit 0. It does not include this matrix.

Earlier results at `89355fa`, which used the old report-only default:
- **Release build:** `OK (skipped=5)`, exit 0; 27 passes and the same 5 reproductions.
- **ASan/UBSan build, default recover mode:** the same result, with no AddressSanitizer report.
- **UBSan with `halt_on_error=1`:** two tests abort on F7.

The existing suites were not touched. `core_cli_test.py` also passes against the ASan build.

## Ground rules the tests follow

- **Isolation.** Stores are plain directories under a fresh `tempfile.mkdtemp()`. The tests:
  - run nothing as root (they skip if euid is 0);
  - create no mounts or loop devices;
  - use no `chattr`, quotas or real disk filling;
  - never write outside their temp root.
- **External truth.** Expected content lives in the test as Python `bytes` with its SHA-256:
  - Every `get` is compared byte-for-byte.
  - `list` must equal the expectation exactly, so a deleted file showing up again fails.
  - `verify_on_stores` hashes the object files directly on every assigned store, independently of the CLI.
- **After the fault**, each scenario continues as follows:
  1. a subsequent write;
  2. a re-verification;
  3. a **fresh DB recovery**: `rebuild` from the store paths into a new candidate, `promote` into a brand-new STATE directory, re-verify everything there, and run `check`.
- **No side effects from refusals.** Refused writes are checked to have changed no store bytes, using a full tree snapshot (path, type, size, sha256).
- **Fault injection** (`durability_fault_shim.c`) is `LD_PRELOAD`ed into one `okdiskctl` subprocess at a time.
  - **Selection:** a canonical path prefix (plus an optional substring) decides which fds and namespace targets it touches.
  - **Injected failures:** `write`/`pwrite`/`writev`/`ftruncate`/`fallocate` (ENOSPC/EDQUOT/EIO, optionally after N bytes, which gives a short write followed by the error), `fsync`/`fdatasync` (EIO), `read`/`pread` (EIO), and `openat(O_CREAT)`/`mkdirat`/`linkat`/`renameat` (ENOSPC).
  - **Targeting:** `DFAULT_FDS=a-b` arms only the a-th to b-th matching opens, for example "the commit-record temp file on store 1".
  - **Proof it fired:** every injected failure is appended to a log, and every fault test asserts that at least one fired. The `DFAULT_DRYRUN=1` mode only logs, and is used to calibrate, e.g. "two journal opens per `put`" (asserted).

## Tested matrix (actual results)

Legend: ✅ the property held. ❌ a blocker/defect was reproduced (see above). R=2 unless noted. Files: 6 B, 300 KiB + 17 B (multi-chunk), 0 B.

### 1. Bitrot, verified GET, scrub (`check`) and `repair`

| scenario | observed | result |
| --- | --- | --- |
| One bit flipped mid-file in the copy of the first member | `get` gives exact bytes: `degraded:true`, `failed_replicas=[{first, hash_mismatch}]`, source = second member. | ✅ |
| Last byte flipped in the second member's copy | `get` reads from the first member, not degraded. | ✅ |
| `check` and `repair` on the two flips above | `check` reports `healthy:false`. `repair` returns `complete:true` with `objects_copied:2`. Each damaged copy ends up in `quarantine/` with its bytes intact. Afterwards `check` is healthy, every store hash is exact, and a later write and a fresh DB recovery both verify. | ✅ |
| One copy truncated to 0 bytes, truncated to half, or unlinked | `get` stays exact and reports `hash_mismatch` / `object_missing`. `repair` completes and `check` becomes healthy. | ✅ |
| One copy rotten **and** the DB lost | A rebuild reports `needs_repair`. After `promote`, reads are exact and writes are refused (`replica_stale`). After `repair`, writes resume and a fresh recovery verifies. | ✅ |
| **Both** copies rotten | `get` returns `replica_unavailable`. No output file is produced, a **pre-existing output file is left untouched**, and no temp files remain. Other files are still exact. `check` reports unhealthy. `repair` returns `complete:false` with `unrecoverable_objects:1` per member. Both damaged copies are preserved (quarantined). A DB-less rebuild reports `needs_repair`, not `ok`. Re-putting the known-good bytes heals the file. | ✅ |
| Commit record rot, unparseable (`format` field), old or head record, one replica | `check` reports unhealthy; reads are exact. A head record blocks writes (`replica_stale`) until repair. `repair` quarantines and re-copies the record. A DB-less rebuild reports `needs_repair`. | ✅ |
| Commit record rot, still parseable (one digit of `time`), one replica | Reads exact; no wrong bytes. `repair` refuses ("divergent generation"). With the head record, writes are refused permanently (`conflict`). A DB-less rebuild reports `conflict`. | ❌ F3 |
| Transient EIO reading one copy (shim) | `get` stays exact: `failed_replicas=[{first, read_error}]`. | ✅ |
| Transient EIO reading both copies (shim) | `get` returns `replica_unavailable`, with no partial output. | ✅ |
| `check` under a transient EIO | `check` reports unhealthy and changes no store bytes. | ✅ |
| Transient EIO on **all** copies **during `repair`** | All intact copies are quarantined. `get` fails after the fault clears. | ❌ F2 |

### 2. Wrong or missing store marker

| scenario | observed | result |
| --- | --- | --- |
| Marker deleted on one member | `status` reports `marker_missing`. `put`, `delete` and `preflight` are refused with `replica_unavailable`, and `cleanup-plan` is refused. **No byte changes on any store.** Reads are degraded but exact. The marker is not recreated. `rebuild` refuses the path (`invalid_argument`). After the marker is restored, a write and a fresh recovery both verify. | ✅ |
| Markers swapped between both members | Both members report `store_id_mismatch`. Writes are refused, nothing changes on any store, and `get` returns `replica_unavailable`: it never guesses. | ✅ |
| Marker copied from another catalog | `store_id_mismatch`, refused, no changes. | ✅ |
| Marker invalid JSON, or an empty file | `marker_invalid`, refused, no changes. | ✅ |
| Store replaced by an empty directory (an unmounted mountpoint) | `put` is refused. `repair` runs (reporting `complete:false`); `cleanup-plan` is refused. The mountpoint stays **empty**. After remount, a fresh recovery verifies. | ✅ |

### 3. Stale replicas

| scenario | observed | result |
| --- | --- | --- |
| Member 1 rolled back in place (same root inode) to a snapshot taken before a delete and an overwrite | `put` is refused (`replica_stale`) with no byte changes. The deleted file returns `not_found` (**no resurrection**). The overwritten file returns the new bytes. `check` reports unhealthy, and `repair` fixes it. | ✅ |
| Rebuild from **only** the stale store | Reports `partial` with `latest_unknown:true`. After `promote`, `list` flags `latest_unknown`, and writes are refused (`read_only`). | ✅ |
| Rebalance with the OLD store missing, then a delete and an overwrite, then OLD returns unfenced | `get` returns new bytes, and the deleted file returns `not_found`. Rebuilds: OLD only gives `partial` (generation 4, `latest_unknown`); survivor + OLD gives `partial`; OLD + NEW gives `partial`. `repair` fences OLD (`retired.json`), after which a rebuild of OLD alone is not `ok`. `check` is healthy and a fresh recovery verifies. | ✅ |
| Rebalance with OLD present (fenced) | A rebuild of OLD alone is not `ok`. | ✅ |
| Rebalance with OLD present, then OLD rolled back to its pre-rebalance snapshot | survivor + OLD gives `partial`, not `ok`. | ✅ |
| Same rollback, as seen by the live catalog | The live `check` misses the lost fence. | F4 |

### 4. Database loss and corruption

| scenario | observed | result |
| --- | --- | --- |
| `okdisk.db` deleted | `status` reports `initialized:false`; `put` is refused. `register` of the existing stores into the fresh catalog is refused, with no byte changes. Rebuilding from all stores and promoting restores everything. An idempotent same-key retry returns `replayed:true` at the original generation. The next write takes generation head+1 (no regression). `check` is healthy. | ✅ |
| DB lost **and** one member missing | The rebuild reports `partial`. Reads are exact with `latest_unknown:true`, and writes are refused (`read_only`). `partial` stays **sticky** after the member returns. A full rebuild and promote gives `ok`, and writes resume. | ✅ |
| DB from another catalog put in place | Stores are untouched and `register` is refused. Promoting a rebuild over the foreign DB is refused. A fresh STATE recovers everything. | ✅ |
| Every page (1–24) overwritten with random bytes, each case run against identical pristine stores and DB | `get` **never** returned wrong bytes and a deleted file never resurrected. Some pages give a clean error (`candidate_invalid`, `io_error`). Others silently give `not_found` or an empty `list` while `put`, `check` and cleanup keep working. | ✅ for reads, ❌ F5 for cleanup |
| Every page 1–24 with bytes 100–4095 zeroed; header zeroed; truncated to half; truncated to 0 | Same as above. Zeroing page 15, the `entries` primary-key index (row `page14_zero_tail` in the evidence), lets cleanup plan and trash every live object on both members. | ❌ F5 |
| Entries index page reverted to its older, empty version (lost write); also the zeroed variant | `list=[]`, `status ok`, `check healthy:true`, `put` ok. Cleanup plans all live objects; the next cleanup purges them. After a DB-less rebuild and `repair`, the bytes exist on **no** store. | ❌ F5 |
| `okdisk.db` replaced by an older copy of itself | `put` is refused (`conflict`), cleanup is refused (`conflict`), and `check` reports unhealthy, all good. But `get` serves superseded bytes and a since-deleted file as current. A rebuild and promote recover. | ❌ F1 |

### 5. Cleanup safety

| scenario | observed | result |
| --- | --- | --- |
| Mixed history (see below), then cleanup | No live object planned. Planned kinds were `object` and `prepare`. `quarantine/` is byte-identical before and after. Commit records and markers are never planned. Every expected byte is still on every member, and the second plan purges trash safely. A fresh recovery verifies. | ✅ |
| Object becomes live again between plan and apply (same bytes re-put) | `cleanup-apply` fails with `plan_stale`, and the object stays. | ✅ |
| Rebalance with OLD offline | `cleanup-plan` is refused while OLD is offline. | ✅ |
| OLD returns unfenced | Nothing from OLD is planned. Plan, apply and purge cycles run after `repair` fences it, and all data verifies. | ✅ |
| Marker missing, or DB rolled back | Plan refused (`refused` or `conflict`). An earlier plan is refused at apply. | ✅ |
| Index corrupt (F5) | Live data is destroyed. | ❌ F5 |

The mixed history for the first row was:

- a superseded and a deleted file;
- a bitrot repair (which left a file in quarantine);
- an aborted put (ENOSPC on member 1) that left leftovers on member 0;
- an R=1 directory.

### 6. Bounded ENOSPC / EIO injection (shim, one subprocess)

| fault | observed | result |
| --- | --- | --- |
| Payload temp file on member 1: ENOSPC after 100 000 bytes (short write), EDQUOT immediately, or EIO on `fsync` | Clean refusal (`replica_unavailable`, not `in_doubt`). Generation and `list` are unchanged, the directory stays writable, and no `tmp/` leftovers remain on any store. A retry without the fault succeeds and a fresh recovery verifies. | ✅ (message empty: F6) |
| Prepare temp file ENOSPC on member 1 (`DFAULT_FDS=2`) | Clean refusal, as above. | ✅ |
| Commit-record temp file ENOSPC on member 1 (`DFAULT_FDS=3`, after the decision) | `in_doubt` with `txid`/`generation`. Later writes are refused (`in_doubt`) while reads stay exact. A same-key retry during doubt returns `in_doubt` and does not create a second generation. `repair` gives `resolved_in_doubt:true`; then the same-key retry returns `replayed:true` at the same generation. A fresh recovery verifies. | ✅ |
| EIO on `fsync` of `dirs/<id>/commits` on member 0 | `in_doubt`, then `repair` rolls forward, exact. | ✅ |
| SQLite journal write fails (ENOSPC, EIO) in the decision transaction | Clean refusal. `PRAGMA integrity_check` is `ok`. | ✅ |
| Journal `fsync` fails (EIO) in the decision transaction | Clean refusal (`io_error`), integrity `ok`. | ✅ |
| ENOSPC on the 2nd journal (the finalize transaction) | `in_doubt`, then `repair`, exact. | ✅ |
| `get` output directory: ENOSPC after 70 000 bytes, EIO on `fsync`, or ENOSPC on create | `io_error`. The existing output file is untouched, no temp file is left, and **store bytes are unchanged**: no replica is blamed or quarantined. | ✅ |
| `repair` copy: ENOSPC on the target's `tmp/` | `complete:false`, and the good copy is untouched. Re-running `repair` completes. | ✅ |
| Rebalance staging: ENOSPC on NEW | Refused, the directory stays `frozen`, reads stay exact. Re-running the same rebalance completes, and a fresh recovery verifies. | ✅ (classified `unprovable`: F6) |
| `promote`: ENOSPC on `okdisk.db.promote` or on `backups/`; EIO on `fsync` of the promote copy | `io_error`. The **live DB is byte-identical** and reads stay exact. | ✅ |
| `rebuild` with ENOSPC on the candidate's directory | Refused (`io_error`), and no candidate file is left behind. If one were left, the test would require `promote` to refuse it. | ✅ |

## Reproduction (outside the test suite)

### F5: zero-byte data loss from one lost DB page

This was verified to print the final line:

```
C=$PWD/build/fault/okdiskctl; R=$(mktemp -d); S=$R/state; mkdir $R/a $R/b
$C --state $S register $R/a >/dev/null; $C --state $S register $R/b >/dev/null
D=$($C --state $S mkdir docs 2 | python3 -c 'import json,sys;print(json.load(sys.stdin)["id"])')
PG=$(python3 -c "import sqlite3;print(sqlite3.connect('file:$S/okdisk.db?mode=ro',uri=True).execute(\"select rootpage from sqlite_master where name='sqlite_autoindex_entries_1'\").fetchone()[0])")
python3 -c "b=open('$S/okdisk.db','rb').read();p=$PG;open('$R/page','wb').write(b[(p-1)*4096:p*4096])"
printf 'PAYLOAD-7f3a\n' > $R/in; $C --state $S put $D precious.txt $R/in
python3 -c "p=$PG;b=bytearray(open('$S/okdisk.db','rb').read());b[(p-1)*4096:p*4096]=open('$R/page','rb').read();open('$S/okdisk.db','wb').write(b)"
$C --state $S list $D                      # "files":[]   (ok:true)
$C --state $S check                        # "healthy":true
P=$($C --state $S cleanup-plan | python3 -c 'import json,sys;print(json.load(sys.stdin)["plan_id"])'); $C --state $S cleanup-apply $P
P=$($C --state $S cleanup-plan | python3 -c 'import json,sys;print(json.load(sys.stdin)["plan_id"])'); $C --state $S cleanup-apply $P   # purged
grep -rl PAYLOAD-7f3a $R/a $R/b || echo "NO COPY OF THE FILE BYTES LEFT ON ANY STORE"
```

Root cause (from reading the code):

- `collect_refs()` (`maint.c`) takes the live set only from the SQL `entries` join. It treats `SQLITE_DONE` as a complete scan.
- Nothing cross-checks the index against the stores' commit chains, and SQLite has no page checksums.
- `check` likewise verifies only objects that the (corrupt) index lists.

Fixes worth considering:

- Derive cleanup's keep-set from the verified on-store chains (or require them to agree with the index).
- Run `PRAGMA integrity_check` before every cleanup plan and apply. This is a structural safety net only. `quick_check` is **not** enough, because it skips the table/index consistency checks that catch this case. Neither check catches a page that reverted consistently (table and index together); only verifying the keep-set against on-store history does.
- Make `check` re-derive the head state from the chain and compare it with the index, as `promote` already does.

### F1: stale success after restoring an older STATE DB

This was verified to print the stale `get` results shown in the comments:

```
C=$PWD/build/fault/okdiskctl; R=$(mktemp -d); S=$R/state; mkdir $R/a $R/b
$C --state $S register $R/a >/dev/null; $C --state $S register $R/b >/dev/null
D=$($C --state $S mkdir docs 2 | python3 -c 'import json,sys;print(json.load(sys.stdin)["id"])')
echo v1 > $R/v1; echo v2 > $R/v2; echo gone > $R/g
$C --state $S put $D f $R/v1 >/dev/null; $C --state $S put $D g $R/g >/dev/null
cp $S/okdisk.db $R/old.db                  # or use $S/backups/okdisk-*.db left by promote
$C --state $S put $D f $R/v2 >/dev/null; $C --state $S delete $D g >/dev/null
cp $R/old.db $S/okdisk.db
$C --state $S get $D f $R/out-f; cat $R/out-f   # ok:true, degraded:false, latest_unknown:false; prints v1
$C --state $S get $D g $R/out-g; cat $R/out-g   # ok:true for a deleted file; prints gone
```

`get` reads the object named by the index and verifies its hash. A matching hash proves the bytes belong to *some* revision, not that the revision is current (FORMAT.md §1). Writes discover the newer generation through the head fence; reads never look. A cheap guard: on `get`, check that slot `head_gen+1` is empty on the source store. If it is not, refuse, or set `latest_unknown`, the same signal writes already rely on.

### F2: transient EIO during repair

Run with the shim (or a flaky device):

```
LD_PRELOAD=$SHIM DFAULT_PREFIX=$ROOT DFAULT_MATCH=/objects/ DFAULT_OP=read DFAULT_ERRNO=EIO okdiskctl --state $S repair $D
```

`ensure_object()` quarantines a copy whenever `store_verify_object()` returns -2, and a read error also returns -2. It should distinguish a hash mismatch (quarantine) from an I/O error (leave in place and report). It should also never quarantine the last copy before a verified replacement exists.

## Limits (what this matrix does NOT prove)

- **No power-loss or page-cache simulation.** All faults are reported synchronously to the process. The tests cannot model a write that returned success and was later lost from a volatile cache. They also cannot model an `fsync` that returns 0 after an earlier asynchronous writeback error ("fsyncgate"). `repair` re-publishing an existing identical commit file trusts the page-cache copy; a real lost write there is untested.
- **ENOSPC is emulated at the syscall boundary, not by a full filesystem.** Delayed-allocation errors surfacing only at `close`, metadata-block exhaustion and inode exhaustion are approximated by the `fsync` and `create` faults. `close()` errors are not injected.
- **The shim only sees libc calls made through the PLT.** That covers the core's raw syscalls and SQLite's unix VFS: `open`, `read`, `write`, `pread`, `pwrite`, `fsync`, `fdatasync` and `ftruncate`. It does not see `mmap` I/O (SQLite `mmap_size` is 0 by default), io_uring, or statically linked binaries.
- **Bitrot is simulated by user-level byte edits.** Media errors are modelled only as EIO on `read`.
- **DB corruption covers whole-page random overwrite, zeroed runs and page reversion, one page at a time.** Pages were not exhaustively combined. Damage to `-journal` files during crash recovery was not tested.
- **Same-filesystem stores.** All stores are temp directories on one filesystem (the core warns about this). Cross-device behaviour and real unmounts are not covered.
- **Single host, sequential runs.** Concurrency under faults was not tested (`core_cli_test.py` covers lock contention without faults).

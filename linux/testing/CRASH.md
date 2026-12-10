# OKDisk v2: process-crash and restart/recovery testing

This document covers `linux/tests/durability_crash_test.py` and its test-only helper `linux/tests/durability_crash_shim.c`. Together they kill the **real C core** (`build/okdiskctl`, including its libsqlite3 I/O) and the **daemon** (`linux/service/okdiskd.py` and its `okdiskctl` child) at deterministic points. After each kill they check recovery using fresh processes and an independent reader of the store files.

No production code was changed for this work. Any violation makes the suite exit nonzero; nothing is marked as an expected failure.

**Original result: the suite failed (exit 1).** Every violation found belonged to a single root cause, **F1** (§5). That cause blocked read-only access after a crash but lost no data. Apart from F1, every invariant in §3 held at every exercised point, in every repetition.

> **Status at integration (v2 `8d106a0` + integration branch 013, see [`INTEGRATION.md`](INTEGRATION.md)):** **the suite passes**: `Ran 21 tests … OK`, 0 violations. F1 was fixed by hot-journal recovery (`JOURNAL-FIX.md`). The full exhaustive matrix (`OKDCS_STRIDE=1`) passed in 2 of 2 repetitions on the pristine merge `8d106a0` and in every repetition of the final integration build. Run it with `make crash-matrix` (`CRASH_REPS`, default 2). These are process kills; they do not simulate power loss (§ limits, `FORMAT.md` §9). §5 below is the historical analysis.

## 1. How to run

From the repository root:

```
make -f linux/core.mk core
OKDISK_CLI=build/okdiskctl python3 -I linux/tests/durability_crash_test.py -v
```

- Runtime is about 75 s.
- Exit code 0 means no violations; 1 means at least one violation.
- A summary per sweep goes to stderr, for example `[sigkill_put_new] 224 points, outcomes {...}, N violation(s)`. A failing test prints the violation classes together with the exact points.

Options:

| variable | default | effect |
| --- | --- | --- |
| `OKDISK_CLI` | `build/okdiskctl` | binary under test |
| `OKDCS_REPORT=path` | unset | JSON report: every point with its `k`, `when`, normalized boundary label, outcome, violation classes and notes, plus each sweep's full calibrated trace |
| `OKDCS_STRIDE=n` | 1 (exhaustive) | test every n-th boundary only (quick runs); the last boundary is always included |
| `OKDCS_SEED=n` | 20261206 | seed for the acknowledged-history test |
| `OKDCS_HISTORY_STEPS=n` | 40 | number of interrupted mutations in that test |
| `CC` | `cc` | compiler used for the shim, which is built into a temp dir at start-up |

To run one class or test, append its name, for example `... durability_crash_test.py MinimalReproTest` or `... SigkillSweepTest.test_sigkill_rebalance`.

Requirements: Linux, a C compiler, python3 and libsqlite3.

Safety:
- The suite never needs root.
- It runs only in fresh `mkdtemp` directories below the system temp dir, and refuses to run anywhere else.
- It never mounts anything or touches a real disk or the host.
- It only signals processes it started: the `okdiskctl` child, or the daemon's own session/process group, created with `start_new_session`.

The shim's pause and hold waits are bounded (120 s), so a broken test cannot leave processes behind.

## 2. How crashes are produced

1. **Named phase failpoints** that already exist in the core (`OKDISK_CRASH=point[:n]`, `_exit(86)`), used first:
   - `put` (new file, overwrite): `after_objects`, `after_prepare`, `after_pending`, `after_commit_store:1`, `after_commit_store:2`, `before_finalize`.
   - `delete`: the same points except `after_objects`, which a delete never reaches because it writes no payload.
   - `mkdir`: `after_pending`, `after_commit_store:1/2`, `before_finalize`.
   - `register`: `register_after_marker`.
   - `rebalance`: `rebalance_after_freeze`, `_after_stage`, `_after_decision`, `_after_old_record`, `after_commit_store:1/2`, `before_finalize`, `rebalance_after_publish`. Each is tested twice: once resuming the same transition, once redirecting it.
   - `promote`: `promote_before_rename`, on both the partial and the full candidate.
   - `cleanup-apply`: `cleanup_after_move:1/2/3`.
2. **A real SIGKILL at every durability boundary.**
   - The shim is preloaded into the process under test only (`LD_PRELOAD`).
   - It counts these calls: `fsync`, `fdatasync`, `link`, `linkat`, `rename`, `renameat`, `renameat2`, `unlink`, `unlinkat`, `mkdir`, `mkdirat`, `ftruncate`, and `write`/`pwrite`/`pwrite64` to regular files. This includes SQLite's journal and database I/O.
   - It sends `SIGKILL` to its own process at the k-th call, either **before** the call executes or **after** it returns.
   - **Calibration:** each sweep first runs the operation unharmed on two identical throw-away labs. The traces must be equal.
   - **Replay:** the sweep then replays the operation once per `(k, before|after)` on a fresh lab. Each point checks that the process died by SIGKILL (`rc == -9`) and that its trace equals the calibrated prefix `1..k`. A missed kill is a violation, so it is never counted as coverage.
3. **External SIGKILL of the daemon pair.**
   - The daemon runs with `--cli` set to a generated wrapper. The wrapper arms the shim for exactly one `put` child.
   - In **pause** mode the child parks at boundary k. Before sending any signal, the test checks two hard guards: the parked pid must be the daemon's child in the daemon's process group, and its trace must equal the calibrated prefix `1..k`. If either guard fails, the scenario aborts without signalling. Otherwise the test kills one of:
     - (a) the whole process group: daemon and child, checked via `/proc` until the group is empty;
     - (b) the child only;
     - (c) the daemon only, using **hold** mode. The test confirms the daemon is dead and only then creates the release file. The orphaned child then runs on and its acknowledgement is lost.

## 3. What is checked after every interruption

All checks use fresh `okdiskctl` processes. They also use an independent oracle in Python that reads the store files directly. It checks:
- commit-file naming and contiguity;
- single-line records;
- `parent` SHA-256 links;
- `len(stores) == replicas`;
- folded live entries and tombstones;
- assignment and epoch;
- the SHA-256 and size of every object file.

The test keeps the acknowledged history (generation, op, path, sha) outside the stores.

| # | invariant |
| --- | --- |
| I1 | Every store chain stays valid. No store ever holds a generation beyond G+1. All copies of the in-flight record are identical and are exactly the interrupted operation (op, path, object, idempotency key). |
| I2 | The in-flight path reads as the old version or the new version, byte-exact, never a mix. Every other acknowledged path reads byte-exact, and deleted paths stay `not_found`. If the index says `ok`, the read matches the index. |
| I3 | Writes fail closed. While the directory is `in_doubt`, `frozen` or `partial`, both `preflight` and a `put` of an unrelated file are refused, and every store is byte-identical afterwards. A crash before the decision leaves the directory writable, not wedged. |
| I4 | A decision is never rolled back. Recovery ends at G+1 with the new version whenever any of these shows the decision was made:<br>- a store holds G+1;<br>- the index says `in_doubt`;<br>- **the injection point is known to be past the durable decision**. For named points that means `after_pending` and later, or `rebalance_after_decision` and later. For SIGKILL points it means the trace shows the decision transaction's `unlink okdisk.db-journal` completed: the 1st catalog transaction for put, delete and mkdir, the 3rd for rebalance.<br><br>Conversely, a point known to be before the decision must not end at G+1, and a pre-cutover rebalance must accept a redirect. A decided rebalance cutover can be neither redirected nor reverted. |
| I5 | No `ok` index state at G+1 exists unless every assigned store holds G+1. |
| I6 | A retry after a lost acknowledgement with the same key returns `replayed` exactly when the operation was applied, always at generation G+1. There is never a second generation, and each idempotency key appears in exactly one record. A `delete` retry after it was applied returns `not_found`, as the contract documents. |
| I7 | After recovery (`verify_all`):<br>- status is `ok` and writable;<br>- the assignment and epoch equal the model;<br>- every assigned store holds byte-identical chains up to the head;<br>- the index `list` equals the oracle fold, which equals the model;<br>- every live object is verified on every assigned store;<br>- every acknowledged history entry sits at its acknowledged generation, and no unacknowledged put or delete exists;<br>- `check` reports `healthy`. |
| I8 | Rebalance: after resume, the replaced store is renamed away. Every file still reads, and a new write succeeds. The store is then reconnected and must verify healthy, fenced. |
| I9 | DB-less recovery:<br>- `rebuild` never changes store bytes, even when killed.<br>- A candidate at its final path is always complete: integrity `ok`, kind `candidate`.<br>- A partial candidate reports `partial`, `latest_unknown`, generation G. Once promoted, it serves acknowledged bytes with `latest_unknown: true` and refuses `put`, `delete` and `repair` without touching the stores.<br>- A killed `promote` leaves the previous DB or the new one installed, never a mixture.<br>- Promoting a *different* candidate after a killed promotion installs exactly that candidate.<br>- The full rebuild is `needs_repair` at G+1. After repair and promotion the decided write is present, its retry replays, and I7 holds. |
| I10 | Fresh read-only commands (`status`, `get`, `list`, `preflight`, `check`) work immediately after any crash. **This is the invariant F1 violates.** |

## 4. Exercised points and results

**Repetitions.**
- The full suite ran 3 times. All three runs gave identical point counts, outcome distributions and violation counts (sha `89355fa` + this change).
- The acknowledged-history test also ran with seeds 1, 2, 3 and 4, at 80 steps each.
- Every run exited 1. The only violation classes were F1 and its effects at the service layer.

### Points per sweep, per run

| test (report key) | operation | calibrated boundaries | points (×before/after) | outcomes | violations |
| --- | --- | --- | --- | --- | --- |
| `named_mutations` | put new, overwrite, delete | named | 17 | not_applied 5, rolled_forward 12 | 0 |
| `named_mkdir_register` | mkdir, register | named | 5 | rolled_forward 4, adopted 1 | 0 |
| `named_rebalance` | rebalance (resume and redirect) | named | 16 | pre_cutover 2, redirected 2, rolled_forward 12 | 0 |
| `named_cleanup` | cleanup-apply | named | 3 | ok 3 | 0 |
| `dbless_named` | promote partial / full | named | 2 | not_installed 2 | 0 |
| `sigkill_put_new` | `put` new path, R=2 | 112 | 224 | not_applied 109, rolled_forward 92, applied_after_readonly_refusal 22, committed 1 | 34 (F1) |
| `sigkill_put_overwrite` | `put` overwrite | 112 | 224 | same as above | 34 (F1) |
| `sigkill_delete` | `delete` | 86 | 172 | not_applied 73, rolled_forward 80, applied_after_readonly_refusal 18, committed 1 | 30 (F1) |
| `sigkill_mkdir` | `mkdir` R=2 | 116 | 232 | not_applied 61, rolled_forward 114, committed 57 | 38 (F1) |
| `sigkill_rebalance` | `rebalance` OLD→NEW, R=2. "after" points first try to redirect to another store. | 268 | 536 | pre_cutover 149, redirected 148, rolled_forward 238, completed_before_kill 1 | 82 (F1) |
| `sigkill_get` | `get` (output atomicity) | 5 | 10 | clean 5, temp_left 5 | 0 |
| `dbless_rebuild_partial` | rebuild from {lagging member, spare} | 111 | 222 | leftover_temp 217, candidate_published 3, retried 2 | 0 |
| `dbless_promote_partial` | promote partial candidate | 27 | 54 | not_installed 51, installed 3 | 0 |
| `dbless_rebuild_full` | rebuild from all stores | 111 | 222 | leftover_temp 217, candidate_published 3, retried 2 | 0 |
| `dbless_promote_full` | promote full candidate over partial | 31 | 62 | not_installed 59, installed 3 | 0 |
| `dbless_repair` | repair after full promotion | 24 | 48 | needs_repair 37, retried 10, ok 1 | 10 (F1) |
| `dbless_promote_other_candidate` | killed promote(partial), then promote(full) | 27 | 54 | stale_journal_left 37, stale_copy_left 10, clean 7 | 0 |
| `daemon` | daemon PUT, 6 boundaries × 3 kill modes | 112 (child trace) | 18 | applied_on_retry 6, replayed 6, in_doubt_repaired_replayed 2, operator_repaired_replayed 4 | 20 (F1 at service level) |
| `acknowledged_history` | 40 seeded interrupted mutations in one catalog (2 dirs, R=2 and R=3), then a DB-less rebuild and promote of the whole history | random k | 40 + final | not_applied 15, rolled_forward 13, replayed 3, pre_cutover 4, acknowledged 3, committed 1, applied_after_readonly_refusal 1 | 2 (F1) |
| `minimal_repro_F1` | see §5 | 1 | 1 | | 5 (F1) |

That is **2,121 crash points per run**, plus the clean DB-less run.

Since branch 017 (catalog schema v2), `delete` writes a bin record and the suite adds `sigkill_folder_rename` and `sigkill_folder_delete` (folders and the bin; results and the all-or-nothing tree oracle in `linux/testing/TREE-BIN.md`). The point counts above are those of the original run.

Since Shared mode Phase 5, the suite also covers `dir-forget` (`linux/FORMAT.md` §4b): `named_dir_forget` (its crash points `forget_before_commit` and `forget_after_commit`) and `sigkill_dir_forget`, a SIGKILL at every boundary of forgetting a live R=1 directory whose store is missing. The oracle: after the kill the directory is either completely in the catalog (same generation, same listing, its bin item, and `unregister` of its store still refused) or completely forgotten (no row in any table, exactly one receipt), matching whether the single catalog transaction had committed; no store, present or absent, has changed; a retry then forgets it or answers `not_found`; and the lost store can be unregistered with `check` healthy.

Exact boundary labels for every point are in the `OKDCS_REPORT` JSON (`labels`, `results[].label`). For example, the trace of the first `put` into a fresh directory (114 events, the lab of the §5 repro) is:

| boundaries | step |
| --- | --- |
| 1–18 | object payload on both stores |
| 19–38 | prepare records |
| 39–57 | SQLite decision transaction |
| 58–75 | commit records on A0, then A1 |
| 76–114 | SQLite finalize transaction |

In the sweeps' basic lab, where the directories already exist, the same `put` has 112 events.

Daemon points:

| label | boundary |
| --- | --- |
| `object_payload@3` | `write <A0>/tmp/…` |
| `prepare_link@25` | `linkat … prepare/…` |
| `decision_txn_journal@47` | `fdatasync okdisk.db-journal` |
| `commit_on_second_store@71` | `linkat <A1>… commits/…7.json` |
| `finalize_txn_db_write@103` | `pwrite okdisk.db` |
| `finalize_journal_delete@112` | `unlink okdisk.db-journal` |

Each label is run in three kill modes: `group`, `daemon_only` and `child_only`.

History seeds 1–4 at 80 steps: 3, 10, 8 and 7 violations. All are F1. Every acknowledged version survived and every retry was exact.

### Confirmed properties

These held at every point in every run:

- **I1–I9 held.**
- **No rollbacks:** 0 `decision_rolled_back` and 0 `decision_redirected`.
- **No mixed or stale reads:** 0 `inflight_read_mixed`, 0 `acknowledged_read_wrong`, 0 `acknowledged_history_lost`.
- **No duplicate or phantom generations:** 0 `idempotency_key_duplicated`, 0 `unacknowledged_generation`.
- **Writes stayed fenced:** 0 `write_not_fenced`, 0 `refused_write_changed_stores`.
- **Lost acknowledgements recovered:** when only the daemon was killed after the child had committed, the client's retry through a restarted daemon returned `200 replayed` at the same generation, at all 6 points.
- **Child-only kills:** the daemon survived and never reported success for a killed child.

## 5. Findings

### F1. After a SIGKILL inside any SQLite write transaction, read-only commands refuse with a misleading `candidate_invalid` until a read-write command runs (availability; no data loss)

**What happens.**
- The catalog uses `journal_mode=DELETE`. A kill between the moment the rollback journal becomes hot and its deletion leaves `STATE/okdisk.db-journal` behind. That window starts after the journal header write before its first sync, and ends before `unlink okdisk.db-journal`.
- `status`, `get`, `list`, `preflight` and `check` open the DB with `SQLITE_OPEN_READONLY` (`linux/core/cli.c` command table, `ctx_open` in `linux/core/catalog.c`).
- A read-only SQLite connection cannot roll back a hot journal: `SQLITE_READONLY_ROLLBACK`, confirmed with Python's `sqlite3`. The first `db_meta_get` therefore fails, and `ctx_open` reports it as `candidate_invalid`: "database schema version unsupported or unreadable", exit 6.
- Any read-write command (`repair`, `put`, `delete`, `mkdir`, `rebalance`, `register`) rolls the journal back and everything is correct again. A decided write is then in doubt and rolls forward on `repair`.

**Where it shows.** It shows in every SQLite transaction of every mutating command:

| command | boundaries |
| --- | --- |
| `put` | 49a–55b (decision) and 101a–112b (finalize) |
| `delete` | 31a–37b and 77a–86b |
| `mkdir` | 22a–31b and 78a–88b |
| `rebalance` | 16a–23b, 121a–126b, 142a–149b, 204a–215b, 241a–246b, 262a–268b |
| `repair` | 19a–24b |

`a` means killed after the call, `b` before it.

**Service impact** (`daemon`, `group` and `child_only` at `finalize_txn_db_write` and `finalize_journal_delete`):
- After the crash, and after a daemon restart, every user-API `GET` of acknowledged files returns **409 `candidate_invalid`**.
- The client's retried `PUT` also returns 409, because the service runs `preflight`, which is read-only, before `put`. 409 belongs to the non-retryable conflict class.
- Nothing on the user path ever opens the DB read-write, so the service stays unavailable until an operator runs repair (admin `/api/repair`).
- After that repair, the retry replays at the same generation with exact bytes.

**Not affected.** At all 228 F1 sweep points of a run (plus the history, daemon and minimal-repro points), I1–I9 still held after the first read-write open:
- no acknowledged version was lost, mixed or rolled back;
- no write was accepted while the state was undecided.

**Minimal reproduction** (`python3 -I linux/tests/durability_crash_test.py MinimalReproTest`, or in shell):

```
make -f linux/core.mk core
C=$PWD/build/okdiskctl
SO=$(mktemp -d)/shim.so && cc -shared -fPIC -O1 -o "$SO" linux/tests/durability_crash_shim.c -ldl
T=$(mktemp -d) && mkdir "$T/s0" "$T/s1" && printf 'hello\n' > "$T/in"
$C --state "$T/st" register "$T/s0" >/dev/null && $C --state "$T/st" register "$T/s1" >/dev/null
D=$($C --state "$T/st" mkdir docs 2 | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')
OKDCS_AT=104 OKDCS_WHEN=after LD_PRELOAD="$SO" $C --state "$T/st" put "$D" a "$T/in" k1   # Killed (137); boundary 104 = fdatasync okdisk.db-journal of the finalize txn
$C --state "$T/st" status          # {"ok":false,"error":"candidate_invalid",...}  exit 6
$C --state "$T/st" get "$D" a "$T/out"   # same
$C --state "$T/st" repair "$D"     # ok, resolved_in_doubt:true
$C --state "$T/st" put "$D" a "$T/in" k1  # ok, replayed:true, generation 2
rm -rf "$T" "$(dirname "$SO")"
```

This was verified on 2026-12-06 against `89355fa`.

**Suggested direction.** This is not implemented: it needs production changes, to be coordinated separately. Any of these would fix it:
- when `okdisk.db-journal` exists, open the DB read-write under the exclusive state lock once, so SQLite performs its normal rollback, then continue read-only;
- or use WAL;
- at minimum, map `SQLITE_READONLY_ROLLBACK` to a transient code (for example `locked`/503) instead of `candidate_invalid`.

The service could also stop requiring a read-only `preflight` to succeed before attempting a `put`.

### Observations (not violations; reported in the per-point `notes`)

- **Killed `rebuild`.** It leaves `CANDIDATE.building` (and `-journal`). The final candidate path is only ever created complete (`link` after `fsync`). The next `rebuild` to the same path removes the leftovers (boundary 1).
- **Killed `promote`.** It can leave `STATE/okdisk.db.promote` (47 of 54 points), and at 37 of those also `okdisk.db.promote-journal`. The next promotion removes the copy, but not the stale journal. SQLite then treats that journal as hot for the freshly copied snapshot. In all 54 points, promoting a *different* candidate afterwards still installed exactly that candidate: the state and generation matched, I7 held, and the post-copy integrity and re-derivation checks are a backstop. Removing `okdisk.db.promote-journal` before copying would make this independent of SQLite's journal-header validation.
- **Killed `get`.** It can leave `OUTPUTFILE.okdisk-<rand>.tmp` next to the output (5 of 10 points). Its bytes are always a prefix of the correct content. The output path itself is never partial.
- **`delete` has no idempotency key.** A retry after a lost acknowledgement returns `not_found`, which is the documented contract. The test accepts `not_found` only when the oracle shows the tombstone was applied.

Oracle sanity check. This was a manual run, not part of the suite. Four injected faults were applied to a finished lab:
- corrupting one replica's object;
- clearing a tombstone in the index;
- claiming a phantom acknowledged write;
- altering an acknowledged history entry.

`verify_all` flagged each one (`object_missing_or_corrupt`/`check_unhealthy`, `read_mismatch`/`list_mismatch`, `acknowledged_history_lost`/`live_set_mismatch`, `acknowledged_history_lost`).

The decision-knowledge assertions are not vacuous. In `sigkill_put_new`, exactly 115 points lie past the decision commit (from `55:after` to `112:after`). Exactly 115 points ended applied: rolled_forward 92, applied_after_readonly_refusal 22, committed 1.

## 6. Limits of this testing

- **Process crash, not power loss.** Un-fsynced page-cache data survives a SIGKILL, so these tests cannot show that `fsync` ordering is sufficient on real devices (see FORMAT.md §9).
- **Only the listed calls are boundaries.** Reads, `open`, `flock` and `close` are not kill points. Kills *between* two `write`s of a payload are covered only at the granularity of the core's 64 KiB writes.
- **The ASan build cannot be used.** The shim needs `LD_PRELOAD`, which conflicts with ASan's requirement to be first in the library order.
- **Daemon coverage is 6 representative boundaries × 3 kill modes**, not an exhaustive sweep. The child-only and daemon-only modes reuse the same put.
- **One host; stores in one temp filesystem.** All stores share one filesystem, which the core warns about, so cross-device behaviour is not exercised.

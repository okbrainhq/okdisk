# Integration of the v2 durability fixes (v2 `8d106a0` → branch 013 → branch 014)

**Current status (branch 014, production code `7a11166`):** §8. It closes the §7 limitation "some
SQLite scans still do not tell an error from the end of the rows" for `mkdir`, `repair`,
`rebalance`, cleanup and `rebuild` / `promote`, and records the gate and the 30-minute HTTP oracle
soak on that final code. §1–§6 are the branch 013 record (final build `7f00df0`), kept as earlier
evidence.

> **Later change:** the legacy macOS backup migration helper (`linux/migration/`, `MIGRATION.md`) and its tests were removed from the tree, so `make test` no longer runs a migration suite. The `migration` counts recorded below are historical results from the builds named here.

This report covers the combined build. `8d106a0` merged four separate fix branches into v2:

- `MEDIA-FIX.md`: F2, F3, F6;
- `CATALOG-FIX.md`: F1, F4, F5, F7;
- `JOURNAL-FIX.md`: crash-suite F1 and daemon lifetime;
- the HTTP soak harness (`HTTP-SOAK.md`).

It records:

- what was run on the combined build;
- the integration defects found and fixed;
- the gates wired up for repeat runs;
- what the evidence does **not** show.

Everything ran on scratch data in fresh `mkdtemp` directories, as a non-root user, with no mounts.

Host: Linux 7.3.6 (24 cores), GCC 16.2.1, SQLite 3.54.1, Python 3.14.

## 1. Baseline: pristine merge `8d106a0`

This run used a `git archive` snapshot, built with `make clean && make build` plus `build/fault`.

| suite | result |
| --- | --- |
| build | 3 `-Wformat-truncation` warnings: `maint.c` ×2 (one new in `8d106a0`), `rebuild.c` ×1 |
| `make test` | OK: core unit, `core_cli_test` 38, service 45 (1 skip), migration 31 (1 skip), real-core 1 + 1 |
| `durability_fault_test.py`, strict | `Ran 32 … OK` |
| `media_fault_test.py` | **`Ran 27 … FAILED (failures=1)`**: integration defect I1 below |
| `catalog_proof_test.py`, strict | `Ran 36 … OK` |
| `journal_recovery_test.py` | `Ran 12 … OK` |
| `daemon_lifetime_test.py` (12 rounds) | `Ran 15 … OK` |
| `durability_crash_test.py`, full (`OKDCS_STRIDE=1`), 2 repetitions | `Ran 21 … OK` both times. Each run has 18 sweeps and 2,151 crash points, with 0 violations. |

Before this work, `media_fault_test.py`, `journal_recovery_test.py`, `daemon_lifetime_test.py` and the crash matrix had no make target, and `make durability-fault` ran only the fault matrix.

## 2. Integration defects found and fixed

### I1: media fork test vs catalog proof (test expectation, no production change)

`DivergenceTest.test_forged_same_txid_with_successor_building_on_it_is_divergent` forges a successor record at `head+1` on one member. The media branch expected `repair` to answer `ok:true` with a member-level `conflict`, and reads to stay served.

The catalog proof (merged later) treats any generation beyond the head as "the catalog may be behind". Every command that answers from the index, `repair` and the reads included, therefore refuses at top level with `conflict` ("newer than the catalog head"). This is the documented fail-closed contract (`CATALOG-FIX.md`: "never downgrades this to `latest_unknown`").

The test now asserts that contract for this one fixture (`beyond_head=True`):

- `repair` returns top-level `conflict`;
- `put` returns `conflict`;
- **every `get` and `list` returns `conflict`**. This is stricter than before, when they were served.

Every other assertion is kept:

- the forked record and the successor are byte-identical;
- nothing is quarantined;
- the whole store tree is unchanged after each refusal;
- the DB-less rebuild is `conflict` in both store orders.

The two genuine-fork tests (fork at the head generation) keep the member-level assertions unchanged.

### I2: EIO opening the catalog reported as `candidate_invalid` (production fix, `catalog.c`)

An EIO while reading `okdisk.db` was reported as `candidate_invalid` ("database schema version unsupported or unreadable"), exit 6, HTTP **409**. That is a false, non-retryable verdict that the catalog is invalid, which points the operator at rebuild/promote. Two cases triggered it:

- an EIO reading the database itself;
- an EIO while SQLite rolls back a hot journal: reading the journal, or writing the database.

It is the same class of error the journal fix removed for `SQLITE_READONLY_ROLLBACK`. A media error took the path that fix did not cover.

**Fix.** `ctx_open` classifies a failed schema read by SQLite result:

- `IOERR`, `CANTOPEN`, `NOMEM` → `io_error`;
- `CORRUPT`, `NOTADB` → `corrupt`;
- `FULL` → `no_space`;
- `BUSY`, `LOCKED` → `locked`.

`candidate_invalid` is kept only for a readable catalog with an unsupported schema version.

The rollback failure keeps the journal byte-identical, and SQLite's own rollback completes on the next open once the read succeeds.

### I3: a failed catalog read treated as "absent" (production fix, `catalog.c`, `ops.c`, `maint.c`)

Several SQLite scans stopped on `sqlite3_step() != SQLITE_ROW` without telling an error from the end of the rows. This is the "scan error counted as empty" class that the F5 fix removed for entries. It survived in the paths below. A single transient EIO on `okdisk.db` (shim, `DFAULT_COUNT=1`) gave the following:

| path | wrong answer before |
| --- | --- |
| `db_load_stores` (every command) | `status` answered `ok:true` with `stores:[]` (and `dirs:[]`): an empty catalog |
| `dir_load` (`dirs` row) | `list` / `get` / `put` of an existing directory gave `not_found` "directory not found" (HTTP 404) |
| `dir_load` (`members`, `pending` rows) | short member list; an in-doubt decision silently missing from the loaded directory |
| `put` idempotency lookup | **a same-key retry was applied again as a new generation** (generation 6 instead of `replayed:true` at 5), which breaks the exactly-once retry contract |
| `status` / `check` / cleanup prepare scan | a directory whose row could not be read was skipped |

**Fix.** A new `db_row()` returns row, done, or error. On error it sets `io_error` (or `corrupt` / `locked`). All the sites above now fail closed. A mutation build with I2 fixed but not I3 fails three interaction tests, which shows these tests exercise I3.

### I4: build warnings (production, guard only)

`snprintf` truncation is now checked:

- the trash entry path in `trash_purgeable`: an over-long path is not purged;
- the trash destination in `cleanup-apply`: the item is `skipped`;
- the promote backup path: `io_error`.

The build is warning-free. Behaviour changes only for paths at or over `PATH_MAX`.

### Not a defect: HTTP uncertainty headers

File downloads already carried `X-OKDisk-Degraded: 1` and `X-OKDisk-Latest-Unknown: 1` from the core's `degraded` / `latest_unknown`, but nothing tested them end to end. `service_test.py RealCoreUncertaintyTest` (real core, real HTTP) now checks the following. The service code was **not** changed.

| case | asserted |
| --- | --- |
| proven read | 200, exact bytes, neither header; the listing has `latest_unknown:false`, `index_verified:true`, `head_proven:true` |
| one member offline | 200, exact bytes, `X-OKDisk-Degraded: 1`, **no** `Latest-Unknown`: the other member proves the head |
| no member can prove the head (unlistable commits) | 200, exact bytes, a matching `X-Content-SHA256`, `X-OKDisk-Latest-Unknown: 1` and `X-OKDisk-Degraded: 1`. The listing has `latest_unknown:true`, `head_proven:false` and warning `currency_unproven`. A missing path gets **503 `replica_unavailable`** with `Retry-After`, never 404, and so does `DELETE`. `PUT` is refused. |
| `okdisk.db` replaced by an older copy (F1) | `GET` of a changed, deleted or missing file, and `list`, all get **409 `conflict`**; no stale bytes are served |

Negative control: a copy of the service with the `X-OKDisk-Latest-Unknown` line removed fails `test_unprovable_currency_is_signalled`.

The meaning of `latest_unknown` for clients is documented in the README ("HTTP LAN API") and in `FORMAT.md` §4a. In short:

- the bytes are always hash-verified;
- `latest_unknown` says the server could not prove that no newer acknowledged version or deletion exists;
- a provably stale catalog is refused, not flagged.

## 3. New interaction suite: `linux/tests/interaction_test.py` (`make interaction`, 11 tests)

The suite reuses the fault shim from the fault matrix and the calibrated real-SIGKILL points inside `put`'s two SQLite transactions from the journal suite. Every injected fault is checked to have fired.

`ProofEioTest`:

- **EIO on the head commit record of every member:**
  - reads are served only with `latest_unknown:true`, `head_proven:false` and `currency_unproven`, or refused;
  - a tombstoned path is never `not_found`;
  - `put`, `delete` and `preflight` are refused, and the store trees are unchanged.
- **EIO on one member only** (control): the other member proves the head, and the read is current.
- **Proof cache:** an EIO reading or `fstat`ing the cache, or an ENOSPC/EIO writing or creating it, costs a replay. It never causes a failure or a false pass.
- **STATE DB read sweep:** for `list`, `get` and `get` of a tombstone, every read of `okdisk.db` fails in turn, once (transient) and persistently. Each run either fails or returns the full exact truth:
  - never `candidate_invalid`;
  - never a short list;
  - never `not_found` for live data.
- **Idempotent replay sweep:** the same STATE DB sweep on a same-key retry never creates a new generation.
- **`status` / `check` sweep:** a result is never `ok` with a store or directory missing.
- **Cleanup:** an EIO on a member's commit record during `cleanup-plan` / `cleanup-apply` refuses before anything moves. Apply then works once the record reads again.

`JournalProofEioTest`, run at each kill point (decision and finalize transactions):

- **After the finalize transaction is rolled back** (in doubt), the decided record `G+1` is unreadable during the first read:
  - the journal is recovered (`catalog_recovered`);
  - the read is never claimed current;
  - `get` of the in-flight path is not `not_found`;
  - `put` is refused;
  - stores are unchanged;
  - `repair` then rolls forward, and the retry replays.
- **EIO reading the journal, or EIO/ENOSPC writing the DB, during SQLite's rollback:**
  - `status`, `get` and `put` all fail without `candidate_invalid` or `not_found`;
  - the journal is kept **byte-identical**;
  - once the fault clears, recovery completes, every acknowledged file reads back exactly, and the roll-forward/retry verifies.

Against the pristine `8d106a0` binary this suite gives `FAILED (failures=7)`. The mutation build with only I2 fixed gives `failures=3` (I3).

## 4. Gates (Makefile)

| target | what it runs |
| --- | --- |
| `make durability-fault` | the strict fault matrix, media, catalog-proof, interaction and (branch 014) maintenance-DB suites on a fresh `build/fault`. Every suite runs, and the exit is nonzero if any failed. |
| `make fault-matrix` / `media-fault` / `catalog-proof` / `interaction` / `maint-db-fault` | each suite alone |
| `make journal-recovery`, `make daemon-lifetime` | `DLIFE_ROUNDS` (default 12) |
| `make crash-matrix` | the full exhaustive crash matrix, `CRASH_REPS` times (default 2) |
| `make durability-gate` | `make test` + all of the above, `GATE_REPS` times (default 1) |
| `make test-integration` | now also runs `RealCoreUncertaintyTest` |

`make durability-fault-report` (report-only) is unchanged and is still not a pass.

## 5. Results on the final build

The run used a snapshot of commit `7f00df0` (`git archive`, `make clean && make build`), built warning-free. `build/okdiskctl` and `build/fault/okdiskctl` are byte-identical: sha256 `2d141850…374f1`.

The command was `make durability-gate GATE_REPS=2 CRASH_REPS=2`: exit 0 in 517 s, `durability-gate: PASSED (2 repetition(s))`.

| suite | repetition 1 | repetition 2 |
| --- | --- | --- |
| `core_unit` + `core_cli_test` | OK (38) | OK (38) |
| `service_test.py` (fake CLI) | OK, 49 (5 skips: the real-core classes, which need `OKDISK_CLI`) | same |
| migration | OK, 31 (1 skip) | same |
| real core: `RealCoreIntegrationTest` + `RealCoreUncertaintyTest`, migration | OK (5), OK (1) | same |
| `durability_fault_test.py`, strict | OK (32) | OK (32) |
| `media_fault_test.py` | OK (27) | OK (27) |
| `catalog_proof_test.py`, strict | OK (36) | OK (36) |
| `interaction_test.py` | OK (11) | OK (11) |
| `journal_recovery_test.py` | OK (12) | OK (12) |
| `daemon_lifetime_test.py` (12 rounds) | OK (15) | OK (15) |
| `durability_crash_test.py`, full, ×2 | OK, OK | OK, OK |

That makes **4 full crash-matrix runs** on the final build: 72 sweeps, 8,604 crash points, **0 violations**. With the 2 runs on the pristine merge, the crash matrix passed 6 of 6 times.

Skips: the 5 service skips and the 1 migration skip are the real-core tests, which run in `test-integration` in the same gate. No durability suite skips: they fail on missing prerequisites.

Additional runs on the final code are recorded in §6.

## 6. Additional evidence on the final build

- **Short HTTP soak on this build.** This is not the 30-minute run, and `HTTP-SOAK.md` is not modified. The run used a private copy of the final `okdiskctl` (sha256 `2d141850…374f1`) and the soak harness from the same snapshot:

  `durability_http_soak.py --duration 300 --epoch-seconds 100 --event-interval 15 --cleanup-interval 30 --seed integ013`

  Result: **`PASS`**, exit 0, with 301 s workload-active, 16,787 requests and `integrity_mismatches: 0`. It covered 3 epochs and these events:
  - 3 graceful restarts;
  - 1 daemon-only SIGKILL and 1 process-group SIGKILL;
  - 4 store absences;
  - 5 cleanups.

  Every epoch's DB-less rebuild and promote matched the oracle. The soak covers the I2–I4 production changes only at this short length. The 30-minute run was not repeated on this build.
- **Sanitizers.** The build was `BUILD=build/fault-asan OPT="-O1 -g"` with `EXTRA_CFLAGS="-fsanitize=address,undefined -fno-omit-frame-pointer -fno-sanitize-recover=undefined"`, run with `ASAN_OPTIONS=verify_asan_link_order=0:detect_leaks=0:halt_on_error=1` and `UBSAN_OPTIONS=halt_on_error=1`. These suites all passed with no sanitizer report:
  - `interaction_test` 11;
  - `catalog_proof_test` 36;
  - `media_fault_test` 27;
  - `durability_fault_test` 32;
  - `journal_recovery_test` 12;
  - `core_cli_test` 38.

  Two harness changes made this possible. `journal_recovery_test.py`'s `Lab.env()` and the interaction suite's fault environment now pass `ASAN_OPTIONS` / `UBSAN_OPTIONS` through. Without that, the preloaded shim makes an ASan binary exit before running. Nothing else in those tests changed. They were re-run on the release build afterwards: OK.
- **Negative controls:**
  - The interaction suite gives `failures=7` on the pristine `8d106a0` binary, and `failures=3` on a mutation with only I2 fixed.
  - `RealCoreUncertaintyTest` fails with the `X-OKDisk-Latest-Unknown` header removed.
  - The updated media fork test passes only with top-level `conflict` and refused reads.

## 7. Limitations (what this evidence does not show)

- **No hardware validation.** Every fault is injected in software:
  - EIO, ENOSPC and EDQUOT come from an `LD_PRELOAD` shim on selected file descriptors;
  - crashes are `SIGKILL`s at syscall boundaries or `_exit` failpoints;
  - bitrot, rollbacks and lost writes are edited files.

  Nothing here was run against a failing disk, USB enclosure, controller, SMR drive, network or FUSE filesystem, or a device that ignores flushes.
- **No power-loss simulation.** Killing a process never drops data that was written but not yet fsynced. Durability across power loss rests on `fsync` / `synchronous=FULL` and on the filesystem and device honouring them (`FORMAT.md` §9).
- **One host, one kernel, one filesystem type** (tmpfs/ext4 scratch under `/tmp`), one SQLite version.
- **The shim does not cover directory listing errors** (`getdents`). Listing failures were tested with permissions (`EACCES`), not EIO.
- **Currency is proven only from reachable stores.** A catalog and every member rolled back together are indistinguishable from current.
- **The 30-minute HTTP soak** (`HTTP-SOAK.md`) was run by a separate tester against `8d106a0`. That report is not modified here. It does **not** cover the I2–I4 production changes of branch 013, which touch every CLI call (catalog open, store and directory load). The short soak on the 013 build is in §6. *Superseded:* a full 30-minute soak on the final branch 014 code is in §8.5.
- ~~Some SQLite scans still do not tell an error from the end of the rows~~ (`mkdir`, `rebalance`, `repair`, cleanup, `rebuild` / `promote`). *Closed on branch 014:* §8. What remains open is listed in §8.6.

## 8. Branch 014: maintenance paths fail closed on catalog database errors

Base: v2 `f7d4738c`. Production change: commit `7a11166` (`catalog.c`, `ops.c`, `maint.c`, `proof.c`,
`rebuild.c`, `okd.h`), plus the new suite and its Makefile target. Targeted release hardening, no new
features. Every run below used throwaway `mkdtemp` directories as a non-root user, with no mounts and
no privileged operations.

### 8.1 I5: unchecked SQLite results in the maintenance commands (production fix)

Each of these treated a failed `sqlite3_prepare_v2()` / `sqlite3_step()` as "no row" or "done", or
ignored a failed update. The fix uses `db_row()` (row / done / error) or checks the step result, and
reports the SQLite error class (`io_error`, `no_space`, `locked`, `corrupt`). A genuine "no row"
keeps its meaning.

| path | wrong answer before (shown by the suite in §8.3 on `f7d4738c`) |
| --- | --- |
| `mkdir` placement count | an unreadable count became load 0: **a different placement** (`[s0, s2]` instead of `[s2, s0]`) |
| `mkdir` duplicate-name check | an unreadable check counted as "no duplicate" (the UNIQUE constraint still caught it) |
| `repair`: active-rebalance check | **repair ran during a frozen rebalance** and answered `ok:true` |
| `repair`: live-object list | **`complete:true` with the lost object not restored**; could also mark the directory `ok` |
| `repair`: retired list, fence update, state update | a retired store left unfenced with `ok:true`; `retired_fenced` counted even when the row update failed |
| `repair` / `rebalance`: pending decision, dir reload | an unreadable pending row or dir row read as "nothing pending"; after a cutover decision this could mark the transition `done` without publishing it |
| `rebalance`: active transition | read as "no transition" |
| `rebalance`: staging list | **cut over to a new store holding none of the live objects** (`objects_staged: 0`, `ok:true`) |
| `rebalance`: retired-fence update after the commit | ignored; now the warning `retired_fence_not_recorded` (repair records it) |
| cleanup gate | `refused` ("catalog state unreadable", "failed integrity_check", "orphan-row scan failed") for a read error; a directory row error as `refused` |
| `cleanup-apply` plan lookup | **`plan_invalid` "unknown plan"** for an existing plan |
| cleanup fingerprint | computed from a partial scan; now never computed partially |
| `cleanup-apply` applied-state update | ignored; now `plan_recorded:false` + warning `plan_state_not_recorded` (the moves stand; a re-apply moves nothing) |
| `rebuild` (whole candidate build) | every prepare, step and meta write unchecked: a candidate missing rows or carrying a wrong state (`ok` instead of `partial`) could be published; a failed open left `*.building` behind |
| `promote` | an unreadable live count read as "live DB unreadable" (**backed up and replaced**, and the in-doubt / regression checks skipped); an unreadable in-doubt count read as 0; an early end of the live-head loop or of any validation scan **passed**; candidate read errors reported as `candidate_invalid` |
| `db_meta_get` | absent and unreadable were the same; a failed read of `kind` defaulted to **`authoritative`** |
| `proof_store_newer` (`pending_hash`) | an unreadable pending row turned the catalog's own in-doubt record into "newer history" (`conflict`) |
| `db_apply_record` head read | an unreadable head folded as head 0 (`conflict`) |

Two post-commit updates deliberately stay warnings: the rebalance fence bookkeeping and the cleanup
plan state. The data change is durable at that point. Failing the command would misreport a committed
operation, and in both cases the next `repair` / re-apply is idempotent.

### 8.2 I6: SQLite reports an EIO page read as "database disk image is malformed"

SQLite 3.54.1's unix VFS returns `SQLITE_IOERR_CORRUPTFS` for an `EIO` from `pread`. The b-tree layer
then reports the page as `SQLITE_CORRUPT`. So a single transient media error on `okdisk.db` read as a
**damaged database** (`corrupt`), and in `promote` it selected the "live database damaged → back up
and replace" path.

The core now asks the VFS for the last OS error on the database file
(`SQLITE_FCNTL_LAST_ERRNO`). `CORRUPT` / `NOTADB` with an OS error recorded is reported as `io_error`,
with the errno in the message. The same applies to `integrity_check` rows produced by unreadable
pages: the check could not run, so it is not a verdict. `corrupt` remains for damage with no OS error
behind it.

### 8.3 New suite: `linux/tests/maint_db_fault_test.py` (`make maint-db-fault`, 13 tests)

It is part of `make durability-fault` and therefore of `make durability-gate`. It reuses the fault
shim and the journal suite's lab (two stores, R=2, two live files, one tombstone).

For each command, a calibration run under `DFAULT_DRYRUN` counts every eligible call on the catalog
database (`okdisk.db*`, the staged `okdisk.db.promote`, or the rebuild candidate `cand.db*`). The
suite then fails call *k* for **every** *k*: once (transient) and from *k* on (persistent), each on a
fresh lab. The faults are read `EIO`, write `EIO`, write `ENOSPC` and fsync `EIO`, except where a
command does no catalog writes. Every run whose fault fired is judged:

- a failure is `io_error` / `no_space` / `locked`, or `in_doubt` once a decision is durable. It is
  never `exists`, `not_found`, `plan_invalid`, `frozen`, `conflict`, `corrupt`,
  `candidate_invalid`, `regression_refused`, `refused` or `internal`, unless that verdict is the
  fixture's truth;
- a failure moves nothing it must not move (store trees, the live DB file hash, no published
  candidate, no `.building` file), and a fault-free rerun converges (`repair` / `rebalance` /
  `cleanup-apply` / `promote`);
- a success is the full truth:
  - `mkdir`: the same placement;
  - `repair` `complete`: the object really restored and `check` healthy;
  - `rebalance`: the new store holds every live object;
  - `cleanup-plan`: the same items as a fault-free plan;
  - `cleanup-apply`: exactly the plan moved;
  - `rebuild`: candidate tables row-identical to a clean build, including the `partial` state;
  - `promote`: the live DB equals the candidate, every file reads back exactly, `check` healthy.

Fixtures and the genuine "no row" controls (each asserted fault-free first):

| test | fixture / control |
| --- | --- |
| `test_placement_and_duplicate_check_never_guess` | 3 stores, `mkdir new 2` must place on `[s2, s0]`; `mkdir docs` is `exists` |
| `test_duplicate_name_is_never_created` | `mkdir docs 2` under faults: never created, `exists` stays the truth |
| `test_repair_never_reports_an_unrepaired_member_complete` | s1 lost an object |
| `test_repair_never_runs_during_a_rebalance` | rebalance killed after its freeze (`OKDISK_CRASH=rebalance_after_freeze`); control: `frozen` |
| `test_retired_fence_is_recorded_only_when_written` | rebalance with the old store unplugged, store returned; repair must fence and record it |
| `test_rebalance_never_cuts_over_to_an_incomplete_copy` | rebalance s1 → s2 |
| `test_cleanup_plan`, `test_cleanup_apply` | a superseded object and a tombstone are garbage; control: unknown plan is `plan_invalid` |
| `test_rebuild_complete`, `test_rebuild_partial` | rebuild from both stores (`ok`) / from s0 only (`partial`) |
| `test_promote_valid_candidate` | a complete, current candidate |
| `test_promote_stale_candidate_never_installs` | live catalog advanced after the rebuild; control: `regression_refused` |
| `test_promote_never_discards_a_live_in_doubt_decision` | `put` killed after its decision (`OKDISK_CRASH=after_pending`); control: `refused` |

One repetition calibrates **1,446 fault points** and judges **2,598 faulted runs**. Each fired fault
is checked in the shim's log. In the gate (`DFAULT_STRICT=1`) the suite refuses its two local-only
options:

- `MAINT_STRIDE` (sampling);
- `MAINT_ACCEPT_CORRUPT` (negative control aid, below).

### 8.4 Negative controls (pre-fix `f7d4738c`, built from `git archive`)

- Strict: `FAILED (failures=12)` of 13. Most first fail on `corrupt` for an EIO (I6), or
  `candidate_invalid` "cannot open candidate".
- Semantic (`MAINT_ACCEPT_CORRUPT=1`, which accepts `corrupt` as a DB error, so only the invariants
  judge): `FAILED (failures=11)`. The first failure of each:
  - **`rebalance` `ok:true` with `objects_staged: 0`** (new store lacks the live objects);
  - **`repair` `complete:true` without restoring the lost object**;
  - **`repair` `ok:true` during a frozen rebalance**;
  - `repair` `ok:true` with the returned retired store left unfenced (`retired_fenced: 0`);
  - a different `mkdir` placement;
  - `cleanup-apply` `plan_invalid` for an existing plan;
  - `cleanup-plan` `refused` ("catalog state unreadable");
  - `rebuild` leaving `cand.db.building` behind after a failed open (both rebuild tests);
  - `promote` `candidate_invalid` for an EIO (both promote tests that use a valid candidate).
- The 2 tests that pass on `f7d4738c` are the controls whose outcome the old code already got right
  by other means:
  - the duplicate name is caught by the UNIQUE constraint;
  - the stale candidate is caught by `validate_index` when the regression check is skipped.

### 8.5 Results on the final build (production code `7a11166`)

The build is a `git archive` snapshot of `7a11166`, built with `make clean && make build` plus
`build/fault`. It is warning-free. `build/okdiskctl` and `build/fault/okdiskctl` are byte-identical:
sha256 `965de86f06586e53bac1e6e7cea3b4798fc6e2ab24d09c501475d6623641458a`. The soak used a private
copy of this binary. The soak and the gate ran **concurrently** on the same frozen code, from
separate throwaway roots: the gate in `mkdtemp` dirs under `/tmp`, the soak under `/var/tmp`. No
production code changed after the snapshot; this documentation is the only later change.

**Gate:** `make durability-gate GATE_REPS=2 CRASH_REPS=2`, run in the snapshot. It exited 0 in
601.8 s (12:43:05–12:53:07 +05:30), printing `durability-gate: PASSED (2 repetition(s))`.

| suite | repetition 1 | repetition 2 |
| --- | --- | --- |
| `core_unit` + `core_cli_test` | OK (38) | OK (38) |
| `service_test.py` (fake CLI) | OK, 49 (5 skips: real-core classes) | same |
| migration | OK, 31 (1 skip) | same |
| real core: `RealCoreIntegrationTest` + `RealCoreUncertaintyTest`, migration | OK (5), OK (1) | same |
| `durability_fault_test.py`, strict | OK (32) | OK (32) |
| `media_fault_test.py` | OK (27) | OK (27) |
| `catalog_proof_test.py`, strict | OK (36) | OK (36) |
| `interaction_test.py` | OK (11) | OK (11) |
| **`maint_db_fault_test.py`** (new) | OK (13), 41.8 s | OK (13), 42.3 s |
| `journal_recovery_test.py` | OK (12) | OK (12) |
| `daemon_lifetime_test.py` (12 rounds) | OK (15) | OK (15) |
| `durability_crash_test.py`, full (`OKDCS_STRIDE=1`), ×2 | OK, OK | OK, OK |

That makes **4 full crash-matrix runs** on this build: 72 sweeps, 8,604 crash points, **0 violations**.
The skips are the same as in §5: the real-core tests, which run in `test-integration` in the same
gate.

**30-minute real HTTP oracle soak** (`HTTP-SOAK.md` harness from the same snapshot; real `okdiskd`
over loopback HTTP driving the real CLI):

    python3 -I linux/tests/durability_http_soak.py --cli <private copy of the final okdiskctl> \
        --duration 1800 --seed integ014 --root-parent /var/tmp --keep-run-dir

- Defaults otherwise, including the documented disk bounds:
  - `--disk-rotate` 320 MiB and `--disk-hard` 480 MiB (the harness refuses 512 MiB or more);
  - `--min-free` 4 GiB;
  - 4 workers, at most 60 ops/s, at most 1.5 MiB/s upload, 4 MiB `max_upload_bytes`.
- `/var/tmp` is ext4 (disk-backed), with 191.9 GiB free at minimum during the run.
- Result: **`PASS`**, exit 0.
  - **1,800.2 s workload-active**, 2,014.4 s wall (12:43:03–13:16:38 +05:30);
  - 89,817 requests (49.9/s active), 2,959 MiB up, 9,034 MiB down;
  - `integrity_mismatches: 0`, `anomalies: []`, disk peak 250.3 MiB.
- Coverage: 4 epochs.
  - Chaos events: 8 graceful restarts, 3 daemon `SIGKILL`s and 5 process-group `SIGKILL`s (each
    with a CLI child in flight), 12 store absences.
  - Uncertain operations resolved: 18 of 18 uncertain puts and 1 of 1 uncertain delete.
  - Cleanup: 103 janitor cleanups (71,107 items moved, 321 purged, 0 skipped) and 8 under load.
  - Verification: 672 idempotent replays verified, 2,429 degraded reads verified, 36 sweeps
    (7,863 files and 1,307 tombstones verified).
  - Each epoch's DB-less full rebuild **and promote** matched the oracle (4 of 4), plus 12 partial
    rebuilds and 8 live-DB/oracle row comparisons.
- The run directory `/var/tmp/okdisk-http-soak-rghfjjh4` (13 MiB) keeps `soak.log`,
  `summary.json` and `oracle-journal.jsonl`. It is throwaway and can be deleted.

This is the first 30-minute soak on code that contains the I2–I6 production changes. The earlier
soaks are kept as earlier evidence and are not modified here:

- `HTTP-SOAK.md`: 30 min against `8d106a0`;
- §6: 5 min against `7f00df0`;
- `POSTFIX-SOAK.md`: maintained by another worker and not part of this branch.

### 8.6 Limitations of the branch 014 evidence

Everything in §7 still applies, apart from the two items marked closed or superseded there. In
addition:

- **SQLite caches pages within a transaction.** The rebuild sweep therefore sees only the 9 reads
  of the candidate that SQLite actually makes (its writes and fsyncs are swept fully: 101 and 11
  points). A read failure that SQLite never issues on this host, page size or cache size is not
  exercised.
- **The EIO classification (I6) relies on `SQLITE_FCNTL_LAST_ERRNO`.** That value is per process
  and sticky. Once an OS error was seen on the database file, genuine damage found later in the
  same CLI process is reported as `io_error` (retry), not `corrupt`. This is the safe direction,
  since a CLI process runs one command. The classification only covers the main database file, not
  the journal.
- **Post-commit bookkeeping is reported, not failed.** If the update fails after the assignment
  commit, `rebalance` answers `ok` with `retired_fence_not_recorded`. If the update fails after the
  moves, `cleanup-apply` answers `ok` with `plan_recorded:false`. Both are idempotent to finish
  (`repair` / re-apply), and both are asserted by the suite.
- **`promote` replacement rules.**
  - A live database that SQLite reports damaged with no OS error behind it is still backed up and
    replaced (unchanged contract).
  - A live database that is damaged only part-way through its directory list is now refused
    (`corrupt`, move it aside), because the regression check could not complete.
  - Any other read error refuses.
- **Write `ENOSPC` is not always `no_space`.** During `promote`'s staging copy it is reported as
  `io_error` (`copy_file_durable`), and a few rebuild commit paths show `io_error` too (SQLite's own
  mapping). It is never a false verdict, but the error class is less specific.
- **The negative control stops at the first violated invariant per test.** The pre-fix promote
  paths that replaced a live catalog on an unreadable count are fixed by code inspection and covered
  by the fixed-build sweep (`test_promote_never_discards_a_live_in_doubt_decision`, 0 failures). On
  `f7d4738c` the promote tests fail earlier, on `candidate_invalid`.
- **One soak, one seed, one host** (Linux 7.3.6, ext4, SQLite 3.54.1). The soak ran concurrently
  with the gate on the same 24-core host, which adds CPU contention to both. The soak's own pacing
  bounds were met: 49.9 requests/s active against a 60 ops/s cap.

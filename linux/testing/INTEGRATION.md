# Integration of the v2 durability fixes (v2 `8d106a0` → branch 013)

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

The meaning of `latest_unknown` for clients is documented in the README ("Read uncertainty") and in `FORMAT.md` §4a. In short:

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
| `make durability-fault` | the strict fault matrix, media, catalog-proof and interaction suites on a fresh `build/fault`. Every suite runs, and the exit is nonzero if any failed. |
| `make fault-matrix` / `media-fault` / `catalog-proof` / `interaction` | each suite alone |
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
- **The 30-minute HTTP soak** (`HTTP-SOAK.md`) was run by a separate tester against `8d106a0`. That report is not modified here. It does **not** cover the I2–I4 production changes on this branch, which touch every CLI call (catalog open, store and directory load). The short soak on this build is in §6.
- **Some SQLite scans still do not tell an error from the end of the rows:**
  - `mkdir`'s duplicate-name check and placement count;
  - `rebalance`'s transition lookup;
  - parts of `repair` and of cleanup's helpers;
  - `rebuild` / `promote`, which work on candidates.

  The read, write, `status` and `check` paths that answer clients were fixed (I3). Most of the remaining paths run behind the proof or cleanup gate, but they were not swept with the shim. They are candidates for the same `db_row()` treatment.

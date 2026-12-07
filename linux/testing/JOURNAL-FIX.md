# Hot-journal recovery (CRASH.md F1) and daemon shutdown races

> **Later change:** the legacy macOS backup migration helper (`linux/migration/`, `MIGRATION.md`) and its tests were removed from the tree, so `make test` no longer runs a migration suite. The `migration` counts recorded below are historical results from the builds named here.

This change fixes two problems:

1. **F1 from `CRASH.md`.** After a writer was killed inside a SQLite transaction, read-only commands failed with a false `candidate_invalid`, and the service returned a false, non-retryable **409**.
2. **Daemon lifetime races.** These include a shutdown hang that was reproduced under load.

Production files changed:
- `linux/core/catalog.c` (live-catalog open and recovery only);
- `linux/service/okdiskd.py`, `okdisk_service/daemon.py`, `httpbase.py`, `listener.py` and `jobs.py` (lifetime);
- a small hook in `userapi.py` (cutting off an upload body during shutdown).

New tests: `linux/tests/journal_recovery_test.py` and `linux/tests/daemon_lifetime_test.py`.

Not changed: media/errno handling, catalog proof, cleanup, rebuild/promote, `FORMAT.md`. `CRASH.md` was not edited either (it is owned by the crash-suite work); its status was updated at integration.

> **Status at integration (v2 `8d106a0` + integration branch 013, see [`INTEGRATION.md`](INTEGRATION.md)):** merged into v2 with the media and catalog-proof fixes. `journal_recovery_test.py` (12) and `daemon_lifetime_test.py` (15) pass on the combined build, and the full crash matrix passes there in every repetition. The `make durability-fault` row in §3 ("FAILED (failures=5)") is historical; those blockers were fixed by `MEDIA-FIX.md` and `CATALOG-FIX.md`. Integration found one gap next to this fix: an **EIO** while SQLite rolls back the hot journal (reading the journal, or writing the DB) was still reported as `candidate_invalid` (HTTP 409). It is now `io_error`, the journal is kept byte-identical, and recovery completes once the read succeeds (`interaction_test.py JournalProofEioTest`). Targets: `make journal-recovery`, `make daemon-lifetime`.

## 1. Hot-journal recovery of the live catalog

### Cause (confirmed)

- The catalog uses `journal_mode=DELETE`.
- A process killed between the moment `okdisk.db-journal` becomes hot and its unlink leaves that journal behind.
- `status`, `get`, `list`, `preflight` and `check` open the DB with `SQLITE_OPEN_READONLY`. SQLite then fails the first read with `SQLITE_READONLY_ROLLBACK`.
- `ctx_open` reported that failure as `candidate_invalid` (exit 6, HTTP 409).

### Fix (`ctx_open` / `recover_hot_journal` in `catalog.c`)

1. After a read-only open, the schema is probed. Only the extended code **`SQLITE_READONLY_ROLLBACK`** starts recovery. Any other failure (corrupt, not a database, I/O) takes the unchanged error path.
2. The shared state lock is released and the state lock is taken **exclusively**. This uses the same `OKDISK_LOCK_TIMEOUT_MS` polling as before; on timeout the result is `locked`, exit 4, HTTP 503.
   - Every okdisk writer holds this lock exclusively for its whole run. A hot journal seen under the shared lock therefore always belongs to a dead process.
   - Readers never wait for an exclusive lock while still holding a shared one, so concurrent readers cannot deadlock.
3. Under the exclusive lock, the **live path is re-probed** read-only.
   - If another process already recovered it, or a writer's read-write open rolled it back, nothing is done.
   - If the error is now different, the normal path reports it.
4. Guards run before anything can be written. Each one refuses without writing:
   - the DB and the journal must be regular files with exactly one link: lstat, no symlinks, no hard links. A hard link would let the rollback modify another path too. Otherwise: `unsafe_path`.
   - the DB must start with the `SQLite format 3\0` header. Otherwise: `corrupt`.
   - the DB file and the STATE directory must be writable. Otherwise: `io_error` with "…cannot be rolled back: … not writable".
5. A short-lived connection is opened with `SQLITE_OPEN_READWRITE | SQLITE_OPEN_NOFOLLOW`: no CREATE and no PRAGMAs. If SQLite opened it read-only anyway (`sqlite3_db_readonly`), recovery is refused.
6. That connection reads the schema. **SQLite performs its own hot-journal rollback** under its own file locks and deletes the journal itself. okdisk never deletes or edits the journal.
7. The lock goes back to shared (the lock mode the caller asked for) and the catalog is reopened read-only.
   - The loop is bounded: after 3 recoveries in a row, the result is `locked` ("retry later").
   - The command's output carries the warning `catalog_recovered`.

**Scope.** This applies only to `c->db_path` in the STATE given to `ctx_open`. `rebuild` candidates, `CANDIDATE.building` and the promote copies are opened elsewhere and are never touched.

Read-write commands were already correct, because SQLite rolls back on a read-write open; they are unchanged.

### Semantics after recovery

- The rollback restores the catalog as it was before the interrupted transaction.
- The decision (`pending`) transaction:
  - if killed before its journal unlink, the operation did not happen;
  - the directory is `ok` at G and stays writable;
  - a retry with the same key applies it once.
- The finalize transaction:
  - the decision is durable, so the directory is `in_doubt` at G;
  - reads are served;
  - writes are fenced (`preflight` and `put` return `in_doubt`, exit 5, HTTP 503 with `Retry-After`);
  - `repair` rolls forward, and the retry returns `replayed`.

  This is unchanged by-design behaviour (`FORMAT.md` §4): an in-doubt directory needs `repair`. The service does not repair automatically.
- **Killed right after the first journal `fdatasync`** (header written, no page changed yet): SQLite does not consider the journal hot. Read-only access works without recovery and the stale journal stays until the next read-write open. The tests assert this explicitly.

### Limit (by design)

The header guard refuses to touch a file that is not SQLite. Corruption *inside* pages that the hot journal also covers is overwritten by those journal pages: that is SQLite's rollback, which any read-write command (`repair`, `put`) would have done anyway. Pages the journal does not cover are not written.

## 2. Daemon lifetime

### Findings

| # | finding | evidence |
| --- | --- | --- |
| D1 | **Shutdown hang under load.** `SIGTERM` is sent while about 12 clients run PUT/list/admin-status. The process never exits: the main thread stays blocked in `stop.wait()` (`threading.Event.wait()` without a timeout, `daemon.py` line 76), and the handler's `shutting down` log line never appears. | Observed with a `faulthandler` stack dump (all-threads dump; "Current thread … `threading.py:369 wait` ← `threading.py:671 wait` ← `daemon.py:76 main`"). Seen in 2 of 15 rounds of an ad-hoc probe, and in 3 of 12 rounds of `SigtermUnderLoadTest` on the old code. Python 3.14.10. |
| D2 | **Lost acknowledgement on graceful stop.** `SIGTERM` during an in-flight `PUT`: the daemon exited at once. The client got `RemoteDisconnected` and no response, while the orphaned `okdiskctl` child completed the write. Old code under load: 84 uncertain client outcomes in 12 rounds, and orphaned CLI children in 10 of 12 rounds. | Probe and negative control (§3) |
| D3 | **Early `SIGTERM` was fatal.** The handlers were installed only after service setup, admin bind and listener start. A `SIGTERM` in the first ~30 ms killed the process with the default action (rc −15) mid-setup. | Probe: every delay ≤30 ms gave −15 |
| D4 | A **running maintenance job** (`check`, `repair`, …) was abandoned at shutdown. Its CLI child was orphaned. | Probe |

**What we cannot confirm about the earlier soak runs.** The records of the "early shutdown" problems in two earlier runs were not preserved. `HTTP-SOAK.md` lists no daemon bug. Its graceful restarts quiesce the load before `SIGTERM`, which avoids D2 and makes D1 less likely. D1 is a reproduced mechanism that fits a hang at shutdown. That it caused those two runs is **inferred, not shown**.

The root cause of D1 inside CPython is also inferred: a signal that does not wake the main thread's untimed lock wait. The observable fact is only the stack above. The fix does not depend on the exact cause.

### Fix

- **Handler.** `okdiskd.py` installs its SIGTERM/SIGINT handlers before any service import. `main()` installs them again before argument parsing. The handler only appends to a list: no locks, and no `Event.set()`.
- **Main loop.** The main thread polls with `time.sleep(0.2)` instead of blocking without a timeout. A received signal is therefore acted on within 0.2 s (D1).
- **Signal during start-up.** Setup completes, the user listener is not started, and the daemon goes straight to the orderly shutdown and exits 0 (D3).
- **Bounded drain** (`drain()` in `daemon.py`), sketched below. It is bounded by `--shutdown-grace` (default 30 s) (D2, D4).
  1. New jobs are refused.
  2. The admin and user servers stop accepting. Their listening sockets are closed, so new connections are refused at once instead of queueing.
  3. Requests whose request line was read before the drain run to completion and get their response.
  4. Requests that arrive on existing keep-alive connections are refused with `503 shutting_down` (with `Retry-After` and `Connection: close`). Idle keep-alive connections do not delay the exit.
  5. Uploads still **receiving their body** are cut off, since nothing is stored yet. On plain HTTP the read side is shut down and the client gets `503 shutting_down`. On TLS the whole connection is closed, because a TLS record cut mid-read cannot carry a response: the client sees the connection end, and the upload was not applied.

     The cut is atomic with the start of the put. Under one lock, the handler either has already marked its body complete, in which case its put runs and the drain waits for its response, or it is cut, in which case the put never starts.
  6. Requests still running on a **retired** user listener are awaited as well. A listener is retired when it is rebound or disabled through the admin API.
  7. A running job is waited for.
  8. The user listener cannot be restarted while shutting down: `apply` returns `shutting_down`, and `start_from_config` does nothing.
- **Exit codes.**
  - 0: everything drained.
  - 1: the grace period expired, or a **second signal** skipped the drain. Signals are counted from the first one, so a second signal that arrived within the same 0.2 s poll also counts. A warning `shutdown: abandoning N in-flight request(s) [and running job …]` is logged. The process then leaves with `os._exit` after flushing the logs, so interpreter finalisation cannot deadlock or abort on locks held by the abandoned threads.
  - Abandoned `okdiskctl` children run to completion on their own. The core is crash-safe, so a same-key retry replays their write.

### Remaining limit

A signal that arrives in the ~5 ms before the Python interpreter runs `okdiskd.py` still gets the default action (rc −15). After the fix, the probe shows −15 only at 0 and 5 ms after spawn; before the fix it was every delay up to 30 ms. Nothing has been set up at that point. A supervisor should treat −15 at that stage as a normal stop.

## 3. Results

Host: 24-core Linux 7.3, Python 3.14.10, SQLite 3.54.1. Build: `make -f linux/core.mk core`.

### Full crash suite (`durability_crash_test.py`, unmodified)

```
OKDISK_CLI=build/okdiskctl python3 -I linux/tests/durability_crash_test.py
```

| | result | F1 violations |
| --- | --- | --- |
| before (HEAD `1bcff79`) | `FAILED (failures=9)` | sigkill_put_new 34, sigkill_put_overwrite 34, sigkill_delete 30, sigkill_mkdir 38, sigkill_rebalance 82, dbless_repair 10, daemon 20, acknowledged_history 2, minimal_repro_F1 5 |
| after, runs 1/2/3 + final code | `Ran 21 tests … OK`, rc 0, 73.5 / 74.7 / 77.1 / 75.6 s | **0** in every sweep (2,121 crash points per run) |

Outcome classes after the fix:
- `applied_after_readonly_refusal` is gone. Those points now appear as `rolled_forward`, for example `sigkill_put_new`: not_applied 109, rolled_forward 114, committed 1.
- `daemon` is `applied_on_retry 6, in_doubt_repaired_replayed 6, replayed 6`. Previously 4 of these were `operator_repaired` after a 409.

### New: `journal_recovery_test.py` (12 tests, about 4.5 s; repeated, all OK)

```
OKDISK_CLI=build/okdiskctl python3 -I linux/tests/journal_recovery_test.py -v
```

Each scenario uses a real SIGKILL from `durability_crash_shim.c`. The kill points inside `put`'s two transactions are calibrated per run: decision journal sync, decision DB write, decision before unlink, finalize journal sync, finalize DB write, finalize before unlink.

- `ReadOnlyFirstCommandTest`:
  - each of `status`, `list`, `get`, `get` of the in-flight path, `preflight` and `check` runs as the **first** command after the kill, at three points;
  - it succeeds, or returns `in_doubt`/`not_found` where that is correct, and is never `candidate_invalid`;
  - it carries `catalog_recovered`; the journal is gone; `PRAGMA integrity_check` is `ok`; every acknowledged file reads back exactly; a second `status` has no warning;
  - then the roll-forward or the not-applied retry is verified, and `check` is healthy.
  - Every point of both transactions is also checked.
- `ConcurrentProcessesTest`:
  - 4 points × 3 repetitions; each time 14 readers plus a `put` and a `delete` start together against one hot journal;
  - no `candidate_invalid`;
  - at most one `catalog_recovered` (SQLite rolled back exactly once);
  - the journal is gone and integrity is `ok`;
  - the generations equal the model; the interrupted put then applies once (undecided) or replays after repair (decided).
- `GuardsTest`. Each refusal was checked byte for byte (SHA-256 of the DB and the journal before and after):
  - a corrupt DB header with a hot journal gives `corrupt`, bytes unchanged;
  - a DB with mode 0444, or a STATE directory with mode 0500, gives `io_error` "not writable", bytes unchanged. Recovery works once the permissions are restored;
  - a symlinked journal gives `unsafe_path`, and the target is unchanged;
  - a hard-linked DB or journal gives `unsafe_path`, and all names are unchanged;
  - a candidate with its own hot journal stays byte-identical after reads and a refused `promote`;
  - a reader holding a shared lock makes recovery return `locked` (exit 4) with bytes unchanged, and recovery succeeds after the reader is gone;
  - a corrupt DB without a journal has unchanged behaviour (refused, no warning, bytes unchanged).
- `AdminlessHttpRecoveryTest`. The real daemon is started after the crash, so its first catalog access is a user-API read. **No admin API call** is made from that point (asserted):
  - 21 concurrent GETs return exact bytes, tombstones return 404, the listing matches;
  - the same-key retried PUT, ×3, returns `201` then `200 replayed` at G+1 when the operation was undecided, and `503 in_doubt` + `Retry-After` when it was decided. It is never 409.
  - For the decided case only, an admin `repair` then proves that nothing was lost (`200 replayed`).
  - A child-only variant kills the CLI while the daemon keeps serving.
- **Negative control:** the same file, run against a core built from HEAD's `catalog.c`, gives `FAILED (failures=41)`. The failures cover every read-only command, the concurrency cases, the guards and the HTTP cases.

### New: `daemon_lifetime_test.py` (15 tests; 12 rounds by default, `DLIFE_ROUNDS=40` about 67 s)

```
OKDISK_CLI=build/okdiskctl python3 -I linux/tests/daemon_lifetime_test.py -v
DLIFE_ROUNDS=40 OKDISK_CLI=build/okdiskctl python3 -I linux/tests/daemon_lifetime_test.py SigtermUnderLoadTest
```

- **Start-up signal.** SIGTERM and SIGINT are sent at 12 offsets (0–400 ms) after the launcher's handler is installed (taken from `SigCgt` in `/proc`). Every run exits 0 within 5 s with both ports closed and no children left. Each run reuses the same service dir and ports, which proves the flock and the sockets were released.
- **Drain.**
  - An in-flight PUT gets `201` before exit 0, over plain HTTP and over TLS.
  - A PUT still running on a retired listener (rebound or disabled) gets `201` before exit 0, with no child left.
  - A request on a kept-alive connection gets `503 shutting_down` with `Connection: close`, and new connections are refused.
  - Slow upload bodies are cut off over plain HTTP (503) and over TLS (connection closed, never plaintext), with exit 0 in under 3 s and nothing stored.
  - A running job is waited for.
  - An idle keep-alive connection does not delay the exit (under 1.5 s).
  - Grace expiry gives exit 1 in under 2.5 s with the "abandoning" warning; the orphaned CLI completes the write.
  - A second signal gives exit 1 in under 2 s, also when both signals land within one poll interval.
- **`SigtermUnderLoadTest`.** 10 concurrent workers send PUTs, user `list` requests and admin `status` requests, then SIGTERM arrives at a seeded random time. Every round must:
  - exit 0 in under 10 s;
  - close both ports;
  - leave no `okdiskctl` child;
  - log no "abandoning".

  At the end, every path's content equals its last acknowledged write, or a later write whose outcome was uncertain.
- **In-process checks:**
  - a drained listener cannot be re-applied or restarted, and a closed `JobManager` refuses new jobs;
  - `UploadCutAtomicityTest`: a socket is either cut (`body_received` is False, read side at EOF, a response can still be written) or completed (left alone by the drain), never both.
- **Negative controls:**
  - The signal-count and retired-listener tests fail against a copy of the code with the old counting (from drain entry) and without the retired list.

Results:

| run | rounds | hangs | exit ≠ 0 | orphaned CLI | PUT outcomes ok / uncertain |
| --- | --- | --- | --- | --- | --- |
| old daemon code (negative control; same test file), run 1 | 12 | **3** (`HANG` at 20 s) | 3 | most rounds | 21,811 / 84 |
| old daemon code, run 2 | 12 | **1** | 1 | 10 rounds | 8,144 / 79 |
| fixed, default | 12 | 0 | 0 | 0 | 2,519 / 2 |
| fixed, `DLIFE_ROUNDS=40` | 40 | 0 | 0 | 0 | 7,882 / 3 |
| fixed, final code, `DLIFE_ROUNDS=40` | 40 | 0 | 0 | 0 | 8,191 / 7 |
| ad-hoc probe (12 clients, random SIGTERM), fixed | 40 + 20 (final code) | 0 | 0 | — | — |

The remaining "uncertain" outcomes are connections the kernel had already queued when the listening socket closed. They were reset without ever being read, so they were never applied, and the oracle accepts them as uncertain.

The "refused" counts in the test output are dominated by workers that keep retrying against the closed port until they are stopped.

The old daemon also failed the drain tests: lost acknowledgement, orphaned job child, no `503 shutting_down`, no `--shutdown-grace`.

### Other suites (after the change)

| command | result |
| --- | --- |
| `make test` (core unit + CLI, service, migration, integration) | all OK (38, 45 with 1 skip, 31 with 1 skip, 1, 1) |
| `make durability-fault` (strict) | `FAILED (failures=5)`: the same 5 known blockers (F1 stale DB, F2, F3, F5 ×2) as on HEAD's core. The failing test sets are identical. |
| `DFAULT_STRICT=0 durability_fault_test.py` | `OK (skipped=5)` |
| `durability_crash_test.py DaemonCrashTest MinimalReproTest` (after the final service edits) | OK, `daemon` 0 violations |
| short HTTP soak `--duration 150 --epoch-seconds 75 --event-interval 10 --seed jfix1` (not the 30 min run) | **PASS**, 0 integrity mismatches, no anomalies. 150.0 s workload-active, 8,287 requests. 2 epochs, each ending in a graceful `SIGTERM` (exit 0 required) of the live daemon and of the fresh post-promote daemon. 2 daemon-only and 1 process-group SIGKILL with the CLI in flight, 4 absences, 2 DB-less rebuilds verified. The seeded event rotation reached no mid-epoch graceful restart in this short run. |

## 4. Safety of the tests

- Only fresh `mkdtemp` directories below the system temp dir are used. The lab constructors assert this.
- No root: the journal test skips as root, because permission checks are part of it.
- No mounts, and only loopback listeners.
- Only processes started by the test are signalled. The daemon runs in its own session; leftover CLI children are found by their STATE argument and killed in cleanup.
- The crash shim is compiled into a temp dir.

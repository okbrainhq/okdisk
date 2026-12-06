# Media-fault fixes: F2, F3, F6

Fixes for three findings in `FAULTS.md`: F2 (transient EIO during `repair` quarantined intact copies), F3 (parseable bitrot in a commit record was treated as divergent history), and F6 (full-disk and I/O errors were reported with the wrong code or an empty/garbled message). F1, F4, F5 and F7 are out of scope here and handled separately.

> **Status at integration (v2 `8d106a0` + integration branch 013, see [`INTEGRATION.md`](INTEGRATION.md)):** merged into v2 together with the catalog proof and hot-journal fixes. One test here conflicted with the catalog proof: `DivergenceTest.test_forged_same_txid_with_successor_building_on_it_is_divergent` forges a successor *beyond* the catalog head. Since the catalog proof, such a store means the catalog may be behind, so `repair`, `put`, `get` and `list` all refuse with a top-level `conflict`; repair no longer answers `ok` with a member-level conflict. The test now asserts that stricter contract and still asserts that no bytes change, nothing is quarantined and rebuild stays `conflict`. The other fork tests are unchanged. The "Results" table below is historical; the fault-matrix failures it lists (F5 ×2, F1) were fixed in `CATALOG-FIX.md`. Current: `Ran 27 tests … OK` (see `INTEGRATION.md`). The `check` labelling limit below is resolved: `check` reports read errors as `unreadable_objects`.

All tests use synthetic data in private `mkdtemp` roots. Faults come from the `LD_PRELOAD` shim. No root, mounts, or real disk filling.

## What changed

### F2: a read error is never evidence of corruption

- `store_verify_object()` (`store.c`) now returns `-1`/`io_error` when it cannot open, stat, or read a file. It returns `-2` only when the bytes were read completely and are **proven** wrong: hash or size mismatch, or not a regular file.
- `read_file_at()` (`util.c`, used for commit records) no longer reports a failed `fstat` as `corrupt`. It now reports `io_error`. `corrupt` is kept for content problems only: not a regular file, or over the size bound.
- `ensure_object()` (`maint.c`, repair):
  - **Unreadable copy:** left in place and reported as `io_error` ("left in place").
  - **Missing or proven-corrupt copy:** a source must verify first. Replacement goes through `store_copy_object` → `ingest`. That path writes the new bytes to `tmp/`, fsyncs them and re-verifies them. Only after that is the damaged copy moved to `quarantine/` and the verified one linked.
  - **No verified source:** nothing on the destination changes, so the last copy, even a damaged one, is never moved.
  - **Failure reporting:** the most specific cause is returned (`no_space`, `io_error`, or `replica_unavailable` when there is no source).
- `ingest()` no longer quarantines an existing copy it could not read.
- `store_publish()` no longer reports an unreadable existing file as `conflict`. It reports `io_error`, so after the decision that becomes `in_doubt` rather than `conflict`.
- `repair` member reports now include:
  - `unreadable_objects`: I/O errors; nothing is proven lost and repair can be re-run.
  - `unrecoverable_objects`: no verified source.
  - `error_code` and `error`.
- A commit record that cannot be opened, stat'ed or read is left alone and reported. Only explicit content damage (`corrupt`: unparseable, wrong slot, not a regular file) is quarantined.

### F3: proven bitrot vs divergent history

`copy_chain_to()` now classifies every slot with `classify_slot()` (`maint.c`) **before changing anything**. If any slot is divergent, the store is refused with `conflict` and no bytes change.

A slot whose valid record differs from the verified chain (which is hash-linked from the catalog's authoritative head) is classified as follows:

1. **Divergent:** the store's own next slot holds a valid record whose `parent` is the hash of the differing record. That history is built on it, whatever its txid says. Txid equality never overrides a successor.
2. **Proven damage (bitrot):** either of these holds:
   - It claims the same transaction as the verified record: catalog, directory, generation and **txid** (`record_same_transaction`, `store.c`). Every sealed record gets a fresh random 128-bit txid from `mutate`, `mkdir` or `rebalance`, and nothing re-seals a txid with other content, so two different records with one txid cannot both be genuine.
   - The store's next slot holds the verified next record byte-for-byte.
   
   The damaged record is moved to `quarantine/` (preserved) and the verified bytes are published.
3. **Undecided:** the next slot cannot be read (EIO). The slot is left untouched and reported as `io_error`.
4. **Divergent:** anything else, i.e. a real fork with its own txid.

DB-less `rebuild` (`rebuild.c`, divergence comparison only) checks every supplied store's chain, including the chain it selected as the longest (`L`). It never compares `L` with itself, but it does inspect `L`'s damaged tail, so the result does not depend on store order. Two cases:

**(a) The store's last verified record `t` differs from `L`'s record `t`.** It counts as damaged (`needs_repair`) only when the proof is on that store itself. All of the following must hold:

- both records share the same `parent`;
- both claim the same transaction;
- `L` has a record `t+1`;
- **every** slot the store holds after `t`, up to its highest slot, was read successfully and is byte-identical to `L`. A successor's parent hash only proves which record belongs at `t`, not which branch follows it.

Anything else gives `conflict` in either store order. That covers an unreadable (EIO), unparseable or missing successor, and a distinct successor.

**(b) The store's verified prefix matches `L` (or is empty) but its chain is damaged.** The scan stopped at the slot after it, `t+1`. Then:

- **Conflict** when `t+1` parses but does not claim `L`'s transaction for that slot (a fork, a foreign record, or a record beyond `L`'s head), or when a later slot differs from `L` or lies beyond it.
- **`partial` with `latest_unknown`** when nothing disagrees but `t+1` or a later slot cannot be **read** (I/O error). The unreadable slot may hold another branch or a newer generation, so no history is reported as current. The detail says to rebuild again once the record reads.
- **`needs_repair`**, as before, when `t+1` is corrupt (unparseable) and every later slot agrees with `L`. Missing slots only count as lagging.

Before this change, a truncated or unreadable shared record hid a genuine fork after it, and an unreadable forked head, or an unreadable newer generation on the store listed first, produced `needs_repair`. The new tests fail that way against the base build.

A damaged **head** record has no successor, so without the catalog no copy can be proven. The rebuild stays `conflict` and never picks a copy silently. With the catalog, `repair` fixes a damaged head from the authoritative `head_hash`.

### F6: full disk / I/O context through put, rebalance, repair and HTTP

- **Message corruption:** `okd_fail()` (`util.c`) formats into scratch buffers. Re-tagging an error with its own message (`okd_fail(e, "x", "%s", e->msg)`) was undefined behaviour and produced the empty or repeated messages.
- **New code `no_space`** (exit 4, HTTP 507). `okd_errno_code()` maps ENOSPC/EDQUOT to `no_space` and everything else to `io_error`. It is used for store create, write, fsync, link, rename and mkdir, and for quarantine.
- **SQLite:** `SQLITE_FULL` from `db_exec`, `step_done` and the decision statement also maps to `no_space`. The decision statement's SQLite message is now captured *before* the rollback; previously it was overwritten by "cannot rollback - no transaction is active".
- **Before the decision** (`report_store_failure`, `ops.c`; used by put object ingest, prepare, and rebalance staging):
  - `no_space` stays `no_space`;
  - another store I/O error becomes `replica_unavailable` (unchanged contract);
  - both add `"cause"` with the low-level code;
  - the message names the store and keeps the errno text.
- **Rebalance staging:** no longer reports a full or failing NEW store as `unprovable`. `unprovable` remains only when no verified source exists.
- **Rebalance survivor freeze fence:** a full or failing survivor is now `no_space`, or `replica_unavailable` with a cause, instead of `unprovable`.
- **Rebalance SQLite statements:**
  - Applies to the transition insert, the `staged` phase update (`set_phase`) and the cutover decision.
  - They go through `db_step_failed()` (`catalog.c`). It captures SQLite's message before the rollback, falling back to `sqlite3_errstr(rc)` when a later prepare reset it, and maps `SQLITE_FULL` to `no_space`.
  - The cutover path no longer turns a `SQLITE_FULL` into a generic error when its second statement is skipped.
- **Latent rebalance bug fixed:** a failed transition insert (for example `SQLITE_FULL`, which can roll back the whole transaction) was followed by `UPDATE dirs SET state='frozen'`. That update then autocommitted outside any transaction and left the directory frozen with no transition row, so a resumed `rebalance` was refused with `frozen`. The update now runs only after a successful insert.
- **After the decision:** a put or rebalance whose commit-record publication or index finalize fails remains `in_doubt`, which tells clients to repair, then retry with the same key. The reply now also carries `cause` (`no_space`/`io_error`) next to `txid`, `generation` and `id`.
- **Service** (`okdisk_service`):
  - `no_space` → **507**;
  - `in_doubt` stays **503 + Retry-After** even when the cause is a full disk;
  - `cause`, `txid` and `generation` (scalar values only) are passed through in the HTTP error JSON.

## Tests

New file: `linux/tests/media_fault_test.py`. It reuses the rig from `durability_fault_test.py` and has 27 tests. The fault shim gained one additive op, `DFAULT_OP=fstat`: `fstat`/`fstat64` on an armed fd fails. Existing ops are unchanged.

| class | covers |
| --- | --- |
| `EioRepairTest` | <ul><li>EIO on every object copy during repair: no quarantine and a byte-identical store tree. After the fault clears, reads are exact and a second repair is complete with 0 copies. Then a fresh DB recovery.</li><li>Damaged copy on m0 while m1's (only good) copy is unreadable: nothing moves. Once m1 reads again, repair replaces m0's copy and preserves the damaged bytes in quarantine.</li><li>EIO reading a commit record: no quarantine, no change.</li><li><b>fstat EIO</b> on an intact commit record and on an intact object: `io_error`, no quarantine, byte-identical stores.</li></ul> |
| `DivergenceTest` | <ul><li>Parseable rot in an old record: the DB-less rebuild says `needs_repair` in both store orders; repair restores the exact bytes and quarantines the rotten ones.</li><li>Parseable rot in the head record: writes are refused (`conflict`), the DB-less rebuild stays `conflict`, and repair fixes it.</li><li>**Genuine forks** built from two real puts with snapshots (own txid), on the first member and on the second: repair, put and rebuild (both store orders) all refuse with `conflict`, and the forked record and every store byte are unchanged.</li><li>A forged record with the catalog's txid whose successor links to it: still divergent and untouched.</li><li>A competing same-txid record whose successor is <b>unparseable</b>, or <b>unreadable (EIO)</b>, on the same store: the DB-less rebuild is `conflict` in both store orders. Control: once the successor reads again, the result is `needs_repair`.</li><li><b>Damaged shared record before a genuine fork:</b> two real branches share generation `g-1`, and the forked store's copy of `g-1` is damaged while its distinct `g` is intact. Three variants: parseable rot (same txid), truncated (unparseable), and read EIO during the rebuild. Each gives a DB-less rebuild of `conflict` in both orders; `repair` refuses (`conflict`, or `io_error` under EIO) and store bytes are unchanged.</li><li><b>EIO on the forked head itself</b> (fork on the first member, and on the second): the DB-less rebuild is `partial` with `latest_unknown` in both store orders, never `ok`/`needs_repair`, and store bytes are unchanged. After the fault clears the result is `conflict`. Against the base build this test fails with `needs_repair`.</li><li><b>EIO on a newer generation, equal verified prefixes:</b> both stores verify through `g`, and only one holds `g+1`, which is unreadable. The result is `partial`/`latest_unknown` in both store orders and store bytes are unchanged. Once `g+1` reads again: `needs_repair` at generation `g+1`. The base build gives `needs_repair` with `latest_unknown: false`.</li><li><b>Controls</b> where the suffix matches: parseable old-record rot, and an unparseable (truncated) old record. Both give `needs_repair` in both orders and are then repaired.</li></ul> |
| `FullDiskTest` | <ul><li>Payload ENOSPC → `no_space`, EDQUOT → `no_space`, fsync EIO → `replica_unavailable`/`cause: io_error`. Messages are non-empty and name the store; exit code is 4; no leftovers.</li><li>Prepare ENOSPC → `no_space`.</li><li>Commit-record ENOSPC after the decision → `in_doubt` with `cause: no_space`, txid and generation. Repair, then a same-key replay at the same generation.</li><li>SQLite decision ENOSPC → `no_space`; finalize ENOSPC → `in_doubt`/`cause: no_space`.</li><li>Repair copy ENOSPC → member `error_code: no_space`.</li><li>Rebalance staging ENOSPC → `no_space` (message not repeated); staging EIO → `replica_unavailable`/`cause: io_error`. The rebalance then resumes and a fresh recovery verifies.</li><li>Rebalance survivor-fence ENOSPC → `no_space`/`cause: no_space`, naming the survivor; then resumes.</li><li>Rebalance journal ENOSPC in the 1st, 2nd and 3rd write transaction (transition insert, `staged`, cutover decision) → `no_space` with "database or disk is full", never "cannot rollback". Each resumes to completion, verifies, and passes `check`.</li></ul> |
| `HttpMappingTest` | <ul><li>`no_space` → 507, no Retry-After.</li><li>`in_doubt` with a cause → 503 + `Retry-After: 30`, with cause, txid and generation.</li><li>`replica_unavailable` with `cause: io_error` → 503.</li><li>Non-allowlisted or non-scalar payload fields are not passed through.</li></ul> |

Changes in `durability_fault_test.py`:

- The `@known_blocker` markers were removed from the F2 and F3 tests. Their bodies and oracles are unchanged.
- Two F6 tests gained assertions. Previously they accepted any refusal code:
  - `test_enospc_payload_mid_stream_one_replica` now requires the exact code, cause, errno text and store id per errno.
  - `test_enospc_during_rebalance_stage_then_resume` now requires `no_space` with the message not repeated.

## Results (historical: this branch before integration; Linux 7.3.6, release build `build/fault` unless noted)

| command | result |
| --- | --- |
| `OKDISK_CLI=build/fault/okdiskctl python3 -I linux/tests/media_fault_test.py` | `Ran 27 tests … OK` |
| same, ASan/UBSan build (`build/fault-asan`) | `Ran 27 tests … OK`, no sanitizer report |
| `OKDISK_CLI=build/fault/okdiskctl python3 -I linux/tests/durability_fault_test.py` (strict) | `Ran 32 … FAILED (failures=3)`: only F5 ×2 and F1 remain. F2 and F3 pass. Before this change: failures=5. |
| same with `DFAULT_STRICT=0` | `OK (skipped=3)` |
| same, ASan/UBSan build | the same 3 F5/F1 failures, no sanitizer report |
| `make -f linux/core.mk core-test BUILD=build/fault` | `core_unit: 53 checks, 0 failures`; `core_cli_test`: `Ran 38 … OK` |
| `python3 -I linux/tests/service_test.py` | `Ran 45 … OK (skipped=1)` |
| `make test-integration CLI=build/fault/okdiskctl` | OK, OK |
| `durability_crash_test.py` | `FAILED (failures=9)`, **identical** to a build of the base commit `1bcff79` (same tests, same violation counts per class). These failures are pre-existing and not affected by this change. |

## Limits

- **Damaged head without the catalog:** a DB-less rebuild cannot prove which copy of a damaged head record is genuine. It stays `conflict`, which is safe: it refuses and never picks a copy. Recovering needs the catalog, or a re-put after manual inspection.
- **Damaged txid or parent:** rot that changes a record's txid or parent, with no authentic successor on that store, is indistinguishable from a fork. It is refused, not repaired.
- **`check` labelling:** on this branch, `check` (`verify_live_objects`) still counts an unreadable object as `corrupt`. It still reports unhealthy, which is correct, but the label is wrong. That code belongs to the check/cleanup work; branch 009 reports it as `unreadable` instead.
- **Damaged slot beyond the head:** an unparseable or unreadable slot just beyond every supplied chain's head (a possibly newer generation that exists only damaged) is still classified `needs_repair` by a DB-less rebuild, as before. It is not reported as latest-unknown. This was not changed here.
- **Post-decision codes:** a full STATE filesystem *after* the decision is still `in_doubt` (with `cause`). The code deliberately does not change there, because clients key repair-then-retry on it.

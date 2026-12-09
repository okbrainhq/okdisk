# Catalog proof: fixes for F1, F5, F4 and F7

This note covers the fixes for four findings in `linux/testing/FAULTS.md`:

- **F5** (blocker): a damaged index page let cleanup trash and then purge every live object.
- **F1** (blocker): a rolled-back STATE DB served superseded or deleted files as current.
- **F4**: a fenced retired store that was rolled back lost its fence, and nothing in the live catalog noticed.
- **F7**: a duplicate `skipped` key, and UB from sorting an empty set.

> **Status at integration (v2 `8d106a0` + integration branch 013, see [`INTEGRATION.md`](INTEGRATION.md)):** merged into v2 with the media and hot-journal fixes; `make catalog-proof` gives `Ran 36 tests … OK`. The "Results on this branch" table is historical. The crash-suite failures it lists were fixed by `JOURNAL-FIX.md`, and the fault matrix's F2/F3 failures by `MEDIA-FIX.md`; both suites now pass. Integration added three fixes on the read path this proof depends on: a failed SQLite read of `stores`, `dirs`, `members`, `pending` or an idempotency row now fails closed instead of reading as "absent", and an EIO while opening the catalog is no longer reported as `candidate_invalid`. `FORMAT.md` now describes the proof (§4a, §5, §7).

> **Later change:** the legacy macOS backup migration helper (`linux/migration/`, `MIGRATION.md`) and its tests were removed from the tree, so `make test` no longer runs a migration suite. The `migration` counts recorded below are historical results from the builds named here.

F2, F3 and F6 are handled separately (repair internals, `store.c`, `rebuild.c`) and are not covered here. Everything below was tested on synthetic temporary stores only.

## The rule

The SQLite index has no page checksums. A lost write, zeroed sectors or a restored older copy can make it disagree with the stores silently. So every command that answers *from* the index first proves two things (`linux/core/proof.c`):

1. **Currency (read fence).** No reachable registered store that holds the directory may have a commit generation beyond the catalog head. That covers members, retirees and staged copies; a store of this catalog never legitimately holds more than the head.
   - The check lists `dirs/<id>/commits`. It does not probe only slot `head+1`, so a newer record is still found when the record just after the stale head is missing.
   - The only exception is the catalog's own in-doubt decision: slot `head+1` holding exactly the `pending` record hash.
   - Any other newer generation means the catalog is behind, and the command refuses with `conflict`. It never downgrades this to `latest_unknown`.
   - Overlong generation numbers in commit file names are parsed with an overflow check and count as newer history.
   - "Head proven" means a reachable member holds exactly the head record, and every reachable store holding the directory could be listed.
     - A listing error is uncertainty: the head is not proven.
     - So is a non-member store where the presence of `dirs/<id>` cannot be determined (a probe error other than ENOENT).
   - If no reachable member holds the head and some member holds a *different* record at the head generation, that is observed divergence, and the command refuses with `conflict`.
2. **Agreement.** The directory's index rows must equal the rows produced by folding the hash-verified chain (`1..head`, anchored at the catalog's head hash) into an empty in-memory index with the same `db_apply_record()`. The rows compared are:
   - the head row: generation, hash, epoch, replicas;
   - the ordered members;
   - entries, including tombstones;
   - idempotency rows;
   - retirements.

   The name is excluded, because rebuild may rename a directory. The `fenced` flag is excluded too; on-store fence files are checked separately.

   Any difference fails with `corrupt`. A scan error also fails with `corrupt`; it never counts as an empty result.

### Cost and the proof cache

Agreement is checked with a digest. It is built from the head row, a digest of the ordered members, and a row count plus a 256-bit multiset sum of per-row SHA-256 digests for each of the three row sets.

- **Cache.** A digest produced by a verified replay is cached in `STATE/proof/<dir_id>`, keyed by the head hash, with a self-checksum. The cache is advisory only:
  - a missing, damaged or other-head cache is ignored, and the history is replayed instead;
  - a cache can only let an index *pass* if the index rows hash to exactly the verified digest for that same head hash;
  - a checksummed digest for the same head that disagrees with the index refuses the command; it never passes it.
- **After a write.** `put` and `delete` first verify the index (the write gate below). They then derive the next digest in O(1): subtract the old row digests, add the record's rows (bound exactly as `db_apply_record` binds them), and store it. The next read does no replay.
- **What a read costs.** One SQL scan of the directory's rows, plus one listing of the commits directory and one head-record read per member. A cold cache adds one replay.
- **Exceptions.** `check` never writes the cache, so it stays byte-for-byte read-only on stores and STATE. `rebalance` and `repair` leave the cache to be rebuilt by the next read.

Timings from an ad-hoc run (2001 generations, 300 paths, R=2, tmpfs, one CLI process per call; old binary in brackets):

| operation | time, new (old) |
| --- | --- |
| cold `list` | 34 ms (1 ms) |
| warm `list` | 2 ms (1 ms) |
| `get` | 1 ms (1 ms) |
| `put` | 2 ms (1 ms) |
| `check` | 49 ms (40 ms) |
| `cleanup-plan` | 95 ms (50 ms) |

## What changed, per command

| command | behaviour now |
| --- | --- |
| `get` | Proof first. Newer history or observed divergence gives `conflict`; disagreement gives `corrupt`. A missing path is `not_found` only when the index is verified *and* a reachable member proves the head. A cached digest alone is not enough. Otherwise the result is `replica_unavailable` ("cannot prove the file is absent"). `delete` of a missing path follows the same rule. If no reachable member can prove the head or the index (for example, every member offline with a cold cache), the read is still served, but with `latest_unknown:true`, `degraded:true`, `index_verified`/`head_proven` set to false and a `currency_unproven` warning. Degraded reads with a member offline, and reads while a write is in doubt, are unchanged. |
| `list` | Same proof, the same refusals and the same explicit flags. A SQL scan error is `corrupt`; it never produces a short list. |
| directory id unknown to the index (every command that looks one up) | If any registered store holds `dirs/<id>` or `catalog/<id>.json`, the result is `conflict` ("missing from the catalog index … rebuild"). `not_found` is returned only when every registered store is online and both probes cleanly report absence (ENOENT). An offline store or an unreadable probe gives `replica_unavailable` ("cannot prove the directory is absent"). |
| `put`, `delete`, `preflight` | After the member fences, the index must verify against the history and the head must be proven. Otherwise the result is `corrupt` or `replica_stale`. An idempotent replay and a `delete` of a missing path also run the proof first. |
| `status` | Each directory now has `catalog_behind`, plus `newer_generation_seen` when it is true. A directory that is behind is reported `writable:false, latest_unknown:true`. |
| `check` | New `database_integrity`, the result of `PRAGMA integrity_check`. It is the full check, because `quick_check` skips the table-to-index comparison. New `orphan_rows`: rows whose directory row is missing. Per directory it adds `index_consistent`, `index_problems[{table,key,problem}]` (`missing_from_index`, `not_in_history`, `differs_from_history`, `index_unreadable`) and `catalog_behind`. Live objects are now verified from the *replayed* history, so a lost row cannot hide a missing object. Read errors count separately as `unreadable_objects`. Any of these, and any `unknown_dirs`, make the result unhealthy. |
| `check`, retired stores (F4) | Rows marked `fenced=1` are re-verified on the store. The store must still carry a valid `okdisk-retired-v1` fence for this catalog and directory with `epoch >= ` the retirement epoch, plus the assignment record at the retirement generation, matching the verified chain. If not, the row shows `fence_present:false` and "run repair to re-fence", and the result is unhealthy. |
| `repair` | Refuses (`conflict` or `corrupt`) when the catalog is behind or disagrees with the history; the fix for that is rebuild and promote. Re-fences retired stores marked `fenced=1` that lost their fence (F4). Otherwise unchanged. |
| `rebalance` | Before staging, the index must verify; otherwise the result is `unprovable`. Staging copies the live objects that the index names. |
| `cleanup-plan` / `cleanup-apply` | See below. |

## Cleanup (F5)

Both plan and apply run the full gate under the state lock and every store lock, before anything is moved:

- the existing gates: every store online, no non-ok, in-doubt or rebalancing directory, member fences, unmatched freezes;
- `PRAGMA integrity_check` must be `ok`;
- no orphan rows;
- the listed commit generations on every registered store must not go beyond the head (`conflict`);
- **every member** of every directory must hold the complete hash-verified chain. Otherwise cleanup is refused ("run repair");
- the replay of that chain must equal the directory's index rows. Otherwise the result is `corrupt`.

How the keep-set is built:

- A store's keep-set comes from the **verified replay**: the live objects of the directories the store is a member of. It no longer comes from the SQL join alone.
- Prepares that this catalog has not decided keep their payloads, as before.
- Non-releasable known directories (an unfenced or rolled-back retiree, staged leftovers) keep every object the *verified* history references, plus whatever the store's own copy references.
- **Unknown directories are reconciled across all stores.** These are directories found under `dirs/` or as `catalog/` hints on any store that the catalog does not know.
  - Every object referenced by any store's copy of their history, and every prepare payload, is kept on every store.
  - A local copy that lacks its tail, or its whole `commits/` directory, therefore still keeps the tail's payload.
  - A gapped or unreadable history on any store refuses cleanup, as does an unknown directory with no history on any store (hint only).
  - **This is still not proof of completeness.** With R=1, or when every copy lost the same tail, no store can prove the unknown directory's head. So every store that holds `dirs/<id>` or a hint of an unknown directory, or that any of its records assigns, releases **no object and no trash** in that plan (a note says why). Other stores are cleaned normally.
- A retired store releases a directory's objects only while it still carries a valid fence for its latest recorded retirement. If it lost the fence, its objects are kept and a note is emitted.
- **A fence proves the retiree is no longer assigned, not that the replacement still has the bytes.** Before an object (or a trash directory holding `objects_<aa>_<sha>`) is released on a store that does not need it, cleanup checks whether that hash is live in *any* directory. If so, every current member of every such directory must hold a **hash-verified** copy, checked at scan time under the locks (results are cached per store and hash). Otherwise the copy is kept and a note names the object ("run repair"). Because apply re-scans under the locks, a replacement damaged between plan and apply makes the move or purge `skipped`. Objects that are live nowhere are not hashed, so normal garbage costs nothing extra.

Apply also changed:

- It recomputes the deletable set on **every** store before the first move. A scan failure anywhere refuses the whole apply with nothing touched.
- A trash directory is purged only if none of its `objects_<aa>_<sha>` files is an object the store must keep, unless the store also has a hash-verified copy in `objects/`. This keeps a mistakenly trashed live object (or the only copy of one) and emits a note. Once `repair` has restored `objects/`, the trash is purged normally. A revived object whose bytes are back in `objects/` does not block the purge.
- A trash directory is purged only when it is named like a plan id and contains nothing but regular files with the names `cleanup-apply` gives the items it moves:
  - `objects_<aa>_<sha>`;
  - `tmp_*`;
  - `dirs_<id>_prepare_*.json`;
  - `dirs_<id>_freeze.json`.

  Unrecognized names, nested directories, symlinks or an unlistable trash directory are never purged; a note is emitted instead. Apply rechecks this, so an entry added between plan and apply makes the purge item `skipped`.

## F7

- `cleanup-apply` now returns `skipped` (integer count) and `skipped_items` (array). This replaces the duplicate `skipped` key.
- `ss_has` returns early on an empty set, so `qsort` and `bsearch` never receive NULL.

## Tests

- `linux/tests/catalog_proof_test.py`, run with `make catalog-proof`. It is strict and uses the `build/fault` binary. It has 36 tests, which reuse the rig from the fault matrix.
  - **F1:**
    - Every read (changed, deleted, unchanged and newer files) and `list` give `conflict`. Writes, `preflight`, `delete` and cleanup are refused. `status` and `check` flag the catalog as behind. No store bytes change.
    - Rebuild and promote recover, and later writes work.
    - The same holds for a `STATE/backups/` copy restored in place.
    - Removing slot `head+1` on every member (a gap) is still detected.
  - **F5:**
    - The entries index page reverted (lost write) or zeroed: refused everywhere, integrity is reported, bytes are unchanged, and recovery works.
    - Coherent `integrity_check`-clean changes are refused with the exact `index_problems` (`check`). The changes tested are:
      - an entry row reverted to an older value;
      - a missing row (never reported as `not_found`);
      - a resurrected tombstone;
      - a lost members row;
      - lost idempotency rows (an idempotent replay is not answered from them);
      - a wrong epoch;
      - the whole entries table replaced with an older valid copy's rows.
    - A whole directory lost from the index: reads give `conflict`, `check` lists it under `unknown_dirs`, cleanup keeps all its objects, and recovery works.
    - Only the `dirs` row lost: orphan rows are reported and cleanup is refused.
    - Corruption between plan and apply: apply is refused and nothing moves.
  - **Cache:** cold, warm, bit-flipped and garbage caches all verify. A damaged cache never lets a disagreeing index pass. An other-head cache is ignored. Reads that cannot be proven are explicit (`latest_unknown`, `index_verified:false`, a warning), and an absent path is `replica_unavailable`, not `not_found`.
  - **Cleanup evidence:**
    - An injected failure reading the replay (`OKDISK_FAIL=cleanup_replay`) refuses both plan and apply, with no byte changes.
    - For a directory unknown to an older catalog, with decided prepares already gone, the payloads on that store are not planned when:
      - one store lacks the tail commit;
      - one store lacks its `commits/` directory;
      - one store has only the catalog hint.
    - When no store holds any history of the unknown directory, cleanup is refused.
    - **R=1, lost tail.** An older catalog predates an R=1 directory, whose only copy lost its final commit and decided prepare but still holds the payload. The plan releases no object and no trash on that store, and the payload survives apply. A store without unknown data still has its real garbage collected.
    - **R=1 rebalance, damaged replacement.** After a rebalance with the old store fenced, the plan releases the retiree's copies. If the replacement's only copy rots before apply, that move is `skipped` and the retiree's copy survives, byte-exact. A fresh plan keeps it with a note, while the retiree's other copies (replacement healthy) are collected. Once the replacement is healthy again, the copy is garbage again.
    - **Same, copy already in trash.** With the retiree's copy already in trash, a damaged replacement stops the purge from being planned (with a note). A replacement that is healthy at plan time but damaged before apply makes the purge `skipped`. Once healthy again, the trash is purged.
    - **Unexpected trash.** A file added to a planned trash directory between plan and apply is `skipped` and survives. A nested directory stops the trash directory from being planned at all.
    - Mutation checks (each fix disabled in turn) confirm these tests fail without the fix: cross-store reconciliation, the keep-all rule for unprovable stores, the trash layout check, the absence probes, the live-copy check for retirees (both rebalance tests fail) and the `ENOTDIR` rule.
  - **Currency evidence:**
    - Unlistable commit directories: the read is flagged `latest_unknown`, absence gives `replica_unavailable` for both `get` and `delete`, and writes are refused.
    - An unreadable `catalog/` or `dirs/` on a non-member store, or that store offline: a missing directory id gives `replica_unavailable`, not `not_found`. A read is flagged `latest_unknown`, and a missing path is refused.
    - A regular file where `dirs/` or `catalog/` should be on a non-member store (`ENOTDIR`) is layout damage, not absence: it gives the same results as the unreadable case. Only `ENOENT` counts as proof of absence.
    - A different (still valid) head record on the only reachable member gives `conflict` for `get` and `list`.
    - An overlong generation file name, under the UBSan build, gives `conflict` with no overflow report.
  - **F4:** a fenced retiree rolled back to its pre-rebalance snapshot. Live `check` is unhealthy (`fence_present:false`), cleanup keeps its objects with a note, `repair` re-fences it, and `check` is healthy again. Its copies are then collected as real garbage, and a rebuild from it alone is not `ok`.
  - **F7:**
    - `cleanup-apply` JSON parsed with a duplicate-key check, with `skipped` an integer and `skipped_items` a list. `check`, `status`, `list` and `cleanup-plan` are parsed the same way.
    - A UBSan build (`-fno-sanitize-recover`, `halt_on_error=1`) running `check` and plan/apply/purge, including on a store whose keep-set is empty while `objects/` is not.
    - With the `ss_has` guard removed, this test fails with `maint.c:82 … null pointer passed as argument 1`, so it really exercises the bug.
  - **False negatives** (positive controls):
    - A long mixed history: overwrites, deletes, idempotent replays, a bitrot repair, a rebalance with the old store fenced.
      - `preflight`, `list` and `get` are proven, and `check` is healthy with `index_consistent` everywhere.
      - Cleanup plans superseded objects and the fenced retiree's copies, never anything a member needs, and the second plan purges.
    - A degraded read with a member offline is still proven (`latest_unknown:false`).
    - An in-doubt write whose record already landed on one member still reads exactly, and is then repaired.
    - The live-object-in-trash guard and the revived-object purge described above.
    - A longer-history timing smoke test.
  - The 23 tests of the first version of this file **fail on the pre-fix binary**: 18 failures and 5 errors.
- `linux/tests/durability_fault_test.py` changes:
  - `@known_blocker` is removed from the two F5 tests and the F1 test, so they are now plain strict assertions.
  - The F4 evidence step now asserts that the live `check` is unhealthy and that it reports the lost fence (`fenced:true, fence_present:false`).
  - Nothing else in the file changed.

### Results on this branch (historical, before integration)

| run | result |
| --- | --- |
| `make catalog-proof` | `Ran 36 tests`, OK, exit 0 (also under the ASan + UBSan build) |
| `durability_fault_test.py`, strict | `Ran 32`, `FAILED (failures=2)`. The two failures are the known F2 and F3 blockers (`BLOCKER F2`, `BLOCKER F3`), which are out of scope here. F1 and both F5 tests pass. Before this change it was 5 failures. |
| `durability_fault_test.py`, `DFAULT_STRICT=0` | `OK (skipped=2)`, with F2 and F3 reported as skips; no "no longer reproduces" errors |
| `make test` (core unit, CLI, service, migration, integration) | all OK, exit 0 |
| ASan + UBSan build (`halt_on_error=1`): catalog-proof, fault matrix, `core_cli_test` | the same results, with 0 sanitizer reports. The fault matrix needs `ASAN_OPTIONS=verify_asan_link_order=0` because its `LD_PRELOAD` I/O shim loads before ASan; without it the injected-I/O tests fail for that reason alone. |
| `durability_crash_test.py` | 9 failing tests on this branch **and on the unmodified v2 binary**, with the same violation classes (`readonly_refused_after_crash(hot_journal)` ×8, `daemon_acknowledged_read_wrong` ×1 in both runs): a hot SQLite journal after a kill (`candidate_invalid` / `readonly_refused_after_crash(hot_journal)`), owned by the hot-journal worker. No new violation class. |
| HTTP soak, short run (`durability_http_soak.py --duration 300 --epoch-seconds 100 --event-interval 15 --cleanup-interval 30 --seed catproof009d`, on a private copy of the final binary) | `PASS`: 18695 requests, `integrity_mismatches: 0`, exit 0. Earlier builds of this change also passed: seed `catproof009c` with 17654 requests, seed `catproof009b` with 18410 requests and seed `catproof009` with 17295. Three epochs covered kills, restarts, an absent store and cleanup, and each epoch's DB-less rebuild matched the oracle. An earlier attempt failed only because the binary was relinked mid-run (`cli_unavailable`: okdiskctl not found); it was not a product failure. |

## Limits

- **Currency is proven from reachable members only.** With every member offline, reads are served from the index, flagged `latest_unknown` and `currency_unproven`. A catalog *and* every member rolled back together to the same older state cannot be told apart from a current one; the same is true without this change.
- **`status` looks at members only.** Its `catalog_behind` check lists the commits of online members. `get`, `list` and the write paths also scan every reachable registered store that holds the directory, and so do `check` (members) and cleanup (every store).
- **Divergence at or below the head on one member is not a read blocker** while another member holds the exact head. Examples are a rotten but parseable head record (F3) and a lagging member. `check` reports it.
- **The cache can be wrong only in one, harmless way.** It is keyed by head hash and derived from verified data, so a stale or damaged cache costs a replay, never a pass. A digest derived after a write is correct only if the index was verified before that write, and the write gate guarantees that. If the index is damaged between the write's verification and its finalize, the derived digest disagrees with the index, and the next read replays and refuses.
- **Detection relies on probability, like any hash.** The multiset sum is not collision-resistant against an adversary. It is meant for accidental corruption, which is the threat model here.
- **`status` adds a commits-directory listing** per online member per directory, so its cost grows with history length.
- ~~`FORMAT.md` (§5, §7) does not yet describe the new fields and refusals.~~ Resolved at integration: see `FORMAT.md` §4a, §5 and §7.

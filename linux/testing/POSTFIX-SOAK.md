# Post-fix HTTP durability soak on integrated v2 `8d106a0`

Date: 2026-12-06. Harness: the existing `linux/tests/durability_http_soak.py`
with no changes. It runs a real `okdiskd` on loopback HTTP, a real `okdiskctl`,
three disposable stores (A, B, C), and an independent fsync'd JSONL oracle
journal. Each epoch ends with a DB-less full rebuild that is promoted and then
verified against the oracle.

No production code, harness, or other document was changed. This file is the
only change in the repository. No real user data, real hardware, reboot, or
merge was involved.

## Build and binary

- Revision: `8d106a0a5f09f190d79bffb881d6711e2be5e6f6`, with a clean worktree.
- Build: `make -f linux/core.mk core` completed without errors.
- The binary was copied to a private path so that builds by other workers
  could not replace it during the run:
  `/var/tmp/okdisk-postfix-soak-bin/okdiskctl`, sha256
  `a1c0e636c2faf918a99508d37780900ffccd111e2f2a21103ad4bf9cba2ee177`.
- All three runs used this same binary, and each run checked the hash
  before it started.

## Disk bounds (safe; harness defaults)

- Root parent: `/var/tmp` on the ext4 root filesystem (251G, about 193G free at start).
- `--disk-rotate` 320 MiB: the epoch ends early if the run directory grows
  past this. `--disk-hard` 480 MiB: the run fails if it grows past this.
  `--min-free` 4 GiB: the run aborts if free space on the filesystem drops
  below this.
- Other bounds: `--max-upload` 4 MiB per object, about 1.5 MiB/s aggregate
  upload, at most 60 ops/s, 4 workers, 480 s active time per epoch, a chaos
  event every 40 s, and 15 s store absences.
- Observed: the run directory peaked at 248.5 MiB in run 1 and 251 MiB in
  run 2 (252.0 MiB in run 3). Free space never went below 191.9 GiB.
  No epoch ended early because of disk size.
- Other workers ran their own soaks and stress tests on the same host at the
  same time. These used separate run directories and ports. They added CPU
  and I/O contention, which raises latency, but did not share any state.

## Commands

Runs 1 and 2 were launched from a background shell. They did not pass
`--root-parent` and used its default, `/var/tmp`, as `summary.json` records.
Output went to `/var/tmp/okdisk-postfix-soak-bin/run-output.txt` and
`run2-output.txt`:

```
timeout 7000 nice -n 10 python3 -I linux/tests/durability_http_soak.py \
  --cli /var/tmp/okdisk-postfix-soak-bin/okdiskctl --duration 1800 \
  --seed postfix20261206 --keep-run-dir
# run 2: identical except --seed postfix20261206r2
```

Run 3 was detached with `setsid nohup` so it would survive a restart of the
agent session. The run directory is removed on pass, but the SUMMARY line is
still printed to the output log:

```
setsid nohup bash -c 'timeout 7000 nice -n 10 python3 -I linux/tests/durability_http_soak.py \
  --cli /var/tmp/okdisk-postfix-soak-bin/okdiskctl --duration 1800 \
  --seed postfix20261206r3 --root-parent /var/tmp \
  > /var/tmp/okdisk-postfix-soak-bin/run3-output.txt 2>&1; \
  echo exit=$? >> /var/tmp/okdisk-postfix-soak-bin/run3-output.txt' &
```

`--duration 1800` counts workload-active seconds: time when workers are
running requests. Epoch setup, the final verification, and the rebuild are
not counted.

## Results

Each run is reported on its own. Durations from different runs are not added
together.

### Run 1: seed `postfix20261206`, result FAIL (exit 1)

- Workload-active time was 1709.0 s, short of 1800, over 1927.7 s of wall time.
- Requests: 94,056 total (55.0/s active), uploads 2,889.5 MiB, downloads
  9,223.2 MiB, 52,919 journal records.
- Operations: 18,702 PUTs returned ok, 703 idempotent replays were verified,
  4,856 DELETEs returned ok, 13,785 GETs plus 49,150 filler GETs returned ok,
  and 2,606 LISTs ran. Expected refusals: 2,260 PUTs, 614 DELETEs, and 533 GETs
  returned 503 `replica_unavailable` while a store was absent.
- Faults injected: 10 store absences, 5 `kill_daemon` events (all with a CLI
  in flight), 3 `kill_group` events (all with a CLI in flight), 9 graceful
  restarts, 9 partial rebuilds, 36 check jobs, 12 cleanup events, and
  96 janitor cleanups.
- Each of epochs 1, 2 and 3 passed its full DB-less rebuild of 6 dirs. After
  promotion, a fresh daemon was swept and matched the oracle:
  224/32, 217/39 and 220/36 files/tombstones. In total, 3 full rebuilds were
  verified, with 7,009 sweep file checks and 1,135 tombstone checks, all
  matching. 2,546 degraded reads were verified.
- Failure in epoch 4: worker 3 was running the optional idempotent-replay
  check on a PUT that had already been acknowledged. A `kill_daemon` event
  happened during the replay, and the request got `RemoteDisconnected`.
  `Worker.put` does not catch `Uncertain` on this replay path at
  `durability_http_soak.py:1124`, so the exception propagated and set
  `run.failed`. Worker 1 had a separate PUT on `w1/日本/文件-45` that was in
  flight during the same kill and became uncertain. Because the run had
  failed, that PUT was never resolved. The sweep after
  `kill_daemon` then reported a `differ` on that path: the oracle still held
  the last acknowledged version (sha `f47d3767…`, 14,230 bytes).
- Offline analysis of the preserved epoch: a script compared the oracle
  journal with `epoch-004/state/okdisk.db`. It found 256 oracle keys and
  256 DB rows. The only mismatch was `w1/日本/文件-45`. The DB holds sha
  `0168daaa…` with 249 bytes. That is exactly the content of the unresolved,
  unacknowledged PUT intent. The second unresolved intent, `w2/日本/文件-45`,
  matched the DB. On that path the DB still held the previous acknowledged
  value.
- Assessment: the evidence points to a harness gap. A replay that fails
  because of the kill is treated as fatal instead of as a further uncertain
  state. The one difference is explained by an unacknowledged write that
  the DB applied, which is allowed for an uncertain request. The comparison
  found no unexplained metadata mismatch in the epoch 4 DB. It does not prove
  that no acknowledged data was lost: epoch 4 never had its sweep or rebuild
  finish, and the content on the stores was not checked. This is **not
  established** as a product regression. However, epoch 4 did not reach its
  final rebuild, so it does not prove durability.
- Evidence preserved in `/var/tmp/okdisk-http-soak-tshaf9ic` (`failure.json`,
  `summary.json`, `oracle-journal.jsonl`, `epoch-004/`).

### Run 2: seed `postfix20261206r2`, INCOMPLETE (interrupted externally)

- The run was interrupted at about 1221 s workload-active (1372 s wall).
  The harness logged no failure, no SUMMARY line and no exit line, and the
  process was gone. The cause is inferred, not confirmed: the agent session
  hit its watchdog limit at about this time, and the run's process group
  probably ended with it.
- Before the interruption, epochs 1 and 2 each passed their DB-less full
  rebuild and promotion: 220/36 and 217/39 files/tombstones. The run had
  completed 9 absences, 3 `kill_daemon` events, 3 `kill_group` events,
  4 restarts and 8 cleanup events, with no mismatches and no anomalies.
- This run does not count toward the 1800 s requirement. Its partial run
  directory is `/var/tmp/okdisk-http-soak-rs2eoz5y`.

### Run 3: seed `postfix20261206r3`

Result: **PASS** with exit 0. This is the qualifying run.

- Workload-active time was 1800.4 s, over 2016.0 s of wall time
  (12:47:12 to 13:20:48 +05:30).
- Requests: 89,968 total (50.0/s active), uploads 2,953.9 MiB, downloads
  8,719.9 MiB, 56,283 journal records.
- Operations: 19,273 PUTs returned ok, 656 idempotent replays were verified,
  5,068 DELETEs returned ok, 14,178 GETs plus 42,693 filler GETs returned ok,
  and 2,781 LISTs ran. Expected refusals: 2,949 PUTs, 828 DELETEs, and 603 GETs
  returned 503 `replica_unavailable`. 3,777 writes were refused while a store
  was absent, and 556 reads were refused while all stores were absent.
- Faults injected: 12 store absences across A, B and C, 4 `kill_daemon`
  events (all with a CLI in flight), 4 `kill_group` events (all with a CLI
  in flight), 8 graceful restarts, 12 partial rebuilds, 40 check jobs, and
  102 janitor cleanups. 71,430 cleanup items were moved and 309 purged.
- Uncertain outcomes: 15 of 15 PUTs and 2 of 2 DELETEs were resolved against
  the oracle.
- Oracle checks: 36 sweeps covered 7,795 file checks and 1,362 tombstone
  checks. There were also 8 DB comparisons and 2,446 verified degraded reads.
  The result had 0 integrity mismatches and 0 anomalies. The only transient
  retries were 28 `cleanup_apply:plan_stale`.
- Full rebuilds: all 4 epochs ran a DB-less rebuild of 6 dirs. Each rebuild
  was promoted, a fresh daemon was started and swept, and the result matched
  the oracle:

  | epoch | active s | live files | tombstones |
  |------:|---------:|-----------:|-----------:|
  | 1 | 480.4 | 231 | 25 |
  | 2 | 486.7 | 225 | 31 |
  | 3 | 498.8 | 213 | 43 |
  | 4 | 334.5 | 227 | 29 |

- The run directory peaked at 252.0 MiB. Free space never went below 191.9 GiB.
- Summary and log are in `/var/tmp/okdisk-http-soak-zxh3v6a0` and
  `/var/tmp/okdisk-postfix-soak-bin/run3-output.txt`.

The run 1 failure path, a replay interrupted by `kill_daemon`, was not hit in
run 3. The harness gap was fixed afterwards; see the follow-up section below.

## Limitations

- The qualifying result is a single run with one seed on one host. Other
  workloads were running on the host at the same time.
- Every fault is a process kill on loopback with local disposable stores.
  There is no power loss, real hardware, kernel crash, or network partition.
- The run 1 harness gap in replay handling is fixed in the follow-up below
  (harness only). Runs 1 to 3 above used the old harness.
- The run covers `8d106a0` only. Later changes on other branches (for example
  the 013 `catalog.c`/`ops.c`/`maint.c` work) need their own soak.

## Follow-up: harness fix for the run 1 replay abort (harness only)

Date: 2026-12-06, on v2 `79ffa49`. Only `linux/tests/durability_http_soak.py`,
the new `linux/tests/http_soak_replay_test.py` and this file changed. There
were no production changes. The product is the same frozen code, so no new
long soak was run.

### Change

`Worker.put` now calls `Worker.verify_replay` for the optional
duplicate-PUT probe. The probe still runs at the default rate of 0.04; the
new `--replay-probe-rate` option changes it. The acknowledged oracle entry
and its generation were already recorded and checked before the probe, and
the probe never changes them.

- A dropped response (`Uncertain`) or a refused connect (`NotSent`) during
  the replay is another uncertain outcome. It is not a run failure. The
  harness records `{"t": "uncertain", "op": "put_replay"}` in the journal,
  which the oracle ignores. It waits for the daemon to come back and sends
  the same key and the same body again.
- After a response is lost, `503 in_doubt` triggers a repair and a retry. Other
  `503` transient codes are retried with backoff. On the first try with no
  lost response, a `503` transient is still recorded and the probe stops
  without a verdict, as before. A `507` is now a mismatch, as before.
- The only accepted answer is `200` with `replayed: true`, the acknowledged
  `generation`, and the client's `sha256` and `size`. The old probe did not
  check `sha256` or `size`. Any other definitive answer is a `SeriousFailure`
  ("idempotent replay mismatch"). This includes `201` (a new write), another
  generation, `409 idempotency_conflict`, `404`, and an unparsable body.
- The probe is bounded at 600 s. Each request timeout and each wait is
  limited to the time left. A reply that arrives after the deadline is not
  counted as verified, even if it is correct. After `503 in_doubt`, the
  repair gets only the time left, for both the repair lock and the admin
  job. If the repair goes past the deadline, the probe fails without sending
  another PUT. `Daemon.job` now applies its single deadline (900 s by
  default) to the wait for its admin lock, which was unbounded before. The
  same deadline is the socket timeout of every submit POST and poll GET, and
  it caps every retry sleep. No POST is sent once the deadline has passed. Other
  callers of `Epoch.repair` behave as before. A replay that cannot be
  resolved in time is a `SeriousFailure`. If another worker has already
  failed the run, the probe stops.
- Absence cannot start during the probe, because `ev_absence` pauses until
  every worker is idle.
- Counting fix: the old code counted a transient refusal as
  `idempotent_replays_verified`. The new code does not. New counters are
  `put_replay_uncertain` and `put_replay_uncertain_resolved`.

### Focused fault tests

`python3 -I linux/tests/http_soak_replay_test.py` runs 17 tests, and all pass.
The tests replace `http_req` with a scripted fake:

- A clean replay is verified. A wrong reply with no lost response fails. This
  covers another generation, `replayed: false`, another sha, another size,
  `201`, `409`, `404` and `507`. A first-try `503 busy` gives no verdict.
- A dropped response, then two refused connects, then a correct replay
  resolves. Every attempt uses the same key, path and body. The oracle
  snapshot and the journal replay are unchanged.
- Two dropped responses, then `locked`, then `in_doubt` (one repair), then a
  correct replay resolves.
- A dropped response followed by each wrong reply fails as a mismatch with
  `uncertain=True`. Eight wrong replies are tested.
- A response that is always dropped fails with "could not be resolved" when
  the deadline passes. The request timeout is limited by the deadline. With
  a fake clock, a correct reply that arrives 1 s after the deadline fails,
  and neither the verified count nor the resolved count goes up. If the run
  has already failed, the probe stops without sending.
- After `in_doubt`, a repair that is blocked (lock or job) receives only the
  remaining budget and uses all of it. A repair that returns after the
  deadline has the same outcome. Either way the probe fails, sends no
  further PUT, and neither the verified count nor the resolved count goes
  up.
- Tests of the real `Epoch.repair` and `Daemon.job`, with a fake clock and a
  fake transport:
  - A `409 busy` answer that uses up the budget raises a timeout, and no
    second POST is sent.
  - Poll GETs get timeouts of 5, 3 and 1 s and then time out.
  - An admin request that hits its socket timeout becomes a `TimeoutError`.
  - A replay that gets `in_doubt` and then a busy repair past the deadline
    fails. The two POSTs get timeouts of 7 and 3 s, no PUT follows, and both
    counts stay at 0.
  - A successful real repair resolves the replay.
  These job tests also fail against the old `Daemon.job` (3 failures,
  1 error).
- Negative control: the same tests were run against a copy of the harness
  that propagates `Uncertain` and skips the sha and size checks, like the
  old probe. 22 checks failed (3 failures, 19 errors).

### Short end-to-end smoke

- Build: `make -f linux/core.mk core` at `79ffa49`. The binary was copied to
  `/var/tmp/okdisk-015-smoke/okdiskctl`, sha256 `19afa85d…7bab4e`.
- Command, run with the seeds given below:
  `python3 -I linux/tests/durability_http_soak.py --cli /var/tmp/okdisk-015-smoke/okdiskctl --duration 240 --epoch-seconds 120 --event-interval 12 --absence-seconds 6 --replay-probe-rate 0.5 --seed <seed> --root-parent /var/tmp --keep-run-dir`
- Seed `replayfix015e` used the final harness. Result: **PASS**, exit 0.
  Workload-active time was 241.9 s over 296.2 s of wall time, with 14,536
  requests and 0 integrity mismatches. Both full rebuilds and fresh-daemon
  sweeps matched: 217/39 and 220/36 files/tombstones. 1,205 replays were
  verified. Uncertain operations resolved: 4 of 4 PUTs and 2 of 2 DELETEs.
  Faults: 2 `kill_daemon`, 1 `kill_group`, 3 restarts, 5 absences and
  8 check jobs. There were 0 anomalies. **No replay lost its response in
  this run.** For the final code, that path is covered by the focused tests
  and by the smokes below. Evidence is in
  `/var/tmp/okdisk-http-soak-qzl46ffu` and `smoke-e.txt`.
- Seed `replayfix015d` used the harness before `Daemon.job` request
  timeouts were bounded. Result: **PASS**, exit 0.
  Workload-active time was 240.5 s over 297.0 s of wall time, with 14,472
  requests and 0 integrity mismatches. Both full rebuilds and fresh-daemon
  sweeps matched: 218/38 and 225/31 files/tombstones. 1,239 replays were
  verified. 1 replay lost its response, and it was resolved. Uncertain
  operations resolved: 3 of 3 PUTs and 1 of 1 DELETE. Faults: 2
  `kill_daemon`, 1 `kill_group`, 3 restarts and 5 absences. There were
  0 anomalies. Evidence is in `/var/tmp/okdisk-http-soak-aeqrmqc0` and
  `smoke-d.txt`.
- Seed `replayfix015c` used the harness before repairs were bounded by the
  deadline. Result: **PASS**, exit 0.
  Workload-active time was 241.1 s over 290.5 s of wall time, with 14,434
  requests and 0 integrity mismatches. Both epochs passed the DB-less full
  rebuild, promotion and the sweep by a fresh daemon: 213/43 files/tombstones
  each. 1,256 idempotent replays were verified. 1 replay lost its response
  during a kill, and it was resolved by a same-key replay. Uncertain
  operations resolved: 3 of 3 PUTs and 1 of 1 DELETE. Faults: 2
  `kill_daemon`, 1 `kill_group`, 3 restarts and 4 absences. There were
  0 anomalies. Evidence is in `/var/tmp/okdisk-http-soak-eqt2dqnj` and
  `/var/tmp/okdisk-015-smoke/smoke-c.txt`.
- Seed `replayfix015b` used the harness before the deadline was tightened.
  The only differences were the timeout floor and the check for a late
  reply. Result: **PASS**, exit 0. Workload-active time was 240.1 s, with
  14,589 requests and 0 mismatches. Both full rebuilds matched: 212/44 and
  224/32. 1,256 replays were verified. **3 replays lost their response**
  (`RemoteDisconnected` during `kill_daemon`/`kill_group`), and all 3 were
  resolved by a same-key replay that matched the generation and hash. This
  is the run 1 path, now handled. Evidence is in
  `/var/tmp/okdisk-http-soak-erw6ws45` and
  `/var/tmp/okdisk-015-smoke/smoke.txt`.
- The first attempt, with seed `replayfix015`, was stopped on purpose after
  about 43 s, because it had loaded an earlier draft of the harness. It had
  no failure. Its directory was removed and its log is kept in
  `smoke-aborted-prefix.txt`.
- This is a short smoke, not a soak, and it does not replace the
  1800 s run 3 result.

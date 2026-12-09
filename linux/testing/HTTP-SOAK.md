# HTTP durability soak (real daemon + real C CLI)

`linux/tests/durability_http_soak.py` is a sustained, bounded, end-to-end durability soak.
It drives the **real** `okdiskd` (`linux/service/okdiskd.py`) over loopback HTTP, and the daemon
drives the **real** C CLI (`build/okdiskctl`). The harness also calls the CLI directly for
`status`, `rebuild` and `promote`.

It is not part of `make test`. It runs for at least 30 minutes by default.

## Repeatable command

From the repository root:

```
make -f linux/core.mk core
python3 -I linux/tests/durability_http_soak.py --duration 1800 --seed 20261206 --keep-run-dir
```

- Exit `0` means PASS: every gate held and the measured workload-active time reached `--duration`.
- Exit `1` means a serious integrity or bound gate failed. Evidence is preserved (see below).
- Exit `3` means the run was incomplete.
- Exit `2` means a usage or environment refusal (root, missing CLI, not enough free space).

Negative control (it must FAIL; it proves that the gates and evidence capture work):

```
python3 -I linux/tests/durability_http_soak.py --duration 60 --epoch-seconds 60 --event-interval 8 --seed negctl --self-test-fault
```

### Options for longer or different runs

| option | default | meaning |
| --- | --- | --- |
| `--duration S` | 1800 | Required **workload-active** seconds (see "Measurement"). Use e.g. `14400` for a 4 h soak; epochs rotate, so disk use stays bounded. |
| `--seed X` | 20261206 | Master seed. Epoch `N` uses `X:eN`, worker `i` uses `X:eN:wi`. |
| `--workers N` | 4 | Concurrent client threads, each with its own connection per request. |
| `--epoch-seconds S` | 480 | Workload-active seconds per isolated epoch. |
| `--event-interval S` | 40 | Workload-active seconds between chaos events. |
| `--absence-seconds S` | 15 | Workload-active seconds of load while one store is absent. |
| `--cleanup-interval S` | 15 | Wall seconds between quiesced cleanup cycles (the janitor that bounds disk). |
| `--max-ops-per-sec R` | 60 | Aggregate request-rate bound. |
| `--max-upload-bps B` | 1.5 MiB/s | Aggregate upload byte-rate bound. While a worker waits for byte tokens, it issues verified downloads of its own files instead of sleeping. |
| `--max-upload N` | 4 MiB | Listener `max_upload_bytes`. The largest generated file is 2.5 MiB. |
| `--disk-rotate B` | 320 MiB | End the epoch early (final verification, then a fresh epoch) above this. |
| `--disk-hard B` | 480 MiB | Abort above this. Values of 512 MiB or more are refused. |
| `--min-free B` | 4 GiB | Abort if the filesystem has less free space than this. |
| `--root-parent DIR` | `/var/tmp` | Parent of the run directory. Use a disk-backed filesystem; `/tmp` is often tmpfs, where `fsync` is meaningless. |
| `--max-epochs N` | 0 | Stop after N epochs (0 = run until `--duration`). |
| `--keep` | off | Keep passing epoch directories. The disk bounds still apply. |
| `--keep-run-dir` | off | Keep the journal on success. `summary.json` and `soak.log` are always kept. |
| `--self-test-fault` | off | Negative control: corrupt a file behind the daemon's back. |

## What is exercised

### Environment

- Everything lives in one fresh `mkdtemp` directory: `okdisk-http-soak-*` under `--root-parent`.
- Synthetic stores `A`, `B` and `C` are created per epoch, next to the core STATE and the service dir.
- The data is synthetic: pseudo-random bytes from per-operation seeds.
- Only `127.0.0.1` listeners are used (admin port and user API, plain HTTP on loopback).
- No credentials are involved: the admin API has no login (it takes the non-secret `X-OKDisk-Admin: 1` header) and the user API has no authentication. Both listen on `127.0.0.1` only.
- No privileges are needed. The harness never deletes anything outside its own run directory.

### Setup per epoch

The harness drives everything through the real HTTP APIs:

1. Admin API calls carry `X-OKDisk-Admin: 1` (no login, cookie or token).
2. Store registration via `POST /api/stores`.
3. User listener via `PUT /api/listener` (user requests carry no credentials).
4. Six directories via `POST /v1/dirs`: two with R=1, three with R=2 and one with R=3. Placement is chosen by the core and recorded in the oracle.

### Workload

There are N concurrent workers. Each one owns a disjoint pool of 64 paths spread over the 6 directories, which keeps the expected state of every path exact under concurrency. Path names include deep nesting, spaces, `%`, dots, mixed case and non-ASCII (`日本/文件-n`, `ü`).

Each worker has its own deterministic operation stream:

| operation | detail |
| --- | --- |
| create / re-create | a new path, or a previously deleted one |
| overwrite | random content; 5% are byte-identical overwrites; 5% duplicate another live file's content (dedup) |
| delete | — |
| download + SHA-256 verify | also checks `X-Content-SHA256` and `X-OKDisk-Generation` |
| download of a deleted path | must return 404 |
| list | compared with the oracle |
| replay | 4% of acknowledged PUTs are re-sent with the same `Idempotency-Key`; the answer must be `200 replayed` with the same generation |

Every PUT carries a unique `Idempotency-Key` and `X-Content-SHA256`.

File sizes, by weight:

| weight | size range |
| --- | --- |
| 20% | 0–256 B |
| 40% | ≤16 KiB |
| 25% | ≤128 KiB |
| 12% | ≤1 MiB |
| 3% | ≤2.5 MiB |

In addition, 6% of writes use an exact boundary size: 0, 1, 4095, 4096, 4097, 65535, 65536, 65537, 1 MiB−1, 1 MiB or 1 MiB+1.

### Oracle

The oracle is independent and durable:

- It is an append-only JSONL journal outside every store and STATE. Each record is flushed and `fsync`ed.
- It records an `intent` before each mutation. That record holds the client-computed SHA-256, the size and the content seed, so the payload can be regenerated.
- It records an `ack` only for an acknowledged outcome, and an `uncertain` or `refused` record otherwise.
- Expected content never comes from service output. Service-reported generations are only cross-checked.

At the end of each epoch, the oracle is **replayed from the journal on disk** and must equal the in-memory one. All final comparisons use the replayed oracle.

### Chaos events

Events run on a deterministic, seeded rotation, one every `--event-interval`:

- **Graceful restart.** Quiesce, `SIGTERM` (exit code must be 0), restart, full sweep (the persisted listener comes back up on its own).
- **Daemon `SIGKILL` under load.** The harness waits until an `okdiskctl` child is running, then kills only the daemon. Orphaned CLI children must drain before the restart. Requests in flight become `uncertain` and are resolved:
  - an uncertain PUT is retried with the same `Idempotency-Key` (`201` or `200 replayed`);
  - an uncertain DELETE is retried (`200`, or `404` meaning it had already been applied);
  - a full sweep follows.
- **Process-group `SIGKILL` under load.** Same as above, but the CLI is killed mid-operation too. Any `in_doubt` is repaired through `POST /api/repair`, and `status` must show every dir `ok` with no pending transaction before the sweep.
- **Replica absence.** Quiesce, rename a store directory away (simulating an unplugged disk), and continue load for `--absence-seconds`. While it is absent:
  - the admin status must show it offline;
  - every PUT or DELETE to a directory assigned to it **must be refused** with `503 replica_unavailable`;
  - a success is a serious failure ("fallback write");
  - reads from R≥2 dirs must still return verified bytes (degraded);
  - reads from an R=1 dir on that store must be refused.

  The store is then renamed back (same inode), followed by a full sweep.
- **Cleanup under load.** `cleanup/plan` plus `cleanup/apply` through admin jobs while writers run, then a `check` job that must report `healthy`. `plan_stale` is expected and retried.

In addition, the **janitor** runs a short quiesced cleanup plan+apply every `--cleanup-interval`, with a `check` every 4th cycle. Under continuous writes the plan fingerprint changes, so apply is otherwise normally `plan_stale`. The janitor is what bounds disk use.

### Full sweep

The sweep runs after every restart, kill and absence, and at epoch end:

- every live file is downloaded, SHA-256 hashed and its size checked;
- its header SHA and per-file generation must match;
- every tombstone must be `404`;
- every directory listing must equal the oracle exactly (paths, SHA and size; no extras).

### Epoch end: DB-less rebuild and comparison

1. Quiesce, resolve in-doubt, run a full sweep on the live DB and a `check` (must be healthy).
2. Replay the journal and check it against the in-memory oracle. Each dir's head generation in `okdiskctl status` must equal `1 + acknowledged mutations` from the oracle.
3. Stop the daemon gracefully. Compare the live `okdisk.db` `entries` table row by row (live and tombstones, object SHA, size, generation) with the oracle.
4. **Partial rebuilds**, one per missing store (`rebuild` from each 2-store subset):
   - dirs whose members were all supplied must be `ok` at the oracle head;
   - dirs that lost a member must be `partial` with `latest_unknown` and the verified head generation, and never `ok`;
   - dirs with no supplied member must not claim any state other than `unavailable`;
   - the rebuild must report `complete: false`.
5. **DB-less full rebuild.** The whole STATE directory is renamed aside, then `okdiskctl rebuild` runs from A, B and C alone, in a seeded shuffled order. It must report `complete`, every dir `ok`, generation equal to the oracle and head hash equal to the old live DB. The candidate's `entries`, `dirs` and `members` tables are compared row by row with the replayed oracle, including tombstones.
6. **Promote into an empty STATE**, start a **fresh daemon** with a new service dir and listener, and run the full HTTP sweep again (all files, all tombstones, all listings). A `check` must be healthy. A post-promote write and read-back proves the rebuilt catalog is writable.
7. Delete the epoch directory, then start a fresh epoch until `--duration` is reached.

### Failure handling

Any serious gate stops the run at once: content, size, generation or listing mismatch; a lost acknowledged write; a resurrected tombstone; a write accepted while a replica was absent; an unresolvable uncertain op; a bad rebuild state; a DB/oracle mismatch; a hung request; or the disk hard bound.

On failure the harness:

- stops the daemon;
- keeps the run dir: `failure.json` (message, detail, epoch, epoch seed, worker and op sequence, repro command), the full `oracle-journal.jsonl`, the epoch directory with stores, STATE and `okdiskd.log`, `soak.log` and `summary.json`;
- exits 1.

`--self-test-fault` demonstrates this path. It corrupts every replica of one live object; the next sweep fails with `live file mismatch` (status 503 `replica_unavailable`) and the evidence is kept.

## Measurement and bounds

- **Workload-active time** is the monotonic union of intervals during which at least one worker request is in flight. It excludes setup, pacing gaps, quiesced pauses, restart downtime, sweeps and rebuilds. Wall time is reported separately.
- **Bounds:**
  - request and byte token buckets;
  - one transfer per worker;
  - daemon `--max-temp-bytes` of `max_upload × (workers+2)`;
  - listener `max_upload_bytes` of 4 MiB, so each download reserves only 4 MiB of staging;
  - a pool of 64 paths per worker;
  - quiesced cleanup every 15 s;
  - epoch rotation on time (480 s active) or disk (320 MiB);
  - hard abort at 480 MiB or when free space falls below `--min-free`.

  Disk use is sampled once per second as allocated blocks (`st_blocks`) under the run dir, and covers stores, STATE, service temp, rebuild candidates, logs and the journal.
- **Process priority:** the run below used `nice -n 10`. A load-average sample taken 3 minutes in read 1.85 on a 24-core host.

## After removing API tokens (2026-12-06): short smoke only

The 30-minute result below was measured while the admin site still had a token login and the
user API still required bearer tokens. After both were removed, the harness was switched to the
tokenless clients described above, and a **short smoke** (not a 30-minute soak) was run on tmpfs:

```
python3 -I linux/tests/durability_http_soak.py --duration 180 --epoch-seconds 90 --event-interval 15 \
    --seed tokenless-smoke --root-parent /tmp/... --keep-run-dir
```

`SUMMARY {"result": "PASS", "seed": "tokenless-smoke", "wall_s": 464.4, "workload_active_s": 181.0,
"requests_total": 26753, "upload_mib": 687.4, "download_mib": 3026.0, "disk_peak_mib": 249.3,
"integrity_mismatches": 0}`: 2 epochs, each ending with a DB-less rebuild matched against the oracle
and a full sweep through a fresh daemon. Events: `kill_daemon` (the restarted daemon brought the
persisted listener back up on its own), `kill_group` x2, store A and B absence, cleanup. A graceful
restart did not come up in this seed; graceful restarts are covered by `daemon_lifetime_test.py`.

## Measured result (2026-12-06, ext4 NVMe, 24 cores, `/var/tmp`)

Command:

```
make -f linux/core.mk core
timeout 7000 nice -n 10 python3 -I linux/tests/durability_http_soak.py --duration 1800 --seed 20261206 --keep-run-dir
```

Result: **PASS**. Exit code 0, **0 integrity mismatches**, no anomalies.

Final line of the output, verbatim:

```
[  2072.2s] SUMMARY {"result": "PASS", "seed": "20261206", "wall_s": 2072.2, "workload_active_s": 1801.8, "requests_total": 108700, "requests_per_active_s": 60.33, "upload_mib": 3122.7, "download_mib": 11625.1, "disk_peak_mib": 261.5, "integrity_mismatches": 0}
```

Epoch lines from the run output, verbatim (`grep` of the run dir, load-done, live-DB sweep, rebuilt+promoted sweep and final lines):

```
[     0.0s] run dir /var/tmp/okdisk-http-soak-okgh0cfa; seed 20261206; workers 4; duration 1800.0s (workload-active); epoch<= 480s; disk rotate 320 MiB, hard 480 MiB; ops<= 60/s; upload<= 1.50 MiB/s
[   560.0s] epoch 1: load done (486s workload-active; disk soft=False); final verification
[   562.2s]   sweep[epoch end, live DB] ok: 208 live files (32.2 MiB) + 48 tombstones + 6 listings in 2.2s
[   566.3s]   sweep[rebuilt+promoted, fresh daemon] ok: 208 live files (32.2 MiB) + 48 tombstones + 6 listings in 2.2s
[   566.8s]   epoch 1 final: DB-less rebuild of 6 dirs matched oracle (208 files, 48 tombstones) in 6.8s
[  1107.1s] epoch 2: load done (482s workload-active; disk soft=False); final verification
[  1109.4s]   sweep[epoch end, live DB] ok: 214 live files (44.7 MiB) + 42 tombstones + 6 listings in 2.4s
[  1114.3s]   sweep[rebuilt+promoted, fresh daemon] ok: 214 live files (44.7 MiB) + 42 tombstones + 6 listings in 2.3s
[  1115.1s]   epoch 2 final: DB-less rebuild of 6 dirs matched oracle (214 files, 42 tombstones) in 8.0s
[  1680.6s] epoch 3: load done (498s workload-active; disk soft=False); final verification
[  1682.7s]   sweep[epoch end, live DB] ok: 206 live files (38.7 MiB) + 50 tombstones + 6 listings in 2.2s
[  1687.0s]   sweep[rebuilt+promoted, fresh daemon] ok: 206 live files (38.7 MiB) + 50 tombstones + 6 listings in 2.3s
[  1687.7s]   epoch 3 final: DB-less rebuild of 6 dirs matched oracle (206 files, 50 tombstones) in 7.1s
[  2064.3s] epoch 4: load done (335s workload-active; disk soft=False); final verification
[  2066.5s]   sweep[epoch end, live DB] ok: 222 live files (35.2 MiB) + 34 tombstones + 6 listings in 2.3s
[  2071.5s]   sweep[rebuilt+promoted, fresh daemon] ok: 222 live files (35.2 MiB) + 34 tombstones + 6 listings in 2.7s
[  2072.1s]   epoch 4 final: DB-less rebuild of 6 dirs matched oracle (222 files, 34 tombstones) in 7.8s
```

### Time and throughput

| measure | value |
| --- | --- |
| workload-active time (monotonic, in-flight union) | **1801.8 s** (30.0 min) |
| wall time | 2072.2 s (34.5 min) |
| requests | 108,700 (60.3 per active second; the 60/s bound was the limiter) |
| uploaded | 3122.7 MiB (1.73 MiB per active second, client bytes; each write lands on R stores) |
| downloaded and SHA-256 verified | 11,625.1 MiB (6.45 MiB per active second) |
| journal records (all fsynced) | 59,233 |

The journal held 29,595 mutation intents: 25,871 acknowledged, 3,724 refused while a replica was absent, and 15 uncertain (all resolved).

### Operations

| operation | count |
| --- | --- |
| `put` 2xx | 20,499 |
| `put_replay` (same key, `200 replayed`, same generation) | 751 |
| `delete` 2xx | 5,370 |
| `get` + verify | 15,224 |
| `get_filler` + verify | 58,768 |
| `get` of a deleted path → 404 | 1,016 |
| `list` == oracle | 2,876 |

### Expected refusals (5,212 non-2xx; all were expected)

| refusal | count |
| --- | --- |
| `put` → 503 `replica_unavailable` while an assigned store was absent | 2,952 |
| `delete` → 503 `replica_unavailable` while absent | 772 |
| `get` / `get_filler` → 503, R=1 dir whose only store was absent | 276 / 193 |
| `get` of a deleted path → 404 | 1,016 |
| uncertain `delete` resolved as already applied → 404 | 2 |
| `put` → 503 `in_doubt` after a process-group kill, rolled forward by `POST /api/repair`, then retried | 1 |

### Latency (ms; per-operation reservoir of at most 20,000 samples)

| op | p50 | p95 | p99 | max |
| --- | --- | --- | --- | --- |
| put | 38.7 | 306.4 | 639.0 | 2344.9 |
| delete | 33.0 | 433.1 | 935.5 | 2120.9 |
| get | 9.1 | 117.3 | 259.6 | 763.0 |
| list | 3.5 | 103.3 | 252.7 | 604.0 |

### Chaos and verification counts

| item | count |
| --- | --- |
| epochs (isolated, each ending in DB-less rebuild + promote + fresh-daemon verification) | 4 |
| graceful restarts | 8 |
| daemon-only `SIGKILL` (CLI in flight) | 4 (4) |
| process-group `SIGKILL` (CLI in flight) | 4 (4) |
| uncertain puts / deletes resolved | 12 / 3 |
| in-doubt → repair jobs | 1 |
| replica absences (15 s of load each) | 12 |
| writes refused while absent | 3,724 (0 accepted) |
| degraded reads verified | 2,774 |
| reads correctly refused (R=1, its store absent) | 469 |
| full sweeps | 36 |
| sweep files verified / sweep tombstones verified (404) | 7,762 / 1,412 |
| `check` jobs, all healthy | 40 |
| quiesced janitor cleanups | 102 |
| cleanups under load (succeeded / gave up after 4 × `plan_stale`) | 7 / 5 |
| cleanup items moved to trash / purge batches / skipped | 75,664 / 315 / 0 |
| partial rebuilds (each 2-store subset per epoch) | 12 |
| DB-vs-oracle row comparisons (live DB + rebuilt candidate per epoch) | 8 |
| full DB-less rebuilds verified | 4 |

Head generations at the end of each epoch were between 638 and 1,493 per directory. Every one equalled 1 plus the number of acknowledged mutations in the journal, in the live DB, in the rebuilt candidate and in `okdiskctl status`.

### Bounds observed

- **Peak disk:** 261.5 MiB for the whole run dir. That is under the 320 MiB rotate threshold, so all epochs rotated on time, not disk. Disk was sampled 2,042 times.
- **Free space:** the filesystem never had less than 193.0 GiB free.
- **CPU:** one load-average sample, taken 3 minutes in, read 1.85 / 1.71 / 1.20 on 24 cores under `nice -n 10`. CPU was not sampled continuously.
- **Clean shutdown:** no daemon processes remained afterwards.
- **Run dir:** `/var/tmp/okdisk-http-soak-okgh0cfa` kept `summary.json`, `soak.log` and `run-output.txt`. The 13.9 MiB journal (sha256 `58bd41fa…a2d70764`) was deleted after the summary was recorded.

### Negative control (same code; output excerpt, detail line shortened with `...`)

```
$ python3 -I linux/tests/durability_http_soak.py --duration 60 --epoch-seconds 60 --event-interval 8 --seed negctl --self-test-fault
[    14.5s]   SELF-TEST: corrupted 1 replica(s) of 20a4bdb28ee35f264a29cbca1161c665/w0/deep/a/b/c/d/f25 (b843c27d5bfb); expecting failure
[    14.8s] SERIOUS FAILURE: [self-test fault] live file mismatch
[    14.8s]   detail: {"dir": "20a4bdb28ee35f264a29cbca1161c665", "path": "w0/deep/a/b/c/d/f25", "status": 503, ... "body": "{\"error\": \"replica_unavailable\", \"message\": \"no replica produced verified bytes (corrupt or unreadable copies)\"}"}
[    14.8s]   evidence preserved in /var/tmp/okdisk-http-soak-f0gjpoe0 (failure.json, journal, epoch dir)
exit 1
```

That file was in an R=1 directory, so there was a single replica. The core refused to serve unverified bytes, and the soak flagged it and kept the evidence. The evidence directory was deleted after inspection.

### Bugs found

None. No integrity, durability or availability defect in the daemon or the core was observed in this run or in the shorter development runs: smoke seeds `smoke1`, `smoke2` and `smoke3`, with 150, 120 and 100 s active, all PASS (the first two on earlier harness revisions, before the quiesced janitor and aimed kills; `smoke1` also before filler reads).

Two behaviours are worth knowing; both are by design:

- `cleanup-apply` is almost always `plan_stale` under continuous writes, because the plan fingerprints every head. Operators need a quiet moment to reclaim space.
- An in-flight `put` killed together with its CLI produced one `in_doubt` that blocked the directory until `repair`, as documented in `FORMAT.md` §4.

## Known limitations of this soak

- **Crashes are process kills (`SIGKILL`), not power loss.** Un-fsynced page cache is not dropped; see `linux/FORMAT.md` §9.
- **Replica absence is simulated by renaming the store directory on the same filesystem.** This covers the "path missing / unplugged" case and identity preservation on return. It does not cover I/O errors from a dying device, a remounted empty mountpoint, or a stale snapshot. Those are covered by `core_cli_test.py`.
- **Ops are deterministic, interleaving is not.** Each worker's operation stream, payloads and the event order are deterministic per seed. Thread interleaving, kill timing and therefore uncertain or in-doubt outcomes are not. Reproduce with the same seed and parameters; `failure.json` records the worker and op sequence, and the journal holds the content seed of every write.
- **Kills are "aimed" by polling `/proc` for a running `okdiskctl`.** The CLI is fast (milliseconds), so many kills still land between CLI invocations. Counts are reported as `kill_*_with_cli_in_flight` and `*_uncertain`.
- **CLI children orphaned by the daemon-only kill** are reparented to the nearest subreaper. Under some supervisors they stay as zombies until that supervisor exits; they hold no files or locks.
- **Rebalance is not exercised here.** It is covered by `core_cli_test.py`.
- **A single client host and loopback only.** There is no TLS and no network faults.

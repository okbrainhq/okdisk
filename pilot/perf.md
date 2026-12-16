# Insights pilot: 4-client p99 investigation (2026-12-16)

Question: is there a remaining 4-client p99 gap between the C pilot and the production Go handler
that `pilot/insights/runcli.c` can close? **Answer: no change made.** The gap does not reproduce
reliably, and the part of the latency that runcli owns is too small to move p99 measurably.

## Setup

Linux 7.3.6, 24 CPUs, mostly idle (load < 2.5), GCC 16.2.1, Node 26.13.1, OkCore SDK 0.2.0
fetched offline into `build/okcore-0.2.0`. Every run is the unchanged real paired benchmark on
a fresh disposable `pilot/fixture.sh` fixture, 127.0.0.1 only:

```sh
GOTOOLCHAIN=local GOPROXY=off ROUNDS=10 REQUESTS=130 CONCURRENCY=1,4 pilot/compare/run.sh --no-build
```

All 10 runs passed (0 errors, okguard: every answer a successful Insights, fixture unchanged).
"Before" = 7 runs of `main` at 78a88b8. "After" = 3 runs after `make okcore-check`. The binary is
byte-identical, so these runs also show the noise between runs of the same code (A/A).

## Paired benchmark results (p99 ratio C/Go; below 1 means C is faster)

| level | runs | ratio min / median / max | runs where C is slower | rounds where C is slower | median p99 C vs Go |
|---|---|---|---|---|---|
| 1 client | 10 | 0.77 / 0.86 / 0.97 | 0 | 10/100 | 2.48 vs 2.82 ms |
| 4 clients | 10 | 0.82 / 0.91 / 1.13 | 1 (`before2`) | 29/100 | 3.32 vs 3.46 ms |

The 4-client ratios of each run: before 0.91 1.13 0.85 0.98 0.82 0.90 0.84,
after 0.97 0.96 0.86. Throughput at 4 clients is 1.06 to 1.12 times Go in every run.

What remains is a smaller **lead** at 4 clients (median 0.91 against 0.86 at 1 client), not a
deficit. One run in ten had C behind (1.13). That is within the spread between runs of the
identical binary (0.82 to 0.98 in the other runs). One round's p99 comes from 130 requests,
so it is about the second-slowest request, which makes the per-round ratios noisy
(0.43 to 2.46).

## Where the time goes (disposable runcli micro-benchmark)

A throwaway harness (`build/perf/tools/rbench.c`, not part of the repo) links `runcli.c` and
calls `runcli(okdiskctl --state ROOT/state insights)` from 1 or 4 threads. Phases come from an
instrumented copy (400 to 2000 calls per run, repeated):

| | 1 thread | 4 threads |
|---|---|---|
| runcli total p50 / p99 | 1.27 / 1.55 to 1.79 ms | 1.43 to 1.51 / 1.72 to 2.06 ms |
| `fork()` in the parent | 51 to 69 µs | 85 to 94 µs |
| spawn (fork, child setup, execve until close-on-exec) | 225 to 260 µs | 253 to 281 µs |
| CLI running until pipe EOF | 1.04 ms | 1.20 to 1.25 ms |
| waiting for the exit after EOF (pidfd) | 6 µs | 5 µs |
| plain shell loop running the same CLI, no runcli | 1.29 to 1.33 ms per call | 1.53 to 1.55 ms per call |

- The step from 1 to 4 clients (about +200 µs) also shows up with **no runcli at all**, in the
  shell loop. It is contention inside okdiskctl and the kernel, so Go and C share it.
- runcli's only part of it: concurrent `fork()`s in one process wait for each other on the
  address-space lock (about +30 µs). Only vfork-style spawns avoid that (Go uses
  `CLONE_VFORK|CLONE_VM`), and those are excluded here.
- Candidates checked and dropped:
  - **Grow the stdout buffer as needed** instead of allocating 2 MiB per call (no mmap/munmap or
    TLB shootdown). Run alternately with the current code (5×2000 calls at 4 threads), p99 was
    1.72 to 1.88 ms against 1.74 to 1.80 ms: no difference.
  - **Skip the child's per-signal reset loop.** It would save at most about 30 µs, within the
    noise, and it would weaken the rule that no handler runs before execve.
  - **Watch the pidfd from spawn on.** The exit wait is already about 6 µs.

  Every saving is at least 10 times smaller than the spread between runs of the identical
  binary at 4 clients (about 0.4 ms of p99), so none can be proven in the paired benchmark.

## Decision

Following the rule "no proven improvement, no risky change", `runcli.c`, `runcli.h` and
`check.sh` are unchanged. Lifecycle, timeouts, process isolation, the parent-death signal and
the safety properties stay exactly as tested. `make okcore-check` passes, 24/24 checks.

To revisit: a real 4-client p99 gain needs a cheaper CLI (about 80% of each runcli call), or a
spawn method that does not copy the address space. Both are outside these files and these rules.

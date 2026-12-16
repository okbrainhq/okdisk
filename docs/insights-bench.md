# Insights baseline: C pilot against the production Go handler

`pilot/compare/run.sh` is a repeatable offline benchmark of `GET /api/insights`. It runs the
OkDisk Insights C pilot and the production Go admin handler side by side on one fresh scratch
fixture and hands both ports to the shared `ok-compare` utility. It is benchmark tooling only:
nothing in the product builds, links or runs it.

## Running

From the repository root:

```sh
pilot/compare/run.sh            # full comparison
pilot/compare/run.sh --go-only  # Go baseline alone
pilot/compare/test.sh           # negative checks of this tooling (about 2 s)
```

Options: `--go-only` (no C pilot and no `ok-compare`; runs the launch checks and a sequential
timing smoke instead), `--fixture SCRIPT` (default `pilot/fixture.sh`), `--no-build` (skip `make`),
`--keep` (keep the scratch directory). Environment: `OKCORE_SDK` (default `build/okcore-0.2.0`),
`START_TIMEOUT` (60 s), `ROUNDS` (6), `REQUESTS` (60), `CONCURRENCY` (`1,4`; every level must be
1..4, the C pilot's 4 CLI slots, anything higher exits 2), `BENCH_DIR` (absolute scratch parent,
default `build/insights-bench`, which is git-ignored).

## What a run does

1. `make build-core` (okdiskctl and `build/libokdisk.a`, which the Go server package links
   through cgo) and, unless `--go-only`, `make okcore-pilot`. Only existing targets are run.
2. Builds the Go baseline from `pilot/compare/goinsights` with `GOPROXY=off GOTOOLCHAIN=local
   GOWORK=off GOFLAGS=-mod=readonly`. That module has no dependencies apart from the local `okdisk` module, which it
   reaches through `replace okdisk => ../../../linux`, so nothing is downloaded. The Go toolchain
   and the cgo flags come from `linux/core.mk`, the same values the `okdiskd` build uses.
3. Creates a scratch directory with `mktemp -d $BENCH_DIR/okdisk-insights-bench.XXXXXX` (by default
   under `build/`). Everything the run creates lives there, and it is removed at exit unless
   `--keep` is given.
4. `sh FIXTURE SCRATCH/fixture ABSOLUTE_CLI` makes a fresh fixture ROOT (state at `ROOT/state`,
   marker `ROOT/.okdisk-insights-pilot`), then the runner takes a hash of every file under it.
5. Starts both servers, each on an ephemeral port on 127.0.0.1:
   - Go: `okdisk-go-insights --fixture ROOT --cli CLI --service-dir SCRATCH/go-service`
   - C: `build/okdisk-insights --fixture ROOT --cli CLI`

   The first stdout line of each must be `http://127.0.0.1:PORT/` within `START_TIMEOUT`. A
   process that exits first, prints anything else or reports the other one's port fails the run.
6. First-launch checks (`pilot/compare/check.mjs probe`), in two parts.

   **Go production checks** (both modes): Go must answer every probe exactly like the
   production admin site (column "Go answer").

   **Paired gate** (full mode): the C pilot is not a Go drop-in. It serves its UI at `/` and
   OkCore GET+HEAD routes, so it is only held to what this benchmark needs, and both servers
   must pass it (column "gate"):

   | probe | Go answer | gate (both) |
   | --- | --- | --- |
   | `GET /api/insights` with `X-OKDisk-Admin: 1` | 200, JSON with `core.ok`, `core.initialized` and stores, no `core_error` | same |
   | same, no admin header | 403 `admin_header_required` | 403 |
   | foreign `Origin` / `Sec-Fetch-Site: cross-site` | 403 `origin_not_allowed` / `cross_site_request` | 403 |
   | `Host` not 127.0.0.1/localhost, or wrong port | 421 `bad_host` | 4xx |
   | `OPTIONS` | 405 `method_not_allowed` | 4xx |
   | `GET` with a body | 400 `unexpected_body` | 4xx |
   | `POST /api/insights`, `POST /api/stores` | 404 `not_found` | 4xx |
   | same-origin `Origin` and `Sec-Fetch-Site` | 200 | not gated |
   | `HEAD /api/insights`, `GET /api/status` | 404 (HEAD without body) | not gated |
   | `GET /` | 404 `not_found` (no UI on Go) | not gated (the C pilot serves its UI) |

   Every probe where the C pilot's status or JSON `error` code differs from Go is then listed
   under "conformance vs Go", marked `passes gate` or `out of scope`, with a count of identical
   probes. These are reported for transparency and do not fail the run; the runner never
   claims parity unless all probes match.

7. Full run: writes a paths file with the single line `/api/insights` and runs
   `node "$OKCORE_SDK/bin/ok-compare.mjs" --c PORT --go PORT --paths FILE --rounds 6
   --requests 60 --concurrency 1,4 --ignore-keys used_bytes,free_bytes,available_bytes
   --disk-admin`, with `pilot/compare/okguard.mjs` preloaded (`node --import`). `--disk-admin`
   makes `ok-compare` send `X-OKDisk-Admin: 1` to both servers.

   `ok-compare`'s preflight (SDK 0.2.0, checked) parses both `/api/insights` bodies and compares
   them whole: same key sets at every level, same values, except that a key named in
   `--ignore-keys` may differ when both sides hold a non-negative integer. The runner adds no
   comparison of its own. Warmup and timing, however, accept any 200 JSON body, so a CLI failure
   answered as `200 {"core_error":…}` would be timed as a success. `okguard` closes that gap: it
   checks every 200 that `ok-compare` reads (preflight, warmup, timing) and stops the run with
   exit 1 on the first body that has a `core_error` key or lacks `core.ok` and `core.initialized`
   true. Its listeners run after `ok-compare` has taken the latency, so the check is not timed. It
   prints how many responses it checked (1450 with the defaults).
   `--go-only` instead sends `REQUESTS` sequential requests to Go and prints p50, p95 and max.
8. Sends SIGTERM to both servers. Go must exit 0 and C must exit 0 or 143, both within 15 s
   (after that the runner kills the process and fails). Then the fixture is hashed again and must
   be unchanged: neither server may write under `ROOT`, so the C pilot must keep any runtime
   files of its own outside the fixture root.

Exit status: 0 when everything passes. A failed `ok-compare` run exits with `ok-compare`'s own
status. Failed checks, early exits and an unclean shutdown exit 1. Usage and setup errors
(missing binaries, a failed build, a failed fixture) exit 2. Interrupted runs exit 130 or 143
after stopping both servers and removing the scratch directory. If the runner itself is
SIGKILLed, Linux sends SIGTERM to the Go baseline (parent-death signal). The scratch directory
is left behind in that case.

## Resource limits

| | C pilot | Go baseline | |
| --- | --- | --- | --- |
| concurrent CLI calls | 4 (OkCore workers) | 4 (`server.NewCli` slots) | matched; levels above 4 refused |
| connections | 32 (`OK_DEFAULT_MAX_CLIENTS`) | 32 (`NewAdminServer`) | matched |
| CLI, state, environment | same `okdiskctl --state ROOT/state insights`, `PATH=/usr/bin:/bin`, `C.UTF-8` | same | matched |
| CLI deadline | 10 s (pilot default) | 60 s, fixed in `apiInsights` | not matched |
| CLI stdout / stderr kept | about 2 MiB / 4 KiB tail | 64 MiB / 64 KiB (`MaxCLIStdout`, `MaxCLIStderr`) | not matched |
| HTTP I/O limits | 15 s per phase (read request, write reply), 8 KiB request head | 30 s header read, no write timeout, 64 KiB headers | not matched |
| CPU | 1 poll thread + 4 workers | Go runtime, `GOMAXPROCS` = all CPUs | not matched |

The unmatched rows are constants of the production Go code or of the OkCore host; changing them
would mean the Go side is no longer the production handler. None of them is reached in a healthy
run (each request takes milliseconds, bodies are a few KiB, at most 4 requests are in flight), but
they are differences, and `run.sh` prints them at the end of every run. The CPU row matters most
for interpreting throughput: the Go server may use more cores than the C pilot's threads.

## The Go baseline is the production handler

`pilot/compare/goinsights/main.go` builds the service the same way `okdiskd` does:
`server.NewCli` with the real okdiskctl, `server.NewService` and `server.NewAdminServer` on
`127.0.0.1:0`, with `AdminServer.ServeHTTP` handling every request. `/api/insights` is answered by
the production `apiInsights` (okdiskctl `insights`, then the pool grouping, which does nothing
here because the fixture has no shared directories). It differs from `okdiskd` in three ways:

- It never starts the user listener, the WebDAV share or any job. It needs explicit absolute
  `--fixture`, `--cli` and `--service-dir` and has no defaults. There is no `--state`: it serves
  only a pilot fixture ROOT, with the C pilot's checks (`pilot/compare/goinsights/fixture.go`,
  mirroring `check_fixture` in `pilot/insights/main.c`): ROOT absolute and canonical with no
  symlink in any component, ROOT and `ROOT/state` real directories owned by this user and not
  group/other writable, `ROOT/.okdisk-insights-pilot` a regular file (opened `O_NOFOLLOW`) with
  the exact marker line. Refused at startup with exit 2 before listening. Like the C pilot it
  re-checks on every `/api/insights` request and requires the same ROOT and state directories as
  at startup; a failure answers `503 {"error":"fixture_invalid",…}` (the C pilot answers
  `200 {"core_error":{"error":"fixture_invalid",…}}`) and the CLI is not run. `--service-dir`
  must not exist yet and must not overlap ROOT (checked through symlinks).
- It uses 4 CLI slots and a 10 s default CLI deadline instead of `okdiskd`'s 8 and 600 s (see
  Resource limits).
- Any request whose path is not exactly `/api/insights` is passed to the real handler with its
  path changed to one the admin site does not route. It still goes through every real guard
  (admission, OPTIONS, framing, Host/Origin/Sec-Fetch-Site, admin header) in production order
  and ends in the real `404 not_found`, so nothing that writes can be reached and the static UI
  is not served.
- SIGTERM/SIGINT drain the admin server the way `okdiskd` does, with a 10 s grace, then exit 0.

## Network and data

The servers bind only 127.0.0.1 ephemeral ports. `check.mjs` talks only to the validated ports
on 127.0.0.1, using `node:http`, which does not use proxy settings. No curl, no downloads and no
other hosts are involved. The fixture, both service directories and all logs live in the scratch
directory. The runner never touches a real OkDisk state, a real store or a running service.

## Dependencies

`bash`, `sh`, GNU make (the runner uses `make --eval` to read `linux/core.mk`), a C compiler
and `libsqlite3` (already required by `make build-core`), Go 1.22+ (only for this benchmark,
found the way `linux/core.mk` finds it), and Node.js (`check.mjs`, and `ok-compare` in full
mode). The parent-death signal is Linux-only; on other systems the cleanup trap is the only
protection.

## Files

- `pilot/compare/run.sh`: the runner.
- `pilot/compare/goinsights/`: Go baseline module (`go.mod`, `main.go`, `fixture.go`,
  `fixture_test.go`, `pdeath_*.go`).
- `pilot/compare/okguard.mjs`: preload for `ok-compare` (above).
- `pilot/compare/test.sh`: negative checks, in a scratch directory under `build/insights-bench`:
  `run.sh` refuses concurrency levels above 4; `go test` of the fixture and argument checks
  (relative, trailing `/`, `..`, bare state dir, missing, wrong, longer, symlinked or directory
  marker, symlinked state, root or parent component, group/other-writable dirs, a fixture
  replaced after startup, `--state`, existing or in-ROOT service dir); the built Go baseline on a
  real `pilot/fixture.sh` fixture refusing `--state`, a bare state dir, a symlinked root and an
  in-ROOT service dir, then answering 503 `fixture_invalid` once the marker is removed; and two
  fake 127.0.0.1 servers that switch to `200 core_error` mid-run, which `ok-compare` alone accepts
  (exit 0) and `ok-compare` with `okguard` refuses (exit 1).
- `pilot/compare/check.mjs`: probes (Go production checks, paired gate, conformance report),
  timing smoke, fixture hash.

The fixture is `pilot/fixture.sh` from the pilot; `--fixture` takes any script with the same
interface, including writing the marker last (both servers refuse a ROOT without it).

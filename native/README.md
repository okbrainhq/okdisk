# Native OKDisk daemon (opt-in, OkCore 0.3)

`build/okdisk-native` is an independent C daemon that serves the production admin UI
(`linux/server/static`) and the non-pool admin API of `linux/server/admin.go` for **one pilot
fixture** (`pilot/fixture.sh`) on 127.0.0.1, on the OkCore 0.3 host library. It runs `okdiskctl`
for every core operation, like `okdiskd`. Nothing else depends on it: `okdiskd`, the Go defaults,
the pilot (`pilot/`) and every existing target are unchanged; the root `Makefile` only includes
`native/native.mk`.

```
build/okdisk-native --fixture ROOT --cli ABSOLUTE_OKDISKCTL [--port N] [--cli-timeout-ms N]
                    [--maint-timeout-ms N] [--shutdown-grace-ms N] [--max-upload BYTES]
```

- The first stdout line is `http://127.0.0.1:PORT/` (flushed; `--port 0`, the default, picks a
  free port). It then serves until SIGINT/SIGTERM.
- `--cli-timeout-ms` (1..55000, default 30000) bounds CLI calls made while answering a request;
  the host's `timeout_ms` is that plus 5 s. `--maint-timeout-ms` (default 0 = none, as `okdiskd
  --maint-timeout 0`) bounds maintenance jobs. `--shutdown-grace-ms` (default 10000) is how long
  shutdown waits for a running job before cancelling it. `--max-upload` is the host's body limit
  (default 1 MiB; 1 GiB when `files.c` or `dav.c` is compiled in); the admin API itself refuses
  JSON bodies over 64 KiB (`413 too_large`, as Go).
- Exit status: 0 after a clean stop, 1 if a job had to be cancelled at shutdown or the host
  failed, 2 for a refused start (usage, CLI, fixture, lock, a store outside the fixture).

## Make targets

| Target | What it does |
|---|---|
| `make native` | `build/okdiskctl` (incremental `build-core`, the real C core) and `build/okdisk-native`. No Go. |
| `make native-check` | every `native/tests/*.sh`, run from the repository root with `BIN=` and `CLI=` (absolute) in the environment. Each script has its own stamp (`build/native/check/NAME.inputs` / `.ok`): it re-runs only when the binary, the CLI, `pilot/fixture.sh` or the script itself changed by content. `NATIVE_TESTS=native/tests/admin.sh` limits the set. |
| `make native-run` | a fresh fixture in `build/native/fixtures/run.XXXXXX/root` (by `pilot/fixture.sh`), then `exec build/okdisk-native` on it (`NATIVE_PORT=N`, default 0). |

Build inputs are tracked by content, as in the pilot: `build/native/build.inputs` holds the SDK
path, `VERSION`, `SHA256SUMS`, compiler and flags (the module set included), the CSP line, and the
`cksum` of every `native/*.c`, `native/*.h` and UI file; it is rewritten only when that changes. The
SDK's `HOST` and `bin/ok-sdk verify` run every time; on failure the stamp is deleted. A `.ok` stamp
is deleted before its script runs and written only after it passed. Measured here: a full build
about 5 s (core included), `make native-check` about 3 s, unchanged about 20 ms; `touch` of a
source or script runs nothing.

### OkCore SDK

Needs OkCore **0.3** (`app.h` refuses an older `ok.h`): `ok_config.write_handler` and
`max_upload` (POST, PUT, PATCH, DELETE and DAV methods), `ok_req_body_fd` / `ok_req_body_size`,
`ok_res_sse`, and `<ok/jobs.h>` (`ok_jobs_new`, `ok_jobs_free`, `ok_jobs_json`, `ok_jobs_cancel`,
`ok_jobs_subscribe`). `NATIVE_SDK` defaults to `$(abspath build/okcore-0.3.0)` (ignored by git):

```sh
make -C ../okcore/build/sdk fetch DEST="$PWD/build/okcore-0.3.0"
make native-check                                  # or NATIVE_SDK=/abs/path/to/a/0.3/sdk
```

Without it `make native` stops with that hint.

## Modules (`native/app.h`)

`native.mk` compiles every `native/*.c`. `main.c` calls `pool_handle`, `files_handle` and
`dav_handle` only when `native/pool.c`, `native/files.c`, `native/dav.c` exist (it defines
`NATIVE_HAVE_POOL` / `_FILES` / `_DAV`), in that order, then `admin_handle`. A handler returns 1 =
not mine, 0 = handled, -1 = internal error (500). The shared `app` struct starts exactly with
`root, state, cli, mu, jobs`; more fields follow. `common.c` exports `app_error`, `app_json`, a
JSON reader and writer, the fixture checks, the catalog guard and the CLI runner `app_cli` (see
`app.h`). Before any module runs, `main.c` has applied the guard policy below and re-checked the
fixture, so modules only add their own route rules (`files.c` decides the admin-header rule for
`/admin/files/...` downloads, `dav.c` its own policy).

## Safety

- **Pilot fixtures only.** `--fixture ROOT` gets the pilot's checks: absolute, canonical, no
  symlink in any component; `ROOT` and `ROOT/state` private directories owned by this user; the
  exact `.okdisk-insights-pilot` marker (opened `O_NOFOLLOW`); `ROOT/stores` must exist. Nothing
  is created before that passes. The daemon then creates `ROOT/native` (0700: `daemon.lock`,
  `jobs.json`, `candidates/`, `tmp/`). Every request except the UI files re-checks all of it,
  including that `ROOT`, `ROOT/state` and `ROOT/native` are still the directories seen at startup:
  otherwise `503 fixture_invalid` and no module runs.
- **One daemon per fixture.** `flock` on `ROOT/native/daemon.lock` (as `okdiskd`'s
  `service.lock`); a second start exits 2.
- **No live data.** Store paths (`POST /api/stores`, `store_paths` of a rebuild) must be existing
  canonical directories strictly below `ROOT/stores` with no symlink (`403 outside_fixture`).
  Every store the catalog lists must be below `ROOT/stores` too: checked at startup (exit 2) and
  before every change (register, remove, mkdir, bin restore/purge/empty, every job; again in the
  job thread right before the CLI runs), so a store registered elsewhere by other means blocks all
  changes; reads still work. Candidates live only in `ROOT/native/candidates`; symlinked
  candidates are not followed. The CLI always gets `--state ROOT/state`.
- **CLI runs** (`common.c`, after the pilot's runner): `fork` + `execve` of the absolute CLI, no
  shell; environment `PATH=/usr/bin:/bin`, `LANG`/`LC_ALL=C.UTF-8` (+ `OKDISK_PROGRESS=1` for
  jobs); stdin `/dev/null`; own process group; `PR_SET_PDEATHSIG` SIGKILL; close-on-exec pipes;
  all signals blocked in the child until `execve`. Deadline, stdout cap (2 MiB minus the reply
  envelope), stderr tail; on timeout or overflow the group gets SIGKILL; cancel sends SIGTERM to
  the group and SIGKILL 2 s later; the child is always reaped and strays in its group killed.
- **Signals** are taken by one thread (`sigwait`); OkCore's workers and the CLI never see them.
  SIGPIPE is ignored. Shutdown: new jobs are refused and `/api/events` streams end, the host
  stops (running handlers finish), a running job gets `--shutdown-grace-ms`, then it is cancelled
  (exit 1).
- **Loopback only.** No LAN listener and no network share: `/api/listener` and `/api/share` answer
  `501 not_implemented`, never a fake success.

## Guard policy (`main.c`, from `admin.go` `ServeHTTP`)

In order: `OPTIONS` → `405 method_not_allowed` (unless a DAV module takes it); a
`Transfer-Encoding` header → `411 length_required`; `Sec-Fetch-Site` other than absent, empty,
`none` or `same-origin` (or sent twice) → `403 cross_site_request`; `GET` of `/`,
`/static/app.js`, `/static/browser.js`, `/static/app.css`, `/static/jetbrains-mono.woff2` → the
embedded files (`/index.html` is 404, as Go); `/api/...` and `/admin/bin...` need
`X-OKDisk-Admin: 1` (sent once) → else `403 admin_header_required`; the fixture re-check; the
modules; `404 not_found`. Host and Origin are checked by the OkCore host (Go: `421 bad_host`,
`403 origin_not_allowed`; OkCore 0.2 answered `403 {"error":"forbidden"}`).

The UI files are byte-identical to `linux/server/static`, except that `index.html` gets one
`<meta http-equiv="Content-Security-Policy">` line with `AdminCSP` (OkCore only sends `X-` response
headers; `frame-ancestors` has no effect in a meta tag and is left out).

## API (`admin.c`)

| Route | Go | Native |
|---|---|---|
| `GET /api/status` | `apiStatus` | `core` from `okdiskctl status` (+ `pool_members: []` as Go's `groupStatus` when no member directory exists), `service` view: listener/share not running, `pool_registry`/`pool_journal` `null`, running job |
| `GET /api/insights` | `apiInsights` | `{"core":…}` / `{"core_error":…}` |
| `POST /api/stores`, `/api/stores/remove` | `apiRegister`, `apiRemoveStore` | same checks and errors (`writeCLIError` with `cli`), paths confined |
| `POST /api/dirs` | `apiMkdir` | replicated directories; `"mode":"shared"` validated, then `501` (pool module) |
| `POST /api/check`, `repair`, `rebalance`, `cleanup/plan`, `cleanup/apply`, `recovery/rebuild`, `recovery/promote` | `submitJob` | `202` job, `409 busy` with `running_job`, `503 shutting_down` |
| `GET /api/recovery/candidates`, `POST /api/recovery/discard` | `apiCandidates`, `apiDiscard` | metadata read with SQLite read-only (`NOFOLLOW`, `query_only`) as `inspectCandidateMeta` |
| `GET /api/jobs`, `/api/jobs/ID`, `POST /api/jobs/ID/cancel` | `JobManager` | same JSON (history of 100, progress from `@OKD_PROGRESS` lines, `Cancelling` → `cancelled`, persisted to `ROOT/native/jobs.json`, `running` → `failed`/`interrupted` after a restart) |
| `GET /admin/bin`, `/admin/bin/ID/browse`, `POST /admin/bin/restore\|purge\|empty` | `handleBin…` | same; member-name items flagged `pool_member_unregistered` (Go without pools) |
| `GET /api/events` | — | native: `text/event-stream` of maintenance jobs (`retry`, then `idle` or the running job, then `event: job` per change, compact job without params/result); a slow reader is dropped (its stream ends) |
| `GET /api/okcore/jobs`, `/api/okcore/jobs/N`, `POST /api/okcore/jobs/N/cancel`, `GET /api/okcore/events` | — | OkCore's `ok_jobs` registry (`a->jobs`, for modules): `ok_jobs_json` (0 = list), `ok_jobs_cancel`, `ok_jobs_subscribe` + `ok_res_sse` |
| `/api/listener`, `/api/share`, `/api/pools…` | | `501 not_implemented` (pools: unless `pool.c` handles them) |

Admin maintenance jobs do not go through `ok_jobs`: the 0.3 contract as specified has no submit
call, and the UI needs Go's job JSON (string ids, kind, params, progress, result, error).

### Compared with `okdiskd`

One-off run (2026-12-16, not part of `native-check`, since it needs Go): `okdiskd` and
`okdisk-native` on two fresh fixtures, 74 requests (every validation error above, guard replies,
status core, insights, mkdir, jobs list after check/rebuild/repair/cleanup-plan, candidates, bin
list/empty), JSON compared after sorting keys and normalising ids, fixture roots, times, inode
numbers and filesystem counters: 72 identical. The two differences: inside the job results of the
final jobs list, data of each fixture (random ids in plan paths and the order they sort in, content
hashes, and the candidate directory: `SERVICE_DIR/candidates` vs `ROOT/native/candidates`); and a
store path through `..`, which Go registers and this daemon refuses by design.

Known differences: no `Retry-After`, `Allow`, CSP/COOP headers (OkCore sends only `X-` headers);
JSON key order and `<`/`>`/`&` escaping of CLI bytes passed through (Go re-encodes); `core_error`
for a timeout/cancel/unstartable CLI is an object (Go sends `null`); CLI calls made while
answering (status, insights, bin, register, mkdir) end at `--cli-timeout-ms` (Go: 60-600 s); a job's result must fit 2 MiB minus 64 KiB (Go: 64
MiB), and `GET /api/jobs` replaces older results by `null` + `"result_omitted":true` once the
reply would pass 2 MiB; candidates that are symlinks are ignored (Go follows them); store paths are
confined (above); a second shutdown signal does not skip the grace period.

## Tests (`native/tests/admin.sh`, 19 checks, about 3 s)

Startup refusals (exit 2, no URL, nothing created); `ROOT/native` layout and lock; UI files
byte-identical (+ CSP line); guard policy; status and insights equal to `okdiskctl`; JSON body
errors; store confinement, register/remove; a store registered outside blocks all changes;
directories; real jobs (check, repair, rebalance moving a directory, a failing rebalance with its
payload, cleanup plan/apply); recovery (rebuild, candidates metadata, promote, discard, symlinks);
bin (list, browse and its query rules, restore, purge, empty); 501/404 routes and OkCore job
routes; per-request fixture re-check; then with a generated fake CLI: exact argv and environment,
error mapping (`core_error` payloads, codes to statuses, passthrough fields, `cli_failed`,
`cli_bad_output`, a locked catalog accepted as a job that then fails), a slow job with progress,
`409 busy`, cancel within 1.5 s (SIGTERM), the event stream, SIGTERM during a job (exit 1, CLI
reaped), SIGKILL (the CLI dies with it), history across restarts with `interrupted`.

## Tested vs missing

- **Not yet run against the real OkCore 0.3.** The 0.3 SDK was not built when this was written
  (`../okcore/build/sdk` is 0.2.0). Everything above was compiled against temporary 0.3
  declarations and run on a temporary mock of the 0.3 host (thread per connection, bodies spooled
  to a temp file, SSE by copying the pipe), kept only under the ignored `build/` and never
  committed. Under that mock the suite also passed with AddressSanitizer + UBSan (no leaks) and
  ThreadSanitizer. To be confirmed with the real 0.3: that `write_handler` receives POST/PUT/
  DELETE/OPTIONS as assumed, `ok_req_body_fd`/`ok_req_body_size` semantics, `ok_res_sse` (headers,
  how long a stream may live versus `timeout_ms`, behaviour at stop), the `ok_jobs` return
  conventions (`ok_jobs_json` writes a NUL-terminated JSON text and returns < 0 with `errno`
  `ENOENT` for an unknown id; `ok_jobs_cancel` likewise), what the host does with
  `Transfer-Encoding: chunked` and its own replies for a bad `Host`/`Origin` or an oversized body.
  The test expects `411` for a chunked body and `403`/`421` for a foreign Host; adjust if the real
  host answers those itself.
- **Missing:** shared directories (pool module), `/admin/files/...` (files module), WebDAV (dav
  module), LAN listener and share, Go's 60 s CLI timeout for status (bounded by the host's 60 s
  `timeout_ms`), keep-alive comments on event streams. The UI was loaded once by hand in the
  offline headless Chromium (Insights and Stores rendered from this daemon's API, scripts and font
  allowed by the CSP tag); no browser test is part of `native-check`.
- Linux only (`pipe2`, `pidfd`, `PR_SET_PDEATHSIG`, `/proc` in tests).

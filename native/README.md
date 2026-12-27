# Optional Reference Native C Daemon (OkCore 0.6.0)

`build/okdisk-native` is the optional reference C daemon (the production default is the stdlib Go
daemon `build/okdiskd`, built by `make build` / `make build-server`). `build/okdisk-native` serves
the production admin UI (`linux/server/static`), the admin API, the file routes
(`/v1/...`, `/admin/files/v1/...`), shared directories (pools: `/v1/dirs`, `/api/pools...`,
verified `/v1/.../transfer`, and WebDAV/direct-API reads and writes) and
WebDAV (`/dav/...`, `/_okdisk/v1/...`) on the vendored OkCore 0.6.0 host library (also builds against
0.4.2, and 0.4.1 with its 1 GiB `OK_MAX_UPLOAD` ceiling). It supports:
- standard daemon mode (`--state STATE [--service-dir DIR] ...`, what `make run` uses), creating
  the fresh service layout when missing or empty (`EXISTING.md`);
- `--existing --state STATE ...` to serve an existing state and service directory without
  ever creating anything, including the user API listener and WebDAV share of its `service.json`
  (`EXISTING.md`, `LISTENERS.md`);
- `--fixture ROOT --cli ABSOLUTE_OKDISKCTL ...` for one pilot fixture (`pilot/fixture.sh`) on
  127.0.0.1.

The admin module runs `okdiskctl` for every core operation; the file and DAV modules call the same
C core in process (`okd_execute` from `build/libokdisk.a`). The binary contains no Go (C, OkCore,
the C core, SQLite, libc).

```sh
# Build and run the C daemon:
make run STATE=var/state SERVICE_DIR=var/state.service ADMIN_PORT=8770

# Direct binary invocation:
build/okdisk-native --cli build/okdiskctl --state var/state --service-dir var/state.service --admin-port 8770

# Pilot fixture mode:
build/okdisk-native --fixture ROOT --cli ABSOLUTE_OKDISKCTL [--port N] [--cli-timeout-ms N]
                    [--maint-timeout-ms N] [--shutdown-grace-ms N] [--max-upload BYTES]
```

- The first stdout line is `http://127.0.0.1:PORT/` (flushed; `--port 0`, the default, picks a
  free port). It then serves until SIGINT/SIGTERM.
- `--cli-timeout-ms` (1..55000, default 30000) bounds CLI calls made while answering a request;
  the host's `timeout_ms` is that plus 5 s. `--maint-timeout-ms` (default 0 = none, as `okdiskd
  --maint-timeout 0`) bounds maintenance jobs. `--shutdown-grace-ms` (default 10000) is how long
  shutdown waits for a running job before cancelling it. `--max-upload` is the fixture host's body
  and share file limit (1..`OK_MAX_UPLOAD`, up to 1 TiB on 64-bit OkCore 0.4.2; default 1 MiB, or
  `min(8 GiB, OK_MAX_UPLOAD)` when `files.c` or `dav.c` is compiled in); the admin API itself
  refuses JSON bodies over 64 KiB (`413 too_large`, as Go). In `okdiskd` / `--existing` mode,
  raise `/v1` and `/admin/files/v1` file limits live via `PUT /api/listener` (`max_upload_bytes`,
  default 1 GiB, up to 1 TiB; saved verbatim and applied without rebinding a same-address user
  listener) and adjust effective staging/share ceilings by restarting with `--max-temp-bytes`
  (default 8 GiB; half for full-file PATCH / `guarded_write_limit`), `--max-transfers` (default 8)
  and `--disk-reserve` (default 256 MiB). All admin, user and pool JSON routes keep a 64 KiB cap.
- Exit status: 0 after a clean stop, 1 if a job had to be cancelled at shutdown or the host
  failed, 2 for a refused start (usage, CLI, fixture, lock, a store outside the fixture).

## Make targets

| Target | What it does |
|---|---|
| `make native` | `build/okdiskctl` and `build/libokdisk.a` (incremental `build-core`, the real C core) and `build/okdisk-native` (linked with `libokdisk.a`, `libokcore.a`, `-lsqlite3`). No Go. |
| `make native-check` | every fast `native/tests/*.sh` (excluding opt-in `large_upload.sh`), run from the repository root with `BIN=` and `CLI=` (absolute) in the environment. Each script has its own stamp (`build/native/check/NAME.inputs` / `.ok`): it re-runs only when the binary, the CLI, `pilot/fixture.sh` or the script itself changed by content. `NATIVE_TESTS=native/tests/admin.sh` limits the set. |
| `make native-check-large` | opt-in real >1 GiB streaming HTTP upload/download verification (`native/tests/large_upload.sh`) across plain and shared directories on `/v1/`, WebDAV and `/_okdisk/v1/` direct API, with disk-free precheck, tiny RAM, bounded tmp under `build/` and rejection/cleanup checks. Requires a 64-bit OkCore 0.4.2 build (`OK_MAX_UPLOAD > 1 GiB`). |
| `make native-dist` | `build/okdisk-native-<os>-<arch>.tar.gz` (relocatable, no Go): `bin/okdisk-native`, `bin/okdiskctl`, `libexec/fixture.sh` (the pilot fixture helper), `okdisk-native-run` (`new-fixture` / `serve` / `ctl`, finds everything next to itself), `README.txt`, `NOTICE.txt` (OkCore SDK MIT licence, SDK digest, dynamic SQLite/libc/libm) and `SHA256SUMS`; reproducible `tar` (sorted, owner 0, mtime 0). |
| `make native-dist-check` | `native/dist/check.sh`: unpacks the tarball into a fresh `build/dist-check.XXXXXX`, checks contents, checksums, no Go in either binary, the daemon's `NEEDED` libraries, then runs it with an empty environment on a fixture made by the bundled helper (UI, admin API, `/v1`, write opt-in, a shared directory, DAV `OPTIONS`/`ETag`, OkCore jobs and SSE, clean SIGINT stop), moves the directory and serves the same fixture again (27 checks). |
| `make native-sdk-check` | `third_party/okcore/test_bundle.sh`: all four bundled SDKs (version, `HOST`, pin, exact manifest incl. `ok/front.h` + `ok/http.h` + `src/ok_http_head.h` + `src/ok_web.c`, modes, ELF/Mach-O targets, macOS 11.0 minimum, glibc <= 2.28) and a host compile/link/run test of the embeddable HTTP API; then `third_party/okcore/test_sdk.sh`: creates an isolated temporary git snapshot and clone (no sibling `../okcore`, no overrides), checks `.gitattributes` (`-text`), `.gitignore` (`*.a`), executable bits, standalone `make native` & `make build`, override precedence, unknown-platform errors, and negative tamper tests. |
| `make native-run` | a fresh fixture in `build/native/fixtures/run.XXXXXX/root` (by `pilot/fixture.sh`), then `exec build/okdisk-native` on it (`NATIVE_PORT=N`, default 0). |

Build inputs are tracked by content, as in the pilot: `build/native/build.inputs` holds the SDK
path, `VERSION`, `SHA256SUMS`, compiler and flags (the module set included), the CSP line, and the
`cksum` of every `native/*.c`, `native/*.h`, UI file, `linux/include/okdisk.h` and
`build/libokdisk.a`; it is rewritten only when that changes. The
SDK's `HOST`, pinned `SHA256SUMS` digest, manifest checksums (`sha256sum -c`) and `bin/ok-sdk verify`
run every time; on failure the stamp is deleted. A `.ok` stamp
is deleted before its script runs and written only after it passed. Measured here: a full build
about 8 s (core included), `make native-check` about 40 s (five scripts), unchanged about 20 ms; `touch` of a
source or script runs nothing. `native-dist-check` about 5 s.

### OkCore SDK

Needs **OkCore >= 0.4.2** (0.6.0 is vendored) for >1 GiB uploads (`OK_MAX_UPLOAD = 1 TiB` on 64-bit) and `ok_res_stream`
zero-stage large-file streaming (`OK_HAS_RES_STREAM`); `app.h` and `net_okcore.h` accept 0.4.1+ and
automatically fall back to staged verified responses when `OK_HAS_RES_STREAM` is absent.

Full, uncompressed prebuilt OkCore 0.6.0 SDKs (commit `e363e73c061c895537d08d339d0163fb1f71f836`) are vendored directly in Git under
`third_party/okcore/<os>-<arch>/` (`darwin-arm64`, `darwin-x86_64`, `linux-x86_64`,
`linux-aarch64`), with per-platform `SHA256SUMS` digests pinned in tracked
`third_party/okcore/sdk.mk`. The Linux SDKs are cross-built with Zig `cc` 0.14.1 targeting
`gnu.2.28` glibc (not musl); the Darwin SDKs with Apple clang 21.0.0 for macOS 11.0+ (build flags in
`third_party/okcore/README.md`). 0.6.0 includes the embeddable sans-I/O HTTP API (`ok/http.h`,
`src/ok_web.c`, and shared head parser `src/ok_http_head.h`, also in `libokcore.a`) and the front
HTTP/1.1 API (`ok/front.h`, in `libokcore.a`); the daemon does not call them directly yet, and
`make native-sdk-check` verifies the bundle layout, symbols, and host HTTP API behavior. A fresh standalone clone builds offline without a sibling `../okcore`
checkout or manual SDK fetch.

`NATIVE_SDK` resolves strictly in order:
1. Explicit `NATIVE_SDK=/abs/path` override (if non-empty)
2. Explicit `OKCORE_SDK=/abs/path` override (if non-empty)
3. In-tree vendored SDK at `third_party/okcore/<os>-<arch>` for the current host (`uname -sm`)

It never falls back to a stale `build/okcore-<version>` directory or a sibling `../okcore/build/sdk`.
Before compiling, embedding assets, or executing any SDK script (`bin/ok-sdk`, `bin/ok-embed`),
every build checks `HOST`, verifies the `SHA256SUMS` digest against the tracked pin in
`third_party/okcore/sdk.mk` (or an explicit quoted `NATIVE_SDK_SUMS=<digest>`, or the preserved
trusted override allowlist when using an explicit `OKCORE_SDK` / `NATIVE_SDK` override without
`NATIVE_SDK_SUMS`), checks every manifest file hash (`sha256sum -c` / `shasum -a 256 -c`), checks
executable bits (`0755` on `bin/ok-sdk` and `bin/ok-embed`), and only then runs
`bin/ok-sdk verify`. Unrecognized host platforms fail with a clear error pointing to explicit
overrides (`OKCORE_SDK` / `NATIVE_SDK_SUMS`).

```sh
# Standalone clone build using the vendored in-tree SDK (no sibling checkout, no env vars):
make native
make native-check native-dist-check
make native-sdk-check

# macOS OKDisk Server.app using the vendored in-tree SDK:
make build
make test-macos

# Explicit SDK override (preserves trusted override digest compatibility, or pin explicitly):
make native OKCORE_SDK=/abs/path/to/okcore-sdk
make native NATIVE_SDK=/abs/path/to/okcore-sdk NATIVE_SDK_SUMS=<reviewed-sha256sums-digest>
```

For layout details, Git protections (`.gitattributes` `-text`, `.gitignore` `*.a` exceptions,
executable bits), and step-by-step SDK refresh instructions, see
[`third_party/okcore/README.md`](../third_party/okcore/README.md).

On macOS, default `make build` and `make build-macos-server` bundle and sign both Go `okdiskd` and
C `okdisk-native` alongside `okdiskctl` in `OKDisk Server.app` (defaulting to Go at runtime with a
**Backend** submenu to switch and persist per app state root); pass `make build BACKEND=go` for a
Go-only app without the OkCore SDK, or `make build BACKEND=c` / `make test-macos BACKEND=c` /
`make native` / `make run BACKEND=c` for C-only builds without Go. `make run` keeps `BACKEND=go`
(`build/okdiskd`) as its default.

## Modules (`native/app.h`)

`native.mk` compiles every `native/*.c`. `main.c` calls `pool_handle`, `files_handle` and
`dav_handle` only when `native/pool.c`, `native/files.c`, `native/dav.c` exist (it defines
`NATIVE_HAVE_POOL` / `_FILES` / `_DAV`), in that order, then `admin_handle`. A handler returns 1 =
not mine, 0 = handled, -1 = internal error (500). The shared `app` struct starts exactly with
`root, state, cli, mu, jobs`; more fields follow (only appended, so a pool module written against
the earlier layout still fits). `common.c` exports `app_error`, `app_json`, a JSON reader and
writer, the fixture checks, the catalog guard, the write opt-in `app_writes_enabled` and the CLI
runner `app_cli` (see `app.h`). Before any module runs, `main.c` has applied the guard policy
below and re-checked the fixture, so modules only add their own route rules.

| Module | Routes | Core access |
|---|---|---|
| `pool.c` (+ `pool_*.c`; see its header) | `/v1/dirs` (list: plain directories and live pools, members hidden; create with `"mode":"shared"`), `/v1/dirs/<pool or member id>…`, the same under `/admin/files`, `POST /api/dirs` with `"mode":"shared"`, `/api/pools…` | `okdiskctl` subprocess (60 s) |
| `files.c` | `/v1/…` (user API: loopback Host, no `Origin`, same-origin `Sec-Fetch-Site`), `/admin/files/v1/…` | in process, `okd_execute` |
| `dav.c` (+ `dav_*.c`) | `/dav/…`, `/_okdisk/v1/<op>` (with `X-OKDisk-API: 1`) | in process, `okd_execute` |
| `admin.c` | every other `/api/…`, `/admin/bin…` | `okdiskctl` subprocess |

**One storage mutation lock** (`a->data_mu`): `dav.c` holds it across the whole engine part of a
request (so its check-then-act sequences, such as `DELETE` with `If-Match`: stat, compare, delete,
are atomic), `files.c` takes it around every mutating core command, `admin.c` around bin
restore/purge/empty, and `pool.c` around every pool write, replay and drained file (it was the
pool module's own write mutex; it now shares this one instead of `a->mu`, which is never held
across a CLI run). A `/v1` write therefore lands either before a DAV conditional DELETE (which
then answers 412) or after it, never in between. Other processes (the maintenance jobs'
`okdiskctl`, an external `okdiskctl`) are fenced only by the core's own state lock.

**Staging** is per run: at startup `main.c` makes `ROOT/native/tmp/run.XXXXXX` with `mkdtemp`
(0700, `a->run_tmp`). `files.c` stages in `RUN/files/{uploads,downloads}`, `dav.c` in `RUN/dav`,
`pool.c` in `RUN/pool` (created with a plain `mkdir`, which fails if it exists; the pool module's
old `ROOT/service/pool-tmp` and its start-up clearing are gone); each unlinks only files it
created there. Nothing that predates the process is cleared, replaced
or removed (the earlier `ROOT/files-staging` and `ROOT/.okdisk-dav-tmp` are no longer used and are
left alone). At exit the empty directories are removed with `rmdir`; a run that crashed leaves its
`run.*` directory behind for inspection (never cleaned automatically).

## Safety

- **Pilot fixtures only.** `--fixture ROOT` gets the pilot's checks: absolute, canonical, no
  symlink in any component; `ROOT` and `ROOT/state` private directories owned by this user; the
  exact `.okdisk-insights-pilot` marker (opened `O_NOFOLLOW`); `ROOT/stores` must exist. Nothing
  is created before that passes. The daemon then creates `ROOT/native` (0700: `daemon.lock`,
  `jobs.json`, `candidates/`, `tmp/`). Every request except the UI files re-checks all of it,
  including that `ROOT`, `ROOT/state` and `ROOT/native` are still the directories seen at startup:
  otherwise `503 fixture_invalid` and no module runs.
- **One daemon per fixture.** `flock` on `ROOT/native/daemon.lock`; a second start exits 2.
  With `pool.c` built in it also holds `okdiskd`'s own lock, `flock` on
  `ROOT/service/service.lock` (the pool files `pools.json` and `pool-ops.json` live in
  `ROOT/service`, an `okdiskd --service-dir`'s layout): while an `okdiskd` (or anything else)
  holds it, the start is refused (exit 2) before any pool file is read or written.
- **Pool start-up order.** `main.c` runs `pool_recover` after `ok_jobs_new` (drains resume as
  jobs) and before `ok_app_open`: an interrupted drain transfer is settled, whole-pool operations
  converge and pending journal steps replay before the URL is printed or any request is served.
- **Registry and journal writes** (`pools.json`, `pool-ops.json`) are temp file + `fsync` +
  `rename` + directory `fsync`. When the rename happened but the directory `fsync` failed, the new
  state is adopted in memory (memory never diverges from the file), the caller gets `500
  pool_registry_unavailable`/`pool_journal_unavailable` with `"in_doubt":true` and rolls nothing
  back (a pool creation keeps its member directories), and every later pool change (writes,
  creation, lifecycle, drains, replays) is refused until a restart loads the files again
  (`GET /api/pools`: `"writes_refused":true`). Reads keep working.
- **A missing `pools.json` is rebuilt from the catalog** (`pool_rebuild.c`, `POOL.md`) as soon as
  `okdiskctl status` is readable and authoritative (at start, on the reconciler timer, on
  `GET /api/pools`, and before creation). While `status` is unreadable or not authoritative, it
  fails closed (`503 unavailable` on creation, `500 pool_registry_unavailable` on bin mutations)
  and never overwrites or creates a registry until `status` is usable. Without member names a
  missing file is an empty registry.
- **Drains never purge the last good copy.** A move that fails before its flip removes the
  destination copy only when the source still proves the listed size and SHA-256; otherwise the
  copy is kept, the transfer stays recorded and the drain waits (settled later). A destination
  file that predates the move is never removed, and every rollback removal of a destination copy
  (also when a recorded transfer is settled) leaves its bin item; only the source of a finished
  move has its bin item purged.
- **`/admin/bin` and shared directories.** The bin goes through the pool module as in Go
  (`pool_bin.go`): member items are shown as items of their pool, the items of one operation as
  one row and a deleted pool as one row; restore, purge, browse and `empty` of those rows run the
  pool layer (conflict check across members, permanent delete of deleted pools first) under
  `a->data_mu`, plain rows go to the core. While the registry or journal cannot be used every
  bin mutation is refused (`500 pool_registry_unavailable`). `/api/status` and `/api/insights`
  group member directories under their pool. Without the pool module (or in existing mode with
  pools not served) the earlier refusal stays: rows of member directories are `409 conflict`.
- **Writes are opt-in for the network-style routes.** `/v1` mutations (POST/PUT/PATCH/DELETE,
  pool creation and pool writes included) and DAV/direct-API writes need `ROOT/.okdisk-dav-writable` (regular file, not a symlink, owned
  by this user, not group/other-writable, exactly `okdisk-dav-writable-fixture 1\n`), re-checked
  per request: `/v1` answers `403 writes_disabled`, DAV `405`, the direct API `403 readonly`
  otherwise. Reads work without it. The admin routes (`/api/…`, `/admin/files/…`, `/admin/bin…`)
  need `X-OKDisk-Admin: 1` instead, as in Go.
- **No live data.** Store paths (`POST /api/stores`, `store_paths` of a rebuild) must be existing
  canonical directories strictly below `ROOT/stores` with no symlink (`403 outside_fixture`). A
  path with nothing at it whose parent is such a directory (or `ROOT/stores`) goes to the CLI as in
  Go, which refuses it (`register`: `400 invalid_path` with `cli`; a rebuild job fails with
  `invalid_path`); the core `lstat`s that last component and refuses a symlink.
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
- **Admin site on loopback only.** The user API listener and the WebDAV share of
  `SERVICE_DIR/service.json` (`ROOT/service` for a fixture, `--service-dir` with `--existing`) run
  as separate OkCore service listeners on their configured specific IPv4 address
  (`LISTENERS.md`); `GET/PUT /api/listener` and `/api/share` are okdiskd's. Both are disabled
  without a `service.json`.

## Guard policy (`main.c`, from `admin.go` `ServeHTTP`)

In order: `OPTIONS` (the host passes it to `write_handler`) → the share answers it on
`/dav/…` (`200`, `DAV: 1`, `Allow`), everything else is `405 method_not_allowed` "OPTIONS is not
allowed", before any other check (as `admin.go` / `userapi.go`); a `Transfer-Encoding` header → `411 length_required` (the host
would accept chunked bodies; the daemon keeps Go's refusal); `Sec-Fetch-Site` other than absent,
empty, `none` or `same-origin` (or sent twice) → `403 cross_site_request`; `GET` of `/`,
`/static/app.js`, `/static/browser.js`, `/static/app.css`,
`/static/vendor/okcore/ok-theme.css`, `/static/jetbrains-mono.woff2` → the embedded files (`/index.html` is 404, as Go); `/api/...`, `/admin/bin...` and `/admin/files...`
need `X-OKDisk-Admin: 1` (sent once) → else `403 admin_header_required` (also for
`/admin/files/v1/.../files/...` downloads, which Go exempts; `files.c` re-checks it); the fixture
re-check; the modules (`pool_handle` first: `/v1/dirs…`, `/admin/files/v1/dirs…`, `POST
/api/dirs`, `/api/pools…`; it decodes a percent-encoded directory id as `files.c` does, so a
member id never reaches `files.c`, and applies the `/v1` user gate and write opt-in itself);
`404 not_found`. Host and Origin are checked by the OkCore host (`403`;
Go: `421 bad_host`, `403 origin_not_allowed`), bodies on GET/HEAD too (`400 {"error":"bad
request"}`).

The UI files are byte-identical to `linux/server/static`, except that `index.html` gets one
`<meta http-equiv="Content-Security-Policy">` line with `AdminCSP` (kept from 0.3 as a second
layer; `frame-ancestors` has no effect in a meta tag). Since 0.4.1 the host itself sends okdiskd's
exact `AdminCSP` header, `Cross-Origin-Opener-Policy: same-origin` and `Date` on every reply of
the admin site (`OK_HTML_POLICY_FORM`), assets, API and host errors alike.

## API (`admin.c`)

| Route | Go | Native |
|---|---|---|
| `GET /api/status` | `apiStatus` | `core` from `okdiskctl status` grouped by `pool_group_status` (member dirs hidden under `pool_members`), `service` view (`listener`, `share`, `notice`, `pool_registry`, `pool_journal`, running job) |
| `GET /api/insights` | `apiInsights` | `{"core":…}` grouped by `pool_group_insights` / `{"core_error":…}` |
| `POST /api/stores`, `/api/stores/remove` | `apiRegister`, `apiRemoveStore` | same checks and errors (`writeCLIError` with `cli`), paths confined |
| `POST /api/dirs` | `apiMkdir` | replicated directories (plain-name clash check via `pool_check_plain_dir_name`); `"mode":"shared"` is created by `pool.c` (`501` in a build without it) |
| `POST /api/check`, `repair`, `rebalance`, `cleanup/plan`, `cleanup/apply`, `recovery/rebuild`, `recovery/promote` | `submitJob` | `202` job, `409 busy` with `running_job`, `503 shutting_down` |
| `GET /api/recovery/candidates`, `POST /api/recovery/discard` | `apiCandidates`, `apiDiscard` | metadata read with SQLite read-only (`NOFOLLOW`, `query_only`) as `inspectCandidateMeta` |
| `GET /api/jobs`, `/api/jobs/ID`, `POST /api/jobs/ID/cancel` | `JobManager` | same JSON (history of 100, progress from `@OKD_PROGRESS` lines, `Cancelling` → `cancelled`, persisted to `ROOT/native/jobs.json` or `SERVICE_DIR/jobs.json`, `running` → `failed`/`interrupted` after a restart). Unlike Go, a cancel never hides a committed change: after SIGTERM the CLI's output is still read for the 2 s grace, and a CLI that exits 0 with its result makes the job `succeeded` (progress `Completed`, "Finished before the cancel took effect") |
| `GET /admin/bin`, `/admin/bin/ID/browse`, `POST /admin/bin/restore\|purge\|empty` | `handleBin…` | grouped and routed through `pool_bin_*` under `a->data_mu` (member rows shown as items of their pool, grouped by operation, deleted pool as one row; conflict-checked restore, purge and empty; `409` fallback only in builds without the pool module) |
| `GET /api/events` | — | native: `text/event-stream` of maintenance jobs (`retry`, then `idle` or the running job, then `event: job` per change, compact job without params/result); a slow reader is dropped (its stream ends) |
| `GET /api/okcore/jobs`, `/api/okcore/jobs/N`, `POST /api/okcore/jobs/N/cancel`, `GET /api/okcore/events` | — | OkCore's `ok_jobs` registry (`a->jobs`, for modules): `ok_jobs_json` (0 = list), `ok_jobs_cancel`, `ok_jobs_subscribe` + `ok_res_sse` |
| `/api/pools…` | `pools.go` | `pool.c` (registry, journal, check, rename/delete/restore/purge, members, drain on `a->jobs`, forget lost disk and lost-files list) |
| `GET/PUT /api/listener`, `/api/share` | `admin.go` | `net_admin_handle` (`LISTENERS.md`, OkCore 0.4.1 service listeners; `admin.c`'s `501` fallback is unreachable when `net_service` is open) |

Admin maintenance jobs do not go through `ok_jobs`: the 0.3 contract as specified has no submit
call, and the UI needs Go's job JSON (string ids, kind, params, progress, result, error).

### Compared with `okdiskd`

One-off run (2026-12-16, on the earlier mock 0.3 host, not repeated with the real SDK; not part of
`native-check`, since it needs Go): `okdiskd` and `okdisk-native` on two fresh fixtures, 74 requests (every validation error above, guard replies,
status core, insights, mkdir, jobs list after check/rebuild/repair/cleanup-plan, candidates, bin
list/empty), JSON compared after sorting keys and normalising ids, fixture roots, times, inode
numbers and filesystem counters: 72 identical. The two differences: inside the job results of the
final jobs list, data of each fixture (random ids in plan paths and the order they sort in, content
hashes, and the candidate directory: `SERVICE_DIR/candidates` vs `ROOT/native/candidates`); and a
store path through `..`, which Go registers and this daemon refuses by design.

Known differences: the admin site sends `AdminCSP` and `Cross-Origin-Opener-Policy: same-origin`
headers via OkCore 0.4.1 (`OK_HTML_POLICY_FORM`, plus the CSP meta tag in `index.html`); `Retry-After` on a 503
(30 for CLI errors outside Go's `noRetryCodes`, the file budget and pools) and `Allow` on the
bin's and the file routes' 405 are sent, but not the `Retry-After: 5` of a shutting-down admin server;
JSON key order and `<`/`>`/`&` escaping of CLI bytes passed through (Go re-encodes); `core_error`
for a timeout/cancel/unstartable CLI is an object (Go sends `null`); CLI calls made while
answering (status, insights, bin, register, mkdir) end at `--cli-timeout-ms` (Go: 60-600 s); a job's result must fit 2 MiB minus 64 KiB (Go: 64
MiB), and `GET /api/jobs` replaces older results by `null` + `"result_omitted":true` once the
reply would pass 2 MiB; candidates that are symlinks are ignored (Go follows them); store paths are
confined (above); a second shutdown signal does not skip the grace period.

## Tests (`make native-check`: 13 scripts in `native/tests/*.sh`)

`make native-check` runs all 13 scripts in `native/tests/`: `admin.sh`, `dav.sh`, `dav_compat.sh`,
`existing.sh`, `existing_init.sh`, `files.sh`, `jobhistory.sh`, `listeners.sh`, `pool.sh`,
`pool_compat.sh`, `pool_safety.sh`, `pool_share_write.sh` and `pool_transfer.sh`. See also
`EXISTING.md`, `LISTENERS.md`, `DAV.md` and `POOL.md` for details of the newer suites (each
supports `OKDISKD=/abs/okdiskd` or `GO_DAV=/abs/okdisk-dav` for Go parity runs).

### `native/tests/admin.sh` (20 checks)

Startup refusals (exit 2, no URL, nothing created); `ROOT/native` layout and lock; UI files
byte-identical (+ CSP line); guard policy; status and insights equal to `okdiskctl`; JSON body
errors; store confinement, register/remove; a store registered outside blocks all changes;
directories; real jobs (check, repair, rebalance moving a directory, a failing rebalance with its
payload, cleanup plan/apply); recovery (rebuild, candidates metadata, promote, discard, symlinks);
bin (list, browse and its query rules, restore, purge, empty); 501/404 routes and OkCore job
routes; per-request fixture re-check; then with a generated fake CLI: exact argv and environment,
error mapping (`core_error` payloads, codes to statuses, passthrough fields, `cli_failed`,
`cli_bad_output`, a locked catalog accepted as a job that then fails), a slow job with progress,
`409 busy`, cancel within 1.5 s (SIGTERM), the event stream, a cancel after the CLI committed
(the job stays `succeeded` with its result), SIGTERM during a job (exit 1, CLI reaped), SIGKILL
(the CLI dies with it), history across restarts with `interrupted`; `OPTIONS` is the app's `405`,
`Allow` on the bin's 405s; with `pool.c` built in, shared mode is routed to it. Also: `/admin/files…` without
the admin header (GET, PUT, DELETE, POST, downloads) is `403`, both event streams
(`/api/events`, `/api/okcore/events`) come through the host's `ok_res_sse` as
`text/event-stream` (`event: ready` from `ok_jobs`).

### `native/tests/files.sh` (229 checks)

The `/v1` and `/admin/files/v1` routes on the real core: user-listener guards, the `/v1` write
opt-in (refused without the marker, with a group-writable or symlinked marker, catalog unchanged),
directories, folders, uploads (conditional, attrs, ranges), verified downloads (Range, `405` on
HEAD as Go, no download headers on a `416`, damaged replicas), transfers between directories
(request errors, copy with the modification time, same bytes = already present, `409 exists` with
the report, overwrite, move into the bin, folders with empty subfolders, a merge that skips a clash,
a shared destination copied through `pool_transfer.c`, a member `404`, the admin mirror), the bin through `admin.c`, the admin mirror (admin header for every method,
admin writes without the `/v1` opt-in), parallel uploads/downloads, per-run staging (0700, empty
afterwards, removed at exit) and files that predate the server in `ROOT/files-staging`,
`ROOT/native/tmp` and `ROOT/.okdisk-dav-tmp` left byte-identical; `Allow` on 405, `ETag` and
`Content-Disposition` on downloads.

### `native/tests/dav.sh` (251 checks)

PROPFIND/GET/HEAD/PUT/MKCOL/DELETE/MOVE/COPY/PROPPATCH and the direct API against `okdiskctl`'s
view, the write gate (marker mode, content, symlink, fixture), and 40 rounds of a DAV `DELETE`
with `If-Match` racing a `/v1` `PUT` of new bytes: the new bytes always survive (without the shared
lock this fails within a few rounds), plus per-run DAV staging; `OPTIONS` (`DAV: 1`, read-only
and writable `Allow`, cross-site refused), standard `ETag` and `Allow`.

### `native/tests/pool.sh` (109 checks)

The pool module's own suite (creation rules, placement, the one-path-one-member rule, browse,
capacity, folders, moves through the journal, a store away, crash points with SIGKILL and replay,
drain with restart, rename/delete/restore/purge, a corrupt journal never overwritten) plus the
integration regressions: the `/v1` user gate (same-origin `Origin`, foreign `Host`), the write
opt-in (no registry is written without it), a percent-encoded member id refused on `/v1`, the
admin mirror and for uploads (without the decoding fix the upload lands in the hidden member:
verified by building that mutation), the admin header on the mirror, the WebDAV root not listing
members, `Retry-After: 30` on a 503, staging in `RUN/pool` (0700), and files planted before the
first start in `ROOT/service/pool-tmp` and `ROOT/native/tmp` still byte-identical after every
restart and SIGKILL of the suite.

### `native/tests/pool_safety.sh` (57 checks)

Review fixes, with the test hooks `OKDISK_POOL_TEST_FAULT=POINT:N` (`reg_dirsync`, `jr_dirsync`:
the Nth registry/journal write reports a failed directory `fsync` after its rename;
`drain_verify`: the Nth drain verify fails) and `OKDISK_POOL_TEST_HOLD=POINT:N:MARKER` (waits at
a pause point until MARKER is removed; both are logged as testing only): `service.lock` and
`daemon.lock` held, a held `service.lock` refuses the start; a rename crashed after its first
member commit is replayed before the URL is printed (no request made); an in-doubt registry write
(pool kept, members kept, listed, every change refused, files unchanged, reads served, a restart
recovers) and journal write (entry pending in file and memory, writes refused, the restart replays
it); four drain undo cases (an equal destination copy kept with no bin row; a removed copy's bin
row left; the source deleted or overwritten with the same size while the copy is held: copy kept,
transfer recorded, settled by cancel); a bin restore and a plain `/v1` write wait while a drain
holds `a->data_mu`; `/admin/bin` restore/purge/empty of member rows go through the pool layer
(including a registered member renamed to a plain name); a missing `pools.json` with members is
rebuilt from the catalog at start; the run's own staging directory is empty and removed at a clean
stop, earlier ones left. About 10 s.

With the final SDK the first four scripts also passed under AddressSanitizer + UBSan (leaks on) and
ThreadSanitizer builds (`make native BUILD=build/asan NATIVE_SDK=$PWD/build/sdk-final
CFLAGS='-fsanitize=…' LDFLAGS='-fsanitize=…'`, then the scripts with that `BIN`), and
`native-check` passed cold and warm (nothing re-run) with an empty environment, `PATH` led by a
`go` that records any call, and `GO=` pointing at it: no call was recorded.

## Tested vs missing

- **Run against OkCore 0.4.2** (`SHA256SUMS` digest `ddcb3934…7eb9`, 2026-12-16): `native-check`
  (14/14 scripts), `native-check-large` (real 1,075,838,976-byte uploads across plain/pool `/v1/`,
  WebDAV, and `/_okdisk/v1/` direct API plus PATCH past 1 GiB and 413 rejection/cleanup),
  `native-dist-check` (27/27), `native/compat/net/run.sh` (ASan+UBSan, 74/74), and
  `make test-backend` (197/197).
- **Earlier: OkCore 0.4.1** (`SHA256SUMS` digest `0910c905…f364`, 2026-12-16): every
  `native-check` script, `native/compat/net/run.sh` and the Go round trips (`existing.sh`,
  `listeners.sh` with `OKDISKD`, `dav_compat.sh` with `GO_DAV`); `listeners.sh`, `existing.sh`,
  `dav.sh` and `admin.sh` also under ASan + UBSan (halt on error, leaks on).
- **Earlier: the final OkCore 0.3.0** SDK (`SHA256SUMS` digest `00d0d93b…c6d0`, verified by
  `ok-sdk verify`; 2026-12-16). Host behaviour: GET bodies are refused by the host (`400`), a
  foreign `Host`/`Origin` is the host's `403`, and stop signals must be blocked before
  `ok_jobs_new` starts its threads (otherwise a SIGINT inherited as ignored was discarded and the
  daemon never stopped). `OPTIONS` reaches the app since the final SDK.
- **Remaining limits of the pool safety work (2026-12-16):** the in-doubt fence lasts until a
  restart (no in-process re-read); `service.lock` fences an `okdiskd` only when it uses
  `ROOT/service` as its `--service-dir`, and `okdiskctl` run by hand is fenced only by the core's
  state lock; the drain undo proof uses the core's recorded size and SHA-256 (a listing), not a
  re-read of the source bytes; settling a recorded transfer after a restart still has no SHA-256
  of the source in the journal (format v1). The fault/hold hooks are environment variables read
  at start (testing only, logged).
- **Linux candidate limits (OkCore 0.4.2; also in the top-level README):** writing
  inside a shared directory works over WebDAV (`PUT`, `MKCOL`, `DELETE`, `MOVE`, file `COPY`,
  `PROPPATCH` mtime, `LOCK` of an unmapped name) and the OKPhotos direct API (`init`, `mkdir`,
  `put`, `replace`, `rename`, `remove`, `rmdir`), matching `okdiskd` (including `405` for WebDAV
  `COPY` of a collection inside a pool); WebDAV `MOVE`/`COPY` *across* top-level directories with
  a shared directory on either side stays `405` (use `/v1/…/transfer` or the admin UI's "Move to
  another directory"); share writes and `/v1/…/transfer` involving a pool probe every member per
  decision and hold the single in-process write lock (`a->data_mu`) throughout; PUT pre-check
  before the body is not done; upload/transfer/PATCH/SETATTR limits follow live `service.json`
  `max_upload_bytes` (default 1 GiB, up to 1 TiB, applied in place without rebinding a same-address
  listener) clamped to `--max-temp-bytes` (default 8 GiB, half for full-file PATCH /
  `guarded_write_limit`; restart with a higher `--max-temp-bytes` to stage larger files) and
  `OK_MAX_UPLOAD` (1 TiB on 64-bit 0.4.2, 1 GiB on 32-bit or 0.4.1), with finite pre-spool ceilings
  and a shared transfer reservation budget across `/v1`, pool, WebDAV and direct share; OkCore
  host limits (foreign `Host` `403` not `421`, Origin refusals `forbidden`, duplicated headers
  refused, two equal `Content-Length` `400`, 16 extra reply headers, no settable `Content-Range`,
  `If-Range` makes a full `200`, no `Retry-After: 5` on the admin site while shutting down); DAV
  locks and dead properties are per process and lost at restart, and `/v1` writes do not consult
  DAV locks (as Go); the mutation lock (`a->data_mu`) is in-process only; no browser test is part
  of `native-check`. `native/compat/wire/README.md` lists remaining wire differences.
- **Run on macOS (Darwin arm64) against OkCore 0.4.2** (explicitly pinned reviewed local SDK
  `SHA256SUMS` digest `ff75d89d…6762`, `OK_HAS_RES_STREAM=1`, 2026-12-17): `make native` (zero Go
  invocations, system dylibs only: `/usr/lib/libsqlite3.dylib`, `/usr/lib/libSystem.B.dylib`),
  `make native-check` (15/15 scripts including `dav.sh`, `dav_compat.sh`, `dav_streaming.sh`,
  `upload_limits.sh`, `pool*.sh`, `existing*.sh`, `listeners.sh`), `make native-dist-check`
  (27/27, `okdisk-native-darwin-arm64.tar.gz`), `native/compat/net/run.sh` (ASan+UBSan, 77/77),
  Go round-trip parity runs (`dav_compat.sh` with `GO_DAV` 360/360; `existing.sh` 22/22,
  `existing_init.sh` 17/17, `listeners.sh`, `pool_share_write.sh` 13/13, `pool_transfer.sh` 37/37
  with `OKDISKD`), and `native/compat/wire/run.sh` (78/78 routes, 408/414 status equal, 390/414 no
  status/payload diff, 0 setup errors).
- **Platform notes (Linux & macOS via `native/platform.h`):** Linux keeps its exact syscalls
  (`pipe2`, `getrandom`, `renameat2(..., RENAME_NOREPLACE)`, `/proc/self/exe`, `PR_SET_PDEATHSIG`,
  `pidfd_open`, `O_TMPFILE`, `memfd_create`). On macOS, `native/platform.h` uses atomic
  `posix_spawn` with `POSIX_SPAWN_CLOEXEC_DEFAULT | POSIX_SPAWN_SETPGROUP | POSIX_SPAWN_SETSIGDEF |
  POSIX_SPAWN_SETSIGMASK` for all CLI child launches (no `fork()` or exec-error pipe on Darwin, so
  concurrent `pipe()`/`socketpair()`/`dup()` descriptors can never leak across `exec`),
  `arc4random_buf`, `renameatx_np(..., RENAME_EXCL)`, `_NSGetExecutablePath` + `realpath`,
  `mkostemp`+`unlink` staging, and `waitid` + `poll` backoff; `main.c` resets
  `SIGINT`/`SIGTERM`/`SIGUSR1` to `SIG_DFL` after blocking so `sigwait` receives `SIGINT` even when
  inherited as `SIG_IGN` in background shell jobs. macOS has no kernel `PR_SET_PDEATHSIG` (matching
  Go `okdiskd` on macOS): SIGTERM/SIGINT/cancel/timeout kill the CLI process group, while `SIGKILL`
  of the daemon itself does not automatically kill an already-exec'd child.

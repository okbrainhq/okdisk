# OkCore Insights pilot (opt-in)

A first C migration pilot: OKDisk's admin **Insights** page served by a small C program on the
OkCore host library, reading a **scratch fixture only**. It is separate from `okdiskd`, the admin
site and every existing build or test target; nothing in the product depends on it.

```
build/okdisk-insights --fixture ROOT --cli ABSOLUTE_OKDISKCTL [--cli-timeout-ms N]
```

- Prints `http://127.0.0.1:PORT/` (ephemeral loopback port) as its first stdout line, flushed, then
  serves until SIGINT/SIGTERM (exit 0).
- `GET /` and the assets: the embedded UI (`insights/web/`) with the SDK's `web/ok.js` and
  `web/ok.css`. No dependencies, no HTML strings (DOM + `textContent` only), meta CSP
  `default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'`.
- `GET /api/insights`: every request runs `ABSOLUTE_OKDISKCTL --state ROOT/state insights` and
  answers 200 with the envelope of `apiInsights` in `linux/server/admin.go` for a catalog without
  shared directories: `{"core":<CLI object>}`, or `{"core_error":{...}}`. It requires
  `X-OKDisk-Admin: 1` (the UI client sends it); see [Request checks](#request-checks).

## Make targets

| Target | What it does |
|---|---|
| `make okcore-pilot` | build `build/okdiskctl` (incremental `build-core`) and `build/okdisk-insights` |
| `make okcore-check` | `jsonv_test` plus `pilot/test/check.sh` (below). Re-running with nothing changed is a no-op (see below); it never runs the core test suites |
| `make okcore-run` | make a fresh fixture in `build/pilot/fixtures/run.XXXXXX/root` and serve it |

All builds are offline and need only `cc`, `make`, `sh`, `ar`/`sqlite3` (already needed by the core),
`cksum` and the OkCore SDK. Tests also use `curl` (own loopback only, `--noproxy 127.0.0.1 --globoff`, exact
URL validated from the first stdout line) and `ps`. No Go, Python or Node at build or run time.

### OkCore SDK

Needs OkCore **0.2+** (`main.c` refuses to compile against an older `ok.h`). By default it uses the
vendored, SHA256SUMS-pinned OkCore **0.6.0** SDK under `third_party/okcore/<os>-<arch>/` via the
same resolution and pre-execution verification (`third_party/okcore/sdk.mk`) as `native/native.mk`:

```sh
make okcore-check                                                          # vendored 0.6.0 SDK
make okcore-check OKCORE_SDK=/abs/path/to/sdk NATIVE_SDK_SUMS=<sha256>     # reviewed override
```

Explicit `NATIVE_SDK=/abs/path` or `OKCORE_SDK=/abs/path` overrides follow the same integrity
policy as `native/native.mk` (the SDK's `SHA256SUMS` digest must match a pinned/allowlisted digest
or an explicit `NATIVE_SDK_SUMS=<digest>`). It never falls back to `build/okcore-*` or a sibling
`../okcore/build/sdk`. On macOS, `pilot/pilot.mk` adds `-D_DARWIN_C_SOURCE` so `make okcore-pilot`
builds without extra `CFLAGS` (full `pilot/test/check.sh` remains Linux-oriented).

OkCore 0.2 features used: `.workers = 4` (handlers, and so every CLI wait, run on C worker threads;
linked with `-pthread`), `ok_res_bytes` up to `OK_MAX_BYTES` (2 MiB), `ok_req_header`, a `fallback`
handler for the UI assets, and `timeout_ms` = CLI deadline + 5 s so the CLI deadline always fires
first.

### What `make` re-checks (content, not mtimes)

- `build/pilot/build.inputs`: SDK path, `VERSION` and `SHA256SUMS`, compiler and flags, and `cksum`
  of every pilot C source, header, web asset and `jsonv_test.c`. Rewritten only when that content
  changes, so an edit that keeps an old mtime, a revert, a flag change or a different SDK rebuilds.
  Every run first verifies `HOST`, the pinned `SHA256SUMS` digest, every manifest file hash,
  executable bits, and only then runs `bin/ok-sdk verify`; on failure the stamp is deleted and
  nothing builds.
- `build/pilot/check.inputs`: `cksum` of the built `okdisk-insights` and `jsonv_test`, of
  `build/okdiskctl`, `pilot/fixture.sh` and `pilot/test/check.sh`, plus the CLI path. A rebuild
  that produces identical binaries does not re-run the tests.
- `build/pilot/check.ok` is deleted before the tests start and written only after a full pass, so a
  failed or interrupted run never leaves a success stamp. With nothing changed `make okcore-check`
  takes about 25 ms (SDK verify included) and never runs the core test suites.

## The fixture (`pilot/fixture.sh`)

```sh
sh pilot/fixture.sh ABSOLUTE_NEW_ROOT ABSOLUTE_CLI
```

Creates only `ROOT` (by `mkdir`: it must not exist, its parent must, and the path must be canonical,
`[A-Za-z0-9._/-]` only). Inside, with real `register`, `mkdir` and `put` CLI calls: stores
`ROOT/stores/alpha` and `ROOT/stores/beta`, the catalog in `ROOT/state`, directories `photos` (R=1),
`docs` (R=2), `music` (R=1), `empty` (R=1) with 13 generated files (2.69 MiB). The marker
`ROOT/.okdisk-insights-pilot` is written last; on failure `ROOT` is removed. The pilot only reads
the fixture, so one fixture can serve many runs (benchmarks included; those live in `pilot/compare/`
and `docs/insights-bench.md`, owned separately).

## Safety rules

- **Only pilot state.** `--fixture ROOT` is refused unless `ROOT` is absolute and canonical with no
  symlink in any component, `ROOT` and `ROOT/state` are real directories owned by this user and not
  group/other writable, and `ROOT/.okdisk-insights-pilot` is a regular file (opened `O_NOFOLLOW`)
  with the exact marker line. This is re-checked on every request, and the directories must keep
  the identity they had at startup; otherwise the reply is `core_error` `fixture_invalid` and the
  CLI is not run.
- **Nothing from HTTP reaches the CLI.** The only route is the exact path `/api/insights`; the
  query is ignored; argv is fixed at startup (`CLI --state ROOT/state insights`).
- **No shell.** On Linux `fork` + `execve` of the absolute CLI path (the child, a separate copy of
  memory, makes only async-signal-safe system calls with all signals blocked until `execve`, and
  reports a failure's errno over a close-on-exec pipe) with the environment
  `okdiskd` uses (`PATH=/usr/bin:/bin`, `LANG`/`LC_ALL=C.UTF-8`), stdin `/dev/null`, its own process
  group, default signal dispositions, and `PR_SET_PDEATHSIG` = SIGKILL, so a SIGKILLed server takes
  the running CLI with it. Pipes are created atomically close-on-exec (`pipe2`). Elsewhere:
  `posix_spawn` with pipes made under a spawn lock, no parent-death signal.
- **Bounded.** One deadline (default 10 s, `--cli-timeout-ms` 1..30000) covers spawn to exit;
  stdout is capped at the response limit minus the envelope; stderr keeps its last 4 KiB (500 bytes
  reported). On timeout, oversized output or a pipe error the whole process group gets SIGKILL;
  the child is always reaped, and stray processes in its group are killed even on success. When
  both pipes close before the exit, the wait for the exit sleeps on a `pidfd` (Linux; elsewhere
  0.1 ms doubling to 5 ms backoff), still bounded by the deadline.
- **Reply size.** stdout is capped so `{"core":…}` is at most `OK_MAX_BYTES`; a CLI error payload
  that would not fit the longer `{"core_error":…}` envelope is `cli_output_too_large` (not a 500).

## Request checks

Every request first passes the `Sec-Fetch-Site` part of `checkHostOrigin` in `admin.go`: absent,
empty, `none` or `same-origin` pass, any other value is `403 {"error":"cross_site_request",...}`.
`/api/insights` then needs `X-OKDisk-Admin: 1` (`checkAdminHeader`, surrounding spaces ignored),
else `403 {"error":"admin_header_required",...}`. Both are read with `ok_req_header`, so a header
sent twice is refused too (Go reads only the first value). The UI assets are served by the
`fallback` handler rather than the host's asset table so they get the same check; unknown paths
are `404 {"error":"not_found",...}`. The OkCore host itself refuses a `Host` other than
`127.0.0.1:PORT`/`localhost:PORT` and a foreign `Origin` before any handler runs, with
`403 {"error":"forbidden"}` (Go: `421 bad_host` / `403 origin_not_allowed`).

## Envelope compared with `linux/server/admin.go`

| Case | `okdiskd` | pilot |
|---|---|---|
| success | `{"core":…}` | same; the CLI bytes are embedded verbatim after strict validation |
| CLI prints `{"error":"…"}` (any exit code) | `{"core_error":<that object>}` | same |
| non-zero exit, no JSON error | `{"core_error":{"error":"cli_failed","exit_code":N,"message":<stderr tail>}}` (signal: `-N`) | same |
| exit 0, not a JSON object | `cli_bad_output` | same; stricter: stdout must be exactly one JSON object |
| timeout / output too large / cannot start | `{"core_error":null}` (the Go `CliError` has no payload) | `{"core_error":{"error":"timeout"\|"cli_output_too_large"\|"cli_unavailable","message":…}}` |
| pilot fixture check failed | n/a | `{"core_error":{"error":"fixture_invalid",…}}` |

Measured on fresh fixtures (2026-12-16): `okdiskd`'s `/api/insights` and the pilot's were
identical after key sorting and zeroing the live filesystem counters, for success, `cli_failed`, a
CLI `locked` error and `cli_bad_output` (OkCore 0.1.0 build); on OkCore 0.2.0 the 403 bodies for a
missing or wrong `X-OKDisk-Admin` and a cross-site `Sec-Fetch-Site` (API and `/`) were byte
identical to `okdiskd`'s. JSON key order and `<`/`>`/`&` escaping can differ (Go re-encodes; the
pilot passes the CLI's bytes through). The `null` row is from reading `apiInsights` and
`Cli.RunWithOptions`, not a run (the Go deadline is 60 s).

Other differences from the admin site: no CSP/COOP response headers (`ok_res_header` only allows
`X-` names; the page sets a meta CSP, and the host sends `Cross-Origin-Resource-Policy`,
`Referrer-Policy` and `nosniff`), GET/HEAD only, no shared-directory grouping (the fixture has no
shared directories).

## Tests (`make okcore-check`)

`build/pilot/jsonv_test`: the validator that decides what may be embedded (`error` detection,
escapes, numbers, trailing data, bad UTF-8, control characters, NUL, depth limit 64).

`pilot/test/check.sh` (23 checks, about 8 s), in a fresh `mktemp -d` under `build/pilot/` (removed
on success, kept for inspection on failure):

1. `fixture.sh` makes a fixture; refuses existing, relative, odd-character, `..` and missing-parent
   roots and a non-executable CLI, leaving nothing behind.
2. Startup refusals (each bounded by `timeout 5`; exit 2, the expected reason on stderr, nothing on
   stdout): missing/duplicate/unknown options, bad timeouts, relative or non-executable CLI, a
   plain state dir without marker, a wrong or symlinked marker, a symlinked or group-writable
   `state`, a group-writable root, a symlinked root, a root under a symlinked parent, `ROOT/` and
   `ROOT/state/..`.
3. Real CLI: URL line, UI assets (and that `app.js` sends `X-OKDisk-Admin: 1`), `{"core":…}` equal
   byte for byte to `okdiskctl insights` run directly (filesystem counters zeroed); the request
   checks above (missing, `0`, empty and repeated admin header, HEAD, cross-site / same-site /
   wrong-case / repeated `Sec-Fetch-Site` on the API and assets, the allowed values, bad
   Host/Origin); a `put` and a `delete` visible on the next request; query ignored, POST 405,
   other paths 404, HEAD; 20 long-path files making the real reply larger than 16 KiB, then 8
   parallel requests on the 4 workers each matching the CLI, no child processes left; marker
   removal detected per request; `state` or the root swapped after startup for a new directory or
   a symlink to the original refused (and the swapped-in directory left untouched); a snapshot of
   the fixture (names, types, sizes, inodes, modes, m/ctimes, checksums) unchanged across the
   request-only steps; clean SIGINT exit.
4. Fake CLI (a generated `sh` script): exact argv and minimal env, no inherited sockets; every
   `core_error` shape above; a bounded, sanitised (invalid UTF-8 → `?`) and escaped stderr tail;
   a hung CLI and the grandchild holding its pipe killed at the deadline; 3 MB of stdout cut off
   and the process killed; a reply of exactly 2 MiB served and one byte more refused, for both
   `core` and `core_error` envelopes; a CLI that closes its pipes and exits 300 ms later reports its
   real status, one that closes them and hangs is killed and reaped at the deadline; a hung CLI
   does not delay other API and asset requests (each answered within 1 s); SIGTERM while a CLI
   hangs exits 0 after the deadline with the CLI reaped; SIGKILL of the server kills the running
   CLI (no orphan).

## Limits

- Pilot only: one fixture per process, read-only, Linux (fork, `PR_SET_PDEATHSIG`, pidfd,
  `waitid` `WNOWAIT`, `/proc` in tests; other systems compile the `posix_spawn` fallback, untested). Store paths in the reply are the fixture's own paths.
- Four workers: a fifth concurrent request whose CLI hangs waits in the host queue for a free
  worker (up to the CLI deadline). Large replies count against the host's 16 MiB
  `OK_MAX_REPLY_MEMORY`; beyond it the host answers 503 `busy`.
- Shutdown waits for running handlers, so SIGTERM during a hung CLI takes up to the CLI deadline.
- After SIGKILL the reap is a blocking `waitpid`; a CLI stuck in uninterruptible I/O would hold
  that worker until the kernel lets it die.
- A process that leaves the CLI's process group (`setsid`) is out of reach of the group kill; the
  real CLI never forks. The parent-death signal reaches only the CLI itself, not processes it
  starts, and fires when the spawning worker thread dies (OkCore workers live until shutdown,
  which reaps every CLI first).
- Only `CC` and the flags are recorded, not the compiler binary: a compiler upgrade under the same
  name needs `rm -rf build/pilot` (or any flag change) to rebuild.

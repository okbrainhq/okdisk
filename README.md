# OKDisk

> [!WARNING]
> **OKDisk v2 for Linux (`okdiskctl` / `linux/`) has not been validated on real hardware. Do not use
> it as the sole or primary copy of any data yet.** Keep an independent, verified copy of everything
> you put in it.
>
> Current status (v2 at `8d106a0` plus the integration fixes in
> [`linux/testing/INTEGRATION.md`](linux/testing/INTEGRATION.md)):
>
> - Every release blocker the fault matrix found (**F1** stale success after a rolled-back STATE DB,
>   **F5** cleanup erasing live data after one bad DB page, **F2** EIO during repair quarantining
>   intact copies) and the other findings (F3, F4, F6, F7) are fixed. So are the crash-suite and
>   daemon-lifetime findings, and the integration defects found when the branches were combined
>   (a transient catalog read error answered as an empty catalog / `not_found`, or re-applying an
>   idempotent retry).
> - The strict composite gate `make durability-gate` (quick baseline, fault matrix, media, catalog
>   proof, proof×EIO×journal interaction, hot-journal recovery, daemon lifetime, and the full
>   exhaustive crash matrix) passes on that build. Results are in `INTEGRATION.md`.
> - **What that evidence is not:** every fault is *injected* in software (an `LD_PRELOAD` shim, `SIGKILL`
>   at syscall boundaries, edited files) on one Linux host with tmpfs/ext4 scratch directories.
>   Nothing simulates power loss or drops un-fsynced page cache. No real failing disk, USB enclosure,
>   NFS/FUSE/exFAT filesystem or device with a lying write cache was tested. See
>   [`linux/FORMAT.md` §9](linux/FORMAT.md#9-known-limitations-honest-list).
> - Never restore `STATE/okdisk.db` by copying a file. Recover with `rebuild` + `promote` from the
>   stores. An older copy is now refused (`conflict`) rather than served, but it still has to be
>   rebuilt.
>
> `make test` is a quick functional baseline only. A green `make test` says nothing about durability;
> run `make durability-gate` for that.

OKDisk is a SwiftPM implementation of a reliable, rsync-like folder backup/restore system for macOS,
built around a single local SQLite database and ordinary destination folders.

## Architecture (local DB redesign)

OKDisk is reduced to its rsync-like core:

- **One local database is the only state.** `okdisk.db` (SQLite) knows the destinations, source
  folders, replica pinning, schedules, and run history. There is no per-destination event log, no
  replay, and no cross-destination coordination.
- **Destinations hold only payloads + tiny markers.** Each replica is a plain mirror at
  `data/hosts/<hostname>/<folder_id>/tree/`, with a self-describing `folder.json` marker as a sibling
  of `tree/`.
- **Backup converges source → tree.** Size+mtime fast path, full-hash fallback, atomic tmp+rename,
  delete propagation. An offline pinned destination is skipped and reported (`destination_missing`),
  never blocking the rest of the backup.
- **Verify is a deep backup** (`useFastPath: false`): one hashing pass that both detects and repairs
  drift.
- **Lost DB? Rebuild from disk.** `rebuildDatabaseFromDestinations()` reconstructs folders and pins by
  scanning the destinations' `folder.json` markers.

State model: a destination is simply `online` or `offline`. The redesign removed conflict detection,
reconciliation, compaction, the repair operation, and the JSONL metadata log entirely.

## What is implemented

- `OKDiskCore` — `LocalStore` (SQLite), destination store initialization, rsync-style `tree/`
  mirroring (`FileMirror`), `folder.json` markers, backup/restore/verify/prune, rebuild-from-destinations,
  and the in-process scheduler.
- `OKDiskService` / `OperationCoordinator` — one protocol-shaped async service surface that serializes
  mutating jobs for menu bar/CLI callers.
- `OKDiskApp` — native SwiftUI menu bar app that starts the engine, exposes the XPC status endpoint
  (`com.okdisk.service.xpc`), and provides dashboard tabs for status, destinations (incl. **Rebuild
  from Destinations**), folders, restore, and recent activity.
- `OKDiskCoreTests` / `OKDiskE2ETests` — executable temp-folder test runners covering backup,
  incremental mirroring, restore scopes, verify-as-deep-backup, fault recovery, offline-destination
  handling, orphan-sweep prune, deterministic replica pinning, rebuild-from-markers, and config
  isolation.

No CLI is included yet.

## Scripts

```bash
./scripts/build.sh          # builds OKDisk-Dev.app
./scripts/build.sh --prod   # builds OKDisk.app
./scripts/run.sh            # opens the dev menu bar app
./scripts/test.sh           # runs tests and builds the dev app
./scripts/test-e2e.sh       # runs just the E2E suite
```

## Programmatic smoke flow

```swift
// The local database (okdisk.db) is created beside `configPath`.
let service = OKDiskService(configPath: "/tmp/okdisk/state/config", environment: .test)
try await service.attachDestination(.init(rootPath: "/tmp/okdisk/dest-a"))
try await service.attachDestination(.init(rootPath: "/tmp/okdisk/dest-b"))
let folder = try await service.addFolder(.init(sourcePath: "/tmp/okdisk/src/Documents", replicaCount: 2))
let backupID = try await service.startBackup(folderID: folder.folderID)
let verifyID = try await service.startVerification(.init())   // deep backup: detects + repairs drift
```

`configPath` is only an anchor for locating the local database, which lives beside it
(`<dir>/okdisk.db`); the retired `destinations.json` is no longer written. Payloads are mirrored
under `data/hosts/<hostname>/<folder_id>/tree/` on each destination, with a `folder.json` marker as a
sibling of `tree/`.

---

# OKDisk for Linux

The Linux edition is a C core (`build/okdiskctl`, built from `linux/core.mk`) plus a small
Python-stdlib daemon (`linux/service/`) that provides:

- an **admin site + admin API** on `127.0.0.1` only (store enrollment, status, check / repair /
  rebalance / cleanup, operations log, user-API listener settings, and a separate
  **Recovery** area for building and promoting a candidate catalog), and
- an optional **user data API** on a separate listener (disabled by default) for creating dirs and
  uploading / reading / deleting files.

> **There is no authentication.** The admin site has no login: any local user or process that can
> connect to `127.0.0.1:<admin-port>` has full admin access. The user API has no tokens: **anyone
> who can reach the user listener has full read/write/delete access to every dir and file.** Keep
> the user listener on `127.0.0.1` unless the network it is exposed to is trusted (firewall /
> private network), and on shared machines restrict who can open local connections.

The daemon never touches storage itself: every operation is an `okdiskctl` call made with an
explicit argv (no shell), a minimal environment and a timeout. The storage design is the core's.

## Requirements

- Linux, `make`, a C compiler + SQLite dev headers (for the core), Python ≥ 3.10 (stdlib only, no
  pip packages), `prlimit` from util-linux (**required for downloads**: it enforces the staging cap in the
  kernel; without it every file read is refused with `503 staging_unenforceable`), `openssl` (only for creating TLS certificates / the TLS test).

## Quick start

```bash
make build          # make -f linux/core.mk core  -> build/okdiskctl
make test           # QUICK BASELINE: core-test + service + migration tests (fake CLI) + real-core round trips
make durability-fault  # STRICT fault-injection gate: fault matrix + media + catalog proof + interaction
make durability-gate   # composite strict gate: test + all durability suites + full crash matrix (x2)
make run            # build, then start the daemon with state in ./var/
```

`make run` prints the admin URL (`http://127.0.0.1:8770/`; open it, there is no login). Override
with `make run STATE=/srv/okdisk/state ADMIN_PORT=8780`.

Other targets: `make test-service` (service tests only; needs no C toolchain), `make test-migration`
(migration tests against a fake CLI; needs no C toolchain), `make test-integration` (service round
trip and a small legacy migration against the real `build/okdiskctl`),
`make durability-fault-report` (the fault matrix in report-only mode: blockers show as skips and it
exits 0; use it to read evidence, never as a pass), `make clean`.

Durability gates (strict, scratch `mkdtemp` directories only, never root; each exits nonzero on any
failure):

| target | runs | reference |
|---|---|---|
| `make durability-fault` | all four suites below against a fresh `build/fault`; every suite runs, exit nonzero if any failed | |
| `make fault-matrix` | `durability_fault_test.py` (F1–F7) | [`FAULTS.md`](linux/testing/FAULTS.md) |
| `make media-fault` | `media_fault_test.py` (EIO / bitrot / full disk) | [`MEDIA-FIX.md`](linux/testing/MEDIA-FIX.md) |
| `make catalog-proof` | `catalog_proof_test.py` (index vs verified history) | [`CATALOG-FIX.md`](linux/testing/CATALOG-FIX.md) |
| `make interaction` | `interaction_test.py` (catalog proof × EIO × hot journal) | [`INTEGRATION.md`](linux/testing/INTEGRATION.md) |
| `make journal-recovery` | `journal_recovery_test.py` (SIGKILL inside SQLite transactions) | [`JOURNAL-FIX.md`](linux/testing/JOURNAL-FIX.md) |
| `make daemon-lifetime` | `daemon_lifetime_test.py` (`DLIFE_ROUNDS`, default 12) | [`JOURNAL-FIX.md`](linux/testing/JOURNAL-FIX.md) |
| `make crash-matrix` | full exhaustive `durability_crash_test.py`, `CRASH_REPS` times (default 2) | [`CRASH.md`](linux/testing/CRASH.md) |
| `make durability-gate` | `test` + all of the above, `GATE_REPS` times (default 1) | [`INTEGRATION.md`](linux/testing/INTEGRATION.md) |

The 30-minute HTTP soak (`linux/tests/durability_http_soak.py`, [`HTTP-SOAK.md`](linux/testing/HTTP-SOAK.md))
is run separately and is not part of these targets.

Further documentation:

- [`linux/FORMAT.md`](linux/FORMAT.md): the C core's on-disk format, write/repair/rebuild protocols and
  the full `okdiskctl` CLI contract.
- [`linux/MIGRATION.md`](linux/MIGRATION.md): moving existing Swift OKDisk destinations into fresh v2
  directories with `linux/migration/okdisk-migrate` (inventory, mapping, dry-run, apply, recovery).

## Running the daemon

```bash
python3 -I linux/service/okdiskd.py --state /var/lib/okdisk/state --cli /usr/local/bin/okdiskctl
```

| Option | Default | Meaning |
|---|---|---|
| `--state DIR` | (required) | Core state directory, passed verbatim as `okdiskctl --state DIR` |
| `--service-dir DIR` | `<state>.service` | Service config, temp files, recovery candidates. Must not be inside `--state`. |
| `--cli PATH` | `build/okdiskctl` | Core CLI binary |
| `--admin-port N` | `8770` | Admin site port (always bound to `127.0.0.1`) |
| `--cli-timeout S` | `3600` | Max seconds per CLI call |
| `--max-transfers N` | `8` | Concurrent user uploads + downloads |
| `--max-temp-bytes N` | 8 GiB | Aggregate bytes reserved by in-flight uploads |
| `--disk-reserve N` | 256 MiB | Free space to keep on the temp filesystem |
| `--print-login-url` | — | Obsolete (there is no login); accepted and ignored so older service units still start |

CLI stdout is capped at 64 MiB and stderr at its last 64 KiB while being read.

Service dir layout (`0700`, files `0600`): `service.json` (listener config, `"version": 2`), `service.lock`, `tmp/` (upload/download staging, purged at startup), `candidates/`
(rebuilt catalogs), `.okdisk-service` (ownership marker: an existing non-empty directory without it
is refused untouched, so pick a new or empty dir). The daemon takes an exclusive lock on the service dir (a second daemon on the same
dir refuses to start and deletes nothing) and refuses to start if `--state` and `--service-dir`
(after resolving symlinks) contain one another.

### systemd example

```ini
# /etc/systemd/system/okdisk.service
[Unit]
Description=OKDisk daemon
After=local-fs.target network-online.target

[Service]
User=okdisk
ExecStart=/usr/bin/python3 -I /opt/okdisk/linux/service/okdiskd.py \
  --state /var/lib/okdisk/state --service-dir /var/lib/okdisk/service \
  --cli /opt/okdisk/build/okdiskctl
Restart=on-failure
UMask=0077
NoNewPrivileges=yes
PrivateTmp=yes
ProtectSystem=full

[Install]
WantedBy=multi-user.target
```

Reach the admin site from another machine only through an SSH tunnel:
`ssh -L 8770:127.0.0.1:8770 server`, then open `http://127.0.0.1:8770/`. Keep the local port equal
to `--admin-port`: the admin site only accepts `Host: 127.0.0.1:<admin-port>` / `localhost:<admin-port>`.

## Admin site security

- Bound to `127.0.0.1` only; not configurable. **No login:** whoever can connect to
  `127.0.0.1:<admin-port>` (any local user or process, or anyone with an SSH tunnel to it) has full
  admin access, including enabling the unauthenticated user listener.
- `Host` must be `127.0.0.1:<port>` or `localhost:<port>` (DNS-rebinding guard); a foreign
  `Origin` or a `Sec-Fetch-Site` other than `same-origin`/`none` is rejected (`403`).
- Browser CSRF guard: every `/api/` request (reads included) must send the **non-secret** header
  `X-OKDisk-Admin: 1` (`403 admin_header_required` otherwise). A web page on another origin cannot
  add a custom header without a CORS preflight, and preflights are refused (`OPTIONS` → `405`; no
  `Access-Control-Allow-*` header is ever sent). Request bodies must be `application/json` (form
  posts get `415`). Example: `curl -H 'X-OKDisk-Admin: 1' http://127.0.0.1:8770/api/status`.
- Strict CSP (no inline script), `frame-ancestors 'none'`, `no-store`, all data rendered as text.
- Maintenance operations run as background jobs (one at a time) and are listed under
  **Operations**. Cleanup is plan → review → apply that exact plan. Recovery is separate:
  **Build candidate** (`okdiskctl rebuild` into `<service-dir>/candidates/…`, never touching the live
  catalog) and **Promote** (requires typing `PROMOTE`; the core backs up the current DB).

## User API listener

Configured in the admin site (**User API listener**) or `PUT /api/listener`:

```json
{"enabled": true, "host": "192.168.1.10", "port": 8771,
 "tls_cert": "/etc/okdisk/cert.pem", "tls_key": "/etc/okdisk/key.pem",
 "max_upload_bytes": 1073741824, "allowed_hosts": ["nas.lan"]}
```

- Disabled by default. `host` is an IP literal; any non-loopback address (incl. `0.0.0.0`) requires
  TLS (TLS 1.2+).
- **No authentication: anyone who can reach the listener can create dirs and read, overwrite and
  delete every file.** TLS protects the traffic, not access. Only expose a non-loopback address to
  a network where every host is trusted.
- **Bind before persist:** the new certificate is loaded and the new address bound *before* the
  setting is saved. If the bind, certificate or save fails, the previous listener keeps serving and
  the saved config is unchanged (when only non-address settings change, the old socket is
  re-bound on failure).
- Settings that keep the same address are applied to the already-bound socket only after they are
  saved; keep-alive connections opened under the old settings (or on a disabled listener) get
  `503 listener_reconfigured` and must reconnect.
- The user port never serves admin routes. The API is not for browsers: requests with an `Origin`
  header or a `Sec-Fetch-Site` other than `none`/`same-origin` are refused (`403`), CORS preflights
  get `405` without any `Access-Control-Allow-*` header, `POST` bodies must be JSON, and responses
  carry `Cross-Origin-Resource-Policy: same-origin`. On loopback, `Host` must be loopback;
  `allowed_hosts` restricts it further.

**Upgrading from a token-authenticated version.** Earlier versions stored an `admin.token` file and
hashed user tokens (`service.json` `"version": 1`). On first start the daemon rewrites `service.json`
as version 2 without the tokens, then deletes `admin.token` (a symlink is removed, never followed).
If the user listener was **enabled**, it is saved as **disabled** (its other settings are kept)
and the admin site shows a notice: it stays closed across restarts until a local admin explicitly
re-enables it (**User API listener** → *Apply*, or `PUT /api/listener`); from then on it starts
normally on every restart. If the migrated config cannot be saved, the listener stays closed, the
error is shown on the listener page, nothing on disk is changed, and the migration is retried at
the next start. Clients can simply drop their `Authorization` header (it is ignored).

Self-signed certificate for testing:

```bash
openssl req -x509 -newkey rsa:2048 -nodes -days 365 -keyout key.pem -out cert.pem \
  -subj "/CN=nas.lan" -addext "subjectAltName=DNS:nas.lan,IP:192.168.1.10"
```

### Endpoints

| Method & path | Body / headers | Result |
|---|---|---|
| `GET /v1/health` | — | `{"ok":true}` |
| `POST /v1/dirs` | `{"name":"photos","replicas":2}` | `201` `{"id":…}` (core `mkdir`) |
| `PUT /v1/dirs/<id>/files/<path>` | raw bytes, `Content-Length` required; optional `Idempotency-Key`, `X-Content-SHA256`, `Expect: 100-continue` | `201` (or `200` with `"replayed":true` on a same-key retry) |
| `GET /v1/dirs/<id>/files` | — | `{"files":[{"path","size","sha256","generation"}]}` (core `list`) |
| `GET /v1/dirs/<id>/files/<path>` | — | verified bytes; `X-Content-SHA256`, `X-OKDisk-Generation`, `X-OKDisk-Degraded`, `X-OKDisk-Latest-Unknown` (see below) |
| `DELETE /v1/dirs/<id>/files/<path>` | — | `200` `{"generation":…}` |

```bash
U=https://nas.lan:8771   # no credentials: anyone who can reach $U can do all of this
curl --cacert cert.pem -H 'Content-Type: application/json' \
     -d '{"name":"photos","replicas":2}' $U/v1/dirs
curl --cacert cert.pem -H "Idempotency-Key: img-001" \
     -T ./img.jpg "$U/v1/dirs/$DIR/files/2026/img.jpg"
curl --cacert cert.pem -o img.jpg "$U/v1/dirs/$DIR/files/2026/img.jpg"
curl --cacert cert.pem -X DELETE "$U/v1/dirs/$DIR/files/2026/img.jpg"
```

Dir ids are 32 lowercase hex characters. Paths are `/`-separated, at most 1024 bytes, segments at most
255 bytes, no empty / `.` / `..` segments, backslashes or control characters (URL-encode spaces etc.).

Framing: `Transfer-Encoding` (chunked) is refused (`411`), as are duplicate or malformed
`Content-Length` and bodies on GET/DELETE (`400`); the connection is closed after any rejected
request. Uploads: bodies over `max_upload_bytes` get `413` before any
body is read; the body is streamed to a private temp file (hashed while reading), handed to
`okdiskctl put`, and always deleted afterwards (also on disconnect). Before reading the body —
immediately for `Expect: 100-continue` clients (curl sends it for large `-T` uploads) — the service
checks Host/Origin, framing, size, the transfer/temp-space budget and runs `okdiskctl preflight DIR`, so an
unavailable dir is answered with `503` without transferring the file. Retrying with the same
`Idempotency-Key` is safe (`in_doubt` → repair, then retry with the same key).

Reads: `okdiskctl get` writes to a private temp dir; `max_upload_bytes` is also the per-file
download staging cap — it is reserved in the transfer budget up front and enforced at write time by
running `okdiskctl get` under `prlimit --fsize=<cap>` (plus polling as a second guard); an overrun
fails with `507 staging_limit`. If `prlimit` is not installed, reads fail with `503
staging_unenforceable` before the CLI is started. The service then re-hashes the file against the
core's reported `sha256`/`size` and sends **nothing** but a JSON `500 verification_failed` on
mismatch.

**Read uncertainty (`degraded`, `latest_unknown`).** Every `200` body is hash-verified, but a verified
file is not necessarily the *newest* acknowledged version. Clients that care must check two headers.
Each is sent with the value `1` only when it applies and is absent otherwise:

| header | core field | meaning | what a client should do |
|---|---|---|---|
| `X-OKDisk-Degraded: 1` | `degraded` | Redundancy is reduced. At least one assigned replica was unreachable, missing or corrupt, and the bytes came from another one. Also set when currency is unproven (below), but not for a `partial` directory whose replicas all read fine. | The bytes are correct. Tell the operator (`check` / `repair`). |
| `X-OKDisk-Latest-Unknown: 1` | `latest_unknown` | **Currency is unproven.** The bytes are a verified, once-committed version, but the server could not prove that no newer acknowledged version (or a deletion) exists. Causes: no reachable member holds the catalog head, a commit or catalog listing could not be read, the index could not be checked against the on-store history, or the directory is `partial`/`unavailable` after a rebuild that lacked a store. | Do not treat it as the latest version (for example, do not overwrite a newer local copy with it, or conclude that a delete never happened). Retry after the stores are back, or ask the operator. |

While a write is `in_doubt` (its `PUT` got `503 in_doubt`), reads keep serving the previous version
without `X-OKDisk-Latest-Unknown`. That write was never acknowledged, so the previous version is still
the newest *acknowledged* one; it becomes visible after `repair`.

`GET /v1/dirs/<id>/files` returns the core's JSON as is, including `latest_unknown`, `index_verified`,
`head_proven` and `warnings` (`currency_unproven`). When currency is unproven, absence cannot be
proven either: a missing path is `503 replica_unavailable` (with `Retry-After`), never `404`. A catalog
that is provably *behind* the stores (for example, a restored older `okdisk.db`) is never served:
reads, listings and writes get `409 conflict` until the operator rebuilds and promotes. These
behaviours are tested end to end against the real core in `service_test.py RealCoreUncertaintyTest`
(`make test-integration`).

Errors are JSON `{"error": CODE, "message": …}`. Store failures add `"cause"` (`no_space` for
ENOSPC/EDQUOT, `io_error` otherwise); `in_doubt` also carries `txid` and `generation` (still 503 +
`Retry-After` even when the cause is a full disk: run repair, then retry with the same key).

| HTTP | Codes |
|---|---|
| 400 | `usage`, `invalid_argument`, `invalid_path`, `unsafe_path`, `digest_mismatch` |
| 403 / 405 / 421 | `origin_not_allowed`, `cross_site_request` / `method_not_allowed` (OPTIONS) / `bad_host` |
| 404 | `not_found` |
| 409 | `exists`, `conflict`, `idempotency_conflict`, `plan_invalid`, `plan_stale`, `candidate_invalid`, `regression_refused`, `unprovable` |
| 411 / 413 / 507 | `length_required` / `too_large` / `insufficient_storage`, `staging_limit`, `no_space` |
| 503 + `Retry-After` | `replica_unavailable`, `replica_stale`, `insufficient_stores`, `locked`, `in_doubt`, `frozen`, `busy`, `timeout`, `listener_reconfigured` |
| 503 (no `Retry-After`) | `read_only`, `not_initialized`, `staging_unenforceable` (needs operator action) |
| 500 | `verification_failed`, `corrupt`, `io_error`, `internal`, `cli_failed` |

## CLI contract used by the service

`okdiskctl --state STATE <command> [args…]`; args after the command are literal positionals; stdout
is one JSON object (`"ok":true` or `{"ok":false,"error":…}` with a nonzero exit). Commands used:
`status`, `register STOREPATH`, `mkdir NAME R`, `preflight DIR`, `list DIR`, `put DIR PATH INPUTFILE
[IDEMPOTENCY_KEY]`, `get DIR PATH OUTPUTFILE`, `delete DIR PATH`, `check`, `repair DIR`,
`rebalance DIR OLD_STORE_ID NEW_STORE_ID`, `cleanup-plan`, `cleanup-apply PLAN_ID`,
`rebuild CANDIDATE_DB STOREPATH…`, `promote CANDIDATE_DB`. The service additionally rejects
user-supplied values that start with `-` or contain control characters, `..` or empty path segments.

## Tests

`linux/tests/service_test.py` runs the daemon in-process against `linux/tests/service_fake_okdiskctl.py`
(a fake CLI with fault injection) and covers the tokenless admin flow and its browser guards (custom header, Host/Origin/Sec-Fetch-Site, no
CORS), removed auth routes, the legacy-config upgrade (listener kept closed until re-enabled), enrollment, jobs, recovery,
listener bind conflicts / bad certificates / save failures with rollback, keep-alive retirement, TLS,
framing (duplicate/malformed lengths, smuggling, chunked), uploads (limits, `Expect: 100-continue`
preflight, disconnect cleanup, upload/download budgets, staging cap), idempotency, verified reads, 503
mapping, argv handling, service-dir locking and state/service-dir overlap. `RealCoreIntegrationTest` runs the same create/upload/read/delete flow
against the real core, and `RealCoreUncertaintyTest` checks the read-uncertainty headers and refusals
against the real core (`make test-integration`). Migration tests are described in
[`linux/MIGRATION.md`](linux/MIGRATION.md#tests); core tests in [`linux/FORMAT.md`](linux/FORMAT.md#8-tests).

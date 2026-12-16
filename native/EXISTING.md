# okdisk-native --existing: an existing okdiskd state and service directory

Opt-in second mode of `build/okdisk-native` (`native/existing.c`, `existing.h`). The fixture
mode (`--fixture ROOT`, README.md) is unchanged and is chosen whenever `--fixture` is on the command
line (no arguments still print its usage). okdiskd's flags *without* `--existing` are the
okdiskd-compatible start described in "Same command line as okdiskd" below: the same checks, plus
okdiskd's fresh layout when there is none yet. `--existing` itself never creates anything.

```
build/okdisk-native --existing --state STATE [--service-dir DIR] [--cli OKDISKCTL] [--admin-port N]
                    [--cli-timeout S] [--maint-timeout S] [--shutdown-grace S] [--max-transfers N]
                    [--max-temp-bytes N] [--disk-reserve N] [--print-login-url] [--log-level L]
```

After `--existing` the command line is okdiskd's (`linux/cmd/okdiskd/main.go`), with Go's flag
syntax (`-f`, `--f`, `-f=v`, `--f=v`, `-f v`, last one wins, `-h` exits 0) and okdiskd's
defaults: service directory `Clean(STATE) + ".service"`, CLI `okdiskctl` next to the (real)
binary, else `build/okdiskctl`, admin port 8770 (`0` = ephemeral), `--cli-timeout` 600 (`<= 0`
= 600), `--shutdown-grace` 30, `--max-transfers` 8, `--max-temp-bytes` 8 GiB (also the share
per-file limit and finite pre-spool ceiling, clamped to `OK_MAX_UPLOAD`), `--disk-reserve` 256
MiB; `--print-login-url` warns, `--log-level` is ignored. Differences: positional arguments are
refused (okdiskd ignores them); `--cli-timeout` caps CLI calls made while
answering a request at 55 s at most (OkCore's 60 s `timeout_ms` maximum; active uploads are bounded by progress rather than a whole-phase cap, and maintenance jobs use `--maint-timeout`); `--maint-timeout` is limited to
86400 s and `--shutdown-grace` to 600 s; a relative `--cli` is made absolute.

- First stdout line: `okdisk-native: admin site http://127.0.0.1:PORT/` (okdiskd: `okdiskd: admin
  site …`), flushed. Admin site on 127.0.0.1 only (the OkCore host binds loopback; there is no
  flag to change that).
- Exit status as okdiskd: 2 for a refused start (usage, layout, lock, catalog, bind), 0 after a
  clean stop (SIGINT/SIGTERM), 1 when a running job had to be cancelled at shutdown.

## What it uses (okdiskd's own files, no conversion)

| okdiskd | here |
|---|---|
| `STATE` (catalog), through `okdiskctl --state STATE` | the same, realpath of `--state` |
| `DIR/.okdisk-service` | required, exactly okdiskd's line; never written |
| `DIR/service.lock` (`flock LOCK_EX\|LOCK_NB`) | the same lock, held until exit; never created |
| `DIR/service.json` | read as okdiskd reads it (`net_service`, no conversion: files okdiskd would migrate are refused); written only by an explicit `PUT /api/listener` / `PUT /api/share`, in okdiskd's format |
| `DIR/jobs.json` | job history (`admin.c`), same JSON, same 100-entry limit, same `running` → `failed`/`interrupted` |
| `DIR/candidates/` | recovery candidates |
| `DIR/tmp/` | this run's marked staging `DIR/tmp/run.XXXXXX` (stale daemon-owned runs cleaned under lock; okdiskd clears `DIR/tmp` when it starts) |
| `DIR/pools.json`, `DIR/pool-ops.json` | the pool module's registry and journal (see "Shared directories") |
| `DIR/pool-bin.json` | version 1; bin groups kept by the pool module (`pool_bin.c`, Go's format) |
| `DIR/pool-lost/` | left as it is |

No marker is added, nothing is migrated, no schema or version changes. Stores may be anywhere,
as with okdiskd, once validated (below).

## Startup: everything checked before the first write

In order, writing nothing: flags → `--state` exists, is a directory owned by this user →
the service directory exists (it is never created), is mode 0700 and owned by this user, does not
contain or sit inside the state directory → `.okdisk-service` is a regular file (no symlink) with
okdiskd's exact content → only names okdiskd keeps there (above, plus `.tmp-*` leftovers of its
atomic writes and legacy regular user-owned `jobs.json.tmp` leftovers, never treated as
authoritative); each a regular file or directory of the right kind, owned by this user, no
symlink; `admin.token` is refused (okdiskd would migrate) → `flock` of the existing
`service.lock` (a running okdiskd or okdisk-native: exit 2, "already using") → under the lock,
read again: `service.json` (refused when okdiskd would rewrite it: version other than 2,
`user_tokens`, `tls_cert`/`tls_key`; or not a JSON object), `jobs.json` (a JSON array whose
entries all have okdiskd's 16-hex ids, otherwise `admin.c` would drop them on its next write),
`pools.json`/`pool-ops.json` (version 1), `pool-bin.json` (version 1; bin groups are accepted and
kept by `pool_bin.c`) → `okdiskctl status`: every
store path the catalog lists must be absolute and canonical, every existing component a real
directory (a missing tail is an offline store), and not overlap the state or service directory.
Then the first writes: `DIR/candidates` and `DIR/tmp` (only when missing, 0700, okdiskd's own
layout), safe cleanup of stale daemon-owned `DIR/tmp/run.XXXXXX` staging directories under the
held exclusive lock (never following symlinks or deleting unrelated/user files), and `mkdtemp`
for this run's marked `DIR/tmp/run.XXXXXX`; then `admin_init` (job history) and the pool recovery.

Every request (except the UI files) re-checks that the state and service directories are the
ones seen at startup, still private and still marked (`503 layout_invalid` otherwise).

## Routes

Admin port (127.0.0.1): okdiskd's admin site only: the UI, `/api/…` (with okdiskd's
`/api/listener` and `/api/share`), `/admin/bin…`, `/admin/files…`, with main.c's guard policy
(README "Guard policy"). `/v1/…`, `/dav/…` and `/_okdisk/…` are `404` on this port, `OPTIONS` is
`405`. The user API listener and the WebDAV share of `service.json` are started as okdiskd starts
them, on their own configured IPv4 address and port (OkCore service listeners, LISTENERS.md):
`/v1/…` on the user port, WebDAV at `/` and `/_okdisk/v1/<op>` on the share port.

`POST /api/stores` takes any absolute canonical existing directory without symlink components
that does not overlap the state or service directory (`403 outside_fixture` otherwise; okdiskd
accepts more, such as paths through `..`). Admin changes keep running the catalog check before
they act, now with the existing-mode store rule.

## Shared directories

The pool module defines `const int pool_uses_app_service = 1;` and keeps `pools.json`,
`pool-ops.json`, `pool-bin.json` and `pool-lost/` in `a->service`, so shared directories are served
in every layout, okdiskd's default `STATE.service` included. (A build without that symbol would
still fall back to the old rule: served only from a directory named `service`, refused otherwise.)
A pool recovery failure in this mode is a refused start (exit 2), not a degraded one.

## Same command line as okdiskd (no `--existing`)

```
# Same state, service directory and port with either backend:
make run             STATE=var/state SERVICE_DIR=var/state.service ADMIN_PORT=8770
make run BACKEND=c   STATE=var/state SERVICE_DIR=var/state.service ADMIN_PORT=8770

# Or directly with either binary (build/selected/okdiskd points at the selected one):
build/okdiskd       --cli build/okdiskctl --state var/state --service-dir var/state.service --admin-port 8770
build/okdisk-native --cli build/okdiskctl --state var/state --service-dir var/state.service --admin-port 8770
```

This is what `make build BACKEND=c` points `build/selected/okdiskd` at and what `make run
BACKEND=c` runs, with exactly the flags `make run` gives okdiskd (`native/existing_init.c`). It
is the `--existing` mode above, except for what does not exist yet:

- `--state` and `--service-dir` (default `Clean(STATE).service`) may each be missing when their
  parent directory exists (okdiskd's `MkdirAll` would create missing parents too; here a missing
  parent is refused: "only its last element may be missing").
- Before anything is written: the state must be missing, hold a catalog (`okdisk.db`), or hold
  nothing but okdiskctl's `okdisk.lock` (otherwise "not an OKDisk state directory", even where
  okdiskd would start); the service directory is classified as missing, empty, half made (only
  `service.lock` and `.tmp-*` leftovers: an interrupted start of this daemon), okdiskd's (it has
  `.okdisk-service`: handed to the strict `--existing` checks unchanged) or foreign (anything else
  that is not empty: refused with okdiskd's own wording, nothing changed). A catalog that gets a new
  service directory is checked first (`okdiskctl status`: stores as above, and no member directory
  of a shared directory, whose registry lives in the service directory it was made with).
- Missing: atomic private sibling bootstrap under lock (`mkdtemp` sibling 0700, `service.lock`
  opened and `flock`ed first, `.okdisk-service`, `candidates/`, `tmp/uploads`, `tmp/downloads`,
  `fsync`, published with `renameat2(..., RENAME_NOREPLACE)`, `fsync` parent). Never replaces an
  existing path and never leaves a lock-only service directory on crash. Empty: in-place without
  replacement (`chmod 0700`, atomic `.okdisk-service`, then `service.lock` + `flock` and subdirs,
  so a crash never leaves a lock-only directory that blocks okdiskd; a marker-only crash leftover
  is also completed under lock). Legacy half-made (`service.lock` only): lock first, re-classify
  under lock, then finish the layout. Byte for byte what okdiskd makes from the same flags
  (`existing_init.sh` compares them). The log says "(new okdiskd layout)".
- Then the strict checks of "Startup" run on it under the held lock; only after they passed is a
  missing state directory created (`mkdir 0700`, as okdiskctl does; okdiskctl writes the catalog
  on the first `register`, as under okdiskd).

No file is converted or migrated, `service.json` is still written only by `PUT /api/listener` /
`PUT /api/share`, and an okdiskd service directory needing migration (`admin.token`, version 1,
TLS) is refused as with `--existing`. So the two daemons can take turns on one state and service
directory with the same command line; the lock keeps them from running at the same time.
Differences from okdiskd: the first stdout line names `okdisk-native`; okdiskd clears `tmp/` at
start (this daemon uses `tmp/run.XXXXXX`); okdiskd accepts a foreign non-catalog state directory
and missing parents.

Tests: `native/tests/existing_init.sh` (in `make native-check`, no Go; 13 checks, 15 with
`OKDISKD=/abs/okdiskd`): fresh layout, lock both with and without `--existing`, okdiskctl reading
and writing the daemon's catalog (and the daemon serving a catalog made with okdiskctl alone),
restart on the same port, a busy port (exit 2, nothing changed), empty (0755) and half-made
service directories, okdiskd's service directory without a state, 10 refusals each with every
byte and mtime unchanged (foreign/file service directory, foreign state, missing parents, overlap,
`admin.token`, foreign marker, unknown entry, a held lock before the marker, a catalog with shared
directories and a new service directory); with `OKDISKD` the two fresh layouts are compared and
each daemon opens the other's. `make test-backend` (linux/tests/backend_switch.sh, section 9)
runs `make run BACKEND=c` / `make run` on one scratch state: C first -> Go -> C, Go first -> C.

```sh
OKDISKD=$PWD/build/okdiskd BIN=$PWD/build/okdisk-native CLI=$PWD/build/okdiskctl sh native/tests/existing_init.sh
```

## Interface for the other modules (`app.h`, `existing.h`)

- `a->existing` (1 here), `a->xcfg` (`const struct existing_cfg *`: flags, `service.json`'s
  `user` listener and `share` settings, what the directory held), `a->service` (also set in
  fixture mode: `ROOT/service`).
- `a->root` is NULL here (or the parent of a directory named `service`); `a->work == a->service`;
  `a->stores` is `"/"`; `app_writes_enabled()` is 0 on the admin port (no fixture opt-in exists
  here); on the user listener it answers that listener's policy, and the share authorises every
  request itself (`net_share_authorize`).
- `app_check_fixture()` dispatches to `existing_check()`; `app_store_path_ok()` and the catalog
  check to `existing_store_path_ok()` / `existing_store_ok()`.
- The user listener and the share run on their own ports (`net_wire.c`); main.c skips
  `dav_handle` and answers 404 for `/v1`, `/dav`, `/_okdisk` on the admin port when `a->existing`.
- `files.c` stages in `a->run_tmp` here (no pilot marker), so `/admin/files` and `/v1` work.

## Known gaps

- `admin.c` rewrites `okdiskd`'s job times at microsecond precision when it saves the history
  (reading leaves `jobs.json` untouched).
- WebDAV `MOVE`/`COPY` across top-level directories with a shared directory on either side is `405`
  after preconditions and lock checks (use `/v1/…/transfer` or the admin UI's "Move to another
  directory", which are served; writing inside a shared directory over WebDAV and the OKPhotos
  direct API is served — `POOL.md`, `DAV.md`).
- No `Retry-After: 5` on the admin site while shutting down (`native/README.md`); `/api/status`,
  `/api/insights` and `/admin/bin` are grouped and routed through the pool layer (`POOL.md`).
- Legacy service directories that `okdiskd` would migrate (`admin.token`, non-v2 `service.json`,
  TLS keys) and missing parent directories for `--state`/`--service-dir` are refused without
  modifying anything.

## Tests: `native/tests/existing.sh`

Part of `make native-check` without Go: okdiskd's layout is built from okdiskctl and the files in
`native/compat/state/service` (written by okdiskd, see the README there). 14 checks: command line
(okdiskd's flags, usage/help, no arguments still the fixture usage); a missing service directory is not
created; 19 refusals (marker missing/foreign/symlink, mode 0750, no `service.lock`, `admin.token`,
`service.json` version 1/`user_tokens`/TLS/not JSON, unknown entry, `jobs.json` not JSON/foreign
id, `pool-bin.json` version 2 (groups are accepted since workspace 067, as okdiskd), `pools.json`
version, `tmp` symlink, state inside the service directory, a store behind a symlink, a held
lock), each proving with a full listing (type, mode, size, mtime) and SHA-256 of every file that
nothing changed; an unusable `pools.json` in the default layout refused the same way; then
serving: startup changes nothing outside `tmp/`, the lock is held, okdiskd's history and
listener/share settings served, route set, store rules, writes into the catalog, `pools.json` and
`jobs.json`, clean stop, reopen, interrupted job, the default layout with a shared directory kept
in `STATE.service`. The listeners themselves: `native/tests/listeners.sh` (LISTENERS.md).

With `OKDISKD=/abs/okdiskd` (built offline: `GOPROXY=off GOTOOLCHAIN=local make build-server`), 6
more checks run the real Go daemon on fresh synthetic stores in one state/service directory:
okdiskd builds it (stores, replicated and shared directory, files, `service.json`, a job); the
lock excludes both ways; a reading native session leaves every byte identical; native writes (a
directory, a shared directory, a job); okdiskd reopens them, reads the files back, writes into
native's shared directory; native reopens okdiskd's writes.

```sh
make native build-server
OKDISKD=$PWD/build/okdiskd BIN=$PWD/build/okdisk-native CLI=$PWD/build/okdiskctl sh native/tests/existing.sh
```

Measured here (2026-12-16): about 1.5 s without Go, about 2.6 s with the round trip.

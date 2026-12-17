# User API listener and network share (`native/net_*`)

The native daemon's counterpart of `okdiskd`'s LAN-facing listeners: the **user API listener**
(`linux/server/listener.go`, `userapi.go`) and the **WebDAV network share** (`share.go`,
`linux/dav` `dav.go` + `acl.go`), their settings in `SERVICE_DIR/service.json` (`config.go`) and
the admin routes `GET/PUT /api/listener` and `GET/PUT /api/share` (`admin.go`). Linux only.

**Wired** (OkCore 0.4.1): `main.c` opens them on `a->service` in every mode (`ROOT/service` for a
fixture, `--service-dir` / `<state>.service` with `okdiskd`'s flags or `--existing`), `net_wire.c`
holds the hooks; the section *Wiring* lists what is where.

| File | Contents |
|---|---|
| `net_service.h` / `.c` | the hooks API, listener lifecycle (one OkCore app + thread per enabled listener), admin routes, per-request policy |
| `net_config.h` / `.c` | `service.json` (read, migrate, write) and `ValidateListenerMap` / `ValidateShareMap` |
| `net_acl.h` / `.c` | Go `net/netip` literals (parse, unmap, `String`), prefixes, `dav.ParseACL` / `Eval` / `MayAccessAny` / `RootSummary` |
| `net_json.h` / `.c` | Go `encoding/json` string escaping and `strconv.Quote` for messages |
| `net_okcore.h` | the OkCore 0.4.1 calls: `bind_ipv4` + `service_listener = OK_SERVICE_FILES`, `ok_req_peer_ipv4` |
| `net_wire.c` | the hooks into the daemon's modules and the `/api/status` members (see *Wiring*) |
| `compat/net/` | tests: `run.sh` (everything), `cases.txt` + `golden.txt` (Go results), `golden/main.go` + `golden.sh` (regenerate from Go), `net_unit.c`, `net_harness.c` |

## Behaviour (as Go)

- **Defaults: both listeners disabled** (no `service.json`: user `127.0.0.1:8771`, 1 GiB, no
  allowed hosts; share `127.0.0.1:8773`, read-only, no ACL). Nothing is written for defaults.
- **Specific interfaces only.** Go refuses a wildcard share; the native daemon refuses a wildcard
  for the user listener too (`400 invalid_argument` "wildcard bind is not allowed for the user
  listener; pick loopback or a specific LAN IP"; at start it becomes the listener's `error`). Every
  listener is an OkCore 0.4.1 **service listener** (`service_listener = OK_SERVICE_FILES`) bound
  explicitly to the configured numeric IPv4 address (`bind_ipv4`, `127.0.0.1` included); an
  address that is not on this host fails in `bind` (`400 bind_failed`, `EADDRNOTAVAIL`). Nothing
  is bound unless the operator configured it. IPv6 hosts validate as in Go but are `bind_failed`
  (bind_ipv4 is IPv4 only).
- **`service.json`** (version 2, `0600`, temp + fsync + rename + dir fsync): Go's lenient reader
  (wrong-typed members ignored, numbers read as float64 so `8771.0` is a port, non-string
  `allowed_hosts` items skipped, `backend: "python"` → `native`), legacy migration (`admin.token`,
  version ≠ 2 or `user_tokens`: rewritten, user listener disabled with Go's notice, token removed;
  a failed rewrite is `migration_error`), TLS keys dropped with a rewrite, `MarshalIndent` output
  byte-identical to Go (checked by `golden.txt`). An unreadable / non-JSON / non-object file
  refuses the start (`net_service_open` -1 → exit 2, as okdiskd).
- **Admin API**: `GET /api/listener` → `{"config","migration_error","notice","status"}`,
  `PUT` → Go `Apply` (`400` with `invalid_argument`, `bind_failed`, `persist_failed`,
  `shutting_down`); `GET/PUT /api/share` → `{"config","status"}` (Go `View`). Other methods on
  those paths `404 not_found`; bodies as `ReadJSONBody` (`411`, `413 too_large` over 64 KiB, `415`,
  `400 invalid_json`). Key order and escaping are Go's (map keys sorted).
- **Lifecycle**: start from config after the admin port is known (collision check); a start
  failure is the listener's `error`, never fatal. Enable binds first, then persists (a failed
  save closes the new listener); a same-address change swaps the settings in place (share:
  only when writable/ACL really changed, so in-flight writes keep a valid generation); a new
  address binds the new listener, persists, then stops the old one; disable persists, then
  stops. Stopping waits for running handlers (OkCore never cancels them), then joins the thread.
- **User port** serves only `/v1/…` through `hooks.user_handle`: draining `503 shutting_down`,
  replaced `503 listener_reconfigured` (both `Retry-After: 5`), `OPTIONS` `405`,
  `Transfer-Encoding` `411`, Host (`400`/`421 bad_host`, loopback rule and `allowed_hosts`),
  any `Origin` `403 origin_not_allowed`, cross-site `Sec-Fetch-Site` `403`, then anything not
  `/v1/…` is `404 not_found`. **No UI, no `/api`, no `/admin`, no assets** (the listener's OkCore
  app has no routes or assets; tested).
- **Share port** passes every request to `hooks.share_handle`, which must use:
  `net_share_guard` (Go `requestGuard`: draining/replaced `503`, Host, Origin, Sec-Fetch-Site,
  `421` for a non-loopback Host on a loopback share, Upgrade/Trailer, Content-Encoding, Expect),
  `net_share_authorize` (Go `ServeHTTP`'s early `405` + `authorizeRequest`, root summary, shared
  directories by pool id, Go's error/403 precedence), `net_dir_access` / `net_root_child_visible`
  (allowReadDir / allowWriteDir, PROPFIND root filter), `net_share_writable` (Allow header) and
  `net_req_recheck` under the storage lock before a commit (Go `checkWriteUnderLock`: `503`/`403`/`405`).
- **ACL**: ordered rules, last match wins, unmatched = none, `*` or IPv4/IPv6 address or CIDR
  (masked, no zones, no IPv4-mapped CIDR), `*` or a 32-hex directory/pool id, `none|ro|rw`, note
  ≤ 120 runes without control characters, ≤ 256 rules; messages identical to Go.
- **Peer IP** comes only from the host (`ok_req_peer_ipv4`, the `accept(2)` address), never from a
  header (`X-Forwarded-For` and the like are ignored). If the host reports none, every request on
  a share **with** ACL rules is `403` (Go's `remoteIP` failure path): fails closed.
- **Read-only fallback** (`hooks.writes_possible` = 0, sampled per request): ACL `rw` counts as
  `ro`, `writable` as false, mutations get `405` (no ACL) / `403` (ACL), status `writable:false`,
  user-port `net_dir_access` = `NET_RO`. Real refusals, never a faked success.
- **No globals**: every request gets a `net_req` holding a refcounted, immutable policy snapshot
  (config, ACL, generation, peer, `writes_ok`) for the hook's whole run.

### Deliberate differences from Go

Wildcard user listener refused; IPv6 not bindable; with `OK_SERVICE_FILES` the host answers any
`Origin` or `Sec-Fetch-*` header `403` itself before the app (Go: `403 origin_not_allowed` /
`cross_site_request` bodies on the user port, `403` on the share), and checks Host/Origin syntax
(`400`); the app applies okdiskd's Host rules (loopback, `allowed_hosts`, `421`);
a failed listener save whose rename happened but dir fsync failed writes the old file back (Go
does this only for the share); a symlinked or > 4 MiB `service.json` and invalid UTF-8 in it refuse
the start (Go follows/accepts); `allowed_hosts` are lower-cased ASCII-only; Go's error text for
bind failures (`listen tcp …`) is `strerror` text; `strconv.Quote` of exotic non-printable runes in
ACL error messages may escape differently; with several unknown fields the first in document
order is named (Go: random map order); request bodies are bounded by fixed finite pre-spool
ceilings (`min(max(--max-temp-bytes, 64 KiB), OK_MAX_UPLOAD)` on the user, admin and share
listeners; `OK_MAX_UPLOAD` is 1 TiB on 64-bit OkCore 0.4.2, 1 GiB on 32-bit or 0.4.1), while
`user_listener.max_upload_bytes` is enforced per request so changing it on the same address never
closes or rebinds the listener.

## Wiring (done in workspace 067)

- **`app.h`**: `struct net_service *net` (last field); `net_wire_open`, `app_service_status_json`,
  `app_user_listener_enter/leave`.
- **`main.c`**: `net_wire_open` before the admin app is opened (an unreadable `service.json`
  refuses the start, exit 2; the caller already holds `service.lock`), `net_service_start` once
  the admin port is known, `net_service_drain` on the first stop signal, `net_service_close`
  after `admin_shutdown` and before `ok_jobs_free`; `net_admin_handle` in `dispatch()` after the
  admin guard and layout check. The admin app sets `html_isolation = OK_HTML_POLICY_FORM`.
- **`net_wire.c`** (hooks): `user_handle` (layout re-check, then `pool_handle` and `files_handle`
  with the request bound to the thread: `app_user_gate` passes because the net gate already ran,
  `app_writes_enabled` answers `net_dir_access`, and `app_transfer_limit` /
  `app_guarded_write_limit` enforce the effective live limit (`min(max_upload_bytes,
  --max-temp-bytes, OK_MAX_UPLOAD)`, and half `--max-temp-bytes` for full-file PATCH /
  `guarded_write_limit`) across PUT, PATCH, SETATTR, download, transfer and capacity while keeping
  all admin/user/pool JSON endpoints on their 64 KiB cap), `share_handle` (layout re-check,
  `dav_handle_share`), `writes_possible` (fixture: the write opt-in; existing: 1), `resolve_top`
  (plain directory first, then a served shared directory, `pool_share_find`), `root_ids` (plain +
  served pool ids).
- **`admin.c`** (one hunk): `/api/status` takes `listener`, `notice`, `share`, `pool_registry` and
  `pool_journal` from `app_service_status_json`. Its `501` for `/api/listener` and `/api/share`
  stays but is unreachable (`main.c` answers first).
- **`files.c`** (one hunk): stages in `a->run_tmp` in existing mode (no pilot marker there).
  No `files_handle_user`: the thread-bound request replaces it.
- **`dav.c` / `dav_direct.c`**: `dav_handle_share` (mount `""`, `net_share_guard`,
  `net_share_authorize` per top-level name, root PROPFIND filtered by `net_root_child_visible`,
  cross-directory destinations need `rw`, `net_req_recheck` + re-authorisation under
  `a->data_mu` before every commit); shared directories are read through `pool_share.c` and written
  inside the share through `pool_share_write.c` (WebDAV and OKPhotos direct API; cross-top-level
  WebDAV `MOVE`/`COPY` involving a shared directory is `405` — see `POOL.md`, `DAV.md`).
- **`pool.c`**: unchanged (the thread-bound request drives its `/v1` gate and write check);
  `pool_transfer.c` handles `/v1/dirs/<dir>/transfer` (and its admin mirror) for shared directories.

### Remaining listener limits

`/api/status`, `/api/insights` and `/admin/bin` are grouped and routed through the pool layer
(`pool_group_status`, `pool_group_insights`, `pool_bin_*`). Changing `max_upload_bytes` on an
already-running user listener swaps its policy snapshot in place on the same `host:port` without
closing or rebinding the socket (preserving in-flight transfers), keeps the saved operator value in
`service.json` and `GET /api/listener`, and updates the effective transfer limit live across `/v1`
and `/admin/files/v1` (plain and pool), bounded by `--max-temp-bytes` and `OK_MAX_UPLOAD`.

## OkCore (0.4.1 / 0.4.2)

`ok_req_peer_ipv4`, `bind_ipv4` and `service_listener` are used as documented in
`docs/host.md`. OkCore 0.4.2 raises `OK_MAX_UPLOAD` to 1 TiB on 64-bit hosts (1 GiB on 32-bit and
0.4.1). `timeout_ms` enforces upload progress (stalled clients still time out), not a whole-phase
cap on active transfers.

## Tests

`native/tests/listeners.sh` (part of `make native-check`; with `OKDISKD=/abs/okdiskd` also the Go
round trip): the whole daemon in `--existing` mode on an okdiskd layout, both listeners on free
numeric `127.0.0.1` ports: admin PUTs persisting `service.json`, `/v1` reads and writes (plain and
shared), the user gate, the share read-only and writable, a shared directory read and written over
WebDAV and the direct API, 12 concurrent writes over WebDAV, `/v1` and the admin site, the peer ACL
with the real TCP peer, the direct API, port moves and shutdown, a restart from `service.json`;
then okdiskd turns both listeners on, the native daemon serves them from okdiskd's unchanged
`service.json` with the same `/api/listener`, `/api/share` and byte-identical PROPFIND bodies
(shared directory included), writes through both, and okdiskd reads those writes back through its
own listeners (12 checks with Go).

`sh native/compat/net/run.sh` (about 7 s, 74 checks) builds `net_unit` and `net_harness` with
ASan/UBSan (`ASAN=0` to skip) against `NATIVE_SDK` / `OKCORE_SDK` / `third_party/okcore/<os>-<arch>`. Then:

1. **Go golden** (167 cases): IP / prefix parsing and formatting, ACL parse/eval/may/root summary
   (messages included), `ValidateListenerMap` / `ValidateShareMap`, `service.json` load,
   migration, TLS drop, rewrite and `SetListener` / `SetShare` file bytes — the C output must
   equal `golden.txt`, produced by the real Go packages (`golden.sh`, needs Go + `make build-core`).
2. **Authorisation matrix** (in-process peers through `net_req_for_test`, a real `127.0.0.1`
   share): read-only/writable/no-ACL, read-only fallback, unknown peer, last-match-wins, ro/rw per
   directory and pool id, root summary, unknown tops, Go's error/403 precedence, v4-mapped peers.
3. **Lifecycle over HTTP** (curl, `127.0.0.1` only, free ports): defaults, validation errors,
   persistence (`0600`), user gate, admin UI/API/assets never on user or share ports,
   same-address reconfigure, port move (old port closed), bind failures keeping the old listener,
   an address not on this host (`bind_failed`), share read-only / writable / read-only fallback, in-flight
   policy change (`recheck` 405), canonical ACL, the ACL with the host's peer, status members,
   restart from `service.json`, disable closes ports, start-time errors, legacy migration, refused
   starts (invalid `service.json`, missing directory).



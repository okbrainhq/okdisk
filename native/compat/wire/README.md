# Differential wire suite: Go `okdiskd` vs `okdisk-native`

`native/compat/wire/` sends the same scripted requests to the production Go service
(`build/okdiskd`: admin site, user listener, WebDAV share, OKPhotos direct API) and to the native
C daemon (`build/okdisk-native`), in lockstep, and compares the replies. Go is the reference: every
difference is reported, grouped and prioritised, and any difference fails the run. Nothing is
skipped silently; the few normalisations (ids, times, ports, filesystem counters) are listed in the
results file itself.

```sh
sh native/compat/wire/run.sh [options]          # builds what is stale, then runs (~10 s)
python3 -I native/compat/wire/compat.py [options]    # run only (binaries already built)
```

| Option | Effect |
|---|---|
| `--out FILE` | full results JSON (default `RUN/results.json`; with `--out` the scratch run is removed unless `--keep`) |
| `--compact FILE` | compact machine-readable summary: counts, families, coverage, diff groups, one row per case |
| `--baseline FILE` | an earlier full results file: lists new and resolved diff groups |
| `--only REGEX` | only cases whose id matches (setup steps still run) |
| `--raw` | also write each reply (status, headers, first 64 KiB) to `RUN/raw/ID.{go,native}.txt` |
| `--no-strict` | exit 0 even with differences |
| `-v` | one line per case |

Exit status: `0` all cases identical, `1` differences, setup errors or Go routes missing from the
catalog, `2` refused setup (`run.sh`: a build failed).

`run.sh` runs `make native` (C only, no Go) and, for the reference only,
`GOPROXY=off GOTOOLCHAIN=local GOFLAGS=-mod=readonly make build-server` (offline, local
toolchain, no downloads); `COMPAT_BUILD=0` skips both. `make native` uses the vendored OkCore 0.4.2
SDK in `third_party/okcore/<os>-<arch>/` by default (or explicit `OKCORE_SDK` / `NATIVE_SDK`).
No Makefile target is added; nothing here is part of `native-check`.

## Isolation

- Each run makes `build/compat-wire/run.XXXXXX/` with a disposable `HOME` (+ `XDG_*`, `TMPDIR`)
  and two independent pilot fixtures made by `pilot/fixture.sh` with the real `okdiskctl`:
  `go/root` and `native/root` (catalog, `stores/{alpha,beta}`, the same generated files). No data
  but this fresh test state is read or written. The daemons get `PATH=/usr/bin:/bin` and that
  environment only.
- Go: `okdiskd --state go/root/state --service-dir go/root/service --admin-port 0`, then
  `PUT /api/listener` and `PUT /api/share` with `"host":"127.0.0.1"` and free ports (`writable`
  share). Native: `okdisk-native --fixture native/root --port 0` with the
  `.okdisk-dav-writable` marker. Every listener is `127.0.0.1`; nothing binds a LAN address and no
  live service or store is touched. Both are stopped with SIGTERM (their exit codes are in the
  results).
- Requests go Go first, then native, for every case, so the two stores take the same changes. A
  case that changes state on one side only (a real difference) can shift later counters, e.g.
  `generation`; those follow-on differences are reported too, under their own cases.

## Families and mapping

| Family | Go | Native |
|---|---|---|
| `admin` | admin port: UI files, `/api/…`, `/admin/bin…`, `/admin/files/v1/…` | the one port, same paths |
| `files` | user listener: `/v1/…` | same paths |
| `pools` | `/v1/dirs` with `"mode":"shared"`, `/v1/dirs/<pool>/…`, `/api/pools…` | same paths |
| `dav` | share: `/<dir>/<path>` | `/dav/<dir>/<path>` (the prefix is stripped from hrefs and `Destination`/`Location` values before comparing) |
| `direct` | share: `/_okdisk/v1/<op>` + `X-OKDisk-API: 1`, marker `.okphotos/root.json` (`init` of a `working` root in `photos`, a `previews` root in `music/lib`) | same path |

## What is compared

- **Status** (priority 1).
- **Error code** (`"error"` of a JSON body) and **payload** (priority 2): JSON by key (key order
  ignored, array order compared; an order-only difference is priority 4, info), WebDAV
  multistatus by href and property (value and per-property status), NDJSON rows, multipart batch
  parts by `X-OKDisk-Index` (headers, length, SHA-256 of each part, closing boundary), any other
  body by length and SHA-256 (text up to 200 bytes is shown). When Go answers an error with no
  JSON body (WebDAV) and the statuses agree, the body format difference is priority 3.
- **Headers** (priority 3): every header except `Date`, `Connection`, `Keep-Alive`,
  `Transfer-Encoding` and `Content-Length` (compared on `HEAD` and raw downloads), values
  normalised as below.
- Differences are grouped by priority, kind, route (or header) and values; each group lists up to
  six case ids.

Normalisations (also in `normalisers` of every results file): fixture root -> `<ROOT>`, ports ->
`<PORT>`; 32/16-hex ids -> stable aliases (`dir:<name>`, `store:<basename>`, `pool:<name>`,
`catalog`, else an ordinal per JSON key); 64-hex digests are kept; time fields and Unix
times -> `<time>`, durations -> `<dur>`; free/available/total filesystem counters, inode numbers
and nanoseconds; `txid` (per commit, random); lock tokens/UUIDs; recovery candidate names;
cleanup-plan items (store records with random ids) as sorted `kind store path` strings; in
shared directories the member chosen for a file (rendezvous hash over random member ids): member
`seq`/`dir`/`generation` masked and per-member lists compared as multisets.

## Catalog and coverage

`ROUTES` in `compat.py` catalogs the Go routes by family (78 entries: admin API, bin, admin
mirror, user API kinds, pool routes, DAV methods, direct operations, guards). Each case names its
route; `coverage` lists the uncovered ones. `scan_go_routes()` re-reads `linux/server/*.go`
(route literals, pool actions, `/v1` route kinds) and `linux/dav/direct.go` (operations) on every
run: a route the catalog does not name is listed in `uncataloged_go_routes` and fails the run (route
drift). Native-only routes (`/api/events`, `/api/okcore/…`) are listed but not compared.

## Results format (`okdisk-compat-wire/1`)

`meta` (commit, `main`, dirty flag, binary SHA-256 prefixes, ports, exit codes), `counts`
(`cases`, `match`, `mismatch`, `info`, `status_match`, `no_p1_p2`, per priority, `diff_groups`),
`families`, `coverage`, `priorities`, `normalisers`, `setup_errors`, `differences` (groups) and
`cases` (full: every diff with Go and native values; compact: one row per case with
`case_columns`).

## Result on `main` 0ac8ad1 (2026-12-16)

414 cases over 78/78 routes, no uncataloged Go route, no setup error, both daemons exited 0,
identical results over four consecutive runs. Status equal in 378/414, no status or payload
difference in 328/414, 0 cases byte-for-byte equal (every reply differs in headers).

Priority 1 (status), by weight:
1. `POST /v1/dirs/<dir>/transfer` (server-side move/copy between directories): native `501` for
   all six cases (Go 200/400).
2. Guards: a foreign `Host` is `403 forbidden` (Go `421 bad_host`) on admin, `/v1` and DAV; a
   foreign `Origin` `forbidden` vs `origin_not_allowed`; `X-OKDisk-Admin` sent twice is refused
   (Go accepts); `/admin/files/…` downloads need the admin header (Go exempts them); two equal
   `Content-Length` headers are `400` (Go accepts and stores the file); a GET body is the host's
   `400 bad request` (Go `unexpected_body`).
3. Missing features answer `501`/`405`: `/api/listener`, `/api/share`, pool `forget` and
   `lost-files`, `PATCH` of a pool file (`403 pool_read_only`), DAV `COPY` of a collection,
   `UNLOCK` (and `LOCK` with a body is `400`; Go grants it with a `Lock-Token`).
4. WebDAV semantics: `PROPFIND` with `Depth: infinity` or no `Depth` is answered (Go `403
   propfind-finite-depth`); `If-None-Match` gives `200` (Go `304`); chunked `PUT` is `411` (Go
   `201`; direct `put` Go `400 invalid`); `MKCOL` with a body `415` (Go `400`), at the share root
   `405` (Go `403`).
5. Smaller: `HEAD` on `/v1/…/files/…` is `200` (Go `405`); the direct `file` honours `Range`
   (`206`, Go ignores it); a nonexistent store path is `403 outside_fixture` (Go `400
   invalid_path`), a rebuild of one `403` (Go starts the job); `/api/…` on the user port is the
   admin `403` (one port by design; Go `404`).

Priority 2 (payload): PROPFIND has no `lockdiscovery`/`supportedlock` (34 responses),
`current-user-privilege-set` or root `displayname`, and `getcontenttype` is
`application/octet-stream` (Go `text/plain`); `/api/status` `service` has no listener/share
details or pool registry/journal and `service_dir` is `ROOT/native`; `/api/pools/<id>` lacks
`capacity`, `lost_files` and per-member layout counters, `actions` adds `drain`, `pending_steps`
is `[]` (Go `null`), a deleted pool lists `problems`; `/api/pools…` adds
`journal.last_reconcile`; `/api/status` after a pool purge lists member dirs in `purged_dirs`
(Go `pool_members`); `served_name` gets a `~<id8>` suffix.

Priority 3 (headers, everywhere): native adds `Referrer-Policy` (all), `X-Content-Type-Options`,
`Cross-Origin-Resource-Policy` and `Cache-Control` on DAV/direct; it lacks
`Content-Security-Policy` and `Cross-Origin-Opener-Policy` on admin replies (the CSP is a meta tag
in `index.html`, which therefore differs by one line); DAV errors are JSON (Go empty);
`DAV: 1` (Go `1, 2`); `X-OKDisk-Range-Verification: whole-sha256` (Go `blocks-v1`); pool
downloads miss `ETag`, `Content-Disposition`, `X-Content-SHA256`, `X-OKDisk-Generation` (OkCore's
4-header limit); `Accept-Ranges` and `Allow` sets differ in places.

## Result on branch 066 (2026-12-16, OkCore SDK 0.4.0)

Native built with `OKCORE_SDK=build/okcore-0.4.0` and its reviewed `NATIVE_SDK_SUMS`. Before the
fixes of this branch (same SDK): status equal 378/414, no P1/P2 difference 328/414, 307 groups.
After: 388/414, 348/414, 243 groups (66 resolved; 2 "new" are the regrouped `generation` of the
directory `empty`, a follow-on of `v1.two_lengths`), identical over two runs. Fixed: `POST
/v1/dirs/<dir>/transfer` between plain directories (all six cases equal), `HEAD` of a `/v1` file
(`405`), a missing store path below `ROOT/stores` (`400 invalid_path` with `cli`; a rebuild job
that fails), no download headers on the host's `416`.

## Result on the Linux candidate (2026-12-16, OkCore SDK 0.4.1)

Native built with the default `build/okcore-0.4.1`. Status equal 408/414, no P1/P2 difference
391/414, 105 groups (from 404, 376, 148 after merging the listener/pool/DAV work: 44 groups
resolved). Fixed here: `/admin/files/…` downloads without the admin header (Go
`isAdminFileDownload`), chunked WebDAV `PUT` (`201`) and direct `put` (`400 invalid`), the direct
`file` ignores `Range`, the `/api/pools…` views (`last_reconcile` only after a pass that did work,
pool `actions`, detail `capacity`, per-member usage/store fields, `pending_steps` `null`, Go's
`problems`, `trash_ids` of a delete, `old_name` only on a renamed restore, the purge answer) and the
pool capacity's transfer budget.

Left, and why (none is faked or normalised away):
- P1, host-bound (OkCore 0.4.1 app host): a foreign `Host` is the host's `403` (Go `421`); a
  duplicated `X-OKDisk-Admin` reads as invalid (`ok_req_header`, Go takes the first); two equal
  `Content-Length` headers are the host's `400`. The follow-on `generation` P2 rows come from the
  last one (Go stored the file, native did not).
- P1, one port: `/api/status` on the user family is the admin `403` because `--fixture` serves
  admin, `/v1` and DAV on one port (Go: `404` on its user listener; `--existing` has separate
  listeners, compared in `native/tests/listeners.sh`).
- P2: `service.listener` / `service.share` are not running in the native fixture run (the suite
  starts `--fixture`, Go gets `PUT /api/listener` / `/api/share`), `service_dir` is `ROOT/native`;
  Origin refusals are the host's `forbidden`; one pool `layout` multiset differs only by which
  member holds the file (rendezvous over random ids).
- P3: OkCore's fixed headers (`Referrer-Policy`, CSP/COOP, `Accept-Ranges`, JSON host errors) and
  header-count limits.

## Limits

- One fixture shape (two stores on one filesystem, the pilot data); no concurrency, large files,
  slow clients, restarts, store failures or drains; jobs only as far as their final JSON.
- Event streams (`/api/events`) and native-only routes are not compared; `OPTIONS`/`Allow` and
  error message texts are compared but message wording is priority 3.
- Placement inside shared directories is masked (see above), so it is not verified that both pick
  the same member.

# Native WebDAV share and direct API: parity with the Go share

`native/dav*.c` serve WebDAV under `/dav/` and the OKPhotos direct API under `/_okdisk/v1/<op>`
(`X-OKDisk-API: 1`) in `build/okdisk-native`, on the C engine in process (`okd_execute`). The
reference is the Go share, `linux/dav` (`dav.go` ServeHTTP, `meta.go`, `propfind.go`, `path.go`,
`direct*.go`, and `pool_promote.go` / `linux/pool/promote.go` for transfers between directories).
The share's `/` is `/dav/`; `/<dir>/<path>` is `/dav/<dir>/<path>`; hrefs carry the `/dav` prefix.

## Files

| File | What |
|---|---|
| `dav.c` | dispatch in Go's order (guards, method/write gate, target, framing, Destination, If, preconditions, locks), PROPFIND, GET/HEAD, PUT, MKCOL, DELETE, COPY/MOVE in one directory, LOCK/UNLOCK, PROPPATCH |
| `dav_meta.c/h` | `MetaStore`: locks (`opaquelocktoken:` UUIDv4, exclusive/shared, Depth 0/infinity, `Timeout` default 600 s, max 3600 s, refresh, expiry, 4096 locks), the RFC 4918 `If` header, `CheckLocks`, dead properties, `AfterMutation`, `transferMeta` |
| `dav_xml.c/h` | strict namespace-aware XML reader (UTF-8 only, no DTD, predefined entities and character references, Go's tree limits), `serializeXMLElem`, `writePropNameEmpty`, `parsePropfind` |
| `dav_http.c` | `decodeTarget` / `decodeDAVURI` (same-origin `Destination` and `If` tags), `encodeDAVHref`, IMF / ISO dates, `parseMtime`, ETag lists, `contentTypeForName` |
| `dav_transfer.c/h` | MOVE/COPY across top-level directories: copy through the verified read, read back, delete the source; same bytes count as transferred; folders merge; 207 for an incomplete folder |
| `dav_engine.c/h` | engine calls (`browse` with `attrs.mtime` and `generation`, `create-with-attrs`, `setattrs`, `folder-create` with attrs, `delete`/`folder-delete` with the bin id, `trash-restore`), Go's `err_to_http_write` / `err_to_http_read` |
| `dav_direct.c/h` | the direct API (`stat`, `file`, `hash`, `walk`, `batch`, `init`, `mkdir`, `put`, `replace`, `rename`, `remove`, `rmdir`) |

## What matches Go

- **Class.** Read-only: `DAV: 1`, `Allow: OPTIONS, PROPFIND, HEAD, GET`, every mutation (also
  `LOCK`/`UNLOCK`) `405`. Writable (`ROOT/.okdisk-dav-writable`, Go's `writable`): `DAV: 1, 2`
  and `LOCK, UNLOCK` in `Allow`; `supportedlock` lists exclusive and shared write locks.
- **Status codes.** `403` for `PUT`/`MKCOL`/`DELETE`/`MOVE`/`COPY` of `/` or a whole directory;
  `400` for a body on a method without one (MKCOL included), `Content-Range` on PUT, bad
  `Depth`/`Overwrite`/`X-OC-Mtime`/`Lock-Token`; `409` for a trailing slash on PUT, a missing
  parent, a Destination with a trailing slash on a file; `403` when source and destination
  overlap (also the same path); `502` for a Destination on another origin, `https`, or outside
  `/dav`; `412` for `Overwrite: F` and failed `If`/`If-Match`/`If-None-Match`/`If-Unmodified-Since`;
  `423` for a lock without its token; `405` for MKCOL of an existing path and PUT on a
  collection; engine errors map as `core_bridge.c` (`exists`/`not_empty` 409, `replica_unavailable` 503, ...).
  Error replies have an empty body.
- **PROPFIND.** `Depth` missing or `infinity`: `403` with `<D:propfind-finite-depth/>`; `0`/`1`
  only. allprop / propname / prop / include; ten live properties (displayname, resourcetype,
  getcontentlength, getcontenttype by name, getlastmodified, creationdate, getetag,
  supportedlock, lockdiscovery, current-user-privilege-set); dead properties; one `404` propstat
  for the rest; at most 64 named properties (`413`); the root's children sorted by name.
- **Modification times.** `X-OC-Mtime` on PUT and MKCOL (`create-with-attrs`, or `put` +
  `setattrs` guarded by the new generation), `getlastmodified` / `Win32LastModifiedTime` in
  PROPPATCH (`setattrs`), `Last-Modified` on GET/HEAD, `If-Modified-Since` (`304`),
  `If-Unmodified-Since` (`412`), direct `stat`/`walk` `mtime` (`-1` without one). A share written
  by the Go server is listed byte for byte the same (tested).
- **PROPPATCH.** All or nothing: protected live properties `403`, the others then `424`;
  results grouped by status in order of appearance; dead values stored as Go serialises them.
- **Locks.** Creating a lock on an unmapped URL makes an empty file (`201`); refresh is an empty
  LOCK body with the token in `If` (`412` otherwise); a lock on a collection's parent guards
  member creation/removal; DELETE/MOVE check the subtree; UNLOCK needs a token that covers the
  request URI (`409`). DELETE and MOVE drop the locks below the source; COPY/MOVE carry dead
  properties. Direct writes run the same checks under the equivalent verb (`readonly`).
- **COPY/MOVE in one directory.** Collections are copied through a hidden
  `.okdisk-dav-stage-<hex>` tree and moved into place; a collection that replaces something
  (or is replaced) sends the old one to the bin first and restores it if the move fails;
  `Depth: 0` copies the collection alone; `MOVE` with `Depth: 0` of a collection is `400`.
- **Across directories.** The rules of "Moving and copying between directories" in
  `linux/server/API.md` for two plain directories (limits 65,536 entries and 256 levels,
  `Retry-After: 30` on 503).

## Differences (host limits, kept)

- A 405 always carries the share's `Allow` (Go's mutation handlers send none; the OkCore host
  would add its own generic list). No `Connection: close`.
- A matching `If-Range` returns the whole file (`200`): the host applies `Range` only without
  `If-Range`. `416` has no `Content-Range` header (not settable). `304` also carries the host's
  immutable `Cache-Control`.
- Large (`>= 1 MiB`) full WebDAV `GET` and `/_okdisk/v1/file` responses stream directly via
  OkCore's `ok_res_stream` from a bounded `AF_UNIX` socketpair producer using `dav_merkle_next_chunk`
  (initial batch pre-verified before headers are sent; mid-stream errors fail closed by closing
  short of `Content-Length`; concurrent producers are capped and cancelled cleanly on client
  disconnect, stall timeout or shutdown), with zero full-file disk staging. Smaller files,
  `206` ranges, missing/corrupt sidecars, prior-SDK builds (without `OK_HAS_RES_STREAM`), `PUT`,
  `COPY` and transfers continue to use the staged verified path while reserving bytes against the
  daemon's shared transfer budget (`--max-temp-bytes` and `--disk-reserve`, shared with `/v1` and
  pool transfers so concurrent staging cannot exhaust local temp space); files above the live share
  limit (`app_share_max_bytes`: `--max-temp-bytes` in okdiskd/existing mode, default 8 GiB, or
  `--max-upload` in fixture mode, clamped to `OK_MAX_UPLOAD`: 1 TiB on 64-bit OkCore 0.4.2, 1 GiB
  on 32-bit or 0.4.1) are `413` (`io` on `/_okdisk/v1/` direct writes; `too_large` in direct
  `batch`). Non-file limits stay intact (64 KiB XML/marker, 1 MiB direct batch request, 16 MiB
  direct batch payload, 64 MiB walk, 2 MiB PROPFIND reply -> `507`).
- Locks and dead properties live in this process (as in Go) and are lost at restart.
- Direct `rename` checks the destination under `a->data_mu` and then moves (Go's core re-checks
  inside its commit); an external `okdiskctl` in between is not fenced.
- Shared directories (pools), as Go's `pool_write.go` and `direct_write.go`: reads through
  `pool_share.c` (listed at the root under their served names, merged PROPFIND, GET/HEAD from the
  holding member), writes through `pool_share_write.c` (POOL.md "Writes through the share"): PUT
  (placement, an existing file overwritten on its holder, `X-OkDisk-Group`), MKCOL, DELETE (a
  file into its holder's bin, a folder on every member through the journal), MOVE (a file inside
  its holder; over a file on another member or over a collection through the journal; a
  collection through the journal), COPY of a file (verified read from the holder, placed like a
  PUT; a collection is `405` with Go's pool `Allow`), PROPPATCH of the mtime, LOCK of an unmapped
  name; a `503` there carries `Retry-After: 30`. The direct API writes pools the same way (init,
  mkdir, put, replace, rename, remove, rmdir). A MOVE/COPY across top-level directories with a
  shared directory on either side (Go `pool_promote.go` over `pool.Transfer`) is `405` after the
  same preconditions and lock checks. No drain generations. Direct-API case folding is ASCII only.
- Chunked bodies follow `dav.go`: one `chunked` coding for `PUT` and the XML methods (`501` for
  another coding, `400` for other methods); the direct API refuses them (`400 invalid`). The
  direct `file` always sends the whole file (`200`, Go ignores `Range` there).

## The network share (`dav_handle_share`, workspace 067)

The same code serves the share of `service.json` on its own OkCore service listener
(LISTENERS.md): the mount is per thread (`du_set_mount`): `""` there, so `/` is the share root and
hrefs carry no prefix, exactly as the Go share; `/dav` on a fixture's admin port. Per request:
`net_share_guard` (draining, replaced listener, Host, Upgrade/Trailer, Content-Encoding, Expect),
the early `405` of a read-only share without ACL, `net_share_authorize` for the top-level name (a
COPY to another top-level directory authorises its source for reading and its destination for
writing), the root PROPFIND filtered by the ACL, and under `a->data_mu` before every commit
`net_req_recheck` plus a fresh authorisation (Go `checkWriteUnderLock` /
`verifyPathWriteLocked`). The direct API authorises its `root`'s top-level name the same way.
The peer is the host's `ok_req_peer_ipv4`. `listeners.sh` compares the PROPFIND bodies of a share
written by okdiskd with okdiskd's own: byte-identical for both plain and shared directories.

## Tests

`native/tests/dav_compat.sh` (part of `make native-check`): 281 native checks on a fresh pilot
fixture. With `GO_DAV=/abs/build/okdisk-dav` (from `make build-server`) it also lets the Go share
write a fixture (MKCOL/PUT with times, PROPPATCH) and compares the native PROPFIND of it byte for
byte, then runs one request sequence (65 requests: methods, locks, If, PROPPATCH, COPY/MOVE
in and across directories) against both servers on twin fixtures and compares status, `DAV`,
`Allow`, `ETag`, `Last-Modified`, `Lock-Token` presence and the normalised XML (360 checks).
Passed also under ASan+UBSan with leak detection.

`native/tests/dav.sh` predates this work; its class-1 assertions were replaced by the Go values
in workspace 067 (checked against `build/okdisk-dav`): `<color xmlns="urn:x"/>`, PROPFIND without
Depth `403` propfind-finite-depth (the body-error checks now send `Depth: 1`), MKCOL with a body
`400`, MKCOL of a directory `403`, `DAV: 1, 2` and `LOCK, UNLOCK` in `Allow` when writable, COPY of
a collection `201`, MOVE into its own subtree `403`, PROPPATCH of an invalid getlastmodified `207`
with a `400` propstat, an empty LOCK body (refresh without If) `412`.

## Shared directories (pool integration: `pool_share.c` + `pool_share_write.c`)

`dav.c` resolves every path through `dv_lookup` (path to item) and lists through `de_list` /
`de_dirs`; shared-directory reads go through `pool_share.c` and single-pool writes (WebDAV and
OKPhotos direct API) go through `pool_share_write.c` (`POOL.md`). Cross-top-level WebDAV
`MOVE`/`COPY` with a shared directory on either side stays `405` (use `/v1/.../transfer`). Locks
and dead properties (`dav_meta.h`) work on DAV paths for both plain and shared directories.

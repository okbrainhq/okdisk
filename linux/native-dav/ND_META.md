# Native DAV metadata

`nd_meta.c` handles LOCK, UNLOCK, and PROPPATCH. The dispatcher calls these through
`nd_meta_method()`. For other methods, call `nd_meta_check()` after access checks
and URI decoding, before changing the store. Keep the dispatcher write mutex held
through preconditions, the store operation, and `nd_meta_after()` on successful
COPY, MOVE, or DELETE. The check stages property transfers before the store write,
so an allocation/capacity failure can be reported without losing properties.
PROPFIND calls `nd_meta_property()` for named values (including `DAV:supportedlock`
and `DAV:lockdiscovery`) and `nd_meta_all()` for dead-property allprop/propname
contributions; the caller enumerates live properties. Each hook produces its own
snapshot, and no metadata mutex is held during response writes.

- Locks and dead properties live **only in the current server process**. A restart
  clears both, including outstanding lock tokens. An empty file actually created
  by LOCK remains in the store after expiry, UNLOCK, or restart. Other processes
  and non-DAV store writers do not participate in locking or metadata maintenance.
  Metadata is keyed by path, so out-of-band deletes/renames are not tracked.
- This API relies on the dispatcher's access control and assumes one DAV principal.
  It does not bind tokens to different users; a multi-principal server must supply
  authenticated principal identity before exposing these methods. Absolute `If`
  tags are for the native plain-HTTP origin: they must match `Host` and its effective
  port. Absolute-path tags work too. No forwarded origin headers are trusted.
- Supported write locks are exclusive and shared, depth zero or infinity. Default
  lease is 600 seconds, capped at 3,600 seconds (including `Infinite` requests), with
  a 1-second minimum. The monotonic clock controls expiration. Shared locks at the
  same root accept any submitted token for that root; namespace operations also
  check affected parent memberships and direct descendant lock roots. COPY does not
  require source locks and never copies them; MOVE does not carry source locks.
- The process admits up to 256 live locks, with 16 KiB of serialized owner XML each,
  and up to 2,048 dead properties with an 8 MiB aggregate accounting limit. A
  metadata XML body may be at most 64 KiB, 32 levels, 1,024 nodes and 1,024 attributes
  or namespace declarations, and one patch may contain up to 128 operations.
  DTDs are refused. Stored XML preserves mixed text, namespaced children,
  attributes, bindings/prefixes, and inherited `xml:lang`; comments and processing
  instructions are not retained. Built-in live properties other than the mtime
  set operations below (including the computed display name) are protected.
  Conditions allow up to 128 terms and 32 tagged groups in a 16 KiB header and
  use weak comparison for SHA ETags.
- The `nd_meta_check()` interface returns HTTP status only; the dispatcher owns
  its error response bodies. A LOCK conflict confined to a descendant returns a
  207 with the conflicting child (423) and the requested resource (424).

## Writable timestamps

- `PROPPATCH` can set `DAV:getlastmodified` or its Windows write alias,
  `{urn:schemas-microsoft-com:}Win32LastModifiedTime`, on files and collections
  below the top-level managed directories. Neither property can be removed.
  Both set the same catalog mtime through `okdiskctl setattrs`, preserving mode
  and atime while core manages ctime. Normal `PROPFIND` and file `Last-Modified`
  report the resulting UTC time to whole-second resolution.
- A patch validates every operation and stages dead-property changes before the
  core write. If both names are set, the last in document order wins, with one
  core mutation. A rejected operation leaves the other operations unapplied
  (424). Staged dead properties publish only after core reports success. This
  does not extend the core's recovery guarantees for a commit reported in doubt,
  or provide isolation from non-DAV writers.
- Values accept RFC 1123 dates with `GMT`, `UTC`, or a numeric offset, or decimal
  Unix seconds with up to nine fractional digits, within the core range
  (0 through 4294967295.999999999). Parsing does not use the host's time zone or
  locale. Legacy date formats and free-form floating-point syntax are not
  supported.
- Writable `PUT` and `MKCOL` accept `X-OC-Mtime` with unsigned whole Unix
  seconds. Invalid values return 400 before the write. A valid timestamp is a
  generation-guarded follow-up to the upload or creation: if that update fails,
  the new content or collection may already exist.
- The vendored Python server gates the Windows behavior and `X-OC-Mtime` behind
  options its service configuration does not enable. Native writable shares
  support these two extensions without separate toggles. They do not emulate
  the legacy MiniRedir user-agent exception or the other Windows attribute/time
  hotfixes. The Windows name is a write alias, not a readable dead property.
  Like the vendor, native DAV does not emit an `X-OC-Mtime: accepted` header.

Run the HTTP timestamp tests with a writable build and scratch replicas:

```sh
python3 -IB linux/tests/native_dav_timestamps.py -v
```

Run the isolated metadata harness from the repository root:

```sh
sh linux/native-dav/tests/test_meta.sh
```

It links the production metadata implementation against in-memory HTTP/store
fixtures. In a split checkout, `ND_HTTP_INCLUDE` and `ND_MUTATIONS_INCLUDE` may
point to directories containing the peer headers. To run with sanitizers, set
`CFLAGS='-g -fsanitize=address,undefined'`.

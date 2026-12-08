# OKDisk on-demand macOS mount

Build from the repository root with the macOS Command Line Tools. The executable
is C and uses only macOS-provided libraries: libcurl, Foundation/CoreFoundation
(JSON), libobjc, and the native `/sbin/mount_nfs`. No package install, daemon
registration, privileged source port, or privilege elevation is performed.

```sh
make -f client/mount/mount.mk
point=$(mktemp -d /private/tmp/okdisk-mount.XXXXXXXX)
chmod 700 "$point"
build/okdisk-mount --host 192.0.2.10 --port 8080 \
  --dir 0123456789abcdef0123456789abcdef --path 'remote folder' \
  --mountpoint "$point"
```

The CLI does not enable the API for you. On the server, open the local Admin UI,
choose **API → Enable user API**, and apply the address and port. Use loopback
for same-Mac testing, or a specific LAN address on a trusted network only:
this listener is plain HTTP with no authentication and allows reads and writes.
For CLI-only setup, run this on the server (same-Mac example; change the
`host` only if you intend to expose the API on a trusted LAN):

```sh
curl --fail --show-error -X PUT http://127.0.0.1:8770/api/listener \  -H 'X-OKDisk-Admin: 1' -H 'Content-Type: application/json' \
  --data '{"enabled":true,"host":"127.0.0.1","port":8771}'
```

See [listener configuration](../../linux/service/API.md#user-listener-configuration).
Use the actual numeric IPv4 or IPv6 service address and directory ID. Pass
`--path ''` for the remote root. The local mountpoint must already exist, be
empty, and be owned by the caller with mode `0700`; use a private parent too if
other users should not see its name. macOS privacy controls (TCC) may deny
Network Volumes access to the app or Terminal that launched the helper, even
if the kernel attached the mount. Run from a local session already allowed to
access Network Volumes; an SSH session may be blocked. The helper does not
change privacy settings or elevate privileges.

The foreground process writes **exactly one `READY` line** to stdout once the native read-only mount is confirmed in the
mount table and its root can be opened. Diagnostics go to stderr and setup
errors exit nonzero. Keep the process running; SIGTERM, SIGINT, or SIGHUP asks
it to unmount while the RPC listener is still serving. It retries a busy
unmount with a forced unmount of its own read-only mount only. Cleanup denied
by the OS is reported and exits nonzero. A signal like SIGKILL cannot run this
cleanup. Once detached, the mountpoint is still the caller's directory.

## I/O and isolation

- A private IPv4 loopback TCP listener serves MOUNT v3 and NFSv3 on one ephemeral
  port. Native `mount_nfs` gets explicit `port` and `mountport`; no rpcbind,
  lock daemon, or quota daemon is required. The mount is read-only, nodev,
  nosuid, and noexec in the read-only attachment path. The RPC bridge can
  also be exercised directly without the native attachment.
- The bridge performs only request-driven HTTP. The MOUNT request verifies the
  selected directory once with `browse`. Lookup, metadata, and listing use only
  the needed single-directory `GET /v1/dirs/<id>/browse?path=…`; READ rechecks
  file metadata via its parent and requests the relevant interval from `GET
  /v1/dirs/<id>/files/<path>`. No bridge prefetch, recursive traversal, locally
  staged files, or content cache. Per-request listings and read buffers are
  discarded. Cross-request state is limited to handle identities, local
  directory change markers, and a bounded volatile RPC duplicate-reply table.
- The mount requests `noac`, `nonegnamecache`, `readahead=0` and `nordirplus`.
  The bridge cannot turn off all macOS kernel caching: data may remain in the
  kernel's page/buffer cache, and VFS and applications can do their own lookup,
  block read and directory read operations. An application read need not map
  one-to-one to a READ RPC. This is not a guarantee of immediately visible
  upstream changes, or of zero kernel caching. WebDAV is not used.
- Regular operations check the caller's AUTH_SYS UID and unguessable handles;
  mounted directories and files are owner-only. The macOS kernel sends MOUNT
  and some root metadata probes with AUTH_SYS UID 0; that credential is allowed
  only for bootstrap and synthetic root metadata, not enumeration or file
  reads (unless UID 0 is the invoking account). The random export is closed for
  new MOUNT calls after attachment. AUTH_SYS is client-asserted, not secure
  peer authentication, and the startup export can be visible locally. Do not
  treat this as a security boundary against a determined local user. Upstream
  HTTP is unencrypted; use a trusted network.
- Reads are capped at 64 KiB per READ. Browse responses are bounded to 8 MiB / 32,768
  entries per directory; the per-mount handle table is bounded to 65,536 path/type
  identities. The bridge fails requests rather than silently truncating a listing.

### Verified range reads

The v2 server supports [verified byte ranges](../../linux/service/API.md#byte-range-downloads).
The bridge requires an exact `206` `Content-Range`, `Content-Length`, and
`X-Content-SHA256` matching the
**whole-file** digest in the fresh browse metadata. It trusts the server to
verify the underlying bytes; it does not hash a partial body against a whole-file
hash. A missing or mismatched digest returns NFS I/O error without file bytes.
A legacy `200` is accepted only for an exact whole-file read from offset zero
with the expected length and digest. An ignored partial Range is rejected at
headers; the bridge never downloads and discards the full file. Empty files and
reads at EOF need no file GET. The server may still read and verify the whole
object before sending the requested interval.

### Writable RPC contract

- NFS WRITE sends only the requested range to `PATCH /v1/dirs/<id>/files/<path>`;
  SETATTR for size uses the same endpoint with an empty body and `X-OKDisk-Size`.
  Successful WRITEs are reported as `FILE_SYNC` only after the server confirms
  its synchronous durable transaction. COMMIT checks the file handle and returns
  the same per-bridge verifier; the bridge has no buffered writes to flush.
- CREATE uses atomic `PUT` with `If-None-Match: *`. EXCLUSIVE also sends a
  verifier-derived `Idempotency-Key` and requires the server to persist and
  replay it as part of conditional creation. A replay is accepted only against
  the corresponding live version. Older daemons ignored `If-None-Match`, so
  the bridge first checks that the write API is present; it never issues an
  unconditional replacement PUT. RENAME uses one atomic `POST …/move`.
- RMDIR requires `POST …/rmdir {"path":…}`, with a server-side atomic empty
  check. The legacy `DELETE …/folders` recursively trashes the subtree and is
  never used for NFS RMDIR.
- Modes and ownership are projected to the mounting account (`0600` files and
  `0700` directories). The service does not store POSIX ownership, modes or
  settable times, so the bridge rejects unsupported SETATTR changes and
  guarded truncation (which needs a server-enforced compare-and-set).

## Tests

```sh
make -f client/mount/mount.mk test        # CLI and RPC tests with an HTTP fixture
make -f client/mount/mount.mk test-e2e-read # Read RPC, real daemon + C core
make -f client/mount/mount.mk test-e2e      # Read/write RPC, needs the writable API
make -f client/mount/mount.mk test-mount  # Opt-in native mount, ls, cat, SIGTERM cleanup
```

[The E2E test](test_real_mount.py) starts `okdiskd` and the real C core with two
scratch replicas. It exercises the production loopback NFS bridge through
`probe.c`: metadata-only listing, nested and special paths, empty files, random
verified reads, same-size replacement and an upstream outage. No live data,
privileges or extra dependencies are needed beyond the build tools and Python 3.
[The write E2E test](test_write_mount.py) drives the same wire protocol for
exclusive retries, writes and truncation, directory changes, and atomic-save
replacement; it checks both stores and restarts the daemon and probe. These
are protocol tests, not evidence that macOS attached a writable volume.

The opt-in native test uses an HTTP fixture, a private temporary mountpoint and
the macOS kernel. It checks `READY`, `ls`, `cat`, write rejection and SIGTERM
detach. Run it locally without `sudo`, with Network Volumes access already
allowed. An SSH run on the development host hit `Operation not permitted` when
opening the attached mount; protocol E2E does not verify native access or cleanup.

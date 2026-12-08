# OKDisk on-demand macOS mount

Build from the repository root with the macOS Command Line Tools. The executable
is C and uses only macOS-provided libraries: libcurl, Foundation/CoreFoundation
(JSON), libobjc, and the native `/sbin/mount_nfs`. No package install, daemon
registration, privileged source port, or privilege elevation is performed.

```sh
make -f client/client.mk
make -f client/mount/mount.mk
```

Use the Client's Browse view to select a remote directory or subfolder, then
attach it. The helper must be a sibling of `okdisk-client`; it is not a command
users need to run. The server's user API must already be enabled on a trusted
network with the [writable API](../../linux/service/API.md). The LAN transport
is plain HTTP and unauthenticated.

## Native volume lifetime

- No user-supplied local path. The client uses a mode-0700 namespace under
  the macOS per-user temporary directory (`getconf DARWIN_USER_TEMP_DIR`),
  keyed by the canonical sibling `okdisk-mount` executable path. Each volume
  has its own mode-0700 directory and metadata-only lease. This location
  survives ordinary client restarts, not a promise of persistence across boots
  or app relocation. The filesystem is mounted by `/sbin/mount_nfs` as the
  signed-in account; the worker uses no global configuration or elevation.
- The mount is `rw,sync,nosuid,nodev,noexec`, browsable and non-automounted.
  The helper verifies the kernel mount and the published macOS volume root
  and name before sending `READY`. macOS takes the display name from the last
  NFS export component, not from a private mountpoint's leaf. The safe label
  is appended **after** the random capability; the bridge still accepts only
  the exact export during initial attach. No Finder favorites, symlinks, or
  sidebar preference changes are used.
- Eject from Finder or from OKDisk. The bridge stays active through ordinary
  eject and a busy failure. A separate kernel forced-eject timeout is disabled;
  no force is used by the client or helper. If the unmount syscall is denied,
  the worker can ask Disk Arbitration via `diskutil unmount` for the exact
  owned mount. Close open files and retry a busy eject. macOS chooses which network volumes to show in Finder's Locations.
- If the client dies, its worker attempts a normal eject and remains alive if
  macOS refuses. On restart, a still-live worker retains its lease lock and
  can receive another eject request without the client signaling a saved PID.
  For a dead worker, recovery attempts an ordinary eject only for the recorded
  NFS source, owner and exact mountpoint. It removes only verified, empty,
  local directories it created, never recurses and does not touch foreign
  mounts. An uncertain or busy attachment is left for review, not remounted.
- `/Volumes` was not writable by the test account. Both explicit-path and
  default `NetFSMountURLSync` experiments failed in the development sandbox;
  Apple's NFS NetFS plugin invokes `mount_nfs` rather than offering a different
  NFS driver. The private-path native mount was verified outside Seatbelt as
  a named, writable-flagged and browsable entry in the OS volume catalog.
  That SSH context did not have permission to list or write the mounted
  contents. Verify Finder itself and ordinary eject from a signed-in desktop
  session that already has Network Volumes access. OKDisk never changes TCC.

## I/O and isolation

- A private IPv4 loopback TCP listener serves MOUNT v3 and NFSv3 on one ephemeral
  port. Native `mount_nfs` gets explicit `port` and `mountport`; no rpcbind,
  lock daemon, or quota daemon is required. The RPC bridge can also
  be exercised directly without the native attachment.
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
make -f client/mount/mount.mk test-mount  # Low-level VFS smoke with the read-only HTTP fixture
make -f client/mount/mount.mk test-native-attach  # Desktop Finder + real daemon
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

[Native attach acceptance](test_native_attach.py) copies the two binaries into a
scratch installation, creates scratch store/daemon state and uses ephemeral
ports. It requires the writable server API. It checks the kernel mount table,
macOS's browsable-volume list and exact name, native create and offset write /
`fsync` with independent HTTP read-back, duplicate attach, busy eject, client
restart, and external eject. `test-native-attach` asks a desktop operator to
verify **Finder → Locations** and eject there; the noninteractive Python entry
point uses ordinary `diskutil unmount` instead and does **not** assert Finder UI behavior.
`--expect-denied` separately checks error reporting and local cleanup under a
known mount-denying sandbox; it is not a native success test.

`--expect-privacy-blocked` instead requires the kernel and named volume checks
to pass, existing privacy policy to block root access, and the exact volume
to be ejected and its local directory removed.

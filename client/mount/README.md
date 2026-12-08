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
- The mount is `rw,nosync,noasync,nosuid,nodev,noexec`, browsable and non-automounted.
  `nosync` allows ordinary kernel writeback. Darwin's distinct `async` option
  is unsafe here: it tells the kernel to treat `UNSTABLE` as durable. The helper
  checks that the live kernel mount does not have `MNT_ASYNC`.
  Before sending `READY`, the helper requires a successful NFS MOUNT handshake
  backed by a live upstream browse, the exact protected kernel mount, and a
  visible, browsable macOS catalog entry with the expected root and name. macOS
  takes the display name from the last NFS export component, not from a private
  mountpoint's leaf. The safe label
  is appended **after** the random capability; the bridge still accepts only
  the exact export during initial attach. No Finder favorites, symlinks, or
  sidebar preference changes are used.
- Eject from Finder or from OKDisk. The bridge stays active through ordinary
  eject and a busy failure. For OKDisk eject, it drains before calling unmount
  and serves new writes synchronously until that attempt finishes. A failed
  drain blocks OKDisk eject. If macOS detaches independently, a mere mount-table
  disappearance does not let the helper discard dirty data and release its lease.
  A separate kernel forced-eject timeout is disabled;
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
- `mounted` means macOS attached the volume. The helper does not open the
  mounted root or test its own reader permissions. Finder and other apps
  still need their own macOS Network Volumes access to open files. An attached
  volume can be inaccessible in a restricted session; that is not an attach
  failure or evidence of file usability. OKDisk does not change TCC or work
  around a reader's denial.

## I/O and isolation

- A private IPv4 loopback TCP listener serves MOUNT v3 and NFSv3 on one ephemeral
  port. Native `mount_nfs` gets explicit `port` and `mountport`; no rpcbind,
  lock daemon, or quota daemon is required. The RPC bridge can also
  be exercised directly without the native attachment.
- The bridge performs only request-driven HTTP. The MOUNT request verifies the
  selected directory once with `browse`. Lookup, metadata, and listing use only
  the needed single-directory `GET /v1/dirs/<id>/browse?path=…`; every READ
  validates fresh metadata via its parent, even on a content-cache hit. MOUNT,
  lookup, attributes, and directory listing never fetch file contents. There
  is no recursive traversal or persistent bridge content cache.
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

### Verified read cache

Each bridge has a private, RAM-only LRU holding at most 16 paths and 32 MiB
of payload, including the in-flight fill. A 64 KiB READ at offset zero starts
copy-out for files of at least 1 MiB; otherwise two adjacent reads of at least
16 KiB establish a sequential pattern. A fill fetches the whole object up to
16 MiB or a 4 MiB forward window for larger objects. Small random misses use
exact ranges and do not initiate readahead. There is one synchronous fill at a
time on the existing RPC thread; other clients can use it once verified. An
allocation failure falls back to an exact read; an upstream failure is not
retried against cached data. Shutdown frees the RAM; there are no scratch files.

A hit requires the same path, size, SHA-256, and revision/change marker from a
successful fresh browse; missing or unproven metadata never authorizes a hit.
Local writes and namespace mutations invalidate the affected paths (including
renamed subtrees) before contacting the upstream mutation route. Each fill
checks `Content-Length`, exact `206` `Content-Range`, and `X-Content-SHA256`
and `X-OKDisk-Generation` against browse (the generation header is required for
proof-aware servers; older servers can identify content by SHA alone). The
bridge also hashes every whole-object body locally. Partial transfers rely on
the v2 server's [verified range contract](../../linux/service/API.md#byte-range-downloads):
the server stages and hashes the entire object before sending the slice, and
the bridge matches that hash against browse. A whole-object hash cannot verify
a partial body independently, so the transport must be trusted. A legacy
`200` is accepted only for an exact whole-object transfer; an ignored partial
Range is rejected before the body. Empty files and EOF need no file GET.

`make -f client/mount/mount.mk test-e2e-read` exercises the bridge and daemon
with two physical replica stores without mounting. To compare copy-out against
an earlier probe binary, pass `--before /path/to/probe` to `test_readcache.py`.
The benchmark copies NFS RPC reply bytes to a local file; it does not measure
Finder or macOS VFS behavior.

### Writable RPC contract

- Only nonempty `UNSTABLE` WRITEs can be deferred. Each mount buffers at most one
  contiguous range (2 MiB), returning `UNSTABLE` until the server has published it.
  A full batch is drained before accepting more bytes. A gap or overlap on the
  pending file drains first and writes through. A quiet range starts draining
  after about 200 ms; failed idle flushes retry after a second, except conflicts.
  Without server support for guarded range writes the bridge writes through.
- `DATA_SYNC` and `FILE_SYNC` WRITEs return `FILE_SYNC` only after the durable
  server reply. `COMMIT` flushes the entire pending range for that file (satisfying
  partial and count-zero requests) and returns the WRITE verifier only on success.
  `READ`, `GETATTR`, and other RPCs observing that file's attributes drain first;
  stable WRITEs, truncate, and namespace mutations are barriers too.
- A batch is one contiguous PATCH, guarded by the base file generation under
  the server's mutation lock. This prevents a delayed write or retry from
  overwriting a newer outside write or replacement. A conflict or ambiguous
  reply is not success: the helper retains the range and blocks clean eject
  rather than guessing or replaying it against a newer generation. A confirmed
  conflict requires reconciliation with the originating writer; repeatedly
  retrying eject cannot resolve it.
- A crashed bridge can lose only its volatile range; its next instance has a
  different verifier. Handles and export capabilities are session-scoped, so
  recovery after **helper death** needs a fresh mount and client/application
  resend. This is not transparent recovery of an existing Darwin mount.
- Combined size and metadata or guarded SETATTR uses `POST …/attrs` and
  commits one revision after pending writes drain. The guard matches ctime and
  the observed entry generation; a racing upstream update fails the mutation.
- CREATE uses atomic `PUT` with `If-None-Match: *`. EXCLUSIVE also sends a
  verifier-derived `Idempotency-Key` and requires the server to persist and
  replay it as part of conditional creation. A replay is accepted only against
  the corresponding live version. Older daemons ignored `If-None-Match`, so
  the bridge first checks that the write API is present; it never issues an
  unconditional replacement PUT. RENAME uses one atomic `POST …/move`.
- RMDIR requires `POST …/rmdir {"path":…}`, with a server-side atomic empty
  check. The legacy `DELETE …/folders` recursively trashes the subtree and is
  never used for NFS RMDIR.
- CREATE/MKDIR and SETATTR store ordinary permission bits and explicitly requested
  atime/mtime, including nanoseconds and server-time requests. Range writes and
  actual size changes refresh mtime unless explicitly supplied in the same update;
  rename keeps the source's mode and times. No atime-on-read is generated. Files
  without stored metadata retain legacy defaults. The export root stays synthetic.
- The private mount reports only the mounting account's permission bits. Group and
  other bits are stored but do not grant local access; `noexec`, `nosuid` and `nodev`
  remain set. ACCESS denies new writable opens on read-only files. Raw owner data RPCs
  can still flush an already-open file (NFSv3 WRITE/SETATTR-size carry no open state),
  including a `CREATE 0444` followed by copyfile writes. Directory changes require
  owner write and search. Ownership changes, special mode bits, birth time, flags,
  ACLs, and native xattrs/resource forks are not supported. AppleDouble `._*` files
  are ordinary files; there is no metadata in hidden paths.

Run `make -f client/mount/mount.mk test-e2e` for the two-store RPC copy and cold restart
checks. In a macOS session with normal Network Volumes access,
`make -f client/mount/mount.mk test-metadata-native` also exercises `/bin/cp -RpX` and
an actual remount without Finder automation.

### Large copies

When the **server's** stores support native APFS cloning, PATCH shares unchanged blocks with
that store's verified previous object. Old versions are still retained as separate objects,
and their logical sizes still add up. Stores that cannot clone use a verified full copy.
Every published range or resize still verifies whole objects, so work per
publication grows with file size. A single [whole-file PUT](../../linux/service/API.md#client-routes-user-listener)
(or the Browse **Upload** action) is still cheaper for large files within the upload limit.

Same-Mac, loopback NFSv3 over the real daemon/core, two scratch replicas, 64 KiB
WRITEs plus COMMIT (medians of three, `bench_write_mount.py`):

| Request | Before | Batched | Successful PATCHes |
| --- | ---: | ---: | ---: |
| 4 MiB UNSTABLE | 3.773 s | 0.137 s | 64 → 2 |
| 8 MiB UNSTABLE | 11.113 s | 0.375 s | 128 → 4 |
| 16 MiB UNSTABLE | 35.768 s | 1.157 s | 256 → 8 |
| 4 MiB FILE_SYNC | 3.804 s | 3.784 s | 64 → 64 |

These are RPC measurements, not Finder copy measurements. The installed
`mount_nfs(8)` and published [Darwin NFS client](https://github.com/apple/darwin-xnu/blob/main/bsd/nfs/nfs_bio.c)
show that eligible background buffers use UNSTABLE while synchronous paths can
use FILE_SYNC. COMMIT verifier mismatch is handled by the [NFS client](https://github.com/apple/darwin-xnu/blob/main/bsd/nfs/nfs_vnops.c).
Only a native trace can establish the mix of WRITE stability levels, COMMITs,
and observation barriers emitted by a particular Finder copy.

## Capacity and mount metadata

NFSv3 `FSSTAT` reports [logical directory capacity](../../linux/service/API.md#directory-capacity)
for the configured directory ID, even when the export is rooted at a subtree. The bridge asks
for a fresh snapshot (`invarsec=0`). Root `FSSTAT`, `FSINFO`, and `PATHCONF` carry the same
synthetic root attributes as `GETATTR` for the macOS kernel's mount preflight. This does not
expand the kernel bootstrap credential's permission beyond root metadata.

Older servers without the route retain the previous zero/unknown capacity response; no local
disk capacity is substituted. A confirmed missing directory is stale and a failed or malformed
capacity response is an I/O error (not a successful report of free space).

## Tests

```sh
make -f client/mount/mount.mk test        # CLI and RPC tests with an HTTP fixture
make -f client/mount/mount.mk test-e2e-read # Read RPC, real daemon + C core
make -f client/mount/mount.mk test-e2e      # Read/write and capacity RPC against real scratch stores
make -f client/mount/mount.mk test-capacity-e2e # Focused two-store FSSTAT test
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
[The capacity E2E test](test_capacity.py) checks shared-filesystem accounting, actual NFS writes
to both stores, root bootstrap metadata, and loss and restoration of a required replica. It
uses a wire fixture for legacy servers, malformed responses, and zero-free/overflow cases.

### Scratch APFS space benchmark

Build the core once from the baseline into a separate directory, then build the current
core and probe:

```sh
make build-core
make -f client/mount/mount.mk build/okdisk-mount-probe
python3 -B client/mount/bench_apfs_write.py /path/to/baseline/okdiskctl build/okdiskctl
```

The runner uses only private scratch directories on APFS (override the parent with
`--scratch-parent`). It sends 64 sequential 64 KiB NFSv3 WRITEs to the real server, checks
`FILE_SYNC` and both replicas, then merges overlapping APFS device ranges returned by
`F_LOG2PHYS_EXT`. This counts each shared data extent once, excludes filesystem metadata,
and does not rely on `st_blocks` or volume-wide free-space deltas. There is no kernel NFS
mount. On one Apple Silicon run, both versions retained 260 MiB logical (64 nonempty prefix
objects and one empty object per replica). Unique object data dropped from 260 MiB to
8 MiB (4 MiB per replica); the timed WRITEs took 3.844 s and 3.818 s respectively.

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

Native I/O must actually succeed in the desktop gate; a permission denial is
not a pass. To test attachment and eject without opening the mounted filesystem,
use the separate [packaged `--attach-only` gate](../../macos-acceptance/README.md#optional-native-mount).

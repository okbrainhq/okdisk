# OKDisk on-demand macOS mount

Build from the repository root with the macOS Command Line Tools. The executable
is C and uses only macOS-provided libraries: libcurl, Foundation/CoreFoundation
(JSON), libobjc, and the native `/sbin/mount_nfs`. No package install, daemon
registration, privileged source port, or privilege elevation is performed.

```sh
make -f client/mount/mount.mk
point=$(mktemp -d)
build/okdisk-mount --host 192.0.2.10 --port 8080 \
  --dir 0123456789abcdef0123456789abcdef --path 'remote folder' \
  --mountpoint "$point"
```

Use the actual numeric IPv4 or IPv6 service address and directory ID. Pass
`--path ''` for the remote root. The local mountpoint must already exist, be
empty, and be owned by the caller with mode `0700`; use a private parent too if
other users should not see its name. The foreground process writes **exactly
one `READY` line** to stdout once the native read-only mount is confirmed in the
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
  nosuid, and noexec; mutating NFS operations also return read-only errors.
- The bridge performs only request-driven HTTP. The MOUNT request verifies the
  selected directory once with `browse`. Lookup, metadata, and listing use only
  the needed single-directory `GET /v1/dirs/<id>/browse?path=…`; READ rechecks
  file metadata via its parent and requests the relevant interval from `GET
  /v1/dirs/<id>/files/<path>`. No bridge prefetch, recursive traversal, locally
  staged files, or content cache. Per-request listings and read buffers are
  discarded; the only cross-request file state is path/type identity for live
  NFS handles. Timestamps absent from the HTTP API are reported as zero.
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

### Current upstream limitation

The checked-in OKDisk HTTP service ignores `Range` and returns a verified full
`200` response. For interval reads, this bridge requires `206` and a matching
`Content-Range`. It accepts `200` only when one READ covers the entire file from
offset zero and `Content-Length` matches the metadata. If the service ignores a
partial request, the bridge rejects the response at the headers and returns an
I/O error; it does not download/discard the rest or stage it. Empty files require
no file GET. General random reads and large-file reads therefore require Range
support upstream. The existing server can itself stage the entire object before
sending headers; this bridge does not change that behavior.

## Tests

```sh
make -f client/mount/mount.mk test        # CLI and protocol; Python 3 standard library
make -f client/mount/mount.mk test-mount  # opt-in native mount, ls, cat, SIGTERM cleanup
```

The native test starts a loopback fixture and uses a uniquely named private
temporary mountpoint. It checks the actual mount, the `READY` contract, `ls`, a
small legacy `200` read, a multi-block `206` read, write rejection, and detach
on SIGTERM. Run it from a macOS session already allowed to access network
volumes, without `sudo`. On the development host, Seatbelt prevented the
native smoke test; with a scoped non-elevated test outside Seatbelt the kernel
attached the NFS volume, but the SSH session hit macOS network-volume privacy
restrictions (`Operation not permitted` on `ls`/opening the root and on explicit
unmount). No mount remained after the kernel timed out. Full native `ls`/`cat`
and signal cleanup have not been verified in an allowed session.

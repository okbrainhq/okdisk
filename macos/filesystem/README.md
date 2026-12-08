# Writable OKDisk FSKit adapter

## Client integration contract

Use the existing v1 private session record (`session.h`) and the existing host
signing flow. The extension short name is `okdisk`, its bundle identifier is
unchanged, and the record is still presented as a security-scoped local file URL.
The record itself remains read-only to the extension; only the remote filesystem
is writable. No new entitlement or provisioning flow is needed.

Request `rw,nosuid,nodev,noexec` with `/sbin/mount -F -t okdisk`, passing the
absolute session and mountpoint paths as separate argv entries. Do not pass `-r`
for a writable mount. The adapter no longer requests `FSMountOptionsReadOnly` by
default. `OKDiskFSKitPrototype` has been removed; the unsigned-for-distribution
compile-only artifact **still** has `OKDiskFSKitCompileOnly=true`. Keep the existing
host checks for the exact mounted source/type, flags, and live I/O. Continue to
use non-forced eject, retain the session on failure, and don't treat module
registration, the compile-only bundle, or these callback tests as mount readiness.

## Callback behavior and limits

- Regular files and directories support create, offset I/O, delete, and atomic
  server rename/replace. Mount-local IDs follow renames performed through this
  adapter, including cached descendants. Removing and recreating a name doesn't
  reuse its ID. IDs are not persistent or guaranteed across out-of-band edits.
- The C engine commits writes to the configured replicas before acknowledging
  bytes. FSKit synchronize checks every open writer and the volume's engine
  barrier; close checks the writer and releases the modes no longer in use.
  Deactivate and unload report failures and refuse to drain/destroy an uncertain
  volume. The SDK's void unmount callback can only log failures; the subsequent
  error-bearing callbacks check them again. Forced termination is not a clean
  eject. An ambiguous commit remains an error for the life of that engine; it
  is not cleared by closing the last handle. Server status/repair must be checked
  before retrying the operation in a new session.
- Truncate, ordinary permissions, and atime/mtime use the server's guarded
  operations. A compound attribute request is not transactional; an earlier
  field can commit before a later one fails. An initial attribute failure can
  leave the created item in place. UID/GID are synthetic; ownership changes,
  special mode bits, links, special files, ACLs and native xattrs/resource forks
  are unsupported. Finder metadata and application save workflows still need
  mounted validation.
- The engine bounds paths, handles and guarded file sizes. There is no offline
  spool. Open files removed or replaced in the namespace can become stale;
  POSIX open-unlink semantics are not implemented. Out-of-band changes and
  races with other clients are not fully coherent; not all server namespace
  mutations have revision preconditions.

Run `macos/filesystem/test.sh` for compile-only bundle and private session checks,
C engine regression tests, and in-process Objective-C FSKit volume callbacks
against a loopback service with two disposable replicas. This does not deliver a
sandboxed FSKit resource via the OS, activate an extension, or mount/eject a
kernel volume. A signed, enabled live mount test remains required.

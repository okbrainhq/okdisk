# macFUSE FSKit adapter (macOS)

The adapter is a high-level macFUSE **libfuse3** filesystem. It passes `backend=fskit` explicitly, never selects another backend, and does not link/ship the runtime. This target uses the generic FSKit module on macOS **26 or later**. The separately installed official macFUSE **5.5.0** release is required. macFUSE supports some older platforms and other modes; those are not OKDisk compatibility promises. See upstream [FSKit documentation](https://github.com/macfuse/macfuse/wiki/FUSE-Backends) and the [5.5.0 release notes](https://macfuse.github.io/2026/10/17/macfuse-5.5.0.html).

## Build and test

Build the foreground helper through `client/fuse/fuse.mk` from the combined tree. Compile `driver.c` alongside the engine and helper with Apple Clang (`-D_DARWIN_C_SOURCE -std=c11`); link `-framework CoreFoundation`. There is no `-lfuse3`, FUSE package manager dependency, download or installation in the build. `test_driver.c` is a separate executable, not a helper input:

```sh
work=$(mktemp -d)
xcrun clang -D_DARWIN_C_SOURCE -std=c11 -Wall -Wextra -Wpedantic -Werror \
  client/fuse/driver/test_driver.c -framework CoreFoundation -o "$work/test-driver"
"$work/test-driver"
rm -r "$work"
```

The test needs the engine **header**, not its implementation. On the separate driver branch, export the exact header from the engine ref to `$work/engine/engine.h`, create `$work/driver`, and add `-I "$work/driver"` to that command. To check both target architectures add `-arch arm64 -arch x86_64` and inspect with `lipo -archs`; execution uses the current machine's slice. An optional harness argument accepts a hash-matched official library from an **already unpacked** release; the harness tests binding and real versioned session construction/destruction without calling mount. For this isolated test only, give dyld the directory containing the unpacked, complete `MFMount.framework` via `DYLD_FRAMEWORK_PATH`. Ordinary tests require no unpacked runtime at all.

## Launcher contract: readiness and eject

- `okfuse_driver_probe()` is a read-only prerequisite check, **not** proof that an extension can mount on this Mac. In addition to checking the package, the driver refuses to enter the upstream mount path without the already blessed, matching daemon and PlugInKit registration. `quiet` suppresses upstream recovery dialogs. Upstream MFMount itself still invokes its installed application's idempotent helper check, even with `quiet`; OKDisk does not invoke an installer, bless a daemon or register an extension. An incomplete or mismatched installation is an error, not an invitation to repair or install it from the helper.
- `volname=` carries the launcher's deterministic name. The default generic module reports `f_fstypename=macfuse`, `f_flags_ext & MNT_EXT_FSKIT`, and a session-generated `macfuse://<UUID>` source. Validate the exact designated path and UID, capture the **actual** source and fsid after the one-shot init callback, and verify them in the OS table before advertising readiness. This is the expected format from the generic FSKit implementation, not an observation of a mount on this host. Do **not** add `local`: macFUSE uses a different, device-backed source for that option, which breaks this identity contract.
- The launcher owns signals and drains the engine before issuing a normal, non-force unmount while callbacks still run. The driver does **not** bind `fuse_unmount` or use `fuse_main()` cleanup: in the pin, that function can force-unmount an already exited session. The explicit `fuse_new` → `fuse_mount` → foreground `fuse_loop_mt` → `fuse_destroy` sequence does not request unmount. Do not signal libfuse to exit for an ordinary eject; if the request is denied or busy, keep dispatch alive. Verify the OS record is gone before declaring eject successful.

## Filesystem semantics and limits

- Engine-backed callbacks cover metadata, directory snapshots and continuation cookies, handle-based reads/writes, flush/fsync/release, create, truncate, mkdir/rmdir, unlink, atomic replacement rename, chmod, utimens, and capacity. Flags for exchange/exclusive rename are rejected rather than simulated by a race-prone pre-check. File attribute forwarding covers mode, access time and modification time; xattrs, resource forks, symlinks, owner changes, and special file types are not implemented here.
- The adapter forwards `flush` and `fsync` when delivered. The 5.5.0 FSKit release notes say that FSKit does **not** expose per-file `fsync(2)`, and macOS 27 cannot return close-time flush errors through `close(2)`. The helper's explicit drain is necessary; neither an application `fsync(2)` return nor Finder close is proof that a server commit succeeded. Report a failed release or drain separately. Upstream also documents performance/notification limitations and a short-read workaround that can return `EIO` for a file changed remotely.
- Verified on arm64 macOS 27.2.1 with the standalone dispatch harness and authentic unpacked ABI setup/teardown. **Live mount, Finder behavior, and native unmount are unverified:** macFUSE was not installed on that host. No driver or host settings were changed.

See [vendor provenance and notices](vendor/macfuse-5.5.0/PROVENANCE.md) for the exact header and runtime pin.

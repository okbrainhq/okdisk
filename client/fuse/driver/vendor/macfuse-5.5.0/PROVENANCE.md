# macFUSE 5.5.0 / Library-3 headers

- Official release: [`macfuse-5.5.0`](https://github.com/macfuse/macfuse/releases/tag/macfuse-5.5.0), source commit [`60ce6003f470896a0dfb6bf6649360d8484d2a65`](https://github.com/macfuse/macfuse/tree/60ce6003f470896a0dfb6bf6649360d8484d2a65).
- The release's `Library-3` submodule is [`macfuse/library@85f89460c4962ae94a84e25037326b22efb7f0e0`](https://github.com/macfuse/library/tree/85f89460c4962ae94a84e25037326b22efb7f0e0), **libfuse 3.18.3**. The five `fuse*.h` files are unmodified copies from its `include` directory, and were compared byte-for-byte with the official release package. `libfuse_config.h` reproduces the public Darwin configuration from the same release (version values, no ELF libc symbol versioning); only the generated comment and the empty macro's trailing whitespace differ.
- Upstream `AUTHORS`, `LICENSE`, `LGPL2.txt`, and `GPL2.txt` are from that library commit. The headers use the LGPL; see `LICENSE` for upstream's exact scope and `LGPL2.txt` for the terms. `LICENSE.macFUSE.txt` preserves the umbrella distribution notice. No macFUSE executable, framework, extension, daemon or library is redistributed by this adapter.
- The adapter selects `FUSE_USE_VERSION=318` with vanilla (not `$DARWIN`-extended) operation signatures and passes the SDK's full `libfuse_version` to the versioned Darwin `_fuse_new_31` export selected by `fuse_new()`. Darwin's non-ELF `fuse_loop_mt` maps to `fuse_loop_mt_312`. The Darwin-only export `fuse_fs_getattr$DARWIN` is checked but the adapter does not call it.

## Binary pin (not vendored)

The official disk image was inspected read-only; nothing was mounted or installed. Its SHA-256 matches the published [release checksum](https://macfuse.github.io/2026/10/17/macfuse-5.5.0.html): `92c21ef2db4199bcf5bddc8e6efb57b23ecb9715f74ab38cba2c77ab226d3830`. The `io.macfuse.installer.components.core` package contains:

| File | SHA-256 |
| --- | --- |
| `usr/local/lib/libfuse3.4.dylib` (universal x86_64, arm64e, arm64, install name compatibility 4.0.0) | `44bcecb9bfb4a4c6eeea3eceb873177d65b5071f0263eee4e208dad21b0de39f` |
| `Library/Filesystems/macfuse.fs/Contents/Frameworks/MFMount.framework/Versions/A/MFMount` | `9ef6daccc11d3dff7a60f8689586ef01e57106f34395b5df58ff10e88ec7f735` |
| `io.macfuse.app.launchservice.daemon` embedded in the app's installer XPC service (the separately blessed helper lives in `/Library/PrivilegedHelperTools`) | `d0c2a453bde4d7c883e963537cfa29df8bfe2efd040eacb85e0219ae49d93ea3` |

The adapter checks those exact contents and system paths, then asks dyld to select the process's native/translated Mach-O slice and verifies the version responses and required exports come from the selected image. Rebuilt or separately re-signed binaries are not accepted by this pin. To adopt a new release, update the matching headers, package metadata, pin hashes and license notices together, rerun the harness, and confirm a scratch mount/eject against that separately installed release.

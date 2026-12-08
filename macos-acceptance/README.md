# Packaged macOS acceptance

Build and run from the repository root as a regular macOS user:

```sh
make build
python3 -B macos-acceptance/run.py
```

This is the packaged backend gate, not an AppKit or browser UI test. It checks code signatures, bundle IDs, distinct Server and Client Mach-O executables, role-specific icons and exact helper sets. It directly runs the bundled `okdiskd` with the bundled `okdiskctl`, using the runner's Python 3 interpreter, and runs the C client from `Contents/Helpers` inside a verified, intact Client bundle. It never launches either app or substitutes unpackaged binaries. The runner uses the Python standard library, the system `codesign` and `lsof`, and the developer tools' `dwarfdump` and `clang`. For other bundles, pass `--server-app '/path/OKDisk Server.app' --client-app '/path/OKDisk Client.app'`. For an explicitly customized build, also pass `--client-bundle-id <OKDISK_CLIENT_BUNDLE_ID>`; the expected extension ID is that value plus `.filesystem`.

The test enables the real user API on an owned loopback listener and configures the C client via `/ui/config`. It checks that a tokenless write is rejected, then uses the local same-origin `/v1` routes with the UI token to create a two-replica dir and folder, upload a binary file, overwrite it and delete the file, folder and dir. It independently checks the server's live tree, exact bytes, SHA-256, generations and admin bin, and reads back commit records and file objects from both scratch stores. It also checks a degraded-but-current read with one store offline, a clear upstream error instead of cached content with the daemon stopped, and recovery after restarting both backends without reconfiguration. The stores can share a physical disk; this is not a failing-drive or durability test.

## Required gate for a macOS mount release

Use an already-authorized macOS desktop Terminal as a regular user. Supply a **dedicated test Client bundle** whose exact embedded extension is already provisioned, signed and enabled. Use a separately built test installation, not your everyday Client. See [the FSKit signing and approval prerequisites](../macos/FSKIT.md).

```sh
python3 -B macos-acceptance/run.py --mount-release-gate \
  --client-app '/path/to/dedicated/OKDisk Client.app' \
  --client-bundle-id 'com.example.okdisk.client'
```

Use `--server-app` if the packaged Server isn't at its default build path. Omit `--client-bundle-id` for `org.okdisk.v2.client`. The ordinary `make build` uses ad hoc signing by default and is not a mount release check. Missing or invalid signing/provisioning, a prototype or compile-only extension, missing activation, any missing native evidence, and failed teardown are all **nonzero release failures**. The harness never opens/registers an app, installs software, re-signs a bundle, or changes any system settings. It uses the exact enabled bundle path in native modes: relocating an enabled bundle does not carry that macOS approval with it.

Both attaches must match the exact scratch selection and private mountpoint in the Darwin mount table and the expected writable, browsable OKDisk name in the OS volume catalog. The native file worker rechecks the filesystem of its open root descriptor before performing I/O. The gate writes, syncs, edits, renames and reads through that filesystem, and independently checks exact server bytes, the final move commit, and objects in both stores. It confirms a normal eject and private slot removal, restarts the scratch server with the same state and stores, reattaches the same selection with a fresh session resource, reads the persisted bytes through that mount and confirms the final eject. This is a cold mount session and server restart, not a reboot or global cache purge. Mock, HTTP-only or ordinary-directory results cannot substitute for these checks.

## Optional native mount diagnostics

The default no-mount run checks the signed bundle layout/extension and an empty owned controller namespace; it does not probe activation or ask for a mount. An ad hoc first-party build is sufficient for this mode. Native opt-ins run the packaged `okdisk-client --check-filesystem` from the intact bundle. It checks signing/provisioning and asks macOS whether the exact bundled extension is enabled. Optional native modes exit **77** if prerequisites are unavailable, and fail on bad bundle signatures, probe crashes, or attachment/I/O errors. None falls back to another mount mechanism.

Native modes send the same URL-encoded `POST /ui/mounts` form as **Browse → Mount** (`dir`, `path`, `name`), with the UI token and **no local path**. They refresh via `GET /ui/mounts` and eject via `POST /ui/unmount`. The kernel check requires one record at the exact fresh selection slot: `okdisk` type, FSKit marker, current user as owner, `nosuid,nodev,noexec`, writable and browsable. It pins the source and both `fsid` words and checks the source is a new, private `.okdisk-session` file in that slot with the exact scratch endpoint, directory, path and volume name. The Apple-backed nested `.appex` signature and enabled extension check establish the backing module; a directory or an API status alone cannot qualify. Unit tests are not mount evidence.

**Attachment lifecycle only** (after `make build`):

```sh
python3 -B macos-acceptance/run.py --attach-only
```

This checks a live upstream folder browse at attach, the Darwin mount identity, and a matching writable, browsable name in the macOS volume catalog. It ejects and remounts the same selection, preserving its name and requiring a new session ID. Both ejects must report `stopped`, detach the kernel volume, and remove its private slot. This does not establish native file access or Finder sidebar visibility.

**Full native file I/O gate** (use an already-permitted desktop session):

```sh
python3 -B macos-acceptance/run.py --live-mount
```

This adds native file operations to the default packaged gate. It creates a nested folder, copies a multiblock binary, seeks and edits at a non-aligned offset, verifies `fsync` before the writing handle closes, truncates the file, replaces it via a temporary file and `os.replace`, then renames, lists and reads it through normal filesystem calls. The server API and both scratch stores independently confirm the bytes. The runner ejects via `/ui/unmount`, remounts, reads the saved file and ejects again.

Use an already-permitted macOS desktop session. A file-access permission error fails the live gate even if attachment succeeded. Neither mode opens Finder.

## Mounted-volume copyfile regression gate (`--finder-copy`)

From an already-authorized macOS Terminal, as a regular user:

```sh
make build && python3 -B macos-acceptance/run.py --finder-copy --copy-timing
```

This runs Apple's recursive `copyfile(3)` on the real mounted path; it does not launch Finder or touch the clipboard. Each of two independent rounds copies a nested tree in, copies it out to a fresh scratch directory, ejects, checks that a new mount session was created, and copies it out again to a different scratch directory. The data and metadata-preserving profiles include empty folders, a zero-byte file, small text, a multi-block binary, spaces, punctuation and emoji. The preserve profile requires exact file/directory modes (including read-only and executable files) and deterministic file/directory modification times. Each phase checks exact bytes against the fixture; the direct server API checks the tree, SHA-256, and bytes independently before and after remount, and both scratch replica objects are checked too. NFC/NFD lookup results are printed for diagnosis only: only the NFC spelling is seeded, and neither normalization nor case folding is assumed. This is not a test of ACLs, resource forks, or Finder's UI.

- To isolate data copying or repeat an intermittent failure, use `--copy-profile data` or `--copy-rounds 5`. A failed round stops the run; later rounds are not counted as passes.
- `NATIVE ATTACH` means attachment was not verified. `NATIVE READER after successful attach` means the kernel mount was verified but Terminal could not list its directory or read the server-seeded probe. For `EPERM` or `EACCES` here, report the exact operation/errno and attach diagnostic; use an already-authorized desktop Terminal, not `sudo`, and don't change privacy settings for this gate. A reader failure is not evidence of a copyfile failure.
- For a copy failure, retain the round/profile, direction, first copyfile error (operation, paths, and errno when reported), and the owned service/client log tails. On a successful system call with incorrect data or metadata, the verifier reports the path and the expected/actual values instead of inventing an errno. Use `--keep-scratch` if you need the generated fixtures and logs. `--copy-timing` reports per-copy wall time, not the verification time.
- If native access is unavailable, run `python3 -B macos-acceptance/run.py --finder-copy-scratch --copy-timing` after building. This compiles and runs the same copyfile worker on ordinary scratch paths and exercises the real loopback server verifier. It does not request a mount and is **not** a native pass.

### Manually reproduce in Finder (optional)

```sh
python3 -B macos-acceptance/run.py --finder-copy --finder-manual --copy-profile preserve --copy-rounds 1 --keep-scratch
```

At each prompt, use Finder’s **Go → Go to Folder** (`⇧⌘G`) to open the printed source folder's parent, select the generated folder, and copy it with `⌘C`. Go to the printed destination parent and paste with `⌘V`. Wait for Finder to finish, close the scratch Finder windows so eject can succeed, then return to Terminal and press Return to verify. Repeat for the first and post-remount copy-outs. If Finder errors, note its exact message and the named origin/destination; press Return to capture what actually reached the destination (or `Ctrl-C` to abort and cleanly eject). Use only the paths printed for that round. The runner does not drive Finder or the clipboard; the manual verifier ignores incidental `.DS_Store` files only.

## Browser HTTP vs OKDisk FSKit benchmark

See [BENCHMARK.md](BENCHMARK.md) for the paired benchmark, HTTP-only mode, cache controls, and response-byte accounting.

## Isolation and cleanup

- Store data, service state, home, temp files and logs are isolated in a unique private `okdisk-acceptance-*` scratch directory. Existing state cannot be supplied. No-mount modes use a verified whole-bundle scratch copy. Native modes run from the dedicated input bundle as-is. The runner atomically reserves the controller’s path-keyed `okdisk-native-fskit-v1-` namespace under `DARWIN_USER_TEMP_DIR`, refuses an existing namespace and verifies the scratch controller owns its lock before using it. Ports are OS-assigned IPv4 loopback ports, excluding OKDisk defaults. The runner checks listener PID and bind address before sending HTTP and reserves the stopped daemon's ports during the outage check.
- A failed run prints the last stage, HTTP/OS errors or mount record diagnostics, and owned process log tails. Use `--keep-scratch` to keep the files and logs.
- Teardown requests eject through the owned client and stops only children the runner started. It does not force-unmount a volume or recursively remove scratch while an owned mount is still attached or teardown is unconfirmed. If scratch is retained for this reason, use the reported paths to confirm the test volume has detached before deleting anything. An uncatchable kill of the runner is not a supported cleanup path.

# Packaged macOS acceptance

Build and run from the repository root as a regular macOS user:

```sh
make build
python3 -B macos-acceptance/run.py
```

This is the packaged backend gate, not an AppKit or browser UI test. It checks code signatures, bundle IDs, distinct Server and Client Mach-O executables, role-specific icons and exact helper sets. It directly runs the bundled `okdiskd` with the bundled `okdiskctl`, using the runner's Python 3 interpreter, and runs byte-identical copies of the packaged C client and mount helper from a scratch installation. It never launches either app or substitutes unpackaged binaries. The runner uses the Python standard library, the system `codesign` and `lsof`, and the developer tools' `dwarfdump` and `clang`. For relocated bundles, pass `--server-app '/path/OKDisk Server.app' --client-app '/path/OKDisk Client.app'`.

The test enables the real user API on an owned loopback listener and configures the C client via `/ui/config`. It checks that a tokenless write is rejected, then uses the local same-origin `/v1` routes with the UI token to create a two-replica dir and folder, upload a binary file, overwrite it and delete the file, folder and dir. It independently checks the server's live tree, exact bytes, SHA-256, generations and admin bin, and reads back commit records and file objects from both scratch stores. It also checks a degraded-but-current read with one store offline, a clear upstream error instead of cached content with the daemon stopped, and recovery after restarting both backends without reconfiguration. The stores can share a physical disk; this is not a failing-drive or durability test.

## Required gate for a macOS mount release

From an already-authorized macOS desktop Terminal, as a regular user:

```sh
make build && python3 -B macos-acceptance/run.py --mount-release-gate
```

`make build` remains the normal development build. It does not run this gate or imply that the mount feature is release-ready. The gate requires the packaged mount runtime to be installed and enabled already. It never downloads or installs macFUSE or changes system settings. A missing runtime, any skipped native check, or any attachment, file I/O, remount, eject, or cleanup failure is a **nonzero release failure**, not an optional `SKIP`.

The gate uses the packaged client to mount a remote folder on a scratch server. Both attaches must match the exact OKDisk selection and private mountpoint in the Darwin mount table and the expected writable, browsable OKDisk name in the OS volume catalog. It writes, syncs, edits, renames, and reads through the attached filesystem and independently verifies exact bytes on the server and both stores. It then requires a confirmed detach and private slot removal, attaches the same selection in a new session, reads the persisted bytes through that mount, and confirms the final eject. “Cold remount” means detach and reattach in a new mount session, not purging system caches or rebooting. No HTTP-only, callback, fixture, or ordinary-path result can substitute for native I/O.

The command is named for the release requirement, not the driver. Its identity check currently recognizes the shipped macFUSE FSKit backend only; a replacement backend must supply equally specific OKDisk identity and scratch ownership evidence. A generic disk or directory at the claimed path cannot qualify. A pass is evidence for the tested bundles and desktop, not certification of Finder UI behavior or other hosts.

## Optional native mount diagnostics

The default run checks that the packaged controller initializes its own empty `okdisk-fskit-` namespace and returns an empty mount list. It does not probe the runtime or request a mount. Native opt-ins require an **already-installed, enabled macFUSE FSKit runtime** (see the [driver requirements](../client/fuse/driver/README.md)). Before starting scratch services, the harness runs the packaged `okdisk-mount --check-runtime`. If the helper reports unavailable prerequisites, the runner exits **77** with `SKIP`; a probe crash, failed attach, or failed native I/O is an error. The harness never installs a driver, changes privacy settings, or tries another mount mechanism.

Native modes send the same URL-encoded `POST /ui/mounts` form as **Browse → Mount** (`dir`, `path`, `name`), with the UI token and **no local path**. They refresh via `GET /ui/mounts` and eject via `POST /ui/unmount`. Darwin's mount table and Foundation's volume catalog are read-only observers. The harness checks the controller's exact namespace, selection slot and volume name against the configured endpoint and remote path. It requires one Darwin record at that path: exact `macfuse` type, FSKit marker, current user as owner, `nosuid,nodev`, and no read-only, async, hidden, or automounted flags. The observer captures the `macfuse://<UUID>` source and both `fsid` words after the controller reports `mounted` and rechecks them on subsequent native confirmations. A directory, source label or API status alone does not qualify. Driver-free tests exercise simulated `statfs` records separately; they never count as native results.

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

## Browser HTTP vs macFUSE FSKit benchmark

See [BENCHMARK.md](BENCHMARK.md) for the paired benchmark, HTTP-only mode, cache controls, and response-byte accounting.

## Isolation and cleanup

- Store data, service state, home, temp files and logs are isolated in a unique private `okdisk-acceptance-*` scratch directory. Existing state cannot be supplied. The copied client helpers also get a fresh per-install volume namespace under `DARWIN_USER_TEMP_DIR`, so the test cannot recover another installation's mounts. Ports are OS-assigned IPv4 loopback ports, excluding OKDisk defaults. The runner checks listener PID and bind address before sending HTTP and reserves the stopped daemon's ports during the outage check.
- A failed run prints the last stage, HTTP/OS errors or mount record diagnostics, and owned process log tails. Use `--keep-scratch` to keep the files and logs.
- Teardown requests eject through the owned client and stops only children the runner started. It does not force-unmount a volume or recursively remove scratch while an owned mount is still attached or teardown is unconfirmed. If scratch is retained for this reason, use the reported path to confirm the test volume has detached before deleting it. An uncatchable kill of the runner is not a supported cleanup path.

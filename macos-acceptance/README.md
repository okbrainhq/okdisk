# Packaged macOS acceptance

After the writable proxy, shared file UI, storage mutation API, and native mount changes are merged into `v2`, build and run from the repository root as a regular macOS user:

```sh
make build
python3 -B macos-acceptance/run.py
```

This is the packaged backend gate, not an AppKit or browser UI test. It checks code signatures, bundle IDs, distinct Server and Client Mach-O executables, role-specific icons and exact helper sets. It directly runs the bundled `okdiskd` with the bundled `okdiskctl`, using the runner's Python 3 interpreter, and runs byte-identical copies of the packaged C client and mount helper from a scratch installation. It never launches either app or substitutes unpackaged binaries. The runner uses the Python standard library, the system `codesign` and `lsof`, and the developer tools' `dwarfdump`. For relocated bundles, pass `--server-app '/path/OKDisk Server.app' --client-app '/path/OKDisk Client.app'`.

The test enables the real user API on an owned loopback listener and configures the C client via `/ui/config`. It checks that a tokenless write is rejected, then uses the local same-origin `/v1` routes with the UI token to create a two-replica dir and folder, upload a binary file, overwrite it and delete the file, folder and dir. It independently checks the server's live tree, exact bytes, SHA-256, generations and admin bin, and reads back commit records and file objects from both scratch stores. It also checks a degraded-but-current read with one store offline, a clear upstream error instead of cached content with the daemon stopped, and recovery after restarting both backends without reconfiguration. The stores can share a physical disk; this is not a failing-drive or durability test.

## Optional native mount

```sh
python3 -B macos-acceptance/run.py --live-mount
```

The default run does not mount anything. The opt-in sends the same URL-encoded `POST /ui/mounts` form as Browse (`dir`, `path`, `name`), with the UI token and no local path. It polls `GET /ui/mounts`, checks the client-managed mountpoint in the native macOS mount table, and requires a loopback NFS entry that is neither read-only nor hidden from browsing. It creates a nested folder, copies a multiblock binary, seeks and edits at a non-aligned offset, truncates it, replaces it via a temporary file and `os.replace`, then renames, lists and reads it through normal filesystem calls. The direct server API and both scratch stores confirm the resulting bytes independently. The runner ejects via `/ui/unmount`, checks that the mount detached in macOS, then remounts, reads the saved file and ejects again.

The live gate needs a macOS session where the native mount and **Network Volumes** access already work. An SSH or restricted session may attach the volume but fail filesystem access. A permission error or unsupported configuration **fails** `--live-mount`; it is not a successful mount or an automatic skip. The runner does not open Finder or certify Finder sidebar visibility (which can depend on Finder settings), and does not certify compatibility with every editor or concurrent writer. Run the non-mount gate separately if the live gate is blocked on the test host. Neither mode uses `sudo`, installs software, or changes privacy or system settings. The integrated commands above are for the merged build; this document is not a record of a passing run.

## Isolation and cleanup

- Store data, service state, home, temp files and logs are isolated in a unique private `okdisk-acceptance-*` scratch directory. Existing state cannot be supplied. The copied client helpers also get a fresh per-install volume namespace under `DARWIN_USER_TEMP_DIR`, so the test cannot recover another installation's mounts. Ports are OS-assigned IPv4 loopback ports, excluding OKDisk defaults. The runner checks listener PID and bind address before sending HTTP and reserves the stopped daemon's ports during the outage check.
- A failed run prints the last stage, HTTP/OS errors or mount record diagnostics, and owned process log tails. Use `--keep-scratch` to keep the files and logs.
- Teardown requests eject through the owned client and stops only children the runner started. It does not force-unmount a volume or recursively remove scratch while an owned mount is still attached or teardown is unconfirmed. If scratch is retained for this reason, use the reported path to confirm the test volume has detached before deleting it. An uncatchable kill of the runner is not a supported cleanup path.

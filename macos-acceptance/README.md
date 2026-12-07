# Packaged macOS acceptance

On the merged `v2` checkout, build the real bundles and run this from the repository root as a regular macOS user:

```sh
make build
python3 -B macos-acceptance/run.py
```

The runner uses Python 3's standard library, macOS's `codesign` and `lsof`, and the developer tools' `dwarfdump`. It verifies signatures, the existing bundle IDs, distinct `OKDiskServer` and `OKDiskClient` Mach-O executables, no runtime role selector, and the exact helper sets for each bundle. It directly starts the bundled `okdiskd` (using the runner's Python interpreter), its packaged C `okdiskctl`, and the packaged C `okdisk-client`. It does not launch either macOS app, test AppKit menu controls, or fall back to unbundled binaries. To use relocated bundles, pass `--server-app '/path/OKDisk Server.app' --client-app '/path/OKDisk Client.app'`.

The test starts with two empty scratch store directories. It registers them via the admin API, enables the server user API on loopback, and writes a two-replica directory, folder, and binary file through the real HTTP API. It uses the client's `/ui/config` form and token, then reads `/v1/dirs`, browses both levels, and checks exact downloaded bytes, SHA-256, and generation. It overwrites the file and checks freshness through the same client. It moves one store aside and checks online status and the client's degraded-but-current read, then restores it and checks the normal read. Finally, it stops the upstream and expects an explicit upstream-unavailable or upstream-timeout error instead of cached data, restarts the daemon and client on their scratch state, and checks recovery without reconfiguration.

## Isolation and cleanup

- All store data, state, home, temp files, and logs for the owned processes live under a unique private `okdisk-acceptance-*` directory. No existing state can be supplied. The two stores may share a filesystem: this tests logical replica availability, not physical drive failure.
- All three ports are OS-assigned IPv4 loopback ports, excluding OKDisk defaults. The runner holds allocation sockets until handoff, checks listener PID and bind address before sending HTTP, and holds non-listening reservations during the deliberate outage. If another process wins a bind race, the run fails rather than contacting it. There is no process-name-based cleanup.
- The runner stops only the processes it starts and removes scratch state after shutdown. Failures print the current stage and process log tails. Pass `--keep-scratch` to retain state and logs. If it cannot verify a requested mount detached, it retains scratch rather than traversing that mount. An uncatchable kill of the runner is not a supported cleanup path.

## Optional native mount

```sh
python3 -B macos-acceptance/run.py --live-mount
python3 -B macos-acceptance/run.py --live-mount=expect-denied
```

The default run does not mount anything. `--live-mount` starts the real mount helper directly from the Client bundle against the test's owned user listener. It requires `READY`, an actual read-only mount in the native table, the fixture in the directory listing, an exact file read, and clean detach on `SIGTERM`. The fixture is deliberately a tiny whole-file read; the test does not require or certify multi-block HTTP Range support.

Use `expect-denied` only when expecting the OS to refuse mount or access: the helper must exit nonzero with a native permission/unsupported diagnostic, without emitting readiness, and no mount or local files may remain. This is a different outcome, not a successful live mount. An SSH session may have macOS network-volume privacy restrictions even if the kernel attaches the volume. Neither mode uses `sudo`, installs software, requests a sandbox bypass, or changes privacy settings. If cleanup needs a fallback unmount at the exact scratch path, the run still reports failure.

# Native macOS build and scratch verification

The v2 C core and the existing Python stdlib daemon in `linux/` also run on macOS. Build from the repository root using the Apple command-line developer tools (C compiler, `make`, and the SDK's SQLite) and run `linux/service/okdiskd.py` with Python 3. No service installation, extra Python dependency, or `sudo` is needed. Linux retains its existing compiler flags, ID generation, and `prlimit` download launcher.

## Reproduce without touching existing stores

From the repository root:

```sh
set -eu
scratch=$(mktemp -d "${TMPDIR:-/tmp}/okdisk-macos.XXXXXX")
trap 'rm -rf "$scratch"' EXIT
mkdir "$scratch/tmp"
export TMPDIR="$scratch/tmp"
make -f linux/core.mk BUILD="$scratch/build" core-test
export OKDISK_CLI="$scratch/build/okdiskctl"
python3 -IB linux/tests/service_test.py
python3 -IB linux/tests/daemon_lifetime_test.py -v InProcessLifetimeTest UploadCutAtomicityTest
# Optional: repeat the C core gates with AddressSanitizer and UndefinedBehaviorSanitizer.
make -f linux/core.mk BUILD="$scratch/build" core-asan
```

`service_test.py` runs both fake-CLI checks and real-core HTTP tests when `OKDISK_CLI` is set. Its subprocess restart test kills only the scratch daemon, mid-upload, then checks that the temp staging is purged, the partial file was not committed, the listener is restored, and an earlier committed upload still downloads byte-for-byte. The download tests also exercise a kernel-enforced cap, fail-closed setup, and staging cleanup. The core tests cover offline and damaged replicas, repair, commit crashpoints before/after the decision, rebuild/promote, and folders/bin recovery.

Build both server helpers with `make build-server BUILD=/absolute/path/to/build` before running the
daemon. The native helper is found beside `okdiskctl`. To run against your own **scratch** fixture,
start it in the foreground with explicit isolated paths: `python3 -IB linux/service/okdiskd.py --cli /absolute/path/to/okdiskctl --state /absolute/path/to/scratch/state --service-dir /absolute/path/to/scratch/service --admin-port 8770`. The admin listener is loopback-only; leave the optional user listener disabled or configure it on loopback for scratch testing.

## Evidence and limits

- Verified on arm64 macOS with case-insensitive APFS, Apple Clang, system SQLite and Python 3.9.6: 72 C unit checks, 38 CLI tests, 21 tree tests, 75 service tests and two portable lifetime checks passed. The core suites also passed under ASan/UBSan.
- The same-volume scratch store directories exercise logical replica failures, not physical drive removal or independent disk failures. Process exits and SIGKILL are not power-loss tests. The port keeps the existing file/directory `fsync` calls and SQLite settings; APFS/device flush guarantees are not established by these tests.
- Linux execution, Linux `LD_PRELOAD` fault/crash and SQLite hot-journal suites, `/proc`-dependent lifetime cases, long soak tests, and other macOS architectures and filesystems were not covered by this run.

# Native DAV verification and benchmarks

## Recorded combined v2 read/write run (`704b976`)

Run from the repository root:

```sh
make native-dav
OKDISK_DAV_BACKEND=python python3 -I -B linux/testing/native_dav_write_bench.py --backend both --trials 11 --warmups 3 --entries 48 --media-mib 32
OKDISK_NATIVE_DAV_TEST_BINARY="$PWD/build/okdisk-dav" OKDISK_CLI="$PWD/build/okdiskctl" \
  python3 -I -B linux/tests/service_test.py -v NativeShareRealIntegrationTest
```

Measured on macOS 27.2.1 (Apple M4, arm64), Python 3.9.6. The benchmark launcher
inherits `OKDISK_DAV_BACKEND`, so the command explicitly pins it to `python` even
when the calling shell exports `native`. This selects the Python share in
`okdiskd`; the native leg invokes `build/okdisk-dav --writable` directly. A separate
untimed probe confirmed that the writable Python server answered `OPTIONS` and
logged `(read-write, python)` with `OKDISK_DAV_BINARY` pointing to a nonexistent
helper. The integration test separately selects and starts the real managed child.

Each backend gets a fresh, equivalent scratch state with two registered stores,
two replicas, 48 ordinary files plus an escaped file, a subfolder and a 32 MiB
indexed PCM WAV (52 hrefs including collection self). The range spans 4 KiB
across a 64 KiB block boundary, and each PUT uses a deterministic 1 MiB payload.
Only ephemeral IPv4 loopback HTTP listeners are used. The benchmark runs Python
then native, serially, with 3 excluded warmups and 11 measured samples per
workload per backend on primed, reused HTTP/1.1 connections. These are total
response-time medians, not first-byte timings or managed-native timings.

| Workload | Python p50 (ms) | Native p50 (ms) | Python / native |
| --- | ---: | ---: | ---: |
| PUT create | 43.436 | 26.790 | 1.62× |
| PUT replace | 42.828 | 26.808 | 1.60× |
| Temporary PUT + overwriting MOVE | 73.019 | 42.515 | 1.72× |
| Depth 1 PROPFIND | 20.978 | 2.577 | 8.14× |
| 4 KiB range GET | 67.026 | 4.791 | 13.99× |

The benchmark passed: it checked the HTTP write statuses and connection reuse,
validated listing hrefs and resource types, and checked range status, headers,
ETag and bytes. Outside the timed region it read back every write, including
warmups, via DAV and `okdiskctl` and checked the object bytes in both replicas.
It also checked that the temporary name returned `404` after each MOVE. The
`finder-save` workload is a synthetic two-request sequence, not a Finder test.

`NativeShareRealIntegrationTest` passed both tests (no skips) against the built
binary: managed startup and stop, browser/Host guards, PROPFIND, writable mode
toggles and denied read-only MKCOL, plus successful writable MKCOL. No Finder,
mounted filesystem, or Linux client/host run was part of this measurement. It
does not establish production parity, concurrent or remote performance,
cold-cache behavior, tail latency, or crash durability.

### Operating caveats

- Python stays the default; native is opt-in via `OKDISK_DAV_BACKEND=native`
  at `okdiskd` startup, and writes must still be enabled separately. Installing
  the helper does not select it. A failed or crashed native child leaves the
  share stopped; there is no Python fallback or automatic restart.
- Neither share backend provides TLS or authentication. Use loopback or a
  specific trusted LAN address only, never a public or untrusted network. Native
  refuses wildcard binds; its browser/Host guards are not authentication.
- Native staging has separate limits for uploads and downloads. It does not
  share Python's transfer slots, reservations, free-disk reserve check, or user
  API upload limit. Budget disk for both services and for overlapping native
  children during a rebind. Keep Python if you need its shared budget policy.
  See [the native backend API notes](../service/API.md#native-backend).

## Read-only smoke and benchmark (historical runs below)

Run from the repository root. The harness uses Python 3's standard library, the
vendored Python daemon dependencies, and the real `okdiskctl`. It makes a private
scratch state with two registered stores, two replicas of the media object, a
nested DAV collection, and a deterministic indexed PCM WAV. No existing OKDisk
state, user data, or external network is used. Both services bind to `127.0.0.1`
on ephemeral ports, use the same fixture within each run, and are shut down on
exit. Allow roughly 500 MiB of scratch space for the largest fixture and downloads.

### Run the read-only checks

```sh
make native-dav
make test-native-dav-transport
OKDISK_DAV_BACKEND=python python3 -B linux/tests/native_dav_e2e.py --backend both --cli build/okdiskctl --native build/okdisk-dav --entries 48 --media-mib 32
OKDISK_DAV_BACKEND=python python3 -B linux/testing/native_dav_bench.py --backend both --cli build/okdiskctl --native build/okdisk-dav --entries 48 --media-mib 32 --trials 9 --warmups 2
```

The transport target runs the vendored parser tests and native HTTP transport
checks. In the smoke run, the native leg also invokes
`linux/tests/native_dav_protocol_cases.py` against the same live scratch daemon
and escaped file. This protocol suite is native-only; it is not a parity gate
for the Python backend.

Before native DAV is available, build the existing CLI with
`make -f linux/core.mk core` and replace `--backend both` with `--backend python`.
Use `--backend native` to isolate a prototype failure. `--entries` counts the
ordinary files; 48 files yield 52 DAV responses (collection self, 48 ordinary
files, one escaped filename, one subfolder, one WAV). For a larger run, add
`--entries 128 --media-mib 64` in place of the default sizes.

The smoke test compares parsed DAV `207` multistatus hrefs and property values,
checks named property `200`/`404` groups, verifies full media by SHA-256 and slices
against the source, checks `HEAD`, ETag and date validators, suffix/open-ended
ranges, and `416` with `Content-Range`. Denied writes must leave both DAV contents
and the core listing unchanged. Keep-alive is checked on a pinned HTTP/1.1 socket
with reconnect forbidden, including the exchanges after `HEAD` and `304`. A
separate raw-socket check verifies neither sends a body. Native also checks RFC `propname` and depth limits; the current Python vendor stack
recognizes a nonstandard `<name/>` and allows depth infinity. The baseline can
return an unquoted SHA in the XML `getetag` property; HTTP ETags must be quoted
for both servers.

On macOS, append `--macos-mount` to try an unprivileged, non-interactive,
read-only `mount_webdav` mount at a scratch path. The probe checks a directory
listing and a seek/read digest, then unmounts. Missing tools and explicit
permission refusals are skips. A silent mount exit 22 is also reported as a skip
when the Python control cannot mount; if Python mounts but native returns 22, the
native probe fails. No `sudo` or Finder interaction is used.

## Benchmark interpretation

- Use **warm loopback**, serial requests, fresh HTTP/1.1 connections, alternating
  server order per trial, and the same request XML or range. The timer starts
  before sending (including TCP setup). First body byte is timed after reading
  one decoded byte, not merely after receiving headers. Total is through the
  complete body read. XML parsing and comparison to the expected bytes are outside
  the timing window. The script reports p50 and verifies every measured response.
- Two 4 KiB reads probe an unaligned interior offset crossing a 64 KiB block
  boundary and the file tail. XML body sizes are reported separately because
  the two implementations need not serialize the same live properties identically.
- Separate, untimed Python evidence uses a CLI observer to `stat` the actual
  published staging file before the DAV provider re-verifies it and emits the
  range. It also records the CLI's object-read counter. The timing runs use the
  unwrapped CLI. The fixture itself checks `get-range` and `blocks-v1` on an
  interior range; that is **not** native HTTP telemetry.
- The untimed native evidence probe runs with `--max-bytes 1048576`: `HEAD` and
  both checked ranges must succeed on the larger object, while a full `GET` must
  refuse it. This is a behavioral bound check, not a measurement of native
  staging-file sizes or actual disk I/O. `--no-evidence` runs timing only.

## Recorded Python-only baseline

Base `5bc62e2`, macOS 27.2.1 arm64, Python 3.9.6, 48 ordinary files, 32 MiB WAV,
9 measured samples and 2 warmups per workload, using the Python-only form of the
commands above. HTTP smoke passed. `mount_webdav` exited 22 without diagnostics;
no mounted read was validated. Native was not present in this checkout, so there
is no native timing or speedup claim.

| Workload | First body byte p50 | Total p50 | DAV responses | HTTP body bytes |
| --- | ---: | ---: | ---: | ---: |
| Depth 1 folder | 20.407 ms | 20.456 ms | 52 | 38,544 |
| 4 KiB interior | 133.001 ms | 133.046 ms | — | 4,096 |
| 4 KiB tail | 133.399 ms | 133.444 ms | — | 4,096 |

For each 4 KiB Python HTTP body, the observer saw **33,554,432 staged bytes** and
the core reported **33,554,432 object bytes read**. The separate direct core
fixture probe staged 4,096 bytes using `blocks-v1` (131,072 object bytes and 448
index bytes read). Those are core-reported logical byte counts, not physical I/O.

## Recorded merged-v2 paired run

Server/core source `7e7f328`, macOS 27.2.1 arm64, Python 3.9.6. Built with
`make native-dav BUILD=build/native-dav-results`; the commands above used the
corresponding binaries. The paired timing run shared one private temporary state
between optimized Python and native: 48 ordinary files plus the escaped file,
subfolder and indexed 32 MiB WAV, with two registered stores and two replicas.
Each workload used 9 measured requests and 2 warmups per backend, serial warm
loopback HTTP/1.1 with a fresh connection per request and alternating backend
order. The smoke run used a separate fixture of the same shape, shared by both
backends and the native protocol suite.

| Workload | Optimized Python first byte / total p50 (ms) | Native first byte / total p50 (ms) | Python total / native total | DAV responses | HTTP body bytes (Python / native) |
| --- | ---: | ---: | ---: | ---: | ---: |
| Depth 1 folder | 19.898 / 19.945 | 2.707 / 2.747 | 7.26× | 52 | 38,544 / 21,921 |
| 4 KiB interior, crossing a 64 KiB boundary | 65.983 / 66.032 | 5.365 / 5.403 | 12.22× | — | 4,096 / 4,096 |
| 4 KiB tail | 65.831 / 65.874 | 5.066 / 5.106 | 12.90× | — | 4,096 / 4,096 |

Compared with the historical `5bc62e2` Python-only run, current Python's total
p50 was 2.5% lower for listing and 50.4% / 50.6% lower for the interior / tail
ranges. The historical Python total divided by current native total was 7.45×,
24.62× and 26.13×, respectively. These are cross-run comparisons; the paired
ratios in the table compare native with the current optimized Python path.

Untimed evidence: optimized Python used `get-range` with `blocks-v1` for both
reads, staging 4,096 bytes each instead of the historical 33,554,432 bytes.
The CLI reported 131,072 object bytes and 448 index bytes for the interior,
and 65,536 object bytes and 384 index bytes for the tail. The direct fixture
probe matched the interior counts. On native, `HEAD` and both checked ranges
passed with `--max-bytes 1048576`; full `GET` returned `413`. That probe does
not report native staging sizes or disk reads. Python's byte counts are
logical, not physical I/O.

Verification: parser (8 tests), transport (6 tests), both real HTTP smoke legs,
and the native-only protocol suite passed. The smoke harness now invokes the
unchanged protocol suite against its live native server; no assertions or
server code changed. With `--macos-mount`, both backends returned silent exit
22 (`EINVAL`) and were skipped per the Python control rule. No mounted listing
or read was validated.

These results cover one host, one fixture size, warm serial requests and p50
only. The listing compares equivalent hrefs and resource types, not identical
XML bodies; native sent less XML. The measurements do not establish cold-cache,
concurrent, remote, mounted, or writable performance.

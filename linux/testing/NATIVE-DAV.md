# Native read-only DAV smoke and benchmark

Run from the repository root. The harness uses Python 3's standard library, the
vendored Python daemon dependencies, and the real `okdiskctl`. It makes a private
scratch state with two registered stores, two replicas of the media object, a
nested DAV collection, and a deterministic indexed PCM WAV. No existing OKDisk
state, user data, or external network is used. Both services bind to `127.0.0.1`
on ephemeral ports, use the same fixture within each run, and are shut down on
exit. Allow roughly 500 MiB of scratch space for the largest fixture and downloads.

## Run on merged v2

Run after the native store adapter and this harness land. The transport/properties
merge `e1c7be6` alone did not yet contain `linux/native-dav/store.c`, which
`make native-dav` requires.

```sh
make native-dav
python3 -B linux/tests/native_dav_e2e.py --backend both --cli build/okdiskctl --native build/okdisk-dav --entries 48 --media-mib 32
python3 -B linux/testing/native_dav_bench.py --backend both --cli build/okdiskctl --native build/okdisk-dav --entries 48 --media-mib 32 --trials 9 --warmups 2
```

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

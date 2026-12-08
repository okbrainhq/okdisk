# Packaged browser HTTP vs OKDisk FSKit

```sh
python3 -B macos-acceptance/run.py --benchmark --bench-rounds 4 \
  --client-app '/path/to/dedicated/OKDisk Client.app' --client-bundle-id 'com.example.okdisk.client'
```

Run from the repository root as a regular user in an already-permitted macOS desktop session. Use the dedicated, provisioned Client bundle whose embedded OKDisk extension is already enabled, as described in the [acceptance prerequisites](README.md#required-gate-for-a-macos-mount-release). Pass `--client-app` and, for a custom bundle ID, `--client-bundle-id`. If the read-only preflight reports unavailable prerequisites, the command exits **77** before requesting a mount. A failed attach or read does not fall back to HTTP. For a separate baseline **without** a native comparison, run:

```sh
python3 -B macos-acceptance/run.py --benchmark-http-only --bench-rounds 4
```

Both modes use signed bundle artifacts, the packaged C client's same-origin `/v1` surface, the packaged daemon and CLI, and two disposable replica stores on loopback. Neither runs a browser, Finder, a media player, a substitute server, or a mock mount. `--finder-copy` is a separate copy regression gate.

## Work and cache controls

- Each round seeds separate, equally shaped trees with distinct deterministic bytes for the two arms. Each has a folder with 16 small files and one subfolder, plus two separate media-like files of 8 MiB + 17 bytes. Setup writes, bundle checks and mount attachment are outside read timing. Odd rounds measure HTTP first; even rounds measure the volume first. Use an even number of rounds for balanced order.
- For each native arm, mount its parent through the normal token-protected **Mount** form without a local path. Start measuring on a new volume without a catalog probe or a pre-read of the measured child paths. Root/OS activity at mount can still warm some metadata. Eject and verify detach and slot cleanup before using another volume. The HTTP arm uses a fresh connection per request and no browser cache; a repeat reissues the same request. This does not claim cold server, disk, or macOS page caches, and does not purge global caches.
- `list_attrs`: one HTTP browse with metadata decode vs native `scandir` plus `stat` per entry. Verify the same names, types, file sizes, modes and modification times.
- `header_tail`: read the first and last 64 KiB of a fresh target, using two explicit HTTP `Range` requests vs two `pread` calls on one handle. Verify both slices. `partial_206` means both HTTP ranges were honored; `full_200_per_range` means the real packaged proxy returned two full bodies (each consumed and verified before extracting the slice). No direct-to-daemon range is substituted. These are intentional seek probes, not the current browser UI's single whole-file download.
- `sequential`: stream a separate file to EOF in 256 KiB reads, one full HTTP GET vs one unbuffered native handle. Verify exact length and SHA-256. No decode or pacing. `first_chunk_ms` is time to first completed read, not time to first byte or frame. Immediately repeat **each** workload on the same target and volume (`first`, then `repeat`).

## Interpreting output

Each `BENCH ` line contains a JSON object. Compare `elapsed_ms` within the same round/sample and phase, with `header_ms`, `tail_ms`, or `first_chunk_ms` as applicable. The `okdisk_fskit` arm is the native FSKit volume. Its `attach` row separately includes mount API polling and kernel confirmation. Report multiple pairs (for example, median and range); don't infer a gain from HTTP-only results or from a run that failed validation or cleanup.

| Field | What it counts |
| --- | --- |
| `application_body_bytes` | Verified media bytes delivered to the workload (2 × 64 KiB for the range workload), or browse JSON bytes for the HTTP listing. Native metadata has no comparable body size (`null`). |
| `local_http_requests`, `local_http_body_bytes` | Requests issued to the packaged browser proxy and exact HTTP response-body bytes consumed there, excluding headers and framing. With ignored ranges this includes both full bodies. These fields do not measure native HTTP traffic. |
| `upstream_logged_requests`, `upstream_by_route_status` | Packaged daemon `/v1` access-log entries emitted during each sample, by method/route family/status, including errors and observed read-ahead or metadata traffic. Background requests can straddle samples; these are observed response-log events, not wire packets or a guarantee of zero traffic. |
| `upstream_reported_response_bytes` | Sum of response sizes when supplied for every observed request. The current packaged access log reports `-`, so the value is `null`, not zero. It does not estimate mount traffic from requested bytes or delivered workload bytes. |

Retain benchmark stdout and optionally use `--keep-scratch` for daemon logs. This is a loopback comparison, not a WAN, Finder, or video-playback result. For driver-free harness tests:

```sh
python3 -B -m unittest discover -s macos-acceptance -p 'test_*.py'
```

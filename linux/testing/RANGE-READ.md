# Verified HTTP random access (protocol)

Both file GET routes retain single `Range: bytes=…`, strong `If-Range`, `206 Content-Range`, and whole-object SHA-256 in `ETag` and `X-Content-SHA256`. Ordinary `200` downloads still verify the entire object. `X-OKDisk-Range-Verification: blocks-v1` on `206` means only the covering blocks were read and authenticated; `whole-sha256` means the request verified the whole object. This is a per-response indication, not a promise about another access or the health of unrequested bytes.

The core resolves ranges against the catalog entry under the same lock and read proof as `get`. It authenticates each covering 64 KiB block through a Merkle path to a root anchored in private server state, keyed by catalog ID and whole-object SHA-256. The daemon independently verifies the staged slice against the core's slice digest before sending headers. Neither timestamps nor a replica-supplied index can authorize bytes. Try other assigned replicas on read/verification failure and report degradation; fail before sending a body if no verified result exists.

New publications derive the root from the same byte stream as the whole-object digest. Missing or damaged index data can only trigger whole-object verification, never a fast claim; backfill is size-bounded and only uses a stream verified against the whole-object digest. No canonical replica log, catalog schema, or object formats change.

## Storage, limits, and operation

`STATE/range-v1/<catalog ID>/<sha prefix>/<sha>.tree` stores the Merkle nodes; the separate `.root` is the trusted anchor. The anchor hashes a version domain, catalog ID, whole-object SHA-256, object size, and Merkle root. Leaves hash a leaf-domain byte plus the block bytes; internal nodes hash a different domain byte plus the ordered child digests. Block position is authenticated by that ordering. Directory writes are restricted to the server account; as with the catalog itself, compromise of trusted state is outside this model. A tree imported from another object or catalog cannot authorize bytes under the original identity.

New nonempty objects up to 32 GiB are indexed best-effort as part of publication (including PATCH/resize). Input to the index is the same stream used to name the object, and installation occurs only after replica object verification. A missing or damaged tree/anchor on a legacy range request triggers a whole-object verification across the assigned candidates, subject to the usual service file cap. Lazy index construction is bounded to objects up to 256 MiB (at most 256 KiB of Merkle node data on disk per backfill). An older object above that limit remains on the verified fallback; larger new objects above the publication ceiling also use the fallback. A clean index is shared by every replica and reused on metadata-only operations. An interrupted or unavailable index is disposable; it is not fetched from replica stores or required for `rebuild`, `check`, `repair`, or full `get`. The cache is not garbage-collected with replica objects; if necessary, discard `STATE/range-v1` while the server and its writers are stopped. No object data is affected.

The core's `get-range DIR PATH OUTPUTFILE FIRST LAST IF_SHA MAX_BYTES` accepts decimal indexes, empty `FIRST` for suffix length, empty `LAST` for open-ended, and an optional unquoted whole SHA validator (empty means absent). It resolves under the ordinary `get` read proof. A mismatched validator or unsatisfiable interval returns `range_status: full` without producing a file, so the HTTP layer can preserve the full-download/416 behavior from a whole-verified snapshot. A range success reports inclusive bounds, `slice_sha256`, `range_verification`, and logical `object_bytes_read` / `range_index_bytes_read` including attempts on failed replicas. `size` and `sha256` still describe the complete object. The daemon rechecks the staged slice before returning headers and retains the original whole-file transfer cap/reservation policy.

## Cold benchmark

A synthetic, playable PCM WAVE file (100,663,340 bytes) was published to one private scratch replica. The same object was served by baseline `a436068` and the current daemon/core. Before each of three trials, `msync(MS_SYNC | MS_INVALIDATE)` invalidated the object and index vnode pages on macOS, and `mincore` confirmed zero resident pages. Catalog/OS metadata and device caches were not controlled. Each response was checked against its expected digest. The table shows medians and logical application I/O, not device bytes.

| Request | Baseline headers / complete | New headers / complete | New object + index read | New stage write / verification read | Sent |
| --- | ---: | ---: | ---: | ---: | ---: |
| First 4 KiB | 980 / 980 ms | 359 / 359 ms | 65,536 + 448 B | 4,096 / 4,096 B | 4,096 B |
| Last 4 KiB | 1,184 / 1,185 ms | 339 / 339 ms | 65,580 + 800 B | 4,096 / 4,096 B | 4,096 B |
| Full GET | 1,475 / 1,646 ms | 1,018 / 1,106 ms | 100,663,340 + 0 B | 100,663,340 / 100,663,340 B | 100,663,340 B |

Baseline did one full object read, one full stage write, and one full stage verification read for **each** row. Sending reads the corresponding sent length from staging in both builds. The tail crosses a 64 KiB boundary: it verifies a complete block plus the final 44-byte block. The full path is unchanged in I/O shape; the full wall-time difference is not a claimed speedup.

Reproduce with `linux/tests/bench_range.py --cli PATH --baseline-cli PATH --baseline-service PATH/okdiskd.py`. On Linux the script uses file-local `POSIX_FADV_DONTNEED` and checks residency with `mincore`; the recorded run above is macOS, not a native Linux result. `make test` includes the HTTP corruption/fallback tests in `RealCoreUncertaintyTest`.

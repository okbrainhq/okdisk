# Packaged browser HTTP benchmark

After `make build` on macOS, run:

```sh
python3 -B macos-acceptance/run.py --benchmark-http-only --bench-rounds 2
```

This optional run uses the same signed packages, scratch service, loopback API and C client as the default acceptance gate. It measures HTTP requests made through the same routes as the browser, not browser rendering or media decoding. It does not replace the default browser/replication gate.

Each round seeds a fresh fixture outside the measured interval. The workload browses a directory and verifies exact metadata, requests the first and last ranges of a media-sized object, then streams and hashes a separate object. Each workload runs twice in immediate succession; `first` and `repeat` describe this order, not globally cold or warm OS caches.

Each `BENCH` JSON line gives elapsed time, application bytes, local HTTP request/body counts and upstream access-log counts. Range entries distinguish verified partial `206` responses from full `200` fallback responses; the local byte count includes the entire full response in the latter case. Upstream response bytes are `null` if the server doesn't report them. Times exclude fixture seeding and are for comparison, not pass/fail thresholds.

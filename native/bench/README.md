# OkDisk Benchmark & Verifier (`native/bench/`)

Self-contained, zero-dependency (Python 3.9+ standard library only) correctness verifier and benchmark comparing the real Go daemon (`okdiskd`) against the native C daemon (`okdisk-native`) using the same `okdiskctl` binary. Supports both single-host **loopback** mode (`--mode local`, default) and **split server/client** mode (`--mode server` on macOS, `--mode client` on Ubuntu using the exact same `bench.py`).

## What It Measures

Both daemons are launched with the exact same production CLI flags against **separate**, identically seeded deterministic synthetic scratch `R=2` shares (`Share`):

```sh
<daemon> --state <scratch>/<target>/state \
         --service-dir <scratch>/<target>/service \
         --cli <okdiskctl> \
         --admin-port 0
```

Each daemon's admin listener always stays strictly loopback (`127.0.0.1:<ephemeral>`). Each share is seeded locally first on `127.0.0.1` (`PUT /api/share` + `POST /_okdisk/v1/init?root=Share` + local `range-v1` Merkle sidecar preflight). In `--mode server`, both shares are then rebound via `PUT /api/share` to an explicit private IPv4 (`--bind-ip`, never `0.0.0.0`) on two explicit ports with a strict `/32` share ACL (`--allow-client`), and the temporary loopback share listeners are verified closed. Fixture/admin `/dav` mode and standalone `native-dav` (`okdisk-dav`) are **not** used.

### Operation Coverage

| Operation ID | Protocol | Request | Payload / Focus |
|---|---|---|---|
| `dav_propfind_listing` | WebDAV | `PROPFIND /Share/meta/` (`Depth: 1`) | Metadata & XML directory listing (64 files + 4 subfolders) |
| `dav_get_small_4k` | WebDAV | `GET /Share/small/small_4k.bin` | 4 KiB small file verified read |
| `dav_get_range_4k` | WebDAV | `GET /Share/large/stream_32m.bin` (`Range`) | 4 KiB Merkle-verified range reads across 64 KiB boundaries |
| `dav_get_large_32m` | WebDAV | `GET /Share/large/stream_32m.bin` | 32 MiB large streaming verified GET |
| `dav_put_create_64k` | WebDAV | `PUT /Share/dav_put/new_*.bin` (`201`) | 64 KiB unique-SHA R=2 file create (untimed `DELETE` cleanup/round) |
| `dav_put_overwrite_64k` | WebDAV | `PUT /Share/dav_put/ov_w*.bin` (`204`) | 64 KiB unique-SHA R=2 overwrite with `X-OC-Mtime` |
| `dav_put_overwrite_large` | WebDAV | `PUT /Share/dav_put/ov_large_w*.bin` (`204`) | Large (default 4 MiB) unique-SHA R=2 overwrite |
| `direct_stat` | `okdisk://` | `GET /_okdisk/v1/stat?...` | Single-item metadata lookup + marker verification |
| `direct_walk_listing` | `okdisk://` | `GET /_okdisk/v1/walk?...&path=meta` | Recursive NDJSON listing (80 files + `{"done":true}`) |
| `direct_file_small_4k` | `okdisk://` | `GET /_okdisk/v1/file?...` | 4 KiB small file verified read + `X-Content-SHA256` |
| `direct_file_large_32m` | `okdisk://` | `GET /_okdisk/v1/file?...` | 32 MiB large streaming verified file read |
| `direct_put_64k` | `okdisk://` | `POST /_okdisk/v1/put?...` (`204`) | 64 KiB unique-SHA R=2 create-only write (untimed `remove` cleanup/round) |
| `direct_replace_overwrite_64k` | `okdisk://` | `POST /_okdisk/v1/replace?...` (`204`) | 64 KiB unique-SHA R=2 overwrite (`previews/<2hex>/<64hex>.jpg`) |
| `direct_replace_overwrite_large` | `okdisk://` | `POST /_okdisk/v1/replace?...` (`204`) | Large (default 4 MiB) unique-SHA R=2 overwrite |

Every write (in both verification and timed rounds) stamps a unique 32-byte `(run_nonce, worker_id, seq)` header into its payload using a fresh 128-bit `run_nonce` shared across both daemons for that run (recorded in JSON under `run_nonce` and `config.run_nonce`) and per-target monotonic worker counters. Within a run, both daemons receive byte-for-byte identical write payloads and hashes; across repeated client runs against the same `--mode server`, every write produces a brand-new SHA-256 and unique created filename so OkDisk's content-addressed store never deduplicates/replays hashes from earlier runs.

## Traffic Budget Over Gigabit Ethernet

Use `--large-read-reqs N` (default `4`) to cap total 32 MiB streaming GET/file requests per round per daemon across all workers (`iters_per_worker = max(1, N // concurrency)`), and `--large-write-reqs N` (default `2`) for large overwrites:

- At `c=1`: `4` requests/round/daemon (`128 MiB/daemon/round`); total planned traffic across all 14 ops (warmup + 6 rounds, both daemons) is **~3.36 GiB** (~45–65s over 1 Gbps LAN).
- At `c=4`: `1` request/worker/round = `4` requests/round/daemon (`128 MiB/daemon/round`); total planned traffic across all 14 ops is **~4.05 GiB** (~60–95s over 1 Gbps LAN).
- Both concurrencies stay comfortably under **3 minutes per concurrency** on 1 GbE. Lower `--large-read-reqs` (e.g., `2`) for slower links or when increasing `--put-large-mib`.

## Verification & Methodology

- **Separate Loud Verification Phase & Post-Write Digest Verification**: Always runs before timed rounds (and runs standalone under `--verify-only` / `--smoke`, in both local and remote client modes). Verifies exact HTTP status codes, protocol headers (`ETag`, `Accept-Ranges`, `Last-Modified`, `Content-Range`, `X-OKDisk-API: 1`, `X-Content-SHA256`), negative guards (missing `X-OKDisk-API`, wrong library ID, duplicate direct `put` -> `409 exists`), byte-exact small/range payloads, streamed SHA-256 of 32 MiB reads, `range-v1` Merkle sidecar presence (verified locally in `local` mode and during loopback preflight in `server` mode), nonce-stamped write/overwrite readback, isolated read-only `BenchClient` ACL enforcement (when served), and cross-daemon metadata parity (`PROPFIND`, `walk`, `stat`). After the final timed round of every write operation (`dav_put_*`, `direct_put_*`, `direct_replace_*`), an untimed post-write check reads back every worker's last written path and compares the streamed body digest, size, and server headers directly against the exact client-sent SHA-256 captured for that path (plus shared-nonce parity between both daemons).
- **Timed Protocol**: Untimed warmup round(s) followed by **paired alternating rounds** (`--rounds`, default `6`, minimum `6` enforced by default): even rounds run `go -> native`, odd rounds run `native -> go`.
- **Connection Reuse**: Realistic HTTP/1.1 persistent connections per worker (`TCP_NODELAY` enabled, graceful handling if server closes a connection), with connection reuse counts recorded in JSON output (`--no-keepalive` available as a diagnostic option).
- **Concurrency**: Default `--concurrency 1,4` (worker threads synchronized per round via a barrier; write targets are disjoint per worker).
- **Reported Metrics**: Per operation and concurrency: latency `p50`/`p95`/`p99`/`mean`/`min`/`max` (ms), round-median `p50`/`p95`, throughput (`ops/s` and `MiB/s`), connection reuse stats, and `native / go` latency & throughput ratios (overall and paired-round median).

## Rerun Steps

### A. Single-Host Loopback Mode (`--mode local`, Default)

#### 1. Correctness Smoke (`--verify-only`, No Timed Benchmark)

```sh
sh native/bench/run.sh \
  --go-bin /abs/path/to/okdiskd \
  --native-bin /abs/path/to/okdisk-native \
  --cli /abs/path/to/okdiskctl \
  --verify-only
```

#### 2. Full Loopback Timed Comparison

```sh
sh native/bench/run.sh \
  --go-bin /abs/path/to/okdiskd \
  --native-bin /abs/path/to/okdisk-native \
  --cli /abs/path/to/okdiskctl \
  --rounds 6 \
  --concurrency 1,4 \
  --large-read-reqs 4 \
  --output /tmp/okdisk-bench-loopback.json
```

Environment variable defaults are also supported: `OKDISK_GO_BIN`, `OKDISK_NATIVE_BIN`, `OKDISK_CLI`.

### B. Split Network Mode (Mac Server -> Ubuntu Remote Client)

#### 1. Start Mac Server (Explicit Private LAN IP + Strict `/32` Ubuntu ACL)

```sh
sh native/bench/run.sh \
  --mode server \
  --bind-ip <MAC_PRIVATE_IP> \
  --allow-client <UBUNTU_PRIVATE_IP>/32 \
  --go-port 18081 \
  --native-port 18082 \
  --server-timeout 1800 \
  --go-bin /abs/path/to/okdiskd \
  --native-bin /abs/path/to/okdisk-native \
  --cli /abs/path/to/okdiskctl
```

What the Mac server guarantees:
- **Explicit private IPv4 bind only**: rejects `0.0.0.0`, wildcards, hostnames, and public IPs.
- **Seed locally first, then rebind**: seeds `Share` + isolated read-only `BenchClient` on `127.0.0.1`, initializes the `okdisk://` marker and checks `range-v1` sidecars locally, then rebinds both shares via `PUT /api/share` to `<MAC_PRIVATE_IP>` with strict `/32` ACL (`rw` on `Share`, `ro` on `BenchClient`) and confirms the temporary loopback share ports are closed.
- **ACL self-check**: when `<MAC_PRIVATE_IP> != <UBUNTU_PRIVATE_IP>`, probes `GET /` locally and asserts `403` to confirm non-allowed IPs are rejected.
- **Admin stays loopback**: `--admin-port 0` binds strictly to `127.0.0.1`.
- **Bounded lifetime & clean stop**: automatically shuts down after `--server-timeout` (default `1800s`, max `86400s`), on `Ctrl+C` / `SIGTERM` / `SIGHUP`, or when `--stop-file` is created; verifies clean exit `0`, closed ports, and removes all synthetic scratch state.

#### 2. Transfer Only `bench.py` to Ubuntu & Verify Out-of-Band SHA-256

`BenchClient/bench.py` lives in its own separate top-level read-only (`ro`) synthetic share directory — completely isolated from `Share` workloads. The Mac server prints the exact command with the out-of-band SHA-256:

```sh
curl -fsS http://<MAC_PRIVATE_IP>:18081/BenchClient/bench.py -o bench.py && \
printf '<SHA256_FROM_MAC_STDOUT>  bench.py\n' | sha256sum -c -
```

(Pass `--no-serve-bench-script` on the Mac server if you prefer transferring `bench.py` out-of-band without exposing `BenchClient`.)

#### 3. Run Remote Validation Smoke on Ubuntu (`--verify-only`, No Timing)

```sh
python3 -I bench.py \
  --mode client \
  --host <MAC_PRIVATE_IP> \
  --go-port 18081 \
  --native-port 18082 \
  --verify-only
```

#### 4. Run Remote Timed Benchmark on Ubuntu

```sh
python3 -I bench.py \
  --mode client \
  --host <MAC_PRIVATE_IP> \
  --go-port 18081 \
  --native-port 18082 \
  --rounds 6 \
  --concurrency 1,4 \
  --large-read-reqs 4 \
  --output okdisk-lan-results.json
```

#### 5. Stop the Mac Server

Press `Ctrl+C` in the Mac server terminal, run `kill -TERM <SERVER_PID>`, or create `--stop-file` (otherwise it auto-stops cleanly when `--server-timeout` expires).

### C. Split Mode Loopback Smoke Test (Single Host, No LAN Exposure)

You can test the full split server/client path locally on `127.0.0.1` before using real LAN IPs:

```sh
# Terminal 1 (server):
sh native/bench/run.sh --mode server --bind-ip 127.0.0.1 --allow-client 127.0.0.1/32 \
  --go-port 18081 --native-port 18082 --server-timeout 300 \
  --go-bin /abs/path/to/okdiskd --native-bin /abs/path/to/okdisk-native --cli /abs/path/to/okdiskctl

# Terminal 2 (client):
python3 -I native/bench/bench.py --mode client --host 127.0.0.1 --go-port 18081 --native-port 18082 --verify-only
```

### Useful Options

- `--mode {local,server,client}`: single-host loopback (`local`), Mac server (`server`), or Ubuntu client (`client`).
- `--verify-only` / `--smoke`: run correctness & parity checks only (no timed rounds).
- `--rounds N`: paired alternating rounds per `(op, concurrency)` (default `6`, min `6`).
- `--concurrency 1,4`: comma-separated concurrencies (`1..8`, default `1,4`).
- `--ops LIST`: comma-separated subset of operation IDs or `all`.
- `--large-mib 32`: large streaming GET/file fixture size in MiB (default `32`).
- `--large-read-reqs 4`: total 32 MiB streaming read requests per round per daemon across all workers (default `4`).
- `--large-write-reqs 2`: total large overwrite requests per round per daemon across all workers (default `2`).
- `--put-small-kib 64` / `--put-large-mib 4`: small and large PUT/overwrite payload sizes.
- `--fast-iters 25`, `--write-iters 8`: iterations/worker/round for fast and small-write ops.
- `--bind-ip IP`, `--allow-client IP/32`, `--go-port P`, `--native-port P`, `--server-timeout SEC`, `--stop-file PATH`, `--server-info PATH`, `--no-serve-bench-script`: server mode controls.
- `--host IP`, `--go-port P`, `--native-port P`: client mode target controls.
- `--output PATH` / `--json-only`: write or emit machine-readable JSON (schema v1).
- `--scratch-dir DIR` / `--keep-scratch`: control scratch workspace location or retain it for inspection.

## Isolation & Cleanup Guarantees

- Uses canonical `0700` temporary scratch directories (`realpath` resolved so macOS `/var` -> `/private/var` symlinks never trip canonical path checks).
- Runs both daemons and `okdiskctl` with sanitized `HOME`, `TMPDIR`, and proxy variables (`NO_PROXY=127.0.0.1,localhost,<bind_ip>`, proxy vars cleared).
- Synthetic scratch data only; never touches user data or repo `var/`; client mode creates zero scratch files on Ubuntu.
- Explicit private IPv4 bind + strict `/32` share ACL only; admin port stays loopback `127.0.0.1`; `BenchClient` (if enabled) is a separate top-level read-only (`ro`) directory outside `Share`.
- Terminates daemons cleanly via `SIGTERM`, verifies exit code `0` and port closure on clean runs, and removes all scratch state on exit, timeout, stop-file, or signal (`SIGINT`, `SIGTERM`, `SIGHUP`).

## Known Limitations

- **Client-side Python overhead**: The load generator uses Python `http.client` with `ThreadPoolExecutor` and `readinto()` into reusable 256 KiB buffers (`TCP_NODELAY` enabled). Because socket I/O releases the GIL, streaming and storage-bound ops are largely server/network/disk-bound, though sub-millisecond metadata ops at `c=4` include minor symmetric Python client scheduling overhead.
- **`okdisk://` overwrite semantics**: `POST /_okdisk/v1/put` is create-only (`409 exists` on overwrite) and `POST /_okdisk/v1/replace` requires `role=previews` paths (`previews/<2hex>/<64hex>.jpg`). The benchmark initializes `Share` with `role=previews` so both `put` (create) and `replace` (overwrite) are covered on one R=2 share.
- **Unreclaimed unique write objects during a run**: Because every timed write uses a unique SHA-256 payload, superseded objects accumulate in scratch stores until the entire scratch directory is deleted at exit. Default `--put-large-mib 4` keeps peak scratch usage modest (~1.5 GiB across both daemons at `c=1,4`).
- **Plain HTTP on private LAN**: OkDisk shares serve plain HTTP; rely on the explicit private IPv4 bind, strict `/32` ACL, synthetic-only scratch data, and out-of-band SHA-256 verification of `bench.py` over a trusted LAN.

# OKDisk

OKDisk keeps your files on several ordinary disks at once and checks that every copy is still
intact. It runs on Linux as two parts:

- **`okdiskctl`**, a C storage core (`linux/core/`) that writes, verifies, repairs and rebuilds the
  data, and
- **`okdiskd`**, a small Python daemon (`linux/service/`, standard library only) that serves an admin
  UI on `127.0.0.1` and an HTTP API for other machines on your LAN.

The daemon never touches storage itself: every operation is an `okdiskctl` call.

> OKDisk v2 has only been tested with injected faults on one host, not on real failing hardware
> ([known limitations](linux/FORMAT.md#9-known-limitations-honest-list)). Keep an independent copy
> of anything you put in it.

## What a store is

A **store** is an empty directory, usually the mount point of its own disk, that you register with
OKDisk. Registration writes a marker that binds the store to one catalog; after that, OKDisk owns
everything inside it. Do not edit store contents by hand.

- Files live in **dirs**. Each dir is pinned to **R** stores (its replica count) when it is created,
  and every file in it is written to all R of them. Inside a dir, paths are `/`-separated, so
  folders can be nested.
- File contents are stored by their SHA-256 and verified on every read. Each change is a new commit
  in the dir's history, replicated to all of its stores.
- The catalog (`STATE/okdisk.db`) records which version is current. If it is lost, it can be rebuilt
  from the stores alone.
- Stores on the same physical disk are allowed but give no real redundancy.

The full model and on-disk layout are in [`linux/FORMAT.md`](linux/FORMAT.md) §1–§2.

## macOS menu bar apps

Build on macOS 11 or newer with the Xcode Command Line Tools. The apps use system Cocoa;
Server uses Python 3 and the standard library (no pip packages). Build both from the repository root:

```bash
make build
open 'build/OKDisk Server.app'
open 'build/OKDisk Client.app'
```

`make build` detects the OS: it builds both apps on macOS, only the C core on Linux, and reports
an error on other systems. Use `make build-core` for just `build/okdiskctl` on either supported OS.
`make build-macos-server` and `make build-macos-client` build only the named app and its dependencies.

There is one bundle per app, with no development/production variants or role switch. The locally
signed bundles can be moved out of the checkout. Server has its own `OKDiskServer` executable and
contains `okdiskctl`, `okdiskd` and the Admin UI assets. Client has its own `OKDiskClient` executable
and contains `okdisk-client` with its UI and the sibling `okdisk-mount` helper. Server uses
`/usr/bin/python3` by default; use `--python /absolute/path/to/python3` if needed.

Look for the **drive icon** (OKDisk Server) or the **laptop icon** (OKDisk Client) in the menu bar.
Hover over an icon to see the app name and service status. Each app opens stopped. Choose
**Start**, then **Open Admin UI** (127.0.0.1:8770) or **Open Client UI** (127.0.0.1:8772) to open the
local site in your default browser. The browser action is enabled only after the app's own child
is listening and has answered HTTP. A busy port is reported, not adopted or stopped. **Stop** and
**Quit** request graceful shutdown and wait for the owned child to exit; if it has not exited after
40 seconds, the launcher terminates only that child. Quit the normal way rather than Force Quit,
which bypasses this cleanup. Use **Show Service Log** to locate startup or shutdown errors.

On Start, each app uses its own private folder under `~/Library/Application Support/`: `OKDisk
Server` or `OKDisk Client`. This does not reuse CLI `var/` state or the legacy app's data. To try a
copy of the same app safely without touching its normal state, choose a free port and an unused
scratch state root, for example:

```bash
scratch=$(mktemp -d "${TMPDIR:-/tmp}/okdisk-menu.XXXXXXXX")
open -n 'build/OKDisk Server.app' --args --state-root "$scratch/server" --port 18770
open -n 'build/OKDisk Client.app' --args --state-root "$scratch/client" --port 18772
```

For a manual check, Start, open the UI, Stop and Start again, then Quit while running. Verify the
browser action is disabled while stopped and both scratch ports are closed after Quit. Delete the
scratch folder only after both apps have quit. `make test-macos` builds the real bundles and checks
icon-only accessibility, relocation, private state, busy ports, readiness, stop/restart and failures with temporary folders
and ports without opening the apps. To run just the status button check, use `make test-macos-menu`.
[Packaged acceptance](macos-acceptance/README.md) separately checks signed bundle identities and
exercises the C client's file writes against the real server and two scratch stores. On the merged
`v2` build, it can also test a native writable mount with `--live-mount`; it does not open either app
or Finder. `make test-macos-launcher` uses temporary stand-ins for the C helpers when their sources
are unavailable; it does not verify real client or mount behavior.

### Browse and mount from the Mac client

The user API is off by default. On the server, manually turn it on under **Admin UI → API → Enable
user API**, or [configure it through the local Admin API](linux/service/API.md#user-listener-configuration).
This applies when starting via `make run` too. Use loopback on the same Mac, or a specific address on a
trusted LAN only: the API is plain HTTP with no login and grants read/write access to anyone who can
reach it. In Client **Settings**, enter that numeric IP address and port.

Once the writable client and native mount changes are merged into `v2`, use **Browse** to manage
OKDisk dirs, folders and files through the local C client. To attach a folder as a read/write network
volume, open it in **Browse** and choose **Mount**. The client manages the local mountpoint; you do
not enter a filesystem path. Check the result and eject from **Mounts** before stopping the client.

Native attachment and file access depend on macOS and the session's existing **Network Volumes**
permissions. A restricted session (including SSH) may fail to attach or access the volume. Finder's
sidebar settings affect what appears under **Locations**, and system or application caches can delay
visibility of upstream changes. OKDisk does not change privacy settings or use `sudo` for mounts.

See the [client guide](client/README.md), [mount protocol tests](client/mount/README.md#tests) and
[opt-in packaged native test](macos-acceptance/README.md#optional-native-mount). The protocol tests
exercise the real daemon and C core over loopback NFS without attaching a macOS volume.

## Linux requirements

- Linux with `make`, a C11 compiler and the SQLite development headers
- Python 3.10 or newer (no pip packages)
- `prlimit` from util-linux (the daemon needs it to serve file downloads)

## Linux quick start

```bash
make build   # build/okdiskctl on Linux
make test    # quick functional baseline
make run     # build, then start the daemon with its state in ./var/
```

Open the admin UI at `http://127.0.0.1:8770/`. To use another state directory or port:
`make run STATE=/srv/okdisk/state ADMIN_PORT=8780`.

## Setting up in the admin UI

The admin UI listens on `127.0.0.1` only. From another machine, use an SSH tunnel with the same port
(`ssh -L 8770:127.0.0.1:8770 server`), then open `http://127.0.0.1:8770/`.

| Section | Use it to |
|---|---|
| **Status** | See the overall state of the catalog, stores and dirs. |
| **Stores** | Register a new empty directory as a store and see which stores are online. |
| **Files** | Create dirs, browse their nested folders and files, and manage the bin. |
| **Maintenance** | Run check, repair, rebalance and cleanup, and recover the catalog from a candidate. |
| **API** | Turn the HTTP LAN API on or off and choose its address and port. |
| **Logs** | Follow maintenance jobs and other operations. |

A typical first setup:

1. **Stores:** register two or more empty directories, ideally on different disks.
2. **Files:** create a dir and choose how many stores hold each file.
3. **API:** enable the listener on a LAN address so other machines can read and write files.
4. **Maintenance:** run **check** regularly. **Repair** fixes missing or damaged copies from good
   ones. **Cleanup** is planned first, then applied exactly as reviewed.

**Deleting and retention.** Deleting a file, folder or dir through the UI or HTTP API moves it to the
bin. A folder goes in with its live subtree as one item. The client listener cannot list the bin,
restore items or download deleted files. Use **Files → Recycle bin** in the admin UI to restore an
item to its original location; restore never overwrites a live item. Bin contents survive catalog
rebuilds. There is no automatic expiry or manual purge in v2: retained files still use store space,
and cleanup does not remove them. See the [bin API](linux/service/API.md#bin-admin-only) and
[retention rules](linux/FORMAT.md#4b-folders-the-bin-and-directory-rename-catalog-schema-v2).

**Recovery.** If the catalog is lost or damaged, use **Maintenance → Catalog recovery**: build a candidate
catalog from the stores (the live catalog is not touched), review it, then promote it. Promoting
backs up the current catalog first. Never restore `okdisk.db` by copying an old file; rebuild and
promote instead. See [`linux/FORMAT.md` §6](linux/FORMAT.md#6-db-less-rebuild-and-promotion).

## HTTP LAN API

Enable it under **API**. It is plain HTTP with JSON errors (`{"error": CODE, "message": …}`) and
never serves admin routes. See the [HTTP API reference](linux/service/API.md) for all routes,
listener settings (including upload limits), headers and errors.

| Method and path | Purpose |
|---|---|
| `GET /v1/health` | Liveness check |
| `POST /v1/dirs` | Create a dir: `{"name": "photos", "replicas": 2}` |
| `GET /v1/dirs/<id>/files` | List the files in a dir |
| `PUT /v1/dirs/<id>/files/<path>` | Upload a file (raw body, `Content-Length` required) |
| `GET /v1/dirs/<id>/files/<path>` | Download verified bytes |
| `DELETE /v1/dirs/<id>/files/<path>` | Delete a file (it goes to the bin) |

```bash
U=http://192.168.1.10:8771
curl -H 'Content-Type: application/json' -d '{"name":"photos","replicas":2}' $U/v1/dirs
curl -H 'Idempotency-Key: img-001' -T ./img.jpg "$U/v1/dirs/$DIR/files/2026/img.jpg"
curl -o img.jpg "$U/v1/dirs/$DIR/files/2026/img.jpg"
```

- **Uploads** may send `X-Content-SHA256` and an `Idempotency-Key`. Retrying with the same key is
  safe. A `503 in_doubt` answer means: run repair, then retry with the same key.
- **Downloads** are re-hashed before they are sent. Check two headers, each sent as `1` only when it
  applies:
  - `X-OKDisk-Degraded`: the bytes are correct, but at least one copy was missing or unreadable.
    Run check and repair.
  - `X-OKDisk-Latest-Unknown`: the bytes are a verified version, but the server could not prove
    that no newer version or deletion exists. Do not treat it as the latest version.
- **`503`** with `Retry-After` is temporary (a store is offline, the service is busy). A catalog
  that is provably older than the stores is refused with `409 conflict` until it is rebuilt and
  promoted.

The precise semantics of each field are in [`linux/FORMAT.md` §4a](linux/FORMAT.md#4a-catalog-proof-and-read-currency).

## Running as a service

```bash
python3 -I linux/service/okdiskd.py --state /var/lib/okdisk/state \
  --service-dir /var/lib/okdisk/service --cli /opt/okdisk/build/okdiskctl
```

| Option | Default | Meaning |
|---|---|---|
| `--state DIR` | (required) | Catalog state directory, passed to `okdiskctl --state` |
| `--service-dir DIR` | `<state>.service` | Daemon settings, temp files and recovery candidates; must not overlap `--state` |
| `--cli PATH` | `build/okdiskctl` | Core CLI binary |
| `--admin-port N` | `8770` | Admin UI port on `127.0.0.1` |
| `--cli-timeout S` | `3600` | Maximum seconds per CLI call |
| `--max-transfers N` | `8` | Concurrent uploads and downloads |
| `--max-temp-bytes N` | 8 GiB | Temp space reserved by in-flight transfers |
| `--disk-reserve N` | 256 MiB | Free space to keep on the temp filesystem |
| `--shutdown-grace S` | `30` | Seconds to let in-flight work finish on `SIGTERM` |

A minimal systemd unit:

```ini
[Service]
User=okdisk
ExecStart=/usr/bin/python3 -I /opt/okdisk/linux/service/okdiskd.py \
  --state /var/lib/okdisk/state --service-dir /var/lib/okdisk/service \
  --cli /opt/okdisk/build/okdiskctl
Restart=on-failure
UMask=0077

[Install]
WantedBy=multi-user.target
```

## Documentation

- **Using OKDisk:** model, store layout and write protocol in [`linux/FORMAT.md`](linux/FORMAT.md)
  §1–§4; check, repair, rebalance and cleanup in [§5](linux/FORMAT.md#5-maintenance).
- **Restoring:** DB-less rebuild and promotion in [§6](linux/FORMAT.md#6-db-less-rebuild-and-promotion).
- **Safety:** what is and is not guaranteed in [§9](linux/FORMAT.md#9-known-limitations-honest-list).
- **CLI contract:** every `okdiskctl` command and error code in [§7](linux/FORMAT.md#7-cli-contract).
- **Testing:** [§8](linux/FORMAT.md#8-tests) and the evidence in [`linux/testing/`](linux/testing/),
  starting with [`INTEGRATION.md`](linux/testing/INTEGRATION.md).

## Tests and durability gates

`make test` is a quick functional baseline: core unit and CLI tests, service tests against a fake
CLI, and HTTP tests against the real core (including folders and the admin bin). It says nothing
about durability. `make test-service` runs the service tests alone and needs no C toolchain.

The strict gates use scratch directories only and exit nonzero on any failure:

| Target | Runs | Evidence |
|---|---|---|
| `make durability-fault` | the fault matrix, media, catalog-proof, interaction and STATE-DB fault suites | [`FAULTS.md`](linux/testing/FAULTS.md), [`MEDIA-FIX.md`](linux/testing/MEDIA-FIX.md), [`CATALOG-FIX.md`](linux/testing/CATALOG-FIX.md) |
| `make journal-recovery` | `SIGKILL` inside SQLite transactions | [`JOURNAL-FIX.md`](linux/testing/JOURNAL-FIX.md) |
| `make daemon-lifetime` | daemon signal, drain and shutdown races | [`JOURNAL-FIX.md`](linux/testing/JOURNAL-FIX.md) |
| `make crash-matrix` | the full crash matrix, `CRASH_REPS` times (default 2) | [`CRASH.md`](linux/testing/CRASH.md) |
| `make durability-gate` | `make test` plus all of the above, `GATE_REPS` times | [`INTEGRATION.md`](linux/testing/INTEGRATION.md) |

The 30-minute HTTP soak (`linux/tests/durability_http_soak.py`) runs separately; see
[`HTTP-SOAK.md`](linux/testing/HTTP-SOAK.md). The `Makefile` header lists every target.

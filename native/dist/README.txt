okdisk-native - opt-in native OKDisk daemon (C, OkCore 0.3.0 final; no Go)
===========================================================================

Contents (relocatable: unpack anywhere, move freely; paths are found from okdisk-native-run):

  okdisk-native-run     entry point (sh): new-fixture / serve / ctl
  bin/okdisk-native     the daemon (OkCore host, admin UI and API, /v1 files, shared
                        directories, WebDAV) - links libsqlite3, libc, libm dynamically
  bin/okdiskctl         the OKDisk core CLI the daemon drives (same build)
  libexec/fixture.sh    makes a synthetic pilot fixture (two stores, four directories)
  NOTICE.txt            OkCore SDK licence (MIT) and linking notice
  SHA256SUMS            checksums of every file above (sha256sum -c SHA256SUMS)

Quick start (Linux x86_64 with libsqlite3.so.0):

  ./okdisk-native-run new-fixture /abs/scratch/root
  ./okdisk-native-run serve /abs/scratch/root          # prints http://127.0.0.1:PORT/

Open that URL for the admin UI (API calls need the header X-OKDisk-Admin: 1). SIGINT or SIGTERM
stops the daemon (exit 0 after a clean stop).

Limits by design:
  - Only a pilot fixture made by fixture.sh is served (ROOT/.okdisk-insights-pilot, private
    directories, every store below ROOT/stores); the daemon refuses anything else, including a
    catalog that lists a store outside the fixture. Never point it at real data.
  - Loopback only (127.0.0.1); foreign Host/Origin and cross-site requests are refused.
  - Read-only by default for the network-style routes: /v1 writes, /dav and /_okdisk/v1 writes
    need ROOT/.okdisk-dav-writable owned by you, mode 0600, containing exactly
    "okdisk-dav-writable-fixture 1". The admin API (/api, /admin/...) is not affected.
  - Staging happens only in ROOT/native/tmp/run.XXXXXX (new per run); nothing that predates the
    run is unlinked.

Options of `serve` (passed to bin/okdisk-native): --port N, --cli-timeout-ms N,
--maint-timeout-ms N, --shutdown-grace-ms N, --max-upload BYTES.

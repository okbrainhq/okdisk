# Packaged macOS acceptance

Build and run from the repository root as a regular macOS user:

```sh
make build
go run -C macos-acceptance .
```

The default gate checks the signed `OKDisk Server.app` bundle identity, icon, exact dual-backend bundle layout, and system-only dynamic links for `okdiskctl`, `okdiskd`, and `okdisk-native`. It uses an intact scratch copy of the signed app and invokes the bundled `okdiskd` with the bundled `okdiskctl`. No app is launched, no browser is opened, and no software or settings are changed. The runner uses Go 1.22+, `codesign`, `lsof` and the developer tools. Pass `--server-app` to test a bundle outside `build/`.

The runner verifies the embedded Admin UI assets, enables the loopback User HTTP API, creates a two-replica dir and folder, uploads and overwrites binary data, then deletes the file, folder and dir. It independently checks the server's listing, bytes, SHA-256, generations and bin, and inspects commit records and file objects on both scratch stores. It also verifies degraded reads with one store unavailable and recovery after the daemon restarts without reconfiguration. This is not a browser rendering or hardware durability test.

All writes (including state, stores, logs and temporary files) stay in a private scratch directory. The runner uses non-default loopback ports and checks each listener's PID and bind address before sending HTTP. It stops only the children it started and reports log tails on failure. Use `--keep-scratch` to retain logs and fixtures; the directory is also retained if teardown fails.

For HTTP listing, Range-response and streaming measurements, see [the optional HTTP benchmark](BENCHMARK.md). To check the layout and HTTP accounting without starting any processes under test, run `go test -C macos-acceptance -v -count=1 ./...`.

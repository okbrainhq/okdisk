# Packaged macOS acceptance

Build and run from the repository root as a regular macOS user:

```sh
make build
python3 -B macos-acceptance/run.py
```

The default gate checks signed bundle identities, role-specific icons and distinct Server and Client Mach-O executables. It checks the exact Client bundle layout and verifies that the only bundled helper is the C web client, linked only against the system C library. It uses intact scratch copies of the signed apps: the runner invokes the bundled `okdiskd` with the bundled `okdiskctl` and runs the C helper directly. Neither app is launched, no browser is opened, and no software or settings are changed. The runner uses Python 3, `codesign`, `lsof` and the developer tools. Pass `--server-app` and `--client-app` to test bundles outside `build/`.

The runner fetches the embedded HTML, JS and CSS, configures the scratch client through the same routes the browser uses, and verifies that a tokenless write does not reach the server. It creates a two-replica dir and folder, uploads and overwrites binary data, then deletes the file, folder and dir through the C proxy. It independently checks the server's listing, bytes, SHA-256, generations and bin, and inspects commit records and file objects on both scratch stores. It also verifies degraded reads with one store unavailable, a clear upstream error instead of stale content while the daemon is down, and recovery after both backends restart without reconfiguration. This is not a browser rendering or hardware durability test.

All writes (including state, stores, logs and temporary files) stay in a private scratch directory. The runner uses non-default loopback ports and checks each listener's PID and bind address before sending HTTP. It stops only the children it started and reports log tails on failure. Use `--keep-scratch` to retain logs and fixtures; the directory is also retained if teardown fails.

For HTTP listing, Range-response and streaming measurements, see [the optional HTTP benchmark](BENCHMARK.md). To check the layout and HTTP accounting without starting any processes under test, run `python3 -B macos-acceptance/test_acceptance.py`. The stale-output replacement check is available separately as `make test-macos-client-bundle`.

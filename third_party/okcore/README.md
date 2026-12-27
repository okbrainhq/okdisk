# Vendored OkCore 0.6.0 SDKs

This directory stores full, uncompressed prebuilt OkCore **0.6.0** SDKs directly in Git (not Git LFS, not submodules) so a fresh standalone clone of OKDisk can run `make build` and `make native` offline without a sibling `../okcore` checkout or manual SDK fetch.

**OkCore `main` no longer contains the C SDK.** Its source is kept on the OkCore branch `legacy/c-sdk`. OKDisk builds only from the pinned files in this directory and never reads an OkCore checkout, so that change does not affect it. The Admin UI theme is separate: see [`linux/server/static/vendor/okcore/README.md`](../../linux/server/static/vendor/okcore/README.md).

## Layout

```text
third_party/okcore/
  sdk.mk              # pinned SHA256SUMS digests, host selector, and shared pre-execution verification
  README.md           # this document (layout, verification, refresh instructions)
  test_bundle.sh      # content/version/HTTP-API checks of all four bundles (make native-sdk-check)
  test_sdk.sh         # isolated temp-clone + negative tamper test suite (make native-sdk-check)
  tests/http_host.c   # host test of the embeddable HTTP API (ok/http.h), run by test_bundle.sh
  tests/sdk_inspect.c # ELF / Mach-O target + macOS-minimum checker (no SDK code executed)
  darwin-arm64/       # HOST: Darwin arm64
  darwin-x86_64/      # HOST: Darwin x86_64
  linux-x86_64/       # HOST: Linux x86_64 (glibc >= 2.28, not musl)
  linux-aarch64/      # HOST: Linux aarch64 (glibc >= 2.28, not musl)
```

Only the exact files listed in each platform's `SHA256SUMS` (plus `SHA256SUMS` itself) belong inside `third_party/okcore/<os>-<arch>/`. Never place `.DS_Store`, `build/`, or extra files inside a platform directory.

## Vendored SDK provenance & Linux ABI

All four vendored platforms (`darwin-arm64`, `darwin-x86_64`, `linux-x86_64`, `linux-aarch64`) are built from OkCore **0.6.0** (commit `e363e73c061c895537d08d339d0163fb1f71f836`), with their exact `SHA256SUMS` digests pinned in `third_party/okcore/sdk.mk`:

| Platform | `SHA256SUMS` digest |
| --- | --- |
| `darwin-arm64` | `e42a8751a040abd8a276e58a2d432e442ba131649fe4b37188b8ccab96f4c3c4` |
| `darwin-x86_64` | `76fb530ffa1c1250a9e0b34927c015ea308a25010e4f076a6f12b809027d72d6` |
| `linux-x86_64` | `459c026a1a1707bc956642e3395c74311992b0963725ec5cf9e90cd95b957e81` |
| `linux-aarch64` | `3faac42b01fe51306f32d471f8afb70db1fbc874368ddf960d61a5ee5e5eda8f` |

- **`linux-x86_64` and `linux-aarch64`**: cross-built from `e363e73` with **Zig `cc` 0.14.1** targeting **`gnu.2.28` (glibc)** — **not musl**. They require a glibc >= 2.28 Linux host (such as Debian 10+, Ubuntu 20.04+, or RHEL/Rocky/Alma 8+); musl systems (such as Alpine) are not covered by the vendored Linux SDKs and should use an explicit `OKCORE_SDK` + `NATIVE_SDK_SUMS` override. Build settings, for reproducibility (`<arch>` is `x86_64` or `aarch64`):

  ```sh
  CC='zig cc -target <arch>-linux-gnu.2.28'
  AR='zig ar'
  CFLAGS='-O2 -g0'
  LDFLAGS='-s'
  CPPFLAGS='-include linux/sockios.h'   # required: SIOCOUTQ stream tracking with these headers
  ```

- **`darwin-arm64` and `darwin-x86_64`**: built from `e363e73` with **Apple clang 21.0.0**, `-mmacosx-version-min=11.0 -O2 -g0` (every `lib/libokcore.a` object and `bin/ok-embed` carry macOS minimum 11.0; checked by `test_bundle.sh`).

## What is new in 0.6.0

0.6.0 keeps `ok/ok.h` and `ok/jobs.h` unchanged apart from the version macros, adds the **production HTTP/1.1 front API** (`include/ok/front.h`, compiled into `lib/libokcore.a`), and introduces the shared zero-allocation HTTP/1.x request-head parser (`src/ok_http_head.h`) used across `ok_http.c`, `ok_web.c`, and `ok_front.c`. The embeddable sans-I/O HTTP subset is now `include/ok/http.h`, `src/ok_web.c`, and `src/ok_http_head.h` (C11, no OS headers, no threads; `ok_http_*`, also compiled into `lib/libokcore.a`), and `bin/ok-sdk` `verify`, `vendor-http`, and `vendor-check` require and verify `src/ok_http_head.h`. OKDisk does not call `ok_http_*` or `ok_front_*` directly yet; `test_bundle.sh` proves all four bundles include `include/ok/front.h` and `src/ok_http_head.h` plus all `ok_http_*` and `ok_front_*` symbols, and proves the host can compile, link (via `lib/libokcore.a` and via `src/ok_web.c` + `src/ok_http_head.h` alone), vendor, and run the HTTP API.

## SDK resolution & verification order

`native/native.mk` and `pilot/pilot.mk` share the resolution and verification logic in `third_party/okcore/sdk.mk` and resolve the SDK strictly in this order:

1. Explicit `NATIVE_SDK=/abs/path` override (if non-empty)
2. Explicit `OKCORE_SDK=/abs/path` override (if non-empty)
3. In-tree vendored SDK at `third_party/okcore/<os>-<arch>` for the detected host (`uname -sm`)

Neither ever falls back to a stale `build/okcore-<version>` directory (`0.6.0`, `0.5.0`, `0.4.2`, or `0.2.0`) or a sibling `../okcore/build/sdk` checkout.

Before compiling, embedding assets, or executing **any** script/binary from the SDK (`bin/ok-sdk`, `bin/ok-embed`, `lib/libokcore.a`), every build checks in order:

1. Host platform is recognized (or an explicit override is supplied); unknown platforms fail with a helpful error pointing to `OKCORE_SDK` / `NATIVE_SDK_SUMS`.
2. `HOST` matches `uname -sm`.
3. `SHA256SUMS` is a regular file and its SHA-256 digest matches:
   - the exact quoted `NATIVE_SDK_SUMS=<digest>` when explicitly passed, else
   - the single per-platform `OKCORE_SDK_SUM_<PLATFORM>` pin in `third_party/okcore/sdk.mk` for in-tree builds, else
   - the platform's pinned digest or preserved trusted override allowlist (`OKCORE_SDK_COMPAT_SUMS_<PLATFORM>`) when an explicit `OKCORE_SDK` / `NATIVE_SDK` override is used without `NATIVE_SDK_SUMS`.
4. Every file listed in `SHA256SUMS` matches its hash (`sha256sum -c` / `shasum -a 256 -c`).
5. No spurious `build/` directory exists inside a vendored in-tree SDK, and `bin/ok-sdk` and `bin/ok-embed` are regular executable files (`0755`).
6. `sh <sdk>/bin/ok-sdk verify <sdk>` confirms all required files are present and no unlisted/spurious files or symlinks exist.

## Git protections

- **Exact bytes (`-text`)**: Root `.gitattributes` sets `third_party/okcore/** -text` (and `binary` on `lib/*.a` and `bin/ok-embed`) so line endings are never altered on checkout even under `core.autocrlf=true`.
- **Static archives despite ignores**: Root `.gitignore` un-ignores `!third_party/okcore/`, `!third_party/okcore/**`, and `!third_party/okcore/**/*.a` so global ignores for `*.a`, `lib/`, or `bin/` cannot drop SDK files, while keeping `third_party/okcore/**/.DS_Store` and `third_party/okcore/*/build/` ignored.
- **Executable bits**: `bin/ok-embed` and `bin/ok-sdk` must be tracked as mode `100755`; all other SDK files must be `100644`.

## Refreshing vendored SDKs

Only needed for a new SDK build. The SDK source is on OkCore's `legacy/c-sdk` branch, not `main`. When updating one or more platforms from a clean staging directory built there (for example `STAGING=/path/to/okcore/build/vendor-sdk`):

1. Replace each ready platform cleanly using **only** the files listed in `SHA256SUMS` (never `cp -R` a dirty directory containing `build/` or `.DS_Store`):

   ```sh
   STAGING=/path/to/okcore/build/vendor-sdk
   for plat in darwin-arm64 darwin-x86_64 linux-x86_64 linux-aarch64; do
     src="$STAGING/$plat"
     [ -f "$src/SHA256SUMS" ] || continue
     dest="third_party/okcore/$plat"
     rm -rf "$dest"
     sh "$src/bin/ok-sdk" fetch "$src" "$PWD/$dest"
     find "$dest" -type f -exec chmod 644 {} +
     chmod 755 "$dest/bin/ok-embed" "$dest/bin/ok-sdk"
     printf '%s  %s\n' "$(shasum -a 256 < "$dest/SHA256SUMS" | cut -d' ' -f1)" "$plat"
   done
   ```

   (On Linux without `shasum`, replace `shasum -a 256` with `sha256sum`.)

2. Update the per-platform `OKCORE_SDK_SUM_<PLATFORM>` pins in `third_party/okcore/sdk.mk` with the exact 64-hex `SHA256SUMS` digests printed above. If a platform is not yet vendored, leave its pin empty.

3. Check that Git tracks every required file (including `lib/libokcore.a`), preserves `100755` on `bin/ok-embed` and `bin/ok-sdk`, and includes no spurious files:

   ```sh
   git status --ignored -s third_party/okcore/
   git ls-files --stage third_party/okcore/ | grep -E 'bin/ok-(embed|sdk)$'
   ```

4. Update `OKCORE_SDK_VERSION`, the expected file set in `test_bundle.sh` (`WANT_FILES`, and the version check) if the SDK layout or version changed, then run the bundle checks and the isolated temp-clone + negative tamper verification suite (never touches live state or the workspace's Git history):

   ```sh
   make native-sdk-check
   ```

   `make native-sdk-check` runs `test_bundle.sh` (fails closed: an unpinned manifest is never acted on and no host SDK file is compiled or run after any failed check; all four bundles: version, HOST, pin, exact manifest and modes, cross-platform identical portable files, ELF/Mach-O targets and macOS 11.0 minimum, glibc <= 2.28, `ok_http_*` and `ok_front_*` symbols in every `libokcore.a`; on the host, `tests/http_host.c` against `lib/libokcore.a` and `src/ok_web.c` + `src/ok_http_head.h`, plus `ok-sdk vendor-http`/`vendor-check`) and then `test_sdk.sh` (git tracking/modes, standalone clone `make native`/`make build`, precedence, overrides, and the negative tamper tests).

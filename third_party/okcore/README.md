# Vendored OkCore 0.5.0 SDKs

This directory stores full, uncompressed prebuilt OkCore **0.5.0** SDKs directly in Git (not Git LFS, not submodules) so a fresh standalone clone of OKDisk can run `make build` and `make native` offline without a sibling `../okcore` checkout or manual SDK fetch.

## Layout

```text
third_party/okcore/
  sdk.mk              # tracked per-platform SHA256SUMS pins and trusted override allowlist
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

All four vendored platforms (`darwin-arm64`, `darwin-x86_64`, `linux-x86_64`, `linux-aarch64`) are built from OkCore **0.5.0** (commit `4c4dd84`), with their exact `SHA256SUMS` digests pinned in `third_party/okcore/sdk.mk`:

| Platform | `SHA256SUMS` digest |
| --- | --- |
| `darwin-arm64` | `e6dd8ea42e1647cffd193f3ba6a88b50f8ef52e188b7e88ca38c88a16eb63eb5` |
| `darwin-x86_64` | `d0ef84ef2611ecfb9b52cf828aed63b8e776053b5146215d29efe44f89cf879a` |
| `linux-x86_64` | `788436bac54d8b624ce2143c0da87664f2229f5e67123abca5c18f21a0485577` |
| `linux-aarch64` | `5c6087d5eb121e87baab5fcaa8de4be92db18cea8e5619884c370cec31d1d937` |

- **`linux-x86_64` and `linux-aarch64`**: cross-built from `4c4dd84` with **Zig `cc` 0.14.1** targeting **`gnu.2.28` (glibc)** — **not musl**. They require a glibc >= 2.28 Linux host (such as Debian 10+, Ubuntu 20.04+, or RHEL/Rocky/Alma 8+); musl systems (such as Alpine) are not covered by the vendored Linux SDKs and should use an explicit `OKCORE_SDK` + `NATIVE_SDK_SUMS` override. Build settings, for reproducibility (`<arch>` is `x86_64` or `aarch64`):

  ```sh
  CC='zig cc -target <arch>-linux-gnu.2.28'
  AR='zig ar'
  CFLAGS='-O2 -g0'
  LDFLAGS='-s'
  CPPFLAGS='-include linux/sockios.h'   # required: SIOCOUTQ stream tracking with these headers
  ```

- **`darwin-arm64` and `darwin-x86_64`**: built from `4c4dd84` with **Apple clang 21**, `-mmacosx-version-min=11.0` (every `lib/libokcore.a` object and `bin/ok-embed` carry macOS minimum 11.0; checked by `test_bundle.sh`).

## What is new in 0.5.0

0.5.0 keeps `ok/ok.h` and `ok/jobs.h` unchanged apart from the version macros, and adds the **embeddable sans-I/O HTTP API**: `include/ok/http.h` plus `src/ok_web.c` (C11, no OS headers, no threads; `ok_http_*`). Its functions are also compiled into `lib/libokcore.a`, and `bin/ok-sdk` gains `vendor-http` / `vendor-check` for projects that copy just the pair. OKDisk does not call the new API yet; `test_bundle.sh` proves the host can compile, link (via `lib/libokcore.a` and via `src/ok_web.c` alone) and use it.

## SDK resolution & verification order

`native/native.mk` resolves the SDK strictly in this order:

1. Explicit `NATIVE_SDK=/abs/path` override (if non-empty)
2. Explicit `OKCORE_SDK=/abs/path` override (if non-empty)
3. In-tree vendored SDK at `third_party/okcore/<os>-<arch>` for the detected host (`uname -sm`)

It **never** falls back to a stale `build/okcore-<version>` directory (`0.5.0` or the previous `0.4.2`) or a sibling `../okcore/build/sdk` checkout.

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

When updating one or more platforms from a clean OkCore staging directory (for example `STAGING=/path/to/okcore/build/vendor-sdk`):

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

   `make native-sdk-check` runs `test_bundle.sh` (fails closed: an unpinned manifest is never acted on and no host SDK file is compiled or run after any failed check; all four bundles: version, HOST, pin, exact manifest and modes, cross-platform identical portable files, ELF/Mach-O targets and macOS 11.0 minimum, glibc <= 2.28, `ok_http_*` symbols in every `libokcore.a`; on the host, `tests/http_host.c` against `lib/libokcore.a` and `src/ok_web.c`, plus `ok-sdk vendor-http`/`vendor-check`) and then `test_sdk.sh` (git tracking/modes, standalone clone `make native`/`make build`, precedence, overrides, and the negative tamper tests).

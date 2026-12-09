# OKDisk macOS app icon

`render-icon.m` is the editable vector source for the Finder/Get Info icon of `OKDisk Server.app`. It draws the charcoal/amber squircle and the Server external drive using Core Graphics. At 16 and 32 pixels, it simplifies fine details and strengthens the glyph. The monochrome menu bar template is separate and lives in `macos/MenuStatus.m`.

From the repository root, `make build-macos-server` (or `make build-macos`) regenerates the Server app's icon. `bundle.sh` uses Apple Clang and Image I/O to render PNGs at 1x and 2x for 16, 32, 128, 256 and 512 points, then uses `iconutil` to assemble the `.icns` before signing. No generated art needs to be checked in and no extra tools are required beyond the macOS build toolchain.

To verify the built bundle without launching it, run `bash macos/tests/bundle-icons.sh` from the repository root (or pass the bundle's parent directory as the first argument). The test checks plist identity and icon references, unpacks the `.icns`, validates the size and alpha of every representation, and verifies the signature.

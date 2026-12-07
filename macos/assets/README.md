# OKDisk macOS app icons

`render-icon.m` is the editable vector source for both Finder/Get Info icons. It draws the shared charcoal/amber squircle, the Client laptop and the Server external drive using Core Graphics. At 16 and 32 pixels, it simplifies fine details and strengthens the glyphs. The monochrome menu bar templates are separate and live in `macos/MenuStatus.m`.

From the repository root, `make build-macos-client` or `make build-macos-server` regenerates only the requested app's icon. `make build-macos` builds both. `bundle.sh` uses Apple Clang and Image I/O to render PNGs at 1x and 2x for 16, 32, 128, 256 and 512 points, then uses `iconutil` to assemble the `.icns` before signing. No generated art needs to be checked in and no extra tools are required beyond the macOS build toolchain.

To verify both built bundles without launching them, run `bash macos/tests/bundle-icons.sh` from the repository root (or pass the bundles' parent directory as the first argument). The test checks plist identities and icon references, unpacks each `.icns`, validates the size and alpha of every representation, compares the roles' art, and verifies both signatures.

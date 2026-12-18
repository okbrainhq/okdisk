#!/bin/bash
# Assemble the locally signed OKDisk Server.app bundle.
# Usage:
#   bundle.sh Server OUTPUT_DIR EXECUTABLE_DIR HELPER DAEMON_BINARY
set -euo pipefail
if [[ $# != 5 ]]; then
    echo 'usage: bundle.sh Server OUTPUT_DIR EXECUTABLE_DIR HELPER DAEMON_BINARY' >&2
    exit 2
fi
role=$1
out=$2
executables=$3
helper=$4
daemon_bin=$5
case "$role" in
    Server) suffix=server; helper_name=okdiskctl ;;
    *) echo "Unknown app role: $role" >&2; exit 2 ;;
esac
name="OKDisk $role"
executable="OKDisk$role"
icon="$executable.icns"
assets="$(cd "$(dirname "$0")/assets" && pwd)"
mkdir -p "$out"
app="$out/$name.app"
staging=$(mktemp -d "$out/.okdisk-$suffix.XXXXXXXX")
trap 'rm -rf "$staging"' EXIT
tmp="$staging/$name.app"
contents="$tmp/Contents"
mkdir -p "$contents"/{MacOS,Helpers,Resources}
# Generate the Server icon, including every AppKit scale, before signing.
iconset="$staging/$executable.iconset"
mkdir "$iconset"
xcrun clang -fobjc-arc -O2 -Wall -Wextra -Werror -mmacosx-version-min=11.0 \
    -framework Foundation -framework CoreGraphics -framework ImageIO \
    "$assets/render-icon.m" -o "$staging/render-icon"
"$staging/render-icon" "$role" "$iconset"
/usr/bin/iconutil -c icns -o "$contents/Resources/$icon" "$iconset"
install -m 755 "$executables/$executable" "$contents/MacOS/$executable"
install -m 755 "$helper" "$contents/Helpers/$helper_name"
install -m 755 "$daemon_bin" "$contents/Helpers/okdisk-native"
bundle_id=org.okdisk.v2.$suffix
cat > "$contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
    <key>CFBundleExecutable</key><string>$executable</string>
    <key>CFBundleIdentifier</key><string>$bundle_id</string>
    <key>CFBundleName</key><string>$name</string>
    <key>CFBundleDisplayName</key><string>$name</string>
    <key>CFBundleIconFile</key><string>$icon</string>
    <key>CFBundlePackageType</key><string>APPL</string>
    <key>CFBundleShortVersionString</key><string>2.0</string>
    <key>CFBundleVersion</key><string>2</string>
    <key>LSMinimumSystemVersion</key><string>11.0</string>
    <key>LSUIElement</key><true/>
</dict></plist>
PLIST
/usr/bin/codesign --force --sign - --timestamp=none "$contents/Helpers/$helper_name"
/usr/bin/codesign --force --sign - --timestamp=none "$contents/Helpers/okdisk-native"
/usr/bin/codesign --force --sign - --timestamp=none "$tmp"
/usr/bin/plutil -lint "$contents/Info.plist"
/usr/bin/codesign --verify --strict "$contents/Helpers/$helper_name"
/usr/bin/codesign --verify --strict "$contents/Helpers/okdisk-native"
/usr/bin/codesign --verify --deep --strict "$tmp"
# Don't discard the previous build until its replacement passes signing/verification.
rm -rf "$app"
mv "$tmp" "$app"
printf 'Built %s\n' "$app"

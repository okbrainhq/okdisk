#!/bin/bash
# Assemble one locally signed .app. Inputs are previously built executables.
set -euo pipefail
if [[ $# < 4 || $# > 5 ]]; then
    echo 'usage: bundle.sh Server|Client OUTPUT_DIR EXECUTABLE_DIR HELPER [DAEMON_SOURCE]' >&2
    exit 2
fi
role=$1
out=$2
executables=$3
helper=$4
daemon_source=${5:-}
case "$role" in
    Server) suffix=server; helper_name=okdiskctl; [[ $# == 5 ]] || exit 2 ;;
    Client) suffix=client; helper_name=okdisk-client; [[ $# == 4 ]] || exit 2 ;;
    *) echo "Unknown app role: $role" >&2; exit 2 ;;
esac
name="OKDisk $role"
executable="OKDisk$role"
icon="$executable.icns"
assets="$(cd "$(dirname "$0")/assets" && pwd)"
native_helper=
if [[ $role == Server && $(basename "$helper") == okdiskctl ]]; then
    native_helper=$(/bin/bash "$assets/../../linux/build-native-dav.sh" "$(dirname "$helper")")
fi
mkdir -p "$out"
app="$out/$name.app"
staging=$(mktemp -d "$out/.okdisk-$suffix.XXXXXXXX")
trap 'rm -rf "$staging"' EXIT
tmp="$staging/$name.app"
contents="$tmp/Contents"
mkdir -p "$contents"/{MacOS,Helpers,Resources}
# Generate just this role's icon, including every AppKit scale, before signing.
iconset="$staging/$executable.iconset"
mkdir "$iconset"
xcrun clang -fobjc-arc -O2 -Wall -Wextra -Werror -mmacosx-version-min=11.0 \
    -framework Foundation -framework CoreGraphics -framework ImageIO \
    "$assets/render-icon.m" -o "$staging/render-icon"
"$staging/render-icon" "$role" "$iconset"
/usr/bin/iconutil -c icns -o "$contents/Resources/$icon" "$iconset"
install -m 755 "$executables/$executable" "$contents/MacOS/$executable"
install -m 755 "$helper" "$contents/Helpers/$helper_name"
if [[ $role == Server ]]; then
    mkdir -p "$contents/Resources/service/okdisk_service/static"
    install -m 644 "$daemon_source/okdiskd.py" "$contents/Resources/service/"
    install -m 644 "$daemon_source"/okdisk_service/*.py "$contents/Resources/service/okdisk_service/"
    install -m 644 "$daemon_source"/okdisk_service/static/* "$contents/Resources/service/okdisk_service/static/"
    # Vendored WebDAV stack (WsgiDAV + cheroot) used by the network share.
    if [[ -d "$daemon_source/vendor" ]]; then
        /usr/bin/ditto "$daemon_source/vendor" "$contents/Resources/service/vendor"
    fi
fi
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
if [[ -n $native_helper ]]; then
    install -m 755 "$native_helper" "$contents/Helpers/okdisk-dav"
    /usr/bin/codesign --force --sign - --timestamp=none "$contents/Helpers/okdisk-dav"
fi
/usr/bin/codesign --force --sign - --timestamp=none "$tmp"
/usr/bin/plutil -lint "$contents/Info.plist"
/usr/bin/codesign --verify --deep --strict "$tmp"
# Don't discard the previous build until its replacement passes signing/verification.
rm -rf "$app"
mv "$tmp" "$app"
printf 'Built %s\n' "$app"

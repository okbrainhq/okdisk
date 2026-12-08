#!/bin/bash
# Assemble one locally signed .app. Inputs are previously built executables.
set -euo pipefail
if [[ $# != 5 ]]; then
    echo 'usage: bundle.sh Server|Client OUTPUT_DIR EXECUTABLE_DIR HELPER DAEMON_SOURCE_OR_EXTENSION_STAGE' >&2
    exit 2
fi
role=$1
out=$2
executables=$3
helper=$4
extra=$5
case "$role" in
    Server) suffix=server ;;
    Client) suffix=client ;;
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
# Generate just this role's icon, including every AppKit scale, before signing.
iconset="$staging/$executable.iconset"
mkdir "$iconset"
xcrun clang -fobjc-arc -O2 -Wall -Wextra -Werror -mmacosx-version-min=11.0 \
    -framework Foundation -framework CoreGraphics -framework ImageIO \
    "$assets/render-icon.m" -o "$staging/render-icon"
"$staging/render-icon" "$role" "$iconset"
/usr/bin/iconutil -c icns -o "$contents/Resources/$icon" "$iconset"
install -m 755 "$executables/$executable" "$contents/MacOS/$executable"
if [[ $role == Server ]]; then
    install -m 755 "$helper" "$contents/Helpers/okdiskctl"
    mkdir -p "$contents/Resources/service/okdisk_service/static"
    install -m 644 "$extra/okdiskd.py" "$contents/Resources/service/"
    install -m 644 "$extra"/okdisk_service/*.py "$contents/Resources/service/okdisk_service/"
    install -m 644 "$extra"/okdisk_service/static/* "$contents/Resources/service/okdisk_service/static/"
else
    install -m 755 "$helper" "$contents/Helpers/okdisk-client"
    shopt -s nullglob
    extensions=("$extra"/*.appex)
    [[ ${#extensions[@]} == 1 && -d ${extensions[0]} && ! -L ${extensions[0]} ]] || {
        echo 'Expected exactly one source-built FSKit .appex in the extension staging directory.' >&2; exit 1;
    }
    mkdir "$contents/PlugIns"
    extension="$contents/PlugIns/$(basename "${extensions[0]}")"
    /usr/bin/ditto "${extensions[0]}" "$extension"
    metadata="$extension/Contents/Info.plist"
    /usr/bin/plutil -lint "$metadata"
    read_meta() { /usr/libexec/PlistBuddy -c "Print :$1" "$metadata"; }
    [[ $(read_meta EXAppExtensionAttributes:EXExtensionPointIdentifier) == com.apple.fskit.fsmodule ]] || {
        echo 'Staged extension is not an FSKit module.' >&2; exit 1;
    }
    default_id=org.okdisk.v2.client
    bundle_id=${OKDISK_CLIENT_BUNDLE_ID:-$default_id}
    embedded_id=$(read_meta CFBundleIdentifier)
    [[ $bundle_id =~ ^[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+$ && $embedded_id == "$default_id".* ]] || {
        echo 'Extension bundle identifier must be prefixed by the default Client bundle identifier.' >&2; exit 1;
    }
    if [[ $bundle_id != "$default_id" ]]; then
        /usr/bin/plutil -replace CFBundleIdentifier -string "$bundle_id${embedded_id#"$default_id"}" "$metadata"
    fi
fi
bundle_id=${bundle_id:-org.okdisk.v2.$suffix}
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
if [[ $role == Client ]]; then
    /usr/bin/plutil -insert OKDiskSigningMode -string "${OKDISK_SIGN_MODE:-adhoc}" "$contents/Info.plist"
    /bin/bash "$(dirname "$0")/sign-client.sh" "$tmp" "$extension" "$staging"
else
    /usr/bin/codesign --force --sign - --timestamp=none "$contents/Helpers/okdiskctl"
    /usr/bin/codesign --force --sign - --timestamp=none "$tmp"
fi
/usr/bin/plutil -lint "$contents/Info.plist"
/usr/bin/codesign --verify --deep --strict "$tmp"
# Don't discard the previous build until its replacement passes signing/verification.
rm -rf "$app"
mv "$tmp" "$app"
printf 'Built %s\n' "$app"

#!/bin/bash
# Static package checks: never execute the bundle or its helpers.
set -euo pipefail
out=${1:-build}
scratch=$(mktemp -d "${TMPDIR:-/tmp}/okdisk-icons.XXXXXXXX")
trap 'rm -rf "$scratch"' EXIT
fail() { printf '%s\n' "$*" >&2; exit 1; }

check_key() {
    local actual
    actual=$(/usr/libexec/PlistBuddy -c "Print :$1" "$plist")
    [[ $actual == "$2" ]] || fail "$plist: $1 is '$actual', expected '$2'"
}

role=Server
suffix=server
app="$out/OKDisk $role.app"
plist="$app/Contents/Info.plist"
icon="OKDisk$role.icns"
/usr/bin/plutil -lint "$plist"
check_key CFBundleIdentifier "org.okdisk.v2.$suffix"
check_key CFBundleExecutable "OKDisk$role"
check_key CFBundleName "OKDisk $role"
check_key CFBundleDisplayName "OKDisk $role"
check_key CFBundlePackageType APPL
check_key LSUIElement true
check_key CFBundleIconFile "$icon"
resource="$app/Contents/Resources/$icon"
resources=("$app"/Contents/Resources/*.icns)
[[ ${#resources[@]} == 1 && ${resources[0]} == "$resource" && -s $resource ]] ||
    fail "$app: expected only $icon"
/usr/bin/codesign --verify --deep --strict "$app"
/usr/bin/iconutil -c iconset -o "$scratch/$role.iconset" "$resource"

for size in 16 32 128 256 512; do
    for scale in 1 2; do
        variant="icon_${size}x${size}"
        [[ $scale == 1 ]] || variant+=@2x
        variant+=.png
        pixels=$((size * scale))
        file="$scratch/$role.iconset/$variant"
        info=$(/usr/bin/sips -g pixelWidth -g pixelHeight -g hasAlpha "$file")
        [[ $info == *"pixelWidth: $pixels"$'\n'* &&
           $info == *"pixelHeight: $pixels"$'\n'* && $info == *"hasAlpha: yes" ]] ||
            fail "$file: expected ${pixels}x${pixels} with alpha"
    done
done
printf 'Signed Server bundle has valid icons at all 10 logical size/scale variants.\n'

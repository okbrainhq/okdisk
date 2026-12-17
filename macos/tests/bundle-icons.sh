#!/bin/bash
# Static package checks: never execute the bundle or its helpers.
set -euo pipefail
out=${1:-build}
backend=${2:-both}
scratch=$(mktemp -d "${TMPDIR:-/tmp}/okdisk-icons.XXXXXXXX")
trap 'rm -rf "$scratch"' EXIT
fail() { printf '%s\n' "$*" >&2; exit 1; }

check_key() {
    local actual
    actual=$(/usr/libexec/PlistBuddy -c "Print :$1" "$plist")
    [[ $actual == "$2" ]] || fail "$plist: $1 is '$actual', expected '$2'"
}

check_helper_links() {
    local bin=$1
    local libs
    libs=$(/usr/bin/otool -L "$bin")
    printf '%s\n' "$libs" | awk 'NR > 1 { seen++; if ($1 !~ /^\/usr\/lib\// && $1 !~ /^\/System\/Library\//) { print "Non-system dylib:", $1 > "/dev/stderr"; bad = 1 } } END { if (!seen) { print "otool -L returned no dylibs" > "/dev/stderr"; bad = 1 } exit bad }' ||
        fail "$bin: links against non-system dylibs"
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

helpers_dir="$app/Contents/Helpers"
case "$backend" in
    both) expected_helpers=(okdisk-native okdiskctl okdiskd) ;;
    go)   expected_helpers=(okdiskctl okdiskd) ;;
    c)    expected_helpers=(okdisk-native okdiskctl) ;;
    *)    fail "Unknown backend expectation: $backend" ;;
esac
actual_helpers=()
while IFS= read -r entry; do
    actual_helpers+=("$entry")
done < <(LC_ALL=C ls -1 "$helpers_dir" | LC_ALL=C sort)
[[ "${actual_helpers[*]}" == "${expected_helpers[*]}" ]] ||
    fail "$app: Helpers has '${actual_helpers[*]}', expected '${expected_helpers[*]}'"
for h in "${expected_helpers[@]}"; do
    hp="$helpers_dir/$h"
    [[ -f "$hp" && ! -L "$hp" && -x "$hp" ]] || fail "$hp: expected regular executable helper"
    /usr/bin/codesign --verify --strict "$hp"
    check_helper_links "$hp"
done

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
printf 'Signed Server bundle (%s) has valid helpers, system-only links, and icons at all 10 logical size/scale variants.\n' "$backend"

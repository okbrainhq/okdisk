#!/bin/bash
# Builds the read-only OKDisk-owned FSKit prototype from repository sources.
# Embed the output into OKDisk Client.app/Contents/PlugIns, then sign the host.
# The prototype is not a replacement for a production read/write filesystem.
set -euo pipefail
umask 022

usage() {
    printf '%s\n' 'usage: build.sh --compile-only OUTPUT_DIR' \
        '       build.sh --sign CERT_SHA1 APPEX_PROFILE OUTPUT_DIR' >&2
    exit 2
}
case ${1-} in
    --compile-only) [[ $# == 2 ]] || usage; out=$2 ;;
    --sign) [[ $# == 4 ]] || usage; out=$4 ;;
    *) usage ;;
esac

here=$(cd "$(dirname "$0")" && pwd -P)
engine="$here/../../client/fuse/engine"
exe=OKDiskFilesystem
mkdir -p "$out"
out=$(cd "$out" && pwd -P)
final="$out/$exe.appex"
if [[ -e $final || -L $final ]]; then
    printf 'Refusing to replace existing bundle: %s\n' "$final" >&2
    exit 1
fi
scratch=$(mktemp -d "$out/.okdisk-fskit.XXXXXXXX")
trap 'rm -rf "$scratch"' EXIT
bundle="$scratch/$exe.appex"
contents="$bundle/Contents"
mkdir -p "$contents/MacOS"
cp "$here/Info.plist" "$contents/Info.plist"
/usr/bin/plutil -lint "$contents/Info.plist"

if [[ $1 == --sign ]]; then
    cp "$3" "$contents/embedded.provisionprofile"
    bundle_id=$(/usr/bin/plutil -extract CFBundleIdentifier raw -o - "$contents/Info.plist")
    "$here/preflight.sh" --signing "$2" "$contents/embedded.provisionprofile" "$bundle_id"
fi

sdk=$(xcrun --sdk macosx --show-sdk-path)
arch=$(uname -m)
target="$arch-apple-macosx26.4"
flags=(-target "$target" -isysroot "$sdk" -fapplication-extension -O2 -Wall -Wextra -Werror -I"$engine")
for src in "$engine/engine.c" "$engine/http.c" "$here/session.c"; do
    xcrun --sdk macosx clang "${flags[@]}" -std=c11 -D_DARWIN_C_SOURCE -Wpedantic \
        -c "$src" -o "$scratch/$(basename "$src" .c).o"
done
xcrun --sdk macosx clang "${flags[@]}" -fobjc-arc -Wno-unused-parameter \
    -c "$here/Module.m" -o "$scratch/Module.o"
xcrun --sdk macosx swiftc -target "$target" -sdk "$sdk" -module-cache-path "$scratch/ModuleCache" \
    -application-extension -warnings-as-errors -parse-as-library -O \
    -module-name OKDiskFilesystem -import-objc-header "$here/Module.h" \
    "$here/Extension.swift" "$scratch/Module.o" "$scratch/session.o" "$scratch/engine.o" "$scratch/http.o" \
    -framework FSKit -framework Foundation -framework CoreFoundation -lcurl -o "$contents/MacOS/$exe"

if [[ $1 == --sign ]]; then
    /usr/bin/security cms -D -i "$contents/embedded.provisionprofile" -o "$scratch/profile.plist"
    team=$(/usr/bin/plutil -extract TeamIdentifier.0 raw -o - "$scratch/profile.plist")
    entitlements="$scratch/entitlements.plist"
    /usr/bin/plutil -create xml1 "$entitlements"
    /usr/libexec/PlistBuddy -c "Add :com.apple.application-identifier string $team.$bundle_id" \
        -c "Add :com.apple.developer.team-identifier string $team" \
        -c 'Add :com.apple.developer.fskit.fsmodule bool true' \
        -c 'Add :com.apple.security.app-sandbox bool true' \
        -c 'Add :com.apple.security.files.user-selected.read-only bool true' \
        -c 'Add :com.apple.security.network.client bool true' "$entitlements"
    /usr/bin/codesign --sign "$2" --options runtime --entitlements "$entitlements" "$bundle"
else
    # No restricted entitlement in the compile-only artifact; it cannot activate.
    /usr/bin/plutil -insert OKDiskFSKitCompileOnly -bool YES "$contents/Info.plist"
    /usr/bin/codesign --sign - --timestamp=none "$bundle"
fi
/usr/bin/codesign --verify --strict "$bundle"
mv "$bundle" "$final"
printf 'Built %s (%s; not activation-tested).\n' "$final" "$1"

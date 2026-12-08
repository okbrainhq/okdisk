#!/bin/bash
# Build-only FSKit checks, private session tests, and direct ObjC/C callback integration. Does not
# register, enable, mount, or eject anything. No persistent test state.
set -euo pipefail
umask 077
here=$(cd "$(dirname "$0")" && pwd -P)
root=$(cd "$here/../.." && pwd -P)
scratch=$(mktemp -d "${TMPDIR:-/tmp}/okdisk-fskit-tests.XXXXXXXX")
trap 'rm -rf "$scratch"' EXIT

"$here/preflight.sh" --sdk-only
status=0
"$here/preflight.sh" --signing - "$scratch/unused.provisionprofile" org.okdisk.test.filesystem \
    >"$scratch/adhoc.log" 2>&1 || status=$?
if [[ $status != 1 ]] || ! grep -q 'provide the SHA-1 identifier of an Apple code-signing identity' "$scratch/adhoc.log"; then
    printf '%s\n' 'Expected a fail-closed diagnostic for ad-hoc signing.' >&2
    cat "$scratch/adhoc.log" >&2
    exit 1
fi

"$here/build.sh" --compile-only "$scratch"
bundle="$scratch/OKDiskFilesystem.appex"
/usr/bin/codesign --verify --strict "$bundle"
[[ $(/usr/bin/plutil -extract OKDiskFSKitCompileOnly raw -o - "$bundle/Contents/Info.plist") == true ]]
! /usr/bin/plutil -extract OKDiskFSKitPrototype raw -o - "$bundle/Contents/Info.plist" >/dev/null 2>&1
/usr/bin/otool -L "$bundle/Contents/MacOS/OKDiskFilesystem" | /usr/bin/awk '
    NR > 1 && $1 !~ /^\/System\/Library\/Frameworks\// && $1 !~ /^\/usr\/lib\// { bad = 1 }
    END { exit bad }'

engine="$root/client/fuse/engine"
flags=(-std=c11 -D_DARWIN_C_SOURCE -Wall -Wextra -Wpedantic -Werror -O2 -I"$engine")
xcrun --sdk macosx clang "${flags[@]}" "$here/test_session.c" "$here/session.c" "$engine/http.c" \
    -lcurl -framework Foundation -framework CoreFoundation -lobjc -o "$scratch/session-test"
"$scratch/session-test" "$(cd "$scratch" && pwd -P)"
xcrun --sdk macosx clang -std=c11 -D_DARWIN_C_SOURCE -Wall -Wextra -Wpedantic -Werror -O2 \
    -I"$engine" "$engine/tests/callbacks.c" "$engine/engine.c" "$engine/http.c" \
    -lcurl -framework Foundation -framework CoreFoundation -lobjc -o "$scratch/callbacks"
for src in "$engine/engine.c" "$engine/http.c" "$here/session.c"; do
    xcrun --sdk macosx clang "${flags[@]}" -mmacosx-version-min=26.4 \
        -c "$src" -o "$scratch/$(basename "$src" .c).o"
done
xcrun --sdk macosx clang -mmacosx-version-min=26.4 -fobjc-arc -Wall -Wextra -Werror -Wno-unused-parameter \
    -I"$engine" "$here/test_volume.m" "$here/Module.m" "$scratch/engine.o" "$scratch/http.o" "$scratch/session.o" \
    -framework FSKit -framework Foundation -framework CoreFoundation -lcurl -o "$scratch/volume-test"
make -C "$root" -f linux/core.mk BUILD="$scratch/core" -s core
python3 -I "$engine/tests/test_callbacks.py" "$scratch/callbacks" "$scratch/core/okdiskctl" "$root/linux/service"
python3 -I "$here/test_volume.py" "$scratch/volume-test" "$scratch/core/okdiskctl" "$root/linux/service" "$scratch"
printf '%s\n' 'FSKit build, private session and direct ObjC/C callback tests passed; no extension activation or mount was tested.'

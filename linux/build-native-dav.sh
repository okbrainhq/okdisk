#!/bin/bash
# Shared optional native build for the Linux archive and macOS Server bundle.
# stdout is empty when skipped, or the path of the freshly built helper.
set -euo pipefail
[[ $# == 1 ]] || { echo 'usage: build-native-dav.sh BUILD_DIR' >&2; exit 2; }
root=$(cd "$(dirname "$0")/.." && pwd)
build=$1
case "$build" in /*) ;; *) build="$PWD/$build" ;; esac
mode=${OKDISK_PACKAGE_NATIVE_DAV:-auto}
case "$mode" in
    off) exit 0 ;;
    auto|required) ;;
    *) echo 'OKDISK_PACKAGE_NATIVE_DAV must be auto, required, or off' >&2; exit 2 ;;
esac

unavailable() {
    echo "Native DAV not packaged: $1" >&2
    if [[ $mode == required ]]; then exit 1; fi
    exit 0
}

probe=$(mktemp -d "${TMPDIR:-/tmp}/okdisk-expat.XXXXXXXX")
trap 'rm -rf "$probe"' EXIT
# Probe the header AND linker, not pkg-config (which is not needed on macOS).
# CC and flags are trusted builder inputs; allow a compiler wrapper and flags.
if ! printf '%s\n' '#include <expat.h>' 'int main(void) { return XML_ExpatVersion() == 0; }' |
    ${CC:-cc} ${CPPFLAGS:-} ${EXTRA_CFLAGS:-} -x c - ${LDFLAGS:-} -lexpat -o "$probe/expat" >"$probe/log" 2>&1; then
    if [[ $mode == required ]]; then cat "$probe/log" >&2; fi
    unavailable 'Expat headers/library not linkable (Linux: install libexpat1-dev or expat-devel; macOS: use the Apple SDK)'
fi
# v2 can contain the read-only prototype without the managed transport/store.
# Do not bundle that prototype (or a stale helper) as a managed backend.
if [[ ! -f "$root/linux/native-dav/store.c" ]] || ! grep -q -- '--listen-fd' "$root/linux/native-dav/main.c"; then
    unavailable 'managed native DAV sources are not present in this checkout'
fi
# Do not hide compilation errors on builders with the sources and dependencies.
make_build=${build#"$root"/}  # keep in-tree paths relative for Make's target rules
"${MAKE:-make}" -C "$root" native-dav BUILD="$make_build" >&2
[[ -x "$build/okdisk-dav" ]] || { echo 'native-dav did not produce an executable' >&2; exit 1; }
if [[ $(uname -s) == Darwin ]]; then
    # Ship against the OS's Expat rather than embedding a builder-local dylib path.
    if ! otool -L "$build/okdisk-dav" | awk 'NR > 1 && index($1, "libexpat") && $1 !~ /^\/usr\/lib\// { bad = 1 } END { exit bad }'; then
        echo 'Native DAV must link against system Expat (macOS SDK), not a builder-local dylib' >&2
        exit 1
    fi
fi
printf '%s\n' "$build/okdisk-dav"

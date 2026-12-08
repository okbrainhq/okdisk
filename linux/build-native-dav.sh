#!/bin/bash
# Shared native build for development, the Linux archive and the macOS Server bundle.
# stdout is empty when skipped, or the path of the freshly built helper.
set -euo pipefail
[[ $# == 1 ]] || { echo 'usage: build-native-dav.sh BUILD_DIR' >&2; exit 2; }
root=$(cd "$(dirname "$0")/.." && pwd)
build=$1
case "$build" in /*) ;; *) build="$PWD/$build" ;; esac
mode=${OKDISK_PACKAGE_NATIVE_DAV:-required}
case "$mode" in
    off) exit 0 ;;
    auto|required) ;; # Legacy auto now also requires the default helper.
    *) echo 'OKDISK_PACKAGE_NATIVE_DAV must be auto, required, or off' >&2; exit 2 ;;
esac

unavailable() {
    echo "Cannot build the default native WebDAV engine: $1" >&2
    echo 'For an intentional Python-only build, set OKDISK_PACKAGE_NATIVE_DAV=off and select python in Sharing.' >&2
    exit 1
}

probe=$(mktemp -d "${TMPDIR:-/tmp}/okdisk-expat.XXXXXXXX")
trap 'rm -rf "$probe"' EXIT
# Probe the header AND linker, not pkg-config (which is not needed on macOS).
# CC and flags are trusted builder inputs; allow a compiler wrapper and flags.
if ! printf '%s\n' '#include <expat.h>' 'int main(void) { return XML_ExpatVersion() == 0; }' |
    ${CC:-cc} ${CPPFLAGS:-} ${EXTRA_CFLAGS:-} -x c - ${LDFLAGS:-} -lexpat -o "$probe/expat" >"$probe/log" 2>&1; then
    cat "$probe/log" >&2
    unavailable 'Expat headers/library not linkable (Linux: install libexpat1-dev or expat-devel; macOS: use the Apple SDK)'
fi
# v2 can contain the read-only prototype without the managed transport/store.
# Do not bundle that prototype (or a stale helper) as a managed backend.
if [[ ! -f "$root/linux/native-dav/store.c" ]] || ! grep -q -- '--listen-fd' "$root/linux/native-dav/main.c"; then
    unavailable 'managed native DAV sources are not present in this checkout'
fi
# Do not hide compilation errors on builders with the sources and dependencies.
make_build=${build#"$root"/}  # keep in-tree paths relative for Make's target rules
"${MAKE:-make}" -C "$root" native-dav BUILD="$make_build" >&2 || unavailable 'native-dav build failed'
[[ -x "$build/okdisk-dav" ]] || unavailable 'native-dav did not produce an executable'
if [[ $(uname -s) == Darwin ]]; then
    # Ship against the OS's Expat rather than embedding a builder-local dylib path.
    if ! otool -L "$build/okdisk-dav" | awk 'NR > 1 && index($1, "libexpat") && $1 !~ /^\/usr\/lib\// { bad = 1 } END { exit bad }'; then
        unavailable 'macOS requires system Expat (Apple SDK), not a builder-local dylib'
    fi
fi
printf '%s\n' "$build/okdisk-dav"

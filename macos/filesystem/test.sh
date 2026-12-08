#!/bin/bash
# Build-only FSKit checks and direct C-engine integration tests. Does not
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

engine="$root/client/fuse/engine"
xcrun --sdk macosx clang -std=c11 -D_DARWIN_C_SOURCE -Wall -Wextra -Wpedantic -Werror -O2 \
    -I"$engine" "$engine/tests/callbacks.c" "$engine/engine.c" "$engine/http.c" \
    -lcurl -framework Foundation -framework CoreFoundation -lobjc -o "$scratch/callbacks"
make -C "$root" -f linux/core.mk BUILD="$scratch/core" -s core
python3 -I "$engine/tests/test_callbacks.py" "$scratch/callbacks" "$scratch/core/okdiskctl" "$root/linux/service"
printf '%s\n' 'FSKit API and direct-engine tests passed; no extension activation or mount was tested.'

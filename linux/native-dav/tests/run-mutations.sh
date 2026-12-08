#!/bin/sh
# Standalone test; run from the repo root. Only a freshly created scratch state is used.
set -eu
scratch=$(mktemp -d "${TMPDIR:-/tmp}/nd-mutations.XXXXXXXX")
trap 'rm -rf "$scratch"' EXIT
trap 'exit 1' HUP INT TERM
export OKDISK_ALLOW_ROOT=1
make -s -f linux/core.mk BUILD="$scratch/build" core
case $(uname -s) in
    Darwin) platform=-D_DARWIN_C_SOURCE ;;
    *) platform='-D_GNU_SOURCE -D_FILE_OFFSET_BITS=64' ;;
esac
# Use the real store. Keep only the HTTP and metadata fixtures and let the
# test interpose the mutation stream calls for its corruption checks.
src=linux/native-dav
cp "$src"/mutations.[ch] "$scratch/"
compile() {
    ${CC:-cc} $platform ${TEST_CFLAGS:-} -std=c11 -Wall -Wextra -Wshadow -Wformat=2 -Werror \
        -I"$scratch" -I"$src/tests/mutations-fixtures" -I"$src" -Ilinux/core -Ilinux/include "$@"
}
compile -Dnd_open=nd_test_open -Dnd_close=nd_test_close -c "$scratch/mutations.c" -o "$scratch/mutations.o"
compile "$src/tests/mutations_test.c" "$src/store.c" "$scratch/mutations.o" \
    "$scratch/build/libokdisk.a" -lsqlite3 -lpthread -o "$scratch/test"
export ND_TEST_REAL_CTL="$scratch/build/okdiskctl"
cat > "$scratch/guarded-fixture" <<'WORKER'
#!/bin/sh
if [ "$3" = move ] && [ "$6" = "${ND_TEST_FAIL_PUBLISH:-/}" ]; then
    printf '%s\n' '{"ok":false,"error":"unavailable"}'
    exit 1
fi
if [ "$3" = put-if-absent ] && [ "$5" = "${ND_TEST_BAD_PUT_REPORT:-/}" ]; then
    printf '%s\n' '{"ok":true,"size":0,"sha256":"wrong"}'
    exit 0
fi
if [ "$3" = folder-create ] && [ "$5" = "${ND_TEST_LARGE_REPLY:-/}" ]; then
    # A large response is drained, not treated as success and never sent to the client.
    dd if=/dev/zero bs=4096 count=32 2>/dev/null
    exit 0
fi
exec "$ND_TEST_REAL_CTL" "$@"
WORKER
# move argv is --state STATE move DIR FROM TO; other op fixtures use $5 (path).
chmod 700 "$scratch/guarded-fixture"
mkdir "$scratch/state" "$scratch/replica" "$scratch/replica2" "$scratch/tmp"
TMPDIR="$scratch/tmp" "$scratch/test" "$scratch/state" "$scratch/replica" \
    "$scratch/guarded-fixture" "$scratch" "$scratch/replica2"

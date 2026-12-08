#!/bin/sh
# From repository root: sh linux/tests/native_dav_store_test.sh
set -eu
umask 077
make -f linux/core.mk core
work=$(mktemp -d "${TMPDIR:-/tmp}/nd-store-test.XXXXXX")
trap 'rm -rf "$work"' EXIT
mkdir "$work/tmp" "$work/media"
export OKDISK_ALLOW_ROOT=1 TMPDIR="$work/tmp"
cli() { build/okdiskctl --state "$work/state" "$@"; }
cli register "$work/media" >/dev/null
id=$(cli mkdir 'Docs & More' 1 | sed -n 's/.*"id":"\([a-f0-9]*\)".*/\1/p')
test "${#id}" -eq 32
cli folder-create "$id" nested '493:-1:1700000001000000000' >/dev/null
printf abcdef > "$work/source"
cli create-with-attrs "$id" 'nested/small & odd' "$work/source" '420:-1:1700000000123456789' >/dev/null
dd if=/dev/zero of="$work/large" bs=65536 count=32 2>/dev/null
printf qrst | dd of="$work/large" bs=1 seek=65534 conv=notrunc 2>/dev/null
cli put "$id" 'nested/large' "$work/large" >/dev/null
: > "$work/empty"
cli put "$id" 'nested/empty' "$work/empty" >/dev/null
cli setattrs "$id" nested folder '-1:-1:1700000001000000000' '' >/dev/null
# File really has a core index; don't mistake whole-object hashing for an indexed seek.
test -n "$(find "$work/state" -name '*.tree' -print)"
build_test() { "${CC:-cc}" ${TEST_CFLAGS:-} "$@" -std=c11 -O2 -g -Wall -Wextra -Werror -Ilinux/include -Ilinux/native-dav \
    linux/tests/native_dav_store_test.c linux/native-dav/store.c build/libokdisk.a -lsqlite3 -lpthread -o "$work/test"; }
build_test -DND_JOB_SECONDS=1 -DND_MAX_CHILDREN=2
"$work/test" "$work/state" "$id" "$work/source" "$work/media" limits
build_test
"$work/test" "$work/state" "$id" "$work/source" "$work/media"

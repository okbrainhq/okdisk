#!/bin/sh
set -eu
src=linux/native-dav
build=$(mktemp -d)
trap 'rm -rf "$build"' EXIT HUP INT TERM
# CFLAGS intentionally word-split to support multiple compiler options.
${CC:-cc} ${CFLAGS:-} -std=c11 -Wall -Wextra -Werror -pedantic \
    -I"$src" -I"${ND_HTTP_INCLUDE:-$src}" -I"${ND_MUTATIONS_INCLUDE:-$src}" \
    "$src/nd_meta.c" "$src/tests/meta_test.c" -lexpat -pthread -o "$build/meta-test"
"$build/meta-test"

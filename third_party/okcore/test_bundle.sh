#!/bin/sh
# third_party/okcore/test_bundle.sh - content checks for all four vendored OkCore SDKs plus a
# host link/use test of the embeddable HTTP API (part of make native-sdk-check).
#
# For every bundled platform (darwin-arm64, darwin-x86_64, linux-x86_64, linux-aarch64), without
# executing anything from a non-host SDK:
#   - VERSION, OK_VERSION (ok.h) and OK_HTTP_VERSION (http.h) equal OKCORE_SDK_VERSION in sdk.mk;
#   - HOST names the platform; the SHA256SUMS digest equals its OKCORE_SDK_SUM_* pin;
#   - SHA256SUMS lists exactly the expected file set (incl. include/ok/front.h,
#     include/ok/http.h, src/ok_http_head.h, src/ok_web.c), every hash matches, nothing
#     unlisted or symlinked is present, modes are 0755/0644;
#   - the portable files (headers, src/ok_http_head.h, src/ok_web.c, web/, examples/, bin/ok-sdk)
#     are identical on all platforms;
#   - bin/ok-embed and every lib/libokcore.a object member target the platform (ELF machine, or
#     Mach-O CPU + macOS minimum 11.0); Linux ok-embed needs at most GLIBC_2.28;
#   - lib/libokcore.a defines every ok_http_* function declared in include/ok/http.h and every
#     ok_front_* function declared in include/ok/front.h.
# A platform whose SHA256SUMS digest is not pinned gets no manifest-based checks at all, and the
# host steps below run only if every check above passed (fail closed: no SDK file is compiled,
# linked or executed otherwise).
# On the host SDK only: tests/http_host.c is compiled and run against lib/libokcore.a (with
# ok/ok.h and ok/front.h) and against src/ok_web.c + src/ok_http_head.h alone; `ok-sdk
# vendor-http` / `vendor-check` round-trip into a temp dir (and reject edited ok_web.c or
# ok_http_head.h); a deliberately broken ok_web.c must fail http_host.
#
# Reads the tree only; every build product lives in one mktemp -d directory removed on exit.
#   SDK_ROOT=/abs/third_party/okcore   check another tree (default: this script's directory)
#   KEEP_TMP=1                         keep the temporary directory
set -eu

HERE=$(cd "$(dirname "$0")" && pwd -P)
ROOT=${SDK_ROOT:-$HERE}
CC=${CC:-cc}
MAKE=${MAKE:-make}
if command -v sha256sum >/dev/null 2>&1; then SHA256="sha256sum"; else SHA256="shasum -a 256"; fi

PASS=0
FAIL=0
ok() { PASS=$((PASS + 1)); printf 'ok   %s\n' "$*"; }
bad() { FAIL=$((FAIL + 1)); printf 'FAIL %s\n' "$*" >&2; }
check() { desc=$1; shift; if "$@"; then ok "$desc"; else bad "$desc"; fi; }

TMP_RAW=$(mktemp -d "${TMPDIR:-/tmp}/okdisk-sdk-bundle.XXXXXX")
TMP=$(cd "$TMP_RAW" && pwd -P)
cleanup() { if [ "${KEEP_TMP:-0}" = 1 ]; then echo "test_bundle: kept $TMP" >&2; else rm -rf "$TMP"; fi; }
trap cleanup EXIT INT TERM HUP

hash_file() { $SHA256 < "$1" | cut -d' ' -f1; }
mk_var() { printf 'include %s/sdk.mk\nprint:\n\t@echo $(%s)\n' "$ROOT" "$1" | $MAKE -s -f - print; }

WANT_VERSION=$(mk_var OKCORE_SDK_VERSION)
PLATFORMS=$(mk_var OKCORE_SDK_PLATFORMS)
check "sdk.mk: OKCORE_SDK_VERSION is 0.6.0" test "$WANT_VERSION" = 0.6.0
check "sdk.mk: four bundled platforms" test "$PLATFORMS" = "darwin-arm64 darwin-x86_64 linux-x86_64 linux-aarch64"

# The exact 0.6.0 manifest file set (sorted), identical for every platform.
WANT_FILES='HOST
LICENSE
Makefile
README.md
VERSION
bin/ok-compare.mjs
bin/ok-embed
bin/ok-sdk
examples/hello/app.css
examples/hello/app.js
examples/hello/index.html
examples/hello/main.c
include/ok/front.h
include/ok/http.h
include/ok/jobs.h
include/ok/ok.h
lib/libokcore.a
src/ok_http_head.h
src/ok_web.c
web/live.css
web/live.js
web/ok.css
web/ok.js'
PORTABLE='LICENSE bin/ok-compare.mjs bin/ok-sdk examples/hello/app.css examples/hello/app.js
examples/hello/index.html examples/hello/main.c include/ok/front.h include/ok/http.h
include/ok/jobs.h include/ok/ok.h src/ok_http_head.h src/ok_web.c
web/live.css web/live.js web/ok.css web/ok.js'

INSPECT="$TMP/sdk_inspect"
$CC -std=c11 -D_POSIX_C_SOURCE=200809L -O2 -Wall -Wextra -o "$INSPECT" "$HERE/tests/sdk_inspect.c"

mode_of() { ls -ld "$1" | cut -c1-10; }

# max GLIBC_2.x symbol version referenced by an ELF file must be <= 2.28.
glibc_ok() {
  LC_ALL=C grep -ao 'GLIBC_2\.[0-9][0-9.]*' "$1" | sort -u | awk -F. '
    { maj = $2 + 0; if (maj > 28) bad = 1; n++ } END { exit (bad || n == 0) }'
}

REF=""
for plat in $PLATFORMS; do
  d="$ROOT/$plat"
  case "$plat" in
    darwin-arm64)  pvar=OKCORE_SDK_SUM_DARWIN_ARM64;  host="Darwin arm64";  expect=macho-arm64:11.0 ;;
    darwin-x86_64) pvar=OKCORE_SDK_SUM_DARWIN_X86_64; host="Darwin x86_64"; expect=macho-x86_64:11.0 ;;
    linux-x86_64)  pvar=OKCORE_SDK_SUM_LINUX_X86_64;  host="Linux x86_64";  expect=elf-x86_64 ;;
    linux-aarch64) pvar=OKCORE_SDK_SUM_LINUX_AARCH64; host="Linux aarch64"; expect=elf-aarch64 ;;
    *) bad "$plat: unknown platform in OKCORE_SDK_PLATFORMS"; continue ;;
  esac
  if [ ! -f "$d/SHA256SUMS" ]; then bad "$plat: not bundled ($d/SHA256SUMS missing)"; continue; fi
  # The pin comes first: a manifest whose digest is not pinned is never read or acted on.
  pin=$(mk_var "$pvar")
  if [ -z "$pin" ] || [ "$(hash_file "$d/SHA256SUMS")" != "$pin" ]; then
    bad "$plat: SHA256SUMS digest does not equal sdk.mk $pvar (manifest not trusted; its checks skipped)"
    continue
  fi
  ok "$plat: SHA256SUMS digest equals sdk.mk $pvar"
  check "$plat: VERSION is $WANT_VERSION" test "$(cat "$d/VERSION")" = "$WANT_VERSION"
  check "$plat: HOST is $host" test "$(cat "$d/HOST")" = "$host"
  check "$plat: SHA256SUMS lists exactly the 0.6.0 file set (incl. front.h, http.h, src/ok_http_head.h, src/ok_web.c)" \
    test "$(awk '{ print $2 }' "$d/SHA256SUMS" | LC_ALL=C sort)" = "$WANT_FILES"
  check "$plat: SHA256SUMS lines are '<64 hex>  path', sorted" \
    awk 'length($1) != 64 || $1 !~ /^[0-9a-f]+$/ || $0 != $1 "  " $2 || (NR > 1 && $2 <= prev) { bad = 1 } { prev = $2 } END { exit bad }' "$d/SHA256SUMS"
  check "$plat: every file hash matches" sh -c 'cd "$1" && '"$SHA256"' -c SHA256SUMS >/dev/null' sh "$d"
  check "$plat: no unlisted files, directories' only content is the manifest" \
    test "$(cd "$d" && find . -type f ! -path ./SHA256SUMS | sed 's|^\./||' | LC_ALL=C sort)" = "$WANT_FILES"
  check "$plat: no symlinks" test -z "$(find "$d" -type l)"
  modes_ok=1
  while IFS= read -r rel; do
    case "$rel" in bin/ok-embed|bin/ok-sdk) want=-rwxr-xr-x ;; *) want=-rw-r--r-- ;; esac
    [ "$(mode_of "$d/$rel")" = "$want" ] || { modes_ok=0; echo "  $plat/$rel is $(mode_of "$d/$rel"), want $want" >&2; }
  done <<EOF
$WANT_FILES
EOF
  check "$plat: bin/ok-embed, bin/ok-sdk 0755; every other file 0644" test "$modes_ok" = 1
  check "$plat: ok.h OK_VERSION is $WANT_VERSION" grep -q "^#define OK_VERSION \"$WANT_VERSION\"" "$d/include/ok/ok.h"
  check "$plat: http.h OK_HTTP_VERSION is $WANT_VERSION" grep -q "^#define OK_HTTP_VERSION \"$WANT_VERSION\"" "$d/include/ok/http.h"
  check "$plat: bin/ok-embed and lib/libokcore.a objects target $expect" \
    sh -c '"$1" "$2" "$3/bin/ok-embed" "$3/lib/libokcore.a" >/dev/null' sh "$INSPECT" "$expect" "$d"
  case "$plat" in linux-*)
    check "$plat: bin/ok-embed needs at most GLIBC_2.28" glibc_ok "$d/bin/ok-embed" ;;
  esac
  missing=""
  for fn in $(sed -n 's/^[a-z].*[ *]\(ok_http_[a-z_]*\)(.*/\1/p' "$d/include/ok/http.h" | sort -u); do
    LC_ALL=C grep -aq "$fn" "$d/lib/libokcore.a" || missing="$missing $fn"
  done
  check "$plat: lib/libokcore.a defines every ok_http_* function in http.h${missing:+ (missing:$missing)}" test -z "$missing"
  missing_front=""
  for fn in $(sed -n 's/^[a-zA-Z_].*[ *]\(ok_front_[a-z0-9_]*\)(.*/\1/p' "$d/include/ok/front.h" | sort -u); do
    LC_ALL=C grep -aq "$fn" "$d/lib/libokcore.a" || missing_front="$missing_front $fn"
  done
  check "$plat: lib/libokcore.a defines every ok_front_* function in front.h${missing_front:+ (missing:$missing_front)}" test -z "$missing_front"
  if [ -z "$REF" ]; then
    REF=$plat
  else
    diffs=""
    for rel in $PORTABLE; do cmp -s "$ROOT/$REF/$rel" "$d/$rel" || diffs="$diffs $rel"; done
    check "$plat: portable files identical to $REF${diffs:+ (differ:$diffs)}" test -z "$diffs"
  fi
done

# ---- host: link and use the HTTP API ----
case "$(uname -sm)" in
  "Darwin arm64")  HP=darwin-arm64 ;;
  "Darwin x86_64") HP=darwin-x86_64 ;;
  "Linux x86_64")  HP=linux-x86_64 ;;
  "Linux aarch64") HP=linux-aarch64 ;;
  *) HP="" ;;
esac
if [ "$FAIL" != 0 ]; then
  # Fail closed: nothing from an SDK tree that failed any check above is compiled, linked or run.
  bad "host ${HP:-$(uname -sm)}: refusing to compile, link or run SDK sources, libs or scripts: $FAIL verification check(s) failed above"
elif [ -z "$HP" ] || [ ! -f "$ROOT/$HP/SHA256SUMS" ]; then
  echo "test_bundle: SKIP host HTTP link tests (no bundled SDK for $(uname -sm))" >&2
else
  S="$ROOT/$HP"
  WEB="$TMP/web"
  mkdir -p "$WEB"
  printf '<h1>hi</h1>\n' > "$WEB/index.html"
  printf 'console.log(1);\n' > "$WEB/app.js"
  CF="-std=c11 -D_POSIX_C_SOURCE=200809L -O2 -Wall -Wextra -Wpedantic -Werror"
  # shellcheck disable=SC2086
  check "host $HP: http_host.c compiles with ok/ok.h + ok/http.h + ok/front.h and links lib/libokcore.a only" \
    $CC $CF -DHTTP_HOST_WITH_OK_H -I"$S/include" -o "$TMP/http_lib" "$HERE/tests/http_host.c" "$S/lib/libokcore.a" -pthread
  check "host $HP: HTTP API via lib/libokcore.a serves routes, files, rules, upgrades" \
    sh -c '"$1" "$2" >/dev/null' sh "$TMP/http_lib" "$WEB"
  # shellcheck disable=SC2086
  check "host $HP: http_host.c builds against the sans-I/O files (http.h + src/ok_web.c + src/ok_http_head.h, no lib)" \
    $CC $CF -I"$S/include" -o "$TMP/http_src" "$HERE/tests/http_host.c" "$S/src/ok_web.c"
  check "host $HP: HTTP API via src/ok_web.c passes the same checks" \
    sh -c '"$1" "$2" >/dev/null' sh "$TMP/http_src" "$WEB"

  V="$TMP/vendored"
  check "host $HP: ok-sdk vendor-http copies the verified embeddable HTTP files" \
    sh -c 'sh "$1/bin/ok-sdk" vendor-http "$1" "$2" >/dev/null' sh "$S" "$V"
  check "host $HP: vendored copy is http.h + ok_web.c + ok_http_head.h + LICENSE + VERSION $WANT_VERSION" \
    sh -c '[ "$(cat "$1/VERSION")" = "$2" ] && cmp -s "$1/include/ok/http.h" "$3/include/ok/http.h" && cmp -s "$1/src/ok_web.c" "$3/src/ok_web.c" && cmp -s "$1/src/ok_http_head.h" "$3/src/ok_http_head.h" && cmp -s "$1/LICENSE" "$3/LICENSE"' \
    sh "$V" "$WANT_VERSION" "$S"
  check "host $HP: ok-sdk vendor-check accepts the vendored copy" \
    sh -c 'sh "$1/bin/ok-sdk" vendor-check "$2" >/dev/null' sh "$S" "$V"
  # shellcheck disable=SC2086
  check "host $HP: http_host.c builds and passes against the vendored copy" \
    sh -c '$1 $2 -I"$3/include" -o "$4" "$5" "$3/src/ok_web.c" && "$4" "$6" >/dev/null' \
    sh "$CC" "$CF" "$V" "$TMP/http_vend" "$HERE/tests/http_host.c" "$WEB"
  cp "$V/src/ok_web.c" "$TMP/ok_web.c.orig"
  printf '/* local edit */\n' >> "$V/src/ok_web.c"
  if sh "$S/bin/ok-sdk" vendor-check "$V" >/dev/null 2>&1; then
    bad "host $HP: ok-sdk vendor-check unexpectedly accepted an edited ok_web.c"
  else
    ok "host $HP: ok-sdk vendor-check rejects an edited ok_web.c"
  fi
  if sh "$S/bin/ok-sdk" vendor-http "$S" "$V" >/dev/null 2>&1; then
    bad "host $HP: vendor-http unexpectedly overwrote a locally edited ok_web.c without FORCE=1"
  else
    ok "host $HP: vendor-http refuses to overwrite a locally edited ok_web.c without FORCE=1"
  fi
  cp "$TMP/ok_web.c.orig" "$V/src/ok_web.c"
  cp "$V/src/ok_http_head.h" "$TMP/ok_http_head.h.orig"
  printf '/* local edit */\n' >> "$V/src/ok_http_head.h"
  if sh "$S/bin/ok-sdk" vendor-check "$V" >/dev/null 2>&1; then
    bad "host $HP: ok-sdk vendor-check unexpectedly accepted an edited ok_http_head.h"
  else
    ok "host $HP: ok-sdk vendor-check rejects an edited ok_http_head.h"
  fi
  if sh "$S/bin/ok-sdk" vendor-http "$S" "$V" >/dev/null 2>&1; then
    bad "host $HP: vendor-http unexpectedly overwrote a locally edited ok_http_head.h without FORCE=1"
  else
    ok "host $HP: vendor-http refuses to overwrite a locally edited ok_http_head.h without FORCE=1"
  fi

  # The test must be able to fail: a copy of ok_web.c that drops X-Frame-Options must not pass.
  BROKEN="$TMP/broken"
  mkdir -p "$BROKEN"
  cp "$S/src/ok_http_head.h" "$BROKEN/ok_http_head.h"
  sed 's/X-Frame-Options: DENY/X-Frame-Options: SAMEORIGIN/' "$S/src/ok_web.c" > "$BROKEN/ok_web.c"
  if cmp -s "$S/src/ok_web.c" "$BROKEN/ok_web.c"; then
    bad "host $HP: could not build the broken ok_web.c mutant (pattern not found)"
  else
    # shellcheck disable=SC2086
    $CC $CF -I"$S/include" -o "$TMP/http_broken" "$HERE/tests/http_host.c" "$BROKEN/ok_web.c"
    if "$TMP/http_broken" "$WEB" >/dev/null 2>&1; then
      bad "host $HP: http_host did not detect a broken ok_web.c (X-Frame-Options mutant)"
    else
      ok "host $HP: http_host detects a broken ok_web.c (X-Frame-Options mutant)"
    fi
  fi
fi

echo "test_bundle: $PASS passed, $FAIL failed (OkCore $WANT_VERSION; host ${HP:-none})"
[ "$FAIL" = 0 ]

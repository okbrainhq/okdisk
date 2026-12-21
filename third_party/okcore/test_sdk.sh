#!/bin/sh
# third_party/okcore/test_sdk.sh - isolated temp-git-clone & negative tamper verification
# for vendored OkCore SDK builds (make native-sdk-check; version from third_party/okcore/sdk.mk).
# Content/version/HTTP-API checks of all four bundles live in test_bundle.sh (also run here
# inside a fresh core.autocrlf=true clone).
#
# Never modifies the workspace, never creates commits in the workspace, never installs
# anything, and never touches live state. All git snapshots, clones, builds and tamper
# mutations happen inside a single mktemp -d directory removed on exit.
#
# Optional environment variables:
#   TEST_FIXTURE_SDK=/abs/path   When the host's in-tree SDK is not yet vendored in the
#                                workspace, populate ONLY the isolated temp snapshot from
#                                this verified SDK so full standalone clone & tamper tests
#                                can still run without touching the workspace.
#   KEEP_TMP=1                   Keep the temporary directory on exit for inspection.
set -eu

REPO=$(cd "$(dirname "$0")/../.." && pwd -P)
cd "$REPO"

if command -v sha256sum >/dev/null 2>&1; then
  SHA256="sha256sum"
else
  SHA256="shasum -a 256"
fi

HOST_OS=$(uname -s)
HOST_ARCH=$(uname -m)
HOST_SM="$HOST_OS $HOST_ARCH"
case "$HOST_SM" in
  "Darwin arm64")  HOST_PLAT=darwin-arm64;  PIN_VAR=OKCORE_SDK_SUM_DARWIN_ARM64 ;;
  "Darwin x86_64") HOST_PLAT=darwin-x86_64; PIN_VAR=OKCORE_SDK_SUM_DARWIN_X86_64 ;;
  "Linux x86_64")  HOST_PLAT=linux-x86_64;  PIN_VAR=OKCORE_SDK_SUM_LINUX_X86_64 ;;
  "Linux aarch64") HOST_PLAT=linux-aarch64; PIN_VAR=OKCORE_SDK_SUM_LINUX_AARCH64 ;;
  *) echo "test_sdk: unsupported test host $HOST_SM" >&2; exit 2 ;;
esac

MAKE=${MAKE:-make}
SDK_VERSION=$(printf 'include %s/third_party/okcore/sdk.mk\nprint:\n\t@echo $(OKCORE_SDK_VERSION)\n' "$REPO" | $MAKE -s -f - print)
[ -n "$SDK_VERSION" ] || { echo "test_sdk: no OKCORE_SDK_VERSION in third_party/okcore/sdk.mk" >&2; exit 2; }
# Stale SDK copies that must never be used: the current version's and previous versions.
STALE_VERSIONS="$SDK_VERSION"
for prev in 0.5.0 0.4.2 0.2.0; do
  [ "$SDK_VERSION" = "$prev" ] || STALE_VERSIONS="$STALE_VERSIONS $prev"
done
PASS=0
FAIL=0
ok() { PASS=$((PASS + 1)); printf 'ok   %s\n' "$*"; }
bad() { FAIL=$((FAIL + 1)); printf 'FAIL %s\n' "$*" >&2; }
check() { desc=$1; shift; if "$@"; then ok "$desc"; else bad "$desc"; fi; }

TMP_RAW=$(mktemp -d "${TMPDIR:-/tmp}/okdisk-sdk-test.XXXXXX")
TMP=$(cd "$TMP_RAW" && pwd -P)
cleanup() {
  if [ "${KEEP_TMP:-0}" = 1 ]; then
    printf 'test_sdk: kept temp dir %s\n' "$TMP" >&2
  else
    rm -rf "$TMP"
  fi
}
trap cleanup EXIT INT TERM HUP

hash_file() {
  $SHA256 < "$1" | cut -d' ' -f1
}

# Copy strictly the manifest files from SRC SDK into DEST (no stray files, exact modes).
copy_sdk_manifest() {
  src=$1 dest=$2
  mkdir -p "$dest"
  cp "$src/SHA256SUMS" "$dest/SHA256SUMS"
  while read -r _ rel; do
    [ -n "$rel" ] || continue
    case "$rel" in */*) mkdir -p "$dest/${rel%/*}" ;; esac
    cp "$src/$rel" "$dest/$rel"
  done < "$src/SHA256SUMS"
  find "$dest" -type f -exec chmod 644 {} +
  chmod 755 "$dest/bin/ok-embed" "$dest/bin/ok-sdk"
}

# Build a clean isolated git snapshot of the workspace (never touching $REPO/.git).
SNAP="$TMP/snapshot"
BARE="$TMP/origin.git"
mkdir -p "$SNAP"
tar -C "$REPO" \
  --exclude='./.git' \
  --exclude='./.okbrain' \
  --exclude='./build' \
  --exclude='./var' \
  --exclude='./.DS_Store' \
  -cf - . | tar -C "$SNAP" -xf -

HAS_HOST_SDK=0
USED_FIXTURE=0
if [ -f "$SNAP/third_party/okcore/$HOST_PLAT/include/ok/jobs.h" ]; then
  HAS_HOST_SDK=1
elif [ -n "${TEST_FIXTURE_SDK:-}" ]; then
  [ -f "$TEST_FIXTURE_SDK/SHA256SUMS" ] || { echo "test_sdk: TEST_FIXTURE_SDK missing SHA256SUMS: $TEST_FIXTURE_SDK" >&2; exit 2; }
  copy_sdk_manifest "$TEST_FIXTURE_SDK" "$SNAP/third_party/okcore/$HOST_PLAT"
  FIX_SUM=$(hash_file "$SNAP/third_party/okcore/$HOST_PLAT/SHA256SUMS")
  awk -v k="$PIN_VAR" -v v="$FIX_SUM" '
    $1 == k && $2 == ":=" { print k " := " v; next }
    { print }
  ' "$SNAP/third_party/okcore/sdk.mk" > "$SNAP/third_party/okcore/sdk.mk.tmp"
  mv -f "$SNAP/third_party/okcore/sdk.mk.tmp" "$SNAP/third_party/okcore/sdk.mk"
  HAS_HOST_SDK=1
  USED_FIXTURE=1
fi

# 1. Verify .gitignore un-ignores third_party/okcore/**/*.a and bin/* despite a hostile global gitignore.
EX="$TMP/hostile-excludes"
printf '*.a\nlib/\nbin/\n.DS_Store\n' > "$EX"

git -C "$SNAP" init -q
git -C "$SNAP" config user.email "sdk-test@example.invalid"
git -C "$SNAP" config user.name "SDK Test"
git -C "$SNAP" config core.excludesFile "$EX"

# Drop accidental spurious files that MUST stay ignored by .gitignore.
for plat in darwin-arm64 darwin-x86_64 linux-x86_64 linux-aarch64; do
  [ -d "$SNAP/third_party/okcore/$plat" ] || continue
  touch "$SNAP/third_party/okcore/$plat/.DS_Store"
  mkdir -p "$SNAP/third_party/okcore/$plat/build"
  touch "$SNAP/third_party/okcore/$plat/build/spurious"
done

git -C "$SNAP" add -A
git -C "$SNAP" commit -q -m "isolated sdk test snapshot"
git clone -q --bare "$SNAP" "$BARE"

# 2. Clone into an isolated directory with NO sibling ../okcore, plus a separate
#    core.autocrlf=true clone to prove .gitattributes (-text) protects exact SDK bytes.
ISO="$TMP/isolated"
CLONE="$ISO/okdisk"
CLONE_CRLF="$TMP/clone-autocrlf"
mkdir -p "$ISO"
git clone -q "$BARE" "$CLONE"
git clone -q -c core.autocrlf=true "$BARE" "$CLONE_CRLF"

check "isolated clone has no sibling ../okcore" test ! -e "$ISO/okcore"

# Check .gitattributes on vendored paths.
ATTR_SUMS=$(git -C "$CLONE" check-attr text -- "third_party/okcore/$HOST_PLAT/SHA256SUMS")
ATTR_LIB=$(git -C "$CLONE" check-attr text -- "third_party/okcore/$HOST_PLAT/lib/libokcore.a")
check ".gitattributes sets -text on SHA256SUMS" sh -c 'case "$1" in *": text: unset") exit 0;; *) exit 1;; esac' sh "$ATTR_SUMS"
check ".gitattributes sets -text on libokcore.a" sh -c 'case "$1" in *": text: unset") exit 0;; *) exit 1;; esac' sh "$ATTR_LIB"

# Check every vendored platform present in the clone for git modes, exact bytes, no spurious files, HOST, and pin match.
for plat in darwin-arm64 darwin-x86_64 linux-x86_64 linux-aarch64; do
  pdir="$CLONE/third_party/okcore/$plat"
  pdir_crlf="$CLONE_CRLF/third_party/okcore/$plat"
  [ -d "$pdir" ] || continue
  case "$plat" in
    darwin-arm64)  pvar=OKCORE_SDK_SUM_DARWIN_ARM64;  want_host="Darwin arm64";  want_os=Darwin; want_arch=arm64 ;;
    darwin-x86_64) pvar=OKCORE_SDK_SUM_DARWIN_X86_64; want_host="Darwin x86_64"; want_os=Darwin; want_arch=x86_64 ;;
    linux-x86_64)  pvar=OKCORE_SDK_SUM_LINUX_X86_64;  want_host="Linux x86_64";  want_os=Linux;  want_arch=x86_64 ;;
    linux-aarch64) pvar=OKCORE_SDK_SUM_LINUX_AARCH64; want_host="Linux aarch64"; want_os=Linux;  want_arch=aarch64 ;;
  esac
  check "$plat: lib/libokcore.a tracked despite hostile *.a/lib/ global gitignore" \
    git -C "$CLONE" ls-files --error-unmatch "third_party/okcore/$plat/lib/libokcore.a" >/dev/null 2>&1
  check "$plat: .DS_Store not tracked" \
    sh -c '! git -C "$1" ls-files --error-unmatch "$2" >/dev/null 2>&1' sh "$CLONE" "third_party/okcore/$plat/.DS_Store"
  check "$plat: build/ not tracked" \
    sh -c '! git -C "$1" ls-files "$2" | grep -q .' sh "$CLONE" "third_party/okcore/$plat/build"
  check "$plat: bin/ok-embed has git mode 100755" \
    sh -c 'git -C "$1" ls-files --stage "$2" | grep -q "^100755 "' sh "$CLONE" "third_party/okcore/$plat/bin/ok-embed"
  check "$plat: bin/ok-sdk has git mode 100755" \
    sh -c 'git -C "$1" ls-files --stage "$2" | grep -q "^100755 "' sh "$CLONE" "third_party/okcore/$plat/bin/ok-sdk"
  check "$plat: all other SDK files have git mode 100644" \
    sh -c '! git -C "$1" ls-files --stage "$2" | grep -vE "bin/ok-(embed|sdk)$" | grep -qv "^100644 "' sh "$CLONE" "third_party/okcore/$plat"
  check "$plat: bin/ok-embed and bin/ok-sdk executable after clone" \
    sh -c '[ -x "$1/bin/ok-embed" ] && [ -x "$1/bin/ok-sdk" ]' sh "$pdir"
  check "$plat: HOST matches $want_host" \
    test "$(cat "$pdir/HOST")" = "$want_host"
  check "$plat: SHA256SUMS verifies byte-for-byte after autocrlf=true clone" \
    sh -c '(cd "$1" && '"$SHA256"' -c SHA256SUMS >/dev/null)' sh "$pdir_crlf"
  check "$plat: ok-sdk verify passes (all required files, no unlisted/spurious files)" \
    sh "$pdir/bin/ok-sdk" verify "$pdir" >/dev/null
  # Check tracked digest in sdk.mk matches SHA256SUMS.
  pinned=$(awk -v k="$pvar" '$1 == k && $2 == ":=" { print $3 }' "$CLONE/third_party/okcore/sdk.mk")
  actual=$(hash_file "$pdir/SHA256SUMS")
  check "$plat: third_party/okcore/sdk.mk pins exact SHA256SUMS digest" test -n "$pinned" -a "$pinned" = "$actual"
  # Check native/native.mk platform selector for this host tuple (without executing non-host binaries).
  sel_bin="$TMP/sel-uname-$plat"
  mkdir -p "$sel_bin"
  cat > "$sel_bin/uname" <<EOF
#!/bin/sh
case "\$*" in
  -s) echo "$want_os" ;;
  -m) echo "$want_arch" ;;
  -sm|-ms) echo "$want_host" ;;
  *) /usr/bin/uname "\$@" ;;
esac
EOF
  chmod 755 "$sel_bin/uname"
  sel_out=$(PATH="$sel_bin:$PATH" env -u OKCORE_SDK -u NATIVE_SDK -u NATIVE_SDK_SUMS -u BACKEND \
    sh -c 'printf "include native/native.mk\nprint-sel:\n\t@printf \"%%s|%%s|%%s\\\\n\" \"\$(NATIVE_SDK_PLATFORM)\" \"\$(NATIVE_SDK_EFFECTIVE)\" \"\$(NATIVE_SDK_SUMS)\"\n" | "$1" -s -C "$2" -f - print-sel' \
    sh "$MAKE" "$CLONE")
  want_sel="$plat|$(cd "$pdir" && pwd -P)|$actual"
  check "$plat: native.mk selector resolves in-tree path and pinned digest for $want_host" \
    test "$sel_out" = "$want_sel"
  pilot_sel=$(PATH="$sel_bin:$PATH" env -u OKCORE_SDK -u NATIVE_SDK -u NATIVE_SDK_SUMS -u BACKEND \
    sh -c 'printf "include pilot/pilot.mk\nprint-sel:\n\t@printf \"%%s|%%s|%%s\\\\n\" \"\$(OKCORE_SDK_PLATFORM)\" \"\$(OKCORE_SDK_EFFECTIVE)\" \"\$(NATIVE_SDK_SUMS)\"\n" | "$1" -s -C "$2" -f - print-sel' \
    sh "$MAKE" "$CLONE")
  check "$plat: pilot.mk selector resolves in-tree path and pinned digest for $want_host" \
    test "$pilot_sel" = "$want_sel"
done

# Content, version and embeddable HTTP API checks for all four bundles, on fresh autocrlf=true clone bytes.
check "autocrlf=true clone: test_bundle.sh passes (all four bundles, manifests, HTTP API on host)" \
  sh -c 'sh "$1/third_party/okcore/test_bundle.sh" >"$2" 2>&1' sh "$CLONE_CRLF" "$TMP/bundle-crlf.log"

# Helper to run make with a clean SDK environment (no OKCORE_SDK, NATIVE_SDK, NATIVE_SDK_SUMS, BACKEND).
clean_make() {
  dir=$1; shift
  env -u OKCORE_SDK -u NATIVE_SDK -u NATIVE_SDK_SUMS -u BACKEND \
    GOPROXY=off GOTOOLCHAIN=local \
    $MAKE -C "$dir" "$@"
}

# 3. Unknown host platform gives a helpful error.
FAKE_UNAME="$TMP/fake-uname"
mkdir -p "$FAKE_UNAME"
cat > "$FAKE_UNAME/uname" <<'EOF'
#!/bin/sh
case "$*" in
  -s) echo Linux ;;
  -m) echo riscv64 ;;
  -sm|-ms) echo "Linux riscv64" ;;
  *) /usr/bin/uname "$@" ;;
esac
EOF
chmod 755 "$FAKE_UNAME/uname"

UNK_LOG="$TMP/unknown-plat.log"
if ( PATH="$FAKE_UNAME:$PATH" clean_make "$CLONE" native BUILD="$TMP/build-unk" ) >"$UNK_LOG" 2>&1; then
  bad "unknown platform: make native unexpectedly succeeded"
else
  check "unknown platform: names host and supported platforms" \
    sh -c 'grep -q "unsupported host platform Linux riscv64" "$1" && grep -q "darwin-arm64" "$1"' sh "$UNK_LOG"
fi
UNK_PILOT_LOG="$TMP/unknown-plat-pilot.log"
if ( PATH="$FAKE_UNAME:$PATH" clean_make "$CLONE" -f pilot/pilot.mk okcore-pilot BUILD="$TMP/build-unk-pilot" ) >"$UNK_PILOT_LOG" 2>&1; then
  bad "unknown platform: pilot unexpectedly succeeded"
else
  check "unknown platform: pilot names host and supported platforms" \
    sh -c 'grep -q "unsupported host platform Linux riscv64" "$1" && grep -q "darwin-arm64" "$1"' sh "$UNK_PILOT_LOG"
fi

# 4. Prepare a clone with no host SDK (used by no-fallback test below).
CLONE_NO_SDK="$TMP/clone-no-sdk"
git clone -q "$BARE" "$CLONE_NO_SDK"
rm -rf "$CLONE_NO_SDK/third_party/okcore/$HOST_PLAT"

if [ "$HAS_HOST_SDK" != 1 ]; then
  # Verify missing in-tree SDK error is clear when no host SDK is vendored yet.
  MISS_LOG="$TMP/missing-in-tree.log"
  if clean_make "$CLONE" native BUILD="$TMP/build-miss" >"$MISS_LOG" 2>&1; then
    bad "missing in-tree SDK: make native unexpectedly succeeded"
  else
    check "missing in-tree SDK: fails with clear guidance" \
      sh -c 'grep -q "no OkCore '"$SDK_VERSION"' SDK" "$1" && grep -q "third_party/okcore/'"$HOST_PLAT"'" "$1"' sh "$MISS_LOG"
  fi
  echo "test_sdk: host SDK ($HOST_PLAT) not yet vendored in third_party/okcore/$HOST_PLAT; set TEST_FIXTURE_SDK=/abs/path to run full clone/tamper tests." >&2
  echo "test_sdk: $PASS passed, $FAIL failed (partial - host SDK pending)"
  [ "$FAIL" = 0 ] && [ "${ALLOW_MISSING_HOST_SDK:-0}" = 1 ]
  exit $?
fi

# 5. Standalone make native & make build with NO siblings and NO env overrides.
NATIVE_LOG="$TMP/standalone-native.log"
check "standalone clone: make native succeeds with no siblings/overrides" \
  sh -c 'env -u OKCORE_SDK -u NATIVE_SDK -u NATIVE_SDK_SUMS -u BACKEND "$1" -C "$2" native >"$3" 2>&1' \
  sh "$MAKE" "$CLONE" "$NATIVE_LOG"
check "standalone clone: build/okdisk-native and build/okdiskctl exist" \
  sh -c '[ -x "$1/build/okdisk-native" ] && [ -x "$1/build/okdiskctl" ]' sh "$CLONE"
EXPECTED_SDK=$(cd "$CLONE/third_party/okcore/$HOST_PLAT" && pwd -P)
USED_SDK=$(sed -n '1p' "$CLONE/build/native/build.inputs")
check "standalone clone: build.inputs records in-tree third_party/okcore/$HOST_PLAT" \
  test "$USED_SDK" = "$EXPECTED_SDK"

PILOT_LOG="$TMP/standalone-pilot.log"
check "standalone clone: make okcore-pilot succeeds with no siblings/overrides" \
  sh -c 'env -u OKCORE_SDK -u NATIVE_SDK -u NATIVE_SDK_SUMS -u BACKEND "$1" -C "$2" okcore-pilot >"$3" 2>&1' \
  sh "$MAKE" "$CLONE" "$PILOT_LOG"
check "standalone clone: build/okdisk-insights exists" \
  test -x "$CLONE/build/okdisk-insights"
check "standalone clone: pilot build.inputs records in-tree third_party/okcore/$HOST_PLAT" \
  test "$(sed -n '1p' "$CLONE/build/pilot/build.inputs")" = "$EXPECTED_SDK"

BUILD_LOG="$TMP/standalone-build.log"
check "standalone clone: make build succeeds with no siblings/overrides" \
  sh -c 'env -u OKCORE_SDK -u NATIVE_SDK -u NATIVE_SDK_SUMS -u BACKEND GOPROXY=off GOTOOLCHAIN=local "$1" -C "$2" build >"$3" 2>&1' \
  sh "$MAKE" "$CLONE" "$BUILD_LOG"
if [ "$HOST_OS" = Darwin ]; then
  APP="$CLONE/build/OKDisk Server.app"
  check "standalone clone (Darwin): OKDisk Server.app bundles okdiskctl and okdisk-native" \
    sh -c '[ -x "$1/Contents/Helpers/okdiskctl" ] && [ -x "$1/Contents/Helpers/okdisk-native" ] && [ ! -e "$1/Contents/Helpers/okdiskd" ]' sh "$APP"
  check "standalone clone (Darwin): OKDisk Server.app codesign valid" \
    codesign --verify --deep --strict "$APP" >/dev/null 2>&1
else
  check "standalone clone (Linux): build/okdisk-native exists" test -x "$CLONE/build/okdisk-native"
fi

# 6. Precedence: in-tree ALWAYS beats stale build/okcore-<version> and sibling ../okcore/build/sdk;
#    and missing in-tree NEVER falls back to stale build/okcore-<version> or sibling ../okcore/build/sdk.
for v in $STALE_VERSIONS; do
  mkdir -p "$CLONE/build/okcore-$v/include/ok"
  echo "POISON" > "$CLONE/build/okcore-$v/include/ok/jobs.h"
done
mkdir -p "$ISO/okcore/build/sdk/include/ok"
echo "POISON" > "$ISO/okcore/build/sdk/include/ok/jobs.h"
PREC_BUILD="$TMP/build-prec"
check "precedence: in-tree beats stale build/okcore-($STALE_VERSIONS) and sibling ../okcore/build/sdk" \
  sh -c 'env -u OKCORE_SDK -u NATIVE_SDK -u NATIVE_SDK_SUMS -u BACKEND "$1" -C "$2" native BUILD="$3" >"$4" 2>&1' \
  sh "$MAKE" "$CLONE" "$PREC_BUILD" "$TMP/prec.log"
check "precedence: build.inputs still points to in-tree SDK" \
  test "$(sed -n '1p' "$PREC_BUILD/native/build.inputs")" = "$EXPECTED_SDK"
check "precedence: pilot uses in-tree SDK over stale build/okcore-($STALE_VERSIONS) and sibling ../okcore/build/sdk" \
  sh -c 'env -u OKCORE_SDK -u NATIVE_SDK -u NATIVE_SDK_SUMS -u BACKEND "$1" -C "$2" okcore-pilot BUILD="$3" >"$4" 2>&1' \
  sh "$MAKE" "$CLONE" "$PREC_BUILD" "$TMP/prec-pilot.log"
check "precedence: pilot build.inputs still points to in-tree SDK" \
  test "$(sed -n '1p' "$PREC_BUILD/pilot/build.inputs")" = "$EXPECTED_SDK"
for v in $STALE_VERSIONS; do rm -rf "$CLONE/build/okcore-$v"; done
rm -rf "$ISO/okcore"

# Copy a valid SDK into sibling + stale build of $CLONE_NO_SDK; make native without override MUST fail.
NO_FB_PARENT="$TMP/no-fallback"
mkdir -p "$NO_FB_PARENT"
CLONE_NO_FB="$NO_FB_PARENT/okdisk"
git clone -q "$BARE" "$CLONE_NO_FB"
rm -rf "$CLONE_NO_FB/third_party/okcore/$HOST_PLAT"
for v in $STALE_VERSIONS; do
  copy_sdk_manifest "$CLONE/third_party/okcore/$HOST_PLAT" "$CLONE_NO_FB/build/okcore-$v"
done
copy_sdk_manifest "$CLONE/third_party/okcore/$HOST_PLAT" "$NO_FB_PARENT/okcore/build/sdk"
NO_FB_LOG="$TMP/no-fallback.log"
if clean_make "$CLONE_NO_FB" native >"$NO_FB_LOG" 2>&1; then
  bad "no-fallback: make native fell back to build/okcore-<version> or sibling ../okcore/build/sdk"
else
  check "no-fallback: refuses to fall back to stale build or sibling checkout" \
    grep -q "third_party/okcore/$HOST_PLAT" "$NO_FB_LOG"
fi
NO_FB_PILOT_LOG="$TMP/no-fallback-pilot.log"
if clean_make "$CLONE_NO_FB" okcore-pilot >"$NO_FB_PILOT_LOG" 2>&1; then
  bad "no-fallback: make okcore-pilot fell back to build/okcore-<version> or sibling ../okcore/build/sdk"
else
  check "no-fallback: pilot refuses to fall back to stale build or sibling checkout" \
    grep -q "third_party/okcore/$HOST_PLAT" "$NO_FB_PILOT_LOG"
fi

# 7. Explicit overrides (OKCORE_SDK, NATIVE_SDK, NATIVE_SDK_SUMS).
EXT_SDK="$TMP/ext-sdk"
copy_sdk_manifest "$CLONE/third_party/okcore/$HOST_PLAT" "$EXT_SDK"
EXT_SDK_REAL=$(cd "$EXT_SDK" && pwd -P)

OVR1_BUILD="$TMP/build-ovr1"
check "override: OKCORE_SDK=/abs/path builds using override" \
  sh -c 'env -u OKCORE_SDK -u NATIVE_SDK -u NATIVE_SDK_SUMS -u BACKEND "$1" -C "$2" native BUILD="$3" OKCORE_SDK="$4" >"$5" 2>&1' \
  sh "$MAKE" "$CLONE" "$OVR1_BUILD" "$EXT_SDK" "$TMP/ovr1.log"
check "override: OKCORE_SDK recorded in build.inputs" \
  test "$(sed -n '1p' "$OVR1_BUILD/native/build.inputs")" = "$EXT_SDK_REAL"

OVR2_BUILD="$TMP/build-ovr2"
check "override: NATIVE_SDK takes precedence over OKCORE_SDK" \
  sh -c 'env -u OKCORE_SDK -u NATIVE_SDK -u NATIVE_SDK_SUMS -u BACKEND "$1" -C "$2" native BUILD="$3" NATIVE_SDK="$4" OKCORE_SDK="$5" >"$6" 2>&1' \
  sh "$MAKE" "$CLONE" "$OVR2_BUILD" "$EXT_SDK" "$TMP/nonexistent-sdk" "$TMP/ovr2.log"
check "override: NATIVE_SDK recorded in build.inputs" \
  test "$(sed -n '1p' "$OVR2_BUILD/native/build.inputs")" = "$EXT_SDK_REAL"

# Modified reviewed external SDK: rejected without NATIVE_SDK_SUMS, accepted with exact NATIVE_SDK_SUMS.
REV_SDK="$TMP/reviewed-sdk"
copy_sdk_manifest "$CLONE/third_party/okcore/$HOST_PLAT" "$REV_SDK"
printf '\n# reviewed build note\n' >> "$REV_SDK/README.md"
(cd "$REV_SDK" && find . -type f ! -path ./SHA256SUMS -exec $SHA256 {} + | \
  awk '{ h = $1; p = $0; sub(/^[^ ]+ [ *]?/, "", p); sub(/^\.\//, "", p); print h "  " p }' | \
  LC_ALL=C sort -k2) > "$TMP/rev.sums" && mv -f "$TMP/rev.sums" "$REV_SDK/SHA256SUMS"
REV_SUM=$(hash_file "$REV_SDK/SHA256SUMS")

if clean_make "$CLONE" native BUILD="$TMP/build-rev-reject" OKCORE_SDK="$REV_SDK" >"$TMP/rev-reject.log" 2>&1; then
  bad "override: unpinned modified SDK unexpectedly accepted"
else
  ok "override: unpinned modified SDK rejected"
fi
if clean_make "$CLONE" native BUILD="$TMP/build-rev-empty" OKCORE_SDK="$REV_SDK" NATIVE_SDK_SUMS= >"$TMP/rev-empty.log" 2>&1; then
  bad "override: empty NATIVE_SDK_SUMS unexpectedly accepted"
else
  ok "override: empty NATIVE_SDK_SUMS rejected"
fi
check "override: reviewed SDK accepted with explicit NATIVE_SDK_SUMS" \
  sh -c 'env -u OKCORE_SDK -u NATIVE_SDK -u NATIVE_SDK_SUMS -u BACKEND "$1" -C "$2" native BUILD="$3" OKCORE_SDK="$4" NATIVE_SDK_SUMS="$5" >"$6" 2>&1' \
  sh "$MAKE" "$CLONE" "$TMP/build-rev-ok" "$REV_SDK" "$REV_SUM" "$TMP/rev-ok.log"

check "override (pilot): OKCORE_SDK=/abs/path builds using override" \
  sh -c 'env -u OKCORE_SDK -u NATIVE_SDK -u NATIVE_SDK_SUMS -u BACKEND "$1" -C "$2" okcore-pilot BUILD="$3" OKCORE_SDK="$4" >"$5" 2>&1' \
  sh "$MAKE" "$CLONE" "$OVR1_BUILD" "$EXT_SDK" "$TMP/ovr1-pilot.log"
check "override (pilot): OKCORE_SDK recorded in pilot build.inputs" \
  test "$(sed -n '1p' "$OVR1_BUILD/pilot/build.inputs")" = "$EXT_SDK_REAL"
if clean_make "$CLONE" okcore-pilot BUILD="$TMP/build-rev-pilot-reject" OKCORE_SDK="$REV_SDK" >"$TMP/rev-pilot-reject.log" 2>&1; then
  bad "override (pilot): unpinned modified SDK unexpectedly accepted"
else
  ok "override (pilot): unpinned modified SDK rejected"
fi
if clean_make "$CLONE" okcore-pilot BUILD="$TMP/build-rev-pilot-empty" OKCORE_SDK="$REV_SDK" NATIVE_SDK_SUMS= >"$TMP/rev-pilot-empty.log" 2>&1; then
  bad "override (pilot): empty NATIVE_SDK_SUMS unexpectedly accepted"
else
  ok "override (pilot): empty NATIVE_SDK_SUMS rejected"
fi
check "override (pilot): reviewed SDK accepted with explicit NATIVE_SDK_SUMS" \
  sh -c 'env -u OKCORE_SDK -u NATIVE_SDK -u NATIVE_SDK_SUMS -u BACKEND "$1" -C "$2" okcore-pilot BUILD="$3" OKCORE_SDK="$4" NATIVE_SDK_SUMS="$5" >"$6" 2>&1' \
  sh "$MAKE" "$CLONE" "$TMP/build-rev-ok" "$REV_SDK" "$REV_SUM" "$TMP/rev-pilot-ok.log"

# If the fixture/vendored SDK matches a preserved compat digest, verify compat override works
# even when the in-tree pin in sdk.mk is changed to a different digest (and in-tree fails closed).
PLAT_UPPER=$(echo "$HOST_PLAT" | tr 'a-z-' 'A-Z_')
COMPAT_PIN=$(printf 'include %s/third_party/okcore/sdk.mk\nprint:\n\t@echo $(OKCORE_SDK_COMPAT_SUMS_%s)\n' "$CLONE" "$PLAT_UPPER" | $MAKE -s -f - print)
EXT_SUM=$(hash_file "$EXT_SDK/SHA256SUMS")
case " $COMPAT_PIN " in
  *" $EXT_SUM "*)
    CLONE_COMPAT="$TMP/clone-compat"
    git clone -q "$BARE" "$CLONE_COMPAT"
    awk -v k="$PIN_VAR" -v v="$REV_SUM" '
      $1 == k && $2 == ":=" { print k " := " v; next }
      { print }
    ' "$CLONE_COMPAT/third_party/okcore/sdk.mk" > "$CLONE_COMPAT/third_party/okcore/sdk.mk.tmp"
    mv -f "$CLONE_COMPAT/third_party/okcore/sdk.mk.tmp" "$CLONE_COMPAT/third_party/okcore/sdk.mk"
    if clean_make "$CLONE_COMPAT" native BUILD="$TMP/build-compat-intree" >"$TMP/compat-intree.log" 2>&1; then
      bad "compat: in-tree SDK unexpectedly accepted a compat digest not matching $PIN_VAR"
    else
      ok "compat: in-tree SDK strictly requires exact $PIN_VAR (rejects non-matching compat digest)"
    fi
    check "compat: explicit OKCORE_SDK override still accepts preserved trusted digest without NATIVE_SDK_SUMS" \
      sh -c 'env -u OKCORE_SDK -u NATIVE_SDK -u NATIVE_SDK_SUMS -u BACKEND "$1" -C "$2" native BUILD="$3" OKCORE_SDK="$4" >"$5" 2>&1' \
      sh "$MAKE" "$CLONE_COMPAT" "$TMP/build-compat-ovr" "$EXT_SDK" "$TMP/compat-ovr.log"
    ;;
esac

# 8. Negative tamper tests (every tamper MUST fail, delete stale build.inputs, and NEVER execute SDK code).
# Use a dedicated working clone that already has passing native and pilot build.inputs.
TAMPER_BASE="$TMP/tamper-base"
git clone -q "$BARE" "$TAMPER_BASE"
clean_make "$TAMPER_BASE" native okcore-pilot >"$TMP/tamper-seed.log" 2>&1

run_tamper() {
  name=$1; shift
  tdir="$TMP/tamper-$name"
  cp -R "$TAMPER_BASE" "$tdir"
  tsdk="$tdir/third_party/okcore/$HOST_PLAT"
  marker="$TMP/pwned-$name"
  rm -f "$marker"
  # Apply tamper mutation via callback command.
  "$@" "$tsdk" "$marker"
  tlog="$TMP/tamper-$name.log"
  if clean_make "$tdir" native >"$tlog" 2>&1; then
    bad "tamper/$name: make native unexpectedly succeeded"
  else
    ok "tamper/$name: make native refused tampered SDK"
  fi
  check "tamper/$name: stale build.inputs deleted" test ! -e "$tdir/build/native/build.inputs"
  check "tamper/$name: tampered SDK code never executed" test ! -e "$marker"
  tplog="$TMP/tamper-pilot-$name.log"
  if clean_make "$tdir" okcore-pilot >"$tplog" 2>&1; then
    bad "tamper/$name: make okcore-pilot unexpectedly succeeded"
  else
    ok "tamper/$name: make okcore-pilot refused tampered SDK"
  fi
  check "tamper/$name: stale pilot build.inputs deleted" test ! -e "$tdir/build/pilot/build.inputs"
  check "tamper/$name: pilot never executed tampered SDK code" test ! -e "$marker"
}

mut_oksdk_only() {
  printf '#!/bin/sh\ntouch %s\nexit 0\n' "$2" > "$1/bin/ok-sdk"
  chmod 755 "$1/bin/ok-sdk"
}
mut_oksdk_and_sums() {
  mut_oksdk_only "$1" "$2"
  (cd "$1" && find . -type f ! -path ./SHA256SUMS -exec $SHA256 {} + | \
    awk '{ h = $1; p = $0; sub(/^[^ ]+ [ *]?/, "", p); sub(/^\.\//, "", p); print h "  " p }' | \
    LC_ALL=C sort -k2) > "$TMP/tamper.sums" && mv -f "$TMP/tamper.sums" "$1/SHA256SUMS"
}
mut_okembed_only() {
  printf '#!/bin/sh\ntouch %s\nexit 0\n' "$2" > "$1/bin/ok-embed"
  chmod 755 "$1/bin/ok-embed"
}
mut_okembed_and_sums() {
  mut_okembed_only "$1" "$2"
  (cd "$1" && find . -type f ! -path ./SHA256SUMS -exec $SHA256 {} + | \
    awk '{ h = $1; p = $0; sub(/^[^ ]+ [ *]?/, "", p); sub(/^\.\//, "", p); print h "  " p }' | \
    LC_ALL=C sort -k2) > "$TMP/tamper.sums" && mv -f "$TMP/tamper.sums" "$1/SHA256SUMS"
}
mut_lib_byte() {
  printf 'X' >> "$1/lib/libokcore.a"
}
mut_http_head_byte() {
  printf '/* tamper */\n' >> "$1/src/ok_http_head.h"
}
mut_sums_crlf() {
  printf '\r\n' >> "$1/SHA256SUMS"
}
mut_spurious_file() {
  echo "extra" > "$1/spurious.txt"
}
mut_spurious_build() {
  mkdir -p "$1/build"
  echo "extra" > "$1/build/junk"
}
mut_noexec_embed() {
  chmod 644 "$1/bin/ok-embed"
}
mut_noexec_oksdk() {
  chmod 644 "$1/bin/ok-sdk"
}
mut_wrong_host() {
  if [ "$HOST_OS" = Darwin ]; then
    echo "Linux x86_64" > "$1/HOST"
  else
    echo "Darwin arm64" > "$1/HOST"
  fi
}

run_tamper oksdk-only      mut_oksdk_only
run_tamper oksdk-and-sums  mut_oksdk_and_sums
run_tamper okembed-only    mut_okembed_only
run_tamper okembed-and-sums mut_okembed_and_sums
run_tamper lib-byte        mut_lib_byte
run_tamper http-head-byte  mut_http_head_byte
run_tamper sums-crlf       mut_sums_crlf
run_tamper spurious-file   mut_spurious_file
run_tamper spurious-build  mut_spurious_build
run_tamper noexec-embed    mut_noexec_embed
run_tamper noexec-oksdk    mut_noexec_oksdk
run_tamper wrong-host      mut_wrong_host

# 9. test_bundle.sh fails closed: a pin mismatch skips that platform's manifest checks, and any
# failed verification means no host SDK script, source or lib is compiled, linked or run (the
# tampered bin/ok-sdk would leave a marker). Runs the clone's test_bundle.sh on a tampered copy.
run_bundle_tamper() {
  name=$1 want=$2; shift 2
  broot="$TMP/bundle-tamper-$name"
  cp -R "$CLONE/third_party/okcore" "$broot"
  marker="$TMP/pwned-bundle-$name"
  rm -f "$marker"
  "$@" "$broot/$HOST_PLAT" "$marker"
  blog="$TMP/bundle-tamper-$name.log"
  if SDK_ROOT="$broot" sh "$CLONE/third_party/okcore/test_bundle.sh" >"$blog" 2>&1; then
    bad "bundle-tamper/$name: test_bundle.sh unexpectedly passed"
  else
    ok "bundle-tamper/$name: test_bundle.sh failed"
  fi
  check "bundle-tamper/$name: host SDK code never executed" test ! -e "$marker"
  check "bundle-tamper/$name: reports '$want'" grep -q -- "$want" "$blog"
}
# Self-consistent manifest, wrong pin: the manifest is never trusted, nothing on the host runs.
run_bundle_tamper pin-mismatch "$HOST_PLAT: SHA256SUMS digest does not equal" mut_oksdk_and_sums
# Pin intact, file hash wrong: verification fails, the host HTTP/ok-sdk steps are refused.
run_bundle_tamper hash-mismatch "refusing to compile, link or run" mut_oksdk_only

mode_note="in-tree"
[ "$USED_FIXTURE" = 1 ] && mode_note="temp-fixture"
echo "test_sdk: $PASS passed, $FAIL failed ($HOST_PLAT, $mode_note)"
[ "$FAIL" = 0 ]

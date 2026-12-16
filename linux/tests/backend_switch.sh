#!/bin/sh
# Opt-in check of `make build BACKEND=go|c` on Linux (make test-backend-switch; not part of make test).
# Runs only in a fresh scratch BUILD under build/ (removed on success, kept on failure): never starts
# a daemon and never touches var/ or the default build/ outputs. Needs the final OkCore 0.3.0 SDK
# copy in OKCORE_SDK (default build/okcore-0.3.0). Proves, without make clean in between:
#   go -> c -> plain make build (default go) -> c -> plain make -> go, each switching build/selected
#   atomically while the other backend's own outputs stay untouched; the C builds run with a trapped
#   `go` shim (first on PATH and as GO=) that must never be called; a failed build keeps the
#   previous valid selection; -j builds switch the same way; real files, foreign links, symlinked
#   selected.d parents and temp-file errors are refused without changing anything; empty and
#   invalid BACKEND values fail clearly and build nothing.
set -u
REPO=$(cd "$(dirname "$0")/../.." && pwd) || exit 1
cd "$REPO" || exit 1
[ "$(uname -s)" = Linux ] || { echo "backend_switch: Linux only" >&2; exit 1; }
SDK=$(cd "${OKCORE_SDK:-build/okcore-0.3.0}" 2>/dev/null && pwd) || {
  echo "backend_switch: no OkCore 0.3.0 SDK at ${OKCORE_SDK:-build/okcore-0.3.0}" >&2; exit 1; }
export GOPROXY=off GOTOOLCHAIN=local
unset BACKEND
MAKE=${MAKE:-make}
mkdir -p build
W=$(mktemp -d "$REPO/build/backend-switch.XXXXXX") || exit 1
B=$W/build
pass=0 fail=0
ok() { pass=$((pass + 1)); echo "ok   $*"; }
bad() { fail=$((fail + 1)); echo "FAIL $*"; }
check() { d=$1; shift; if "$@"; then ok "$d"; else bad "$d"; fi; }
finish() {
  if [ "$fail" -eq 0 ] && [ "$pass" -gt 0 ]; then rm -rf "$W"; echo "backend_switch: passed ($pass checks)"; exit 0; fi
  echo "backend_switch: FAILED ($fail of $((pass + fail)) checks); scratch kept in $W" >&2; exit 1
}
trap finish EXIT
trap 'fail=$((fail + 1)); exit 1' INT TERM HUP

# The trapped go shim: any call is recorded and fails the build.
mkdir -p "$W/shim"
cat > "$W/shim/go" <<EOF
#!/bin/sh
echo "go \$*" >> '$W/go-called'
echo "backend_switch: go shim called: \$*" >&2
exit 97
EOF
chmod +x "$W/shim/go"
var_before=$(ls -ld var 2>&1); sel_before=$(ls -ld build/selected 2>&1)

sum() { cksum < "$1" 2>/dev/null; }
run() { log=$1; shift; "$@" > "$W/$log.log" 2>&1; echo $? > "$W/$log.rc"; }
rc() { cat "$W/$1.rc"; }

expect_selected() { # step backend daemon-file
  step=$1 be=$2 daemon=$3
  check "$step: exit 0" [ "$(rc "$step")" = 0 ]
  check "$step: $B/selected is a relative symlink to selected.d/$be" [ "$(readlink "$B/selected")" = "selected.d/$be" ]
  check "$step: selected/okdiskd is the relative link ../../$daemon" [ "$(readlink "$B/selected.d/$be/okdiskd")" = "../../$daemon" ]
  check "$step: selected/okdiskd resolves to $B/$daemon" [ "$(readlink -f "$B/selected/okdiskd")" = "$(readlink -f "$B/$daemon")" ]
  check "$step: selected/okdiskd is executable, same bytes" cmp -s "$B/selected/okdiskd" "$B/$daemon"
  check "$step: selected/okdiskctl resolves to $B/okdiskctl" [ "$(readlink -f "$B/selected/okdiskctl")" = "$(readlink -f "$B/okdiskctl")" ]
  check "$step: selected/BACKEND says $be" [ "$(cat "$B/selected/BACKEND" 2>/dev/null)" = "$be" ]
  check "$step: no temporary link left behind" [ -z "$(find "$B" -maxdepth 3 -name '*.tmp.*' -path '*selected*')" ]
}
go_build() { step=$1; shift; run "$step" env -u BACKEND $MAKE "$@" BUILD="$B" OKCORE_SDK="$SDK"; }
absent() { [ ! -e "$1" ] && [ ! -L "$1" ]; }
both_x() { [ -x "$1" ] && [ -x "$2" ]; }
c_build() { # step [extra make args]: C backend with the shim first on PATH and as GO
  step=$1; shift
  run "$step" env -u BACKEND PATH="$W/shim:$PATH" $MAKE build BACKEND=c GO="$W/shim/go" BUILD="$B" OKCORE_SDK="$SDK" "$@"
  check "$step: go shim never called" [ ! -e "$W/go-called" ]
}

# 0. The shim really traps: a Go build pointed at it fails, records the call and selects nothing.
run shimcheck env -u BACKEND PATH="$W/shim:$PATH" $MAKE build BACKEND=go GO="$W/shim/go" BUILD="$W/shimcheck"
check "shimcheck: go build with the shim fails" [ "$(rc shimcheck)" != 0 ]
check "shimcheck: shim recorded the call" [ -s "$W/go-called" ]
check "shimcheck: failed build selected nothing" absent "$W/shimcheck/selected"
rm -f "$W/go-called"

# 1. go (explicit)
run go1 env -u BACKEND $MAKE build BACKEND=go BUILD="$B" OKCORE_SDK="$SDK"
expect_selected go1 go okdiskd
check "go1: Go outputs present (okdiskd, okdisk-dav)" both_x "$B/okdiskd" "$B/okdisk-dav"
check "go1: no C backend output built" [ ! -e "$B/okdisk-native" ]
go_sum=$(sum "$B/okdiskd") dav_sum=$(sum "$B/okdisk-dav")

# 2. a failed C build (missing SDK) keeps the previous valid Go selection
c_build cfail OKCORE_SDK="$W/no-sdk"
check "cfail: exits nonzero" [ "$(rc cfail)" != 0 ]
check "cfail: says the SDK is missing" grep -q "no OkCore 0.3 SDK" "$W/cfail.log"
check "cfail: Go selection kept" [ "$(readlink "$B/selected")" = selected.d/go ]
check "cfail: selected okdiskd still the Go daemon" cmp -s "$B/selected/okdiskd" "$B/okdiskd"
check "cfail: no okdisk-native produced" [ ! -e "$B/okdisk-native" ]

# 3. c
c_build c1
expect_selected c1 c okdisk-native
check "c1: Go okdiskd untouched" [ "$(sum "$B/okdiskd")" = "$go_sum" ]
check "c1: Go okdisk-dav untouched" [ "$(sum "$B/okdisk-dav")" = "$dav_sum" ]
c_sum=$(sum "$B/okdisk-native")

# 4. default (no BACKEND) is go, without make clean
go_build go2 build
expect_selected go2 go okdiskd
check "go2: okdisk-native untouched" [ "$(sum "$B/okdisk-native")" = "$c_sum" ]
check "go2: okdiskd unchanged (incremental, no rebuild needed)" [ "$(sum "$B/okdiskd")" = "$go_sum" ]

# 5. c again (incremental)
c_build c2
expect_selected c2 c okdisk-native
check "c2: okdisk-native unchanged (incremental)" [ "$(sum "$B/okdisk-native")" = "$c_sum" ]

# 6. plain make (no target, no BACKEND) is the Go default
go_build plain
expect_selected plain go okdiskd
check "plain: okdisk-native still present and untouched" [ "$(sum "$B/okdisk-native")" = "$c_sum" ]

# 6b. parallel builds (-j) switch the same way: c -> go -> c, then back to go
c_build cj -j8
expect_selected cj c okdisk-native
go_build gj -j8 build
expect_selected gj go okdiskd
run tj env -u BACKEND $MAKE -j8 test-backend -n BUILD="$B"
check "tj: make test-backend alias exists" grep -q backend_switch.sh "$W/tj.log"

# 6c. guards: each is refused after a good build, exits nonzero, and leaves things as they were
guard() { # name expected-message: run a Go build in $B and check the refusal
  run "$1" env -u BACKEND $MAKE build BUILD="$B"
  check "$1: refused (nonzero)" [ "$(rc "$1")" != 0 ]
  check "$1: message: $2" grep -q "$2" "$W/$1.log"
}
mv "$B/selected" "$W/sel.save"
echo user-data > "$B/selected"
guard realfile "exists and is not a symlink; not replacing it"
check "realfile: user file kept" [ "$(cat "$B/selected")" = user-data ]
rm -f "$B/selected"; ln -s /tmp "$B/selected"
guard foreign "is a foreign symlink"
check "foreign: foreign link kept" [ "$(readlink "$B/selected")" = /tmp ]
rm -f "$B/selected"; mv "$W/sel.save" "$B/selected"
mv "$B/selected.d" "$W/seld"; mkdir "$W/elsewhere"; ln -s "$W/elsewhere" "$B/selected.d"
guard symparent "selected.d is a symlink; not writing through it"
check "symparent: nothing written through the link" [ -z "$(ls -A "$W/elsewhere")" ]
rm -f "$B/selected.d"; mv "$W/seld" "$B/selected.d"
mv "$B/selected.d/go/okdiskd" "$W/link.save"; echo user-data > "$B/selected.d/go/okdiskd"
guard realdaemon "okdiskd is not a symlink; not replacing it"
check "realdaemon: user file kept" [ "$(cat "$B/selected.d/go/okdiskd")" = user-data ]
rm -f "$B/selected.d/go/okdiskd"; mv "$W/link.save" "$B/selected.d/go/okdiskd"
if [ "$(id -u)" != 0 ]; then
  chmod a-w "$B/selected.d/c"
  run tmperr env -u BACKEND PATH="$W/shim:$PATH" $MAKE build BACKEND=c GO="$W/shim/go" BUILD="$B" OKCORE_SDK="$SDK"
  chmod u+w "$B/selected.d/c"
  check "tmperr: temp file creation failure exits nonzero" [ "$(rc tmperr)" != 0 ]
  check "tmperr: says it could not update" grep -q "cannot update .*selection not changed" "$W/tmperr.log"
  check "tmperr: Go selection kept" [ "$(readlink "$B/selected")" = selected.d/go ]
  check "tmperr: no temp file left" [ -z "$(find "$B/selected.d" -name '*.tmp.*')" ]
fi
check "guards: Go selection intact" [ "$(readlink "$B/selected")" = selected.d/go ]
go_build guardok build
expect_selected guardok go okdiskd

# 7. invalid values: exit 2 with a clear message, nothing built, current selection unchanged
for v in '' rust GO C 'go c' native; do
  n=bad-$(printf '%s' "$v" | tr -c 'A-Za-z0-9' _)
  run "$n" env -u BACKEND $MAKE build BACKEND="$v" BUILD="$W/$n" OKCORE_SDK="$SDK"
  check "$n: BACKEND='$v' exits 2" [ "$(rc "$n")" = 2 ]
  check "$n: message names the allowed values" grep -q "BACKEND must be 'go' (default) or 'c', not '$v'" "$W/$n.log"
  check "$n: nothing built" [ ! -e "$W/$n" ]
done
run badsel env -u BACKEND $MAKE build BACKEND=bogus BUILD="$B" OKCORE_SDK="$SDK"
check "badsel: invalid value on a selected tree exits 2" [ "$(rc badsel)" = 2 ]
check "badsel: Go selection unchanged" [ "$(readlink "$B/selected")" = selected.d/go ]
run badenv env BACKEND=bogus $MAKE build BUILD="$W/badenv" OKCORE_SDK="$SDK"
check "badenv: BACKEND=bogus from the environment exits 2" [ "$(rc badenv)" = 2 ]
check "badenv: message says it came from the environment" grep -q "(from environment)" "$W/badenv.log"
run othertarget env -u BACKEND $MAKE -n test-core BACKEND=bogus BUILD="$W/othertarget"
check "othertarget: other targets ignore BACKEND (make -n test-core)" [ "$(rc othertarget)" = 0 ]

# 8. the default build/ and var/ were not touched
check "default build/selected unchanged" [ "$(ls -ld build/selected 2>&1)" = "$sel_before" ]
check "var/ state unchanged" [ "$(ls -ld var 2>&1)" = "$var_before" ]

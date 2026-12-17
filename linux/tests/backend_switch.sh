#!/bin/sh
# Opt-in check of `make build BACKEND=go|c` on Linux (make test-backend-switch; not part of make test).
# Runs only in a fresh scratch BUILD under build/ (removed on success, kept on failure) and never
# touches var/ or the default build/ outputs. Uses the in-tree vendored OkCore 0.4.2 SDK at
# third_party/okcore/linux-<arch> by default, or an explicit NATIVE_SDK / OKCORE_SDK override.
# Proves, without make clean in between:
#   go -> c -> plain make build (default go) -> c -> plain make -> go, each switching build/selected
#   atomically while the other backend's own outputs stay untouched; the C builds run with a trapped
#   `go` shim (first on PATH and as GO=) that must never be called; a failed build keeps the
#   previous valid selection; -j builds switch the same way; real files, foreign links, symlinked
#   selected.d parents and temp-file errors are refused without changing anything; empty and
#   invalid BACKEND values fail clearly and build nothing.
# Then (section 9) `make run BACKEND=...` with the same STATE/SERVICE_DIR/ADMIN_PORT for both
# daemons on generated scratch data only (127.0.0.1, the admin port chosen by the kernel once and
# reused; no user listener or share is enabled): C first -> Go -> C with okdiskctl reading the
# catalog in between, Go first -> C, the lock both ways, a busy port, a foreign service directory,
# and no file converted (marker bytes kept, service.json never written, only okdiskd's names).
set -u
REPO=$(cd "$(dirname "$0")/../.." && pwd) || exit 1
cd "$REPO" || exit 1
[ "$(uname -s)" = Linux ] || { echo "backend_switch: Linux only" >&2; exit 1; }
DEFAULT_SDK="$REPO/third_party/okcore/linux-$(uname -m)"
if [ -n "${NATIVE_SDK:-}" ]; then
  NATIVE_SDK=$(cd "$NATIVE_SDK" 2>/dev/null && pwd) || {
    echo "backend_switch: no OkCore 0.4.2 SDK at $NATIVE_SDK" >&2; exit 1; }
  export NATIVE_SDK
elif [ -n "${OKCORE_SDK:-}" ]; then
  OKCORE_SDK=$(cd "$OKCORE_SDK" 2>/dev/null && pwd) || {
    echo "backend_switch: no OkCore 0.4.2 SDK at $OKCORE_SDK" >&2; exit 1; }
  export OKCORE_SDK
else
  unset NATIVE_SDK OKCORE_SDK
  [ -f "$DEFAULT_SDK/include/ok/jobs.h" ] || {
    echo "backend_switch: no OkCore 0.4.2 SDK at $DEFAULT_SDK (or set OKCORE_SDK=/abs/path)" >&2; exit 1; }
fi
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
RUN_PID=
finish() {
  if [ -n "$RUN_PID" ]; then
    for p in $(pgrep -P "$RUN_PID" 2>/dev/null); do kill -KILL "$p" 2>/dev/null; done
    kill -KILL "$RUN_PID" 2>/dev/null; wait "$RUN_PID" 2>/dev/null; fail=$((fail + 1))
  fi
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
go_build() { step=$1; shift; run "$step" env -u BACKEND $MAKE "$@" BUILD="$B"; }
absent() { [ ! -e "$1" ] && [ ! -L "$1" ]; }
both_x() { [ -x "$1" ] && [ -x "$2" ]; }
c_build() { # step [extra make args]: C backend with the shim first on PATH and as GO
  step=$1; shift
  run "$step" env -u BACKEND PATH="$W/shim:$PATH" $MAKE build BACKEND=c GO="$W/shim/go" BUILD="$B" "$@"
  check "$step: go shim never called" [ ! -e "$W/go-called" ]
}

# 0. The shim really traps: a Go build pointed at it fails, records the call and selects nothing.
run shimcheck env -u BACKEND PATH="$W/shim:$PATH" $MAKE build BACKEND=go GO="$W/shim/go" BUILD="$W/shimcheck"
check "shimcheck: go build with the shim fails" [ "$(rc shimcheck)" != 0 ]
check "shimcheck: shim recorded the call" [ -s "$W/go-called" ]
check "shimcheck: failed build selected nothing" absent "$W/shimcheck/selected"
rm -f "$W/go-called"

# 1. go (explicit)
run go1 env -u BACKEND $MAKE build BACKEND=go BUILD="$B"
expect_selected go1 go okdiskd
check "go1: Go outputs present (okdiskd, okdisk-dav)" both_x "$B/okdiskd" "$B/okdisk-dav"
check "go1: no C backend output built" [ ! -e "$B/okdisk-native" ]
go_sum=$(sum "$B/okdiskd") dav_sum=$(sum "$B/okdisk-dav")

# 2. a failed C build (missing SDK) keeps the previous valid Go selection
c_build cfail NATIVE_SDK= OKCORE_SDK="$W/no-sdk"
check "cfail: exits nonzero" [ "$(rc cfail)" != 0 ]
check "cfail: says the SDK is missing" grep -q "no OkCore 0.4.2 SDK" "$W/cfail.log"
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
  run tmperr env -u BACKEND PATH="$W/shim:$PATH" $MAKE build BACKEND=c GO="$W/shim/go" BUILD="$B"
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
  run "$n" env -u BACKEND $MAKE build BACKEND="$v" BUILD="$W/$n"
  check "$n: BACKEND='$v' exits 2" [ "$(rc "$n")" = 2 ]
  check "$n: message names the allowed values" grep -q "BACKEND must be 'go' (default) or 'c', not '$v'" "$W/$n.log"
  check "$n: nothing built" [ ! -e "$W/$n" ]
done
run badsel env -u BACKEND $MAKE build BACKEND=bogus BUILD="$B"
check "badsel: invalid value on a selected tree exits 2" [ "$(rc badsel)" = 2 ]
check "badsel: Go selection unchanged" [ "$(readlink "$B/selected")" = selected.d/go ]
run badenv env BACKEND=bogus $MAKE build BUILD="$W/badenv"
check "badenv: BACKEND=bogus from the environment exits 2" [ "$(rc badenv)" = 2 ]
check "badenv: message says it came from the environment" grep -q "(from environment)" "$W/badenv.log"
run othertarget env -u BACKEND $MAKE -n test-core BACKEND=bogus BUILD="$W/othertarget"
check "othertarget: other targets ignore BACKEND (make -n test-core)" [ "$(rc othertarget)" = 0 ]

# 8. the default build/ and var/ were not touched
check "default build/selected unchanged" [ "$(ls -ld build/selected 2>&1)" = "$sel_before" ]
check "var/ state unchanged" [ "$(ls -ld var 2>&1)" = "$var_before" ]

# 9. make run BACKEND=...: one STATE/SERVICE_DIR/ADMIN_PORT, either daemon (scratch data only)
D=$W/data
mkdir -p "$D/disks/1" "$D/disks/2" "$D/disks/3"
printf 'hello from C\n' > "$W/hello"; head -c 300000 /dev/urandom > "$W/blob"; printf 'from Go\n' > "$W/fromgo"
RUN_URL= CODE=
# run_start STEP BACKEND|- PORT STATE [SERVICE_DIR]: make run in the background (the C one with the
# trapped go shim); waits for the daemon's first line and keeps its URL.
run_launch() {
  step=$1 be=$2 port=$3 st=$4 sv=${5:-$4.service}
  if [ "$be" = c ]; then
    env -u BACKEND PATH="$W/shim:$PATH" $MAKE run BACKEND=c GO="$W/shim/go" BUILD="$B" \
      STATE="$st" SERVICE_DIR="$sv" ADMIN_PORT="$port" > "$W/$step.log" 2>&1 < /dev/null &
  else
    env -u BACKEND $MAKE run BUILD="$B" STATE="$st" SERVICE_DIR="$sv" ADMIN_PORT="$port" > "$W/$step.log" 2>&1 < /dev/null &
  fi
  RUN_PID=$! RUN_URL=
  i=0
  while [ $i -lt 1200 ]; do
    RUN_URL=$(sed -n 's|^okdisk[a-z-]*: admin site \(http://127\.0\.0\.1:[1-9][0-9]*\)/$|\1|p' "$W/$step.log" | head -n 1)
    [ -z "$RUN_URL" ] || break
    kill -0 "$RUN_PID" 2>/dev/null || break
    i=$((i + 1)); sleep 0.05
  done
  [ "$be" != c ] || check "$step: go shim never called" [ ! -e "$W/go-called" ]
}
run_start() {
  run_launch "$@"
  check "$1: make run started a daemon (first line with a 127.0.0.1 URL)" [ -n "$RUN_URL" ]
}
# run_stop STEP: SIGTERM to the daemon (make's only child: the recipe execs it); make exits 0.
run_stop() {
  dpid=$(pgrep -P "$RUN_PID" | head -n 1)
  check "$1: daemon is make's direct child (exec)" [ -n "$dpid" ]
  kill -TERM "${dpid:-$RUN_PID}"
  rc=0; wait "$RUN_PID" || rc=$?
  RUN_PID=
  check "$1: make run exits 0 after SIGTERM to the daemon" [ "$rc" = 0 ]
}
# run_refused STEP BACKEND|- PORT STATE [SERVICE_DIR] PATTERN: make run must fail with PATTERN.
run_refused() {
  step=$1 pat=$6 outer_pid=$RUN_PID outer_url=$RUN_URL
  run_launch "$1" "$2" "$3" "$4" "$5"
  if [ -n "$RUN_URL" ]; then bad "$step: a daemon started"; run_stop "$step"
  else
    rc=0; wait "$RUN_PID" || rc=$?
    check "$step: make run fails" [ "$rc" != 0 ]
    check "$step: says '$pat'" grep -q "$pat" "$W/$step.log"
  fi
  RUN_PID=$outer_pid RUN_URL=$outer_url # the daemon already running, if any
}
req() { # METHOD PATH [curl args]: own numeric loopback URL only; body in $W/body
  m=$1 p=$2; shift 2
  CODE=$(curl -q --noproxy 127.0.0.1 --globoff -sS --max-time 30 -X "$m" -o "$W/body" -w '%{http_code}' \
    -H 'X-OKDisk-Admin: 1' "$@" "$RUN_URL$p" 2>/dev/null) || CODE=000
}
api() { req "$1" "$2" -H 'Content-Type: application/json' --data-binary "$3"; }
field() { sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p" "$W/body" | head -n 1; }
code() { [ "$CODE" = "$1" ]; }
has() { grep -q -- "$1" "$W/body"; }
wait_job() {
  i=0
  while req GET "/api/jobs/$1" && grep -q '"state":"\(queued\|running\)"' "$W/body" && [ $i -lt 300 ]; do i=$((i + 1)); sleep 0.05; done
}
port_of() { printf '%s\n' "${RUN_URL##*:}"; }
svc_names() { (cd "$1" && ls -A | LC_ALL=C sort | tr '\n' ' '); }
sel() { readlink "$B/selected"; }

# 9a. C first (nothing exists): the kernel picks the port, every later run reuses it
run_start crun1 c 0 "$D/state"
check "crun1: selection is c" [ "$(sel)" = selected.d/c ]
check "crun1: the C daemon answered (okdisk-native's first line)" grep -q '^okdisk-native: admin site' "$W/crun1.log"
P=$(port_of)
check "crun1: okdiskd's fresh layout" [ "$(svc_names "$D/state.service")" = ".okdisk-service candidates service.lock tmp " ]
marker=$(cksum < "$D/state.service/.okdisk-service")
api POST /api/stores "{\"path\":\"$D/disks/1\"}"; check "crun1: register store 1" code 200
api POST /api/stores "{\"path\":\"$D/disks/2\"}"; check "crun1: register store 2" code 200
api POST /api/dirs '{"name":"docs","replicas":2}'; check "crun1: mkdir docs (2 copies)" code 200; DOCS=$(field id)
api POST /api/dirs '{"name":"media","mode":"shared"}'; check "crun1: shared directory" code 200; MEDIA=$(field id)
req PUT "/admin/files/v1/dirs/$DOCS/files/a/hello.txt" --data-binary @"$W/hello"; check "crun1: upload" code 201
req PUT "/admin/files/v1/dirs/$MEDIA/files/blob.bin" --data-binary @"$W/blob"; check "crun1: upload to shared" code 201
api POST /api/check '{}'; check "crun1: check job" code 202; JOBC=$(field id); wait_job "$JOBC"
check "crun1: check job succeeded" has '"state":"succeeded"'
run_stop crun1

# okdiskctl alone between the runs: the catalog is the CLI's own, nothing to convert
"$B/okdiskctl" --state "$D/state" get "$DOCS" a/hello.txt "$W/got" > /dev/null 2>&1
check "cli: okdiskctl get reads the C daemon's upload" cmp -s "$W/got" "$W/hello"
"$B/okdiskctl" --state "$D/state" check > "$W/cli-check.json" 2>&1
check "cli: okdiskctl check passes" grep -q '"ok":true' "$W/cli-check.json"
check "cli: okdiskctl put" sh -c '"$@" > /dev/null' sh "$B/okdiskctl" --state "$D/state" put "$DOCS" cli.txt "$W/fromgo"

# 9b. Go on the same flags (plain make run: the default backend), same port
run_start grun1 - "$P" "$D/state"
check "grun1: selection is go" [ "$(sel)" = selected.d/go ]
check "grun1: same port" [ "$(port_of)" = "$P" ]
check "grun1: the Go daemon answered (okdiskd's first line)" grep -q '^okdiskd: admin site' "$W/grun1.log"
req GET "/admin/files/v1/dirs/$DOCS/files/a/hello.txt"; check "grun1: reads C's file" cmp -s "$W/body" "$W/hello"
req GET "/admin/files/v1/dirs/$MEDIA/files/blob.bin"; check "grun1: reads C's shared-directory file" cmp -s "$W/body" "$W/blob"
req GET "/admin/files/v1/dirs/$DOCS/files/cli.txt"; check "grun1: reads okdiskctl's file" cmp -s "$W/body" "$W/fromgo"
req GET /api/pools; check "grun1: C's shared directory is in Go's registry" has "\"id\":\"$MEDIA\""
req GET /api/jobs; check "grun1: C's job in Go's history" has "\"id\":\"$JOBC\""
req PUT "/admin/files/v1/dirs/$MEDIA/files/go/fromgo.txt" --data-binary @"$W/fromgo"; check "grun1: Go writes into C's shared directory" code 201
api POST /api/dirs '{"name":"godir","replicas":1}'; check "grun1: Go mkdir" code 200; GODIR=$(field id)
# the lock, both ways: a C start next to the running Go daemon is refused
run_refused clock c "$P" "$D/state" "$D/state.service" "already using"
run_stop grun1

# 9c. C again, same port: Go's writes are there
run_start crun2 c "$P" "$D/state"
check "crun2: selection is c" [ "$(sel)" = selected.d/c ]
check "crun2: same port" [ "$(port_of)" = "$P" ]
req GET "/admin/files/v1/dirs/$MEDIA/files/go/fromgo.txt"; check "crun2: reads Go's file in the shared directory" cmp -s "$W/body" "$W/fromgo"
req GET /api/status; check "crun2: Go's dir listed" has "\"id\":\"$GODIR\""
run_refused glock - "$P" "$D/state" "$D/state.service" "already using"
run_stop crun2
check "no conversion: marker bytes unchanged" [ "$(cksum < "$D/state.service/.okdisk-service")" = "$marker" ]
check "no conversion: no service.json written (no listener or share configured)" [ ! -e "$D/state.service/service.json" ]
only_go_names() {
  for n in $(svc_names "$1"); do
    case $n in .okdisk-service | service.lock | service.json | jobs.json | pools.json | pool-ops.json | pool-bin.json | pool-lost | candidates | tmp) ;;
    *) return 1 ;; esac
  done
}
check "no conversion: only okdiskd's names in the service directory" only_go_names "$D/state.service"
check "pools.json (the shared directory registry) is in the service directory" [ -s "$D/state.service/pools.json" ]
check "jobs.json (the job history) is in the service directory" [ -s "$D/state.service/jobs.json" ]

# 9d. Go first on a new state, then C; a busy port; a foreign service directory
E=$W/data-go
mkdir -p "$E/disks/1"
run_start grun2 - "$P" "$E/state"
api POST /api/stores "{\"path\":\"$E/disks/1\"}"; check "grun2: Go registers a store" code 200
api POST /api/dirs '{"name":"g","replicas":1}'; GD=$(field id)
req PUT "/admin/files/v1/dirs/$GD/files/x.txt" --data-binary @"$W/fromgo"; check "grun2: Go upload" code 201
# busy port: the C daemon on another state, same port
mkdir -p "$W/busy"
run_refused busy c "$P" "$W/busy/state" "$W/busy/state.service" "cannot listen on 127.0.0.1:$P"
run_stop grun2
run_start crun3 c "$P" "$E/state"
req GET "/admin/files/v1/dirs/$GD/files/x.txt"; check "crun3: C reads Go-first data" cmp -s "$W/body" "$W/fromgo"
run_stop crun3
mkdir -p "$W/foreign"; printf 'mine\n' > "$W/foreign/notes.txt"
before=$(ls -lA --time-style=full-iso "$W/foreign"; cksum < "$W/foreign/notes.txt")
run_refused cforeign c "$P" "$E/state" "$W/foreign" "is not empty and is not an okdiskd service directory"
run_refused gforeign - "$P" "$E/state" "$W/foreign" "is not empty and is not an okdiskd service dir"
check "foreign service directory untouched by both" [ "$(ls -lA --time-style=full-iso "$W/foreign"; cksum < "$W/foreign/notes.txt")" = "$before" ]
check "after section 9: default build/selected unchanged" [ "$(ls -ld build/selected 2>&1)" = "$sel_before" ]
check "after section 9: var/ state unchanged" [ "$(ls -ld var 2>&1)" = "$var_before" ]

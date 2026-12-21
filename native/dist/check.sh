#!/bin/sh
# native/dist/check.sh - test the okdisk-native tarball from a clean scratch directory.
#
#   sh native/dist/check.sh /abs/path/okdisk-native-<os>-<arch>.tar.gz
#
# Unpacks the tarball into a new directory under build/ (run from the repository root), checks its
# contents and checksums, that neither binary contains Go, then runs it with an empty environment
# (PATH=/usr/bin:/bin only) on a synthetic fixture made by the bundled helper: UI, admin API, /v1,
# the write opt-in, a shared directory, WebDAV OPTIONS/ETag, OkCore jobs and SSE, a clean SIGINT
# stop; then moves the unpacked directory elsewhere and serves the same fixture again (relocation).
# Loopback only. The scratch directory is removed on success (KEEP=1 keeps it).
set -u

N=0 FAILED=0 PID=
die() { echo "dist-check: $*" >&2; FAILED=$((FAILED + 1)); exit 2; }
ok() { N=$((N + 1)); echo "ok $N - $1"; }
bad() { N=$((N + 1)); FAILED=$((FAILED + 1)); echo "not ok $N - $1"; }
check() { if eval "$2"; then ok "$1"; else bad "$1"; fi; }

TAR=${1:-}
case $TAR in /*) ;; *) die "usage: sh native/dist/check.sh /abs/path/to/tarball" ;; esac
[ -f "$TAR" ] || die "no tarball at $TAR"
[ -f pilot/fixture.sh ] || die "run from the repository root"
mkdir -p build || die "cannot create build/"
SCR=$(mktemp -d "$(cd build && pwd -P)/dist-check.XXXXXX") || die "mktemp failed"
cleanup() {
  if [ -n "$PID" ]; then kill -9 "$PID" 2> /dev/null; wait "$PID" 2> /dev/null; fi
  if [ "$FAILED" = 0 ] && [ -z "${KEEP:-}" ]; then rm -rf "$SCR"; else echo "dist-check: kept $SCR" >&2; fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP

# ---------------- contents ----------------
mkdir "$SCR/unpack" "$SCR/home" || die "mkdir"
tar -C "$SCR/unpack" -xzf "$TAR" || die "tar -x failed"
set -- "$SCR"/unpack/*
[ $# = 1 ] && [ -d "$1" ] || die "the tarball must hold exactly one top directory"
D=$1
NAME=${D##*/}
LIST=$(cd "$D" && find . -mindepth 1 | LC_ALL=C sort | tr '\n' ' ')
check "the tarball holds exactly the documented files" \
  '[ "$LIST" = "./NOTICE.txt ./README.txt ./SHA256SUMS ./bin ./bin/okdisk-native ./bin/okdiskctl ./libexec ./libexec/fixture.sh ./okdisk-native-run " ]'
sha_check() {
  if command -v sha256sum > /dev/null 2>&1; then sha256sum -c "$1" > /dev/null; else shasum -a 256 -c "$1" > /dev/null; fi
}
check "every file matches SHA256SUMS" '(cd "$D" && sha_check SHA256SUMS)'
check "NOTICE carries the OkCore SDK licence" 'grep -q "MIT License" "$D/NOTICE.txt" && grep -Eq "OkCore SDK 0\.(4\.[12]|5\.0|6\.0)" "$D/NOTICE.txt"'
check "no absolute or parent paths in the archive" '! tar -tzf "$TAR" | grep -Eq "^/|(^|/)\.\.(/|$)"'
gofree() {
  for b in "$D/bin/okdisk-native" "$D/bin/okdiskctl"; do
    if grep -aqE 'Go build ID|go\.buildid|runtime\.gopanic|runtime\.goexit|\.gopclntab' "$b"; then return 1; fi
  done
  return 0
}
check "neither binary contains Go (build id, runtime or pclntab)" gofree
if command -v readelf > /dev/null; then
  NEEDED=$(readelf -d "$D/bin/okdisk-native" | sed -n 's/.*Shared library: \[\(.*\)\]/\1/p' | LC_ALL=C sort | tr '\n' ' ')
  check "the daemon needs only libsqlite3, libc and libm (got: $NEEDED)" \
    'for l in $NEEDED; do case $l in libsqlite3.so.*|libc.so.*|libm.so.*|ld-linux*) ;; *) exit 1 ;; esac; done'
elif [ "$(uname -s)" = Darwin ]; then
  if OTOOL_OUT=$(otool -L "$D/bin/okdisk-native"); then
    NEEDED=$(printf '%s\n' "$OTOOL_OUT" | awk 'NR > 1 { print $1 }' | LC_ALL=C sort | tr '\n' ' ')
    check "the daemon needs only system libsqlite3 and libSystem (got: $NEEDED)" \
      '[ -n "$NEEDED" ] && for l in $NEEDED; do case $l in /usr/lib/libsqlite3.dylib|/usr/lib/libSystem.B.dylib) ;; *) exit 1 ;; esac; done'
  else
    check "otool -L succeeded on Darwin" 'false'
  fi
fi

# ---------------- run with an empty environment ----------------
run() { env -i PATH=/usr/bin:/bin HOME="$SCR/home" LANG=C "$@"; }
FX=$SCR/fx
check "the bundled helper makes a synthetic fixture" 'run "$D/okdisk-native-run" new-fixture "$FX" > /dev/null 2>&1 && [ -f "$FX/.okdisk-insights-pilot" ]'
[ -f "$FX/.okdisk-insights-pilot" ] || die "no fixture"

start() { # start DIST_DIR
  : > "$SCR/url"
  # no shell function or subshell in between: $! is the daemon itself (env and the run script
  # exec into it), so SIGINT reaches it, not a wrapper that ignores it as a background job
  env -i PATH=/usr/bin:/bin HOME="$SCR/home" LANG=C "$1/okdisk-native-run" serve "$FX" --port 0 \
    > "$SCR/url" 2>> "$SCR/server.log" &
  PID=$!
  i=0
  while [ $i -lt 100 ]; do
    URL=$(sed -n 1p "$SCR/url")
    case $URL in http://127.0.0.1:[0-9]*/) return 0 ;; esac
    kill -0 "$PID" 2> /dev/null || break
    sleep 0.1
    i=$((i + 1))
  done
  die "the daemon printed no URL (see $SCR/server.log)"
}
stop_int() { # SIGINT; sets RC
  kill -INT "$PID"
  i=0
  while kill -0 "$PID" 2> /dev/null && [ $i -lt 100 ]; do sleep 0.1; i=$((i + 1)); done
  RC=0
  wait "$PID" || RC=$?
  PID=
}
# req METHOD PATH [curl args]: STATUS, BODY, headers in $SCR/head
req() {
  m=$1 p=$2
  shift 2
  STATUS=$(curl -s --noproxy 127.0.0.1 --globoff -m 30 -X "$m" -D "$SCR/head" -o "$SCR/body" -w '%{http_code}' "$@" "${URL%/}$p")
  BODY=$(cat "$SCR/body" 2> /dev/null)
}
has() { case $BODY in *"$1"*) return 0 ;; esac; return 1; }
hdr() {
  awk -v k="$1" 'BEGIN { lk = tolower(k) }
    {
      sub(/\r$/, "")
      i = index($0, ":")
      if (i > 0 && tolower(substr($0, 1, i - 1)) == lk) {
        v = substr($0, i + 1)
        sub(/^ /, "", v)
        print v
        exit
      }
    }' "$SCR/head"
}
A='X-OKDisk-Admin: 1'

start "$D"
check "the daemon serves on loopback" 'case $URL in http://127.0.0.1:*) true ;; *) false ;; esac'
req GET /
check "the admin UI is served" '[ "$STATUS" = 200 ] && has "<html"'
req GET /api/status
check "the admin API needs its header (403)" '[ "$STATUS" = 403 ] && has admin_header_required'
req GET /api/status -H "$A"
check "GET /api/status answers from the fixture" '[ "$STATUS" = 200 ] && has "\"core\"" && has "$FX/state"'
req GET /v1/dirs
check "GET /v1/dirs lists the fixture directories" '[ "$STATUS" = 200 ] && has "\"name\":\"photos\"" && has "\"name\":\"docs\""'
PHOTOS=$(printf '%s' "$BODY" | sed -n 's/.*"id":"\([0-9a-f]\{32\}\)","name":"photos".*/\1/p')
printf 'hello dist\n' > "$SCR/up"
req PUT "/v1/dirs/$PHOTOS/files/dist.txt" --data-binary @"$SCR/up"
check "writes are off by default (403 writes_disabled)" '[ "$STATUS" = 403 ] && has writes_disabled'
printf 'okdisk-dav-writable-fixture 1\n' > "$FX/.okdisk-dav-writable" && chmod 0600 "$FX/.okdisk-dav-writable"
req PUT "/v1/dirs/$PHOTOS/files/dist.txt" --data-binary @"$SCR/up"
check "with the fixture write opt-in an upload succeeds (201)" '[ "$STATUS" = 201 ]'
req GET "/v1/dirs/$PHOTOS/files/dist.txt"
check "the upload reads back with ETag and Content-Disposition" \
  '[ "$STATUS" = 200 ] && [ "$BODY" = "hello dist" ] && [ -n "$(hdr ETag)" ] && [ -n "$(hdr Content-Disposition)" ]'
req POST /api/dirs -H "$A" -H 'Content-Type: application/json' --data-binary '{"name":"shared1","mode":"shared"}'
POOL=$(printf '%s' "$BODY" | sed -n 's/^{"ok":true,"id":"\([0-9a-f]\{32\}\)".*/\1/p')
check "a shared directory is created over both stores" '[ "$STATUS" = 200 ] && [ -n "$POOL" ] && has "\"members\":2"'
req PUT "/v1/dirs/$POOL/files/a/b.txt" --data-binary @"$SCR/up"
check "an upload to the shared directory succeeds (201)" '[ "$STATUS" = 201 ]'
req GET "/v1/dirs/$POOL/files/a/b.txt"
check "and reads back" '[ "$STATUS" = 200 ] && [ "$BODY" = "hello dist" ]'
req OPTIONS /dav/
# the write opt-in is on (above): a writable share is class 2, as Go's
check "WebDAV OPTIONS answers DAV: 1, 2 with Allow (writable)" '[ "$STATUS" = 200 ] && [ "$(hdr DAV)" = "1, 2" ] && [ "$(hdr Allow)" = "OPTIONS, PROPFIND, HEAD, GET, PUT, MKCOL, DELETE, MOVE, COPY, PROPPATCH, LOCK, UNLOCK" ]'
req GET /dav/photos/dist.txt
check "WebDAV GET serves the file with a quoted ETag" '[ "$STATUS" = 200 ] && [ "$BODY" = "hello dist" ] && case $(hdr ETag) in \"*\") true ;; *) false ;; esac'
req GET /api/okcore/jobs -H "$A"
check "the OkCore job list answers" '[ "$STATUS" = 200 ]'
STATUS=$(curl -s --noproxy 127.0.0.1 -N -m 1 -H "$A" -D "$SCR/head" -o /dev/null -w '%{http_code}' "${URL%/}/api/okcore/events")
check "the OkCore job events are an SSE stream" 'tr -d "\r" < "$SCR/head" | grep -qi "^content-type: text/event-stream"'
stop_int
check "SIGINT stops the daemon cleanly (exit 0)" '[ "$RC" = 0 ] && grep -q "signal 2: stopping" "$SCR/server.log"'
check "the unpacked files are unchanged after the run" '(cd "$D" && sha_check SHA256SUMS) && [ -z "$(find "$D" -newer "$SCR/url" -print | sed -n 1p)" ]'

# ---------------- relocation ----------------
mkdir "$SCR/elsewhere" && mv "$D" "$SCR/elsewhere/moved" || die "cannot move the unpacked directory"
D2=$SCR/elsewhere/moved
start "$D2"
req GET "/v1/dirs/$POOL/files/a/b.txt"
check "after moving the directory the same fixture is served (pool file reads back)" '[ "$STATUS" = 200 ] && [ "$BODY" = "hello dist" ]'
req GET /api/status -H "$A"
check "the moved copy runs its own okdiskctl" '[ "$STATUS" = 200 ] && has "\"cli\":\"$D2/bin/okdiskctl\""'
stop_int
check "and stops cleanly again" '[ "$RC" = 0 ]'

echo "1..$N"
if [ "$FAILED" != 0 ]; then echo "dist-check: $FAILED of $N checks failed" >&2; exit 1; fi
echo "dist-check: all $N checks passed ($NAME)"

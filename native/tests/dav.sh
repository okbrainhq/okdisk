#!/bin/sh
# native/tests/dav.sh - end-to-end checks of the native WebDAV methods (/dav/) and the OKPhotos
# direct API (/_okdisk/v1/) on the real C engine, against fresh disposable pilot fixtures.
#
#   BIN=/abs/native-binary CLI=/abs/build/okdiskctl sh native/tests/dav.sh     (from the repo root)
#
# BIN is started as `$BIN --fixture ROOT --cli CLI --port 0` and must print its loopback URL as
# the first stdout line. Everything happens under a new `mktemp -d build/davtest.XXXXXX` (removed
# on success, kept on failure). Only 127.0.0.1 is contacted (curl --noproxy). Writes are tested
# only after this script itself creates ROOT/.okdisk-dav-writable in its own fixture.
set -eu
umask 077

die() { echo "dav.sh: FAIL: $*" >&2; exit 1; }
[ -n "${BIN:-}" ] && [ -n "${CLI:-}" ] || die "set BIN and CLI (absolute paths)"
case $BIN in /*) ;; *) die "BIN must be absolute" ;; esac
case $CLI in /*) ;; *) die "CLI must be absolute" ;; esac
[ -x "$BIN" ] && [ -x "$CLI" ] || die "BIN and CLI must be executables"
[ -f pilot/fixture.sh ] || die "run from the repository root"
command -v curl > /dev/null || die "curl is required"
mkdir -p build
T=$(mktemp -d "$PWD/build/davtest.XXXXXX")
T=$(cd "$T" && pwd -P)
PID=
pass=0
cleanup() {
  st=$?
  if [ -n "$PID" ]; then kill "$PID" 2> /dev/null || true; wait "$PID" 2> /dev/null || true; fi
  if [ "$st" = 0 ]; then rm -rf "$T"; else echo "dav.sh: kept $T for inspection" >&2; fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP

ROOT=$T/fx
sh pilot/fixture.sh "$ROOT" "$CLI" > /dev/null
ok() { pass=$((pass + 1)); }
ctl() { "$CLI" --state "$ROOT/state" "$@"; }
dir_id() { ctl status | tr '{' '\n' | sed -n "s/.*\"id\":\"\([0-9a-f]\{32\}\)\",\"name\":\"$1\".*/\1/p" | head -1; }

start() {
  : > "$T/out"
  "$BIN" --fixture "$ROOT" --cli "$CLI" --port 0 > "$T/out" 2> "$T/server.err" &
  PID=$!
  i=0
  while [ "$i" -lt 100 ]; do
    U=$(head -n 1 "$T/out" 2> /dev/null || true)
    case $U in http://127.0.0.1:[0-9]*/) break ;; esac
    kill -0 "$PID" 2> /dev/null || die "server exited: $(cat "$T/server.err")"
    i=$((i + 1)); sleep 0.05
  done
  case $U in http://127.0.0.1:[0-9]*/) ;; *) die "no URL line: '$U'" ;; esac
  U=${U%/}
  HOSTPORT=${U#http://}
}
stop() { kill -INT "$PID"; wait "$PID" || true; PID=; }

# req METHOD PATH [curl args...]: status code to stdout; body in $T/b, headers in $T/h
req() {
  m=$1 p=$2; shift 2
  curl -s --noproxy 127.0.0.1 --globoff --path-as-is -m 20 -X "$m" -o "$T/b" -D "$T/h" -w '%{http_code}' "$@" "$U$p"
}
expect() { # expect WANT METHOD PATH [args]: assert the status
  want=$1; shift
  got=$(req "$@") || true
  [ "$got" = "$want" ] || die "$* -> $got, want $want; body: $(head -c 300 "$T/b")"
  ok
}
hdr() { tr -d '\r' < "$T/h" | sed -n "s/^$1: //Ip" | head -1; }
body_is() { [ "$(cat "$T/b")" = "$1" ] || die "body '$(head -c 300 "$T/b")' != '$1'"; ok; }
body_has() { grep -q -- "$1" "$T/b" || die "body lacks '$1': $(head -c 400 "$T/b")"; ok; }
sha() { sha256sum "$1" | cut -d' ' -f1; }
gen() { head -c "$2" /dev/zero | tr '\0' "$3" > "$1"; }

PHOTOS=$(dir_id photos); DOCS=$(dir_id docs)
[ -n "$PHOTOS" ] && [ -n "$DOCS" ] || die "fixture ids"

start
echo "dav.sh: server $U"

# ---------------------------------------------------------------- read-only DAV (default)
# OPTIONS reaches the share (OkCore 0.3 final write_handler): DAV class 1 and the read-only Allow
expect 200 OPTIONS /dav/
[ "$(hdr DAV)" = 1 ] || die "OPTIONS DAV header: '$(hdr DAV)'"; ok
[ "$(hdr Allow)" = "OPTIONS, PROPFIND, HEAD, GET" ] || die "OPTIONS Allow header"; ok
expect 200 OPTIONS /dav/photos/
expect 403 OPTIONS /dav/ -H 'Sec-Fetch-Site: cross-site'
expect 405 OPTIONS /v1/dirs
expect 207 PROPFIND /dav/ -H 'Depth: 1'
for d in docs empty music photos; do body_has "<D:href>/dav/$d/</D:href>"; done
expect 207 PROPFIND /dav/ -H 'Depth: 0'
grep -q '/dav/docs/' "$T/b" && die "Depth 0 listed children"; ok
expect 207 PROPFIND /dav/photos/2024 -H 'Depth: 1'
body_has '<D:href>/dav/photos/2024/trip/</D:href>'
body_has '<D:getcontentlength>65536</D:getcontentlength>'
expect 207 PROPFIND /dav/photos/2024/cat.jpg -H 'Depth: 0' -H 'Content-Type: application/xml' \
  --data-binary '<?xml version="1.0"?><d:propfind xmlns:d="DAV:" xmlns:x="urn:x"><d:prop><d:getetag/><x:color/><d:getlastmodified/></d:prop></d:propfind>'
body_has '<D:getetag>"c5072ed2d3a6106197bfbc726aeb7fc4837e05daaa41303ce74cfdad4842f40d"</D:getetag>'
body_has '<color xmlns="urn:x"/>'
body_has 'HTTP/1.1 404 Not Found'
# Go: PROPFIND without Depth (infinity) is 403 propfind-finite-depth
expect 403 PROPFIND /dav/photos/ --data-binary '<D:propfind xmlns:D="DAV:"><D:propname/></D:propfind>'
body_has '<D:propfind-finite-depth/>'
expect 207 PROPFIND /dav/photos/ -H 'Depth: 0' --data-binary '<D:propfind xmlns:D="DAV:"><D:propname/></D:propfind>'
body_has '<D:resourcetype/>'
expect 400 PROPFIND /dav/photos/ -H 'Depth: 1' --data-binary '<D:propfind xmlns:D="DAV:"><D:prop></D:propfind>'
expect 400 PROPFIND /dav/photos/ -H 'Depth: 1' --data-binary '<!DOCTYPE x [<!ENTITY a "b">]><D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>'
expect 400 PROPFIND /dav/photos/ -H 'Depth: 2'
expect 404 PROPFIND /dav/nope/ -H 'Depth: 0'
expect 404 PROPFIND /dav/photos/nope -H 'Depth: 0'
expect 404 PROPFIND /dav/photos/cover.png/ -H 'Depth: 0'
expect 207 PROPFIND '/dav/music/albums/live' -H 'Depth: 1'
body_has '<D:href>/dav/music/albums/live/01-intro.flac</D:href>'

ctl get "$DOCS" readme.txt "$T/readme.ref" > /dev/null
ctl get "$PHOTOS" 2024/trip/beach.raw "$T/beach.ref" > /dev/null
expect 200 GET /dav/docs/readme.txt
cmp -s "$T/b" "$T/readme.ref" || die "GET bytes differ from okdiskctl get"; ok
[ "$(hdr ETag)" = "\"$(sha "$T/readme.ref")\"" ] || die "etag"; ok
expect 206 GET /dav/docs/readme.txt -H 'Range: bytes=0-9'
body_is readme.txt
expect 200 HEAD /dav/photos/cover.png -I
[ "$(hdr Content-Length)" = 12288 ] || die "HEAD length"; ok
expect 403 GET /dav/photos/2024
expect 403 GET /dav/
expect 404 GET /dav/photos/missing.jpg
expect 404 GET /dav/photos/cover.png/
expect 400 GET /dav/photos/%2e%2e/docs
expect 400 GET /dav/photos/a%2Fb
expect 400 GET /dav//photos
expect 400 GET /dav/photos/%zz
expect 403 GET /dav/docs/readme.txt -H 'Origin: http://evil.example'
expect 403 GET /dav/docs/readme.txt -H 'Sec-Fetch-Site: cross-site'
expect 200 GET /dav/docs/readme.txt -H 'Sec-Fetch-Site: same-origin'
expect 400 GET /dav/docs/readme.txt --data-binary x
for m in PUT MKCOL DELETE PROPPATCH LOCK UNLOCK; do expect 405 "$m" /dav/photos/new.txt; done
expect 405 MOVE /dav/photos/cover.png -H "Destination: $U/dav/photos/c2.png"
expect 405 COPY /dav/photos/cover.png -H "Destination: $U/dav/photos/c2.png"
[ "$(hdr Allow)" = "OPTIONS, PROPFIND, HEAD, GET" ] || die "405 allow header"; ok
expect 405 TRACE /dav/
# not ours: the caller answers (scratch host: 404)
expect 404 GET /davx
expect 404 GET /_okdisk/v1/stat'?root=photos'

# ---------------------------------------------------------------- direct API, read-only share
A='-H X-OKDisk-API:1'
expect 200 GET '/_okdisk/v1/stat?root=photos' $A
body_is '{"dir":true,"mtime":-1,"size":0}'
[ "$(hdr X-OKDisk-API)" = 1 ] || die "direct echo header"; ok
expect 200 GET '/_okdisk/v1/stat?root=photos/2024' $A
expect 503 GET '/_okdisk/v1/stat?root=photos/nope' $A
body_is '{"error":"offline"}'
expect 503 GET '/_okdisk/v1/stat?root=nope' $A
expect 404 GET '/_okdisk/v1/file?root=photos&path=.okphotos/root.json' $A
body_is '{"error":"missing"}'
LIB=0123456789abcdef0123456789abcdef
ID="library=$LIB&role=working"
expect 503 GET "/_okdisk/v1/stat?root=photos&path=cover.png&$ID" $A
expect 400 GET "/_okdisk/v1/stat?root=photos&path=cover.png" $A
expect 400 GET "/_okdisk/v1/stat?root=photos&bogus=1" $A
expect 400 GET "/_okdisk/v1/stat?root=photos&root=docs" $A
expect 400 GET "/_okdisk/v1/nope?root=photos" $A
expect 400 POST "/_okdisk/v1/stat?root=photos" $A
expect 403 POST "/_okdisk/v1/mkdir?root=photos&path=x&$ID" $A
body_is '{"error":"readonly"}'
expect 403 GET '/_okdisk/v1/stat?root=photos' $A -H 'Origin: http://evil.example'

# ---------------------------------------------------------------- write gate
ctl browse "$PHOTOS" > "$T/before.json"
printf 'okdisk-dav-writable-fixture 1\n' > "$ROOT/.okdisk-dav-writable"
chmod 0620 "$ROOT/.okdisk-dav-writable"
expect 405 PUT /dav/photos/new.txt --data-binary hi        # group-writable marker: refused
chmod 0600 "$ROOT/.okdisk-dav-writable"
printf 'okdisk-dav-writable-fixture 2\n' > "$ROOT/.okdisk-dav-writable"
expect 405 PUT /dav/photos/new.txt --data-binary hi        # wrong content: refused
ln -sf /dev/null "$T/sym" && rm -f "$ROOT/.okdisk-dav-writable" && ln -s "$T/sym" "$ROOT/.okdisk-dav-writable"
expect 405 PUT /dav/photos/new.txt --data-binary hi        # symlink: refused
rm -f "$ROOT/.okdisk-dav-writable"
printf 'okdisk-dav-writable-fixture 1\n' > "$ROOT/.okdisk-dav-writable"
mv "$ROOT/.okdisk-insights-pilot" "$ROOT/.pilot.away"
expect 503 PUT /dav/photos/new.txt --data-binary hi        # not a pilot fixture: main.c refuses first
body_has fixture_invalid
mv "$ROOT/.pilot.away" "$ROOT/.okdisk-insights-pilot"
ctl browse "$PHOTOS" | cmp -s - "$T/before.json" || die "a refused write changed the catalog"; ok

# ---------------------------------------------------------------- DAV writes (gate open)
expect 200 OPTIONS /dav/photos/
[ "$(hdr DAV)" = "1, 2" ] && [ "$(hdr Allow)" = "OPTIONS, PROPFIND, HEAD, GET, PUT, MKCOL, DELETE, MOVE, COPY, PROPPATCH, LOCK, UNLOCK" ] ||
  die "writable OPTIONS headers"; ok
expect 405 PUT /dav/photos/2024 --data-binary x
[ "$(hdr Allow)" = "OPTIONS, PROPFIND, HEAD, GET, PUT, MKCOL, DELETE, MOVE, COPY, PROPPATCH, LOCK, UNLOCK" ] || die "rw allow header"; ok
gen "$T/big" 300000 b
expect 201 PUT /dav/photos/new.bin --data-binary @"$T/big"
ctl get "$PHOTOS" new.bin "$T/new.ref" > /dev/null
cmp -s "$T/big" "$T/new.ref" || die "PUT bytes not in the engine"; ok
expect 200 GET /dav/photos/new.bin
cmp -s "$T/b" "$T/big" || die "GET after PUT"; ok
printf 'v2' > "$T/v2"
expect 204 PUT /dav/photos/new.bin --data-binary @"$T/v2"
expect 200 GET /dav/photos/new.bin
body_is v2
expect 412 PUT /dav/photos/new.bin -H 'If-None-Match: *' --data-binary x
expect 412 PUT /dav/photos/new.bin -H 'If-Match: "0000"' --data-binary x
expect 204 PUT /dav/photos/new.bin -H "If-Match: \"$(sha "$T/v2")\"" --data-binary @"$T/v2"
expect 201 PUT /dav/photos/empty.txt -H 'Content-Length: 0' --data-binary ''
expect 200 GET /dav/photos/empty.txt
[ ! -s "$T/b" ] || die "empty file not empty"; ok
expect 409 PUT /dav/photos/no/such/dir/f.txt --data-binary x
expect 409 PUT /dav/nosuchdir/f.txt --data-binary x
expect 405 PUT /dav/photos/2024 --data-binary x
expect 403 PUT /dav/photos --data-binary x
expect 409 PUT /dav/photos/f.txt/ --data-binary x
expect 400 PUT /dav/photos/f.txt -H 'Content-Range: bytes 0-0/1' --data-binary x
expect 412 PUT /dav/photos/f.txt -H 'If: (<opaquelocktoken:x>)' --data-binary x
expect 201 MKCOL /dav/photos/newdir
expect 405 MKCOL /dav/photos/newdir
expect 409 MKCOL /dav/photos/a/b
expect 400 MKCOL /dav/photos/m2 --data-binary x
expect 403 MKCOL /dav/photos
ctl browse "$PHOTOS" newdir > /dev/null || die "MKCOL not in the engine"; ok
expect 201 COPY /dav/photos/new.bin -H "Destination: $U/dav/photos/newdir/copy.bin"
expect 200 GET /dav/photos/newdir/copy.bin
body_is v2
expect 412 COPY /dav/photos/cover.png -H "Destination: /dav/photos/newdir/copy.bin" -H 'Overwrite: F'
expect 204 COPY /dav/photos/cover.png -H "Destination: /dav/photos/newdir/copy.bin"
expect 200 GET /dav/photos/newdir/copy.bin
ctl get "$PHOTOS" cover.png "$T/cover.ref" > /dev/null
cmp -s "$T/b" "$T/cover.ref" || die "COPY overwrite bytes"; ok
expect 201 COPY /dav/photos/cover.png -H "Destination: http://$HOSTPORT/dav/docs/cover-copy.png"
ctl get "$DOCS" cover-copy.png "$T/cc.ref" > /dev/null && cmp -s "$T/cc.ref" "$T/cover.ref" || die "cross-dir COPY"; ok
expect 201 COPY /dav/photos/newdir -H "Destination: /dav/photos/newdir2"
expect 502 COPY /dav/photos/cover.png -H "Destination: http://other.example/dav/photos/x.png"
expect 502 COPY /dav/photos/cover.png -H "Destination: /elsewhere/x.png"
expect 403 COPY /dav/photos/cover.png -H "Destination: /dav/photos/cover.png"
expect 403 COPY /dav/photos/cover.png -H "Destination: /dav/docs"
expect 409 COPY /dav/photos/cover.png -H "Destination: /dav/photos/zz/x.png"
expect 409 COPY /dav/photos/cover.png -H "Destination: /dav/nosuch/x.png"
expect 400 COPY /dav/photos/cover.png
expect 201 MOVE /dav/photos/newdir/copy.bin -H "Destination: /dav/photos/moved.bin"
expect 404 GET /dav/photos/newdir/copy.bin
expect 200 GET /dav/photos/moved.bin
expect 201 MOVE /dav/photos/newdir -H "Destination: /dav/photos/renamed"
expect 207 PROPFIND /dav/photos/renamed -H 'Depth: 0'
expect 403 MOVE /dav/photos/2024 -H "Destination: /dav/photos/2024/trip/inner"
expect 204 MOVE /dav/photos/moved.bin -H "Destination: /dav/photos/new.bin"
expect 200 GET /dav/photos/new.bin
cmp -s "$T/b" "$T/cover.ref" || die "MOVE overwrite bytes"; ok
expect 201 MOVE /dav/docs/cover-copy.png -H "Destination: /dav/photos/from-docs.png"
expect 404 GET /dav/docs/cover-copy.png
expect 200 GET /dav/photos/from-docs.png
expect 403 MOVE /dav/photos/cover.png -H "Destination: /dav/docs"
expect 207 PROPPATCH /dav/photos/new.bin --data-binary '<D:propertyupdate xmlns:D="DAV:"><D:set><D:prop><D:getlastmodified>x</D:getlastmodified></D:prop></D:set></D:propertyupdate>'
body_has 'HTTP/1.1 400 Bad Request'
expect 400 PROPPATCH /dav/photos/new.bin --data-binary '<D:propertyupdate xmlns:D="DAV:"/>'
# Go: an empty LOCK body is a refresh, which needs the lock token in If
expect 412 LOCK /dav/photos/new.bin
expect 204 DELETE /dav/photos/from-docs.png
expect 404 DELETE /dav/photos/from-docs.png
expect 400 DELETE /dav/photos/renamed -H 'Depth: 0'
expect 204 DELETE /dav/photos/renamed
expect 403 DELETE /dav/photos
expect 403 DELETE /dav/
ctl trash-list | grep -q '"path":"from-docs.png"' || die "DELETE did not go to the bin"; ok
ctl trash-list | grep -q '"path":"renamed"' || die "folder DELETE did not go to the bin"; ok

# ---------------------------------------------------------------- direct API writes
MARK='{"format":"okphotos-root","version":1,"library_id":"'$LIB'","role":"working","extra":[1,2]}'
expect 400 POST "/_okdisk/v1/init?root=photos" $A --data-binary '{"format":"okphotos-root","version":1,"library_id":"'$LIB'","role":"working","Role":"x"}'
expect 400 POST "/_okdisk/v1/init?root=photos" $A --data-binary '{"format":"okphotos-root","version":1,"library_id":"'$LIB'","role":"working","role":"working"}'
expect 400 POST "/_okdisk/v1/init?root=photos&$ID" $A --data-binary "$MARK"
expect 204 POST "/_okdisk/v1/init?root=photos" $A --data-binary "$MARK"
[ "$(hdr X-OKDisk-API)" = 1 ] || die "204 echo"; ok
expect 409 POST "/_okdisk/v1/init?root=photos" $A --data-binary "$MARK"
expect 200 GET "/_okdisk/v1/file?root=photos&path=.okphotos/root.json" $A
body_is "$MARK"
expect 200 GET "/_okdisk/v1/stat?root=photos&path=cover.png&$ID" $A
body_is '{"dir":false,"mtime":-1,"size":12288}'
expect 503 GET "/_okdisk/v1/stat?root=photos&path=cover.png&library=$LIB&role=picked" $A
expect 503 GET "/_okdisk/v1/stat?root=photos&path=cover.png&library=ffffffffffffffffffffffffffffffff&role=working" $A
expect 404 GET "/_okdisk/v1/stat?root=photos&path=nope.png&$ID" $A
expect 200 GET "/_okdisk/v1/file?root=photos&path=2024/cat.jpg&$ID" $A
ctl get "$PHOTOS" 2024/cat.jpg "$T/cat.ref" > /dev/null
cmp -s "$T/b" "$T/cat.ref" || die "direct file bytes"; ok
[ "$(hdr X-Content-SHA256)" = "$(sha "$T/cat.ref")" ] || die "X-Content-SHA256"; ok
expect 400 GET "/_okdisk/v1/file?root=photos&path=2024&$ID" $A
expect 200 GET "/_okdisk/v1/hash?root=photos&path=2024/cat.jpg&$ID" $A
body_is "{\"sha256\":\"$(sha "$T/cat.ref")\",\"size\":65536}"
expect 200 GET "/_okdisk/v1/walk?root=photos&path=2024&$ID" $A
[ "$(hdr Content-Type)" = application/x-ndjson ] || die "walk type"; ok
body_has '{"path":"2024/cat.jpg","size":65536,"mtime":-1}'
body_has '{"path":"2024/trip/beach.raw","size":786432,"mtime":-1}'
[ "$(tail -n 1 "$T/b")" = '{"done":true}' ] || die "walk end"; ok
expect 200 GET "/_okdisk/v1/walk?root=photos&$ID" $A
body_has '{"path":".okphotos/root.json"'
expect 400 GET "/_okdisk/v1/walk?root=photos&path=cover.png&$ID" $A
expect 204 POST "/_okdisk/v1/mkdir?root=photos&path=lib/a/b&$ID" $A
expect 204 POST "/_okdisk/v1/mkdir?root=photos&path=lib/a/b&$ID" $A
expect 409 POST "/_okdisk/v1/mkdir?root=photos&path=LIB/c&$ID" $A
printf 'hello' > "$T/hello"
expect 204 POST "/_okdisk/v1/put?root=photos&path=lib/a/h.txt&$ID" $A --data-binary @"$T/hello"
ctl get "$PHOTOS" lib/a/h.txt "$T/h.ref" > /dev/null && cmp -s "$T/h.ref" "$T/hello" || die "direct put"; ok
expect 409 POST "/_okdisk/v1/put?root=photos&path=lib/a/h.txt&$ID" $A --data-binary @"$T/hello"
expect 409 POST "/_okdisk/v1/put?root=photos&path=lib/a/H.TXT&$ID" $A --data-binary @"$T/hello"
expect 404 POST "/_okdisk/v1/put?root=photos&path=lib/zz/h.txt&$ID" $A --data-binary @"$T/hello"
expect 400 POST "/_okdisk/v1/put?root=photos&path=lib/.OKPhotos/Root.JSON&$ID" $A --data-binary @"$T/hello"
expect 400 POST "/_okdisk/v1/put?root=photos&path=/abs&$ID" $A --data-binary @"$T/hello"
expect 400 POST "/_okdisk/v1/put?root=photos&path=a/../b&$ID" $A --data-binary @"$T/hello"
expect 204 POST "/_okdisk/v1/put?root=photos&path=lib/a/z.txt&$ID" $A --data-binary ''
expect 503 POST "/_okdisk/v1/put?root=photos/lib&path=a/y.txt&$ID" $A --data-binary ''   # no marker under the prefix
expect 503 POST "/_okdisk/v1/put?root=photos&path=lib/a/y.txt&library=$LIB&role=backup" $A --data-binary ''
expect 204 POST "/_okdisk/v1/rename?root=photos&path=lib/a/h.txt&to=lib/a/H2.txt&$ID" $A
expect 204 POST "/_okdisk/v1/rename?root=photos&path=lib/a/H2.txt&to=lib/a/h2.TXT&$ID" $A
expect 409 POST "/_okdisk/v1/rename?root=photos&path=lib/a/h2.TXT&to=lib/a/Z.txt&$ID" $A
expect 400 POST "/_okdisk/v1/rename?root=photos&path=lib/a&to=lib/q&$ID" $A
expect 404 POST "/_okdisk/v1/rename?root=photos&path=lib/a/h2.TXT&to=lib/none/x&$ID" $A
expect 400 POST "/_okdisk/v1/remove?root=photos&path=lib/a&$ID" $A
expect 204 POST "/_okdisk/v1/remove?root=photos&path=lib/a/h2.TXT&$ID" $A
expect 404 POST "/_okdisk/v1/remove?root=photos&path=lib/a/h2.TXT&$ID" $A
expect 409 POST "/_okdisk/v1/rmdir?root=photos&path=lib/a&$ID" $A
expect 204 POST "/_okdisk/v1/rmdir?root=photos&path=lib/a/b&$ID" $A
expect 400 POST "/_okdisk/v1/rmdir?root=photos&path=cover.png&$ID" $A
# previews root and replace
PV="library=$LIB&role=previews"
expect 204 POST "/_okdisk/v1/init?root=docs" $A --data-binary '{"format":"okphotos-root","version":1,"library_id":"'$LIB'","role":"previews"}'
S64=$(printf x | sha256sum | cut -d' ' -f1); AA=$(printf %.2s "$S64")
expect 404 POST "/_okdisk/v1/replace?root=docs&path=thumbnails/$AA/$S64.jpg&$PV" $A --data-binary one
expect 204 POST "/_okdisk/v1/mkdir?root=docs&path=thumbnails/$AA&$PV" $A
expect 204 POST "/_okdisk/v1/replace?root=docs&path=thumbnails/$AA/$S64.jpg&$PV" $A --data-binary one
expect 204 POST "/_okdisk/v1/replace?root=docs&path=thumbnails/$AA/$S64.jpg&$PV" $A --data-binary two
expect 200 GET "/_okdisk/v1/file?root=docs&path=thumbnails/$AA/$S64.jpg&$PV" $A
body_is two
expect 409 POST "/_okdisk/v1/put?root=docs&path=thumbnails/$AA/$S64.jpg&$PV" $A --data-binary three
expect 400 POST "/_okdisk/v1/replace?root=docs&path=thumbnails/$AA/x.jpg&$PV" $A --data-binary x
expect 400 POST "/_okdisk/v1/replace?root=photos&path=thumbnails/$AA/$S64.jpg&$ID" $A --data-binary x
expect 503 POST "/_okdisk/v1/replace?root=photos&path=thumbnails/$AA/$S64.jpg&$PV" $A --data-binary x

# ---------------------------------------------------------------- batch
J='-H Content-Type:application/json'
expect 200 POST "/_okdisk/v1/batch?root=photos&$ID" $A $J --data-binary '{"paths":["cover.png","nope.png","2024","cover.png"]}'
[ "$(hdr X-OKDisk-Count)" = 4 ] || die "batch count"; ok
[ -z "$(hdr X-OKDisk-More)" ] || die "More only for ranges"; ok
B=$(hdr Content-Type | sed -n 's/^multipart\/mixed; boundary=\(okdisk-[0-9a-f]\{32\}\)$/\1/p')
[ -n "$B" ] || die "batch content type: $(hdr Content-Type)"; ok
tr -d '\r' < "$T/b" | grep -c '^X-Content-SHA256: '"$(sha "$T/cover.ref")"'$' | grep -qx 2 || die "two cover parts"; ok
tr -d '\r' < "$T/b" | grep -q '^X-OKDisk-Error: invalid$' || die "folder part"; ok
tr -d '\r' < "$T/b" | tail -n 5 | grep -q '^X-OKDisk-Error: missing$' || die "missing part last"; ok
[ "$(tail -c "$((${#B} + 6))" "$T/b" | tr -d '\r\n')" = "--$B--" ] || die "closing boundary"; ok
expect 200 POST "/_okdisk/v1/batch?root=photos&$ID" $A -H 'Content-Type: application/json; charset=utf-8' --data-binary '{"directory":"2024/trip","from":"","to":"z","limit":1}'
[ "$(hdr X-OKDisk-More)" = true ] && [ "$(hdr X-OKDisk-Count)" = 1 ] || die "range more"; ok
body_has 'X-OKDisk-Path: 2024%2Ftrip%2Fbeach.raw'
expect 200 POST "/_okdisk/v1/batch?root=photos&$ID" $A $J --data-binary '{"directory":"2024","names":["cat.jpg"]}'
body_has "X-OKDisk-Index: 0"
expect 400 POST "/_okdisk/v1/batch?root=photos&$ID" $A $J --data-binary '{"paths":[]}'
expect 400 POST "/_okdisk/v1/batch?root=photos&$ID" $A $J --data-binary '{"paths":["a"],"names":["b"]}'
expect 400 POST "/_okdisk/v1/batch?root=photos&$ID" $A $J --data-binary '{"directory":"","from":"b","to":"a","limit":1}'
expect 400 POST "/_okdisk/v1/batch?root=photos&$ID" $A -H 'Content-Type: text/plain' --data-binary '{"paths":["a"]}'
expect 400 GET "/_okdisk/v1/batch?root=photos&$ID" $A
expect 404 POST "/_okdisk/v1/batch?root=photos&$ID" $A $J --data-binary '{"directory":"zz","from":"","to":"z","limit":3}'

# ---------------------------------------------------------------- one mutation lock for DAV and /v1
# A DAV DELETE with If-Match (stat, compare, delete) races a /v1 PUT of new bytes to the same file.
# Both modules mutate under a->data_mu, so either the PUT lands first (the DELETE then sees another
# sha: 412) or the DELETE does (the PUT then creates the file): the new bytes always survive.
printf 'old-bytes' > "$T/race.x"; printf 'new-bytes!' > "$T/race.y"
XS=$(sha "$T/race.x")
r=0
while [ "$r" -lt 40 ]; do
  case $(req PUT /dav/photos/race.bin --data-binary @"$T/race.x") in 201 | 204) ;; *) die "race setup" ;; esac
  curl -s --noproxy 127.0.0.1 -m 20 -o /dev/null -w '%{http_code}' -X DELETE -H "If-Match: \"$XS\"" \
    "$U/dav/photos/race.bin" > "$T/race.d" &
  p1=$!
  curl -s --noproxy 127.0.0.1 -m 20 -o /dev/null -w '%{http_code}' -X PUT --data-binary @"$T/race.y" \
    "$U/v1/dirs/$PHOTOS/files/race.bin" > "$T/race.p" &
  p2=$!
  wait "$p1" || true; wait "$p2" || true
  dc=$(cat "$T/race.d"); pc=$(cat "$T/race.p")
  case $dc in 204|412) ;; *) die "race round $r: DELETE $dc" ;; esac
  case $pc in 200|201) ;; *) die "race round $r: PUT $pc" ;; esac
  gc=$(req GET /dav/photos/race.bin)
  [ "$gc" = 200 ] && cmp -s "$T/b" "$T/race.y" || die "lost update in round $r: DELETE $dc, PUT $pc, then GET $gc"
  r=$((r + 1))
done
ok
expect 204 DELETE /dav/photos/race.bin

# ---------------------------------------------------------------- gate closes again, per request
rm -f "$ROOT/.okdisk-dav-writable"
expect 405 PUT /dav/photos/after.txt --data-binary x
expect 403 POST "/_okdisk/v1/mkdir?root=photos&path=after&$ID" $A
expect 200 GET "/_okdisk/v1/stat?root=photos&path=cover.png&$ID" $A

# ---------------------------------------------------------------- concurrency (a->data_mu serialises)
i=0; pids=; : > "$T/par"
while [ "$i" -lt 8 ]; do
  ( curl -s --noproxy 127.0.0.1 -m 20 -o "$T/p$i" "$U/dav/photos/2024/trip/beach.raw" && cmp -s "$T/p$i" "$T/beach.ref" && echo ok >> "$T/par" ) &
  pids="$pids $!"
  i=$((i + 1))
done
for p in $pids; do wait "$p" || true; done
[ "$(wc -l < "$T/par")" = 8 ] || die "parallel GETs"; ok

# ---------------------------------------------------------------- isolation
[ ! -e "$ROOT/.okdisk-dav-tmp" ] || die "staging outside the per-run directory"; ok
set -- "$ROOT"/native/tmp/run.*
[ $# = 1 ] && [ -d "$1/dav" ] || die "no per-run DAV staging directory: $*"; ok
RUN=$1
[ -z "$(find "$RUN/dav" -mindepth 1 2> /dev/null)" ] || die "staging files left behind"; ok
[ "$(stat -c %a "$RUN")" = 700 ] && [ "$(stat -c %a "$RUN/dav")" = 700 ] || die "staging dir mode"; ok
ctl check > "$T/check.json" || die "engine check failed: $(cat "$T/check.json")"; ok
kill -0 "$PID" || die "server died"
stop
[ ! -e "$RUN" ] || die "the empty run staging directory was left behind"; ok
# a sanitizer build (ASan/UBSan/LSan) reports on stderr; any report fails the run
if grep -Eq 'Sanitizer|runtime error' "$T/server.err"; then die "sanitizer report: $(head -c 2000 "$T/server.err")"; fi
echo "dav.sh: $pass checks passed"

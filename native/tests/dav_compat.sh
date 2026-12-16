#!/bin/sh
# native/tests/dav_compat.sh - WebDAV and direct-API parity of the native share with the Go
# share (linux/dav): class 2 locks (LOCK/UNLOCK, refresh, Timeout, If, protection of every
# mutation and of direct writes), PROPFIND/PROPPATCH XML and dead properties, modification times
# (X-OC-Mtime, getlastmodified, Last-Modified, conditional requests), COPY/MOVE inside a
# directory and across directories, Destination handling and status codes.
#
#   BIN=/abs/okdisk-native CLI=/abs/okdiskctl [GO_DAV=/abs/okdisk-dav] sh native/tests/dav_compat.sh
#
# Run from the repository root. Everything happens in fresh pilot fixtures under a new
# `mktemp -d build/davcompat.XXXXXX` (removed on success, kept on failure); only 127.0.0.1 is
# contacted (curl --noproxy). With GO_DAV (the Go okdisk-dav of `make build-server`) the script
# also runs the same request sequence against the Go share on a twin fixture and compares status
# codes, the DAV headers and normalised XML bodies, and serves a share the Go server wrote
# (modification times, folders) with the native daemon. Without GO_DAV that part is skipped
# (native-check needs no Go).
set -eu
umask 077

die() { echo "dav_compat.sh: FAIL: $*" >&2; exit 1; }
[ -n "${BIN:-}" ] && [ -n "${CLI:-}" ] || die "set BIN and CLI (absolute paths)"
case $BIN in /*) ;; *) die "BIN must be absolute" ;; esac
case $CLI in /*) ;; *) die "CLI must be absolute" ;; esac
[ -x "$BIN" ] && [ -x "$CLI" ] || die "BIN and CLI must be executables"
GO_DAV=${GO_DAV:-}
if [ -n "$GO_DAV" ]; then
  case $GO_DAV in /*) ;; *) die "GO_DAV must be absolute" ;; esac
  [ -x "$GO_DAV" ] || die "GO_DAV must be an executable"
fi
[ -f pilot/fixture.sh ] || die "run from the repository root"
command -v curl > /dev/null || die "curl is required"
mkdir -p build
T=$(mktemp -d "$PWD/build/davcompat.XXXXXX")
T=$(cd "$T" && pwd -P)
PID=
GPID=
pass=0
cleanup() {
  st=$?
  if [ -n "$PID" ]; then kill "$PID" 2> /dev/null || true; wait "$PID" 2> /dev/null || true; fi
  if [ -n "$GPID" ]; then kill "$GPID" 2> /dev/null || true; wait "$GPID" 2> /dev/null || true; fi
  if [ "$st" = 0 ]; then rm -rf "$T"; else echo "dav_compat.sh: kept $T for inspection" >&2; fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP

ok() { pass=$((pass + 1)); }
ROOT=$T/fx
sh pilot/fixture.sh "$ROOT" "$CLI" > /dev/null
ctl() { "$CLI" --state "$ROOT/state" "$@"; }
dir_id() { "$CLI" --state "$1/state" status | tr '{' '\n' | sed -n "s/.*\"id\":\"\([0-9a-f]\{32\}\)\",\"name\":\"$2\".*/\1/p" | head -1; }
PHOTOS=$(dir_id "$ROOT" photos); DOCS=$(dir_id "$ROOT" docs); MUSIC=$(dir_id "$ROOT" music)
[ -n "$PHOTOS" ] && [ -n "$DOCS" ] && [ -n "$MUSIC" ] || die "fixture ids"

start() { # start FIXTURE_ROOT
  : > "$T/out"
  "$BIN" --fixture "$1" --cli "$CLI" --port 0 > "$T/out" 2> "$T/server.err" &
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
stop() { # a sanitizer build (ASan/UBSan/LSan) reports on stderr; any report fails the run
  kill -INT "$PID"; wait "$PID" || true; PID=
  if grep -Eq 'Sanitizer|runtime error' "$T/server.err"; then die "sanitizer report: $(head -c 2000 "$T/server.err")"; fi
}

# req METHOD PATH [curl args...]: status code to stdout; body in $T/b, headers in $T/h
req() {
  m=$1 p=$2; shift 2
  curl -s --noproxy 127.0.0.1 --globoff --path-as-is -m 30 -X "$m" -o "$T/b" -D "$T/h" -w '%{http_code}' "$@" "$U$p"
}
expect() { # expect WANT METHOD PATH [args]
  want=$1; shift
  got=$(req "$@") || true
  [ "$got" = "$want" ] || die "$* -> $got, want $want; body: $(head -c 400 "$T/b")"
  ok
}
hdr() { tr -d '\r' < "$T/h" | sed -n "s/^$1: //Ip" | head -1; }
hdr_is() { [ "$(hdr "$1")" = "$2" ] || die "header $1: '$(hdr "$1")', want '$2'"; ok; }
no_hdr() { [ -z "$(hdr "$1")" ] || die "unexpected header $1: $(hdr "$1")"; ok; }
body_is() { [ "$(cat "$T/b")" = "$1" ] || die "body '$(head -c 400 "$T/b")' != '$1'"; ok; }
body_has() { grep -qF -- "$1" "$T/b" || die "body lacks '$1': $(head -c 600 "$T/b")"; ok; }
body_lacks() { ! grep -qF -- "$1" "$T/b" || die "body has '$1': $(head -c 600 "$T/b")"; ok; }
empty_body() { [ ! -s "$T/b" ] || die "body not empty: $(head -c 200 "$T/b")"; ok; }
sha() { sha256sum "$1" | cut -d' ' -f1; }
token() { hdr Lock-Token | sed 's/^<\(.*\)>$/\1/'; }
XML='-H Content-Type:application/xml'
LOCKX='<?xml version="1.0"?><D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype><D:owner><D:href>me</D:href></D:owner></D:lockinfo>'
LOCKS='<D:lockinfo xmlns:D="DAV:"><D:lockscope><D:shared/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockinfo>'
writable() { printf 'okdisk-dav-writable-fixture 1\n' > "$1/.okdisk-dav-writable"; chmod 0600 "$1/.okdisk-dav-writable"; }

start "$ROOT"
echo "dav_compat.sh: server $U"

# ================================================================ read-only share (class 1)
expect 200 OPTIONS /dav/photos/
hdr_is DAV 1
hdr_is Allow "OPTIONS, PROPFIND, HEAD, GET"
for m in LOCK UNLOCK; do
  expect 405 "$m" /dav/photos/cover.png
  hdr_is Allow "OPTIONS, PROPFIND, HEAD, GET"
done
# PROPFIND needs a finite Depth (Go: 403 propfind-finite-depth)
expect 403 PROPFIND /dav/photos/
body_is '<D:error xmlns:D="DAV:"><D:propfind-finite-depth/></D:error>'
expect 403 PROPFIND /dav/photos/ -H 'Depth: infinity'
expect 400 PROPFIND /dav/photos/ -H 'Depth: 2'
# the root: displayname OKDisk, children sorted by name, no supportedlock entries read-only
expect 207 PROPFIND /dav/ -H 'Depth: 1'
body_has '<D:response><D:href>/dav/</D:href><D:propstat><D:prop><D:displayname>OKDisk</D:displayname><D:resourcetype><D:collection/></D:resourcetype><D:supportedlock/><D:lockdiscovery></D:lockdiscovery></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>'
[ "$(grep -o '<D:href>[^<]*</D:href>' "$T/b" | tr '\n' ' ')" = \
  "<D:href>/dav/</D:href> <D:href>/dav/docs/</D:href> <D:href>/dav/empty/</D:href> <D:href>/dav/music/</D:href> <D:href>/dav/photos/</D:href> " ] ||
  die "root listing order: $(grep -o '<D:href>[^<]*</D:href>' "$T/b" | tr '\n' ' ')"; ok
CAT=$(ctl get "$PHOTOS" 2024/cat.jpg "$T/cat.ref" > /dev/null && sha "$T/cat.ref")
expect 207 PROPFIND /dav/photos/2024/cat.jpg -H 'Depth: 0'
body_is "<?xml version=\"1.0\" encoding=\"utf-8\"?><D:multistatus xmlns:D=\"DAV:\"><D:response><D:href>/dav/photos/2024/cat.jpg</D:href><D:propstat><D:prop><D:displayname>cat.jpg</D:displayname><D:resourcetype/><D:getcontentlength>65536</D:getcontentlength><D:getcontenttype>image/jpeg</D:getcontenttype><D:getetag>\"$CAT\"</D:getetag><D:supportedlock/><D:lockdiscovery></D:lockdiscovery></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>"
expect 207 PROPFIND /dav/photos/2024/cat.jpg -H 'Depth: 0' $XML --data-binary \
  '<D:propfind xmlns:D="DAV:"><D:prop><D:current-user-privilege-set/><D:getlastmodified/><Z:x xmlns:Z="urn:z"/><y/></D:prop></D:propfind>'
body_has '<D:current-user-privilege-set><D:privilege><D:read/></D:privilege></D:current-user-privilege-set>'
body_has '<D:propstat><D:prop><D:getlastmodified/><x xmlns="urn:z"/><y xmlns=""/></D:prop><D:status>HTTP/1.1 404 Not Found</D:status></D:propstat>'
expect 207 PROPFIND /dav/photos/ -H 'Depth: 0' $XML --data-binary '<D:propfind xmlns:D="DAV:"><D:propname/></D:propfind>'
body_has '<D:displayname/><D:resourcetype/><D:supportedlock/><D:lockdiscovery/><D:current-user-privilege-set/>'
expect 400 PROPFIND /dav/photos/ -H 'Depth: 0' --data-binary '<D:propfind xmlns:D="DAV:"><D:prop><D:a><D:b/></D:a></D:prop></D:propfind>'
expect 400 PROPFIND /dav/photos/ -H 'Depth: 0' --data-binary '<D:propfind xmlns:D="DAV:"><D:allprop/><D:propname/></D:propfind>'
expect 400 PROPFIND /dav/photos/ -H 'Depth: 0' --data-binary '<!DOCTYPE x><D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>'
expect 400 PROPFIND /dav/photos/ -H 'Depth: 0' --data-binary '<D:propfind xmlns:D="DAV:"><D:allprop/>&bogus;</D:propfind>'
expect 207 PROPFIND /dav/photos/ -H 'Depth: 0' --data-binary '<D:propfind xmlns:D="DAV:"><D:allprop/><D:include><D:current-user-privilege-set/></D:include></D:propfind>'
body_has '<D:current-user-privilege-set>'
P65=$(i=0; while [ $i -lt 65 ]; do printf '<D:p%d/>' $i; i=$((i + 1)); done)
expect 413 PROPFIND /dav/photos/ -H 'Depth: 0' --data-binary "<D:propfind xmlns:D=\"DAV:\"><D:prop>$P65</D:prop></D:propfind>"
# GET: type by name, ETag, conditional requests, ranges
expect 200 GET /dav/photos/2024/cat.jpg
hdr_is Content-Type image/jpeg
hdr_is ETag "\"$CAT\""
no_hdr Last-Modified
expect 304 GET /dav/photos/2024/cat.jpg -H "If-None-Match: W/\"$CAT\""
expect 412 GET /dav/photos/2024/cat.jpg -H 'If-Match: "nope"'
expect 200 GET /dav/photos/2024/cat.jpg -H "If-Match: \"x\", \"$CAT\""
expect 206 GET /dav/photos/2024/cat.jpg -H 'Range: bytes=10-19'
[ "$(wc -c < "$T/b")" = 10 ] || die "range length"; ok
expect 416 GET /dav/photos/2024/cat.jpg -H 'Range: bytes=0-1,4-5'
expect 416 GET /dav/photos/2024/cat.jpg -H 'Range: bytes=-0'
expect 200 GET /dav/photos/2024/cat.jpg -H 'Range: bytes=0-9' -H 'If-Range: "stale"'
[ "$(wc -c < "$T/b")" = 65536 ] || die "stale If-Range must send the whole file"; ok
expect 200 GET /dav/photos/2024/cat.jpg -H 'Range: items=0-9'
expect 200 HEAD /dav/photos/2024/cat.jpg -H 'Range: bytes=0-9'
hdr_is Content-Length 65536
expect 403 GET /dav/photos/2024
expect 404 GET /dav/photos/2024/cat.jpg/
# If on a read: entity tags of the resource, tagged URIs, lock tokens nobody holds
expect 207 PROPFIND /dav/photos/2024/cat.jpg -H 'Depth: 0' -H "If: ([\"$CAT\"])"
expect 412 PROPFIND /dav/photos/2024/cat.jpg -H 'Depth: 0' -H 'If: (["0000"])'
expect 207 PROPFIND /dav/photos/2024/cat.jpg -H 'Depth: 0' -H 'If: (Not ["0000"])'
expect 207 PROPFIND /dav/photos/2024/ -H 'Depth: 0' -H "If: <http://$HOSTPORT/dav/photos/2024/cat.jpg> ([\"$CAT\"])"
expect 412 GET /dav/photos/2024/cat.jpg -H 'If: (<opaquelocktoken:00000000-0000-4000-8000-000000000000>)'
expect 400 GET /dav/photos/2024/cat.jpg -H 'If: garbage'
expect 400 GET /dav/photos/2024/cat.jpg -H 'If: (<>)'
expect 400 GET /dav/photos/2024/cat.jpg -H 'If: <http://evil.example/dav/x> (["a"])'

# ================================================================ writable share (class 2)
writable "$ROOT"
expect 200 OPTIONS /dav/
hdr_is DAV "1, 2"
hdr_is Allow "OPTIONS, PROPFIND, HEAD, GET, PUT, MKCOL, DELETE, MOVE, COPY, PROPPATCH, LOCK, UNLOCK"
expect 207 PROPFIND /dav/photos/cover.png -H 'Depth: 0'
body_has '<D:supportedlock><D:lockentry><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockentry><D:lockentry><D:lockscope><D:shared/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockentry></D:supportedlock>'
expect 405 PUT /dav/photos/2024 --data-binary x                # a collection (Go: no Allow; the host would add its own)
hdr_is Allow "OPTIONS, PROPFIND, HEAD, GET, PUT, MKCOL, DELETE, MOVE, COPY, PROPPATCH, LOCK, UNLOCK"

# ---- status codes of the methods (dav.go)
expect 403 MKCOL /dav/photos
expect 403 PUT /dav/photos --data-binary x
expect 403 DELETE /dav/photos
expect 400 MKCOL /dav/photos/withbody --data-binary x
expect 409 MKCOL /dav/photos/no/such
expect 409 PUT /dav/photos/x/ --data-binary x
expect 400 PUT /dav/photos/r.bin -H 'Content-Range: bytes 0-0/1' --data-binary x
expect 400 DELETE /dav/photos/cover.png --data-binary x
expect 400 PUT /dav/photos/m.bin -H 'X-OC-Mtime: soon' --data-binary x
expect 400 PUT /dav/photos/m.bin -H 'X-OC-Mtime: 1.5' --data-binary x
expect 400 MKCOL /dav/photos/m -H 'X-OC-Mtime: -1'

# ---- modification times: X-OC-Mtime, Last-Modified, getlastmodified, creationdate
expect 201 MKCOL /dav/photos/dated -H 'X-OC-Mtime: 1600000000'
expect 405 MKCOL /dav/photos/dated
expect 207 PROPFIND /dav/photos/dated -H 'Depth: 0'
body_has '<D:getlastmodified>Sun, 13 Sep 2020 12:26:40 GMT</D:getlastmodified><D:creationdate>2020-09-13T12:26:40Z</D:creationdate>'
printf 'dated bytes' > "$T/d1"
expect 201 PUT /dav/photos/dated/a.txt -H 'X-OC-Mtime: 1700000000' --data-binary @"$T/d1"
empty_body
expect 200 GET /dav/photos/dated/a.txt
hdr_is Last-Modified 'Tue, 14 Nov 2023 22:13:20 GMT'
hdr_is Content-Type text/plain
expect 304 GET /dav/photos/dated/a.txt -H 'If-Modified-Since: Tue, 14 Nov 2023 22:13:20 GMT'
expect 200 GET /dav/photos/dated/a.txt -H 'If-Modified-Since: Tue, 14 Nov 2023 22:13:19 GMT'
expect 412 PUT /dav/photos/dated/a.txt -H 'If-Unmodified-Since: Tue, 14 Nov 2023 22:13:19 GMT' --data-binary x
ctl browse "$PHOTOS" dated | grep -q '"name":"a.txt".*"mtime":{"seconds":1700000000' || die "mtime not in the catalog"; ok
printf 'v2' > "$T/d2"
expect 204 PUT /dav/photos/dated/a.txt -H 'X-OC-Mtime: 1710000000' --data-binary @"$T/d2"
expect 200 HEAD /dav/photos/dated/a.txt
hdr_is Last-Modified 'Sat, 09 Mar 2024 16:00:00 GMT'
hdr_is Content-Length 2

# ---- PROPPATCH: dead properties, the mtime aliases, 403 / 424 (meta.go)
PP() { printf '<?xml version="1.0"?><D:propertyupdate xmlns:D="DAV:" xmlns:Z="urn:x">%s</D:propertyupdate>' "$1"; }
expect 207 PROPPATCH /dav/photos/dated/a.txt $XML --data-binary "$(PP '<D:set><D:prop><Z:color Z:tone="dark">red &amp; blue</Z:color></D:prop></D:set>')"
body_is '<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:"><D:response><D:href>/dav/photos/dated/a.txt</D:href><D:propstat><D:prop><color xmlns="urn:x"/></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>'
expect 207 PROPFIND /dav/photos/dated/a.txt -H 'Depth: 0' --data-binary '<D:propfind xmlns:D="DAV:"><D:prop><Q:color xmlns:Q="urn:x"/></D:prop></D:propfind>'
body_has '<D:propstat><D:prop><color xmlns="urn:x" tone="dark">red &amp; blue</color></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>'
expect 207 PROPFIND /dav/photos/dated/a.txt -H 'Depth: 0'
body_has '<color xmlns="urn:x" tone="dark">red &amp; blue</color>'
expect 207 PROPFIND /dav/photos/dated/a.txt -H 'Depth: 0' --data-binary '<D:propfind xmlns:D="DAV:"><D:propname/></D:propfind>'
body_has '<color xmlns="urn:x"/>'
expect 207 PROPPATCH /dav/photos/dated/a.txt --data-binary "$(PP '<D:set><D:prop><D:displayname>n</D:displayname><Z:size>1</Z:size></D:prop></D:set>')"
body_has '<D:propstat><D:prop><D:displayname/></D:prop><D:status>HTTP/1.1 403 Forbidden</D:status></D:propstat><D:propstat><D:prop><size xmlns="urn:x"/></D:prop><D:status>HTTP/1.1 424 Failed Dependency</D:status></D:propstat>'
expect 207 PROPFIND /dav/photos/dated/a.txt -H 'Depth: 0' --data-binary '<D:propfind xmlns:D="DAV:"><D:prop><Z:size xmlns:Z="urn:x"/></D:prop></D:propfind>'
body_has 'HTTP/1.1 404 Not Found'
expect 207 PROPPATCH /dav/photos/dated/a.txt --data-binary "$(PP '<D:set><D:prop><D:getlastmodified>Mon, 01 Jan 2024 00:00:00 GMT</D:getlastmodified></D:prop></D:set>')"
body_has 'HTTP/1.1 200 OK'
expect 200 HEAD /dav/photos/dated/a.txt
hdr_is Last-Modified 'Mon, 01 Jan 2024 00:00:00 GMT'
expect 207 PROPPATCH /dav/photos/dated --data-binary '<D:propertyupdate xmlns:D="DAV:"><D:set><D:prop><W:Win32LastModifiedTime xmlns:W="urn:schemas-microsoft-com:">1500000000.5</W:Win32LastModifiedTime></D:prop></D:set></D:propertyupdate>'
body_has 'HTTP/1.1 200 OK'
expect 207 PROPFIND /dav/photos/dated -H 'Depth: 0'
body_has '<D:getlastmodified>Fri, 14 Jul 2017 02:40:00 GMT</D:getlastmodified>'
expect 207 PROPPATCH /dav/photos/dated/a.txt --data-binary "$(PP '<D:set><D:prop><D:getlastmodified>soon</D:getlastmodified></D:prop></D:set>')"
body_has 'HTTP/1.1 400 Bad Request'
expect 207 PROPPATCH /dav/photos/dated/a.txt --data-binary "$(PP '<D:remove><D:prop><D:getlastmodified/></D:prop></D:remove>')"
body_has 'HTTP/1.1 403 Forbidden'
expect 207 PROPPATCH /dav/photos --data-binary "$(PP '<D:set><D:prop><D:getlastmodified>1</D:getlastmodified></D:prop></D:set>')"
body_has 'HTTP/1.1 403 Forbidden'
expect 400 PROPPATCH /dav/photos/dated/a.txt --data-binary '<D:propertyupdate xmlns:D="DAV:"/>'
expect 400 PROPPATCH /dav/photos/dated/a.txt --data-binary '<D:propertyupdate xmlns:D="DAV:"><D:set>text</D:set></D:propertyupdate>'
expect 404 PROPPATCH /dav/photos/none --data-binary "$(PP '<D:set><D:prop><Z:a>1</Z:a></D:prop></D:set>')"

# ---- LOCK / UNLOCK / If / refresh / timeouts (meta.go)
expect 201 LOCK /dav/photos/dated/locked.txt $XML --data-binary "$LOCKX"
TOK=$(token)
case $TOK in opaquelocktoken:????????-????-4???-????-????????????) ok ;; *) die "lock token '$TOK'" ;; esac
hdr_is Content-Type 'application/xml; charset=utf-8'
body_has '<?xml version="1.0" encoding="utf-8"?><D:prop xmlns:D="DAV:"><D:lockdiscovery><D:activelock><D:locktype><D:write/></D:locktype><D:lockscope><D:exclusive/></D:lockscope><D:depth>infinity</D:depth><D:owner><D:href>me</D:href></D:owner><D:timeout>Second-600</D:timeout>'
body_has "<D:locktoken><D:href>$TOK</D:href></D:locktoken><D:lockroot><D:href>/dav/photos/dated/locked.txt</D:href></D:lockroot></D:activelock></D:lockdiscovery></D:prop>"
expect 200 GET /dav/photos/dated/locked.txt
empty_body
expect 423 PUT /dav/photos/dated/locked.txt --data-binary x
expect 423 DELETE /dav/photos/dated/locked.txt
expect 423 MOVE /dav/photos/dated/locked.txt -H "Destination: /dav/photos/dated/l2.txt"
expect 423 COPY /dav/photos/dated/a.txt -H "Destination: /dav/photos/dated/locked.txt"
expect 423 PROPPATCH /dav/photos/dated/locked.txt --data-binary "$(PP '<D:set><D:prop><Z:a>1</Z:a></D:prop></D:set>')"
expect 423 DELETE /dav/photos/dated                         # a lock below the deleted collection
expect 423 LOCK /dav/photos/dated/locked.txt --data-binary "$LOCKX"
expect 423 LOCK /dav/photos/dated/locked.txt --data-binary "$LOCKS"
expect 412 PUT /dav/photos/dated/locked.txt -H 'If: (<opaquelocktoken:00000000-0000-4000-8000-000000000000>)' --data-binary x
expect 204 PUT /dav/photos/dated/locked.txt -H "If: (<$TOK>)" --data-binary x
expect 204 PUT /dav/photos/dated/locked.txt -H "If: <http://$HOSTPORT/dav/photos/dated/locked.txt> (<$TOK>)" --data-binary y
expect 204 PUT /dav/photos/dated/locked.txt -H "If: </dav/photos/dated/locked.txt> (<$TOK>)" --data-binary z
expect 412 PUT /dav/photos/dated/locked.txt -H "If: (<$TOK>) (Not <$TOK>)" -H 'If-Match: "0"' --data-binary z
expect 207 PROPFIND /dav/photos/dated/locked.txt -H 'Depth: 0' --data-binary '<D:propfind xmlns:D="DAV:"><D:prop><D:lockdiscovery/></D:prop></D:propfind>'
body_has "<D:locktoken><D:href>$TOK</D:href></D:locktoken>"
# refresh: empty body + If with the token, new Timeout; without a submitted token 412
expect 200 LOCK /dav/photos/dated/locked.txt -H "If: (<$TOK>)" -H 'Timeout: Second-100'
body_has '<D:timeout>Second-100</D:timeout>'
no_hdr Lock-Token
expect 200 LOCK /dav/photos/dated/locked.txt -H "If: (<$TOK>)" -H 'Timeout: Infinite, Second-5'
body_has '<D:timeout>Second-3600</D:timeout>'
expect 200 LOCK /dav/photos/dated/locked.txt -H "If: (<$TOK>)" -H 'Timeout: Second-999999'
body_has '<D:timeout>Second-3600</D:timeout>'
expect 200 LOCK /dav/photos/dated/locked.txt -H "If: (<$TOK>)" -H 'Timeout: Second-0, bogus'
body_has '<D:timeout>Second-600</D:timeout>'
expect 412 LOCK /dav/photos/dated/locked.txt
expect 412 LOCK /dav/photos/dated/a.txt -H "If: </dav/photos/dated/locked.txt> (<$TOK>)"
# UNLOCK
expect 400 UNLOCK /dav/photos/dated/locked.txt
expect 400 UNLOCK /dav/photos/dated/locked.txt -H "Lock-Token: $TOK"
expect 409 UNLOCK /dav/photos/dated/locked.txt -H 'Lock-Token: <opaquelocktoken:00000000-0000-4000-8000-000000000000>'
expect 409 UNLOCK /dav/photos/dated/a.txt -H "Lock-Token: <$TOK>"
expect 204 UNLOCK /dav/photos/dated/locked.txt -H "Lock-Token: <$TOK>"
expect 204 PUT /dav/photos/dated/locked.txt --data-binary free
# a depth-infinity lock on a collection covers everything below; a depth-0 one its members
expect 200 LOCK /dav/photos/2024 --data-binary "$LOCKX"
CTOK=$(token)
body_has '<D:lockroot><D:href>/dav/photos/2024/</D:href></D:lockroot>'
expect 423 PUT /dav/photos/2024/new.txt --data-binary x
expect 423 MKCOL /dav/photos/2024/trip/deeper
expect 423 DELETE /dav/photos/2024/cat.jpg
expect 412 PUT /dav/photos/2024/new.txt -H "If: (<$CTOK>)" --data-binary x   # untagged: new.txt does not exist (Go)
expect 201 PUT /dav/photos/2024/new.txt -H "If: </dav/photos/2024> (<$CTOK>)" --data-binary x
expect 204 DELETE /dav/photos/2024/new.txt -H "If: (<$CTOK>)"
expect 204 UNLOCK /dav/photos/2024/trip -H "Lock-Token: <$CTOK>"   # the lock covers the request URI
expect 200 LOCK /dav/docs/notes -H 'Depth: 0' --data-binary "$LOCKX"
NTOK=$(token)
body_has '<D:depth>0</D:depth>'
expect 423 PUT /dav/docs/notes/new.txt --data-binary x          # a member of the locked collection
expect 204 PUT /dav/docs/notes/todo.txt --data-binary x -H "If: </dav/docs/notes> (<$NTOK>)"
expect 400 LOCK /dav/docs/readme.txt -H 'Depth: 1' --data-binary "$LOCKX"
expect 400 LOCK /dav/docs/readme.txt --data-binary '<D:lockinfo xmlns:D="DAV:"><D:locktype><D:write/></D:locktype></D:lockinfo>'
expect 400 LOCK /dav/docs/readme.txt --data-binary '<D:other xmlns:D="DAV:"/>'
expect 404 LOCK /dav/docs/none/ --data-binary "$LOCKX"
expect 409 LOCK /dav/docs/none/x.txt --data-binary "$LOCKX"
expect 204 UNLOCK /dav/docs/notes -H "Lock-Token: <$NTOK>"
# shared locks share; an exclusive one then conflicts
expect 200 LOCK /dav/docs/readme.txt --data-binary "$LOCKS"
S1=$(token)
expect 200 LOCK /dav/docs/readme.txt --data-binary "$LOCKS"
S2=$(token)
[ "$S1" != "$S2" ] || die "shared lock tokens repeat"; ok
expect 423 LOCK /dav/docs/readme.txt --data-binary "$LOCKX"
expect 423 PUT /dav/docs/readme.txt -H "If: (<$S2>)" --data-binary shared   # every lock wants its token
expect 204 PUT /dav/docs/readme.txt -H "If: (<$S1>) (<$S2>)" --data-binary shared
# expiry
expect 200 LOCK /dav/docs/notes/ideas.md -H 'Timeout: Second-1' --data-binary "$LOCKX"
body_has '<D:timeout>Second-1</D:timeout>'
ETOK=$(token)
expect 423 PUT /dav/docs/notes/ideas.md --data-binary x
sleep 2
expect 204 PUT /dav/docs/notes/ideas.md --data-binary x
expect 412 LOCK /dav/docs/notes/ideas.md -H "If: (<$ETOK>)"          # an expired lock cannot be refreshed
# DELETE with the token drops the lock and the dead properties
expect 200 LOCK /dav/photos/dated/a.txt --data-binary "$LOCKX"
ATOK=$(token)
expect 204 DELETE /dav/photos/dated/a.txt -H "If: (<$ATOK>)"
expect 201 LOCK /dav/photos/dated/a.txt --data-binary "$LOCKX"
ATOK=$(token)
expect 207 PROPFIND /dav/photos/dated/a.txt -H 'Depth: 0'
body_lacks 'urn:x'
expect 204 UNLOCK /dav/photos/dated/a.txt -H "Lock-Token: <$ATOK>"
# direct API writes respect DAV locks (readonly), with no way to pass a token
A='-H X-OKDisk-API:1'
LIB=0123456789abcdef0123456789abcdef
ID="library=$LIB&role=working"
printf '{"format":"okphotos-root","version":1,"library_id":"%s","role":"working","extra":[1]}' "$LIB" > "$T/marker"
expect 204 POST '/_okdisk/v1/init?root=photos/dated' $A -H 'Content-Type: application/octet-stream' --data-binary @"$T/marker"
expect 204 POST "/_okdisk/v1/mkdir?root=photos/dated&path=lib&$ID" $A
expect 200 LOCK /dav/photos/dated/lib --data-binary "$LOCKX"
LTOK=$(token)
expect 403 POST "/_okdisk/v1/put?root=photos/dated&path=lib/x.jpg&$ID" $A -H 'Content-Type: application/octet-stream' --data-binary x
body_is '{"error":"readonly"}'
expect 403 POST "/_okdisk/v1/mkdir?root=photos/dated&path=lib/sub&$ID" $A
expect 403 POST "/_okdisk/v1/rmdir?root=photos/dated&path=lib&$ID" $A
expect 204 POST "/_okdisk/v1/put?root=photos/dated&path=y.jpg&$ID" $A -H 'Content-Type: application/octet-stream' --data-binary y
expect 403 POST "/_okdisk/v1/rename?root=photos/dated&path=y.jpg&to=lib/y.jpg&$ID" $A
expect 204 UNLOCK /dav/photos/dated/lib -H "Lock-Token: <$LTOK>"
expect 204 POST "/_okdisk/v1/rename?root=photos/dated&path=y.jpg&to=lib/y.jpg&$ID" $A
# direct stat and walk report the modification time
expect 201 PUT /dav/photos/dated/lib/t.jpg -H 'X-OC-Mtime: 1650000000' --data-binary t
expect 200 GET "/_okdisk/v1/stat?root=photos/dated&path=lib/t.jpg&$ID" $A
body_is '{"dir":false,"mtime":1650000000,"size":1}'
expect 200 GET "/_okdisk/v1/stat?root=photos/dated&$ID" $A
grep -Eq '^\{"dir":true,"mtime":[1-9][0-9]*,"size":0\}$' "$T/b" || die "root stat mtime: $(cat "$T/b")"; ok   # the folder's own time (the engine touches it)
expect 200 GET "/_okdisk/v1/walk?root=photos/dated&path=lib&$ID" $A
body_has '{"path":"lib/t.jpg","size":1,"mtime":1650000000}'
body_has '{"path":"lib/y.jpg","size":1,"mtime":-1}'

# ---- COPY / MOVE inside one directory (mutateCopyMoveLocked)
expect 400 COPY /dav/photos/2024 -H 'Destination: /dav/photos/c' -H 'Depth: 1'
expect 400 COPY /dav/photos/2024 -H 'Destination: /dav/photos/c' -H 'Overwrite: maybe'
expect 400 COPY /dav/photos/2024
expect 403 MOVE /dav/photos/2024 -H 'Destination: /dav/photos/2024/trip/inner'
expect 403 COPY /dav/photos/2024/trip -H 'Destination: /dav/photos/2024'
expect 403 COPY /dav/photos/cover.png -H 'Destination: /dav/photos/cover.png'
expect 403 COPY /dav/photos/cover.png -H 'Destination: /dav/docs'
expect 502 COPY /dav/photos/cover.png -H 'Destination: http://198.51.100.7/dav/photos/c.png'
expect 502 COPY /dav/photos/cover.png -H "Destination: https://$HOSTPORT/dav/photos/c.png"
expect 502 COPY /dav/photos/cover.png -H 'Destination: /elsewhere/c.png'
expect 400 COPY /dav/photos/cover.png -H 'Destination: ftp://x/y'
expect 409 COPY /dav/photos/cover.png -H 'Destination: /dav/photos/cover2.png/'
expect 409 COPY /dav/photos/cover.png -H 'Destination: /dav/photos/no/c.png'
expect 400 MOVE /dav/photos/2024 -H 'Destination: /dav/photos/2024m' -H 'Depth: 0'
expect 201 COPY /dav/photos/2024 -H "Destination: http://$HOSTPORT/dav/photos/2024c"
for f in trip/beach.raw trip/sunset.raw cat.jpg; do
  ctl get "$PHOTOS" "2024/$f" "$T/o" > /dev/null; ctl get "$PHOTOS" "2024c/$f" "$T/c" > /dev/null
  cmp -s "$T/o" "$T/c" || die "COPY of the tree: $f"; ok
done
expect 201 COPY /dav/photos/2024 -H 'Destination: /dav/photos/shallow' -H 'Depth: 0'
expect 207 PROPFIND /dav/photos/shallow -H 'Depth: 1'
[ "$(grep -o '<D:response>' "$T/b" | wc -l)" = 1 ] || die "Depth 0 COPY copied members"; ok
expect 412 COPY /dav/photos/cover.png -H 'Destination: /dav/photos/2024c/cat.jpg' -H 'Overwrite: F'
BIN0=$(ctl trash-list | grep -o '"path":"2024c"' | wc -l)
expect 204 COPY /dav/photos/2025 -H 'Destination: /dav/photos/2024c'      # a collection replaces one: to the bin
expect 404 GET /dav/photos/2024c/cat.jpg
expect 200 GET /dav/photos/2024c/snow.raw
[ "$(ctl trash-list | grep -o '"path":"2024c"' | wc -l)" -gt "$BIN0" ] || die "replaced collection not in the bin"; ok
expect 207 PROPPATCH /dav/photos/2024c/snow.raw --data-binary "$(PP '<D:set><D:prop><Z:tag>t</Z:tag></D:prop></D:set>')"
expect 201 MOVE /dav/photos/2024c -H 'Destination: /dav/photos/2024m'
expect 404 PROPFIND /dav/photos/2024c -H 'Depth: 0'
expect 207 PROPFIND /dav/photos/2024m/snow.raw -H 'Depth: 0'
body_has '<tag xmlns="urn:x">t</tag>'                          # dead properties move with it
expect 201 COPY /dav/photos/2024m/snow.raw -H 'Destination: /dav/photos/2024m/snow2.raw'
expect 207 PROPFIND /dav/photos/2024m/snow2.raw -H 'Depth: 0'
body_has '<tag xmlns="urn:x">t</tag>'                          # and are copied with it
expect 204 MOVE /dav/photos/2024m/snow2.raw -H 'Destination: /dav/photos/2024m/snow.raw'
expect 204 MOVE /dav/photos/shallow -H 'Destination: /dav/photos/2024m'   # a collection over a collection

# ---- MOVE / COPY across top-level directories (server-side transfer)
expect 201 COPY /dav/photos/2024 -H 'Destination: /dav/docs/p2024'
for f in trip/beach.raw trip/sunset.raw cat.jpg; do
  ctl get "$PHOTOS" "2024/$f" "$T/o" > /dev/null; ctl get "$DOCS" "p2024/$f" "$T/c" > /dev/null
  cmp -s "$T/o" "$T/c" || die "cross COPY: $f"; ok
done
expect 204 COPY /dav/photos/2024 -H 'Destination: /dav/docs/p2024' -H 'Overwrite: F'   # same bytes: merged
expect 201 MOVE /dav/photos/dated/lib/t.jpg -H 'Destination: /dav/music/t.jpg'
expect 404 GET /dav/photos/dated/lib/t.jpg
expect 200 HEAD /dav/music/t.jpg
hdr_is Last-Modified 'Fri, 15 Apr 2022 05:20:00 GMT'          # the time travels with the file
expect 201 MOVE /dav/docs/p2024 -H 'Destination: /dav/music/moved'
expect 404 PROPFIND /dav/docs/p2024 -H 'Depth: 0'
expect 200 GET /dav/music/moved/trip/sunset.raw
printf 'other' > "$T/other"
expect 201 PUT /dav/docs/cat.jpg --data-binary @"$T/other"
expect 412 COPY /dav/photos/2024/cat.jpg -H 'Destination: /dav/docs/cat.jpg' -H 'Overwrite: F'
expect 204 COPY /dav/photos/2024/cat.jpg -H 'Destination: /dav/docs/cat.jpg'
expect 409 COPY /dav/photos/2024 -H 'Destination: /dav/docs/cat.jpg'
expect 412 COPY /dav/photos/2024 -H 'Destination: /dav/docs/cat.jpg' -H 'Overwrite: F'
expect 409 COPY /dav/photos/2024/cat.jpg -H 'Destination: /dav/nodir/cat.jpg'
expect 404 COPY /dav/nodir/cat.jpg -H 'Destination: /dav/docs/x.jpg'
expect 409 COPY /dav/photos/2024/cat.jpg -H 'Destination: /dav/docs/none/cat.jpg'
expect 409 COPY /dav/photos/2024/cat.jpg -H 'Destination: /dav/docs/notes'      # a file never replaces a folder
# a folder transfer with one refused file answers 207 for it and transfers the rest
expect 201 MKCOL /dav/docs/part
expect 201 MKCOL /dav/docs/part/cat.jpg
expect 207 COPY /dav/photos/2024 -H 'Destination: /dav/docs/part'
hdr_is Content-Type 'application/xml; charset="utf-8"'
body_is '<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:"><D:response><D:href>/dav/photos/2024/cat.jpg</D:href><D:status>HTTP/1.1 409 Conflict</D:status></D:response></D:multistatus>'
expect 200 GET /dav/docs/part/trip/beach.raw
# locks: a locked destination needs its token
expect 200 LOCK /dav/docs/part --data-binary "$LOCKX"
PTOK=$(token)
expect 423 COPY /dav/photos/cover.png -H 'Destination: /dav/docs/part/cover.png'
expect 201 COPY /dav/photos/cover.png -H 'Destination: /dav/docs/part/cover.png' -H "If: </dav/docs/part> (<$PTOK>)"
expect 204 UNLOCK /dav/docs/part -H "Lock-Token: <$PTOK>"

# ---- the engine agrees, staging is clean
ctl check > "$T/check.json" || die "engine check failed: $(cat "$T/check.json")"; ok
set -- "$ROOT"/native/tmp/run.*
[ $# = 1 ] && [ -z "$(find "$1/dav" -mindepth 1 2> /dev/null)" ] || die "staging files left behind"; ok
kill -0 "$PID" || die "server died"
stop

# ================================================================ against the Go share (GO_DAV)
if [ -z "$GO_DAV" ]; then
  echo "dav_compat.sh: GO_DAV not set, Go comparison skipped"
  echo "dav_compat.sh: $pass checks passed"
  exit 0
fi

gostart() { # gostart FIXTURE_ROOT: the Go share on that fixture, writable
  mkdir -p "$T/gotmp"
  : > "$T/go.err"
  TMPDIR=$T/gotmp "$GO_DAV" --state "$1/state" --ctl "$CLI" --writable --host 127.0.0.1 --port 0 2> "$T/go.err" &
  GPID=$!
  i=0
  while [ "$i" -lt 200 ]; do
    GHOSTPORT=$(sed -n 's/^DAV listening on \[*127\.0\.0\.1\]*:\([0-9]*\)$/127.0.0.1:\1/p' "$T/go.err" | head -1)
    [ -n "$GHOSTPORT" ] && break
    kill -0 "$GPID" 2> /dev/null || die "Go server exited: $(cat "$T/go.err")"
    i=$((i + 1)); sleep 0.05
  done
  [ -n "$GHOSTPORT" ] || die "no Go listening line: $(cat "$T/go.err")"
  GU=http://$GHOSTPORT
}
gostop() { kill -TERM "$GPID"; wait "$GPID" || true; GPID=; }

# --- a share the Go server wrote is served the same by the native daemon
gostart "$ROOT"
gcurl() { m=$1 p=$2; shift 2; curl -s --noproxy 127.0.0.1 --globoff --path-as-is -m 30 -X "$m" -o "$T/gb" -D "$T/gh" -w '%{http_code}' "$@" "$GU$p"; }
[ "$(gcurl MKCOL /photos/gomade -H 'X-OC-Mtime: 1234567890')" = 201 ] || die "Go MKCOL"; ok
[ "$(gcurl PUT /photos/gomade/g.txt -H 'X-OC-Mtime: 1300000000' --data-binary go)" = 201 ] || die "Go PUT"; ok
[ "$(gcurl PROPPATCH /photos/2025/snow.raw --data-binary '<D:propertyupdate xmlns:D="DAV:"><D:set><D:prop><D:getlastmodified>Wed, 02 Oct 2019 10:00:00 GMT</D:getlastmodified></D:prop></D:set></D:propertyupdate>')" = 207 ] ||
  die "Go PROPPATCH"; ok
for p in /photos/gomade /photos/2025 /photos/gomade/g.txt /photos/dated /music/moved/trip; do
  gcurl PROPFIND "$p" -H 'Depth: 1' > "$T/gst"
  tr -d '\r' < "$T/gb" > "$T/go.xml"
  printf '%s\n' "$p" >> "$T/paths"
  cp "$T/go.xml" "$T/go$(printf '%s' "$p" | tr '/' '_').xml"
done
gostop
start "$ROOT"
while read -r p; do
  expect 207 PROPFIND "/dav$p" -H 'Depth: 1'
  sed 's#<D:href>/dav/#<D:href>/#g' "$T/b" > "$T/n.xml"
  cmp -s "$T/n.xml" "$T/go$(printf '%s' "$p" | tr '/' '_').xml" ||
    die "PROPFIND $p differs from Go: native $(head -c 700 "$T/n.xml") go $(head -c 700 "$T/go$(printf '%s' "$p" | tr '/' '_').xml")"
  ok
done < "$T/paths"
stop

# --- one request sequence against both servers on twin fixtures
GROOT=$T/gfx NROOT=$T/nfx
sh pilot/fixture.sh "$GROOT" "$CLI" > /dev/null
sh pilot/fixture.sh "$NROOT" "$CLI" > /dev/null
writable "$NROOT"
gostart "$GROOT"
start "$NROOT"
GTOK=x NTOK=x
ALLOW_RW="OPTIONS, PROPFIND, HEAD, GET, PUT, MKCOL, DELETE, MOVE, COPY, PROPPATCH, LOCK, UNLOCK"
# call SIDE METHOD PATH [args]: @P@ is the mount prefix, @H@ host:port, @T@ the side's last token
call() {
  side=$1 m=$2 p=$3; shift 3
  if [ "$side" = n ]; then base=$U pre=/dav hp=$HOSTPORT tk=$NTOK; else base=$GU pre= hp=$GHOSTPORT tk=$GTOK; fi
  n=$#
  while [ "$n" -gt 0 ]; do
    a=$(printf '%s' "$1" | sed "s#@P@#$pre#g; s#@H@#$hp#g; s#@T@#$tk#g"); shift
    set -- "$@" "$a"; n=$((n - 1))
  done
  curl -s --noproxy 127.0.0.1 --globoff --path-as-is -m 30 -X "$m" -o "$T/$side.b" -D "$T/$side.h" -w '%{http_code}' "$@" "$base$pre$p"
}
norm() { # norm SIDE: the comparable body
  if [ "$1" = n ]; then sed 's#<D:href>/dav/#<D:href>/#g; s#<D:href>/dav<#<D:href>/<#g' "$T/n.b"; else cat "$T/g.b"; fi |
    sed 's/opaquelocktoken:[0-9a-f-]*/TOKEN/g; s/Second-[0-9]*/Second-N/g'
}
nh() { tr -d '\r' < "$T/$1.h" | sed -n "s/^$2: //Ip" | head -1; }
both() { # both METHOD PATH [args]: same status, DAV headers and normalised body
  gs=$(call g "$@") || true
  ns=$(call n "$@") || true
  [ "$gs" = "$ns" ] || die "Go/native status: $* -> go $gs, native $ns; go body $(head -c 300 "$T/g.b") native $(head -c 300 "$T/n.b")"
  for h in DAV Allow ETag Last-Modified; do
    # a 405 of a mutation handler: Go sends no Allow, the host would add a generic one
    [ "$h" = Allow ] && [ "$gs" = 405 ] && [ -z "$(nh g Allow)" ] && [ "$(nh n Allow)" = "$ALLOW_RW" ] && continue
    [ "$(nh g "$h")" = "$(nh n "$h")" ] || die "Go/native header $h: $* -> go '$(nh g "$h")', native '$(nh n "$h")'"
  done
  [ -n "$(nh g Lock-Token)" ] && gl=1 || gl=0
  [ -n "$(nh n Lock-Token)" ] && nl=1 || nl=0
  [ "$gl" = "$nl" ] || die "Go/native Lock-Token presence: $*"
  if [ "$gs" != 304 ] && [ "$gs" -ge 200 ] && [ "$gs" -lt 300 ] || [ "$gs" = 403 ]; then
    [ "$(norm g)" = "$(norm n)" ] || die "Go/native body: $* -> go $(norm g | head -c 900) native $(norm n | head -c 900)"
  fi
  if [ "$gl" = 1 ]; then
    GTOK=$(nh g Lock-Token | sed 's/^<\(.*\)>$/\1/')
    NTOK=$(nh n Lock-Token | sed 's/^<\(.*\)>$/\1/')
  fi
  ok
}
both OPTIONS /photos/
both PROPFIND / -H 'Depth: 1'
grep -q '<D:href>/photos/</D:href>' "$T/g.b" && grep -q '<D:href>/dav/photos/</D:href>' "$T/n.b" || die "the comparison saw no listing"; ok
both PROPFIND /photos/2024 -H 'Depth: 1'
both PROPFIND /photos/2024 -H 'Depth: 0' --data-binary '<D:propfind xmlns:D="DAV:"><D:propname/></D:propfind>'
both PROPFIND /photos/2024/cat.jpg -H 'Depth: 0' --data-binary '<D:propfind xmlns:D="DAV:"><D:prop><D:getetag/><D:current-user-privilege-set/><Q:x xmlns:Q="urn:q"/></D:prop></D:propfind>'
both PROPFIND /photos/
both PROPFIND /photos/ -H 'Depth: 3'
both PROPFIND /photos/nope -H 'Depth: 0'
both GET /photos/2024/cat.jpg
both GET /photos/2024/cat.jpg -H 'Range: bytes=5-9'
both GET /photos/2024/cat.jpg -H 'If-None-Match: *'
both GET /photos/2024
both HEAD /docs/readme.txt
both MKCOL /photos/new -H 'X-OC-Mtime: 1600000000'
both MKCOL /photos/new
both MKCOL /photos
both MKCOL /photos/a/b
both PUT /photos/new/f.txt -H 'X-OC-Mtime: 1700000000' --data-binary hello
both PUT /photos/new/f.txt --data-binary hello2
both PUT /photos/new/f.txt -H 'X-OC-Mtime: 1700000001' --data-binary hello3
both PROPFIND /photos/new -H 'Depth: 1'
both GET /photos/new/f.txt -H 'If-Modified-Since: Tue, 14 Nov 2023 22:13:21 GMT'
both PUT /photos/new/f.txt -H 'If-Match: "x"' --data-binary no
both PUT /photos/new -H 'X-OC-Mtime: bad' --data-binary no
both PROPPATCH /photos/new/f.txt --data-binary '<D:propertyupdate xmlns:D="DAV:"><D:set><D:prop><Z:c xmlns:Z="urn:x" Z:a="1">v<Z:i/></Z:c></D:prop></D:set></D:propertyupdate>'
both PROPFIND /photos/new/f.txt -H 'Depth: 0'
both PROPPATCH /photos/new/f.txt --data-binary '<D:propertyupdate xmlns:D="DAV:"><D:set><D:prop><D:getcontentlength>1</D:getcontentlength><D:getlastmodified>2</D:getlastmodified></D:prop></D:set><D:remove><D:prop><Z:c xmlns:Z="urn:x"/></D:prop></D:remove></D:propertyupdate>'
both PROPPATCH /photos/new/f.txt --data-binary '<D:propertyupdate xmlns:D="DAV:"><D:set><D:prop><D:getlastmodified>Thu, 01 Jan 1970 00:00:05 GMT</D:getlastmodified></D:prop></D:set></D:propertyupdate>'
both HEAD /photos/new/f.txt
both LOCK /photos/new/f.txt --data-binary "$LOCKX"
both PUT /photos/new/f.txt --data-binary nolock
both PUT /photos/new/g.txt --data-binary nolock
both PUT /photos/new/f.txt -H 'If: (<@T@>)' --data-binary withlock
both PROPFIND /photos/new/f.txt -H 'Depth: 0' --data-binary '<D:propfind xmlns:D="DAV:"><D:prop><D:lockdiscovery/></D:prop></D:propfind>'
both LOCK /photos/new/f.txt -H 'If: (<@T@>)' -H 'Timeout: Second-30'
both LOCK /photos/new/f.txt --data-binary "$LOCKS"
both UNLOCK /photos/new/f.txt -H 'Lock-Token: <opaquelocktoken:00000000-0000-4000-8000-000000000000>'
both UNLOCK /photos/new/f.txt -H 'Lock-Token: <@T@>'
both LOCK /photos/new/lockednew.txt --data-binary "$LOCKS"
both LOCK /photos/new -H 'Depth: 0' --data-binary "$LOCKX"
both MKCOL /photos/new/sub
both DELETE /photos/new/f.txt
both DELETE /photos/new/f.txt -H 'If: <http://@H@@P@/photos/new> (<@T@>)'
both UNLOCK /photos/new -H 'Lock-Token: <@T@>'
both COPY /photos/2024 -H 'Destination: @P@/photos/c2024'
both COPY /photos/2024 -H 'Destination: @P@/photos/c2024'
both COPY /photos/2024 -H 'Destination: @P@/photos/c2024' -H 'Overwrite: F'
both COPY /photos/cover.png -H 'Destination: http://@H@@P@/photos/c2024/cat.jpg'
both MOVE /photos/c2024 -H 'Destination: @P@/photos/m2024'
both MOVE /photos/m2024 -H 'Destination: @P@/photos/m2024/x'
both MOVE /photos/m2024 -H 'Destination: @P@/photos/m2024x' -H 'Depth: 0'
both COPY /photos/m2024 -H 'Destination: @P@/photos/d0' -H 'Depth: 0'
both PROPFIND /photos/d0 -H 'Depth: 1'
both COPY /photos/2024 -H 'Destination: @P@/docs/x2024'
both PROPFIND /docs/x2024/trip -H 'Depth: 1'
both MOVE /docs/x2024 -H 'Destination: @P@/music/x'
both PROPFIND /docs/x2024 -H 'Depth: 0'
both COPY /photos/2025 -H 'Destination: @P@/music/x/trip'
both PROPFIND /music/x/trip -H 'Depth: 1'
both COPY /photos/2024 -H 'Destination: @P@/music/single.mp3'
both COPY /photos/2024 -H 'Destination: @P@/nodir/x'
both DELETE /photos/2024/trip -H 'Depth: 0'
both DELETE /photos/2024/cat.jpg -H 'Depth: 1'
both DELETE /photos/2024/trip
both PROPFIND /photos/2024 -H 'Depth: 1'
gostop
stop
echo "dav_compat.sh: $pass checks passed"

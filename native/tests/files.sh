#!/bin/sh
# native/tests/files.sh - checks of the file routes of native/files.c (/v1, /admin/files/v1,
# /admin/bin) through a running server. No Go, Python or Node: sh, curl and coreutils only.
#
#   BIN=/abs/path/to/server CLI=/abs/path/to/okdiskctl sh native/tests/files.sh
#
# Run from the repository root. Everything happens in a fresh private directory
# build/files-test/run.XXXXXX (removed on success, kept on failure): a new pilot fixture made by
# `sh pilot/fixture.sh ROOT CLI` and a server started as `$BIN --fixture ROOT --cli CLI --port 0`,
# whose first stdout line must be http://127.0.0.1:PORT/. curl only talks to that loopback URL
# (--noproxy, --globoff). The test changes nothing outside that directory.
set -eu

die() { echo "files.sh: $*" >&2; exit 2; }
[ -f pilot/fixture.sh ] && [ -f native/files.c ] || die "run from the repository root"
: "${BIN:?set BIN to the absolute path of the server binary}"
: "${CLI:?set CLI to the absolute path of okdiskctl}"
case $BIN in /*) ;; *) die "BIN must be absolute: $BIN" ;; esac
case $CLI in /*) ;; *) die "CLI must be absolute: $CLI" ;; esac
[ -x "$BIN" ] && [ -f "$BIN" ] || die "BIN is not an executable file: $BIN"
[ -x "$CLI" ] && [ -f "$CLI" ] || die "CLI is not an executable file: $CLI"
command -v curl > /dev/null || die "curl is required"

umask 077
mkdir -p build/files-test
T=$(cd build/files-test && pwd -P)
W=$(mktemp -d "$T/run.XXXXXX")
ROOT=$W/root
PID=
OK=0
N=0
cleanup() {
  if [ -n "$PID" ] && kill -0 "$PID" 2> /dev/null; then
    kill -TERM "$PID" 2> /dev/null || :
    wait "$PID" 2> /dev/null || :
  fi
  if [ "$OK" = 1 ]; then rm -rf "$W"; else echo "files.sh: FAILED after $N checks; kept $W" >&2; fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP

fail() {
  echo "files.sh: FAIL: $*" >&2
  [ -f "$W/head" ] && sed -n '1,40p' "$W/head" >&2
  [ -f "$W/body" ] && head -c 1500 "$W/body" >&2 && echo >&2
  exit 1
}

sh pilot/fixture.sh "$ROOT" "$CLI" > /dev/null
# Files that predate the server where staging used to live (the old ROOT/files-staging layout,
# ROOT/native/tmp, a DAV staging dir): the server must stage only in its own new directory and
# never remove or change any of them.
for d in files-staging/uploads files-staging/downloads native/tmp native/tmp/files/uploads .okdisk-dav-tmp; do
  mkdir -p "$ROOT/$d"
  printf 'keep %s\n' "$d" > "$ROOT/$d/keep.bin"
done
chmod 700 "$ROOT/native" "$ROOT/native/tmp"
(cd "$ROOT" && find files-staging native/tmp .okdisk-dav-tmp -type f -exec cksum {} + | sort) > "$W/keep.before"
"$BIN" --fixture "$ROOT" --cli "$CLI" --port 0 > "$W/stdout" 2> "$W/stderr" &
PID=$!
i=0
while [ ! -s "$W/stdout" ] && [ $i -lt 100 ]; do
  kill -0 "$PID" 2> /dev/null || fail "server exited at startup: $(cat "$W/stderr")"
  sleep 0.1
  i=$((i + 1))
done
URL=$(head -n 1 "$W/stdout")
printf '%s\n' "$URL" | grep -Eq '^http://127\.0\.0\.1:[0-9]{1,5}/$' || fail "bad URL line: $URL"
PORT=${URL#http://127.0.0.1:}
PORT=${PORT%/}
U=${URL%/}
ADMIN='X-OKDisk-Admin: 1'
JSON='Content-Type: application/json'

# req METHOD PATH [curl args...]: status code in $CODE, body in $W/body, headers in $W/head.
req() {
  m=$1 p=$2
  shift 2
  rm -f "$W/body" "$W/head"
  if [ "$m" = HEAD ]; then set -- --head "$@"; else set -- -X "$m" "$@"; fi
  CODE=$(curl -sS --noproxy 127.0.0.1 --globoff --path-as-is --max-time 60 -o "$W/body" -D "$W/head" \
    -w '%{http_code}' "$@" "$U$p") || fail "curl failed: $m $p"
  [ -f "$W/body" ] || : > "$W/body"
}
# expect CODES METHOD PATH [curl args...]: CODES is one status or several separated by '|'.
expect() {
  want=$1
  shift
  req "$@"
  N=$((N + 1))
  case "|$want|" in *"|$CODE|"*) ;; *) fail "$1 $2: got $CODE, want $want" ;; esac
}
# body_has TEXT / body_lacks TEXT / head_has REGEX
body_has() { grep -qF -- "$1" "$W/body" || fail "body lacks $1"; }
body_lacks() { if grep -qF -- "$1" "$W/body"; then fail "body has $1"; fi; }
head_has() { tr -d '\r' < "$W/head" | grep -qiE -- "$1" || fail "headers lack $1"; }
head_lacks() { if tr -d '\r' < "$W/head" | grep -qiE -- "$1"; then fail "headers have $1"; fi; }
err_is() { body_has "\"error\":\"$1\""; }
# jstr KEY / jnum KEY: first string / integer value of KEY in the body
jstr() { grep -o "\"$1\":\"[^\"]*\"" "$W/body" | head -n 1 | sed 's/^[^:]*:"\(.*\)"$/\1/'; }
jnum() { grep -o "\"$1\":-\{0,1\}[0-9]*" "$W/body" | head -n 1 | sed 's/^[^:]*://'; }
. "$(dirname "$0")/portable.inc"
sha() { nat_sha256 "$1" | cut -c1-64; }
same() { cmp -s "$1" "$2" || fail "$3: bytes differ"; }

# ---------------- routing and the user listener's guards ----------------
expect 200 GET /v1/health
body_has '{"ok":true}'
expect 405 HEAD /v1/health
expect 404 GET /v1/nope
expect 405 OPTIONS /v1/dirs
body_has '{"error":"method_not_allowed","message":"OPTIONS is not allowed"}'    # userapi.go, in the app
expect 405 PUT /v1/dirs
head_has '^Allow: GET, POST$'
expect 405 POST /v1/health
head_has '^Allow: GET$'
expect 403 GET /v1/dirs -H "Origin: http://127.0.0.1:$PORT"
err_is origin_not_allowed
expect 403 GET /v1/dirs -H 'Sec-Fetch-Site: cross-site'
expect 200 GET /v1/dirs -H 'Sec-Fetch-Site: same-origin'
expect 200 GET /v1/dirs -H 'Sec-Fetch-Site: none'
expect '421|403' GET /v1/dirs -H 'Host: example.com'
expect 200 GET /v1/dirs -H "Host: localhost:$PORT"
expect 400 GET /v1/dirs --data-binary x
body_has '{"error":"bad request"}'    # the OkCore 0.3 host refuses GET bodies itself
expect 411 POST /v1/dirs -H "$JSON" -H 'Transfer-Encoding: chunked' --data-binary '{"name":"x","replicas":1}'
expect 400 GET /v1/dirs/NOTHEX/files
err_is invalid_argument
expect 404 GET /v1/dirs/0123456789abcdef0123456789abcdef/files
err_is not_found

# ---------------- directories ----------------
expect 200 GET /v1/dirs
names=$(grep -o '"name":"[^"]*"' "$W/body" | tr '\n' ' ')
[ "$names" = '"name":"docs" "name":"empty" "name":"music" "name":"photos" ' ] || fail "dir list: $names"
body_lacks "$ROOT"
body_lacks '"stores"'
DOCS=$(grep -o '"id":"[0-9a-f]*","name":"docs"' "$W/body" | cut -c7-38)
PHOTOS=$(grep -o '"id":"[0-9a-f]*","name":"photos"' "$W/body" | cut -c7-38)
[ ${#DOCS} = 32 ] && [ ${#PHOTOS} = 32 ] || fail "dir ids"

# ---------------- write opt-in: /v1 mutations need ROOT/.okdisk-dav-writable ----------------
"$CLI" --state "$ROOT/state" status > "$W/status.before"
expect 403 POST /v1/dirs -H "$JSON" --data-binary '{"name":"nope","replicas":1}'
err_is writes_disabled
expect 403 PUT "/v1/dirs/$DOCS/files/nope.txt" --data-binary x
err_is writes_disabled
expect 403 DELETE "/v1/dirs/$DOCS/files/readme.txt"
expect 403 POST "/v1/dirs/$DOCS/folders" -H "$JSON" --data-binary '{"path":"nope"}'
printf 'okdisk-dav-writable-fixture 1\n' > "$ROOT/.okdisk-dav-writable"
chmod 0620 "$ROOT/.okdisk-dav-writable"
expect 403 PUT "/v1/dirs/$DOCS/files/nope.txt" --data-binary x    # group-writable marker
chmod 0600 "$ROOT/.okdisk-dav-writable"
ln -s "$ROOT/.okdisk-dav-writable" "$ROOT/.okdisk-dav-writable.link"
mv "$ROOT/.okdisk-dav-writable" "$W/marker" && mv "$ROOT/.okdisk-dav-writable.link" "$ROOT/.okdisk-dav-writable"
expect 403 PUT "/v1/dirs/$DOCS/files/nope.txt" --data-binary x    # symlinked marker
rm "$ROOT/.okdisk-dav-writable" && mv "$W/marker" "$ROOT/.okdisk-dav-writable"
expect 200 GET "/v1/dirs/$DOCS/files/readme.txt"
"$CLI" --state "$ROOT/state" status | cmp -s - "$W/status.before" || fail "a refused /v1 write changed the catalog"
# the opt-in is open from here on

expect 201 POST /v1/dirs -H "$JSON" --data-binary '{"name":"work","replicas":2}'
D=$(jstr id)
[ ${#D} = 32 ] || fail "mkdir id"
expect 415 POST /v1/dirs --data-binary '{"name":"x","replicas":1}' -H 'Content-Type: text/plain'
expect 400 POST /v1/dirs -H "$JSON"
err_is invalid_json
expect 400 POST /v1/dirs -H "$JSON" --data-binary '[1]'
expect 400 POST /v1/dirs -H "$JSON" --data-binary '{"name":"x","replicas":1} x'
expect 400 POST /v1/dirs -H "$JSON" --data-binary '{"name":"x","replicas":0}'
expect 400 POST /v1/dirs -H "$JSON" --data-binary '{"name":"x","replicas":1.5}'
expect 400 POST /v1/dirs -H "$JSON" --data-binary '{"name":"-x","replicas":1}'
expect 400 POST /v1/dirs -H "$JSON" --data-binary '{"name":".okdisk-pool/x","replicas":1}'
expect 400 POST /v1/dirs -H "$JSON" --data-binary '{"name":"x","replicas":1,"mode":"odd"}'
expect 400 POST /v1/dirs -H "$JSON" --data-binary '{"name":"x","replicas":1,"stores":[]}'
# shared mode belongs to the pool module when it is compiled in (pool.sh); without it, 501
req GET /api/pools -H "$ADMIN"
if [ "$CODE" = 200 ]; then
  expect 409 POST /v1/dirs -H "$JSON" --data-binary '{"name":"work","mode":"shared"}'
  err_is exists
else
  expect 501 POST /v1/dirs -H "$JSON" --data-binary '{"name":"x","mode":"shared"}'
fi
expect 409 POST /v1/dirs -H "$JSON" --data-binary '{"name":"work","replicas":1}'
expect 200 PATCH "/v1/dirs/$D" -H "$JSON" --data-binary '{"name":"work2"}'
expect 400 PATCH "/v1/dirs/$D" -H "$JSON" --data-binary '{"name":"a/b"}'
expect 400 PATCH "/v1/dirs/$D" -H "$JSON" --data-binary '{"name":""}'
expect 200 GET /v1/dirs
body_has '"name":"work2"'
expect 405 GET "/v1/dirs/$D"

# ---------------- uploads and verified downloads ----------------
head -c 300000 /dev/urandom > "$W/a.bin"
A_SHA=$(sha "$W/a.bin")
F="/v1/dirs/$D/files"
expect 201 PUT "$F/a.bin" -T "$W/a.bin" -H "X-Content-SHA256: $A_SHA"
[ "$(jstr sha256)" = "$A_SHA" ] && [ "$(jnum size)" = 300000 ] || fail "put result"
GEN=$(jnum generation)
expect 200 GET "$F/a.bin"
same "$W/a.bin" "$W/body" "download"
head_has "^X-Content-SHA256: $A_SHA\$"
head_has "^X-OKDisk-Generation: $GEN\$"
head_has "^ETag: \"$A_SHA\"\$"
head_has "^Content-Disposition: attachment; filename\\*=UTF-8''a.bin\$"
head_has '^Content-Length: 300000$'
expect 405 HEAD "$F/a.bin"    # files.go routeMethods: no HEAD on a file
head_has '^Allow: GET, PUT, PATCH, DELETE$'
head_lacks '^X-Content-SHA256'
expect 206 GET "$F/a.bin" -H 'Range: bytes=10-19'
dd if="$W/a.bin" of="$W/want" bs=1 skip=10 count=10 2> /dev/null
same "$W/want" "$W/body" "range 10-19"
head_has '^Content-Range: bytes 10-19/300000$'
head_has "^X-Content-SHA256: $A_SHA\$"
head_has '^X-OKDisk-Range-Verification: (whole-sha256|blocks-v1)$'
expect 206 GET "$F/a.bin" -H 'Range: bytes=-5'
tail -c 5 "$W/a.bin" > "$W/want"
same "$W/want" "$W/body" "suffix range"
expect 416 GET "$F/a.bin" -H 'Range: bytes=300000-'
head_has '^Content-Range: bytes \*/300000$'
head_lacks '^(X-Content-SHA256|X-OKDisk-Generation|ETag|Content-Disposition):'    # Go's 416 has none
expect 206 GET "$F/a.bin" -H 'Range: bytes=299999-'
head_has "^X-Content-SHA256: $A_SHA\$"
expect 200 GET "$F/a.bin" -H 'Range: items=1-2'
same "$W/a.bin" "$W/body" "unknown range unit"
head_lacks '^X-OKDisk-Range-Verification'

printf 'other bytes' > "$W/b.bin"
expect 400 PUT "$F/a.bin" -T "$W/b.bin" -H "X-Content-SHA256: $A_SHA"
err_is digest_mismatch
expect 400 PUT "$F/a.bin" -T "$W/b.bin" -H 'X-Content-SHA256: abc'
expect 200 GET "$F/a.bin"
same "$W/a.bin" "$W/body" "after refused uploads"
expect 412 PUT "$F/a.bin" -T "$W/b.bin" -H 'If-None-Match: *'
err_is precondition_failed
expect 400 PUT "$F/a.bin" -T "$W/b.bin" -H 'If-None-Match: "x"'
expect 201 PUT "$F/once.bin" -T "$W/b.bin" -H 'If-None-Match: *' -H 'Idempotency-Key: k-1'
expect 200 PUT "$F/once.bin" -T "$W/b.bin" -H 'If-None-Match: *' -H 'Idempotency-Key: k-1'
body_has '"replayed":true'
expect 400 PUT "$F/once.bin" -T "$W/b.bin" -H 'Idempotency-Key: bad key'
expect 411 PUT "$F/chunked.bin" -H 'Transfer-Encoding: chunked' --data-binary @"$W/b.bin"
expect 400 PUT "$F/x.bin" -T "$W/b.bin" -H 'X-OKDisk-Offset: 0'
: > "$W/empty"
expect 201 PUT "$F/empty.bin" --data-binary @"$W/empty"
expect 200 GET "$F/empty.bin"
[ ! -s "$W/body" ] || fail "empty download"
head_has "^X-Content-SHA256: e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855\$"
expect 416 GET "$F/empty.bin" -H 'Range: bytes=0-'

# PATCH: offset write, resize, guards
printf 'HELLO' > "$W/hello"
expect 200 PATCH "$F/a.bin" -H 'X-OKDisk-Offset: 5' --data-binary @"$W/hello"
{ head -c 5 "$W/a.bin"; printf HELLO; tail -c +11 "$W/a.bin"; } > "$W/want"
[ "$(jstr sha256)" = "$(sha "$W/want")" ] || fail "write-at sha"
expect 200 GET "$F/a.bin"
same "$W/want" "$W/body" "after write-at"
PGEN=$(grep -i '^X-OKDisk-Generation:' "$W/head" | tr -dc 0-9)
expect 412 PATCH "$F/a.bin" -H "X-OKDisk-Offset-If-Generation: 0:$((PGEN + 7))" --data-binary @"$W/hello"
expect 200 PATCH "$F/a.bin" -H "X-OKDisk-Offset-If-Generation: 300000:$PGEN" --data-binary @"$W/hello"
expect 200 PATCH "$F/a.bin" -H 'X-OKDisk-Size: 100'
[ "$(jnum size)" = 100 ] || fail "resize size"
expect 200 GET "$F/a.bin"
head -c 100 "$W/want" > "$W/want100"
same "$W/want100" "$W/body" "after resize"
expect 400 PATCH "$F/a.bin" -H 'X-OKDisk-Size: 1' -H 'X-OKDisk-Offset: 1' --data-binary @"$W/hello"
expect 400 PATCH "$F/a.bin" --data-binary @"$W/hello"
expect 400 PATCH "$F/a.bin" -H 'X-OKDisk-Size: -1'
expect 400 PATCH "$F/a.bin" -H 'X-OKDisk-Size: 10' --data-binary @"$W/hello"
err_is unexpected_body
expect 413 PATCH "$F/a.bin" -H 'X-OKDisk-Size: 99999999999999999999999'
err_is too_large
expect 413 PATCH "$F/a.bin" -H 'X-OKDisk-Offset: 1073741823' --data-binary @"$W/hello"
expect 400 PATCH "$F/a.bin" -H 'X-OKDisk-Offset: 1' -H 'Idempotency-Key: k' --data-binary @"$W/hello"
expect 404 PATCH "$F/missing.bin" -H 'X-OKDisk-Size: 1'

# paths
expect 400 GET "$F/a/%2E%2E/b"
err_is invalid_path
expect 400 GET "$F/-a"
expect 400 GET "$F/a%ZZ"
expect 400 GET "$F/a%2Fb"
expect 400 GET "$F/a%00b"
expect 400 GET "$F/a%FF"
expect 400 GET "$F/$(head -c 256 /dev/zero | tr '\0' a)"
expect 404 GET "$F/missing.bin"
err_is not_found
expect 201 PUT "$F/sp%20ace/%C3%A9t%C3%A9.txt" -T "$W/b.bin"
expect 200 GET "/v1/dirs/$D/browse?path=sp+ace"
body_has '"name":"été.txt"'

# ---------------- browse, folders, move, rmdir, list, capacity, attrs ----------------
expect 201 POST "/v1/dirs/$D/folders" -H "$JSON" --data-binary '{"path":"f1"}'
expect 201 POST "/v1/dirs/$D/folders" -H "$JSON" --data-binary '{"path":"/f1/sub/"}'
expect 409 POST "/v1/dirs/$D/folders" -H "$JSON" --data-binary '{"path":"f1"}'
expect 400 POST "/v1/dirs/$D/folders" -H "$JSON" --data-binary '{"path":"../x"}'
expect 400 POST "/v1/dirs/$D/folders" -H "$JSON" --data-binary '{"path":7}'
expect 400 POST "/v1/dirs/$D/folders" -H "$JSON" --data-binary '{"path":"f9","attrs":"1:2"}'
expect 201 POST "/v1/dirs/$D/folders" -H "$JSON" --data-binary '{"path":"f9","attrs":"493:-1:1600000000000000000"}'
expect 200 GET "/v1/dirs/$D/browse"
body_has "\"dir\":\"$D\""
body_has '"path":""'
body_has '"name":"f1","path":"f1","kind":"folder"'
body_has '"guarded_write_limit":'
expect 200 GET "/v1/dirs/$D/browse?path=%2Ff1%2F"
body_has '"name":"sub"'
expect 400 GET "/v1/dirs/$D/browse?path=.."
expect 400 GET "/v1/dirs/$D/browse?x=1"
body_has 'unknown query parameters: [x]'
expect 400 GET "/v1/dirs/$D/browse?path=a&path=b"
expect 400 GET "/v1/dirs/$D/browse?path=%ZZ"
expect 400 GET "/v1/dirs/$D/browse?path"
expect 404 GET "/v1/dirs/$D/browse?path=nothing"
expect 200 PATCH "/v1/dirs/$D/folders" -H "$JSON" --data-binary '{"path":"f1","new_path":"f2"}'
expect 400 PATCH "/v1/dirs/$D/folders" -H "$JSON" --data-binary '{"path":"f2","new_path":"f2"}'
expect 200 POST "/v1/dirs/$D/move" -H "$JSON" --data-binary '{"path":"once.bin","new_path":"f2/once.bin"}'
expect 200 GET "/v1/dirs/$D/browse?path=f2"
body_has '"name":"once.bin"'
expect 409 POST "/v1/dirs/$D/rmdir" -H "$JSON" --data-binary '{"path":"f2"}'
err_is not_empty
expect 200 POST "/v1/dirs/$D/rmdir" -H "$JSON" --data-binary '{"path":"f2/sub"}'
expect 400 DELETE "/v1/dirs/$D/folders"
expect 200 DELETE "/v1/dirs/$D/folders" -H "$JSON" --data-binary '{"path":"f2"}'
expect 400 DELETE "$F/a.bin" --data-binary x
expect 200 GET "/v1/dirs/$D/files"
body_has '"path":"a.bin"'
body_lacks '"path":"f2/once.bin"'
expect 200 GET "/v1/dirs/$D/capacity"
for k in total_bytes free_bytes available_bytes total_files free_files available_files; do
  [ -n "$(jnum $k)" ] || fail "capacity lacks $k"
done
body_lacks "$ROOT"
expect 400 GET "/v1/dirs/$D/capacity?x=1"
expect 404 GET /v1/dirs/0123456789abcdef0123456789abcdef/capacity
err_is dir_not_found
expect 200 POST "/v1/dirs/$D/attrs" -H "$JSON" --data-binary '{"path":"a.bin","kind":"file","attrs":"420:-1:1600000000000000000"}'
expect 400 POST "/v1/dirs/$D/attrs" -H "$JSON" --data-binary '{"path":"a.bin","kind":"file","attrs":"420:-1:01"}'
expect 400 POST "/v1/dirs/$D/attrs" -H "$JSON" --data-binary '{"path":"a.bin","kind":"file","bogus":1}'
expect 405 GET "/v1/dirs/$D/attrs"
expect 201 PUT "$F/attr.bin" -T "$W/b.bin" -H 'If-None-Match: *' -H 'X-OKDisk-Attrs: 384:-1:1600000000000000000'
expect 400 PUT "$F/attr2.bin" -T "$W/b.bin" -H 'X-OKDisk-Attrs: 384:-1:1600000000000000000'

# ---------------- transfers between directories (pool_promote.go) ----------------
X="/v1/dirs/$D/transfer"
xfer() { c=$1; shift; expect "$c" POST "$X" -H "$JSON" --data-binary "$1"; }
xfer 400 "{\"path\":\"a.bin\",\"to_dir\":\"$DOCS\",\"zzz\":1}"
body_has '"message":"unknown transfer field: zzz"'
xfer 400 '{"path":"a.bin"}'
body_has '{"error":"invalid_argument","message":"to_dir must be a directory id"}'
xfer 400 "{\"path\":\"a.bin\",\"to_dir\":\"$D\"}"
body_has 'to_dir is the directory of the request; use move inside one directory'
xfer 400 "{\"path\":\"a.bin\",\"to_dir\":\"$DOCS\",\"copy\":\"yes\"}"
body_has '"message":"copy must be true or false"'
xfer 400 "{\"path\":\"../a.bin\",\"to_dir\":\"$DOCS\"}"
xfer 400 "{\"to_dir\":\"$DOCS\"}"
expect 415 POST "$X" --data-binary "{\"path\":\"a.bin\",\"to_dir\":\"$DOCS\"}" -H 'Content-Type: text/plain'
expect 405 GET "$X"
head_has '^Allow: POST$'
xfer 404 '{"path":"a.bin","to_dir":"0123456789abcdef0123456789abcdef"}'
body_has '{"error":"not_found","message":"not found: directory not found"}'
xfer 404 "{\"path\":\"nothing.bin\",\"to_dir\":\"$DOCS\"}"
body_has '{"error":"not_found","message":"not found: the source does not exist"}'
"$CLI" --state "$ROOT/state" status > "$W/status.before"
xfer 404 "{\"path\":\"a.bin\",\"to_dir\":\"$DOCS\",\"new_path\":\"no/such/a.bin\"}"
body_has '"message":"not found: parent folder does not exist"'
body_lacks '"transfer"'
xfer 409 "{\"path\":\"a.bin\",\"to_dir\":\"$DOCS\",\"new_path\":\"notes\",\"copy\":true}"
err_is is_directory
body_has '"message":"path is a folder: a folder exists at the destination; a file never replaces a folder"'
body_has '"complete":false'
body_has '"failed":[{"path":"a.bin","new_path":"notes","error":"is_directory"'
xfer 409 "{\"path\":\"a.bin\",\"to_dir\":\"$DOCS\",\"new_path\":\"readme.txt/a.bin\"}"
body_has '{"error":"conflict","message":"path conflict: a parent of the destination is a file"}'
"$CLI" --state "$ROOT/state" status | cmp -s - "$W/status.before" || fail "a refused transfer changed the catalog"
# copy: the bytes and the modification time travel; the source stays
xfer 200 "{\"path\":\"a.bin\",\"to_dir\":\"$DOCS\",\"copy\":true}"
body_has "{\"id\":\"$D\",\"to_dir\":\"$DOCS\",\"path\":\"a.bin\",\"new_path\":\"a.bin\",\"operation\":\"copy\",\"kind\":\"file\",\"complete\":true,\"files\":1,\"copied\":1,\"bytes_copied\":100,\"already_present\":0,\"source_deleted\":0,\"folders_created\":0,\"dest_existed\":false}"
expect 200 GET "/v1/dirs/$DOCS/files/a.bin"
same "$W/want100" "$W/body" "transferred copy"
expect 200 GET "$F/a.bin"
same "$W/want100" "$W/body" "copy source"
expect 200 GET "/v1/dirs/$DOCS/browse"
body_has '"name":"a.bin","path":"a.bin","kind":"file","size":100'
body_has '"mtime":{"seconds":1600000000,"nanoseconds":0}'
# the same bytes at the destination count as transferred (a retry finishes cleanly)
xfer 200 "{\"path\":\"a.bin\",\"to_dir\":\"$DOCS\",\"copy\":true}"
body_has '"copied":0,"bytes_copied":0,"already_present":1,"source_deleted":0,"folders_created":0,"dest_existed":true}'
# other content: 409 exists with the report, then replaced with "overwrite"
xfer 409 "{\"path\":\"sp ace/été.txt\",\"to_dir\":\"$DOCS\",\"new_path\":\"a.bin\",\"copy\":true}"
body_has '"error":"exists","message":"path exists: a file with other content exists at the destination"'
body_has '"transfer":{'
body_has '"failed_count":1'
xfer 200 "{\"path\":\"sp ace/été.txt\",\"to_dir\":\"$DOCS\",\"new_path\":\"a.bin\",\"copy\":true,\"overwrite\":true}"
body_has '"copied":1,"bytes_copied":11,"already_present":0,"source_deleted":0,"folders_created":0,"dest_existed":true}'
expect 200 GET "/v1/dirs/$DOCS/files/a.bin"
same "$W/b.bin" "$W/body" "overwritten by a transfer"
# move: copy, read back, then the source goes to the bin
expect 201 PUT "$F/mv.bin" -T "$W/want100"
xfer 200 "{\"path\":\"mv.bin\",\"to_dir\":\"$DOCS\",\"new_path\":\"moved.bin\"}"
body_has '"operation":"move","kind":"file","complete":true,"files":1,"copied":1,"bytes_copied":100,"already_present":0,"source_deleted":1'
expect 404 GET "$F/mv.bin"
expect 200 GET "/v1/dirs/$DOCS/files/moved.bin"
same "$W/want100" "$W/body" "moved file"
# /admin/bin rows are Go binRows' maps: keys sorted (dir, dir_name, files, id, kind, ..., path)
binrow() { grep -o '{[^{}]*"dir":"'"$1"'","dir_name":"'"$2"'"[^{}]*"path":"'"$3"'"[^{}]*}' "$W/body" | grep "$4" | grep -o '"id":"[0-9a-f]\{32\}"' | cut -c7-38 | sed -n 1p; }
expect 200 GET /admin/bin -H "$ADMIN"
[ -n "$(binrow "$D" work2 mv.bin .)" ] || fail "the moved source is in the bin"
# folders: parents first, empty folders too; a complete move removes the source folder
printf 'x' > "$W/x.txt"
printf 'y' > "$W/y.txt"
expect 201 PUT "$F/tree/x.txt" -T "$W/x.txt"
expect 201 PUT "$F/tree/sub/y.txt" -T "$W/y.txt"
expect 201 POST "/v1/dirs/$D/folders" -H "$JSON" --data-binary '{"path":"tree/empty"}'
xfer 409 "{\"path\":\"tree\",\"to_dir\":\"$DOCS\",\"new_path\":\"readme.txt\"}"
body_has '{"error":"not_directory","message":"path is a file, not a folder: a file exists at the destination; a folder never replaces a file"}'
xfer 200 "{\"path\":\"tree\",\"to_dir\":\"$DOCS\"}"
body_has '"operation":"move","kind":"folder","complete":true,"files":2,"copied":2,"bytes_copied":2,"already_present":0,"source_deleted":2,"folders_created":3,"dest_existed":false,"source_removed":true}'
expect 404 GET "/v1/dirs/$D/browse?path=tree"
expect 200 GET "/v1/dirs/$DOCS/files/tree/sub/y.txt"
same "$W/y.txt" "$W/body" "moved folder file"
expect 200 GET "/v1/dirs/$DOCS/browse?path=tree"
body_has '"name":"empty","path":"tree/empty","kind":"folder"'
# a merge into a folder that is there: a clash is skipped and reported, the rest goes on
expect 201 PUT "$F/tree/x.txt" -T "$W/y.txt"
expect 201 PUT "$F/tree/z.txt" -T "$W/x.txt"
xfer 409 "{\"path\":\"tree\",\"to_dir\":\"$DOCS\"}"
body_has '"error":"exists","message":"path exists: a file with other content exists at the destination"'
body_has '"complete":false,"files":2,"copied":1,"bytes_copied":1,"already_present":0,"source_deleted":1,"folders_created":0,"dest_existed":true,"source_removed":false'
body_has '"failed":[{"path":"tree/x.txt","new_path":"tree/x.txt","error":"exists"'
expect 200 GET "$F/tree/x.txt"
same "$W/y.txt" "$W/body" "a skipped file stays at the source"
expect 404 GET "$F/tree/z.txt"
expect 200 GET "/v1/dirs/$DOCS/files/tree/x.txt"
same "$W/x.txt" "$W/body" "a skipped file leaves the destination as it was"
# a shared directory is a destination too (pool_transfer.c; native/tests/pool_transfer.sh has
# the full set); its member directories are not addressable
req GET /api/pools -H "$ADMIN"
if [ "$CODE" = 200 ]; then
  expect 201 POST /v1/dirs -H "$JSON" --data-binary '{"name":"xpool","mode":"shared"}'
  XPOOL=$(jstr id)
  [ ${#XPOOL} = 32 ] || fail "shared dir id"
  xfer 200 "{\"path\":\"tree\",\"to_dir\":\"$XPOOL\",\"copy\":true}"
  body_has '"complete":true,"copied":1,'
  body_has "\"id\":\"$D\",\"kind\":\"folder\",\"new_path\":\"tree\",\"operation\":\"copy\""
  body_has "\"to_dir\":\"$XPOOL\"}"
  expect 200 GET "/v1/dirs/$XPOOL/files/tree/x.txt"
  same "$W/y.txt" "$W/body" "copied into a shared directory"
  expect 200 GET "$F/tree/x.txt"
  same "$W/y.txt" "$W/body" "a copy keeps the source"
  XMEMBER=$(sed -n 's/.*"dir_id": *"\([0-9a-f]\{32\}\)".*/\1/p' "$ROOT/service/pools.json" | head -n 1)
  [ ${#XMEMBER} = 32 ] || fail "member dir id"
  xfer 404 "{\"path\":\"tree\",\"to_dir\":\"$XMEMBER\",\"copy\":true}"
  body_has '{"error":"not_found","message":"directory not found"}'
fi
# the admin mirror has the route too
expect 200 POST "/admin/files$X" -H "$ADMIN" -H "$JSON" --data-binary "{\"path\":\"tree\",\"to_dir\":\"$DOCS\",\"new_path\":\"tree2\",\"copy\":true}"
body_has '"operation":"copy","kind":"folder","complete":true,"files":1,"copied":1'
expect 200 DELETE "$F/tree/x.txt"

# ---------------- bin (admin) ----------------
expect 200 DELETE "$F/empty.bin"
TRASH=$(jstr trash_id)
expect 404 GET "$F/empty.bin"
expect 403 GET /admin/bin
expect 200 GET /admin/bin -H "$ADMIN"
body_has "\"id\":\"$TRASH\""
body_has '"path":"f2"'
expect 400 GET "/admin/bin/$TRASH/browse" -H "$ADMIN"
body_has 'not a folder'
expect 400 GET /admin/bin/nothex/browse -H "$ADMIN"
expect 404 GET /admin/bin/nothing -H "$ADMIN"
expect 405 GET /admin/bin/restore -H "$ADMIN"
expect 405 POST /admin/bin -H "$ADMIN" -H "$JSON" --data-binary '{}'
expect 200 POST /admin/bin/restore -H "$ADMIN" -H "$JSON" --data-binary "{\"id\":\"$TRASH\"}"
expect 200 GET "$F/empty.bin"
expect '404|409' POST /admin/bin/restore -H "$ADMIN" -H "$JSON" --data-binary "{\"id\":\"$TRASH\"}"
expect 400 POST /admin/bin/restore -H "$ADMIN" -H "$JSON" --data-binary '{"id":"bad id"}'
expect 200 GET /admin/bin -H "$ADMIN"
FOLDER=$(binrow "$D" work2 f2 .)
[ ${#FOLDER} = 32 ] || fail "bin folder item"
expect 200 GET "/admin/bin/$FOLDER/browse" -H "$ADMIN"
body_has '"name":"once.bin"'
expect 404 GET "/admin/bin/$FOLDER/browse?path=nothing" -H "$ADMIN"
expect 400 POST /admin/bin/purge -H "$ADMIN" -H "$JSON" --data-binary "{\"id\":\"$FOLDER\"}"
err_is confirmation_required
expect 200 POST /admin/bin/purge -H "$ADMIN" -H "$JSON" --data-binary "{\"id\":\"$FOLDER\",\"confirm\":true}"
expect 200 GET /admin/bin -H "$ADMIN"
body_lacks "\"id\":\"$FOLDER\""
expect 400 POST /admin/bin/empty -H "$ADMIN" -H "$JSON" --data-binary '{"confirm":true,"id":"x"}'
expect 400 POST /admin/bin/empty -H "$ADMIN" -H "$JSON" --data-binary '{"confirm":"yes"}'
expect 200 DELETE "/v1/dirs/$D"
expect 200 GET /v1/dirs
body_lacks "\"id\":\"$D\""
expect 200 GET /admin/bin -H "$ADMIN"
DTRASH=$(binrow "$D" work2 "" '"kind":"dir"')
[ ${#DTRASH} = 32 ] || fail "bin dir item"
expect 404 GET "$F/a.bin"
expect 200 POST /admin/bin/restore -H "$ADMIN" -H "$JSON" --data-binary "{\"id\":\"$DTRASH\"}"
expect 200 GET "$F/a.bin"
same "$W/want100" "$W/body" "after dir restore"
expect 200 DELETE "$F/attr.bin"
expect 200 POST /admin/bin/empty -H "$ADMIN" -H "$JSON" --data-binary '{"confirm":true}'
body_has '"purged":'

# ---------------- admin mirror ----------------
M="/admin/files/v1/dirs/$D/files"
expect 403 PUT "$M/m.bin" -T "$W/a.bin"
err_is admin_header_required
# admin writes do not depend on the /v1 write opt-in
mv "$ROOT/.okdisk-dav-writable" "$W/marker"
expect 201 PUT "$M/m.bin" -T "$W/a.bin" -H "$ADMIN"
mv "$W/marker" "$ROOT/.okdisk-dav-writable"
expect 200 GET "$M/m.bin"    # GET downloads are exempt from the admin header (admin.go isAdminFileDownload)
same "$W/a.bin" "$W/body" "header-less admin download"
expect 403 GET "$M/m.bin" -H 'Sec-Fetch-Site: cross-site'   # every other guard still applies
expect 403 HEAD "$M/m.bin"   # HEAD is not a download there
expect 403 GET /admin/files
expect 200 GET "$M/m.bin" -H "$ADMIN"
same "$W/a.bin" "$W/body" "admin download"
expect 206 GET "$M/m.bin" -H 'Range: bytes=0-0' -H "$ADMIN"
expect 200 GET /admin/files/v1/dirs -H "$ADMIN"
body_has '"name":"work2"'
expect 403 GET /admin/files/v1/dirs
expect 200 GET "/admin/files/v1/dirs/$D/browse" -H "$ADMIN" -H "Origin: http://127.0.0.1:$PORT"
expect 403 GET "/admin/files/v1/dirs/$D/browse" -H "$ADMIN" -H 'Sec-Fetch-Site: cross-site'
expect 404 GET /admin/files/nothing -H "$ADMIN"
expect 200 DELETE "$M/m.bin" -H "$ADMIN"

# ---------------- verification against damaged replicas ----------------
expect 200 GET "/v1/dirs/$DOCS/browse?path=notes"
TODO_SHA=$(grep -o '"name":"todo.txt","path":"notes/todo.txt","kind":"file","size":512,"sha256":"[0-9a-f]*"' "$W/body" | sed 's/.*"sha256":"//;s/"$//')
[ ${#TODO_SHA} = 64 ] || fail "todo sha"
OBJS=$(find "$ROOT/stores" -type f -name "$TODO_SHA")
[ "$(printf '%s\n' "$OBJS" | wc -l)" -eq 2 ] || fail "expected two replicas of notes/todo.txt"
# Damage one copy at a time: the read must still return the verified bytes; the copy the core
# tries first is reported as a degraded read.
degraded=0
for obj in $OBJS; do
  chmod u+w "$obj"
  cp "$obj" "$W/saved"
  printf 'XXXX' | dd of="$obj" bs=1 seek=100 conv=notrunc 2> /dev/null
  expect 200 GET "/v1/dirs/$DOCS/files/notes/todo.txt"
  [ "$(sha "$W/body")" = "$TODO_SHA" ] || fail "read with one damaged copy returned other bytes"
  if tr -d '\r' < "$W/head" | grep -qi '^X-OKDisk-Degraded: 1$'; then degraded=$((degraded + 1)); fi
  cp "$W/saved" "$obj"
done
[ "$degraded" = 1 ] || fail "expected exactly one degraded read, got $degraded"
for obj in $OBJS; do printf 'XXXX' | dd of="$obj" bs=1 seek=100 conv=notrunc 2> /dev/null; done
expect '503|500' GET "/v1/dirs/$DOCS/files/notes/todo.txt"
body_lacks 'XXXX'
expect 200 GET "/v1/dirs/$PHOTOS/browse"
COVER_SHA=$(grep -o '"name":"cover.png","path":"cover.png","kind":"file","size":12288,"sha256":"[0-9a-f]*"' "$W/body" | sed 's/.*"sha256":"//;s/"$//')
COVER=$(find "$ROOT/stores" -type f -name "$COVER_SHA")
[ -n "$COVER_SHA" ] && [ -f "$COVER" ] || fail "cover object"
chmod u+w "$COVER"
printf 'XXXX' | dd of="$COVER" bs=1 seek=10 conv=notrunc 2> /dev/null
expect '503|500' GET "/v1/dirs/$PHOTOS/files/cover.png"
body_lacks 'XXXX'
head_lacks '^Content-Type: application/octet-stream'

# ---------------- concurrency ----------------
j=1
while [ $j -le 6 ]; do
  head -c $((150000 + j)) /dev/urandom > "$W/c$j"
  j=$((j + 1))
done
j=1
pids=
while [ $j -le 6 ]; do
  curl -sS --noproxy 127.0.0.1 --globoff --max-time 60 -o "$W/cres$j" -w '%{http_code}' -T "$W/c$j" \
    "$U$F/par/c$j" > "$W/ccode$j" &
  pids="$pids $!"
  j=$((j + 1))
done
for p in $pids; do wait "$p" || :; done
j=1
pids=
while [ $j -le 6 ]; do
  [ "$(cat "$W/ccode$j")" = 201 ] || fail "parallel upload $j: $(cat "$W/ccode$j") $(cat "$W/cres$j")"
  curl -sS --noproxy 127.0.0.1 --globoff --max-time 60 -o "$W/cget$j" -w '%{http_code}' "$U$F/par/c$j" \
    > "$W/gcode$j" &
  pids="$pids $!"
  j=$((j + 1))
done
for p in $pids; do wait "$p" || :; done
j=1
while [ $j -le 6 ]; do
  [ "$(cat "$W/gcode$j")" = 200 ] || fail "parallel download $j: $(cat "$W/gcode$j")"
  same "$W/c$j" "$W/cget$j" "parallel download $j"
  j=$((j + 1))
done
N=$((N + 12))

# ---------------- isolation and shutdown ----------------
set -- "$ROOT"/native/tmp/run.*
[ $# = 1 ] && [ -d "$1/files/uploads" ] && [ -d "$1/files/downloads" ] || fail "no per-run staging area: $*"
RUN=$1
[ "$(nat_mode "$RUN")" = 700 ] || fail "run staging directory is not 0700"
left=$(find "$RUN" -type f | head -n 5)
[ -z "$left" ] || fail "staging leftovers: $left"
N=$((N + 1))
kill -TERM "$PID"
i=0
while kill -0 "$PID" 2> /dev/null && [ $i -lt 100 ]; do sleep 0.1; i=$((i + 1)); done
if kill -0 "$PID" 2> /dev/null; then fail "server did not stop on SIGTERM"; fi
rc=0
wait "$PID" || rc=$?
PID=
[ "$rc" = 0 ] || fail "server exit status $rc"
[ ! -e "$RUN" ] || fail "the empty run staging directory was left behind"
(cd "$ROOT" && find files-staging native/tmp .okdisk-dav-tmp -type f -exec cksum {} + | sort) > "$W/keep.after"
cmp -s "$W/keep.before" "$W/keep.after" || fail "files that predate the server changed: $(diff "$W/keep.before" "$W/keep.after")"
N=$((N + 2))
OK=1
echo "files.sh: $N checks passed"

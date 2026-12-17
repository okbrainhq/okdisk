#!/bin/sh
# native/tests/pool_share_write.sh - writes into a shared directory (pool) through the WebDAV
# network share and the OKPhotos direct API of okdisk-native --existing (POOL.md "Writes through
# the share"; Go: linux/dav/pool_write.go, direct_write.go), on fresh synthetic stores only.
#   BIN=/abs/okdisk-native CLI=/abs/okdiskctl sh native/tests/pool_share_write.sh          (native-check)
#   BIN=... CLI=... OKDISKD=/abs/okdiskd sh native/tests/pool_share_write.sh               (+ Go round trip)
# Part 1 (no Go): two stores, a shared directory; over WebDAV MKCOL, PUT (new, overwrite, no
# parent, onto a collection, X-OkDisk-Group), PROPPATCH of the mtime, COPY (file, Overwrite: F,
# collection 405), MOVE (file, over a file, Overwrite: F, a folder spread over both members through
# the journal), LOCK of an unmapped name, DELETE (file, folder on every member); each member
# directory checked with okdiskctl (no copy left behind, nothing outside the request touched), no
# member id in any reply; the direct API (init, mkdir, put, replace, rename, remove, rmdir) with
# its marker; a read-only pool (ACL ro, a read-only share) and an authorised one (ACL rw by pool
# id); one store taken offline: changes of what it holds answer 503 + Retry-After and change
# nothing, new files go to the member that is there.
# Part 2 (OKDISKD set): okdiskd makes the layout and the share; the native daemon runs the photo
# lifecycle of the direct API (init of a working and a previews root, mkdir, put, replace, rename) and WebDAV writes into the pool;
# okdiskd reopens it and reads the same marker, paths and bytes (direct API, WebDAV, /v1), writes
# itself; the native daemon reopens that, removes and renames; okdiskd reads the final state and
# its check job succeeds (C -> Go -> C -> Go).
# Every listener binds a numeric 127.0.0.1 port picked free at run time; curl talks only to those.
# Everything lives in a fresh mktemp directory under build/native/work (removed on success).
set -eu
umask 077

: "${BIN:?BIN=/abs/path/to/okdisk-native}" "${CLI:?CLI=/abs/path/to/okdiskctl}"
OKDISKD=${OKDISKD:-}
case $BIN$CLI in /*/*) ;; *) echo "pool_share_write.sh: BIN and CLI must be absolute" >&2; exit 2 ;; esac
case $OKDISKD in "" | /*) ;; *) echo "pool_share_write.sh: OKDISKD must be absolute" >&2; exit 2 ;; esac
COMPAT=$PWD/native/compat/state/service
[ -f "$COMPAT/.okdisk-service" ] || { echo "pool_share_write.sh: run from the repository root" >&2; exit 2; }
mkdir -p build/native/work
W=$(mktemp -d "$PWD/build/native/work/poolsw.XXXXXX")
W=$(cd "$W" && pwd -P)
PASS=0 SRV_PID= GO_PID= URL=

cleanup() {
  rc=$?
  for p in $SRV_PID $GO_PID; do kill -KILL "$p" 2>/dev/null || :; wait "$p" 2>/dev/null || :; done
  if [ "$rc" = 0 ]; then rm -rf "$W"; else echo "pool_share_write.sh: FAILED (work dir kept: $W)" >&2; fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP

fail() {
  echo "FAIL: $*" >&2
  for f in srv.err go.err; do [ ! -s "$W/$f" ] || sed "s/^/  $f: /" "$W/$f" | tail -8 >&2; done
  exit 1
}
ok() { PASS=$((PASS + 1)); echo "ok $PASS - $*"; }
gone() { case $(ps -o stat= -p "$1" 2>/dev/null) in "" | Z*) return 0 ;; *) return 1 ;; esac; }
free_port() {
  python3 -I -c 'import socket
s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()'
}
raw() {
  m=$1 u=$2
  shift 2
  CODE=$(curl -q --noproxy '127.0.0.1' --globoff --path-as-is -sS --max-time 60 -X "$m" -o "$W/body" \
    -D "$W/head" -w '%{http_code}' "$@" "$u" 2>/dev/null) || CODE=000
}
req() { m=$1 p=$2; shift 2; raw "$m" "$URL$p" -H 'X-OKDisk-Admin: 1' "$@"; }
api() { if [ $# -ge 3 ]; then req "$1" "$2" -H 'Content-Type: application/json' --data-binary "$3"; else req "$1" "$2"; fi; }
user() { m=$1 p=$2; shift 2; raw "$m" "http://127.0.0.1:$PU$p" "$@"; }
share() { m=$1 p=$2; shift 2; raw "$m" "http://127.0.0.1:$PS$p" "$@"; }
# direct OP QUERY [CURL_OPTS...]: the OKPhotos direct API on the share
direct() { o=$1 q=$2; shift 2; m=GET; case $o in stat | file | hash | walk) ;; *) m=POST ;; esac
  share "$m" "/_okdisk/v1/$o?$q" -H 'X-OKDisk-API: 1' "$@"; }
want() { [ "$CODE" = "$1" ] || fail "$2: status $CODE, want $1: $(head -c 400 "$W/body")"; }
has() { grep -q -- "$1" "$W/body" || fail "$2: no $1 in $(head -c 600 "$W/body")"; }
lacks() { if grep -q -- "$1" "$W/body"; then fail "$2: unexpected $1 in $(head -c 600 "$W/body")"; fi; }
. "$(dirname "$0")/portable.inc"
hdr() { nat_hdr "$W/head" "$1"; }
field() { sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p" "$W/body" | head -n 1; }
same() { cmp -s "$W/body" "$1" || fail "$2: bytes differ"; }
nomember() { lacks 'okdisk-pool' "$1 (member name)"; for m in $MEMBERS; do lacks "$m" "$1 (member id)"; done; }

start_native() {
  : > "$W/srv.out"
  "$BIN" --existing --cli "$CLI" --admin-port 0 "$@" > "$W/srv.out" 2> "$W/srv.err" &
  SRV_PID=$!
  i=0
  while [ "$(wc -l < "$W/srv.out")" -lt 1 ]; do
    i=$((i + 1)); [ $i -le 200 ] || fail "native printed no URL"
    kill -0 "$SRV_PID" 2>/dev/null || fail "native exited early"; sleep 0.05
  done
  URL=$(sed -n '1s|^okdisk-native: admin site \(http://127\.0\.0\.1:[1-9][0-9]*\)/$|\1|p' "$W/srv.out")
  [ -n "$URL" ] || fail "bad first line: $(head -n 1 "$W/srv.out")"
}
start_go() {
  : > "$W/go.out"
  "$OKDISKD" --cli "$CLI" --admin-port 0 "$@" > "$W/go.out" 2> "$W/go.err" &
  GO_PID=$!
  i=0
  while ! grep -q '^okdiskd: admin site ' "$W/go.out"; do
    i=$((i + 1)); [ $i -le 200 ] || fail "okdiskd printed no URL"
    kill -0 "$GO_PID" 2>/dev/null || fail "okdiskd exited early"; sleep 0.05
  done
  URL=$(sed -n 's|^okdiskd: admin site \(http://127\.0\.0\.1:[1-9][0-9]*\)/$|\1|p' "$W/go.out")
}
stop_pid() {
  eval "pid=\$$1"
  kill -TERM "$pid"
  i=0
  while kill -0 "$pid" 2>/dev/null && ! gone "$pid"; do
    i=$((i + 1)); [ $i -le 300 ] || fail "$1 did not stop"; sleep 0.05
  done
  rc=0; wait "$pid" || rc=$?
  eval "$1="
  [ "$rc" = 0 ] || fail "$1 exit status $rc"
}
wait_job() {
  i=0
  while :; do
    api GET "/api/jobs/$1"; want 200 "job $1"
    grep -q '"state":"running"' "$W/body" || return 0
    i=$((i + 1)); [ $i -le 300 ] || fail "job $1 still running"; sleep 0.05
  done
}

layout() {
  mkdir -p "$1/disks/a" "$1/disks/b"
  "$CLI" --state "$1/state" register "$1/disks/a" > /dev/null
  "$CLI" --state "$1/state" register "$1/disks/b" > /dev/null
  mkdir -m 700 "$1/service" "$1/service/candidates" "$1/service/tmp"
  cp "$COMPAT/.okdisk-service" "$COMPAT/jobs.json" "$1/service/"
  : > "$1/service/service.lock"
}

# ctl ARGS...: okdiskctl on the layout's state (JSON on stdout); members: the pool's member dirs.
ctl() { "$CLI" --state "$L/state" "$@"; }
member_ids() {
  ctl status | python3 -I -c 'import json, sys
d = json.load(sys.stdin)
for x in d.get("dirs") or []:
    if x.get("name", "").startswith(".okdisk-pool/" + sys.argv[1]): print(x["id"])' "$1"
}
# holders FOLDER: how many member directories hold FOLDER (explicitly or implied by a file).
holders() {
  n=0
  for m in $MEMBERS; do if ctl browse "$m" "$1" > /dev/null 2>&1; then n=$((n + 1)); fi; done
  echo $n
}
# files DIR: "DIR6 PATH SHA" of every live file of the core directory DIR (okdiskctl list).
files() {
  ctl list "$1" 2> /dev/null | python3 -I -c 'import json, sys
d = json.load(sys.stdin)
for f in d.get("files") or []: print(sys.argv[1][:6], f["path"], f["sha256"])' "$1" || :
}
# where PATH: the member ids holding a live file at PATH (one per line).
where() { for m in $MEMBERS; do files "$m" | grep -q " $1 " && echo "$m"; done; :; }
# snapshot NAME: the live files of every member and of the plain directory, for "nothing else
# changed" checks.
snapshot() { : > "$W/snap.$1"; for m in $MEMBERS $DOCS; do files "$m" >> "$W/snap.$1"; done; sort -o "$W/snap.$1" "$W/snap.$1"; }

for i in 1 2 3 4 5 6 7 8; do printf 'photo %s bytes\n' "$i" > "$W/p$i"; done
head -c 300000 /dev/urandom > "$W/big"
printf 'replaced bytes\n' > "$W/new"
: > "$W/empty"
LIB=0123456789abcdef0123456789abcdef
printf '{"format":"okphotos-root","version":1,"library_id":"%s","role":"working"}' "$LIB" > "$W/marker"
Q="library=$LIB&role=working"
# a previews library (replace only works there, on thumbnails/XX/<sha>.jpg)
printf '{"format":"okphotos-root","version":1,"library_id":"%s","role":"previews"}' "$LIB" > "$W/pmarker"
QP="library=$LIB&role=previews"
SHA1=$(nat_sha256 < "$W/p1" | cut -c1-64)
TH="thumbnails/$(printf %s "$SHA1" | cut -c1-2)/$SHA1.jpg"

# ==== 1. native only ==============================================================================
L=$W/l
layout "$L"
start_native --state "$L/state" --service-dir "$L/service"
api POST /api/dirs '{"name":"docs","replicas":2}'; want 200 mkdir; DOCS=$(field id)
api POST /api/dirs '{"name":"media","mode":"shared"}'; want 200 "shared directory"; MEDIA=$(field id)
MEMBERS=$(member_ids "$MEDIA")
[ "$(echo "$MEMBERS" | wc -l)" -eq 2 ] || fail "the shared directory has $(echo "$MEMBERS" | wc -l) members: $MEMBERS"
PU=$(free_port); PS=$(free_port)
api PUT /api/share "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PS,\"writable\":true}"; want 200 "writable share"
share OPTIONS /media/; want 200 OPTIONS; [ "$(hdr DAV)" = "1, 2" ] || fail "class 2 inside the pool: $(hdr DAV)"
share PROPFIND / -H 'Depth: 1'; want 207 "root"
python3 -I - "$W/body" <<'EOF' || fail "the pool at the root is not writable in PROPFIND"
import re, sys
b = open(sys.argv[1]).read()
r = [x for x in b.split("<D:response>") if "<D:href>/media/</D:href>" in x]
sys.exit(0 if r and "<D:lockentry>" in r[0] else 1)
EOF
ok "writable share: DAV class 2 and write locks offered inside the shared directory"

# --- MKCOL / PUT ---
share MKCOL /media/photos; want 201 MKCOL; nomember MKCOL
share MKCOL /media/photos; want 405 "MKCOL again"
share MKCOL /media/no/such; want 409 "MKCOL without the parent"
[ "$(holders photos)" -ge 1 ] || fail "MKCOL left no folder on a member"
i=1
while [ $i -le 8 ]; do
  share PUT "/media/photos/IMG_000$i.jpg" --data-binary @"$W/p$i"; want 201 "PUT $i"
  i=$((i + 1))
done
share PUT /media/photos/IMG_0001.jpg --data-binary @"$W/new"; want 204 "PUT overwrite"
share GET /media/photos/IMG_0001.jpg; want 200 "GET overwritten"; same "$W/new" "GET overwritten"
[ "$(where photos/IMG_0001.jpg | wc -l)" -eq 1 ] || fail "overwrite left a copy on another member: $(where photos/IMG_0001.jpg)"
share PUT /media/none/x.jpg --data-binary @"$W/p1"; want 409 "PUT without the parent"
share PUT /media/photos --data-binary @"$W/p1"; want 405 "PUT onto a collection"
share PUT /media/photos/g.jpg -H 'X-OkDisk-Group: ../x' --data-binary @"$W/p1"; want 400 "bad X-OkDisk-Group"
share PUT /media/photos/g.jpg -H 'X-OkDisk-Group: photos' -H 'X-OkDisk-Group: photos' --data-binary @"$W/p1"; want 400 "repeated X-OkDisk-Group"
share GET /media/photos/g.jpg; want 404 "refused PUTs wrote nothing"
share PUT /media/photos/big.bin -H 'X-OC-Mtime: 1700000000' --data-binary @"$W/big"; want 201 "PUT with mtime"
share GET /media/photos/big.bin; want 200 "GET big"; same "$W/big" "GET big"
[ "$(hdr Last-Modified)" = "Tue, 14 Nov 2023 22:13:20 GMT" ] || fail "X-OC-Mtime: $(hdr Last-Modified)"
SPREAD=0
for m in $MEMBERS; do ctl browse "$m" photos 2> /dev/null | grep -q IMG_ && SPREAD=$((SPREAD + 1)); done
share PROPFIND /media/photos/ -H 'Depth: 1'; want 207 "PROPFIND photos"; nomember PROPFIND
for i in 1 2 3 4 5 6 7 8; do has "/media/photos/IMG_000$i.jpg" "listing $i"; done
user_read() { req GET "/admin/files/v1/dirs/$MEDIA/files/$1"; }
user_read photos/IMG_0003.jpg; want 200 "admin /v1 reads the DAV write"; same "$W/p3" "admin read"
ok "MKCOL (201, 405, 409), PUT (new on $SPREAD member(s), overwrite in place, 409, 405, X-OkDisk-Group 400, X-OC-Mtime), merged listing, /v1 reads it"

# --- PROPPATCH / COPY / LOCK ---
PP='<?xml version="1.0"?><D:propertyupdate xmlns:D="DAV:"><D:set><D:prop><D:getlastmodified>Sun, 13 Sep 2020 12:26:40 GMT</D:getlastmodified></D:prop></D:set></D:propertyupdate>'
share PROPPATCH /media/photos/IMG_0002.jpg --data-binary "$PP"; want 207 PROPPATCH; has 'HTTP/1.1 200 OK' "PROPPATCH ok"
share GET /media/photos/IMG_0002.jpg; [ "$(hdr Last-Modified)" = "Sun, 13 Sep 2020 12:26:40 GMT" ] || fail "PROPPATCH mtime: $(hdr Last-Modified)"
share PROPPATCH /media/photos --data-binary "$PP"; want 207 "PROPPATCH folder"; has 'HTTP/1.1 200 OK' "PROPPATCH folder ok"
share COPY /media/photos/IMG_0003.jpg -H "Destination: http://127.0.0.1:$PS/media/photos/copy3.jpg"; want 201 COPY
share GET /media/photos/copy3.jpg; want 200 "GET copy"; same "$W/p3" "COPY bytes"
share COPY /media/photos/IMG_0004.jpg -H "Destination: http://127.0.0.1:$PS/media/photos/copy3.jpg" -H 'Overwrite: F'; want 412 "COPY Overwrite F"
share COPY /media/photos/IMG_0004.jpg -H "Destination: http://127.0.0.1:$PS/media/photos/copy3.jpg"; want 204 "COPY over a file"
share GET /media/photos/copy3.jpg; same "$W/p4" "COPY over bytes"
[ "$(where photos/copy3.jpg | wc -l)" -eq 1 ] || fail "COPY over left two copies"
share COPY /media/photos -H "Destination: http://127.0.0.1:$PS/media/photos2"; want 405 "COPY of a collection"
[ "$(hdr Allow)" = "OPTIONS, PROPFIND, HEAD, GET, PUT, DELETE, MKCOL, MOVE, PROPPATCH, LOCK, UNLOCK" ] || fail "collection COPY Allow: $(hdr Allow)"
share PROPFIND /media/photos2 -H 'Depth: 0'; want 404 "refused COPY made nothing"
share MKCOL /media/coll; want 201 "MKCOL coll"
share COPY /media/photos/IMG_0005.jpg -H "Destination: http://127.0.0.1:$PS/media/coll"; want 405 "COPY onto a collection"
share COPY /media/photos/IMG_0005.jpg -H "Destination: http://127.0.0.1:$PS/media/coll" -H 'Overwrite: F'; want 412 "COPY onto a collection, Overwrite F"
share DELETE /media/coll; want 204 "DELETE coll"
LK='<?xml version="1.0"?><D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype><D:owner>t</D:owner></D:lockinfo>'
share LOCK /media/photos/locked.txt --data-binary "$LK"; want 201 "LOCK of an unmapped name"
TOKEN=$(hdr Lock-Token)
share GET /media/photos/locked.txt; want 200 "LOCK made an empty file"; same "$W/empty" "LOCK empty file"
share PUT /media/photos/locked.txt --data-binary @"$W/p1"; want 423 "PUT without the lock token"
share PUT /media/photos/locked.txt -H "If: ($TOKEN)" --data-binary @"$W/p1"; want 204 "PUT with the lock token"
share UNLOCK /media/photos/locked.txt -H "Lock-Token: $TOKEN"; want 204 UNLOCK
ok "PROPPATCH mtime (file, folder), COPY (201, 412, over a file in place, collection 405 with Go's Allow), LOCK of an unmapped name, 423 without the token"

# --- MOVE ---
share MOVE /media/photos/IMG_0006.jpg -H "Destination: http://127.0.0.1:$PS/media/photos/renamed6.jpg"; want 201 "MOVE file"
share GET /media/photos/IMG_0006.jpg; want 404 "MOVE source gone"
share GET /media/photos/renamed6.jpg; same "$W/p6" "MOVE bytes"
[ "$(where photos/renamed6.jpg | wc -l)" -eq 1 ] || fail "MOVE made a copy"
share MOVE /media/photos/IMG_0007.jpg -H "Destination: http://127.0.0.1:$PS/media/photos/renamed6.jpg" -H 'Overwrite: F'; want 412 "MOVE Overwrite F"
share GET /media/photos/IMG_0007.jpg; want 200 "412 kept the source"
# over a file that may live on the other member (journalled MoveFileOver)
share MOVE /media/photos/IMG_0007.jpg -H "Destination: http://127.0.0.1:$PS/media/photos/IMG_0008.jpg"; want 204 "MOVE over a file"
share GET /media/photos/IMG_0008.jpg; same "$W/p7" "MOVE over bytes"
[ "$(where photos/IMG_0008.jpg | wc -l)" -eq 1 ] || fail "MOVE over left two files"
share MOVE /media/photos/IMG_0005.jpg -H "Destination: http://127.0.0.1:$PS/media/nofolder/x.jpg"; want 409 "MOVE without the parent"
share MOVE /media/photos -H "Destination: http://127.0.0.1:$PS/media/photos/sub"; want 403 "MOVE into itself"
share MOVE /media/photos -H "Destination: http://127.0.0.1:$PS/docs/photos"; want 405 "MOVE across top-level directories"
share GET /docs/photos/IMG_0005.jpg; want 404 "refused cross MOVE wrote nothing"
H_BEFORE=$(holders photos)
share MOVE /media/photos -H "Destination: http://127.0.0.1:$PS/media/album"; want 201 "MOVE folder"
share PROPFIND /media/photos -H 'Depth: 0'; want 404 "old folder gone"
share GET /media/album/IMG_0005.jpg; want 200 "moved file"; same "$W/p5" "moved file"
share GET /media/album/big.bin; same "$W/big" "moved big"
[ "$(holders photos)" = 0 ] || fail "a member still holds photos"
[ "$(holders album)" = "$H_BEFORE" ] || fail "album on $(holders album) members, photos was on $H_BEFORE"
api GET /api/pools/ops; want 200 ops; has '"folder_rename"' "the folder rename is a journal entry"
ok "MOVE (file in place, Overwrite F 412, over a file, 409, 403, cross 405, a folder on $H_BEFORE member(s) through the journal)"

# --- DELETE ---
share DELETE /media/album/IMG_0005.jpg; want 204 "DELETE file"
share GET /media/album/IMG_0005.jpg; want 404 "deleted"
share DELETE /media/album -H 'Depth: 0'; want 400 "DELETE folder Depth 0"
share MKCOL /media/trash-me; want 201 MKCOL
share PUT /media/trash-me/a.txt --data-binary @"$W/p1"; want 201 PUT
share DELETE /media/trash-me; want 204 "DELETE folder"
[ "$(holders trash-me)" = 0 ] || fail "a member still holds trash-me"
share DELETE /media/nope.txt; want 404 "DELETE missing"
req GET /admin/bin; want 200 bin; has "\"dir\":\"$MEDIA\"" "pool items in the bin under the pool"
ok "DELETE (file into its holder's bin, Depth 0 on a folder 400, a folder on every member, 404)"

# --- direct API ---
direct init "root=media" --data-binary @"$W/marker"; want 204 "direct init"
direct stat "root=media&$Q"; want 200 "marker accepted"
direct mkdir "root=media&$Q&path=Photos/2024/06"; want 204 "direct mkdir"
direct put "root=media&$Q&path=Photos/2024/06/IMG_1.HEIC" --data-binary @"$W/p1"; want 204 "direct put"
direct put "root=media&$Q&path=Photos/2024/06/IMG_1.HEIC" --data-binary @"$W/p2"; want 409 "direct put over a file"; has '"exists"' "exists"
direct put "root=media&$Q&path=Photos/2024/06/img_1.heic" --data-binary @"$W/p2"; want 409 "direct put case clash"
direct replace "root=media&$Q&path=Photos/2024/06/IMG_1.HEIC" --data-binary @"$W/new"; want 400 "replace outside a previews library"
direct file "root=media&$Q&path=Photos/2024/06/IMG_1.HEIC"; want 200 "direct file"; same "$W/p1" "direct put bytes"
share MKCOL /media/.previews; want 201 "MKCOL previews root"
direct init "root=media/.previews" --data-binary @"$W/pmarker"; want 204 "direct init previews"
direct replace "root=media/.previews&$QP&path=$TH" --data-binary @"$W/p1"; want 404 "direct replace without the folder"
direct mkdir "root=media/.previews&$QP&path=${TH%/*}"; want 204 "direct mkdir thumbnails"
direct replace "root=media/.previews&$QP&path=$TH" --data-binary @"$W/p1"; want 204 "direct replace (new)"
direct replace "root=media/.previews&$QP&path=$TH" --data-binary @"$W/new"; want 204 "direct replace"
direct file "root=media/.previews&$QP&path=$TH"; want 200 "direct file"; same "$W/new" "direct replaced bytes"
[ "$(where ".previews/$TH" | wc -l)" -eq 1 ] || fail "replace left two copies"
direct put "root=media/.previews&$QP&path=$TH" --data-binary @"$W/p2"; want 409 "put over a preview"
direct rename "root=media&$Q&path=Photos/2024/06/IMG_1.HEIC&to=Photos/2024/06/IMG_1b.HEIC"; want 204 "direct rename"
direct stat "root=media&$Q&path=Photos/2024/06/IMG_1.HEIC"; want 404 "rename source gone"
direct put "root=media&$Q&path=Photos/2024/06/IMG_2.HEIC" --data-binary @"$W/p2"; want 204 "direct put 2"
direct rename "root=media&$Q&path=Photos/2024/06/IMG_2.HEIC&to=Photos/2024/06/IMG_1b.HEIC"; want 409 "rename onto a file"
direct remove "root=media&$Q&path=Photos/2024/06/IMG_2.HEIC"; want 204 "direct remove"
direct rmdir "root=media&$Q&path=Photos/2024/06"; want 409 "rmdir of a folder with a file"
direct mkdir "root=media&$Q&path=Photos/empty"; want 204 "mkdir empty"
direct rmdir "root=media&$Q&path=Photos/empty"; want 204 "direct rmdir"
direct walk "root=media&$Q"; want 200 walk; has '"path":"Photos/2024/06/IMG_1b.HEIC"' "walk"; lacks 'IMG_2.HEIC' "walk removed"; nomember walk
direct put "root=media&library=fedcba9876543210fedcba9876543210&role=working&path=x.jpg" --data-binary @"$W/p1"; want 503 "wrong library"
direct put "root=media/Photos&$Q&path=y.jpg" --data-binary @"$W/p1"; want 503 "prefix without its own marker"
share GET /media/Photos/2024/06/IMG_1b.HEIC; want 200 "DAV reads the direct write"; same "$W/p1" "DAV reads direct"
ok "direct API in the pool: init (marker), mkdir, put, case clash, replace in place, rename, remove, rmdir (409 not empty), walk, wrong library 503"

# --- read-only and authorised pools (peer ACL, read-only share) ---
snapshot ro0
api PUT /api/share "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PS,\"acl\":[{\"client\":\"127.0.0.1\",\"dir\":\"$DOCS\",\"access\":\"rw\"},{\"client\":\"127.0.0.1\",\"dir\":\"$MEDIA\",\"access\":\"ro\"}]}"
want 200 "ACL ro on the pool"
share GET /media/album/IMG_0001.jpg; want 200 "ACL ro read"
share PUT /media/album/ro.jpg --data-binary @"$W/p1"; want 403 "ACL ro PUT"
share MKCOL /media/ro; want 403 "ACL ro MKCOL"
share DELETE /media/album/IMG_0001.jpg; want 403 "ACL ro DELETE"
share MOVE /media/album -H "Destination: http://127.0.0.1:$PS/media/ro"; want 403 "ACL ro MOVE"
share PROPPATCH /media/album/IMG_0001.jpg --data-binary "$PP"; want 403 "ACL ro PROPPATCH"
direct put "root=media&$Q&path=ro.jpg" --data-binary @"$W/p1"; want 403 "direct ACL ro"; has readonly "direct readonly"
direct remove "root=media&$Q&path=Photos/2024/06/IMG_1b.HEIC"; want 403 "direct ACL ro remove"
share PUT /docs/rw.txt --data-binary @"$W/p1"; want 201 "ACL rw on the plain directory"
share PROPFIND /media/ -H 'Depth: 0'; want 207 "ACL ro PROPFIND"; lacks '<D:lockentry>' "no write locks on a ro pool"
api PUT /api/share "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PS,\"writable\":false}"; want 200 "read-only share"
share PUT /media/album/ro.jpg --data-binary @"$W/p1"; want 405 "read-only share PUT"
direct put "root=media&$Q&path=ro.jpg" --data-binary @"$W/p1"; want 403 "read-only share direct"
share DELETE /docs/rw.txt; want 405 "read-only share DELETE"
snapshot ro1
diff "$W/snap.ro0" "$W/snap.ro1" | grep '^[<>]' > "$W/snap.diff" || :
[ "$(wc -l < "$W/snap.diff")" -eq 1 ] && grep -q '^> .* rw.txt ' "$W/snap.diff" ||
  fail "a refused write changed something: $(cat "$W/snap.diff")"
api PUT /api/share "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PS,\"acl\":[{\"client\":\"127.0.0.1\",\"dir\":\"$MEDIA\",\"access\":\"rw\"}]}"
want 200 "ACL rw on the pool id"
share PUT /media/album/acl.jpg --data-binary @"$W/p2"; want 201 "ACL rw PUT"
direct put "root=media&$Q&path=acl.jpg" --data-binary @"$W/p3"; want 204 "ACL rw direct"
share PUT /docs/no.txt --data-binary @"$W/p1"; want 403 "no rule for the plain directory"
ok "read-only pool (ACL ro by pool id: 403 for DAV and direct, no write locks; read-only share 405) changed nothing; ACL rw by pool id writes"

# --- a store away: fail closed ---
api PUT /api/share "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PS,\"writable\":true}"; want 200 "writable again"
# a folder spread over both members (twelve stems; placement spreads them by hash on equal room)
share MKCOL /media/both; want 201 MKCOL
n=0
for s in a b c d e f g h i j k l; do
  share PUT "/media/both/$s.jpg" --data-binary @"$W/p1"; want 201 "PUT both/$s"
done
BOTH=$(holders both)
snapshot off0
mv "$L/disks/b" "$L/disks/b.away"
OFF=
for s in a b c d e f g h i j k l; do
  share GET "/media/both/$s.jpg"
  case $CODE in 503) OFF=$s ;; 200) ;; *) fail "GET with a store away: $CODE" ;; esac
done
if [ -n "$OFF" ]; then
  share PUT "/media/both/$OFF.jpg" --data-binary @"$W/new"; want 503 "overwrite on the store away"
  [ "$(hdr Retry-After)" = 30 ] || fail "503 without Retry-After"
  share DELETE "/media/both/$OFF.jpg"; want 503 "DELETE on the store away"
  share MOVE "/media/both/$OFF.jpg" -H "Destination: http://127.0.0.1:$PS/media/both/moved.jpg"; want 503 "MOVE from the store away"
  share COPY "/media/both/$OFF.jpg" -H "Destination: http://127.0.0.1:$PS/media/both/copied.jpg"; want 503 "COPY from the store away"
  direct remove "root=media&$Q&path=both/$OFF.jpg"; want 503 "direct remove on the store away"
  direct rename "root=media&$Q&path=both/$OFF.jpg&to=both/renamed.jpg"; want 503 "direct rename on the store away"
  # the marker itself may live on the store away: then every direct request is "offline"
  direct stat "root=media&$Q"
  if [ "$CODE" = 503 ]; then
    direct put "root=media&$Q&path=both/$OFF.jpg" --data-binary @"$W/new"; want 503 "direct put, marker away"
  else
    want 200 "marker readable"
    direct put "root=media&$Q&path=both/$OFF.jpg" --data-binary @"$W/new"; want 409 "direct put over an unavailable name"
  fi
fi
if [ "$BOTH" = 2 ]; then
  share MOVE /media/both -H "Destination: http://127.0.0.1:$PS/media/both2"; want 503 "MOVE of a folder spread over the store away"
  [ "$(hdr Retry-After)" = 30 ] || fail "folder MOVE 503 without Retry-After"
fi
share PUT /media/both/new.jpg --data-binary @"$W/p2"; want 201 "a new file with a store away"
mv "$L/disks/b.away" "$L/disks/b"
snapshot off1
diff "$W/snap.off0" "$W/snap.off1" | grep '^[<>]' > "$W/snap.diff" || :
[ "$(wc -l < "$W/snap.diff")" -eq 1 ] && grep -q '^> .* both/new.jpg ' "$W/snap.diff" ||
  fail "refused writes with a store away changed something: $(cat "$W/snap.diff")"
share GET /media/both/new.jpg; want 200 "new file"; same "$W/p2" "new file"
if [ -n "$OFF" ]; then share PUT "/media/both/$OFF.jpg" --data-binary @"$W/new"; want 204 "overwrite once the store is back"; fi
share MOVE /media/both -H "Destination: http://127.0.0.1:$PS/media/both2"; want 201 "MOVE folder once the store is back"
[ "$(holders both)" = 0 ] || fail "both still on a member"
# DELETE of a folder with a member away: gone for every client at once, the member away takes its
# part (a pending journal step behind a hide filter) when its store returns (Go DeleteFolder)
mv "$L/disks/b" "$L/disks/b.away"
share DELETE /media/both2; want 204 "DELETE of a folder spread over the store away"
share PROPFIND /media/both2 -H 'Depth: 0'; want 404 "deleted folder hidden at once"
direct stat "root=media&$Q"
if [ "$CODE" = 200 ]; then direct stat "root=media&$Q&path=both2/a.jpg"; want 404 "deleted folder hidden for the direct API"; fi
api GET /api/pools/ops; want 200 ops; has '"state":"waiting"' "a step waits for the store away"
mv "$L/disks/b.away" "$L/disks/b"
i=0
while [ "$(holders both2)" != 0 ]; do
  share PROPFIND /media/ -H 'Depth: 1' # a request inside the pool replays what can run now
  i=$((i + 1)); [ $i -le 100 ] || fail "the pending folder delete never ran"; sleep 0.1
done
share PROPFIND /media/both2 -H 'Depth: 0'; want 404 "deleted folder after the store returned"
ok "store away (folder on $BOTH member(s), file on it: ${OFF:-none}): 503 + Retry-After, nothing changed; new files placed on the store there; folder DELETE pending on it until it returns; all works once it is back"

# --- restart: everything still there; no journal entry pending ---
stop_pid SRV_PID
start_native --state "$L/state" --service-dir "$L/service"
share GET /media/album/IMG_0008.jpg; want 200 "after restart"; same "$W/p7" "after restart"
direct file "root=media&$Q&path=Photos/2024/06/IMG_1b.HEIC"; want 200 "direct after restart"; same "$W/p1" "direct after restart"
direct file "root=media/.previews&$QP&path=$TH"; want 200 "preview after restart"; same "$W/new" "preview after restart"
api GET /api/pools/ops; want 200 ops; lacks '"state":"pending"' "no pending journal step"; lacks '"state":"waiting"' "no waiting entry"
api POST /api/check '{}'; want 202 check; J=$(field id); wait_job "$J"; has '"state":"succeeded"' "check job"
stop_pid SRV_PID
ok "restart: the share's writes are all there (DAV and direct), no pending journal step, check job succeeds"

# ==== 2. C -> Go -> C -> Go ======================================================================
if [ -z "$OKDISKD" ]; then
  echo "pool_share_write.sh: passed ($PASS checks; Go round trip skipped: set OKDISKD=/abs/okdiskd)"
  exit 0
fi
[ -x "$OKDISKD" ] || fail "OKDISKD is not executable: $OKDISKD"
G=$W/go
mkdir -p "$G/disks/a" "$G/disks/b"
GARGS="--state $G/state --service-dir $G/service"
PU=$(free_port); PS=$(free_port)
# shellcheck disable=SC2086
start_go $GARGS
api POST /api/stores "{\"path\":\"$G/disks/a\"}"; want 200 "go: store a"
api POST /api/stores "{\"path\":\"$G/disks/b\"}"; want 200 "go: store b"
api POST /api/dirs '{"name":"media","mode":"shared"}'; want 200 "go: shared"; MEDIA=$(field id)
api PUT /api/listener "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PU,\"allowed_hosts\":[\"127.0.0.1\"]}"; want 200 "go: listener"
api PUT /api/share "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PS,\"writable\":true,\"acl\":[{\"client\":\"127.0.0.1\",\"dir\":\"*\",\"access\":\"rw\"}]}"
want 200 "go: share"
stop_pid GO_PID
L=$G
MEMBERS=$(member_ids "$MEDIA") DOCS=

# shellcheck disable=SC2086
start_native $GARGS
direct init "root=media" --data-binary @"$W/marker"; want 204 "c: init"
direct mkdir "root=media&$Q&path=Photos/2025/01"; want 204 "c: mkdir"
for i in 1 2 3 4; do
  direct put "root=media&$Q&path=Photos/2025/01/IMG_$i.JPG" --data-binary @"$W/p$i"; want 204 "c: put $i"
done
share MKCOL /media/.previews; want 201 "c: MKCOL previews"
direct init "root=media/.previews" --data-binary @"$W/pmarker"; want 204 "c: init previews"
direct mkdir "root=media/.previews&$QP&path=${TH%/*}"; want 204 "c: mkdir thumbnails"
direct replace "root=media/.previews&$QP&path=$TH" --data-binary @"$W/p1"; want 204 "c: replace (new)"
direct replace "root=media/.previews&$QP&path=$TH" --data-binary @"$W/new"; want 204 "c: replace"
direct rename "root=media&$Q&path=Photos/2025/01/IMG_2.JPG&to=Photos/2025/01/IMG_2-edit.JPG"; want 204 "c: rename"
share MKCOL /media/Albums; want 201 "c: MKCOL"
share PUT /media/Albums/cover.jpg -H 'X-OC-Mtime: 1600000000' --data-binary @"$W/big"; want 201 "c: DAV PUT"
share COPY /media/Photos/2025/01/IMG_3.JPG -H "Destination: http://127.0.0.1:$PS/media/Albums/IMG_3.JPG"; want 201 "c: DAV COPY"
share PROPFIND /media/Photos/2025/01/ -H 'Depth: 1'; want 207 "c: PROPFIND"; cp "$W/body" "$W/c.pf"
direct walk "root=media&$Q"; want 200 "c: walk"; cp "$W/body" "$W/c.walk"
direct stat "root=media&$Q&path=Photos/2025/01/IMG_1.JPG"; cp "$W/body" "$W/c.stat"
stop_pid SRV_PID
ok "c: photo lifecycle in the pool over the direct API (init, mkdir, put, replace, rename) and WebDAV (MKCOL, PUT, COPY)"

# shellcheck disable=SC2086
start_go $GARGS
direct stat "root=media&$Q"; want 200 "go: native's marker"
direct file "root=media/.previews&$QP&path=$TH"; want 200 "go: replaced preview"; same "$W/new" "go: replaced"
direct file "root=media&$Q&path=Photos/2025/01/IMG_1.JPG"; want 200 "go: photo"; same "$W/p1" "go: photo"
direct file "root=media&$Q&path=Photos/2025/01/IMG_2-edit.JPG"; want 200 "go: renamed"; same "$W/p2" "go: renamed"
direct stat "root=media&$Q&path=Photos/2025/01/IMG_2.JPG"; want 404 "go: rename source gone"
direct stat "root=media&$Q&path=Photos/2025/01/IMG_1.JPG"; cmp -s "$W/body" "$W/c.stat" || fail "go stat differs: $(cat "$W/body") vs $(cat "$W/c.stat")"
direct walk "root=media&$Q"; cmp -s "$W/body" "$W/c.walk" || fail "go walk differs: $(cat "$W/body") vs $(cat "$W/c.walk")"
share PROPFIND /media/Photos/2025/01/ -H 'Depth: 1'; want 207 "go: PROPFIND"
cmp -s "$W/body" "$W/c.pf" || fail "go PROPFIND differs: $(diff "$W/c.pf" "$W/body" | head -c 600)"
share GET /media/Albums/cover.jpg; want 200 "go: DAV file"; same "$W/big" "go: cover"
[ "$(hdr Last-Modified)" = "Sun, 13 Sep 2020 12:26:40 GMT" ] || fail "go: mtime of native's PUT: $(hdr Last-Modified)"
user GET "/v1/dirs/$MEDIA/files/Albums/IMG_3.JPG"; want 200 "go: /v1 reads native's COPY"; same "$W/p3" "go: copy"
direct put "root=media&$Q&path=Photos/2025/01/IMG_5.JPG" --data-binary @"$W/p5"; want 204 "go: put"
direct replace "root=media/.previews&$QP&path=$TH" --data-binary @"$W/p6"; want 204 "go: replace"
stop_pid GO_PID
ok "go: okdiskd reads native's marker, photo paths, bytes, mtime, PROPFIND and walk as written (identical), writes itself"

# shellcheck disable=SC2086
start_native $GARGS
direct file "root=media&$Q&path=Photos/2025/01/IMG_5.JPG"; want 200 "c: Go's put"; same "$W/p5" "c: Go's put"
direct file "root=media/.previews&$QP&path=$TH"; want 200 "c: Go's replace"; same "$W/p6" "c: Go's replace"
[ "$(where ".previews/$TH" | wc -l)" -eq 1 ] || fail "c: Go's replace left two copies"
direct replace "root=media/.previews&$QP&path=$TH" --data-binary @"$W/p7"; want 204 "c: replace Go's preview"
direct remove "root=media&$Q&path=Photos/2025/01/IMG_4.JPG"; want 204 "c: remove"
share MOVE /media/Albums -H "Destination: http://127.0.0.1:$PS/media/Photos/Albums"; want 201 "c: MOVE folder"
share DELETE /media/Photos/2025/01/IMG_5.JPG; want 204 "c: DELETE"
direct walk "root=media&$Q"; want 200 "c: walk 2"; cp "$W/body" "$W/c.walk2"
direct file "root=media/.previews&$QP&path=$TH"; want 200 "c: preview"; cp "$W/body" "$W/c.preview"
stop_pid SRV_PID
# shellcheck disable=SC2086
start_go $GARGS
direct walk "root=media&$Q"; cmp -s "$W/body" "$W/c.walk2" || fail "go walk 2 differs: $(cat "$W/body") vs $(cat "$W/c.walk2")"
direct stat "root=media&$Q&path=Photos/2025/01/IMG_4.JPG"; want 404 "go: removed"
direct file "root=media/.previews&$QP&path=$TH"; want 200 "go: preview"; same "$W/p7" "go: native's replace of Go's preview"
share GET /media/Photos/Albums/cover.jpg; want 200 "go: moved folder"; same "$W/big" "go: moved cover"
share PROPFIND /media/Albums -H 'Depth: 0'; want 404 "go: old folder gone"
api GET /api/pools/ops; want 200 "go: ops"; lacks '"state":"pending"' "go: nothing pending"; lacks '"state":"waiting"' "go: nothing waiting"
api POST /api/check '{}'; want 202 "go: check"; J=$(field id); wait_job "$J"; has '"state":"succeeded"' "go: check"
stop_pid GO_PID
! grep -q "ERROR" "$W/go.err" || fail "okdiskd logged errors: $(grep ERROR "$W/go.err" | head -3)"
ok "c -> go: native's remove, folder MOVE and DELETE read by okdiskd (same walk), nothing pending, check succeeds"

# ==== 3. the same WebDAV and direct requests on okdiskd and on okdisk-native: same answers ======
# seq OUT: one line per request (name, status, Allow of a 405, Retry-After) into OUT.
seq_run() {
  out=$1; : > "$out"
  # (Allow only where Go sets one: a 405 of okdiskd's writeStatus has none, the native host's
  # always names the share's methods, a documented difference)
  s() { n=$1; shift; share "$@"; allow=; case $n in copy-coll*) allow=$(hdr Allow | tr -d ' ') ;; esac; echo "$n $CODE $allow $(hdr Retry-After)" >> "$out"; }
  d() { n=$1; shift; direct "$@"; echo "$n $CODE $(tr -d '\n' < "$W/body")" >> "$out"; }
  D="http://127.0.0.1:$PS/media"
  s mkcol MKCOL /media/a; s mkcol2 MKCOL /media/a; s mkcol-deep MKCOL /media/x/y; s mkcol-file-parent MKCOL /media/a/f.txt/z
  s put PUT /media/a/f.txt --data-binary @"$W/p1"; s put-over PUT /media/a/f.txt --data-binary @"$W/p2"
  s put-noparent PUT /media/b/f.txt --data-binary @"$W/p1"; s put-coll PUT /media/a --data-binary @"$W/p1"
  s put-under-file PUT /media/a/f.txt/g.txt --data-binary @"$W/p1"
  s put-group PUT /media/a/g.txt -H 'X-OkDisk-Group: a' --data-binary @"$W/p1"
  s put-badgroup PUT /media/a/h.txt -H 'X-OkDisk-Group: /a' --data-binary @"$W/p1"
  s put-mtime PUT /media/a/m.txt -H 'X-OC-Mtime: 1700000000' --data-binary @"$W/p3"
  s put-badmtime PUT /media/a/m2.txt -H 'X-OC-Mtime: x' --data-binary @"$W/p3"
  s pp PROPPATCH /media/a/f.txt --data-binary "$PP"; s pp-dir PROPPATCH /media/a --data-binary "$PP"
  s copy COPY /media/a/f.txt -H "Destination: $D/a/c.txt"; s copy-f COPY /media/a/g.txt -H "Destination: $D/a/c.txt" -H 'Overwrite: F'
  s copy-over COPY /media/a/g.txt -H "Destination: $D/a/c.txt"; s copy-coll COPY /media/a -H "Destination: $D/a2"
  s copy-onto-coll MKCOL /media/k; s copy-onto-coll COPY /media/a/f.txt -H "Destination: $D/k"
  s copy-onto-coll-f COPY /media/a/f.txt -H "Destination: $D/k" -H 'Overwrite: F'
  s copy-missing COPY /media/a/none.txt -H "Destination: $D/a/n.txt"; s copy-noparent COPY /media/a/f.txt -H "Destination: $D/q/n.txt"
  s move MOVE /media/a/c.txt -H "Destination: $D/a/c2.txt"; s move-f MOVE /media/a/c2.txt -H "Destination: $D/a/f.txt" -H 'Overwrite: F'
  s move-over MOVE /media/a/c2.txt -H "Destination: $D/a/f.txt"; s move-onto-coll MOVE /media/a/g.txt -H "Destination: $D/k"
  s move-noparent MOVE /media/a/f.txt -H "Destination: $D/q/f.txt"; s move-self MOVE /media/a -H "Destination: $D/a/in"
  s move-dir-d0 MOVE /media/a -H "Destination: $D/a3" -H 'Depth: 0'; s move-dir MOVE /media/a -H "Destination: $D/a3"
  s mkcol-z MKCOL /media/z; s move-dir-f MOVE /media/a3 -H "Destination: $D/z" -H 'Overwrite: F'
  s move-dir-over MOVE /media/a3 -H "Destination: $D/z"
  s lock LOCK /media/z/l.txt --data-binary "$LK"; cp "$W/body" "$W/lock.xml"; s lock-coll-file PUT /media/z/l.txt --data-binary @"$W/p1"
  s cross MOVE /media/z -H "Destination: http://127.0.0.1:$PS/plain/z"
  s unlock UNLOCK /media/z/l.txt -H "Lock-Token: $(sed -n 's|.*<D:locktoken><D:href>\([^<]*\)</D:href>.*|<\1>|p' "$W/lock.xml")"
  s del-d0 DELETE /media/z -H 'Depth: 0'; s del-file DELETE /media/z/f.txt; s del-missing DELETE /media/nope
  s del-dir DELETE /media/z; s get GET /media/z/f.txt
  d init init "root=media" --data-binary @"$W/marker"; d mkdir mkdir "root=media&$Q&path=P/1"
  d put put "root=media&$Q&path=P/1/a.jpg" --data-binary @"$W/p1"; d put2 put "root=media&$Q&path=P/1/a.jpg" --data-binary @"$W/p1"
  d put-case put "root=media&$Q&path=P/1/A.JPG" --data-binary @"$W/p1"; d put-noparent put "root=media&$Q&path=P/9/a.jpg" --data-binary @"$W/p1"
  d rename rename "root=media&$Q&path=P/1/a.jpg&to=P/1/b.jpg"; d rename-dir rename "root=media&$Q&path=P/1&to=P/2"
  d rename-case rename "root=media&$Q&path=P/1/b.jpg&to=P/1/B.jpg"; d remove remove "root=media&$Q&path=P/1/B.jpg"
  d remove-missing remove "root=media&$Q&path=P/1/B.jpg"; d rmdir rmdir "root=media&$Q&path=P/1"; d rmdir-missing rmdir "root=media&$Q&path=P/1"
  d marker-write put "root=media&$Q&path=x/.okphotos/root.json" --data-binary @"$W/marker"
  share PROPFIND /media/ -H 'Depth: infinity'; sed 's/<D:response>/\n/g' "$W/body" | sed -n 's|.*<D:href>\([^<]*\)</D:href>.*|\1|p' | sort >> "$out"
}
mklayout() {
  mkdir -p "$1/disks/a" "$1/disks/b"
  PU=$(free_port); PS=$(free_port)
  start_go --state "$1/state" --service-dir "$1/service"
  api POST /api/stores "{\"path\":\"$1/disks/a\"}"; want 200 "seq: store a"
  api POST /api/stores "{\"path\":\"$1/disks/b\"}"; want 200 "seq: store b"
  api POST /api/dirs '{"name":"plain","replicas":2}'; want 200 "seq: plain"
  api POST /api/dirs '{"name":"media","mode":"shared"}'; want 200 "seq: shared"
  api PUT /api/share "{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":$PS,\"writable\":true}"; want 200 "seq: share"
}
mklayout "$W/sg"; seq_run "$W/seq.go"; stop_pid GO_PID
mklayout "$W/sc"; stop_pid GO_PID
start_native --state "$W/sc/state" --service-dir "$W/sc/service"; seq_run "$W/seq.c"; stop_pid SRV_PID
diff "$W/seq.go" "$W/seq.c" > "$W/seq.diff" || fail "okdiskd and okdisk-native answer differently: $(cat "$W/seq.diff")"
ok "the same $(wc -l < "$W/seq.go") WebDAV and direct-API writes into a shared directory: same statuses, Allow, Retry-After, direct codes and resulting tree on okdiskd and okdisk-native"

echo "pool_share_write.sh: passed ($PASS checks, Go round trip included)"

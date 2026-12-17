#!/bin/sh
# native/tests/pool_transfer.sh - verified move and copy between a shared directory and a plain
# one, and between two shared directories (pool_transfer.c), through the admin UI's own route
# POST /admin/files/v1/dirs/<id>/transfer with the browser's headers, on okdisk-native --existing
# over okdiskd's state/service layout with three fresh synthetic stores.
#   BIN=/abs/okdisk-native CLI=/abs/okdiskctl sh native/tests/pool_transfer.sh               (native-check)
#   BIN=... CLI=... OKDISKD=/abs/okdiskd sh native/tests/pool_transfer.sh                    (+ Go, compared)
# Part 1 runs one script of requests on a fresh layout and records every answer in a canonical
# form (ids by name, "(member N)" kept apart from placement); with OKDISKD the same script runs on
# okdiskd and the two records must be equal. It covers pool -> plain, plain -> pool and pool ->
# pool, files and folders (nested, empty folders, merges, identical files already there), the
# refusals (other content, file onto folder, folder onto file, missing parent, a member id, a
# shared directory in the bin, bad bodies), overwrite, partial folder moves with the failed list,
# offline stores at the source and the destination (nothing changes, 503 with Retry-After), a
# destination pool with one disk away (placed on another), and checks after every step that the
# bytes are where the answer says (okdiskctl reads, SHA-256), that no member directory shows in
# any answer or directory list, and that `check shared directories` finds nothing.
# Part 2 kills the daemon (SIGKILL) inside a move at promote_after_copy / promote_after_verify /
# promote_after_delete (OKDISK_POOL_TEST_PAUSE, also on okdiskd) and inside a folder move, then
# restarts it: no file is lost or hidden, every file is at the source or the destination with its
# bytes, and the retry finishes. Part 3 (native only): injected copy / read-back / delete
# failures (OKDISK_POOL_TEST_FAULT) leave the source untouched; a transfer held after its copy
# (OKDISK_POOL_TEST_HOLD) blocks an opposite move of the same file, an upload and a delete of the
# source until it is done, and a cross-site request changes nothing.
# Loopback only (numeric 127.0.0.1, ports picked by the daemons); everything lives in a fresh
# mktemp directory under build/native/work, removed on success and kept on failure.
# Uses sh, curl, python3 -I, sed, grep, cmp, sha256sum.
set -eu
umask 077

: "${BIN:?BIN=/abs/path/to/okdisk-native}" "${CLI:?CLI=/abs/path/to/okdiskctl}"
OKDISKD=${OKDISKD:-}
case $BIN$CLI in /*/*) ;; *) echo "pool_transfer.sh: BIN and CLI must be absolute" >&2; exit 2 ;; esac
case $OKDISKD in "" | /*) ;; *) echo "pool_transfer.sh: OKDISKD must be absolute" >&2; exit 2 ;; esac
COMPAT=$PWD/native/compat/state/service
[ -f "$COMPAT/.okdisk-service" ] || { echo "pool_transfer.sh: run from the repository root" >&2; exit 2; }
mkdir -p build/native/work
W=$(mktemp -d "$PWD/build/native/work/pool_transfer.XXXXXX")
W=$(cd "$W" && pwd -P)
PASS=0 PID= URL= BG= KIND= D=

cleanup() {
  rc=$?
  for p in $PID $BG; do kill -KILL "$p" 2>/dev/null || :; wait "$p" 2>/dev/null || :; done
  if [ "$rc" = 0 ]; then rm -rf "$W"; else echo "pool_transfer.sh: FAILED (work dir kept: $W)" >&2; fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP

fail() {
  echo "FAIL [$KIND]: $*" >&2
  [ -z "$D" ] || [ ! -s "$D/srv.err" ] || sed "s/^/  srv.err: /" "$D/srv.err" | tail -8 >&2
  exit 1
}
ok() { PASS=$((PASS + 1)); echo "ok $PASS - [$KIND] $*"; }
gone() { case $(ps -o stat= -p "$1" 2>/dev/null) in "" | Z*) return 0 ;; *) return 1 ;; esac; }

# ---------------- helpers ----------------

cat > "$W/tool.py" <<'EOF'
import json, re, sys, hashlib, os
cmd = sys.argv[1]
if cmd == "canon":            # canon BODYFILE IDMAP: ids by name, sorted keys, "(member N)" kept
    body, idmap = sys.argv[2], sys.argv[3]
    names = dict(l.split() for l in open(idmap) if l.strip())
    text = open(body, "rb").read().decode("utf-8", "replace")
    for k, v in names.items():
        text = text.replace(k, "<" + v + ">")
    try:
        print(json.dumps(json.loads(text), sort_keys=True))
    except ValueError:
        print("NOT-JSON " + text[:300])
elif cmd == "get":            # get BODYFILE a.b.0.c
    v = json.load(open(sys.argv[2]))
    for k in sys.argv[3].split("."):
        if k == "":
            continue
        v = v[int(k)] if isinstance(v, list) else v.get(k) if isinstance(v, dict) else None
        if v is None:
            break
    print(json.dumps(v) if isinstance(v, (dict, list, bool)) or v is None else v)
elif cmd == "members":        # members STATUSJSON: "<member dir id> <pool id> <seq> <store path>"
    st = json.load(open(sys.argv[2]))
    paths = {s["id"]: s.get("path", "") for s in st.get("stores", [])}
    for d in st.get("dirs", []):
        m = re.match(r"^\.okdisk-pool/([0-9a-f]{32})/([0-9]+)/", d.get("name", ""))
        if m:
            print(d["id"], m.group(1), m.group(2), paths.get((d.get("stores") or [""])[0], ""))
elif cmd == "plainstore":     # plainstore STATUSJSON DIRID: the store path of a plain directory
    st = json.load(open(sys.argv[2]))
    paths = {s["id"]: s.get("path", "") for s in st.get("stores", [])}
    for d in st.get("dirs", []):
        if d["id"] == sys.argv[3]:
            print(paths.get(d["stores"][0], ""))
elif cmd == "files":          # files LISTJSON: "<path> <sha256> <size>" of a core `list`
    for f in json.load(open(sys.argv[2])).get("files", []):
        print(f["path"], f["sha256"], f["size"])
EOF
py() { python3 -I "$W/tool.py" "$@"; }

# raw METHOD URL [CURL_OPTS...]: body in $D/body, headers in $D/head, status in $CODE.
raw() {
  m=$1 u=$2
  shift 2
  CODE=$(curl -q --noproxy '127.0.0.1' --globoff --path-as-is -sS --max-time 120 -X "$m" -o "$D/body" \
    -D "$D/head" -w '%{http_code}' "$@" "$u" 2>/dev/null) || CODE=000
}
# The admin UI's requests (app.js api(): X-OKDisk-Admin: 1, JSON body; a browser adds Origin and
# Sec-Fetch-Site: same-origin to a POST).
ui() {
  m=$1 p=$2
  shift 2
  if [ $# -ge 1 ]; then
    raw "$m" "$URL$p" -H 'X-OKDisk-Admin: 1' -H "Origin: $URL" -H 'Sec-Fetch-Site: same-origin' \
      -H 'Content-Type: application/json' --data-binary "$1"
  else
    raw "$m" "$URL$p" -H 'X-OKDisk-Admin: 1' -H 'Sec-Fetch-Site: same-origin'
  fi
}
upload() { raw PUT "$URL/admin/files/v1/dirs/$1/files/$2" -H 'X-OKDisk-Admin: 1' --data-binary "@$3"; }
want() { [ "$CODE" = "$1" ] || fail "$2: status $CODE, want $1: $(head -c 600 "$D/body")"; }
has() { grep -q -- "$1" "$D/body" || fail "$2: no $1 in $(head -c 800 "$D/body")"; }
. "$(dirname "$0")/portable.inc"
hdr() { nat_hdr "$D/head" "$1"; }
val() { py get "$D/body" "$1"; }
sha() { nat_sha256 < "$1" | cut -d' ' -f1; }

# xfer SRC JSON-REST: POST the UI's transfer body; the canonical answer goes to the record.
STEP=0
xfer() {
  ui POST "/admin/files/v1/dirs/$1/transfer" "$2"
  record "transfer $(name_of "$1") $2"
}
record() {
  STEP=$((STEP + 1))
  { printf '%s %s ' "$STEP" "$CODE"; py canon "$D/body" "$D/ids" | sed 's/(member [0-9]*)/(member #)/g'; } >> "$D/record"
  printf '%s\n' "$1" | sed "s/[0-9a-f]\{32\}/<id>/g" >> "$D/record.steps"
  cat "$D/body" >> "$D/all.bodies"; echo >> "$D/all.bodies"
  if [ "$CODE" = 503 ]; then [ "$(hdr Retry-After)" = 30 ] || fail "503 without Retry-After: 30"; fi
}
name_of() { sed -n "s/^$1 //p" "$D/ids"; }

# Where the bytes are, read through okdiskctl (not through the daemon): "<path> <sha256> <size>"
# of a plain directory, or of a pool (the members' lists merged; a path on two members shows twice).
core_files() {
  if [ "$1" = P ]; then
    "$CLI" --state "$D/state" list "$(id_of P)" > "$D/l.json" 2>/dev/null || :
    py files "$D/l.json" | sort
  else
    "$CLI" --state "$D/state" status > "$D/st.json"
    py members "$D/st.json" | while read -r mid pid _ _; do
      [ "$pid" = "$(id_of "$1")" ] || continue
      "$CLI" --state "$D/state" list "$mid" > "$D/l.json" 2>/dev/null || :
      py files "$D/l.json"
    done | sort
  fi
}
id_of() { awk -v n="$1" '$2 == n { print $1 }' "$D/ids"; }
# at SIDE PATH FILE: the side holds PATH exactly once, with FILE's bytes.
at() {
  n=$(core_files "$1" | awk -v p="$2" '$1 == p' | wc -l | tr -d ' ')
  [ "$n" = 1 ] || fail "$1:$2 is held $n times, want once"
  core_files "$1" | awk -v p="$2" -v s="$(sha "$3")" '$1 == p && $2 == s { f = 1 } END { exit !f }' ||
    fail "$1:$2 does not hold the bytes of $3"
}
absent() { if core_files "$1" | awk -v p="$2" '$1 == p { f = 1 } END { exit !f }'; then fail "$1:$2 still exists"; fi; }
# The store directory holding PATH of pool SIDE (to take it offline).
store_of() {
  "$CLI" --state "$D/state" status > "$D/st.json"
  py members "$D/st.json" | while read -r mid pid _ spath; do
    [ "$pid" = "$(id_of "$1")" ] || continue
    "$CLI" --state "$D/state" list "$mid" > "$D/l.json" 2>/dev/null || :
    if py files "$D/l.json" | awk -v p="$2" '$1 == p { f = 1 } END { exit !f }'; then echo "$spath"; fi
  done
}
offline() { mv "$1" "$1.away"; }
online() { mv "$1.away" "$1"; }

# No member directory in any answer, no member in the directory list the UI's selects use.
no_members() {
  "$CLI" --state "$D/state" status > "$D/st.json"
  py members "$D/st.json" | while read -r mid _ _ _; do
    if grep -q "$mid" "$D/all.bodies"; then fail "member directory $mid appears in an answer"; fi
  done
  ui GET /admin/files/v1/dirs
  want 200 "directory list"
  if grep -q 'okdisk-pool' "$D/body"; then fail "a member directory is listed: $(head -c 400 "$D/body")"; fi
  ui GET /api/pools/check
  want 200 "check shared directories"
  [ "$(val findings)" = "[]" ] || fail "check shared directories found: $(head -c 600 "$D/body")"
}

# ---------------- daemons ----------------

layout() {
  mkdir -p "$1/disks/a" "$1/disks/b" "$1/disks/c"
  for s in a b c; do "$CLI" --state "$1/state" register "$1/disks/$s" > /dev/null; done
  mkdir -m 700 "$1/service" "$1/service/candidates" "$1/service/tmp"
  cp "$COMPAT/.okdisk-service" "$COMPAT/jobs.json" "$1/service/"
  : > "$1/service/service.lock"
}
# start [ENV=VALUE...]: the daemon of this run ($KIND) on $D with the given environment.
start() {
  : > "$D/srv.out"
  if [ "$KIND" = native ]; then
    env "$@" "$BIN" --existing --cli "$CLI" --state "$D/state" --service-dir "$D/service" --admin-port 0 \
      > "$D/srv.out" 2>> "$D/srv.err" &
  else
    env "$@" "$OKDISKD" --cli "$CLI" --state "$D/state" --service-dir "$D/service" --admin-port 0 \
      > "$D/srv.out" 2>> "$D/srv.err" &
  fi
  PID=$!
  i=0
  while ! grep -q 'admin site http://127\.0\.0\.1:' "$D/srv.out"; do
    i=$((i + 1)); [ $i -le 300 ] || fail "the daemon printed no URL"
    kill -0 "$PID" 2>/dev/null || fail "the daemon exited early"; sleep 0.05
  done
  URL=$(sed -n 's|^.*admin site \(http://127\.0\.0\.1:[1-9][0-9]*\)/$|\1|p' "$D/srv.out" | head -n 1)
  [ -n "$URL" ] || fail "bad URL line: $(head -n 1 "$D/srv.out")"
}
kill9() { kill -KILL "$PID" 2>/dev/null || :; wait "$PID" 2>/dev/null || :; PID=; }
stop() {
  kill -TERM "$PID"
  i=0
  while kill -0 "$PID" 2>/dev/null && ! gone "$PID"; do
    i=$((i + 1)); [ $i -le 300 ] || fail "the daemon did not stop"; sleep 0.05
  done
  wait "$PID" 2>/dev/null || :
  PID=
}
# bg_xfer SRC JSON: the transfer in the background (its answer in $D/bg.body).
bg_xfer() {
  curl -q --noproxy '127.0.0.1' -sS --max-time 120 -o "$D/bg.body" -w '%{http_code}' -X POST \
    -H 'X-OKDisk-Admin: 1' -H 'Content-Type: application/json' --data-binary "$2" \
    "$URL/admin/files/v1/dirs/$1/transfer" > "$D/bg.code" 2>/dev/null &
  BG=$!
}
wait_file() {
  i=0
  while [ ! -e "$1" ]; do
    i=$((i + 1)); [ $i -le 600 ] || fail "$2 never reached"; sleep 0.05
  done
}

mkdirs() {
  : > "$D/ids"
  ui POST /api/dirs '{"name":"plain","replicas":1}'
  want 200 "create plain"; echo "$(val id) P" >> "$D/ids"
  ui POST /api/dirs '{"name":"picks","mode":"shared"}'
  want 200 "create pool Q"; echo "$(val id) Q" >> "$D/ids"
  ui POST /api/dirs '{"name":"album","mode":"shared"}'
  want 200 "create pool R"; echo "$(val id) R" >> "$D/ids"
  ui POST /api/dirs '{"name":"later","mode":"shared"}'
  want 200 "create pool T"; echo "$(val id) T" >> "$D/ids"
  P=$(id_of P) Q=$(id_of Q) R=$(id_of R) T=$(id_of T)
}

# fixed content, the same for both daemons
i=0
for f in f1 f2 f3 f4 f5 f6 big; do
  i=$((i + 1))
  n=$((1000 * i + 17)); [ $f = big ] && n=3000000
  python3 -I -c 'import sys,hashlib
n, seed = int(sys.argv[1]), sys.argv[2].encode()
out, blk = bytearray(), b""
while len(out) < n:
    blk = hashlib.sha256(blk + seed).digest(); out += blk
sys.stdout.buffer.write(bytes(out[:n]))' "$n" "$f" > "$W/$f"
done
printf 'other content\n' > "$W/other"

# ---------------- part 1: the same script on each daemon ----------------

part1() {
  D=$W/$KIND
  mkdir -p "$D"
  layout "$D"
  : > "$D/record"; : > "$D/record.steps"; : > "$D/all.bodies"; STEP=0
  start
  mkdirs
  ui GET /admin/files/v1/dirs
  want 200 "UI directory list"
  for id in "$P" "$Q" "$R"; do has "\"id\":\"$id\"" "the UI's destination list"; done

  # content: Q holds a.jpg, trip/{b.jpg,c.jpg,raw/d.raw,empty/}, P holds keep/{e,f}
  upload "$Q" a.jpg "$W/f1"; want 201 "upload"
  ui POST "/admin/files/v1/dirs/$Q/folders" '{"path":"trip"}'; want 201 "folder"
  upload "$Q" trip/b.jpg "$W/f2"; want 201 "upload"
  upload "$Q" trip/c.jpg "$W/f3"; want 201 "upload"
  ui POST "/admin/files/v1/dirs/$Q/folders" '{"path":"trip/raw"}'; want 201 "folder"
  upload "$Q" trip/raw/d.raw "$W/big"; want 201 "upload"
  ui POST "/admin/files/v1/dirs/$Q/folders" '{"path":"trip/empty"}'; want 201 "folder"
  upload "$P" keep/e.txt "$W/f4"; want 201 "upload"
  upload "$P" keep/f.txt "$W/f5"; want 201 "upload"

  # pool -> plain, a file (the UI's "Move to another directory")
  xfer "$Q" "{\"path\":\"a.jpg\",\"to_dir\":\"$P\",\"new_path\":\"a.jpg\",\"copy\":false}"
  want 200 "pool -> plain move"
  [ "$(val operation)" = move ] && [ "$(val complete)" = true ] && [ "$(val source_deleted)" = 1 ] || fail "move view"
  at P a.jpg "$W/f1"; absent Q a.jpg
  ok "pool -> plain: a file is copied, read back and only then deleted at the source"

  # plain -> pool, a copy under a new name
  xfer "$P" "{\"path\":\"keep/e.txt\",\"to_dir\":\"$Q\",\"new_path\":\"e-copy.txt\",\"copy\":true}"
  want 200 "plain -> pool copy"
  [ "$(val operation)" = copy ] && [ "$(val source_deleted)" = 0 ] || fail "copy view"
  at Q e-copy.txt "$W/f4"; at P keep/e.txt "$W/f4"
  ok "plain -> pool: a copy keeps the source; placed on one member"

  # pool -> pool, a nested folder with an empty folder and a 3 MB file
  xfer "$Q" "{\"path\":\"trip\",\"to_dir\":\"$R\",\"new_path\":\"2026/trip\",\"copy\":false}"
  want 404 "missing parent"
  ui POST "/admin/files/v1/dirs/$R/folders" '{"path":"2026"}'; want 201 "folder"
  xfer "$Q" "{\"path\":\"trip\",\"to_dir\":\"$R\",\"new_path\":\"2026/trip\",\"copy\":false}"
  want 200 "pool -> pool folder move"
  [ "$(val files)" = 3 ] && [ "$(val copied)" = 3 ] && [ "$(val folders_created)" = 3 ] && [ "$(val source_removed)" = true ] ||
    fail "folder move view"
  at R 2026/trip/b.jpg "$W/f2"; at R 2026/trip/c.jpg "$W/f3"; at R 2026/trip/raw/d.raw "$W/big"
  absent Q trip/b.jpg; absent Q trip/raw/d.raw
  ui GET "/admin/files/v1/dirs/$R/browse?path=2026%2Ftrip"; want 200 "browse"; has '"name":"empty"' "the empty folder"
  ui GET "/admin/files/v1/dirs/$Q/browse"; want 200 "browse"
  if grep -q '"name":"trip"' "$D/body"; then fail "the moved folder is still at the source"; fi
  ok "pool -> pool: a nested folder (empty folder, 3 MB file) moves; the emptied source folder is removed"

  # plain -> pool into an existing folder: one identical file already there (merge)
  ui POST "/admin/files/v1/dirs/$Q/folders" '{"path":"keep"}'; want 201 "folder"
  upload "$Q" keep/f.txt "$W/f5"; want 201 "upload"
  xfer "$P" "{\"path\":\"keep\",\"to_dir\":\"$Q\",\"new_path\":\"keep\",\"copy\":false}"
  want 200 "merge"
  [ "$(val dest_existed)" = true ] && [ "$(val already_present)" = 1 ] && [ "$(val copied)" = 1 ] && [ "$(val source_deleted)" = 2 ] ||
    fail "merge view"
  at Q keep/e.txt "$W/f4"; at Q keep/f.txt "$W/f5"; absent P keep/e.txt; absent P keep/f.txt
  ok "plain -> pool: a folder merges into one that is there; identical bytes count as transferred"

  # refusals that change nothing
  upload "$P" x.jpg "$W/other"; want 201 "upload"
  upload "$Q" x.jpg "$W/f6"; want 201 "upload"
  xfer "$Q" "{\"path\":\"x.jpg\",\"to_dir\":\"$P\",\"new_path\":\"x.jpg\",\"copy\":false}"
  want 409 "other content"; has '"error":"exists"' "exists"
  [ "$(val transfer.failed.0.error)" = exists ] && [ "$(val transfer.complete)" = false ] || fail "failed list"
  at Q x.jpg "$W/f6"; at P x.jpg "$W/other"
  xfer "$Q" "{\"path\":\"x.jpg\",\"to_dir\":\"$P\",\"overwrite\":true}"
  want 200 "overwrite"
  at P x.jpg "$W/f6"; absent Q x.jpg
  ok "other content at the destination: 409 exists, nothing changed; with overwrite it is replaced"

  upload "$Q" y.jpg "$W/f1"; want 201 "upload"
  ui POST "/admin/files/v1/dirs/$P/folders" '{"path":"y.jpg"}'; want 201 "folder"
  xfer "$Q" "{\"path\":\"y.jpg\",\"to_dir\":\"$P\"}"
  want 409 "file onto folder"; has '"error":"is_directory"' "is_directory"
  xfer "$Q" "{\"path\":\"keep\",\"to_dir\":\"$P\",\"new_path\":\"a.jpg\"}"
  want 409 "folder onto file"; has '"error":"not_directory"' "not_directory"
  xfer "$Q" "{\"path\":\"y.jpg\",\"to_dir\":\"$P\",\"new_path\":\"a.jpg/y.jpg\"}"
  want 409 "parent is a file"; has '"error":"conflict"' "conflict"
  xfer "$Q" "{\"path\":\"nothing.jpg\",\"to_dir\":\"$P\"}"
  want 404 "missing source"
  xfer "$Q" "{\"path\":\"y.jpg\",\"to_dir\":\"$Q\"}"
  want 400 "same directory"
  xfer "$Q" "{\"path\":\"y.jpg\",\"to_dir\":\"$P\",\"zzz\":1}"
  want 400 "unknown field"
  xfer "$Q" "{\"path\":\"y.jpg\",\"to_dir\":\"$P\",\"copy\":\"yes\"}"
  want 400 "copy not a bool"
  xfer "$Q" "{\"path\":\"../y.jpg\",\"to_dir\":\"$P\"}"
  want 400 "bad path"
  "$CLI" --state "$D/state" status > "$D/st.json"
  M=$(py members "$D/st.json" | awk -v p="$Q" '$2 == p { print $1; exit }')
  xfer "$Q" "{\"path\":\"y.jpg\",\"to_dir\":\"$M\"}"
  want 404 "a member as destination"
  xfer "$M" "{\"path\":\"y.jpg\",\"to_dir\":\"$P\"}"
  want 404 "a member as source"
  ui POST "/api/pools/$T/delete" '{}'
  want 200 "delete pool T"
  xfer "$Q" "{\"path\":\"y.jpg\",\"to_dir\":\"$T\"}"
  want 404 "a shared directory in the bin"
  at Q y.jpg "$W/f1"
  ok "refusals: file onto folder, folder onto file, parent a file, missing source, bad bodies, member ids, binned pool"

  # a partial folder move: one file with other content is skipped, the rest moves
  ui POST "/admin/files/v1/dirs/$Q/folders" '{"path":"part"}'; want 201 "folder"
  upload "$Q" part/1.jpg "$W/f1"; want 201 "upload"
  upload "$Q" part/2.jpg "$W/f2"; want 201 "upload"
  upload "$Q" part/3.jpg "$W/f3"; want 201 "upload"
  upload "$P" part/2.jpg "$W/other"; want 201 "upload"
  xfer "$Q" "{\"path\":\"part\",\"to_dir\":\"$P\"}"
  want 409 "partial folder move"
  [ "$(val transfer.complete)" = false ] && [ "$(val transfer.failed_count)" = 1 ] && [ "$(val transfer.failed.0.path)" = part/2.jpg ] &&
    [ "$(val transfer.copied)" = 2 ] && [ "$(val transfer.source_removed)" = false ] || fail "partial view"
  at P part/1.jpg "$W/f1"; at P part/3.jpg "$W/f3"; at P part/2.jpg "$W/other"; at Q part/2.jpg "$W/f2"
  absent Q part/1.jpg
  ok "a partial folder move: the conflicting file stays at the source, the report lists it"

  # offline stores
  S1=$(store_of Q y.jpg)
  [ -n "$S1" ] || fail "no store holds Q:y.jpg"
  offline "$S1"
  xfer "$Q" "{\"path\":\"y.jpg\",\"to_dir\":\"$R\"}"
  want 503 "source store away"; has '"error":"replica_unavailable"' "replica_unavailable"
  online "$S1"
  at Q y.jpg "$W/f1"; absent R y.jpg
  "$CLI" --state "$D/state" status > "$D/st.json"
  SP=$(py plainstore "$D/st.json" "$P")
  offline "$SP"
  # not recorded: which check refuses first depends on where placement put y.jpg
  ui POST "/admin/files/v1/dirs/$Q/transfer" "{\"path\":\"y.jpg\",\"to_dir\":\"$P\",\"new_path\":\"y2.jpg\"}"
  want 503 "plain destination away"; [ "$(hdr Retry-After)" = 30 ] || fail "no Retry-After"
  online "$SP"
  at Q y.jpg "$W/f1"; absent P y2.jpg
  # a folder copy with one disk holding part of it away
  S2=$(store_of Q part/2.jpg)
  offline "$S2"
  xfer "$Q" "{\"path\":\"part\",\"to_dir\":\"$R\",\"copy\":true}"
  want 503 "part of the folder away"
  online "$S2"
  absent R part/2.jpg
  ok "offline: a source or destination store away is 503 with Retry-After and changes nothing"

  # a destination pool with one disk away: the file goes to a disk that is there
  for S3 in "$D/disks/a" "$D/disks/b" "$D/disks/c"; do [ "$S3" = "$S1" ] || break; done
  offline "$S3"
  xfer "$Q" "{\"path\":\"y.jpg\",\"to_dir\":\"$R\",\"new_path\":\"y.jpg\",\"copy\":true}"
  want 200 "destination pool with a disk away"
  online "$S3"
  at R y.jpg "$W/f1"
  [ "$(store_of R y.jpg)" != "$S3" ] || fail "placed on the disk that was away"
  ok "a destination pool with a disk away places on a disk that is there"

  no_members
  ok "no member directory in any answer or list; check shared directories finds nothing"

  # restart: everything is still where it was
  stop
  start
  at P a.jpg "$W/f1"; at R 2026/trip/raw/d.raw "$W/big"; at Q keep/f.txt "$W/f5"
  ui GET "/admin/files/v1/dirs/$R/browse?path=2026%2Ftrip"; want 200 "browse after restart"; has '"name":"empty"' "after restart"
  no_members
  ok "after a restart every transferred file is served and no member shows"
  stop
}

# ---------------- part 2: SIGKILL inside a transfer, restart, retry ----------------

part2() {
  D=$W/$KIND-crash
  mkdir -p "$D"
  layout "$D"
  : > "$D/record"; : > "$D/record.steps"; : > "$D/all.bodies"; STEP=0
  start
  mkdirs
  upload "$Q" k1.jpg "$W/f1"; want 201 "upload"
  upload "$Q" k2.jpg "$W/f2"; want 201 "upload"
  upload "$P" k3.jpg "$W/f3"; want 201 "upload"
  ui POST "/admin/files/v1/dirs/$Q/folders" '{"path":"dir"}'; want 201 "folder"
  for n in 1 2 3 4; do upload "$Q" "dir/$n.jpg" "$W/f$n"; want 201 "upload"; done
  stop
  for point in promote_after_copy promote_after_verify promote_after_delete; do
    case $point in
      promote_after_copy) src=$Q f=k1.jpg dst=$P from=Q to=P blob=f1 ;;
      promote_after_verify) src=$P f=k3.jpg dst=$R from=P to=R blob=f3 ;;
      promote_after_delete) src=$Q f=k2.jpg dst=$R from=Q to=R blob=f2 ;;
    esac
    rm -f "$D/marker"
    start "OKDISK_POOL_TEST_PAUSE=$point:1:$D/marker"
    bg_xfer "$src" "{\"path\":\"$f\",\"to_dir\":\"$dst\"}"
    wait_file "$D/marker" "$point"
    kill9
    wait "$BG" 2>/dev/null || :; BG=
    # nothing lost: at the source, the destination or both, with its bytes
    at "$to" "$f" "$W/$blob"
    if [ "$point" = promote_after_delete ]; then absent "$from" "$f"; else at "$from" "$f" "$W/$blob"; fi
    start
    xfer "$src" "{\"path\":\"$f\",\"to_dir\":\"$dst\"}"
    if [ "$point" = promote_after_delete ]; then
      want 404 "retry after the delete"
    else
      want 200 "retry after $point"
      [ "$(val already_present)" = 1 ] && [ "$(val source_deleted)" = 1 ] || fail "retry view after $point"
    fi
    at "$to" "$f" "$W/$blob"; absent "$from" "$f"
    stop
    ok "SIGKILL at $point: the file is never lost; after a restart the retry finishes"
  done
  # a folder move killed after its second copy
  rm -f "$D/marker"
  start "OKDISK_POOL_TEST_PAUSE=promote_after_copy:2:$D/marker"
  bg_xfer "$Q" "{\"path\":\"dir\",\"to_dir\":\"$R\"}"
  wait_file "$D/marker" "the second copy"
  kill9
  wait "$BG" 2>/dev/null || :; BG=
  for n in 1 2 3 4; do
    q=$(core_files Q | awk -v p="dir/$n.jpg" -v s="$(sha "$W/f$n")" '$1 == p && $2 == s' | wc -l)
    r=$(core_files R | awk -v p="dir/$n.jpg" -v s="$(sha "$W/f$n")" '$1 == p && $2 == s' | wc -l)
    [ $((q + r)) -ge 1 ] || fail "dir/$n.jpg is lost after the kill"
  done
  start
  no_members
  ui GET "/admin/files/v1/dirs/$Q/browse?path=dir"; want 200 "the half-moved folder is browsable"
  xfer "$Q" "{\"path\":\"dir\",\"to_dir\":\"$R\"}"
  want 200 "folder retry"
  [ "$(val complete)" = true ] && [ "$(val source_removed)" = true ] || fail "folder retry view"
  for n in 1 2 3 4; do at R "dir/$n.jpg" "$W/f$n"; absent Q "dir/$n.jpg"; done
  no_members
  ok "SIGKILL inside a folder move: every file at the source or the destination; the retry finishes"
  stop
}

# ---------------- part 3 (native): faults, the lock, the browser's guard ----------------

part3() {
  D=$W/native-safety
  mkdir -p "$D"
  layout "$D"
  : > "$D/record"; : > "$D/record.steps"; : > "$D/all.bodies"; STEP=0
  start
  mkdirs
  upload "$Q" v.jpg "$W/f1"; want 201 "upload"
  upload "$Q" w.jpg "$W/f2"; want 201 "upload"
  stop
  for fault in promote_copy promote_verify promote_delete; do
    start "OKDISK_POOL_TEST_FAULT=$fault:1"
    xfer "$Q" "{\"path\":\"v.jpg\",\"to_dir\":\"$P\"}"
    case $fault in
      promote_copy) want 500 "$fault"; absent P v.jpg ;;
      promote_verify) want 500 "$fault"; has '"error":"verification_failed"' "$fault"; at P v.jpg "$W/f1" ;;
      promote_delete) want 500 "$fault"; at P v.jpg "$W/f1" ;;
    esac
    [ "$(val transfer.source_deleted)" = 0 ] || fail "$fault: the source was deleted"
    at Q v.jpg "$W/f1"
    stop
    ok "an injected $fault failure leaves the source as it is"
  done
  start
  xfer "$Q" "{\"path\":\"v.jpg\",\"to_dir\":\"$P\"}"
  want 200 "retry after the faults"
  at P v.jpg "$W/f1"; absent Q v.jpg
  stop
  ok "after the faults the retry finishes"

  # a cross-site request changes nothing
  start
  raw POST "$URL/admin/files/v1/dirs/$Q/transfer" -H 'X-OKDisk-Admin: 1' -H 'Sec-Fetch-Site: cross-site' \
    -H 'Content-Type: application/json' --data-binary "{\"path\":\"w.jpg\",\"to_dir\":\"$P\"}"
  want 403 "cross-site"
  raw POST "$URL/admin/files/v1/dirs/$Q/transfer" -H 'Content-Type: application/json' --data-binary "{\"path\":\"w.jpg\",\"to_dir\":\"$P\"}"
  [ "$CODE" = 403 ] || [ "$CODE" = 400 ] || fail "without X-OKDisk-Admin: $CODE"
  at Q w.jpg "$W/f2"; absent P w.jpg
  stop
  ok "a cross-site request or one without X-OKDisk-Admin changes nothing"

  # held after its copy: an opposite move, an upload and a delete of the source wait for it
  rm -f "$D/hold"
  start "OKDISK_POOL_TEST_HOLD=promote_after_copy:1:$D/hold"
  bg_xfer "$Q" "{\"path\":\"w.jpg\",\"to_dir\":\"$P\"}"
  B1=$BG; BG=
  wait_file "$D/hold" "the hold"
  curl -q --noproxy '127.0.0.1' -sS --max-time 120 -o "$D/opp.body" -w '%{http_code}' -X POST -H 'X-OKDisk-Admin: 1' \
    -H 'Content-Type: application/json' --data-binary "{\"path\":\"w.jpg\",\"to_dir\":\"$Q\"}" \
    "$URL/admin/files/v1/dirs/$P/transfer" > "$D/opp.code" 2>/dev/null &
  B2=$!
  curl -q --noproxy '127.0.0.1' -sS --max-time 120 -o "$D/del.body" -w '%{http_code}' -X DELETE -H 'X-OKDisk-Admin: 1' \
    "$URL/admin/files/v1/dirs/$Q/files/w.jpg" > "$D/del.code" 2>/dev/null &
  B3=$!
  BG="$B1 $B2 $B3"
  sleep 1
  for b in $B1 $B2 $B3; do gone "$b" && fail "a request finished while the transfer was held"; done
  at Q w.jpg "$W/f2"; at P w.jpg "$W/f2"
  rm -f "$D/hold"
  for b in $B1 $B2 $B3; do wait "$b" || :; done
  BG=
  [ "$(cat "$D/bg.code")" = 200 ] || fail "the held move: $(cat "$D/bg.code") $(cat "$D/bg.body")"
  # Whichever order the waiting requests ran in: w.jpg is held exactly once, or (when the delete
  # found it at the source after the opposite move) it is in the bin by request; never lost.
  q=$(core_files Q | awk '$1 == "w.jpg"' | wc -l); p=$(core_files P | awk '$1 == "w.jpg"' | wc -l)
  case $(cat "$D/del.code") in
    200) want_n=0 ;;
    404) want_n=1 ;;
    *) fail "the waiting delete: $(cat "$D/del.code") $(cat "$D/del.body")" ;;
  esac
  [ $((q + p)) = "$want_n" ] || fail "after the held move: Q $q P $p (opposite $(cat "$D/opp.code"), delete $(cat "$D/del.code"))"
  case $(cat "$D/opp.code") in 200 | 404) ;; *) fail "the waiting opposite move: $(cat "$D/opp.code") $(cat "$D/opp.body")" ;; esac
  stop
  ok "a held transfer blocks an opposite move and a delete of the same file until it is done"
}

# ---------------- run ----------------

KIND=native
part1
part2
part3
if [ -n "$OKDISKD" ]; then
  KIND=go
  part1
  part2
  KIND=compare
  cmp -s "$W/native/record.steps" "$W/go/record.steps" || fail "the two runs made different requests"
  if ! cmp -s "$W/native/record" "$W/go/record"; then
    diff "$W/go/record" "$W/native/record" | head -40 >&2
    fail "okdisk-native answers differ from okdiskd's (< go, > native)"
  fi
  cmp -s "$W/native-crash/record" "$W/go-crash/record" || {
    diff "$W/go-crash/record" "$W/native-crash/record" | head -20 >&2
    fail "the crash runs answer differently"
  }
  ok "every answer of the transfer script equals okdiskd's ($(wc -l < "$W/native/record") answers, ids by name)"
fi
echo "pool_transfer.sh: all $PASS checks passed"

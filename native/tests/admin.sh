#!/bin/sh
# native/tests/admin.sh - build/okdisk-native: startup, guard policy, UI, and the non-pool admin API
# against real pilot fixtures (pilot/fixture.sh) and the real okdiskctl, plus a generated fake CLI
# for timing, cancellation, error mapping and argv/environment checks.
#   BIN=/abs/okdisk-native CLI=/abs/okdiskctl sh native/tests/admin.sh     (from the repository root)
# Uses sh, curl (own loopback only, exact URL from the first stdout line, --noproxy, --globoff),
# sed, grep, ps, cmp, python3 -I (JSON key order). Everything lives in a fresh mktemp directory under build/native/work,
# removed on success and kept for inspection on failure.
set -eu
umask 077

: "${BIN:?BIN=/abs/path/to/okdisk-native}" "${CLI:?CLI=/abs/path/to/okdiskctl}"
case $BIN$CLI in /*/*) ;; *) echo "admin.sh: BIN and CLI must be absolute" >&2; exit 2 ;; esac
[ -f pilot/fixture.sh ] && [ -d linux/server/static ] || { echo "admin.sh: run from the repository root" >&2; exit 2; }
mkdir -p build/native/work
W=$(mktemp -d "$PWD/build/native/work/admin.XXXXXX")
W=$(cd "$W" && pwd -P)
STATIC=$PWD/linux/server/static
PASS=0 SRV_PID= URL= SSE_PID=

cleanup() {
  rc=$?
  [ -z "$SSE_PID" ] || kill "$SSE_PID" 2>/dev/null || :
  [ -z "$SRV_PID" ] || { kill -KILL "$SRV_PID" 2>/dev/null || :; wait "$SRV_PID" 2>/dev/null || :; }
  if [ "$rc" = 0 ]; then rm -rf "$W"; else echo "admin.sh: FAILED (work dir kept: $W)" >&2; fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP

fail() { echo "FAIL: $*" >&2; [ ! -s "$W/srv.err" ] || sed 's/^/  server: /' "$W/srv.err" | tail -5 >&2; exit 1; }
ok() { PASS=$((PASS + 1)); echo "ok $PASS - $*"; }
. "$(dirname "$0")/portable.inc"
norm() { sed -E 's/"(total|used|free|available)_bytes":[0-9]+/"\1_bytes":0/g'; }
gone() { case $(ps -o stat= -p "$1" 2>/dev/null) in "" | Z*) return 0 ;; *) return 1 ;; esac; }
ms() { nat_ms; }

# start ROOT CLI [ARGS...]: start the daemon; URL from its first stdout line (validated).
start() {
  root=$1 cli=$2
  shift 2
  : > "$W/srv.out"
  OKD_NATIVE_CANARY=leak "$BIN" --fixture "$root" --cli "$cli" --port 0 "$@" > "$W/srv.out" 2> "$W/srv.err" &
  SRV_PID=$!
  i=0
  while [ "$(wc -l < "$W/srv.out")" -lt 1 ]; do
    i=$((i + 1))
    [ $i -le 100 ] || fail "server printed no URL: $(cat "$W/srv.err")"
    kill -0 "$SRV_PID" 2>/dev/null || fail "server exited early: $(cat "$W/srv.err")"
    sleep 0.05
  done
  URL=$(head -n 1 "$W/srv.out")
  printf '%s\n' "$URL" | grep -Eqx 'http://127\.0\.0\.1:[1-9][0-9]{0,4}/' || fail "bad URL line: $URL"
}
# stop SIG WANT_STATUS: signal the daemon and require that exit status within 10 s.
stop() {
  kill -"$1" "$SRV_PID"
  i=0
  while kill -0 "$SRV_PID" 2>/dev/null && ! gone "$SRV_PID"; do
    i=$((i + 1))
    [ $i -le 200 ] || fail "server did not stop within 10 s after SIG$1"
    sleep 0.05
  done
  rc=0
  wait "$SRV_PID" || rc=$?
  SRV_PID=
  [ "$rc" = "$2" ] || fail "server exit status $rc after SIG$1, want $2"
}

ADMIN='X-OKDisk-Admin: 1'
JSON='Content-Type: application/json'
# req METHOD PATH [CURL_OPTS...]: body in $W/body, status in $CODE.
req() {
  m=$1 p=$2
  shift 2
  CODE=$(curl -q --noproxy '127.0.0.1' --globoff --path-as-is -sS --max-time 30 -X "$m" -o "$W/body" \
    -w '%{http_code}' "$@" "$URL$p" 2>/dev/null) || CODE=000
}
# api METHOD PATH [JSON_BODY]: with the admin header (and the body as application/json).
api() {
  if [ $# -ge 3 ]; then req "$1" "$2" -H "$ADMIN" -H "$JSON" --data-binary "$3"; else req "$1" "$2" -H "$ADMIN"; fi
}
want() { [ "$CODE" = "$1" ] || fail "$2: HTTP $CODE, want $1: $(head -c 400 "$W/body")"; }
body_is() { printf '%s' "$1" | cmp -s - "$W/body" || fail "$2: got $(head -c 600 "$W/body")"; }
body_has() { grep -qF -- "$1" "$W/body" || fail "$2: missing $1 in $(head -c 600 "$W/body")"; }
body_lacks() { if grep -qF -- "$1" "$W/body"; then fail "$2: unexpected $1 in $(head -c 600 "$W/body")"; fi; }
# expect CODE BODY METHOD PATH [JSON]: exact status and body.
expect() {
  c=$1 b=$2
  shift 2
  api "$@"
  want "$c" "$*"
  body_is "$b" "$*"
}
str() { grep -o "\"$1\":\"[^\"]*\"" "$W/body" | head -n 1 | sed "s/^\"$1\":\"//; s/\"\$//"; }
job_state() { sed -n 's/^{"id":"[0-9a-f]*","kind":"[^"]*","params":{[^}]*},"state":"\([a-z]*\)".*/\1/p' "$W/body"; }
# wait_job ID: poll until it is no longer running (10 s); leaves the job in $W/body.
wait_job() {
  i=0
  while :; do
    api GET "api/jobs/$1"
    want 200 "job $1"
    [ "$(job_state)" != running ] && return 0
    i=$((i + 1))
    [ $i -le 200 ] || fail "job $1 still running after 10 s"
    sleep 0.05
  done
}
no_children() { [ -z "$(nat_child_pids "$SRV_PID")" ] || fail "$1: server has child processes left"; }
dir_id() { "$CLI" --state "$FX/state" status | grep -o "\"id\":\"[0-9a-f]\{32\}\",\"name\":\"$1\"" | sed 's/^"id":"\([0-9a-f]*\)".*/\1/'; }
store_id() { "$CLI" --state "$FX/state" status | grep -o "\"id\":\"[0-9a-f]\{32\}\",\"path\":\"[^\"]*/$1\"" | sed 's/^"id":"\([0-9a-f]*\)".*/\1/'; }

# ---- fixture and startup refusals ---------------------------------------------------------------
FX="$W/fx"
sh pilot/fixture.sh "$FX" "$CLI" > /dev/null
mkdir -p "$W/plain/state" "$W/plain/stores"
mkdir -p "$W/nostores/state" && cp "$FX/.okdisk-insights-pilot" "$W/nostores/"
ln -s "$FX" "$W/linkroot"
printf '#!/bin/sh\n' > "$W/noexec"
while IFS='|' read -r reason args; do
  rc=0
  # shellcheck disable=SC2086
  timeout -s KILL 5 "$BIN" $args > "$W/refused.out" 2> "$W/refused.err" || rc=$?
  [ "$rc" = 2 ] && [ ! -s "$W/refused.out" ] || fail "startup with '$args' -> exit $rc, stdout $(cat "$W/refused.out")"
  grep -qF -- "$reason" "$W/refused.err" || fail "startup with '$args': want '$reason', got $(cat "$W/refused.err")"
done <<EOF
usage: okdisk-native|
usage: okdisk-native|--fixture $FX
usage: okdisk-native|--fixture $FX --cli $CLI --bogus 1
usage: okdisk-native|--fixture $FX --fixture $FX --cli $CLI
usage: okdisk-native|--fixture $FX --cli $CLI --port 65536
usage: okdisk-native|--fixture $FX --cli $CLI --port -1
usage: okdisk-native|--fixture $FX --cli $CLI --port 8x
usage: okdisk-native|--fixture $FX --cli $CLI --cli-timeout-ms 0
usage: okdisk-native|--fixture $FX --cli $CLI --cli-timeout-ms 55001
--cli must be an absolute path to an executable file|--fixture $FX --cli build/okdiskctl
--cli must be an absolute path to an executable file|--fixture $FX --cli $W/noexec
not a pilot fixture (missing marker)|--fixture $W/plain --cli $CLI
no stores directory|--fixture $W/nostores --cli $CLI
fixture root is not a canonical path without symlinks|--fixture $W/linkroot --cli $CLI
fixture root is not a canonical path without symlinks|--fixture $FX/ --cli $CLI
--fixture must be a short absolute path|--fixture fx --cli $CLI
EOF
[ ! -e "$W/plain/native" ] && [ ! -e "$W/nostores/native" ] && [ ! -e "$FX/native" ] ||
  fail "a refused start created a daemon directory"
ok "startup refusals: options, ports, timeouts, CLI, non-fixtures, symlinks (exit 2, no URL, nothing created)"

start "$FX" "$CLI"
[ -d "$FX/native" ] && [ "$(nat_mode "$FX/native")" = "700" ] && [ -f "$FX/native/daemon.lock" ] &&
  [ -d "$FX/native/candidates" ] && [ -d "$FX/native/tmp" ] || fail "daemon directory layout"
rc=0
timeout -s KILL 5 "$BIN" --fixture "$FX" --cli "$CLI" > "$W/second.out" 2> "$W/second.err" || rc=$?
[ "$rc" = 2 ] && [ ! -s "$W/second.out" ] && grep -qF 'already serving this fixture' "$W/second.err" ||
  fail "second daemon on one fixture: exit $rc, $(cat "$W/second.err")"
ok "URL line, ROOT/native (0700, lock, candidates, tmp); a second daemon on the fixture is refused"

# ---- UI and guard policy --------------------------------------------------------------------------
req GET ""
want 200 "GET /"
grep -qx '  <meta http-equiv="Content-Security-Policy" content="default-src '"'none'"'; script-src '"'self'"'; style-src '"'self'"'; font-src '"'self'"'; connect-src '"'self'"'; img-src '"'self'"'; form-action '"'self'"'; base-uri '"'none'"'">' "$W/body" ||
  fail "index has no CSP meta tag"
grep -v 'http-equiv="Content-Security-Policy"' "$W/body" | cmp -s - "$STATIC/index.html" || fail "index differs beyond the CSP tag"
for f in app.js browser.js app.css vendor/okcore/ok-theme.css jetbrains-mono.woff2; do
  req GET "static/$f"
  want 200 "GET /static/$f"
  cmp -s "$W/body" "$STATIC/$f" || fail "/static/$f differs from linux/server/static/$f"
done
ct=$(curl -q --noproxy 127.0.0.1 -sS -o /dev/null -w '%{content_type}' "${URL}static/app.js")
[ "$ct" = 'text/javascript; charset=utf-8' ] || fail "app.js content type $ct"
ct=$(curl -q --noproxy 127.0.0.1 -sS -o /dev/null -w '%{content_type}' "${URL}static/vendor/okcore/ok-theme.css")
[ "$ct" = 'text/css; charset=utf-8' ] || fail "ok-theme.css content type $ct"
expect 404 '{"error":"not_found","message":"not_found"}' GET index.html
expect 404 '{"error":"not_found","message":"not_found"}' GET nope
ok "production UI embedded byte for byte (index + CSP meta), /index.html and unknown paths 404"

req GET "" -H 'Sec-Fetch-Site: cross-site'
want 403 "cross-site /"
body_is '{"error":"cross_site_request","message":"cross_site_request"}' "cross-site /"
req GET api/status -H "$ADMIN" -H 'Sec-Fetch-Site: same-site'
want 403 "same-site API"
for v in none same-origin ''; do
  req GET api/jobs -H "$ADMIN" -H "Sec-Fetch-Site: $v"
  want 200 "Sec-Fetch-Site '$v'"
done
NOHDR="{\"error\":\"admin_header_required\",\"message\":\"API requests must send the header 'X-OKDisk-Admin: 1'\"}"
for p in api/status api/jobs admin/bin admin/bin/restore api/nope admin/files admin/files/v1/dirs \
  admin/files/v1/health admin/files/v1/dirs/0123456789abcdef0123456789abcdef/files; do
  req GET "$p"
  want 403 "no admin header on $p"
  body_is "$NOHDR" "no admin header on $p"
done
# a GET download of the mirror is exempt (admin.go isAdminFileDownload): it reaches the route
req GET admin/files/v1/dirs/0123456789abcdef0123456789abcdef/files/a.txt
want 404 "header-less mirror download reaches the route"
req GET api/status -H 'X-OKDisk-Admin: 0'
want 403 "admin header 0"
req GET api/status -H "$ADMIN" -H "$ADMIN"
want 403 "repeated admin header"
# /admin/files writes need the header (only GET downloads are exempt, as Go)
for m in PUT DELETE; do
  req "$m" admin/files/v1/dirs/0123456789abcdef0123456789abcdef/files/a.txt --data-binary x
  want 403 "no admin header on $m admin/files"
  body_is "$NOHDR" "no admin header on $m admin/files"
done
req POST admin/files/v1/dirs -H "$JSON" --data-binary '{"name":"nohdr","replicas":1}'
want 403 "no admin header on POST admin/files/v1/dirs"
body_is "$NOHDR" "no admin header on POST admin/files/v1/dirs"
# OPTIONS reaches the app (OkCore 0.3 final write_handler): 405 before any other check, as admin.go
expect 405 '{"error":"method_not_allowed","message":"OPTIONS is not allowed"}' OPTIONS api/status
expect 405 '{"error":"method_not_allowed","message":"OPTIONS is not allowed"}' OPTIONS admin/bin
req POST api/stores -H "$ADMIN" -H "$JSON" -H 'Transfer-Encoding: chunked' --data-binary '{}'
want 411 "chunked body"
body_has '"length_required"' "chunked body"
req GET api/status -H "$ADMIN" -H 'Host: evil.example'
[ "$CODE" = 403 ] || [ "$CODE" = 421 ] || fail "foreign Host: HTTP $CODE"
ok "guard: Sec-Fetch-Site, X-OKDisk-Admin (missing/0/repeated), OPTIONS 405, Transfer-Encoding 411, Host"

# ---- status and insights ------------------------------------------------------------------------
api GET api/status
want 200 status
# canon: one JSON value with sorted keys (Go encodes the grouped core, a map, sorted)
canon() { python3 -I -c 'import json,sys; print(json.dumps(json.load(sys.stdin),sort_keys=True,separators=(",",":"),ensure_ascii=False))'; }
"$CLI" --state "$FX/state" status | tr -d '\n' | norm | sed 's/}$/,"pool_members":[]}/' > "$W/direct"
# the pool module's registry and journal views (Go statusView / journalView); no reconcile pass
# has done anything yet, so no last_reconcile (Go pool_ops.go)
{ printf '{"core":'; cat "$W/direct"; printf ',"service":{"cli":"%s","cli_available":true,"listener":{"error":null,"running":false},"notice":null,"pool_journal":{"loaded":true,"path":"%s","pending":0,"reconcile_interval_seconds":30,"stuck":0,"waiting":0},"pool_registry":{"loaded":true,"path":"%s"},"running_job":null,"running_job_info":null,"service_dir":"%s","share":{"backend":null,"error":null,"running":false},"state":"%s"}}' "$CLI" "$FX/service/pool-ops.json" "$FX/service/pools.json" "$FX/native" "$FX/state"; } | canon > "$W/want"
norm < "$W/body" | canon | cmp -s "$W/want" - || fail "status differs (see $W/want, $W/body)"
api GET api/insights
want 200 insights
{ printf '{"core":'; "$CLI" --state "$FX/state" insights | tr -d '\n' | norm; printf '}'; } | canon > "$W/want"
norm < "$W/body" | canon | cmp -s "$W/want" - || fail "insights differs (see $W/want, $W/body)"
CODE=$(curl -q --noproxy 127.0.0.1 -sS -I --max-time 10 -o /dev/null -w '%{http_code}' -H "$ADMIN" "${URL}api/status") || CODE=000
want 404 "HEAD /api/status (Go: not routed)"
ok "GET /api/status and /api/insights: core equal to okdiskctl, service view"

# ---- JSON bodies (ReadJSONBody) -----------------------------------------------------------------
UMT='{"error":"unsupported_media_type","message":"Content-Type must be application/json"}'
req POST api/stores -H "$ADMIN" --data-binary '{"path":"x"}' -H 'Content-Type: text/plain'
want 415 "text/plain body"
body_is "$UMT" "text/plain body"
req POST api/stores -H "$ADMIN" --data-binary '{"path":"x"}' -H 'Content-Type: Application/JSON; charset=utf-8'
want 400 "Application/JSON with charset (accepted, then validated)"
BADJSON='{"error":"invalid_json","message":"request body must be a JSON object"}'
expect 400 "$BADJSON" POST api/stores '{"path":'
expect 400 "$BADJSON" POST api/stores '["a"]'
expect 400 "$BADJSON" POST api/stores '{"a":1} {}'
expect 400 "$BADJSON" POST api/stores "$(printf '{"path":"\377"}')"
head -c 70000 /dev/zero | tr '\0' a | sed 's/^/{"path":"/; s/$/"}/' > "$W/big.json"
req POST api/stores -H "$ADMIN" -H "$JSON" --data-binary @"$W/big.json"
want 413 "70 kB body"
body_is '{"error":"too_large","message":"JSON body too large"}' "70 kB body"
req POST api/stores -H "$ADMIN" -H "$JSON"
want 400 "empty body"
body_is '{"error":"invalid_argument","message":"path is required"}' "empty body"
req POST admin/bin/restore -H "$ADMIN" -H "$JSON"
want 400 "empty bin body"
body_is '{"error":"invalid_json","message":"request body is required"}' "empty bin body"
ok "JSON bodies: 415 media type, 400 invalid/trailing/bad UTF-8, 413 over 64 KiB, empty handling"

# ---- stores ---------------------------------------------------------------------------------------
OUT="{\"error\":\"outside_fixture\",\"message\":\"store path must be an existing directory below $FX/stores (no symlinks, canonical form)\"}"
expect 400 '{"error":"invalid_argument","message":"store path must be absolute"}' POST api/stores '{"path":"stores/x"}'
mkdir "$FX/stores/gamma" "$W/elsewhere"
ln -s "$W/elsewhere" "$FX/stores/link"
for p in /tmp "$FX/stores" "$FX/stores/" "$FX/stores/../stores/gamma" "$FX/stores/link" "$FX/stores/link/new" \
  "$FX/stores/missing/deeper" "$FX/stores/missing/" "$FX/stores/." "$FX/state" "$W/elsewhere"; do
  expect 403 "$OUT" POST api/stores "{\"path\":\"$p\"}"
done
# A confined path with nothing there goes to the core, whose exact error is the answer (as Go).
MISSING_CLI='{"ok":false,"error":"invalid_path","message":"store path does not exist: No such file or directory","warnings":[]}'
expect 400 "{\"cli\":$MISSING_CLI,\"error\":\"invalid_path\",\"message\":\"store path does not exist: No such file or directory\"}" \
  POST api/stores "{\"path\":\"$FX/stores/missing\"}"
expect 400 "{\"cli\":$MISSING_CLI,\"error\":\"invalid_path\",\"message\":\"store path does not exist: No such file or directory\"}" \
  POST api/stores "{\"path\":\"$FX/stores/gamma/missing\"}"
[ ! -e "$FX/stores/missing" ] && [ ! -e "$FX/stores/gamma/missing" ] || fail "a missing store path was created"
expect 400 '{"cli":null,"error":"invalid_argument","message":"path contains control characters"}' POST api/stores "{\"path\":\"$FX/stores/g\\tamma\"}"
api POST api/stores "{\"path\":\"$FX/stores/gamma\"}"
want 200 "register gamma"
body_has '{"ok":true' "register gamma"
GAMMA=$(store_id gamma)
[ -n "$GAMMA" ] || fail "gamma not registered in the catalog"
api POST api/stores "{\"path\":\"$FX/stores/gamma\"}"
case $CODE in 4* | 5*) ;; *) fail "second register: HTTP $CODE" ;; esac
body_has '"cli":{"ok":false' "second register carries the CLI payload"
expect 400 '{"error":"invalid_argument","message":"id is required"}' POST api/stores/remove '{}'
expect 400 '{"error":"invalid_argument","message":"id must be a 32-character lowercase hex id"}' POST api/stores/remove "{\"id\":\"$(printf '%s' "$GAMMA" | tr a-f A-F)\"}"
expect 400 '{"error":"confirmation_required","message":"set confirm: true to remove a store"}' POST api/stores/remove "{\"id\":\"$GAMMA\",\"confirm\":\"yes\"}"
api POST api/stores/remove "{\"id\":\"$GAMMA\",\"confirm\":true}"
want 200 "unregister gamma"
[ -z "$(store_id gamma)" ] || fail "gamma still registered"
ok "stores: register only canonical directories below ROOT/stores (403 otherwise; a missing one: the core's 400), CLI errors, remove"

# A store registered outside the fixture by other means (the CLI directly): nothing changes any more.
mkdir "$W/outside"
"$CLI" --state "$FX/state" register "$W/outside" > /dev/null
OUTSIDE=$(store_id outside)
CONFINED="{\"error\":\"outside_fixture\",\"message\":\"the catalog references a store outside $FX/stores: $W/outside\"}"
expect 403 "$CONFINED" POST api/check
expect 403 "$CONFINED" POST api/dirs '{"name":"blocked","replicas":1}'
expect 403 "$CONFINED" POST api/stores/remove "{\"id\":\"$OUTSIDE\",\"confirm\":true}"
expect 403 "$CONFINED" POST admin/bin/empty '{"confirm":true}'
api GET api/status
want 200 "status with an outside store (read-only)"
api GET api/jobs
body_is '{"jobs":[],"running":null,"running_job":null}' "no job was started"
"$CLI" --state "$FX/state" unregister "$OUTSIDE" > /dev/null
[ -z "$(dir_id blocked)" ] || fail "mkdir ran despite the outside store"
ok "a catalog store outside ROOT/stores blocks every change (403), reads still work"

# ---- directories ----------------------------------------------------------------------------------
REP='{"error":"invalid_argument","message":"replicas must be an integer 1-64"}'
for r in '' ',"replicas":0' ',"replicas":65' ',"replicas":"2"' ',"replicas":2.0' ',"replicas":1e0'; do
  expect 400 "$REP" POST api/dirs "{\"name\":\"n1\"$r}"
done
expect 400 '{"error":"invalid_argument","message":"directory names starting with \".okdisk-pool/\" are reserved for shared directories"}' POST api/dirs '{"name":".okdisk-pool/x","replicas":1}'
expect 400 '{"cli":null,"error":"invalid_argument","message":"name must not start with '"'-'"'"}' POST api/dirs '{"name":"-x","replicas":1}'
expect 400 '{"error":"invalid_argument","message":"mode must be \"replicated\" or \"shared\""}' POST api/dirs '{"name":"n","mode":"x","replicas":1}'
expect 400 '{"error":"invalid_argument","message":"stores can only be chosen with \"mode\": \"shared\""}' POST api/dirs '{"name":"n","stores":[],"replicas":1}'
expect 400 '{"error":"invalid_argument","message":"a shared directory keeps one copy: leave replicas out or set it to 1"}' POST api/dirs '{"name":"n","mode":"shared","replicas":2}'
# With native/pool.c compiled in, /api/pools answers and shared mode goes to the pool module
# (pool.sh covers it); a name a plain directory holds proves the routing without creating a pool.
api GET api/pools
POOLMOD=; [ "$CODE" = 200 ] && POOLMOD=1
if [ -n "$POOLMOD" ]; then
  api POST api/dirs '{"name":"photos","mode":"shared"}'
  want 409 "shared mode over a plain directory's name (pool module)"
  body_has '"error":"exists"' "shared mode over a plain directory's name (pool module)"
else
  api POST api/dirs '{"name":"n","mode":"shared"}'
  want 501 "shared mode without a pool module"
fi
api POST api/dirs '{"name":"native-made","mode":"replicated","replicas":2}'
want 200 "mkdir"
body_has '{"ok":true,"id":"' "mkdir"
[ -n "$(dir_id native-made)" ] || fail "native-made not in the catalog"
api POST api/dirs '{"name":"native-made","replicas":1}'
case $CODE in 4*) ;; *) fail "duplicate mkdir: HTTP $CODE" ;; esac
ok "directories: replicas, reserved names, modes, shared (pool module or 501), mkdir and a duplicate refused"

# ---- jobs -----------------------------------------------------------------------------------------
api POST api/check
want 202 "check"
CHECK=$(str id)
printf '%s' "$CHECK" | grep -Eqx '[0-9a-f]{16}' || fail "job id $CHECK"
body_has '"kind":"check","params":{},"state":"running"' "check snapshot"
body_has '"progress":{"phase":"Starting","detail":"Starting operation","percent":0,' "check start progress"
wait_job "$CHECK"
[ "$(job_state)" = succeeded ] || fail "check: $(head -c 400 "$W/body")"
body_has '"result":{"ok":true' "check result"
body_has '"percent":100' "check final progress"
api GET api/jobs
want 200 jobs
body_has "{\"jobs\":[{\"id\":\"$CHECK\"" "jobs list"
body_has '"running":null,"running_job":null}' "jobs list idle"
expect 404 '{"error":"not_found","message":"not_found"}' GET api/jobs/ffffffffffffffff
expect 404 '{"error":"not_found","message":"not_found"}' GET "api/jobs/$CHECK/x"
expect 409 '{"error":"conflict","message":"operation is not running"}' POST "api/jobs/$CHECK/cancel"
expect 404 '{"error":"not_found","message":"operation not found"}' POST api/jobs/ffffffffffffffff/cancel
expect 404 '{"error":"not_found","message":"not_found"}' POST api/jobs//cancel
PHOTOS=$(dir_id photos) DOCS=$(dir_id docs) ALPHA=$(store_id alpha) BETA=$(store_id beta)
expect 400 '{"error":"invalid_argument","message":"dir is required"}' POST api/repair '{}'
api POST api/repair "{\"dir\":\"$DOCS\"}"
want 202 repair
body_has "\"params\":{\"dir\":\"$DOCS\"}" "repair params"
J=$(str id)
wait_job "$J"
[ "$(job_state)" = succeeded ] || fail "repair: $(head -c 400 "$W/body")"
expect 400 '{"error":"invalid_argument","message":"invalid store id"}' POST api/rebalance "{\"dir\":\"$PHOTOS\",\"old_store\":\"x\",\"new_store\":\"$BETA\"}"
expect 400 '{"error":"invalid_argument","message":"old and new store must differ"}' POST api/rebalance "{\"dir\":\"$PHOTOS\",\"old_store\":\"$BETA\",\"new_store\":\"$BETA\"}"
FROM=$("$CLI" --state "$FX/state" status | grep -o '"name":"photos"[^}]*' | grep -o '"stores":\["[0-9a-f]\{32\}"' | sed 's/.*\["//; s/"//')
TO=$ALPHA
[ "$FROM" = "$ALPHA" ] && TO=$BETA
api POST api/rebalance "{\"dir\":\"$PHOTOS\",\"old_store\":\"$FROM\",\"new_store\":\"$TO\"}"
want 202 rebalance
body_has "\"params\":{\"dir\":\"$PHOTOS\",\"new_store\":\"$TO\",\"old_store\":\"$FROM\"}" "rebalance params (sorted keys)"
J=$(str id)
wait_job "$J"
[ "$(job_state)" = succeeded ] || fail "rebalance: $(head -c 400 "$W/body")"
"$CLI" --state "$FX/state" status | grep -o '"name":"photos"[^}]*' | grep -qF "\"stores\":[\"$TO\"]" || fail "photos did not move to $TO"
api POST api/rebalance "{\"dir\":\"$PHOTOS\",\"old_store\":\"$FROM\",\"new_store\":\"$TO\"}"
want 202 "rebalance again"
J=$(str id)
wait_job "$J"
[ "$(job_state)" = failed ] || fail "second rebalance should fail: $(head -c 400 "$W/body")"
body_has '"error":{"error":"' "failed job error"
body_has ',"payload":{"ok":false' "failed job payload"
api POST api/cleanup/plan
want 202 "cleanup plan"
J=$(str id)
wait_job "$J"
[ "$(job_state)" = succeeded ] || fail "cleanup plan: $(head -c 400 "$W/body")"
PLAN=$(str plan_id)
printf '%s' "$PLAN" | grep -Eqx '[0-9a-f]{32}' || fail "no plan id in $(head -c 400 "$W/body")"
expect 400 '{"error":"confirmation_required","message":"set confirm: true to apply a cleanup plan"}' POST api/cleanup/apply "{\"plan_id\":\"$PLAN\"}"
api POST api/cleanup/apply "{\"plan_id\":\"$PLAN\",\"confirm\":true}"
want 202 "cleanup apply"
J=$(str id)
wait_job "$J"
[ "$(job_state)" = succeeded ] || fail "cleanup apply: $(head -c 400 "$W/body")"
ok "jobs: check, repair, rebalance (moved, then a failed job with payload), cleanup plan/apply; get/list/cancel errors"

# ---- recovery -------------------------------------------------------------------------------------
expect 400 '{"error":"invalid_argument","message":"store_paths must be a non-empty list"}' POST api/recovery/rebuild '{"store_paths":[]}'
expect 400 '{"error":"invalid_argument","message":"store paths must be absolute"}' POST api/recovery/rebuild '{"store_paths":["stores/alpha"]}'
expect 403 "$OUT" POST api/recovery/rebuild '{"store_paths":["/tmp"]}'
expect 403 "$OUT" POST api/recovery/rebuild "{\"store_paths\":[\"$FX/stores/link/x\"]}"
# a confined path with nothing there: the job starts and fails with the core's error (as Go)
api POST api/recovery/rebuild "{\"store_paths\":[\"$FX/stores/nope\"]}"
want 202 "rebuild of a missing store path"
J=$(str id) CAND0=$(str candidate)
wait_job "$J"
[ "$(job_state)" = failed ] || fail "rebuild of a missing path: $(head -c 400 "$W/body")"
body_has "\"error\":{\"error\":\"invalid_path\",\"message\":\"store path $FX/stores/nope is not a directory\",\"payload\":{" "rebuild of a missing path"
[ ! -e "$FX/native/candidates/$CAND0" ] && [ ! -e "$FX/stores/nope" ] || fail "rebuild of a missing path left files"
api POST api/recovery/rebuild "{\"store_paths\":[\"$FX/stores/alpha\",\"$FX/stores/beta\"]}"
want 202 rebuild
CAND=$(str candidate)
printf '%s' "$CAND" | grep -Eqx 'cand-[0-9]{8}T[0-9]{6}Z-[0-9a-f]{8}\.db' || fail "candidate name $CAND"
body_has "\"store_paths\":[\"$FX/stores/alpha\",\"$FX/stores/beta\"]" "rebuild params"
J=$(str id)
wait_job "$J"
[ "$(job_state)" = succeeded ] || fail "rebuild: $(head -c 400 "$W/body")"
[ -f "$FX/native/candidates/$CAND" ] || fail "candidate not written to ROOT/native/candidates"
api GET api/recovery/candidates
want 200 candidates
body_has "\"name\":\"$CAND\",\"readable\":true" "candidate listed"
body_has '"store_count":2}' "candidate store count"
grep -Eq '"dir_count":[1-9][0-9]*,"dir_states":\{' "$W/body" || fail "candidate dirs: $(cat "$W/body")"
expect 400 '{"error":"invalid_argument","message":"invalid candidate name"}' POST api/recovery/promote '{"candidate":"../x.db","confirm":"PROMOTE"}'
expect 404 '{"error":"not_found","message":"candidate not found"}' POST api/recovery/promote '{"candidate":"cand-1-0000aaaa.db","confirm":"PROMOTE"}'
expect 400 '{"error":"confirmation_required","message":"type \"PROMOTE\" to confirm"}' POST api/recovery/promote "{\"candidate\":\"$CAND\",\"confirm\":\"promote\"}"
ln -s "$FX/native/candidates/$CAND" "$FX/native/candidates/cand-2-0000bbbb.db"
expect 404 '{"error":"not_found","message":"candidate not found"}' POST api/recovery/discard '{"candidate":"cand-2-0000bbbb.db"}'
rm "$FX/native/candidates/cand-2-0000bbbb.db"
api POST api/recovery/promote "{\"candidate\":\"$CAND\",\"confirm\":\"PROMOTE\"}"
want 202 promote
J=$(str id)
wait_job "$J"
case $(job_state) in succeeded | failed) ;; *) fail "promote: $(head -c 400 "$W/body")" ;; esac
PROMOTED=$(job_state)
api GET api/status
want 200 "status after promote"
body_has '"ok":true' "status after promote"; body_has '{"core":{"catalog_id"' "status after promote (grouped core, sorted)"
api POST api/recovery/rebuild "{\"store_paths\":[\"$FX/stores/alpha\"]}"
J=$(str id) CAND2=$(str candidate)
wait_job "$J"
expect 200 '{"ok":true}' POST api/recovery/discard "{\"candidate\":\"$CAND2\"}"
[ ! -e "$FX/native/candidates/$CAND2" ] || fail "discard left the file"
expect 404 '{"error":"not_found","message":"candidate not found"}' POST api/recovery/discard "{\"candidate\":\"$CAND2\"}"
ok "recovery: rebuild into ROOT/native/candidates, list with metadata, promote ($PROMOTED), discard, symlinks refused"

# ---- bin ------------------------------------------------------------------------------------------
"$CLI" --state "$FX/state" delete "$DOCS" readme.txt > /dev/null
api GET admin/bin
want 200 "bin list"
# Go binRows: each row re-encoded with sorted keys
body_has '"dir":"'"$DOCS"'","dir_name":"docs","files":1,"id":"' "bin list"; body_has '"path":"readme.txt"' "bin list path"
ITEM=$(grep -o '{[^{}]*"dir":"'"$DOCS"'","dir_name":"docs"[^{}]*"path":"readme.txt"[^{}]*}' "$W/body" | grep -o '"id":"[0-9a-f]\{32\}"' | sed 's/^"id":"\([0-9a-f]*\)".*/\1/')
[ -n "$ITEM" ] || fail "bin item id"
api GET "admin/bin/$ITEM/browse"
case $CODE in 200) body_has '"entries":[' "browse" ;; 4*) body_has '"error":' "browse error" ;; *) fail "browse: HTTP $CODE" ;; esac
expect 400 '{"error":"invalid_argument","message":"unknown query parameters: [a b]"}' GET "admin/bin/$ITEM/browse?b=1&a=2&b=3"
expect 400 '{"error":"invalid_argument","message":"path given more than once"}' GET "admin/bin/$ITEM/browse?path=a&path=b"
expect 400 '{"error":"invalid_argument","message":"malformed query string"}' GET "admin/bin/$ITEM/browse?path"
expect 400 '{"error":"invalid_argument","message":"malformed query string"}' GET "admin/bin/$ITEM/browse?path=%zz"
expect 400 '{"error":"invalid_argument","message":"bad argument"}' GET "admin/bin/$ITEM/browse?path=a%00b"
expect 400 '{"error":"invalid_argument","message":"invalid bin item id"}' GET admin/bin/xyz/browse
expect 405 '{"error":"method_not_allowed","message":"method_not_allowed"}' POST admin/bin '{}'
curl -q --noproxy '127.0.0.1' -sS --max-time 30 -X POST -H "$ADMIN" -H "$JSON" --data-binary '{}' -D "$W/head" -o /dev/null "${URL}admin/bin" 2>/dev/null
tr -d '\r' < "$W/head" | grep -qx 'Allow: GET' || fail "405 of admin/bin lacks Allow: GET"
expect 405 '{"error":"method_not_allowed","message":"method_not_allowed"}' GET admin/bin/restore
curl -q --noproxy '127.0.0.1' -sS --max-time 30 -H "$ADMIN" -D "$W/head" -o /dev/null "${URL}admin/bin/restore" 2>/dev/null
tr -d '\r' < "$W/head" | grep -qx 'Allow: POST' || fail "405 of admin/bin/restore lacks Allow: POST"
expect 400 '{"error":"invalid_argument","message":"invalid bin item id"}' POST admin/bin/restore '{"id":"-x"}'
expect 400 '{"error":"invalid_argument","message":"name must be a non-empty string"}' POST admin/bin/restore "{\"id\":\"$ITEM\",\"name\":\"\"}"
api POST admin/bin/restore "{\"id\":\"$ITEM\"}"
want 200 "restore"
body_has '{"ok":true' "restore"
"$CLI" --state "$FX/state" list "$DOCS" | grep -qF '"readme.txt"' || fail "readme.txt not restored"
"$CLI" --state "$FX/state" delete "$DOCS" readme.txt > /dev/null
api GET admin/bin
ITEM=$(grep -o '{[^{}]*"dir":"'"$DOCS"'","dir_name":"docs"[^{}]*"path":"readme.txt"[^{}]*}' "$W/body" | grep -o '"id":"[0-9a-f]\{32\}"' | sed 's/^"id":"\([0-9a-f]*\)".*/\1/')
CONF='{"error":"confirmation_required","message":"set confirm: true to permanently delete bin items"}'
expect 400 "$CONF" POST admin/bin/purge "{\"id\":\"$ITEM\"}"
api POST admin/bin/purge "{\"id\":\"$ITEM\",\"confirm\":true}"
want 200 purge
api POST admin/bin/purge "{\"id\":\"$ITEM\",\"confirm\":true}"
want 404 "purge again"
body_has '"error":"not_found"' "purge again"
"$CLI" --state "$FX/state" delete "$DOCS" notes/todo.txt > /dev/null
expect 400 "$CONF" POST admin/bin/empty '{}'
expect 400 '{"error":"invalid_argument","message":"use /admin/bin/purge to permanently delete a single item"}' POST admin/bin/empty '{"confirm":true,"id":null}'
api POST admin/bin/empty '{"confirm":true}'
want 200 empty
api GET admin/bin
want 200 "bin after empty"
body_is '{"items":[]}' "bin after empty"
ok "bin: list, browse (+ query checks), restore, purge, empty, confirmations, ids, methods"

# ---- not implemented here, unknown, OkCore jobs ---------------------------------------------------------
NI=
[ -n "$POOLMOD" ] || NI="$NI api/pools api/pools/check api/pools/x"
for p in $NI; do
  api GET "$p"
  want 501 "GET /$p"
  body_has '"error":"not_implemented"' "GET /$p"
done
if [ -n "$POOLMOD" ]; then
  api GET api/pools/check
  want 200 "GET /api/pools/check (pool module)"
fi
# /api/listener and /api/share are net_service's (okdiskd admin.go): the defaults of a service
# directory without service.json (both listeners disabled, nothing written)
api GET api/listener
want 200 "GET /api/listener"
body_is '{"config":{"enabled":false,"host":"127.0.0.1","port":8771,"max_upload_bytes":1073741824,"allowed_hosts":[]},"migration_error":null,"notice":null,"status":{"error":null,"running":false}}' "GET /api/listener"
api GET api/share
want 200 "GET /api/share"
body_is '{"config":{"enabled":false,"host":"127.0.0.1","port":8773,"writable":false,"backend":"native"},"status":{"backend":null,"error":null,"running":false}}' "GET /api/share"
# the native daemon refuses a wildcard user listener before binding anything (LISTENERS.md)
api PUT api/listener '{"enabled":true,"host":"0.0.0.0","port":8080}'
want 400 "PUT /api/listener wildcard"
body_has 'wildcard bind is not allowed for the user listener' "PUT /api/listener wildcard"
[ ! -e "$FX/service/service.json" ] || fail "a refused listener change wrote service.json"
expect 404 '{"error":"not_found","message":"not_found"}' GET api/nope
expect 404 '{"error":"not_found","message":"not_found"}' DELETE api/status
api GET api/okcore/jobs
want 200 "OkCore job list"
api GET api/okcore/jobs/999999
want 404 "OkCore job 999999"
api POST api/okcore/jobs/999999/cancel
want 404 "OkCore cancel 999999"
# both event streams through the real host's ok_res_sse (headers, first frames, then cut by curl)
for p in api/okcore/events api/events; do
  curl -q --noproxy '127.0.0.1' -sS -N --max-time 1 -H "$ADMIN" -D "$W/sse.head" -o "$W/sse.body" "$URL$p" 2>/dev/null || :
  tr -d '\r' < "$W/sse.head" | grep -qix 'content-type: text/event-stream' || fail "$p headers: $(cat "$W/sse.head")"
  head -n 1 "$W/sse.head" | grep -q ' 200' || fail "$p status: $(head -n 1 "$W/sse.head")"
done
curl -q --noproxy '127.0.0.1' -sS -N --max-time 1 -H "$ADMIN" -o "$W/sse.body" "${URL}api/okcore/events" 2>/dev/null || :
grep -qx 'event: ready' "$W/sse.body" || fail "OkCore event stream: $(head -c 300 "$W/sse.body")"
req GET api/okcore/events
want 403 "OkCore event stream without the admin header"
no_children "after the request steps"
ok "listener/share views (501 for pools without the module), 404 for unknown routes, /api/okcore/jobs routes and event streams, no child processes"

# ---- fixture re-check -----------------------------------------------------------------------------
mv "$FX/.okdisk-insights-pilot" "$W/marker"
api GET api/status
want 503 "marker removed"
body_has '"error":"fixture_invalid","message":"not a pilot fixture (missing marker)' "marker removed"
mv "$W/marker" "$FX/.okdisk-insights-pilot"
mv "$FX/state" "$W/state.real" && mkdir "$FX/state"
api GET api/status
want 503 "state replaced"
body_has 'fixture was replaced after startup' "state replaced"
rmdir "$FX/state" && ln -s "$W/state.real" "$FX/state"
api GET api/insights
want 503 "state symlinked"
rm "$FX/state" && mv "$W/state.real" "$FX/state"
api GET api/status
want 200 "fixture restored"
stop INT 0
"$CLI" --state "$FX/state" register "$W/outside" > /dev/null
rc=0
timeout -s KILL 5 "$BIN" --fixture "$FX" --cli "$CLI" > "$W/refused.out" 2> "$W/refused.err" || rc=$?
[ "$rc" = 2 ] && [ ! -s "$W/refused.out" ] && grep -qF "the catalog references a store outside $FX/stores: $W/outside" "$W/refused.err" ||
  fail "start with an outside store: exit $rc, $(cat "$W/refused.err")"
"$CLI" --state "$FX/state" unregister "$(store_id outside)" > /dev/null
ok "fixture re-checked per request (marker, replaced or symlinked state: 503); SIGINT idle exits 0; outside store refused at start"

# ---- fake CLI: argv, environment, error mapping, cancellation, shutdown, crash ------------------------------
FAKE="$W/fakecli"
cat > "$FAKE" <<EOF
#!/bin/sh
mode=\$(cat "$W/fake.mode" 2>/dev/null || echo pass)
case "\$mode:\$3" in
record:*) printf '%s\n' "\$@" > "$W/argv.\$3"; env | sort > "$W/env.\$3" ;;
slow:check) echo '@OKD_PROGRESS {"phase":"Scanning","detail":"fake slow check","percent":5}' >&2; echo \$\$ > "$W/slow.pid"; exec sleep 60 ;;
locked:*) echo '{"ok":false,"error":"locked","message":"catalog is busy"}'; exit 1 ;;
fields:trash-list) echo '{"ok":false,"error":"not_found","message":"gone","txid":7,"cause":"c","purged":[1],"extra":1}'; exit 1 ;;
boom:*) echo 'noise' >&2; echo '  boom  ' >&2; exit 3 ;;
garbage:*) echo 'not json'; exit 0 ;;
commit:check) trap '' TERM; echo \$\$ > "$W/commit.pid"
  until [ -e "$W/commit.go" ]; do sleep 0.02; done; exec "$CLI" "\$@" ;;
esac
exec "$CLI" "\$@"
EOF
chmod 0700 "$FAKE"
start "$FX" "$FAKE" --shutdown-grace-ms 300
echo record > "$W/fake.mode"
api GET api/insights
api POST api/repair "{\"dir\":\"$DOCS\"}"
wait_job "$(sed -n 's/^{"id":"\([0-9a-f]*\)".*/\1/p' "$W/body")"
printf -- '--state\n%s\ninsights\n' "$FX/state" | cmp -s - "$W/argv.insights" || fail "insights argv: $(cat "$W/argv.insights")"
printf -- '--state\n%s\nrepair\n%s\n' "$FX/state" "$DOCS" | cmp -s - "$W/argv.repair" || fail "repair argv: $(cat "$W/argv.repair")"
printf 'LANG=C.UTF-8\nLC_ALL=C.UTF-8\nPATH=/usr/bin:/bin\n' > "$W/env.want"
grep -v '^PWD=\|^SHLVL=\|^_=\|^OLDPWD=' "$W/env.insights" | cmp -s - "$W/env.want" || fail "sync env: $(cat "$W/env.insights")"
printf 'LANG=C.UTF-8\nLC_ALL=C.UTF-8\nOKDISK_PROGRESS=1\nPATH=/usr/bin:/bin\n' > "$W/env.want"
grep -v '^PWD=\|^SHLVL=\|^_=\|^OLDPWD=' "$W/env.repair" | cmp -s - "$W/env.want" || fail "job env: $(cat "$W/env.repair")"
ok "CLI argv (--state ROOT/state CMD ARGS) and minimal environment (+OKDISK_PROGRESS=1 for jobs)"

echo locked > "$W/fake.mode"
api GET api/status
body_has '{"core_error":{"ok":false,"error":"locked","message":"catalog is busy"},"service":' "status core_error"
expect 503 '{"error":"locked","message":"catalog is busy"}' GET admin/bin
expect 503 '{"cli":{"ok":false,"error":"locked","message":"catalog is busy"},"error":"locked","message":"catalog is busy"}' POST api/dirs '{"name":"x","replicas":1}'
api POST api/check
want 202 "check while the catalog is locked (accepted, as Go)"
wait_job "$(str id)"
[ "$(job_state)" = failed ] || fail "locked job: $(head -c 300 "$W/body")"
body_has '"error":{"error":"locked","message":"catalog is busy","payload":{"ok":false,"error":"locked","message":"catalog is busy"}}' "locked job error"
echo fields > "$W/fake.mode"
expect 404 '{"cause":"c","error":"not_found","message":"gone","txid":7}' GET admin/bin
echo boom > "$W/fake.mode"
expect 200 '{"core_error":{"error":"cli_failed","exit_code":3,"message":"noise\n  boom"}}' GET api/insights
expect 500 '{"error":"cli_failed","message":"noise\n  boom"}' GET admin/bin
echo garbage > "$W/fake.mode"
expect 200 '{"core_error":{"error":"cli_bad_output","message":"CLI did not print a JSON object"}}' GET api/insights
expect 500 '{"error":"cli_bad_output","message":"CLI did not print a JSON object"}' GET admin/bin
ok "CLI errors: core_error payloads, status codes by code, passthrough fields, cli_failed tail, cli_bad_output"

echo slow > "$W/fake.mode"
curl -q --noproxy '127.0.0.1' -sS -N --max-time 30 -H "$ADMIN" "${URL}api/events" > "$W/sse" 2>/dev/null &
SSE_PID=$!
sleep 0.3
api POST api/check
want 202 "slow check"
SLOW=$(str id)
i=0
until [ -s "$W/slow.pid" ]; do i=$((i + 1)); [ $i -le 100 ] || fail "fake CLI did not start"; sleep 0.05; done
i=0
while :; do
  api GET "api/jobs/$SLOW"
  grep -qF '"phase":"Scanning","detail":"fake slow check","percent":5' "$W/body" && break
  i=$((i + 1)); [ $i -le 100 ] || fail "no progress from the CLI: $(head -c 400 "$W/body")"; sleep 0.05
done
api POST api/repair "{\"dir\":\"$DOCS\"}"
want 409 "busy"
body_is "{\"error\":\"busy\",\"message\":\"another maintenance operation is running\",\"running_job\":\"$SLOW\"}" busy
api POST api/recovery/discard '{"candidate":"cand-1-0000aaaa.db"}'
want 409 "discard while busy"
api GET api/status
body_has "\"running_job\":\"$SLOW\",\"running_job_info\":{\"id\":\"$SLOW\"" "status running job"
t0=$(ms)
api POST "api/jobs/$SLOW/cancel"
want 200 cancel
body_has '"state":"running","started_at"' "cancel snapshot"
body_has '"progress":{"phase":"Cancelling","detail":"Stopping operation…","updated_at"' "cancel progress"
wait_job "$SLOW"
[ $(($(ms) - t0)) -lt 1500 ] || fail "cancel took $(($(ms) - t0)) ms (SIGTERM should end the CLI at once)"
[ "$(job_state)" = cancelled ] || fail "cancelled job: $(head -c 400 "$W/body")"
body_has '"error":{"error":"cancelled","message":"operation was cancelled"}' "cancelled error"
gone "$(cat "$W/slow.pid")" || fail "the cancelled CLI still runs"
no_children "after cancel"
i=0
until grep -qF "\"id\":\"$SLOW\",\"kind\":\"check\",\"state\":\"cancelled\"" "$W/sse"; do
  i=$((i + 1)); [ $i -le 100 ] || break; sleep 0.05
done
kill "$SSE_PID" 2>/dev/null || :
wait "$SSE_PID" 2>/dev/null || :
SSE_PID=
grep -qx 'retry: 2000' "$W/sse" && grep -qx 'event: idle' "$W/sse" || fail "event stream start: $(head -c 300 "$W/sse")"
grep -qF "data: {\"id\":\"$SLOW\",\"kind\":\"check\",\"state\":\"running\"" "$W/sse" &&
  grep -qF '"phase":"Scanning"' "$W/sse" &&
  grep -qF "data: {\"id\":\"$SLOW\",\"kind\":\"check\",\"state\":\"cancelled\"" "$W/sse" ||
  fail "event stream: $(cat "$W/sse")"
ok "slow job: progress lines, 409 busy, cancel (SIGTERM to the CLI group), events stream (idle, running, cancelled)"

# A cancel that arrives while the CLI is finishing a committed change must not hide the change:
# the CLI ignores SIGTERM and completes (exit 0, real result) after the cancel was accepted.
echo commit > "$W/fake.mode"
api POST api/check
want 202 "commit check"
LATE=$(str id)
i=0
until [ -s "$W/commit.pid" ]; do i=$((i + 1)); [ $i -le 100 ] || fail "fake CLI did not start"; sleep 0.05; done
api POST "api/jobs/$LATE/cancel"
want 200 "late cancel"
body_has '"phase":"Cancelling"' "late cancel progress"
touch "$W/commit.go"
wait_job "$LATE"
[ "$(job_state)" = succeeded ] || fail "a committed job was reported as $(job_state): $(head -c 400 "$W/body")"
body_has '"result":{"ok":true' "late cancel keeps the CLI result"
body_has '"phase":"Completed","detail":"Finished before the cancel took effect","percent":100' "late cancel progress"
body_lacks '"error":"cancelled"' "late cancel error"
gone "$(cat "$W/commit.pid")" || fail "the committing CLI still runs"
ok "cancel after the CLI committed: job succeeded with its result (not cancelled)"
echo slow > "$W/fake.mode"

rm -f "$W/slow.pid"
api POST api/check
SLOW2=$(str id)
i=0
until [ -s "$W/slow.pid" ]; do i=$((i + 1)); [ $i -le 100 ] || fail "fake CLI did not start"; sleep 0.05; done
stop TERM 1
gone "$(cat "$W/slow.pid")" || fail "the CLI survived the daemon shutdown"
grep -qF 'terminating the running maintenance job before exit' "$W/srv.err" || fail "shutdown message"
ok "SIGTERM with a running job: grace, cancel, CLI reaped, exit status 1"

rm -f "$W/slow.pid"
start "$FX" "$FAKE"
api GET "api/jobs/$SLOW2"
want 200 "job kept across restart"
[ "$(job_state)" = cancelled ] || fail "job cancelled at shutdown: $(head -c 300 "$W/body")"
api POST api/check
SLOW3=$(str id)
i=0
until [ -s "$W/slow.pid" ]; do i=$((i + 1)); [ $i -le 100 ] || fail "fake CLI did not start"; sleep 0.05; done
kill -KILL "$SRV_PID"
wait "$SRV_PID" 2>/dev/null || :
SRV_PID=
if [ "$nat_os" = Linux ]; then
  i=0
  until gone "$(cat "$W/slow.pid")"; do i=$((i + 1)); [ $i -le 100 ] || fail "CLI orphaned after SIGKILL"; sleep 0.05; done
else
  # macOS has no kernel PR_SET_PDEATHSIG; clean up the detached fake CLI child and still verify
  # jobs.json persistence and running -> interrupted recovery on restart.
  kill -KILL "$(cat "$W/slow.pid")" 2>/dev/null || :
fi
echo pass > "$W/fake.mode"
start "$FX" "$CLI"
api GET "api/jobs/$SLOW3"
[ "$(job_state)" = failed ] || fail "interrupted job: $(head -c 300 "$W/body")"
body_has '"error":{"error":"interrupted","message":"daemon restarted while operation was running"}' "interrupted"
api GET api/jobs
body_has "\"id\":\"$CHECK\"" "history persisted"
stop TERM 0
ok "SIGKILL takes the CLI with it; history persists in ROOT/native/jobs.json; running -> interrupted"

echo "admin.sh: all $PASS checks passed"

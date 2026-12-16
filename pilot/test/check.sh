#!/bin/sh
# Pilot checks for build/okdisk-insights against real scratch fixtures and fake CLIs.
#   sh pilot/test/check.sh ABS_PILOT_BIN ABS_OKDISKCTL ABS_WORK_PARENT
# Uses sh, curl (own loopback only, exact validated URLs, --globoff) and the real CLI. Everything
# is created under a fresh mktemp directory in ABS_WORK_PARENT, removed again on success.
set -eu
umask 077

[ $# -eq 3 ] || { echo "usage: check.sh ABS_PILOT_BIN ABS_OKDISKCTL ABS_WORK_PARENT" >&2; exit 2; }
BIN=$1 CLI=$2
mkdir -p "$3"
W=$(mktemp -d "$3/check.XXXXXX")
W=$(cd "$W" && pwd -P)
FIXTURE_SH=$(cd "$(dirname "$0")/.." && pwd -P)/fixture.sh
PASS=0 SRV_PID= URL=

cleanup() {
  rc=$?
  [ -z "$SRV_PID" ] || { kill -KILL "$SRV_PID" 2>/dev/null || :; wait "$SRV_PID" 2>/dev/null || :; }
  if [ "$rc" = 0 ]; then rm -rf "$W"; else echo "check.sh: FAILED (work dir kept: $W)" >&2; fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP

fail() { echo "FAIL: $*" >&2; exit 1; }
ok() { PASS=$((PASS + 1)); echo "ok $PASS - $*"; }

# norm: volatile filesystem counters of the stores' filesystem become 0.
norm() { sed -E 's/"(total|used|free|available)_bytes":[0-9]+/"\1_bytes":0/g'; }

# start_server ARGS...: start, read and validate the first stdout line into URL.
start_server() {
  : > "$W/srv.out"
  OKD_PILOT_CANARY=leak "$BIN" "$@" > "$W/srv.out" 2> "$W/srv.err" &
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
  port=${URL#http://127.0.0.1:}
  port=${port%/}
  [ "$port" -le 65535 ] || fail "bad port: $URL"
}

# stop_server [SIG]: signal (default TERM) and require exit 0 within 5 s.
stop_server() {
  sig=${1:-TERM}
  kill -"$sig" "$SRV_PID"
  i=0
  while kill -0 "$SRV_PID" 2>/dev/null; do
    i=$((i + 1))
    [ $i -le 100 ] || fail "server did not stop within 5 s"
    sleep 0.05
  done
  rc=0
  wait "$SRV_PID" || rc=$?
  SRV_PID=
  [ "$rc" = 0 ] || fail "server exit status $rc after SIG$sig"
}

# req PATH [CURL_OPTS...]: body in $W/body, status in $CODE (000 if no HTTP reply).
req() {
  p=$1
  shift
  CODE=$(curl -q --noproxy '127.0.0.1' --globoff --path-as-is -sS --max-time 30 -o "$W/body" \
    -w '%{http_code}' "$@" "$URL$p" 2>/dev/null) || CODE=000
}
ADMIN='X-OKDisk-Admin: 1'
# get PATH [CURL_OPTS...]: GET that must answer 200.
get() { p=$1; shift; req "$p" "$@"; [ "$CODE" = 200 ] || fail "GET /$p -> $CODE"; }
# get_insights [CURL_OPTS...]: GET /api/insights with the admin header into $W/body.
get_insights() { get api/insights -H "$ADMIN" "$@"; }
# refused CODE BODY PATH [CURL_OPTS...]: the request gets exactly that status and JSON body.
refused() {
  want=$1 wbody=$2 p=$3
  shift 3
  req "$p" "$@"
  [ "$CODE" = "$want" ] || fail "/$p $* -> $CODE, want $want"
  body_is "$wbody" "/$p $*"
}
body_is() { printf '%s' "$1" | cmp -s - "$W/body" || fail "$2: got $(head -c 600 "$W/body")"; }
body_has() { grep -qF -- "$1" "$W/body" || fail "$2: missing $1 in $(head -c 400 "$W/body")"; }
# expect_core: the body is exactly {"core":<CLI insights now>} up to volatile counters.
expect_core() {
  "$CLI" --state "$FX/state" insights > "$W/direct.json"
  { printf '{"core":'; tr -d '\n' < "$W/direct.json"; printf '}'; } | norm > "$W/want"
  norm < "$W/body" > "$W/got"
  cmp -s "$W/want" "$W/got" || fail "$1: response differs from the CLI (see $W/want, $W/got)"
}
no_children() {
  [ -z "$(ps -o pid= --ppid "$SRV_PID" 2>/dev/null)" ] || fail "$1: server has child processes left"
}
# snap: the fixture's names, types, sizes, inodes, modes, mtimes and ctimes, and file checksums.
snap() {
  (cd "$FX" && find . -exec stat -c '%n %F %s %i %a %.9Y %.9Z' {} + | sort && find . -type f -exec cksum {} + | sort)
}
# ms: monotonic-enough wall clock in milliseconds (GNU date).
ms() { echo $(($(date +%s%N) / 1000000)); }
# gone PID: not running (absent, or a killed zombie waiting for its new parent to reap it).
gone() { case $(ps -o stat= -p "$1" 2>/dev/null) in "" | Z*) return 0 ;; *) return 1 ;; esac; }

# ---- fixture.sh ---------------------------------------------------------------------------------
FX="$W/fx"
sh "$FIXTURE_SH" "$FX" "$CLI" > /dev/null
[ -f "$FX/.okdisk-insights-pilot" ] && [ -d "$FX/state" ] || fail "fixture layout"
ok "fixture.sh creates a fresh fixture with the real CLI"
for bad in "relative/root $CLI" "$FX $CLI" "$W/new relative/cli" "$W/sp\ ace $CLI" \
           "$W/missing/root $CLI" "$W/../x $CLI" "$W/x $W"; do
  eval "set -- $bad"
  if sh "$FIXTURE_SH" "$@" > /dev/null 2>&1; then fail "fixture.sh accepted: $bad"; fi
done
[ ! -e "$W/new" ] && [ ! -e "$W/x" ] && [ ! -e "$W/missing" ] || fail "fixture.sh left files behind"
ok "fixture.sh refuses existing, relative, odd or symlinked roots and non-executable CLIs"

# ---- startup refusals -----------------------------------------------------------------------------
mkdir -p "$W/plain/state"
mkdir -p "$W/badmarker/state" && printf 'nope\n' > "$W/badmarker/.okdisk-insights-pilot"
mkdir -p "$W/linkmarker/state" && ln -s "$FX/.okdisk-insights-pilot" "$W/linkmarker/.okdisk-insights-pilot"
mkdir -p "$W/linkstate" && cp "$FX/.okdisk-insights-pilot" "$W/linkstate/" && ln -s "$FX/state" "$W/linkstate/state"
mkdir -p "$W/openroot/state" && cp "$FX/.okdisk-insights-pilot" "$W/openroot/" && chmod 0770 "$W/openroot"
ln -s "$FX" "$W/linkroot"
mkdir -p "$W/openstate/state" && cp "$FX/.okdisk-insights-pilot" "$W/openstate/" && chmod 0770 "$W/openstate/state"
ln -s "$W" "$W/linkparent"
USAGE='usage: okdisk-insights'
BADCLI='--cli must be an absolute path to an executable file'
NOTCANON='fixture root is not a canonical path without symlinks'
# Each line: expected stderr text | arguments. Every start is bounded (5 s), must exit 2 with that
# reason on stderr and nothing on stdout (so it never printed a URL or listened).
while IFS='|' read -r reason args; do
  rc=0
  # shellcheck disable=SC2086
  timeout -s KILL 5 "$BIN" $args > "$W/refused.out" 2> "$W/refused.err" || rc=$?
  [ "$rc" = 2 ] && [ ! -s "$W/refused.out" ] || fail "startup with '$args' -> exit $rc, stdout $(cat "$W/refused.out")"
  grep -qF -- "$reason" "$W/refused.err" || fail "startup with '$args': want '$reason', got $(cat "$W/refused.err")"
done <<EOF
$USAGE|
$USAGE|--fixture $FX
$USAGE|--cli $CLI
--fixture must be a short absolute path|--fixture fx --cli $CLI
$BADCLI|--fixture $FX --cli okdiskctl
$BADCLI|--fixture $FX --cli $W
$BADCLI|--fixture $FX --cli $FX/.okdisk-insights-pilot
$USAGE|--fixture $FX --cli $CLI --cli $CLI
$USAGE|--fixture $FX --cli $CLI --cli-timeout-ms 0
$USAGE|--fixture $FX --cli $CLI --cli-timeout-ms 99999
$USAGE|--fixture $FX --cli $CLI --cli-timeout-ms 1x
$USAGE|--fixture $FX --cli $CLI --port 1
not a pilot fixture (missing marker)|--fixture $W/plain --cli $CLI
not a pilot fixture (bad marker)|--fixture $W/badmarker --cli $CLI
not a pilot fixture (missing marker)|--fixture $W/linkmarker --cli $CLI
fixture state is not a private directory|--fixture $W/linkstate --cli $CLI
fixture state is not a private directory|--fixture $W/openstate --cli $CLI
fixture root is not a private directory|--fixture $W/openroot --cli $CLI
$NOTCANON|--fixture $W/linkroot --cli $CLI
$NOTCANON|--fixture $W/linkparent/fx --cli $CLI
$NOTCANON|--fixture $FX/ --cli $CLI
$NOTCANON|--fixture $FX/state/.. --cli $CLI
EOF
ok "refuses bad arguments, non-pilot state, symlinked (also via a parent) or shared fixtures, with the reason, within 5 s"

# ---- real CLI -------------------------------------------------------------------------------------
start_server --fixture "$FX" --cli "$CLI"
ok "prints $URL first and listens on loopback"

get ""
body_has "OKDisk Insights" "index"
body_has 'Content-Security-Policy' "index CSP"
for a in index.html app.js app.css ok/ok.js ok/ok.css; do get "$a"; done
APPJS="$(dirname "$0")/../insights/web/app.js"
grep -n 'innerHTML\|outerHTML\|insertAdjacentHTML\|document\.write\|eval(' "$APPJS" &&
  fail "app.js uses an HTML-parsing or eval API"
grep -qF 'headers: { "X-OKDisk-Admin": "1" }' "$APPJS" || fail "app.js client does not send X-OKDisk-Admin: 1"
refused 404 '{"error":"not_found","message":"not_found"}' nope.js
ok "serves the embedded UI with the SDK ok.js / ok.css (no HTML-string APIs; client sends the admin header)"

get_insights
case $(head -c 40 "$W/body") in '{"core":{"ok":true,"initialized":true,'*) ;; *) fail "envelope: $(head -c 200 "$W/body")" ;; esac
expect_core "initial"
body_has '"total_live_files":13' "fixture file count"
body_has '"name":"empty"' "empty dir"
ok "GET /api/insights is {\"core\": okdiskctl insights} (byte-identical up to fs counters)"

# Request checks of linux/server/admin.go (checkHostOrigin, checkAdminHeader); repeats are refused.
NOADMIN='{"error":"admin_header_required","message":"API requests must send the header '\''X-OKDisk-Admin: 1'\''"}'
XSITE='{"error":"cross_site_request","message":"cross_site_request"}'
port=${URL#http://127.0.0.1:}; port=${port%/}
refused 403 "$NOADMIN" api/insights
refused 403 "$NOADMIN" api/insights -H 'X-OKDisk-Admin: 0'
refused 403 "$NOADMIN" api/insights -H 'X-OKDisk-Admin;'
refused 403 "$NOADMIN" api/insights -H "$ADMIN" -H "$ADMIN"
req api/insights -I; [ "$CODE" = 403 ] || fail "HEAD without admin header -> $CODE"
get api/insights -H 'X-OKDisk-Admin:   1  '
for site in cross-site same-site Same-Origin 'none, same-origin'; do
  refused 403 "$XSITE" api/insights -H "$ADMIN" -H "Sec-Fetch-Site: $site"
  refused 403 "$XSITE" "" -H "Sec-Fetch-Site: $site"
done
refused 403 "$XSITE" api/insights -H "$ADMIN" -H 'Sec-Fetch-Site: none' -H 'Sec-Fetch-Site: none'
refused 403 "$XSITE" app.js -H 'Sec-Fetch-Site: same-origin' -H 'Sec-Fetch-Site: same-origin'
for site in none same-origin; do get_insights -H "Sec-Fetch-Site: $site"; get app.js -H "Sec-Fetch-Site: $site"; done
get_insights -H 'Sec-Fetch-Site;'
expect_core "allowed Sec-Fetch-Site"
# Host and Origin are enforced by the OkCore host itself (before any handler).
FORBIDDEN='{"error":"forbidden"}'
refused 403 "$FORBIDDEN" api/insights -H "$ADMIN" -H "Host: attacker.example:$port"
refused 403 "$FORBIDDEN" "" -H "Host: 127.0.0.1:1$port"
refused 403 "$FORBIDDEN" api/insights -H "$ADMIN" -H 'Origin: http://attacker.example'
get_insights -H "Host: localhost:$port" -H "Origin: http://localhost:$port"
get_insights -H "Origin: http://127.0.0.1:$port"
ok "403 without X-OKDisk-Admin: 1 or with a cross-site or repeated Sec-Fetch-Site; host refuses bad Host/Origin"

docs=$(sed -n 's/.*"id":"\([0-9a-f]\{32\}\)","name":"docs","replicas":2,"state".*/\1/p' "$W/body" | head -n 1)
music=$(sed -n 's/.*"id":"\([0-9a-f]\{32\}\)","name":"music","replicas":1,"state".*/\1/p' "$W/body" | head -n 1)
[ ${#docs} = 32 ] && [ ${#music} = 32 ] || fail "docs/music dir ids not found"
head -c 300000 /dev/zero > "$W/fresh.bin"
"$CLI" --state "$FX/state" put "$docs" fresh/new-file.bin "$W/fresh.bin" > /dev/null
get_insights
body_has '"path":"fresh/new-file.bin"' "new file"
body_has '"total_live_files":14' "new count"
expect_core "after put"
"$CLI" --state "$FX/state" delete "$docs" fresh/new-file.bin > /dev/null
get_insights
grep -qF '"total_live_files":13' "$W/body" && ! grep -qF 'fresh/new-file.bin' "$W/body" || fail "delete not reflected"
expect_core "after delete"
ok "each request runs the CLI: a put and a delete show up at once"

SNAP1=$(snap)
get 'api/insights?state=/etc&cli=/bin/sh&fixture=/' -H "$ADMIN"
expect_core "query ignored"
req api/insights -H "$ADMIN" -X POST; [ "$CODE" = 405 ] || fail "POST -> $CODE"
req api/insights/ -H "$ADMIN"; [ "$CODE" = 404 ] || fail "trailing slash -> $CODE"
req api/../api/insights -H "$ADMIN"; [ "$CODE" != 200 ] || fail "dot segments served"
req api/Insights -H "$ADMIN"; [ "$CODE" = 404 ] || fail "case -> $CODE"
req api/insights -H "$ADMIN" -I; [ "$CODE" = 200 ] && ! grep -q "{" "$W/body" || fail "HEAD -> $CODE"
[ "$SNAP1" = "$(snap)" ] || fail "requests changed the fixture"
ok "nothing from the request reaches the CLI; other methods and paths are refused; fixture unchanged"

# Long paths (4 x 240-byte components) make the real reply larger than OK_MAX_BODY (16 KiB).
seg=$(head -c 240 /dev/zero | tr '\0' 'l')
printf 'long\n' > "$W/long.bin"
i=0
while [ $i -lt 20 ]; do
  "$CLI" --state "$FX/state" put "$music" "$seg/$seg/$seg/$seg-$i" "$W/long.bin" > /dev/null
  i=$((i + 1))
done
SNAP2=$(snap)
get_insights
expect_core "large reply"
size=$(wc -c < "$W/body")
[ "$size" -gt 16384 ] || fail "large reply is only $size bytes"
cp "$W/want" "$W/want.large"
ok "real CLI reply of $size bytes (> 16 KiB) is passed through intact"

i=0; pids=
while [ $i -lt 8 ]; do
  curl -q --noproxy '127.0.0.1' --globoff -sS --max-time 30 -H "$ADMIN" -o "$W/par.$i" "${URL}api/insights" &
  pids="$pids $!"
  i=$((i + 1))
done
for p in $pids; do wait "$p" || fail "parallel request failed"; done
i=0
while [ $i -lt 8 ]; do
  norm < "$W/par.$i" | cmp -s "$W/want.large" - || fail "parallel body $i differs from the CLI"
  i=$((i + 1))
done
no_children "after parallel requests"
[ "$SNAP2" = "$(snap)" ] || fail "parallel requests changed the fixture"
ok "8 parallel large requests on 4 workers all match the CLI, no child left behind, fixture unchanged"

mv "$FX/.okdisk-insights-pilot" "$W/marker.away"
get_insights
body_has '{"core_error":{"error":"fixture_invalid",' "marker removed"
mv "$W/marker.away" "$FX/.okdisk-insights-pilot"
get_insights
expect_core "marker back"
ok "the fixture is re-checked on every request"

REPLACED='"fixture was replaced after startup: '
mv "$FX/state" "$W/state.away" && mkdir "$FX/state"
get_insights; body_has "$REPLACED" "state swapped for a new directory"
[ -z "$(ls -A "$FX/state")" ] || fail "the CLI ran against the swapped-in state"
rmdir "$FX/state" && ln -s "$W/state.away" "$FX/state"
get_insights; body_has '"fixture state is not a private directory' "state swapped for a symlink"
rm "$FX/state" && mv "$W/state.away" "$FX/state"
mv "$FX" "$W/fx.away" && mkdir -p "$FX/state" && cp "$W/fx.away/.okdisk-insights-pilot" "$FX/"
get_insights; body_has "$REPLACED" "root swapped for a copy"
[ -z "$(ls -A "$FX/state")" ] || fail "the CLI ran against the swapped-in root"
rm -rf "$FX" && ln -s "$W/fx.away" "$FX"
get_insights; body_has '"fixture root is not a canonical path without symlinks' "root swapped for a symlink"
rm "$FX" && mv "$W/fx.away" "$FX"
get_insights
expect_core "originals back"
ok "a state or root swapped after startup (new directory or symlink to the original) is refused, never read"

stop_server INT
ok "SIGINT stops the server cleanly (exit 0)"

# ---- fake CLIs: every failure path of the envelope ------------------------------------------------
FAKE="$W/fake-cli"
cat > "$FAKE" <<EOF
#!/bin/sh
W='$W'
EOF
cat >> "$FAKE" <<'EOF'
mode=$(cat "$W/mode")
case $mode in
  record)
    printf '%s\n' "$@" > "$W/argv.txt"; env > "$W/env.txt"; ls -l /proc/$$/fd > "$W/fds.txt" 2>&1
    printf '{"ok":true,"initialized":false,"stores":[],"dirs":[],"largest_files":[],"warnings":[]}\n' ;;
  error) printf '{"ok":false,"error":"locked","message":"state is <locked>","warnings":[]}\n'; exit 3 ;;
  stderr) echo "boom: disk on fire" >&2; exit 1 ;;
  garbage) echo "not json" ;;
  trailing) printf '{"ok":true}\n{"ok":true}\n' ;;
  okerror) printf '{"ok":true,"error":"busy","message":"m"}\n' ;;
  signal) kill -KILL $$ ;;
  slow) echo $$ > "$W/slow.pid"; sleep 30 & echo $! > "$W/slow.child"; wait ;;
  huge) echo $$ > "$W/huge.pid"; head -c 3000000 /dev/zero | tr '\0' a; sleep 30 ;;
  exact) n=$(cat "$W/size"); printf '{"p":"'; head -c $((n - 8)) /dev/zero | tr '\0' a; printf '"}' ;;
  exacterr) n=$(cat "$W/size"); printf '{"error":"'; head -c $((n - 12)) /dev/zero | tr '\0' a; printf '"}' ;;
  closed) printf 'x'; exec >&- 2>&-; sleep 0.3; exit 5 ;;
  closedhang) echo $$ > "$W/hang.pid"; exec sleep 30 >&- 2>&- ;;
  hang) echo $$ > "$W/hang.pid"; exec sleep 30 ;;
  noisy) head -c 100000 /dev/zero | tr '\0' e >&2; printf '\377<b>&\nTAIL-MARK\n' >&2; exit 4 ;;
  *) exit 99 ;;
esac
EOF
chmod 0700 "$FAKE"
start_server --fixture "$FX" --cli "$FAKE" --cli-timeout-ms 1500

echo record > "$W/mode"; get_insights
body_is '{"core":{"ok":true,"initialized":false,"stores":[],"dirs":[],"largest_files":[],"warnings":[]}}' "record"
printf -- '--state\n%s/state\ninsights\n' "$FX" | cmp -s - "$W/argv.txt" || fail "argv: $(cat "$W/argv.txt")"
grep -qx 'PATH=/usr/bin:/bin' "$W/env.txt" && ! grep -q CANARY "$W/env.txt" || fail "env: $(cat "$W/env.txt")"
! grep -q 'socket:' "$W/fds.txt" || fail "CLI inherited a socket: $(cat "$W/fds.txt")"
ok "argv is exactly --state ROOT/state insights; minimal env; no inherited sockets"

echo error > "$W/mode"; get_insights
body_is '{"core_error":{"ok":false,"error":"locked","message":"state is <locked>","warnings":[]}}' "error"
echo okerror > "$W/mode"; get_insights
body_is '{"core_error":{"ok":true,"error":"busy","message":"m"}}' "error with exit 0"
echo stderr > "$W/mode"; get_insights
body_is '{"core_error":{"error":"cli_failed","exit_code":1,"message":"boom: disk on fire"}}' "stderr"
echo signal > "$W/mode"; get_insights
body_is '{"core_error":{"error":"cli_failed","exit_code":-9,"message":""}}' "signal"
echo garbage > "$W/mode"; get_insights
body_is '{"core_error":{"error":"cli_bad_output","message":"CLI did not print a JSON object"}}' "garbage"
echo trailing > "$W/mode"; get_insights
body_is '{"core_error":{"error":"cli_bad_output","message":"CLI did not print a JSON object"}}' "trailing"
echo noisy > "$W/mode"; get_insights
body_has '"exit_code":4' "noisy exit"
body_has "?\\u003cb\\u003e\\u0026\\nTAIL-MARK\"}}" "noisy tail (sanitized, escaped)"
[ "$(wc -c < "$W/body")" -lt 700 ] || fail "noisy message not bounded"
ok "core_error envelopes: CLI payload, cli_failed (exit/signal, bounded escaped stderr), cli_bad_output"

# execve failure in the forked child comes back over the close-on-exec errno pipe; nothing is left.
cp "$FAKE" "$W/fake.bak"
printf '#!/nonexistent/interpreter\n' > "$FAKE"
get_insights
body_is '{"core_error":{"error":"cli_unavailable","message":"cannot run okdiskctl insights (errno 2)"}}' "exec failure"
no_children "after exec failure"
cat "$W/fake.bak" > "$FAKE"
echo error > "$W/mode"; get_insights; body_has '"error":"locked"' "after exec failure"
ok "execve failure is cli_unavailable with its errno, the child reaped"

echo slow > "$W/mode"; t0=$(date +%s); get_insights; t1=$(date +%s)
body_is '{"core_error":{"error":"timeout","message":"okdiskctl insights timed out"}}' "timeout"
[ $((t1 - t0)) -le 4 ] || fail "timeout took $((t1 - t0)) s"
gone "$(cat "$W/slow.pid")" && gone "$(cat "$W/slow.child")" || fail "timed-out CLI or its child still running"
ok "a hung CLI (and the child holding its pipe) is killed and reaped at the deadline"

echo huge > "$W/mode"; get_insights
body_is '{"core_error":{"error":"cli_output_too_large","message":"CLI output exceeded the limit"}}' "huge"
gone "$(cat "$W/huge.pid")" || fail "oversized CLI still running"
no_children "after failures"
ok "oversized output is cut off, the CLI killed and reaped"

# The reply limit is OK_MAX_BYTES (2 MiB) including the 9-byte {"core":...} envelope.
echo exact > "$W/mode"; echo 2097143 > "$W/size"; get_insights
[ "$(wc -c < "$W/body")" = 2097152 ] || fail "2 MiB reply is $(wc -c < "$W/body") bytes"
case $(head -c 14 "$W/body") in '{"core":{"p":"') ;; *) fail "2 MiB reply: $(head -c 40 "$W/body")" ;; esac
echo 2097144 > "$W/size"; get_insights
body_is '{"core_error":{"error":"cli_output_too_large","message":"CLI output exceeded the limit"}}' "2 MiB + 1"
# An error payload goes into the longer {"core_error":...} envelope (15 bytes): it must fit too.
echo exacterr > "$W/mode"; echo 2097137 > "$W/size"; get_insights
[ "$(wc -c < "$W/body")" = 2097152 ] || fail "2 MiB error reply is $(wc -c < "$W/body") bytes"
case $(head -c 25 "$W/body") in '{"core_error":{"error":"a') ;; *) fail "2 MiB error reply: $(head -c 40 "$W/body")" ;; esac
for size in 2097138 2097143; do
  echo "$size" > "$W/size"; get_insights
  body_is '{"core_error":{"error":"cli_output_too_large","message":"CLI output exceeded the limit"}}' "error payload $size"
done
ok "a reply of exactly OK_MAX_BYTES is served (core and core_error); one byte more is cli_output_too_large"

# Pipes closed before the exit: the real exit status is waited for (not a guess, not the deadline).
echo closed > "$W/mode"; t0=$(ms); get_insights; t1=$(ms)
body_is '{"core_error":{"error":"cli_failed","exit_code":5,"message":""}}' "closed pipes, late exit"
[ $((t1 - t0)) -ge 300 ] && [ $((t1 - t0)) -lt 1200 ] || fail "closed-pipe CLI took $((t1 - t0)) ms"
# ... and a CLI that closed its pipes and hangs still hits the deadline (1500 ms) and is reaped.
rm -f "$W/hang.pid"; echo closedhang > "$W/mode"; t0=$(ms); get_insights; t1=$(ms)
body_is '{"core_error":{"error":"timeout","message":"okdiskctl insights timed out"}}' "closed pipes, hang"
[ $((t1 - t0)) -ge 1450 ] && [ $((t1 - t0)) -lt 3000 ] || fail "closed-pipe hang took $((t1 - t0)) ms"
gone "$(cat "$W/hang.pid")" || fail "closed-pipe hung CLI still running"
no_children "after closed-pipe CLIs"
ok "pipes closed before exit: waits for the exit (status 5 after 300 ms), or kills and reaps at the deadline"

# slow_request: start a request whose CLI hangs, return once the CLI is running.
slow_request() {
  rm -f "$W/slow.pid" "$W/slow.child"
  echo slow > "$W/mode"
  curl -q --noproxy '127.0.0.1' --globoff -sS --max-time 30 -H "$ADMIN" -o "$W/slow.body" \
    "${URL}api/insights" 2>/dev/null &
  SLOW_CURL=$!
  i=0
  until [ -s "$W/slow.pid" ] && [ -s "$W/slow.child" ]; do
    i=$((i + 1)); [ $i -le 100 ] || fail "slow CLI did not start"; sleep 0.02
  done
  echo record > "$W/mode"
}
slow_request
get_insights --max-time 1
get app.js --max-time 1
wait "$SLOW_CURL" || fail "slow request failed"
cp "$W/slow.body" "$W/body"
body_is '{"core_error":{"error":"timeout","message":"okdiskctl insights timed out"}}' "slow next to fast"
ok "a hung CLI holds one worker only: other API and asset requests answer within 1 s"

echo record > "$W/mode"; get_insights
slow_request
stop_server TERM
wait "$SLOW_CURL" || :
gone "$(cat "$W/slow.pid")" && gone "$(cat "$W/slow.child")" || fail "CLI left running after shutdown"
ok "SIGTERM during a hung CLI: the handler hits its deadline, the CLI is reaped, exit 0"

# Parent death (Linux PR_SET_PDEATHSIG): SIGKILL of the server takes the running CLI with it.
start_server --fixture "$FX" --cli "$FAKE" --cli-timeout-ms 20000
rm -f "$W/hang.pid"; echo hang > "$W/mode"
curl -q --noproxy '127.0.0.1' --globoff -sS --max-time 30 -H "$ADMIN" -o /dev/null "${URL}api/insights" 2>/dev/null &
HANG_CURL=$!
i=0
until [ -s "$W/hang.pid" ]; do i=$((i + 1)); [ $i -le 100 ] || fail "hang CLI did not start"; sleep 0.02; done
hang=$(cat "$W/hang.pid")
kill -KILL "$SRV_PID"; wait "$SRV_PID" 2>/dev/null || :; SRV_PID=
wait "$HANG_CURL" 2>/dev/null || :
i=0
until gone "$hang"; do i=$((i + 1)); [ $i -le 100 ] || fail "CLI $hang outlived the SIGKILLed server"; sleep 0.02; done
ok "SIGKILL of the server: the running CLI gets SIGKILL too (no orphan)"

echo "check.sh: all $PASS checks passed"

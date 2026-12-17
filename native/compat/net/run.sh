#!/bin/sh
# native/compat/net/run.sh - checks of the net_* modules (user listener, network share, ACL,
# service.json). Run from the repository root:  sh native/compat/net/run.sh
#
#   1. Go compatibility: net_unit prints every case of cases.txt; the output must equal golden.txt
#      (made from the real Go code by golden.sh; Go is not needed here).
#   2. Share authorisation matrix with in-process peers (net_unit authorize).
#   3. Lifecycle over HTTP against net_harness: scratch service directories under build/, every
#      listener on 127.0.0.1 only (numeric, ports picked free at run time); no user data, no
#      network access, nothing outside build/net-compat is written.
#
# SDK: NATIVE_SDK, else OKCORE_SDK, else third_party/okcore/<os>-<arch>. ASAN=0 builds without sanitizers.
# NET_CFLAGS adds compiler flags.
set -u
ROOT=$(pwd)
[ -f native/net_service.c ] || { echo "run.sh: run from the repository root" >&2; exit 2; }
case "$(uname -s) $(uname -m)" in
  "Darwin arm64")  PLAT_ID=darwin-arm64 ;;
  "Darwin x86_64") PLAT_ID=darwin-x86_64 ;;
  "Linux x86_64")  PLAT_ID=linux-x86_64 ;;
  "Linux aarch64") PLAT_ID=linux-aarch64 ;;
  *) PLAT_ID= ;;
esac
if [ -n "${NATIVE_SDK:-}" ]; then
  SDK=$NATIVE_SDK
elif [ -n "${OKCORE_SDK:-}" ]; then
  SDK=$OKCORE_SDK
elif [ -n "$PLAT_ID" ]; then
  SDK=$ROOT/third_party/okcore/$PLAT_ID
else
  echo "run.sh: unsupported host platform '$(uname -s) $(uname -m)' for bundled OkCore 0.4.2 SDK (supported: darwin-arm64, darwin-x86_64, linux-x86_64, linux-aarch64); set NATIVE_SDK=/abs/path or OKCORE_SDK=/abs/path" >&2
  exit 2
fi
[ -f "$SDK/include/ok/ok.h" ] || { echo "run.sh: no OkCore 0.4.2 SDK at $SDK (set NATIVE_SDK=/abs/path or OKCORE_SDK=/abs/path)" >&2; exit 2; }
OUT=$ROOT/build/net-compat
mkdir -p "$OUT"
SAN="-fsanitize=address,undefined -fno-omit-frame-pointer"
[ "${ASAN:-1}" = 0 ] && SAN=
if [ "$(uname -s)" = Darwin ]; then
  PLAT="-D_DARWIN_C_SOURCE"
  fmode() { stat -f %Lp "$1"; }
else
  PLAT="-D_GNU_SOURCE -Wno-format-truncation"
  fmode() { stat -c %a "$1"; }
fi
CFL="-std=c11 $PLAT -O1 -g -Wall -Wextra -Wpedantic -Wshadow -Werror -pthread $SAN -I$SDK/include -Inative -Ilinux/include ${NET_CFLAGS:-}"
SRC="native/net_acl.c native/net_config.c native/net_json.c native/net_service.c native/common.c native/existing.c"
# shellcheck disable=SC2086
cc $CFL native/compat/net/net_unit.c $SRC "$SDK/lib/libokcore.a" -o "$OUT/net_unit" || exit 1
# shellcheck disable=SC2086
cc $CFL native/compat/net/net_harness.c $SRC "$SDK/lib/libokcore.a" -o "$OUT/net_harness" || exit 1
PASS=0
FAIL=0
ok() { PASS=$((PASS + 1)); }
bad() { FAIL=$((FAIL + 1)); echo "FAIL: $*"; }
check() { # check DESCRIPTION COMMAND...
    d=$1
    shift
    if "$@"; then ok; else bad "$d"; fi
}

# 1. golden
"$OUT/net_unit" golden < native/compat/net/cases.txt > "$OUT/golden.c.txt" 2> "$OUT/golden.c.err"
if cmp -s native/compat/net/golden.txt "$OUT/golden.c.txt"; then ok; else
    bad "golden: C output differs from Go"
    diff native/compat/net/golden.txt "$OUT/golden.c.txt" | head -20
fi
# 2. authorisation matrix
A=$(mktemp -d "$OUT/auth.XXXXXX")
if "$OUT/net_unit" authorize "$A" "$("$OUT/net_harness" --free-port)" > "$OUT/authorize.log" 2>&1; then ok; else
    bad "authorize matrix"
    grep FAIL "$OUT/authorize.log"
fi
rm -rf "$A"

# 3. lifecycle
CAPS=$("$OUT/net_harness" --caps)
T=$(mktemp -d "$OUT/run.XXXXXX")
SVC=$T/service
mkdir -m 700 "$SVC"
MARK=$T/writable
HPID=
URL=
start() { # net_harness on $SVC; sets HPID and URL
    rm -f "$T/out"
    "$OUT/net_harness" --service-dir "$SVC" --marker "$MARK" > "$T/out" 2>> "$T/err" &
    HPID=$!
    i=0
    while [ $i -lt 100 ] && ! [ -s "$T/out" ]; do sleep 0.05; i=$((i + 1)); done
    URL=$(head -n1 "$T/out")
    [ -n "$URL" ]
}
stop() {
    [ -n "$HPID" ] || return 0
    kill -TERM "$HPID" 2> /dev/null
    wait "$HPID"
    rc=$?
    HPID=
    return $rc
}
trap 'stop; [ "${KEEP:-0}" = 1 ] || rm -rf "$T"' EXIT INT TERM
ADM="X-OKDisk-Admin: 1"
api() { # api METHOD PATH [JSON] -> body in $T/body, status in $T/code
    if [ $# -ge 3 ]; then
        curl -sS -o "$T/body" -w '%{http_code}' -X "$1" -H "$ADM" -H 'Content-Type: application/json' --data-binary "$3" "${URL%/}$2" > "$T/code"
    else
        curl -sS -o "$T/body" -w '%{http_code}' -X "$1" -H "$ADM" "${URL%/}$2" > "$T/code"
    fi
}
code() { [ "$(cat "$T/code")" = "$1" ]; }
has() { grep -qF -- "$1" "$T/body"; }
port_req() { # port_req PORT METHOD PATH [curl args...] -> $T/body, $T/code (000 = no connection)
    p=$1 m=$2 u=$3
    shift 3
    curl -sS -o "$T/body" -w '%{http_code}' -X "$m" "$@" "http://127.0.0.1:$p$u" > "$T/code" 2> /dev/null || true
}
fp() { "$OUT/net_harness" --free-port; }

P1=$(fp)
P2=$(fp)
while [ "$P2" = "$P1" ]; do P2=$(fp); done
P3=$(fp)
while [ "$P3" = "$P1" ] || [ "$P3" = "$P2" ]; do P3=$(fp); done

check "harness starts on an empty service dir" start
api GET /api/listener
check "listener view defaults" sh -c "grep -qF '{\"config\":{\"enabled\":false,\"host\":\"127.0.0.1\",\"port\":8771,\"max_upload_bytes\":1073741824,\"allowed_hosts\":[]},\"migration_error\":null,\"notice\":null,\"status\":{\"error\":null,\"running\":false}}' '$T/body'"
api GET /api/share
check "share view defaults" sh -c "grep -qF '{\"config\":{\"enabled\":false,\"host\":\"127.0.0.1\",\"port\":8773,\"writable\":false,\"backend\":\"native\"},\"status\":{\"backend\":null,\"error\":null,\"running\":false}}' '$T/body'"
check "no service.json written for defaults (Go)" test ! -e "$SVC/service.json"
api POST /api/listener '{}'
check "POST /api/listener is 404" code 404
api PUT /api/listener '{"enabled":true,"host":"0.0.0.0","port":'"$P1"'}'
check "wildcard user listener refused" sh -c "[ \"\$(cat '$T/code')\" = 400 ] && grep -q '\"error\":\"invalid_argument\"' '$T/body' && grep -q wildcard '$T/body'"
api PUT /api/share '{"enabled":true,"host":"::","port":'"$P3"'}'
check "wildcard share refused (Go message)" has "wildcard bind is not allowed for the network share"
ADMIN_PORT=${URL##*:}
ADMIN_PORT=${ADMIN_PORT%/}
api PUT /api/listener '{"enabled":true,"host":"127.0.0.1","port":'"$ADMIN_PORT"'}'
check "admin port collision" has "port collides with the admin listener"
api PUT /api/listener '{"enabled":true,"nope":1}'
check "unknown field" has '"message":"unknown field: nope"'
curl -sS -o "$T/body" -w '%{http_code}' -X PUT -H "$ADM" --data-binary '{}' "${URL%/}/api/listener" > "$T/code"
check "PUT without JSON content type is 415" code 415
api PUT /api/listener '[1]'
check "non-object body is 400 invalid_json" sh -c "grep -q invalid_json '$T/body'"
check "nothing persisted by refused changes" test ! -e "$SVC/service.json"

api PUT /api/listener '{"enabled":true,"host":"127.0.0.1","port":'"$P1"',"max_upload_bytes":5000}'
check "enable user listener" sh -c "grep -qF '\"status\":{\"error\":null,\"host\":\"127.0.0.1\",\"port\":$P1,\"running\":true}' '$T/body'"
check "service.json persisted 0600" sh -c "m=\$(if [ \"\$(uname -s)\" = Darwin ]; then stat -f %Lp '$SVC/service.json'; else stat -c %a '$SVC/service.json'; fi); [ \"\$m\" = 600 ] && grep -q '\"port\": $P1' '$SVC/service.json' && grep -q '\"version\": 2' '$SVC/service.json'"
port_req "$P1" GET /v1/dirs
check "user listener reaches the user hook" sh -c "grep -q '\"hook\":\"user\"' '$T/body' && grep -q '\"max_upload\":5000' '$T/body'"
port_req "$P1" GET /
check "admin UI never on the user port (/)" sh -c "[ \"\$(cat '$T/code')\" = 404 ] && ! grep -q ADMIN-UI '$T/body'"
port_req "$P1" GET /static/app.js
check "no UI assets on the user port" code 404
port_req "$P1" GET /api/status -H "$ADM"
check "no admin API on the user port" sh -c "[ \"\$(cat '$T/code')\" = 404 ] && grep -q not_found '$T/body'"
port_req "$P1" GET /api/listener -H "$ADM"
check "no listener control on the user port" code 404
port_req "$P1" GET /admin/bin -H "$ADM"
check "no bin on the user port" code 404
port_req "$P1" OPTIONS /v1/dirs
check "OPTIONS is 405 on the user port" code 405
port_req "$P1" GET /v1/dirs -H "Origin: http://127.0.0.1:$P1"
# OK_SERVICE_FILES: the host refuses any Origin / Sec-Fetch-* with 403 before the handler (its own
# JSON error, not Go's origin_not_allowed / cross_site_request body); the hook never runs
check "Origin refused on the user port (host, OK_SERVICE_FILES)" sh -c "[ \"\$(cat '$T/code')\" = 403 ] && ! grep -q '\"hook\"' '$T/body'"
port_req "$P1" GET /v1/dirs -H "Sec-Fetch-Site: cross-site"
check "cross-site refused on the user port (host, OK_SERVICE_FILES)" sh -c "[ \"\$(cat '$T/code')\" = 403 ] && ! grep -q '\"hook\"' '$T/body'"
port_req "$P1" GET /v1/dirs -H "Sec-Fetch-Site: same-origin"
check "any Sec-Fetch-* header refused on the user port (host)" sh -c "[ \"\$(cat '$T/code')\" = 403 ] && ! grep -q '\"hook\"' '$T/body'"
port_req "$P1" POST /v1/dirs -H "Transfer-Encoding: chunked" --data-binary x
check "Transfer-Encoding refused on the user port" code 411
port_req "$P1" GET /v1/dirs -H "Host: localhost:$P1"
check "localhost Host accepted" sh -c "grep -q '\"hook\":\"user\"' '$T/body'"

curl -sS -o "$T/uslow.body" -w '%{http_code}' "http://127.0.0.1:$P1/v1/slow" > "$T/uslow.code" 2> /dev/null &
USLOW=$!
sleep 0.4
api PUT /api/listener '{"enabled":true,"host":"127.0.0.1","port":'"$P1"',"max_upload_bytes":2147483648}'
check "same-address max_upload_bytes raise succeeds without rebind" sh -c "grep -qF '\"running\":true' '$T/body' && grep -qF '\"max_upload_bytes\":2147483648' '$T/body'"
wait $USLOW
check "in-flight user request survives same-address max_upload_bytes change" sh -c "[ \"\$(cat '$T/uslow.code')\" = 200 ] && grep -q '\"max_upload\":5000' '$T/uslow.body' && grep -q '\"recheck\":0' '$T/uslow.body'"
port_req "$P1" GET /v1/dirs
check "subsequent user request sees new max_upload_bytes" sh -c "grep -q '\"max_upload\":2147483648' '$T/body'"

api PUT /api/listener '{"enabled":true,"host":"127.0.0.1","port":'"$P1"',"allowed_hosts":["LocalHost"]}'
check "same-address reconfigure keeps running" sh -c "grep -qF '\"running\":true' '$T/body' && grep -qF '\"allowed_hosts\":[\"localhost\"]' '$T/body'"
port_req "$P1" GET /v1/dirs
check "allowed_hosts enforced (421 bad_host)" sh -c "[ \"\$(cat '$T/code')\" = 421 ] && grep -q bad_host '$T/body'"
port_req "$P1" GET /v1/dirs -H "Host: localhost:$P1"
check "allowed host passes, new limit live" sh -c "grep -q '\"max_upload\":1073741824' '$T/body'"
api PUT /api/listener '{"enabled":true,"host":"127.0.0.1","port":'"$P2"'}'
check "move to another port" sh -c "grep -qF '\"port\":$P2,\"running\":true' '$T/body'"
port_req "$P1" GET /v1/dirs
check "old port closed after the move" code 000
port_req "$P2" GET /v1/dirs
check "new port serves" sh -c "grep -q '\"hook\":\"user\"' '$T/body'"
# 192.0.2.10 (TEST-NET-1) is not an address of this host: bind(2) fails, nothing is contacted.
api PUT /api/listener '{"enabled":true,"host":"192.0.2.10","port":'"$P1"'}'
check "address not on this host: bind_failed (bind_ipv4, EADDRNOTAVAIL)" sh -c "grep -q '\"error\":\"bind_failed\"' '$T/body' && grep -q 'cannot bind 192.0.2.10' '$T/body'"
api PUT /api/listener '{"enabled":true,"host":"::1","port":'"$P1"'}'
check "IPv6 refused (bind_ipv4 only)" sh -c "grep -q bind_failed '$T/body'"
api GET /api/listener
check "failed changes keep the running listener" sh -c "grep -qF '\"port\":$P2,\"running\":true' '$T/body'"

# share
api PUT /api/share '{"enabled":true,"host":"127.0.0.1","port":'"$P3"'}'
check "enable share (read-only)" sh -c "grep -qF '\"status\":{\"acl_rules\":0,\"backend\":\"native\",\"error\":null,\"host\":\"127.0.0.1\",\"port\":$P3,\"running\":true,\"writable\":false}' '$T/body'"
api PUT /api/listener '{"enabled":true,"host":"127.0.0.1","port":'"$P3"'}'
check "bind_failed on a port in use; listener kept" sh -c "grep -q bind_failed '$T/body'"
port_req "$P3" PROPFIND /photos/
check "share hook serves the share root namespace" sh -c "grep -q '\"top\":\"photos\"' '$T/body' && grep -q '\"access\":\"ro\"' '$T/body' && grep -q '\"loopback_only\":1' '$T/body'"
port_req "$P3" GET /
check "admin UI never on the share port" sh -c "! grep -q ADMIN-UI '$T/body' && grep -q '\"hook\":\"share\"' '$T/body'"
port_req "$P3" PUT /photos/a.txt --data-binary x
check "read-only share: mutation 405" code 405
port_req "$P3" GET /photos/ -H "Origin: http://127.0.0.1:$P3"
check "share Origin 403" code 403
port_req "$P3" GET /photos/ -H "Content-Encoding: gzip"
check "share Content-Encoding 415" code 415
: > "$MARK"
api PUT /api/share '{"enabled":true,"host":"127.0.0.1","port":'"$P3"',"writable":true}'
check "share writable (same address)" sh -c "grep -qF '\"writable\":true}' '$T/body'"
port_req "$P3" PUT /photos/a.txt --data-binary x
check "writable share: mutation reaches the hook as rw" sh -c "grep -q '\"access\":\"rw\"' '$T/body'"
rm -f "$MARK"
port_req "$P3" PUT /photos/a.txt --data-binary x
check "read-only fallback without write capability: 405" code 405
api GET /api/share
check "status shows the read-only fallback" sh -c "grep -qF '\"running\":true,\"writable\":false' '$T/body'"
: > "$MARK"
port_req "$P3" GET /slow/ > /dev/null &
SLOW=$!
sleep 0.4
api PUT /api/share '{"enabled":true,"host":"127.0.0.1","port":'"$P3"',"writable":false}'
wait $SLOW
check "in-flight request sees the policy change (recheck 405)" sh -c "grep -q '\"recheck\":405' '$T/body'"
api PUT /api/share '{"enabled":true,"host":"127.0.0.1","port":'"$P3"',"acl":[{"client":" 10.1.2.3/8 ","dir":"0123456789abcdef0123456789abcdef","access":"RW","note":" kitchen "},{"client":"*","dir":"*","access":"ro"}]}'
check "ACL stored canonical" sh -c "grep -qF '\"acl\":[{\"client\":\"10.0.0.0/8\",\"dir\":\"0123456789abcdef0123456789abcdef\",\"access\":\"rw\",\"note\":\"kitchen\"},{\"client\":\"*\",\"dir\":\"*\",\"access\":\"ro\"}]' '$T/body' && grep -qF '\"acl_rules\":2' '$T/body'"
port_req "$P3" GET /photos/
case $CAPS in
*peer=0*) check "ACL without a host peer API fails closed (403)" code 403 ;;
*) check "ACL with peer: loopback reads by the * rule" code 200 ;;
esac
api PUT /api/share '{"enabled":true,"host":"127.0.0.1","port":'"$P3"',"acl":[{"client":"1.2.3","dir":"*","access":"ro"}]}'
check "invalid ACL: Go message, nothing changed" sh -c "grep -qF 'ACL rule 1: invalid IP address \\\"1.2.3\\\"' '$T/body' && grep -q '\"client\": \"10.0.0.0/8\"' '$SVC/service.json'"

# keep-alive: share only (on macOS with OK_HAS_SERVICE_KEEPALIVE), never admin/user; live ACL changes on open socket
KA_WANT=0
case $CAPS in *share_keepalive=1*) KA_WANT=1 ;; esac
check "keep-alive scope (share only, never admin/user) and live ACL change on reused socket" \
python3 -I - "$ADMIN_PORT" "$P2" "$P3" "$KA_WANT" <<'PY'
import http.client, json, sys

admin_p, user_p, share_p, ka_want = int(sys.argv[1]), int(sys.argv[2]), int(sys.argv[3]), int(sys.argv[4])

def admin_put(path, obj):
    c = http.client.HTTPConnection("127.0.0.1", admin_p, timeout=10)
    body = json.dumps(obj).encode()
    c.request("PUT", path, body=body, headers={"X-OKDisk-Admin": "1", "Content-Type": "application/json"})
    r = c.getresponse()
    data = r.read()
    conn_hdr = (r.getheader("Connection") or "").lower()
    will_close = r.will_close
    c.close()
    assert r.status == 200, f"admin PUT {path} failed: {r.status} {data!r}"
    return conn_hdr, will_close

# 1. Admin listener must NOT reuse connections
ca = http.client.HTTPConnection("127.0.0.1", admin_p, timeout=10)
ca.request("GET", "/api/status", headers={"X-OKDisk-Admin": "1"})
ra = ca.getresponse(); ra.read()
assert ra.status == 200, f"admin status {ra.status}"
assert ra.will_close and (ra.getheader("Connection") or "").lower() == "close", \
    f"admin unexpectedly kept alive: will_close={ra.will_close} Connection={ra.getheader('Connection')!r}"
ca.close()

# 2. User listener must NOT reuse connections
cu = http.client.HTTPConnection("127.0.0.1", user_p, timeout=10)
cu.request("GET", "/v1/dirs")
ru = cu.getresponse(); ru.read()
assert ru.status == 200, f"user status {ru.status}"
assert ru.will_close and (ru.getheader("Connection") or "").lower() == "close", \
    f"user unexpectedly kept alive: will_close={ru.will_close} Connection={ru.getheader('Connection')!r}"
cu.close()

# 3. Share listener: set rw ACL for 127.0.0.1 and test reuse + live ACL downgrade/revocation
admin_put("/api/share", {
    "enabled": True, "host": "127.0.0.1", "port": share_p,
    "acl": [{"client": "127.0.0.1", "dir": "*", "access": "rw"}],
})

cs = http.client.HTTPConnection("127.0.0.1", share_p, timeout=10)
cs.request("GET", "/photos/")
r1 = cs.getresponse(); b1 = r1.read()
assert r1.status == 200 and b'"access":"rw"' in b1, f"share GET 1: {r1.status} {b1!r}"
if ka_want:
    assert not r1.will_close and (r1.getheader("Connection") or "").lower() != "close", \
        f"share GET 1 did not keep alive: will_close={r1.will_close} Connection={r1.getheader('Connection')!r}"
    local1 = cs.sock.getsockname()
    cs.request("PROPFIND", "/photos/")
    r2 = cs.getresponse(); r2.read()
    assert r2.status == 200 and not r2.will_close and cs.sock.getsockname() == local1, "share PROPFIND not reused"
    cs.request("PUT", "/photos/a.txt", body=b"hello")
    r3 = cs.getresponse(); r3.read()
    assert r3.status == 200 and not r3.will_close and cs.sock.getsockname() == local1, "share PUT not reused"

    # Live downgrade rw -> ro while cs is still open and idle
    admin_put("/api/share", {
        "enabled": True, "host": "127.0.0.1", "port": share_p,
        "acl": [{"client": "127.0.0.1", "dir": "*", "access": "ro"}],
    })
    cs.request("GET", "/photos/")
    r4 = cs.getresponse(); b4 = r4.read()
    assert r4.status == 200 and b'"access":"ro"' in b4 and not r4.will_close and cs.sock.getsockname() == local1, \
        f"share GET after ro downgrade: {r4.status} {b4!r}"
    cs.request("PUT", "/photos/b.txt", body=b"denied")
    r5 = cs.getresponse(); r5.read()
    assert r5.status == 403, f"share PUT after ro downgrade should be 403, got {r5.status}"
    assert r5.will_close and (r5.getheader("Connection") or "").lower() == "close", \
        f"share 403 did not close: will_close={r5.will_close} Connection={r5.getheader('Connection')!r}"
    cs.close()

    # Live full ACL revocation while a persistent connection is open and idle
    cs2 = http.client.HTTPConnection("127.0.0.1", share_p, timeout=10)
    cs2.request("GET", "/photos/")
    r6 = cs2.getresponse(); r6.read()
    assert r6.status == 200 and not r6.will_close
    local2 = cs2.sock.getsockname()
    admin_put("/api/share", {
        "enabled": True, "host": "127.0.0.1", "port": share_p,
        "acl": [{"client": "10.0.0.0/8", "dir": "*", "access": "rw"}],
    })
    cs2.request("GET", "/photos/")
    r7 = cs2.getresponse(); r7.read()
    assert r7.status == 403, f"share GET after revoke should be 403, got {r7.status}"
    assert r7.will_close and (r7.getheader("Connection") or "").lower() == "close"
    assert cs2.sock is None or cs2.sock.getsockname() == local2
    cs2.close()
else:
    assert r1.will_close and (r1.getheader("Connection") or "").lower() == "close", \
        f"share kept alive unexpectedly when share_keepalive=0"
    cs.close()

# Restore the 2-rule ACL expected by the following status check
admin_put("/api/share", {
    "enabled": True, "host": "127.0.0.1", "port": share_p,
    "acl": [
        {"client": "10.0.0.0/8", "dir": "0123456789abcdef0123456789abcdef", "access": "rw", "note": "kitchen"},
        {"client": "*", "dir": "*", "access": "ro"},
    ],
})
PY

api GET /api/status
check "status members" sh -c "grep -qF '\"listener\":{\"error\":null,\"host\":\"127.0.0.1\",\"port\":$P2,\"running\":true}' '$T/body' && grep -qF '\"acl_rules\":2' '$T/body'"

# restart from the persisted config
check "clean stop (exit 0)" stop
port_req "$P2" GET /v1/dirs
check "user port closed after stop" code 000
port_req "$P3" GET /photos/
check "share port closed after stop" code 000
check "restart" start
api GET /api/status
check "listener and share restored from service.json" sh -c "grep -qF '\"port\":$P2,\"running\":true' '$T/body' && grep -qF '\"port\":$P3,\"running\":true' '$T/body'"
api PUT /api/listener '{"enabled":false}'
check "disable listener" sh -c "grep -qF '\"status\":{\"error\":null,\"running\":false}' '$T/body'"
port_req "$P2" GET /v1/dirs
check "disabled listener closed its port" code 000
api PUT /api/share '{"enabled":false}'
port_req "$P3" GET /photos/
check "disabled share closed its port" code 000
check "disable persisted" sh -c "grep -c '\"enabled\": false' '$SVC/service.json' | grep -qx 2"
check "stop" stop

# start-time errors are recorded, never fatal
cat > "$SVC/service.json" <<EOF
{"version": 2, "user_listener": {"enabled": true, "host": "0.0.0.0", "port": $P1}, "share": {"enabled": true, "host": "127.0.0.1", "port": $P3, "acl": [{"client": "x", "dir": "*", "access": "ro"}]}}
EOF
check "start with bad stored settings" start
api GET /api/status
check "stored wildcard / bad ACL become errors" sh -c "grep -q 'wildcard bind is not allowed for the user listener' '$T/body' && grep -qF 'ACL rule 1: invalid IP address' '$T/body'"
port_req "$P1" GET /v1/dirs
check "nothing bound for a stored wildcard" code 000
check "stop" stop

# legacy migration (admin.token, version 1)
printf '{"version": 1, "user_listener": {"enabled": true, "host": "127.0.0.1", "port": %s}}' "$P1" > "$SVC/service.json"
echo tok > "$SVC/admin.token"
check "start a legacy config" start
api GET /api/listener
check "legacy: disabled with notice" sh -c "grep -q 'disabled during the upgrade' '$T/body' && grep -qF '\"running\":false' '$T/body'"
check "legacy: admin.token removed, file migrated" sh -c "[ ! -e '$SVC/admin.token' ] && grep -q '\"version\": 2' '$SVC/service.json' && grep -q '\"notice\"' '$SVC/service.json'"
api PUT /api/listener '{"enabled":true,"host":"127.0.0.1","port":'"$P1"'}'
check "re-enable clears the notice" sh -c "grep -qF '\"notice\":null' '$T/body' && ! grep -q notice '$SVC/service.json'"
check "stop" stop

# refused starts
echo '{"version": 2' > "$SVC/service.json"
"$OUT/net_harness" --service-dir "$SVC" > /dev/null 2>&1
check "invalid service.json refuses the start (exit 2)" test $? = 2
"$OUT/net_harness" --service-dir "$T/missing" > /dev/null 2>&1
check "missing service dir refuses the start (exit 2)" test $? = 2

echo "native/compat/net: $PASS passed, $FAIL failed ($CAPS, SDK $(cat "$SDK/VERSION" 2>/dev/null))"
[ "$FAIL" = 0 ]

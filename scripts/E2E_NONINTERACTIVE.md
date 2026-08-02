# Non-interactive virtual-mount E2E design

## Scope and current-tree facts

This document specifies an implementation; it does not claim that the mode exists yet.

The current `scripts/e2e-virtual-mounts.sh` is 442 lines. In this checkout, `BROKER_MOUNT` is already assigned at line 69, before its first use by `mkdir` at line 73; later uses are in the EXIT cleanup at line 80 and the broker phase beginning at line 177. Therefore the reported `line 72: BROKER_MOUNT: unbound variable` came from an older or partially edited copy. The fix below deliberately replaces the whole fixture-initialization block so it is safe on both variants rather than adding a second conditional assignment.

The current source also already contains several of the requested warning fixes:

- `VirtualFolderDAVServer.sendResponse` directly iterates its non-throwing `AsyncStream`; the unreachable `catch` is gone.
- `VirtualFolderAccessBackend` mutation requirements and their local/remote implementations are `@discardableResult`.
- `Utilities.okdiskStreamFile` uses `let n` at the read site.

Those fixes must be retained. The warning section below records the exact intended forms and the remaining explicit-discard/access-log cleanup.

There is currently no `--no-sync` CLI flag. On-demand mounts already perform no initial copy, and this design must not invent or pass that option.

## 1. Harden `e2e-virtual-mounts.sh`

### 1.1 Environment defaults and validation

Immediately after the two existing defaults, add and export a normalized mode variable. Use an internal variable after validation so cleanup never depends on whether the caller exported the original name.

```bash
: "${OKDISK_BUILD_FLAGS:=--disable-sandbox}"
: "${OKDISK_FORCE_BUILD:=0}"
: "${OKDISK_E2E_NONINTERACTIVE:=0}"
: "${OKDISK_E2E_REMOTE:=0}"

case "$OKDISK_FORCE_BUILD" in 0|1) ;; *) echo "FAIL: OKDISK_FORCE_BUILD must be 0 or 1" >&2; exit 2 ;; esac
case "$OKDISK_E2E_NONINTERACTIVE" in 0|1) ;; *) echo "FAIL: OKDISK_E2E_NONINTERACTIVE must be 0 or 1" >&2; exit 2 ;; esac
case "$OKDISK_E2E_REMOTE" in 0|1) ;; *) echo "FAIL: OKDISK_E2E_REMOTE must be 0 or 1" >&2; exit 2 ;; esac

E2E_NONINTERACTIVE="$OKDISK_E2E_NONINTERACTIVE"
export OKDISK_E2E_NONINTERACTIVE
umask 077
```

`umask 077` keeps the temporary logs containing the capability URL private. Production mode must never print or persist that URL.

### 1.2 Replace the fixture declaration as one block

Replace the current block from `WS=...` through the PID initializers with the following. The important bug fix is that every path and every optional process variable exists before `mkdir` and before `trap cleanup EXIT`.

```bash
WS="$(mktemp -d "${TMPDIR:-/tmp}/okdisk-vmount-e2e.XXXXXX")"
CONFIG="$WS/config"
PRIMARY="$WS/primary"       # Legacy fixture name: destination A, not necessarily the selected primary.
REPLICA1="$WS/replica1"     # Destination B.
REPLICA2="$WS/replica2"     # Destination C.
PRIMARY_ROOT=""              # Discovered from `add --json` after deterministic store-ID sorting.
PRIMARY_OFFLINE=""
NON_PRIMARY_ROOT=""
NON_PRIMARY_OFFLINE=""
CACHE="$WS/cache"
BROKER_CACHE="$WS/broker-cache"
MOUNT_POINT="$WS/mnt"
BROKER_MOUNT="$WS/broker-mnt"
REMOTE_MOUNT="$WS/remote-mnt"
REMOTE_CACHE="$WS/remote-cache"
LOGS="$WS/logs"
REMOTE_LOGS="$LOGS/remote"
GATEWAY_LOG="$LOGS/gateway.log"
ACCESS_LOG="$LOGS/access.log"
BROKER_ACCESS_LOG="$LOGS/broker-access.log"
TOKEN_FILE="$WS/token.txt"

GATEWAY_PID=""
BROKER_PID=""
SERVER_PID=""
REMOTE_GATEWAY_PID=""
SERVER_PORT=""
read_failed=0
write_failed=0
killed_read=0

mkdir -p "$PRIMARY" "$REPLICA1" "$REPLICA2" \
  "$MOUNT_POINT" "$BROKER_MOUNT" "$LOGS"
# Match the canonical paths returned by the CLI (`/tmp` may become `/private/tmp` on macOS).
PRIMARY="$(cd "$PRIMARY" && pwd -P)"
REPLICA1="$(cd "$REPLICA1" && pwd -P)"
REPLICA2="$(cd "$REPLICA2" && pwd -P)"
MOUNT_POINT="$(cd "$MOUNT_POINT" && pwd -P)"
BROKER_MOUNT="$(cd "$BROKER_MOUNT" && pwd -P)"
```

For an older checkout, insert `BROKER_MOUNT="$WS/broker-mnt"` exactly where shown and remove any later duplicate. Do not define it inside either mode branch.

### 1.3 Make cleanup mode-aware and failure-safe

Replace `cleanup` with helpers that tolerate empty variables, preserve the original exit status, and never invoke `umount` in non-interactive mode.

```bash
mount_table_has() {
  [[ $# -eq 1 ]] || return 2
  local mp="$1"
  [[ -n "$mp" ]] || return 1
  /sbin/mount | /usr/bin/grep -F " on $mp " >/dev/null
}

unmount_if_present() {
  [[ $# -eq 1 ]] || return 2
  local mp="$1"
  [[ -n "$mp" ]] || return 0
  if mount_table_has "$mp"; then
    /sbin/umount "$mp" 2>/dev/null || /sbin/umount -f "$mp" 2>/dev/null || true
    local guard=0
    while mount_table_has "$mp" && (( guard < 200 )); do
      sleep 0.1
      guard=$((guard + 1))
    done
  fi
}

stop_pid() {
  [[ $# -eq 1 ]] || return 2
  local pid="$1"
  [[ -n "$pid" ]] || return 0
  if kill -0 "$pid" 2>/dev/null; then
    kill -TERM "$pid" 2>/dev/null || true
    local guard=0
    while kill -0 "$pid" 2>/dev/null && (( guard < 100 )); do
      sleep 0.1
      guard=$((guard + 1))
    done
    # Bounded final fallback. In real mode every mount row was removed before this point.
    kill -0 "$pid" 2>/dev/null && kill -KILL "$pid" 2>/dev/null || true
    # Reap it when it is our child; this returns immediately for an orphaned broker.
    wait "$pid" 2>/dev/null || true
  fi
}

cleanup() {
  local original_status=$?
  trap - EXIT
  set +e

  # Real mode invariant: remove every filesystem row before stopping a gateway.
  # Gateway-only mode has no row and must never call either umount form.
  if [[ "${E2E_NONINTERACTIVE:-0}" != "1" ]]; then
    unmount_if_present "${REMOTE_MOUNT:-}"
    unmount_if_present "${BROKER_MOUNT:-}"
    unmount_if_present "${MOUNT_POINT:-}"
  fi

  stop_pid "${REMOTE_GATEWAY_PID:-}"
  stop_pid "${GATEWAY_PID:-}"
  stop_pid "${SERVER_PID:-}"
  stop_pid "${BROKER_PID:-}"

  [[ -n "${WS:-}" ]] && rm -rf -- "$WS"
  exit "$original_status"
}
trap cleanup EXIT
```

When an explicit phase stops a process, set its variable back to the empty string. This prevents the EXIT trap from signaling a reused PID.

### 1.4 Other strict-shell fixes

Apply all of these while editing the script:

1. Keep `BROKER_MOUNT` unconditional, as above. The current 442-line file has no other proven unbound read on the successful path.
2. Initialize all remote paths/PIDs before installing the trap. The current script defines them only inside `OKDISK_E2E_REMOTE=1`; that is safe only because the current trap does not reference them, but the corrected trap must handle a failure at any point in the remote phase.
3. Add arity checks before positional parameter reads in every assertion helper. For example:

   ```bash
   assert_contains() {
     [[ $# -eq 3 ]] || fail "internal: assert_contains expects 3 arguments"
     local haystack="$1" needle="$2" label="$3"
     case "$haystack" in
       *"$needle"*) ;;
       *) fail "$label: expected output to contain '$needle', got: $haystack" ;;
     esac
   }
   ```

   Do the same for `assert_not_contains`, `assert_file_exists`, `assert_file_absent`, and `assert_file_content`. Add these exact helpers for the HTTP branch:

   ```bash
   assert_eq() { # <actual> <expected> <label>
     [[ $# -eq 3 ]] || fail "internal: assert_eq expects 3 arguments"
     [[ "$1" == "$2" ]] || fail "$3: expected '$2', got '$1'"
   }

   assert_dir_exists() { # <path> <label>
     [[ $# -eq 2 ]] || fail "internal: assert_dir_exists expects 2 arguments"
     [[ -d "$1" ]] || fail "$2: expected directory: $1"
   }
   ```
4. Replace every `((guard++))` with `guard=$((guard + 1))`. With `set -e`, the first post-increment evaluates to zero and can terminate the script even though it is inside a loop body.
5. Make no-match parsing explicit under `set -o pipefail`:

   ```bash
   SERVER_PORT="$(
     /usr/bin/grep -o '127\.0\.0\.1:[0-9]*' "$REMOTE_LOGS/server.log" \
       | /usr/bin/sed -n '1{s/.*://;p;}' || true
   )"
   [[ -n "$SERVER_PORT" ]] || fail "could not parse the RPC server port"
   ```

6. Do not assume the path named `$PRIMARY` is the selected primary. `VirtualFolderManager.createVirtualFolder` sorts store IDs and chooses the smallest, so attachment order/path names do not establish primary status. Define `json_get` with the other global helpers, replace the common setup's human-mode `add` call with the following, and use `PRIMARY_ROOT` in both real and non-interactive offline-primary phases:

   ```bash
   FOLDER_JSON="$LOGS/folder.json"
   vf --json add notes --replicas 3 >"$FOLDER_JSON"
   assert_eq "$(json_get "$FOLDER_JSON" name)" "notes" "add notes"
   PRIMARY_ROOT="$(json_get "$FOLDER_JSON" primaryPath)"
   case "$PRIMARY_ROOT" in
     "$PRIMARY"|"$REPLICA1"|"$REPLICA2") ;;
     *) fail "selected primary is not one of the three fixtures: $PRIMARY_ROOT" ;;
   esac
   PRIMARY_OFFLINE="${PRIMARY_ROOT}-offline"
   for candidate in "$PRIMARY" "$REPLICA1" "$REPLICA2"; do
     if [[ "$candidate" != "$PRIMARY_ROOT" ]]; then
       NON_PRIMARY_ROOT="$candidate"
       break
     fi
   done
   [[ -n "$NON_PRIMARY_ROOT" ]] || fail "could not select a non-primary replica"
   NON_PRIMARY_OFFLINE="${NON_PRIMARY_ROOT}-offline"
   ```

   Keep fan-out loops over all three fixture paths. In the real-mode offline-replica phase, rename `NON_PRIMARY_ROOT`, assert success on every other fixture path, and restore it from `NON_PRIMARY_OFFLINE`; do not hard-code `REPLICA2` as offline.
7. Capture the broker PID before unmounting its last session. The current line 207 tries to parse `mounts --verbose` after `unmount`; when the list is empty, `cmdMounts` does not print the broker identity, so `BROKER_PID` stays empty and the broker leaks. In both modes, get the PID from `mount-doctor --json` before `vf unmount notes`.
8. Let the global trap own remote cleanup. Remove the duplicated ad-hoc remote `umount`/TERM block, or clear each PID/path immediately after that block, so failure and success use one ordering rule.
9. Do not depend on GNU `timeout`, which is not part of macOS. Replace the real-mode `timeout 5 cat ...` with a small background-job timeout helper or document `gtimeout` as an explicit prerequisite. This is not an unbound-variable bug, but it is required for fresh stock macOS installations.
10. Put the existing real-mount phases in `run_real_mount_e2e`, put the new flow in `run_noninteractive_e2e`, and dispatch after common fixture setup:

   ```bash
   if [[ "$E2E_NONINTERACTIVE" == "1" ]]; then
     run_noninteractive_e2e
   else
     run_real_mount_e2e
   fi
   ```

This preserves the current interactive test rather than weakening it.

## 2. Non-interactive gateway-only mode

### 2.1 Required core behavior

Do not fake a kernel mount table and do not make `/sbin/mount_webdav` a no-op. Add an explicit execution mode so the test cannot accidentally exercise a real mount syscall.

In `VirtualFolderMountSession.swift`:

```swift
public enum VirtualFolderMountExecutionMode: Sendable {
    case filesystem
    case gatewayOnly
}
```

Add an `executionMode` initializer parameter defaulting to `.filesystem`. Add these response fields to `OnDemandVirtualFolderMountInfo`:

```swift
public var gatewayRootURL: String?      // endpoint.rootURL.absoluteString
public var filesystemMounted: Bool      // false only for gatewayOnly
```

The `.gatewayOnly` start path must:

1. Run the existing requested-directory ownership/type/emptiness validation, but refactor `validateRequestedPath` to accept `checkMountTable: Bool` and pass `false` in gateway-only mode. The filesystem path passes `true` and remains unchanged. This keeps the label directory safe without reading or faking a mount row.
2. Construct and start the existing `VirtualFolderDAVServer` with the same local/remote backend, lock backend, cache, and access-log callback.
3. Wait for `server.start()` to return. That return means the `NWListener` is `.ready` and supplies the real `VirtualFolderDAVEndpoint.port`, `.capability`, and `.rootURL`.
4. Set `actualMountPath` to the canonical requested directory only as a diagnostic label.
5. Set the state to `.mounted` and return `info()` with `filesystemMounted == false` and `gatewayRootURL == endpoint.rootURL.absoluteString`.
6. Never call `processRunner.run`, `mountTable.verifyWebDAV`, `mountTable.stat`, `placeSymlink`, `/sbin/mount_webdav`, or `/sbin/umount`.

The `.gatewayOnly` stop path must cancel the DAV server and transition to `.stopped` without checking or changing the mount table. The existing `.filesystem` start/stop order remains byte-for-byte equivalent: helper, statfs verification, then publish; unmount and poll before gateway teardown.

In `OKDiskVirtualCLI.swift`, treat the mode as enabled only by exact equality:

```swift
let gatewayOnly = ProcessInfo.processInfo.environment["OKDISK_E2E_NONINTERACTIVE"] == "1"
```

Pass `.gatewayOnly` to local and remote foreground sessions. In gateway-only mode:

- Keep the process alive with the existing `SignalWatcher`.
- Do not add an on-demand entry to `okdisk-vfolder-mounts.json`; that registry models kernel mounts and direct unmount fallback assumes a real WebDAV row.
- Emit a dedicated JSON object after the listener is ready, then flush stdout. It must contain the existing real `gatewayPort` plus the new URL field:

  ```json
  {
    "actualMountPath": "/tmp/.../mnt",
    "filesystemMounted": false,
    "gatewayPort": 49152,
    "gatewayRootURL": "http://127.0.0.1:49152/dav/v1/<capability>/",
    "mode": "gatewayOnlyLocal",
    "name": "notes",
    "requestedPath": "/tmp/.../mnt",
    "sessionID": "...",
    "state": "mounted"
  }
  ```

- Use wording such as `DAV gateway ready (no filesystem mount)` in human mode; never print `real WebDAV mount` for this branch.

Production foreground JSON remains unchanged and continues to omit the capability.

### 2.2 Broker and control-protocol wiring

The broker process is launched by `VirtualFolderBrokerLauncher` and inherits `OKDISK_E2E_NONINTERACTIVE=1` from the CLI. In `OKDiskMountBroker.swift`, convert that exact value into `VirtualFolderMountBroker.Configuration.executionMode`; the configuration default remains `.filesystem`.

In `VirtualFolderMountBroker.startSession`:

- Pass the configured execution mode into `VirtualFolderMountSession`.
- In gateway-only mode, keep the session solely in the actor's in-memory `sessions` dictionary. Make `OwnedBrokerMountSession.registryEntry` optional and do not write a fake mount to the persistent registry.
- Build a `VirtualFolderBrokerMountRecord` directly from the returned info.
- `unmount` of a live gateway-only session calls `session.stop`, removes it from `sessions`, and returns the stopped record. It never enters stale-mount validation.
- `list`, `doctor`, and `shutdown` continue to operate on the live in-memory session. A broker crash leaves no false filesystem record to reconcile.

Extend `VirtualFolderBrokerMountRecord` in `VirtualFolderBrokerProtocol.swift` with response-only fields:

```swift
public var gatewayRootURL: String?   // set only in the env-gated test mode
public var filesystemMounted: Bool   // execution-mode marker, not a replacement for live mount-table state
```

`gatewayRootURL` must never be copied into `VirtualFolderMountRegistryEntry`, the DAV access log, broker operational logs, or production responses. Capturing the env-gated JSON response in the test's mode-0600 temporary file is intentional. A record reconstructed from the registry has `gatewayRootURL == nil` and `filesystemMounted == true`.

This is necessary because the current protocol is intentionally insufficient for the requested test:

- `VirtualFolderBrokerMountRecord.gatewayPort` is real and already returned.
- `OnDemandMountJSON.gatewayPort` is real and already returned.
- The capability exists only in `VirtualFolderDAVEndpoint.capability`/`rootURL`.
- Current CLI and broker responses intentionally omit it, and the registry stores only a hash.

Therefore a script cannot reconstruct the capability URL from current output. The env-gated, response-only `gatewayRootURL` is the smallest test seam. Do not add a raw `capability` field; derive it from the path only inside the private test script.

### 2.3 Readiness and endpoint discovery

Run foreground mode with `--json`. `Printer` suppresses human lines in JSON mode, prints one complete object, and `flush()` makes it visible while the process waits for a signal.

Define these once with the global assertion helpers, before common fixture setup, and use macOS `plutil` rather than requiring `jq`:

```bash
json_get() { # <file> <key-path>
  [[ $# -eq 2 ]] || fail "internal: json_get expects file and key path"
  /usr/bin/plutil -extract "$2" raw -o - -- "$1" 2>/dev/null
}

wait_for_json_key() { # <pid> <file> <key-path>
  [[ $# -eq 3 ]] || fail "internal: wait_for_json_key expects pid, file, key"
  local pid="$1" file="$2" key="$3" value="" guard=0
  while (( guard < 200 )); do
    if value="$(json_get "$file" "$key")" && [[ -n "$value" ]]; then
      printf '%s\n' "$value"
      return 0
    fi
    kill -0 "$pid" 2>/dev/null || fail "gateway exited before readiness: $(cat "$file" 2>/dev/null)"
    sleep 0.1
    guard=$((guard + 1))
  done
  fail "gateway did not publish $key: $(cat "$file" 2>/dev/null)"
}
```

Start and discover the foreground gateway exactly as follows:

```bash
OKDISK_VMOUNT_CACHE_DIR="$CACHE" OKDISK_VMOUNT_ACCESS_LOG="$ACCESS_LOG" \
  "$BIN" --config "$CONFIG" --json mount notes --at "$MOUNT_POINT" --foreground \
  >"$GATEWAY_LOG" 2>&1 &
GATEWAY_PID=$!

ROOT_URL="$(wait_for_json_key "$GATEWAY_PID" "$GATEWAY_LOG" gatewayRootURL)"
GATEWAY_PORT="$(json_get "$GATEWAY_LOG" gatewayPort)"
CAPABILITY="${ROOT_URL%/}"
CAPABILITY="${CAPABILITY##*/}"

[[ "$GATEWAY_PORT" =~ ^[0-9]+$ ]] || fail "invalid gatewayPort: $GATEWAY_PORT"
[[ ${#CAPABILITY} -eq 43 ]] || fail "expected a 256-bit base64url capability"
[[ "$ROOT_URL" == "http://127.0.0.1:$GATEWAY_PORT/dav/v1/$CAPABILITY/" ]] \
  || fail "unexpected loopback capability URL: $ROOT_URL"
BASE_URL="${ROOT_URL%/}"
```

For a broker mount, the one-shot `mount --json` command returns only after the broker's `session.start()` has returned, so successful command completion is the primary readiness signal. Parse `gatewayRootURL` and `gatewayPort` from that response, then make an `OPTIONS` request as a final liveness assertion.

### 2.4 Exact HTTP/1.1 probes and assertions

Add these helpers inside `run_noninteractive_e2e`:

```bash
HTTP_HEADERS="$LOGS/http-headers"
HTTP_BODY="$LOGS/http-body"
HTTP_CODE=""

request() { # <label> <expected-code> <curl arguments...>
  [[ $# -ge 3 ]] || fail "internal: request expects label, status, and curl args"
  local label="$1" expected="$2"
  shift 2
  : >"$HTTP_HEADERS"
  : >"$HTTP_BODY"
  local code
  if ! code="$(/usr/bin/curl --http1.1 --silent --show-error \
      --connect-timeout 2 --max-time 10 \
      --dump-header "$HTTP_HEADERS" --output "$HTTP_BODY" \
      --write-out '%{http_code}' "$@")"; then
    fail "$label: curl transport failure"
  fi
  [[ "$code" == "$expected" ]] \
    || fail "$label: expected HTTP $expected, got $code; headers=$(cat "$HTTP_HEADERS"); body=$(cat "$HTTP_BODY")"
  HTTP_CODE="$code"
}

header_value() { # <case-insensitive-name>
  [[ $# -eq 1 ]] || fail "internal: header_value expects one name"
  /usr/bin/awk -v wanted="$1" '
    {
      line=$0
      sub(/\r$/, "", line)
      if (index(tolower(line), tolower(wanted) ":") == 1) {
        sub(/^[^:]*:[ \t]*/, "", line)
        print line
        exit
      }
    }
  ' "$HTTP_HEADERS"
}
```

Then issue the following requests in this order.

#### OPTIONS and PROPFIND depth 0

```bash
request "OPTIONS root" 200 -X OPTIONS "$ROOT_URL"
assert_eq "$(header_value DAV)" "1, 2" "OPTIONS DAV class"
assert_contains "$(header_value Allow)" "PROPFIND" "OPTIONS Allow"
assert_contains "$(header_value Allow)" "LOCK" "OPTIONS Allow"
assert_eq "$(header_value MS-Author-Via)" "DAV" "OPTIONS MS-Author-Via"

request "PROPFIND root depth 0" 207 -X PROPFIND -H 'Depth: 0' "$ROOT_URL"
assert_contains "$(cat "$HTTP_BODY")" '<D:multistatus' "root multistatus"
assert_contains "$(cat "$HTTP_BODY")" "<D:href>/dav/v1/$CAPABILITY/</D:href>" "root href"
assert_contains "$(cat "$HTTP_BODY")" '<D:collection/>' "root collection"
```

#### PUT, HEAD, range GET, ETag, cache, and fan-out

```bash
HELLO_PAYLOAD="$WS/hello.payload"
printf '%s' 'hello from HTTP' >"$HELLO_PAYLOAD"
HELLO_SIZE="$(wc -c <"$HELLO_PAYLOAD" | tr -d ' ')"

request "PUT hello" 201 -X PUT --data-binary @"$HELLO_PAYLOAD" "$BASE_URL/hello.txt"
PUT_ETAG="$(header_value ETag)"
[[ -n "$PUT_ETAG" ]] || fail "PUT hello did not return ETag"
for d in "$PRIMARY" "$REPLICA1" "$REPLICA2"; do
  assert_file_content "$d/virtual/notes/hello.txt" 'hello from HTTP' "PUT fan-out on $d"
done

request "HEAD hello" 200 --head "$BASE_URL/hello.txt"
assert_eq "$(header_value Content-Length)" "$HELLO_SIZE" "HEAD content length"
assert_eq "$(header_value ETag)" "$PUT_ETAG" "HEAD ETag"
[[ ! -s "$HTTP_BODY" ]] || fail "HEAD must have no response body"

request "range GET hello" 206 -H 'Range: bytes=0-4' "$BASE_URL/hello.txt"
assert_eq "$(cat "$HTTP_BODY")" 'hello' "range GET bytes"
assert_eq "$(header_value Content-Range)" "bytes 0-4/$HELLO_SIZE" "range Content-Range"
assert_eq "$(header_value ETag)" "$PUT_ETAG" "range ETag"
assert_file_exists "$CACHE/index.sqlite3" "cache SQLite index"
[[ -n "$(/usr/bin/find "$CACHE/objects" -type f -name '*.seg' -print -quit 2>/dev/null)" ]] \
  || fail "range GET did not create a cache segment under $CACHE/objects"
```

The cache assertion is intentionally on `index.sqlite3` plus a non-temporary `*.seg` object. Do not merely assert that the cache directory exists.

#### MKCOL, depth-1 listing, COPY, and MOVE

```bash
request "MKCOL docs" 201 -X MKCOL "$BASE_URL/docs"
request "PUT docs/source" 201 -X PUT --data-binary 'nested' "$BASE_URL/docs/source.txt"

request "PROPFIND root depth 1" 207 -X PROPFIND -H 'Depth: 1' "$ROOT_URL"
assert_contains "$(cat "$HTTP_BODY")" "/dav/v1/$CAPABILITY/hello.txt" "depth-1 file"
assert_contains "$(cat "$HTTP_BODY")" "/dav/v1/$CAPABILITY/docs/" "depth-1 collection"

request "COPY hello" 201 -X COPY \
  -H "Destination: $BASE_URL/copied.txt" -H 'Overwrite: F' "$BASE_URL/hello.txt"
for d in "$PRIMARY" "$REPLICA1" "$REPLICA2"; do
  assert_file_content "$d/virtual/notes/copied.txt" 'hello from HTTP' "COPY fan-out on $d"
done

request "MOVE copied" 201 -X MOVE \
  -H "Destination: $BASE_URL/docs/moved.txt" -H 'Overwrite: F' "$BASE_URL/copied.txt"
for d in "$PRIMARY" "$REPLICA1" "$REPLICA2"; do
  assert_file_absent "$d/virtual/notes/copied.txt" "MOVE source removed on $d"
  assert_file_content "$d/virtual/notes/docs/moved.txt" 'hello from HTTP' "MOVE fan-out on $d"
done
```

#### LOCK, lock enforcement, UNLOCK, and DELETE

```bash
request "LOCK hello" 200 -X LOCK -H 'Depth: 0' -H 'Timeout: Second-3600' "$BASE_URL/hello.txt"
LOCK_TOKEN="$(/usr/bin/grep -Eo 'opaquelocktoken:[0-9A-Fa-f-]+' "$HTTP_BODY" \
  | /usr/bin/sed -n '1p' || true)"
[[ -n "$LOCK_TOKEN" ]] || fail "LOCK response did not contain a token"
assert_contains "$(cat "$HTTP_BODY")" '<D:activelock>' "LOCK body"

request "locked PUT is rejected" 423 -X PUT --data-binary 'blocked' "$BASE_URL/hello.txt"
for d in "$PRIMARY" "$REPLICA1" "$REPLICA2"; do
  assert_file_content "$d/virtual/notes/hello.txt" 'hello from HTTP' "lock preserved content on $d"
done

request "UNLOCK hello" 204 -X UNLOCK -H "Lock-Token: <$LOCK_TOKEN>" "$BASE_URL/hello.txt"
request "DELETE moved file" 204 -X DELETE "$BASE_URL/docs/moved.txt"
request "DELETE docs tree" 204 -X DELETE "$BASE_URL/docs"
for d in "$PRIMARY" "$REPLICA1" "$REPLICA2"; do
  assert_file_absent "$d/virtual/notes/docs" "DELETE fan-out on $d"
done
```

#### Access-log assertions

The callback writes `<utc> <METHOD> <relative-path>` and synchronizes before the response completes. Assert every method/path, and assert that listing did not fetch nested payloads:

```bash
ACCESS="$(cat "$ACCESS_LOG")"
for expected in \
  'OPTIONS ' \
  'PROPFIND ' \
  'PUT hello.txt' \
  'HEAD hello.txt' \
  'GET hello.txt' \
  'MKCOL docs' \
  'PUT docs/source.txt' \
  'COPY hello.txt' \
  'MOVE copied.txt' \
  'LOCK hello.txt' \
  'UNLOCK hello.txt' \
  'DELETE docs/moved.txt' \
  'DELETE docs'
do
  assert_contains "$ACCESS" "$expected" "access log contains $expected"
done
assert_not_contains "$ACCESS" 'GET docs/source.txt' "Depth-1 PROPFIND must not GET child payloads"
```

On-disk checks after each mutation are the fan-out assertion: the primary and both online replicas must agree before the next operation starts.

#### Offline-primary 503 and 404 mapping

Warm-cache behavior is already established by the range GET. Rename the configured primary root away and use the same valid capability URL:

```bash
mv "$PRIMARY_ROOT" "$PRIMARY_OFFLINE"
request "offline primary cached GET" 503 "$BASE_URL/hello.txt"
request "offline primary PROPFIND" 503 -X PROPFIND -H 'Depth: 0' "$ROOT_URL"
request "offline primary PUT" 503 -X PUT --data-binary '' "$BASE_URL/never.txt"

# Capability routing happens before backend access and remains a 404, even while the primary is down.
BAD_ROOT="http://127.0.0.1:$GATEWAY_PORT/dav/v1/${CAPABILITY}x/"
request "wrong capability" 404 "$BAD_ROOT/hello.txt"

mv "$PRIMARY_OFFLINE" "$PRIMARY_ROOT"
request "missing resource after recovery" 404 "$BASE_URL/does-not-exist"
for d in "$PRIMARY" "$REPLICA1" "$REPLICA2"; do
  assert_file_absent "$d/virtual/notes/never.txt" "failed offline PUT on $d"
done
```

This proves that cached bytes are never authoritative while the primary is unavailable (`503`), while routing/missing-resource cases remain `404` rather than being collapsed into `500`.

### 2.5 Foreground shutdown and broker-control flow

Stop the foreground process cleanly before reusing the same folder name:

```bash
kill -TERM "$GATEWAY_PID"
wait "$GATEWAY_PID" || fail "foreground gateway did not stop cleanly"
GATEWAY_PID=""
[[ -z "$(ls -A "$MOUNT_POINT")" ]] || fail "gateway-only mount label directory must stay empty"
```

Then exercise the real broker executable and Unix control socket through the CLI. `OKDISK_MOUNT_BROKER` is already exported to the freshly built debug broker binary.

```bash
mkdir -p "$BROKER_CACHE"
export OKDISK_VMOUNT_CACHE_DIR="$BROKER_CACHE"
export OKDISK_VMOUNT_ACCESS_LOG="$BROKER_ACCESS_LOG"

BROKER_MOUNT_JSON="$LOGS/broker-mount.json"
vf --json mount notes --at "$BROKER_MOUNT" >"$BROKER_MOUNT_JSON"
BROKER_ROOT_URL="$(json_get "$BROKER_MOUNT_JSON" gatewayRootURL)"
BROKER_PORT="$(json_get "$BROKER_MOUNT_JSON" gatewayPort)"
assert_eq "$(json_get "$BROKER_MOUNT_JSON" filesystemMounted)" "false" "broker gateway-only marker"
[[ "$BROKER_ROOT_URL" == http://127.0.0.1:"$BROKER_PORT"/dav/v1/*/ ]] \
  || fail "bad broker capability URL: $BROKER_ROOT_URL"

request "broker OPTIONS" 200 -X OPTIONS "$BROKER_ROOT_URL"

MOUNTS_JSON="$LOGS/mounts.json"
vf --json mounts >"$MOUNTS_JSON"
assert_eq "$(json_get "$MOUNTS_JSON" 0.name)" "notes" "mounts lists broker session"
assert_eq "$(json_get "$MOUNTS_JSON" 0.gatewayPort)" "$BROKER_PORT" "mounts gateway port"

DOCTOR_JSON="$LOGS/mount-doctor.json"
vf --json mount-doctor --at "$BROKER_MOUNT" >"$DOCTOR_JSON"
assert_eq "$(json_get "$DOCTOR_JSON" brokerAlive)" "true" "mount-doctor broker alive"
assert_eq "$(json_get "$DOCTOR_JSON" mounts.0.name)" "notes" "mount-doctor lists session"
BROKER_PID="$(json_get "$DOCTOR_JSON" brokerPID)"
[[ "$BROKER_PID" =~ ^[1-9][0-9]*$ ]] || fail "invalid broker PID: $BROKER_PID"

BROKER_BASE="${BROKER_ROOT_URL%/}"
request "broker PUT" 201 -X PUT --data-binary 'via-broker-http' "$BROKER_BASE/broker.txt"
for d in "$PRIMARY" "$REPLICA1" "$REPLICA2"; do
  assert_file_content "$d/virtual/notes/broker.txt" 'via-broker-http' "broker HTTP fan-out on $d"
done

UNMOUNT_JSON="$LOGS/unmount.json"
vf --json unmount notes >"$UNMOUNT_JSON"
assert_eq "$(json_get "$UNMOUNT_JSON" ok)" "true" "broker unmount"

vf --json mounts >"$MOUNTS_JSON"
[[ "$(tr -d '[:space:]' <"$MOUNTS_JSON")" == '[]' ]] \
  || fail "mounts must be empty after broker unmount: $(cat "$MOUNTS_JSON")"

# The old endpoint must close after broker unmount.
endpoint_down=0
guard=0
while (( guard < 100 )); do
  if ! /usr/bin/curl --http1.1 --silent --max-time 1 -X OPTIONS "$BROKER_ROOT_URL" >/dev/null 2>&1; then
    endpoint_down=1
    break
  fi
  sleep 0.1
  guard=$((guard + 1))
done
[[ "$endpoint_down" == "1" ]] || fail "broker gateway remained reachable after unmount"

# The broker is intentionally long-lived; stop it after the control-socket assertions.
kill -TERM "$BROKER_PID"
guard=0
while kill -0 "$BROKER_PID" 2>/dev/null && (( guard < 100 )); do
  sleep 0.1
  guard=$((guard + 1))
done
kill -0 "$BROKER_PID" 2>/dev/null && fail "broker did not stop"
BROKER_PID=""
[[ ! -e "$WS/okdisk-vfolder-broker.sock" ]] || fail "broker socket was not removed"
```

This covers broker spawn through `OKDISK_MOUNT_BROKER`, mount, list, doctor, HTTP service ownership, unmount, empty list, and graceful broker shutdown without a GUI session or mount syscall.

### 2.6 Optional remote branch

Preserve `OKDISK_E2E_REMOTE=1`, but make it gateway-only too:

1. Start `serve --port 0 --token-file "$TOKEN_FILE" --json` and parse its existing `port` field after `Printer.flush()`.
2. Start `remote-mount notes --at "$REMOTE_MOUNT" --host 127.0.0.1 --port "$SERVER_PORT" --token-file "$TOKEN_FILE" --foreground --json` with `OKDISK_E2E_NONINTERACTIVE=1`.
3. Parse the same env-gated `gatewayRootURL` and `gatewayPort` fields.
4. Run `OPTIONS`, depth-1 `PROPFIND`, a range `GET`, and a `PUT`; assert the PUT fans out on the server-side primary and replicas.
5. TERM and wait for `REMOTE_GATEWAY_PID`, then TERM and wait for `SERVER_PID`; set both variables empty.
6. Do not inspect the mount table and do not call `umount`.
7. Retain the existing assertions that the plaintext token is absent from the server identity and mount registry.

The default non-interactive run does not need this optional remote matrix to pass.

### 2.7 Acceptance criteria for the mode

A successful `OKDISK_E2E_NONINTERACTIVE=1` run must prove all of the following:

- It works in an SSH/agent shell with no console user.
- No code path launches `/sbin/mount_webdav` or `/sbin/umount`.
- Both `OKDiskVirtualCLI` and `OKDiskMountBroker` are built and executed.
- The foreground CLI owns a real loopback `NWListener` and serves the full listed DAV flow.
- The capability is random, 256-bit/base64url, emitted only in the private env-gated JSON response, and never persisted.
- HTTP statuses, ETag, Content-Range, lock token lifecycle, access log, replica fan-out, and cache object creation are asserted.
- A renamed-away primary produces `503` even with cached bytes; wrong capability and missing resource produce `404`.
- Broker mount/list/doctor/unmount/list operations traverse the real framed Unix socket.
- Every fixture and process is removed by the EXIT trap on both success and any intermediate failure.

## 3. Warning cleanup

Line numbers below use the current tree where possible; the reported numbers refer to the older warning-producing revision and have drifted.

### 3.1 `VirtualFolderDAVServer.swift`

| Reported area | Minimal source form | Why behavior is unchanged |
| --- | --- | --- |
| Around old line 515, response streaming | Keep the current direct `for await chunk in chunks { if !chunk.isEmpty { await send(chunk) } }`. Remove any surrounding `do`/`catch` and any `try`/`try?`. | `AsyncStream<Data>` iteration is non-throwing, so the old catch was unreachable. The same non-empty chunks are sent in the same order. |
| MKCOL around current 1016 | Keep the current `@discardableResult` on `VirtualFolderAccessBackend.mkdir` and both implementations. Do not add a redundant call-site discard. | The call still awaits completion and propagates every thrown error before returning HTTP 201. |
| DELETE around current 1054/1060/1061 | Keep `@discardableResult` for the authoritative delete; change intentional best-effort lock cleanup to `_ = try? await lockBackend.release(...)`. | Lock-release errors remain intentionally ignored; backend delete errors still propagate and map to DAV status. |
| MOVE around current 1089/1099 | Keep `@discardableResult` for rename; use `_ = try? await lockBackend.release(...)` for consumed source locks. | Rename remains awaited and authoritative; only post-success lock-release failures are ignored as before. |
| COPY around current 1137-1142 | Keep `@discardableResult` for mkdir/copy. The existing `_ = try? await backend.delete(...)` is already the explicit form for the currently best-effort overwrite deletion. | Status/error flow remains the same. Do not remove `try` or make authoritative mutations fire-and-forget. |

The current protocol-level annotations are at `VirtualFolderAccessBackend.swift` lines 70-82, and concrete local/remote methods also carry the annotation. Do not add `@discardableResult` to `commitUpload`: its `VirtualCommitResult.metadata.etag` is already used to form the PUT response.

For cross-toolchain quietness, make the three current best-effort release sites explicit:

```swift
_ = try? await lockBackend.release(token: lease.token)
```

### 3.2 Meaningful mutation results: do not silently erase the semantics

`VirtualFolderOpResult` is not meaningless. It reports `writtenStoreIDs` and `skippedOfflineStoreIDs`. `VirtualCommitResult` contains that operation result plus authoritative metadata. Also, `.partialCommit(committedStoreIDs:failedStoreID:primaryCommitted:)` is a thrown `VirtualFolderAccessError`, not a successful result.

Rules for the cleanup:

- Continue using `commit.metadata.etag` for PUT; never discard the whole commit result.
- A successful DAV mutation may legitimately skip offline non-primary replicas. That does not change the HTTP success status, but the result should eventually feed broker/activity telemetry. The broker record already has `skippedReplicas`, yet the current DAV callback only reports method/path, so that field is not updated by mutations. Track this as a correctness/observability follow-up rather than pretending the result has no value.
- Partial commits must continue to throw and map to HTTP 500. Never convert `try await` to `try?` merely to silence a warning.
- The depth-0 COPY overwrite path currently uses `try?` for destination deletion. `_ = try?` preserves behavior and removes warning ambiguity, but swallowing that error is a separate correctness decision and should be reviewed rather than generalized.
- Best-effort lock release returns `Void`; explicitly discarding `try?` is safe and behavior-preserving.

A stronger follow-up is to add an `onMutationResult(VirtualFolderOpResult)` callback to the DAV server and use it to update broker activity/skipped-replica state. That is not required to implement gateway-only E2E and should not be mixed into the minimal warning patch unless tests for that telemetry are added.

### 3.3 `Utilities.swift`

Keep the current immutable read count:

```swift
let n = read(sourceFD, buffer, chunkSize)
```

`n` is never reassigned; only `written` changes in the destination loop. Changing `var` to `let` has no runtime effect.

### 3.4 Adjacent access-log warning found on this host

The design-time compiler also reported that `FileHandle(forWritingAtPath:)` is non-throwing on this SDK. In both `VirtualFolderMountBroker.AccessLogWriter` and CLI `AccessLog`, replace:

```swift
self.handle = try? FileHandle(forWritingAtPath: path)
```

with:

```swift
self.handle = FileHandle(forWritingAtPath: path)
```

Keep the optional because the initializer can return `nil`. Also write `_ = FileManager.default.createFile(...)` if that SDK warns about the returned `Bool`. These are warning-only changes and preserve the existing failure behavior (logging silently disables itself when no handle can be opened).

The interrupted design-time build also emitted pre-existing Swift 6 async-context warnings in `VirtualFolderRPCSession.swift` and `VirtualFolderReadCache.swift`. They are outside the user-reported DAV/Utilities cluster and this proposal does not silently expand into that concurrency refactor; after the changes above, the build is quieter, not necessarily globally warning-free.

## 4. Verification plan

### 4.1 Add focused tests before running the scripts

Extend the executable `OKDiskCoreTests` suite with:

1. A `VirtualFolderMountSession` gateway-only test that injects the existing fake process runner/table, starts the session, performs `OPTIONS`, asserts a non-nil root URL/port, stops it, and asserts zero mount and zero umount invocations.
2. A filesystem-mode regression test retaining the exact uppercase `-S` arguments and unmount-before-gateway ordering.
3. A broker control test configured for gateway-only mode: `mountLocal`, `list`, `doctor`, `unmount`, empty `list`, and `shutdown`; assert no registry entry and zero helper invocations.
4. JSON tests proving `gatewayRootURL` appears only on a gateway-only live response and is absent from `okdisk-vfolder-mounts.json` and normal production records.
5. A shell-path test, or at minimum the real script run below, that fails if either mount helper is invoked in non-interactive mode.

### 4.2 Exact commands

OKDisk uses executable test runners rather than XCTest. Run unit/integration tests through the repository script:

```bash
OKDISK_BUILD_FLAGS="--disable-sandbox" ./scripts/test.sh
```

Build the CLI and broker as separate SwiftPM product invocations; do not combine multiple `--product` flags:

```bash
swift build --disable-sandbox --product OKDiskVirtualCLI
swift build --disable-sandbox --product OKDiskMountBroker
```

Check strict-shell syntax, then force fresh binaries for the non-interactive E2E:

```bash
/bin/bash -n ./scripts/e2e-virtual-mounts.sh
OKDISK_E2E_NONINTERACTIVE=1 \
OKDISK_FORCE_BUILD=1 \
OKDISK_BUILD_FLAGS="--disable-sandbox" \
  /bin/bash -u ./scripts/e2e-virtual-mounts.sh
```

Optionally exercise the remote gateway-only matrix:

```bash
OKDISK_E2E_NONINTERACTIVE=1 \
OKDISK_E2E_REMOTE=1 \
OKDISK_FORCE_BUILD=1 \
OKDISK_BUILD_FLAGS="--disable-sandbox" \
  /bin/bash -u ./scripts/e2e-virtual-mounts.sh
```

Finally, preserve the manual real-mount gate in a logged-in Terminal:

```bash
OKDISK_BUILD_FLAGS="--disable-sandbox" ./scripts/e2e-virtual-mounts.sh
```

### 4.3 Agent versus user verification

For this code-project host, invoke build/test shell commands with the tool option `bypass_sandbox=true`; `--disable-sandbox` in the command only disables SwiftPM's inner sandbox and is not a substitute. The non-interactive E2E itself is to be run by the user on their Mac as requested, so the agent can verify source diffs, unit tests, product builds, shell syntax, and the absence of mount-helper calls in unit tests, but must not claim the user's SSH/agent E2E passed until the user runs it.

During preparation of this design, the agent invoked the two product builds with `bypass_sandbox=true`. Compilation did not complete: the host reported `No space left on device` while emitting module-cache/diagnostic files and a Swift compiler/SDK build mismatch. Before that failure, the reported DAV/Utilities warnings did not reappear; the adjacent `VirtualFolderMountBroker.swift:704` non-throwing `try?` warning did appear. This is not a successful build and must not be treated as verification of an implementation.

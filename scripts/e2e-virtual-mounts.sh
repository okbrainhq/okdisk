#!/usr/bin/env bash
#
# e2e-virtual-mounts.sh — OKDisk virtual-mount end-to-end test.
#
# Two modes, dispatched by OKDISK_E2E_NONINTERACTIVE (see §1.1 validation):
#
#   1. DEFAULT (interactive, real mounts): performs REAL `/sbin/mount_webdav -S` mounts and MUST run
#      from a logged-in interactive Terminal on macOS (mount_webdav needs a GUI/console session). If
#      the code-project agent's outer Seatbelt profile denies `file-mount`, no shell flag can fix that
#      — run this in a normal Terminal. On macOS 26.4+ a direct custom path may prompt or be denied;
#      record that result and repeat via Finder "Connect to Server" to /Volumes as the compatibility
#      fallback (see IMPLEMENTATION_TICKETS.md §9 / T5.2) rather than weakening this test.
#
#   2. NON-INTERACTIVE (OKDISK_E2E_NONINTERACTIVE=1, gateway-only): exercises the SAME loopback DAV
#      gateway, HTTP/1.1 probes, access log, replica fan-out, cache, offline-primary semantics, and
#      broker control socket — but with NO mount syscall. It works in an SSH/agent shell with no
#      console user. No code path launches /sbin/mount_webdav or /sbin/umount.
#
# Flow (real mode): temporary config/primary/replica/cache/mountpoint/logs -> `mount ... --foreground`
# gateway in the background -> wait for readiness + statfs -> ordinary filesystem operations through
# the mount -> assertions on the access log, on-disk fan-out, offline behavior, and stale-state
# force-unmount.
#
# Flow (non-interactive mode): `mount ... --foreground --json` gateway in the background -> parse the
# env-gated gatewayRootURL from the flushed JSON (capability is random 256-bit base64url, 43 chars) ->
# exact curl --http1.1 probes (OPTIONS/PROPFIND/PUT/HEAD/range GET/MKCOL/COPY/MOVE/LOCK/UNLOCK/DELETE)
# -> access-log + cache + fan-out assertions -> offline-primary 503/404 mapping -> clean foreground
# shutdown -> broker mount/list/doctor/unmount/empty-list/shutdown over the real Unix control socket.
#
# Usage:
#   OKDISK_BUILD_FLAGS="--disable-sandbox" ./scripts/e2e-virtual-mounts.sh        # real mounts
#   OKDISK_E2E_NONINTERACTIVE=1 OKDISK_BUILD_FLAGS="--disable-sandbox" ./scripts/e2e-virtual-mounts.sh
#   OKDISK_E2E_NONINTERACTIVE=1 OKDISK_E2E_REMOTE=1 ... ./scripts/e2e-virtual-mounts.sh  # + remote matrix
#
# Environment:
#   OKDISK_BUILD_FLAGS       Flags for `swift build` (default "--disable-sandbox"; it only disables
#                            SwiftPM's inner sandbox).
#   OKDISK_FORCE_BUILD       Set to 1 to rebuild the CLI even if the binary already exists.
#   OKDISK_E2E_NONINTERACTIVE  Set to 1 for gateway-only mode (no mount syscall; SSH/agent safe).
#   OKDISK_E2E_REMOTE        Set to 1 (with NONINTERACTIVE=1) to also run the remote gateway matrix.

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

# ---------------------------------------------------------------------------
# §1.1 Environment defaults + validation.
# ---------------------------------------------------------------------------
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

# Match scripts/test.sh: keep SwiftPM caches inside the repo's .build so repeated runs are warm.
export CLANG_MODULE_CACHE_PATH="$ROOT/.build/clang-module-cache"
export SWIFTPM_HOME="$ROOT/.build/swiftpm-home"
mkdir -p "$CLANG_MODULE_CACHE_PATH" "$SWIFTPM_HOME"

BIN="$ROOT/.build/debug/OKDiskVirtualCLI"
BROKER_BIN="$ROOT/.build/debug/OKDiskMountBroker"

# ---------------------------------------------------------------------------
# Build the CLI + broker binaries if missing (or a rebuild was forced).
# ---------------------------------------------------------------------------
if [[ ! -x "$BIN" || "$OKDISK_FORCE_BUILD" == "1" ]]; then
  echo ">> building okdisk-vfolder (OKDiskVirtualCLI)..."
  # shellcheck disable=SC2086  # OKDISK_BUILD_FLAGS is intentionally word-split.
  swift build --product OKDiskVirtualCLI $OKDISK_BUILD_FLAGS
fi
[[ -x "$BIN" ]] || { echo "FAIL: CLI binary not found after build: $BIN" >&2; exit 1; }
if [[ ! -x "$BROKER_BIN" || "$OKDISK_FORCE_BUILD" == "1" ]]; then
  echo ">> building OKDiskMountBroker..."
  # shellcheck disable=SC2086  # OKDISK_BUILD_FLAGS is intentionally word-split.
  swift build --product OKDiskMountBroker $OKDISK_BUILD_FLAGS
fi
[[ -x "$BROKER_BIN" ]] || { echo "FAIL: broker binary not found after build: $BROKER_BIN" >&2; exit 1; }
# The CLI/app launcher resolves the broker via OKDISK_MOUNT_BROKER first. The broker inherits
# OKDISK_E2E_NONINTERACTIVE=1 and converts it into Configuration.executionMode == .gatewayOnly.
export OKDISK_MOUNT_BROKER="$BROKER_BIN"

# ---------------------------------------------------------------------------
# §1.2 Temp fixtures (one block, BEFORE mkdir and BEFORE the trap: every path and every optional
# process variable exists before any cleanup can run).
# ---------------------------------------------------------------------------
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

# ---------------------------------------------------------------------------
# §1.3 Mode-aware, failure-safe cleanup. Tolerates empty variables, preserves the original exit
# status, and NEVER invokes umount in non-interactive mode. Real-mode trap order is EXACT (T3.3):
# umount (or umount -f) -> poll mount table gone -> TERM gateway -> wait -> rm -rf fixtures.
# ---------------------------------------------------------------------------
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

# ---------------------------------------------------------------------------
# Assertion helpers (arity-checked) + JSON helpers. Defined before common setup.
# ---------------------------------------------------------------------------
fail() { echo "FAIL: $*" >&2; exit 1; }

assert_contains() { # <haystack> <needle> <label>
  [[ $# -eq 3 ]] || fail "internal: assert_contains expects 3 arguments"
  local haystack="$1" needle="$2" label="$3"
  case "$haystack" in
    *"$needle"*) ;;
    *) fail "$label: expected output to contain '$needle', got: $haystack" ;;
  esac
}

assert_not_contains() { # <haystack> <needle> <label>
  [[ $# -eq 3 ]] || fail "internal: assert_not_contains expects 3 arguments"
  local haystack="$1" needle="$2" label="$3"
  case "$haystack" in
    *"$needle"*) fail "$label: expected output to NOT contain '$needle', got: $haystack" ;;
    *) ;;
  esac
}

assert_file_exists() { # <path> <label>
  [[ $# -eq 2 ]] || fail "internal: assert_file_exists expects 2 arguments"
  [[ -e "$1" ]] || fail "$2: expected path to exist: $1"
}

assert_file_absent() { # <path> <label>
  [[ $# -eq 2 ]] || fail "internal: assert_file_absent expects 2 arguments"
  [[ ! -e "$1" ]] || fail "$2: expected path to be absent: $1"
}

assert_file_content() { # <path> <expected> <label>
  [[ $# -eq 3 ]] || fail "internal: assert_file_content expects 3 arguments"
  [[ -f "$1" ]] || fail "$3: expected file to exist: $1"
  local actual
  actual="$(cat "$1")"
  [[ "$actual" == "$2" ]] || fail "$3: file '$1' expected content '$2', got '$actual'"
}

assert_eq() { # <actual> <expected> <label>
  [[ $# -eq 3 ]] || fail "internal: assert_eq expects 3 arguments"
  [[ "$1" == "$2" ]] || fail "$3: expected '$2', got '$1'"
}

assert_dir_exists() { # <path> <label>
  [[ $# -eq 2 ]] || fail "internal: assert_dir_exists expects 2 arguments"
  [[ -d "$1" ]] || fail "$2: expected directory: $1"
}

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

# Bounded background-job timeout (no GNU `timeout` on stock macOS): runs `cat <path>`, returns 124 if
# it is still alive after <seconds>, else cat's exit status.
read_with_timeout() { # <seconds> <path>
  [[ $# -eq 2 ]] || fail "internal: read_with_timeout expects seconds and path"
  local seconds="$1" path="$2" bg status=0 guard=0
  ( cat "$path" >/dev/null 2>&1 ) &
  bg=$!
  while kill -0 "$bg" 2>/dev/null && (( guard < seconds * 10 )); do
    sleep 0.1
    guard=$((guard + 1))
  done
  if kill -0 "$bg" 2>/dev/null; then
    kill -KILL "$bg" 2>/dev/null || true
    wait "$bg" 2>/dev/null || true
    return 124
  fi
  wait "$bg" 2>/dev/null || status=$?
  return "$status"
}

# Run the CLI against the e2e config.
vf() { "$BIN" --config "$CONFIG" "$@"; }

echo ">> workspace: $WS"
echo ">> fixtures: primary=$PRIMARY replica1=$REPLICA1 replica2=$REPLICA2 mount=$MOUNT_POINT"
if [[ "$E2E_NONINTERACTIVE" == "1" ]]; then
  echo ">> mode: NON-INTERACTIVE (gateway-only; no mount syscall)"
else
  echo ">> mode: INTERACTIVE (real /sbin/mount_webdav mounts)"
fi

# ===========================================================================
echo ">> [0] COMMON SETUP: destinations, virtual folder, primary discovery"
# ===========================================================================
for d in "$PRIMARY" "$REPLICA1" "$REPLICA2"; do
  out="$(vf dest-attach "$d")"
  assert_contains "$out" "attached destination" "dest-attach $d"
done

# Primary is chosen by store-ID sort inside the engine, NOT by fixture name/order. Discover it.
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
echo ">> primary: $PRIMARY_ROOT (non-primary replica for offline tests: $NON_PRIMARY_ROOT)"

# ===========================================================================
# run_real_mount_e2e — the original interactive flow (byte-for-byte semantics preserved).
# ===========================================================================
run_real_mount_e2e() {
  # Assertion 1 (before mount): the underlying mountpoint is empty.
  [[ -z "$(ls -A "$MOUNT_POINT")" ]] || fail "assertion 1: mountpoint must be empty BEFORE mount"

  # =========================================================================
  echo ">> [1] REAL MOUNT (background foreground gateway, readiness + statfs)"
  # =========================================================================
  OKDISK_VMOUNT_CACHE_DIR="$CACHE" OKDISK_VMOUNT_ACCESS_LOG="$ACCESS_LOG" \
    "$BIN" --config "$CONFIG" mount notes --at "$MOUNT_POINT" --foreground > "$GATEWAY_LOG" 2>&1 &
  GATEWAY_PID=$!

  # Wait for readiness: the CLI prints "mounted ... at ..." only after statfs verification.
  local guard=0
  while (( guard < 200 )); do
    grep -q "mounted notes at" "$GATEWAY_LOG" 2>/dev/null && break
    kill -0 "$GATEWAY_PID" 2>/dev/null || fail "gateway exited early; log:
$(cat "$GATEWAY_LOG")"
    sleep 0.1
    guard=$((guard + 1))
  done
  grep -q "mounted notes at" "$GATEWAY_LOG" 2>/dev/null || fail "gateway did not become ready; log:
$(cat "$GATEWAY_LOG")"
  # Readiness also requires a real mount-table row (statfs verification already happened in the CLI).
  mount_table_has "$MOUNT_POINT" || fail "mount table has no row for $MOUNT_POINT"
  echo "   gateway pid $GATEWAY_PID; mounted at $MOUNT_POINT"

  # =========================================================================
  echo ">> [1b] M5 BROKER MODE: mount survives the CLI, mounts/mount-doctor/unmount via the broker"
  # =========================================================================
  # Without --foreground, `mount` spawns the long-lived broker and RETURNS — the mount must survive
  # this CLI process and appear in the mount table.
  mkdir -p "$BROKER_CACHE"
  out="$(OKDISK_VMOUNT_CACHE_DIR="$BROKER_CACHE" vf mount notes --at "$BROKER_MOUNT")"
  assert_contains "$out" "mounted notes at" "broker-mode mount reports readiness"
  mount_table_has "$BROKER_MOUNT" || fail "broker-mode mount has no mount-table row for $BROKER_MOUNT"
  echo "   broker-mode mount persists after the CLI exited: $BROKER_MOUNT"

  # mounts lists the broker-owned mount (requested + actual paths).
  out="$(vf mounts)"
  assert_contains "$out" "notes" "mounts lists the broker-owned mount"
  out="$(vf mounts --verbose)"
  assert_contains "$out" "broker: pid" "mounts --verbose reports the broker identity"

  # mount-doctor runs against the broker and reports the live state.
  out="$(vf mount-doctor --at "$BROKER_MOUNT")"
  assert_contains "$out" "Mount Doctor" "mount-doctor renders"
  assert_contains "$out" "broker:" "mount-doctor reports broker state"
  assert_contains "$out" "mounts:" "mount-doctor reports mounts"

  # §1.4.7 Capture the broker PID from mount-doctor --json BEFORE unmounting its last session
  # (mounts --verbose after an empty list prints no broker identity and would leak the broker).
  DOCTOR_JSON="$LOGS/mount-doctor.json"
  vf --json mount-doctor --at "$BROKER_MOUNT" >"$DOCTOR_JSON"
  assert_eq "$(json_get "$DOCTOR_JSON" brokerAlive)" "true" "mount-doctor broker alive"
  BROKER_PID="$(json_get "$DOCTOR_JSON" brokerPID)"
  [[ "$BROKER_PID" =~ ^[1-9][0-9]*$ ]] || fail "invalid broker PID from mount-doctor: $BROKER_PID"

  # A normal filesystem write through the broker-owned mount fans out to the destinations.
  echo -n "via-broker" > "$BROKER_MOUNT/broker.txt"
  for d in "$PRIMARY" "$REPLICA1" "$REPLICA2"; do
    assert_file_content "$d/virtual/notes/broker.txt" "via-broker" "broker-mount write on $d"
  done

  # unmount via the broker: the CLI asks the broker, which unmounts FIRST and stops the gateway.
  out="$(vf unmount notes)"
  assert_contains "$out" "unmounted notes from" "broker-mode unmount"
  mount_table_has "$BROKER_MOUNT" && fail "broker-mode mount must be gone after unmount"
  out="$(vf mounts)"
  assert_not_contains "$out" "notes" "mounts no longer lists the broker mount"
  # The broker keeps running (it is long-lived); the EXIT trap stops it via stop_pid.
  echo "   broker pid $BROKER_PID; broker phase passed"

  # =========================================================================
  echo ">> [2] CREATE FILES THROUGH THE MOUNT (PUT / edit / truncate / mkdir)"
  # =========================================================================
  echo -n "hello from the mount" > "$MOUNT_POINT/hello.txt"
  printf 'line one\nline two\n' > "$MOUNT_POINT/notes.txt"
  mkdir -p "$MOUNT_POINT/docs"
  echo -n "guide" > "$MOUNT_POINT/docs/guide.md"
  # Truncate (edit): grow then shrink an existing file.
  echo -n "grow me" > "$MOUNT_POINT/trunc.txt"
  truncate -s 0 "$MOUNT_POINT/trunc.txt"
  [[ -s "$MOUNT_POINT/trunc.txt" ]] && fail "truncate to 0 bytes should empty the file"
  echo -n "shrunk" > "$MOUNT_POINT/trunc.txt"
  # Large file (bounded transfer) and a sparse file (1 MiB of holes — real >4 GiB sparse is a manual
  # matrix item; WebDAVFS may or may not preserve sparseness, we assert size + fan-out only).
  dd if=/dev/urandom of="$MOUNT_POINT/large.bin" bs=1m count=8 status=none
  truncate -s 1048576 "$MOUNT_POINT/sparse.bin"
  [[ "$(stat -f %z "$MOUNT_POINT/sparse.bin")" == "1048576" ]] || fail "sparse file size mismatch"

  # Every mutation reached the primary + every online replica.
  for d in "$PRIMARY" "$REPLICA1" "$REPLICA2"; do
    assert_file_content "$d/virtual/notes/hello.txt" "hello from the mount" "on-disk $d hello.txt"
    assert_file_content "$d/virtual/notes/docs/guide.md" "guide" "on-disk $d docs/guide.md"
    assert_file_exists "$d/virtual/notes/large.bin" "on-disk $d large.bin"
    assert_file_exists "$d/virtual/notes/sparse.bin" "on-disk $d sparse.bin"
    [[ "$(stat -f %z "$d/virtual/notes/sparse.bin")" == "1048576" ]] || fail "on-disk $d sparse size"
  done

  # =========================================================================
  echo ">> [3] READ PATH: ls = PROPFIND only; open one file = GET only for that path"
  # =========================================================================
  : > "$ACCESS_LOG"
  ls -la "$MOUNT_POINT" >/dev/null
  sleep 0.2
  access_log="$(cat "$ACCESS_LOG")"
  assert_contains "$access_log" "PROPFIND" "ls must log PROPFIND"
  # Assertion 2: enumerating must not GET existing payload bodies.
  assert_not_contains "$access_log" "GET " "ls must log NO GET for existing payloads"

  : > "$ACCESS_LOG"
  cat "$MOUNT_POINT/hello.txt" >/dev/null
  sleep 0.2
  access_log="$(cat "$ACCESS_LOG")"
  # Assertion 3: opening one file logs GET only for that path.
  assert_contains "$access_log" "GET hello.txt" "opening hello.txt must log GET hello.txt"
  assert_not_contains "$access_log" "GET docs/guide.md" "GET must NOT touch other paths"
  assert_not_contains "$access_log" "GET large.bin" "GET must NOT touch unrelated files"
  # 0-byte / Unicode / large / sparse files are GETtable on demand.
  for f in trunc.txt unicode-名前.txt large.bin sparse.bin; do
    : > "$ACCESS_LOG"
    if [[ -e "$MOUNT_POINT/$f" ]]; then
      cat "$MOUNT_POINT/$f" >/dev/null 2>&1 || true
      sleep 0.2
      if grep -q "GET $f" "$ACCESS_LOG" 2>/dev/null; then
        echo "   (GET observed for $f)"
      else
        echo "   (no GET logged for $f — WebDAVFS may have served it from its own cache; non-fatal)"
      fi
    fi
  done
  # (A byte range appears whenever WebDAVFS chooses one; we cannot force it, so it is recorded, not asserted.)

  # =========================================================================
  echo ">> [4] SAFE-SAVE (temp + MOVE), COPY, RENAME, DELETE reach primary + replicas"
  # =========================================================================
  # Editor-style safe-save: write a temp file, then rename it over the target.
  echo -n "safe-saved" > "$MOUNT_POINT/.hello.txt.tmp-$$"
  mv "$MOUNT_POINT/.hello.txt.tmp-$$" "$MOUNT_POINT/hello.txt"
  for d in "$PRIMARY" "$REPLICA1" "$REPLICA2"; do
    assert_file_content "$d/virtual/notes/hello.txt" "safe-saved" "safe-save on $d"
    assert_file_absent "$d/virtual/notes/.hello.txt.tmp-$$" "temp file must not persist on $d"
  done

  # COPY (cp), rename (mv), mkdir, delete.
  cp "$MOUNT_POINT/hello.txt" "$MOUNT_POINT/copied.txt"
  mv "$MOUNT_POINT/notes.txt" "$MOUNT_POINT/renamed.txt"
  rm "$MOUNT_POINT/trunc.txt"
  for d in "$PRIMARY" "$REPLICA1" "$REPLICA2"; do
    assert_file_content "$d/virtual/notes/copied.txt" "safe-saved" "cp on $d"
    assert_file_content "$d/virtual/notes/renamed.txt" "line one" "mv on $d"
    assert_file_absent "$d/virtual/notes/notes.txt" "mv source gone on $d"
    assert_file_absent "$d/virtual/notes/trunc.txt" "rm on $d"
  done

  # =========================================================================
  echo ">> [5] OFFLINE REPLICA: succeeds + activity; OFFLINE PRIMARY: visible failure"
  # =========================================================================
  # Non-primary offline: the write still succeeds (skipped + reported internally), the file lands on
  # the primary + remaining online replica, and the access log records the PUT.
  mv "$NON_PRIMARY_ROOT" "$NON_PRIMARY_OFFLINE"
  echo -n "replica-down" > "$MOUNT_POINT/replica-down.txt"
  for d in "$PRIMARY" "$REPLICA1" "$REPLICA2"; do
    [[ "$d" == "$NON_PRIMARY_ROOT" ]] && continue
    assert_file_content "$d/virtual/notes/replica-down.txt" "replica-down" "offline-replica write on $d"
  done
  assert_file_absent "$NON_PRIMARY_OFFLINE/virtual/notes/replica-down.txt" "offline replica must not receive the write"
  sleep 0.2
  assert_contains "$(cat "$ACCESS_LOG")" "PUT replica-down.txt" "offline-replica write appears in mount activity"
  mv "$NON_PRIMARY_OFFLINE" "$NON_PRIMARY_ROOT"

  # Primary offline: reads and writes fail visibly — the gateway never serves cache-authoritative
  # success (every GET re-validates against the primary; every PUT preflights the primary).
  mv "$PRIMARY_ROOT" "$PRIMARY_OFFLINE"
  echo "   (primary offline; expecting bounded I/O failures)"
  set +e
  cat "$MOUNT_POINT/hello.txt" >/dev/null 2>&1
  read_failed=$?
  echo -n "should-not-land" > "$MOUNT_POINT/never.txt" 2>/dev/null
  write_failed=$?
  set -e
  [[ $read_failed -ne 0 ]] || fail "offline primary must fail reads (never cache-authoritative success)"
  [[ $write_failed -ne 0 ]] || fail "offline primary must fail writes"
  for d in "$PRIMARY" "$REPLICA1" "$REPLICA2"; do
    assert_file_absent "$d/virtual/notes/never.txt" "failed write must not land anywhere"
  done
  mv "$PRIMARY_OFFLINE" "$PRIMARY_ROOT"
  # The failed write did not appear in the tree (gateway never promoted it).
  assert_file_absent "$PRIMARY_ROOT/virtual/notes/never.txt" "failed write must not land on the primary after recovery"

  # =========================================================================
  if [[ "${OKDISK_E2E_REMOTE:-0}" == "1" ]]; then
    echo ">> [5b] REMOTE ON-DEMAND MOUNT (opt-in OKDISK_E2E_REMOTE=1): v2 auth, NO initial tree copy"
    # =========================================================================
    mkdir -p "$REMOTE_MOUNT" "$REMOTE_CACHE" "$REMOTE_LOGS"

    # Authenticated v2 server (port 0 -> parse the bound port from its log).
    "$BIN" --config "$CONFIG" serve --port 0 --token-file "$TOKEN_FILE" > "$REMOTE_LOGS/server.log" 2>&1 &
    SERVER_PID=$!
    local guard=0
    while (( guard < 200 )); do
      grep -q "serving virtual folders" "$REMOTE_LOGS/server.log" 2>/dev/null && break
      kill -0 "$SERVER_PID" 2>/dev/null || fail "RPC server exited early; log:
$(cat "$REMOTE_LOGS/server.log")"
      sleep 0.1
      guard=$((guard + 1))
    done
    grep -q "serving virtual folders" "$REMOTE_LOGS/server.log" 2>/dev/null || fail "RPC server did not start; log:
$(cat "$REMOTE_LOGS/server.log")"
    SERVER_PORT="$(
      /usr/bin/grep -o '127\.0\.0\.1:[0-9]*' "$REMOTE_LOGS/server.log" \
        | /usr/bin/sed -n '1{s/.*://;p;}' || true
    )"
    [[ -n "$SERVER_PORT" ]] || fail "could not parse the RPC server port; log:
$(cat "$REMOTE_LOGS/server.log")"
    [[ -s "$TOKEN_FILE" ]] || fail "serve did not create the token file"
    # Token secrecy: the server identity document must contain the hash, never the plaintext token.
    if grep -Fq "$(cat "$TOKEN_FILE")" "$WS/okdisk-vfolder-server.json" 2>/dev/null; then
      fail "okdisk-vfolder-server.json must never contain the plaintext token"
    fi

    # Remote mount: a LOCAL loopback DAV gateway backed by the RPC server (M4 on-demand).
    OKDISK_VMOUNT_CACHE_DIR="$REMOTE_CACHE" OKDISK_VMOUNT_ACCESS_LOG="$REMOTE_LOGS/access.log" \
      "$BIN" --config "$CONFIG" remote-mount notes --at "$REMOTE_MOUNT" --host 127.0.0.1 --port "$SERVER_PORT" --token-file "$TOKEN_FILE" --foreground \
      > "$REMOTE_LOGS/gateway.log" 2>&1 &
    REMOTE_GATEWAY_PID=$!
    guard=0
    while (( guard < 300 )); do
      grep -q "remote-mounted notes from" "$REMOTE_LOGS/gateway.log" 2>/dev/null && break
      kill -0 "$REMOTE_GATEWAY_PID" 2>/dev/null || fail "remote gateway exited early; log:
$(cat "$REMOTE_LOGS/gateway.log")"
      sleep 0.1
      guard=$((guard + 1))
    done
    grep -q "remote-mounted notes from" "$REMOTE_LOGS/gateway.log" 2>/dev/null || fail "remote gateway did not mount; log:
$(cat "$REMOTE_LOGS/gateway.log")"
    mount_table_has "$REMOTE_MOUNT" || fail "remote mount-table row missing for $REMOTE_MOUNT"

    # Assertion 4: remote mounting performs NO initial tree copy (no GET before any I/O).
    sleep 0.2
    assert_not_contains "$(cat "$REMOTE_LOGS/access.log")" "GET " "remote mount must not transfer existing payloads"

    # ls = PROPFIND only (no GET); opening one file GETs only that path.
    ls -la "$REMOTE_MOUNT" >/dev/null
    sleep 0.2
    remote_access="$(cat "$REMOTE_LOGS/access.log")"
    assert_contains "$remote_access" "PROPFIND" "remote ls logs PROPFIND"
    assert_not_contains "$remote_access" "GET " "remote ls must log NO GET for existing payloads"

    cat "$REMOTE_MOUNT/hello.txt" >/dev/null
    sleep 0.2
    remote_access="$(cat "$REMOTE_LOGS/access.log")"
    assert_contains "$remote_access" "GET hello.txt" "remote open logs GET hello.txt"
    assert_not_contains "$remote_access" "GET large.bin" "remote GET must not touch unrelated files"

    # Writes through the remote mount fan out to primary + replicas on the SERVER side.
    echo -n "via-remote" > "$REMOTE_MOUNT/remote.txt"
    for d in "$PRIMARY" "$REPLICA1" "$REPLICA2"; do
      assert_file_content "$d/virtual/notes/remote.txt" "via-remote" "remote write on $d"
    done

    # Cleanup: unmount the remote mount first, then TERM the remote gateway + server. The global trap
    # owns the same ordering on failure; clear the PIDs/paths here so it does not signal a reused PID.
    /sbin/umount "$REMOTE_MOUNT" 2>/dev/null || /sbin/umount -f "$REMOTE_MOUNT" 2>/dev/null || true
    guard=0
    while mount_table_has "$REMOTE_MOUNT" && (( guard < 200 )); do
      sleep 0.1
      guard=$((guard + 1))
    done
    mount_table_has "$REMOTE_MOUNT" && fail "remote mount did not unmount"
    stop_pid "${REMOTE_GATEWAY_PID:-}"
    stop_pid "${SERVER_PID:-}"
    REMOTE_GATEWAY_PID=""
    SERVER_PID=""
    # The mount registry must never contain the token.
    if grep -Fq "$(cat "$TOKEN_FILE")" "$WS/okdisk-vfolder-mounts.json" 2>/dev/null; then
      fail "okdisk-vfolder-mounts.json must never contain the token"
    fi
    echo "   remote on-demand phase passed (no initial tree copy, per-path GET, server-side fan-out)"
  fi

  # =========================================================================
  echo ">> [6] KILL THE FOREGROUND GATEWAY: bounded failure + stale state force-unmount"
  # =========================================================================
  kill -KILL "$GATEWAY_PID" 2>/dev/null || true
  wait "$GATEWAY_PID" 2>/dev/null || true
  GATEWAY_PID=""
  echo "   gateway killed; the mount is stale (server dead, mount-table row still present)"

  # Reads against the dead gateway fail in bounded time (no hang; no GNU timeout dependency).
  set +e
  read_with_timeout 5 "$MOUNT_POINT/hello.txt"
  killed_read=$?
  set -e
  [[ $killed_read -ne 0 ]] || fail "reads after gateway death must fail (bounded)"
  [[ $killed_read -ne 124 ]] || fail "reads after gateway death must not hang (timeout)"

  # Stale registry state is force-unmountable: unmount --force validates the live mount-table row,
  # unmounts -f, and cleans the entry even though the owner is dead (PID identity check → no signal).
  out="$(vf unmount notes --force)"
  assert_contains "$out" "unmounted notes from" "unmount --force cleans the stale mount"

  # =========================================================================
  echo ">> [7] FINAL: mountpoint empty after unmount (assertion 1), registry clean"
  # =========================================================================
  mount_table_has "$MOUNT_POINT" && fail "mount table must be empty after unmount"
  ps -p "${GATEWAY_PID:-0}" -o pid=,command= 2>/dev/null || true
  [[ -z "$(ls -A "$MOUNT_POINT")" ]] || fail "assertion 1: mountpoint must be empty AFTER unmount"
  out="$(vf mounts)"
  assert_not_contains "$out" "notes" "mounts no longer lists notes after unmount"

  echo ""
  echo "E2E PASSED: real WebDAV mount (mount/unmount lifecycle, PROPFIND-no-GET listing, per-path GET,"
  echo "fan-out of PUT/safe-save/COPY/rename/mkdir/delete, offline semantics, stale force-unmount)."
}

# ===========================================================================
# run_noninteractive_e2e — gateway-only mode (§2.3/§2.4/§2.5/§2.6): loopback DAV without any mount
# syscall. No /sbin/mount_webdav, no /sbin/umount, no mount-table reads.
# ===========================================================================
run_noninteractive_e2e() {
  # Assertion 1 (before start): the gateway-only label directory is empty.
  [[ -z "$(ls -A "$MOUNT_POINT")" ]] || fail "assertion 1: mountpoint must be empty BEFORE start"

  # =========================================================================
  echo ">> [N1] GATEWAY-ONLY FOREGROUND GATEWAY: readiness via env-gated --json response"
  # =========================================================================
  OKDISK_VMOUNT_CACHE_DIR="$CACHE" OKDISK_VMOUNT_ACCESS_LOG="$ACCESS_LOG" \
    "$BIN" --config "$CONFIG" --json mount notes --at "$MOUNT_POINT" --foreground \
    >"$GATEWAY_LOG" 2>&1 &
  GATEWAY_PID=$!

  ROOT_URL="$(wait_for_json_key "$GATEWAY_PID" "$GATEWAY_LOG" gatewayRootURL)"
  GATEWAY_PORT="$(json_get "$GATEWAY_LOG" gatewayPort)"
  CAPABILITY="${ROOT_URL%/}"
  CAPABILITY="${CAPABILITY##*/}"

  [[ "$GATEWAY_PORT" =~ ^[0-9]+$ ]] || fail "invalid gatewayPort: $GATEWAY_PORT"
  [[ ${#CAPABILITY} -eq 43 ]] || fail "expected a 256-bit base64url capability, got ${#CAPABILITY} chars"
  [[ "$ROOT_URL" == "http://127.0.0.1:$GATEWAY_PORT/dav/v1/$CAPABILITY/" ]] \
    || fail "unexpected loopback capability URL: $ROOT_URL"
  assert_eq "$(json_get "$GATEWAY_LOG" filesystemMounted)" "false" "foreground gateway-only marker"
  BASE_URL="${ROOT_URL%/}"
  echo "   gateway pid $GATEWAY_PID; capability length ${#CAPABILITY}; port $GATEWAY_PORT"

  # =========================================================================
  echo ">> [N2] EXACT HTTP/1.1 PROBES + ACCESS-LOG + CACHE + FAN-OUT ASSERTIONS"
  # =========================================================================
  HTTP_HEADERS="$LOGS/http-headers"
  HTTP_BODY="$LOGS/http-body"
  HTTP_CODE=""

  request() { # <label> <expected-code> <curl arguments...>
    [[ $# -ge 3 ]] || fail "internal: request expects label, status, and curl args"
    local label="$1" expected="$2"
    shift 2
    : >"$HTTP_HEADERS"
    : >"$HTTP_BODY"
    # `curl --head` prints the response HEADERS into --output on macOS, which would pollute the body
    # file; route it to /dev/null so the "HEAD has no body" assertion reads the empty capture.
    local out_target="$HTTP_BODY" a
    for a in "$@"; do [[ "$a" == "--head" ]] && out_target="/dev/null" && break; done
    local code
    if ! code="$(/usr/bin/curl --http1.1 --silent --show-error \
        --connect-timeout 2 --max-time 10 \
        --dump-header "$HTTP_HEADERS" --output "$out_target" \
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

  # -- OPTIONS and PROPFIND depth 0 --
  request "OPTIONS root" 200 -X OPTIONS "$ROOT_URL"
  assert_eq "$(header_value DAV)" "1, 2" "OPTIONS DAV class"
  assert_contains "$(header_value Allow)" "PROPFIND" "OPTIONS Allow"
  assert_contains "$(header_value Allow)" "LOCK" "OPTIONS Allow"
  assert_eq "$(header_value MS-Author-Via)" "DAV" "OPTIONS MS-Author-Via"

  request "PROPFIND root depth 0" 207 -X PROPFIND -H 'Depth: 0' "$ROOT_URL"
  assert_contains "$(cat "$HTTP_BODY")" '<D:multistatus' "root multistatus"
  assert_contains "$(cat "$HTTP_BODY")" "<D:href>/dav/v1/$CAPABILITY/</D:href>" "root href"
  assert_contains "$(cat "$HTTP_BODY")" '<D:collection/>' "root collection"

  # -- PUT, HEAD, range GET, ETag, cache, and fan-out --
  HELLO_PAYLOAD="$WS/hello.payload"
  printf '%s' 'hello from HTTP' >"$HELLO_PAYLOAD"
  HELLO_SIZE="$(wc -c <"$HELLO_PAYLOAD" | tr -d ' ')"

  request "PUT hello" 201 -X PUT --data-binary @"$HELLO_PAYLOAD" "$BASE_URL/hello.txt"
  PUT_ETAG="$(header_value ETag)"
  [[ -n "$PUT_ETAG" ]] || fail "PUT hello did not return ETag"
  for d in "$PRIMARY" "$REPLICA1" "$REPLICA2"; do
    assert_file_content "$d/virtual/notes/hello.txt" 'hello from HTTP' "PUT fan-out on $d"
  done

  # `request` routes --head output to /dev/null (macOS curl prints HEAD headers into --output);
  # the empty HTTP_BODY capture proves the response had no body.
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

  # -- MKCOL, depth-1 listing, COPY, and MOVE --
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

  # -- LOCK, lock enforcement, UNLOCK, and DELETE --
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

  # -- Access-log assertions (callback writes `<utc> <METHOD> <relative-path>`; synchronized) --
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

  # -- Offline-primary 503 and 404 mapping --
  echo ">> [N3] OFFLINE PRIMARY: 503 with cached bytes; wrong capability / missing resource = 404"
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

  # =========================================================================
  echo ">> [N4] FOREGROUND SHUTDOWN (clean stop; label dir stays empty)"
  # =========================================================================
  kill -TERM "$GATEWAY_PID"
  wait "$GATEWAY_PID" || fail "foreground gateway did not stop cleanly"
  GATEWAY_PID=""
  [[ -z "$(ls -A "$MOUNT_POINT")" ]] || fail "gateway-only mount label directory must stay empty"

  # =========================================================================
  echo ">> [N5] BROKER CONTROL FLOW (real executable + framed Unix socket; gateway-only)"
  # =========================================================================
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
  local guard=0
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

  # =========================================================================
  # §2.6 Optional remote matrix (gateway-only; default run does not need it).
  # =========================================================================
  if [[ "${OKDISK_E2E_REMOTE:-0}" == "1" ]]; then
    echo ">> [N6] REMOTE GATEWAY-ONLY (opt-in OKDISK_E2E_REMOTE=1): v2 auth, gateway-only"
    mkdir -p "$REMOTE_MOUNT" "$REMOTE_CACHE" "$REMOTE_LOGS"

    # Authenticated v2 server (port 0 -> parse the bound port from the flushed JSON).
    "$BIN" --config "$CONFIG" serve --port 0 --token-file "$TOKEN_FILE" --json \
      >"$REMOTE_LOGS/server.log" 2>&1 &
    SERVER_PID=$!
    SERVER_PORT="$(wait_for_json_key "$SERVER_PID" "$REMOTE_LOGS/server.log" port)"
    [[ "$SERVER_PORT" =~ ^[0-9]+$ ]] || fail "invalid server port: $SERVER_PORT"
    [[ -s "$TOKEN_FILE" ]] || fail "serve did not create the token file"
    if grep -Fq "$(cat "$TOKEN_FILE")" "$WS/okdisk-vfolder-server.json" 2>/dev/null; then
      fail "okdisk-vfolder-server.json must never contain the plaintext token"
    fi

    # Remote gateway-only mount (env-gated JSON readiness, no mount syscall, no mount-table reads).
    OKDISK_VMOUNT_CACHE_DIR="$REMOTE_CACHE" \
      "$BIN" --config "$CONFIG" remote-mount notes --at "$REMOTE_MOUNT" --host 127.0.0.1 \
      --port "$SERVER_PORT" --token-file "$TOKEN_FILE" --foreground --json \
      >"$REMOTE_LOGS/gateway.log" 2>&1 &
    REMOTE_GATEWAY_PID=$!
    REMOTE_ROOT_URL="$(wait_for_json_key "$REMOTE_GATEWAY_PID" "$REMOTE_LOGS/gateway.log" gatewayRootURL)"
    REMOTE_PORT="$(json_get "$REMOTE_LOGS/gateway.log" gatewayPort)"
    [[ "$REMOTE_ROOT_URL" == http://127.0.0.1:"$REMOTE_PORT"/dav/v1/*/ ]] \
      || fail "bad remote gateway capability URL: $REMOTE_ROOT_URL"
    REMOTE_BASE="${REMOTE_ROOT_URL%/}"

    request "remote OPTIONS" 200 -X OPTIONS "$REMOTE_ROOT_URL"
    request "remote PROPFIND depth 1" 207 -X PROPFIND -H 'Depth: 1' "$REMOTE_ROOT_URL"
    assert_contains "$(cat "$HTTP_BODY")" "/dav/v1/$(basename "$REMOTE_ROOT_URL")/hello.txt" "remote depth-1 file"
    request "remote range GET" 206 -H 'Range: bytes=0-4' "$REMOTE_BASE/hello.txt"
    assert_eq "$(cat "$HTTP_BODY")" 'hello' "remote range GET bytes"
    request "remote PUT" 201 -X PUT --data-binary 'via-remote-gateway' "$REMOTE_BASE/remote.txt"
    for d in "$PRIMARY" "$REPLICA1" "$REPLICA2"; do
      assert_file_content "$d/virtual/notes/remote.txt" 'via-remote-gateway' "remote PUT fan-out on $d"
    done

    # Token secrecy: the gateway-only broker never writes a registry entry, so the mounts registry
    # either does not exist or must not contain the plaintext token.
    if grep -Fq "$(cat "$TOKEN_FILE")" "$WS/okdisk-vfolder-mounts.json" 2>/dev/null; then
      fail "okdisk-vfolder-mounts.json must never contain the token"
    fi

    # TERM + wait for the remote gateway, then the server; clear the PIDs so the trap skips them.
    kill -TERM "$REMOTE_GATEWAY_PID"
    wait "$REMOTE_GATEWAY_PID" || fail "remote gateway did not stop cleanly"
    REMOTE_GATEWAY_PID=""
    kill -TERM "$SERVER_PID"
    wait "$SERVER_PID" || fail "RPC server did not stop cleanly"
    SERVER_PID=""
    echo "   remote gateway-only phase passed (OPTIONS/PROPFIND/range GET/PUT + server-side fan-out)"
  fi

  echo ""
  echo "E2E PASSED: gateway-only DAV flow (no mount syscall) — capability URL from env-gated JSON,"
  echo "OPTIONS/PROPFIND/PUT/HEAD/range-GET/MKCOL/COPY/MOVE/LOCK/UNLOCK/DELETE statuses, ETag/"
  echo "Content-Range, access log, replica fan-out, cache objects, offline-primary 503/404 mapping,"
  echo "broker mount/list/doctor/unmount/empty-list/shutdown over the framed Unix socket."
}

# ---------------------------------------------------------------------------
# §1.4.10 Dispatch: real-mount (default) vs non-interactive gateway-only. Functions above must be
# defined before this point (bash resolves calls at execution time).
# ---------------------------------------------------------------------------
if [[ "$E2E_NONINTERACTIVE" == "1" ]]; then
  run_noninteractive_e2e
else
  run_real_mount_e2e
fi

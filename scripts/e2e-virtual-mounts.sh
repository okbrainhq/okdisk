#!/usr/bin/env bash
#
# e2e-virtual-mounts.sh — REAL local WebDAV mount e2e for OKDisk M3.
#
# This is NOT part of scripts/test.sh: it performs a REAL `/sbin/mount_webdav -S` mount and MUST run
# from a logged-in interactive Terminal on macOS (mount_webdav needs a GUI/console session). If the
# code-project agent's outer Seatbelt profile denies `file-mount`, no shell flag can fix that — run
# this in a normal Terminal. On macOS 26.4+ a direct custom path may prompt or be denied; record that
# result and repeat via Finder "Connect to Server" to /Volumes as the compatibility fallback (see
# IMPLEMENTATION_TICKETS.md §9 / T5.2) rather than weakening this test.
#
# Flow: temporary config/primary/replica/cache/mountpoint/logs -> `mount ... --foreground` gateway in
# the background -> wait for readiness + statfs -> ordinary filesystem operations through the mount ->
# assertions on the access log, on-disk fan-out, offline behavior, and stale-state force-unmount.
#
# Usage:
#   OKDISK_BUILD_FLAGS="--disable-sandbox" ./scripts/e2e-virtual-mounts.sh
#
# Environment:
#   OKDISK_BUILD_FLAGS   Flags for `swift build` (default "--disable-sandbox"; it only disables
#                        SwiftPM's inner sandbox).
#   OKDISK_FORCE_BUILD   Set to 1 to rebuild the CLI even if the binary already exists.

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

: "${OKDISK_BUILD_FLAGS:=--disable-sandbox}"
: "${OKDISK_FORCE_BUILD:=0}"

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
# The CLI/app launcher resolves the broker via OKDISK_MOUNT_BROKER first.
export OKDISK_MOUNT_BROKER="$BROKER_BIN"

# ---------------------------------------------------------------------------
# Temp fixtures + cleanup trap. The trap order is EXACT (T3.3):
#   umount (or umount -f) -> poll mount table gone -> TERM gateway -> wait -> rm -rf fixtures.
# ---------------------------------------------------------------------------
WS="$(mktemp -d "${TMPDIR:-/tmp}/okdisk-vmount-e2e.XXXXXX")"
CONFIG="$WS/config"
PRIMARY="$WS/primary"
REPLICA1="$WS/replica1"
REPLICA2="$WS/replica2"
CACHE="$WS/cache"
MOUNT_POINT="$WS/mnt"
LOGS="$WS/logs"
GATEWAY_LOG="$LOGS/gateway.log"
ACCESS_LOG="$LOGS/access.log"
mkdir -p "$PRIMARY" "$REPLICA1" "$REPLICA2" "$MOUNT_POINT" "$BROKER_MOUNT" "$LOGS"

GATEWAY_PID=""
BROKER_MOUNT="$WS/broker-mnt"
BROKER_PID=""

cleanup() {
  # 1) Unmount first — normal, then forced — and poll until every mount-table row disappears.
  for mp in "$MOUNT_POINT" "$BROKER_MOUNT"; do
    if mount | grep -Fq " on $mp "; then
      /sbin/umount "$mp" 2>/dev/null || /sbin/umount -f "$mp" 2>/dev/null || true
      local guard=0
      while mount | grep -Fq " on $mp " && (( guard < 200 )); do sleep 0.1; ((guard++)); done
    fi
  done
  # 2) Terminate and wait for the foreground gateway, then the broker (never a gateway under a mount).
  if [[ -n "${GATEWAY_PID:-}" ]] && kill -0 "$GATEWAY_PID" 2>/dev/null; then
    kill -TERM "$GATEWAY_PID" 2>/dev/null || true
    wait "$GATEWAY_PID" 2>/dev/null || true
  fi
  if [[ -n "${BROKER_PID:-}" ]] && kill -0 "$BROKER_PID" 2>/dev/null; then
    kill -TERM "$BROKER_PID" 2>/dev/null || true
    wait "$BROKER_PID" 2>/dev/null || true
  fi
  # 3) Remove fixtures.
  rm -rf "$WS"
}
trap cleanup EXIT

# ---------------------------------------------------------------------------
# Assertion helpers.
# ---------------------------------------------------------------------------
fail() { echo "FAIL: $*" >&2; exit 1; }

assert_contains() { # <haystack> <needle> <label>
  case "$1" in
    *"$2"*) ;;
    *) fail "$3: expected output to contain '$2', got:\n$1" ;;
  esac
}

assert_not_contains() { # <haystack> <needle> <label>
  case "$1" in
    *"$2"*) fail "$3: expected output to NOT contain '$2', got:\n$1" ;;
    *) ;;
  esac
}

assert_file_exists() { # <path> <label>
  [[ -e "$1" ]] || fail "$2: expected path to exist: $1"
}

assert_file_absent() { # <path> <label>
  [[ ! -e "$1" ]] || fail "$2: expected path to be absent: $1"
}

assert_file_content() { # <path> <expected> <label>
  [[ -f "$1" ]] || fail "$3: expected file to exist: $1"
  local actual
  actual="$(cat "$1")"
  [[ "$actual" == "$2" ]] || fail "$3: file '$1' expected content '$2', got '$actual'"
}

# Run the CLI against the e2e config.
vf() { "$BIN" --config "$CONFIG" "$@"; }

echo ">> workspace: $WS"
echo ">> fixtures: primary=$PRIMARY replica1=$REPLICA1 replica2=$REPLICA2 mount=$MOUNT_POINT"

# ===========================================================================
echo ">> [0] SETUP: destinations, virtual folder, empty mountpoint assertion (1)"
# ===========================================================================
for d in "$PRIMARY" "$REPLICA1" "$REPLICA2"; do
  out="$(vf dest-attach "$d")"
  assert_contains "$out" "attached destination" "dest-attach $d"
done
out="$(vf add notes --replicas 3)"
assert_contains "$out" "created virtual folder: notes" "add notes"

# Assertion 1 (before mount): the underlying mountpoint is empty.
[[ -z "$(ls -A "$MOUNT_POINT")" ]] || fail "assertion 1: mountpoint must be empty BEFORE mount"

# ===========================================================================
echo ">> [1] REAL MOUNT (background foreground gateway, readiness + statfs)"
# ===========================================================================
OKDISK_VMOUNT_CACHE_DIR="$CACHE" OKDISK_VMOUNT_ACCESS_LOG="$ACCESS_LOG" \
  "$BIN" --config "$CONFIG" mount notes --at "$MOUNT_POINT" --foreground > "$GATEWAY_LOG" 2>&1 &
GATEWAY_PID=$!

# Wait for readiness: the CLI prints "mounted ... at ..." only after statfs verification.
for _ in $(seq 1 200); do
  grep -q "mounted notes at" "$GATEWAY_LOG" 2>/dev/null && break
  kill -0 "$GATEWAY_PID" 2>/dev/null || fail "gateway exited early; log:\n$(cat "$GATEWAY_LOG")"
  sleep 0.1
done
grep -q "mounted notes at" "$GATEWAY_LOG" 2>/dev/null || fail "gateway did not become ready; log:\n$(cat "$GATEWAY_LOG")"
# Readiness also requires a real mount-table row (statfs verification already happened in the CLI).
mount | grep -Fq " on $MOUNT_POINT " || fail "mount table has no row for $MOUNT_POINT"
echo "   gateway pid $GATEWAY_PID; mounted at $MOUNT_POINT"

# ===========================================================================
echo ">> [1b] M5 BROKER MODE: mount survives the CLI, mounts/mount-doctor/unmount via the broker"
# ===========================================================================
# Without --foreground, `mount` spawns the long-lived broker and RETURNS — the mount must survive
# this CLI process and appear in the mount table.
out="$(OKDISK_VMOUNT_CACHE_DIR="$WS/broker-cache" vf mount notes --at "$BROKER_MOUNT")"
assert_contains "$out" "mounted notes at" "broker-mode mount reports readiness"
mount | grep -Fq " on $BROKER_MOUNT " || fail "broker-mode mount has no mount-table row for $BROKER_MOUNT"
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

# A normal filesystem write through the broker-owned mount fans out to the destinations.
echo -n "via-broker" > "$BROKER_MOUNT/broker.txt"
for d in "$PRIMARY" "$REPLICA1" "$REPLICA2"; do
  assert_file_content "$d/virtual/notes/broker.txt" "via-broker" "broker-mount write on $d"
done

# unmount via the broker: the CLI asks the broker, which unmounts FIRST and stops the gateway.
out="$(vf unmount notes)"
assert_contains "$out" "unmounted notes from" "broker-mode unmount"
mount | grep -Fq " on $BROKER_MOUNT " && fail "broker-mode mount must be gone after unmount"
out="$(vf mounts)"
assert_not_contains "$out" "notes" "mounts no longer lists the broker mount"
# The broker keeps running (it is long-lived); shut it down cleanly.
BROKER_PID="$(vf mounts --verbose | grep -o 'pid [0-9]*' | head -1 | cut -d' ' -f2 || true)"
echo "   broker pid ${BROKER_PID:-unknown}; broker phase passed"

# ===========================================================================
echo ">> [2] CREATE FILES THROUGH THE MOUNT (PUT / edit / truncate / mkdir)"
# ===========================================================================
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

# ===========================================================================
echo ">> [3] READ PATH: ls = PROPFIND only; open one file = GET only for that path"
# ===========================================================================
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

# ===========================================================================
echo ">> [4] SAFE-SAVE (temp + MOVE), COPY, RENAME, DELETE reach primary + replicas"
# ===========================================================================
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

# ===========================================================================
echo ">> [5] OFFLINE REPLICA: succeeds + activity; OFFLINE PRIMARY: visible failure"
# ===========================================================================
# Non-primary offline: the write still succeeds (skipped + reported internally), the file lands on
# the primary + remaining online replica, and the access log records the PUT.
mv "$REPLICA2" "$REPLICA2-offline"
echo -n "replica-down" > "$MOUNT_POINT/replica-down.txt"
for d in "$PRIMARY" "$REPLICA1"; do
  assert_file_content "$d/virtual/notes/replica-down.txt" "replica-down" "offline-replica write on $d"
done
assert_file_absent "$REPLICA2-offline/virtual/notes/replica-down.txt" "offline replica must not receive the write"
sleep 0.2
assert_contains "$(cat "$ACCESS_LOG")" "PUT replica-down.txt" "offline-replica write appears in mount activity"
mv "$REPLICA2-offline" "$REPLICA2"

# Primary offline: reads and writes fail visibly — the gateway never serves cache-authoritative
# success (every GET re-validates against the primary; every PUT preflights the primary).
mv "$PRIMARY" "$PRIMARY-offline"
echo "   (primary offline; expecting bounded I/O failures)"
set +e
cat "$MOUNT_POINT/hello.txt" >/dev/null 2>&1
read_failed=$?
echo -n "should-not-land" > "$MOUNT_POINT/never.txt" 2>/dev/null
write_failed=$?
set -e
[[ $read_failed -ne 0 ]] || fail "offline primary must fail reads (never cache-authoritative success)"
[[ $write_failed -ne 0 ]] || fail "offline primary must fail writes"
assert_file_absent "$REPLICA1/virtual/notes/never.txt" "failed write must not land anywhere"
mv "$PRIMARY-offline" "$PRIMARY"
# The failed write did not appear in the tree (gateway never promoted it).
assert_file_absent "$PRIMARY/virtual/notes/never.txt" "failed write must not land on the primary after recovery"

# ===========================================================================
if [[ "${OKDISK_E2E_REMOTE:-0}" == "1" ]]; then
  echo ">> [5b] REMOTE ON-DEMAND MOUNT (opt-in OKDISK_E2E_REMOTE=1): v2 auth, NO initial tree copy"
# ===========================================================================
  REMOTE_MOUNT="$WS/remote-mnt"
  REMOTE_CACHE="$WS/remote-cache"
  REMOTE_LOGS="$LOGS/remote"
  TOKEN_FILE="$WS/token.txt"
  mkdir -p "$REMOTE_MOUNT" "$REMOTE_CACHE" "$REMOTE_LOGS"
  SERVER_PID=""
  REMOTE_GATEWAY_PID=""

  # Authenticated v2 server (port 0 -> parse the bound port from its log).
  "$BIN" --config "$CONFIG" serve --port 0 --token-file "$TOKEN_FILE" > "$REMOTE_LOGS/server.log" 2>&1 &
  SERVER_PID=$!
  for _ in $(seq 1 200); do
    grep -q "serving virtual folders" "$REMOTE_LOGS/server.log" 2>/dev/null && break
    kill -0 "$SERVER_PID" 2>/dev/null || fail "RPC server exited early; log:\n$(cat "$REMOTE_LOGS/server.log")"
    sleep 0.1
  done
  grep -q "serving virtual folders" "$REMOTE_LOGS/server.log" 2>/dev/null || fail "RPC server did not start; log:\n$(cat "$REMOTE_LOGS/server.log")"
  SERVER_PORT="$(grep -o '127\.0\.0\.1:[0-9]*' "$REMOTE_LOGS/server.log" | head -1 | cut -d: -f2)"
  [[ -n "$SERVER_PORT" ]] || fail "could not parse the RPC server port; log:\n$(cat "$REMOTE_LOGS/server.log")"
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
  for _ in $(seq 1 300); do
    grep -q "remote-mounted notes from" "$REMOTE_LOGS/gateway.log" 2>/dev/null && break
    kill -0 "$REMOTE_GATEWAY_PID" 2>/dev/null || fail "remote gateway exited early; log:\n$(cat "$REMOTE_LOGS/gateway.log")"
    sleep 0.1
  done
  grep -q "remote-mounted notes from" "$REMOTE_LOGS/gateway.log" 2>/dev/null || fail "remote gateway did not mount; log:\n$(cat "$REMOTE_LOGS/gateway.log")"
  mount | grep -Fq " on $REMOTE_MOUNT " || fail "remote mount-table row missing for $REMOTE_MOUNT"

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

  # Cleanup: unmount the remote mount first, then TERM the remote gateway + server.
  /sbin/umount "$REMOTE_MOUNT" 2>/dev/null || /sbin/umount -f "$REMOTE_MOUNT" 2>/dev/null || true
  guard=0
  while mount | grep -Fq " on $REMOTE_MOUNT " && (( guard < 200 )); do sleep 0.1; ((guard++)); done
  mount | grep -Fq " on $REMOTE_MOUNT " && fail "remote mount did not unmount"
  if [[ -n "$REMOTE_GATEWAY_PID" ]] && kill -0 "$REMOTE_GATEWAY_PID" 2>/dev/null; then
    kill -TERM "$REMOTE_GATEWAY_PID" 2>/dev/null || true
    wait "$REMOTE_GATEWAY_PID" 2>/dev/null || true
  fi
  if [[ -n "$SERVER_PID" ]] && kill -0 "$SERVER_PID" 2>/dev/null; then
    kill -TERM "$SERVER_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
  fi
  # The mount registry must never contain the token.
  if grep -Fq "$(cat "$TOKEN_FILE")" "$WS/okdisk-vfolder-mounts.json" 2>/dev/null; then
    fail "okdisk-vfolder-mounts.json must never contain the token"
  fi
  echo "   remote on-demand phase passed (no initial tree copy, per-path GET, server-side fan-out)"
fi

# ===========================================================================
echo ">> [6] KILL THE FOREGROUND GATEWAY: bounded failure + stale state force-unmount"
# ===========================================================================
kill -KILL "$GATEWAY_PID" 2>/dev/null || true
wait "$GATEWAY_PID" 2>/dev/null || true
GATEWAY_PID=""
echo "   gateway killed; the mount is stale (server dead, mount-table row still present)"

# Reads against the dead gateway fail in bounded time (no hang).
set +e
timeout 5 cat "$MOUNT_POINT/hello.txt" >/dev/null 2>&1
killed_read=$?
set -e
[[ $killed_read -ne 0 ]] || fail "reads after gateway death must fail (bounded)"
[[ $killed_read -ne 124 ]] || fail "reads after gateway death must not hang (timeout)"

# Stale registry state is force-unmountable: unmount --force validates the live mount-table row,
# unmounts -f, and cleans the entry even though the owner is dead (PID identity check → no signal).
out="$(vf unmount notes --force)"
assert_contains "$out" "unmounted notes from" "unmount --force cleans the stale mount"

# ===========================================================================
echo ">> [7] FINAL: mountpoint empty after unmount (assertion 1), registry clean"
# ===========================================================================
mount | grep -Fq " on $MOUNT_POINT " && fail "mount table must be empty after unmount"
ps -p "${GATEWAY_PID:-0}" -o pid=,command= 2>/dev/null || true
[[ -z "$(ls -A "$MOUNT_POINT")" ]] || fail "assertion 1: mountpoint must be empty AFTER unmount"
out="$(vf mounts)"
assert_not_contains "$out" "notes" "mounts no longer lists notes after unmount"

echo ""
echo "E2E PASSED: real WebDAV mount (mount/unmount lifecycle, PROPFIND-no-GET listing, per-path GET,"
echo "fan-out of PUT/safe-save/COPY/rename/mkdir/delete, offline semantics, stale force-unmount)."

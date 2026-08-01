#!/usr/bin/env bash
#
# End-to-end test for OKDisk **virtual folders**, driving the REAL `okdisk-vfolder`
# CLI binary (product OKDiskVirtualCLI) on localhost.
#
# Coverage:
#   * Local mirror flow  — attach 3 destinations, create a replicated virtual folder, mirror-mount it,
#     write/read/mkdir/rm through the CLI, and assert the content lands on disk in the primary
#     AND every replica destination root (plus the self-describing marker on each).
#   * LAN flow          — start `serve` in the background on a "server host" config, then from a
#     separate "client host" config: connect, remote-mount (initial sync over the LAN), and verify
#     that server-side mutations fan out to disk in primary + replicas AND are delivered to the
#     client's mount directory over the LAN. The server is stopped cleanly (SIGTERM) at the end.
#   * Live-sync flow    — a background `mirror-watch` process mounts a folder and propagates DIRECT
#     filesystem changes (plain shell writes/mkdirs/deletes) to disk in primary + all replicas.
#   * Delete flow       — `remove <name>` through the real CLI deletes the folder and its data on
#     every destination: the content dir + marker are asserted absent on all destination roots,
#     any legacy-mirror registry entry is cleaned up, and `list` no longer shows the folders.
#
# The script is self-contained: it builds the CLI if needed, creates a throwaway temp workspace,
# and removes it (plus any background server) on exit. It exits non-zero on the first failure.
#
# Usage:
#   ./scripts/e2e-virtual-folders.sh
#
# Environment:
#   OKDISK_BUILD_FLAGS   Extra flags for `swift build` (e.g. "--disable-sandbox" when SwiftPM's own
#                        sandbox is blocked, as in some CI/agent sandboxes). Empty by default so the
#                        script works unchanged in a normal environment.
#   OKDISK_FORCE_BUILD   Set to 1 to rebuild the CLI even if the binary already exists.

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

: "${OKDISK_BUILD_FLAGS:=}"
: "${OKDISK_FORCE_BUILD:=0}"

# Match scripts/test.sh: keep SwiftPM caches inside the repo's .build so repeated runs are warm.
export CLANG_MODULE_CACHE_PATH="$ROOT/.build/clang-module-cache"
export SWIFTPM_HOME="$ROOT/.build/swiftpm-home"
mkdir -p "$CLANG_MODULE_CACHE_PATH" "$SWIFTPM_HOME"

BIN="$ROOT/.build/debug/OKDiskVirtualCLI"

# ---------------------------------------------------------------------------
# Build the CLI binary if it is missing (or a rebuild was forced).
# ---------------------------------------------------------------------------
if [[ ! -x "$BIN" || "$OKDISK_FORCE_BUILD" == "1" ]]; then
  echo ">> building okdisk-vfolder (OKDiskVirtualCLI)..."
  # shellcheck disable=SC2086  # OKDISK_BUILD_FLAGS is intentionally word-split.
  swift build --product OKDiskVirtualCLI $OKDISK_BUILD_FLAGS
fi
[[ -x "$BIN" ]] || { echo "FAIL: CLI binary not found after build: $BIN" >&2; exit 1; }

# ---------------------------------------------------------------------------
# Temp workspace + cleanup trap.
# ---------------------------------------------------------------------------
WS="$(mktemp -d "${TMPDIR:-/tmp}/okdisk-vf-e2e.XXXXXX")"
SERVER_PID=""
SERVER_LOG="$WS/serve.log"
WATCH_PID=""
WATCH_LOG="$WS/watch.log"

cleanup() {
  if [[ -n "$SERVER_PID" ]] && kill -0 "$SERVER_PID" 2>/dev/null; then
    kill -TERM "$SERVER_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
  fi
  if [[ -n "$WATCH_PID" ]] && kill -0 "$WATCH_PID" 2>/dev/null; then
    kill -TERM "$WATCH_PID" 2>/dev/null || true
    wait "$WATCH_PID" 2>/dev/null || true
  fi
  rm -rf "$WS"
}
trap cleanup EXIT

# ---------------------------------------------------------------------------
# Tiny assertion helpers. Each prints a clear message and exits non-zero on failure.
# ---------------------------------------------------------------------------
FAILURES=0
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

assert_eq() { # <actual> <expected> <label>
  [[ "$1" == "$2" ]] || fail "$3: expected '$2', got '$1'"
}

assert_file_exists() { # <path> <label>
  [[ -e "$1" ]] || fail "$2: expected path to exist: $1"
}

assert_file_absent() { # <path> <label>
  [[ ! -e "$1" ]] || fail "$2: expected path to be absent: $1"
}

assert_file_content() { # <path> <expected-content> <label>
  [[ -f "$1" ]] || fail "$3: expected file to exist: $1"
  local actual
  actual="$(cat "$1")"
  [[ "$actual" == "$2" ]] || fail "$3: file '$1' expected content '$2', got '$actual'"
}

# Poll until a path exists (live-sync propagation is asynchronous via FSEvents).
wait_for_file() { # <path> <label> [timeout-secs]
  local path="$1" label="$2" timeout="${3:-15}"
  for _ in $(seq 1 $((timeout * 10))); do
    [[ -e "$path" ]] && return 0
    sleep 0.1
  done
  fail "$label: timed out waiting for path to exist: $path"
}

# Poll until a path is absent.
wait_for_absent() { # <path> <label> [timeout-secs]
  local path="$1" label="$2" timeout="${3:-15}"
  for _ in $(seq 1 $((timeout * 10))); do
    [[ ! -e "$path" ]] && return 0
    sleep 0.1
  done
  fail "$label: timed out waiting for path to be absent: $path"
}

# Run the CLI against a given --config anchor.
vf() { # <config-anchor> <args...>
  local cfg="$1"; shift
  "$BIN" --config "$cfg" "$@"
}

echo ">> workspace: $WS"

# ---------------------------------------------------------------------------
# Layout: 3 destination dirs + separate config anchors for the "server host"
# and "client host". (The DB lives beside each anchor as okdisk.db.)
# ---------------------------------------------------------------------------
DEST1="$WS/dest1"; DEST2="$WS/dest2"; DEST3="$WS/dest3"
mkdir -p "$DEST1" "$DEST2" "$DEST3" "$WS/server" "$WS/client"
SERVER_CFG="$WS/server/config"
CLIENT_CFG="$WS/client/config"
DESTS=("$DEST1" "$DEST2" "$DEST3")

# ===========================================================================
echo ">> [1/2] LOCAL MOUNT FLOW"
# ===========================================================================

# Attach the three destinations to the server-host config.
for d in "${DESTS[@]}"; do
  out="$(vf "$SERVER_CFG" dest-attach "$d")"
  assert_contains "$out" "attached destination" "dest-attach $d"
  assert_contains "$out" "state:    online" "dest-attach $d state"
done

out="$(vf "$SERVER_CFG" dest-list)"
assert_contains "$out" "online" "dest-list shows online destinations"

# Create a virtual folder replicated across all three destinations.
out="$(vf "$SERVER_CFG" add notes --replicas 3)"
assert_contains "$out" "created virtual folder: notes" "add notes"

out="$(vf "$SERVER_CFG" list)"
assert_contains "$out" "notes" "list shows notes"

# Mount it locally (legacy copy-mirror); the mount dir must be seeded (empty folder -> empty dir).
SERVER_MNT="$WS/server-mnt"
out="$(vf "$SERVER_CFG" mirror-mount notes --at "$SERVER_MNT")"
assert_contains "$out" "mirror-mounted notes at" "mirror-mount notes"
assert_file_exists "$SERVER_MNT" "server mount dir created"

out="$(vf "$SERVER_CFG" mirror-mounts)"
assert_contains "$out" "notes" "mirror-mounts lists notes"

# Write/mkdir through the local mirror.
out="$(vf "$SERVER_CFG" mirror-write notes hello.txt --text "hi there")"
assert_contains "$out" "wrote 8 byte(s) to hello.txt" "mirror-write hello.txt"
out="$(vf "$SERVER_CFG" mirror-mkdir notes docs)"
assert_contains "$out" "created directory docs" "mirror-mkdir docs"
out="$(vf "$SERVER_CFG" mirror-write notes docs/guide.md --text "guide")"
assert_contains "$out" "wrote 5 byte(s) to docs/guide.md" "mirror-write docs/guide.md"

# Reads come back through the mirror.
out="$(vf "$SERVER_CFG" mirror-read notes hello.txt)"
assert_eq "$out" "hi there" "mirror-read hello.txt"
out="$(vf "$SERVER_CFG" mirror-read notes docs/guide.md)"
assert_eq "$out" "guide" "mirror-read docs/guide.md"

# ls reflects the tree.
out="$(vf "$SERVER_CFG" mirror-ls notes)"
assert_contains "$out" "hello.txt" "mirror-ls shows hello.txt"
assert_contains "$out" "docs/guide.md" "mirror-ls shows docs/guide.md"

# The mount directory mirrors the content.
assert_file_content "$SERVER_MNT/hello.txt" "hi there" "server mount hello.txt"
assert_file_content "$SERVER_MNT/docs/guide.md" "guide" "server mount docs/guide.md"

# The write fanned out to EVERY destination root on disk, with a marker sibling.
for d in "${DESTS[@]}"; do
  assert_file_content "$d/virtual/notes/hello.txt" "hi there" "on-disk $d hello.txt"
  assert_file_content "$d/virtual/notes/docs/guide.md" "guide" "on-disk $d docs/guide.md"
  assert_file_exists "$d/virtual/notes.virtual.json" "on-disk $d marker"
done

# rm propagates to disk on all replicas.
out="$(vf "$SERVER_CFG" mirror-rm notes docs/guide.md)"
assert_contains "$out" "deleted docs/guide.md" "mirror-rm docs/guide.md"
assert_file_absent "$SERVER_MNT/docs/guide.md" "mount docs/guide.md removed"
for d in "${DESTS[@]}"; do
  assert_file_absent "$d/virtual/notes/docs/guide.md" "on-disk $d docs/guide.md removed"
done

# Re-create guide.md so the LAN flow has a couple of files to sync.
vf "$SERVER_CFG" mirror-write notes docs/guide.md --text "guide" >/dev/null

echo "   local mount flow OK"

# ===========================================================================
echo ">> [2/2] LAN SERVER / CLIENT FLOW"
# ===========================================================================

# Start the LAN server in the background on the server-host config (ephemeral port).
# Invoke the binary directly (not via the vf() function) so $! is the server's own PID and the
# SIGTERM below reaches it cleanly rather than only a wrapping subshell.
"$BIN" --config "$SERVER_CFG" serve --port 0 > "$SERVER_LOG" 2>&1 &
SERVER_PID=$!

# Poll the server log for the bound port (printed once the listener is ready).
PORT=""
for _ in $(seq 1 100); do
  if grep -q "serving virtual folders on 127.0.0.1:" "$SERVER_LOG" 2>/dev/null; then
    PORT="$(sed -nE 's/.*serving virtual folders on 127.0.0.1:([0-9]+).*/\1/p' "$SERVER_LOG" | head -1)"
    break
  fi
  # Bail early if the server died before becoming ready.
  kill -0 "$SERVER_PID" 2>/dev/null || fail "serve exited early; log:\n$(cat "$SERVER_LOG")"
  sleep 0.1
done
[[ -n "$PORT" ]] || fail "could not read bound port from serve log:\n$(cat "$SERVER_LOG")"
echo "   server listening on 127.0.0.1:$PORT (pid $SERVER_PID)"

# Client connects and sees the server's virtual folder.
out="$(vf "$CLIENT_CFG" connect 127.0.0.1 --port "$PORT")"
assert_contains "$out" "connected to 127.0.0.1:$PORT" "client connect"
assert_contains "$out" "notes" "client connect lists notes"

# Client remote-mounts: initial sync over the LAN seeds the client mount dir.
CLIENT_MNT="$WS/client-mnt"
out="$(vf "$CLIENT_CFG" remote-mount notes --at "$CLIENT_MNT" --host 127.0.0.1 --port "$PORT")"
assert_contains "$out" "remote-mounted notes from 127.0.0.1:$PORT" "remote-mount notes"
assert_file_content "$CLIENT_MNT/hello.txt" "hi there" "client mount hello.txt (over LAN)"
assert_file_content "$CLIENT_MNT/docs/guide.md" "guide" "client mount docs/guide.md (over LAN)"

out="$(vf "$CLIENT_CFG" remote-mounts)"
assert_contains "$out" "notes" "remote-mounts lists notes"
assert_contains "$out" "[127.0.0.1:$PORT]" "remote-mounts shows server address"

# Server-side mutation: write a new file and delete one through the server's local mirror.
# These fan out to disk in the primary + all replicas (the source-of-truth side of the LAN).
out="$(vf "$SERVER_CFG" mirror-write notes lan.txt --text "over-lan")"
assert_contains "$out" "wrote 8 byte(s) to lan.txt" "server mirror-write lan.txt"
out="$(vf "$SERVER_CFG" mirror-rm notes hello.txt)"
assert_contains "$out" "deleted hello.txt" "server mirror-rm hello.txt"

# The changes landed on disk in EVERY destination root.
for d in "${DESTS[@]}"; do
  assert_file_content "$d/virtual/notes/lan.txt" "over-lan" "on-disk $d lan.txt after LAN mutation"
  assert_file_absent "$d/virtual/notes/hello.txt" "on-disk $d hello.txt removed after LAN mutation"
done

# The client picks up the server-side mutation over the LAN on a fresh remote-mount,
# proving changes made via the LAN path land in the client mount dir AND on disk.
out="$(vf "$CLIENT_CFG" remote-unmount notes)"
assert_contains "$out" "remote-unmounted notes" "remote-unmount notes"
assert_file_exists "$CLIENT_MNT" "client mount dir itself kept after remote-unmount"
assert_file_absent "$CLIENT_MNT/hello.txt" "client mount dir emptied after remote-unmount"
assert_file_absent "$CLIENT_MNT/docs/guide.md" "client mount nested content emptied after remote-unmount"

CLIENT_MNT2="$WS/client-mnt2"
out="$(vf "$CLIENT_CFG" remote-mount notes --at "$CLIENT_MNT2" --host 127.0.0.1 --port "$PORT")"
assert_contains "$out" "remote-mounted notes" "client re-remote-mount"
assert_file_content "$CLIENT_MNT2/lan.txt" "over-lan" "client re-synced lan.txt (over LAN)"
assert_file_absent "$CLIENT_MNT2/hello.txt" "client re-sync dropped deleted hello.txt"
assert_file_content "$CLIENT_MNT2/docs/guide.md" "guide" "client re-synced docs/guide.md (over LAN)"

vf "$CLIENT_CFG" remote-unmount notes >/dev/null

# Stop the server cleanly (SIGTERM -> prints "stopped").
kill -TERM "$SERVER_PID"
wait "$SERVER_PID" 2>/dev/null || true
SERVER_PID=""
assert_contains "$(cat "$SERVER_LOG")" "stopped" "server stopped cleanly"

echo "   LAN server/client flow OK"

# ===========================================================================
echo ">> [3/3] LIVE-SYNC FLOW (direct filesystem operations propagate)"
# ===========================================================================
# A long-lived `watch` process mounts a fresh virtual folder and propagates DIRECT
# changes made in the mount directory (plain shell writes, not the mount API) to
# disk in the primary + every replica — the headline "behaves like a real folder"
# behavior, exercised here against the real CLI binary.

out="$(vf "$SERVER_CFG" add live --replicas 3)"
assert_contains "$out" "created virtual folder: live" "add live"

WATCH_MNT="$WS/live-mnt"
"$BIN" --config "$SERVER_CFG" mirror-watch live --at "$WATCH_MNT" > "$WATCH_LOG" 2>&1 &
WATCH_PID=$!

# Wait for the watcher to be ready.
for _ in $(seq 1 100); do
  grep -q "watching live at" "$WATCH_LOG" 2>/dev/null && break
  kill -0 "$WATCH_PID" 2>/dev/null || fail "watch exited early; log:\n$(cat "$WATCH_LOG")"
  sleep 0.1
done
grep -q "watching live at" "$WATCH_LOG" 2>/dev/null || fail "watch did not become ready; log:\n$(cat "$WATCH_LOG")"
assert_file_exists "$WATCH_MNT" "watch mount dir created"

# A file written DIRECTLY into the mount dir (no CLI write command) fans out to all replicas.
echo -n "live-direct" > "$WATCH_MNT/direct.txt"
for d in "${DESTS[@]}"; do
  wait_for_file "$d/virtual/live/direct.txt" "live-sync direct.txt on $d"
  assert_file_content "$d/virtual/live/direct.txt" "live-direct" "live-sync direct.txt content on $d"
done

# A directly-created nested directory + file propagates (mkdir -p semantics).
mkdir -p "$WATCH_MNT/docs"
echo -n "nested" > "$WATCH_MNT/docs/n.txt"
for d in "${DESTS[@]}"; do
  wait_for_file "$d/virtual/live/docs/n.txt" "live-sync docs/n.txt on $d"
  assert_file_content "$d/virtual/live/docs/n.txt" "nested" "live-sync docs/n.txt content on $d"
done

# A direct delete propagates.
rm "$WATCH_MNT/direct.txt"
for d in "${DESTS[@]}"; do
  wait_for_absent "$d/virtual/live/direct.txt" "live-sync delete on $d"
done

# Stop the watcher cleanly (SIGTERM -> unmount empties the mount dir -> "stopped").
kill -TERM "$WATCH_PID"
wait "$WATCH_PID" 2>/dev/null || true
WATCH_PID=""
assert_contains "$(cat "$WATCH_LOG")" "stopped" "watch stopped cleanly"
assert_file_absent "$WATCH_MNT/docs/n.txt" "watch unmount emptied the mount dir"

echo "   live-sync flow OK"

# ===========================================================================
echo ">> [4/4] DELETE FLOW (remove a virtual folder deletes its data everywhere)"
# ===========================================================================
# Deleting a virtual folder removes its content dir + sibling marker on every pinned
# destination and drops the DB row. `remove live` (pinned to all three destinations) exercises
# the full fan-out; `remove notes` also covers the case where a local mount registry entry
# exists — the CLI empties + deregisters the mount dir as part of the removal.

out="$(vf "$SERVER_CFG" remove live)"
assert_contains "$out" "removed virtual folder: live" "remove live"

out="$(vf "$SERVER_CFG" remove notes)"
assert_contains "$out" "removed virtual folder: notes" "remove notes"

# On-disk content dirs + markers are gone on ALL destinations.
for d in "${DESTS[@]}"; do
  assert_file_absent "$d/virtual/live" "on-disk $d live content dir removed"
  assert_file_absent "$d/virtual/live.virtual.json" "on-disk $d live marker removed"
  assert_file_absent "$d/virtual/notes" "on-disk $d notes content dir removed"
  assert_file_absent "$d/virtual/notes.virtual.json" "on-disk $d notes marker removed"
done

# The mount registry no longer lists the removed folders, and `list` shows none.
out="$(vf "$SERVER_CFG" mirror-mounts)"
assert_not_contains "$out" "notes" "mirror-mounts no longer lists notes"
out="$(vf "$SERVER_CFG" list)"
assert_not_contains "$out" "live" "list no longer shows live"
assert_not_contains "$out" "notes" "list no longer shows notes"

echo "   delete flow OK"

echo ""
echo "E2E PASSED: virtual folders (local mount + LAN server/client + live-sync + delete flow) — all assertions green."

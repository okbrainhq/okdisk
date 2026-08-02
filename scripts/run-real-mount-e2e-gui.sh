#!/bin/bash
#
# run-real-mount-e2e-gui.sh — run the REAL-mount e2e (scripts/e2e-virtual-mounts.sh) from an
# SSH/agent (non-Aqua) session by bootstrapping an on-demand per-user LaunchAgent constrained to
# `Aqua`, then waiting on its atomic exit-status file.
#
# Why a GUI LaunchAgent: the real-mount e2e performs `/sbin/mount_webdav -S` and must run in the
# active GUI login/security context (matching UID alone is insufficient). The agent is owned by
# launchd, so it survives SSH disconnect; the caller waits for the status file, prints the log tail,
# and returns the exact exit status. See scripts/GUI_SESSION_RUNNER.md for the design, evidence, and
# alternatives (launchctl asuser / osascript Terminal / open -a Terminal).
#
# Usage (from the interactive logged-in user's SSH session — must be the active /dev/console user):
#   ./scripts/run-real-mount-e2e-gui.sh
#   OKDISK_FORCE_BUILD=1 ./scripts/run-real-mount-e2e-gui.sh
#
# Environment:
#   OKDISK_BUILD_FLAGS   Flags for `swift build` (default "--disable-sandbox"), passed through.
#   OKDISK_FORCE_BUILD   1 to force a rebuild, passed through.
#
# Exit codes:
#   0    e2e passed           69   no GUI session / gui/<uid> unavailable / bootstrap failed
#   65   plist lint failure    70   corrupt status file
#   66   could not cd to repo  75   already active/stale lock
#   124  wait deadline (2h)    125  worker exited without writing a status file
#
# After an SSH disconnect, reconnect to the durable state and clean up manually:
#   RUN="$(readlink "$HOME/Library/Caches/OKDisk/RealMountE2E/last")"
#   tail -n 120 "$RUN/output.log"; cat "$RUN/exit"
#   /bin/launchctl bootout "gui/$(id -u)/$(cat "$RUN/label")"

set -uo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"; E2E="$ROOT/scripts/e2e-virtual-mounts.sh"
BASE="$HOME/Library/Caches/OKDisk/RealMountE2E"; LOCK="$BASE/active.lock"
/bin/mkdir -p "$BASE" "$HOME/Library/LaunchAgents"
manager="$(/bin/launchctl managername 2>/dev/null || true)"
if [[ "$manager" == Aqua ]]; then
  /bin/mkdir "$LOCK" 2>/dev/null || { echo "FAIL: real-mount e2e already active/stale" >&2; exit 75; }
  trap '/bin/rmdir "$LOCK" 2>/dev/null || true' EXIT
  /bin/bash "$E2E" 2>&1 | /usr/bin/tee "$BASE/direct.log"
  exit "${PIPESTATUS[0]}"
fi
uid="$(/usr/bin/id -u)"; c_uid="$(/usr/bin/stat -f %u /dev/console)"
c_user="$(/usr/bin/stat -f %Su /dev/console)"
[[ "$c_uid" == "$uid" && "$c_user" != root ]] || {
  echo "FAIL: no active GUI console session for uid $uid (console=$c_user/$c_uid)" >&2; exit 69; }
/bin/launchctl print "gui/$uid" >/dev/null 2>&1 || {
  echo "FAIL: GUI bootstrap gui/$uid is unavailable" >&2; exit 69; }
/bin/mkdir "$LOCK" 2>/dev/null || { echo "FAIL: real-mount e2e already active/stale" >&2; exit 75; }
stamp="$(/bin/date +%s)"; LABEL="com.okdisk.real-mount-e2e.$uid.$stamp.$$"
RUN="$BASE/run-$stamp-$$"; PLIST="$HOME/Library/LaunchAgents/$LABEL.plist"
/bin/mkdir "$RUN"; LOG="$RUN/output.log"; STATUS="$RUN/exit"; JOB="$RUN/job.sh"
q() { printf '%q' "$1"; }
/bin/cat >"$JOB" <<EOF
#!/bin/bash
set +e
exec </dev/null >$(q "$LOG") 2>&1
printf 'manager='; /bin/launchctl managername
cd $(q "$ROOT")
if (( \$? )); then rc=66; else
  OKDISK_BUILD_FLAGS=$(q "${OKDISK_BUILD_FLAGS:---disable-sandbox}") \
  OKDISK_FORCE_BUILD=$(q "${OKDISK_FORCE_BUILD:-0}") /bin/bash $(q "$E2E")
  rc=\$?
fi
printf '%s\n' "\$rc" >$(q "$STATUS.tmp")
/bin/mv $(q "$STATUS.tmp") $(q "$STATUS")
/bin/rmdir $(q "$LOCK") 2>/dev/null || true
/bin/rm -f $(q "$PLIST")
exit "\$rc"
EOF
/bin/chmod 700 "$JOB"; printf '%s\n' "$LABEL" >"$RUN/label"; /bin/ln -sfn "$RUN" "$BASE/last"
/usr/bin/plutil -create xml1 "$PLIST"
/usr/bin/plutil -insert Label -string "$LABEL" "$PLIST"; /usr/bin/plutil -insert LimitLoadToSessionType -string Aqua "$PLIST"
/usr/bin/plutil -insert ProgramArguments -array "$PLIST"; /usr/bin/plutil -insert ProgramArguments.0 -string /bin/bash "$PLIST"
/usr/bin/plutil -insert ProgramArguments.1 -string "$JOB" "$PLIST"; /usr/bin/plutil -insert RunAtLoad -bool NO "$PLIST"
/usr/bin/plutil -insert ExitTimeOut -integer 120 "$PLIST"
/usr/bin/plutil -lint "$PLIST" || { /bin/rmdir "$LOCK"; /bin/rm -f "$PLIST"; exit 65; }
TARGET="gui/$uid/$LABEL"
/bin/launchctl bootstrap "gui/$uid" "$PLIST" || { /bin/rmdir "$LOCK"; /bin/rm -f "$PLIST"; exit 69; }
pid="$(/bin/launchctl kickstart -p "$TARGET")" || {
  /bin/launchctl bootout "$TARGET" >/dev/null 2>&1; /bin/rmdir "$LOCK"; /bin/rm -f "$PLIST"; exit 69; }
echo "Aqua job pid=$pid; durable state: $RUN"
deadline=$((SECONDS + 7200))
while [[ ! -f "$STATUS" ]]; do
  /bin/kill -0 "$pid" 2>/dev/null || { /bin/sleep 0.2; [[ -f "$STATUS" ]] || break; }
  (( SECONDS < deadline )) || { echo "WAIT TIMEOUT; job/state retained: $RUN" >&2; exit 124; }
  /bin/sleep 0.5
done
[[ -f "$STATUS" ]] || { /usr/bin/tail -n 120 "$LOG" 2>/dev/null; exit 125; }
rc="$(/bin/cat "$STATUS")"; /usr/bin/tail -n 120 "$LOG"
/bin/launchctl bootout "$TARGET" >/dev/null 2>&1 || true; /bin/rm -f "$PLIST"
case "$rc" in ''|*[!0-9]*) exit 70;; *) exit "$rc";; esac

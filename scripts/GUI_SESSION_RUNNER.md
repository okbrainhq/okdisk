# GUI-session runner for the real-mount e2e

## Decision

Use an **on-demand per-user LaunchAgent constrained to `Aqua`**, bootstrapped and kickstarted from the
non-interactive caller. Do not use `RunAtLoad` or a timer: this test creates real mounts and must run
only on explicit request. A GUI LaunchAgent receives the GUI login bootstrap/security context; matching
the user's UID alone is insufficient. [source](https://developer.apple.com/library/archive/technotes/tn2083/_index.html)

The caller must be the active `/dev/console` user and `gui/<uid>` must exist. The agent writes an atomic
exit-status file and a log, so the SSH caller can wait, print the log tail, and return the exact status.
A unique label/run directory plus a global lock prevents accidental concurrent real-mount tests. The
agent is owned by `launchd`, so it survives SSH disconnect; reconnect via the printed `last` path.
No `sudo` is used: root does not manufacture a console session, and rootless bootstrap/kickstart worked
on this host. `launchctl` defines `gui/<uid>`, `bootstrap`, and `kickstart` for this purpose. [source](https://keith.github.io/xcode-man-pages/launchctl.1.html)

## Runner sketch (future `scripts/run-real-mount-e2e-gui.sh`)

```bash
#!/bin/bash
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
```

Intentionally do **not** install an SSH-side `EXIT`/`HUP` trap that boots out the agent: that would
kill the test on disconnect. Normal completion cleans the launchd service; after disconnect, use
`RUN=$(readlink "$BASE/last")`, inspect `output.log`/`exit`, then boot out `gui/<uid>/$(cat "$RUN/label")`.
The worker's child remains in its launchd process group, and the e2e script's existing EXIT trap owns
unmount-before-gateway cleanup.

## Alternatives and OS behavior

- `launchctl asuser`: reject as primary; it failed from this UID-501 Background context with audit-session
  `Operation not permitted`; it changes neither credentials nor environment. [source](https://keith.github.io/xcode-man-pages/launchctl.1.html)
- `osascript` Terminal: verified Aqua fallback, but creates a window, depends on Apple Events/TCC, and
  returns dispatch—not payload—status; retain the same log/status-file protocol.
- `open -a Terminal script.command`: verified last resort; still less control and its zero means only
  “opened”. Finder **Connect to Server** is the separate `/Volumes` fallback if macOS 26.4+ rejects a
  direct custom mount path. [source](https://support.apple.com/guide/mac-help/connect-disconnect-a-webdav-server-mac-mchlp1546/mac)
- macOS 13/14/15: use the same built-in launchd design, but smoke-test each release; macOS 26.5.1 is
  verified here. Screen lock leaves Aqua available; logout/no login cannot run it, and prompts need unlock.

## Evidence from this Mac (2026-08-02 local)

- `sw_vers; uname -m` -> macOS `26.5.1` (`25F80`), `arm64`.
- `id; tty; launchctl managername` -> `uid=501(arunoda)`, `not a tty`, `Background`.
- `who; stat -f '%Su %u' /dev/console` -> `arunoda console Jul 28 07:22`; `arunoda 501`.
- `launchctl print gui/501` -> status `0`; first fields `gui/501 = {` and `type = login`.
- `/sbin/mount_webdav` -> usage, status `22`; safe closed-port probe
  `mount_webdav -S http://127.0.0.1:1/ <empty-temp-dir>` -> status `19`, no mount row.
- `launchctl asuser 501 /bin/zsh -lc ...` -> `Could not switch to audit session 0x186b8: 1:
  Operation not permitted`, status `1`.
- From `Background`, temporary plist `bootstrap`/`kickstart`=`0`; worker `Aqua`, UID `501`, exit=`37`.
  A second shell saw worker `Aqua`, PPID `1`, exit=`41`, proving survival after the launching shell.
- Extracted sketch + harmless payload -> caller/status `23`, agent/payload `Aqua`; service/plist/lock cleaned.
- Corrected `osascript ... Terminal ... do script` -> dispatch `0`, worker `Aqua`, tty `/dev/ttys002`,
  payload marker `29`; `open -a Terminal probe.command` -> dispatch `0`, `Aqua`, marker `31`.
- A pre-existing WebDAV row and OKDisk PIDs `29065`, `29090`, `29911` were observed and not touched.

Aqua dispatch is proven; **successful `mount_webdav` inside it is not** (no new real mount was allowed).
Follow-up: require e2e `[1] REAL MOUNT` readiness, final unmount assertions, and no remaining mount row.

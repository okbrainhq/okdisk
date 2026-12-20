#!/bin/sh
# native/tests/portable.sh - small POSIX/Linux/macOS helpers sourced by native/tests/*.sh.
# Keeps Linux commands unchanged when available and falls back cleanly on macOS/BSD.

nat_os=$(uname -s)

nat_mode() {
  if [ "$nat_os" = Darwin ]; then
    stat -f %Lp "$1"
  else
    stat -c %a "$1"
  fi
}

nat_sha256() {
  if command -v sha256sum > /dev/null 2>&1; then
    sha256sum "$@"
  else
    shasum -a 256 "$@"
  fi
}

nat_hdr() {
  awk -v k="$2" 'BEGIN { lk = tolower(k) }
    {
      sub(/\r$/, "")
      i = index($0, ":")
      if (i > 0 && tolower(substr($0, 1, i - 1)) == lk) {
        v = substr($0, i + 1)
        sub(/^ /, "", v)
        print v
        exit
      }
    }' "$1"
}

nat_ms() {
  if [ "$nat_os" = Linux ]; then
    echo $(($(date +%s%N) / 1000000))
  else
    python3 -I -c 'import time; print(int(time.time() * 1000))'
  fi
}

nat_child_pids() {
  if [ "$nat_os" = Linux ]; then
    ps -o pid= --ppid "$1" 2>/dev/null
  else
    ps -eo pid=,ppid= 2>/dev/null | awk -v p="$1" '$2 == p { print $1 }'
  fi
}

nat_flock_free() {
  if command -v flock > /dev/null 2>&1; then
    flock -n "$1" true 2>/dev/null
  else
    python3 -I -c '
import fcntl, os, sys
fd = os.open(sys.argv[1], os.O_RDWR | os.O_CREAT, 0o600)
try:
    fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
except OSError:
    sys.exit(1)
finally:
    os.close(fd)
' "$1" 2>/dev/null
  fi
}

# Run in background (&): holds an exclusive flock on $1 until killed or (if $3 non-empty) $3 disappears.
# If $2 is non-empty, writes "held" to $2 after acquiring the lock.
nat_flock_hold() {
  if [ -n "${3:-}" ]; then
    if command -v flock > /dev/null 2>&1; then
      exec flock -n "$1" sh -c 'echo held > "$1"; while [ -e "$2" ]; do sleep 0.1; done' sh "$2" "$3"
    else
      exec python3 -I -c '
import fcntl, os, sys, time
fd = os.open(sys.argv[1], os.O_RDWR | os.O_CREAT, 0o600)
fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
if sys.argv[2]:
    with open(sys.argv[2], "w") as f:
        f.write("held\n")
while os.path.exists(sys.argv[3]):
    time.sleep(0.1)
' "$1" "${2:-}" "$3"
    fi
  else
    if command -v flock > /dev/null 2>&1; then
      exec sh -c 'exec 9<>"$1" && flock 9 && exec sleep 30' sh "$1"
    else
      exec python3 -I -c '
import fcntl, os, sys, time
fd = os.open(sys.argv[1], os.O_RDWR | os.O_CREAT, 0o600)
fcntl.flock(fd, fcntl.LOCK_EX)
time.sleep(30)
' "$1"
    fi
  fi
}

# nat_tree_snap DIR PRUNE_MODE WITH_MTIME
# PRUNE_MODE: "run" (skip ./tmp/run.*) or "svctmp" (skip *service/tmp)
# WITH_MTIME: 0 or 1
# Sourced into the caller's shell (no `local` in POSIX sh): only nat_-prefixed names are set, so
# callers' own variables (e.g. refused()'s pat) survive.
nat_tree_snap() {
  if [ "$nat_os" = Linux ]; then
    if [ "$2" = run ]; then
      nat_snap_pat='./tmp/run.*'
    else
      nat_snap_pat='*service/tmp'
    fi
    if [ "$3" = 1 ]; then
      nat_snap_fmt='%p %y %m %s %T@\n'
    else
      nat_snap_fmt='%p %y %m %s\n'
    fi
    (cd "$1" && find . -path "$nat_snap_pat" -prune -o -printf "$nat_snap_fmt" | LC_ALL=C sort &&
      find . -path "$nat_snap_pat" -prune -o -type f -print | LC_ALL=C sort | while read -r f; do sha256sum "$f"; done)
  else
    python3 -I -c '
import fnmatch, hashlib, os, stat, sys
root, mode, with_mtime = sys.argv[1], sys.argv[2], sys.argv[3] == "1"
pat = "./tmp/run.*" if mode == "run" else "*service/tmp"
def skip(rel):
    return fnmatch.fnmatch(rel, pat)
meta = []
files = []
def kind(m):
    if stat.S_ISDIR(m): return "d"
    if stat.S_ISLNK(m): return "l"
    if stat.S_ISREG(m): return "f"
    return "?"
def add(rel, full):
    st = os.lstat(full)
    k = kind(st.st_mode)
    perm = format(stat.S_IMODE(st.st_mode), "o")
    if with_mtime:
        meta.append(f"{rel} {k} {perm} {st.st_size} {st.st_mtime_ns}")
    else:
        meta.append(f"{rel} {k} {perm} {st.st_size}")
    if k == "f":
        files.append((rel, full))
add(".", root)
for dirpath, dirnames, filenames in os.walk(root):
    rel_dir = "." if dirpath == root else "./" + os.path.relpath(dirpath, root)
    keep = []
    for d in dirnames:
        r = "./" + d if rel_dir == "." else rel_dir + "/" + d
        if skip(r):
            continue
        keep.append(d)
        add(r, os.path.join(dirpath, d))
    dirnames[:] = keep
    for f in filenames:
        r = "./" + f if rel_dir == "." else rel_dir + "/" + f
        if skip(r):
            continue
        add(r, os.path.join(dirpath, f))
for line in sorted(meta):
    print(line)
for rel, full in sorted(files):
    h = hashlib.sha256()
    with open(full, "rb") as fp:
        for chunk in iter(lambda: fp.read(65536), b""):
            h.update(chunk)
    print(f"{h.hexdigest()}  {rel}")
' "$1" "$2" "$3"
  fi
}

#!/bin/bash
# Build a relocatable Linux server archive. No system install is performed.
set -euo pipefail
[[ $# == 1 ]] || { echo 'usage: package-server.sh OUTPUT.tar.gz' >&2; exit 2; }
[[ $(uname -s) == Linux ]] || { echo 'Build the Linux archive on Linux' >&2; exit 2; }
root=$(cd "$(dirname "$0")/.." && pwd)
archive=$1
case "$archive" in /*) ;; *) archive="$PWD/$archive" ;; esac
[[ ! -d "$archive" ]] || { echo 'OUTPUT.tar.gz must be a file' >&2; exit 2; }
scratch=$(mktemp -d "${TMPDIR:-/tmp}/okdisk-linux-package.XXXXXXXX")
pending=
trap 'rm -rf "$scratch"; if [[ -n $pending ]]; then rm -f "$pending"; fi' EXIT
build="$scratch/build"
package="$scratch/okdisk-server"
"${MAKE:-make}" -C "$root" build-server BUILD="$build"
mkdir -p "$package/bin"
install -m 755 "$build/okdiskctl" "$package/bin/okdiskctl"
install -m 755 "$build/okdiskd" "$package/bin/okdiskd"
install -m 755 "$build/okdisk-dav" "$package/bin/okdisk-dav"
install -m 644 "$root/linux/server/API.md" "$package/API.md"
cat > "$package/REQUIRES.txt" <<'EOF'
Requires only the system SQLite library (no Go or Python runtime required at runtime).
Run: bin/okdiskd --cli bin/okdiskctl --state /path/to/private/state
EOF
pending=$(mktemp "$(dirname "$archive")/.okdisk-server.XXXXXXXX")
tar -czf "$pending" -C "$scratch" okdisk-server
mv -f "$pending" "$archive"
printf 'Built %s\n' "$archive"

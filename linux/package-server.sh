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
"${MAKE:-make}" -C "$root" build-core BUILD="$build"
native=$(bash "$root/linux/build-native-dav.sh" "$build")
mkdir -p "$package/bin" "$package/service/okdisk_service/static"
install -m 755 "$build/okdiskctl" "$package/bin/okdiskctl"
install -m 644 "$root/linux/service/okdiskd.py" "$root/linux/service/API.md" "$package/service/"
install -m 644 "$root"/linux/service/okdisk_service/*.py "$package/service/okdisk_service/"
install -m 644 "$root"/linux/service/okdisk_service/static/* "$package/service/okdisk_service/static/"
cp -R "$root/linux/service/vendor" "$package/service/vendor"
cat > "$package/REQUIRES.txt" <<'EOF'
Run with Python 3, the system SQLite library, and util-linux prlimit (Python file downloads).
Use python3 -I -B service/okdiskd.py --cli bin/okdiskctl --state /path/to/private/state.
EOF
if [[ -n $native ]]; then
    install -m 755 "$native" "$package/bin/okdisk-dav"
    printf '%s\n' 'Native DAV additionally needs the system Expat runtime (e.g. libexpat1 or expat).' >> "$package/REQUIRES.txt"
else
    cat >> "$package/REQUIRES.txt" <<'EOF'
This is a Python-only package. In the Admin UI, save Sharing -> WebDAV engine -> python.
For first start with no saved engine, you may set OKDISK_DAV_BACKEND=python in the daemon environment.
A saved engine wins; selecting native without its helper will not fall back to Python.
EOF
fi
pending=$(mktemp "$(dirname "$archive")/.okdisk-server.XXXXXXXX")
tar --exclude=__pycache__ --exclude='*.pyc' -czf "$pending" -C "$scratch" okdisk-server
mv -f "$pending" "$archive"
printf 'Built %s\n' "$archive"

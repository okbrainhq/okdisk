#!/bin/bash
set -euo pipefail
mode=${1:?Select integrated or stand-ins}
repo=$PWD
build=${2:-$repo/build}
scratch=$(mktemp -d "${TMPDIR:-/tmp}/okdisk-apps.XXXXXXXX")
trap 'rm -rf "$scratch"' EXIT
case "$mode" in
    stand-ins)
        xcrun clang -Wall -Wextra -Werror macos/tests/standin.c -o "$scratch/standin"
        /bin/bash macos/bundle.sh Server "$scratch/out" "$build/macos" "$scratch/standin" "$scratch/standin"
        /bin/bash macos/bundle.sh Client "$scratch/out" "$build/macos" "$scratch/standin"
        source="$scratch/out"
        ;;
    integrated)
        source="$build"
        daemon="$source/OKDisk Server.app/Contents/Helpers/okdiskd"
        [[ -x "$daemon" ]] || { echo "Missing Server daemon helper: $daemon" >&2; exit 1; }
        ;;
    *) exit 2 ;;
esac
# Move the working location away from the checkout: no cwd-based resources can pass.
mkdir "$scratch/Relocated Apps"
for role in Server Client; do
    /usr/bin/ditto "$source/OKDisk $role.app" "$scratch/Relocated Apps/OKDisk $role.app"
    /usr/bin/codesign --verify --deep --strict "$scratch/Relocated Apps/OKDisk $role.app"
done
xcrun clang -Wall -Wextra -Werror macos/tests/fixture.c -o "$scratch/fixture"
(cd "$scratch" && "$build/macos/lifecycle" "$scratch" "$scratch/fixture")

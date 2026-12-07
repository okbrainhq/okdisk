#!/bin/bash
set -euo pipefail
mode=${1:?Select integrated or stand-ins}
repo=$PWD
scratch=$(mktemp -d "${TMPDIR:-/tmp}/okdisk-apps.XXXXXXXX")
trap 'rm -rf "$scratch"' EXIT
case "$mode" in
    stand-ins)
        xcrun clang -Wall -Wextra -Werror macos/tests/standin.c -o "$scratch/standin"
        /bin/bash macos/bundle.sh Server "$scratch/out" build/macos/OKDiskLauncher "$scratch/standin" linux/service
        /bin/bash macos/bundle.sh Client "$scratch/out" build/macos/OKDiskLauncher "$scratch/standin" "$scratch/standin"
        source="$scratch/out"
        ;;
    integrated) source="$repo/build" ;;
    *) exit 2 ;;
esac
# Move the working location away from the checkout: no cwd-based resources can pass.
mkdir "$scratch/Relocated Apps"
for role in Server Client; do
    /usr/bin/ditto "$source/OKDisk $role.app" "$scratch/Relocated Apps/OKDisk $role.app"
    /usr/bin/codesign --verify --deep --strict "$scratch/Relocated Apps/OKDisk $role.app"
done
(cd "$scratch" && "$repo/build/macos/lifecycle" "$scratch" "$repo/macos/tests/fixture.py")

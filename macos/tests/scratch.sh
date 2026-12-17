#!/bin/bash
set -euo pipefail
mode=${1:?Select integrated or stand-ins}
repo=$PWD
build=${2:-$repo/build}
backend=${3:-both}
scratch=$(mktemp -d "${TMPDIR:-/tmp}/okdisk-apps.XXXXXXXX")
trap 'rm -rf "$scratch"' EXIT
case "$mode" in
    stand-ins)
        xcrun clang -Wall -Wextra -Werror macos/tests/standin.c -o "$scratch/standin"
        case "$backend" in
            both) /bin/bash macos/bundle.sh Server "$scratch/out" "$build/macos" "$scratch/standin" "$scratch/standin" "$scratch/standin" ;;
            go)   /bin/bash macos/bundle.sh Server "$scratch/out" "$build/macos" "$scratch/standin" "$scratch/standin" "" ;;
            c)    /bin/bash macos/bundle.sh Server "$scratch/out" "$build/macos" "$scratch/standin" "" "$scratch/standin" ;;
            *)    exit 2 ;;
        esac
        source="$scratch/out"
        ;;
    integrated)
        source="$build"
        helpers="$source/OKDisk Server.app/Contents/Helpers"
        [[ -x "$helpers/okdiskctl" ]] || { echo "Missing Server CLI helper: $helpers/okdiskctl" >&2; exit 1; }
        case "$backend" in
            both)
                [[ -x "$helpers/okdiskd" ]] || { echo "Missing Go daemon helper: $helpers/okdiskd" >&2; exit 1; }
                [[ -x "$helpers/okdisk-native" ]] || { echo "Missing C daemon helper: $helpers/okdisk-native" >&2; exit 1; }
                ;;
            go)
                [[ -x "$helpers/okdiskd" ]] || { echo "Missing Go daemon helper: $helpers/okdiskd" >&2; exit 1; }
                [[ ! -e "$helpers/okdisk-native" ]] || { echo "Unexpected C daemon in Go-only bundle" >&2; exit 1; }
                ;;
            c)
                [[ -x "$helpers/okdisk-native" ]] || { echo "Missing C daemon helper: $helpers/okdisk-native" >&2; exit 1; }
                [[ ! -e "$helpers/okdiskd" ]] || { echo "Unexpected Go daemon in C-only bundle" >&2; exit 1; }
                ;;
            *) exit 2 ;;
        esac
        ;;
    *) exit 2 ;;
esac
# Move the working location away from the checkout: no cwd-based resources can pass.
mkdir "$scratch/Relocated Apps"
/usr/bin/ditto "$source/OKDisk Server.app" "$scratch/Relocated Apps/OKDisk Server.app"
/usr/bin/codesign --verify --deep --strict "$scratch/Relocated Apps/OKDisk Server.app"
for h in "$scratch/Relocated Apps/OKDisk Server.app/Contents/Helpers"/*; do
    /usr/bin/codesign --verify --strict "$h"
done
xcrun clang -Wall -Wextra -Werror macos/tests/fixture.c -o "$scratch/fixture"
(cd "$scratch" && "$build/macos/lifecycle" "$scratch" "$scratch/fixture" "$backend")

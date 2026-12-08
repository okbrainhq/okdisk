#!/bin/bash
# Rebuild over obsolete artifacts in a disposable output directory. Never run either app.
set -euo pipefail
executables=${1:?Expected executable directory}
helper=${2:?Expected C web helper}
scratch=$(mktemp -d "${TMPDIR:-/tmp}/okdisk-client-bundle.XXXXXXXX")
trap 'rm -rf "$scratch"' EXIT
app="$scratch/OKDisk Client.app"
contents="$app/Contents"
mkdir -p "$contents/PlugIns/OldFilesystem.appex" "$contents/Frameworks/Old.framework" \
    "$contents/Helpers" "$contents/Resources"
touch "$contents/Helpers/mount_okdisk" "$contents/Resources/old-mount.js" "$contents/embedded.provisionprofile"
/bin/bash macos/bundle.sh Client "$scratch" "$executables" "$helper"
/usr/bin/codesign --verify --deep --strict "$app"
python3 -B macos-acceptance/bundle_layout.py "$app"
echo 'Client bundle contains only the menu app, C web helper, icon and signing metadata; stale output removed.'

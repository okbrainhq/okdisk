#!/bin/bash
# Static verification only. Never launch the app, register its extension, or mount.
set -euo pipefail
app=$1
/usr/bin/codesign --verify --deep --strict "$app"
shopt -s nullglob
extensions=("$app/Contents/PlugIns/"*.appex)
[[ ${#extensions[@]} == 1 ]]
/usr/bin/codesign --verify --strict "${extensions[0]}"
[[ ! -e "$app/Contents/Helpers/okdisk-mount" ]]
mode=$(/usr/libexec/PlistBuddy -c 'Print :OKDiskSigningMode' "$app/Contents/Info.plist")
[[ $mode == adhoc ]] || { echo 'Static team signature verification passed; approval/attach not tested.'; exit 0; }

scratch=$(mktemp -d "${TMPDIR:-/tmp}/okdisk-fs-sign.XXXXXXXX")
trap 'rm -rf "$scratch"' EXIT
copy="$scratch/OKDisk Client.app"
/usr/bin/ditto "$app" "$copy"
helper="$copy/Contents/Helpers/okdisk-client"
module="$copy/Contents/PlugIns/$(basename "${extensions[0]}")"
plist="$module/Contents/Info.plist"
fail_with() {
    local text
    if text=$("$helper" --check-filesystem 2>&1); then
        echo 'Unexpected filesystem readiness'; exit 1
    fi
    [[ $text == *"$1"* ]] || { echo "Unexpected diagnostic: $text" >&2; exit 1; }
}
if initial=$("$helper" --check-filesystem 2>&1); then
    echo 'Unexpected filesystem readiness'; exit 1
fi
case "$initial" in
    *'ad hoc development build cannot mount'*)
        /usr/bin/codesign --remove-signature "$module"
        fail_with 'unsigned or its signature is invalid'
        /usr/bin/plutil -replace LSMinimumSystemVersion -string '999.0' "$plist"
        fail_with 'requires a newer macOS version'
        ;;
    *'require macOS 26'*|*'requires a newer macOS version'*)
        echo 'Current macOS is too old for signature diagnostics; incompatible OS correctly refused.'
        ;;
    *) echo "Unexpected diagnostic: $initial" >&2; exit 1 ;;
esac
printf '%s\n' 'Filesystem nested signatures and negative preflight checks passed; no activation tested.'

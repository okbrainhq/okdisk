#!/bin/bash
# Sign a freshly assembled Client, never an installed/running bundle.
set -euo pipefail
app=$1
extension=$2
entitlements=$3/entitlements.plist
metadata=$extension/Contents/Info.plist
mode=${OKDISK_SIGN_MODE:-adhoc}
identity=-
flags=(--timestamp=none)
ext_flags=()
case "$mode" in
    adhoc)
        if [[ -n ${OKDISK_TEAM_ID:-}${OKDISK_SIGN_IDENTITY:-}${OKDISK_FSKIT_PROFILE:-} ]]; then
            echo 'Client signing settings require OKDISK_SIGN_MODE=development or developer-id; refusing ad hoc fallback.' >&2
            exit 1
        fi
        echo 'Client: ad hoc development build (not distributable; native mounts disabled).' >&2
        ;;
    development|developer-id)
        : "${OKDISK_TEAM_ID:?Set the signing Team ID}"
        : "${OKDISK_SIGN_IDENTITY:?Set the local signing certificate SHA-1 fingerprint}"
        : "${OKDISK_FSKIT_PROFILE:?Set the local extension provisioning profile path}"
        identity=$OKDISK_SIGN_IDENTITY
        if [[ $(/usr/libexec/PlistBuddy -c 'Print :OKDiskFSKitPrototype' "$metadata" 2>/dev/null || :) == true ]]; then
            echo 'Client: refusing to provision a read-only FSKit prototype as a writable filesystem.' >&2
            exit 1
        fi
        python3 -I "$(dirname "$0")/validate-profile.py" "$mode" "$OKDISK_TEAM_ID" "$identity" \
            "$OKDISK_FSKIT_PROFILE" "$metadata"
        bundle_id=$(/usr/libexec/PlistBuddy -c 'Print :CFBundleIdentifier' "$metadata")
        /usr/bin/plutil -remove OKDiskFSKitCompileOnly "$metadata" 2>/dev/null || true
        /usr/bin/plutil -create xml1 "$entitlements"
        /usr/libexec/PlistBuddy -c "Add :com.apple.application-identifier string $OKDISK_TEAM_ID.$bundle_id" \
            -c "Add :com.apple.developer.team-identifier string $OKDISK_TEAM_ID" \
            -c 'Add :com.apple.developer.fskit.fsmodule bool true' \
            -c 'Add :com.apple.security.app-sandbox bool true' \
            -c 'Add :com.apple.security.files.user-selected.read-only bool true' \
            -c 'Add :com.apple.security.network.client bool true' "$entitlements"
        install -m 644 "$OKDISK_FSKIT_PROFILE" "$extension/Contents/embedded.provisionprofile"
        ext_flags=(--entitlements "$entitlements")
        if [[ $mode == developer-id ]]; then flags=(--timestamp --options runtime); fi
        ;;
    *) echo 'OKDISK_SIGN_MODE must be adhoc, development, or developer-id.' >&2; exit 2 ;;
esac

# Sign the deepest components first. Never use --deep to sign.
/usr/bin/codesign --force --sign "$identity" "${flags[@]}" ${ext_flags[@]+"${ext_flags[@]}"} "$extension"
/usr/bin/codesign --verify --strict "$extension"
/usr/bin/codesign --force --sign "$identity" "${flags[@]}" "$app/Contents/Helpers/okdisk-client"
/usr/bin/codesign --force --sign "$identity" "${flags[@]}" "$app"
if [[ $mode != adhoc ]]; then
    for component in "$extension" "$app/Contents/Helpers/okdisk-client" "$app"; do
        /usr/bin/codesign --verify --strict -R "anchor apple generic and certificate leaf[subject.OU] = \"$OKDISK_TEAM_ID\"" "$component"
    done
fi

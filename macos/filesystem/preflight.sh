#!/bin/bash
# Read-only checks for the SDK and the inputs to FSKit extension signing.
# Signing must happen inside-out: provision/sign the appex, embed it in the
# containing app, then sign the app. Neither check implies macOS approval or
# demonstrates a mount. This script does not register or enable an extension.
set -euo pipefail
umask 077

fail() { printf 'OKDisk FSKit preflight: %s\n' "$*" >&2; exit 1; }
usage() {
    printf '%s\n' 'usage: preflight.sh --sdk-only' \
        '       preflight.sh --signing CERT_SHA1 APPEX_PROFILE APPEX_BUNDLE_ID' >&2
    exit 2
}

case ${1-} in
    --sdk-only) [[ $# == 1 ]] || usage ;;
    --signing) [[ $# == 4 ]] || usage ;;
    *) usage ;;
esac

scratch=$(mktemp -d "${TMPDIR:-/tmp}/okdisk-fskit-preflight.XXXXXXXX")
trap 'rm -rf "$scratch"' EXIT

if [[ $1 == --sdk-only ]]; then
    sdk=$(xcrun --sdk macosx --show-sdk-path) || fail 'macOS SDK unavailable'
    cat > "$scratch/Resources.swift" <<'SWIFT'
import Foundation
import FSKit

// These calls require macOS 26, not the block-device-only FSKit in 15.4.
func resources(path: URL, abstractURL: URL) -> [FSResource] {
    [FSPathURLResource(url: path, writable: false), FSGenericURLResource(url: abstractURL)]
}

func extensionFileSystem<T: UnaryFileSystemExtension>(_ appExtension: T) -> FSUnaryFileSystem {
    appExtension.fileSystem
}
SWIFT
    xcrun --sdk macosx swiftc -warnings-as-errors -typecheck -sdk "$sdk" \
        -target "$(uname -m)-apple-macosx26.0" -module-cache-path "$scratch/modules" \
        "$scratch/Resources.swift" || fail 'public non-block FSKit APIs unavailable in the selected SDK'
    printf 'FSKit public non-block resource types type-checked against SDK %s; no mount tested.\n' \
        "$(xcrun --sdk macosx --show-sdk-version)"
    exit 0
fi

cert=$(printf '%s' "$2" | tr '[:lower:]' '[:upper:]')
profile=$3
bundle=$4
[[ $cert =~ ^[A-F0-9]{40}$ ]] || fail 'provide the SHA-1 identifier of an Apple code-signing identity'
[[ $bundle =~ ^[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+$ ]] || fail 'invalid extension bundle identifier'

# Capture only the result of the membership test; do not print Keychain entries.
identities=$(/usr/bin/security find-identity -v -p codesigning) || fail 'cannot enumerate local code-signing identities'
if ! printf '%s\n' "$identities" | /usr/bin/awk -v cert="$cert" '
    $2 == cert && $0 ~ /"(Apple Development|Apple Distribution|Developer ID Application): / { found = 1 }
    END { exit !found }'; then
    fail 'matching valid Apple code-signing identity not found in the local Keychain'
fi

[[ -f $profile && -r $profile ]] || fail 'extension provisioning profile missing or unreadable'
plist="$scratch/profile.plist"
/usr/bin/security cms -D -i "$profile" -o "$plist" >/dev/null 2>&1 || fail 'cannot decode extension provisioning profile'
extract() { /usr/bin/plutil -extract "$1" raw -expect "$2" -o - "$plist" 2>/dev/null; }
[[ $(extract 'Entitlements.com\.apple\.developer\.fskit\.fsmodule' bool) == true ]] || \
    fail 'provisioning profile does not authorize com.apple.developer.fskit.fsmodule'
team=$(extract TeamIdentifier.0 string) || fail 'provisioning profile has no signing team'
[[ $team =~ ^[A-Z0-9]{10}$ ]] || fail 'provisioning profile has an invalid signing team'
[[ $(extract 'Entitlements.com\.apple\.developer\.team-identifier' string) == "$team" ]] || \
    fail 'provisioning profile team entitlement does not match the signing team'
app_id=$(extract 'Entitlements.com\.apple\.application-identifier' string) || fail 'provisioning profile has no application identifier'
[[ $app_id == "$team.$bundle" ]] || fail 'provisioning profile does not match the exact extension bundle identifier'
expiry=$(extract ExpirationDate date) || fail 'provisioning profile has no expiration date'
expiry_seconds=$(/bin/date -j -u -f '%Y-%m-%dT%H:%M:%SZ' "$expiry" '+%s' 2>/dev/null) || fail 'unreadable provisioning profile expiration'
(( expiry_seconds > $(/bin/date '+%s') )) || fail 'extension provisioning profile has expired'

count=$(extract DeveloperCertificates array) || fail 'provisioning profile has no authorized signing certificates'
for ((i = 0; i < count; i++)); do
    data=$(extract "DeveloperCertificates.$i" data) || fail 'unreadable certificate in provisioning profile'
    hash=$(printf '%s' "$data" | /usr/bin/base64 -D | /usr/bin/shasum -a 1 | /usr/bin/awk '{print toupper($1)}') || \
        fail 'cannot fingerprint certificate in provisioning profile'
    if [[ $hash == "$cert" ]]; then
        printf '%s\n' 'Local identity and extension profile match. Signing, OS approval and mounting remain unverified.'
        exit 0
    fi
done
fail 'profile does not authorize the selected signing certificate'

#!/bin/bash
set -euo pipefail
mode=${1:?Select integrated or stand-ins}
repo=$PWD
scratch=$(mktemp -d "${TMPDIR:-/tmp}/okdisk-apps.XXXXXXXX")
trap 'rm -rf "$scratch"' EXIT
case "$mode" in
    stand-ins)
        xcrun clang -Wall -Wextra -Werror macos/tests/standin.c -o "$scratch/standin"
        /bin/bash macos/bundle.sh Server "$scratch/out" build/macos "$scratch/standin" linux/service
        # Loader-only test fixture; never registered with macOS or passed to mount.
        mock="$scratch/module/LoaderFixture.appex/Contents"
        mkdir -p "$mock/MacOS"
        cp "$scratch/standin" "$mock/MacOS/LoaderFixture"
        cat > "$mock/Info.plist" <<'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
    <key>CFBundleExecutable</key><string>LoaderFixture</string>
    <key>CFBundleIdentifier</key><string>org.okdisk.v2.client.loaderfixture</string>
    <key>CFBundlePackageType</key><string>XPC!</string>
    <key>EXAppExtensionAttributes</key><dict>
        <key>EXExtensionPointIdentifier</key><string>com.apple.fskit.fsmodule</string>
    </dict>
</dict></plist>
PLIST
        env -u OKDISK_TEAM_ID -u OKDISK_SIGN_IDENTITY -u OKDISK_FSKIT_PROFILE -u OKDISK_CLIENT_BUNDLE_ID \
            OKDISK_SIGN_MODE=adhoc /bin/bash macos/bundle.sh Client "$scratch/out" build/macos "$scratch/standin" "$scratch/module"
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

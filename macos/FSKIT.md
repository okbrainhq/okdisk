# Native OKDisk volumes: build, provision, and approve

The Client builds the first-party FSKit extension from `macos/filesystem/` and embeds the `.appex`
under `Contents/PlugIns`. Mounting needs macOS 26 or later for the security-scoped path resource, and at least the version declared by the extension's `LSMinimumSystemVersion`.
There is no separate filesystem runtime. Server packaging does not need an FSKit identity.

## Browser development (no Apple signing credentials)

```sh
OKDISK_SIGN_MODE=adhoc make build
```

This is the default if no signing settings are provided. The Client and its extension are signed ad hoc
for packaging and browser development. The extension does not receive the restricted FSKit entitlement
in this mode; native mounts are disabled. This is **not a distributable build**. A read-only prototype may be packaged for this build mode, but cannot be provisioned or used by the Client as a read/write filesystem. A configured team build
never falls back to ad hoc signing if validation fails.

## Provisioned local development (paid Apple Developer Program team)

1. Choose the explicit Client bundle ID for your team (`OKDISK_CLIENT_BUNDLE_ID`; the default is
   `org.okdisk.v2.client`). Build ad hoc once to inspect the exact derived extension identity:

   ```sh
   OKDISK_CLIENT_BUNDLE_ID='com.example.okdisk.client' make build-macos-client
   for info in 'build/OKDisk Client.app'/Contents/PlugIns/*.appex/Contents/Info.plist; do
       /usr/libexec/PlistBuddy -c 'Print :CFBundleIdentifier' "$info"
   done
   ```

2. In Apple Developer **Certificates, Identifiers & Profiles**, register the **exact extension bundle
   ID** as an explicit macOS App ID with **FSKit Module** enabled. Register the test Mac with the same
   team. Create a **Mac App Development** provisioning profile for that extension ID, choosing the
   local **Apple Development** signing certificate and registered test Mac. Download the profile to a
   local path. The host and the C client helper are signed with the same identity; neither requests the
   restricted FSKit entitlement or needs a host profile for this build.
3. Use `security find-identity -v -p codesigning` locally to find the certificate's SHA-1 fingerprint
   (a selector, not a private key). Supply the Team ID, fingerprint, and local profile path through the
   environment. The signing key stays in Keychain. Do not paste credentials into chat or commit profiles.

   ```sh
   export OKDISK_CLIENT_BUNDLE_ID='com.example.okdisk.client'
   export OKDISK_SIGN_MODE=development
   export OKDISK_TEAM_ID='YOURTEAMID'
   export OKDISK_SIGN_IDENTITY='LOCAL_CERTIFICATE_SHA1'
   export OKDISK_FSKIT_PROFILE='/absolute/local/path/to/extension.provisionprofile'
   make build-macos-client
   ```

4. Open that exact built Client in the intended macOS user session. Enable the OKDisk extension in
   **System Settings → General → Login Items & Extensions → File System Extensions**. If switching
   builds, check that macOS has registered and enabled the intended copy. Keep existing apps and data
   intact: if testing alongside a running installation, use an isolated checkout, a distinct test bundle
   identity, a scratch app state root and an unused port. Do not replace a running or installed app.

   ```sh
   'build/OKDisk Client.app/Contents/Helpers/okdisk-client' --check-filesystem
   ```

   This checks the assembled bundle and asks macOS about the exact embedded extension. A zero exit
   code means “enabled” only, not “mounted”. In the Client, select a scratch server folder, mount it,
   then test Finder file access and normal eject. A failed or unapproved preflight is not mounting
   evidence. Neither building nor diagnostics changes extension approval or system security settings.

## Developer ID signing (distribution preparation)

Use the same explicit IDs and FSKit Module capability, a local **Developer ID Application** signing
identity, and an extension profile generated for **Developer ID** for the same App ID and certificate.
Set `OKDISK_SIGN_MODE=developer-id` with the corresponding team, identity fingerprint and profile.
The build verifies that the profile is current, names the exact extension and team, lists the certificate
and authorizes FSKit. It signs the extension and helper first, then the app, with hardened runtime and
secure timestamps. Signing is not notarization or a distribution test; submit the signed Client for
Apple notarization and staple the ticket before distribution, then verify and run the native mount/eject
gate on a clean supported Mac. This build does not contact the Developer portal or obtain credentials.

Apple references: [FSKit sample and approval workflow](https://developer.apple.com/documentation/fskit/building-a-passthrough-file-system),
[FSKit Module capability by certificate type](https://developer.apple.com/help/account/reference/supported-capabilities-macos/),
[development provisioning profiles](https://developer.apple.com/help/account/provisioning-profiles/create-a-development-provisioning-profile/),
[Developer ID signing and provisioning](https://developer.apple.com/help/account/certificates/create-developer-id-certificates/).

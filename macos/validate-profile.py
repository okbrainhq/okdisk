#!/usr/bin/env python3
"""Fail early on local FSKit provisioning mismatches; macOS is final authority."""
import datetime
import hashlib
import plistlib
import re
import subprocess
import sys


def validate(mode, team, fingerprint, path, metadata):
    if not re.fullmatch(r"[A-Z0-9]{10}", team) or not re.fullmatch(r"[A-Fa-f0-9]{40}", fingerprint):
        raise ValueError("expected a Team ID and the local signing certificate SHA-1 fingerprint")
    identities = subprocess.run(["/usr/bin/security", "find-identity", "-v", "-p", "codesigning"],
                                capture_output=True, text=True, check=True).stdout
    cert_class = {"development": "Apple Development:", "developer-id": "Developer ID Application:"}[mode]
    if not re.search(r'^\s*\d+\) ' + fingerprint.upper() + r' "' + cert_class, identities, re.M):
        raise ValueError(f"no matching valid {cert_class.rstrip(':')} identity in the local keychain")
    result = subprocess.run(["/usr/bin/security", "cms", "-D", "-i", path], capture_output=True, check=True)
    profile = plistlib.loads(result.stdout)
    with open(metadata, "rb") as f:
        bundle_id = plistlib.load(f)["CFBundleIdentifier"]
    allowed = profile["Entitlements"]
    if ("OSX" not in profile["Platform"] or team not in profile["TeamIdentifier"] or
            allowed.get("com.apple.developer.team-identifier", team) != team or
            allowed.get("com.apple.application-identifier") != team + "." + bundle_id):
        raise ValueError("profile must authorize the exact macOS extension bundle ID on the configured Team ID")
    if profile["ExpirationDate"] <= datetime.datetime.now(datetime.timezone.utc).replace(tzinfo=None):
        raise ValueError("extension provisioning profile expired")
    if fingerprint.upper() not in {hashlib.sha1(cert).hexdigest().upper() for cert in profile["DeveloperCertificates"]}:
        raise ValueError("extension profile does not authorize this signing certificate")
    if (mode == "development" and not profile.get("ProvisionedDevices") or
            mode == "developer-id" and not profile.get("ProvisionsAllDevices")):
        raise ValueError("profile does not match the selected signing mode (development must list registered Macs)")
    fskit = "com.apple.developer.fskit.fsmodule"
    if allowed.get(fskit) is not True:
        raise ValueError("extension provisioning profile does not authorize FSKit Module")


if __name__ == "__main__":
    try:
        validate(*sys.argv[1:])
    except (KeyError, ValueError, TypeError, OSError, subprocess.CalledProcessError) as exc:
        # Don't print command output, signing certificate listings or profile contents.
        print("Client: " + (str(exc) if type(exc) is ValueError else "could not validate local FSKit signing inputs"),
              file=sys.stderr)
        sys.exit(1)

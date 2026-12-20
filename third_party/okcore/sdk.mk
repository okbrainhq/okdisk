# third_party/okcore/sdk.mk - pinned metadata for vendored prebuilt OkCore SDKs.
#
# Full uncompressed prebuilt OkCore 0.5.0 SDKs live under:
#   third_party/okcore/<os>-<arch>/
# Supported platforms:
#   darwin-arm64   (HOST: Darwin arm64)
#   darwin-x86_64  (HOST: Darwin x86_64)
#   linux-x86_64   (HOST: Linux x86_64)
#   linux-aarch64  (HOST: Linux aarch64)
#
# Each vendored platform's SHA256SUMS file digest MUST be pinned here before
# native/native.mk will verify files or execute anything from the SDK.
# See third_party/okcore/README.md for refresh instructions.

OKCORE_SDK_VERSION   := 0.5.0
OKCORE_SDK_PLATFORMS := darwin-arm64 darwin-x86_64 linux-x86_64 linux-aarch64

# Pinned SHA256SUMS digests for in-tree vendored SDKs (third_party/okcore/<os>-<arch>/SHA256SUMS).
# Set each platform to its exact 64-hex SHA-256 digest when staging/refreshing the vendored SDK.
# Provenance: OkCore 0.5.0 (commit 4c4dd84). Linux SDKs cross-built with Zig cc 0.14.1
# (-target <arch>-linux-gnu.2.28, zig ar; CFLAGS=-O2 -g0, LDFLAGS=-s,
# CPPFLAGS='-include linux/sockios.h'): glibc >= 2.28, not musl. Darwin SDKs built with
# Apple clang 21, -mmacosx-version-min=11.0.
OKCORE_SDK_SUM_DARWIN_ARM64  := e6dd8ea42e1647cffd193f3ba6a88b50f8ef52e188b7e88ca38c88a16eb63eb5
OKCORE_SDK_SUM_DARWIN_X86_64 := d0ef84ef2611ecfb9b52cf828aed63b8e776053b5146215d29efe44f89cf879a
OKCORE_SDK_SUM_LINUX_X86_64  := 788436bac54d8b624ce2143c0da87664f2229f5e67123abca5c18f21a0485577
OKCORE_SDK_SUM_LINUX_AARCH64 := 5c6087d5eb121e87baab5fcaa8de4be92db18cea8e5619884c370cec31d1d937

# Preserved trusted override digests for explicit OKCORE_SDK=... / NATIVE_SDK=... overrides
# when NATIVE_SDK_SUMS is not explicitly set. These are NEVER accepted for in-tree SDKs
# unless they also match the platform's OKCORE_SDK_SUM_* pin above.
NATIVE_SDK_SUM_STREAM       := a1dc63972543f555c991ff6e857fae7dcb1c51b4324a71aa9cc9157318bce960
NATIVE_SDK_SUM_BASE         := ddcb39342d7d8e947879f0b17f2596a7bf54cd25e41f10518e7ae83718dc7eb9
NATIVE_SDK_SUM_DARWIN_ARM64 := cac1b725e3429540329bbb34a8c0b24b349d2217882e51c2c1ee3e63c21c8160

OKCORE_SDK_COMPAT_SUMS_DARWIN_ARM64  := $(NATIVE_SDK_SUM_DARWIN_ARM64)
OKCORE_SDK_COMPAT_SUMS_DARWIN_X86_64 :=
OKCORE_SDK_COMPAT_SUMS_LINUX_X86_64  := $(NATIVE_SDK_SUM_STREAM) $(NATIVE_SDK_SUM_BASE)
OKCORE_SDK_COMPAT_SUMS_LINUX_AARCH64 :=

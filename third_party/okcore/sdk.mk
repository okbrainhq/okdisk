# third_party/okcore/sdk.mk - pinned metadata for vendored prebuilt OkCore SDKs.
#
# Full uncompressed prebuilt OkCore 0.4.2 SDKs live under:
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

OKCORE_SDK_VERSION   := 0.4.2
OKCORE_SDK_PLATFORMS := darwin-arm64 darwin-x86_64 linux-x86_64 linux-aarch64

# Pinned SHA256SUMS digests for in-tree vendored SDKs (third_party/okcore/<os>-<arch>/SHA256SUMS).
# Set each platform to its exact 64-hex SHA-256 digest when staging/refreshing the vendored SDK.
# Provenance: OkCore 0.4.2 (commit 77381a9); Linux SDKs cross-built with Zig cc 0.14.1
# targeting gnu.2.28 (glibc >= 2.28, not musl).
OKCORE_SDK_SUM_DARWIN_ARM64  := a3bbda5dab180cd0d5b63c1ae3cfb1274a16e545ca51b82f6c094c0c96c0f122
OKCORE_SDK_SUM_DARWIN_X86_64 := e11fefcfeda193236134dd9816540d25b3f4b040c087eb2f7ec1bf16a925457c
OKCORE_SDK_SUM_LINUX_X86_64  := d4eb1a1eae966410534d2e829985ea2d2b1f5af981b342ff13b9c187bdfa0e41
OKCORE_SDK_SUM_LINUX_AARCH64 := a245bb429419ff65d7e2953b90737222b032957ff51b9298809f12a558d0bffb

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

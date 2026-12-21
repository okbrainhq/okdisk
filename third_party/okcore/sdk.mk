# third_party/okcore/sdk.mk - pinned metadata, resolution and pre-execution verification for
# vendored prebuilt OkCore SDKs.
#
# Full uncompressed prebuilt OkCore 0.6.0 SDKs live under:
#   third_party/okcore/<os>-<arch>/
# Supported platforms:
#   darwin-arm64   (HOST: Darwin arm64)
#   darwin-x86_64  (HOST: Darwin x86_64)
#   linux-x86_64   (HOST: Linux x86_64)
#   linux-aarch64  (HOST: Linux aarch64)
#
# Each vendored platform's SHA256SUMS file digest MUST be pinned here before
# native/native.mk or pilot/pilot.mk will verify files or execute anything from the SDK.
# See third_party/okcore/README.md for refresh instructions.

OKCORE_SDK_VERSION   := 0.6.0
OKCORE_SDK_PLATFORMS := darwin-arm64 darwin-x86_64 linux-x86_64 linux-aarch64

# Pinned SHA256SUMS digests for in-tree vendored SDKs (third_party/okcore/<os>-<arch>/SHA256SUMS).
# Set each platform to its exact 64-hex SHA-256 digest when staging/refreshing the vendored SDK.
# Provenance: OkCore 0.6.0 (commit e363e73c061c895537d08d339d0163fb1f71f836). Linux SDKs
# cross-built with Zig cc 0.14.1 (-target <arch>-linux-gnu.2.28, zig ar; CFLAGS=-O2 -g0,
# LDFLAGS=-s, CPPFLAGS='-include linux/sockios.h'): glibc >= 2.28, not musl. Darwin SDKs built
# with Apple clang 21.0.0, -mmacosx-version-min=11.0 -O2 -g0.
OKCORE_SDK_SUM_DARWIN_ARM64  := e42a8751a040abd8a276e58a2d432e442ba131649fe4b37188b8ccab96f4c3c4
OKCORE_SDK_SUM_DARWIN_X86_64 := 76fb530ffa1c1250a9e0b34927c015ea308a25010e4f076a6f12b809027d72d6
OKCORE_SDK_SUM_LINUX_X86_64  := 459c026a1a1707bc956642e3395c74311992b0963725ec5cf9e90cd95b957e81
OKCORE_SDK_SUM_LINUX_AARCH64 := 3faac42b01fe51306f32d471f8afb70db1fbc874368ddf960d61a5ee5e5eda8f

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

# Shared host-platform SDK resolution and pre-execution verification used by native/native.mk
# and pilot/pilot.mk. Resolution order: explicit NATIVE_SDK, then explicit OKCORE_SDK, then
# in-tree third_party/okcore/<os>-<arch> (never build/okcore-* or ../okcore/build/sdk).
OKCORE_SDK_DIR   := $(abspath $(dir $(lastword $(MAKEFILE_LIST))))
OKCORE_HOST_OS   := $(shell uname -s)
OKCORE_HOST_ARCH := $(shell uname -m)
OKCORE_HOST_SM   := $(OKCORE_HOST_OS) $(OKCORE_HOST_ARCH)
OKCORE_SHA256    := $(if $(shell command -v sha256sum 2>/dev/null),sha256sum,shasum -a 256)

ifeq ($(OKCORE_HOST_SM),Darwin arm64)
OKCORE_SDK_PLATFORM    := darwin-arm64
OKCORE_SDK_IN_TREE_SUM := $(OKCORE_SDK_SUM_DARWIN_ARM64)
OKCORE_SDK_COMPAT_SUMS := $(OKCORE_SDK_COMPAT_SUMS_DARWIN_ARM64)
else ifeq ($(OKCORE_HOST_SM),Darwin x86_64)
OKCORE_SDK_PLATFORM    := darwin-x86_64
OKCORE_SDK_IN_TREE_SUM := $(OKCORE_SDK_SUM_DARWIN_X86_64)
OKCORE_SDK_COMPAT_SUMS := $(OKCORE_SDK_COMPAT_SUMS_DARWIN_X86_64)
else ifeq ($(OKCORE_HOST_SM),Linux x86_64)
OKCORE_SDK_PLATFORM    := linux-x86_64
OKCORE_SDK_IN_TREE_SUM := $(OKCORE_SDK_SUM_LINUX_X86_64)
OKCORE_SDK_COMPAT_SUMS := $(OKCORE_SDK_COMPAT_SUMS_LINUX_X86_64)
else ifeq ($(OKCORE_HOST_SM),Linux aarch64)
OKCORE_SDK_PLATFORM    := linux-aarch64
OKCORE_SDK_IN_TREE_SUM := $(OKCORE_SDK_SUM_LINUX_AARCH64)
OKCORE_SDK_COMPAT_SUMS := $(OKCORE_SDK_COMPAT_SUMS_LINUX_AARCH64)
else
OKCORE_SDK_PLATFORM    :=
OKCORE_SDK_IN_TREE_SUM :=
OKCORE_SDK_COMPAT_SUMS :=
endif

OKCORE_SDK_IN_TREE     := $(if $(OKCORE_SDK_PLATFORM),$(OKCORE_SDK_DIR)/$(OKCORE_SDK_PLATFORM))
OKCORE_SDK_OVERRIDE    := $(strip $(if $(filter undefined,$(origin NATIVE_SDK)),,$(NATIVE_SDK)))
ifeq ($(OKCORE_SDK_OVERRIDE),)
OKCORE_SDK_OVERRIDE    := $(strip $(if $(filter undefined,$(origin OKCORE_SDK)),,$(OKCORE_SDK)))
endif
ifneq ($(OKCORE_SDK_OVERRIDE),)
OKCORE_SDK_EFFECTIVE   := $(abspath $(OKCORE_SDK_OVERRIDE))
OKCORE_SDK_IS_OVERRIDE := 1
else
OKCORE_SDK_EFFECTIVE   := $(OKCORE_SDK_IN_TREE)
OKCORE_SDK_IS_OVERRIDE := 0
endif

OKCORE_SDK_SUMS_EXPLICIT := $(if $(filter undefined,$(origin NATIVE_SDK_SUMS)),0,1)
OKCORE_SDK_OVERRIDE_SUMS := $(strip $(OKCORE_SDK_IN_TREE_SUM) $(OKCORE_SDK_COMPAT_SUMS))
ifeq ($(OKCORE_SDK_IS_OVERRIDE),1)
NATIVE_SDK_SUMS          ?= $(OKCORE_SDK_OVERRIDE_SUMS)
else
NATIVE_SDK_SUMS          ?= $(OKCORE_SDK_IN_TREE_SUM)
endif

okcore_sq   = '$(subst ','\'',$(1))'
OKCORE_SDKQ = $(call okcore_sq,$(OKCORE_SDK_EFFECTIVE))

# $(call okcore_sdk_verify,<label>,<required-header>,<stamp-file>)
# Verifies HOST, pinned SHA256SUMS digest, every manifest file hash, absence of a spurious
# in-tree build/ directory, regular executable bits on bin/ok-sdk and bin/ok-embed, and only
# then runs bin/ok-sdk verify. On any failure removes <stamp-file> and exits nonzero.
define okcore_sdk_verify
@stamp=$(call okcore_sq,$(3)); \
label=$(call okcore_sq,$(1)); \
if [ -z $(OKCORE_SDKQ) ]; then \
  rm -f "$$stamp"; \
  printf '%s: unsupported host platform %s for bundled OkCore %s SDK\n' \
    "$$label" $(call okcore_sq,$(OKCORE_HOST_SM)) $(call okcore_sq,$(OKCORE_SDK_VERSION)) >&2; \
  printf '  bundled platforms: %s\n' $(call okcore_sq,$(OKCORE_SDK_PLATFORMS)) >&2; \
  echo "  pass OKCORE_SDK=/abs/path NATIVE_SDK_SUMS=<reviewed-sha256sums-digest> to use a reviewed local SDK" >&2; \
  exit 1; \
fi; \
[ -f $(OKCORE_SDKQ)/$(2) ] || { \
  rm -f "$$stamp"; \
  if [ "$(OKCORE_SDK_IS_OVERRIDE)" = 1 ]; then \
    printf '%s: no OkCore %s SDK at %s\n' "$$label" $(call okcore_sq,$(OKCORE_SDK_VERSION)) $(OKCORE_SDKQ) >&2; \
    echo "  check OKCORE_SDK / NATIVE_SDK, or omit them to use third_party/okcore/<os>-<arch>" >&2; \
  else \
    printf '%s: no OkCore %s SDK at %s (bundled platform: %s)\n' \
      "$$label" $(call okcore_sq,$(OKCORE_SDK_VERSION)) $(OKCORE_SDKQ) $(call okcore_sq,$(OKCORE_SDK_PLATFORM)) >&2; \
    echo "  see third_party/okcore/README.md, or pass OKCORE_SDK=/abs/path (or NATIVE_SDK=/abs/path)" >&2; \
  fi; \
  exit 1; \
}; \
h=""; \
[ -f $(OKCORE_SDKQ)/HOST ] && [ ! -L $(OKCORE_SDKQ)/HOST ] && h=$$(cat $(OKCORE_SDKQ)/HOST) && u=$$(uname -sm) && [ "$$h" = "$$u" ] || { \
  rm -f "$$stamp"; \
  printf '%s: SDK %s is built for %s, not %s\n' "$$label" $(OKCORE_SDKQ) "$${h:-unknown}" "$$(uname -sm)" >&2; \
  exit 1; \
}; \
[ -f $(OKCORE_SDKQ)/SHA256SUMS ] && [ ! -L $(OKCORE_SDKQ)/SHA256SUMS ] || { \
  rm -f "$$stamp"; \
  printf '%s: missing or non-regular %s/SHA256SUMS\n' "$$label" $(OKCORE_SDKQ) >&2; \
  exit 1; \
}; \
d=$$($(OKCORE_SHA256) < $(OKCORE_SDKQ)/SHA256SUMS | cut -d' ' -f1); \
if [ "$(OKCORE_SDK_SUMS_EXPLICIT)" = 1 ]; then \
  [ -n $(call okcore_sq,$(NATIVE_SDK_SUMS)) ] && [ "$$d" = $(call okcore_sq,$(NATIVE_SDK_SUMS)) ] || { \
    rm -f "$$stamp"; \
    printf '%s: %s/SHA256SUMS is %s, not the pinned OkCore SDK\n  (%s); use the pinned SDK, or set NATIVE_SDK_SUMS to a reviewed digest\n' \
      "$$label" $(OKCORE_SDKQ) "$$d" $(call okcore_sq,$(NATIVE_SDK_SUMS)) >&2; exit 1; }; \
elif [ "$(OKCORE_SDK_IS_OVERRIDE)" = 0 ]; then \
  if [ -z $(call okcore_sq,$(OKCORE_SDK_IN_TREE_SUM)) ]; then \
    rm -f "$$stamp"; \
    printf '%s: no pinned in-tree OkCore %s SDK digest for %s in third_party/okcore/sdk.mk (got %s)\n  update third_party/okcore/sdk.mk, or pass OKCORE_SDK=/abs/path NATIVE_SDK_SUMS=<reviewed-digest>\n' \
      "$$label" $(call okcore_sq,$(OKCORE_SDK_VERSION)) $(call okcore_sq,$(OKCORE_SDK_PLATFORM)) "$$d" >&2; exit 1; \
  fi; \
  [ "$$d" = $(call okcore_sq,$(OKCORE_SDK_IN_TREE_SUM)) ] || { \
    rm -f "$$stamp"; \
    printf '%s: %s/SHA256SUMS is %s, not the pinned %s OkCore %s SDK\n  (pinned: %s in third_party/okcore/sdk.mk)\n' \
      "$$label" $(OKCORE_SDKQ) "$$d" $(call okcore_sq,$(OKCORE_SDK_PLATFORM)) $(call okcore_sq,$(OKCORE_SDK_VERSION)) $(call okcore_sq,$(OKCORE_SDK_IN_TREE_SUM)) >&2; exit 1; }; \
else \
  allowed=$(call okcore_sq,$(OKCORE_SDK_OVERRIDE_SUMS)); \
  if [ -z "$$allowed" ]; then \
    rm -f "$$stamp"; \
    printf '%s: no pinned default OkCore %s SDK digest for %s (got %s);\n  set NATIVE_SDK_SUMS to a reviewed digest\n' \
      "$$label" $(call okcore_sq,$(OKCORE_SDK_VERSION)) $(call okcore_sq,$(OKCORE_HOST_SM)) "$$d" >&2; exit 1; \
  fi; \
  set -f; ok=0; \
  for a in $$allowed; do \
    if [ "$$d" = "$$a" ]; then ok=1; break; fi; \
  done; \
  set +f; \
  [ "$$ok" = 1 ] || { \
    rm -f "$$stamp"; \
    printf '%s: %s/SHA256SUMS is %s, not a pinned %s OkCore %s SDK\n  (allowed: %s); use a pinned SDK, or set NATIVE_SDK_SUMS to a reviewed digest\n' \
      "$$label" $(OKCORE_SDKQ) "$$d" $(call okcore_sq,$(OKCORE_HOST_SM)) $(call okcore_sq,$(OKCORE_SDK_VERSION)) "$$allowed" >&2; exit 1; }; \
fi; \
(cd $(OKCORE_SDKQ) && $(OKCORE_SHA256) -c SHA256SUMS > /dev/null) || { rm -f "$$stamp"; exit 1; }; \
[ "$(OKCORE_SDK_IS_OVERRIDE)" = 1 ] || [ ! -e $(OKCORE_SDKQ)/build ] || { rm -f "$$stamp"; \
  printf '%s: spurious build directory inside vendored SDK %s\n' "$$label" $(OKCORE_SDKQ) >&2; exit 1; }; \
[ -f $(OKCORE_SDKQ)/bin/ok-sdk ] && [ ! -L $(OKCORE_SDKQ)/bin/ok-sdk ] && [ -x $(OKCORE_SDKQ)/bin/ok-sdk ] || { rm -f "$$stamp"; \
  printf '%s: %s/bin/ok-sdk is missing, non-regular, or not executable\n' "$$label" $(OKCORE_SDKQ) >&2; exit 1; }; \
[ -f $(OKCORE_SDKQ)/bin/ok-embed ] && [ ! -L $(OKCORE_SDKQ)/bin/ok-embed ] && [ -x $(OKCORE_SDKQ)/bin/ok-embed ] || { rm -f "$$stamp"; \
  printf '%s: %s/bin/ok-embed is missing, non-regular, or not executable\n' "$$label" $(OKCORE_SDKQ) >&2; exit 1; }; \
sh $(OKCORE_SDKQ)/bin/ok-sdk verify $(OKCORE_SDKQ) > /dev/null || { rm -f "$$stamp"; exit 1; }
endef

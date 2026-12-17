# native/native.mk - opt-in native OKDisk daemon (native/README.md). Included by the root Makefile;
# nothing else depends on these targets and none of them needs Go.
#   make native         build/okdisk-native and the real build/okdiskctl
#   make native-check   fast native/tests/*.sh (BIN=, CLI= in the environment, run from the
#                       repository root); a script re-runs only when its own inputs changed
#   make native-check-large  opt-in real >1 GiB HTTP upload test (needs OkCore 0.4.2 64-bit)
#   make native-run     make a fresh pilot fixture under build/native/fixtures and serve it
#   make native-dist    build/okdisk-native-<os>-<arch>.tar.gz: daemon, okdiskctl, fixture helper,
#                       run script, README and the OkCore licence notice (relocatable, no Go)
#   make native-dist-check  unpack that tarball in a fresh scratch directory and test it there
#   make native-sdk-check   isolated temp-clone + negative tamper verification of vendored SDKs
# Offline: cc, make, sh, cksum, sha256sum (or shasum -a 256), tar, sqlite3 (already needed by the
# core), curl for the tests, and the OkCore 0.4.2 SDK.
# SDK resolution prefers the in-tree vendored SDK at third_party/okcore/<os>-<arch> (never
# build/okcore-0.4.2 or a sibling ../okcore/build/sdk), unless explicitly overridden via
# NATIVE_SDK=/abs/path or OKCORE_SDK=/abs/path. Every build checks HOST, verifies the SHA256SUMS
# digest against the per-platform pin in third_party/okcore/sdk.mk (or an explicit quoted
# NATIVE_SDK_SUMS=<digest>, or the preserved trusted override allowlist for explicit overrides),
# checks every manifest file hash and executable bits, and only then runs bin/ok-sdk verify.

include third_party/okcore/sdk.mk

BUILD          ?= build
CC             ?= cc
NATIVE_HOST_OS   := $(shell uname -s)
NATIVE_HOST_ARCH := $(shell uname -m)
NATIVE_HOST_SM   := $(NATIVE_HOST_OS) $(NATIVE_HOST_ARCH)
NATIVE_SHA256    := $(if $(shell command -v sha256sum 2>/dev/null),sha256sum,shasum -a 256)
ifeq ($(NATIVE_HOST_OS),Darwin)
NATIVE_PLATFORM_FLAGS := -D_DARWIN_C_SOURCE
else
NATIVE_PLATFORM_FLAGS := -D_GNU_SOURCE -D_FILE_OFFSET_BITS=64
endif

ifeq ($(NATIVE_HOST_SM),Darwin arm64)
NATIVE_SDK_PLATFORM    := darwin-arm64
NATIVE_SDK_IN_TREE_SUM := $(OKCORE_SDK_SUM_DARWIN_ARM64)
NATIVE_SDK_COMPAT_SUMS := $(OKCORE_SDK_COMPAT_SUMS_DARWIN_ARM64)
else ifeq ($(NATIVE_HOST_SM),Darwin x86_64)
NATIVE_SDK_PLATFORM    := darwin-x86_64
NATIVE_SDK_IN_TREE_SUM := $(OKCORE_SDK_SUM_DARWIN_X86_64)
NATIVE_SDK_COMPAT_SUMS := $(OKCORE_SDK_COMPAT_SUMS_DARWIN_X86_64)
else ifeq ($(NATIVE_HOST_SM),Linux x86_64)
NATIVE_SDK_PLATFORM    := linux-x86_64
NATIVE_SDK_IN_TREE_SUM := $(OKCORE_SDK_SUM_LINUX_X86_64)
NATIVE_SDK_COMPAT_SUMS := $(OKCORE_SDK_COMPAT_SUMS_LINUX_X86_64)
else ifeq ($(NATIVE_HOST_SM),Linux aarch64)
NATIVE_SDK_PLATFORM    := linux-aarch64
NATIVE_SDK_IN_TREE_SUM := $(OKCORE_SDK_SUM_LINUX_AARCH64)
NATIVE_SDK_COMPAT_SUMS := $(OKCORE_SDK_COMPAT_SUMS_LINUX_AARCH64)
else
NATIVE_SDK_PLATFORM    :=
NATIVE_SDK_IN_TREE_SUM :=
NATIVE_SDK_COMPAT_SUMS :=
endif

NATIVE_SDK_IN_TREE     := $(if $(NATIVE_SDK_PLATFORM),$(abspath third_party/okcore/$(NATIVE_SDK_PLATFORM)))
NATIVE_SDK_OVERRIDE    := $(strip $(if $(filter undefined,$(origin NATIVE_SDK)),,$(NATIVE_SDK)))
ifeq ($(NATIVE_SDK_OVERRIDE),)
NATIVE_SDK_OVERRIDE    := $(strip $(OKCORE_SDK))
endif
ifneq ($(NATIVE_SDK_OVERRIDE),)
NATIVE_SDK_EFFECTIVE   := $(abspath $(NATIVE_SDK_OVERRIDE))
NATIVE_SDK_IS_OVERRIDE := 1
else
NATIVE_SDK_EFFECTIVE   := $(NATIVE_SDK_IN_TREE)
NATIVE_SDK_IS_OVERRIDE := 0
endif
NATIVE_SDK             ?= $(NATIVE_SDK_EFFECTIVE)

NATIVE_SDK_SUMS_EXPLICIT := $(if $(filter undefined,$(origin NATIVE_SDK_SUMS)),0,1)
NATIVE_SDK_OVERRIDE_SUMS := $(strip $(NATIVE_SDK_IN_TREE_SUM) $(NATIVE_SDK_COMPAT_SUMS))
ifeq ($(NATIVE_SDK_IS_OVERRIDE),1)
NATIVE_SDK_SUMS          ?= $(NATIVE_SDK_OVERRIDE_SUMS)
else
NATIVE_SDK_SUMS          ?= $(NATIVE_SDK_IN_TREE_SUM)
endif
NATIVE_OUT      = $(BUILD)/native
NATIVE_BIN      = $(BUILD)/okdisk-native
NATIVE_CLI      = $(abspath $(BUILD)/okdiskctl)
# files.c and dav.c call the C core in process (okd_execute from linux/include/okdisk.h).
NATIVE_CORE_LIB = $(BUILD)/libokdisk.a
NATIVE_PORT    ?= 0
NATIVE_C       := $(sort $(wildcard native/*.c))
NATIVE_H       := $(sort $(wildcard native/*.h))
# Optional modules: main.c dispatches to a module only when its file is present.
NATIVE_DEFS    := $(if $(wildcard native/files.c),-DNATIVE_HAVE_FILES=1) \
                  $(if $(wildcard native/pool.c),-DNATIVE_HAVE_POOL=1) \
                  $(if $(wildcard native/dav.c),-DNATIVE_HAVE_DAV=1)
NATIVE_STATIC   = linux/server/static
NATIVE_WEB      = $(NATIVE_STATIC)/index.html $(NATIVE_STATIC)/app.js $(NATIVE_STATIC)/browser.js \
                  $(NATIVE_STATIC)/app.css $(NATIVE_STATIC)/jetbrains-mono.woff2
# admin.go AdminCSP as a meta tag, a second layer under the header the host sends since 0.4.1
# (html_isolation = OK_HTML_POLICY_FORM, main.c); frame-ancestors has no
# effect in a meta tag and is left out).
NATIVE_CSP      = default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; connect-src 'self'; img-src 'self'; form-action 'self'; base-uri 'none'
NATIVE_CFLAGS   = -std=c11 $(NATIVE_PLATFORM_FLAGS) -O2 -g -Wall -Wextra -Wpedantic -Wshadow -fstack-protector-strong \
                  -pthread -I$(NATIVE_SDKQ)/include -I$(NATIVE_OUT) -Inative -Ilinux/include \
                  -Ilinux/core $(NATIVE_DEFS)
NATIVE_LDLIBS  ?= -lsqlite3
NATIVE_TESTS   ?= $(filter-out native/tests/large_upload.sh,$(sort $(wildcard native/tests/*.sh)))
NATIVE_ASSETS   = /index.html=$(NATIVE_OUT)/web/index.html /static/app.js=$(NATIVE_STATIC)/app.js \
                  /static/browser.js=$(NATIVE_STATIC)/browser.js /static/app.css=$(NATIVE_STATIC)/app.css \
                  /static/jetbrains-mono.woff2=$(NATIVE_STATIC)/jetbrains-mono.woff2
native_sq       = '$(subst ','\'',$(1))'
NATIVE_SDKQ     = $(call native_sq,$(NATIVE_SDK_EFFECTIVE))

# native_write_if_changed: the recipe's stdout goes to $@.tmp.PID; $@ is replaced only when the
# content differs, so its mtime moves only on real changes (an edit that keeps an old mtime, a
# revert or a flag change still counts; an unchanged rebuild does not).
native_write_if_changed = t=$@.tmp.$$$$; { $(1); } > $$t || { rm -f $$t $@; exit 1; }; \
                          if cmp -s $$t $@; then rm -f $$t; else mv -f $$t $@; fi

.PHONY: native native-check native-check-large native-run native-force native-dist native-dist-check native-sdk-check
.PRECIOUS: $(NATIVE_OUT)/check/%.inputs

native: build-core $(NATIVE_BIN)

# Build inputs: SDK path, version and manifest, compiler and flags (module set included), and the
# checksums of every native source, header and UI file. The SDK's HOST, pinned SHA256SUMS digest,
# manifest file hashes, executable bits and bin/ok-sdk verify are checked in that order on every
# run; on failure the stamp is removed, so nothing downstream counts as current.
$(NATIVE_OUT)/build.inputs: native-force | build-core
	@if [ -z $(NATIVE_SDKQ) ]; then \
	  rm -f $@; \
	  printf 'native: unsupported host platform %s for bundled OkCore %s SDK\n' \
	    $(call native_sq,$(NATIVE_HOST_SM)) $(call native_sq,$(OKCORE_SDK_VERSION)) >&2; \
	  printf '  bundled platforms: %s\n' $(call native_sq,$(OKCORE_SDK_PLATFORMS)) >&2; \
	  echo "  pass OKCORE_SDK=/abs/path NATIVE_SDK_SUMS=<reviewed-sha256sums-digest> to use a reviewed local SDK," >&2; \
	  echo "  or build Go-only without OkCore: make build BACKEND=go (or make build-server)" >&2; \
	  exit 1; \
	fi
	@[ -f $(NATIVE_SDKQ)/include/ok/jobs.h ] || { rm -f $@; \
	  if [ "$(NATIVE_SDK_IS_OVERRIDE)" = 1 ]; then \
	    printf 'native: no OkCore %s SDK at %s\n' $(call native_sq,$(OKCORE_SDK_VERSION)) $(NATIVE_SDKQ) >&2; \
	    echo "  check OKCORE_SDK / NATIVE_SDK, or omit them to use third_party/okcore/<os>-<arch>" >&2; \
	  else \
	    printf 'native: no OkCore %s SDK at %s (bundled platform: %s)\n' \
	      $(call native_sq,$(OKCORE_SDK_VERSION)) $(NATIVE_SDKQ) $(call native_sq,$(NATIVE_SDK_PLATFORM)) >&2; \
	    echo "  see third_party/okcore/README.md, pass OKCORE_SDK=/abs/path (or NATIVE_SDK=/abs/path)," >&2; \
	    echo "  or build Go-only without OkCore: make build BACKEND=go (or make build-server)" >&2; \
	  fi; exit 1; }
	@[ -f $(NATIVE_SDKQ)/HOST ] && [ ! -L $(NATIVE_SDKQ)/HOST ] && h=$$(cat $(NATIVE_SDKQ)/HOST) && u=$$(uname -sm) && [ "$$h" = "$$u" ] || { rm -f $@; \
	  printf 'native: SDK %s is built for %s, not %s\n' $(NATIVE_SDKQ) "$${h:-unknown}" "$$(uname -sm)" >&2; exit 1; }
	@[ -f $(NATIVE_SDKQ)/SHA256SUMS ] && [ ! -L $(NATIVE_SDKQ)/SHA256SUMS ] || { rm -f $@; \
	  printf 'native: missing or non-regular %s/SHA256SUMS\n' $(NATIVE_SDKQ) >&2; exit 1; }
	@d=$$($(NATIVE_SHA256) < $(NATIVE_SDKQ)/SHA256SUMS | cut -d' ' -f1); \
	  if [ "$(NATIVE_SDK_SUMS_EXPLICIT)" = 1 ]; then \
	    [ -n $(call native_sq,$(NATIVE_SDK_SUMS)) ] && [ "$$d" = $(call native_sq,$(NATIVE_SDK_SUMS)) ] || { \
	      rm -f $@; \
	      printf 'native: %s/SHA256SUMS is %s, not the pinned OkCore SDK\n  (%s); use the pinned SDK, or set NATIVE_SDK_SUMS to a reviewed digest\n' \
	        $(NATIVE_SDKQ) "$$d" $(call native_sq,$(NATIVE_SDK_SUMS)) >&2; exit 1; }; \
	  elif [ "$(NATIVE_SDK_IS_OVERRIDE)" = 0 ]; then \
	    if [ -z $(call native_sq,$(NATIVE_SDK_IN_TREE_SUM)) ]; then \
	      rm -f $@; \
	      printf 'native: no pinned in-tree OkCore %s SDK digest for %s in third_party/okcore/sdk.mk (got %s)\n  update third_party/okcore/sdk.mk, or pass OKCORE_SDK=/abs/path NATIVE_SDK_SUMS=<reviewed-digest>\n' \
	        $(call native_sq,$(OKCORE_SDK_VERSION)) $(call native_sq,$(NATIVE_SDK_PLATFORM)) "$$d" >&2; exit 1; \
	    fi; \
	    [ "$$d" = $(call native_sq,$(NATIVE_SDK_IN_TREE_SUM)) ] || { \
	      rm -f $@; \
	      printf 'native: %s/SHA256SUMS is %s, not the pinned %s OkCore %s SDK\n  (pinned: %s in third_party/okcore/sdk.mk)\n' \
	        $(NATIVE_SDKQ) "$$d" $(call native_sq,$(NATIVE_SDK_PLATFORM)) $(call native_sq,$(OKCORE_SDK_VERSION)) $(call native_sq,$(NATIVE_SDK_IN_TREE_SUM)) >&2; exit 1; }; \
	  else \
	    allowed=$(call native_sq,$(NATIVE_SDK_OVERRIDE_SUMS)); \
	    if [ -z "$$allowed" ]; then \
	      rm -f $@; \
	      printf 'native: no pinned default OkCore %s SDK digest for %s (got %s);\n  set NATIVE_SDK_SUMS to a reviewed digest\n' \
	        $(call native_sq,$(OKCORE_SDK_VERSION)) $(call native_sq,$(NATIVE_HOST_SM)) "$$d" >&2; exit 1; \
	    fi; \
	    set -f; ok=0; \
	    for a in $$allowed; do \
	      if [ "$$d" = "$$a" ]; then ok=1; break; fi; \
	    done; \
	    [ "$$ok" = 1 ] || { \
	      rm -f $@; \
	      printf 'native: %s/SHA256SUMS is %s, not a pinned %s OkCore %s SDK\n  (allowed: %s); use a pinned SDK, or set NATIVE_SDK_SUMS to a reviewed digest\n' \
	        $(NATIVE_SDKQ) "$$d" $(call native_sq,$(NATIVE_HOST_SM)) $(call native_sq,$(OKCORE_SDK_VERSION)) "$$allowed" >&2; exit 1; }; \
	  fi
	@(cd $(NATIVE_SDKQ) && $(NATIVE_SHA256) -c SHA256SUMS > /dev/null) || { rm -f $@; exit 1; }
	@[ "$(NATIVE_SDK_IS_OVERRIDE)" = 1 ] || [ ! -e $(NATIVE_SDKQ)/build ] || { rm -f $@; \
	  printf 'native: spurious build directory inside vendored SDK %s\n' $(NATIVE_SDKQ) >&2; exit 1; }
	@[ -f $(NATIVE_SDKQ)/bin/ok-sdk ] && [ ! -L $(NATIVE_SDKQ)/bin/ok-sdk ] && [ -x $(NATIVE_SDKQ)/bin/ok-sdk ] || { rm -f $@; \
	  printf 'native: %s/bin/ok-sdk is missing, non-regular, or not executable\n' $(NATIVE_SDKQ) >&2; exit 1; }
	@[ -f $(NATIVE_SDKQ)/bin/ok-embed ] && [ ! -L $(NATIVE_SDKQ)/bin/ok-embed ] && [ -x $(NATIVE_SDKQ)/bin/ok-embed ] || { rm -f $@; \
	  printf 'native: %s/bin/ok-embed is missing, non-regular, or not executable\n' $(NATIVE_SDKQ) >&2; exit 1; }
	@sh $(NATIVE_SDKQ)/bin/ok-sdk verify $(NATIVE_SDKQ) > /dev/null || { rm -f $@; exit 1; }
	@mkdir -p $(NATIVE_OUT); $(call native_write_if_changed, \
	  printf '%s\n' $(NATIVE_SDKQ) $(call native_sq,$(CC) $(NATIVE_CFLAGS) $(CFLAGS) $(LDFLAGS) $(NATIVE_LDLIBS)) \
	    $(call native_sq,$(NATIVE_CSP)) && \
	  cat $(NATIVE_SDKQ)/VERSION $(NATIVE_SDKQ)/SHA256SUMS && cksum $(NATIVE_C) $(NATIVE_H) $(NATIVE_WEB) linux/include/okdisk.h linux/core/okd.h $(NATIVE_CORE_LIB))

# The production index.html with the CSP meta tag after <meta charset>; exactly one insertion.
$(NATIVE_OUT)/web/index.html: $(NATIVE_OUT)/build.inputs
	@mkdir -p $(@D)
	awk -v csp=$(call native_sq,$(NATIVE_CSP)) \
	  '{ print } $$0 == "  <meta charset=\"utf-8\">" { print "  <meta http-equiv=\"Content-Security-Policy\" content=\"" csp "\">"; n++ } \
	   END { exit n == 1 ? 0 : 1 }' $(NATIVE_STATIC)/index.html > $@.tmp || { rm -f $@.tmp; exit 1; }
	mv -f $@.tmp $@

$(NATIVE_OUT)/assets.h: $(NATIVE_OUT)/build.inputs $(NATIVE_OUT)/web/index.html
	$(NATIVE_SDKQ)/bin/ok-embed $(NATIVE_ASSETS) > $@.tmp || { rm -f $@.tmp; exit 1; }
	mv -f $@.tmp $@

$(NATIVE_BIN): $(NATIVE_OUT)/build.inputs $(NATIVE_OUT)/assets.h
	$(CC) $(NATIVE_CFLAGS) $(CFLAGS) $(LDFLAGS) -o $@.tmp $(NATIVE_C) $(NATIVE_CORE_LIB) $(NATIVE_SDKQ)/lib/libokcore.a \
	  $(NATIVE_LDLIBS) || { rm -f $@.tmp; exit 1; }
	@if [ "$(NATIVE_HOST_OS)" = Darwin ]; then \
	  libs=$$(otool -L "$@.tmp") || { rm -f $@.tmp; exit 1; }; \
	  printf '%s\n' "$$libs" | awk 'NR > 1 { seen++; if ($$1 !~ /^\/usr\/lib\// && $$1 !~ /^\/System\/Library\//) { print "Non-system dylib:", $$1 > "/dev/stderr"; bad = 1 } } END { if (!seen) { print "otool -L returned no dylibs" > "/dev/stderr"; bad = 1 } exit bad }' || { rm -f $@.tmp; exit 1; }; \
	fi
	mv -f $@.tmp $@

# Per-script check inputs: the binary, the CLI (path and content), the fixture maker and the
# script itself. A script whose inputs did not change is not run again.
$(NATIVE_OUT)/check/%.inputs: native/tests/%.sh native/tests/portable.inc native-force $(NATIVE_BIN) | build-core
	@[ -x $(call native_sq,$(NATIVE_CLI)) ] || { rm -f $@; echo "native-check: no CLI at $(NATIVE_CLI)" >&2; exit 1; }
	@mkdir -p $(@D); $(call native_write_if_changed, printf '%s\n' $(call native_sq,$(NATIVE_CLI)) && \
	  cksum $(NATIVE_BIN) $(call native_sq,$(NATIVE_CLI)) pilot/fixture.sh native/tests/portable.inc $<)

# Removed before the script starts and written only after it passed: a failed or interrupted run
# never leaves a success stamp behind.
$(NATIVE_OUT)/check/%.ok: $(NATIVE_OUT)/check/%.inputs
	@rm -f $@
	BIN=$(abspath $(NATIVE_BIN)) CLI=$(call native_sq,$(NATIVE_CLI)) sh native/tests/$*.sh
	@cp $< $@

native-check: native $(patsubst native/tests/%.sh,$(NATIVE_OUT)/check/%.ok,$(NATIVE_TESTS))
	@echo "native-check: passed ($(words $(NATIVE_TESTS)) script(s); unchanged ones were not re-run)"

native-check-large: native
	@[ -x $(call native_sq,$(NATIVE_CLI)) ] || { echo "native-check-large: no CLI at $(NATIVE_CLI)" >&2; exit 1; }
	BIN=$(abspath $(NATIVE_BIN)) CLI=$(call native_sq,$(NATIVE_CLI)) sh native/tests/large_upload.sh

native-run: native
	@mkdir -p $(NATIVE_OUT)/fixtures; \
	parent=$$(mktemp -d $(call native_sq,$(abspath $(NATIVE_OUT)/fixtures))/run.XXXXXX) && \
	sh pilot/fixture.sh "$$parent/root" $(call native_sq,$(NATIVE_CLI)) >&2 && \
	echo "native-run: Ctrl-C stops the server; the fixture stays in $$parent" >&2 && \
	exec $(abspath $(NATIVE_BIN)) --fixture "$$parent/root" --cli $(call native_sq,$(NATIVE_CLI)) --port $(NATIVE_PORT)

# ---- relocatable distribution (no Go, nothing outside the tarball's own directory) ----
NATIVE_DIST_NAME = okdisk-native-$(shell uname -s | tr A-Z a-z)-$(shell uname -m)
NATIVE_DIST      = $(BUILD)/$(NATIVE_DIST_NAME).tar.gz
NATIVE_DIST_DIR  = $(NATIVE_OUT)/dist

native-dist: native
	@rm -rf $(NATIVE_DIST_DIR) && mkdir -p $(NATIVE_DIST_DIR)/$(NATIVE_DIST_NAME)/bin $(NATIVE_DIST_DIR)/$(NATIVE_DIST_NAME)/libexec
	@d=$(NATIVE_DIST_DIR)/$(NATIVE_DIST_NAME); set -e; \
	cp $(NATIVE_BIN) $(call native_sq,$(NATIVE_CLI)) $$d/bin/; \
	cp pilot/fixture.sh $$d/libexec/fixture.sh; \
	cp native/dist/okdisk-native-run $$d/okdisk-native-run; \
	cp native/dist/README.txt $$d/README.txt; \
	chmod 0755 $$d/bin/okdisk-native $$d/bin/okdiskctl $$d/okdisk-native-run; \
	chmod 0644 $$d/libexec/fixture.sh $$d/README.txt; \
	{ echo "okdisk-native $$(git rev-parse --short HEAD 2>/dev/null || echo unknown) for $$(uname -sm)"; echo; \
	  echo "bin/okdisk-native is statically linked with the OkCore SDK $$(cat $(NATIVE_SDKQ)/VERSION)"; \
	  echo "(SHA256SUMS digest $$($(NATIVE_SHA256) < $(NATIVE_SDKQ)/SHA256SUMS | cut -d' ' -f1)), distributed under this licence:"; echo; \
	  cat $(NATIVE_SDKQ)/LICENSE; echo; \
	  if [ "$(NATIVE_HOST_OS)" = Darwin ]; then \
	    echo "Both binaries link the system's SQLite (/usr/lib/libsqlite3.dylib, public domain) and"; \
	    echo "libSystem dynamically; they contain no Go code."; \
	  else \
	    echo "Both binaries link the system's SQLite (libsqlite3.so.0, public domain), libc and libm"; \
	    echo "dynamically; they contain no Go code."; \
	  fi; } > $$d/NOTICE.txt; \
	chmod 0644 $$d/NOTICE.txt; \
	(cd $$d && $(NATIVE_SHA256) bin/okdisk-native bin/okdiskctl libexec/fixture.sh okdisk-native-run README.txt NOTICE.txt > SHA256SUMS); \
	chmod 0644 $$d/SHA256SUMS
ifeq ($(NATIVE_HOST_OS),Darwin)
	COPYFILE_DISABLE=1 tar -C $(NATIVE_DIST_DIR) --no-xattrs --uid 0 --gid 0 --numeric-owner \
	  -czf $(NATIVE_DIST).tmp $(NATIVE_DIST_NAME) && mv -f $(NATIVE_DIST).tmp $(NATIVE_DIST)
else
	tar -C $(NATIVE_DIST_DIR) --sort=name --owner=0 --group=0 --numeric-owner --mtime=@0 \
	  -czf $(NATIVE_DIST).tmp $(NATIVE_DIST_NAME) && mv -f $(NATIVE_DIST).tmp $(NATIVE_DIST)
endif
	@echo "native-dist: $(NATIVE_DIST)"

native-dist-check: native-dist
	sh native/dist/check.sh $(abspath $(NATIVE_DIST))

native-sdk-check:
	sh third_party/okcore/test_sdk.sh

native-force:

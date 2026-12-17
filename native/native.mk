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
# Offline: cc, make, sh, cksum, sha256sum (or shasum -a 256), tar, sqlite3 (already needed by the
# core), curl for the tests, and the OkCore 0.4.2 SDK copy in NATIVE_SDK (default: $OKCORE_SDK when
# set, else build/okcore-0.4.2 if present, else ../okcore/build/sdk if present; fetch with
# make -C ../okcore/build/sdk fetch DEST=/abs/path ). Every build checks HOST, verifies the
# SHA256SUMS digest against the strict platform allowlist (Linux: optimized 0.4.2 with ok_res_stream
# from OkCore main 8775a77a, or original 0.4.2 with staged fallback; Darwin arm64: pinned 0.4.2 SDK
# cac1b725…8160) or an explicit quoted NATIVE_SDK_SUMS=<digest> pin, and checks manifest hashes
# before invoking bin/ok-sdk verify. No local build is accepted implicitly without matching a pinned
# digest.

BUILD          ?= build
CC             ?= cc
NATIVE_SDK_SRC ?= ../okcore/build/sdk
NATIVE_HOST_OS := $(shell uname -s)
NATIVE_HOST_SM := $(shell uname -sm)
NATIVE_SHA256  := $(if $(shell command -v sha256sum 2>/dev/null),sha256sum,shasum -a 256)
ifeq ($(NATIVE_HOST_OS),Darwin)
NATIVE_PLATFORM_FLAGS := -D_DARWIN_C_SOURCE
else
NATIVE_PLATFORM_FLAGS := -D_GNU_SOURCE -D_FILE_OFFSET_BITS=64
endif
NATIVE_SDK_DEFAULT := $(if $(wildcard $(BUILD)/okcore-0.4.2/include/ok/jobs.h),$(abspath $(BUILD)/okcore-0.4.2),$(if $(wildcard $(NATIVE_SDK_SRC)/include/ok/jobs.h),$(abspath $(NATIVE_SDK_SRC)),$(abspath $(BUILD)/okcore-0.4.2)))
NATIVE_SDK     ?= $(if $(OKCORE_SDK),$(abspath $(OKCORE_SDK)),$(NATIVE_SDK_DEFAULT))
NATIVE_SDK_SUM_STREAM       := a1dc63972543f555c991ff6e857fae7dcb1c51b4324a71aa9cc9157318bce960
NATIVE_SDK_SUM_BASE         := ddcb39342d7d8e947879f0b17f2596a7bf54cd25e41f10518e7ae83718dc7eb9
NATIVE_SDK_SUM_DARWIN_ARM64 := cac1b725e3429540329bbb34a8c0b24b349d2217882e51c2c1ee3e63c21c8160
ifeq ($(NATIVE_HOST_SM),Darwin arm64)
NATIVE_SDK_SUMS             ?= $(NATIVE_SDK_SUM_DARWIN_ARM64)
else
NATIVE_SDK_SUMS             ?= $(NATIVE_SDK_SUM_STREAM) $(NATIVE_SDK_SUM_BASE)
endif
NATIVE_SDK_SUMS_EXPLICIT    := $(if $(filter file,$(origin NATIVE_SDK_SUMS)),0,1)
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
                  -pthread -I$(NATIVE_SDK)/include -I$(NATIVE_OUT) -Inative -Ilinux/include \
                  -Ilinux/core $(NATIVE_DEFS)
NATIVE_LDLIBS  ?= -lsqlite3
NATIVE_TESTS   ?= $(filter-out native/tests/large_upload.sh,$(sort $(wildcard native/tests/*.sh)))
NATIVE_ASSETS   = /index.html=$(NATIVE_OUT)/web/index.html /static/app.js=$(NATIVE_STATIC)/app.js \
                  /static/browser.js=$(NATIVE_STATIC)/browser.js /static/app.css=$(NATIVE_STATIC)/app.css \
                  /static/jetbrains-mono.woff2=$(NATIVE_STATIC)/jetbrains-mono.woff2
native_sq       = '$(subst ','\'',$(1))'
NATIVE_SDKQ     = $(call native_sq,$(NATIVE_SDK))

# native_write_if_changed: the recipe's stdout goes to $@.tmp.PID; $@ is replaced only when the
# content differs, so its mtime moves only on real changes (an edit that keeps an old mtime, a
# revert or a flag change still counts; an unchanged rebuild does not).
native_write_if_changed = t=$@.tmp.$$$$; { $(1); } > $$t || { rm -f $$t $@; exit 1; }; \
                          if cmp -s $$t $@; then rm -f $$t; else mv -f $$t $@; fi

.PHONY: native native-check native-check-large native-run native-force native-dist native-dist-check
.PRECIOUS: $(NATIVE_OUT)/check/%.inputs

native: build-core $(NATIVE_BIN)

# Build inputs: SDK path, version and manifest, compiler and flags (module set included), and the
# checksums of every native source, header and UI file. The SDK's HOST and SHA256SUMS are checked
# on every run; on failure the stamp is removed, so nothing downstream counts as current.
$(NATIVE_OUT)/build.inputs: native-force | build-core
	@[ -f $(NATIVE_SDKQ)/include/ok/jobs.h ] || { rm -f $@; \
	  echo "native: no OkCore 0.4.2 SDK at $(NATIVE_SDK)" >&2; \
	  echo "  fetch it offline from the sibling checkout, for example:" >&2; \
	  echo "  make -C $(NATIVE_SDK_SRC) fetch DEST=$(NATIVE_SDK)" >&2; \
	  echo "  (or point NATIVE_SDK=/abs/path at an existing 0.4.1+ SDK copy)" >&2; exit 1; }
	@[ -f $(NATIVE_SDKQ)/HOST ] && h=$$(cat $(NATIVE_SDKQ)/HOST) && u=$$(uname -sm) && [ "$$h" = "$$u" ] || { rm -f $@; \
	  printf 'native: SDK %s is built for %s, not %s\n' $(NATIVE_SDKQ) "$${h:-unknown}" "$$(uname -sm)" >&2; exit 1; }
	@[ -f $(NATIVE_SDKQ)/SHA256SUMS ] || { rm -f $@; \
	  printf 'native: missing %s/SHA256SUMS\n' $(NATIVE_SDKQ) >&2; exit 1; }
	@d=$$($(NATIVE_SHA256) < $(NATIVE_SDKQ)/SHA256SUMS | cut -d' ' -f1); \
	  if [ "$(NATIVE_SDK_SUMS_EXPLICIT)" = 1 ]; then \
	    [ "$$d" = $(call native_sq,$(NATIVE_SDK_SUMS)) ] || { \
	      rm -f $@; \
	      printf 'native: %s/SHA256SUMS is %s, not the pinned OkCore SDK\n  (%s); fetch the pinned SDK, or set NATIVE_SDK_SUMS to a reviewed digest\n' \
	        $(NATIVE_SDKQ) "$$d" $(call native_sq,$(NATIVE_SDK_SUMS)) >&2; exit 1; }; \
	  elif [ "$(NATIVE_HOST_SM)" = "Darwin arm64" ]; then \
	    [ "$$d" = $(call native_sq,$(NATIVE_SDK_SUM_DARWIN_ARM64)) ] || { \
	      rm -f $@; \
	      printf 'native: %s/SHA256SUMS is %s, not the pinned Darwin arm64 OkCore 0.4.2 SDK\n  (allowed: %s); fetch the pinned SDK, or set NATIVE_SDK_SUMS to a reviewed digest\n' \
	        $(NATIVE_SDKQ) "$$d" $(call native_sq,$(NATIVE_SDK_SUM_DARWIN_ARM64)) >&2; exit 1; }; \
	  elif [ "$(NATIVE_HOST_OS)" = Linux ]; then \
	    [ "$$d" = $(call native_sq,$(NATIVE_SDK_SUM_STREAM)) ] || \
	    [ "$$d" = $(call native_sq,$(NATIVE_SDK_SUM_BASE)) ] || { \
	      rm -f $@; \
	      printf 'native: %s/SHA256SUMS is %s, not a pinned OkCore 0.4.2 SDK\n  (allowed: %s or %s); fetch a pinned SDK, or set NATIVE_SDK_SUMS to a reviewed digest\n' \
	        $(NATIVE_SDKQ) "$$d" $(call native_sq,$(NATIVE_SDK_SUM_STREAM)) $(call native_sq,$(NATIVE_SDK_SUM_BASE)) >&2; exit 1; }; \
	  else \
	    rm -f $@; \
	    printf 'native: no pinned default OkCore 0.4.2 SDK digest for %s (got %s);\n  set NATIVE_SDK_SUMS to a reviewed digest\n' \
	      "$(NATIVE_HOST_SM)" "$$d" >&2; exit 1; \
	  fi
	@(cd $(NATIVE_SDKQ) && $(NATIVE_SHA256) -c SHA256SUMS > /dev/null) || { rm -f $@; exit 1; }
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
	$(NATIVE_SDK)/bin/ok-embed $(NATIVE_ASSETS) > $@.tmp || { rm -f $@.tmp; exit 1; }
	mv -f $@.tmp $@

$(NATIVE_BIN): $(NATIVE_OUT)/build.inputs $(NATIVE_OUT)/assets.h
	$(CC) $(NATIVE_CFLAGS) $(CFLAGS) $(LDFLAGS) -o $@.tmp $(NATIVE_C) $(NATIVE_CORE_LIB) $(NATIVE_SDK)/lib/libokcore.a \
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

native-force:

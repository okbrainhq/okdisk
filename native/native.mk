# native/native.mk - opt-in native OKDisk daemon (native/README.md). Included by the root Makefile;
# nothing else depends on these targets and none of them needs Go.
#   make native         build/okdisk-native and the real build/okdiskctl
#   make native-check   every native/tests/*.sh (BIN=, CLI= in the environment, run from the
#                       repository root); a script re-runs only when its own inputs changed
#   make native-run     make a fresh pilot fixture under build/native/fixtures and serve it
# Offline: cc, make, sh, cksum, sqlite3 (already needed by the core), curl for the tests, and an
# OkCore 0.3 SDK copy in NATIVE_SDK (default build/okcore-0.3.0; fetch with
#   make -C ../okcore/build/sdk fetch DEST=$(abspath build/okcore-0.3.0) ).

BUILD          ?= build
CC             ?= cc
NATIVE_SDK     ?= $(abspath $(BUILD)/okcore-0.3.0)
NATIVE_SDK_SRC ?= ../okcore/build/sdk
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
# admin.go AdminCSP as a meta tag (OkCore sends only X- response headers; frame-ancestors has no
# effect in a meta tag and is left out).
NATIVE_CSP      = default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; connect-src 'self'; img-src 'self'; form-action 'self'; base-uri 'none'
NATIVE_CFLAGS   = -std=c11 -D_GNU_SOURCE -O2 -g -Wall -Wextra -Wpedantic -Wshadow -fstack-protector-strong \
                  -D_FILE_OFFSET_BITS=64 -pthread -I$(NATIVE_SDK)/include -I$(NATIVE_OUT) -Inative -Ilinux/include \
                  $(NATIVE_DEFS)
NATIVE_LDLIBS  ?= -lsqlite3
NATIVE_TESTS   ?= $(sort $(wildcard native/tests/*.sh))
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

.PHONY: native native-check native-run native-force
.PRECIOUS: $(NATIVE_OUT)/check/%.inputs

native: build-core $(NATIVE_BIN)

# Build inputs: SDK path, version and manifest, compiler and flags (module set included), and the
# checksums of every native source, header and UI file. The SDK's HOST and SHA256SUMS are checked
# on every run; on failure the stamp is removed, so nothing downstream counts as current.
$(NATIVE_OUT)/build.inputs: native-force | build-core
	@[ -f $(NATIVE_SDKQ)/include/ok/jobs.h ] || { rm -f $@; \
	  echo "native: no OkCore 0.3 SDK at $(NATIVE_SDK)" >&2; \
	  echo "  fetch it offline from the sibling checkout, for example:" >&2; \
	  echo "  make -C $(NATIVE_SDK_SRC) fetch DEST=$(NATIVE_SDK)" >&2; \
	  echo "  (or point NATIVE_SDK=/abs/path at an existing 0.3 SDK copy)" >&2; exit 1; }
	@h=$$(cat $(NATIVE_SDKQ)/HOST) u=$$(uname -sm); [ "$$h" = "$$u" ] || { rm -f $@; \
	  echo "native: SDK $(NATIVE_SDK) is built for $$h, not $$u" >&2; exit 1; }
	@sh $(NATIVE_SDKQ)/bin/ok-sdk verify $(NATIVE_SDKQ) > /dev/null || { rm -f $@; exit 1; }
	@mkdir -p $(NATIVE_OUT); $(call native_write_if_changed, \
	  printf '%s\n' $(NATIVE_SDKQ) $(call native_sq,$(CC) $(NATIVE_CFLAGS) $(CFLAGS) $(LDFLAGS) $(NATIVE_LDLIBS)) \
	    $(call native_sq,$(NATIVE_CSP)) && \
	  cat $(NATIVE_SDKQ)/VERSION $(NATIVE_SDKQ)/SHA256SUMS && cksum $(NATIVE_C) $(NATIVE_H) $(NATIVE_WEB) linux/include/okdisk.h $(NATIVE_CORE_LIB))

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
	mv -f $@.tmp $@

# Per-script check inputs: the binary, the CLI (path and content), the fixture maker and the
# script itself. A script whose inputs did not change is not run again.
$(NATIVE_OUT)/check/%.inputs: native/tests/%.sh native-force $(NATIVE_BIN) | build-core
	@[ -x $(call native_sq,$(NATIVE_CLI)) ] || { rm -f $@; echo "native-check: no CLI at $(NATIVE_CLI)" >&2; exit 1; }
	@mkdir -p $(@D); $(call native_write_if_changed, printf '%s\n' $(call native_sq,$(NATIVE_CLI)) && \
	  cksum $(NATIVE_BIN) $(call native_sq,$(NATIVE_CLI)) pilot/fixture.sh $<)

# Removed before the script starts and written only after it passed: a failed or interrupted run
# never leaves a success stamp behind.
$(NATIVE_OUT)/check/%.ok: $(NATIVE_OUT)/check/%.inputs
	@rm -f $@
	BIN=$(abspath $(NATIVE_BIN)) CLI=$(call native_sq,$(NATIVE_CLI)) sh native/tests/$*.sh
	@cp $< $@

native-check: native $(patsubst native/tests/%.sh,$(NATIVE_OUT)/check/%.ok,$(NATIVE_TESTS))
	@echo "native-check: passed ($(words $(NATIVE_TESTS)) script(s); unchanged ones were not re-run)"

native-run: native
	@mkdir -p $(NATIVE_OUT)/fixtures; \
	parent=$$(mktemp -d $(call native_sq,$(abspath $(NATIVE_OUT)/fixtures))/run.XXXXXX) && \
	sh pilot/fixture.sh "$$parent/root" $(call native_sq,$(NATIVE_CLI)) >&2 && \
	echo "native-run: Ctrl-C stops the server; the fixture stays in $$parent" >&2 && \
	exec $(abspath $(NATIVE_BIN)) --fixture "$$parent/root" --cli $(call native_sq,$(NATIVE_CLI)) --port $(NATIVE_PORT)

native-force:

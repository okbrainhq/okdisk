# pilot/pilot.mk - opt-in OkCore Insights pilot (see pilot/README.md). Invoked from the root Makefile:
#   make okcore-pilot   build build/okdisk-insights (and build/okdiskctl)
#   make okcore-check   pilot tests against a fresh scratch fixture; a no-op when nothing changed
#   make okcore-run     make a fresh fixture under build/ and serve it
# Offline: needs only cc, sh, cksum, sha256sum (or shasum -a 256), curl (tests) and the
# vendored OkCore 0.6.0 SDK in third_party/okcore/<os>-<arch> (or explicit OKCORE_SDK=/NATIVE_SDK=
# + NATIVE_SDK_SUMS=, verified via third_party/okcore/sdk.mk before any SDK code runs).

include third_party/okcore/sdk.mk

BUILD      ?= build
CC         ?= cc
OKCORE_SDK ?= $(OKCORE_SDK_EFFECTIVE)
CLI_ABS     = $(abspath $(BUILD)/okdiskctl)
PILOT_OUT   = $(BUILD)/pilot
PILOT_BIN   = $(BUILD)/okdisk-insights
PILOT_C     = pilot/insights/main.c pilot/insights/runcli.c pilot/insights/jsonv.c
PILOT_H     = pilot/insights/runcli.h pilot/insights/jsonv.h
PILOT_WEB   = pilot/insights/web/index.html pilot/insights/web/app.js pilot/insights/web/app.css
JSONV_TEST  = pilot/test/jsonv_test.c
CHECK_SH    = pilot/fixture.sh pilot/test/check.sh
ifeq ($(OKCORE_HOST_OS),Darwin)
PILOT_PLATFORM_FLAGS := -D_DARWIN_C_SOURCE
else
PILOT_PLATFORM_FLAGS := -D_POSIX_C_SOURCE=200809L
endif
sq          = $(call okcore_sq,$(1))
SDK         = $(OKCORE_SDKQ)
PILOT_CFLAGS = -std=c11 $(PILOT_PLATFORM_FLAGS) -O2 -g -Wall -Wextra -Wpedantic -Wshadow \
               -fstack-protector-strong -pthread -I$(SDK)/include -I$(PILOT_OUT)
JSONV_CFLAGS = -std=c11 -D_POSIX_C_SOURCE=200809L -O2 -Wall -Wextra -Wpedantic -Ipilot/insights
ASSETS      = /index.html=pilot/insights/web/index.html /app.js=pilot/insights/web/app.js \
              /app.css=pilot/insights/web/app.css \
              $(call okcore_sq,/ok/ok.css=$(OKCORE_SDK_EFFECTIVE)/web/ok.css) \
              $(call okcore_sq,/ok/ok.js=$(OKCORE_SDK_EFFECTIVE)/web/ok.js)

# write_if_changed: the recipe's stdout goes to $@.tmp.PID; $@ is replaced only when the content
# differs, so its mtime moves only on real changes (edits that keep an old mtime still count).
write_if_changed = t=$@.tmp.$$$$; { $(1); } > $$t || { rm -f $$t $@; exit 1; }; \
                   if cmp -s $$t $@; then rm -f $$t; else mv -f $$t $@; fi

.PHONY: okcore-pilot okcore-check okcore-run FORCE
.DELETE_ON_ERROR:

okcore-pilot: $(PILOT_BIN)

# Build inputs: SDK path, version and manifest, compiler and flags, and the checksums of every pilot
# source, asset and C test. The SDK's HOST, pinned SHA256SUMS digest, manifest file hashes,
# executable bits and bin/ok-sdk verify are checked in that order via third_party/okcore/sdk.mk on
# every run; on failure this stamp is removed, so nothing downstream counts as current.
$(PILOT_OUT)/build.inputs: FORCE
	$(call okcore_sdk_verify,okcore-pilot,include/ok/ok.h,$@)
	@mkdir -p $(PILOT_OUT); $(call write_if_changed, \
	  printf '%s\n' $(SDK) $(call sq,$(CC) $(PILOT_CFLAGS) $(CFLAGS) $(LDFLAGS)) \
	    $(call sq,$(CC) $(JSONV_CFLAGS)) && \
	  cat $(SDK)/VERSION $(SDK)/SHA256SUMS && cksum $(PILOT_C) $(PILOT_H) $(PILOT_WEB) $(JSONV_TEST))

$(PILOT_OUT)/assets.h: $(PILOT_OUT)/build.inputs
	$(SDK)/bin/ok-embed $(ASSETS) > $@.tmp || { rm -f $@.tmp; exit 1; }
	mv -f $@.tmp $@

$(PILOT_BIN): $(PILOT_OUT)/build.inputs $(PILOT_OUT)/assets.h
	$(CC) $(PILOT_CFLAGS) $(CFLAGS) $(LDFLAGS) -o $@.tmp $(PILOT_C) $(SDK)/lib/libokcore.a \
	  || { rm -f $@.tmp; exit 1; }
	mv -f $@.tmp $@

$(PILOT_OUT)/jsonv_test: $(PILOT_OUT)/build.inputs
	$(CC) $(JSONV_CFLAGS) -o $@.tmp $(JSONV_TEST) pilot/insights/jsonv.c || { rm -f $@.tmp; exit 1; }
	mv -f $@.tmp $@

# Check inputs: what the tests run (both binaries, the CLI) and the test scripts, by content, plus
# the CLI path. build/okdiskctl is only rebuilt incrementally by the caller (build-core); the core
# test suites never run here.
$(PILOT_OUT)/check.inputs: FORCE $(PILOT_BIN) $(PILOT_OUT)/jsonv_test
	@[ -x $(call sq,$(CLI_ABS)) ] || { rm -f $@; echo "okcore-check: no CLI at $(CLI_ABS)" >&2; exit 1; }
	@$(call write_if_changed, printf '%s\n' $(call sq,$(CLI_ABS)) && \
	  cksum $(PILOT_BIN) $(PILOT_OUT)/jsonv_test $(call sq,$(CLI_ABS)) $(CHECK_SH))

# Removed before the tests start and written only after a full pass: a failed or interrupted run
# never leaves a success stamp behind, and unchanged inputs make okcore-check a no-op.
$(PILOT_OUT)/check.ok: $(PILOT_OUT)/check.inputs
	@rm -f $@
	$(PILOT_OUT)/jsonv_test
	sh pilot/test/check.sh $(abspath $(PILOT_BIN)) $(call sq,$(CLI_ABS)) $(abspath $(PILOT_OUT))
	@cp $< $@

okcore-check: $(PILOT_OUT)/check.ok
	@echo "okcore-check: passed (inputs unchanged since $(PILOT_OUT)/check.ok)"

okcore-run: $(PILOT_BIN)
	@mkdir -p $(PILOT_OUT)/fixtures; \
	parent=$$(mktemp -d $(call sq,$(abspath $(PILOT_OUT)/fixtures))/run.XXXXXX) && \
	sh pilot/fixture.sh "$$parent/root" $(call sq,$(CLI_ABS)) >&2 && \
	echo "okcore-run: Ctrl-C stops the server; the fixture stays in $$parent" >&2 && \
	exec $(abspath $(PILOT_BIN)) --fixture "$$parent/root" --cli $(call sq,$(CLI_ABS))

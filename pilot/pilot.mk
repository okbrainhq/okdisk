# pilot/pilot.mk - opt-in OkCore Insights pilot (see pilot/README.md). Invoked from the root Makefile:
#   make okcore-pilot   build build/okdisk-insights (and build/okdiskctl)
#   make okcore-check   pilot tests against a fresh scratch fixture; a no-op when nothing changed
#   make okcore-run     make a fresh fixture under build/ and serve it
# Offline: needs only cc, sh, cksum, curl (tests) and an OkCore 0.2 SDK copy in OKCORE_SDK.

BUILD      ?= build
CC         ?= cc
OKCORE_SDK ?= $(abspath $(BUILD)/okcore-0.2.0)
OKCORE_SRC ?= ../okcore/build/sdk
CLI_ABS     = $(abspath $(BUILD)/okdiskctl)
PILOT_OUT   = $(BUILD)/pilot
PILOT_BIN   = $(BUILD)/okdisk-insights
PILOT_C     = pilot/insights/main.c pilot/insights/runcli.c pilot/insights/jsonv.c
PILOT_H     = pilot/insights/runcli.h pilot/insights/jsonv.h
PILOT_WEB   = pilot/insights/web/index.html pilot/insights/web/app.js pilot/insights/web/app.css
JSONV_TEST  = pilot/test/jsonv_test.c
CHECK_SH    = pilot/fixture.sh pilot/test/check.sh
PILOT_CFLAGS = -std=c11 -D_POSIX_C_SOURCE=200809L -O2 -g -Wall -Wextra -Wpedantic -Wshadow \
               -fstack-protector-strong -pthread -I$(OKCORE_SDK)/include -I$(PILOT_OUT)
JSONV_CFLAGS = -std=c11 -D_POSIX_C_SOURCE=200809L -O2 -Wall -Wextra -Wpedantic -Ipilot/insights
ASSETS      = /index.html=pilot/insights/web/index.html /app.js=pilot/insights/web/app.js \
              /app.css=pilot/insights/web/app.css \
              /ok/ok.css=$(OKCORE_SDK)/web/ok.css /ok/ok.js=$(OKCORE_SDK)/web/ok.js
sq          = '$(subst ','\'',$(1))'
SDK         = $(call sq,$(OKCORE_SDK))

# write_if_changed: the recipe's stdout goes to $@.tmp.PID; $@ is replaced only when the content
# differs, so its mtime moves only on real changes (edits that keep an old mtime still count).
write_if_changed = t=$@.tmp.$$$$; { $(1); } > $$t || { rm -f $$t $@; exit 1; }; \
                   if cmp -s $$t $@; then rm -f $$t; else mv -f $$t $@; fi

.PHONY: okcore-pilot okcore-check okcore-run FORCE
.DELETE_ON_ERROR:

okcore-pilot: $(PILOT_BIN)

# Build inputs: SDK path, version and manifest, compiler and flags, and the checksums of every pilot
# source, asset and C test. The SDK is verified against its SHA256SUMS (and HOST) on every run; on
# failure this stamp is removed, so nothing downstream counts as current.
$(PILOT_OUT)/build.inputs: FORCE
	@[ -f $(SDK)/include/ok/ok.h ] || { rm -f $@; \
	  echo "okcore-pilot: no OkCore SDK at $(OKCORE_SDK)" >&2; \
	  echo "  fetch it offline from the sibling checkout, for example:" >&2; \
	  echo "  make -C $(OKCORE_SRC) fetch DEST=$(OKCORE_SDK)" >&2; \
	  echo "  (or point OKCORE_SDK=/abs/path at an existing SDK copy)" >&2; exit 1; }
	@h=$$(cat $(SDK)/HOST) u=$$(uname -sm); [ "$$h" = "$$u" ] || { rm -f $@; \
	  echo "okcore-pilot: SDK $(OKCORE_SDK) is built for $$h, not $$u" >&2; exit 1; }
	@sh $(SDK)/bin/ok-sdk verify $(SDK) > /dev/null || { rm -f $@; exit 1; }
	@mkdir -p $(PILOT_OUT); $(call write_if_changed, \
	  printf '%s\n' $(SDK) $(call sq,$(CC) $(PILOT_CFLAGS) $(CFLAGS) $(LDFLAGS)) \
	    $(call sq,$(CC) $(JSONV_CFLAGS)) && \
	  cat $(SDK)/VERSION $(SDK)/SHA256SUMS && cksum $(PILOT_C) $(PILOT_H) $(PILOT_WEB) $(JSONV_TEST))

$(PILOT_OUT)/assets.h: $(PILOT_OUT)/build.inputs
	$(OKCORE_SDK)/bin/ok-embed $(ASSETS) > $@.tmp || { rm -f $@.tmp; exit 1; }
	mv -f $@.tmp $@

$(PILOT_BIN): $(PILOT_OUT)/build.inputs $(PILOT_OUT)/assets.h
	$(CC) $(PILOT_CFLAGS) $(CFLAGS) $(LDFLAGS) -o $@.tmp $(PILOT_C) $(OKCORE_SDK)/lib/libokcore.a \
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

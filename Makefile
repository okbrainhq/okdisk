# OKDisk v2: root build/test/run entry points.
#   make build             Darwin: dual-backend OKDisk Server.app bundle (Go okdiskd + C okdisk-native + okdiskctl);
#                          Linux: server helpers (BACKEND=go default)
#   make build BACKEND=both|go|c  Darwin app: both (default) bundles Go okdiskd and C okdisk-native;
#                          go = Go-only app (no OkCore SDK); c = C-only app (no Go; uses vendored
#                          third_party/okcore/<os>-<arch>, or explicit OKCORE_SDK=/NATIVE_SDK=).
#                          Linux: go (default) = Go daemon (okdiskd); c = opt-in native daemon
#                          (okdisk-native, no Go; uses vendored third_party/okcore/<os>-<arch>, or
#                          explicit OKCORE_SDK=/NATIVE_SDK=); points build/selected/ at that daemon.
#   make run BACKEND=go|c  Linux: make build, then start build/selected/okdiskd with the same flags,
#                          state and service directory for either backend (default go).
#                          Darwin: default go runs build/okdiskd; opt-in BACKEND=c runs build/okdisk-native.
#   make test-backend      opt-in go -> c -> go switch test, plus both daemons on one scratch state
#                          (alias: test-backend-switch)
#   make native-dav        build native WebDAV and the real core CLI
#   make build-server      build server helpers (also used by make run on either OS)
#   make build-core        build the C core CLI (build/okdiskctl) on either supported OS
#   make build-macos-server  build the macOS Server menu bar app
#   make test-macos        icon/accessibility and scratch lifecycle checks with real bundled services
#   make test-macos-menu   focused AppKit status button check; no app launch
#   make test-macos-launcher  same launcher checks with temporary stand-ins (no other v2 builds)
#
#   make test              QUICK BASELINE: core tests + Go server & WebDAV integration tests.
#                          Passing it does NOT mean v2 is durable: it does not run the gates below.
#
# Strict durability gates (each exits nonzero on any failure; scratch mkdtemp dirs only):
#   make durability-fault  fault-injection gate against a fresh build in build/fault. Runs ALL of:
#                            fault-matrix   linux/tests/faultmatrix   (FAULTS.md, F1-F7)
#                            media-fault    linux/tests/mediafault    (MEDIA-FIX.md, F2/F3/F6)
#                            catalog-proof  linux/tests/catalogproof  (CATALOG-FIX.md, F1/F4/F5/F7)
#                            interaction    linux/tests/interaction   (proof x EIO x hot journal)
#                            maint-db-fault linux/tests/maintdbfault  (STATE DB EIO/ENOSPC sweeps of
#                                           mkdir, repair, rebalance, cleanup, rebuild, promote,
#                                           dir-forget)
#                          Every suite runs even if an earlier one fails; nonzero if any failed.
#                          Each suite also has its own target (names above).
#   make journal-recovery  hot-journal recovery after real SIGKILLs (JOURNAL-FIX.md section 1)
#   make daemon-lifetime   daemon signal / drain / shutdown races (JOURNAL-FIX.md section 2)
#   make crash-matrix      the FULL exhaustive crash matrix (CRASH.md), CRASH_REPS times (default 2)
#   make durability-gate   `make test` + every gate above, GATE_REPS times (default 1): the
#                          composite gate for a candidate build. Passing it is evidence from
#                          injected faults on one host, NOT hardware validation (linux/FORMAT.md §9).
#   make durability-fault-report  fault matrix only, report-only (DFAULT_STRICT=0): known blockers
#                          show as skips and the exit is 0. For reading evidence only, never a pass.
#
#   make test-service      Go server and WebDAV unit/integration tests
#   make run               build, then start the daemon (admin site on 127.0.0.1:$(ADMIN_PORT));
#                          Linux: the BACKEND selected by make build (see above)
#
#   make okcore-pilot      opt-in OkCore Insights pilot: build build/okdisk-insights (pilot/README.md)
#   make okcore-check      pilot tests on a fresh scratch fixture (no-op when nothing changed)
#   make okcore-run        serve a fresh scratch fixture with the pilot
#
#   make native            opt-in native daemon on OkCore 0.4.2: build/okdisk-native (native/README.md)
#   make native-check      fast native/tests/*.sh on fresh pilot fixtures (unchanged scripts are not re-run)
#   make native-check-large opt-in >1 GiB HTTP upload test (needs OkCore 0.4.2 64-bit)
#   make native-run        serve a fresh pilot fixture with build/okdisk-native
#   make native-dist       relocatable Go-free tarball of the native daemon (native/README.md)
#   make native-dist-check test that tarball from a clean scratch directory
#   make native-sdk-check  isolated temp-clone + negative tamper tests for vendored OkCore SDKs

GO           ?= $(shell command -v go 2>/dev/null || \
        for p in /opt/homebrew/bin/go /usr/local/go/bin/go /usr/local/bin/go \
          "$$HOME/.local/go/bin/go" "$$HOME/.local/bin/go"; do \
          if [ -x "$$p" ]; then printf '%s\n' "$$p"; break; fi; \
        done)
BUILD        ?= build
CLI          ?= $(BUILD)/okdiskctl
STATE        ?= var/state
SERVICE_DIR  ?= var/state.service
ADMIN_PORT   ?= 8770
FAULT_BUILD  ?= build/fault
CRASH_REPS   ?= 2
GATE_REPS    ?= 1
DLIFE_ROUNDS ?= 12
FAULT_CLI     = $(abspath $(FAULT_BUILD)/okdiskctl)
FAULT_SUITES := faultmatrix mediafault catalogproof interaction maintdbfault

.PHONY: all build build-core build-server test test-core test-service test-integration \
        durability-fault durability-fault-report fault-matrix media-fault catalog-proof interaction maint-db-fault \
        journal-recovery daemon-lifetime crash-matrix durability-gate run clean

all: build

HOST_OS := $(shell uname -s)
# `make build` / `make run` backend.
# Linux (`make build`, `make run`) and Darwin `make run`: only exact values go (default) and c.
# Darwin `make build` / `make build-macos-server`: both (default) bundles Go okdiskd and C okdisk-native;
# explicit BACKEND=go or BACKEND=c builds a single-backend app bundle.
BACKEND_EXPLICIT := $(if $(filter undefined,$(origin BACKEND)),0,1)
BACKEND ?= go
backend_sq = '$(subst ','\'',$(1))'
ifeq ($(BACKEND),go)
BACKEND_TARGET := build-server
BACKEND_DAEMON := okdiskd
else ifeq ($(BACKEND),c)
BACKEND_TARGET := native
BACKEND_DAEMON := okdisk-native
else
BACKEND_TARGET :=
endif
ifeq ($(BACKEND_EXPLICIT),0)
MACOS_BACKEND := both
else
MACOS_BACKEND := $(BACKEND)
endif
ifeq ($(HOST_OS),Darwin)
build: build-macos
else ifeq ($(HOST_OS),Linux)
# BACKEND=go (default) builds the Go helpers (build-server); BACKEND=c builds the native target
# (build/okdisk-native, no Go). Both keep their usual outputs. Only after that prerequisite succeeded
# is the additional stable path $(BUILD)/selected -> selected.d/<backend>/ (okdiskd, okdiskctl,
# BACKEND) switched with one rename, so a failed build keeps the previous selection. Real files,
# foreign links and symlinked selected.d directories are never replaced or written through.
ifeq ($(BACKEND_TARGET),)
build:
	@printf "make build: BACKEND must be 'go' (default) or 'c', not '%s' (from %s)\n" $(call backend_sq,$(BACKEND)) '$(origin BACKEND)' >&2; exit 2
else
build: $(BACKEND_TARGET)
	@b=$(call backend_sq,$(BUILD)); be=$(BACKEND); p="$$b/selected.d"; d="$$p/$$be"; s="$$b/selected"; tmp=; \
	die() { echo "make build: $$*; selection not changed" >&2; exit 1; }; \
	trap '[ -z "$$tmp" ] || rm -f "$$tmp"' EXIT; \
	[ -f "$$b/$(BACKEND_DAEMON)" ] && [ -x "$$b/$(BACKEND_DAEMON)" ] && [ -x "$$b/okdiskctl" ] || \
	  die "$$b/$(BACKEND_DAEMON) or $$b/okdiskctl is missing after the build"; \
	if [ -L "$$s" ]; then case "$$(readlink "$$s")" in selected.d/go|selected.d/c) ;; \
	  *) die "$$s is a foreign symlink; not replacing it";; esac; \
	elif [ -e "$$s" ]; then die "$$s exists and is not a symlink; not replacing it"; fi; \
	for x in "$$p" "$$d"; do [ ! -L "$$x" ] || die "$$x is a symlink; not writing through it"; \
	  [ -d "$$x" ] || { [ ! -e "$$x" ] && mkdir "$$x"; } || die "cannot create directory $$x"; done; \
	for x in okdiskd okdiskctl; do [ -L "$$d/$$x" ] || [ ! -e "$$d/$$x" ] || die "$$d/$$x is not a symlink; not replacing it"; done; \
	[ -L "$$d/BACKEND" ] || [ ! -e "$$d/BACKEND" ] || [ -f "$$d/BACKEND" ] || die "$$d/BACKEND is not a regular file"; \
	put() { tmp="$$2.tmp.$$$$"; { rm -f "$$tmp" && ln -s "$$1" "$$tmp" && mv -Tf "$$tmp" "$$2"; } || die "cannot update $$2"; tmp=; }; \
	put ../../$(BACKEND_DAEMON) "$$d/okdiskd"; put ../../okdiskctl "$$d/okdiskctl"; \
	tmp="$$d/BACKEND.tmp.$$$$"; { rm -f "$$tmp" && echo "$$be" > "$$tmp" && mv -Tf "$$tmp" "$$d/BACKEND"; } || \
	  die "cannot write $$d/BACKEND"; tmp=; \
	put "selected.d/$$be" "$$s"; \
	echo "make build: BACKEND=$$be selected: $$s/okdiskd -> $(BACKEND_DAEMON)"
endif
else
build:
	@echo "Unsupported OS for make build: $(HOST_OS) (supported: Darwin, Linux)" >&2; exit 1
endif

build-core:
	$(MAKE) -f linux/core.mk core BUILD="$(BUILD)"

build-server: build-core
	$(MAKE) -f linux/server.mk server BUILD="$(BUILD)"

.PHONY: native-dav test-native-dav-transport
native-dav:
	$(MAKE) -f linux/dav/dav.mk native-dav BUILD="$(BUILD)"

test-native-dav-transport: native-dav
	$(MAKE) -f linux/dav/dav.mk native-dav-test BUILD="$(BUILD)"

test: test-core test-service

test-core: build-core
	$(MAKE) -f linux/core.mk core-test BUILD="$(BUILD)"

test-service: build-server
	$(MAKE) -f linux/server.mk server-test BUILD="$(BUILD)"

test-integration: test-service

$(FAULT_BUILD)/okdiskctl: FORCE
	$(MAKE) -f linux/core.mk core BUILD=$(FAULT_BUILD)

# Strict fault-injection gate: every suite runs; the exit is nonzero if any of them failed.
durability-fault: $(FAULT_BUILD)/okdiskctl
	@test -n "$(GO)" || { echo "Go compiler not found (set GO=/path/to/go or install Go 1.22+)" >&2; exit 1; }
	@rc=0; failed=""; \
	for t in $(FAULT_SUITES); do \
	  echo "=== durability-fault: $$t ($(FAULT_CLI))"; \
	  DFAULT_STRICT=1 OKDISK_CLI=$(FAULT_CLI) "$(GO)" test -C linux -v -count=1 -timeout 30m ./tests/$$t || { rc=1; failed="$$failed $$t"; }; \
	done; \
	if [ $$rc -ne 0 ]; then echo "durability-fault: FAILED:$$failed"; else echo "durability-fault: all suites passed"; fi; \
	exit $$rc

fault-matrix: $(FAULT_BUILD)/okdiskctl
	@test -n "$(GO)" || { echo "Go compiler not found (set GO=/path/to/go or install Go 1.22+)" >&2; exit 1; }
	DFAULT_STRICT=1 OKDISK_CLI=$(FAULT_CLI) "$(GO)" test -C linux -v -count=1 -timeout 30m ./tests/faultmatrix

durability-fault-report: $(FAULT_BUILD)/okdiskctl
	@test -n "$(GO)" || { echo "Go compiler not found (set GO=/path/to/go or install Go 1.22+)" >&2; exit 1; }
	DFAULT_STRICT=0 OKDISK_CLI=$(FAULT_CLI) "$(GO)" test -C linux -v -count=1 -timeout 30m ./tests/faultmatrix

media-fault: $(FAULT_BUILD)/okdiskctl
	@test -n "$(GO)" || { echo "Go compiler not found (set GO=/path/to/go or install Go 1.22+)" >&2; exit 1; }
	DFAULT_STRICT=1 OKDISK_CLI=$(FAULT_CLI) "$(GO)" test -C linux -v -count=1 -timeout 30m ./tests/mediafault

catalog-proof: $(FAULT_BUILD)/okdiskctl
	@test -n "$(GO)" || { echo "Go compiler not found (set GO=/path/to/go or install Go 1.22+)" >&2; exit 1; }
	DFAULT_STRICT=1 OKDISK_CLI=$(FAULT_CLI) "$(GO)" test -C linux -v -count=1 -timeout 30m ./tests/catalogproof

interaction: $(FAULT_BUILD)/okdiskctl
	@test -n "$(GO)" || { echo "Go compiler not found (set GO=/path/to/go or install Go 1.22+)" >&2; exit 1; }
	OKDISK_CLI=$(FAULT_CLI) "$(GO)" test -C linux -v -count=1 -timeout 30m ./tests/interaction

maint-db-fault: $(FAULT_BUILD)/okdiskctl
	@test -n "$(GO)" || { echo "Go compiler not found (set GO=/path/to/go or install Go 1.22+)" >&2; exit 1; }
	DFAULT_STRICT=1 OKDISK_CLI=$(FAULT_CLI) "$(GO)" test -C linux -v -count=1 -timeout 30m ./tests/maintdbfault

journal-recovery: build-core build-server
	@test -n "$(GO)" || { echo "Go compiler not found (set GO=/path/to/go or install Go 1.22+)" >&2; exit 1; }
	OKDISK_CLI=$(abspath $(CLI)) OKDISK_DAEMON=$(abspath $(BUILD)/okdiskd) "$(GO)" test -C linux -v -count=1 -timeout 30m ./tests/journalrecovery

daemon-lifetime: build-core build-server
	@test -n "$(GO)" || { echo "Go compiler not found (set GO=/path/to/go or install Go 1.22+)" >&2; exit 1; }
	DLIFE_ROUNDS=$(DLIFE_ROUNDS) OKDISK_CLI=$(abspath $(CLI)) OKDISK_DAEMON=$(abspath $(BUILD)/okdiskd) "$(GO)" test -C linux -v -count=1 -timeout 30m ./tests/daemonlifetime

# The full, exhaustive crash matrix (every syscall boundary, OKDCS_STRIDE=1), CRASH_REPS times.
crash-matrix: build-core
	@test -n "$(GO)" || { echo "Go compiler not found (set GO=/path/to/go or install Go 1.22+)" >&2; exit 1; }
	@$(call check-reps,$(CRASH_REPS),CRASH_REPS); \
	rc=0; for i in $$(seq 1 $(CRASH_REPS)); do \
	  echo "=== crash-matrix repetition $$i/$(CRASH_REPS)"; \
	  OKDCS_STRIDE=1 OKDISK_CLI=$(abspath $(CLI)) "$(GO)" test -C linux -v -count=1 -timeout 60m ./tests/crashmatrix || rc=1; \
	done; exit $$rc

# Composite gate: the quick baseline plus every strict durability suite, GATE_REPS times.
durability-gate:
	@$(call check-reps,$(GATE_REPS),GATE_REPS); $(call check-reps,$(CRASH_REPS),CRASH_REPS); \
	rc=0; for i in $$(seq 1 $(GATE_REPS)); do \
	  echo "=== durability-gate repetition $$i/$(GATE_REPS)"; \
	  for g in test durability-fault journal-recovery daemon-lifetime crash-matrix; do \
	    $(MAKE) --no-print-directory $$g || { rc=1; echo "durability-gate: $$g FAILED (repetition $$i)"; }; \
	  done; \
	done; \
	if [ $$rc -eq 0 ]; then echo "durability-gate: PASSED ($(GATE_REPS) repetition(s))"; \
	else echo "durability-gate: FAILED"; fi; exit $$rc

# A repetition count must be a positive integer: 0, negative or malformed counts would leave the
# loop empty and report success without running anything.
check-reps = case "$(1)" in ''|*[!0-9]*|0*) echo "$(2) must be a positive integer (got '$(1)')"; exit 2;; esac

FORCE:

# Opt-in: go -> c -> go switching of `make build BACKEND=...` in a scratch BUILD, then both daemons
# (and `make run BACKEND=...`) on one scratch state, ports 127.0.0.1 only (uses vendored OkCore
# 0.4.2 SDK under third_party/okcore/<os>-<arch> by default, or explicit NATIVE_SDK/OKCORE_SDK).
# Not part of make test. test-backend = alias.
.PHONY: test-backend test-backend-switch
test-backend test-backend-switch:
	sh linux/tests/backend_switch.sh

ifeq ($(HOST_OS),Linux)
# Linux: `make build` (BACKEND=go by default, or c) selects the daemon; both take okdiskd's flags
# and share one STATE/SERVICE_DIR (the C one creates the same fresh layout okdiskd does, refuses
# anything it cannot serve as it is: native/EXISTING.md). exec: signals reach the daemon itself.
run: build
	@mkdir -p "$(dir $(abspath $(STATE)))" "$(dir $(abspath $(SERVICE_DIR)))"
	exec "$(BUILD)/selected/okdiskd" --cli "$(CLI)" --state "$(STATE)" \
		--service-dir "$(SERVICE_DIR)" --admin-port "$(ADMIN_PORT)"
else ifeq ($(BACKEND),c)
run: native
	@mkdir -p "$(dir $(abspath $(STATE)))" "$(dir $(abspath $(SERVICE_DIR)))"
	exec "$(BUILD)/okdisk-native" --cli "$(CLI)" --state "$(STATE)" \
		--service-dir "$(SERVICE_DIR)" --admin-port "$(ADMIN_PORT)"
else ifeq ($(BACKEND),go)
run: build-server
	@mkdir -p "$(dir $(abspath $(STATE)))"
	"$(BUILD)/okdiskd" --cli "$(CLI)" --state "$(STATE)" \
		--service-dir "$(SERVICE_DIR)" --admin-port "$(ADMIN_PORT)"
else
run:
	@printf "make run: BACKEND must be 'go' (default) or 'c', not '%s' (from %s)\n" $(call backend_sq,$(BACKEND)) '$(origin BACKEND)' >&2; exit 2
endif

# Opt-in OkCore Insights pilot (pilot/README.md). Nothing else depends on these targets.
#   OKCORE_SDK defaults to $(abspath build/okcore-0.2.0); fetch it offline with
#   make -C ../okcore/build/sdk fetch DEST=$(abspath build/okcore-0.2.0)
.PHONY: okcore-pilot okcore-check okcore-run
okcore-pilot okcore-check okcore-run: build-core
	$(MAKE) -f pilot/pilot.mk $@ BUILD="$(BUILD)"

clean:
	rm -rf build

# Native macOS Server menu bar app.
.PHONY: build-macos build-macos-server test-macos test-macos-launcher test-macos-menu
MACOS_FLAGS := -fobjc-arc -O2 -Wall -Wextra -Werror -mmacosx-version-min=11.0
MACOS_RUNTIME := macos/Launcher.m macos/AppConfig.m
MACOS_HEADERS := macos/Launcher.h macos/AppConfig.h macos/AppConfigInternal.h
MACOS_MENU := macos/MenuApp.m macos/MenuController.m macos/MenuStatus.m $(MACOS_RUNTIME)
MACOS_MENU_HEADERS := macos/MenuApp.h macos/MenuController.h macos/MenuStatus.h $(MACOS_HEADERS)

$(BUILD)/macos/OKDiskServer: macos/ServerApp.m macos/ServerConfig.m $(MACOS_MENU) $(MACOS_MENU_HEADERS)
	@mkdir -p "$(@D)"
	xcrun clang $(MACOS_FLAGS) -framework Cocoa $(filter %.m,$^) -o "$@"

build-macos: build-macos-server

ifeq ($(MACOS_BACKEND),both)
build-macos-server: build-server native $(BUILD)/macos/OKDiskServer
	/bin/bash macos/bundle.sh Server "$(BUILD)" "$(BUILD)/macos" "$(BUILD)/okdiskctl" "$(BUILD)/okdiskd" "$(BUILD)/okdisk-native"
else ifeq ($(MACOS_BACKEND),go)
build-macos-server: build-server $(BUILD)/macos/OKDiskServer
	/bin/bash macos/bundle.sh Server "$(BUILD)" "$(BUILD)/macos" "$(BUILD)/okdiskctl" "$(BUILD)/okdiskd" ""
else ifeq ($(MACOS_BACKEND),c)
build-macos-server: native $(BUILD)/macos/OKDiskServer
	/bin/bash macos/bundle.sh Server "$(BUILD)" "$(BUILD)/macos" "$(BUILD)/okdiskctl" "" "$(BUILD)/okdisk-native"
else
build-macos-server:
	@printf "make build-macos-server: BACKEND must be 'both' (default), 'go', or 'c', not '%s' (from %s)\n" $(call backend_sq,$(BACKEND)) '$(origin BACKEND)' >&2; exit 2
endif

$(BUILD)/macos/lifecycle: macos/tests/lifecycle.m macos/ServerConfig.m macos/MenuController.m macos/MenuStatus.m $(MACOS_RUNTIME) macos/MenuController.h macos/MenuStatus.h $(MACOS_HEADERS)
	@mkdir -p "$(@D)"
	xcrun clang $(MACOS_FLAGS) -framework Cocoa -Imacos $(filter %.m,$^) -o "$@"

$(BUILD)/macos/menu-status-test: macos/tests/menu-status.m macos/MenuStatus.m macos/MenuStatus.h macos/MenuController.m macos/MenuController.h macos/ServerConfig.m $(MACOS_RUNTIME) $(MACOS_HEADERS)
	@mkdir -p "$(@D)"
	xcrun clang $(MACOS_FLAGS) -framework Cocoa -Imacos $(filter %.m,$^) -o "$@"

test-macos-menu: $(BUILD)/macos/menu-status-test
	"$(abspath $(BUILD))/macos/menu-status-test"

test-macos: build-macos $(BUILD)/macos/lifecycle test-macos-menu
	/bin/bash macos/tests/bundle-icons.sh "$(abspath $(BUILD))" "$(MACOS_BACKEND)"
	/bin/bash macos/tests/scratch.sh integrated "$(abspath $(BUILD))" "$(MACOS_BACKEND)"

test-macos-launcher: $(BUILD)/macos/OKDiskServer $(BUILD)/macos/lifecycle test-macos-menu
	/bin/bash macos/tests/scratch.sh stand-ins "$(abspath $(BUILD))" both

# Opt-in native daemon on OkCore 0.4.2 (native/README.md). Go-only targets do not depend on it.
include native/native.mk

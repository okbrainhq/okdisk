# OKDisk v2: root build/test/run entry points (Go okdiskd default + C core; C okdisk-native optional).
#   make build             Darwin: OKDisk Server.app bundle (Go okdiskd + C okdiskctl);
#                          Linux: Go daemon (build/okdiskd, build/okdisk-dav) and C core CLI (build/okdiskctl)
#   make build-server      build the Go daemon (build/okdiskd, build/okdisk-dav) and C core (build/okdiskctl)
#   make run               build, then start build/okdiskd (admin site on 127.0.0.1:$(ADMIN_PORT))
#   make build-core        build the C core CLI (build/okdiskctl) on either supported OS
#   make build-macos-server  build the macOS Server menu bar app
#   make test-macos        icon/accessibility and scratch lifecycle checks with real bundled services
#   make test-macos-menu   focused AppKit status button check; no app launch
#   make test-macos-launcher  same launcher checks with temporary stand-ins (no other v2 builds)
#
#   make test              QUICK BASELINE: C core tests + Go bridge/pool/dav/server tests.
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
#   make okcore-pilot      opt-in OkCore Insights pilot: build build/okdisk-insights (pilot/README.md)
#   make okcore-check      pilot tests on a fresh scratch fixture (no-op when nothing changed)
#   make okcore-run        serve a fresh scratch fixture with the pilot
#
#   make native            native C daemon on OkCore 0.6.0: build/okdisk-native (native/README.md)
#   make native-check      fast native/tests/*.sh on fresh pilot fixtures (unchanged scripts are not re-run)
#   make native-check-large opt-in >1 GiB HTTP upload test (needs OkCore >= 0.4.2 64-bit)
#   make native-run        serve a fresh pilot fixture with build/okdisk-native
#   make native-dist       relocatable tarball of the native C daemon (native/README.md)
#   make native-dist-check test that tarball from a clean scratch directory
#   make native-sdk-check  all-platform bundle/HTTP-API checks + isolated temp-clone and negative
#                          tamper tests for vendored OkCore SDKs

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

.PHONY: all build build-core build-server test test-core test-server \
        durability-fault durability-fault-report fault-matrix media-fault catalog-proof interaction maint-db-fault \
        journal-recovery daemon-lifetime crash-matrix durability-gate run clean

all: build

HOST_OS := $(shell uname -s)
ifeq ($(HOST_OS),Darwin)
build: build-macos
else ifeq ($(HOST_OS),Linux)
build: build-server
else
build:
	@echo "Unsupported OS for make build: $(HOST_OS) (supported: Darwin, Linux)" >&2; exit 1
endif

build-core:
	$(MAKE) -f linux/core.mk core BUILD="$(BUILD)"

build-server:
	$(MAKE) -f linux/server.mk server BUILD="$(BUILD)"

test: test-core test-server

test-core: build-core
	$(MAKE) -f linux/core.mk core-test BUILD="$(BUILD)"

test-server: build-server
	$(MAKE) -f linux/server.mk server-test BUILD="$(BUILD)"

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

journal-recovery: build-server
	@test -n "$(GO)" || { echo "Go compiler not found (set GO=/path/to/go or install Go 1.22+)" >&2; exit 1; }
	GOPROXY=off GOTOOLCHAIN=local OKDISK_CLI=$(abspath $(CLI)) OKDISK_DAEMON=$(abspath $(BUILD)/okdiskd) "$(GO)" test -C linux -v -count=1 -timeout 30m ./tests/journalrecovery

daemon-lifetime: build-server
	@test -n "$(GO)" || { echo "Go compiler not found (set GO=/path/to/go or install Go 1.22+)" >&2; exit 1; }
	GOPROXY=off GOTOOLCHAIN=local DLIFE_ROUNDS=$(DLIFE_ROUNDS) OKDISK_CLI=$(abspath $(CLI)) OKDISK_DAEMON=$(abspath $(BUILD)/okdiskd) "$(GO)" test -C linux -v -count=1 -timeout 30m ./tests/daemonlifetime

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

# Build and start the Go daemon. exec: signals reach the daemon itself.
run: build-server
	@mkdir -p "$(dir $(abspath $(STATE)))" "$(dir $(abspath $(SERVICE_DIR)))"
	exec "$(BUILD)/okdiskd" --cli "$(CLI)" --state "$(STATE)" \
		--service-dir "$(SERVICE_DIR)" --admin-port "$(ADMIN_PORT)"

# Opt-in OkCore Insights pilot (pilot/README.md). Nothing else depends on these targets.
#   Uses vendored third_party/okcore/<os>-<arch> (or explicit OKCORE_SDK=/NATIVE_SDK=
#   + NATIVE_SDK_SUMS=), verified via third_party/okcore/sdk.mk before any SDK code runs.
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
MACOS_MENU := macos/MenuApp.m macos/MenuStatus.m $(MACOS_RUNTIME)
MACOS_MENU_HEADERS := macos/MenuApp.h macos/MenuStatus.h $(MACOS_HEADERS)

$(BUILD)/macos/OKDiskServer: macos/ServerApp.m macos/ServerConfig.m $(MACOS_MENU) $(MACOS_MENU_HEADERS)
	@mkdir -p "$(@D)"
	xcrun clang $(MACOS_FLAGS) -framework Cocoa $(filter %.m,$^) -o "$@"

build-macos: build-macos-server

build-macos-server: build-server $(BUILD)/macos/OKDiskServer
	/bin/bash macos/bundle.sh Server "$(BUILD)" "$(BUILD)/macos" "$(BUILD)/okdiskctl" "$(BUILD)/okdiskd"

$(BUILD)/macos/lifecycle: macos/tests/lifecycle.m macos/ServerConfig.m $(MACOS_RUNTIME) $(MACOS_HEADERS)
	@mkdir -p "$(@D)"
	xcrun clang $(MACOS_FLAGS) -framework Cocoa -Imacos $(filter %.m,$^) -o "$@"

$(BUILD)/macos/menu-status-test: macos/tests/menu-status.m macos/MenuStatus.m macos/MenuStatus.h
	@mkdir -p "$(@D)"
	xcrun clang $(MACOS_FLAGS) -framework Cocoa -Imacos $(filter %.m,$^) -o "$@"

test-macos-menu: $(BUILD)/macos/menu-status-test
	"$(abspath $(BUILD))/macos/menu-status-test"

test-macos: build-macos $(BUILD)/macos/lifecycle test-macos-menu
	/bin/bash macos/tests/bundle-icons.sh "$(abspath $(BUILD))"
	/bin/bash macos/tests/scratch.sh integrated "$(abspath $(BUILD))"

test-macos-launcher: $(BUILD)/macos/OKDiskServer $(BUILD)/macos/lifecycle test-macos-menu
	/bin/bash macos/tests/scratch.sh stand-ins "$(abspath $(BUILD))"

# Native C daemon on OkCore 0.6.0 (native/README.md).
include native/native.mk

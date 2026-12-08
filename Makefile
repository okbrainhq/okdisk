# OKDisk v2: root build/test/run entry points.
#   make build             Darwin: both native .app bundles; Linux: server helpers
#   make native-dav        build native WebDAV and the real core CLI
#   make build-server      build server helpers (also used by make run on either OS)
#   make build-core        build the C core CLI (build/okdiskctl) on either supported OS
#   make build-macos-server / build-macos-client   build only the named macOS app
#   make test-macos        icon/accessibility and scratch lifecycle checks with real bundled services
#   make test-macos-menu   focused AppKit status button check; no app launch
#   make test-macos-launcher  same launcher checks with temporary stand-ins (no other v2 builds)
#
#   make test              QUICK BASELINE: core tests + service tests (fake CLI) + real-core HTTP
#                          round trip, folders/bin, uncertainty headers and managed native DAV.
#                          Passing it does NOT mean v2 is durable: it does not run the gates below.
#
# Strict durability gates (each exits nonzero on any failure; scratch mkdtemp dirs only):
#   make durability-fault  fault-injection gate against a fresh build in build/fault. Runs ALL of:
#                            fault-matrix   linux/tests/durability_fault_test.py (FAULTS.md, F1-F7)
#                            media-fault    linux/tests/media_fault_test.py      (MEDIA-FIX.md, F2/F3/F6)
#                            catalog-proof  linux/tests/catalog_proof_test.py    (CATALOG-FIX.md, F1/F4/F5/F7)
#                            interaction    linux/tests/interaction_test.py      (proof x EIO x hot journal)
#                            maint-db-fault linux/tests/maint_db_fault_test.py   (STATE DB EIO/ENOSPC sweeps of
#                                           mkdir, repair, rebalance, cleanup, rebuild, promote)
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
#   make test-service      service tests only (no C toolchain needed; uses a fake okdiskctl)
#   make run               build, then start the daemon (admin site on 127.0.0.1:$(ADMIN_PORT))

PYTHON       ?= python3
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
FAULT_SUITES := durability_fault_test media_fault_test catalog_proof_test interaction_test maint_db_fault_test

.PHONY: all build build-core build-server test test-core test-service test-integration \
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

build-server: build-core
	+@MAKE="$(MAKE)" /bin/bash linux/build-native-dav.sh "$(BUILD)" >/dev/null

.PHONY: native-dav test-native-dav-transport
native-dav:
	$(MAKE) -f linux/native-dav/native.mk native-dav BUILD="$(BUILD)"

test-native-dav-transport: native-dav
	$(MAKE) -f linux/native-dav/native.mk native-dav-parser-test BUILD="$(BUILD)"
	ND_BUILD="$(BUILD)" $(PYTHON) -I linux/native-dav/tests/transport.py

test: test-core test-service test-integration

test-core: build-core
	$(MAKE) -f linux/core.mk core-test BUILD="$(BUILD)"

test-service:
	$(PYTHON) -I linux/tests/service_test.py

test-integration: build-server
	OKDISK_CLI="$(abspath $(CLI))" $(PYTHON) -I linux/tests/service_test.py -v RealCoreIntegrationTest RealCoreDirFolderTest RealCoreUncertaintyTest
	@if [ "$${OKDISK_PACKAGE_NATIVE_DAV:-required}" != off ]; then \
	  OKDISK_CLI="$(abspath $(CLI))" OKDISK_NATIVE_DAV_TEST_BINARY="$(abspath $(BUILD))/okdisk-dav" \
	    $(PYTHON) -I linux/tests/service_test.py -v NativeShareRealIntegrationTest; \
	fi

$(FAULT_BUILD)/okdiskctl: FORCE
	$(MAKE) -f linux/core.mk core BUILD=$(FAULT_BUILD)

# Strict fault-injection gate: every suite runs; the exit is nonzero if any of them failed.
durability-fault: $(FAULT_BUILD)/okdiskctl
	@rc=0; failed=""; \
	for t in $(FAULT_SUITES); do \
	  echo "=== durability-fault: $$t ($(FAULT_CLI))"; \
	  DFAULT_STRICT=1 OKDISK_CLI=$(FAULT_CLI) $(PYTHON) -I linux/tests/$$t.py || { rc=1; failed="$$failed $$t"; }; \
	done; \
	if [ $$rc -ne 0 ]; then echo "durability-fault: FAILED:$$failed"; else echo "durability-fault: all suites passed"; fi; \
	exit $$rc

fault-matrix: $(FAULT_BUILD)/okdiskctl
	DFAULT_STRICT=1 OKDISK_CLI=$(FAULT_CLI) $(PYTHON) -I linux/tests/durability_fault_test.py

durability-fault-report: $(FAULT_BUILD)/okdiskctl
	DFAULT_STRICT=0 OKDISK_CLI=$(FAULT_CLI) $(PYTHON) -I linux/tests/durability_fault_test.py

media-fault: $(FAULT_BUILD)/okdiskctl
	DFAULT_STRICT=1 OKDISK_CLI=$(FAULT_CLI) $(PYTHON) -I linux/tests/media_fault_test.py

catalog-proof: $(FAULT_BUILD)/okdiskctl
	DFAULT_STRICT=1 OKDISK_CLI=$(FAULT_CLI) $(PYTHON) -I linux/tests/catalog_proof_test.py

interaction: $(FAULT_BUILD)/okdiskctl
	OKDISK_CLI=$(FAULT_CLI) $(PYTHON) -I linux/tests/interaction_test.py

maint-db-fault: $(FAULT_BUILD)/okdiskctl
	DFAULT_STRICT=1 OKDISK_CLI=$(FAULT_CLI) $(PYTHON) -I linux/tests/maint_db_fault_test.py

journal-recovery: build-core
	OKDISK_CLI=$(abspath $(CLI)) $(PYTHON) -I linux/tests/journal_recovery_test.py

daemon-lifetime: build-core
	DLIFE_ROUNDS=$(DLIFE_ROUNDS) OKDISK_CLI=$(abspath $(CLI)) $(PYTHON) -I linux/tests/daemon_lifetime_test.py

# The full, exhaustive crash matrix (every syscall boundary, OKDCS_STRIDE=1), CRASH_REPS times.
crash-matrix: build-core
	@$(call check-reps,$(CRASH_REPS),CRASH_REPS); \
	rc=0; for i in $$(seq 1 $(CRASH_REPS)); do \
	  echo "=== crash-matrix repetition $$i/$(CRASH_REPS)"; \
	  OKDCS_STRIDE=1 OKDISK_CLI=$(abspath $(CLI)) $(PYTHON) -I linux/tests/durability_crash_test.py || rc=1; \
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

run: build-server
	@mkdir -p "$(dir $(abspath $(STATE)))"
	$(PYTHON) -I linux/service/okdiskd.py --cli "$(CLI)" --state "$(STATE)" \
		--service-dir "$(SERVICE_DIR)" --admin-port "$(ADMIN_PORT)"

clean:
	rm -rf build

# Native macOS menu bar apps. Only the UI shell, config parser and lifecycle are shared.
.PHONY: build-macos build-macos-server build-macos-client test-macos test-macos-launcher test-macos-menu test-macos-client-bundle
MACOS_FLAGS := -fobjc-arc -O2 -Wall -Wextra -Werror -mmacosx-version-min=11.0
MACOS_RUNTIME := macos/Launcher.m macos/AppConfig.m
MACOS_HEADERS := macos/Launcher.h macos/AppConfig.h macos/AppConfigInternal.h
MACOS_MENU := macos/MenuApp.m macos/MenuStatus.m $(MACOS_RUNTIME)
MACOS_MENU_HEADERS := macos/MenuApp.h macos/MenuStatus.h $(MACOS_HEADERS)

$(BUILD)/macos/OKDiskServer: macos/ServerApp.m macos/ServerConfig.m $(MACOS_MENU) $(MACOS_MENU_HEADERS)
	@mkdir -p "$(@D)"
	xcrun clang $(MACOS_FLAGS) -framework Cocoa $(filter %.m,$^) -o "$@"

$(BUILD)/macos/OKDiskClient: macos/ClientApp.m macos/ClientConfig.m $(MACOS_MENU) $(MACOS_MENU_HEADERS)
	@mkdir -p "$(@D)"
	xcrun clang $(MACOS_FLAGS) -framework Cocoa $(filter %.m,$^) -o "$@"

build-macos: build-macos-server build-macos-client

build-macos-server: build-core $(BUILD)/macos/OKDiskServer
	+MAKE="$(MAKE)" /bin/bash macos/bundle.sh Server "$(BUILD)" "$(BUILD)/macos" "$(BUILD)/okdiskctl" linux/service

build-macos-client: $(BUILD)/macos/OKDiskClient
	$(MAKE) -f client/client.mk BUILD_DIR="$(BUILD)"
	/bin/bash macos/bundle.sh Client "$(BUILD)" "$(BUILD)/macos" "$(BUILD)/okdisk-client"

test-macos-client-bundle: build-macos-client
	/bin/bash macos/tests/client-bundle.sh "$(BUILD)/macos" "$(BUILD)/okdisk-client"

$(BUILD)/macos/lifecycle: macos/tests/lifecycle.m macos/ServerConfig.m macos/ClientConfig.m $(MACOS_RUNTIME) $(MACOS_HEADERS)
	@mkdir -p "$(@D)"
	xcrun clang $(MACOS_FLAGS) -framework Foundation -Imacos $(filter %.m,$^) -o "$@"

$(BUILD)/macos/menu-status-test: macos/tests/menu-status.m macos/MenuStatus.m macos/MenuStatus.h
	@mkdir -p "$(@D)"
	xcrun clang $(MACOS_FLAGS) -framework Cocoa -Imacos $(filter %.m,$^) -o "$@"

test-macos-menu: $(BUILD)/macos/menu-status-test
	"$(abspath $(BUILD))/macos/menu-status-test"

test-macos: build-macos $(BUILD)/macos/lifecycle test-macos-menu test-macos-client-bundle
	/bin/bash macos/tests/scratch.sh integrated "$(abspath $(BUILD))"

test-macos-launcher: $(BUILD)/macos/OKDiskServer $(BUILD)/macos/OKDiskClient $(BUILD)/macos/lifecycle
	/bin/bash macos/tests/scratch.sh stand-ins "$(abspath $(BUILD))"

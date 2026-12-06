# OKDisk Linux: root build/test/run entry points.
#
#   make build             build the C core CLI (build/okdiskctl) via linux/core.mk
#   make test              QUICK BASELINE: core tests + service tests (fake CLI) + migration tests
#                          (fake CLI) + real-core service round trip and migration. Passing it does
#                          NOT mean v2 is durable: it does not run the fault matrix below.
#   make durability-fault  STRICT durability fault matrix (linux/testing/FAULTS.md) against a fresh
#                          build in build/fault. Exits nonzero while any known release blocker
#                          (F5 data erasure, F1 stale success) still reproduces. This is
#                          the gate for "safe to hold real data"; it currently FAILS by design.
#   make catalog-proof     STRICT catalog-proof regressions (F1/F5/F4/F7, linux/testing/CATALOG-FIX.md)
#                          against the build/fault binary: the index must agree with the verified
#                          on-store history before reads, writes and cleanup answer from it.
#   make durability-fault-report  same matrix, report-only (DFAULT_STRICT=0): blockers show as
#                          skips and the exit is 0. For reading evidence only, never as a pass.
#   make test-service      service tests only (no C toolchain needed; uses a fake okdiskctl)
#   make test-migration    migration tests only (no C toolchain needed; uses a fake okdiskctl)
#   make run               build, then start the daemon (admin site on 127.0.0.1:$(ADMIN_PORT))
#
# The macOS Swift app is built with ./scripts/*.sh, not this Makefile.

PYTHON      ?= python3
CLI         ?= build/okdiskctl
STATE       ?= var/state
SERVICE_DIR ?= var/state.service
ADMIN_PORT  ?= 8770
FAULT_BUILD ?= build/fault

.PHONY: all build test test-core test-service test-migration test-integration durability-fault durability-fault-report catalog-proof run clean

all: build

build:
	$(MAKE) -f linux/core.mk core

test: test-core test-service test-migration test-integration

test-core:
	$(MAKE) -f linux/core.mk core-test

test-service:
	$(PYTHON) -I linux/tests/service_test.py

test-migration:
	$(PYTHON) -I -B -m unittest discover -s linux/tests -p 'migration_test*.py'

test-integration: build
	OKDISK_CLI=$(abspath $(CLI)) $(PYTHON) -I linux/tests/service_test.py RealCoreIntegrationTest
	OKDISK_CLI=$(abspath $(CLI)) $(PYTHON) -I -B -m unittest discover -s linux/tests -p 'migration_test*.py' -k RealCoreMigrationTest

$(FAULT_BUILD)/okdiskctl: FORCE
	$(MAKE) -f linux/core.mk core BUILD=$(FAULT_BUILD)

durability-fault: $(FAULT_BUILD)/okdiskctl
	DFAULT_STRICT=1 OKDISK_CLI=$(abspath $(FAULT_BUILD)/okdiskctl) $(PYTHON) -I linux/tests/durability_fault_test.py

durability-fault-report: $(FAULT_BUILD)/okdiskctl
	DFAULT_STRICT=0 OKDISK_CLI=$(abspath $(FAULT_BUILD)/okdiskctl) $(PYTHON) -I linux/tests/durability_fault_test.py

catalog-proof: $(FAULT_BUILD)/okdiskctl
	DFAULT_STRICT=1 OKDISK_CLI=$(abspath $(FAULT_BUILD)/okdiskctl) $(PYTHON) -I linux/tests/catalog_proof_test.py

FORCE:

run: build
	@mkdir -p $(dir $(abspath $(STATE)))
	$(PYTHON) -I linux/service/okdiskd.py --cli $(CLI) --state $(STATE) \
		--service-dir $(SERVICE_DIR) --admin-port $(ADMIN_PORT) --print-login-url

clean:
	rm -rf build

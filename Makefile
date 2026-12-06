# OKDisk Linux: root build/test/run entry points.
#
#   make build             build the C core CLI (build/okdiskctl) via linux/core.mk
#   make test              core tests + service tests (fake CLI) + migration tests (fake CLI)
#                          + real-core service round trip and migration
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

.PHONY: all build test test-core test-service test-migration test-integration run clean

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

run: build
	@mkdir -p $(dir $(abspath $(STATE)))
	$(PYTHON) -I linux/service/okdiskd.py --cli $(CLI) --state $(STATE) \
		--service-dir $(SERVICE_DIR) --admin-port $(ADMIN_PORT) --print-login-url

clean:
	rm -rf build

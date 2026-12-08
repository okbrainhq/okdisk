# Run from the repository root with make -f client/mount/mount.mk.
CC ?= cc
CFLAGS ?= -O2 -g
mount_dir := $(dir $(lastword $(MAKEFILE_LIST)))
bridge := $(mount_dir)http.c $(mount_dir)nfs.c $(mount_dir)readcache.c
bridge_headers := $(mount_dir)bridge.h $(mount_dir)readcache.h $(mount_dir)volume.h
compile = $(CC) $(CPPFLAGS) $(CFLAGS) -std=c11 -Wall -Wextra -Wpedantic
link = $(LDFLAGS) -framework Foundation -framework CoreFoundation -lobjc -lcurl $(LDLIBS)

.PHONY: all test test-e2e test-e2e-read test-capacity-e2e mount-test-core test-mount test-metadata-native
all: build/okdisk-mount

build/okdisk-mount: $(mount_dir)main.c $(bridge) $(bridge_headers)
	@mkdir -p $(@D)
	$(compile) $(filter %.c,$^) $(link) -o $@

build/okdisk-mount-probe: $(mount_dir)probe.c $(bridge) $(bridge_headers)
	@mkdir -p $(@D)
	$(compile) $(filter %.c,$^) $(link) -o $@

test: build/okdisk-mount build/okdisk-mount-probe
	python3 $(mount_dir)test_mount.py
	python3 $(mount_dir)test_write_mount.py
	python3 $(mount_dir)test_capacity.py

test-e2e: test-e2e-read test-capacity-e2e
	python3 $(mount_dir)test_write_mount.py --real
	python3 $(mount_dir)test_metadata_mount.py

mount-test-core:
	$(MAKE) -f linux/core.mk core

test-e2e-read: build/okdisk-mount-probe mount-test-core
	python3 $(mount_dir)test_real_mount.py
	python3 $(mount_dir)test_readcache.py

test-capacity-e2e: build/okdisk-mount-probe mount-test-core
	python3 $(mount_dir)test_capacity.py --real

test-mount: build/okdisk-mount
	python3 $(mount_dir)test_mount.py --native

test-metadata-native: build/okdisk-mount
	$(MAKE) -f linux/core.mk core
	python3 $(mount_dir)test_metadata_mount.py --native

.PHONY: test-native-attach
build/okdisk-test-volume-discovery: $(mount_dir)test_volume_discovery.m $(mount_dir)volume.h
	@mkdir -p $(@D)
	$(CC) $(CPPFLAGS) $(CFLAGS) -Wall -Wextra -fobjc-arc $< $(LDFLAGS) -framework Foundation -o $@

# Run this in an existing desktop session with Network Volumes access.
test-native-attach: build/okdisk-mount build/okdisk-test-volume-discovery
	$(MAKE) -f client/client.mk
	$(MAKE) -f linux/core.mk core
	python3 $(mount_dir)test_native_attach.py --finder-eject

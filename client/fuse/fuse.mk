# From the repository root. macFUSE is bound by the driver at runtime, not
# fetched, installed, or linked into the application bundle at build time.
CC ?= cc
CFLAGS ?= -O2 -g
BUILD_DIR ?= build
FUSE_DIR := client/fuse
HELPER := $(BUILD_DIR)/fuse-obj/okdisk-mount
FUSE_ENGINE_SOURCES ?= $(filter-out $(FUSE_DIR)/engine/test%,$(wildcard $(FUSE_DIR)/engine/*.c))
FUSE_DRIVER_SOURCES ?= $(filter-out $(FUSE_DIR)/driver/test%,$(wildcard $(FUSE_DIR)/driver/*.c))
FUSE_FLAGS := -D_DARWIN_C_SOURCE -std=c11 -Wall -Wextra -Wpedantic

.PHONY: all test-mount-table check-worker-sources
all: $(HELPER)

check-worker-sources:
	@test -n '$(FUSE_ENGINE_SOURCES)' && test -n '$(FUSE_DRIVER_SOURCES)' || { \
		echo 'The macOS mount build requires both client/fuse/engine and client/fuse/driver sources.' >&2; exit 1; }

$(HELPER): $(FUSE_DIR)/main.c $(FUSE_DIR)/volume.h $(FUSE_ENGINE_SOURCES) $(FUSE_DRIVER_SOURCES) \
          $(shell find $(FUSE_DIR)/engine $(FUSE_DIR)/driver -name '*.h' -type f 2>/dev/null) $(FUSE_DIR)/fuse.mk | check-worker-sources
	@mkdir -p "$(@D)"
	$(CC) $(CPPFLAGS) $(CFLAGS) $(FUSE_FLAGS) $(filter %.c,$^) $(LDFLAGS) -framework Foundation -framework CoreFoundation -lobjc -lcurl $(LDLIBS) -o "$@"

$(BUILD_DIR)/okdisk-test-mount-table: client/tests/mount_table.c $(FUSE_DIR)/volume.h $(FUSE_DIR)/fuse.mk
	@mkdir -p "$(@D)"
	$(CC) $(CPPFLAGS) $(CFLAGS) $(FUSE_FLAGS) -Werror $< $(LDFLAGS) -o "$@"

$(BUILD_DIR)/okdisk-test-volume-discovery: client/tests/volume_discovery.m
	@mkdir -p "$(@D)"
	xcrun clang $(CPPFLAGS) $(CFLAGS) -fobjc-arc -Wall -Wextra -Werror -framework Foundation $< $(LDFLAGS) -o "$@"

test-mount-table: $(BUILD_DIR)/okdisk-test-mount-table
	"$<"

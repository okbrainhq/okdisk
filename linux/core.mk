# linux/core.mk - OKDisk portable C core and okdiskctl.
# Invoked from the repository root:
#   make -f linux/core.mk core        -> build/okdiskctl (+ build/libokdisk.a)
#   make -f linux/core.mk core-test   -> unit tests + CLI integration tests (incl. folders/bin: tests/core)
#   make -f linux/core.mk core-asan   -> sanitizer build + tests (optional, slower)

CC      ?= cc
BUILD   ?= build
GO      ?= $(shell command -v go 2>/dev/null || \
        for p in /opt/homebrew/bin/go /usr/local/go/bin/go /usr/local/bin/go \
          "$$HOME/.local/go/bin/go" "$$HOME/.local/bin/go"; do \
          if [ -x "$$p" ]; then printf '%s\n' "$$p"; break; fi; \
        done)
CSTD    := -std=c11
WARN    := -Wall -Wextra -Wno-unused-parameter -Wformat=2 -Wshadow -Wno-sign-compare
OPT     ?= -O2 -g
ifeq ($(shell uname -s),Darwin)
    CORE_PLATFORM_FLAGS := -D_DARWIN_C_SOURCE
else
    CORE_PLATFORM_FLAGS := -D_GNU_SOURCE -D_FILE_OFFSET_BITS=64
endif
CPPFLAGS_CORE := $(CORE_PLATFORM_FLAGS) -Ilinux/include -Ilinux/core
CFLAGS_CORE := $(CSTD) $(WARN) $(OPT) -fstack-protector-strong
LDLIBS_CORE := -lsqlite3

# Go caches cgo links by flags, not the contents of external archives. Expand
# only when running the recipe, after make has rebuilt libokdisk.a.
CORE_CGO_CPPFLAGS = $(CORE_PLATFORM_FLAGS) -I$(abspath linux/core) -I$(abspath linux/include) \
                    -DOKD_CORE_CKSUM=$(word 1,$(shell cksum < "$(BUILD)/libokdisk.a"))

CORE_SRC := linux/core/util.c linux/core/sha256.c linux/core/json.c linux/core/store.c linux/core/range.c \
            linux/core/catalog.c linux/core/ops.c linux/core/maint.c linux/core/rebuild.c \
            linux/core/proof.c linux/core/tree.c linux/core/capacity.c linux/core/cli.c
CORE_HDR := linux/core/okd.h linux/core/capacity.h linux/include/okdisk.h
OBJDIR   := $(BUILD)/core-obj
CORE_OBJ := $(patsubst linux/core/%.c,$(OBJDIR)/%.o,$(CORE_SRC))

.PHONY: core core-test core-asan core-clean

core: $(BUILD)/okdiskctl

$(OBJDIR)/%.o: linux/core/%.c $(CORE_HDR)
	@mkdir -p $(OBJDIR)
	$(CC) $(CPPFLAGS_CORE) $(CFLAGS_CORE) $(EXTRA_CFLAGS) -c $< -o $@

$(BUILD)/libokdisk.a: $(CORE_OBJ)
	@mkdir -p $(BUILD)
	rm -f $@
	ar rcs $@ $^

$(BUILD)/okdiskctl: linux/core/okdiskctl.c $(BUILD)/libokdisk.a
	$(CC) $(CPPFLAGS_CORE) $(CFLAGS_CORE) $(EXTRA_CFLAGS) $< $(BUILD)/libokdisk.a $(LDLIBS_CORE) -o $@

$(BUILD)/core_unit: linux/tests/core_unit.c $(BUILD)/libokdisk.a
	$(CC) $(CPPFLAGS_CORE) $(CFLAGS_CORE) $(EXTRA_CFLAGS) $< $(BUILD)/libokdisk.a $(LDLIBS_CORE) -o $@

$(BUILD)/capacity_unit: linux/tests/capacity_unit.c $(BUILD)/libokdisk.a
	$(CC) $(CPPFLAGS_CORE) $(CFLAGS_CORE) $(EXTRA_CFLAGS) $< $(BUILD)/libokdisk.a $(LDLIBS_CORE) -o $@

core-test: $(BUILD)/okdiskctl $(BUILD)/core_unit $(BUILD)/capacity_unit
	@test -n "$(GO)" || { echo "Go compiler not found (set GO=/path/to/go or install Go 1.22+)" >&2; exit 1; }
	$(BUILD)/core_unit
	$(BUILD)/capacity_unit
	OKDISK_CLI=$(abspath $(BUILD)/okdiskctl) "$(GO)" test -C linux -v -count=1 ./tests/core

core-asan:
	$(MAKE) -f linux/core.mk BUILD=$(BUILD)/asan OPT="-O1 -g" \
	    EXTRA_CFLAGS="-fsanitize=address,undefined -fno-omit-frame-pointer" core-test

core-clean:
	rm -rf $(OBJDIR) $(BUILD)/okdiskctl $(BUILD)/libokdisk.a $(BUILD)/core_unit $(BUILD)/capacity_unit $(BUILD)/asan

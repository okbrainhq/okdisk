# From the repository root: make -f client/fuse/engine/engine.mk test
CC ?= cc
CFLAGS ?= -O2 -g
engine_dir := $(dir $(lastword $(MAKEFILE_LIST)))
engine_obj := build/okfs/engine.o build/okfs/http.o
engine_flags := -std=c11 -D_DARWIN_C_SOURCE -Wall -Wextra -Wpedantic -Werror
engine_libs := -lcurl -framework Foundation -framework CoreFoundation -lobjc
ENGINE_TEST_CORE ?= build/okdiskctl
ENGINE_TEST_SERVICE ?= linux/service

.PHONY: all test test-core
all: build/libokfs.a

build/okfs/%.o: $(engine_dir)%.c $(engine_dir)engine.h $(engine_dir)http.h
	@mkdir -p $(@D)
	$(CC) $(CPPFLAGS) $(CFLAGS) $(engine_flags) -c $< -o $@

build/libokfs.a: $(engine_obj)
	ar rcs $@ $^

build/okfs/test_callbacks: $(engine_dir)tests/callbacks.c $(engine_dir)engine.h build/libokfs.a
	$(CC) $(CPPFLAGS) $(CFLAGS) $(engine_flags) -I$(engine_dir) $< build/libokfs.a $(LDFLAGS) $(engine_libs) $(LDLIBS) -o $@

test-core:
	$(MAKE) -f linux/core.mk core

test: build/okfs/test_callbacks test-core
	python3 -I $(engine_dir)tests/test_callbacks.py build/okfs/test_callbacks $(ENGINE_TEST_CORE) $(ENGINE_TEST_SERVICE)

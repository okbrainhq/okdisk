# Invoked from repository root; use exactly the same core library/CLI rules.
include linux/core.mk
ND := linux/native-dav
PICO := $(ND)/vendor/picohttpparser
ND_BASE := $(ND)/main.c $(ND)/http.c $(ND)/dav.c $(ND)/store.c
ND_SRC := $(ND_BASE) $(filter-out $(ND_BASE),$(wildcard $(ND)/*.c)) $(PICO)/picohttpparser.c
.PHONY: native-dav native-dav-parser-test
native-dav: core $(BUILD)/okdisk-dav

$(BUILD)/okdisk-dav: $(ND_SRC) $(wildcard $(ND)/*.h) $(PICO)/picohttpparser.h $(BUILD)/libokdisk.a
	$(CC) $(CPPFLAGS) $(CPPFLAGS_CORE) $(CFLAGS_CORE) $(EXTRA_CFLAGS) $(ND_SRC) $(LDFLAGS) $(BUILD)/libokdisk.a -lsqlite3 -lexpat -lpthread -o $@

$(BUILD)/native-dav-parser-test: $(PICO)/picohttpparser.c $(PICO)/test.c $(PICO)/picotest/picotest.c $(PICO)/picohttpparser.h $(PICO)/picotest/picotest.h
	@mkdir -p $(@D)
	$(CC) $(CPPFLAGS_CORE) $(CFLAGS_CORE) $(EXTRA_CFLAGS) $(filter %.c,$^) $(LDFLAGS) -o $@

native-dav-parser-test: $(BUILD)/native-dav-parser-test
	prove $(BUILD)/native-dav-parser-test

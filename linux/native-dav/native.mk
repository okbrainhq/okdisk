# Invoked from repository root; use exactly the same core library/CLI rules.
include linux/core.mk
ND := linux/native-dav
PICO := $(ND)/vendor/picohttpparser
# Keep production link inputs explicit; the test fixtures are not server code.
ND_SRC := $(addprefix $(ND)/,main.c http.c dav.c dav_props.c store.c mutations.c nd_meta.c) \
          $(PICO)/picohttpparser.c
ND_LIBS := $(LDLIBS_CORE) -lexpat -lpthread
.PHONY: native-dav native-dav-parser-test
native-dav: core $(BUILD)/okdisk-dav

$(BUILD)/okdisk-dav: $(ND_SRC) $(wildcard $(ND)/*.h) $(PICO)/picohttpparser.h $(BUILD)/libokdisk.a
	$(CC) $(CPPFLAGS) $(CPPFLAGS_CORE) $(CFLAGS_CORE) $(EXTRA_CFLAGS) $(ND_SRC) $(LDFLAGS) $(BUILD)/libokdisk.a $(ND_LIBS) -o $@

$(BUILD)/native-dav-parser-test: $(PICO)/picohttpparser.c $(PICO)/test.c $(PICO)/picotest/picotest.c $(PICO)/picohttpparser.h $(PICO)/picotest/picotest.h
	@mkdir -p $(@D)
	$(CC) $(CPPFLAGS_CORE) $(CFLAGS_CORE) $(EXTRA_CFLAGS) $(filter %.c,$^) $(LDFLAGS) -o $@

native-dav-parser-test: $(BUILD)/native-dav-parser-test
	prove $(BUILD)/native-dav-parser-test

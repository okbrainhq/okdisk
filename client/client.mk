# Standalone macOS client. Invoke from the repository root.
.DEFAULT_GOAL := all
CC ?= cc
CFLAGS ?= -O2 -g
CLIENT_FLAGS := -std=c11 -Wall -Wextra -Wpedantic -D_DARWIN_C_SOURCE
BUILD_DIR ?= build
CLIENT_BUILD := $(BUILD_DIR)/client-obj
ADMIN_STATIC := linux/service/okdisk_service/static
WEB_THEME := $(ADMIN_STATIC)/app.css
FSKIT_SOURCE_DIR ?= macos/filesystem
CLIENT_FRAMEWORKS := -weak_framework FSKit -framework Foundation -framework Security
CLIENT_SOURCES := client/main.c client/http.c client/mounts.c

.PHONY: all test test-browser test-browser-flow test-proxy-real test-core
all: $(BUILD_DIR)/okdisk-client

$(CLIENT_BUILD)/filesystem.o: client/filesystem.m client/filesystem.h client/client.mk
	mkdir -p "$(@D)"
	$(CC) $(CPPFLAGS) $(CFLAGS) -fobjc-arc -mmacosx-version-min=11.0 -Wall -Wextra -Werror -c $< -o "$@"

$(BUILD_DIR)/okdisk-client: $(CLIENT_SOURCES) client/client.h client/volume.h $(FSKIT_SOURCE_DIR)/session.h $(CLIENT_BUILD)/filesystem.o $(CLIENT_BUILD)/web_assets.h client/client.mk
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CLIENT_FLAGS) -mmacosx-version-min=11.0 -I"$(CLIENT_BUILD)" -I"$(FSKIT_SOURCE_DIR)" $(CLIENT_SOURCES) $(CLIENT_BUILD)/filesystem.o $(LDFLAGS) $(CLIENT_FRAMEWORKS) -o "$@"

$(BUILD_DIR)/okdisk-test-mount-table: client/tests/mount_table.c client/volume.h $(CLIENT_BUILD)/filesystem.o
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CLIENT_FLAGS) -Werror $< $(CLIENT_BUILD)/filesystem.o $(LDFLAGS) $(CLIENT_FRAMEWORKS) -o "$@"

.PHONY: test-mount-table
test-mount-table: $(BUILD_DIR)/okdisk-test-mount-table
	"$<"

$(CLIENT_BUILD)/index.html: client/index.html $(ADMIN_STATIC)/index.html client/render-html.awk
	mkdir -p "$(@D)"
	awk -f client/render-html.awk $(ADMIN_STATIC)/index.html client/index.html > "$@.tmp"
	mv "$@.tmp" "$@"

$(CLIENT_BUILD)/app.js: $(ADMIN_STATIC)/browser.js client/app.js
	mkdir -p "$(@D)"
	cat $^ > "$@.tmp"
	mv "$@.tmp" "$@"

$(CLIENT_BUILD)/web_assets.h: $(CLIENT_BUILD)/index.html $(CLIENT_BUILD)/app.js $(WEB_THEME) client/embed.sh
	/bin/sh client/embed.sh "$(CLIENT_BUILD)/index.html" "$(CLIENT_BUILD)/app.js" "$(WEB_THEME)" > "$@.tmp"
	mv "$@.tmp" "$@"

test: $(BUILD_DIR)/okdisk-client
	python3 client/tests/test_client.py $(BUILD_DIR)/okdisk-client
	python3 client/tests/test_proxy.py $(BUILD_DIR)/okdisk-client

# Both integration suites use a scratch daemon with this build of the core.
test-core:
	$(MAKE) -f linux/core.mk BUILD="$(BUILD_DIR)" core

test-proxy-real: $(BUILD_DIR)/okdisk-client test-core
	python3 client/tests/test_proxy.py $(BUILD_DIR)/okdisk-client --core $(BUILD_DIR)/okdiskctl

$(BUILD_DIR)/okdisk-settings-webkit: client/tests/settings_webkit.m
	mkdir -p $(@D)
	xcrun clang -Wall -Wextra -fobjc-arc -framework AppKit -framework WebKit $< -o $@

test-browser: $(BUILD_DIR)/okdisk-client $(BUILD_DIR)/okdisk-settings-webkit
	OKDISK_TEST_WEBKIT="$(abspath $(BUILD_DIR)/okdisk-settings-webkit)" python3 client/tests/test_client.py $(BUILD_DIR)/okdisk-client ClientTest.test_browser_settings_save

$(BUILD_DIR)/okdisk-browser-webkit: client/tests/browser_webkit.m
	mkdir -p "$(@D)"
	xcrun clang -Wall -Wextra -fobjc-arc -framework AppKit -framework WebKit $< -o $@

test-browser-flow: $(BUILD_DIR)/okdisk-client $(BUILD_DIR)/okdisk-browser-webkit test-core
	python3 -I client/tests/test_browser_flow.py "$(BUILD_DIR)/okdisk-client" "$(BUILD_DIR)/okdisk-browser-webkit" "$(BUILD_DIR)/okdiskctl"

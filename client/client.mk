# Standalone macOS client. Invoke from the repository root.
.DEFAULT_GOAL := all
CC ?= cc
CFLAGS ?= -O2 -g
CLIENT_FLAGS := -std=c11 -Wall -Wextra -Wpedantic -D_DARWIN_C_SOURCE
BUILD_DIR ?= build
CLIENT_BUILD := $(BUILD_DIR)/client-obj
WEB_THEME := linux/service/okdisk_service/static/app.css
CLIENT_SOURCES := client/main.c client/http.c client/mounts.c

.PHONY: all test test-browser test-proxy-real
all: $(BUILD_DIR)/okdisk-client

$(BUILD_DIR)/okdisk-client: $(CLIENT_SOURCES) client/client.h $(CLIENT_BUILD)/web_assets.h client/client.mk
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CLIENT_FLAGS) -I$(CLIENT_BUILD) $(CLIENT_SOURCES) $(LDFLAGS) -o $@

$(CLIENT_BUILD)/web_assets.h: client/index.html client/app.js $(WEB_THEME) client/embed.sh
	mkdir -p $(CLIENT_BUILD)
	/bin/sh client/embed.sh $(WEB_THEME) > $@.tmp
	mv $@.tmp $@

test: $(BUILD_DIR)/okdisk-client
	python3 client/tests/test_client.py $(BUILD_DIR)/okdisk-client
	python3 client/tests/test_proxy.py $(BUILD_DIR)/okdisk-client

# Use the real daemon/core, but never the installed service or its state.
test-proxy-real: $(BUILD_DIR)/okdisk-client
	$(MAKE) -f linux/core.mk BUILD_DIR=$(BUILD_DIR) core
	python3 client/tests/test_proxy.py $(BUILD_DIR)/okdisk-client --core $(BUILD_DIR)/okdiskctl

$(BUILD_DIR)/okdisk-settings-webkit: client/tests/settings_webkit.m
	mkdir -p $(@D)
	xcrun clang -Wall -Wextra -fobjc-arc -framework AppKit -framework WebKit $< -o $@

test-browser: $(BUILD_DIR)/okdisk-client $(BUILD_DIR)/okdisk-settings-webkit
	OKDISK_TEST_WEBKIT="$(abspath $(BUILD_DIR)/okdisk-settings-webkit)" python3 client/tests/test_client.py $(BUILD_DIR)/okdisk-client ClientTest.test_browser_settings_save

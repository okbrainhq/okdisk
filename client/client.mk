# Standalone macOS client. Invoke from the repository root.
.DEFAULT_GOAL := all
CC ?= cc
CFLAGS ?= -O2 -g
CLIENT_FLAGS := -std=c11 -Wall -Wextra -Wpedantic -D_DARWIN_C_SOURCE
BUILD_DIR ?= build
CLIENT_BUILD := $(BUILD_DIR)/client-obj
ADMIN_STATIC := linux/server/static
WEB_THEME := $(ADMIN_STATIC)/app.css
CLIENT_SOURCES := client/main.c client/http.c

GO ?= $(shell command -v go 2>/dev/null || \
        for p in /opt/homebrew/bin/go /usr/local/go/bin/go /usr/local/bin/go; do \
          if [ -x "$$p" ]; then printf '%s\n' "$$p"; break; fi; \
        done)

.PHONY: all test test-browser test-browser-flow test-proxy-real test-core
all: $(BUILD_DIR)/okdisk-client

$(BUILD_DIR)/okdisk-client: $(CLIENT_SOURCES) client/client.h $(CLIENT_BUILD)/web_assets.h client/client.mk
	$(CC) $(CPPFLAGS) $(CFLAGS) $(CLIENT_FLAGS) -mmacosx-version-min=11.0 -I"$(CLIENT_BUILD)" $(CLIENT_SOURCES) $(LDFLAGS) -o "$@"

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
	@test -n "$(GO)" || { echo "Go compiler not found (set GO=/path/to/go or install Go 1.22+)" >&2; exit 1; }
	CGO_ENABLED=0 \
	OKDISK_TEST_CLIENT="$(abspath $(BUILD_DIR)/okdisk-client)" \
	"$(GO)" test -C client/tests -v -count=1 -run '^(TestClient|TestProxy)'

# Both integration suites use a scratch daemon with this build of the core.
test-core:
	$(MAKE) -f linux/core.mk BUILD="$(BUILD_DIR)" core

test-proxy-real: $(BUILD_DIR)/okdisk-client test-core
	@test -n "$(GO)" || { echo "Go compiler not found (set GO=/path/to/go or install Go 1.22+)" >&2; exit 1; }
	$(MAKE) -f linux/server.mk BUILD="$(BUILD_DIR)" okdiskd
	CGO_ENABLED=0 \
	OKDISK_TEST_CLIENT="$(abspath $(BUILD_DIR)/okdisk-client)" \
	OKDISK_TEST_CORE="$(abspath $(BUILD_DIR)/okdiskctl)" \
	OKDISK_TEST_DAEMON="$(abspath $(BUILD_DIR)/okdiskd)" \
	"$(GO)" test -C client/tests -v -count=1 -run '^TestRealProxy'

$(BUILD_DIR)/okdisk-settings-webkit: client/tests/settings_webkit.m
	mkdir -p $(@D)
	xcrun clang -Wall -Wextra -fobjc-arc -framework AppKit -framework WebKit $< -o $@

test-browser: $(BUILD_DIR)/okdisk-client $(BUILD_DIR)/okdisk-settings-webkit
	@test -n "$(GO)" || { echo "Go compiler not found (set GO=/path/to/go or install Go 1.22+)" >&2; exit 1; }
	CGO_ENABLED=0 \
	OKDISK_TEST_CLIENT="$(abspath $(BUILD_DIR)/okdisk-client)" \
	OKDISK_TEST_WEBKIT="$(abspath $(BUILD_DIR)/okdisk-settings-webkit)" \
	"$(GO)" test -C client/tests -v -count=1 -run '^TestClientBrowserSettingsSave$$'

$(BUILD_DIR)/okdisk-browser-webkit: client/tests/browser_webkit.m
	mkdir -p "$(@D)"
	xcrun clang -Wall -Wextra -fobjc-arc -framework AppKit -framework WebKit $< -o $@

test-browser-flow: $(BUILD_DIR)/okdisk-client $(BUILD_DIR)/okdisk-browser-webkit
	@test -n "$(GO)" || { echo "Go compiler not found (set GO=/path/to/go or install Go 1.22+)" >&2; exit 1; }
	$(MAKE) -f linux/server.mk BUILD="$(BUILD_DIR)" okdiskd
	CGO_ENABLED=0 \
	OKDISK_TEST_CLIENT="$(abspath $(BUILD_DIR)/okdisk-client)" \
	OKDISK_TEST_BROWSER_WEBKIT="$(abspath $(BUILD_DIR)/okdisk-browser-webkit)" \
	OKDISK_TEST_CORE="$(abspath $(BUILD_DIR)/okdiskctl)" \
	OKDISK_TEST_DAEMON="$(abspath $(BUILD_DIR)/okdiskd)" \
	"$(GO)" test -C client/tests -v -count=1 -run '^TestBrowserFlow'

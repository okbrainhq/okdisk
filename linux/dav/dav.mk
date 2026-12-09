# Invoked from repository root; builds the Go WebDAV server linked against libokdisk.a.
include linux/core.mk

GO_MOD_DIR := linux
DAV_SRC := $(wildcard linux/dav/*.go linux/dav/*.c linux/dav/*.h linux/cmd/okdisk-dav/*.go) linux/go.mod
GO ?= $(shell command -v go 2>/dev/null || \
        for p in /opt/homebrew/bin/go /usr/local/go/bin/go /usr/local/bin/go \
          "$$HOME/.local/go/bin/go" "$$HOME/.local/bin/go"; do \
          if [ -x "$$p" ]; then printf '%s\n' "$$p"; break; fi; \
        done)

DAV_CGO_CPPFLAGS := $(CORE_PLATFORM_FLAGS) -I$(abspath linux/core) -I$(abspath linux/include)
DAV_CGO_LDFLAGS  := $(abspath $(BUILD))/libokdisk.a $(LDLIBS_CORE)

.PHONY: native-dav native-dav-test
native-dav: core $(BUILD)/okdisk-dav

$(BUILD)/okdisk-dav: $(DAV_SRC) $(BUILD)/libokdisk.a
	@test -n "$(GO)" || { echo "Go compiler not found (set GO=/path/to/go or install Go 1.22+)" >&2; exit 1; }
	@mkdir -p "$(BUILD)"
	CGO_ENABLED=1 \
	CGO_CPPFLAGS="$(DAV_CGO_CPPFLAGS)" \
	CGO_LDFLAGS="$(DAV_CGO_LDFLAGS)" \
	"$(GO)" build -C "$(GO_MOD_DIR)" -o "$(abspath $(BUILD))/okdisk-dav" ./cmd/okdisk-dav

native-dav-test: core $(BUILD)/okdisk-dav
	@test -n "$(GO)" || { echo "Go compiler not found" >&2; exit 1; }
	CGO_ENABLED=1 \
	CGO_CPPFLAGS="$(DAV_CGO_CPPFLAGS)" \
	CGO_LDFLAGS="$(DAV_CGO_LDFLAGS)" \
	OKDISK_TEST_CLI="$(abspath $(BUILD))/okdiskctl" \
	OKDISK_TEST_DAV="$(abspath $(BUILD))/okdisk-dav" \
	"$(GO)" test -C "$(GO_MOD_DIR)" -v -count=1 ./dav

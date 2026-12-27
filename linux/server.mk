# Invoked from repository root; builds the Go server daemon (okdiskd) and standalone WebDAV binary (okdisk-dav).
include linux/core.mk

GO_MOD_DIR := linux
# linux/pool is pure Go (no cgo). It is listed for both binaries so they rebuild once they import it.
BRIDGE_SRC := $(wildcard linux/bridge/*.go linux/bridge/*.c linux/bridge/*.h)
POOL_SRC   := $(wildcard linux/pool/*.go)
SERVER_SRC := $(wildcard linux/server/*.go linux/server/static/* linux/server/static/vendor/okcore/* \
              linux/cmd/okdiskd/*.go linux/dav/*.go linux/dav/*.c linux/dav/*.h) \
              $(BRIDGE_SRC) $(POOL_SRC) linux/go.mod
DAV_SRC    := $(wildcard linux/dav/*.go linux/dav/*.c linux/dav/*.h linux/cmd/okdisk-dav/*.go) \
              $(BRIDGE_SRC) $(POOL_SRC) linux/go.mod

GO ?= $(shell command -v go 2>/dev/null || \
        for p in /opt/homebrew/bin/go /usr/local/go/bin/go /usr/local/bin/go \
          "$$HOME/.local/go/bin/go" "$$HOME/.local/bin/go"; do \
          if [ -x "$$p" ]; then printf '%s\n' "$$p"; break; fi; \
        done)

GO_CGO_CPPFLAGS := $(CORE_CGO_CPPFLAGS) -I$(abspath linux/bridge)
GO_CGO_LDFLAGS  := $(abspath $(BUILD))/libokdisk.a $(LDLIBS_CORE)

.PHONY: server okdiskd okdisk-dav server-test
server: core $(BUILD)/okdiskd $(BUILD)/okdisk-dav
okdiskd: core $(BUILD)/okdiskd
okdisk-dav: core $(BUILD)/okdisk-dav

$(BUILD)/okdiskd: $(SERVER_SRC) $(BUILD)/libokdisk.a
	@test -n "$(GO)" || { echo "Go compiler not found (set GO=/path/to/go or install Go 1.22+)" >&2; exit 1; }
	@mkdir -p "$(BUILD)"
	GOPROXY=off GOTOOLCHAIN=local \
	CGO_ENABLED=1 \
	CGO_CPPFLAGS="$(GO_CGO_CPPFLAGS)" \
	CGO_LDFLAGS="$(GO_CGO_LDFLAGS)" \
	"$(GO)" build -C "$(GO_MOD_DIR)" -o "$(abspath $(BUILD))/okdiskd" ./cmd/okdiskd
	@if [ "$$(uname -s)" = Darwin ]; then \
	  otool -L "$(BUILD)/okdiskd" | awk 'NR > 1 && $$1 !~ /^\/usr\/lib\// && $$1 !~ /^\/System\/Library\// { print "Non-system dylib:", $$1 > "/dev/stderr"; bad = 1 } END { exit bad }'; \
	fi

$(BUILD)/okdisk-dav: $(DAV_SRC) $(BUILD)/libokdisk.a
	@test -n "$(GO)" || { echo "Go compiler not found (set GO=/path/to/go or install Go 1.22+)" >&2; exit 1; }
	@mkdir -p "$(BUILD)"
	GOPROXY=off GOTOOLCHAIN=local \
	CGO_ENABLED=1 \
	CGO_CPPFLAGS="$(GO_CGO_CPPFLAGS)" \
	CGO_LDFLAGS="$(GO_CGO_LDFLAGS)" \
	"$(GO)" build -C "$(GO_MOD_DIR)" -o "$(abspath $(BUILD))/okdisk-dav" ./cmd/okdisk-dav
	@if [ "$$(uname -s)" = Darwin ]; then \
	  otool -L "$(BUILD)/okdisk-dav" | awk 'NR > 1 && $$1 !~ /^\/usr\/lib\// && $$1 !~ /^\/System\/Library\// { print "Non-system dylib:", $$1 > "/dev/stderr"; bad = 1 } END { exit bad }'; \
	fi

server-test: server
	@test -n "$(GO)" || { echo "Go compiler not found" >&2; exit 1; }
	GOPROXY=off GOTOOLCHAIN=local \
	CGO_ENABLED=1 \
	CGO_CPPFLAGS="$(GO_CGO_CPPFLAGS)" \
	CGO_LDFLAGS="$(GO_CGO_LDFLAGS)" \
	OKDISK_TEST_CLI="$(abspath $(BUILD))/okdiskctl" \
	OKDISK_TEST_DAV="$(abspath $(BUILD))/okdisk-dav" \
	"$(GO)" test -C "$(GO_MOD_DIR)" -v -count=1 ./bridge ./pool ./server ./dav

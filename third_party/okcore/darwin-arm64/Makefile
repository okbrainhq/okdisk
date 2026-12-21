# OkCore SDK: builds and runs examples/hello using only files in this directory.
#   make | make run [PORT=N] | make verify | make fetch DEST=/abs/dir | make clean
# lib/ and bin/ are native to HOST; HOST_CHECK=0 skips that check.
CFLAGS   ?= -O2
OK_CFLAGS = -std=c11 -D_POSIX_C_SOURCE=200809L -pthread -Iinclude -Ibuild -Wall -Wextra -Wpedantic
EX        = examples/hello
ASSETS    = /index.html=$(EX)/index.html /app.js=$(EX)/app.js /app.css=$(EX)/app.css \
            /ok/ok.css=web/ok.css /ok/ok.js=web/ok.js
INPUTS    = bin/ok-embed lib/libokcore.a $(sort $(wildcard include/ok/*.h web/* $(EX)/*))
FLAGS     = $(CC) $(OK_CFLAGS) $(CPPFLAGS) $(CFLAGS) $(LDFLAGS) $(LDLIBS)
sq        = '$(subst ','\'',$(1))'

all: build/hello

# Rewritten only when compiler/flags or input contents change (old mtimes count).
build/inputs.stamp: FORCE
	@h=$$(cat HOST) u=$$(uname -sm); [ "$$h" = "$$u" ] || [ "$(HOST_CHECK)" = 0 ] || \
	  { echo "ok-sdk: this SDK is built for $$h, not $$u (HOST_CHECK=0 to try anyway)" >&2; exit 1; }
	@mkdir -p build; t=$@.tmp.$$$$; { printf '%s\n' $(call sq,$(FLAGS)) && cksum $(INPUTS); } > $$t || \
	  { rm -f $$t; exit 1; }; if cmp -s $$t $@; then rm -f $$t; else mv -f $$t $@; fi

build/assets.h: build/inputs.stamp
	bin/ok-embed $(ASSETS) > $@.tmp.$$$$ || { rm -f $@.tmp.$$$$; exit 1; }; mv -f $@.tmp.$$$$ $@

build/hello: build/assets.h build/inputs.stamp
	$(CC) $(OK_CFLAGS) $(CPPFLAGS) $(CFLAGS) $(LDFLAGS) -o $@ $(wildcard $(EX)/*.c) lib/libokcore.a $(LDLIBS)

run: build/hello
	build/hello $(if $(PORT),--port $(PORT))

verify:
	@sh bin/ok-sdk verify .

# The embeddable HTTP files (include/ok/http.h + src/ok_web.c + src/ok_http_head.h + LICENSE)
# for projects that own their event loop; DEST must be absolute.
vendor-http:
	@case $(call sq,$(DEST)) in /*) ;; *) echo "usage: make vendor-http DEST=/absolute/dir" >&2; exit 2;; esac
	@sh bin/ok-sdk vendor-http . $(call sq,$(DEST))

# DEST must be absolute: `make -C sdk` runs from the SDK directory.
fetch:
	@case $(call sq,$(DEST)) in /*) ;; *) echo "usage: make fetch DEST=/absolute/dir" >&2; exit 2;; esac
	@sh bin/ok-sdk fetch . $(call sq,$(DEST))

clean:
	rm -rf build

FORCE:
.PHONY: all run verify vendor-http fetch clean FORCE
.DELETE_ON_ERROR:

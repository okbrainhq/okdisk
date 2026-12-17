#!/bin/sh
# OkCore SDK helper. In the repo it stages the SDK; inside the SDK it ships as
# bin/ok-sdk for integrity checks and offline copies.
#   sh tools/sdk.sh stage OUT VERSION  (repo root, via `make sdk`); VERSION must
#                                      equal OK_VERSION in include/ok/ok.h
#   sh bin/ok-sdk verify [DIR]         DIR/SHA256SUMS must list exactly DIR's files,
#                                      including every REQUIRED file below
#   sh bin/ok-sdk fetch SRC DEST       copy a local SDK dir (offline) and verify it;
#                                      never overwrites DEST
set -eu

if command -v sha256sum >/dev/null 2>&1; then HASH=sha256sum
elif command -v shasum >/dev/null 2>&1; then HASH="shasum -a 256"
elif command -v sha256 >/dev/null 2>&1; then HASH="sha256 -r"
else echo "ok-sdk: need sha256sum, shasum or sha256" >&2; exit 2; fi

die() { echo "ok-sdk: $*" >&2; exit 1; }

# Files every SDK must contain (verify, and so stage and fetch, enforce this).
# Keep on one line: BSD awk rejects literal newlines inside -v strings.
REQUIRED="VERSION HOST LICENSE Makefile README.md bin/ok-embed bin/ok-sdk lib/libokcore.a \
include/ok/ok.h include/ok/jobs.h web/ok.css web/ok.js web/live.js web/live.css"

sums() { # dir out -> "hash  path" for every file except SHA256SUMS and build/
  # Fails (instead of silently omitting) on unreadable or non-regular files.
  odd=$(cd "$1" && find . -path ./build -prune -o ! -type d ! -type f -print) || return 1
  [ -z "$odd" ] || { echo "ok-sdk: $1: not a regular file: $odd" >&2; return 1; }
  (cd "$1" && find . -path ./build -prune -o -type f ! -path ./SHA256SUMS -exec $HASH {} +) > "$2.raw" &&
    awk '{ h = $1; p = $0; sub(/^[^ ]+ [ *]?/, "", p); sub(/^\.\//, "", p); print h "  " p }' "$2.raw" |
    LC_ALL=C sort -k2 > "$2" && rm -f "$2.raw"
}

verify() {
  d=${1:-.}
  [ -f "$d/SHA256SUMS" ] || die "$d: missing SHA256SUMS"
  [ -f "$d/VERSION" ] || die "$d: missing VERSION"
  lost=$(awk -v req="$REQUIRED" 'BEGIN { n = split(req, r, /[ \n]+/) } { have[$2] = 1 }
    END { for (i = 1; i <= n; i++) if (r[i] != "" && !(r[i] in have)) print "  required: " r[i] }' "$d/SHA256SUMS")
  [ -z "$lost" ] || { printf '%s\n' "$lost" >&2; die "$d: SHA256SUMS lacks required SDK files"; }
  vt=$(mktemp "${TMPDIR:-/tmp}/oksdk.XXXXXX")
  sums "$d" "$vt" || { rm -f "$vt" "$vt.raw"; die "$d: cannot hash files"; }
  if cmp -s "$vt" "$d/SHA256SUMS"; then rm -f "$vt"; echo "ok-sdk: $d verified (version $(cat "$d/VERSION"))"; return 0; fi
  awk 'NR == FNR { want[$2] = $1; next } { have[$2] = $1 }
    END { for (p in want) if (!(p in have)) print "  missing: " p; else if (want[p] != have[p]) print "  modified: " p
          for (p in have) if (!(p in want)) print "  unlisted: " p }' "$d/SHA256SUMS" "$vt" >&2
  rm -f "$vt"; die "$d: does not match SHA256SUMS"
}

fetch() {
  [ $# -eq 2 ] || die "usage: ok-sdk fetch SRC DEST"
  src=$1 dest=${2%/}
  [ -n "$dest" ] || die "empty DEST"
  { [ -e "$dest" ] || [ -L "$dest" ]; } && die "$dest already exists"
  (verify "$src") >/dev/null || exit 1
  mkdir -p "$(dirname "$dest")" || die "cannot create parent of $dest"
  case "$(cd "$(dirname "$dest")" && pwd -P)/" in
    "$(cd "$src" && pwd -P)/"*) die "$dest is inside the SDK $src" ;;
  esac
  part="$dest.partial.$$"
  mkdir "$part" || die "cannot create $part"
  # Copy exactly the manifest (skips consumer build/ output and strays).
  { echo "x  SHA256SUMS"; cat "$src/SHA256SUMS"; } | while read -r _ p; do
    case $p in */*) mkdir -p "$part/${p%/*}";; esac
    cp "$src/$p" "$part/$p" || exit 1
  done || { rm -rf "$part"; die "copy failed"; }
  (verify "$part") >/dev/null || { rm -rf "$part"; die "copy did not verify"; }
  { [ -e "$dest" ] || [ -L "$dest" ]; } && { rm -rf "$part"; die "$dest appeared during fetch; not overwritten"; }
  mv "$part" "$dest" || { rm -rf "$part"; die "cannot rename $part to $dest"; }
  echo "ok-sdk: fetched $src -> $dest (version $(cat "$dest/VERSION"))"
}

stage() {
  [ $# -eq 2 ] || die "usage: sdk.sh stage OUT VERSION"
  out=$1 version=$2 t="$1.tmp.$$"
  hv=$(sed -n 's/^#define OK_VERSION "\([^"]*\)".*/\1/p' include/ok/ok.h)
  [ -n "$hv" ] || die "no #define OK_VERSION \"x.y.z\" in include/ok/ok.h"
  [ "$version" = "$hv" ] || die "VERSION=$version does not match OK_VERSION $hv in include/ok/ok.h"
  trap 'rm -rf "$t" "$t.sums" "$t.sums.raw"' EXIT; trap 'exit 130' INT TERM HUP
  mkdir -p "$t/include/ok" "$t/lib" "$t/bin" "$t/web" "$t/examples/hello"
  cp include/ok/*.h "$t/include/ok/"
  cp build/libokcore.a "$t/lib/"
  cp build/ok-embed "$t/bin/"
  cp tools/sdk.sh "$t/bin/ok-sdk"
  cp tools/ok-compare.mjs "$t/bin/ok-compare.mjs"
  for f in web/* examples/hello/*; do [ -f "$f" ] && cp "$f" "$t/$f"; done
  cp LICENSE "$t/"
  echo "$version" > "$t/VERSION"
  uname -sm > "$t/HOST"
  sdk_makefile > "$t/Makefile"
  sdk_readme "$version" > "$t/README.md"
  find "$t" -type f -exec chmod 644 {} +
  chmod 755 "$t/bin/ok-embed" "$t/bin/ok-sdk"
  sums "$t" "$t.sums" && mv "$t.sums" "$t/SHA256SUMS"
  verify "$t" >/dev/null
  rm -rf "$out"; mv "$t" "$out"; trap - EXIT
  echo "ok-sdk: staged $out (version $version, $(wc -l < "$out/SHA256SUMS" | tr -d ' ') files)"
}

sdk_makefile() { cat <<'EOF'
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

# DEST must be absolute: `make -C sdk` runs from the SDK directory.
fetch:
	@case $(call sq,$(DEST)) in /*) ;; *) echo "usage: make fetch DEST=/absolute/dir" >&2; exit 2;; esac
	@sh bin/ok-sdk fetch . $(call sq,$(DEST))

clean:
	rm -rf build

FORCE:
.PHONY: all run verify fetch clean FORCE
.DELETE_ON_ERROR:
EOF
}

sdk_readme() { cat <<EOF
# OkCore SDK $1

Self-contained, offline. Built for one host (lib/ and bin/ are native binaries).

    make              # build build/hello from examples/hello using only this dir
    make run PORT=8080
    make verify       # check SHA256SUMS against every file (build/ excluded)
    make fetch DEST=/path/to/vendor/okcore-sdk   # verified offline copy (absolute DEST)

Built for host: $(uname -sm) (see HOST; \`make HOST_CHECK=0\` skips the check).

Your own app: compile with
\`-std=c11 -D_POSIX_C_SOURCE=200809L -I<sdk>/include\` and link \`<sdk>/lib/libokcore.a\`.
Embed web assets with \`<sdk>/bin/ok-embed /path=file ... > assets.h\`.

Layout: include/ok/*.h (ok.h, jobs.h), lib/libokcore.a, bin/ok-embed, bin/ok-sdk,
bin/ok-compare.mjs, web/ (ok.css, ok.js; opt-in live.js, live.css), examples/hello/,
Makefile, LICENSE, VERSION, HOST, SHA256SUMS.
EOF
}

cmd=${1:-}; [ $# -gt 0 ] && shift
case $cmd in
  stage) stage "$@" ;;
  verify) verify "${1:-.}" ;;
  fetch) fetch "$@" ;;
  *) echo "usage: ok-sdk verify [DIR] | ok-sdk fetch SRC DEST | sdk.sh stage OUT VERSION" >&2; exit 2 ;;
esac

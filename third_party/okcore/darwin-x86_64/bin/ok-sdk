#!/bin/sh
# OkCore SDK helper. In the repo it stages the SDK; inside the SDK it ships as
# bin/ok-sdk for integrity checks and offline copies.
#   sh tools/sdk.sh stage OUT VERSION  (repo root, via `make sdk`); VERSION must
#                                      equal OK_VERSION in include/ok/ok.h
#   sh bin/ok-sdk verify [DIR]         DIR/SHA256SUMS must list exactly DIR's files,
#                                      including every REQUIRED file below
#   sh bin/ok-sdk fetch SRC DEST       copy a local SDK dir (offline) and verify it;
#                                      never overwrites DEST
#   sh bin/ok-sdk vendor-http SRC DEST copy the embeddable HTTP files (include/ok/http.h,
#                                      src/ok_web.c, src/ok_http_head.h) + LICENSE from a
#                                      repo or SDK dir into DEST with VERSION and SHA256SUMS;
#                                      refuses to overwrite locally edited copies (FORCE=1)
#   sh bin/ok-sdk vendor-check DIR     check a vendored copy against its SHA256SUMS
set -eu

if command -v sha256sum >/dev/null 2>&1; then HASH=sha256sum
elif command -v shasum >/dev/null 2>&1; then HASH="shasum -a 256"
elif command -v sha256 >/dev/null 2>&1; then HASH="sha256 -r"
else echo "ok-sdk: need sha256sum, shasum or sha256" >&2; exit 2; fi

die() { echo "ok-sdk: $*" >&2; exit 1; }

# Files every SDK must contain (verify, and so stage and fetch, enforce this).
# Keep on one line: BSD awk rejects literal newlines inside -v strings.
REQUIRED="VERSION HOST LICENSE Makefile README.md bin/ok-embed bin/ok-sdk lib/libokcore.a \
include/ok/ok.h include/ok/jobs.h include/ok/http.h src/ok_web.c src/ok_http_head.h web/ok.css web/ok.js web/live.js web/live.css"
# The embeddable HTTP subset (docs/http.md): everything a vendoring project needs.
VENDOR_FILES="include/ok/http.h src/ok_web.c src/ok_http_head.h LICENSE"
# Pre-shared-parser vendored layout accepted by vendor-http for clean upgrades.
VENDOR_FILES_LEGACY="include/ok/http.h src/ok_web.c LICENSE"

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

# A vendored copy's SHA256SUMS is exactly one "<64 lowercase hex>  path" line per
# entry in files (default VENDOR_FILES), in that order, then VERSION: nothing
# missing, extra or reordered.
vendor_manifest_ok() { # file [files]
  [ ! -L "$1" ] && [ -f "$1" ] || return 1
  awk -v want="${2:-$VENDOR_FILES} VERSION" 'BEGIN { n = split(want, w, / +/) }
    { if (NR > n || NF != 2 || length($1) != 64 || $1 !~ /^[0-9a-f]+$/ || $2 != w[NR] || $0 != $1 "  " $2) bad = 1 }
    END { exit (bad || NR != n) }' "$1"
}

# Write the manifest of dir's vendored files to out. Fails (and leaves no out) if any
# file is missing, a symlink, or not hashable, or the result is not a complete manifest;
# the hashing runs into a file first so its status is not lost in a pipeline.
vendor_sums() { # dir out [files]
  vf=${3:-$VENDOR_FILES}
  rm -f "$2" "$2.raw"
  (cd "$1" && for f in $vf VERSION; do
     [ ! -L "$f" ] || { echo "ok-sdk: $1: not a regular file: $f" >&2; exit 1; }
     [ -f "$f" ] || { echo "ok-sdk: $1: missing $f" >&2; exit 1; }
     $HASH "$f" || exit 1
   done) > "$2.raw" &&
    awk '{ h = $1; p = $0; sub(/^[^ ]+ [ *]?/, "", p); print h "  " p }' "$2.raw" > "$2" &&
    vendor_manifest_ok "$2" "$vf" && rm -f "$2.raw" && return 0
  rm -f "$2" "$2.raw"; return 1
}

vendor_verify_set() { # dir files
  [ ! -L "$1/SHA256SUMS" ] && [ -f "$1/SHA256SUMS" ] && [ ! -L "$1/VERSION" ] && [ -f "$1/VERSION" ] || return 1
  vendor_manifest_ok "$1/SHA256SUMS" "$2" || return 1
  vt=$(mktemp "${TMPDIR:-/tmp}/okvendor.XXXXXX") || return 1
  if vendor_sums "$1" "$vt" "$2" && cmp -s "$vt" "$1/SHA256SUMS"; then
    rm -f "$vt"; return 0
  fi
  rm -f "$vt" "$vt.raw"; return 1
}

vendor_check() {
  d=${1:-.}
  [ ! -L "$d/SHA256SUMS" ] && [ -f "$d/SHA256SUMS" ] && [ ! -L "$d/VERSION" ] && [ -f "$d/VERSION" ] ||
    die "$d: not a vendored ok/http.h copy (no SHA256SUMS/VERSION)"
  vendor_manifest_ok "$d/SHA256SUMS" ||
    die "$d/SHA256SUMS is not a complete vendored manifest (want exactly: $VENDOR_FILES VERSION)"
  vt=$(mktemp "${TMPDIR:-/tmp}/okvendor.XXXXXX") || die "cannot create a temporary file"
  if vendor_sums "$d" "$vt" && cmp -s "$vt" "$d/SHA256SUMS"; then
    rm -f "$vt"; echo "ok-sdk: $d vendored ok/http.h $(cat "$d/VERSION") verified"; return 0
  fi
  rm -f "$vt" "$vt.raw"; die "$d: vendored files do not match $d/SHA256SUMS (edited or missing)"
}

vendor_http() {
  [ $# -eq 2 ] || die "usage: ok-sdk vendor-http SRC DEST"
  src=$1 dest=${2%/}
  [ -n "$dest" ] || die "empty DEST"
  [ -d "$src" ] || die "$src is not a directory"
  # Anything that looks like an SDK must verify against its manifest; a missing
  # SHA256SUMS never demotes it to an unverified repo checkout.
  if [ -e "$src/bin/ok-sdk" ] || [ -e "$src/HOST" ] || [ -e "$src/lib/libokcore.a" ] || [ -e "$src/SHA256SUMS" ]; then
    [ -f "$src/SHA256SUMS" ] || die "$src: SDK without SHA256SUMS; refusing to vendor unverified files"
    (verify "$src") >/dev/null || exit 1
    sdk=1
  elif [ -f "$src/tools/sdk.sh" ]; then
    sdk=0
  else
    die "$src: neither an OkCore repo (tools/sdk.sh) nor an SDK (bin/ok-sdk + SHA256SUMS)"
  fi
  for f in $VENDOR_FILES; do [ -f "$src/$f" ] || die "$src: missing $f"; done
  v=$(sed -n 's/^#define OK_HTTP_VERSION "\([^"]*\)".*/\1/p' "$src/include/ok/http.h")
  [ -n "$v" ] || die "no #define OK_HTTP_VERSION in $src/include/ok/http.h"
  if [ -e "$dest" ]; then
    [ -d "$dest" ] || die "$dest is not a directory"
    [ "$(cd "$dest" && pwd -P)" != "$(cd "$src" && pwd -P)" ] || die "DEST is SRC"
    if [ "${FORCE:-0}" != 1 ]; then
      if [ -f "$dest/SHA256SUMS" ] || [ -L "$dest/SHA256SUMS" ]; then
        if (vendor_check "$dest") >/dev/null 2>&1; then
          :
        elif (vendor_verify_set "$dest" "$VENDOR_FILES_LEGACY") >/dev/null 2>&1; then
          for f in $VENDOR_FILES; do
            case " $VENDOR_FILES_LEGACY " in *" $f "*) continue ;; esac
            if [ -e "$dest/$f" ] || [ -L "$dest/$f" ]; then
              die "$dest/$f exists and is not in $dest/SHA256SUMS; FORCE=1 overwrites"
            fi
          done
        else
          die "$dest has local changes to the vendored files; FORCE=1 overwrites them"
        fi
      else
        for f in $VENDOR_FILES VERSION; do
          if [ -e "$dest/$f" ] || [ -L "$dest/$f" ]; then
            die "$dest/$f exists but $dest has no SHA256SUMS; FORCE=1 overwrites"
          fi
        done
      fi
    fi
  fi
  mkdir -p "$dest/include/ok" "$dest/src" || die "cannot create $dest"
  for f in $VENDOR_FILES; do
    cp "$src/$f" "$dest/$f.tmp.$$" && chmod 644 "$dest/$f.tmp.$$" && mv -f "$dest/$f.tmp.$$" "$dest/$f" ||
      { rm -f "$dest/$f.tmp.$$"; die "cannot copy $f"; }
  done
  echo "$v" > "$dest/VERSION.tmp.$$" && mv -f "$dest/VERSION.tmp.$$" "$dest/VERSION" || die "cannot write VERSION"
  vendor_sums "$dest" "$dest/SHA256SUMS.tmp.$$" || die "cannot hash the vendored files in $dest"
  # From an SDK, the copied bytes must be the ones its manifest vouches for.
  if [ $sdk = 1 ]; then
    off=$(awk -v want="$VENDOR_FILES" 'BEGIN { n = split(want, w, / +/); for (i = 1; i <= n; i++) need[w[i]] = 1 }
      NR == FNR { if ($2 in need) sdk[$2] = $1; next }
      ($2 in need) && sdk[$2] != $1 { print "  " $2 }' "$src/SHA256SUMS" "$dest/SHA256SUMS.tmp.$$")
    [ -z "$off" ] || { rm -f "$dest/SHA256SUMS.tmp.$$"; printf '%s\n' "$off" >&2; die "copied files differ from $src/SHA256SUMS"; }
  fi
  mv -f "$dest/SHA256SUMS.tmp.$$" "$dest/SHA256SUMS" || { rm -f "$dest/SHA256SUMS.tmp.$$"; die "cannot write SHA256SUMS"; }
  (vendor_check "$dest") >/dev/null || exit 1
  echo "ok-sdk: vendored ok/http.h $v ($VENDOR_FILES) -> $dest"
}

stage() {
  [ $# -eq 2 ] || die "usage: sdk.sh stage OUT VERSION"
  out=$1 version=$2 t="$1.tmp.$$"
  hv=$(sed -n 's/^#define OK_VERSION "\([^"]*\)".*/\1/p' include/ok/ok.h)
  [ -n "$hv" ] || die "no #define OK_VERSION \"x.y.z\" in include/ok/ok.h"
  [ "$version" = "$hv" ] || die "VERSION=$version does not match OK_VERSION $hv in include/ok/ok.h"
  trap 'rm -rf "$t" "$t.sums" "$t.sums.raw"' EXIT; trap 'exit 130' INT TERM HUP
  mkdir -p "$t/include/ok" "$t/lib" "$t/bin" "$t/web" "$t/examples/hello" "$t/src"
  cp include/ok/*.h "$t/include/ok/"
  cp src/ok_web.c src/ok_http_head.h "$t/src/"   # embeddable HTTP source + private head parser, for vendor-http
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

Own event loop? \`include/ok/http.h\` + \`src/ok_web.c\` (with private header
\`src/ok_http_head.h\`) are a self-contained sans-I/O HTTP framework (C11, no OS
headers, no threads): compile ok_web.c into your program, or copy them with
\`make vendor-http DEST=/abs/dir\`.

Production HTTP/1.1 front with a loopback relay? \`include/ok/front.h\` (in
lib/libokcore.a, link with -pthread); see docs/front.md in the OkCore repository.

Layout: include/ok/*.h (ok.h, jobs.h, http.h, front.h), src/ok_web.c, src/ok_http_head.h, lib/libokcore.a, bin/ok-embed, bin/ok-sdk,
bin/ok-compare.mjs, web/ (ok.css, ok.js; opt-in live.js, live.css), examples/hello/,
Makefile, LICENSE, VERSION, HOST, SHA256SUMS.
EOF
}

cmd=${1:-}; [ $# -gt 0 ] && shift
case $cmd in
  stage) stage "$@" ;;
  verify) verify "${1:-.}" ;;
  fetch) fetch "$@" ;;
  vendor-http) vendor_http "$@" ;;
  vendor-check) vendor_check "${1:-.}" ;;
  *) echo "usage: ok-sdk verify [DIR] | ok-sdk fetch SRC DEST | ok-sdk vendor-http SRC DEST | ok-sdk vendor-check DIR | sdk.sh stage OUT VERSION" >&2; exit 2 ;;
esac

#!/bin/sh
# Regenerate native/compat/net/golden.txt from the real Go code (needs Go, cgo, build/libokdisk.a:
# `make build-core`). Not part of run.sh: the C side is checked against the committed golden file,
# so the test itself needs no Go. Run from the repository root:  sh native/compat/net/golden.sh
set -eu
ROOT=$(pwd)
GO=${GO:-$(command -v go || echo "$HOME/.local/go/bin/go")}
[ -f "$ROOT/build/libokdisk.a" ] || { echo "golden.sh: build/libokdisk.a missing (make build-core)" >&2; exit 1; }
W="$ROOT/build/net-golden"
rm -rf "$W"
mkdir -p "$W"
cp native/compat/net/golden/main.go "$W/main.go"
cat > "$W/go.mod" <<EOF
module netgolden

go 1.22

require okdisk v0.0.0

replace okdisk => $ROOT/linux
EOF
cd "$W"
export CGO_ENABLED=1 GOFLAGS=-mod=mod GOTOOLCHAIN=local GOPROXY=off
export CGO_CPPFLAGS="-D_GNU_SOURCE -D_FILE_OFFSET_BITS=64 -I$ROOT/linux/core -I$ROOT/linux/include"
export CGO_LDFLAGS="$ROOT/build/libokdisk.a -lsqlite3"
"$GO" build -o "$W/gen" .
"$W/gen" < "$ROOT/native/compat/net/cases.txt" > "$ROOT/native/compat/net/golden.txt"
echo "golden.sh: wrote native/compat/net/golden.txt ($(wc -l < "$ROOT/native/compat/net/golden.txt") cases, $("$GO" version))"

#!/bin/sh
# Differential wire suite: production Go okdiskd vs build/okdisk-native (see README.md here).
#
#   sh native/compat/wire/run.sh [compat.py options]     # e.g. --compact build/compat.json -v
#
# Builds what is missing or stale first (COMPAT_BUILD=0 skips that):
#   make native                                  the C daemon, the C core and okdiskctl (no Go)
#   GOPROXY=off GOTOOLCHAIN=local make build-server   the Go reference, offline, local toolchain
# then runs the suite. Exit status: 0 = every case identical, 1 = differences (strict), 2 = setup.
set -eu
cd "$(dirname "$0")/../../.."
if [ "${COMPAT_BUILD:-1}" = 1 ]; then
  make native > build/compat-build.log 2>&1 || { tail -20 build/compat-build.log >&2; exit 2; }
  GOPROXY=off GOTOOLCHAIN=local GOFLAGS=-mod=readonly make build-server >> build/compat-build.log 2>&1 ||
    { tail -20 build/compat-build.log >&2; exit 2; }
fi
exec python3 -I native/compat/wire/compat.py "$@"

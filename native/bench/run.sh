#!/bin/sh
# Self-contained wrapper for native/bench/bench.py (OkDisk loopback & split-network benchmark).
#
# Supports explicit binary paths via CLI flags or environment variables:
#   OKDISK_GO_BIN=/abs/path/to/okdiskd
#   OKDISK_NATIVE_BIN=/abs/path/to/okdisk-native
#   OKDISK_CLI=/abs/path/to/okdiskctl
#
# Examples:
#   # Local loopback smoke:
#   sh native/bench/run.sh --go-bin /abs/okdiskd --native-bin /abs/okdisk-native --cli /abs/okdiskctl --verify-only
#   # Split server (Mac, explicit private IP + /32 Ubuntu client ACL):
#   sh native/bench/run.sh --mode server --bind-ip 192.168.1.10 --allow-client 192.168.1.20/32 \
#     --go-port 18081 --native-port 18082 --server-timeout 1800 \
#     --go-bin /abs/okdiskd --native-bin /abs/okdisk-native --cli /abs/okdiskctl
#   # Split client (Ubuntu, same bench.py):
#   python3 -I bench.py --mode client --host 192.168.1.10 --go-port 18081 --native-port 18082 --verify-only
set -eu

SCRIPT_DIR=$(cd "$(dirname "$0")" && pwd -P)
PYTHON_BIN=${PYTHON:-python3}

if ! command -v "$PYTHON_BIN" >/dev/null 2>&1; then
  echo "native/bench/run.sh: python3 is required (set PYTHON=... if installed elsewhere)" >&2
  exit 2
fi

exec "$PYTHON_BIN" -I "$SCRIPT_DIR/bench.py" "$@"

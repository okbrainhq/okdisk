#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

export CLANG_MODULE_CACHE_PATH="$ROOT/.build/clang-module-cache"
export SWIFTPM_HOME="$ROOT/.build/swiftpm-home"
mkdir -p "$CLANG_MODULE_CACHE_PATH" "$SWIFTPM_HOME"

# Extra flags for `swift run`/`swift build` (e.g. "--disable-sandbox" when SwiftPM's own sandbox is
# blocked inside another sandbox). Mirrors scripts/e2e-virtual-folders.sh.
: "${OKDISK_BUILD_FLAGS:=}"

# shellcheck disable=SC2086  # OKDISK_BUILD_FLAGS is intentionally word-split.
swift run $OKDISK_BUILD_FLAGS OKDiskCoreTests
# shellcheck disable=SC2086  # OKDISK_BUILD_FLAGS is intentionally word-split.
swift run $OKDISK_BUILD_FLAGS OKDiskE2ETests
./scripts/build.sh --dev

echo "All tests passed."

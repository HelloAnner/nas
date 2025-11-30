#!/usr/bin/env bash
set -euo pipefail

# Build cross-platform binaries into dist/
# Outputs:
#   dist/mac/nas        (darwin/arm64 by default)
#   dist/linux/nas      (linux/amd64)
#   dist/windows/nas.exe (windows/amd64)

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" &>/dev/null && pwd)"
cd "$SCRIPT_DIR"

APP_NAME="nas"
PKG="."

# Clean dist
rm -rf dist
mkdir -p dist/mac dist/linux dist/windows

# Allow override via env ARCH_DARWIN, ARCH_LINUX, ARCH_WINDOWS
ARCH_DARWIN="${ARCH_DARWIN:-arm64}"
ARCH_LINUX="${ARCH_LINUX:-amd64}"
ARCH_WINDOWS="${ARCH_WINDOWS:-amd64}"

echo "Building $APP_NAME for macOS (darwin/$ARCH_DARWIN) ..."
CGO_ENABLED=0 GOOS=darwin GOARCH="$ARCH_DARWIN" go build -o "dist/mac/${APP_NAME}" "$PKG"

echo "Building $APP_NAME for Linux (linux/$ARCH_LINUX) ..."
CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH_LINUX" go build -o "dist/linux/${APP_NAME}" "$PKG"

echo "Building $APP_NAME for Windows (windows/$ARCH_WINDOWS) ..."
CGO_ENABLED=0 GOOS=windows GOARCH="$ARCH_WINDOWS" go build -o "dist/windows/${APP_NAME}.exe" "$PKG"

echo "Done. Artifacts:"
find dist -type f -maxdepth 2 -print


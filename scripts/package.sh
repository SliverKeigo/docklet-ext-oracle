#!/bin/sh
# Builds the driver and lays it out as Docklet installs it:
#   dist/oracle/manifest.json + dist/oracle/docklet-driver-oracle(.exe)
# Optional arguments: GOOS GOARCH, else this machine.
set -eu
cd "$(dirname "$0")/.."
os="${1:-$(go env GOOS)}"
arch="${2:-$(go env GOARCH)}"
exe=docklet-driver-oracle
[ "$os" = windows ] && exe="$exe.exe"
rm -rf dist/oracle
mkdir -p dist/oracle
CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -ldflags="-s -w" -o "dist/oracle/$exe" .
cp manifest.json dist/oracle/
echo "$(pwd)/dist/oracle"

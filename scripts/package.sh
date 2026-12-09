#!/bin/sh
# Builds the driver and lays it out as Docklet installs it:
#   dist/oracle/manifest.json + dist/oracle/docklet-driver-oracle
# Install it in Docklet: 设置 → 驱动 → 从目录安装, with the path of dist/oracle.
# Optional arguments: GOOS GOARCH (as the release workflow builds), else this machine.
set -eu
cd "$(dirname "$0")/.."
rm -rf dist/oracle
mkdir -p dist/oracle
CGO_ENABLED=0 GOOS="${1:-$(go env GOOS)}" GOARCH="${2:-$(go env GOARCH)}" \
  go build -trimpath -ldflags="-s -w" -o dist/oracle/docklet-driver-oracle .
cp manifest.json dist/oracle/
echo "$(pwd)/dist/oracle"

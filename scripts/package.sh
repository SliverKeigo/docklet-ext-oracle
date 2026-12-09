#!/bin/sh
# Builds the driver and lays it out as Docklet installs it:
#   dist/oracle/manifest.json + dist/oracle/docklet-driver-oracle
# Install it in Docklet: 设置 → 驱动 → 从目录安装, with the path of dist/oracle.
# Optional argument: a Rust target triple (as the release workflow builds).
set -eu
cd "$(dirname "$0")/.."
if [ $# -gt 0 ]; then
  cargo build --release --locked --bin docklet-driver-oracle --target "$1"
  built="target/$1/release/docklet-driver-oracle"
else
  cargo build --release --bin docklet-driver-oracle
  built="target/release/docklet-driver-oracle"
fi
rm -rf dist/oracle
mkdir -p dist/oracle
cp manifest.json dist/oracle/
cp "$built" dist/oracle/
echo "$(pwd)/dist/oracle"

#!/bin/sh
# Builds the driver and lays it out as Docklet installs it:
#   dist/oracle/manifest.json + dist/oracle/docklet-driver-oracle
# Install it in Docklet: 设置 → 驱动 → 从目录安装, with the path of dist/oracle.
set -eu
cd "$(dirname "$0")/.."
cargo build --release --bin docklet-driver-oracle
rm -rf dist/oracle
mkdir -p dist/oracle
cp manifest.json dist/oracle/
cp target/release/docklet-driver-oracle dist/oracle/
echo "$(pwd)/dist/oracle"

#!/usr/bin/env bash
set -euo pipefail

# Build a release binary with the real TOML config embedded inside it.
# Usage: scripts/build.sh [config_path] [output_path]
# Default config: configs/pactum.toml (gitignored real config)
# Default output: bin/pactum
cfg="${1:-configs/pactum.toml}"
out="${2:-bin/pactum}"
if [[ ! -f "$cfg" ]]; then
  echo "missing config file: $cfg" >&2
  exit 1
fi
repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo_root"
embedded="internal/config/pactum.embedded.toml"
cleanup() { rm -f "$embedded"; }
trap cleanup EXIT
install -m 0600 "$cfg" "$embedded"
mkdir -p "$(dirname "$out")"
CGO_ENABLED=0 go build -tags embedconfig -trimpath -ldflags '-s -w' -o "$out" ./cmd/pactum
echo "built $out with embedded config ($cfg)"

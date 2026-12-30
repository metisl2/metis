#!/usr/bin/env bash
# Cargo can find a different plugin in CARGO_HOME/bin ahead of PATH.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
pin=$(cat "$root/tools/nextest.version")
binary="$root/.local/bin/cargo-nextest"
if [[ ! -e "$binary" ]]; then
  binary=$(type -P cargo-nextest || true)
fi
if [[ ! -x "$binary" ]] || ! output=$("$binary" nextest --version); then
  echo "Cannot run cargo-nextest $pin. Run make bootstrap-nextest." >&2
  exit 1
fi
read -r name version _ <<< "$output"
if [[ $name != cargo-nextest || $version != "$pin" ]]; then
  echo "Expected cargo-nextest $pin at $binary, got '$output'. Run make bootstrap-nextest." >&2
  exit 1
fi
if [[ ${1:-} != --check ]]; then
  exec "$binary" nextest "$@"
fi

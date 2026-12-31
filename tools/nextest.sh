#!/usr/bin/env bash
# Cargo can find a different plugin in CARGO_HOME/bin ahead of PATH.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
pin=$(cat "$root/tools/nextest.version")
bin="$root/.local/bin"
binary="$bin/cargo-nextest"
if [[ ${1:-} == --install ]]; then
  # Pin the upstream installer independently of the release it downloads.
  installer=b1635fea1258c2958c9ac8f557b18893a0b48b9d
  mkdir -p "$bin"
  stage=$(mktemp -d "$bin/.nextest.XXXXXX")
  trap 'rm -rf "$stage"' EXIT
  curl --proto '=https' -fsSL --retry 3 \
    "https://raw.githubusercontent.com/nextest-rs/release-meta/$installer/install.sh" > "$stage/install.sh"
  # Keep the installer's PATH hint for the temporary directory out of the output.
  PATH="$PATH:$stage" sh "$stage/install.sh" --version "$pin" --install-dir "$stage"
  binary="$stage/cargo-nextest"
elif [[ ! -e "$binary" ]]; then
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
case ${1:-} in
  --install)
    mv -f "$binary" "$bin/"
    echo "Installed $name $version at $bin/cargo-nextest"
    ;;
  --check) ;;
  *) exec "$binary" nextest "$@" ;;
esac

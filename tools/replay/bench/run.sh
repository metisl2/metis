#!/usr/bin/env bash
set -euo pipefail
bench=$(cd "$(dirname "$0")" && pwd)
cd "$bench/../../.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/replay"
cp -R crates Cargo.toml Cargo.lock rust-toolchain.toml "$work/replay"
for dir in spec genesis protocol; do ln -s "$PWD/$dir" "$work/replay"; done
cd "$work/replay"
case ${1:-} in
    sparse)
        rev=27bb5b7417ec6c6cee90bb6bbd707beb35a61c28
        mkdir "$work/upstream"
        curl -fsSL --retry 3 "https://codeload.github.com/paradigmxyz/reth/tar.gz/$rev" |
            tar -xz -C "$work/upstream" --strip-components=1
        ;;
    crypto|extended) ;;
    *) echo "usage: $0 crypto|extended|sparse" >&2; exit 2 ;;
esac
python3 "$bench/instrument.py" "$1"
python3 "$bench/measure.py" "$1"

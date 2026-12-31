#!/usr/bin/env bash
# Regenerate the bundled capture using archived L1 responses and the real Rust replay.
set -euo pipefail
cd "$(dirname "$0")/../.."
root=$PWD
mkdir -p build
offline=$(mktemp -d "$root/build/offline-capture.XXXXXX")
trap 'rm -rf "$offline"' EXIT
export offline
mkdir -p "$offline/source" "$offline/cargo/bin"
tar -xzf spec/testvectors/source-history.tar.gz -C "$offline/source"
echo '{"bn0":"offline0","bn1":"offline1","el0":"offline2","el1":"offline3"}' > "$offline/sources.json"

# Share downloaded crates only. Let real Cargo discover a conflicting plugin
# if the capture ever goes back to dispatching through "cargo nextest".
for sub in registry git; do
  cache="${CARGO_HOME:-$HOME/.cargo}/$sub"
  if [[ -d $cache ]]; then ln -s "$(cd "$cache" && pwd)" "$offline/cargo/$sub"; fi
done
export CARGO_HOME="$offline/cargo" CARGO_NET_OFFLINE=true METIS_REBUILD_GENESIS_FIXTURES=1
cat > "$CARGO_HOME/bin/cargo-nextest" <<'END'
#!/bin/sh
touch "$offline/wrong-plugin"
exit 73
END
chmod +x "$CARGO_HOME/bin/cargo-nextest"

# Supply just the two observations, the extension and the Beacon bid.
cat > "$offline/observations" <<'END'
#!/usr/bin/env bash
set -eu
while [[ $1 != --output ]]; do shift; done
dir=$2
mkdir -p "$dir"
if [[ $dir == */extended ]]; then
  cp "$offline/source/2.history.json" "$dir/000002.history.json"
elif [[ ! -e "$offline/first" ]]; then
  touch "$offline/first"
  cp "$offline/source/1.history.json" "$dir/000001.history.json"
  echo '{"Finality":1,"Observation":1}'
else
  cp "$offline/source/1.alternate.history.json" "$dir/000001.history.json"
  echo '{"Finality":1,"Observation":2}'
fi
END
chmod +x "$offline/observations"
go() {
  if [[ $1 == build && $4 == ./tools/devnet/l1-history ]]; then
    ln -s "$offline/observations" "$3"
  else
    command go "$@"
  fi
}
curl() {
  jq '{data:{message:{body:{signed_execution_payload_bid:{message:.}}}}}' "$offline/source/bid.json"
}
export -f go curl
(cd "$offline" && bash "$root/tools/l1/source-history.sh" "$offline" "$offline/result")
test ! -e "$offline/wrong-plugin"
cmp "$offline/result/head.json" "$offline/source/head.json"
for h in 1 2 3 4 5; do cmp "$offline/result/$h.ssz" "$offline/source/$h.ssz"; done
jq '{H,E,BlockID}' "$offline/result/head.json"

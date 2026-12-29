#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."
work=${METIS_BRIDGE_WORK:-build/bridge-devnet}
port=25110
site=http://127.0.0.1:$port
# The Docker project selects the persistent L1 volumes for this Genesis.
project=${COMPOSE_PROJECT_NAME:-metis-bridge-devnet-live}
if [[ -s "$work/compose-project" ]]; then
  project=$(<"$work/compose-project")
  if [[ -n ${COMPOSE_PROJECT_NAME:-} && $COMPOSE_PROJECT_NAME != "$project" ]]; then
    echo "Use Docker Compose project $project for $work" >&2
    exit 1
  fi
fi
export COMPOSE_PROJECT_NAME="$project" METIS_L1_DATA="$PWD/$work" METIS_L1_SOURCES="$PWD/$work/sources.json"
export AWS_ACCESS_KEY_ID=test AWS_SECRET_ACCESS_KEY=test AWS_DEFAULT_REGION=us-east-1
unset AWS_SESSION_TOKEN AWS_PROFILE
worker(){ node tools/devnet/bridge-process.mjs "$1" "$work" "${@:2}"; }
net(){ node tools/devnet/bridge-network.mjs "$work" "$@"; }
stop_workers(){
  local record name keep failed=0
  for record in "$work"/*.process.json; do
    [[ -f "$record" ]] || continue
    name=${record##*/}
    name=${name%.process.json}
    for keep in "$@"; do
      if [[ "$name" == "$keep" ]]; then continue 2; fi
    done
    worker stop "$name" || failed=1
  done
  return "$failed"
}
case "${1:-}" in
  fund) [[ -n ${2:-} ]] || { echo 'Pass ADDRESS=0x…' >&2; exit 2; }; net fund "$2"; exit ;;
  status)
    if [[ ! -s "$work/bridge.json" ]]; then echo "Bridge has not been deployed"; exit; fi
    if ! curl -fsS --max-time 2 "http://127.0.0.1:$(jq -r .AdminPort "$work/sequencer-a/network.json")/ready" >/dev/null 2>&1; then echo "Metis node stopped"; exit; fi
    net status "${2:-}"
    if [[ -f "$work/routes-ready" ]]; then echo "Bridge $site"; fi
    exit ;;
  down)
    [[ -d "$work" ]] || exit 0
    failed=0
    stop_workers || failed=1
    if [[ -d "$work/validator" ]]; then node tools/devnet/network.mjs stop --dir "$work" || failed=1; fi
    if docker container inspect "$project-origin" >/dev/null 2>&1; then docker stop -t 45 "$project-origin" >/dev/null || failed=1; fi
    if [[ -f "$work/routes-ready" ]]; then
      bash tools/devnet/bridge-beacon.sh capture "$work" || {
        echo "Could not verify shutdown. Check the Beacon nodes before restart." >&2
        failed=1
      }
    fi
    # Even an unreachable Beacon API must not leave the validators signing.
    docker compose -p "$project" -f tools/l1/compose.yaml --profile da stop
    exit "$failed" ;;
  up)
    if [[ -e "$work/wallet-imported" ]]; then
      echo "Use a new METIS_BRIDGE_WORK and Compose project for dual validators." >&2
      exit 1
    fi
    stop_workers site publish executor ;;
  *) echo 'usage: bridge.sh up|status|fund ADDRESS|down' >&2; exit 2 ;;
esac
mkdir -p "$work" "$work/site" "$work/window"
if [[ ! -s "$work/compose-project" ]]; then printf '%s\n' "$project" > "$work/compose-project"; fi
if [[ ! -f "$work/network/consensus/genesis.ssz" ]]; then
  generator=${ETHGEN:-.local/bin/ethgen}
  if [[ ! -x "$generator" && -z ${ETHGEN:-} ]]; then
    mkdir -p .local/bin; GOBIN="$PWD/.local/bin" go install github.com/islishude/eth-genesis-generator/cmd/ethgen@v0.0.3
  fi
  deployer_prefund=$(node tools/bridge/accounts.mjs deployer-prefund)
  "$generator" init --preset-base minimal --out "$work" --chain-id 754157 --validator-count 64 --fork gloas --execution-contracts system,utils --consensus-param SLOT_DURATION_MS=3000 --prefund "$deployer_prefund"
  "$generator" generate --config "$work/genesis.yaml" --out "$work/network"
  (umask 077; openssl rand -hex 32 > "$work/jwt")
fi
if [[ ! -s "$work/validator-keys.json" ]] || ! docker inspect "$project-"{el0,el1,bn0,bn1,prysm-validator,lighthouse-validator}"-1" 2>/dev/null |
  jq -e 'length == 6 and all(.[]; .State.Running)' >/dev/null; then
  if [[ -s "$work/validator-keys.json" ]]; then
    docker compose -p "$project" -f tools/l1/compose.yaml stop prysm-validator lighthouse-validator
  fi
  bash tools/l1/up.sh
fi
# A revalidated pre-shutdown tip alone does not show that validators resumed
# proposing. Both execution clients must have installed a new block.
if [[ -s "$work/beacon-revalidated.json" ]]; then
  trap 'docker compose -p "$project" -f tools/l1/compose.yaml stop prysm-validator lighthouse-validator' EXIT
  previous=$(jq -er '.envelope.signed_execution_payload_envelope.message.payload.block_number | tonumber' "$work/beacon-revalidated.json")
  deadline=$((SECONDS+120))
  for pair in el0 el1; do
    rpc=$(jq -er ".$pair" "$work/sources.json")
    until height=$(cast block-number --rpc-url "$rpc") && (( height > previous )); do
      ((SECONDS < deadline)) || { echo "$pair did not advance beyond Ethereum block $previous after restart" >&2; exit 1; }
      sleep 2
    done
  done
  bn0=$(jq -er .bn0 "$work/sources.json")
  source tools/l1/committee.sh
  check_committee restored "$previous" || {
    echo "Cannot authenticate finality after the pause. Keep the original checkpoint and inspect $work/restored.committee.log." >&2
    exit 1
  }
  mv "$work/beacon-revalidated.json" "$work/beacon-restored.json"
  trap - EXIT
fi
if [[ ! -s "$work/bridge.json" ]]; then
  bash tools/l1/capture.sh "$work"
  bash tools/bridge/deploy.sh "$work" devnet
fi
# Compose may allocate new host ports after a stop. Settlement identity stays pinned to Genesis.
jq --slurpfile s "$work/sources.json" '.execution=$s[0].el1 | .beacon=$s[0].bn1' "$work/route.json" > "$work/route.tmp"
mv "$work/route.tmp" "$work/route.json"
for cmd in metis-node metis-da metis-executor; do go build -o "$work/$cmd" "./cmd/$cmd"; done
net init
if [[ ! -f "$work/routes-ready" ]]; then bash tools/devnet/bridge-maintain.sh "$work" setup; fi
container="$project-origin"
bucket=metis-bridge
if [[ -s "$work/store.json" ]]; then
  endpoint=$(jq -er '.Endpoint' "$work/store.json")
else
  endpoint="http://127.0.0.1:$((port+1))"
fi
if docker container inspect "$container" >/dev/null 2>&1; then
  docker start "$container" >/dev/null
else
  mkdir -p "$work/store-origin"
  docker run -d --name "$container" --user "$(id -u):$(id -g)" \
    -p "127.0.0.1:${endpoint##*:}:4566" -e SERVICES=s3 -e RUSTACK_SNAPSHOT_DIR=/snapshot \
    -v "$PWD/$work/store-origin:/snapshot" ghcr.io/islishude/rustack:v0.0.2 --snapshot bridge >/dev/null
fi
[[ "http://$(docker port "$container" 4566/tcp)" == "$endpoint" ]] || { echo "Unexpected port for persisted S3 store" >&2; exit 1; }
curl -fsS --retry 20 --retry-all-errors --retry-delay 1 "$endpoint/_health/ready" >/dev/null
aws_cli=(aws --endpoint-url "$endpoint" s3api)
if ! "${aws_cli[@]}" head-bucket --bucket "$bucket" >/dev/null 2>&1; then
  "${aws_cli[@]}" create-bucket --bucket "$bucket" >/dev/null
fi
"${aws_cli[@]}" put-bucket-policy --bucket "$bucket" \
  --policy "{\"Version\":\"2012-10-17\",\"Statement\":[{\"Effect\":\"Allow\",\"Principal\":\"*\",\"Action\":\"s3:GetObject\",\"Resource\":\"arn:aws:s3:::$bucket/*\"}]}"
jq -n --arg endpoint "$endpoint" --arg bucket "$bucket" \
  '{Region:"us-east-1",Endpoint:$endpoint,Bucket:$bucket}' > "$work/store.json"
if [[ ! -s "$work/faucet.json" ]]; then net faucet; fi
net executor
for name in executor publish; do worker start "$name" bash tools/devnet/bridge-maintain.sh "$work" "$name"; done
rpc="http://127.0.0.1:$(jq -er .RPC.HTTPPort "$work/sequencer-a/network.json")"
jq --arg l1 "$(jq -er .el1 "$work/sources.json")" --arg l2 "$rpc" '.l1RPC=$l1 | .l2RPC=$l2' "$work/wallet-route.json" > "$work/wallet-route.tmp"
mv "$work/wallet-route.tmp" "$work/wallet-route.json"
BRIDGE_PUBLIC_L1_RPC="$site/rpc/l1" BRIDGE_PUBLIC_L2_RPC="$site/rpc/l2" BRIDGE_PUBLIC_MIRROR="$site/proofs" node tools/bridge/site-config.mjs "$work" "$(jq -er .el1 "$work/sources.json")" "$rpc" "$endpoint/$bucket" > "$work/site/config.tmp"
mv "$work/site/config.tmp" "$work/site/bridge-config.json"
worker start site node tools/devnet/bridge-site.mjs "$work" "$port"
curl -fsS --retry 5 --retry-all-errors --retry-delay 1 "$site/bridge-config.json" | cmp - "$work/site/bridge-config.json"
echo "Bridge $site"

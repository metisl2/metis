#!/usr/bin/env bash
# Accept on both sides of the scheduled Ethereum fork on the same deployment.
set -euo pipefail
cd "$(dirname "$0")/../.."
capacity_blobs=256
capacity_test=capacity_batch
if [[ ${1:-} == capacity-range ]]; then
  case ${2:-256} in
    133) capacity_blobs=133; capacity_test=capacity_batch_133 ;;
    256) ;;
    *) echo "Usage: $0 capacity-range [133|256]" >&2; exit 2 ;;
  esac
fi
bridge=false
if [[ ${1:-} =~ ^(bridge|asset|eth|metis|browser-refunds)$ ]]; then
  bridge=true
  if ! command -v aws >/dev/null; then
    echo "Install the AWS CLI (aws) for local bridge delivery before running $1." >&2
    exit 1
  fi
fi
mkdir -p build
work=$(mktemp -d build/settlement.XXXXXX)
if [[ ${1:-} == browser-refunds ]]; then
  pnpm --filter @metisl2/bridge-spa build
  touch "$work/browser-refunds"
  set -- eth
fi
export METIS_L1_SOURCES="$PWD/$work/sources.json"
export COMPOSE_PROJECT_NAME="metis-$(basename "$work" | tr '[:upper:].' '[:lower:]-')"
trap 'if [[ $? == 0 ]]; then docker compose -p "$COMPOSE_PROJECT_NAME" -f tools/l1/compose.yaml --profile da down --volumes; else echo "Retained failed gate in $work" >&2; fi' EXIT
generator=${ETHGEN:-.local/bin/ethgen}
if [[ ! -x "$generator" && -z ${ETHGEN:-} ]]; then
  mkdir -p .local/bin
  GOBIN="$PWD/.local/bin" go install github.com/islishude/eth-genesis-generator/cmd/ethgen@v0.0.3
fi
# Compile before genesis starts the fork clock, including on a cold CI runner.
cargo build --locked -p metis-da-blob --bin verify-da
if [[ ${1:-} == safe ]]; then
  # Compiling after acceptance can consume the entire nonfinal Safe window.
  go test -c -o "$work/safe.test" ./cmd/metis-node
fi
# Leave time for the funded deployment and the first settlement before Gloas.
fork_epoch=8
if [[ ${L1_PRESET:-minimal} == minimal ]]; then fork_epoch=24; fi
if [[ ${1:-} == bridge ]]; then
  # Allow both activation proofs and both ordinary deliveries to finalize before the fork.
  fork_epoch=10
  if [[ ${L1_PRESET:-minimal} == minimal ]]; then fork_epoch=40; fi
fi
"$generator" init --preset-base "${L1_PRESET:-minimal}" --out "$work" --chain-id 754157 --validator-count 64 --fork fulu --fork-epoch "gloas=$fork_epoch" \
  --execution-contracts system,utils --consensus-param SLOT_DURATION_MS=2000 \
  --prefund 0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266=100000000000000000000
"$generator" generate --config "$work/genesis.yaml" --out "$work/network"
(umask 077; openssl rand -hex 32 > "$work/jwt")
METIS_REFERENCE_STATE_SCHEME=hash METIS_REFERENCE_GCMODE=archive METIS_L1_DATA="$work" bash tools/l1/up.sh
bash tools/l1/capture.sh "$work"
if [[ $bridge == true ]]; then
  bash tools/bridge/deploy.sh "$work" "$1"
  bash tools/bridge/lifecycle.sh "$work" "$1"
  exit
fi
if [[ ${1:-} == maximum-recovery ]]; then
  # Bind the deployment to the full set of auction signers and their funded
  # balances before registering the Genesis anchor on the isolated L1.
  gzip -dc spec/testvectors/requests/TestMaximumRecoveryRecords.json.gz |
    jq -e '.Manifest | select((.Sequencers | length) == 64)' > "$work/source/manifest.json"
  go run ./cmd/metis-node genesis generate --network "$work/source" > "$work/source/commitments.json"
fi
node tools/da/deploy-local.mjs "$work"
mkdir "$work/history"
if [[ ${1:-} == maximum-recovery ]]; then
  bash tools/da/settlement-maximum-recovery.sh "$work"
  exit
fi
if [[ ${1:-} == capacity || ${1:-} == capacity-range ]]; then
  METIS_GENESIS_SOURCE_DIR="$PWD/$work/source" METIS_CAPACITY_HISTORY="$PWD/$work/history" METIS_CAPACITY_BLOBS="$capacity_blobs" go test -count=1 -v ./node -run '^TestSettlementBlobCapacity$'
  height=$(find "$work/history" -name '*.ssz' | wc -l | tr -d ' ')
  go run ./cmd/metis-node replay signed --network "$work/source" --datadir "$work/producer" --records "$work/history" --through "$height" > "$work/head.json"
  node tools/genesis/register-checkpoint.mjs "$work" settlement-gloas
  bash tools/da/prepare-range.sh "$work" gloas "$height" --none
  jq -se --argjson count "$capacity_blobs" 'length==1 and (.[0].BlobVersionedHashes|length)==$count' "$work/gloas.batch.json" >/dev/null
  METIS_GENESIS_SOURCE_DIR="$PWD/$work/source" METIS_CAPACITY_RUN="$PWD/$work" go test -count=1 ./node -run '^TestNormalDuringSettlementBacklog$'
  bash tools/da/prepare-range.sh "$work" tail "$(jq -er .H "$work/backlog-head.json")"
  if [[ $1 == capacity-range ]]; then
    last=capacity
    # Both batches are already published. Export their contiguous inputs
    # together, keeping only the outer anchor and a single history witness.
    "$work/metis-da" inputs export "$(jq -er .ID "$work/gloas.batch.json")" "$(jq -er .ID "$work/tail.batch.json")" \
      --route "$work/route.json" --archive "$work/archive" --network "$work/source" --datadir "$work/producer" \
      --blobs "$work/capacity.blobs" > "$work/capacity.inputs.json"
    node tools/genesis/register-checkpoint.mjs "$work" settlement-gloas --range capacity
    node tools/da/accept-local.mjs "$work" capacity gloas
    jq -e --slurpfile head "$work/backlog-head.json" '.height==$head[0].H and (.batches|length)==2' "$work/capacity.accepted.json" >/dev/null
  else
    last=tail
    node tools/da/accept-local.mjs "$work" gloas
    node tools/da/accept-local.mjs "$work" tail gloas
    jq -e --slurpfile first "$work/gloas.accepted.json" --slurpfile head "$work/backlog-head.json" '.height==$head[0].H and .nonce==$first[0].nonce+1' "$work/tail.accepted.json" >/dev/null
  fi
  go run ./cmd/metis-node replay signed --network "$work/source" --datadir "$work/independent" --records "$work/history" --through "$(jq -er .H "$work/backlog-head.json")" --expected-head "$work/backlog-head.json"
  accepted=$(jq -er .acceptedID "$work/$last.accepted.json")
  node tools/genesis/register-checkpoint.mjs "$work" consume-accepted "$accepted"
  jq -e .checkpoint "$work/window/accepted-$accepted.json" > "$work/window/settlement-gloas.json"
  node tools/da/accepted-evidence.mjs "$work" gloas "$last"
  bash tools/da/replay-finalized.sh "$work" "$last" "$work/da-recovered" > "$work/da-recovered.json"
  jq -e --slurpfile head "$work/backlog-head.json" --arg id "$accepted" '
    .CommonHead==$head[0] and .TargetAcceptedID==$id and .Gap==null
  ' "$work/da-recovered.json" >/dev/null
  node tools/da/pack-settlement-fixture.mjs "$work" "$1" "$capacity_blobs"
  if [[ $1 == capacity-range ]]; then
    METIS_CAPACITY_RUN="$PWD/$work" cargo test --locked -p metis-execution-stf --test normal "$capacity_test" -- --exact
    METIS_SETTLEMENTS_FIXTURE="$PWD/$work" METIS_SETTLEMENTS_TARGET=capacity go test -v -count=1 -timeout=45m ./internal/noderun -run '^TestFinalizedArchiveMaintenanceOfSeveralBatches$'
    METIS_SETTLEMENTS_FIXTURE="$PWD/$work" go test -v -count=1 ./internal/proofverify -run '^TestFinalizedMultiBatchDelivery$'
  else
    METIS_CAPACITY_RUN="$PWD/$work" cargo test --locked -p metis-execution-stf --test normal capacity_single_batch -- --ignored --exact
  fi
  exit
fi
# The snapshot gate needs user fees on both sides of its authenticated anchor.
fee_fixture=0
if [[ ${1:-} == snapshot ]]; then fee_fixture=1; fi
METIS_MIXED_FEE_FIXTURE="$fee_fixture" METIS_L1_SOURCES="$PWD/$work/sources.json" METIS_GENESIS_SOURCE_DIR="$PWD/$work/source" METIS_MIXED_HISTORY="$PWD/$work/history" go test -count=1 -run '^TestMixedHistory$' ./node
go run ./cmd/metis-node replay signed --network "$work/source" --datadir "$work/producer" --records "$work/history" --through 5 > "$work/head.json"
bash tools/da/settlement-ranges.sh "$work" "${1:-}"
case ${1:-} in
  safe) bash tools/da/replay-fault-check.sh "$work" ;;
  snapshot) bash tools/da/snapshot-check.sh "$work" ;;
esac

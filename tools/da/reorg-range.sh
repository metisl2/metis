#!/usr/bin/env bash
set -euo pipefail
work=$1
compose=(docker compose -f tools/l1/compose.yaml -f tools/da/partition.yaml)
route="$work/route.json"
read -r bn0 bn1 el0 el1 < <(jq -r '[.bn0,.bn1,.el0,.el1]|@tsv' "$work/sources.json")
node tools/genesis/register-checkpoint.mjs "$work" settlement-first
jq --arg beacon "$bn0" --arg execution "$el0" '.beacon=$beacon|.execution=$execution' "$route" > "$work/minority.json"
leftanchor(){ node tools/da/derive.mjs "$work/minority.json" "$work/source" --anchor; }
source tools/da/archive-fixture.sh "$work"
export METIS_DA_BIN="$PWD/$work/metis-da"
observe() {
  node tools/da/derive.mjs "$work/minority.json" "$work/source" "$work/observer" "$work/history" --records "$work/history" > "$work/$1.da.json" || return
  cp "$work/observer/settlement-heads.json" "$work/$1.labels.json"
}
start_online() {
  rm -f "$work/online.stop" "$work/online.rpc"
  METIS_ONLINE_REORG="$PWD/$work" go test -timeout=20m -count=1 -v ./internal/noderun -run '^TestLiveSettlementReorg$' >>"$work/online.log" 2>&1 &
  online_pid=$!
}
stop_online() {
  touch "$work/online.stop"
  wait "$online_pid"
}
wait_online() {
  local step=$1 assertion=$2 deadline=$((SECONDS+180))
  while ((SECONDS < deadline)) && kill -0 "$online_pid" 2>/dev/null; do
    if [[ -s "$work/online.rpc" ]] &&
      curl -fsS --max-time 5 -H 'Content-Type: application/json' \
        --data '{"jsonrpc":"2.0","id":1,"method":"metis_getSettlementHeads","params":[]}' \
        "$(cat "$work/online.rpc")" >"$work/$step.online.json" &&
      jq -e --slurpfile tip "$work/head.json" ".result | .Local==\$tip[0] and ($assertion)" "$work/$step.online.json" >/dev/null; then
      return
    fi
    sleep 1
  done
  cat "$work/online.log" >&2
  test ! -s "$work/$step.online.json" || cat "$work/$step.online.json" >&2
  return 1
}
start_online
trap 'touch "$work/online.stop"; wait "$online_pid" || true' EXIT
wait_online common '.SafeView!="0x0000000000000000000000000000000000000000000000000000000000000000" and .Accepted==null'
# Start the partition once both branches can read the common deployment at Safe.
go build -o "$METIS_DA_BIN" ./cmd/metis-da
deadline=$((SECONDS+300))
until (( $(cast block safe --field number --rpc-url "$el0") >= $(jq -r .fromBlock "$route") )) && observe common && jq -e '.verifiedReplay==null' "$work/common.da.json" >/dev/null; do ((SECONDS<deadline)) || exit 1; sleep 2; done
# Prysm rewinds to its finalized state on restart. Before isolating
# the primary, ensure the current committee proof is already finalized
# on the common chain. Gloas initial sync backfills blocks but does not
# reconstruct light-client updates for the rewound slots.
source tools/l1/committee.sh
# Isolate only once a finalized checkpoint in the current period exists.
# Leave enough slots for minority proposals, majority finality and catch-up
# before a whole unobserved committee period could elapse.
deadline=$((SECONDS+2*period_slots*slot_seconds))
while true; do
  head=$(curl -fsS "$bn0/eth/v1/beacon/headers/head" | jq -er '.data.header.message.slot|tonumber')
  finalized=$(curl -fsS "$bn0/eth/v1/beacon/headers/finalized" | jq -er '.data.header.message.slot|tonumber')
  if (( finalized / period_slots == head / period_slots && head % period_slots < period_slots / 2 )); then break; fi
  ((SECONDS < deadline)) || { echo "No common finalized partition window" >&2; exit 1; }
  sleep 2
done
check_committee common
# Match the execution prefix before isolating validators.
block=$(cast block-number --rpc-url "$el0")
until (( $(cast block-number --rpc-url "$el1") >= block )); do sleep 1; done
commonBlock=$(cast rpc --rpc-url "$el0" eth_getBlockByNumber "$(cast to-hex "$block")" false | jq -er .hash)
test "$(cast rpc --rpc-url "$el1" eth_getBlockByNumber "$(cast to-hex "$block")" false | jq -er .hash)" = "$commonBlock"
# Block only inter-pair packets. The private engine/validator connections and
# host RPC endpoints stay reachable while both PoS branches produce blocks.
geth_image=$(docker inspect -f '{{.Config.Image}}' "$("${compose[@]}" ps -q el0)")
peer_route() {
  local action=$1 local_service remote remote_addr
  shift
  for local_service in "$@"; do
    case "$local_service" in
      bn1) remote=bn0 ;;
      el1) remote=el0 ;;
    esac
    remote_addr=$(docker inspect "$("${compose[@]}" ps -q "$remote")" | jq -er --arg n "$METIS_PEER_NETWORK" '.[0].NetworkSettings.Networks[$n].IPAddress')
    docker run --rm --network "container:$("${compose[@]}" ps -q "$local_service")" --cap-add NET_ADMIN --entrypoint ip "$geth_image" route "$action" blackhole "$remote_addr/32"
  done
}
peer_route add bn1 el1
# During the partition the publisher and its CL/EL view must use the same branch.
METIS_DA_ROUTE="$work/minority.json" bash tools/da/prepare-range.sh "$work" first 2
# A fee replacement may change the signed transaction hash. Compare
# the frozen publication and sender nonce across the two inclusions.
source tools/da/publisher.sh
publication_intent() {
  local tx
  tx=$(single_carrier < "$2")
  cast rpc --rpc-url "$1" eth_getTransactionByHash "$tx" | jq -e '
    select(.type=="0x3") | {type,chainId,from,nonce,to,value,gas,input,accessList,blobVersionedHashes}'
}
publication_intent "$el0" "$work/first.publication.json" > "$work/orphan-intent.json"
node tools/da/accept-local.mjs "$work" first
cp "$work/first.accepted.json" "$work/orphan.accepted.json"
orphan=$(jq -r .blockHash "$work/orphan.accepted.json")
save_branch() {
  local label=$1 hash=$2 proof_rpc=$3 timestamp slot
  cast rpc --rpc-url "$el0" eth_getBlockByHash "$hash" false > "$work/$label.el.json"
  timestamp=$(jq -er .timestamp "$work/$label.el.json")
  slot=$(( (timestamp - $(jq -r .beaconGenesis.genesis_time "$work/source/authority.json")) / $(jq -r .slotSeconds "$work/source/authority.json") ))
  curl -fsS "$bn0/eth/v2/beacon/blocks/$slot" > "$work/$label.block.json"
  jq -e --arg hash "$hash" '.version=="gloas" and .execution_optimistic==false and .data.message.body.signed_execution_payload_bid.message.block_hash==$hash' "$work/$label.block.json" >/dev/null
  cast rpc --rpc-url "$proof_rpc" eth_getProof "$(jq -r .address "$route")" '["0x0000000000000000000000000000000000000000000000000000000000000004"]' "$(jq -nc --arg h "$hash" '{blockHash:$h,requireCanonical:true}')" > "$work/$label.proof.json"
}
save_branch orphan "$orphan" "$el0"
height=$(cast rpc --rpc-url "$el0" eth_getBlockByHash "$orphan" false | jq -er .number)
# A Gloas receipt identifies the payload of this slot. Wait for a
# descendant bid to authenticate it as the executed parent.
deadline=$((SECONDS+180))
until leftanchor > "$work/orphan-head.json" && jq -e '.accepted.H=="2"' "$work/orphan-head.json" >/dev/null; do
  ((SECONDS < deadline)); sleep 1
done
observe orphan
wait_online orphan '.Accepted.H==2 and .Safe==null and .Finalized==null'
jq -e '.Accepted.H==2 and .VerifiedReplay==null and .Finalized==null' "$work/orphan.labels.json" >/dev/null
"$METIS_DA_BIN" builder build --route "$work/minority.json" --archive "$work/archive" --network "$work/source" --datadir "$work/producer" --through 5 > "$work/orphan-tail.json"
jq -e '.Manifest.startHeight==3 and .Manifest.endHeight==5' "$work/orphan-tail.json" >/dev/null
curl -fsS "$bn0/eth/v1/beacon/headers/head" > "$work/orphan-beacon.json"
# Consume the submitter's nonce on the majority branch to make automatic
# mempool reinclusion observably distinct from an independent retry.
(cd tools && node --input-type=module - "$el1") <<'JS'
import {createWalletClient,createPublicClient,http,defineChain} from "viem";
import {mnemonicToAccount} from "viem/accounts";
const url=process.argv[2],chain=defineChain({id:754157,name:"Gloas",nativeCurrency:{name:"ETH",symbol:"ETH",decimals:18},rpcUrls:{default:{http:[url]}}});
for (const addressIndex of [0,1]) {
  const account=mnemonicToAccount("test test test test test test test test test test test junk",{addressIndex});
  const wallet=createWalletClient({account,chain,transport:http(url)});
  const hash=await wallet.sendTransaction({to:account.address,value:1n});
  const receipt=await createPublicClient({chain,transport:http(url)}).waitForTransactionReceipt({hash});
  if(receipt.status!=="success")throw Error("majority nonce replacement failed");
}
JS
# Let the majority finalize beyond the orphan. Keep the execution peers
# isolated until the frozen publication is submitted on the winning chain.
orphanSlot=$(jq -r '.data.header.message.slot|tonumber' "$work/orphan-beacon.json")
deadline=$((SECONDS+300))
until curl -fsS "$bn1/eth/v1/beacon/headers/finalized" | jq -e --argjson slot "$orphanSlot" \
    '.finalized and .execution_optimistic==false and (.data.header.message.slot|tonumber)>$slot' >/dev/null; do
  ((SECONDS < deadline)); sleep 1
done
peer_route del bn1
# Prysm's envelope broadcast only accepts its current head. Rejoin via
# initial sync with the original CL database and EL, keeping the RPC port
# stable so the running observer sees the actual branch replacement.
# Lighthouse must dial Prysm again after the partition. Restart both
# transports with the same identities and databases. Preserve RPC ports
# for the running observer and keep the ELs isolated.
"${compose[@]}" stop validator
"${compose[@]}" -f - up -d --force-recreate --no-deps bn0 <<YAML
services:
  bn0:
    ports: !override ["127.0.0.1:${bn0##*:}:3500"]
    command: ["--datadir=/beacon", "--execution-endpoint=http://el0:8551", "--p2p-local-ip=0.0.0.0", "--min-sync-peers=1", "--block-batch-limit-burst-factor=8"]
YAML
left_ip=$(docker inspect "$("${compose[@]}" ps -q bn0)" | jq -er --arg net "$METIS_PEER_NETWORK" '.[0].NetworkSettings.Networks[$net].IPAddress')
export BOOTNODE="/ip4/$left_ip/tcp/13000/p2p/$PRYSM_PEER"
"${compose[@]}" -f - up -d --force-recreate --no-deps bn1 <<YAML
services:
  bn1:
    ports: !override ["127.0.0.1:${bn1##*:}:5052"]
YAML
deadline=$((SECONDS+480))
until curl -fs --max-time 5 "$bn0/eth/v1/node/syncing" | jq -e '.data | .is_syncing==false and .is_optimistic==false' >/dev/null &&
  leftanchor > "$work/reorg-head.json" && jq -e '.accepted.H=="0"' "$work/reorg-head.json" >/dev/null; do
  ((SECONDS < deadline)); sleep 2
done
"${compose[@]}" start validator
observe winning
wait_online winning '.Accepted==null and .Safe==null and .Finalized==null'
jq -e '.Accepted==null and .VerifiedReplay==null and .Finalized==null' "$work/winning.labels.json" >/dev/null
winner=$(cast rpc --rpc-url "$el0" eth_getBlockByNumber "$height" false | jq -er .hash)
test "$winner" != "$orphan"
# EL0 authenticates the replacement hash. Its local state can be pruned
# by the catch-up, so open that exact canonical block on the archive EL.
save_branch winning "$winner" "$el1"
METIS_SETTLEMENT_REORG="$PWD/$work" go test -count=1 ./l1source/checkpoint -run "^TestReorgSettlementCursor$"
jq -n --arg before "$orphan" --arg after "$winner" --arg height "$height" '{height:$height,before:$before,after:$after}' > "$work/reorg.json"
curl -fsS "$bn0/eth/v1/beacon/headers/head" > "$work/winning-beacon.json"
# Reopen the builder on the winning chain and reuse the intact frozen task.
"$work/metis-da" builder build --route "$route" --archive "$work/archive" --network "$work/source" --datadir "$work/producer" --through 2 > "$work/reorg-prepared.json"
test ! -s "$work/reorg-prepared.json"
id=$(jq -er .ID "$work/first.batch.json")
"$METIS_DA_BIN" inputs export "$id" --route "$route" --archive "$work/archive" --network "$work/source" --datadir "$work/producer" > "$work/reorg-inputs.json"
cmp "$work/first.inputs.json" "$work/reorg-inputs.json"
# Resume submission on the winning EL after the development verifier and submitter nonces have been replaced.
export METIS_L1_SOURCES="$PWD/$work/winning-sources.json"
jq '.bn0=.bn1 | .el0=.el1' "$work/sources.json" > "$METIS_L1_SOURCES"
publish_group publisher "$id" all http://127.0.0.1:0 "$route" "$el1" > "$work/reorg-publication.json"
node tools/da/check-carriers.mjs "$work" "$route" "$el1" "$work/first.batch.json" "$work/reorg-publication.json"
publication_intent "$el1" "$work/reorg-publication.json" > "$work/winning-intent.json"
cmp "$work/orphan-intent.json" "$work/winning-intent.json"
peer_route del el1
node tools/da/accept-local.mjs "$work" first
jq -e --slurpfile old "$work/orphan.accepted.json" '.acceptedID==$old[0].acceptedID and .blockHash!=$old[0].blockHash' "$work/first.accepted.json" >/dev/null
# The publisher used the winning branch while isolated. Finality again
# requires separate authenticated witnesses from both CL/EL pairs.
export METIS_L1_SOURCES="$PWD/$work/sources.json"
check_committee reunited
slot=$(jq -er '.slot|tonumber' "$work/first.accepted.json")
node tools/genesis/register-checkpoint.mjs "$work" settlement-first "$((slot+4))"
node tools/da/accepted-evidence.mjs "$work" reorg
wait_online settled '.Accepted.H==2 and .Finalized.H==2 and .AcceptedID==.FinalizedID and .Safe.H==2 and .SafeID==.AcceptedID'
stop_online
mv "$work/accepted-finality" "$work/accepted-finality.offline"
start_online
wait_online restarted '.Finalized.H==2 and .Safe.H==2 and .AcceptedID==.FinalizedID'
stop_online
mv "$work/accepted-finality.offline" "$work/accepted-finality"
trap - EXIT
node tools/da/derive.mjs "$route" "$work/source" "$work/observer" "$work/history" --records "$work/history" --evidence "$work/accepted-finality" > "$work/final.da.json"
jq -e '.Accepted.H==2 and .Finalized.H==2 and .AcceptedID==.FinalizedID and .VerifiedReplay.H==2' "$work/observer/settlement-heads.json" >/dev/null
METIS_GENESIS_SOURCE_DIR="$PWD/$work/source" METIS_SETTLEMENT_REORG="$PWD/$work" go test -count=1 ./node -run '^TestSettlementReorgSigner$'
METIS_ACCEPTED_ARCHIVE="$PWD/$work" go test -count=1 ./l1source/checkpoint -run '^TestAcceptedEvidenceIdentity$'

# A missing witness only withholds that candidate. Previously authenticated
# finality survives even when the evidence service is unavailable.
mkdir -p "$work/incomplete"
cp "$work/accepted-finality/"*.evidence.json "$work/incomplete/"
for index in "$work/missing-index" "$work/observer"; do
  node tools/da/derive.mjs "$route" "$work/source" "$index" "$work/history" --records "$work/history" --evidence "$work/incomplete" > "$work/missing.da.json"
  jq -e '.VerifiedReplay.H==2 and .Accepted.H==2' "$index/settlement-heads.json" >/dev/null
done
jq -e '.Finalized==null' "$work/missing-index/settlement-heads.json" >/dev/null
jq -e '.Finalized.H==2 and .FinalizedID==.AcceptedID' "$work/observer/settlement-heads.json" >/dev/null

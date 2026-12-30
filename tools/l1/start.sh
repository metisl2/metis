# Shared by the regular network, historical window and partition tests.
endpoint() {
  local address
  address=$("${compose[@]}" port "$1" "$2") || return
  echo "http://$address"
}
peer_ip() {
  docker inspect "$("${compose[@]}" ps -q "$1")" |
    jq -er --arg network "${METIS_PEER_NETWORK:-}" '.[0].NetworkSettings.Networks |
      if $network == "" then .[].IPAddress else .[$network].IPAddress end'
}
wait_beacon() {
  local attempt
  for ((attempt=0; attempt<120; attempt++)); do
    if curl -fsS --max-time 3 "$1/eth/v1/beacon/genesis" >/dev/null 2>&1; then return; fi
    sleep 1
  done
  echo "Beacon genesis unavailable at $1" >&2
  return 1
}
wait_geth_enode() {
  # Beacon genesis can be ready while Geth is still initializing its datadir.
  local enode remaining limit deadline=$((SECONDS + 120))
  while (( (remaining = deadline - SECONDS) > 0 )); do
    limit=$((remaining < 5 ? remaining : 5))
    if enode=$("${compose[@]}" exec -T el0 timeout "$limit" geth attach --exec admin.nodeInfo.enode /geth/geth.ipc 2>/dev/null |
        jq -er 'select(startswith("enode://") and contains("@"))' 2>/dev/null); then
      (( SECONDS < deadline )) || break
      echo "$enode"
      return
    fi
    (( SECONDS < deadline )) || break
    sleep 1
  done
  echo "Geth enode unavailable on el0 at /geth/geth.ipc after 120s" >&2
  return 1
}
config="$work/network/consensus/config.yaml"
grep -q '^PRESET_BASE: "minimal"$' "$config" && grep -q '^GLOAS_FORK_EPOCH: 0$' "$config" &&
  jq -e '.config.osakaTime == 0 and .config.amsterdamTime == 0' "$work/network/execution/genesis.json" >/dev/null ||
  { echo "Expected minimal Gloas/Amsterdam genesis. Use a new L1 data directory." >&2; exit 1; }
L1_FEE_RECIPIENT=$(node tools/bridge/accounts.mjs)
project=$("${compose[@]}" config --format json | jq -er .name)
if [[ -e "$work/wallet-imported" ]] || docker volume inspect "${project}_validator-data" >/dev/null 2>&1; then
  echo 'Use a fresh data directory and Compose project for dual validators.' >&2; exit 1
fi
if [[ -s "$work/compose-project" && $(<"$work/compose-project") != "$project" ]]; then
  echo "Use the original Compose project for this network's validator histories." >&2; exit 1
fi
export METIS_MIN_SYNC_PEERS=0
if [[ -s "$work/validator-keys.json" ]]; then
  # On restart Prysm rewinds to finality. Wait for Lighthouse and replay
  # its suffix before leaving initial sync, even without a saved envelope.
  export METIS_MIN_SYNC_PEERS=1
  docker volume inspect "${project}_prysm-validator" "${project}_lighthouse-validator" >/dev/null ||
    { echo "Missing validator signing history. Use a fresh network." >&2; exit 1; }
elif [[ -d "$work/wallet" ]] || docker volume inspect "${project}_lighthouse-validator" >/dev/null 2>&1 ||
     docker volume inspect "${project}_prysm-validator" >/dev/null 2>&1; then
  echo "Validator wallets already exist. Use a fresh directory and Compose project." >&2; exit 1
fi
printf '%s\n' "$project" > "$work/compose-project"
# ethgen also writes parameters for the inactive Heze fork which
# Prysm v7.5.0 does not recognize. Keep the common Gloas config.
if [[ ! -s "$work/validator-keys.json" ]]; then
  awk '!/^(VIEW_FREEZE_CUTOFF_BPS|INCLUSION_LIST_SUBMISSION_DUE_BPS|PROPOSER_INCLUSION_LIST_CUTOFF_BPS|EPOCHS_PER_SHUFFLING_PHASE|PROPOSER_SELECTION_GAP|MAX_REQUEST_INCLUSION_LIST|MAX_BYTES_PER_INCLUSION_LIST):/' "$config" > "$config.tmp"
  mv "$config.tmp" "$config"
fi
if ! grep -q '^HEZE_FORK_VERSION:' "$config"; then
  printf '\nHEZE_FORK_VERSION: 0x08000038\n' >> "$config"
fi
if [[ ! -s "$work/validator-keys.json" ]]; then
  keys="$work/network/validators/keystores"
  files=("$keys"/keystore-*.json)
  count=${#files[@]}
  left=${prysm_count:-$((count / 2))}
  (( left > 0 && left < count ))
  # Check the complete set before either client imports a key. Keep public
  # keys for verifying proposer and voting duties on the resulting chain.
  jq -se --argjson split "$left" 'map("0x"+(.pubkey | ascii_downcase | ltrimstr("0x"))) |
    if (unique|length) != length then error("duplicate validator key") else
    {prysm: .[:$split], lighthouse: .[$split:]} end' "${files[@]}" > "$work/validator-keys.tmp"
  if [[ ! -s "$work/wallet-password.txt" ]]; then
    (umask 077; openssl rand -hex 32 > "$work/wallet-password.txt")
  fi
  mkdir "$work/prysm-keys" "$work/lighthouse-keys"
  cp "${files[@]:0:left}" "$work/prysm-keys/"
  cp "${files[@]:left}" "$work/lighthouse-keys/"
  "${compose[@]}" run --rm --no-deps prysm-validator accounts import --accept-terms-of-use \
    --wallet-dir=/work/wallet --wallet-password-file=/work/wallet-password.txt \
    --keys-dir=/work/prysm-keys --account-password-file=/work/network/validators/keystores/password.txt >"$work/prysm-import.log" 2>&1 ||
    { echo "Prysm import failed. See $work/prysm-import.log" >&2; exit 1; }
  "${compose[@]}" run --rm --no-deps lighthouse-validator account validator import \
    --datadir=/validator-data --directory=/work/lighthouse-keys \
    --password-file=/work/network/validators/keystores/password.txt --reuse-password >"$work/lighthouse-import.log" 2>&1 ||
    { echo "Lighthouse import failed. See $work/lighthouse-import.log" >&2; exit 1; }
  mv "$work/validator-keys.tmp" "$work/validator-keys.json"
fi
"${compose[@]}" up -d el0 bn0
bn0=$(endpoint bn0 3500)
wait_beacon "$bn0"
export PRYSM_PEER BOOTNODE EL_PEER L1_FEE_RECIPIENT
# Prysm has no ENR for the identity endpoint when discovery is disabled.
PRYSM_PEER=$(docker logs "$("${compose[@]}" ps -q bn0)" 2>&1 | sed -nE 's/.*Running node with peer id of ([[:alnum:]]+).*/\1/p' | tail -1)
[[ -n $PRYSM_PEER ]]
BOOTNODE="/ip4/$(peer_ip bn0)/tcp/13000/p2p/$PRYSM_PEER"
enode=$(wait_geth_enode) || exit 1
EL_PEER="${enode%@*}@$(peer_ip el0):30303"
"${compose[@]}" up -d el1 bn1
bn1=$(endpoint bn1 5052)
wait_beacon "$bn1"
# Older ethgen files omit these Gloas limits. A client can then fall back
# to mainnet churn even when it reports the minimal preset.
for bn in "$bn0" "$bn1"; do
  curl -fsS --max-time 3 "$bn/eth/v1/config/spec" | jq -e '.data |
    .PRESET_BASE == "minimal" and .GLOAS_FORK_EPOCH == "0" and
    .CHURN_LIMIT_QUOTIENT_GLOAS == "16" and
    .CONSOLIDATION_CHURN_LIMIT_QUOTIENT == "32" and
    .MAX_PER_EPOCH_ACTIVATION_CHURN_LIMIT_GLOAS == "128000000000"' >/dev/null ||
    { echo "Expected minimal Gloas configuration at $bn/eth/v1/config/spec. Check $config before signing." >&2; exit 1; }
done
# Check the exact registry before either validator can sign. The two
# clients import disjoint directories from this same set.
curl -fsS --max-time 3 "$bn0/eth/v1/beacon/states/genesis/validators" |
  jq -e --slurpfile keys "$work/validator-keys.json" '
    ($keys[0].prysm + $keys[0].lighthouse) as $all |
    ($all | length) == ($all | unique | length) and
    ($all | sort) == ([.data[].validator.pubkey] | sort)' >/dev/null ||
    { echo "Signing keys do not match the genesis validators" >&2; exit 1; }
el0=$(endpoint el0 8545)
el1=$(endpoint el1 8545)
for el in "$el0" "$el1"; do
  for ((attempt=0; attempt<120; attempt++)); do
    if curl -fsS --max-time 3 -H 'Content-Type: application/json' \
        -d '{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}' "$el" 2>/dev/null |
        jq -e '.result != null' >/dev/null; then break; fi
    sleep 1
  done
  (( attempt < 120 )) || { echo "Execution RPC unavailable at $el" >&2; return 1; }
done
if [[ -f "$work/routes-ready" && ! -s "$work/beacon-resume.json" ]]; then
  bash tools/devnet/bridge-beacon.sh recover "$work" "$bn0" "$bn1"
fi
if [[ -s "$work/beacon-resume.json" ]]; then
  source tools/l1/committee.sh
  check_resume_period "$(date +%s)"
  bash tools/devnet/bridge-beacon.sh restore "$work" "$bn1" "$el1"
  bash tools/devnet/bridge-beacon.sh restore "$work" "$bn0" "$el0"
  check_resume_period "$(date +%s)"
  # Once signing resumes the saved head is only a lower bound for finality.
  # A subsequent unclean restart must rediscover the current common head.
  mv "$work/beacon-resume.json" "$work/beacon-revalidated.json"
fi
"${compose[@]}" up -d prysm-validator lighthouse-validator
jq -n --arg bn0 "$bn0" --arg bn1 "$bn1" --arg el0 "$el0" --arg el1 "$el1" \
  '$ARGS.named' > "$work/sources.json"

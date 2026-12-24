# Shared by the development and historical-window networks.
endpoint() {
  local address
  address=$("${compose[@]}" port "$1" "$2") || return
  echo "http://$address"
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
source tools/l1/prysm-preset.sh
if ! grep -q '^HEZE_FORK_VERSION:' "$config"; then
  printf '\nHEZE_FORK_VERSION: 0x08000038\n' >> "$config"
fi
if [[ ! -s "$work/wallet-password.txt" ]]; then
  (umask 077; openssl rand -hex 32 > "$work/wallet-password.txt")
fi
if [[ ! -f "$work/wallet-imported" ]]; then
  "${compose[@]}" run --rm --no-deps validator accounts import --accept-terms-of-use \
    --wallet-dir=/work/wallet --wallet-password-file=/work/wallet-password.txt \
    --keys-dir=/work/network/validators/keystores --account-password-file=/work/network/validators/keystores/password.txt
  touch "$work/wallet-imported"
fi
if [[ -n ${METIS_BEACON_RESUME:-} ]]; then
  export METIS_RESUME_ROOT
  METIS_RESUME_ROOT=$(jq -er .root "$METIS_BEACON_RESUME")
  compose+=(-f tools/devnet/bridge-beacon.yaml)
fi
"${compose[@]}" up -d el0 el1 bn0
bn0=$(endpoint bn0 3500)
wait_beacon "$bn0"
primary=$("${compose[@]}" ps -q bn0)
peer_id=$(docker logs "$primary" 2>&1 | sed -nE 's/.*Running node with peer id of ([[:alnum:]]+).*/\1/p' | tail -1)
[[ -n "$peer_id" ]]
if [[ -n ${METIS_PEER_NETWORK:-} ]]; then
  peer_ip=$(docker inspect "$primary" | jq -er --arg net "$METIS_PEER_NETWORK" '.[0].NetworkSettings.Networks[$net].IPAddress')
else
  peer_ip=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$primary")
fi
BOOTNODE="/ip4/$peer_ip/tcp/13000/p2p/$peer_id"
export BOOTNODE
if [[ -n ${METIS_BEACON_RESUME:-} ]]; then
  "${compose[@]}" up -d bn1
else
  "${compose[@]}" up -d bn1 validator
fi
bn1=$(endpoint bn1 3500)
wait_beacon "$bn1"
if [[ -n ${METIS_BEACON_RESUME:-} ]]; then
  for bn in "$bn0" "$bn1"; do bash tools/devnet/bridge-beacon.sh restore "$work" "$bn"; done
  "${compose[@]}" up -d validator
fi
for bn in "$bn0" "$bn1"; do
  curl -fsS "$bn/eth/v1/config/spec" | jq -e --arg preset "$preset" '.data | .PRESET_BASE == $preset and .GLOAS_FORK_EPOCH == "0"' >/dev/null
done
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

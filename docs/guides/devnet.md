# Metis Devnet

All node types support [node logs, metrics and traces](node-observability.md).

## Start with no Sequencers

Use the development keys and archived source evidence on a local machine. Install the workspace dependencies with `pnpm install --frozen-lockfile`. Build the fixtures from the repository root. Run the scenarios one at a time. The private network uses base port 26100 and the public network uses 26200.

```sh
make devnet-fixture-build
node integration/devnet/cold-start.mjs
node integration/devnet/cold-start.mjs --public
node integration/devnet/cold-start.mjs --handover
node integration/devnet/cold-start.mjs --index-change
```

The first command builds the local binaries. The private run uses one loopback Gateway. The public run uses two Gateways and an Archive node. Each run creates a fresh network with explicit `Sequencers: []`, returns the omitted balances to the liquid allocation, and generates fresh commitments. The Validator stays hidden. H1 is a Validator NORMAL. For the two first-member scenarios, the script funds the Hub Owner, authorizes creation, checks key occupancy and fees at one parent, submits a funded creation, and sends the reveal through the private Gateway or public Archive. The public Gateway must reject the reveal method.

Check the printed `build/cold-start-*` directory. Each run writes `evidence.json`, exports signed records under `history/` and stops its processes. Keep generated operator keys and passwords private. Heights depend on transaction inclusion. Compare the following observations at the recorded heads.

Use `initialQueue` and `pendingQueue` to compare the Hub’s allocated, exported and consumed sequences. Match each `receipts` entry to its included block. For first-member creation, `preflight` contains the request parameters and RPC results from the same installed parent, including the raw fee call. The `usage` and `previousUsage` observations use the recorded heights. Check the head and number of usable Gateways in each route observation. During a complete private outage or handover, every `pause` sample must keep the same full head and zero Gateways over at least 2.5 seconds. This bounded observation covers several production ticks.

| Run | Expected observations |
| --- | --- |
| Private and public cold start | Compare `disconnected`, `beforeReconnect` and `restored`. Losing the only Gateway holds the entire CommonHead. With one remaining public Gateway the Archive continues to advance. The prospective Sequencer syncs without an active route. The pending request has no index. Activation assigns index 0. The Validator opens at least two auction attempts while the first member is offline. Check `attempts >= 2` and compare `offlineHead` with `first.Head` before reconnection. For public operation check `archiveOnRelayB` and the `-32601` method error in `gatewayRejection`. The next installed height is an auction won by index 0. |
| `--handover` | A pre-synced successor goes offline before activation. Compare `outgoing`, `installed` and `resumed`. Subtract the hexadecimal `balanceBefore` from `balanceAfter` for the old beneficiary. The difference is the 37 wei reveal tip. Compare `activationBlock.miner` and `successorBlock.miner`. The `active`, `retired`, `oldGateways` and `successor` readings show the lease transfer. The next block waits for the successor and uses the new beneficiary as Coinbase. |
| `--index-change` | Two requests are pending together. The first activation assigns index 0 to sequencer-b and the second assigns index 1 to sequencer-a. Compare `firstRoute` and `secondRoute` with each accepted `Entity`. Each includes `metis_getKeyUsage` at the recorded H, both configured indices and the corrected route. The script stops each node, fixes `Index` in its own `network.json`, and restarts it with its original database. Both stay online to fulfill outstanding Bids. The captured `resumed` auction has winner 1. |

To verify an export, set `run` to the printed directory. Check that `resumed.Head` equals `history/head.json` and replay the signed records into a fresh directory. The command verifies the BlockID and both roots at the exported height. Keep the RPC file alongside the history for observations that replay cannot reconstruct, including lease counts and the offline samples.

```sh
records="$run/history"
jq -e --slurpfile tip "$records/head.json" '.resumed.Head == $tip[0]' "$run/evidence.json"
build/metis-node replay signed --network "$records" --records "$records" \
  --datadir "$(mktemp -d)" --through "$(jq -er .H "$records/head.json")" \
  --expected-head "$records/head.json"
```

To resume a stopped private run, use `node tools/devnet/network.mjs restart --dir "$run"`.
Check `node tools/devnet/network.mjs status --dir "$run"` for one Gateway (`relay-a`)
and advancing heads. The launcher keeps the saved ports and Sequencer indices.
After `--handover`, the successor occupies the `validator-next` directory in place
of `sequencer-b`. Use `node tools/devnet/network.mjs stop --dir "$run"` to stop the run.

## Five-Process Core Devnet

`make core-devnet-up` starts the Validator, two Sequencers, and two dedicated Relays. Each process keeps its own identity and database under `build/core-devnet`. First startup reuses authenticated Gloas evidence, generates a local network instance ID, and starts live auctions from that instance's Genesis. Restarts reuse the same network directory. Once the Validator's H reaches 4, export as shown below, using a path that does not already exist. Both Sequencers use [adaptive pricing](#execution-limits-and-sequencer-pricing) by default. Even a candidate with transactions can bid zero Gwei. Check `tips_wei` and `zero_reason` in the quote log for profit and rounding effects. Signing and charging are subject to economic eligibility in the parent state.

```sh
make core-devnet-up
node tools/devnet/network.mjs status
```

Wait for the Validator, both Sequencers and both Relays to report heads. If a member reports `starting or unavailable`, check its startup before using it for an export. Keep the network running for the [transaction example](#send-a-local-transaction).

### Check connection progress

Build and restart all members together when switching to the [connection Status protocol](../design/network/transport.md#42-status-and-capability-negotiation). The old instance-prefixed methods cannot interoperate. Keep existing Genesis and data directories for the same network. No operator timeout settings are required. A different instance or Genesis closes the connection.

For an isolated measurement use `make devnet-fixture-build` and `node integration/devnet/progress-check.mjs`. Supply an unused base port as the optional first argument if 27820 is occupied. The check starts five local members with the source-history fixture, waits for H23 on all five and prints twenty block intervals, nearest-rank percentiles in milliseconds and failed Auction attempts. The `prepareUs` object reports the first preparation separately, nearest-rank percentiles for subsequent attempts and the slowest individual target across all attempts, in microseconds. The first attempt can include discovery before all members register. Later attempts can also include retries. The `requests` object counts outbound attempts by method and node during the sampling window. The Validator's `successfulOpenExchanges` counts completed Open calls with an accepted response. It includes retries and cannot identify distinct permanent indices. Use the M4 ten-Sequencer test for that check. Counter sampling starts after all members reach H3 and the optional Public mesh is ready. It ends after all members reach H23. The `counterWindow` field reports each member’s installed height just before the initial scrape and just after the final scrape. The twenty Validator intervals always span H3 through H23. Run `node integration/devnet/progress-check.mjs 28120 --public` separately to include two Archives and a Full node. It waits for the Full GossipSub mesh, checks H23 on all eight peers and counts requests from every member. The uninterrupted run requires more than 30 seconds of observations with zero additional Status requests and zero failed Auctions. Reconnects, deliberate faults or a 12-second stall can legitimately trigger exchanges, so measure fault recovery separately. It stops these members and removes its temporary directory. For an existing deployment compare the [Status and HeadUpdate metrics](node-observability.md#networking-and-resources) with installed heights. An idle Dialer can refresh after 12 seconds even when there are no new blocks. The Listener independently checks after 15 seconds. To exercise these timers without block production run `go test -race -count=1 -v ./p2p -run '^Test(DirectionalRefresh|SilentExchangeMinute)$'`. With aligned clocks expect five Dialer exchanges in a minute and no Listener duplicates. With the Dialer delayed expect Listener fallback around 15 seconds. See the [M4 runtime samples](../plans/m4.md#p2p-runtime-optimization) for the local five and eight member measurements.

### Exercise member restarts and export history

```sh
node tools/devnet/network.mjs stop relay-a
node tools/devnet/network.mjs restart sequencer-b
node tools/devnet/network.mjs start relay-a
node tools/devnet/network.mjs export validator --height 4 --output build/auction-export
```

### Send a local transaction

By default, the two Sequencers serve local JSON-RPC on ports 24713 and 24714. Submit the signed EIP-2718 transaction bytes to the receiving node. Fee estimation accepts the sender and encoded transaction, which may have an empty signature. The response includes `parentBlockId`, target `height`, predicted `executionTime`, `protocolVersion`, DA fee, gas estimate and balance budget. The timestamp and version are hex quantities. For an unsigned EIP-1559 estimate, set gas to zero to let the RPC simulate up to the admission limit using the prospective Coinbase. Set the gas limit before signing. Re-estimate before retrying if the parent, version, production source, Coinbase or budget changed. Eligibility may change at Jail expiry even with the same parent. Standard JSON receipt responses include the four historical fee fields. The transfer below uses a funded development account on a freshly created default devnet.

```sh
rpc="http://127.0.0.1:$(jq -er .RPC.HTTPPort build/core-devnet/sequencer-b/network.json)"
sender=0x6813Eb9362372EEF6200f3b1dbC3f819671cBA69
nonce=$(cast nonce --rpc-url "$rpc" "$sender")
raw=$(cast mktx 0x0000000000000000000000000000000000001234 --value 17 --gas-limit 500000 --gas-price 3000000000 --priority-gas-price 6 --nonce "$nonce" --chain 761001 --private-key 0000000000000000000000000000000000000000000000000000000000000003)
cast rpc --rpc-url "$rpc" metis_estimateTransactionFees "$sender" "$raw"
tx=$(cast rpc --rpc-url "$rpc" eth_sendRawTransaction "$raw" | jq -r .)
cast receipt --rpc-url "$rpc" "$tx"
```

Check the receipt's transaction hash and status. A successful execution has status 1. To inspect DA pricing, run `cast rpc --rpc-url "$rpc" metis_getDAFeeConfig`. Supply an installed consensus height as a hex quantity to inspect a historical parent. With an installed successor, `ExecutionTime` and `ProtocolVersion` use that successor's frozen `BuildContext`. At the tip, `Predicted` is true. A zero `PriceWei` is a valid price. A `PredictionError` omits the forecast price while the parent facts and any authenticated `Charged` price remain readable. `Source.L1ExecutionTime` records the Ethereum timestamp. `Charged` requires a NORMAL result and its installed parent. CL-only records incur no charge, and a snapshot anchor can lack the historical parent. When finished with the local network, run `make core-devnet-down`.

The devnet script initializes the network directory with `build/metis-devnet init`. It starts a single member with `build/metis-devnet run --dir` and `--network` specifying the member directory and network materials respectively. Use `export --network DIR` to select the same network materials when exporting. The default is `source` under the devnet root.

To create a separate devnet, pass a new `--dir` at startup. To run it alongside an existing devnet, select an unused port range with `--base-port` on first startup. Use the same directory to check status, export, restart, or stop.

### Package a replay test vector

From the repository root, pack the exported directory with the output file outside that directory. For the export above, run

```sh
bash tools/replay/pack.sh build/auction-export build/auction-history.tar.gz
```

The script preserves paths relative to the export root and writes USTAR without extended attributes, AppleDouble files or `.DS_Store`. After placing a fixture under `spec/testvectors/`, run `go test -count=1 ./tools/replay` to check all `.tar.gz` files recursively. Run `make check-replay` for the metadata check and replay suite.

## Execution limits and Sequencer pricing

Use a fresh directory for this development network. Stop the previous devnet, keep its data separate, rebuild with `make devnet-fixture-build`, then start with `node tools/devnet/network.mjs start --dir build/execution-devnet`. Recreate snapshots from that network. Every member needs the same new Genesis commitments, including native namespace 29. Old development histories and snapshots lack that leaf.

The following fragment shows the local defaults for a Sequencer's `network.json`. Restart the member after changing the file. For fixed pricing set `mode` to `fixed`. Amounts are whole Gwei. A zero local maximum leaves the protocol maximum in force. An empty block has no ordinary transactions, even when it contains KeyReveals.

```json
{
  "sequencer": {
    "bid": {
      "mode": "adaptive",
      "base_bid_gwei": 0,
      "share_bps": 7000,
      "min_profit_gwei": 0,
      "max_bid_gwei": 0,
      "bid_reserve_gwei": 0,
      "fixed": { "empty_gwei": 0, "funded_gwei": 2 }
    }
  },
  "TxPool": {
    "AccountSlots": 16,
    "AccountQueue": 64,
    "PriceBump": 10,
    "GlobalSlots": 16384,
    "GlobalQueue": 4096
  }
}
```

The `Role` field identifies the Validator or Sequencer. Omit the index for the Validator. Sequencer indices start at zero. A registered Sequencer can bid zero at MinBond if otherwise eligible. Fixed and adaptive pricing both subtract the optional `bid_reserve_gwei` from the parent BidBalance, flooring at zero, then apply MaxBid and the local maximum. Omitting the reserve is equivalent to setting it to zero. The reserve only limits new local bids. It leaves Owner withdrawals and historical validation unchanged. Bond affects eligibility and score only. The adaptive mode shares realized priority fees and counts a fully payable fixed reward only toward the profit floor. Check [local diagnostics](node-observability.md#execution-and-bid-diagnostics) before increasing traffic. Pool sizes are local settings. Governance never resizes them or tops up BidBalance.

For an explicit fixed-price raise, set `sequencer.bid.mode` to `fixed`, set `sequencer.bid.fixed.empty_gwei` and `funded_gwei` to 10 and add `"bid_updates_gwei": [12]` alongside `bid` in `sequencer`. The first response carries 10 Gwei. The Sequencer rebuilds the same transaction set for 12 Gwei and sends the complete signed candidate commitment over `auction/bid-update`. Use up to 3 strictly increasing positive amounts within the local cap. An acknowledgment confirms durable receipt. On restart the signer resumes the highest saved intent for that Open, even if the reserve increased.

For example, with 100 Gwei in BidBalance, a 30 Gwei reserve and a 200 Gwei maximum, set the initial fixed price to 10 and `bid_updates_gwei` to `[50, 70, 90]`. The Sequencer can sign 50 and 70. It stops before signing 90 and keeps the 70 Gwei candidate available for delivery.

### Increase the execution budget

**Accepted increases are irreversible.** First check `metis_getNativeConfig` at the intended consensus height. The Hub Owner can prepare a `proposeExecutionLimits` call with the SDK. Supply a configured viem public client and the deployed Hub address for this network.

```ts
import { encodeExecutionUpdate, getExecutionConfig } from "@metisl2/sdk/execution";

const current = await getExecutionConfig(client);
const data = encodeExecutionUpdate({
  targetGasLimit: 90_000_000n,
  maxTransactions: 8192n,
  maxCandidateBytes: 2_097_152n,
}, current);
```

Omit any unchanged field. Send the encoded call to L2RequestHub only after checking capacity and proof readiness. After inclusion, pass the deployed Hub address and the viem receipt logs to the SDK.

```ts
import { queuedRequests } from "@metisl2/sdk/native";
import { toHex, type Hex } from "viem";

for (const { sequence, applicant, kind } of queuedRequests(hub, receipt.logs)) {
  const request = await client.request<{
    Method: "metis_getRequest";
    Parameters: [Hex];
    ReturnType: { phase: "queued" | "consumed"; Status: Hex | null; rejectionReason: string | null } | null;
  }>({ method: "metis_getRequest", params: [toHex(sequence)] });
  console.log(sequence, applicant, kind, request);
}
```

Each submission emits one `RequestQueued`. Check the applicant and kind and retain every matching sequence, including multiple calls in one transaction. A queued item has a null CL status. Poll by sequence until `phase` is `consumed` and check `Status`. Earlier requests in the same block can change the outcome. Recheck `metis_getNativeConfig` at the acceptance height. Starting from 60,000,000, expect current gas 60,000,000 and next gas 60,058,592. Count and byte limits apply to the next Open. Only NORMAL advances actual gas.

## Rustack-backed Go Tests

With Docker running, `make test-go` starts an isolated Rustack container for the Go suite and removes it on exit. Use `bash tools/executor/kms.sh` for the focused KMS checks, or `bash tools/executor/kms.sh go test -count=1 ./internal/noderun -run '^TestKMSOperatorNormalReplay$'` to run the operator refusal and replay test alone. Build the Solidity artifacts with `make contracts-build` before running the focused suite.

## Sequencer funding and governance

Use the permanent Sequencer index, including explicit `0` for the first member. Query `metis_getSequencer` and verify the Owner. The SDK’s `getMemberAdmission` reads `sequencers(index)`, `pendingOwners(index)` and `exported()` at one installed execution block. Wait while `lastRequest > exported`. The Owner and nominee share this slot across action types. Use `prepareMemberRequest` with `nominateOwner` and a zero nominee to cancel a nomination, or specify a new address to replace it. Acceptance requires the latest nomination sequence. Exiting members may only withdraw.

Choose one action per member and wait for export before submitting the next. The Owner sends a positive whole-Gwei value to `topUp(uint64)` for Bond or `topUpBid(uint64)` for BidBalance. Use the Treasury Owner account for the separate, nonrefundable pool operation. It spends Treasury funds and sends no caller value.

```sh
cast send --rpc-url "$execution_rpc" --account "$owner_account" --value "${amount_gwei}gwei" "$hub" 'topUp(uint64)' "$index"
cast send --rpc-url "$execution_rpc" --account "$owner_account" --value "${amount_gwei}gwei" "$hub" 'topUpBid(uint64)' "$index"
cast send --rpc-url "$execution_rpc" --account "$treasury_owner_account" "$treasury" 'fundRewardPool(uint64)' "$amount_gwei"
```

In `metis_getRequest`, check `phase` first. A queued item has null CL status. A consumed member deposit with `Status = 0x1` and `depositStatus = 0x4` has already returned in full to the original payer. Treasury funding moves from Pending to Accepted. An auction NORMAL pays the funded fixed reward to the winning Sequencer’s beneficiary and the winning bid to the Validator’s beneficiary. A zero bid still earns the funded reward. A Validator NORMAL leaves the reward pool and bid balances untouched. The producer’s parent beneficiary receives priority fees and settled reveal Tips in either case.

Check `getSequencerPolicy` for `withdrawalDelaySeconds`. Use `prepareMemberRequest` with the Owner as `caller`, the explicit `sequencerIndex` and action `exitSequencer` to leave the roster. To withdraw, choose `withdrawBond` or `withdrawBidBalance` and supply a positive `amountGwei` and nonzero `recipient`. Both reserve funds at consumption and wait for maturity and FIFO payment. Confirm payment at the recipient’s address. The first member appears as `validatorIndex: "0x0"` on its execution withdrawal.

The Hub Owner can pause permission, restore an eligible member or request irreversible removal of an underbonded member. Review the Owner, active Bond and shortfall. Removal frees a slot and preserves the member’s principal rights. Previews can change before consumption.

Use `getSequencerPolicy` to read both groups and the installed roster. The fixed limit of 64 applies to registered members. Verify both `remainingSlots` and `indexSpaceExhausted` before creation. Use `preparePolicyUpdate` with the Hub Owner account. If MinBond increases and the roster is nonempty, the SDK checks for a recoverable member at the pinned height, counting members in temporary Jail. An empty roster permits the increase. Consensus checks the final roster again at consumption.

Choose `action: "proposeAuctionParameters"` and supply `minBondGwei`, `maxBidGwei`, `slashBPS` (0–10,000), `maxBondGwei` and `maxBondBoostBPS` (0–2,000). For `action: "proposeRewardParameters"` supply `fixedRewardGwei`, `jailSeconds` and `withdrawalDelaySeconds`. Use bigint for every quantity. The SDK also exports `encodeDAPricing` and `encodeKeyRevealTimeout` from `@metisl2/sdk/execution`. The Hub supplies reserved words internally.

A 2,000 basis-point boost is 20%. Equal maximum bids favor larger capped Bonds and can concentrate wins. Compare the SDK’s exact bigint scores before rounding for display. With MinBond 1,000 and MaxBid 200, consider indices 0, 2, 17 and 64 with Bonds 1,000, 3,000, 5,000 and 10,000 and bids 100, 98, 95 and 90 Gwei respectively. The winner pays the original bid.

| MaxBond (Gwei) | Boost (bps) | Winner | Validator receives (Gwei) |
| ---: | ---: | ---: | ---: |
| 10,000 | 2,000 | 64 | 90 |
| 20,000 | 2,000 | 2 | 98 |
| 10,000 | 0 | 0 | 100 |

## Validator and Sequencer Signing Keys

Each core member sets `Algorithm` to `1` and reads its ML-DSA-65 public key from `PublicKey` in `operator.json`. Encode the 1,952-byte key as 0x-prefixed hex. For a local key, set `KeyFile` to the Metis Keystore V1 file and `PasswordFile` to its password file. Relative paths resolve against the member directory. Remove `Coinbase` from operator.json. The Owner uses `configurePayout` to set the Sequencer’s RewardBeneficiary. For AWS KMS, use `KMSKeyARN` with an immutable `ML_DSA_65` key ARN in place of the two file fields. The node uses the AWS SDK credential chain and compares the backend public key with the configured value before opening the journal. An unresolved KMS signing response stops operator signing. Preserve the journal for recovery.

Devnet initialization creates `operator.key` and `operator.password` for each fixture operator. The fixture keys are public development inputs. Existing member configurations are preserved on restart. Start in a fresh directory so both chains initialize the KeyReveal fee escrow and pending requests under the approved Genesis version.

For a rotation, generate the encrypted successor key and read its consensus KeyID using the network instance from the approved manifest. The request must pay the Hub’s current fixed DA fee and the chosen Tip in Wei. Read `keyRevealDAFee()` before signing. Set the shell variables for your network instance, Hub and Escrow addresses, role index, RPC endpoints, password file, and funded Foundry account.

```sh
make metis-key-build
build/metis-key generate --algorithm ml-dsa-65 --key-file successor.key --password-file "$password_file"
build/metis-key native public --instance "$instance" --key-file successor.key --password-file "$password_file" > successor.json
key_id=$(jq -er .KeyID successor.json)
tip_wei=37
fee_wei=$(cast call --rpc-url "$execution_rpc" "$hub" 'keyRevealDAFee()(uint256)' | awk '{print $1}')
payment_wei=$(node -p 'String(BigInt(process.argv[1]) + BigInt(process.argv[2]))' "$fee_wei" "$tip_wei")
# Set refund to the address that should receive any Tip refund.
receipt=$(cast send --json --rpc-url "$execution_rpc" --account "$owner_account" --gas-limit 2000000 --value "$payment_wei" "$hub" 'setSequencerKey(uint64,(bytes32,address,uint256))' "$index" "($key_id,$refund,$tip_wei)")
```

Use `cast call --block "$execution_height"` for a historical fee. If the Hub Owner updates the fee before inclusion, a transaction using the previous fee may revert. Read the current getter and sign again. `eth_estimateGas` uses the selected execution state. `metis_estimateTransactionFees` also estimates the ordinary transaction DA fee.

Read the sequence from the Hub’s `RequestQueued` log and match it to the `KeyRevealFeeSubmitted` log for the paid DA fee and Tip. The successful submission credits the Vault immediately. At the receipt block, `metis_getFeeVaults` reports this payment in `Flows.OperationsVault.KeyRevealFees` and ordinary transaction DA in `Flows.OperationsVault.DAFeeWei`. Once a NORMAL height consumes the request, check that the pending KeyID matches the generated value. Set `reveal_rpc` to a Full, Archive or Sequencer endpoint. Use the decimal sequence for the offline CLI and the hex quantity for JSON-RPC.

At the selected block, check `OperationsVault`, `OperationsVaultBalanceWei`, `OperationsVaultOwner` and `OperationsVaultPendingOwner`. Use `Flows.OperationsVault.BridgeFees` for M→E payments. Match each Outbox `BridgeFeeCollected` to the corresponding `MessageAppended` in the same receipt. Check the balance equation in [§4.9](../design/protocol/accounting.md#49-da-and-me-operating-fund-withdrawals) using hexadecimal Wei quantities.

```sh
queued_topic=$(cast keccak 'RequestQueued(uint64,address,uint8)')
fee_submitted_topic=$(cast keccak 'KeyRevealFeeSubmitted(uint64,address,address,uint256,uint256)')
hub_logs=$(printf '%s\n' "$receipt" | jq -ec --arg hub "$hub" '[.logs[] | select((.address | ascii_downcase) == ($hub | ascii_downcase))]')
sequence_word=$(printf '%s\n' "$hub_logs" | jq -er --arg topic "$queued_topic" '.[] | select(.topics[0] == $topic) | .topics[1]')
fee_word=$(printf '%s\n' "$hub_logs" | jq -er --arg topic "$fee_submitted_topic" --arg seq "$sequence_word" '.[] | select(.topics[0] == $topic and .topics[1] == $seq) | .data[0:66]')
paid_fee_wei=$(cast to-dec "$fee_word")
sequence=$(cast to-dec "$sequence_word")
sequence_hex=$(cast to-hex "$sequence")
request=$(cast rpc --rpc-url "$reveal_rpc" metis_getRequest "$sequence_hex")
if printf '%s\n' "$request" | jq -e --arg id "$key_id" '
  .phase == "consumed" and .Status == "0x5" and .pendingKeyId == $id and
  .keyRevealFee.status == "0x2" and (.awaitingExpiryCleanup | not)
'; then
  sidecar=$(build/metis-key native reveal --instance "$instance" --key-file successor.key --password-file "$password_file" --sequence "$sequence" --hub "$hub")
  cast rpc --rpc-url "$reveal_rpc" metis_submitKeyPreimage "$sidecar"
fi
```

If the request is still `queued`, repeat the status check after the next NORMAL. Submit the sidecar only while the matching KeyID is pending and eligible for reveal. A successful `metis_submitKeyPreimage` response means the receiving node verified the SSZ Sidecar and persisted its public key. Connected nodes announce its KeyID and exact PoP commitment and fetch missing Sidecars through the configured peers and Gateways. Check `pendingSinceH` and `expiresAtH` in `metis_getRequest`. A reveal can install only before `expiresAtH`. If consensus-only heights reach the deadline, `awaitingExpiryCleanup` is true until a NORMAL installs the Expired status (`0x7`). Check the installed request and role at a subsequent height. Correct and resend any rejected Sidecar submission. Resubmit if every node holding the reveal loses its in-memory queue before inclusion. All three request types share 64 `PendingKey` slots. A NORMAL can include up to 16 reveals. The Hub stops accepting ordinary requests at 120 queued entries. Only the six reserved request kinds may fill the queue to 128. At capacity, transactions that enqueue requests revert until a NORMAL exports the next prefix. A request rejected at the PendingKey limit makes the Tip and any creation Bond refundable. When querying an earlier height, the SDK returns the recorded outcome at that height. It checks the latest request for `canClaimBond` and `canClaimTip` so a later payment disables the corresponding action. The Vault retains the DA fee. [Two-stage key activation](../design/protocol/governance.md#two-stage-key-activation)

For funded creation, the Hub Owner grants the intended applicant a one-time authorization. The applicant submits to the Hub and pays the whole-Gwei bond plus the fixed Hub fee and chosen Wei tip. Check `metis_getNativeConfig` for `minBondGwei` and subtract the length of `registeredSequencerIndices` from the fixed limit of 64. Both admission and activation check available capacity and the minimum Bond. Admission reserves no slot. A failed activation after a valid reveal makes the Bond refundable and pays the reveal Tip to Coinbase. The Vault retains the DA fee. Set `applicant_account` to the applicant's funded Foundry account and supply the refund and reward beneficiary addresses.

```sh
cast send --rpc-url "$execution_rpc" --account "$hub_owner_account" "$hub" 'authorizeSequencerCreation(address)' "$applicant"
cast rpc --rpc-url "$execution_rpc" metis_getKeyRevealAdmission "$applicant" | jq -e '.creationAuthorized'
fee_wei=$(cast call --rpc-url "$execution_rpc" "$hub" 'keyRevealDAFee()(uint256)' | awk '{print $1}')
payment_wei=$(node -p 'String(BigInt(process.argv[1]) + BigInt(process.argv[2]))' "$fee_wei" "$tip_wei")
creation_value=$(node -p 'String(BigInt(process.argv[1]) + BigInt(process.argv[2]) * 1000000000n)' "$payment_wei" "$bond_gwei")
receipt=$(cast send --json --rpc-url "$execution_rpc" --account "$applicant_account" --gas-limit 2000000 --value "$creation_value" "$hub" 'createSequencer(address,uint64,(bytes32,address,uint256))' "$beneficiary" "$bond_gwei" "($key_id,$refund,$tip_wei)")
```

When a submission reverts, decode the returned data with the ABI from the compiled Hub or Escrow artifact. The Hub reports `InvalidKeyRevealFeePayment(uint256,uint256,uint256)` with the supplied Wei, current DA fee and requested Tip for rotation or appointment. `InvalidCreationFeePayment(uint256,uint256,uint256)` reports the portion supplied above the bond, the current DA fee and the requested tip. Read the Hub fee again when the current fee differs from the price used to construct the payment.

For Validator appointment, use the Hub Owner account, a nonzero beneficiary and refund address, and the freshly calculated `payment_wei`.

```sh
receipt=$(cast send --json --rpc-url "$execution_rpc" --account "$hub_owner_account" --gas-limit 2000000 --value "$payment_wei" "$hub" 'appointValidator(address,(bytes32,address,uint256))' "$beneficiary" "($key_id,$refund,$tip_wei)")
```

For either creation or appointment, repeat the log extraction and reveal steps above with the new `receipt`. An appointment using the current Validator KeyID updates the beneficiary immediately upon CL acceptance. Its Tip becomes refundable and it needs no reveal.

Anyone can increase the Tip or claim a refundable Tip. The record’s fixed address receives the entire Tip refund, including any sponsored amount. Before increasing a Tip, check the fee at the installed CommonHead. The `metis_getCommonHead` response includes the hex quantity `height` for full-width height arithmetic. For a PendingReveal fee, check the request at that same height and increase only while the next height is below `expiresAtH`. The SDK's `prepareCheckedKeyRevealTipIncrease` performs that precheck. The installed state can change before the transaction executes.

```sh
cast rpc --rpc-url "$reveal_rpc" metis_getKeyRevealFee "$sequence_hex"
cast send --rpc-url "$execution_rpc" --account "$payer_account" --value "$extra_tip_wei" "$escrow" 'increaseKeyRevealTip(uint64)' "$sequence"
```

Rejection, a beneficiary-only Validator update, expiry and automatic rotation cancellation make the Tip refundable. The Vault retains the DA fee paid on submission. To abandon a request, withhold its Reveal and wait for expiry. Successful ownership acceptance or Exit automatically cancels a still-pending rotation. A rejected or expired creation can also have a refundable Bond via `claimRefund(uint64)`. Fee status codes are `0x1` PendingAdmission, `0x2` PendingReveal, `0x3` Settled, `0x4` Refundable, and `0x5` Refunded. `refundableWei` reports the amount assigned to the fixed refund recipient.

```sh
cast rpc --rpc-url "$reveal_rpc" metis_getRequest "$sequence_hex" | jq -e '.keyRevealFee.status == "0x4"'
cast send --rpc-url "$execution_rpc" --account "$payer_account" "$escrow" 'claimKeyRevealFeeRefund(uint64)' "$sequence"
```

The TypeScript SDK exports `getKeyRevealDAFee`, `getKeyRevealFee`, `getKeyRequestStatus`, `getKeyRevealAdmission`, `getPendingSequencerRotation` and transaction builders from `@metisl2/sdk/key-reveal`. Pass `sequencerIndex` to `prepareSequencerKeyRotation`. All three key builders group `keyID`, `refund` and `tipWei` into the payable tuple. Use the SDK’s `keyRevealFeeSubmitted` ABI to decode the paid DA fee from the Hub receipt. `getKeyRevealFee` reads the Escrow Tip record. Pass an execution block number to `getKeyRevealDAFee` to read that Hub price. The native RPC readers report the CommonHead they used and accept a consensus height so their results can be compared at one installed height.

Once the installed state binds the successor, resolve any outstanding signing duties and stop the outgoing member. Set `Algorithm`, `PublicKey` and the key source in `operator.json` to the successor values. For a new key, create the journal directory with `mkdir -m 700 "$member_dir/signer-successor"`, where `member_dir` is the node data directory, and set `"SignerJournal":"signer-successor"`. If the successor key was used previously, select its original journal. Restart with the same node data directory and keep the outgoing journal, which defaults to `signer`. Keep the selected journal path for future restarts with the same key. A journal already bound to a different key or network rejects startup. [Signing node recovery](full-and-archive.md#restarting-a-retired-signer)

## Public Devnet

Build the node from the repository root, then use `--public` to start the core members, two Archives, and a Full node. Use the same mode and directory for status and shutdown.

```sh
make devnet-fixture-build
node tools/devnet/network.mjs start --public --dir build/public-devnet
node tools/devnet/network.mjs status --public --dir build/public-devnet
node tools/devnet/network.mjs stop --public --dir build/public-devnet
```

The generated observer configurations set `History.Mode` to `archive` for `archive` and `archive-b`, and `full` for `full`. To refresh a stopped devnet created with the earlier configuration schema, rerun `build/metis-devnet init` with the same root, mode, and port range. Initialization reuses existing identities.

The public devnet starts `archive`, `archive-b`, and `full` by default. Once the Full node installs the target height, run `node tools/devnet/network.mjs prune --public full --from 2 --to 4` to prune historical Witness data in the inclusive range. Use the same `--dir` if you specified a custom directory. The command resumes verification from the last committed progress for each archive. On success, it returns the range, both archive PeerIDs, and the verified Common Head at the end of the range.

### Gateway Retention

A Gateway defaults to `archive`. To start it in `full` mode, stop it, set `History.Mode` to `"full"` in its `network.json`, and restart it. The same settings for Witness windows, state windows and finalized checkpoints apply to a Full Gateway and a Full observer. Pin two Archive PeerIDs in `Archives` before enabling automatic or manual Witness pruning. With public networking enabled, a Gateway can discover those peers through the DHT. A private Gateway uses existing connections to the configured peers. The Gateway waits for archive verification before reclaiming data.

Use `metis-node status --datadir DATA` to inspect retention coverage and waiting reasons. `metis-node history prune-witnesses --datadir DATA --from H1 --to H2` runs the verified Witness pruning procedure on a Full Gateway. Keep the pinned Archives reachable for core members that need old Witnesses to catch up through finalized or signature-proven ranges. The Gateway can relay these downloads for verified heights. [Full history and state retention](full-and-archive.md#history-retention)

A Gateway can relay an UPDATE after releasing its native Source even while its local execution Witness is present. It keeps the ordered finalized Manifest and checks the Archive coverage for that height. Follow [native L1 History retention](full-and-archive.md#native-l1-history-retention) before setting a positive `History.HistoryWitness` window. Its default is zero.

### Signing Member Retention

Validator and Sequencer members default to `archive`. To cap the number of stored state Witnesses, stop the member, merge `{"Mode":"full","Witness":1024}` into `History` in its `network.json`, and restart it. Omit `Witness` to use 1,024 heights. Set it to zero to disable automatic eviction. Keep `CLState` and `State` omitted or zero. Signing recovery uses complete CL/EL state and the signer journal, and the node rejects positive state windows for a signing member.

Check `metis_witness_pruned_through_height` on the member's metrics endpoint. The local `/committed/<height>` endpoint still serves retained signed history after the corresponding state Witness has aged out of `/archive/<height>`. Use an Archive with coverage of the height for historical Witness queries. The separate finalized signature-retirement settings continue to govern original signatures and signer duties.

The separate `History.HistoryWitness` setting also defaults to zero for signing members. A positive Full window requires the original signer journal, both DA mounts and a verified native copy under each mount's `native/` directory. Follow [native L1 History retention](full-and-archive.md#native-l1-history-retention). Do not open direct public Archive connections on a hidden member.

## Contract execution environment

On Metis, `block.prevrandao` always returns zero and provides no entropy. Never use it to generate randomness or detect the Merge. Hashing this constant adds no entropy. Check branches that assume a nonzero value before porting a contract.

For NORMAL blocks, `block.coinbase`, RPC `miner`, address warming and execution tips use the same parent RewardBeneficiary. Several Sequencers can share this address. Use the signed SequencerIndex and its authorized key to identify the producer. Historical calls use the selected header. A candidate estimate uses the configured member index and the current installed parent. A future winner can differ. Crediting fees does not invoke recipient code, but an explicit CALL can.

## Public RPC

On a public Full node, use `eth_blockNumber`, `eth_getBlockByNumber`, `eth_getBlockByHash`, and `eth_getTransactionByHash` to locate transactions. Use `eth_getBalance` and `eth_call` to read balances and Registry permissions at the same execution block. `txpool_contentFrom` returns the currently executable and queued nonces for a sender.

`eth_getBlockAccessList` returns the persisted EIP-7928 BAL for the requested execution block as a JSON array. `eth_getBlockAccessListRaw` returns the same BAL as hexadecimal RLP. Both accept a block number, hash, tag, or object with `blockNumber` or `blockHash`, as in `cast rpc eth_getBlockAccessListRaw latest`. Hash lookups only read the published canonical chain. Compare the Keccak-256 hash of the RLP with `blockAccessListHash` in the execution header. Requests for `pending`, unpublished blocks, the Genesis block, or a snapshot anchor without the BAL bytes return `null`. A stored empty BAL returns `[]` or `"0xc0"`. When a block-number query on a snapshot node targets an on-chain height before its local execution header window, it returns `execution header unavailable`. [RPC Specification](../design/protocol/node.md#851-rpc-boundary) / [Acceptance Evidence](../plans/m4.md#block-access-list-rpc)

Wallets can use `eth_feeHistory` to query base fees, gas usage ratios, and priority-fee percentiles over an installed execution range. The `safe` and `finalized` tags use authenticated execution heights. The range starts no earlier than this chain's execution Genesis. [Historical Fee Acceptance](../plans/m4.md#historical-fees-for-wallets)

See the check commands and expected results in [M4 Acceptance Evidence](../plans/m4.md#acceptance-evidence).

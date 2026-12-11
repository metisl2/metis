# Deploy L1 settlement and bridge contracts

Run the commands from the repository root with the locked dependencies installed. `make contracts-build` produces the Solidity artifacts for both stages. Set `L1_RPC_URL` to an execution endpoint that serves block zero, transaction receipts and historical contract state. Supply the wallet through Foundry signing options such as `--account metis-deployer` or `--ledger`. Reserve the deployer's nonce sequence for the deployment.

## Settlement

Prepare the approved fresh Genesis directory as described in [Genesis and Local Ethereum L1](genesis-and-l1.md). Save the following settings as `settlement.json`, substituting approved values for the placeholders. Select the hardfork active on the target L1 for simulation. The code deployed comes from the repository's pinned Solidity build.

```json
{
  "genesisDirectory": "network",
  "hardfork": "osaka",
  "deployer": "<signing address>",
  "nonce": 0,
  "owner": "<L1 business owner>",
  "upgradeOwner": "<independent proxy upgrade owner>",
  "historyInstance": "<bytes32>",
  "historyProfile": "<bytes32>",
  "settlementProfile": "<approved production Profile ID>",
  "proofConfig": {
    "aggregationVkey": "<bytes32>",
    "rangeVkeyCommitment": "<bytes32>",
    "daVkeyCommitment": "<bytes32>",
    "signatureVkeyCommitment": "<bytes32>",
    "rollupConfigHash": "<bytes32>"
  },
  "rangeVerifier": {"address": "<address>", "codeHash": "<approved runtime keccak256>"},
  "finalityVerifier": {"address": "<address>", "codeHash": "<approved runtime keccak256>"},
  "publishers": ["<DA publisher>"],
  "provers": ["<prover>"]
}
```

`proofConfig` is the proof configuration the Settlement is initialized with: the Ziren key of the aggregation program, the commitments to the range, DA and Signature program keys and the rollup configuration hash. `rangeVerifier` is the Ziren verifier. The Profile commits to that configuration and the verifier's `VERIFIER_HASH`, the source schedule and the exact HistoryRegistry deployment, including its Ethereum genesis hash. The HistoryRegistry is the first CREATE from the configured deployer nonce, so release engineering can derive its address before building the finality adapter. Use the [canonical Profile encoding](../design/contracts/settlement.md#72-production-profile-binding) to prepare the Profile and pin the reviewed verifier and adapter runtimes. The finality adapter exposes `profileID()`. A change to the HistoryRegistry address or parameters, source schedule, genesis proof configuration or verifier requires recalculating the Profile and approving a matching finality adapter. A proof configuration approved after deployment, through `upgradeAndCall` with the current implementation and `approveProofConfig` as data, changes neither the Profile nor the implementation. The external production delivery and real proof gate precede target deployment. [Production gates](../release.md#release-gates)

Use `cast nonce "$DEPLOYER" --block pending --rpc-url "$L1_RPC_URL"` for the starting nonce. The tool derives the chain identity, settlement anchor, DA source profile schedule and configured Outbox domains from the Genesis package. It checks the reconstructed commitments against the approved file. A bridgeless Genesis supports settlement alone.

```sh
make contracts-build
node tools/deployment/l1.mjs plan settlement settlement.json build/deployment/settlement
jq '{contracts, genesisBindings, ownerActions}' build/deployment/settlement/plan.json
node tools/deployment/l1.mjs broadcast build/deployment/settlement --account metis-deployer
```

When a separate business owner grants the DA roles, the plan lists each destination and exact calldata in `ownerActions`. After the deployment transactions have mined, execute these calls through that owner's governance mechanism, then run `export`. Export checks every configured grant, the implementation and both owners together at the recorded authorization block. A pending ownership transfer blocks export. The settlement stage verifies HistoryRegistry, the proof verifier bindings, the settlement implementation and transparent proxy, the accepted-finality verifier and their governance.

## Bridge and Genesis bindings

A fresh Genesis with a bridge pins the settlement, Hub, Dispatcher and METIS identities. To prepare a new instance with these circular dependencies:

1. Start a disposable `anvil --fork-url "$L1_RPC_URL" --fork-block-number "$BLOCK" --chain-id "$L1_CHAIN_ID"` at the deployment starting state. Point `L1_RPC_URL` to this fork. Prepare a candidate manifest containing the intended GenericBridge parameters and the same L2 chain ID and network instance as the preliminary fresh package. Add `candidateManifest` pointing to it in both stage settings. This rehearsal can use the preliminary L2 runtime hashes because the final L2 hashes are initializer storage on L1.
2. Plan and broadcast settlement on the fork. Execute any separate owner grants there. Set `settlementDirectory` to the verified fork deployment and use the ensuing deployer nonce for the bridge plan. Preserve the same order of transactions by that deployer on the target. The bridge plan only needs simulation to produce its Genesis bindings.
3. Merge the two plans into the candidate manifest in a fresh network directory containing the approved authority and evidence. Generate the execution allocation from the matching precompiled contracts and review the new commitments.

```sh
jq --slurpfile s rehearsal/settlement/plan.json --slurpfile b rehearsal/bridge/plan.json \
  '.GenericBridge += ($s[0].genesisBindings + $b[0].genesisBindings)' \
  candidate.json > network/manifest.json
go run ./cmd/metis-node genesis generate --network network --artifacts contracts/out > network/candidate-commitments.json
```

4. Publish the reviewed `network/candidate-commitments.json` as `network/commitments.json`. On the target, remove `candidateManifest`, use the approved final `genesisDirectory`, restore the original starting nonce and plan settlement in a new directory. Broadcast and verify it. Repeat the bridge plan with its target settlement directory and expected nonce. A chain, code hash, Genesis binding or nonce mismatch requires a new plan. A changed deployer nonce can also require regenerating Genesis.

The bridge settings use the following fields. Fees are denominated in wei, wei per canonical byte and wei per billed gas unit.

```json
{
  "genesisDirectory": "network",
  "settlementDirectory": "build/deployment/settlement",
  "hardfork": "osaka",
  "deployer": "<signing address>",
  "nonce": 0,
  "owner": "<L1 bridge business owner>",
  "upgradeOwner": "<independent bridge upgrade owner>",
  "metis": {"address": "<existing METIS>", "codeHash": "<approved runtime keccak256>"},
  "baseFee": "1",
  "perByteFee": "1",
  "perGasFee": "1"
}
```

```sh
node tools/deployment/l1.mjs plan bridge bridge.json build/deployment/bridge
node tools/deployment/l1.mjs broadcast build/deployment/bridge --account metis-deployer
jq '.contracts | map_values(.address)' build/deployment/bridge/addresses.json
```

The bridge stage includes the previously verified settlement records. It installs the escrow, Hub, Dispatcher, asset registry, caller factory and ERC20 adapter, and verifies the canonical NativeTransfer deployment at its fixed factory. The bridge stage also compares all four Genesis anchor roots, the source profile schedule and Outbox activation height with the installed settlement. Both bridge directions start disabled. Backing and activation on the target follow the separate release gates.

## Export and recovery

`plan.json` contains simulated addresses, runtime hashes and the transaction sequence. `addresses.json` is published atomically after verification of every successful receipt against the plan and RPC. Each entry contains the address, runtime hash and reuse flag. New deployments carry the initcode hash, creating transaction hash and block number. Each proxy also records its implementation, ERC-1967 admin and admin owner. The deployment block identifies the historical state used to verify initialization. Separate owner grants are checked at the recorded authorization block.

Keep each stage's `plan.json`, `broadcast/` and private Foundry `cache/` together for recovery. After an interrupted submission, resume the same journal with the original signer. After successful submission, the independent exporter can read a specific broadcast file without a signer. It can run again after bridge activation using the recorded deployment blocks. On the local two-node L1, use the archive endpoint from `sources.json.el1` for later exports.

```sh
node tools/deployment/l1.mjs resume build/deployment/bridge --account metis-deployer
node tools/deployment/l1.mjs export build/deployment/bridge \
  "build/deployment/bridge/broadcast/DeployL1.s.sol/$L1_CHAIN_ID/bridge-latest.json"
```

For local acceptance, `bash tools/deployment/check.sh` exercises the deployment and exporter on Anvil. The existing DA and bridge scenarios call the same Foundry stages and additionally prepare their funded accounts, development proof verifiers, tokens and scenario-specific METIS backing. Their existing `route.json` and `bridge.json` remain the inputs to the DA tools and Executor.

To recover an interrupted local deployment, rerun the same local entry point with its original work directory and scenario. It reuses the approved Genesis and resumes the saved Foundry journal. Local account funding and METIS backing are transactions in that journal. A completed journal can regenerate the route files without sending funds again.

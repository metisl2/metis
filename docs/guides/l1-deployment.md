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
  "settlementProgram": {
    "aggregationProgramID": "<bytes32>",
    "childProgramsCommitment": "<bytes32>",
    "verificationKeyCommitment": "<bytes32>",
    "backendJournalSchema": "<bytes32>"
  },
  "rangeVerifier": {"address": "<address>", "codeHash": "<approved runtime keccak256>"},
  "publishers": ["<DA publisher>"],
  "provers": ["<prover>"]
}
```

The Profile commits to the approved program, source schedule, HistoryRegistry proxy and Ethereum genesis hash. For a starting deployer nonce `n`, predict the Registry implementation at `n` and the proxy at `n + 1`. Use the proxy in the [canonical Profile encoding](../design/contracts/settlement.md#72-production-profile-binding). Pin the reviewed Range adapter and check its `profileID()`. Recompute the Profile and approve a matching adapter if the proxy, its configuration, source schedule, program or journal changes. The external production delivery and [real proof gate](../release.md#release-gates) precede target deployment.

Use `cast nonce "$DEPLOYER" --block pending --rpc-url "$L1_RPC_URL"` for the starting nonce. The tool derives the chain identity, settlement anchor, DA source profile schedule and configured Outbox domains from the Genesis package. It checks the reconstructed commitments against the approved file. A bridgeless Genesis supports settlement alone.

```sh
make contracts-build
node tools/deployment/l1.mjs plan settlement settlement.json build/deployment/settlement
jq '{contracts, genesisBindings, ownerActions}' build/deployment/settlement/plan.json
node tools/deployment/l1.mjs broadcast build/deployment/settlement --account metis-deployer
```

When a separate business owner grants the DA roles, the plan lists each destination and exact calldata in `ownerActions`. After the deployment transactions have mined, execute these calls through that owner's governance mechanism, then run `export`. Export checks every configured grant, the implementation and both owners together at the recorded authorization block. A pending ownership transfer blocks export. The settlement stage verifies HistoryRegistry, the Range verifier, both transparent proxies, their implementations and administration.

Reserve the deployer nonce for the Registry implementation, followed by the Registry proxy. The development fixture consumes the next nonce. With an external approved Range verifier, Settlement implementation and proxy follow immediately. Each proxy creates its own ProxyAdmin. Check the admin slots and owners, Registry immutable getters, implementation hashes and proxy storage at export. Regenerate Genesis, source routes and wallet configuration from this plan.

For a bridge network, compare the Settlement, HistoryRegistry, Hub and Dispatcher proxies with the approved Genesis bindings. At the same Ethereum block, check each proxy's runtime code hash, ERC-1967 implementation address and implementation runtime code hash. These identities apply at every height. Before enabling transfers, compare `sourceDomain()` on each Dispatcher with the source Outbox on the opposite chain. The L1 export checks the Dispatcher against the domain approved for Settlement. The L2 package reader verifies its Dispatcher directly from the execution dump. Regenerate the network package, route export and wallet configuration together for a new deployment.

A ProxyAdmin transaction cannot update the approved identities. If an implementation differs, halt activation or pause new sends and reconcile outstanding messages, registration proofs and refund obligations. Existing sends do not check the remote implementation on every append. Replacing a bound implementation requires a separately approved protocol change with historical proof support. Each direction uses one fixed Outbox instance for the deployment.

### Check the settlement export

After all deployment transactions and required owner actions have succeeded, read the saved broadcast using the original stage directory and L1 RPC.

```sh
stage=build/deployment/settlement
node tools/deployment/l1.mjs export "$stage"
jq '{genesisHash, authorizationBlock, settlement: .contracts.Settlement}' "$stage/addresses.json"
jq '.genesisBindings.SettlementProfile' "$stage/plan.json"
```

The exporter writes `addresses.json`. If submission stopped partway through, [resume the original journal](#export-and-recovery). For the [DA route](da-settlement.md#prepare-the-publication-inputs), check the following fields against the same approved deployment.

| Route fields | Source |
| --- | --- |
| `genesisHash`, `network` | Corresponding fields in `addresses.json`. |
| `address`, `proxyCodeHash`, `fromBlock` | `contracts.Settlement` in `addresses.json`. Use its `address`, `codeHash` and decimal string `blockNumber`. |
| `implementation`, `implementationCodeHash` | `contracts.SettlementImplementation.address` and `.codeHash` in the same record. |
| `registry`, `registryCodeHash` | `contracts.HistoryRegistry.address` and `.codeHash` of the proxy. |
| `registryImplementation`, `registryImplementationCodeHash` | `contracts.HistoryRegistryImplementation.address` and `.codeHash` for the pinned implementation. |
| `historyInstance`, `historyProfile` | `genesisBindings.HistoryInstance` and `genesisBindings.HistoryProfile` in `plan.json`. |
| `rangeVerifier` | `contracts.RangeVerifier.address`. |
| `instance`, `settlementProfile` | `genesisBindings.SettlementInstance` and `genesisBindings.SettlementProfile` in `plan.json`. |
| `outboxDomain` | Use the fixed Metis source domain from the approved Genesis in both deployment stages. Use zero when no Outbox is configured. |
| `execution`, `beacon` | Operator-supplied EL and CL endpoints for this Ethereum network. |

The [local DA deployment](../../tools/da/deploy-local.mjs) shows how the scenario assembles its route. Use the approved Profile and addresses for your deployment.

## Bridge and Genesis bindings

A fresh Genesis with a bridge pins the Settlement, HistoryRegistry, Hub, Dispatcher and METIS identities. To prepare a new instance with these circular dependencies:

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

The bridge plan derives the L1 Dispatcher’s source descriptor from Genesis and passes it only to the implementation constructor. The proxy initialization takes the owner and the L2 Outbox code hash. Regenerate any unbroadcast plan that encodes the former three-argument initializer.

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

The bridge stage includes the previously verified settlement records. It installs the escrow, Hub, Dispatcher, asset registry, caller factory and ERC20 adapter, and verifies the canonical NativeTransfer deployment at its fixed factory. The bridge stage also compares all four Genesis anchor roots, the source profile schedule and fixed Outbox domain with the installed settlement. Both bridge directions start disabled. Backing and activation on the target follow the separate release gates.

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

## Register a standard ERC20

1. Select the L1 underlying, both network identities and approved adapters. Read the actual underlying code hash and precision. Derive the AssetID from the L1 network identity, standard ERC20 type and underlying address. On a migrated chain, register the approved earlier historical versions in order.
2. For a first standard listing, identify the release that installed the current L2 Registry. Compare the runtime code hash at `L2AssetAdapterRegistry` with the approved deployment record. Use a clean checkout of that release with its pinned Foundry, compiler and dependencies. Run `make contracts-build` with the default profile and `node --test tools/bridge/standard-token.test.mjs` there. The tool reads `contracts/out/BridgedERC20.sol/BridgedERC20.json` relative to its own checkout. The test checks the release vector. Before spending gas, verify that the artifact’s `bytecode.object` (creation code, excluding the `0x` prefix) is embedded in the installed Registry runtime returned by `eth_getCode`. Stop on any mismatch.

   In that same checkout, use `standardTokenDeployment(assetId, underlying, name, symbol, decimals)` from [the deployment tool](../../tools/bridge/standard-token.mjs). It returns the factory, calldata and predicted L2 address. Any funded L2 account may submit that calldata to the factory with zero value. An existing deployment at the predicted address can be reused. Check its code, immutable underlying, precision and display metadata. The first accepted address permanently identifies the standard representation.
3. Prepare the same complete `ERC20Mapping` for both Registry owners. Review the L1 precision against the L2 constructor parameters and simulate `register(mapping)` on both chains from their respective owners before signing. Each owner submits its local transaction. Compare the returned `route(assetId, version).commitment` from both registries and read `standardRepresentation(assetId)` on L2. Record the deployment address and both registration receipts.
4. For deposits, have the L2 Dispatcher owner call `prepareAsset`, then the L1 Hub owner call `enableAssetSending` with the exact Accepted record and L2 readiness opening after the network launch gate. For withdrawals, have the L1 Dispatcher owner prepare, then the L2 Outbox owner enable with the applied L1Origin and historical proxy/storage openings. See the [two-direction DUSD rehearsal](../../tools/bridge/asset-step.mjs).
5. For a later ordinary version, reuse the bound L2 address, submit the revised descriptor and repeat preparation and activation. Verify the replacement withdrawal route is enabled before closing the old one. Keep original envelopes and historical proofs for in-flight delivery and refunds. Each approved historical representation must retain its own eligible redemption path.

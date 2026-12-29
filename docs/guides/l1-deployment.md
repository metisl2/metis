# Deploy L1 settlement and bridge contracts

Run the commands from the repository root with the locked dependencies installed. `make contracts-build` produces the Solidity artifacts for both stages. Set `L1_RPC_URL` to an execution endpoint that serves block zero, transaction receipts and historical contract state. Supply the wallet through Foundry signing options such as `--account metis-deployer` or `--ledger`. Reserve the deployer's nonce sequence for the deployment.

## Settlement

Prepare the approved fresh Genesis directory as described in [Genesis and Local Ethereum L1](genesis-and-l1.md). Save the following settings as `settlement.json`, substituting approved values for the placeholders. Deployment simulations use Amsterdam. Verify that the target L1 activated Amsterdam and Gloas at genesis. The code deployed comes from the repository's pinned Solidity build.

```json
{
  "genesisDirectory": "network",
  "deployer": "<signing address>",
  "nonce": 0,
  "owner": "<L1 business owner>",
  "upgradeOwner": "<independent proxy upgrade owner>",
  "historyInstance": "<bytes32>",
  "settlementProgram": {
    "aggregationProgramID": "<bytes32>",
    "childProgramsCommitment": "<bytes32>",
    "verificationKeyCommitment": "<bytes32>",
    "backendJournalSchema": "<bytes32>"
  },
  "guestHistory": {
    "genesisHash": "<Ethereum execution genesis hash>",
    "historyVersion": 1,
    "slotsPerEpoch": 32,
    "settlementProgramCommitment": "<approved bytes32>"
  },
  "rangeVerifier": {"address": "<address>", "codeHash": "<approved runtime keccak256>"},
  "publishers": ["<DA publisher>"],
  "provers": ["<prover>"]
}
```

Use `cast nonce "$DEPLOYER" --block pending --rpc-url "$L1_RPC_URL"` for the starting nonce. For nonce `n`, predict the Registry implementation at `n` and its proxy at `n + 1`. Run `node tools/deployment/l1.mjs derive settlement.json` with the Genesis package, deployment nonce and program inputs. You can omit `rangeVerifier` during this offline step. The command prints `predictedHistoryRegistry`, `settlementProgramCommitment`, `scheduleCommitment` and `proofConfigHash`.

The verifier release approves the proof program and the 256-byte `ProofConfigHash` preimage. The following list gives the eight static words in ABI order.

1. `D("METIS_SETTLEMENT_PROFILE_CONFIG_V1")`
2. `uint32(ProtocolVersion)`
3. `uint32(DACodecVersion)`
4. `D("METIS_DA_BLOB_KZG_V1")`
5. `D("METIS_BLOB_ROOT_V1")`
6. `uint32(HistoryVersion)`
7. `SettlementProgramCommitment`
8. `D("METIS_SETTLEMENT_PUBLIC_VALUES_V2")`

Here `D(label)` is the Keccak-256 digest of the label bytes. Each `uint32` occupies the final four bytes of its word, big-endian, after 28 zero bytes. Compute Keccak-256 of the entire ABI preimage. Changing the network, deployer nonce, Registry parameters or activation time leaves this hash unchanged for the same versions and program. Check the adapter address, runtime hash and `proofConfigHash()` against the approved release. Compare the initial schedule prefix independently and add both approved values as `proofConfigHash` and `scheduleCommitment` in `settlement.json`. The [real proof gate](../release.md#release-gates) precedes target deployment.

Obtain `guestHistory` from a separate review of the exact Guest release. It must bind the same program commitment and the approved rules for the Ethereum execution genesis and history version. Compare these inputs to the selected Registry and Beacon preset. Use 8 slots per epoch for minimal or 32 for mainnet. Copying Registry getters into this approval would defeat the comparison. Recheck the deployment and Guest rules whenever either changes.

The 896-byte public values bind the network, Settlement instance, proof configuration, schedule prefix, ordered Batch commitment, folded replay, range publication commitment and checkpoint ID separately. Parent and post anchors start at offsets 256 and 576. The checkpoint ID covers eight static ABI words in order, from `D("METIS_HISTORY_CHECKPOINT_V1")` through Ethereum execution genesis, Registry instance, finalized epoch and slot, Beacon block and state roots, and history version. The final word at `[224,256)` is a zero-padded big-endian `uint32`. The history rules independently fix the Beacon preset. Deployment simulation uses Amsterdam. Use a fresh chain with Amsterdam active on block 0 and Gloas active in epoch 0. Remove the old activation and simulation selectors before creating a new plan.

For a target release, perform the [registered schedule comparison](genesis-and-l1.md#check-the-protocol-schedule) before approving the plan. The initial Registry implementation reports `historyVersion() == 1`. The planner reads the four Genesis commitments, initial protocol version and approved timestamp schedule, predicts the Registry proxy and computes the [three commitments](../design/contracts/settlement.md#72-production-configuration-binding). Supply the independently approved hashes above. The client registration supplies the versions and activation times. A V1 deployment can have an empty upgrade list. A bridgeless Genesis supports settlement alone.

```sh
make contracts-build
go run ./cmd/metis-node genesis inspect protocol-schedule --network network
node tools/deployment/l1.mjs plan settlement settlement.json build/deployment/settlement
jq '{contracts, genesisBindings, ownerActions,
     approvedInputs: (.config | {network, genesisHash, historyInstance,
       slotsPerEpoch, initialProtocolVersion, upgradeTimestamps,
       upgradeVersions, historyVersion, scheduleCommitment,
       settlementProgramCommitment, proofConfigHash, guestHistory, anchor})}' \
  build/deployment/settlement/plan.json
```

Compare the printed values with the separately approved deployment record, verifier artifacts, approved Genesis bindings and planned roles. Preserve exact decimal timestamps when reviewing uint64 values. The simulation checks the proof configuration against the Registry history version and verifier. Its output alone cannot establish deployment approval. Stop before signing on any difference. Investigate the inputs and generate a fresh plan if they change.

```sh
node tools/deployment/l1.mjs broadcast build/deployment/settlement --account metis-deployer
```

When a separate business owner grants the DA roles, `broadcast` can exit with `owner … must call setDAPublisher(…,true)` after all deployment transactions have succeeded. The export check stops before writing `addresses.json`. Preserve the stage directory and Foundry journal. Check the receipts against the plan before sending anything else. For incomplete deployment transactions follow [journal recovery](#export-and-recovery).

Once the deployment receipts are complete, inspect `jq '.ownerActions' build/deployment/settlement/plan.json`. Have the planned owner execute each outstanding grant through its governance mechanism using the exact destination and calldata. Wait for successful receipts, then [run `export`](#check-the-settlement-export) on the same stage. Repeating the deployment is unnecessary. Export checks every configured grant, the implementation and both owners together at the recorded authorization block. A pending ownership transfer blocks export. The settlement stage verifies HistoryRegistry, the Range verifier, both transparent proxies, their implementations and administration.

Export checks the Registry parameters, Genesis anchor, initial protocol version, verifier, proof configuration and empty schedule commitment at the recorded deployment and authorization blocks. It checks role grants at the authorization block. Both blocks must have zero installed upgrades. The original plan may already list approved future activations. Each needs a separate [governance append](#append-a-protocol-version) after export. Planning, broadcasting or resuming a fresh deployment fails if the first activation has already reached the one-second prebuild window. At both recorded blocks, that activation must also exceed the block timestamp plus one second and the latest accepted execution time. Preserve the journal and investigate any mismatch before retrying.

Reserve the deployer nonce for the Registry implementation, followed by the Registry proxy. The development fixture consumes the next nonce. With an external approved Range verifier, Settlement implementation and proxy follow immediately. Each proxy creates its own ProxyAdmin. Check the admin slots and owners, Registry immutable getters, implementation hashes and proxy storage at export. Use the approved bindings to finish the new Genesis package, routes and wallet configuration. Initialization installs a single approved verifier and the empty upgrade prefix. Archive the original plan and receipt blocks independently of future extensions.

For a bridge network, compare Settlement, HistoryRegistry, Hub, Dispatcher and Escrow proxy addresses and runtime CodeHashes with the Genesis bindings. Verify the initial ERC-1967 implementation address and its runtime CodeHash, ProxyAdmin and upgrade owner at deployment. Retain these details in the deployment audit. Before enabling transfers, compare `sourceDomain()` on each Dispatcher with the opposite Outbox. The L1 export checks the Dispatcher against the domain approved for Settlement. The L2 package reader checks the Dispatcher in the execution dump.

The [ProxyAdmin trust boundary](../design/protocol/versions.md#governed-l1-proxies) applies to compatible L1 upgrades. Before execution, independently review the new implementation, dependencies, protected authority, ownership transfers, storage layout and all historical obligations. Check preserved registrations, pending batches, AcceptedIDs, unconsumed roots and refund rights before enabling new sends. Historical proofs authenticate the proxy's runtime and business storage at the chosen root. They cannot establish that a replacement respects these semantics. Incompatible changes require a formal protocol upgrade.

### Check the settlement export

After all deployment transactions and required owner actions have succeeded, read the saved broadcast using the original stage directory and L1 RPC.

```sh
stage=build/deployment/settlement
node tools/deployment/l1.mjs export "$stage"
jq '{genesisHash, authorizationBlock, settlement: .contracts.Settlement}' "$stage/addresses.json"
jq '{instance:.genesisBindings.SettlementInstance, proof:.config.proofConfigHash, prefix:.config.scheduleCommitment}' "$stage/plan.json"
```

The exporter writes `addresses.json`. If submission stopped partway through, [resume the original journal](#export-and-recovery). For the [DA route](da-settlement.md#prepare-the-publication-inputs), check the following fields against the same approved deployment.

| Route fields | Source |
| --- | --- |
| `genesisHash`, `network` | Corresponding fields in `addresses.json`. |
| `address`, `proxyCodeHash`, `fromBlock` | `contracts.Settlement` in `addresses.json`. Use its `address`, `codeHash` and decimal string `blockNumber`. |
| `registry`, `registryCodeHash` | `contracts.HistoryRegistry.address` and `.codeHash` of the proxy. |
| `historyInstance`, `historyVersion` | `genesisBindings.HistoryInstance` and `genesisBindings.HistoryVersion` in `plan.json`. |
| `instance` | `genesisBindings.SettlementInstance` in `plan.json`. |
| `outboxDomain` | Use the fixed Metis source domain from the approved Genesis in both deployment stages. Use zero when no Outbox is configured. |
| `execution`, `beacon` | Operator-supplied EL and CL endpoints for this Ethereum network. |

For acceptance, select an enabled `proofConfigs[proofConfigHash]` matching the approved L2 protocol and `checkpointVersions[checkpointID]`. Zero in the latter mapping means the checkpoint is unregistered. The initial history version in the route identifies the original deployment. Each historical registration keeps its own version.

The [local DA deployment](../../tools/da/deploy-local.mjs) shows how the scenario assembles its route. Use the approved chain, proxy and instance for the entire lifetime of this deployment. A protocol append leaves outstanding publication permits and prepared batches valid for their original target.

## Approve a proof program

All governance commands use the original Settlement stage directory, the same approved Genesis and the current protected owner. They read the proxies and business identities at one L1 block. Each `plan-*` command simulates a transaction and emits `from`, `to` and `data`. Review them against the intended authority and contracts, submit through that protected owner's governance process, wait for finality and then run the matching `verify-*` command. Archive the transaction, receipt and verification output separately from the deployment. The commands do not sign. The business Owner cannot approve programs, disable them or append activations.

Copy `settlement.json` to `proof.json`. Keep the original deployer and starting nonce for address derivation. Specify the target numeric `version` and `historyVersion`, the current Settlement `upgradeOwner`, the reviewed `settlementProgram`, independent `guestHistory` and `rangeVerifier`. For a history version above the initial one, include the approved [Registry implementation](#upgrade-the-history-registry). A proof program can be prepared before the corresponding protocol version has an activation date.

```sh
stage=build/deployment/settlement
node tools/deployment/l1.mjs derive-proof proof.json
# Compare the program and configuration digests and set the approved proofConfigHash.
node tools/deployment/l1.mjs plan-proof "$stage" proof.json > approve-proof.json
# Submit approveProofConfig through Settlement upgrade governance and wait for finality.
node tools/deployment/l1.mjs verify-proof "$stage" proof.json
```

Require `ProofConfigInstalled(version, historyVersion, verifier, configHash, program)` and check the stored verifier, versions and enabled bit. The hash is the only key. Governance can approve a replacement program or verification key using a fresh hash and adapter at the same pair of versions. An existing key is permanently reserved. Retain the original program, verifier and artifacts while delayed submissions depend on them.

## Append a protocol version

1. Install the reviewed client registration for the unchanged Genesis. Verify the previous registration with the [release procedure](genesis-and-l1.md#check-the-protocol-schedule). Preserve every entry already approved at deployment, including entries still awaiting installation. Pick an activation strictly later than all accepted execution times, earlier announcements and the L1 inclusion timestamp plus one second. Allow time for finality, client rollout, clock differences and prebuilding. Reconcile outstanding signed Opens, bids, selections and recovery obligations before signing. A transaction included at or after the prebuild cutoff fails.
2. [Approve a proof program](#approve-a-proof-program) for the next protocol version and the currently active Registry version. Copy its settings to `upgrade.json`. Run `node tools/deployment/l1.mjs derive upgrade.json`. Review the predicted Registry, program, proof configuration and schedule prefix. Set `scheduleCommitment` to the independently approved prefix. The activation comes from the registered schedule. Moving a candidate activation changes this commitment while keeping the program hash stable.
3. Review the proposed activation, version, proof configuration and prefix, then submit `appendUpgrade` and verify the result.

```sh
node tools/deployment/l1.mjs plan-upgrade "$stage" upgrade.json > append-upgrade.json
# After the governance transaction succeeds and finalizes
node tools/deployment/l1.mjs verify-upgrade "$stage" upgrade.json
```

4. Require `ProtocolUpgradeAppended(version, timestamp)`. Match the transaction input to the reviewed proof route. Check the prefix through the selected version with the returned result. An initial V1 prefix has zero activations. V2 includes only its own activation. Recheck V2 after V3 by supplying the original V2 approval. Historical verification checks the retained configuration and prefix even if the route has since been disabled. Run `verify-proof` to check readiness for new work.

Split publication and settlement at every activation by L2 execution time, including CL-only records. One `acceptRange(proofConfigHash, claim, proof)` covers 1–64 consecutive Batches under one protocol version and one registered checkpoint. It creates one Accepted record at the final endpoint. Every ID must have a publication bitmap. The DA Guest proves complete, ordered publication from the actual Blobs and checks KZG commitments. A partial bitmap cannot match the complete publication commitment in the proof. The [production transition gate](../design/contracts/settlement.md#first-change-of-settlement-configuration) still requires real proofs and bridge continuity.

## Upgrade the History Registry

An Ethereum history rule change can proceed independently of the Metis schedule. Review the new history version against the Ethereum execution genesis, Beacon preset and all corresponding Guest releases. Deploy the approved compatible implementation with the same Ethereum genesis and Registry instance. For example, use the approved signer and constructor inputs for H2.

```sh
forge create --root contracts --rpc-url "$L1_RPC_URL" --account metis-deployer --broadcast \
  contracts/l1/HistoryRegistry.sol:HistoryRegistry \
  --constructor-args "$GENESIS_HASH" "$HISTORY_INSTANCE" "$SLOTS_PER_EPOCH" 2
```

Pin the resulting address and independently checked runtime hash. Add these fields to each H2 proof approval and to `history.json`, copied from the original `settlement.json`.

```json
{
  "historyVersion": 2,
  "historyImplementation": {
    "address": "<reviewed implementation>",
    "codeHash": "<reviewed runtime keccak256>",
    "slotsPerEpoch": 32
  }
}
```

Use `plan-proof` and `verify-proof` to approve the required H2 routes first. In `history.json`, set `upgradeOwner` to the protected Registry ProxyAdmin owner. Add a `historyRoutes` array of approved settings. Each entry needs `version`, `historyVersion`, `settlementProgram`, `guestHistory`, `rangeVerifier` and `proofConfigHash`. List one enabled H2 route per installed protocol version, in order from `versionAt(latestAcceptedExecutionTime())` to `initialProtocolVersion() + upgradeCount()`. Include scheduled versions even before activation. With V1 still open and V2 and V3 scheduled, supply V1/H2, V2/H2 and V3/H2. Keep existing H1 routes for delayed proofs opening older checkpoints.

```sh
node tools/deployment/l1.mjs plan-history "$stage" history.json > upgrade-registry.json
# Submit upgradeAndCall on the existing Registry ProxyAdmin and wait for finality.
node tools/deployment/l1.mjs verify-history "$stage" history.json
```

Reuse the reviewed `history.json` after finality. If Accepted has crossed an activation since planning, verification allows a contiguous prefix of the original routes for versions that have closed. It still requires an enabled route for every version from the current watermark through the last installed upgrade. A newly appended version requires an updated approval.

Review the implementation slot and the immutable getters at the reported block. Check that earlier `checkpointVersions[id]` entries remain H1 and new `CheckpointRegistered` events and entries report H2. Retain both rule sets. Newly registered H2 checkpoints require an enabled H2 route even when the Batch uses V1. A later Metis activation must use an approved route matching the current history version.

## Disable a proof configuration

Identify the affected in-flight proofs and delayed checkpoints. Approve a replacement and coordinate resubmission before retiring a path that remains necessary. Use the original route approval in `retire.json` with the exact `proofConfigHash` and current Settlement `upgradeOwner`.

```sh
node tools/deployment/l1.mjs plan-disable "$stage" retire.json > disable-proof.json
# Submit disableProofConfig and wait for finality.
node tools/deployment/l1.mjs verify-disable "$stage" retire.json
```

Require `ProofConfigDisabled`, the retained verifier and versions, and `enabled == false`. This action is irreversible for the selected hash. It prevents subsequent acceptance under that hash while preserving past records. Historical authentication recomputes each AcceptedID from the network, instance and that record's 384 bytes, including the original Batch commitment and proof configuration. Keep the historical Guest and verifier artifacts available for audit.

## Bridge and Genesis bindings

A fresh Genesis with a bridge pins the Settlement, HistoryRegistry, Hub, Dispatcher, Registry, Escrow and METIS identities. Prepare a new instance with these circular dependencies in four steps.

1. Start a disposable `anvil --hardfork amsterdam --fork-url "$L1_RPC_URL" --fork-block-number "$BLOCK" --chain-id "$L1_CHAIN_ID"` at the deployment starting state. Point `L1_RPC_URL` to this fork. Prepare a candidate manifest containing the intended GenericBridge parameters, including `L1OutboxInstanceID`, `L2OutboxInstanceID`, `L1BridgeVersion` and `L2BridgeVersion`, and the same initial protocol version, L2 chain ID and network instance as the preliminary fresh package. Add `candidateManifest` pointing to it in both stage settings. This rehearsal can use the preliminary L2 runtime hashes because the final L2 hashes are initializer storage on L1.
2. Plan and broadcast settlement on the fork. Complete the [separate owner grants and export](#settlement) there, including when `broadcast` stops at the role check. Set `settlementDirectory` to the verified fork deployment and use the ensuing deployer nonce for the bridge plan. Preserve the same order of transactions by that deployer on the target. The bridge plan only needs simulation to produce its Genesis bindings.
3. Merge the two plans into the candidate manifest in a fresh network directory containing the approved authority and evidence. Generate the execution allocation from the matching precompiled contracts and review the new commitments.

```sh
jq --slurpfile s rehearsal/settlement/plan.json --slurpfile b rehearsal/bridge/plan.json \
  '.GenericBridge += ($s[0].genesisBindings + $b[0].genesisBindings)' \
  candidate.json > network/manifest.json
go run ./cmd/metis-node genesis generate --network network --artifacts contracts/out > network/candidate-commitments.json
```

4. Publish the reviewed `network/candidate-commitments.json` as `network/commitments.json`. On the target, remove `candidateManifest`, use the approved final `genesisDirectory`, restore the original starting nonce and plan settlement in a new directory. Broadcast and verify it. Repeat the bridge plan with its target settlement directory and expected nonce. A chain, code hash, Genesis binding or nonce mismatch requires a new plan. A changed deployer nonce can also require regenerating Genesis.

The L1 Dispatcher constructor binds the incoming domain. Initialize its proxy with the Dispatcher owner and the L2 Outbox runtime hash. The Hub initializer takes the Outbox owner, epoch capacity, both limits, four fee parameters and the L2 Dispatcher runtime hash. For Generic sends the price in wei is baseFee plus perByteFee times the data length plus perGasFee times the requested target gas. Each asset transfer pays the flat assetFee in wei. Keep these source prices separate from the fees paid by the submitting account.

Configure each L1 business role below. The development fixture can use one business account. The roles on Metis come from the approved Genesis fields RegistryOwner, OutboxOwner, DispatcherOwner and OperationsVaultOwner. Compare the final manifest against the deployment plan before activation.

```json
{
  "genesisDirectory": "network",
  "settlementDirectory": "build/deployment/settlement",
  "deployer": "<signing address>",
  "nonce": 0,
  "owner": "<deployment business account>",
  "registryOwner": "<L1 registry owner>",
  "outboxOwner": "<L1 Hub owner>",
  "dispatcherOwner": "<L1 Dispatcher owner>",
  "vaultOwner": "<L1 operations vault owner>",
  "upgradeOwner": "<independent bridge upgrade owner>",
  "metis": {"address": "<existing METIS>", "codeHash": "<approved runtime keccak256>"},
  "baseFee": "1",
  "perByteFee": "1",
  "perGasFee": "1",
  "assetFee": "50000"
}
```

```sh
node tools/deployment/l1.mjs plan bridge bridge.json build/deployment/bridge
node tools/deployment/l1.mjs broadcast build/deployment/bridge --account metis-deployer
jq '.contracts | map_values(.address)' build/deployment/bridge/addresses.json
```

The bridge stage includes the previously verified settlement records. It installs the escrow, Hub, Dispatcher, asset registry, caller factory and L1 operations vault, and verifies the canonical NativeTransfer deployment at its fixed factory. It checks the four Genesis anchor roots, initial protocol version and fixed Outbox domain against Settlement. Both bridge directions start disabled. Backing and activation on the target follow the separate release gates.

Before planning, broadcasting or resuming the bridge, install the approved client registration. It must preserve the original Settlement plan, including any future approvals. The tool reads the upgrade count and every installed timestamp and version at one L1 block. The installed entries must match the beginning of the registration exactly. An uninstalled suffix may await governance only while its first timestamp exceeds both the block timestamp plus one second and `latestAcceptedExecutionTime`. If an entry is missing past that cutoff, stop deployment and reconcile the release with governance. Never change a prior approval to bypass the check.

For example, a bridge plan can include V3 while V2 is installed and V3 still has time for its governance transaction. If governance installs V3 before broadcast, the tool checks its exact activation time. An unregistered or differently timed V3 stops submission. Export repeats the check at the recorded bridge deployment block, so later appends leave both archived deployments reproducible.

Verify the Hub's initialization events and read `maxTargetGas`, `maxDataBytes`, `feeVersion` (1), all four rates and `paused` (false) at the deployment block. Check Metis against the Genesis manifest and actual Outbox storage. Follow [source administration](bridge-executor.md#change-source-limits-and-fees) for subsequent updates. Registration, enablement and version changes leave the fee schedule untouched.

## Export and recovery

`plan.json` contains simulated addresses, runtime hashes and the transaction sequence. `addresses.json` is published atomically after verification of every successful receipt against the plan and RPC. Each entry contains the address, runtime hash and reuse flag. New deployments carry the initcode hash, creating transaction hash and block number. Each proxy also records its implementation, ERC-1967 admin and admin owner. The deployment block identifies the historical state used to verify initialization. Separate owner grants are checked at the recorded authorization block.

Keep each stage's `plan.json`, `broadcast/` and private Foundry `cache/` together for recovery. After an interrupted submission, resume the same journal with the original signer. After successful submission, the independent exporter can read a specific broadcast file without a signer. It can run again after bridge activation using the recorded deployment blocks. On the local two-node L1, use the archive endpoint from `sources.json.el1` for later exports.

```sh
node tools/deployment/l1.mjs resume build/deployment/bridge --account metis-deployer
node tools/deployment/l1.mjs export build/deployment/bridge \
  "build/deployment/bridge/broadcast/DeployL1.s.sol/$L1_CHAIN_ID/bridge-latest.json"
```

For local acceptance, `bash tools/deployment/check.sh` exercises the deployment, exporter, proof approvals and retirement, protocol appends and Registry upgrade on Anvil. Inspect `build/l1-deployment.*/governance-receipts.json` for the calls and receipts. Run `bash tools/da/benchmark-coverage.sh` for signed Blob publication and development acceptance costs. Its `build/da-coverage-benchmark.*/range-64.json` contains the registration, 64 publication receipts, ordered Blob hashes, public values, calldata and final receipt. This case rebuilds Batches from the signed normal history, seeds Anvil's EIP-4788 observation and uses the captured Gloas branch with a 32-byte development proof. It measures L1 execution and excludes production Guest and aggregation costs.

A completed journal re-exports the original deployment at its receipt blocks. Compare the original hashes and the latest Owner settings separately. Never resubmit initialization or replay a price update to recreate the original settings. For a persistent bridge ceremony retain each numbered `.tx` and each stage's `.signed.json` with the same work directory and chain pair. If L1 registration was confirmed before the Metis list was saved, resume the same stage in order. Verify the stored chain, sender, destination, calldata, value and mined receipt before reusing it. Once the Metis signatures exist, resume those transactions. Stop on a mismatch and reconcile the journal.

### Local Ethereum roles

Use a fresh directory and Compose project for the local DA and bridge scenarios. The [development accounts](../../tools/bridge/accounts.mjs) are public test keys for isolated chains only. The indices below apply to Ethereum. Metis Genesis, Executor keys and temporary browser wallets are independent.

| Index | Responsibility | Initial gas source |
| --- | --- | --- |
| 0 | Deploy contracts, fund wallets, pin development proofs, own Settlement, Registry and Vault. Also own Hub and Dispatcher in one-shot scenarios | 100 test ETH at Genesis |
| 1 | Own ProxyAdmins, approve proof configurations and append upgrades | 1 test ETH at settlement deployment |
| 2 | Register checkpoints | 1 test ETH at settlement deployment, or at Genesis for the standalone checkpoint and historical window fixtures |
| 3 | Own the persistent Hub and Dispatcher from proxy creation and operate both routes | Funded to 0.1 test ETH before setup |
| 4 | Submit `acceptRange` | 1 test ETH at settlement deployment |

Check `settlement-deployment/plan.json` and use the deployment block in `settlement-deployment/addresses.json` for historical reads. Expect `authorizedProvers` to return true only for account 4 among these accounts. The two generated publisher wallets each receive 1 test ETH and only the DA publisher grant. Keep both encrypted keystores and password files with the plan. The settlement journal records these payments. The bridge journal separately records METIS backing. The resulting `route.json` and `bridge.json` supply the DA tools and Executor.

Opening balances and spending budgets are independent. Each publisher account file sets `DailyBudgetWei`, the publication permit sets `CumulativeBudgetWei`, and the route records `registrationBudgetWei`. Each currently specifies 1 test ETH. Changing the initial Gas funding leaves these values unchanged.

Keep the original work directory private. Before planning, the script publishes each complete wallet as `publisher.keys/` or `relay.keys/` with its address, encrypted keystore and password. A retry reuses these directories. An interrupted temporary directory has no grant. Missing committed files or a conflict with the planned publisher addresses stops recovery. Restore the original wallet material before retrying.

For a persistent bridge, run `make bridge-devnet-up` with the original `METIS_BRIDGE_WORK` and Compose project. The one-shot `settlement-live.sh` and `settlement-reorg.sh` scripts create a new network on each invocation. To resume only the deployment phase while the original chain is running, set `WORK` to its repository-relative directory, verify `sources.json` and the approved `source/`, and stop other writers. Run the applicable command from the repository root.

- For settlement alone run `node tools/da/deploy-local.mjs "$WORK"`.
- For a bridge run `bash tools/bridge/deploy.sh "$WORK" "$KIND"` with the original deployment kind (`bridge`, `asset`, `eth`, `metis` or `devnet`). Use `bridge` for `bridge-empty` and `eth` for `browser-refunds`.

The saved Foundry journals include account funding and METIS backing. A completed deployment regenerates route files without repeating payments. Keep the original chain, plan and journal together. These commands do not resume the rest of a one-shot scenario.

Keep both execution endpoints in `sources.json` synchronized to the original chain. New broadcasts and partial journal resumes use `el0`. Completed journals use `el1` to verify receipts and state at the original blocks, including Settlement verification before Bridge planning or recovery. When the endpoints differ, export waits up to 15 seconds per receipt for the archive to catch up. It requires the original transaction hash. If a receipt times out or historical state is unavailable, check archive synchronization and access, then retry with the saved journals. Re-exporting both completed journals should reproduce the same route files and leave the deployer nonce unchanged.

## Register a standard ERC20

1. In a migration, check `hasLegacyToken(underlying)` on both Registries first. For a reserved underlying follow [the inherited procedure](#preflight-inherited-assets) and use its original contracts. Otherwise obtain the Ethereum execution genesis hash, underlying address, actual code hash, decimals, name and symbol. Check the approved L2 Registry and canonical factory runtime hashes.
2. Use `standardTokenDeployment(l1Network, underlying, name, symbol, decimals)` from [the deployment helper](../../tools/bridge/standard-token.mjs). Send its data to the returned factory on Metis if the computed address has no code. Check the actual token runtime, metadata and underlying at that address. Use the default build of BridgedERC20 throughout.
3. Both Registry owners call `register` with the same list of [registration fields](../../contracts/contracts/shared/bridge/Bridge.sol). Set the permissions to 1 for deposits, 2 for withdrawals or 3 for both. Increase the generation for every new mapping of that underlying. Check each AssetRegistered commitment and both route queries. Keep the old commitments with the approval records.
4. Confirm the post-Genesis Accepted record and prove Bootstrap once on Metis. Prepare the withdrawal on Ethereum, then prove its Prepared word from a retained Applied origin to the Metis Outbox. Check that the resulting withdrawal is Enabled.
5. To allow deposits, call `prepareAssetReceiving` on Metis with the deposit and enabled equivalent withdrawal commitments. Use an Accepted endpoint covering this preparation to call `enableAssetSending` on the Hub. Check the route, pause and exact quote before approving Escrow or Outbox. Preserve the last equivalent withdrawal when closing a generation. Use `closeAssetSending(C, successor)` with zero on Ethereum for a standard deposit and an Enabled equivalent withdrawal on Metis.

## Preflight inherited assets

In `manifest.json`, list every historical ERC20 in `Migration.PreservedTokens` as an object with `L1Token` and `L2Asset` addresses. Use one row per original L2 contract, including siblings, pending approvals and zero supply. Compare each pair with the source state. Rebuild prelaunch packages that used bare addresses. The bridge deployment derives `legacy.preservedTokens` from the manifest. Inspect the planned proxy initializer and verify `legacyUnderlying(L2Asset)` and `hasLegacyToken(L1Token)` on both chains before registration. Preserve the entire inventory during upgrades.

Reconcile all original contracts sharing an underlying, including those awaiting approval. Before freezing the root, check the approved Escrow address and actual funding block against [the opening rules](../design/contracts/deployment.md#216-historical-assets-and-bidirectional-continuity). When checking the local Anvil rehearsal, compare `opening.json` in `legacy-prefunded` and `legacy-opening` with each deployment’s `addresses.json`. The former has 300 units at the predicted proxy before approval. The latter exercises a shortfall after ledger initialization and must fail preflight until separately funded.

For a Legacy deployment set `legacy.approvedMappings` to the Genesis root, including the all-zero root. Supply `legacy.tokens` in strictly ascending address order, with positive base-unit amounts at matching indices in `legacy.amounts`. Use exact decimal strings for large amounts. Exclude ETH and designated METIS. Use two empty arrays when there are no ordinary balances. Each underlying must cover the attributable backing in every approved leaf for that token. Do not sum repeated attestations of the same balance. Compare the initialized proxy ledger with actual custody and the full liability inventory, including unapproved tokens.

Use the approved network directory and the same build that produced Genesis. Pin both finalized block hashes after funding, verify the deployment and both Registry owners, and supply the Ethereum Registry business owner. Use trusted archival RPCs for this simulation. The approved Ethereum genesis, both chain IDs, Registry runtimes, domains, approval roots, owners and Metis controller runtime must match.

```sh
go run ./cmd/metis-node genesis inspect code-hashes --network "$NETWORK" > "$HASHES"
L1_RPC_URL="$ETHEREUM_RPC" L2_RPC_URL="$METIS_RPC" node tools/deployment/legacy.mjs \
  "$NETWORK" "$HASHES" "$TOKEN" "$ETHEREUM_BLOCK_HASH" "$METIS_BLOCK_HASH" "$L1_REGISTRY_OWNER"
```

For each underlying, the command rebuilds the full approval tree and simulates one `registerLegacy` batch per chain. Inspect the returned ordered commitments and unsigned `from`, `to`, `data` and block hashes. A zero root with no approvals still checks the selected reservations and returns no registration calls. Missing approval, insufficient opening or an intervening higher generation stops the preflight. Reconcile new evidence and governance approval before proceeding. Never edit the historical descriptors to fit a later state.

Every original ERC20 uses `Directions = 3`. Apply the single approval to both directions. Register the complete approved set first, then enable each original token's withdrawal, prepare its deposit against an Enabled withdrawal for that same token, and enable the Hub deposit. Confirm both directions using the original balances, supply, allowances, Escrow principal and receipts. ETH and designated METIS retain their own activation rules.

For temporary interruptions call `setAssetSendingPaused(C, true)` and resume with `false` when the recorded condition clears. To retire a Legacy generation, first enable a different commitment for the same original token in each affected direction. Call `closeAssetSending(C, successor)` separately on each source. Check its cutoff and authenticate the matching closure on the receiver before retiring it. A sibling contract or paused successor cannot take over. Continue serving earlier receipts, cancellations and refunds.

Follow the [cutover gates](../legacy-cutover.md) before submitting either call through governance. Verify each registered commitment on both chains before allowing exits or registering a newer generation. If one side already succeeded, reconcile its receipt and storage against the approved batch. Recheck the other side at a fresh pinned block before completing it. A successful simulation grants no authority, transfers no backing and enables no route.

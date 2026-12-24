# Legacy Chain State Migration

[Native Protocol Specification](README.md) / [Design Audit Index](../README.md)

Verify the new dual roots, retained identities, and the first block of the new chain against the offline status and asset list.

Implementation entries: [genesis/l2state.go](../../../genesis/l2state.go) / [genesis/migration.go](../../../genesis/migration.go) / [genesis/nonzero.go](../../../genesis/nonzero.go). Development evidence: [M9 Offline Status and Nodes](../../plans/m9.md#offline-status-and-nodes) / [M9 Historical Assets and SC17](../../plans/m9.md#historical-assets-and-sc17).

## 11. State migration for the old chain and Genesis for the new chain (only for `legacy-migrate`)

**This module is only applicable for old chain migration.** `fresh-genesis` does not read from old chains, nor does it require L01–L06. The migration only creates a new Consensus State, EVM Execution State, and independent Genesis; all old Block/Tx/Receipt/Log/Trace/Header/Hash/indices/DA and proof markers are isolated for offline archive in the old chain, and neither the new consensus, EL, RPC, P2P, ZK, index, nor the new bridge runtime will read from them. Old bridge messages, fund debts, bridge shutdown, liquidation, special deployments for the old bridge, and the Cutover Runbook are formulated and approved by a separate "Old Bridge Migration and Liquidation Plan". This chapter only considers the audited approved disposal results per account that affect the new State, without conducting a liquidation assessment.

```mermaid
flowchart TD
    A["Old chain operation: Announcements, dApp extension period for rectification, Pre-debate for L01–L05"] --> O["Independent old bridge closed / Liquidation pre-condition input accepted."]
    O --> B["Source State stops writing, freezing the unique SourceRef."]
    B --> C["l2state migrate: Authentication Migration Baseline"]
    C --> D["l2state finalize: Execute all approved State Delta tasks"]
    D --> E["Rebuild new execution Root, consensus Root, and two Genesis nodes; dual/triple-root auditing"]
    E --> F{"G-H.PreCutover"}
    F -->|Reject| R["Do not publish Genesis; reconstruct the unpublished candidate after auditing."]
    F -->|Through| G["Release a new independent Genesis"]
    G --> H["Read-Only MigrationGenesisStartupCheck"]
    H --> I["New Realistic NORMAL / DA / Complete ZK / Accepted-finalized"]
    I --> J["G-H.PostCutover: Core Acceptance"]
    J --> K["Xinqiao is also enabled in bootstrap-first mode."]
```

### 11.1 Announcements, Old Chain Contract Reforms, and Migration Input

During the ongoing operation of the old chain, details such as `MigrationNoticeTime/Height`, `GraceDeadline`, compatibility specifications, and a list of affected contracts/dApps will be released, along with a real-time remediation window. The document covers audits of dual balances shared among old native/ERC20 assets, OVM_ETH, agent/system addresses, Gas/TIMESTAMP/BLOCKHASH, wallets/SDK, contract permissions/sensitive time-sensitive operations. Developers may upgrade independently on the **old chain** during this window; protocol-mandated adjustments to inheritance accounts, Code/Storage/Nonce/balances/permissions must be executed by l2state target conversion after the source State is frozen, and are not applicable to new chain startup or the first block. The new chain METIS is native-only; when applications require Wrapped/ERC20, the same native balance cannot be reused to create two distinct usable assets.

Freeze the unique `SourceRef`: old sourceChainId/sourceGenesis/sourceHeight/sourceBlockHash/sourceStateRoot, write freeze timestamp, last execution time, tool Commit/version/configuration, approver, source DB/offline archive verification reference. Old Headers/Hashes are only used for offline authentication of source snapshots and are not parent blocks of the new chain. Account classification/differencing requires actual Owner/governance approval; permissions are not inferred from source code declarations.

**Cross-Plan Input:** Before the formal legacy source State is frozen, evidence must be obtained regarding the final closure of the independent old bridge plan, the completion of all old fund transfers, and the confirmation of owned assets. This specification does not review the settlement process. For affected legacy accounts that will be imported into a new State, the `LegacyStateDispositionRef` (source address/CodeHash/StorageRoot/balance/permissions, approval version, target security conclusion) must be provided. If modifications are required, a valid approval GenesisStateDelta must be output; if no modifications are needed, the audit conclusion must be clearly stated. The absence of a required item does not mean no changes, and the process will not pass the PreCutover stage. The actual algorithm of the old bridge is not defined here.

### 11.2 `.l2state`, Deterministic State Transition and Dual Roots Audit

l2state is the only entity in the legacy environment that is permitted to modify the Genesis EVM State. Lock the source code/CLI/reader/version; `migrate` establishes a verifiable baseline, and `finalize` executes all approved differential testing within the same offline task, submits the final MPT, and produces the output; the precise CLI is implemented by L03, and the dump is only for offline comparison. The source can be a DB that has stopped writing or a certified identical snapshot. Check all account balance/nonce/code/storage, source root, Summary.FinalStateRoot,Footer/EOF,Verify/Result; `StorageEntry.Key` has already become `keccak(originalSlot)`, and cannot be hashed again. Both path/hash geth scheme and core root are rebuilt independently and cold restarted separately.

```text
LegacySourceRoot = verified old sourceStateRoot
L2StateFinalRoot = verified l2state migrate Summary.FinalStateRoot
SourceRef = (sourceChainId, sourceHeight, sourceBlockHash,
             LegacySourceRoot, L2StateFinalRoot)
(TargetGenesisState, TargetExecutionGenesisRoot, StateDeltaReceipt) =
    l2state.finalize(
        VerifiedL2StateOutput,
        ApprovedAccountAndCodeChanges,
        ApprovedNativeAndWrappedConversions,
        ConsensusFundingDebits,
        NewProtocolSystemPredeploysAndInitialRoles,
        ApprovedHistoricalSystemStorageResets,
        ApprovedLegacyStateDispositionRefs,
        OtherApprovedGenesisStateDeltas)
Require Root(TargetGenesisState) == TargetExecutionGenesisRoot
Require independent reproduction of all three roots and every delta
```

| Root | Meaning |
| --- | --- |
| LegacySourceRoot | Evidence of the independent source of the unique final State of the old chain |
| L2StateFinalRoot | Migrate the exported migration baseline |
| TargetExecutionGenesisRoot | the final new MPT Root after actually completing all account differences/system deployments |

The last two items correspond to the migration conversion dual roots. Each root is reconstructed independently and does not merge into the same Root. `StateDeltaReceipt/TransformManifest` binds each account according to the specification in the following order: SourceRef, tool Commit, order/reason/approvalRef, old/new balance/nonce/codeHash/storageRoot/changedKeys, systemRole/initCodeHash/finalStateRoot (applicable fields); records the actual deployment method (offline State injection/deterministic simulation), code, permissions, Disabled, and the actual funding source, without falsely claiming that transactions have been deployed on the old chain. The second implementation can be verified, and only when the expected address or file name is not an installed evidence does it meet the criteria.

Check for duplicate 0x42 slots and approve all affected accounts; install all new system code/protection placeholders/Nonces/Storage/initial permissions and funds, perform approved modifications to legacy inherited accounts, native-only conversion, Consensus-related EVM deductions, cleanup of historical system Storage, and Root reconstruction. EIP-2935 and other activated historical header/Beacon root system storages must clear old history or prove the correct initial state of the new chain; unauthorized regular users’ Storage must not be altered; only after the first NORMAL block is generated will the new parent hash/parent consensus root be written to the chain according to standards. After generating a complete read-only target DB, change receipts, and FinalMigrationManifest, independently verify the root; blocking the root is not allowed if CodeHash, permissions are missing, differential updates are not executed, or duplication is possible. All writes must occur **before** the new node starts up—starting up, patching the first block, repairing/overwriting accounts, cleaning up old history, or replenishing funds are prohibited.


#### Offline migration delivery format

Follow the network directory format with `manifest.json`, `authority.json`, `evidence.json`, and `commitments.json`. The `Migration` of Manifest binds to frozen sources, tools, execution height and time, final root, differential acknowledgment, independent old bridge acceptance, and risk handling references with the same ChainID. The approval document is additionally bound to `MigrationManifestHash`, using the Go JSON-encoded type-based migration Manifest with Keccak-256. The consensus Genesis ID continues to be derived based on the main specification, according to instances, execution configurations, initial states on both sides, and execution block identities.

| Candidate input | Consumer Check |
| --- | --- |
| `source.l2state` | Freeze the source dump, and verify the source Genesis, origin, root, height, time, and tool version. |
| `baseline.l2state` | The indexed migrate stream must identify the same frozen Genesis, block hash, height, timestamp, tool version and historical state root as the source dump. The pinned reader reconstructs the state and verifies the footer through EOF. Compare its verified final root with the approved `L2StateFinalRoot`. |
| `target-state/` | The repository accepts a read-only geth Pebble **hash scheme** database from finalize, containing the final MPT and code. Recompute each node hash and copy code and storage for reachable accounts. |
| `state-delta.json` | For ordered accounts, the score array contains columns for address, reason, approval reference, and the nonce, balance, code hash, and storage root of Source / Baseline / Target. For absent accounts, it is set to null. ChangedKeys records the hashed slot keys and values for each stage; the importer pushes back the source and baseline storage root from the target trie. Each addition, deletion, or modification of an account requires a confirmation receipt. Fund entries are linked to the amount bound to the source address, as well as the target Bond, BidBalance, Pool or principal ID. |

`WrappedHolders` Open the old balance slot and declare the per-home native-only or retained packaging balance. At the import end, verify the actual native incoming balance, the deleted balance slot, the retained contract eligibility, and the transformed complete Storage, including the original allowance. If there is a historical difference between the total balance of the listed holder and the source totalSupply, an approved `WrappedSupplyAudit` must be provided, binding the upstream audit block, the source runtime code, and the positive difference. `L2ETHHolders` Open the balance slot at the source address and verify the supply; the target uses the source StorageRoot.

The hash slot key can be directly used to enter the storage trie. The path database of the target node is built from the reachable MPT; network releases only copy the state and code. The dual databases must be installed offline before starting the service. During the initial installation, each account must be verified for the target trie, actual system calls, permissions, historical layout, asset balances, and fund conservation. Restarting to check the approval receipt, immutable Genesis, installation records, and current valid common head allow restarting after removing offline materials. For snapshot recovery, if Genesis needs to be reinstalled, the complete offline materials must be made readable. Approved historical Bond compliance facts are written to `HistoricalExitRefs` using SequencerIndex. The initial state of the target retains the original ID, payee, and mature facts of unpaid principal. Local Hub numbers are assigned in the order of the approved array; mature principal enters FIFO, while the rest enters a min-heap based on expiration time and number. The exported and allocated values of the Hub are initialized based on the number of historical principal items, and the first new request starts from the next number. [Offline Restart](../../plans/m9.md#offline-status-and-nodes)

### 11.3 New Consensus Genesis: Execution Height/Time and Funding Sources

Apply [the complete asset inventory and opening requirements](../contracts/deployment.md#sc-21) even with an empty approval root. Verify inherited native rights outside Reserve, all representation supplies, actual custody and proxy books separately.

```text
targetEVMChainId = sourceChainId
new Consensus Genesis: H=S=0
new Execution Genesis: E=G=sourceHeight
new Execution Genesis.prevRandao = bytes32(0)
TargetGenesisTimestamp >= SourceFinalExecutionTimestamp
first NORMAL.T_exec > TargetGenesisTimestamp
first NORMAL.E = G+1
```

The new NetworkInstanceID/Genesis Hash is independent of the old chain; the new E=G is a **new Genesis**, not the last block of the old chain. The prevRandao/mixHash used for executing the Genesis is set to zero, without inheriting any values from the old chain, nor does it reference the new Consensus Genesis ID. The first NORMAL ParentHash is the new Genesis Hash of this chain; ParentBeaconRoot takes the actual previous new Consensus BlockID according to §1.2, and PREVRANDAO returns zero. If there was a block dedicated to consensus before, E remains unchanged, and ParentBeaconRoot takes the nearest parent consensus block; PREVRANDAO remains zero. SLOTNUM/P/PBTS follows §1–3. The audit includes the old timelock/vesting/deadline/time calculations; if there is no real source execution time or the critical state is not secure, the Genesis is rejected, and the old Slot formula/local time cannot be used as a substitute.

`NonZeroExecutionGenesisBootstrap` is a mandatory requirement for T04/T12. It cannot be set to the default value of 0 Genesis along the upstream height. For new empty DB, the real Genesis Header/Hash/MPT Root, prevRandao zero value, canonical starting point/Fork/Head/reachability, consensus Genesis and signature domain must be bound with E=G. There is no fictional canonical(0) or old ancestor. Full/Archive, path/hash, Snapshot/Ancients, cold restart, the parent execution hash of the first NORMAL, and the zero PREVRANDAO requirement, as well as the actual output of Header and operation code, and RPC/historical access all need to be verified. It cannot be avoided by keeping PendingEvidence without modifying G.

`MigrationConsensusFundingPlan` authenticates the source account, approval, beneficiary and whole-Gwei amount for Bond, BidBalance, RewardPool and unpaid principal. The allocation classes are `bond`, `bid-balance`, `reward-pool` and `unpaid-principal`. Each member allocation identifies a permanent index, including 0. Principal also identifies the frozen payee and authenticated principal ID. The target deducts exactly 10⁹ Wei from EVM funds for each Gwei of consensus custody. BidBalance requires independent backing. A historical reward or winning bid cannot become a new CL liability. Resolve any old beneficiary obligations in the approved source allocation before migration. Preserve Wei remainders and require independent authorization for restricted assets.

```text
TargetEVMOwnedNativeWei + 10^9 * TargetConsensusCustodyGwei
    = VerifiedMigratedNativeSupplyWei + AuthorizedNativeSupplyDeltaWei
```

Reconstruct every funding change from the approved SourceRef. Assign the new NetworkInstanceID before constructing the initial consensus and execution roots. Preserve permanent indices, original Bond, unpaid principal, nominations and maturity order. Authenticated HistoricalExitRefs establish exit. A low Bond alone preserves registration. Empty eligibility and a zero RewardPool are legal. If nobody qualifies at OpenTime, the first Validator NORMAL advances (0,G) to (1,G+1).

The final target state installs the Validator key, beneficiary and all predeploy code, nonces, storage, permissions and funded balances. Bind the initial L1Anchor and the L1Origin parent projection, the owner of L2OperationsVault, and the Registry, Outbox and Dispatcher owners. Keep the Treasury and request Hub permissions independent. The two Ethereum operations authorization sets are independent of Genesis authority. Verify the selected Ethereum proxy addresses and runtime hashes against the approved deployment. The first block cannot repair missing initial state.

#### Bridge inventory and opening commitments

Use [the contract deployment rules](../contracts/deployment.md#sc-21) and the [asset cutover gates](../../legacy-cutover.md#continuity-by-asset). Complete old bridge settlement and attribution before freezing the new commitments. Both new Outboxes start with count zero and sending disabled. The Metis checkpoint is absent until the first send path is enabled. The first post-Genesis Accepted record requires an execution height above G for bootstrap. Old messages, receipts, trees and authorizations stay isolated.

The same L2Outbox and L2BridgeDispatcher serve Fresh and Legacy. Migration installs LegacyL2AssetMappingRegistry at the canonical Registry address and LegacyTokenController at the historical bridge address. Preserve each inherited ERC20 address, runtime, storage, supply, balances and allowances. Preserve the L2ETH address and historical storage layout. The Controller authorizes the exact token and principal operation under the registered mapping. Withdrawals burn from the Outbox after an exact transfer. A cancelled withdrawal restores that same representation to its original refund recipient.

`Migration.PreservedTokens` contains a `{L1Token,L2Asset}` pair for each original historical ERC20 contract. Include pending and zero-supply contracts even when the approval root is empty. Reject duplicate L2 addresses, reserved assets and any L1 address that differs from the historical token's `l1Token()`. Several historical contracts may represent the same underlying. Preserve each separately. The approved source inventory establishes completeness. A list of funding entries or approved routes cannot establish it.

Both Registries reserve all pairs before registration. Initialize the Ethereum proxy from the same approved list used for the Metis Genesis constructor. No ordinary mapping may use either a reserved underlying or a reserved representation. No inherited ERC20 registration may use a pair outside this list. For each `AssetApprovals` entry, bind the seven registration fields and funding evidence to the two networks, both Registries, both source and destination endpoints, Escrow, Reserve, NativeTransfer, historical controller address and runtime. The resulting commitment C is the approval leaf. Reject duplicate underlying generations. Use the complete sorted tree, zero for an empty list and C itself for a single leaf. Never bind an approval to a future Accepted record. Register each underlying's complete approved historical set in increasing generation order before activating any path that can move its principal.

Measure every distinct representation once per underlying. An unavailable unapproved balance blocks reconciliation. Compare each approved liability with the complete opening supply and its actual attributable backing. ETH uses all inherited L2ETH. Native METIS uses all native balances outside NativeReserve plus consensus custody, including legally owed rewards. Do not add the wrapping token's supply a second time. Additional reserve funding requires independently authorized supply and provenance. Recheck [solvency at a finalized cut](../../guides/bridge-executor.md#verify-bridge-solvency-at-a-historical-checkpoint) after startup and at each later admission or upgrade.

Each original historical ERC20 contract permanently supports deposits and withdrawals. Every `AssetKind.Legacy` approval and registration requires `directions = 3`. Deposits mint the original token and withdrawals burn it. Retain its balance, allowance and supply history. A single approval covers both directions. Apply the existing ETH and native METIS rules to those special kinds.

Enable withdrawals first, then deposits for the same contract. An initial delay or a temporary pause for funding, safety or operational reasons leaves the right intact. Record the blocking condition and the evidence needed to restore service. Full continuity requires both directions. Require an Enabled successor for the same original token in the same direction before permanently closing either path. Enforce this separately for each historical contract, including siblings sharing an underlying. Later admissions and upgrades require renewed approval, current backing and all outstanding liabilities. Preserve both paths, the controller, prior commitments, in-flight settlements and unpaid refunds through every upgrade.

### 11.4 ChainID, old historical boundaries, and normal EVM signatures

The old EVM ChainID is designed to remain fixed, but the new consensus signature domain** cannot automatically invalidate old EIP-155/2930/1559/7702 and other standard signatures**. For re-broadcasting old transactions/nonce/contract wallets/EIP-7702 authorization/EIP-712/permit/RPC forwarding, the final target State and the first NORMAL measured category are as follows:

| Category | Disposal |
| --- | --- |
| It remains executable, involving assets or protected permissions | Approved L2state adjustments or demonstrable deterministic safeguards effectively eliminate risks; for specific risks that cannot be eliminated, the responsible party must sign off on freezing specific scopes, providing compensation, and defining operational boundaries. |
| It can still be executed, but no such security impact has been proven. | Preserve verification evidence |
| Invalidated or rejected | Retain rejection vector |

High-risk cases lack sufficient safety validation / when legal acceptance of risks is confirmed, the PreCutover is blocked; general announcements / vague risk disclosures, or differences in message formats between new consensus domains or old bridges are insufficient. For the new chain, the history starts from the E=G new Genesis; E<G does not exist. All eth_getBlock/Transaction/Receipt/Logs, Trace/Filter, historical Proof/indices do not reference the old history, and the old RPC is not accessible. There is no old hash for BLOCKHASH/EIP-2935; after the actual cleanup of l2state, only new NORMAL is accumulated. The old source height/Hash is only listed in the audit Manifest. The old archive undergoes independent offline audit, and is never read during operation.

### 11.5 Migration: State transition gate and new chain startup

**PreCutover:** For L01–L05, wide-scale rectification, formal source shutdown, unique SourceRef, full implementation of l2state, independent audits for dual roots/three roots, fund and code/permissions/Storage per account, LegacyStateDispositionRef, and risk management under the same ChainID; only after all steps are completed can the release be made. This access control does not require existing new NORMAL/Accepted status, nor does it require reviewing old bridge Cutover/Clearance processes; for formal transition, an independent pre-input from the old bridge as per §11.1 is still required, and the actual funds supporting individual assets are subject to inspection according to §21 of the special smart contract regulations. After the source shutdown, no unauthorized modifications to the source are allowed; the tool can only be re-run, reviewed, and the root can be sealed only after the candidate is released.

**MigrationGenesisStartupCheck:** Every time it starts/recovers, a read-only verification must be performed first. During the initial import, a comprehensive check is conducted to ensure the target Genesis MPT and account are correct; subsequent restarts require verification of the **immutable historical Genesis and audit evidence**, as well as an assessment of the current status based on actual legal history/upgrade verification. There is no requirement that the current balance/CodeHash remain equal to the initial value of Genesis. For full nodes, a long-term archive Genesis audit receipt/proof using authentication is acceptable, and there is no need for the legally pruned Genesis Trie to remain online for perpetual traversal.

| Check Object | It must be done properly |
| --- | --- |
| Manifest | FinalMigrationManifest, retained ChainID/new network domain, SourceRef, tool Commit, StateDeltaReceipt, dual roots, two Genesis/E=G Header/Hash match perfectly; execute Genesis.prevRandao to zero, reject old chain mixHash, the new consensus Genesis self-reference and fake Genesis with same ChainID |
| EL DB | Canonical starting point/Head/Fork/StateRoot, the first complete account and reachability; restart verification does not change the Genesis zero-value field, the current submitted state and valid history; in subsequent NORMAL states, mixHash must remain zero; no canonical(0) pseudoancestor or old Tx/Receipt/Log index; does not support G>0, i.e., rejection |
| System Deployment | First-time target account existence, code/proxy/Nonce/Storage/role/selector/permissions/real balance and Disabled status; subsequent historical initial proof and current valid status; automatic deployment/setRoot/setRole/modification of Storage is not allowed |
| CL Initial State | Initial ConsensusStateRoot, native valid Validator/Sequencer, current configuration, nominations, historical principal and Bond/BidBalance/Pool/Custody, actual initial L1Anchor, EL L1Origin parent projection, Registry/Owner/Hub/Treasury actual initial state, EVM equivalent settlement and supply; subsequently verifying legal inheritance and current state |
| Legacy Account | For each LegacyStateDispositionRef, confirm that Delta has been actually implemented or there are no changes; permission/fund/code conflicts are rejected, and no liquidation audit for the old bridge is performed. |
| Old History | Genesis historical system: Storage has no old records; restart only accumulates new NORMAL data; BLOCKHASH/RPC has historical breakpoints, with no old archive read paths for nodes/execution/proofs/RPC/P2P |

Any failure that occurs **before** enabling the Signer, new height production, P2P service acceptance, and external RPCs shall fail closed, producing reproducible errors, without initiating self-repair or post-event governance/state recovery for the first block. Genesis releases or already signed history cannot undergo silent root replacement. Post-Cutover must meet criteria such as L06 real new chain H/E/PBTS/Signer, normal EVM/Receipt, EIP-7685/funds, recovery, RPC/history isolation, real DA/complete ZK/at least one new NORMAL Accepted-finalized state. Pure penalty ranges, old history archival proofs, and mocks are not acceptable substitutes. Migration core activation acceptance can only be declared upon passing these checks; new bridges must still be activated independently per §5.5.3/G-A–G-G, while old bridges are handled separately. Abnormalities trigger secure shutdown for subsequent repair.

### 11.6 L01–L06 Work Packages and Operational Acceptance

| ID | State Migration Dedicated Delivery | Required Completion |
| --- | --- | --- |
| **L01** | Announcement / Contract Rectification and Grace Period | Native/ERC20 dual-type, legacy contract permissions/addresses, wallet/SDK/dApp, time/environment compatibility list, and realignment for legacy chains; V62 |
| **L02** | Source Final State and Offline Audit | Real source DB, offline archive-assisted auditing, account/code/storage/nonce/balance, old OVM ETH supply and native-only categories; no import of old blocks/Tx/Receipts; V63–V64 |
| **L03** | `.l2state` Dual roots, offline system deployment, and non-zero execution Genesis | Footer/Verify/hashed key, `l2state migrate/finalize` actual output, three lines/StateDeltaReceipt/full system contract CodeHash/old contract adjustment, EIP-2935 historical cleanup, path/hash reconstruction, `NonZeroExecutionGenesisBootstrap` actual geth execution/time boundary; V63/V66 |
| **L04** | Consensus/Execution True Capital and Permission Mapping | Verify Bond, BidBalance, RewardPool, historical principal, Registry and Owner permissions, and matching EVM account deductions. The old Validator and Gwei/Wei decimals are handled correctly. The funding source for the old bridge cannot be reused; V64 |
| **L05** | Old ChainID/System contract and startup rejection experiment | High-risk signature categories and actual protection measures, for each: `LegacyStateDispositionRef`, CodeHash/Storage/permissions/protected contracts, historical ring-shaped Storage/RPC isolation, non-zero-height Genesis true client import and rejection of unexecuted Delta, second implementation root-based reconstruction; G-H.PreCutover/V65–V66 |
| **L06** | New Genesis Read-Only Boot Check, Actual NORMAL, and Recovery | Every startup: `MigrationGenesisStartupCheck`, formal dual Genesis/`E=G`, initial full State verification and subsequent restart history Genesis/current valid state layered inspection, H/E/PBTS/Signer, funding/system phase, RPC, new chain DA/complete ZK/Accepted-finalized, and failure recovery; G-H.PostCutover/V67 |

L01–L05 can be tested during the operation of the old chain, but the formal source snapshot must have the same final SourceRef after the write operation is stopped; `G-H.PreCutover`, if it fails, the migration to a new Genesis cannot be released formally. L06 must be completed after the new Genesis is released; `G-H.PostCutover`, if it fails, the claim that the core chain migration is ready for production cannot be made. The above L work packages only apply to the consensus and execution mechanisms of the new chain; the funds, code, ABI, payment proof, Runbook, and independent access related to the implementation and liquidation of the old bridge should be specified in another plan, and this document does not include any dedicated testing or liquidation deliverables for the old bridge.

Formal State migration Runbook must include at least `actor,command,sourceCommit,sourceRoot,l2stateCommit,finalizeCommand,transformManifest,stateDeltaReceipt,legacyStateDispositionRef,targetRoot,nonZeroGenesisBootstrapVersion,startupCheckEvidence,precondition,postcondition,retry/idempotency,rollbackOrRollForward,signer`, and must provide tools for actually exporting/modifying account receipts, checking CodeHash/Storage for various system contracts, three-rod reconstruction, balance differential, historical isolation/ring storage cleanup, ChainID high-risk signature handling, and non-zero Genesis/startup rejection/crash recovery test results. Only an **offline audit before migration** can be performed via an independent archive; no old data retrieval or runtime reference is allowed for the target node and all RPC. If real deployment, evidence, or audit are not completed, it remains in `PendingEvidence`.

---

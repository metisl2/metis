# Deployment, Upgrades, Legacy Bridge, and Contract Acceptance

[System Contract Specification](README.md) / [Design Audit Index](../README.md)

Verify the deployment matrix, historical ABI, and layout, and conduct SC acceptance based on asset scope.

Implementation entries: [genesis/bridge.go](../../../genesis/bridge.go) / [genesis/legacy_assets.go](../../../genesis/legacy_assets.go) / [contracts/test](../../../contracts/test). Development evidence: [M6 Historical Messages and Agent Permissions](../../plans/m6.md#historical-messages-and-agent-permissions) / [M9 Historical Assets and SC17](../../plans/m9.md#historical-assets-and-sc17).

<a id="sc-19"></a>
## 19. Genesis, Contract Deployment, and Protocol Upgrade

### 19.1 Dual-chain Deployment and Initialization

Deployment Manifest/ContractDeploymentMatrix is a verifiable real deployment statement, not a on-chain Registry where administrators can arbitrarily modify addresses. The fixed L2 address is fully checked for duplicates; L1 ordinary deployments use the actual address. The prefix of the segment/address is retained, and no EVM privileges are granted. L2ETH and applicable LegacyTokenController use the fixed historical full address; the Predeploy address for other new systems is the implementation assigned in Appendix A for actual verification. Check existing Code/Nonce/Storage, actual Balance, chain domain, and historical compatibility; do not use empty address declarations as a mechanism to prevent preemption. All assigned L2 Predeploys suitable for this deployment mode must include legal code installed during Genesis, or (only if features are not enabled) protected disabled code and necessary nonce; the core entry point must not use a disabled placeholder to replace the core acceptance.

```mermaid
flowchart TD
    A["reproducible build + deployment plan"] --> V["immutable verifiers / required Factory and NativeTransfer"]
    V --> H["L1HistoryRegistry"]
    H --> S["L1Settlement"]
    S --> B["L1 bridge / assets / CallerFactory: Disabled"]
    A --> G["L2 Genesis: Code / Storage / Balance / Nonce"]
    G --> M["verify both Genesis roots and Deployment Manifest"]
    B --> M
    M --> R["core startup / real Settlement"]
    R --> X["specific BootstrapProof; target ready then source enabled"]
```

The diagram illustrates responsibility dependencies and deployment order; actual deployment follows the complete address dependency graph. L1Settlement addresses/GenesisAnchor may reference L2 Genesis, so it is necessary to first determine verifiable deployment addresses/instances, fully initialize the image and Genesis root, and then perform atomically protected installation/initiation to avoid self-referencing or unauthorized initialization by third parties. It should not be assumed that all components can be deployed linearly without addressing address dependencies. L1 NativeTransfer/bridge-assisted deployment must precede its actual use, and core bridgeless bootstrapping does not depend on bridges being enabled first.

The [L1 deployment procedure](../../guides/l1-deployment.md) and [Foundry script](../../../contracts/script/DeployL1.s.sol) generate, submit and verify both stages. Check runtime CodeHashes, ERC-1967 implementation and admin slots, actual ProxyAdmin and its independent owner, business Owner, pending owner, fixed dependencies and the two L1 operation authorization sets. Lock implementation initializers and create each stateful proxy with atomic initialization. Precompute CREATE addresses using the deployment nonce. Each L1 core proxy has a separate ProxyAdmin. Initialize the Registry, Outbox and Dispatcher with explicit two-step business Owners in their proxy constructors. Use `hub()` for Fresh Escrow, then verify its result from the proxy. Legacy Escrow must call `initializeLegacyBacking` atomically even for an empty array. Genesis sets Metis ownership and storage without public initializers. Public reinitialization and business overrides are prohibited. Record the initcode, runtime and dependencies of immutable verifiers, CallerFactory and NativeTransfer. The latter two follow their historical deployment rules. The existing ProxyAdmin serves as upgrade authority. Governance operations require no additional contract.

**Persistent bridge devnet (M7.14).** The fork rehearsal and live deployment use the same Ethereum roles. The Hub and Dispatcher proxy initializers receive account 3 through `outboxOwner` and `dispatcherOwner`. Account 0 deploys, provides initial funds, owns the Registry and Vault and pins development proofs. Account 1 owns the ProxyAdmins and governs proof configurations and upgrades. Account 2 registers checkpoints. Only account 4 receives the initial Prover grant for `acceptRange`. Both DA publishers use separate generated keys. The local scripts commit each complete wallet before the deployment dry run. The bridge plan selects the Registry, Hub and Dispatcher owners for both initial calls and replay. Initialization checks both business Owners against account 3 before funding the planned address. The ceremony journal controls transaction reuse only. Recovery of a local range requires the Prover receipt and original calldata. General finalized evidence discovery remains independent of the local signer. This keeps browser control transactions independent of settlement nonces from deployment onward. The one-shot bridge scenarios retain account 0 for both business Owners. These local assignments leave Metis Genesis roles and the two-step transfer procedure unchanged.

The [Legacy preflight](../../guides/l1-deployment.md#preflight-inherited-assets) reconstructs the approved tree from Genesis. A batch contains all approved generations for one underlying, in increasing order on each chain. Check the original token reservations on both chains and run the batch before any exit consumes part of the attested backing. A partially installed batch on one chain does not authorize the peer. Retain the frozen liabilities and the independent funding checks at both opening and activation.

Approve the initial program and schedule prefix independently. Compare the exact Guest release’s Ethereum genesis, history version, Beacon preset and program commitment against the selected Registry and adapter. Verify the empty installed upgrade list at the recorded Settlement deployment and role-authorization blocks. Preserve all separately approved future activations. A bridge deployment checks the installed schedule against the approved prefix at its own block. A missing entry is permissible only while the first outstanding activation is strictly beyond the accepted execution watermark and the L1 block timestamp plus one second. Preserve frozen deployment receipts and approvals when governance appends later entries.

### 19.2 L2 Genesis Products and Startup Validation

Foundry produces the creation bytecode, runtime templates with immutable references, ABI and storage layout. The fresh Genesis producer runs the precompiled constructors in the embedded Go execution engine at the fixed L2 addresses. The allocations include the resulting runtime with immutables, storage key/value pairs, initial owners and registries, sequence numbers, ring records, nonces and funded balances. It includes system address occupancy, complete code and actual initial state, supply, and a joint verification of the two Genesis Roots.

- `fresh-genesis`: Independent Genesis Builder, does not read the old chain State; actual H=0/E=G (fresh according to the main specification), independent NetworkInstanceID; actual initial L1Anchor and its L1Origin projection, CL native roles/fund configuration, Hub Owner, OperationsVault Owner, Treasury Owner, OperationsVault actual balance; bridge and Reserve Lock/Release Disabled, L2ETH fixed identity and actual support, initial valid Sequencer and Validator according to the main specification §5.5; no deployment of LegacyTokenController, no introduction of old asset access configuration or migration product dependencies.
- `legacy-migrate`: Inherits the independent objectives of Genesis State construction boundaries from the main specification §11 and the input from the liquidated old bridge from §21. There is a grace period for improvements during the operation of the old chain, the old bridge is upgraded and closed in advance, and all fund inflows and outflows as well as liquidations are completed. After the source State is frozen, only the [metis-l2state](https://github.com/metis-devops/metis-l2state) offline finalize execution of the approved target account Code/Storage/Balance/Nonce differential, real dual roots and LegacyStateDispositionRef; L2ETH and LegacyTokenController are installed with compatible code at their original addresses, while ordinary old representations keep the Token with its actual Code/Storage; METIS is the native token, and the original address of MVM_Coinbase is replaced with WrappedMetis. The specific State conversion is defined by l2state. No startup or first-block patches are performed. The risk of the old signature of ChainID is retained for independent verification. The transfer of funds from the old L1 Bridge and the acceptance of single-asset settlements follow §21; the bridge’s initial state remains Disabled.

The node starts with a read-only verification of the actual Genesis, protocol version, system account codes/Storage/permissions, and the native initial state; any mismatch results in a fail closed state before signing/service. Core DA charging and vault ownership are available while the bridge is Disabled. SC16, T02/T04/T24, V15/V26/V60/V68–V72; legacy: additionally SC17, V62–V67, G-H.

In the current bridge configuration, Genesis pins the Ethereum Settlement, HistoryRegistry, Hub, Dispatcher, Registry and Escrow proxies. Each binding includes the proxy address and runtime CodeHash. Check the implementation and ProxyAdmin separately at initial deployment. The L1 Dispatcher constructor binds the Metis source descriptor. Its proxy initializer `initialize(address admin, bytes32 approvedOutboxCode)` sets the business owner and approved L2 Outbox runtime hash. The L2 Dispatcher uses the Hub binding, and the L2 Outbox uses the Dispatcher binding for activation and refunds. These bindings apply before activation, during pauses and across all Epochs of the fixed Outbox in each direction. The Genesis package reader matches the stored Hub, Dispatcher and Settlement bindings to the manifest. It verifies the Ethereum source domain with the L2 Dispatcher’s immutable `sourceDomain()` getter and checks the initial Metis Outbox tree at the approved domain for the configured capacity and a zero count. The independent ProxyAdmin owner retains on-chain authority. Apply the [governance trust boundary](../protocol/versions.md#governed-l1-proxies) for compatible replacements. A formal protocol upgrade is required for incompatible layouts or semantics.

Read the proof-bearing [Outbox and Dispatcher slots](messages.md#sc-10) at each actual proxy or predeploy. The L1 Dispatcher stores its approved Outbox code hash in slot 5. The L2 Dispatcher stores the Hub deployment in slots 5 and 6. The L2 Outbox stores its Settlement route at 5–8, Ethereum Dispatcher at 9–10, Bootstrap at 11 and fixed fee at 12. Check each initial owner, pending owner, pause state, initial rates, empty tree, absent execution checkpoint and disabled routes. Preserve these bindings, historical debits, results, trees and caches through compatible upgrades.

### 19.3 L2 Hard Fork Code Upgrade (without Proxy)

V1 schedules no fixed-address L2 code replacements. [Development acceptance](../../plans/m3.md#l2-predeploy-upgrade-mechanism) covers a code-only DepositEscrow change and a joint fork at two fixed addresses. In the joint test fork, Hub migration reads the new Escrow interface after its code change. This dependency determines the order for this fixture. Each approved fork defines its own order and identifies which addresses require state conversion. [Independent replay](../../plans/m5.md#l2-predeploy-replay-mechanism) uses the same signed history. These fixtures supply no production version, activation, proxy, upgrade entry point or operator-configurable migration.

Changes to fixed L2 predeploy code require an approved protocol upgrade. Ordinary Owners, EVM calls and ProxyAdmin cannot perform the transition. Approval must specify the following inputs.

```text
ContractUpgrade = (fromProtocolVersion, toProtocolVersion, activationTimestamp,
                   contractAddress, expectedOldCodeHash,
                   newRuntimeCodeHash, exactNewRuntimeCode,
                   oldStorageLayout, newStorageLayout,
                   stateTransitionRef)
```

Use the [execution-time schedule](../protocol/versions.md#execution-and-enqueue-time). CL-only results leave EL untouched. Before standard pre-block processing on the next NORMAL, authenticate each due predecessor, actual code hash and layout, apply its deterministic transition, and verify the resulting state. The parent EL header establishes progress even if code hashes repeat. Only joint installation advances it. DA splits at the first native version change. Approval requires Go, Rust, proof and Witness agreement on the complete sequence and its worst-case budget.

Fixed address, account identity, Nonce/Balance retention; simple code upgrade does not alter asset balance. Storage uses a compatible layout or explicitly verified deterministic state transition, without providing a general arbitrary Storage setter. If there is a bounded transition involving state layout, full prior and subsequent state relationships, resource limits, and a proven proof path must be provided. Retain stable instances, sequence numbers, original queue timestamp/original bytes, historical authorization, unconsumed queues and their historical decoding/acceptance capabilities, Escrow refunds/native results (§4.1); OperationsVault owner/pendingOwner; Vault/Treasury actual balance; L1Origin legal historical retention rules; Bridge historical domain/nonce/lock root, Caller address and uncreated derived capabilities, external allowance, mapping/feeVersion, asset supply/principal, receiving preparation/closure/retirement, results, debits and historical evidence. The old bridge historical layout, fixed address permissions, legal old representation assets, and all historical new bridge responsibilities must be retained; L2ETH compatible layout and balance/allowance/supply retention. New instances must retain the old legal responsibilities, and cannot reset paid amounts or lose the proven path of old messages. SC16 (legacy also SC17), main specification §5.6, V60/V68–V72/V77–V79, DZ04–07/13.

### 19.4 L1 Core Upgrade and Historical State Preservation

The independent upgrade owner controls each designated L1 transparent proxy through its existing ProxyAdmin. The business Owner has only the documented application permissions. Verify implementation address and CodeHash, initialization, ProxyAdmin and upgrade owner at deployment. [Runtime authentication](../protocol/versions.md#governed-l1-proxies) pins the proxy and opens its storage under the authenticated historical state root. A state proof cannot certify an implementation’s semantics. Before authorizing an upgrade, review code, dependencies, layouts, permission transfers and every outstanding obligation, including balances, publication bitmaps, Accepted records, registrations, caches, payments, mappings and historical Callers. Incompatible changes require a formal protocol upgrade.

The [Settlement governance operations](settlement.md#73-routing-history-and-permissions) are independent. Approve each immutable program and verifier under its own ProofConfigHash. An approval neither activates a protocol version nor replaces another program. Append the consecutive activation only after verifying an enabled route for the current Registry history version. Before a Registry rule change, authorize all required combinations for delayed and scheduled work and compare the new implementation’s immutable parameters to independent Guest approvals. Upgrade the same Registry proxy and preserve every prior registration. Keep old programs, verification keys, formats and enabled routes for outstanding proofs. Disabling an approved key stops subsequent acceptance and preserves every historical record and message right. SC01/08/16 apply.

<a id="sc-20"></a>
## 20. Engineering Implementation, Testing, and Release Gates

### 20.1 Unified Engineering and Module Dependencies

| Audit subject | Current implementation |
| --- | --- |
| Build and Dependencies | [Foundry Configuration](../../../contracts/foundry.toml) / [Soldeer Locking Dependencies](../../../contracts/soldeer.lock) |
| Deployment Boundary | [L1 Contract](../../../contracts/contracts/l1) / [L2 Contract](../../../contracts/contracts/l2) / [Shared permissions, bridges, and proofs](../../../contracts/contracts/shared) / [Development-specific contract](../../../contracts/contracts/dev) |
| Initial State and Acceptance Criteria | [Genesis Build](../../../genesis) / [Contract Testing](../../../contracts/test) / [Cross-Language Bridge Vector](../../../spec/testvectors/bridge) |

The default Foundry profile uses via-IR with 200 optimizer runs. The L1 and L2 dispatchers and the DeployL1 script use via-IR with one optimizer run. Unify Solidity/Foundry/OpenZeppelin baselines; L1 applies the Upgradeable base library. Lock the solc/Foundry/OZ and all dependencies, Optimizer/viaIR/EVM Version/Metadata, and build platforms. Output complete InitCode, Runtime, ABI, Layout, deployment/upgrade artifacts, and a deterministic Hash. The bidirectional BridgeDispatcher/Hub reuses the abstract execution/sending core and internal Library. The source authentication/permissions/funding parts are implemented separately; there is no shared code via business DELEGATECALL. Go abigen, TypeScript ABI, Rust protocol types, and the common Golden Vectors are generated or strictly verified from the same audited machine specifications. Handwritten, unverified Hash/slot/selector explanations are prohibited. The accurate build inputs, dependencies, code, layout, real tests, and version and runtime identity checks for each implementation and historical versions are provided. SC09/11/16.

### 20.2 Implementation Phase and Parallel Ordering

| Corresponding main specification phase | Contract Delivery and Exit Conditions |
| --- | --- |
| Phase 0 Feasibility | Shared codecs, hashes and proof slots, historical SSZ/MPT, complete Blob KZG verification in the DA Guest, end-to-end external proof interface, core system calls, actual funds and DA prepayment, maximum single message and Caller gas. Verify high-risk paths before freezing. |
| Phase 1 Core Chain | L1Origin, Hub/Escrow, Treasury, OperationsVault, True Genesis/System CALL/Native funds; Common CL/EL state root and go/rust differential, no bridge dependency |
| Phase 2 Core Settlement | Actual HistoryRegistry, verifiers and Settlement. Signed Blob transactions and complete aggregate proofs over one and multiple Batches, consecutive Accepted endpoints and independent historical sources and finality in a controlled environment with the bridge disabled. |
| Phase 3 Bridge | Bidirectional messages/proofs, assets/Generic/costs/refunds and lifecycle, real Ethereum Finality, fully enabled L2 bridge complete STF,Executor/SDK collaboration; old representation of assets applicable to legacy, L2ETH/Controller layout and real settlement path; output for implementation and evidence to be formally implemented |
| Phase 4 Release | Formal deployment matrix, maximum valid load, recovery, auditing, freezing; approved versions and all applicable gates; Core starts first, target network is specifically Accepted-finalized(E>G) as formal bridge evidence; Prepare target according to direction first, then send source; METIS for additional acceptance; Legacy for actual migration input/asset acceptance (§21) |

The encoding can operate in parallel according to the frozen logic interface, and the acceptance dependencies are not necessarily all sequential. The core must meet the applicable G-A/B/C/D/E/G (G-H applies additionally for legacy), G-F/G-G, and EX applicable directions; the status of the bridge or Executor online cannot be used as a prerequisite for core bootstrap. All active businesses must enter the real ZK; it is not allowed to only verify the core while ignoring the actual state transitions of the bridge (including the real EVM execution with the applicable LegacyTokenController and old tokens). Before freezing the formal source State, legacy must obtain independent preconditions for the closure/liquidation of the old bridge plan and the confirmation of the owned assets as acceptance evidence; State migration and compatible layouts are part of the target initial state via G-H and SC17; the actual transfer of each inherited asset, special access, and payment must pass through the asset part of G-F/G-G and SC17 before activation in a specific direction, without relying on the new bridge for core bootstrap. The status of release and verification evidence follows `PendingEvidence → PrototypeVerified → AuditedForActivation → Activated(version)`; document approval does not equate to production activation.

### 20.3 Test Levels and Real Evidence

| Level | Implementation |
| --- | --- |
| Unit / Fuzz | Foundry Forge Units, strict ABI/RLP/SSZ/Proof, boundary integers/empty values/overflow, malicious calls and permissions |
| Invariant | Consumption, Asset Balance/Supply, Refund Exclusivity, local vault receipts, Lifecycle, Ring/Queue/IMT, Historical State Protection |
| Fork | Locks the behavior of the actual historical Ethereum Fork, EIP-4788/4844/6780/7702, real accounts/Storage/agents; applies to legacy real old chain State, fund migration, and historical deployments; future Fork differential |
| Differential | Solidity/Go/Rust/TS Golden Vectors, real geth/evm2 and standard Ethereum execution, as well as Metis differences |
| Integration | True dual-chain deployment/Genesis, native calls of CL/EL, real Blob/transaction/Receipt/MPT/IMT, self-execution by Executor and clients, rollback/elimination/rotation/upgrade/reorganization |
| ZK Integration | Realistic complete STF, DA/KZG/History aggregation, and actual L1 Verifier, as well as independent native verification of each finalized endpoint; maximum resource envelope |
| Security Audit | Independent auditing, malicious proof, reentrancy, unauthorized identity and fund access, Gas/return data/resource attacks, upgrade and historical recoverability |

`vm.store`, `vm.etch`, `vm.prank`, etc. are only used for testing construct states/negative examples and cannot replace a real Genesis installation, native SYSTEM_ADDRESS calls, system resources, the actual final outcome of historical data, or the real ZK. Each set includes actual inputs, execution commands, expected assertions, locked builds/dependency hashes, real transactions/root/Proof/costs/Gas/deployment bytecode, failures/negative evidence, responsible parties, auditing, and applicable rules. The SC01–SC17 in Appendix D are independent of V/DZ/EX/P2P numbers and do not replace existing acceptance criteria; features that have not been proven are not released.
<a id="sc-21"></a>
## 21. Old Asset Bridge Migration

### 21.1 Scope and Prerequisites for Migration

Applicable only to `legacy-migrate`. This section defines the asset continuation for liquidated old bridges and the constraints of the target Genesis contract, and is not applicable to `fresh-genesis`. Old L1/L2 Bridges are upgraded in advance prior to migration and their service entrances are closed to complete the settlement of all transactions involving these old bridges; once fully closed, they are no longer allowed to incur new principal liabilities or process business deliveries/payments via the old bridges; only the independently managed migration process handles the disposition of the liquidated funds. The completion of settlement, the actual final closure, and the confirmation of assigned assets serve as acceptance inputs for the independent old chain migration process, and this document does not define their settlement algorithms or closure mechanisms. If an old bridge still has unpaid principal or the aforementioned facts cannot be verified, it fails the legacy prerequisites for the independent old bridge plan, and the source State shall not be formally frozen or switched. This condition is verified by the independent plan, while G-H only reviews account disposition, compatibility layout, Genesis, and core initialization that affect the target State, without overseeing the liquidation process of old bridges. Actual L1 migration funding and repayment are subject to separate verification under the single-asset activation protocols in §21.3/§21.7.

Carry all outstanding user balances and native rights into the new inventory. Verify attributable funding in the new Escrow and the installed Reserve. Start with zero messages in each direction and zero in-flight principal. Complete all legacy transfers and refunds before the cut. Preserve the historical tokens and backing independently of which assets receive launch approval.

### 21.2 Migration Responsibilities and Input Output

| Responsibilities and Boundaries | Input/Output |
| --- | --- |
| Preparation for Migrating Independent Old Chains | Old L1/L2 Bridge upgrade is closed, all fund inflows and outflows have been settled, and the assets belonging to the old L1 and actual fund transfers have been completed; evidence for closure, settlement, asset attribution, and fund transfers is provided |
| metis-l2state | After completing the freezing of the source State according to Specification §11, the target Genesis Code/Storage/Balance/Nonce verification construct and LegacyStateDispositionRef will be generated. The compatible contract code specified in this document will be installed. METIS will become the standard EVM native token, and the original address of MVM_Coinbase will be replaced with WrappedMetis. |
| This smart contract specification | Compliant with L2ETH, LegacyTokenController, existing representation asset mapping, and protected asset operation paths; truly supports fund allocation, inheritance supply, repayment, deployment, and activation verification. |

The actual old chain State conversion and other old system contract handling are subject to [metis-l2state](https://github.com/metis-devops/metis-l2state) and the approved migration output; this document does not define additional rules for the old METIS balance/allowance migration, the initial state of WrappedMetis, or the initial balance structure of Reserve. The extension period for old chain rectification and the offline finalize process inherit the main specification §11, and migration is not executed during the target chain’s operation period. The contract engineering output, including the actual Runtime Code, complete compatible Layout, fixed dependencies, and necessary legal initialization descriptions, is provided to l2state for installation; the actual results are based on the target Genesis authentication root. No migration status can be added through a regular Owner, public initializer, first block system call, or new bridge funding entry.

### 21.3 L1 Supports Fund Migration

The new L1BridgeEscrow is deployed according to §12.3/§19.1; the bridge is disabled. The old L1StandardBridge will be fully attributed to the real ETH/ERC20/METIS support funds from the old chain through its independent protected upgrade process, which are transferred into the new Escrow (ERC20 is actually transferred; ETH is transferred via permanent NativeTransfer under §12.5 without callback). The amount and target of the funds transferred are determined and verified through the independent migration process, and no special interfaces, roles, or any withdrawal capabilities for the new Escrow are added. The actual asset balance of the new Escrow is the only fund that can be used; the transfer itself does not establish a new MessageID, historical lock records, or additional liabilities.

Verify asset ownership by referencing actual historical deployments and the `deposits` field in the ChainID dimension of [L1StandardBridge](https://github.com/MetisProtocol/mvm/blob/develop/packages/contracts/contracts/L1/messaging/L1StandardBridge.sol) in historical ledgers. If the old bridge supports other chains or services, its associated funds and responsibilities must be excluded, and the migration shall cover only all assets belonging to this old chain. Compare the actual balances of the old bridge and the new Escrow based on underlying assets, verify actual fund transfer transactions, actual code/agent upgrade permissions, the final shutdown status, and other responsibilities in related domains; source code statements, ledger amounts, events, or separate balances of the new Escrow cannot replace evidence of ownership and actual transfer. Assets that fail to be transferred successfully or are not fully transferred will not pass activation verification; other assets that have independently passed access controls will not be invalidated as a result. The authority for old bridge upgrades and their trust assumptions shall be recorded accurately, and business shutdown flags or Owner-reported descriptions shall not be regarded as cryptographic permanent restrictions on upgradable code.

### 21.4 L2 System Contract Disposal and Compatibility Layout

The fixed old system addresses are derived from the actual old chain and [Lib_PredeployAddresses](https://github.com/MetisProtocol/mvm/blob/develop/packages/contracts/contracts/libraries/constants/Lib_PredeployAddresses.sol); these addresses are specifically used for asset bridge continuity. Other system contracts are handled according to l2state and §19.1 for duplicate checking. The replaced old L2 system contract code must be compatible with the actual migration source Layout (including fields introduced due to the shutdown of upgrades before migration). The original account identity and historical states that are not part of a legitimate l2state transition should be preserved. No L2 Proxy.

| Old Contract | Old Address | Target State/Boundaries |
| --- | --- | --- |
| OVM_ETH | `0x420000000000000000000000000000000000000A` | Original address installation §13.1 L2ETH; Original ERC20 balances, allowance, totalSupply, metadata, and historical fields remain unchanged |
| L2StandardBridge | `0x4200000000000000000000000000000000000010` | LegacyTokenController is installed at the original location, compatible with the original layout; the old cross-chain service entry no longer has the ability to manage asset disposition. |
| MVM_Coinbase | `0xDeadDeAddeAddEAddeadDEaDDEAdDeaDDeAD0000` | l2state original address is replaced with WrappedMetis; METIS is a native token and does not form a mirror asset of New Bridge ERC20. |
| L2StandardTokenFactory | `0x4200000000000000000000000000000000000012` | No longer provides the old representation of asset creation capability; actual disposition is determined by l2state. |
| L2CrossDomainMessenger | `0x4200000000000000000000000000000000000007` | No participation in Xinqiao; actual handling is determined by l2state |
| L2ToL1MessagePasser | `0x4200000000000000000000000000000000000000` | No participation in Xinqiao; actual handling is determined by l2state |
| Other legacy system accounts | Actual old chain address | Determined by l2state; cannot serve as a bypass for new bridge authentication, permissions, or fund allocation |

**L2ETH Compatible Baseline.** Based on the inheritance relationship from the old [OVM_ETH](https://github.com/MetisProtocol/mvm/blob/develop/packages/contracts/contracts/L2/predeploys/OVM_ETH.sol) and [L2StandardERC20](https://github.com/MetisProtocol/mvm/blob/develop/packages/contracts/contracts/standards/L2StandardERC20.sol), the candidate historical Layout is as follows; this is not a production slot declaration.

| Candidate Slot | Historical Field | Constraints |
| --- | --- | --- |
| 0 | `_balances` | Original Mapping key/slot and all values remain unchanged |
| 1 | `_allowances` | The original double-layer Mapping key/slot and all values remain unchanged |
| 2 | `_totalSupply` | Maintain the original actual supply |
| 3 | `_name` | Original dynamic string encoding and actual values remain unchanged |
| 4 | `_symbol` | Original dynamic string encoding and actual values remain unchanged |
| 5 | `l1Token` | Keep the historical fields and getters; they are not involved in authorization. |
| 6 | `l2Bridge` | Keep the historical fields and getters; they are not involved in authorization. |

`fresh-genesis` and `legacy-migrate` use the same compatible L2ETH Runtime Code; the fresh version performs a legal initialization, while the legacy version does not re-initialize or migrate the aforementioned ERC20 fields. The actual compiler/dependencies, inheritance order, packing, dynamic slots, all historical layouts, and the real deployment CodeHash must be verified, and any new fields added must not conflict with existing slots. The old `mint/burn` no longer has disposal capabilities; only the four new bridge authorization entry points in §13.1 can perform operations on the corresponding assets. Compatibility with getters does not mean the old interfaces can still send or execute operations.

**LegacyTokenController Compatibility Baseline.** Derived from the old [L2StandardBridge](https://github.com/MetisProtocol/mvm/blob/develop/packages/contracts/contracts/L2/messaging/L2StandardBridge.sol) and [CrossDomainEnabled](https://github.com/MetisProtocol/mvm/blob/develop/packages/contracts/contracts/libraries/bridge/CrossDomainEnabled.sol), with candidate slot 0 set to `messenger` and slot 1 set to `l1TokenBridge`; these two fields and other historical slots in the actual source contract remain unchanged and are not used as the basis for new permissions. The actual frozen layout is determined by the real deployment and the last approved code before migration, and this candidate table does not override the actual fields. If necessary for new protection fields, independent namespaces with full validation or explicit compatible additions can be used; neither the old layout nor the old accounts will be reinitialized.

For network directories, root seals, and startup verification on the new chain consumption side, refer to [Main Specification Offline Migration Delivery Format](../protocol/legacy.md#offline-migration-delivery-format).

### 21.5 LegacyTokenController (P1)

Install the approved runtime at the original bridge authority address. Preserve the two historical address slots. Only L2Outbox can request a burn and only L2BridgeDispatcher can request a mint. Authenticate the actual historical token code hash, underlying, bridge address, direction and the one-use principal transcript at each call. Keep the historical balance, allowance, metadata and nonce. Reject a supplied replacement token or a different burn account.

For withdrawals the user approves Outbox. Verify the exact transfer to Outbox, including unchanged supply, before authorizing the Controller. It burns that amount from Outbox. If the previous balance was 7 and the transfer 30 the resulting balance must be 7, and total supply must fall by 30. On delivery or refund mint the exact amount to the corresponding original recipient. Revert the transfer and allowance change if any step fails. Check the same-transaction rollback and [source authorization](assets.md#sc-12) in both directions.

### 21.6 Historical assets and bidirectional continuity

Freeze all inherited liabilities, escrow allocations, approved CREATE addresses and actual transfer evidence before calculating C and the approval root. Settlement evidence refers to old bridge clearance and actual transfer. Verify three nonzero evidence hashes and actual attributable backing >= approved backing >= total liability >= authenticated supply. Record ordinary ERC20 opening amounts once per strictly increasing token, positive, excluding ETH and designated METIS. Verify proxy storage and actual balances separately. For prefunding a predicted Escrow, bind the approved deployment sequence to the deployer nonce, then verify the transfer and balance at the funding block used in each approval. The transfer must preserve the predicted addresses. Verify the same custody again after deployment. Opening the ledger moves no tokens.

Use the inherited C directly as each approval leaf. Reject duplicates. Sort leaves ascending and place leaf j at 2n-2-j in a zero-based complete tree. Combine children from n-2 down to zero by hashing their sorted concatenation. A singleton uses an empty proof. An empty root prohibits all inherited admissions and leaves the migration inventory requirement intact. Preserve ETH and METIS kinds.

Install the [complete historical token pairs](../protocol/legacy.md#bridge-inventory-and-opening-commitments) with `LegacyL1AssetMappingRegistry.initialize(admin,tokens)` in the proxy creation transaction and as the final constructor argument of `LegacyL2AssetMappingRegistry` at Genesis. Each `LegacyPair` encodes the L1 underlying then the original L2 token. Verify both getters at both installations, including pending and zero-supply pairs. Measure initialization with the actual inventory and target limits before release. Never truncate it or substitute the funded subset.

Register all approved generations for a given underlying before moving principal. All inherited ERC20 generations require both directions and the original token. Reject a standard representation for that underlying. For each original token activate the withdrawal and then the deposit under [§16](assets.md#sc-16). Protect the last route in each direction under [§17](assets.md#sc-17). Later additions require a protected upgrade and a fresh audit of supply, in-flight principal, previous redemptions and backing.

### 21.7 Initial Payment and Activation Acceptance

Verify the closure of the old bridge and all fund transfers and settlement processes, using the confirmed, genuine Ethereum finalized evidence and the real target Genesis as the initial baseline for verification. The actual initial support relationship (the new bridge has not yet generated principal or fee obligations; the amounts use the same minimum unit as all assets):

```text
B_ERC20,0(asset) >= sum(S_i,0)   // all distinct legitimate representations of asset
B_ETH,0 >= S_L2ETH,0
B_METIS,0 >= U0
```

Use the actual attributable backing held by the Escrow. Count each distinct representation once including unapproved rights. U0 includes all EL balances outside the Reserve plus CL custody in wei. Wrapped supply does not add to its native collateral. Confirm the real Reserve and inherited supply from the final state. Start both streams at count zero without importing outstanding messages. Apply [§18](assets.md#sc-18) at every later activation.

| Acceptance Boundary | Gate |
| --- | --- |
| Old Bridge Closure/Clearance and Asset Allocation Confirmation | Independent pre-acceptance for the "Old Bridge Migration and Liquidation Plan"; SC17 verifies the accepted inputs, blocking formal legacy source state freezing and switching if documents are missing, and does not fall under G-H liquidation and approval. |
| Final State, Compatible Code/Layout, Real Target Genesis | Main specification G-H.PreCutover and SC17 target initial state section; certification absence blocks release of target Genesis |
| New Chain Core Launch | Original G-A/B/C/D/E/G and applicable G-H; Bridge Disabled, core real NORMAL/DA/ZK/Settlement cannot be activated via new bridge or Executor online is a prerequisite |
| Single asset continuation | G-F/G-G, SC17; genuine L1 relocation, identity/facility freeze, complete supply and payment evidence, METIS additionally §18.3; insufficient or unverified cases remain Disabled/PendingEvidence, with no exemption from liability |
| Direction enabled | §16 Specific Target Network: Accepted-finalized (E>G), target preparation first, source-side authentication later, and acceptance of existing EX applicable directions; E→M: verify both public submission and automated worker operation |

The core may start while bridge service is interrupted. If funding or evidence is incomplete, keep the affected routes Disabled and retain all obligations. Record the cause and recovery requirements. No owner can waive settlement, substitute another asset, or bypass Bootstrap, preparation and sending proofs. SC17 applies to inherited assets. Confirm both directions for each original ERC20 before signing off its continuity.

Use the [inherited commitment C](assets.md#sc-12) directly for registration, preparation and activation. The approval binds both permissions, the exact contract, controller code and funding evidence. Verify the underlying, bridge authority, decimals and supply at the authenticated execution state.

`initializeLegacyBacking` writes the opening ledger during Escrow proxy creation. Verify custody separately before registration. An original holder can withdraw against migrated principal without a prior deposit. Check both the book value and actual assets. See [controlled evidence](../../plans/m9.md#historical-assets-and-sc17) and [formal asset continuity](../../legacy-cutover.md#continuity-by-asset).

### 21.8 LegacyAssetMigrationManifest and Implementation Evidence

`LegacyAssetMigrationManifest` is a supplementary feature for the offline legacy aspect of the Deployment Manifest, which is linked to the frozen state of the old chain, Ethereum finalized evidence, the target Genesis, and asset continuity; it is not an authority on the blockchain for Registry, StateRoot, or payment vouchers. After the target Genesis is constructed, the Manifest is generated, and versioned evidence is added based on actual migration progress and individual asset acceptance, while retaining corresponding aspects and historical records; the Manifest containing the target root is not written back into Genesis Storage. The fixed access configuration and code input required before deployment are separately frozen for inspection. Logical structure:

```text
LegacyAssetMigrationManifest
    legacyNetworkIdentity, targetNetworkInstanceID
    legacyL2BlockHash, legacyL2StateRoot
    ethereumFinalizedStateRef
    targetGenesisStateRoot, legacyStateDispositionRef
    legacyBridgeClosureEvidence, legacyBridgeSettlementEvidence
    assets[]

LegacyAssetRecord
    assetID, assetType, l1Token, legacyL1Bridge
    migratedBacking, migrationTransactionRefs, backingEvidenceRef
    representations[]

LegacyRepresentationRecord
    l2Token, representationKind, runtimeCodeHash, storageLayoutID
    decimals, totalSupply, generation, directions, mappingCommitment
```

`ethereumFinalizedStateRef` binds the actual L1 BlockHash/StateRoot and the facts regarding closure/financial ownership; each asset `backingEvidenceRef` is bound to the actual migration process and the corresponding finalized support evidence, with batch inspections not mixing different aspects; `targetGenesisStateRoot` is the actual target EL root, and LegacyStateDispositionRef binds the actual input/output and dual roots evidence for migration. Evidence of closure/clearance completion comes from the independent old chain migration process. Each underlying asset is recorded uniquely for the actual migration support, and assets are represented as having all legal existing holdings; a single token has only one supply measurement, and when multiple mappings are associated with the same responsibility, this record is referenced. METIS additionally registers the actual Reserve, certified CL/EL native rights and support evidence, and does not use ERC20 representation of supply as METIS’s responsibility; fields not applicable are marked as N/A. Existing responsibilities that have not been registered or approved retain their actual identity/supply, and fields without a valid generation or commitment are marked as unregistered, without falsifying actual values. The Manifest does not replace the actual state, account code/Layout, historical proof, financial ownership, or New Bridge business certification.

Implement freezing of S13, and acceptance of SC17 (Appendix D/E). T17/T18 is responsible for compatible contracts and the actual old Token disposal pathways; T19 is responsible for mapping existing assets, actual support, and settlement; T24 is responsible for historical construction, full collision checks, verification of real l2state Genesis and deployment; T25 is responsible for mapping new bridge SDK assets and constructing ordinary transactions. Real old chain State Fork, actual Genesis after migration, real funds/trades on dual chains, and complete STF/ZK must be proven through joint verification; the Layout cannot be used as evidence by deriving it from mock old Tokens or source code. The Executor only handles the actual Envelope/Proof/message status of the new bridge, without old bridge message tasks; DA/ZK verifies all actual EVM executions (including applicable Controller/old Tokens) after verification from the authenticated Genesis, without adding old chain historical proof procedures. Missing evidence remains PendingEvidence.

---
<a id="sc-a"></a>
## Appendix A. Contract Addresses and Deployment Matrix

### A.1 Ethereum L1

| Physical Unit | Security Level | Deployment and Upgrade | Initial/Primary Dependencies |
| --- | --- | --- | --- |
| L1Settlement | P0 | Transparent Proxy, independent ProxyAdmin owner | Genesis anchor, independent publisher and prover roles, fixed Registry, append-only protocol schedule and proof configurations keyed by ProofConfigHash |
| Range verifier adapter | P0 | Immutable deployment per approved release | Exact ProgramID, VK, proof configuration, 896-byte journal schema and verification dependencies |
| HistoryRegistry | P0 | Transparent Proxy and dedicated ProxyAdmin | EIP-4788, Gloas SSZ, permissionless registration and persistent checkpoint versions. Review the Ethereum genesis, Registry instance, history version and Beacon rules at deployment and upgrade. |
| L1OperationsVault | P1 | Direct deployment | Local ETH service receipts and owner-controlled withdrawals |
| L1BridgeHub | P1 | Transparent Proxy | Fixed Registry, Escrow, Vault and Dispatcher, initial routes disabled |
| L1BridgeEscrow | P1 | Transparent Proxy | Fixed Hub/Dispatcher direct authorization; real funds; one-use principal authorization |
| L1BridgeDispatcher | P1 | Transparent Proxy | Settlement proxy, Assets/Caller, Source Liability and Refund; Disabled |
| L1AssetMappingRegistry | P1 | Transparent Proxy | Historical Mapping and Restricted Registration |
| L1CallerFactory[v] | P1 | Immutable deployment for historical versions | Fixed Dispatcher/Historical Caller Creation Rules |
| GenericCaller | P3 | CREATE2 Dynamic Immutable | SourceKey, Fixed History InitCode |
| EIP-7997 Factory / NativeTransfer | P3 | Standard Factory / Permanent CREATE2 | Applicable to Fork, Real CodeHash |
| L1 METIS ERC20 / Supports Token | EXTERNAL | Real historical asset identity | Release/Upgrade/Behavior lock evidence; METIS independent access control |

L1: No, 0x42 reserved zone. Addresses, ProxyAdmin/upgrade owner, actual implementation, all dependencies and initialization must be recorded item by item. Core implementations with no business management responsibilities only expose the entry point for the monitored business, without adding an additional business owner.

### A.2 Metis L2

The addresses in the following table are entirely in the `0x420000000000000000000000000000000000` format with a four-digit suffix (20-byte addresses); L2ETH and applicable LegacyTokenController have fixed complete historical addresses, while the others are Predeploy allocations that require actual verification and freezing.

| Suffix | Physical Unit | Level | Genesis Initial State and Dependencies |
| --- | --- | --- | --- |
| 000A | L2ETH | P1 | Fixed address, unified compatibility with old Layout Runtime, real supply support; dedicated Mint permissions |
| 0010 | LegacyTokenController (only for legacy-migrate) | P1 | Original L2StandardBridge address and actual compatible layout; fixed Outbox/Dispatcher/Asset Registry; no Owner |
| 1000 | L1Origin | P0 | Real Parent Anchor projection, circular legal initial state |
| 1100 | L2RequestHub | P0 | Owner, instance, queue cursors and fixed KeyReveal DA fee. Populate the admission identities at slot 7 from the Genesis roster starting at index 0. Leave nominations empty at slot 8. |
| 1101 | L2DepositEscrow | P1 | Fixed Hub as lock caller, empty principal and fee records, zero liability |
| 1102 | L2Treasury | P1 | Owner, native balance, fixed RequestHub for reward-pool funding |
| 1103 | L2OperationsVault | P1 | Core, nonzero OperationsVaultOwner, no pending owner, zero initial balance |
| 2000 | L2BridgeDispatcher | P1 | L1Origin, Executor, Mapping, Caller/Cost, Source Refund; Disabled |
| 2001 | L2Outbox (including Gateway) | P1 | Source IMT/Rate/Asset Liability; Disabled |
| 2100 | L2NativeReserve | P1 | Real and legal support amount; Lock/Release Disabled |
| 2101 | L2AssetMappingRegistry | P1 | Historical Mapping/Registration Check |
| 2200 | L2CallerFactory | P1 | History CREATE2 Derivation Capability |

`1104`, `1106` and `2102` are not allocated; `3000–30ff` is reserved for new basic functions under testing and is not yet available. `0000–00ff` is for basic compatibility, `1000–10ff` is for L1 sources, `1100–11ff` is for core requests/funds/permissions, `2000–20ff` is for Bridge/Outbox, `2100–21ff` is for assets, `2200–22ff` is for Caller. All fixed P0/P1 accounts have no Proxy and are upgraded via hard fork per §19.3. Dynamic GenericCaller and regular BridgedERC20 follow actual historical deployments; existing LegacyStandardERC20 that use legacy systems retain their original Code/Storage/addresses, with MVM_Coinbase being replaced in place by WrappedMetis. Handling of other old system accounts is specified in §21.4 and l2state; NativeTransfer/EIP-7997 Factory do not occupy `0x42`; SYSTEM_ADDRESS refers to the direct caller rather than the deployment target.

### A.3 Deployment Manifest Required Fields

`logicalContractId, chainId, networkGenesis/instanceId, address, addressClass, contractRole, physicalImplementationGroup, deploymentMethod, factory/salt/initCodeHash, runtimeCodeHash, proxyAddress/implementationAddress/implementationCodeHash, proxyAdmin/upgradeAuthority, storageLayoutVersion, genesisOrActivationBoundary, owner/pendingOwner, trustedCallers/selectors, counterpartContractId/sourceDomain, historicalVersion, verificationEvidence` ;Please interpret according to the actual PREDEPLOY/DEPLOYED/CREATE2/DYNAMIC/EXTERNAL/NATIVE values, with N/A indicating irrelevant fields. It distinguishes between undeployed, unactivated after deployment, activated, and decommissioned states. Provide the complete actual DeploymentMatrix, build artifacts, address verification, as well as evidence of permissions, funds, and layout. Do not forge addresses/Hash values or use reserved number ranges to protect deployment operations. Applicable to legacy cases, refer to §21.8 LegacyAssetMigrationManifest (S13) to verify the actual historical address, compatible Layout, supported funds, and target Genesis.
<a id="sc-b"></a>
## Appendix B. Permissions and Contract Invocation Matrix

| Entry/Action | Actual Direct Permissions | Further inspection conditions / Prohibited bypassing |
| --- | --- | --- |
| L2 System Code Change | Native Hard Fork STF | Approved boundaries, old/new code/Layout, complete proof of actual state; no regular upgrade selector |
| L1 Proxy Upgrade | Independent ProxyAdmin Upgrade to Owner | Approved version/historical preservation; business owner does not automatically own |
| L1Settlement setDAPublisher/setProver | Settlement Owner | Two sets are independent; historical roots/proof bypassing rights are not granted |
| `publishDA`, `publishDACompact` | Authorized publisher | Authenticate actual transaction `BLOBHASH` and positions under the 256-byte Manifest. A wrapper needs its own authorization. |
| `acceptRange` | Authorized prover | Verify the aggregate proof against current masks, registered history version, protocol interval and parent. Emit one range and store one endpoint. A wrapper needs its own authorization. |
| `approveProofConfig` / `disableProofConfig` | Current Settlement ProxyAdmin owner, separate from business Owner | Append a unique immutable proof configuration or irreversibly disable future submission under that key. |
| `appendUpgrade` | Same protected authority | Append a strictly future activation for the next protocol version with an enabled path for the current history version. |
| `registerFinalizedCheckpoint` | Public | Verify EIP-4788 and the SSZ branch. Only the approved Registry proxy’s registration and stored history version count. |
| L1Origin setter, Hub `dequeue` and `syncSequencers`, Escrow `resolve` and `resolveKeyRevealFee` | SYSTEM_ADDRESS | Fixed target, selector and code, zero value and bounded system gas. EndBlock synchronizes at most 48 changed identities. |
| Hub management | Hub Owner | Enqueue Validator appointments, parameter updates, permission changes, restoration and forced removal. CL applies the consumption rules in sequence. Creation authorization is separate. |
| Hub member requests including `withdrawBond`, `withdrawBidBalance` and `exitSequencer` | Current Sequencer Owner or, for `acceptOwner`, the authenticated nominee | One outstanding request per permanent index. Only withdrawals are allowed during exit. CL verifies authority again at consumption. |
| Hub `createSequencer` | Authorized applicant | One-time authorization, whole-Gwei principal, exact payable value and a fixed refund address |
| Hub `fundRewards()` | Fixed Treasury | Positive whole Gwei, no refund and no member slot |
| Escrow `lockDeposit`, `lockMemberDeposit`, `lockRewardFunding` and `lockKeyRevealTip` | Fixed L2RequestHub | Match lock type and terms to the Hub sequence. Creation principal and Tip have separate records. |
| Escrow `claimRefund` and `claimKeyRevealFeeRefund` | Public | Pay the fixed recipient once for refundable creation principal or refundable Tip. There is no member or Treasury refund claim. |
| Escrow `increaseKeyRevealTip` | Public | Positive Wei contribution in PendingAdmission or PendingReveal |
| Hub `setKeyRevealDAFee` | Hub Owner | Set the fixed Wei fee for subsequent submissions |
| Treasury withdraw/fundRewardPool | Treasury Owner | Actual balance, pool funds, fixed capital injection targets, and shared protection |
| OperationsVault Ownership | Current OperationsVault Owner/pendingOwner | Two stages, no renounce; no other entity rights |
| OperationsVault withdrawal | Current direct owner | Positive Wei within actual balance, independent of bridge activation |
| Hub/Outbox send/Append | Legal and authentic sender | Actual sending eligibility, expectedSourceDomain/expectedFeeVersion, rate snapshot, precise value, actual principal/authorization/Append atom |
| `executeMessages` | Public in both directions | Verify all ranges and proofs before processing any action. In strict mode every action must deliver. |
| `cancelAsset` | Recipient before retirement, public after retirement | Authenticate exactly one asset. Retirement has priority and requires nonce below cutoff. |
| Dispatcher → CallerFactory/Caller | Fixed Incoming Dispatcher | Current activity: SourceKey/MessageID/standard address and parameters; sufficient Gas |
| L1BridgeHub → L1BridgeEscrow | Fixed Hub, Escrow spends the payer allowance | Exact principal and one-use authorization |
| L2Outbox → BridgedERC20/L2ETH / NativeReserve | Fix the Outbox; corresponding to the ERC20 Token, the payer's allowance for Outbox consumption | Real Burn or native Lock |
| L2Outbox → LegacyTokenController → Old Token Burn (legacy) | Outbox is the actual ERC20 spender; the Controller only accepts the fixed Outbox. | For the same protected operation, actual collection is performed. Freeze the historical MappingCommitment/Token and one-time eligibility. The original Token is only burned into the Outbox, and the amount collected this time is also included. Verify the supply and balance. |
| L2BridgeDispatcher → LegacyTokenController → Old Token Mint/Restore (legacy) | The Controller only accepts the fixed Dispatcher; the original Token only accepts the original bridge address | Current actual authentication delivery or unique refund responsibility, frozen tokens/money/cashiers, one-time eligibility, real equal supply and balance; no old Messenger/Owner permissions |
| Dispatcher → Escrow, Reserve or representation | Fixed local Dispatcher | Consume one payout authorization and verify the exact payee and amount |
| `consumeRefund` | Fixed local Dispatcher | Check the authenticated remote result, original debit, nonce and cutoff. Only the Dispatcher performs payment. |
| Prepare and enable | Respective Dispatcher and Outbox owners | Apply Bootstrap, the equivalent-withdrawal rule and the matching remote Prepared proof. |
| `pauseSending`, `pauseDelivery` | Respective contract Owner | Independent local switches for new sends and ordinary receipt |
| `setMessageDisabled` | Destination Dispatcher Owner | Only `None ↔ Disabled`, with no effect on terminal results or eligible retirement |
| closeAssetSending / retireAssetReceiving | Corresponding Owner | Retain the final withdrawal and the final Legacy ERC20 deposit per representation, and the full MappingCommitment. Prove the closure boundary under Applied L1Origin on Metis or a specific Accepted record on Ethereum. Exclude concurrent delivery. |
| Dispatcher refund | Public | Prove cancellation on the original target, consume the local Recorded debit and pay only the original refund recipient. |
| NativeTransfer.forward | Public helper | The authorized fund uses the canonical runtime for native payments without callbacks. |

Hold the local Outbox lock across send, close and refund consumption. Hold the Dispatcher lock across execution, cancellation, refund, disablement and retirement. Keep the ERC20 and historical-token balance windows serialized. Authorize upgrades only outside active business operations. See [the lock and callback rules](assets.md#sc-12).
<a id="sc-c"></a>
## Appendix C. ABI, Events, and Storage Layout

Initialize the L1 Hub proxy with `initialize(address,uint64,uint64,uint64,uint256,uint256,uint256,uint256,bytes32)`. The arguments are the Outbox owner, capacity, maximum target gas, maximum data bytes, base fee, byte price, gas price, asset fee and approved receiver code hash.

Use the four Ethereum prices together at version 1. The local development profile sets assetFee to 50,000 wei. Each call to `setFees` advances the local nonzero uint64 version. [Source pricing](assets.md#sc-15) defines the complete quote and payment rules.

### C.1 Interface and complete preimage

Use the [typed bridge ABI](../../../contracts/contracts/shared/bridge/Bridge.sol), [messages and events](messages.md), [asset commitments](assets.md) and [deployment fields](../../../spec/protocol/bridge.json). Authenticate the receipt and actual emitting deployment. Retain activation evidence, code and layout for each applicable interval.

### C.2 Storage proofs

Use [the typed raw slots and proof order](messages.md#sc-10) for both proxy storage and predeploy storage. Maintain Settlement record and configuration slots across upgrades. Check compiler output, proxy reads and historical state proofs for each release.

<a id="sc-d"></a>
## Appendix D. SC01–SC17 Special Acceptance Items

specification for each group includes positive, negative, boundary, resource, and applicable real joint verification; all start with `PendingEvidence`. SC17 is only applicable to `legacy-migrate`, with additional verification of fresh isolation. The main specification V case studies, DA/ZK DZ01–DZ13, Executor EX01–EX16, and P2P V82–V91 still operate independently, and only the main joint entry points are listed in the table.

| Group | Minimum executable test case | Executable Assertions / Joint Acceptance |
| --- | --- | --- |
| SC01 Permissions and Upgrades | Owner nomination/cancellation/replacement/acceptance, zero address/renounce, EOA/contract Owner, direct caller/wrapper, Owner-only pause and message restriction, business Owner attempts code modification, L1 ProxyAdmin/initialization isolation, cross-role/cross-pool permissions | No arbitrary access or fund bypass; business and upgrade are decentralized, and historical authorizations are not redefined. V13/V60/V75; G-B/F/G |
| SC02 L1Origin | Real Genesis, K=1/multiple records, L1 height, UPDATE/INHERIT/continuous CL-only, full identity change, circular coverage and old indexes, wrong domain/wrong hash/eviction, ordinary transaction fake system identity, system failure; different authentication versions within the same Ethereum block, eviction of duplicate positions with the same full identity does not delete the new indexes | Single write per change, no zero calls/writes; strict historical query handling, with parent projection separated from CL new releases. V19/V20/V44/V52/V76, DZ05/08, EX07 |
| SC03 RequestHub | Global ordering, one slot per index, ownership and nomination checks, admission while exiting, forced removal, queue and prefix bounds, original schema and authorization across upgrades, PendingKey cancellation and reveal precedence, EIP-7685 framing and identity synchronization | Export matches the CL consumption bytes. Business rejection consumes the sequence. Only changed identities are synchronized after NORMAL. V13/V35/V37–V39/V74, DZ04/05 |
| SC04 DepositEscrow | Whole-Gwei amount, actual payer and sequence, third-party top-up rejection, duplicate resolution, forced transfers, coverage, refund failure and joint rollback | An accepted deposit moves value to CL. A rejected member deposit is refunded directly to the payer. Only creation principal and Tips can become refundable. Treasury funding is irrevocable. V10–V12/V37/V38/V39, DZ05/13 |
| SC05 OperationsVault and Finance/DA | OperationsVault Owner handover, one reconciled balance with independent revenue categories, visibility of current transaction DA deductions, failure rollback; independent Fee Ledger ownership handover and locally managed worker rotation, Treasury parent penalty and transaction-based BaseFee, restricted funding | Actual balance/direct permissions, entry snapshot; operating funds remain separate from principal and Treasury; no historical DA private debts, no bridge-dependent core DA; no free code modification/fund bypassing. V13/V15/V28–V34/V40–V43/V75, DZ05/13 |
| SC06 Publication | Check real Blob transactions and `BLOBHASH`, canonical first registration, compact lookup, padding on every call, wrappers, out-of-order groups, duplicates, revocations, group bounds, domains and carrier mismatches. | First publication emits the static 256-byte Manifest. Every successful publication emits the indexed BatchID and exactly one 32-byte word encoding the group index. Coverage is idempotent and scoped by BatchID. Reject malformed proofs and prevent coverage transfer across Manifests. DZ01–03/09, V16–V18 |
| SC07 Settlement | Verify full canonical Blob KZG commitments inside the DA Guest, matching replay and signature inputs, ordered masks and IDs, one and multiple Batches up to 64, CL-only inheritance, protocol and history boundaries, approval, disablement, competition, wrappers and verifier failures. Reject tampered data, KZG, padding, identities, prefixes, programs, VKs, checkpoint, missing, repeated, reordered or partial Batches. | Only an exact 896-byte journal and true aggregate proof can accept a continuous range in production. Verify one final record, its original configuration and AcceptedID, no internal endpoint, no partial state on failure and no business Owner bypass. DZ03/07/09/12/13, V16–V18/V73 |
| SC08 History | Verify EIP-4788, both presets and Gloas SSZ, skipped slots, stale windows, replay, implementation-only writes, upgrades, independent Guest rules and exact Registry and Settlement MPTs. Reject mixed roots, wrong versions and unknown checkpoints. | Match checkpoint IDs to Guest vectors and retained versions. Require a historical opening for the exact AcceptedID for native finality. Check atomic same-transaction bridge use and first access to an uncached historical root after upgrade or program retirement. DZ08/09/11/13, EX05/07, V19/V20/V76 |
| SC09 Envelope and Events | Decode and re-encode canonical payloads. Verify both directions, sender, nonce, payload, domain, exact event attribution, and fee independence of id. |
| SC10 Epoch IMT/RangeProof | Empty/First/Last, K=1/Not a second power/2^32, Full tree No rollover/Next successful addition, Failure rollback, uint64 overflow, Close last Epoch, Single leaf/Unaligned Range/Boundary, Auxiliary deficiency misorder, Across Epoch/Repeat, Permanent cache and old root recovery; Same instance changes SourceDomain/Codec/Commitment rule rejection, Switch to new instance, Atomic close old addition and preserve last root | The actual root/count/seal values are consistent with off-chain increments; all identities in the tree are identical; all auxiliary nodes have consumed the data; old messages are not evicted from cache despite lacking valid proof paths. V46/V47/V50/V77, EX02–07 |
| SC11 MPT and Historical Identities | Genuine Account/StorageProof, RLP/Path/Embedded Node/Presence and Absence/Misplaced Slot/Root/Code, Governed proxy runtime and business slots before and after a compatible upgrade, Cross-anchoring, Incorrect layout, Incorrect or obsolete L1Origin, Cache hit and first evidence; Mismatched historical authentication versions for the same L1 block; Legitimate cache independent of the first Verifier’s enabled status | Do not trust the RPC report; historical codes/full slots are strictly bound to the actual StateRoot; the root cache only authenticates historical data, legitimate waiting can be cached, and protocol rollbacks can be revoked. V50/V52/V77/V78, EX07/09/12 |
| SC12 Assets and reserves | Authenticate local mapping, generation, permissions, token and runtime identity. Check one-use authority, exact balances and supply, allowance, locked ledger, donations, unauthorized, callback and inexact tokens. Prove initial and ongoing solvency including unapproved representations. |
| SC13 Generic and batch | Predicted Caller, application allowance and source isolation, historical first use, delegation and precompile set, exact gas and reserve, ordered non-overlapping ranges, dynamic eligibility, strict mode, full rollback and retry. |
| SC14 Source charging | Exact value, rate version, snapshot during callbacks, separate source vault receipts, owner handover, independent DA receipts and withdrawals. Verify zero fees, forced credits and atomic rollback. |
| SC15 Lifecycle and refunds | E>G and post-Genesis proof, preparation then sending activation, equivalent final withdrawal, independent pauses, cancel priority, strict cutoff, remote result, exact source debit and refund recipient, payout failure rollback, exclusivity and replay. |
| SC16 Deployment / Hard Fork / Real Integration | Reproducible construction, complete address collision checks, genuine Genesis and code/Storage/Balance/Nonce/initialization, L1 Proxy independent upgrade permissions and historical layout, L2 H activation falls within the first NORMAL after CL-only, duplicate/incorrect code/candidate rollback, historical pending queue/old Caller/old root/credit/terminal state/paid protection, core genuine DA/ZK/Settlement, directional bridge establishment and complete bridge STF, independent client/Executor, maximum resources/Gas/bytecode, applicable legacy read-only startup; multiple hard forks are executed in the first NORMAL order and with one-time authentication upon the expiration of CL-only, compatible with previous predecessors/composite resources/old queues; verification of the trust boundary for the ability of L1 upgrade Owner to actually modify codes | True dual roots / full joint state transition, historical permissions and funds not reset, full proof matches actual code; all applicable Gate/SC/DZ/EX/V/P2P verification; deactivated due to missing requirements. V15/V26/V60/V68–V79/V81, DZ12/13, EX16, G-A–G-G (applicable to G-H) |
| SC17 Old Asset Bridge Migration (Legacy) | Input evidence showing the actual shutdown of old L1/L2 and the completion of all fund transfers and settlement; actual L1 ETH/ERC20/METIS migration, ownership/other domain isolation, and final status; true old chain State and l2state Genesis; unified Runtime/historical Layout/balance/allowance/supply/metadata for L2ETH, with old mint/burn not having rights; original address of Controller and actual source Layout (including shutdown upgrade fields); no bypass for old Messenger/Factory, fixed caller/active operations/one-time eligibility; original Code/Storage/Nonce/address preservation for old tokens, unregistered/forged tokens, rejection of incorrect underlying/CodeHash/MappingCommitment; actual allowance collection in Outbox, pre-stored balance, true supply/balance and rollback for Mint/Burn/Restore of L2ETH; native/WrappedMetis target status and true Reserve CL/EL rights for METIS; separate original contracts sharing one underlying, unique supply per contract, bidirectional registrations, rejection of replacement tokens, temporary funding holds and protection of the final deposit and withdrawal per historical contract; true complete STF/ZK; fresh deployment does not deploy Controller/does not depend on migration input | No import of old messages/old bridge fees, no creation of migration fund rights; complete actual legal liability, verified funds without duplication, invalidation of old bridge disposal authorization, retention of normal allowance for old tokens, unchanged normal permissions and certifications for the new bridge; input for independent old bridge closure/clearance and asset attribution verification upon acceptance; actual historical layout, State migration, and core startup are subject to G-H phased acceptance, with separate verification for SC17 initial state/asset portions; individual assets' actual migration/repayment is activated after passing G-F/G-G and existing §16 access control. V62–V67/V79, DZ05/13, EX14/16; T17/T18/T19/T24/T25, S13 |

Verify valid execution and proof paths for the maximum ordinary transaction including bridges and proofs, system call and CL transition budgets, an incompressible DA record, the real historical verifier, a maximum-size Batch and a 64-Batch range. Measure actual publication, acceptance and proof costs separately. Every valid source message needs a feasible path under the target gas cap, initial Caller deployment, MPT, IMT, finality and proof sizes, EIP-150 forwarding, returns and accounting. Mocks, code review and mutual agreement between implementations cannot replace actual evidence.
<a id="sc-e"></a>
## Appendix E. Materials to be Frozen for Implementation

For the implementation of freezing and evidence registration, this is not a business option to be selected. Initially, it is set to `PendingEvidence`; before empirical validation, do not fill in assumed addresses, Gas, Domain constants, or dependent versions. Each item includes actual network/instance, historical version, activation time and applicable L1 range, build identity, specification Schema, and positive and negative vectors.

| Material | Required machine specifications and evidence | Responsibility / SC |
| --- | --- | --- |
| S01 Building and Deployment | solc/Foundry/OZ/Optimizer/viaIR/EVM Version/Metadata; dependency lock; actual ABI, InitCode/Runtime, CodeHash, full address verification and DeploymentMatrix, real Owner/ProxyAdmin/initialization/Nonce/balance | T01/T02/T24; SC01/16 |
| S02 Permissions and History Layout | Direct caller of the Owner/entity/system, fixed call address and selector, shared lock/active context, Proof Slot Descriptors and old/new Layout, historical proxy account and storage proofs | T03/T05/T17/T18/T19G/T24; SC01/03/05/11/13/16 |
| S03 L2 Core | L1Origin K_origin/complete OriginIdentity index/ABI, Hub stable instance/requestId/opKind/original enqueue timestamp/specification framing/sequence number/actual SLOTNUM, capacity/item/max prefix, EIP-7685 types/bytes/system Gas, Escrow result synchronization/actual funds and Gwei bit width, DA Meter association and system scope difference | T04–T10/T09D/T18D; SC02–05/16 |
| S04 Settlement | Exact Manifest, Claim, public values, Accepted record, publication and event encodings. Measure `BLOBHASH`, full KZG verification in the DA Guest, actual ordered masks, verifier gas and single and multi-Batch bounds. | T14–T16, SC06/07/16, DA/ZK B02–B04/B06/B08 |
| S05 History/Verifier | EIP-4788 actual call/historical Fork/SSZ path/skipped slot/trustworthy starting point, specific procedures and routes for History and native endpoint verification, approved proof system, ProgramID/VK, verifier dependencies and any applicable proof wrapper and trusted setup, actual Proof/long-term recovery and emergency deactivation; T21 operation evidence | T15/T16/T17F/T21; SC08/16, DA/ZK B04–B06 |
| S06 Bridge codec and IMT | Canonical fields, event, ordered message leaves, capacity, count, active and historical roots, range witness and first authentication | SC09–11 |
| S07 MPT/Certification Evidence | RLP/Trie, account and runtime code identity, governed proxy storage, specified slots, Existence, Anchor/Accepted/RootEvidence, Cache First Reference, Instance Close/Old Root/Eviction Recovery, Bounded Proof Resources | T17/T18/T17F/T25; SC10/11/15 |
| S08 Assets and funds | Domain, registration, binding, commitment, local funds and one-use principal transcripts | SC12, SC17 |
| S09 Generic/Resources | Historical Factory/Caller InitCode and Source/Context/Address, EIP-150 layer-specific Gas envelope, EIP-7702/Cold/Cold/Cold/Return/Header, maximum valid message/Proof/transaction executability and code size | T19G/T17/T18; SC13/16 |
| S10 Fees, lifecycle and refunds | Exact source prices, version, approval, routes, cutoff, result and debit words, both operations vaults | SC14–15 |
| S11 Upgrade | L2 Hard Fork: Ordered pending application transitions, combined resources and one-time decision algorithms, code/state transitions and Witness, geth and Rust fork agreement and DA batch boundaries, L1 old/new implementations and historical provability, accounts and permissions/funds/pending requests/Caller/root/credit all preserved | T02/T04/T15/T16/T24; SC01/16 |
| S12 Integration and Publishing | True Genesis/Settlement/bidirectional bridge, Go/TS SDK/Executor original text restoration and transactions, joint node installation, true and complete proof, maximum resources and independent audit/Gate, applicable legacy actual l2state output | Applies to all T/L; SC01–SC16 (legacy also includes SC17), V/DZ/EX/P2P/G |
| S13 Legacy Bridge Migration (Only for legacy) | §21.8 LegacyAssetMigrationManifest, evidence of actual shutdown/clearance completion and asset migration, historical compilation/dependencies/CodeHash/complete layout and actual old chain State, l2state target Genesis/dual roots, actual code and layout compatibility of L2ETH/Controller, access identity of old representation assets/external trust boundaries, RepresentationKind/MappingCommitment and bidirectional continuity for every original token, actual initial support and all remaining responsibilities, SC17 actual Fork/integration/STF/ZK evidence | T17/T18/T19/T24/T25; SC17, G-H/G-F/G-G |

Freezing process: Determine required fields and resource relationships according to the specification → Actual contract/node/proof prototype → Generate verifiable ABI/Schema/Slot/Domain/Bytecode/Golden Vectors → Independent differential testing, negative/boundary/fault/maximum load and security audits → Approval of rules and deployment → Verify actual historical boundaries. Production upgrades are also protected and cannot be implicitly activated via modified documents.
<a id="sc-f"></a>
## Appendix F. Cross-Standard Interface and Work Package Mapping

### F.1 Existing Work Packages

| Work Package | This document contains the API interface. | Joint Entry Point |
| --- | --- | --- |
| T01/T02 | Engineering lock, Genesis/Deployment identities, schema and version, and address matrix | §19–20, Appendix A/E; SC16 |
| T03 | OperationsVault, direct permissions and historical roles | §3, SC01/03/05 |
| T04/T05/T06/T09 | Real EVM, Hub/Escrow, Treasury, System Calls/Native Funds, Hard Fork Conversion | §3–4/§19; SC02–05/16 |
| T10/T17F | Unified L1Anchor, True Parent Projection, EIP-4788 Historical Authority, native endpoint authentication | §3.1/§6/§10; SC02/08/11 |
| T09D/T18D | Native DA credit and direct owner withdrawal from L2OperationsVault | §3.5/§4.4/§15.3, SC05 |
| T14/T15/T16 | Official Replay DA, full state proof, Settlement/KZG/Verifier, and real bridge extension | §5–7/§19.3; SC06–08/16 |
| T17 | Authenticated Ethereum source openings, Dispatcher and Caller, compatibility with L2ETH balances | §8–16, SC09–16 |
| T18 | M→E Outbox, checkpoint, public L1 execution and OperationsVault; applicable to old ERC20 real authorization onboarding and Controller Burn | §8–12/§15–17/§21; SC09–12/14/15 (legacy; also SC17) |
| T19 | Actual asset reserves, repayment, fixed issuance, permanent decommissioning, and unique refunds; applicable old asset access/mapping, real migration support, and full existing repayment | §12–13/§17–18/§21; SC12/14/15 (legacy; also SC17) |
| T19G | GenericCaller/Factory, GasEnvelope, One-time execution and cross-entry protection | §11/§14; SC13 |
| T20/T21/T24 | Operations/resources/real HistoryRegistry registration and budget restoration, deployment, and auditing; T24 is also responsible for applicable legacy history construction/layout, migration artifacts, and actual Genesis cross-verification | §6/§19–21; SC08/16 (legacy, also SC17) |
| T25 | Real events/Envelope, root/member/refund proof interfaces, SDK, double-linked ordinary transactions/ reconciliation; applies to the old representation of asset's new bridge mapping and ordinary transaction structures | §8–18/§21; SC09–16, EX01–EX16 (legacy; also SC17) |

### F.2 Main Specification and Special Interfaces

| Source Document | Primary Dependence Clauses | This document interface |
| --- | --- | --- |
| [Native Protocol Specification](../protocol/README.md) | §1.3/1.6/1.7; §3.3–3.13; §4/5 | CL/EL authority, real system contracts, Owner/native requests/real funds, DA, source, deployment hard fork (detailed in this article) |
| [Native Protocol Specification](../protocol/README.md) | §5.5/5.6; §6; §7.4/7.6; §10–11 | Bidirectional bridge service, unique consumption/recovery/fees, specific Bootstrap versions, native/contract activation modes, and existing Gate; old chain State is set to Genesis input; settlement of old asset bridges, compatible layout, and special acceptance details are provided in §21 (legacy) |
| [DA and Proof Specification](../da-settlement/README.md) | §3–7, §8–12, §15–17 | Realistic ordinary calldata – original Replay; Complete STF includes actual hard splits/system operations/enabled bridges; Realistic Blob/KZG/History; Continuous Accepted; Specific Finality; DZ acceptance |
| [Executor Specification](../executor/README.md) | §2–7, §8–11, §14–15 | Complete Envelope Events and Authentication: root/count, RootIdentity/MPT/RangeProof, Multiple Roots/Ranges, SDK/Normal Transactions/Actual Outcomes, Refund MPT and Claim; EX Acceptance |
| [P2P Specification](../network/README.md) | §0.2, §5.5, §8.4/8.5, §9–10 | Normal rawtx and Proof calldata original bytes, independent History Witness, common Replay Import/CommonHead and authentication history reading; no core Relay ACL/privileged transactions or new Wire; applicable interfaces for V82–V91 |
| metis-l2state (only for legacy) | Main Specification §11, Approved Actual Migration Version and Deliverables | §19.2/§21: Compatible contract code and layout input, target Genesis/LegacyStateDispositionRef and real dual roots, METIS primitive/WrappedMetis; State transformation algorithms are not defined herein, S13/SC17/G-H |

`BuildExecutionTransactions` Uses the actual frozen ABI. Within the same authenticated CommonHead or target view, it verifies the application of L1Origin, root cache, current business conditions, and real resources. M→E prepares the verified Tile, Envelope, RootRef and current or historical RootProof, which can be independently constructed by the client for authentication/execution as needed, without changing on-chain rights due to service offline. `BuildRefundProof` Direct target state MPT; `BuildUnsignedClaim` Only constructs legal Owner unsigned transactions. DA Tool/Executor reuse the off-chain TxManager/Signer without increasing on-chain permissions. P2P maintains real transaction propagation and cannot replace signed MPT/IMT bytes or bypass DA. Full/Archive Node provides authentication inputs via actual jointly installed history/fixed Hash queries. Snapshot/Receipt/FinalityTracker cannot replace the authoritative actual message-by-message Storage. Actual cross-language encoding, system calls, proofs, fees, and state changes all fall under executable acceptance. Legacy assets are executed via standard new bridge mapping and transaction paths; Executor does not follow old bridge indices, message proofs, or execution tasks. DA/ZK use the authenticated target Genesis to cover actual old Token/Controller execution.
## Reference specifications and engineering documents

- [Native Protocol Specification](../protocol/README.md)
- [DA and Proof Specification](../da-settlement/README.md)
- [Executor Specification](../executor/README.md)
- [P2P Specification](../network/README.md)
- [metis-l2state:Old Chain State Migration](https://github.com/metis-devops/metis-l2state)(legacy deployment input, actual approved version to be frozen)
- Old chain reference implementations: [Lib_PredeployAddresses](https://github.com/MetisProtocol/mvm/blob/develop/packages/contracts/contracts/libraries/constants/Lib_PredeployAddresses.sol), [OVM_ETH](https://github.com/MetisProtocol/mvm/blob/develop/packages/contracts/contracts/L2/predeploys/OVM_ETH.sol), [L2StandardERC20](https://github.com/MetisProtocol/mvm/blob/develop/packages/contracts/contracts/standards/L2StandardERC20.sol), [L2StandardBridge](https://github.com/MetisProtocol/mvm/blob/develop/packages/contracts/contracts/L2/messaging/L2StandardBridge.sol), [L1StandardBridge](https://github.com/MetisProtocol/mvm/blob/develop/packages/contracts/contracts/L1/messaging/L1StandardBridge.sol), [Old Bridge Token List](https://github.com/MetisProtocol/metis-bridge-resources/blob/master/metis-l2-token-list.json); these are only used as input for verifying S13 source code/assets lists and do not replace actual historical deployment records, frozen state information, or proof of asset transfer.
- Ethereum Historical Execution / Consensus Specification and main reference standards: EIP-150, EIP-1186, ERC-1967, EIP-4788, EIP-4844, EIP-4895, EIP-6780, EIP-7685, EIP-7702, EIP-7997; the actual applicable version and historical forks are subject to the approved release.

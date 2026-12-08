# Deployment, Upgrades, Legacy Bridge, and Contract Acceptance

[System Contract Specification V1.1.2](README.md) / [Design Audit Index](../README.md)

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
    S --> F["L1AcceptedFinalityVerifier"]
    F --> B["L1 bridge / assets / CallerFactory: Disabled"]
    A --> G["L2 Genesis: Code / Storage / Balance / Nonce"]
    G --> M["verify both Genesis roots and Deployment Manifest"]
    B --> M
    M --> R["core startup / real Settlement"]
    R --> X["specific BootstrapProof; target ready then source enabled"]
```

The diagram illustrates responsibility dependencies and deployment order; actual deployment follows the complete address dependency graph. L1Settlement addresses/GenesisAnchor may reference L2 Genesis, so it is necessary to first determine verifiable deployment addresses/instances, fully initialize the image and Genesis root, and then perform atomically protected installation/initiation to avoid self-referencing or unauthorized initialization by third parties. It should not be assumed that all components can be deployed linearly without addressing address dependencies. L1 NativeTransfer/bridge-assisted deployment must precede its actual use, and core bridgeless bootstrapping does not depend on bridges being enabled first.

The [L1 deployment procedure](../../guides/l1-deployment.md) uses the [Foundry script](../../../contracts/script/DeployL1.s.sol) for both stages. The L1 Foundry script generates deployment plans, executes, and verifies actual CodeHash/permissions/initialization/historical versions; for Transparent Proxy, an ERC-1967 specification slot is used. Implementation prohibits independent initialization, and Proxy deployment and the first initialization are atomic. The actual ProxyAdmin, as well as independent upgrade Owner, Business Owner/pendingOwner/Pauser, fixed dependencies, and the current two independent L1 operation authorization sets are verified. Public reinitialize or independent regular administrators bypassing these restrictions are not allowed. External Owner governance implementation is not part of this project; there are no dedicated Governor/Timelock/UpgradeController. Immutable Verifier/Adapter/CallerFactory/NativeTransfer register their dependencies and actual InitCode/Runtime CodeHash respectively; regular L1 does not enforce CREATE2, and historical Caller/NativeTransfer follow their respective rules.

### 19.2 L2 Genesis Products and Startup Validation

Foundry produces the creation bytecode, runtime templates with immutable references, ABI and storage layout. The fresh Genesis producer runs the precompiled constructors in the embedded Go execution engine at the fixed L2 addresses. The allocations include the resulting runtime with immutables, storage key/value pairs, initial owners and registries, sequence numbers, ring records, nonces and funded balances. It includes system address occupancy, complete code and actual initial state, supply, and a joint verification of the two Genesis Roots.

- `fresh-genesis`: Independent Genesis Builder, does not read the old chain State; actual H=0/E=G (fresh according to the main specification), independent NetworkInstanceID; actual initial L1Anchor and its L1Origin projection, CL native roles/fund configuration, Hub Owner, DA Owner, Executor Registry Owner and execution address (can be zero), Treasury Owner, DAFeeVault actual balance; bridge and Reserve Lock/Release Disabled, L2ETH fixed identity and actual support, initial valid Sequencer and Validator according to the main specification §5.5; no deployment of LegacyTokenController, no introduction of old asset access configuration or migration product dependencies.
- `legacy-migrate`: Inherits the independent objectives of Genesis State construction boundaries from the main specification §11 and the input from the liquidated old bridge from §21. There is a grace period for improvements during the operation of the old chain, the old bridge is upgraded and closed in advance, and all fund inflows and outflows as well as liquidations are completed. After the source State is frozen, only the [metis-l2state](https://github.com/metis-devops/metis-l2state) offline finalize execution of the approved target account Code/Storage/Balance/Nonce differential, real dual roots and LegacyStateDispositionRef; L2ETH and LegacyTokenController are installed with compatible code at their original addresses, while ordinary old representations keep the Token with its actual Code/Storage; METIS is the native token, and the original address of MVM_Coinbase is replaced with WrappedMetis. The specific State conversion is defined by l2state. No startup or first-block patches are performed. The risk of the old signature of ChainID is retained for independent verification. The transfer of funds from the old L1 Bridge and the acceptance of single-asset settlements follow §21; the bridge’s initial state remains Disabled.

The node starts with a read-only verification of the actual Genesis, Profile, system account codes/Storage/permissions, and the native initial state; any mismatch results in a fail closed state before signing/service. The bridge is Disabled, but it does not prevent the legitimate management of the core DA and the two Registries. SC16, T02/T04/T24, V15/V26/V60/V68–V72; legacy: additionally SC17, V62–V67, G-H.

The release tool refuses online replacement of the L1 Bridge Hub. The L2 Dispatcher pins the Hub implementation at Genesis, including before send activation and during a pause. An independent ProxyAdmin owner retains on-chain authority under external governance. Replacing a bound Hub requires a separately approved protocol change that preserves the historical proof route.

### 19.3 L2 Hard Fork Code Upgrade (without Proxy)

The only code change path for L2 fixed system Predeploy is a hard fork of an approved Protocol/Execution Profile. Common business Owners, EVM CALLs, or ProxyAdmin do not have any rights to modify code/Storage. The upgrade description must include at least:

```text
ContractUpgrade = (ExecutionProfileID, activationBoundary,
                   contractAddress, expectedOldCodeHash,
                   newRuntimeCodeHash, exactNewRuntimeCode,
                   oldStorageLayoutVersion, newStorageLayoutVersion,
                   stateTransitionRef)
```

Explicitly activates H/E coordinates, applies real execution boundaries, historical preconditions, old/new code and Layout, deterministic state transitions, all affected accounts/permissions/fund responsibilities, and proof budget. The Profile protocol takes effect upon approval H; CL-only does not modify EL. Each approved EL upgrade has a global specification activation order and unique ID. Preceding/successive execution versions and transitions are bound by the Profile; The actual applied locations are determined from the authentication parent execution state and its execution Profile/historical anchor. The first NORMAL that meets the criteria is applied before the standard block processing and before Metis BeginBlock, successively applying all expired and unapplied EL transformations in the order of approval, even if multiple versions accumulate during the CL-only period; Before proceeding to each step, verify the previous version, the actual old CodeHash/Layout, valid inputs, and a deterministic output for the candidate applied locations. Do not skip the intermediate conversion, and do not simply write the final Code version or judge it in one go based only on the old or new CodeHash (the layout may change, but the code remains the same). Unexpired, duplicate, lacks a predecessor, or incorrect code/layout rejection prevents safe progression; unselected/rollback candidates do not submit any upgrade status. Go geth and Rust STF perform the same transformation for each step and the full combination, and authenticate the actual new root. DA splits the Batch at the source STF Profile boundary (the split occurs immediately upon changes to the CL Profile, and is not delayed due to the pending EL); The first NORMAL version with upgrade is a proof-bound actual pre-state EL version, applicable to all conversions and subsequent versions. Exact one-time determination, historical authentication input, status fields, and the resources of Witness and worst-case combinations are frozen by Profile; If the consecutive pending transformations cannot be completed within the valid resource range, this activation combination should not be scheduled.

Fixed address, account identity, Nonce/Balance retention; simple code upgrade does not alter asset balance. Storage uses a compatible layout or explicitly verified deterministic state transition, without providing a general arbitrary Storage setter. If there is a bounded transition involving state layout, full prior and subsequent state relationships, resource limits, and a proven proof path must be provided. Retain stable instances, sequence numbers, original queue SchemaID/original bytes, historical authorization, unconsumed queues and their historical decoding/acceptance capabilities, Escrow refunds/native results (§4.1); DA Registry owner/pendingOwner; Executor owner/pendingOwner/executor and cumulative claims; Vault/Treasury actual balance; L1Origin legal historical retention rules; Bridge historical domain/nonce/lock root, Caller address and uncreated derived capabilities, external allowance, mapping/feeVersion, asset supply/principal, receiving preparation/closure/retirement, Outcome/RefundEntitlement/paid and historical evidence. The old bridge historical layout, fixed address permissions, legal old representation assets, and all historical new bridge responsibilities must be retained; L2ETH compatible layout and balance/allowance/supply retention. New instances must retain the old legal responsibilities, and cannot reset paid amounts or lose the proven path of old messages. SC16 (legacy also SC17), main specification §5.6, V60/V68–V72/V77–V79, DZ04–07/13.

### 19.4 L1 Core Upgrade and Historical State Preservation

L1 designated core Transparent Proxy is controlled by the actual independent upgrade Owner, who manages ProxyAdmin; the business Owner only has a defined management interface. Protocol-level approvals, real Implementation CodeHash, Layout, historical routing, protected addresses, and activation boundaries are implemented through external governance and release processes; no claim by on-chain Owner verification can prove the semantic correctness of any new implementation. A full review of old and new funds/permissions/liabilities, Publication/Accepted/Checkpoint/Finality caches, bridge final state/root/payment/mapping/historical Caller, as well as historical accounts and actual implementation MPT paths, must be conducted before upgrading. The regular Verifier version cannot be modified in place; new/disabled approval routes for protected core code are added; accepted history is retained. Evidence from the old version can still be archived; if the route is disabled, the old business must still have legal caching or other valid historical evidence, otherwise the affected upgrade/activation will be blocked. No removal of earned, received, paid, or asset support responsibilities can be done through upgrading. SC01/08/16.
<a id="sc-20"></a>
## 20. Engineering Implementation, Testing, and Release Gates

### 20.1 Unified Engineering and Module Dependencies

| Audit subject | Current implementation |
| --- | --- |
| Build and Dependencies | [Foundry Configuration](../../../contracts/foundry.toml) / [Soldeer Locking Dependencies](../../../contracts/soldeer.lock) |
| Deployment Boundary | [L1 Contract](../../../contracts/contracts/l1) / [L2 Contract](../../../contracts/contracts/l2) / [Shared permissions, bridges, and proofs](../../../contracts/contracts/shared) / [Development-specific contract](../../../contracts/contracts/dev) |
| Initial State and Acceptance Criteria | [Genesis Build](../../../genesis) / [Contract Testing](../../../contracts/test) / [Cross-Language Bridge Vector](../../../spec/testvectors/bridge) |

The default Foundry profile uses via-IR with 200 optimizer runs. The L1 and L2 dispatchers and the DeployL1 script use via-IR with one optimizer run. Unify Solidity/Foundry/OpenZeppelin baselines; L1 applies the Upgradeable base library. Lock the solc/Foundry/OZ and all dependencies, Optimizer/viaIR/EVM Version/Metadata, and build platforms. Output complete InitCode, Runtime, ABI, Layout, deployment/upgrade artifacts, and a deterministic Hash. The bidirectional BridgeDispatcher/Hub reuses the abstract execution/sending core and internal Library. The source authentication/permissions/funding parts are implemented separately; there is no shared code via business DELEGATECALL. Go abigen, TypeScript ABI, Rust protocol types, and the common Golden Vectors are generated or strictly verified from the same audited machine specifications. Handwritten, unverified Hash/slot/selector explanations are prohibited. The accurate build inputs, dependencies, code, layout, real tests, and Profile identity binding for each implementation and historical versions are provided. SC09/11/16.

### 20.2 Implementation Phase and Parallel Ordering

| Corresponding main specification phase | Contract Delivery and Exit Conditions |
| --- | --- |
| Phase 0 Feasibility | Share Codec/Hash/Storage Proof Slot, Historical SSZ/MPT, KZG Realistic precompile, SP1 Complete proof interface, Core system CALL, Real funds/DA prepayment, Maximum single message and Caller Gas; First proof high-risk then freeze |
| Phase 1 Core Chain | L1Origin, Hub/Escrow, Treasury, Two Registers/DAFeeVault, True Genesis/System CALL/Native funds; Common CL/EL state root and go/rust differential, no bridge dependency |
| Phase 2 Core Settlement | Actual HistoryRegistry/Verifier/Settlement, genuine Blob/complete aggregated Proof, consecutive Accepted, independent historical sources/Finality; core genuine settlement capabilities verified in a controlled environment, with the bridge still Disabled |
| Phase 3 Bridge | Bidirectional messages/proofs, assets/Generic/costs/refunds and lifecycle, real Ethereum Finality, fully enabled L2 bridge complete STF,Executor/SDK collaboration; old representation of assets applicable to legacy, L2ETH/Controller layout and real settlement path; output for implementation and evidence to be formally implemented |
| Phase 4 Release | Formal deployment matrix, maximum valid load, recovery, auditing, freezing; Profile and all applicable Gate; Core starts first, target network is specifically Accepted-finalized(E>G) as formal bridge evidence; Prepare target according to direction first, then send source; METIS for additional acceptance; Legacy for actual migration input/asset acceptance (§21) |

The encoding can operate in parallel according to the frozen logic interface, and the acceptance dependencies are not necessarily all sequential. The core must meet the applicable G-A/B/C/D/E/G (G-H applies additionally for legacy), G-F/G-G, and EX applicable directions; the status of the bridge or Executor online cannot be used as a prerequisite for core bootstrap. All active businesses must enter the real ZK; it is not allowed to only verify the core while ignoring the actual state transitions of the bridge (including the real EVM execution with the applicable LegacyTokenController and old tokens). Before freezing the formal source State, legacy must obtain independent preconditions for the closure/liquidation of the old bridge plan and the confirmation of the owned assets as acceptance evidence; State migration and compatible layouts are part of the target initial state via G-H and SC17; the actual transfer of each inherited asset, special access, and payment must pass through the asset part of G-F/G-G and SC17 before activation in a specific direction, without relying on the new bridge for core bootstrap. The status of release and verification evidence follows `PendingEvidence → PrototypeVerified → AuditedForActivation → Activated(version)`; document approval does not equate to production activation.

### 20.3 Test Levels and Real Evidence

| Level | Implementation |
| --- | --- |
| Unit / Fuzz | Foundry Forge Units, strict ABI/RLP/SSZ/Proof, boundary integers/empty values/overflow, malicious calls and permissions |
| Invariant | Consumption, Asset Balance/Supply, Refund Exclusivity, Actual Earn/Claim, Lifecycle, Ring/Queue/IMT, Historical State Protection |
| Fork | Locks the behavior of the actual historical Ethereum Fork, EIP-4788/4844/6780/7702, real accounts/Storage/agents; applies to legacy real old chain State, fund migration, and historical deployments; future Fork differential |
| Differential | Solidity/Go/Rust/TS Golden Vectors, real geth/REVM and standard Ethereum execution, as well as Metis differences |
| Integration | True dual-chain deployment/Genesis, native calls of CL/EL, real Blob/transaction/Receipt/MPT/IMT, self-execution by Executor and clients, rollback/elimination/rotation/upgrade/reorganization |
| ZK Integration | Realistic complete STF, DA/KZG/History aggregation, and actual L1 Verifier, as well as specific Accepted Finality; maximum resource envelope |
| Security Audit | Independent auditing, malicious proof, reentrancy, unauthorized identity and fund access, Gas/return data/resource attacks, upgrade and historical recoverability |

`vm.store`, `vm.etch`, `vm.prank`, etc. are only used for testing construct states/negative examples and cannot replace a real Genesis installation, native SYSTEM_ADDRESS calls, system resources, the actual final outcome of historical data, or the real ZK. Each set includes actual inputs, execution commands, expected assertions, locked builds/dependency hashes, real transactions/root/Proof/costs/Gas/deployment bytecode, failures/negative evidence, responsible parties, auditing, and applicable profiles. The SC01–SC17 in Appendix D are independent of V/DZ/EX/P2P numbers and do not replace existing acceptance criteria; features that have not been proven are not released.
<a id="sc-21"></a>
## 21. Old Asset Bridge Migration

### 21.1 Scope and Prerequisites for Migration

Applicable only to `legacy-migrate`. This section defines the asset continuation for liquidated old bridges and the constraints of the target Genesis contract, and is not applicable to `fresh-genesis`. Old L1/L2 Bridges are upgraded in advance prior to migration and their service entrances are closed to complete the settlement of all transactions involving these old bridges; once fully closed, they are no longer allowed to incur new principal liabilities or process business deliveries/payments via the old bridges; only the independently managed migration process handles the disposition of the liquidated funds. The completion of settlement, the actual final closure, and the confirmation of assigned assets serve as acceptance inputs for the independent old chain migration process, and this document does not define their settlement algorithms or closure mechanisms. If an old bridge still has unpaid principal or the aforementioned facts cannot be verified, it fails the legacy prerequisites for the independent old bridge plan, and the source State shall not be formally frozen or switched. This condition is verified by the independent plan, while G-H only reviews account disposition, compatibility layout, Genesis, and core initialization that affect the target State, without overseeing the liquidation process of old bridges. Actual L1 migration funding and repayment are subject to separate verification under the single-asset activation protocols in §21.3/§21.7.

The remaining balance/supply of old L2 Tokens that have been delivered and the inherited native rights are under existing responsibilities. The old L1 Bridge will move all assets from the old chain into the new L1BridgeEscrow; the target Genesis will retain its existing responsibilities and legal support. The new bridge’s independent network instances, SourceDomain, nonce/IMT, Outcome, refunds, and FeeLedger will start from their legal initial state. They will not import old Messenger messages, nonce values, consumption records, the old bridge `deposits`, or the old fee ledger, and will not add historical Envelope to the existing supply. The new bridge will only authenticate and process messages actually sent by the new instances. The migration does not alter the message protocol, membership verification, or execution permissions outlined in §8–11.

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

For legacy deployment only, the address is fixed as the original L2StandardBridge `0x4200000000000000000000000000000000000010`. There is no Runtime Code, no proxy, no Owner, and no public initializer. For existing LegacyStandardERC20 instances, the original Token address remains at `l2Bridge`. The permissions of the original `mint/burn` are handled by the protected business entry point of the Controller. The Controller does not host business capital, does not maintain a second mapping/consumption/refund ledger, does not provide general forwarding, and does not allow any Mint/Burn or old Messenger permissions; the fixed Outbox, Dispatcher, and Asset Registry dependencies are bound by the approval code/deployment Profile. The `fresh-genesis` component is not deployed.

```solidity
interface ILegacyTokenController {
    function mintBridgeAsset(address token, address recipient, uint256 amount) external;
    function burnBridgeAsset(address token, uint256 amount) external;
    function restoreBridgeBurn(address token, address recipient, uint256 amount) external;
}
```

| Entry | Direct caller | Actual Penalties and Responsibilities |
| --- | --- | --- |
| `mintBridgeAsset` | Fixed L2BridgeDispatcher | Authenticated E→M Xinqiao principal delivery, original Token `mint(recipient, amount)`; actual equal balance/supply increase |
| `burnBridgeAsset` | Fixed L2Outbox | The current source operation has actually collected the same amount of Token granted by the payer to Outbox. The original Token is `burn(Outbox, amount)`; there is no direct burn of the user account. |
| `restoreBridgeBurn` | Fixed L2BridgeDispatcher | Verify the actual original Burn, irreversible destination failure on the new bridge, and unpaid principal, then call `mint(refundRecipient, amount)` on the original Token. The restoration and ordinary delivery entry points are separate. |

Each call verifies the actual caller, the active operation within the shared protection domain, MessageID, complete MappingCommitment, RepresentationKind, original Token address/verified real code and underlying asset identity, operation type, amount, frozen recipient (if applicable) and one-time disposition rights; only original Tokens approved under §21.6 are accepted. `l2Bridge()==address(this)` is merely a necessary condition, not a licensing certificate. The external Token is called only after verification and consumption of the current activity disposition rights, with a check on actual state changes at the end; the activity context is maintained by the existing core, with exceptions rolled back via EVM, and no independent permanent consumption record for the Controller is established. For ordinary historical `withdraw`, `finalizeDeposit`, Messenger forwarding and old asset creation paths, new bridge dispositions cannot be triggered. The Adapter still only generates read-only typed plans, with no disposition rights.

The old ERC20 source burn is executed during the same protected send operation in Outbox.

```text
before = token.balanceOf(Outbox)
supplyBefore = token.totalSupply()
// Outbox is the actual spender, payer is the authenticated source caller.
token.safeTransferFrom(payer, Outbox, amount)  // called by Outbox
require token.balanceOf(Outbox) == before + amount
// bind actual receipt and exact amount to current protected burn context
LegacyTokenController.burnBridgeAsset(token, amount)
require token.balanceOf(Outbox) == before
require token.totalSupply() == supplyBefore - amount
// actual source fee, commitment, nonce and IMT Append in the same EVM transaction
```

All arithmetic is verified; the real authorization acquisition and actual supply changes must be checked, and the existing Outbox balance cannot be used to cover or bypass the allowance. Users must authorize a new Outbox; the allowances for historical bridges, Adapters, or other addresses cannot be borrowed; other general ERC20 allowances remain unchanged. For Mint/Restore, the verified equal increase in the frozen recipient amount and the total supply increase are also verified, and any outer failure results in a full rollback. The actual §17 principal recovery only applies to the already verified unique unpaid refund responsibilities; no new Append occurs, and no independent refund state is created. General pauses, decommissioning, fees, batches, and permissions maintain the original semantics of the new bridge (§11–17). The Controller is a long-term component; only when §17.1 conditions are met or the real settlement access is completed and the historical new bridge responsibilities are preserved, can changes to its dependency paths be approved.

### 21.6 Old Representation: Asset Registration and Long-Term Redemption

Based on the [metis-l2-token-list.json](https://github.com/MetisProtocol/metis-bridge-resources/blob/master/metis-l2-token-list.json) as the base asset list, all actual asset responsibilities must be verified through the actual old bridge ledger, actual historical asset behaviors, and frozen State, including all legal existing assets outside the list. No support eligibility can be assumed solely based on the list, Symbol/Name, identical source code, identical CodeHash, or Token self-proclaimed claims of `l1Token/l2Bridge`. Each item must verify the actual original L1/L2 Token, underlying asset identity, true historical CodeHash/Layout, bridge address, decimals, supply, and actual support. For old tokens, the original Code, Storage, Nonce, address, and normal ERC20 balance/allowance are retained unchanged; no currency conversion or modification of their bridge authorization fields is allowed.

§12.1 The AssetType, RepresentationKind, and existing two-side Asset Registry are used uniformly. The identity collection registered under `LegacyStandardERC20` is determined by the approved legacy migration acceptance results and Profile freezing. It is constrained within the inspected code/deployment configurations of the existing Registry, limiting the actual registration of Token identities and underlying assets. No separate migration Registry or general variable whitelist is introduced. Ordinary Owners shall not register newly deployed Tokens after migration or unapproved old Tokens as LegacyStandardERC20. For legal assets that exist in the frozen State but lack evidence, additional approval must be obtained through the same special acceptance process, with the approved identity confirmed by the inspected Profile/code and deployment configurations. Ordinary Owners are not allowed to arbitrarily expand the approval set. The new mapping version must still pass independently through the existing complete MappingCommitment, target receipt preparation, source activation, and asset access control. Multiple legal representations of the same underlying asset are registered under different mapping versions, with responsibilities based on the original Token’s actual supply; shared Tokens across versions or supported funds shall not be recalculated. New underlying assets use BridgedERC20. The old asset Adapter, updated with the new MappingVersion, retains the original Token’s inspectionable capabilities.

For external L1 ERC20 assets with existing liabilities, continuity may be approved based on the actual code/behavior, upgrade and issuance permissions, availability, historical behavior, and special risk audits. The control over external asset issuance/upgrades defines the clear external trust boundary, and the historical proxy/implementation and verification still comply with §10. The platform does not claim that New Bridge can prevent external issuers from changing the code or blocking transactions. The applicable asset behavior and access conditions are frozen; actual fund operations still require a 1:1 real balance check as per §12. In case of anomalies, no false terminal states, automatic decommissioning, or refunds are allowed. If the access conditions cannot be maintained or safety risks exist, affected services can be suspended according to existing permissions; assets that fail the special verification cannot be activated. Depending on the asset risk, operators may prepare or enable only the M→E redemption direction, while E→M remains Disabled to avoid expanding exposure. This special access does not apply to ordinary new assets, and the METIS fixed issuance restrictions are not exempted.

All inherited responsibilities are included in the reconciliation process. Even if they are not currently accessible, suspended, or not active, they cannot be removed from the existing supply statistics. Once the existing tokens are activated, they will not lose the last legitimate redemption path. For mapping updates, Controller code upgrades, and historical New Bridge responsibilities, refer to §17.1 and §19.3. WrappedMetis is not registered as an independent asset; the native METIS bridge still uses the true Lock/Release mechanism of L2NativeReserve.

### 21.7 Initial Payment and Activation Acceptance

Verify the closure of the old bridge and all fund transfers and settlement processes, using the confirmed, genuine Ethereum finalized evidence and the real target Genesis as the initial baseline for verification. The actual initial support relationship (the new bridge has not yet generated principal or fee obligations; the amounts use the same minimum unit as all assets):

```text
B_ERC20,0(asset) >= sum(S_i,0)   // all distinct legitimate representations of asset
B_ETH,0 >= S_L2ETH,0
B_METIS,0 >= U0
```

`B_*,0` refers to the actual migration funds belonging to the new Escrow and supported by this migration; `S_i,0` refers to the actual supply of each distinct legal representation Token within the target Genesis, and the same Token is not counted multiple times across different mapping versions; `U0` refers to all native redemption rights of CL/EL within the Reserve, as per §18.3, and the native support balance of WrappedMetis is no longer aggregated based on its ERC20 supply. The actual balance of METIS’ Reserve and its legal initial state are provided and accepted by l2state; there is no adjustment of the Reserve or fabrication of native supply to cover funding gaps. No old bridge principal remains after the old bridge liquidation is completed; the initial IMT of the new bridge is a legal empty tree/count=0, with no paid/reimbursement records, no debt in the FeeLedger, and a cumulative balance of zero, without importing old fees. Subsequently, according to §18, normal funding classifications apply, and other domain funds, non-allocated balances, and duplicate supports are not counted. The actual migration funds and asset activation can be accepted in batches; before each activation, the consistency of authentication with the current dual-chain segment must be verified, and the actual principal, fees, supply, and native rights changes resulting from Genesis must be fully accounted for (including ETH fees arising from E→M of other assets), and the current settlement cannot be determined solely based on Genesis supply or historical migration amounts. There is no additional on-chain settlement authority.

| Acceptance Boundary | Gate |
| --- | --- |
| Old Bridge Closure/Clearance and Asset Allocation Confirmation | Independent pre-acceptance for the "Old Bridge Migration and Liquidation Plan"; SC17 verifies the accepted inputs, blocking formal legacy source state freezing and switching if documents are missing, and does not fall under G-H liquidation and approval. |
| Final State, Compatible Code/Layout, Real Target Genesis | Main specification G-H.PreCutover and SC17 target initial state section; certification absence blocks release of target Genesis |
| New Chain Core Launch | Original G-A/B/C/D/E/G and applicable G-H; Bridge Disabled, core real NORMAL/DA/ZK/Settlement cannot be activated via new bridge or Executor online is a prerequisite |
| Single asset continuation | G-F/G-G, SC17; genuine L1 relocation, identity/facility freeze, complete supply and payment evidence, METIS additionally §18.3; insufficient or unverified cases remain Disabled/PendingEvidence, with no exemption from liability |
| Direction enabled | §16 Specific Target Network: Accepted-finalized (E>G), target preparation first, source-side authentication later, and acceptance of existing EX applicable directions; E→M: Additionally, acceptance required for current Operator operation |

Allow the core to start first, and temporarily interrupt the asset bridge service. The fact that old assets are not approved for use or lack sufficient support does not constitute permanent decommissioning; deactivation, issuance, misappropriation of other assets, or manual write-offs cannot replace settlement. The fact that the old bridge is closed does not replace the new BootstrapProof bridge. Actual migration and approval evidence are first reviewed during the release process, and the on-chain `enableReceiving/enableSending` still verifies all original proofs and applicable freezing configurations; off-chain audit descriptions are not treated as new on-chain verifiable facts or as a bypass right for ordinary owners. SC17 is only applicable to legacy assets, while other assets and directions are independently reviewed based on their actual evidence.

Controlled legacy implementation's immutable access root coverage Mapping, Controller address and code, direction, authentication layer responsibilities and support levels, as well as external migration evidence references. The elements are arranged in reverse order after sorting by byte order in a complete binary tree; the parent node hash uses two child hashes arranged in byte order, and an empty set takes a zero root. Historical mappings are bound to `keccak256(abi.encode(DOMAIN_ASSET_MAPPING, descriptor, approvalLeaf))` for receiving preparation and source activation. The target EVM performs a read-only verification of the underlying assets, authorization bridges, decimals, and supply in the historical representation.

During the creation of the LegacyL1BridgeEscrow structure, the approved initial quota according to the standard ERC20 standard is registered, and the available balance is verified. The first historical redemption can utilize the principal that has been migrated. The payment is also restricted by the asset’s book value and actual balance. [Development Funding Return](../../plans/m9.md#historical-assets-and-sc17) / [Formal Single Asset Continuity](../../legacy-cutover.md#continuity-by-asset)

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
    decimals, totalSupply, mappingVersion, mappingCommitment
```

`ethereumFinalizedStateRef` binds the actual L1 BlockHash/StateRoot and the facts regarding closure/financial ownership; each asset `backingEvidenceRef` is bound to the actual migration process and the corresponding finalized support evidence, with batch inspections not mixing different aspects; `targetGenesisStateRoot` is the actual target EL root, and LegacyStateDispositionRef binds the actual input/output and dual roots evidence for migration. Evidence of closure/clearance completion comes from the independent old chain migration process. Each underlying asset is recorded uniquely for the actual migration support, and assets are represented as having all legal existing holdings; a single token has only one supply measurement, and when multiple mappings are associated with the same responsibility, this record is referenced. METIS additionally registers the actual Reserve, certified CL/EL native rights and support evidence, and does not use ERC20 representation of supply as METIS’s responsibility; fields not applicable are marked as N/A. Existing responsibilities that have not been registered or approved retain their actual identity/supply, and fields without a valid MappingVersion/Commitment are marked as unregistered, without falsifying actual values. The Manifest does not replace the actual state, account code/Layout, historical proof, financial ownership, or New Bridge business certification.

Implement freezing of S13, and acceptance of SC17 (Appendix D/E). T17/T18 is responsible for compatible contracts and the actual old Token disposal pathways; T19 is responsible for mapping existing assets, actual support, and settlement; T24 is responsible for historical construction, full collision checks, verification of real l2state Genesis and deployment; T25 is responsible for mapping new bridge SDK assets and constructing ordinary transactions. Real old chain State Fork, actual Genesis after migration, real funds/trades on dual chains, and complete STF/ZK must be proven through joint verification; the Layout cannot be used as evidence by deriving it from mock old Tokens or source code. The Executor only handles the actual Envelope/Proof/Outcome of the new bridge, without old bridge message tasks; DA/ZK verifies all actual EVM executions (including applicable Controller/old Tokens) after verification from the authenticated Genesis, without adding old chain historical proof procedures. Missing evidence remains PendingEvidence.

---
<a id="sc-a"></a>
## Appendix A. Contract Addresses and Deployment Matrix

### A.1 Ethereum L1

| Physical Unit | Security Level | Deployment and Upgrade | Initial/Primary Dependencies |
| --- | --- | --- | --- |
| L1Settlement | P0 | Transparent Proxy, Independent ProxyAdmin Owner | GenesisAnchor, two independent authorization collections, HistoryRegistry, Approval State Verifier routing |
| L1StateProofVerifier[v] | P0 | Immutable version deployment | Precise ProgramID/VK/True Verification Dependencies |
| L1HistoryRegistry | P0 | Standalone immutable deployment | EIP-4788, Realistic Historical SSZ Schema; Public Authentication |
| L1AcceptedFinalityVerifier | P0 | Standalone immutable deployment | HistoryRegistry, Settlement Historical Identities, Approval, Finality Verifier |
| FinalityProofVerifier[v] | P0 | Immutable version deployment | Special Program/VK/Public Input |
| L1BridgeHub (Gateway + Outbox) | P1 | Transparent Proxy | Escrow, Mapping, Dispatcher/Historical preparation; Disabled |
| L1BridgeEscrow | P1 | Transparent Proxy | Fixed Hub/Dispatcher direct authorization; real funds; Adapter has no rights of disposition |
| L1BridgeDispatcher | P1 | Transparent Proxy | Settlement/Finality, Assets/Caller, Source Liability and Refund; Disabled |
| L1AssetMappingRegistry | P1 | Transparent Proxy | Historical Mapping and Restricted Registration |
| Asset Adapter[v] | P1 | Deploy in independent immutable version | Fixed approved assets/directions/inspected call chains |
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
| 1100 | L2RequestHub | P0 | Legal Owner, Unique FIFO Initial State |
| 1101 | L2DepositEscrow | P1 | Hub, Initial Actual Hosting State |
| 1102 | L2Treasury | P1 | Owner, Actual Legal Balance, Escrow |
| 1103 | L2DAFeeVault | P1 | DARegistry, Real Balance; Core Activation |
| 1105 | L2DARegistry | P1 | Non-zero DA Owner, pendingOwner initial state |
| 1106 | L2ExecutorRegistry | P1 | owner, pendingOwner, executor |
| 2000 | L2BridgeDispatcher | P1 | L1Origin, Executor, Mapping, Caller/Cost, Source Refund; Disabled |
| 2001 | L2Outbox (including Gateway) | P1 | Source IMT/Rate/Asset Liability; Disabled |
| 2100 | L2NativeReserve | P1 | Real and legal support amount; Lock/Release Disabled |
| 2101 | L2AssetAdapterRegistry | P1 | Historical Mapping/Registration Check |
| 2200 | L2CallerFactory | P1 | History CREATE2 Derivation Capability |
| 2300 | L2FeeLedger | P1 | Initial state of actual claims, ExecutorRegistry/L2ETH/Dispatcher |
| 2301 | L2BridgeFeeVault | P1 | DARegistry, actual balance; cannot be withdrawn before activation from M→E |

`1104` and `2102` are not allocated; `3000–30ff` is reserved for new basic functions under testing and is not yet available. `0000–00ff` is for basic compatibility, `1000–10ff` is for L1 sources, `1100–11ff` is for core requests/funds/permissions, `2000–20ff` is for Bridge/Outbox, `2100–21ff` is for assets, `2200–22ff` is for Caller, and `2300–23ff` is for fees. All fixed P0/P1 accounts have no Proxy and are upgraded via hard fork per §19.3. Dynamic GenericCaller, immutable Adapter, and regular BridgedERC20 follow actual historical deployments; existing LegacyStandardERC20 that use legacy systems retain their original Code/Storage/addresses, with MVM_Coinbase being replaced in place by WrappedMetis. Handling of other old system accounts is specified in §21.4 and l2state; NativeTransfer/EIP-7997 Factory do not occupy `0x42`; SYSTEM_ADDRESS refers to the direct caller rather than the deployment target.

### A.3 Deployment Manifest Required Fields

`logicalContractId, chainId, networkGenesis/instanceId, address, addressClass, contractRole, physicalImplementationGroup, deploymentMethod, factory/salt/initCodeHash, runtimeCodeHash, proxyAddress/implementationAddress/implementationCodeHash, proxyAdmin/upgradeAuthority, storageLayoutVersion, genesisOrActivationBoundary, owner/pendingOwner/pauser, trustedCallers/selectors, counterpartContractId/sourceDomain, historicalVersion, verificationEvidence` ;Please interpret according to the actual PREDEPLOY/DEPLOYED/CREATE2/DYNAMIC/EXTERNAL/NATIVE values, with N/A indicating irrelevant fields. It distinguishes between undeployed, unactivated after deployment, activated, and decommissioned states. Provide the complete actual DeploymentMatrix, build artifacts, address verification, as well as evidence of permissions, funds, and layout. Do not forge addresses/Hash values or use reserved number ranges to protect deployment operations. Applicable to legacy cases, refer to §21.8 LegacyAssetMigrationManifest (S13) to verify the actual historical address, compatible Layout, supported funds, and target Genesis.
<a id="sc-b"></a>
## Appendix B. Permissions and Contract Invocation Matrix

| Entry/Action | Actual Direct Permissions | Further inspection conditions / Prohibited bypassing |
| --- | --- | --- |
| L2 System Code Change | Native Hard Fork STF | Approved boundaries, old/new code/Layout, complete proof of actual state; no regular upgrade selector |
| L1 Proxy Upgrade | Independent ProxyAdmin Upgrade to Owner | Approved version/historical preservation; business owner does not automatically own |
| L1Settlement setDAPublisher/setProver | Settlement Owner | Two sets are independent; historical roots/proof bypassing rights are not granted |
| `publishBatch` / `publishDA` / `acceptRange` | Corresponding Authorization Address | True BLOBHASH/Full official coverage/Continuous parent anchor/True Proof; Wrapper self-authentication |
| registerFinalizedCheckpoint / authenticateAcceptedFinality | Public | Strict History/Proof, precise ID; no arbitrary setRoot/setFinalized |
| L1Origin setter / Hub dequeue / Escrow sync | SYSTEM_ADDRESS | Fixed target/selector/code, actual system scope, zero value, standard budget |
| Hub native request management | Hub Owner | Only real join permissions are allowed; CL is accepted in the legal order, and the next H takes effect |
| Hub Entity/Revenue Request | Actual business caller | CL Freezing Permissions, Real Historical Beneficiaries, Sequential Check |
| Escrow Payment/Public Investment → Hub | Actual payee / Fixed Escrow transfer | Real whole Gwei, original applicant/payer/refund address, same serial number |
| DepositEscrow refund | Public | Rejected: Original gold, frozen recipient, actual balance |
| Treasury withdraw/fundRewardPool | Treasury Owner | Actual balance, pool funds, fixed capital injection targets, and shared protection |
| DARegistry Ownership | Current DA Owner/pendingOwner | Two stages, no renounce; no other entity rights |
| Two-Operation Vault Withdraw | Current DARegistry.owner() | Entry snapshot, actual balance per pool, feature activation; no Executor query |
| setExecutor | Registry Owner | Replacement work address, zero address deactivation |
| Executor Owner Handover | Current Owner nomination, candidate acceptance | After acceptance, take over authorization and remaining balance to be collected |
| Hub/Outbox send/Append | Legal and authentic sender | Actual sending eligibility, expectedSourceDomain/expectedFeeVersion, rate snapshot, precise value, actual principal/authorization/Append atom |
| E→M executeMessage(s) | Entry is currently active for Operator. | Full batch prior knowledge, verification execution address, individual business status, actual final state |
| M→E executeMessage(s) | Public | Specific Accepted-finalized or verified root, members, and individual business status |
| Dispatcher → CallerFactory/Caller | Fixed Incoming Dispatcher | Current activity: SourceKey/MessageID/standard address and parameters; sufficient Gas |
| Hub/Outbox/Dispatcher → Adapter | Fixed core direct invocation, read-only plan | Authentication history mapping and activity operations; no funds held, no authorization for Mint/Burn/payments |
| L1BridgeHub → L1BridgeEscrow | Fixed Hub; Escrow is an ERC20 spender | Real payer allowance and recovery, accurate ETH principal/fee |
| L2Outbox → BridgedERC20/L2ETH / NativeReserve | Fix the Outbox; corresponding to the ERC20 Token, the payer's allowance for Outbox consumption | Real Burn or native Lock |
| L2Outbox → LegacyTokenController → Old Token Burn (legacy) | Outbox is the actual ERC20 spender; the Controller only accepts the fixed Outbox. | For the same protected operation, actual collection is performed. Freeze the historical MappingCommitment/Token and one-time eligibility. The original Token is only burned into the Outbox, and the amount collected this time is also included. Verify the supply and balance. |
| L2BridgeDispatcher → LegacyTokenController → Old Token Mint/Restore (legacy) | The Controller only accepts the fixed Dispatcher; the original Token only accepts the original bridge address | Current actual authentication delivery or unique refund responsibility, frozen tokens/money/cashiers, one-time eligibility, real equal supply and balance; no old Messenger/Owner permissions |
| Dispatcher → Escrow/Reserve/BridgedERC20/L2ETH | Each chain's fixed Dispatcher is called directly | Responsibility for this delivery or refund, sole payment, actual balance, §12.2; prohibited for Adapter |
| FeeLedger accrue | Fixed L2BridgeDispatcher | Same batch, true first terminal state; no direct Mint |
| FeeLedger Claim / L2ETH fee mint | Current Registry Owner / Fixed Fee Ledger | Atomic debt payment / Real Mint; other business payments separated from Mint |
| Asset standard Mint/Burn/Restore | Fixed inspection bridge path; the old notation refers to assets that have been applied with a Controller. | Original real principal or true allowance/fundback liability; non-free Minter |
| enableReceiving/enableSending | Corresponding Contract Owner | Bootstrap, Complete MappingCommitment, Historical Receiving Preparation, Feature Access Control |
| pause/resume | Owner / Pauser only pauses | Local standard services; no interruption of historical refunds, terminations, or claims |
| closeAssetSending / retireAssetReceiving | Corresponding Owner | Redemption path preservation access control, complete MappingCommitment, source permanent boundary and true finality, send/deliverment mutual exclusion |
| Dispatcher refund | Public | Specific Target Historical Permanent Equity, Original Source Principal Commitment, Current Unpaid Amount; Fixed recipient |
| NativeTransfer.forward | Public | It has no bridge authority of its own; actual business payments are only established for the inspected bridge path. |

Cross-entry mutual exclusion: Sends lock for coverage asset callbacks, fees, Append, permanent shutdown, and instance switching; executes lock to cover the entire batch of Proof/cache, Factory/Caller, Adapter, terminal state, and Earn. Target decommissioning must not conflict with affected deliveries; refunds and actual asset disposition share corresponding protections and a unique paid; FeeLedger/Treasury/individual Vault independent funds locks. Regular rates/Owner/Operator handover affects the next independent entry, and cannot change the current capture identity. The actual trusted caller and selector, code, and context validation are fixed by Profile and permission testing.
<a id="sc-c"></a>
## Appendix C. ABI, Events, and Storage Layout

### C.1 Interface and Complete Preimage

The interfaces in the document are logical ABIs; binding is generated from frozen ABI JSON/Schema. The canonical bytes must be able to be recovered from real transactions/Receipts/Replays. The outer standard ABI and the inner canonical object are validated separately; non-canonical inner bytes are not accepted. The native request `request_data` and EIP-7685 type encoding are independent of the ordinary bridge ABI. The system call output should support deterministic replay, without relying on Solidity Event or RPC Trace.

| Event (Logic) | Actual submission facts / Minimum preimage |
| --- | --- |
| OwnershipTransferStarted / OwnershipTransferred / OwnershipTransferCancelled | Actual Owner/pendingOwner handover; the entity event also includes a stable ID |
| ExecutorChanged | Old execution address, new execution address |
| RequestEnqueued | Actual sequence/requestId/opKind and the required canonical source information. The real output is authenticated separately by the system call. |
| DepositRecorded / DepositResultSynced / DepositRefunded | Real whole Gwei principal, corresponding real results or actual refunds (system logs are not ordinary Receipts, and ordinary transactions without fabricated system events are not classified as such). |
| Withdrawal / RewardPoolFundingRequested | Actual regular withdrawal for Treasury/Vault; the actual capital injection request is not equivalent to CL acceptance |
| DAPublisherUpdated / ProverUpdated | Independent actual authorization changes |
| BatchRegistered / DAPublished | First canonical Manifest, PublicationID and Blob offset. The type-3 transaction provides the ordered versioned hashes. |
| RangeAccepted | Actual range/AcceptedID/BatchID/Authentication anchor |
| HistoryCheckpointRegistered / AcceptedFinalityAuthenticated | Specific immutable authentication facts and necessary historical evidence locations |
| AssetMappingRegistered | Immutable mapping version full identity/actual configuration and MappingCommitment |
| FeeConfigUpdated | Actual SourceDomain/instances, Monotonous FeeVersion, Current Rate |
| MessageAppended | Complete Canonical Envelope, MessageID, SourceDomain, SourceNonce |
| EpochSealed / OutboxClosed | Actual seal/final root/count and historical instances |
| ExecutorFeeAccrued / ExecutorFeeClaimed | Accrued amount and recipient of payment; Claim atomic deduction/Mint |
| ReceivePrepared / SendEnabled | Realistic historical preparation or legal transmission for activation and full scope of functionality, Asset MappingCommitment |
| AssetSendingClosed / AssetReceivingRetired | Complete RetirementBoundary / Actual Proof Reference |
| MessageExecuted | MessageID and the first true permanent Outcome |
| RefundEntitlementCreated | Full specification of refund rights and MessageID |
| PrincipalRefunded | Original MessageID, actual principal amount, fixed recipient, and permanent payment |
| Paused / Unpaused / PauserUpdated | Realistic Normal Business Scope and Authorization |

The specific event names, indexed fields, and encoding are subject to the frozen ABI; the full ability of Envelope/Manifest/recovery of refunds cannot be omitted. Non-trading system calls do not generate ordinary Receipts; native AddBalance/cutoff of fees cannot create fake Solidity events. No permanent state/events need to be saved for each WAITING, repeated submission, or cache hit; true terminal states and new revenues must be queryable and verified against actual Storage. The Executor does not replace message-by-message states with logs/Receipt success.

### C.2 Storage Proofing Namespace

Cross-chain authentication fields use explicit fixed slots/namespaces and the historical Layout; internal fields follow the standard Solidity Layout and undergo upgrade compatibility checks. The implementation of the proxy and actual business slots must be interpreted in accordance with the real historical version. The fixed slot is not considered trustworthy in the current chain, and the actual authentication StateRoot is still required. Rules for Mapping/struct packing, existence, dynamic fields, key encoding, word/byte offset, proxy slots, raw slot → Trie Key → RLP Value, and the generation of machine-proof Slot Descriptors are all included.

| Authoritative Contract | Proof state that must be frozen |
| --- | --- |
| Both sides source: Outbox | Current root/globalCount, sealedEpochRoots, permanent shutdown identity/count of instances, permanent shutdown boundary of source, historical source identity; original principal commitment |
| Both sides Dispatcher | ReceivePrepared/Retired and historical boundaries, permanent outcomes, RefundEntitlement, unique source-side refund, Paid (applicable to historical proof), complete RootIdentity cache, and first evidence reference |
| L1Settlement | Genesis/instance, AcceptedRecord[endHeight] complete anchor and existence/AcceptedID derivation, minimum state for official publication; historical actual implementation |
| L1HistoryRegistry / FinalityVerifier | Immutable checkpoint / specific AcceptedID authentication facts, historical layout and Profile |
| Asset Registry | Historical immutable mapping/responsibility/version/RepresentationKind/actual disposition identity/MappingCommitment and inspected actual lifecycle distribution; applicable frozen legacy access identity |
| L1Origin (L2) | History Records, Existence/Index, latest and Capacity, as well as Historical Identity (Native/Off-chain Verification) |
| L2Hub / DepositEscrow / Registry / FeeLedger / Treasury / Vault / Token | Real native interface, Hosting/Refund, Authorization, ID/Sequence Number, Historical Debt and Balance/Supply-related Layouts (Native and Upgraded Audit) |
| L2ETH / LegacyTokenController / LegacyStandardERC20 (for legacy use) | L2ETH is compatible with all old OVM Ethan layouts; the Controller is compatible with all old L2StandardBridge layouts; the old token address/code/storage remain unchanged; real balance/allowance/supply, original bridge fields, and the newly added protected namespace (§21.4–5, migration/upgrade audit) |

Each physical contract specifies whether an agent is involved, the business Layout/compiler version, dynamic and fixed slot calculations, CodeHash, effective boundaries, and required historical Proof vector. If specific slot values are not frozen, implementation is not considered complete; any historical layout upgrade must retain the legitimate authentication path for old messages/evidence.
<a id="sc-d"></a>
## Appendix D. SC01–SC17 Special Acceptance Items

specification for each group includes positive, negative, boundary, resource, and applicable real joint verification; all start with `PendingEvidence`. SC17 is only applicable to `legacy-migrate`, with additional verification of fresh isolation. The main specification V case studies, DA/ZK DZ01–DZ13, Executor EX01–EX16, and P2P V82–V91 still operate independently, and only the main joint entry points are listed in the table.

| Group | Minimum executable test case | Executable Assertions / Joint Acceptance |
| --- | --- | --- |
| SC01 Permissions and Upgrades | Owner nomination/cancellation/replacement/acceptance, zero address/renounce, EOA/contract Owner, direct caller/wrapper, Pauser only pauses, business Owner attempts code modification, L1 ProxyAdmin/initialization isolation, cross-role/cross-pool permissions | No arbitrary access or fund bypass; business and upgrade are decentralized, and historical authorizations are not redefined. V13/V60/V75; G-B/F/G |
| SC02 L1Origin | Real Genesis, K=1/multiple records, L1 height, UPDATE/INHERIT/continuous CL-only, full identity change, circular coverage and old indexes, wrong domain/wrong hash/eviction, ordinary transaction fake system identity, system failure; different authentication versions within the same Ethereum block, eviction of duplicate positions with the same full identity does not delete the new indexes | Single write per change, no zero calls/writes; strict historical query handling, with parent projection separated from CL new releases. V19/V20/V44/V52/V76, DZ05/08, EX07 |
| SC03 RequestHub | Global sequence number, type/management queue admission control, Owner transition during backlog, predictive Sequencer ID/actual H, queue capacity, maximum valid prefix, reordering/repetition/missing items, no general cancellation, same H nomination/acceptance/old authorization, EIP-7685 type/bytes; after queuing before upgrade, export/consumption according to original Schema/bytes and historical authorization, stable requestId, historical maximum single item and version framing | Real Queue == Commitment == CL Consumption; REJECTED occupies the sequence number; the native next H takes effect, and legal historical management is queued without retroactive cancellation. V13/V35/V37–V39/V74, DZ04/05 |
| SC04 DepositEscrow | Accuracy/zero amount, actual msg.value linked to sequence number, third-party topup, predicted ID, create/RewardPool injection, actual SubBalance for Accepted, refund for Rejected, duplicate/incorrect requestId/forced transfer, refund callback/failure, real CL/EL rollback, Treasury refund | Real migration and unique credit are equal; Pending/Accepted: no refunds, Rejected: principal retained, Refunded: no double payment, No candidates submitted: no status. V10–V12/V37/V38/V39, DZ05/13 |
| SC05 Registry and Finance/DA | DA Owner handover, independent actual balances and withdrawals for two Vaults, visibility of current transaction DA deductions, failure rollback; authorization, revocation, key replacement for the sole executor separated from Owner permissions, Treasury parent penalty and transaction-based BaseFee, restricted funding | Actual balance/direct permissions, entry snapshot; two pools remain separate; no historical DA private debts, no bridge-dependent core DA; no free code modification/fund bypassing. V13/V15/V28–V34/V40–V43/V75, DZ05/13 |
| SC06 Publication | Real Blob transactions/BLOBHASH, initial complete Manifest, wrapper, subsequent empty Manifest, disordered/non-zero offset, duplicate/multiple authorization conflicts, incorrect count/out-of-bounds/incorrect domain, real carrier mismatch Manifest | True Publication registers idempotent and complete events; there is no per-Blob progress tracking, and no erroneous publications occupy the Accepted status; erroneous registrations cannot be used as coverage. DZ01–03/09, V16–V18 |
| SC07 Settlement | True standard KZG precompile and complete proof, cross-language binding of Keccak-256 Blob digest/Challenge and OpeningDigest, correct consecutive parent anchors/pure consensus Range, error coverage/OpeningDigest/z/y/historical checkpoint/program/VK/network, duplicates/partials/cross-Batch, unauthorized wrapper, competitive acceptance, controlled external verification failure | Only complete single Batch atomic acceptance; no cursor or record changes on failure; accurate public values for true proof binding; no ordinary Owner bypass. DZ03/07/09/12/13, V16–V18/V73 |
| SC08 History/Finality | True EIP-4788, standard SHA-256 SSZ paths/historical Fork/skipped slot, Keccak-256 CheckpointID aligned with Guest vectors, incorrect timestamp/root/epoch/slot, registered idempotency/window eviction/cross-historical recovery, specific Accepted MPTs and historical proxies, unfinalized/same-transaction self-proving/incorrect ID/old Verifier, L1 Reorg; Legally accepted IDs/checkpoint/RootIdentity after disabling the initial authentication route can still be reused, new authentication rejections not cached | The real finalized checkpoint is bound to a specific AcceptedID; public authentication and caching cannot be modified arbitrarily; historical routes are deactivated without modification to the Accepted; the shared historical dependencies are missing, resulting in rejection of the corresponding acceptRange. DZ08/09/11/13, EX05/07, V19/V20/V76 |
| SC09 Envelope and Events | ABI strictly enforces decode/reencode, domain/version/type constraints, sourceSender/fee/nonce tampering, loop-free commitments, complete events (indirect calls/multiple Append within the same transaction), failed source transactions, Go/Rust/TS/Solidity vector types; expectedSourceDomain mismatch across instances – even with identical rates/versions, the transaction is rejected; the principal commitment rule is unique across all four languages and must be recalculated. | The full text can be recovered; Keccak-256 Hash domain isolation (rejecting SHA3-256/incorrect domain), message identity does not depend on the self-reporting leaf; there is no loop in the byte length of fees; source lock fees/Append atomicity. V45/V46, EX01/02/04 |
| SC10 Epoch IMT/RangeProof | Empty/First/Last, K=1/Not a second power/2^32, Full tree No rollover/Next successful addition, Failure rollback, uint64 overflow, Close last Epoch, Single leaf/Unaligned Range/Boundary, Auxiliary deficiency misorder, Across Epoch/Repeat, Permanent cache and old root recovery; Same instance changes SourceDomain/Codec/Commitment rule rejection, Switch to new instance, Atomic close old addition and preserve last root | The actual root/count/seal values are consistent with off-chain increments; all identities in the tree are identical; all auxiliary nodes have consumed the data; old messages are not evicted from cache despite lacking valid proof paths. V46/V47/V50/V77, EX02–07 |
| SC11 MPT and Historical Identities | Genuine Account/StorageProof, RLP/Path/Embedded Node/Presence and Absence/Misplaced Slot/Root/Code, Proxy implementation slot + independent account, Cross-anchoring, Incorrect layout, Incorrect or obsolete L1Origin, Cache hit and first evidence; Mismatched historical authentication versions for the same L1 block; Legitimate cache independent of the first Verifier’s enabled status | Do not trust the RPC report; historical codes/full slots are strictly bound to the actual StateRoot; the root cache only authenticates historical data, legitimate waiting can be cached, and protocol rollbacks can be revoked. V50/V52/V77/V78, EX07/09/12 |
| SC12 Assets/Reserves/Native Transfers | Standard ERC20/ETH/METIS support real Lock, Mint, Burn, Unlock, and Refund operations in both directions; features such as fee-on-transfer, rebase, and dangerous asset rejection; support for Adapter privilege issues, user allowances, insufficient reserves, and shared support across different mapping versions; permanent NativeTransfer actual deployment, multiple/identical calls, contract rejection/pre-funded balances, zero address/payment pool self, and outer rollback capabilities; dual-side same ID/version different configurations, METIS mimicking ERC20, L2ETH/Reserve hybrid usage; direct caller/spender mismatch, allowances approved for Adapter/implementation cannot be borrowed, Adapter's self-payment rejection. | Real 1:1 asset and supply, no free Mint/any withdrawal, no callback native bridge payment; asset agreement error remains false final state; real capital insufficient, no overdraft. V23/V48/V60/V61/V79, EX14/16 |
| SC13 Generic and Batch Security | Different source identities/Router or CREATE2, first-time and historical undeployed Caller, error codes, external allowance isolation, cross-entry callbacks, malicious returndata, insufficient layers for EIP-150, empty/commissioned Precompile/actual non-empty for EIP-7702, target REVERT/OOG/returning false, protocol error for subsequent items | Frozen execution gas at target CALL entry, ERC-20 first writes and updates with an empty or funded Amsterdam reservoir, actual CALL success status; during WAITING, no creation or consumption occurs, and the actual failure state can continue; protocol rollback leaves no residue, and the caller context is cleared; repeated items within the batch or multiple Range misalignments result in rejection. V22/V45/V47/V51, EX08–10/16 |
| SC14 Charging and Payment | Precise msg.value/expectedFeeVersion for both parties, rate callback snapshot, complete Envelope bytes, failed atomic operations, full Earn for three new terminal states, cumulative batch tail amounts, rotation and historical Owner, partial/full Claim, dedicated Mint rights, classification of actual fees and principal/old domain responsibilities, ETH/METIS funding segments; Even if ETH has zero supply, unearned fees/unsubclaimed claims cannot be considered settled; Funding supported across different versions is not counted twice. | True earnings are unique; Claim and Mint provide equal amounts; Two operation pools are independent, with no double counting of historical fees or refunds; Unchanging values and full CL/EL benefits are not duplicated. V21/V75/V79, DZ05/13, EX14/16 |
| SC15 Lifecycle and Refunds | Bootstrap E=G: Rejection; Actual Accepted-finalized: E>G; Preparation for both directions' targets; Error domain/version/unprepared; Pause without cancellation preparation; Closing during callback sending; Retirement during active delivery of target; Exclusive nonce/other assets continue; Lazy termination; Target not finalized/Generic/pause/TTL/insufficient balance fake refund; Real MPT rights/original liability/incorrect recipient/repeated paid; Actual payment failure; Double-chain MappingCommitment mismatch rejection; Old Token supply during planned closure of final redemption path; In transit, unearned/unclaimed fees; METIS CL rights; New Token cannot take over old supply; Cancellation only after equivalent continuation or full settlement; Hidden principal field; Error LockOrBurnType: Rejection | Only the real two-stage asset retirement creates a unique claim; the original real refund and paid atom have been successfully closed and no longer active; legal historical refunds/termination is not obscured by ordinary pauses. V23/V26/V48/V78/V79, EX12/14/16, DZ13 |
| SC16 Deployment / Hard Fork / Real Integration | Reproducible construction, complete address collision checks, genuine Genesis and code/Storage/Balance/Nonce/initialization, L1 Proxy independent upgrade permissions and historical layout, L2 H activation falls within the first NORMAL after CL-only, duplicate/incorrect code/candidate rollback, historical pending queue/old Caller/old root/credit/terminal state/paid protection, core genuine DA/ZK/Settlement, directional bridge establishment and complete bridge STF, independent client/Executor, maximum resources/Gas/bytecode, applicable legacy read-only startup; multiple hard forks are executed in the first NORMAL order and with one-time authentication upon the expiration of CL-only, compatible with previous predecessors/composite resources/old queues; verification of the trust boundary for the ability of L1 upgrade Owner to actually modify codes | True dual roots / full joint state transition, historical permissions and funds not reset, full proof matches actual code; all applicable Gate/SC/DZ/EX/V/P2P verification; deactivated due to missing requirements. V15/V26/V60/V68–V79/V81, DZ12/13, EX16, G-A–G-G (applicable to G-H) |
| SC17 Old Asset Bridge Migration (Legacy) | Input evidence showing the actual shutdown of old L1/L2 and the completion of all fund transfers and settlement; actual L1 ETH/ERC20/METIS migration, ownership/other domain isolation, and final status; true old chain State and l2state Genesis; unified Runtime/historical Layout/balance/allowance/supply/metadata for L2ETH, with old mint/burn not having rights; original address of Controller and actual source Layout (including shutdown upgrade fields); no bypass for old Messenger/Factory, fixed caller/active operations/one-time eligibility; original Code/Storage/Nonce/address preservation for old tokens, unregistered/forged tokens, rejection of incorrect underlying/CodeHash/MappingCommitment; actual allowance collection in Outbox, pre-stored balance, true supply/balance and rollback for Mint/Burn/Restore of L2ETH; native/WrappedMetis target status and true Reserve CL/EL rights for METIS; multi- representation/multi-version support without recalculation, support for ETH inventory, special access for external assets, activation only for redemption and insufficient funds; old asset continuity/last redemption protection; true complete STF/ZK; fresh deployment does not deploy Controller/does not depend on migration input | No import of old messages/old bridge fees, no creation of migration fund rights; complete actual legal liability, verified funds without duplication, invalidation of old bridge disposal authorization, retention of normal allowance for old tokens, unchanged normal permissions and certifications for the new bridge; input for independent old bridge closure/clearance and asset attribution verification upon acceptance; actual historical layout, State migration, and core startup are subject to G-H phased acceptance, with separate verification for SC17 initial state/asset portions; individual assets' actual migration/repayment is activated after passing G-F/G-G and existing §16 access control. V62–V67/V79, DZ05/13, EX14/16; T17/T18/T19/T24/T25, S13 |

The task force must also verify the worst-case scenario: the maximum valid ordinary transaction (including bridges/proofs), the budget for CALL/CL conversions across all independent systems, the incompressible DA record, the real historical verifier, and the maximum single Batch Settlement—all must have valid execution/proof paths. The maximum valid source messages must not have permanently no execution paths due to actual target gas caps, the initial caller deployment, MPT/IMT/Finality/proof bytes, EIP-150 forwarding, returns, or accounting costs. Unit mockups, code review, or two consistent implementations cannot replace actual evidence.
<a id="sc-e"></a>
## Appendix E. Materials to be Frozen for Implementation

For the implementation of freezing and evidence registration, this is not a business option to be selected. Initially, it is set to `PendingEvidence`; before empirical validation, do not fill in assumed addresses, Gas, Domain constants, or dependent versions. Each item includes actual network/instance, historical Profile, effective H/E (applicable to the L1 historical range), build identity, specification Schema, and positive and negative vectors.

| Material | Required machine specifications and evidence | Responsibility / SC |
| --- | --- | --- |
| S01 Building and Deployment | solc/Foundry/OZ/Optimizer/viaIR/EVM Version/Metadata; dependency lock; actual ABI, InitCode/Runtime, CodeHash, full address verification and DeploymentMatrix, real Owner/ProxyAdmin/initialization/Nonce/balance | T01/T02/T24; SC01/16 |
| S02 Permissions and History Layout | Direct caller of the Owner/Pauser/entity/system, fixed call address and selector, shared lock/active context, Proof Slot Descriptors and old/new Layout, historical proxy implementation account proof | T03/T05/T17/T18/T19G/T24; SC01/03/05/11/13/16 |
| S03 L2 Core | L1Origin K_origin/complete OriginIdentity index/ABI, Hub stable instance/requestId/opKind/original enqueue SchemaID/specification framing/sequence number/actual SLOTNUM, capacity/item/max prefix, EIP-7685 types/bytes/system Gas, Escrow result synchronization/actual funds and Gwei bit width, DA Meter association and system scope difference | T04–T10/T09D/T18D; SC02–05/16 |
| S04 Settlement | Manifest/PublicValues/AcceptedRecord/Publication/Opening Precise ABI/Domain/Word size/Resources, Actual BLOBHASH/Point evaluation, Complete real KZG binding and verification Gas/Maximum Batch | T14–T16; SC06/07/16, DA/ZK B02–B04/B06/B08 |
| S05 History/Verifier | EIP-4788 actual call/historical Fork/SSZ path/skipped slot/trustworthy starting point, specific procedures and routes for History/Finality, SP1/VK/Wrapper/trustworthy settings, actual Proof/long-term recovery and emergency deactivation; T21 operation evidence | T15/T16/T17F/T21; SC08/16, DA/ZK B04–B06 |
| S06 Bridge Codec/IMT | Envelope/Payload/SourceFee/AssetID/SourceDomain/SourceKey/MessageID/RootIdentity/Leaf/Empty Tree/Node Domain, K and count width, Complete Event, Single Leaf/RangeProof/Multi Root Multi Range ABI, Four-language Vector | T17/T18/T25; SC09/10/16 |
| S07 MPT/Certification Evidence | RLP/Trie, Actual Accounts, and Historical Implementations, Specification Slot, Existence, Anchor/Accepted/RootEvidence, Cache First Reference, Instance Close/Old Root/Eviction Recovery, Bounded Proof Resources | T17/T18/T17F/T25; SC10/11/15 |
| S08 Assets and Funds | Real Token/Complete MappingCommitment/Unique Category Identity/Adapter Read-Only Plan and Actual Disposition Caller/spender/Capital Support/Evidence of Historical Redemption Continuity or Settlement, NativeTransfer Factory/Salt/InitCode/Runtime/Applicable Fork, Multi-Version Shared Support, Real Supply and Payment Aspect, METIS Fixed Issuance Proof, RepresentationKind and Disposition Component Identity | T17/T18/T19/T24; SC12/14/15/16 (legacy, also SC17) |
| S09 Generic/Resources | Historical Factory/Caller InitCode and Source/Context/Address, EIP-150 layer-specific Gas envelope, EIP-7702/Cold/Cold/Cold/Return/Header, maximum valid message/Proof/transaction executability and code size | T19G/T17/T18; SC13/16 |
| S10 Fee/Lifecycle/Refund | expectedSourceDomain/expectedFeeVersion/Rate Allowed Domain/ServiceGasUnits/Quotation and Exact Payment, Earn/Claim Cumulative, Bootstrap/Preparation/Permanently Closed/Decommissioned/Commitment on Principal and Refund, Paid ABI, Slot, Proofs, and Actual Funds are mutually exclusive | T17/T18/T19/T18D/T25; SC14/15 |
| S11 Upgrade | L2 Hard Fork: Ordered pending application transitions, combined resources and one-time decision algorithms, code/state transitions and Witness, real geth/Rust/DA Profile segmentation, L1 old/new implementations and historical provability, accounts and permissions/funds/pending requests/Caller/root/credit all preserved | T02/T04/T15/T16/T24; SC01/16 |
| S12 Integration and Publishing | True Genesis/Settlement/bidirectional bridge, Go/TS SDK/Executor original text restoration and transactions, joint node installation, true and complete proof, maximum resources and independent audit/Gate, applicable legacy actual l2state output | Applies to all T/L; SC01–SC16 (legacy also includes SC17), V/DZ/EX/P2P/G |
| S13 Legacy Bridge Migration (Only for legacy) | §21.8 LegacyAssetMigrationManifest, evidence of actual shutdown/clearance completion and asset migration, historical compilation/dependencies/CodeHash/complete layout and actual old chain State, l2state target Genesis/dual roots, actual code and layout compatibility of L2ETH/Controller, access identity of old representation assets/external trust boundaries, RepresentationKind/MappingCommitment/asset disposition and redemption, actual initial support and all remaining responsibilities, SC17 actual Fork/integration/STF/ZK evidence | T17/T18/T19/T24/T25; SC17, G-H/G-F/G-G |

Freezing process: Determine required fields and resource relationships according to the specification → Actual contract/node/proof prototype → Generate verifiable ABI/Schema/Slot/Domain/Bytecode/Golden Vectors → Independent differential testing, negative/boundary/fault/maximum load and security audits → Approval of Activated Profile and deployment → Verify actual historical boundaries. Production upgrades are also protected and cannot be implicitly activated via modified documents.
<a id="sc-f"></a>
## Appendix F. Cross-Standard Interface and Work Package Mapping

### F.1 Existing Work Packages

| Work Package | This document contains the API interface. | Joint Entry Point |
| --- | --- | --- |
| T01/T02 | Engineering lock, Genesis/Deployment identities, Schema/Profile, and address matrix | §19–20, Appendix A/E; SC16 |
| T03 | Two Registers, Direct Permissions, Historical Roles/Native Handover API | §3.2–3.3/§4.1; SC01/03/05 |
| T04/T05/T06/T09 | Real EVM, Hub/Escrow, Treasury, System Calls/Native Funds, Hard Fork Conversion | §3–4/§19; SC02–05/16 |
| T10/T17F | Unified L1Anchor, True Parent Projection, EIP-4788 Historical Authority, Accepted Finality | §3.1/§6/§10; SC02/08/11 |
| T09D/T18D | True DA payout and independent withdrawal via DAFeeVault; direct access via Registry | §3.5/§4.4/§15.3; SC05 |
| T14/T15/T16 | Official Replay DA, full state proof, Settlement/KZG/Verifier, and real bridge extension | §5–7/§19.3; SC06–08/16 |
| T17 | E→M Real Solidity Root/Member Verification, Dispatcher, Compatible with L2ETH and Independent FeeLedger Code Deployment Core Function; Applicable to LegacyTokenController and Old Assets Mint/Restore | §8–15/§21; SC09–14 (legacy; also SC17) |
| T18 | M→E Outbox, checkpoint, public L1 execution and independent BridgeFeeVault; applicable to old ERC20 real authorization onboarding and Controller Burn | §8–12/§15–17/§21; SC09–12/14/15 (legacy; also SC17) |
| T19 | Actual asset reserves, repayment, fixed issuance, permanent decommissioning, and unique refunds; applicable old asset access/mapping, real migration support, and full existing repayment | §12–13/§17–18/§21; SC12/14/15 (legacy; also SC17) |
| T19G | GenericCaller/Factory, GasEnvelope, One-time execution and cross-entry protection | §11/§14; SC13 |
| T20/T21/T24 | Operations/resources/real HistoryRegistry registration and budget restoration, deployment, and auditing; T24 is also responsible for applicable legacy history construction/layout, migration artifacts, and actual Genesis cross-verification | §6/§19–21; SC08/16 (legacy, also SC17) |
| T25 | Real events/Envelope, root/member/refund proof interfaces, SDK, double-linked ordinary transactions/ reconciliation; applies to the old representation of asset's new bridge mapping and ordinary transaction structures | §8–18/§21; SC09–16, EX01–EX16 (legacy; also SC17) |

### F.2 Main Specification and Special Interfaces

| Source Document | Primary Dependence Clauses | This document interface |
| --- | --- | --- |
| Main V1.17.4 | §1.3/1.6/1.7; §3.3–3.13; §4/5 | CL/EL authority, real system contracts, Owner/native requests/real funds, DA, source, deployment hard fork (detailed in this article) |
| Main V1.17.4 | §5.5/5.6; §6; §7.4/7.6; §10–11 | Bidirectional bridge service, unique consumption/recovery/fees, specific Bootstrap versions, native/contract activation modes, and existing Gate; old chain State is set to Genesis input; settlement of old asset bridges, compatible layout, and special acceptance details are provided in §21 (legacy) |
| DA/ZK V2.0.6 | §3–7, §8–12, §15–17 | Realistic ordinary calldata – original Replay; Complete STF includes actual hard splits/system operations/enabled bridges; Realistic Blob/KZG/History; Continuous Accepted; Specific Finality; DZ acceptance |
| Executor V1.0.5 | §2–7, §8–11, §14–15 | Complete Envelope Events and Authentication: root/count, RootIdentity/MPT/RangeProof, Multiple Roots/Ranges, SDK/Normal Transactions/Actual Outcomes, Refund MPT and Claim; EX Acceptance |
| P2P V1.1.6 | §0.2, §5.5, §8.4/8.5, §9–10 | Normal rawtx and Proof calldata original bytes, independent History Witness, common Replay Import/CommonHead and authentication history reading; no core Relay ACL/privileged transactions or new Wire; applicable interfaces for V82–V91 |
| metis-l2state (only for legacy) | Main Specification §11, Approved Actual Migration Version and Deliverables | §19.2/§21: Compatible contract code and layout input, target Genesis/LegacyStateDispositionRef and real dual roots, METIS primitive/WrappedMetis; State transformation algorithms are not defined herein, S13/SC17/G-H |

`BuildExecutionTransactions` Uses the actual frozen ABI. Within the same authenticated CommonHead or target view, it verifies the application of L1Origin, root cache, execution address authorization, current business conditions, and real resources. M→E first prepares permanent available Tile/Envelope/RootRef/Accepted Finality evidence, which can be independently constructed by the client for authentication/execution as needed, without changing on-chain rights due to service offline. `BuildRefundProof` Direct target state MPT; `BuildUnsignedClaim` Only constructs legal Owner unsigned transactions. DA Tool/Executor reuse the off-chain TxManager/Signer without increasing on-chain permissions. P2P maintains real transaction propagation and cannot replace signed MPT/IMT bytes or bypass DA. Full/Archive Node provides authentication inputs via actual jointly installed history/fixed Hash queries. Snapshot/Receipt/FinalityTracker cannot replace the authoritative actual message-by-message Storage. Actual cross-language encoding, system calls, proofs, fees, and state changes all fall under executable acceptance. Legacy assets are executed via standard new bridge mapping and transaction paths; Executor does not follow old bridge indices, message proofs, or execution tasks. DA/ZK use the authenticated target Genesis to cover actual old Token/Controller execution.
## Reference specifications and engineering documents

- [Native Protocol Specification](../protocol/README.md) V1.17.4
- [DA and Proof Specification](../da-settlement/README.md) V2.0.6
- [Executor Specification](../executor/README.md) V1.0.5
- [P2P Specification](../network/README.md) V1.1.6
- [metis-l2state:Old Chain State Migration](https://github.com/metis-devops/metis-l2state)(legacy deployment input, actual approved version to be frozen)
- Old chain reference implementations: [Lib_PredeployAddresses](https://github.com/MetisProtocol/mvm/blob/develop/packages/contracts/contracts/libraries/constants/Lib_PredeployAddresses.sol), [OVM_ETH](https://github.com/MetisProtocol/mvm/blob/develop/packages/contracts/contracts/L2/predeploys/OVM_ETH.sol), [L2StandardERC20](https://github.com/MetisProtocol/mvm/blob/develop/packages/contracts/contracts/standards/L2StandardERC20.sol), [L2StandardBridge](https://github.com/MetisProtocol/mvm/blob/develop/packages/contracts/contracts/L2/messaging/L2StandardBridge.sol), [L1StandardBridge](https://github.com/MetisProtocol/mvm/blob/develop/packages/contracts/contracts/L1/messaging/L1StandardBridge.sol), [Old Bridge Token List](https://github.com/MetisProtocol/metis-bridge-resources/blob/master/metis-l2-token-list.json); these are only used as input for verifying S13 source code/assets lists and do not replace actual historical deployment records, frozen state information, or proof of asset transfer.
- Ethereum Historical Execution / Consensus Specification and main reference standards: EIP-150, EIP-1186, ERC-1967, EIP-4788, EIP-4844, EIP-4895, EIP-6780, EIP-7685, EIP-7702, EIP-7997; the actual applicable version and historical forks are subject to the approved Profile.

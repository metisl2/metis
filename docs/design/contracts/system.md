# Authorization, Predeploys, and Native Requests

[System Contract Specification](README.md) / [Design Audit Index](../README.md)

Verify the system caller, request source, and actual fund transfer.

Implementation entry: [contracts/contracts/shared/access](../../../contracts/contracts/shared/access) / [contracts/contracts/l2/requests](../../../contracts/contracts/l2/requests) / [contracts/contracts/l2/system](../../../contracts/contracts/l2/system). Development evidence: [M1 Single-Address Executor Genesis](../../plans/m1.md#single-address-executor-genesis) / [M4 Installed Height System Calls, Source, and Permissions](../../plans/m4.md#installed-system-calls-sources-and-permissions-at-the-height).

<a id="sc-0"></a>
## 0. Specification level, design boundaries, and implementation baseline

### 0.1 Specification Overview

This document is a special specification for Solidity implementation. The main specification defines the native consensus, the actual CL/EL joint state transition, economics, source, cross-chain asset responsibilities, and release access controls; the DA/ZK special specification defines Replay DA, History/State/DA Proof, full aggregation, and Settlement authentication relationships; the Executor special specification defines off-chain indexing, IMT/Tile/SDK, ordinary transaction scheduling, and operational recovery; the P2P special specification defines the propagation of ordinary transaction preimages and the common Replay Import. This document defines the physical boundaries, logical interfaces, Storage, direct call permissions, deterministic proof inputs, and implementation acceptance of the above rules, without establishing a separate state root, ultimate authority, network identity, native role, or fee rights.

`fresh-genesis` Independent initial state, not dependent on the old chain. `legacy-migrate` A State migration product inherited from the main specification §11 and [metis-l2state](https://github.com/metis-devops/metis-l2state); the closure of the old bridge, all fund transfers and withdrawals, and the migration of L1-associated assets are the responsibilities of the independent migration process. This document only specifies the target contracts for the new bridge to take over the settled assets, layout compatibility, real funds, and activation conditions, without implementing the settlement of the old bridge, processing of old protocol messages, or State conversion algorithms.

Inherits the levels of Protocol Invariant, Protocol Semantics, Implementation Baseline, Activated Profile, and Verification Evidence from the main specification §0.2. The interface names, Solidity logic structure, pseudocode, and address candidates used for implementation are not equivalent to frozen selectors, bytecode, precise bit width, or Storage Slot. Deployment, effective range, verification procedures, and historical field explanations are subject to the corresponding activated Profile. Machine rules involving native execution differences (including hard fork code installation) are included in both Protocol/Execution Profile and Rust STF, and are not implicitly activated through references in contract documents; cross-document verification is detailed in Appendix F.

### 0.2 Confirmed implementation baseline

| Field | Implementation Baseline |
| --- | --- |
| Solidity Project | Unified Foundry project; OpenZeppelin Contracts / Contracts Upgradeable (only applicable to L1 Proxy); fixed dependencies, reproducible builds; internal library, abstract contracts, shared cross-language vectors |
| L2 Predeploy | Directly install Runtime Code for fixed accounts; no proxy usage required; code updated at the native STF test boundaries for hard forks; regular Owners do not have permission to modify the code. |
| L1 Upgrade | The designated core physical contract adopts ERC-1967 Transparent Proxy; the business Owner and the upgraded Owner of ProxyAdmin are separated in authority; the external Owner implements governance independently, without developing a dedicated governance contract. |
| Immutable Deployment | Versioned Proof Verifier, Asset Adapter, Historical L1 CallerFactory, Dynamic GenericCaller, BridgedERC20, NativeTransfer; L2 Fixed Factory based on hard fork and retains historical derived capabilities |
| Permissions | Independent Ownable two-stage ownership transition; renunciation is prohibited; applicable to local Pauser only for suspension; minimum direct caller authentication; no general writable address Registry |
| Storage | For cross-chain authentication fields, explicitly define namespaces, slots, and versions; other internal states use a compatible Solidity layout; deployment and historical proof explanations are bound to the actual CodeHash. |
| Core System | L1Origin Single-portion Ring History, RequestHub Unique Mapping FIFO, DepositEscrow Real Trust and Refund Mechanism, Treasury and Operational Vault Real Balances, Independent DA / Executor Registry |
| L1 Settlement | The same physical contract preserves the official Publication minimum registration and continuous immutable acceptance; EIP-4844 KZG and complete aggregate Proof atomic acceptance; two independent authorization sets for operations |
| Historical Certifications | EIP-4788 + Solidity bounded SSZ Proof checkpoint registration; separate Accepted Finality Guest/Verifier and persistent AcceptedID cache; proof routing written into core implementation code |
| Bridge Data | Standard ABI Canonical Envelope; Independent Keccak domain; 32-level Epoch IMT, complete Envelope events, RootIdentity cache, strict Account/Storage MPT, continuous RangeProof (same algorithm with k=1), multi-Root/multi-Range ABI |
| Business Execution | E→M: Exclusive to current Operator; M→E: Public execution; Single permanent Outcome; Actual 1:1 delivery of assets; Generic: Independent CREATE2 Caller, sufficient Gas, zero value, true CALL success status; Shared entry lock |
| Costs and Lifecycle | Source rate snapshot, precise msg.value and expectedSourceDomain/expectedFeeVersion; E→M unified ledger ETH Wei Earn/Claim; M→E independent METIS Vault; bootstrap-first, target preparation; two-stage permanent decommissioning and true state proof refunds |
| Old Asset Bridge Continuity | Only for legacy migration; the old bridge must be closed first and all fund transfers must be settled; real L1 assets are moved to Escrow; L2ETH is compatible with the old layout; the original L2StandardBridge is installed at the same location with the LegacyTokenController; the old representation indicates Token Code/Storage/address remain unchanged; a unified mapping and settlement of the new bridge are implemented without introducing the old message protocol. |
| Acceptance | SC01–SC16; legacy: SC17; main specification T work package and G-A–G-G (legacy: G-H), in conjunction with V/DZ/EX/P2P; activation requires evidence from prototypes, real proofs, both chains’ states, and audits |

### 0.3 Authority and clear non-targeting

| Authoritative | Actual Status | Contract Responsibilities and Boundaries |
| --- | --- | --- |
| CL Native Consensus SMT | Native Validator/Sequencer, Parent Native Configuration, Bond/Reward/Bid, Jail/Slash/Exit, Custody, MaturityHeap/FIFO, Unique L1Anchor, L2 Outbox checkpoint | Solidity only provides genuine native request sources, fund escrow, and general source projections; it does not replicate native qualifications/economic ledgers |
| Metis EVM MPT | Actual Balance/Code/Storage, L1Origin, Registry, Hub, Escrow, Bridge Service/State/Refund, FeeLedger, Vault, Outbox | Only legitimate NORMAL conversions modify EL; full ZK covers all actually enabled services. |
| Ethereum History | Truly finalized Beacon/Execution history and historical contract storage | EIP-4788 and Authentication History/Accepted Proof; L2 services utilize the applied L1Origin |
| L1Settlement | Official Publication, the only accepted cursor and immutable historical accepted state | Settlement does not attest to its own finality. Spending actual L1 assets requires independent authentication that the specific Accepted record has finalized. |
| Source: Outbox | Actual locked capital/lock fees or destruction related to global nonce and Epoch IMT | Root authentication does not represent consumption, payment, or current mutable permissions |
| Executor/SDK/P2P/DA Archive | Off-chain indexing, preimage, authentication materials, Tiles, tasks, network and recovery | Only for auxiliary data retrieval and construction; no on-chain privileges, no new DA, Root, or Finality authority |

There is no guarantee of forced inclusion, uninterrupted Executor operation, asset exit after a permanent chain halt, or indefinite availability of historical materials; short-term operational failures and L1 source inheritance do not separately block legal NORMAL. Regular transactions (including E→M Proof calldata, refunds, governance and Claims) pay the actual Execution Gas and independent DA Fee. There are no bridge-specific system transactions, no DA exemption, no public timeout takeover, no automatic reimbursement, no timeout refunds or any governance sweep. The signed native history, fund responsibilities, message consumption and true finalization facts cannot be retroactively redefined.
<a id="sc-1"></a>
## 1. Dual-chain system contract architecture and physical deployment

### 1.1 Overall Call Hierarchy

```mermaid
flowchart TD
    E["Ethereum finalized history"] --> CL["Metis CL: authenticated L1Anchor"]
    CL --> O["L2 L1Origin: parent projection"]
    H1["L1BridgeHub: send / IMT"] --> ES["L1BridgeEscrow"]
    H1 -->|"Historical MPT + IMT"| D2["L2BridgeDispatcher"]
    O --> D2
    X["L2ExecutorRegistry"] --> D2
    D2 --> FL["L2FeeLedger"]
    FL --> ETH["L2ETH"]
    D2 --> A2["L2 Adapter / Reserve / Caller"]
    H2["L2Outbox: send / IMT"] -->|"EndBlock checkpoint"| CL
    D2 --> LC["LegacyTokenController (legacy only)"]
    H2 --> LC
    LC --> LT["LegacyStandardERC20 (existing)"]
    CL -->|"Complete Replay / ZK"| S["L1Settlement"]
    HR["L1HistoryRegistry: EIP-4788"] --> S
    HR --> F["L1AcceptedFinalityVerifier"]
    S --> F
    S --> D1["L1BridgeDispatcher"]
    F --> D1
    D1 --> ES
    D1 --> A1["L1 Adapter / Caller"]
    H2 --> BV["L2BridgeFeeVault"]
    DA["L2DARegistry"] --> BV
    DA --> DV["L2DAFeeVault"]
    HUB["L2RequestHub"] <-->|"request_data / sync"| CL
    HUB -->|"lock principal or fee"| DE["L2DepositEscrow"]
    T["L2Treasury"] -->|"deposit"| HUB
```

The cross-chain connections in the diagram indicate authentication facts and Proof input, but do not represent cross-chain synchronization of Solidity CALL. Both chains share a common business and proof library, but do not share physical storage or unified governance access. The actual address of each contract on L1 originates from the Deployment Manifest; the fixed address and code on L2 are installed via Genesis/hard fork verification. The LegacyTokenController and the existing LegacyStandardERC20 path are only used for `legacy-migrate`; New Bridge does not rely on the old Messenger. For the full physical matrix, see Appendix A; for access permissions, see Appendix B.

### 1.2 Security Levels and Upgrade Implementation

| Security Level | Physical Implementation Rules |
| --- | --- |
| P0: Protocol Consensus Trust Boundary | L1Origin, L2RequestHub, L1Settlement, HistoryRegistry, Accepted Finality, and Approved Verifier/Routing. Native Source, Request ordering, Official DA/Acceptance of Proof, and Root/Message Identity rules are activated only according to the checked protocol version. |
| P1: Funds and Irreversible Consumption | Two Source Bridges, Dispatcher, Escrow/Reserve, Asset Registry/Adapter, Factory, L2ETH/FeeLedger, Applicable LegacyTokenController, DepositEscrow, Treasury, DA/Executor Registry, Two Vaults. Protect all funds and historical claims, paid amounts, identities, and final state |
| P2: General non-privileged operation | Auxiliary functions that do not hold funds or alter trust boundaries; ordinary parameter management is limited to defined business domains. When co-located with the core system, it follows the highest level of protection. |
| P3: Immutable Auxiliary | NativeTransfer, historical GenericCaller, and other immutable/dynamic code; historical identities and derived capabilities can still be verified |

For L2 fixed P0/P1 physical implementation, the Runtime Code is directly used without any proxy slots or upgrade functions. In L1, the actual ProxyAdmin and Business Owner are separate from the core Proxy. Approved Verifier, Adapter, and other independent, immutable code do not use Proxy. The historical routing of Proof Verifier can only be changed during the corresponding core implementation upgrade. The protocol-level upgrade constraints for P0/P1 involve the publication and governance of trust boundaries, and the security description of any new code cannot be automatically proven by multiple signatures, Owner, or CodeHash. During L1 upgrade to Owner, the actual ProxyAdmin enables the ability to replace all implementation code (including potential change funds, verification, and historical state rules); business permission isolation does not equate to cryptographic constraints on this upgrade authority. The control capabilities and trust assumptions of L1 upgrade to Owner must be properly recorded; external governance can adopt multiple signatures/Timelock/DAO as it sees fit, and this document does not implement or specify its internal system.

### 1.3 Contract Dependencies and Call Constraints

Fixed L2 Predeploy dependencies use compile-time addresses; L1 dependencies utilize addresses bound to deployment or protected one-time initialization, with historical version routing explained via approved implementations and Profiles. Business asset mapping is registered and verified by respective Asset Registries; the applicable LegacyTokenController only represents registered legacy assets through fixed core call chains (§12/§21); Generic Caller is derived from historical SourceKey/CREATE2. The Contract Registry is a verifiable Deployment Manifest, not an arbitrary `setAddress` contract. There are no generic business entry points with arbitrary targets/selectors/DELEGATECALL; Transparent Proxy standard proxy distribution is an L1-specified deployment mechanism that does not grant arbitrary delegation capabilities to business parties.
<a id="sc-2"></a>
## 2. Public permissions, types, and cryptography Library

### 2.1 Permission Components

`MetisOwnable2Step` Utilizes the two-stage transfer semantics of the OpenZeppelin Ownable series and prohibits active renounce. The current non-zero Owner can nominate a non-zero `pendingOwner`, cancel the nomination, or replace it. Only the actually nominated address is valid, and the pendingOwner is cleared upon success. Permissions remain with the original Owner before acceptance; after acceptance, the next independent call reads the new Owner. The L1 Proxy implementation uses the applicable initializer and the Upgradeable base library; the Implementation locks the initialization, and the Proxy performs an atomic initialization during the first deployment. The L2 initializes through a real Genesis initial state/hard fork-checked conversion, without exposing the public initializer. The two-stage entity ownership follows the same rules; the effectiveness of native CL entities and historical nominations follow §4.

`MetisPausable` Only used within the scope defined for ordinary sending and delivery: The Owner can pause, recover, set, or cancel a Pauser (zero indicates no configuration); Pauser only pauses functionality. A normal pause modifier cannot be applied to legitimate refunds, permanent decommissioning, historical claims, operational withdrawals, or native requests. For specific lifecycle details, refer §16–17.

```solidity
// Logical interface/implementation pattern; actual source and ABI frozen by Profile.
abstract contract SystemCallable {
    address internal constant SYSTEM_ADDRESS =
        0xfffffffffffffffffffffffffffffffffffffffe;
    error UnauthorizedSystemCaller();
    modifier onlySystem() {
        if (msg.sender != SYSTEM_ADDRESS) revert UnauthorizedSystemCaller();
        _;
    }
}
```

System write entry is non-payable; the actual caller, target, selector, CodeHash, and system resources are jointly constrained by native rules. The standard authentication check directly uses `msg.sender`, without utilizing `tx.origin`, remote self-identification, PeerID, or external signer to replace the actual calling identity. The contract itself can serve as the authorization entity, and its internal management is determined by the contract. The business entry should fix the current authorization and parameters that need to be frozen before the first external callback, and the message-by-message business check still references the current actual Storage.

### 2.2 Reentry Protection and Failure Boundaries

The independent ReentrancyGuard for a single contract is used for independent fund entry points such as Vault/Treasury/Claim. The shared sending/execution lock and active business context shared by multiple contracts are described in §11–14 and §17; this does not add an independent global LockRegistry. V1 uses a conventional Storage lock. For exit, errors, and outer rollbacks, the lock and context must be recovered; the valid identity that can return the previous message without being in an inactive state is preserved. A failed external call cannot be converted into a false fund delivery via a catch block; only the failure bit of a genuine Generic target CALL can be captured as the specification business terminal state.

### 2.3 Shared Components and Encoding

Adhere to the unified Hash Policy per Main Specification §9.3.1: Metis custom ABIs for commitments/identities and bridge trees use Solidity `keccak256`, while standard SSZ (including Beacon history authentication) retains SHA-256 Merkleization; Ethereum EIP-4844/KZG/EIP-7685/MPT/CREATE2, etc., follow real-world historical standards, ensuring that internal hashes in the system are constrained by approved Verifiers. Contracts must not replace external protocol algorithms with generic hashes.

| Component | Input and Responsibilities | Constraints |
| --- | --- | --- |
| `BridgeTypes` / `BridgeCodecLib` | Standard types such as Envelope, SourceDomain, Mapping, RootIdentity, Proof, and Refund | Standard ABI; check enum/bit width, offset, boundaries, length, trailing bytes, and specification reencoding consistency |
| `BridgeHashLib` | SourceDomain/SourceKey/AssetID/MessageID/Leaf/RootIdentity/Commitment | Independent Keccak Domain; self-derived IDs are not accepted |
| `EpochIMTLib` / `RangeProofLib` | Real incremental Append, fixed 32-layer root and consecutive leaf proof | Maintain left-right order, explicit empty auxiliary nodes, fully consumed |
| `RLPReaderLib` / `MPTProofLib` | Ethereum Accounts and Storage Presence/Non-presence Proof | Historical standard RLP/Trie, strict encoding and complete authentication path |
| `SSZProofLib` | Beacon Header/State/Checkpoint Bounded Branch | SHA-256, actual history Schema/gindex, not native Consensus SMT |
| `KZGOpeningLib` | EIP-4844 Point Evaluation Native Pre-compilation | Fixed input/output check, bound to OpeningDigest, does not independently determine the equivalence of DA data |
| `SettlementHashLib` | BatchID, Blob Root, OpeningDigest, AcceptedID | Keccak-256 + independent domain; strictly encoded according to Manifest/PublicValues specifications, following DA/ZK standards |
| `HistoryHashLib` | CheckpointID and other Metis custom historical identity attributes | Keccak-256 + independent domain; shares a standardized ABI per DA/ZK §10, does not replace the standard Beacon SSZ proof |
| `GasEnvelopeLib` | History: Under fork, layer-by-layer sufficient resources are called. | Do not use ServiceGasUnits or simulation instead of actual inspection |
| `AssetTransferLib` | SafeERC20, true balance difference, standard native payment | Real 1:1, restricted access; funds cannot be used independently |

Library defaults to `internal`; it does not form an independent replaceable contract identity or hold business authority. The actual runtime code size, deployment costs, and worst-case call resources must be verified; if they exceed the applicable Fork constraints, the protected physical partitioning must be re-evaluated and frozen, without bypassing any external dependencies. All dynamic commitment fields use unambiguous specifications; `abi.encode`. Fixed-length node concatenation and upstream protocol encoding follow their respective specifications. Native SSZ/SMT, Ethereum Beacon SSZ, Ethereum RLP/MPT, KZG, and bridge Keccak IMT remain independent. Solidity, Go, Rust, and TypeScript share a common specification vector.
<a id="sc-3"></a>
## 3. L2 Core System Contract

### 3.1 L1Origin (P0)

Responsibilities: Save the unique general EL projection of the verified parent L1Anchor created by CL. It does not store specific assets or messages, nor does it save DA cost fields, Bridge Root/Count, or the second most recent Anchor. The actual source and costs are still verified by CL/History Profile (main specification §1.6, §3.13).

```solidity
struct Origin {
    uint64 blockNumber;
    uint64 timestamp;
    bytes32 blockHash;
    bytes32 stateRoot;
    bytes32 ethereumNetworkIdentity;
    bytes32 authenticationVersion;
}
// logical storage
uint64 latestSequence;
uint64 recordCount;
mapping(uint256 => Origin) records;
mapping(bytes32 => uint256) recordIndexes; // OriginIdentity -> encoded slot reference
```

Based on actual usage frequency, the circular position is advanced. The capacity `CAPACITY = 16` includes latest, independent of Outbox K, wall clock, and the number of consecutive L1 blocks. The Genesis installation maintains the same initial projection and index/valid count as the actual projection. `OriginIdentity = Keccak256(abi.encode(DOMAIN_L1_ORIGIN, ethereumNetworkIdentity, authenticationVersion, blockNumber, blockHash, stateRoot, timestamp))`: DOMAIN_L1_ORIGIN is the bytes32 ASCII label `METIS_L1_ORIGIN` padded with trailing zeros. All fields participate in authentication. The version is the actual projection authentication Schema/Profile identity, not the caller's self-report. The index uses the complete OriginIdentity (with clear existence and slot 0 encoding). Different authentication versions can record in the same L1 block. Before coverage, only the index pointing to the evicted position and the complete old identity are deleted. If the same identity re-enters the circular history, the latest position is used as the index, and the old position cannot delete a new index that remains valid. The latest pointer dereferencing records are unique, without creating a complete copy. Historical queries locate by OriginIdentity and recalculate the complete identity in the slots; if the eviction/absence/misleading field or hash indicates a clear failure, no zero root/latest root fallback is returned. Capacity, position, and count use validated integers, without re-winding. `K_origin`: The authentication version and record encoding are frozen by the validated Profile. After upgrading, if the new projection identity changes like the Anchor, it is applied normally once.

| Entry (Logic) | Permissions and Results |
| --- | --- |
| `setOrigin(Origin)` | onlySystem; parent projection under inspection; applied only to actual changes as specified; no external callbacks |
| `latest()` | Publicly available true records |
| `getOrigin(originIdentity)` | Public, strictly verified identity verification |
| `getStateRoot(originIdentity)` | Easy to read the same valid record; error is the same. |

```text
NORMAL BeginBlock:
    projection = ProjectL1Origin(parentCL.L1Anchor)
    verify current EL mirror is a legal historical projection
    if latest != projection: SystemCall(setOrigin, projection)
    else: zero calls, zero writes, zero history movement
    // all user tx read this applied projection
NORMAL stage 8: publish verified candidate L1Anchor in successorCL only
CL-only result: inherit parent L1Anchor and applied EL projection; no EL call/write
    // other permitted CL-only state transitions still apply
```

Complete comparison of project identities and versions, not just Number/Root. The new candidate Anchor will first show the actual NORMAL status; Executor does not use the unapplied CL Anchor in advance. There are no Ownable or general update entry points. Invalid candidates due to missing code, incorrect CodeHash, failed deterministic setter, or excessive system resources; invalid cases/local failures are classified according to native rules. Regular dApps perform self-verification of MPT, historical accounts/layouts, validity, and anti-replay mechanisms. SC02, SC11; T09/T10/T17F, V44/V52/V76, EX07.

### 3.2 L2DARegistry (P1)

Independent `MetisOwnable2Step`, only `owner/pendingOwner`; Genesis is a valid non-zero DA Owner. Zero pending indicates no pending nominations. There is no DAEntityId, ActiveDA, working account, Bond, or historical private claims. The two operating Vaults can be queried directly by their current owner. The DA Owner does not transfer, update L1 DA/Prover authorizations, change Executor claims, nor grants Mint, rate management, or code modification rights. SC01/05, T03/T18D.

### 3.3 L2ExecutorRegistry (P1)

The registry follows the two-step ownership transfer mechanism used by BusinessOwner. `executor()` returns the unique E→M authorization address. It can only be called by the current owner. `setExecutor(address)`; the replacement takes effect immediately, and the cancellation is done by passing zero. For events, `ExecutorChanged(previousExecutor,newExecutor)` records the changes. The Dispatcher authenticates based on the actual caller at the entry point, and the Owner manages the current authorization and all pending ETH after accepting the transfer. SC05/13/14; T03/T17, V13/V21/V75.

### 3.4 L2Treasury (P1)

True `address(this).balance` is usable funds, and the balance ledger is not replicated. The standard BaseFeePart increases the Treasury by transaction, and this is visible in subsequent transactions; the parent PendingTreasuryPenalty is fully recorded in full by CL Custody during the first legal NORMAL BeginBlock, without any callback, ordinary events, or EIP-4895; see §4.4 for details. External transfers also represent true fiscal balances, and no native credit is generated based on them.

| Entry | Permissions and Actions |
| --- | --- |
| `withdraw(recipient, amountWei)` | Owner; positive number and not exceeding the actual balance, recipient is non-zero and not the same, normal security value CALL, successful and event atomic |
| `fundRewardPool(amountGwei)` | Owner; a positive integer Gwei is converted to Wei within a bounded range, the actual value uses the fixed RequestHub public deposit entry, and the refund address is fixed as Treasury |
| `availableBalance()` / `receive()` | Public; Real balance inquiry and actual refunds for normal deposits/refusals of capital contributions |

Both funding distribution entry points share re-entry protection, and arbitrary targets, call data, any CL credits, or usage from other pools are not allowed. Failure/rollback operations do not incur fees. Only when the RewardPool is injected with CL will native equity be formed; no additional financial management rights or refund rights are granted. SC04/05, T05/T09/T09D.

### 3.5 L2DAFeeVault / L2BridgeFeeVault (P1)

For the same abstract Vault implementation, there are independent physical addresses and actual balances. No independent Owner Storage exists; the entry point directly queries the fixed `L2DARegistry.owner()`, without relying on the Executor Registry. DAFeeVault belongs to the core DA, while BridgeFeeVault is enabled during the M→E process; no service is provided until it is activated. The DA fee is deducted directly into the pool, and the M→E service fee is transferred from the original transaction to the appropriate account. Both are isolated from the principal amount, FeeLedger, Treasury, and Consensus Custody.

```text
withdraw(recipient, amountWei):
    enter independent vault guard
    require feature enabled and applicable safety checks
    daOwner = L2DARegistry.owner()
    require msg.sender == daOwner
    require 0 < amountWei <= actual balance
    require recipient != zero and recipient != this
    ordinary value CALL; require success
    emit actual Withdrawal; exit guard
```

`availableBalance()` Returns the actual balance. Voluntary/forced transfers do not constitute additional income claims; the input captures the current Owner, recipient, and amount, and the callback process only affects the next independent entry point. Regular bridges are suspended without blocking withdrawals; already actually collected DA fees (including current legal transaction pre-withdrawals) can be used without waiting for L1 confirmation, and without going through Hub/Gwei FIFO/NativeTransfer. The current Owner can withdraw all balances, and must maintain budget continuity on their own; there are no private historical DA claims, automatic distribution, reimbursement, currency conversion, or recovery permissions based on actual Ethereum costs. SC05/14, T09D/T18D/T18, V28–V34/V40–V43/V75.
<a id="sc-4"></a>
## 4. Native requests, fund custody, and system calls

### 4.1 L2RequestHub (P0)

The Hub is the only entry point for ordered requests from EL→CL, holding its own Owner/pendingOwner, unique global request sequence number, and real queue; it does not store the second authoritative copy of ValidatorConfig, SequencerIdentity/Owner, Bond, RewardPool, rewards, discipline, or CL consumption results. The native query is provided by the node authentication RPC. The management entry point performs direct Owner authentication; entity permissions, economics, PoP, acceptance, and historical benefit checks dependent on CL are executed by CL in accordance with sections 5.2 and 4 of the main specification. The success of the source transaction only indicates successful queuing.

```solidity
uint64 exported;  // last sequence exported
uint64 allocated; // last sequence assigned
mapping(uint64 sequence => bytes) private queue;
```

Pending requests occupy `(exported, allocated]`. Both counters start at zero. The first assigned sequence is one. The queue holds up to 128 requests awaiting export. The system exports up to 16 at each NORMAL EndBlock. During enqueueing, check the hard capacity of each item and the total capacity of the queue, as well as the standard type/length/required fields. At capacity, transactions that enqueue a request revert atomically. EndBlock exports the oldest consecutive prefix in sequence order. Storage holding consumed preimages is deleted from the queue, without moving the remaining elements; The canonical history can be derived from source transactions, real EIP-7685 outputs, Replay DA, and archive restores. The status deletion only applies to candidates that have been actually exported, consumed in CL order, and jointly committed. It does not remove pending deposits and historical anti-duplication facts.

The hard fork does not change the identity of the same Hub instance or the global sequence number. Historical backlog items retain the SchemaID, complete original bytes, and actual authorization identity at the time they were queued; dequeuing uses the bounded versioning framing defined by the current Profile (with item-level version identifiers and original bytes). CL/Rust decodes according to the original Schema/historical entry semantics, and then processes them in the order defined by the native rules of consumption H. There is no possibility of re-encoding old preimages according to the current ABI, re-authenticating with the current Hub Owner, skipping old items, or downgrading them to REJECTED for dequeuing. The historical decoder, mapping of valid request fields, the original requestId/sequence number of Escrow, and the result synchronization interface must be available; if all pending historical items can be fully exported and consumed according to the new budget before the upgrade, otherwise activation is blocked. Only the outer framing can change with the Profile adjustment; the actual EndBlock export, EIP-7685 commitment, and CL consumption bytes remain consistent.

#### 4.1.1 Typed Request Entry

| Logical Entry | True Source and Authentication | Key Points for CL Acceptance |
| --- | --- | --- |
| `appointValidator(beneficiary, keyID, refund, tip)` | Hub Owner, Full Configuration Group | Queues a nonzero KeyID and beneficiary. A change of key requires two-stage activation. |
| `setParameters(uint64 family, uint64[5] values)` | Hub Owner, atomic parameter set | Valid groups update the successor configuration in request order. The final accepted values apply at H+1. |
| `authorizeSequencer(index, approved)` / `restoreSequencer(index)` | Hub Owner | Real entities and disciplinary conditions; Jail/Slash that cannot be released cannot be removed, and exit from revival is not possible |
| `createSequencer(...)` | Hub consumes the caller’s one-time authorization and locks the Bond and Tip in Escrow and pays the DA Vault | Only after success will the CL permanent SequencerIndex be allocated; initial Permission = true |
| `deposit(TopUp, index, refund)` | Hub records the paying caller and consensus enqueue height H and locks the principal in Escrow | The parent state entity exists and is labeled `creationHeight < enqueuedHeight <= H`; it is not EXITING/EXITED; there are no personal investment claims from third parties |
| `setSequencerKey(index, keyID, refund, tip)` / `configurePayout(index, recipient)` | Record the actual caller | Consumption H Freeze Owner, Temporary State Order, and Legal New Configuration |
| `nominateOwner(entity, nominee)` / `acceptOwner(entity, nomination)` | Record the actual caller and the required nomination request number. | Parent state: Owner/pendingOwner and order restrictions; new nominations cannot be accepted by H, and old acceptances are rejected after cancellation/removal |
| `request` with `Exit` or `WithdrawPrincipal` | Record the actual caller, entity, amountGwei, and recipient. | Legal Owner/Balance/Exit Conditions; Time for Principal Reserve and Freezing; Jail/Revocation of Rights Does Not Automatically Cancel Principal Rights |
| `request` with `ClaimReward` or `ClaimBid` | Record the true history: earningBeneficiary caller, amountGwei, recipient | Only the historical beneficiary may reserve its unclaimed earnings. |
| `deposit(FundRewards, 0, refund)` | Hub records the paying caller and locks the contribution in Escrow | After acceptance, it cannot be revoked, and no governance rights exist; no compensation for parent pool rewards is provided for this H recharge. |
| `dequeue()` | onlySystem; Unique EndBlock Export | Full prefix and authentic canonical bytes; native inspected consumption |

The payer calls the Hub with the actual value and fixed refund recipient. The Hub validates the business fields, records the actual caller and consensus enqueue height H, assigns the sequence and forwards the principal and any Tip to the fixed Escrow. KeyReveal submissions pay the fixed DA fee to the DA Vault. A failure to lock funds or pay the Vault reverts the request, sequence assignment and any creation authorization consumed by the call. The Hub reads H from the execution environment’s `SLOTNUM`.

Each request is bound to the identity of a network/stable Hub instance, the original enqueued RequestSchemaID (including historical entry semantics), a global sequence, opKind, the actual caller, the source enqueued H, and applicable business fields; `requestId` is deterministically derived from the domain, Hub identity, and sequence, without referencing any currently unknown BlockHash. Only typed business entries are provided; no `enqueue(bytes)`, reordering, or forced dequeueing operations are exposed. Enqueued events and sequence numbers can be recorded for verification, but they do not replace the actual queue. Requests with incorrect formats are rejected at the source call; requests with valid formats but insufficient CL conditions are marked as REJECTED, occupying slots and terminating without rolling back any submitted source transactions or fees. Valid management requests are authenticated by the Hub Owner at the time of actual enqueueing, and cannot be revoked retroactively by a new Owner at the time of consumption; for native role requests, the role and sequence status are temporarily frozen by the consuming H. Once the Owner accepts takeover, the previous Owner no longer authorizes subsequent self-management for the same H, and the new Owner can only authorize from the next H; historical earnings remain independent. Global consumed sequence numbers, historical authorizations, and standardized acceptance results are authoritative based on the native status/authorization history, and the Hub does not permanently maintain a mirror of ordinary management request results. SC03, T05/T06/T09/T03; V13/V35/V37–V39/V74.

### 4.2 L2DepositEscrow (P1)

Escrow holds principal for initial bonds, top-ups and reward-pool funding and holds KeyReveal Tips separately. Only the fixed Hub can lock funds. Escrow checks each record’s sequence, payer, fixed refund address, exact payment and initial Missing status using its own state. Principal is a positive `uint64` number of Gwei. A creation locks its principal and Tip under the same sequence, with independent status transitions. Each Pending or Refundable record contributes its full Wei value to outstanding liability. The Escrow balance must cover this liability, including before any system resolution or refund.

```solidity
enum Status { Missing, Pending, Accepted, Refundable, Refunded }
struct Deposit {
    address payer;
    address refund;
    uint64 amount; // Gwei
    Status status;
}
mapping(uint64 sequence => Deposit) public deposits;
```

```mermaid
flowchart TD
    A["real msg.value, exact Gwei"] --> B["Hub enqueue + Escrow lock: Pending"]
    B --> C["EndBlock actual prefix / CL validation"]
    C -->|"accepted"| D["CL credit + resolve Accepted + real SubBalance"]
    C -->|"rejected"| R["no CL credit; resolve Refundable, real balance retained"]
    R --> F["public claimRefund(sequence) → frozen refundRecipient"]
    F --> G["Refunded: payment + status atomic"]
```

| Entry | Permissions and Actions |
| --- | --- |
| `lockDeposit(sequence, payer, refund, amountGwei)` | Fixed Hub. Locks exactly the principal in Wei. |
| `lockKeyRevealTip(sequence, payer, refund, tip)` | Fixed Hub. Locks exactly the specified Tip in Wei, including a zero Tip. |
| `resolve(sequence, payer, refund, amount, accepted)` | onlySystem. Matches the pending record's payer, refund recipient and amount. Marks it Accepted or Refundable without a transfer, queue entry or callback. |
| `claimRefund(sequence)` | Anyone may trigger a Refundable deposit's fixed-recipient payment. On success the status is Refunded. |
| `deposits(sequence)` | Publicly read the corresponding actual state |

Stage 6 CL initially records `Custody += amountGwei` and increases the corresponding Bond/Pool by the same amount; in Stage 7, the system resolves each deposit against its exact recorded terms. After an Accepted resolution, the STF verifies sufficient escrow balance and executes `StateDB.SubBalance(Escrow, amountGwei * 10^9)` without a second native credit. Rejected requests incur no deduction or credit, with the principal and sole refund right retained; refunds use a standard security value CALL, and failures result in the Escrow status remaining Refundable. Pending/Accepted statuses do not allow refunds, while Refunded statuses are not reused. Forced/unintended transfers do not create principal records and cannot be used to conceal actual custody gaps. There are no withdrawals, sweeps, or Mint/Burn operations; all state transitions and rollbacks are authenticated by joint CL/EL Commit. SC04; T05/T06/T09, V10–V12/V37.

The initial Hub ABI encodes the fields as top-level parameters. The current Hub ABI encodes one static tuple. Both items are 512 bytes with the same field order and distinct bytes32 schema tags, `METIS_REQUEST_INITIAL` and `METIS_REQUEST_KEY_REVEAL`, padded with trailing zeros. In order, the fields are `schema:bytes32`, `instance:bytes32`, `sequence:uint64`, `kind:uint8`, `entity:uint64`, `applicant:address`, `recipient:address`, `gweiAmount:uint64`, `enqueuedHeight:uint64`, `values:uint64[5]`, `beneficiary:address` and `keyID:bytes32`. The request kind ordinal follows [Request.sol](../../../contracts/contracts/l2/requests/Request.sol). Go and Rust verify the schema against the enqueue-height schedule and check canonical item bytes. A nonempty `dequeue()` return is emitted under EIP-7685 type `0x70` as ABI `bytes[]`. An empty export omits this family.

```text
RequestID = Keccak256(padRight32("METIS_HUB_REQUEST") ||
                      NetworkInstanceID[32] || HubAddress[20] || LE64(sequence))
```

The Hub address and sequence are concatenated at their native widths. Only the domain label is padded. See the [Go encoder](../../../protocol/request.go) and [Rust encoder](../../../crates/protocol/src/hub.rs).

The Hub accepts a nonzero native consensus `KeyID` in `appointValidator(address,bytes32,address,uint256)`, `setSequencerKey(uint64,bytes32,address,uint256)` and `createSequencer(address,address,bytes32,uint64,uint256)`. Rotation and appointment pay the exact DA fee plus Tip with the actual payer and a caller-supplied nonzero refund address. The Tip record fixes that address at enqueue. The exported Appointment recipient stays the reward beneficiary, and the exported Rotation recipient stays zero. Each exported request has 16 static ABI words. When a NORMAL exports the request within the bounded prefix, it advances the Hub frontier. An appointment retaining the current working Validator KeyID updates the beneficiary immediately. Requests for new bindings enter PendingKey. A creation deposit remains in escrow. The new public key and its proof travel off-chain to a Sequencer. A subsequent NORMAL includes them in the candidate and the execution header commits to their EIP-7685 family. [Two-stage key activation](../protocol/governance.md#two-stage-key-activation)

The creation applicant sends the positive whole-Gwei Bond plus the current Hub KeyReveal DA fee and explicit Tip in Wei. The Hub Owner sets the fixed DA fee using `setKeyRevealDAFee(uint256)`. Rotation and appointment send the fee plus tip. Payment must be exact. The Hub pays the DA fee directly to the DA Vault and emits `KeyRevealFeeSubmitted` with sequence, payer, refund address, DA fee and Tip after funding succeeds. The Escrow stores each Tip and fixed refund address independently of the Bond and tracks outstanding Wei liability. Third parties may add a positive Tip in PendingAdmission or PendingReveal. The original fixed refund address receives any refund of sponsored Tips. Admit advances the Tip state. The system resolver returns the actual Tip payout for Settle and zero for every other action. Reject and RefundTip record the refundable Tip. Any caller may claim it for the fixed recipient. An unsuccessful transfer restores the claim. [ABI and storage layout](../../../spec/state/key-reveal.json)


### 4.3 Native Withdrawal and Revenue Payment Boundaries

Solidity Hub only sends requests; the actual principal, yields, reserves, maturity dates, and payments are all verified by CL SMT. Main specifications §4.6–4.7: The principal must be a positive integer in Gwei. Upon acceptance, ActiveBond transitions to Pending, with the amount/recipient frozen and `matureAt = T_exec + frozenWithdrawalDelay`. Entries are queued based on the maximum maturity prefix of the parent Heap ordered by `(matureAt, acceptanceSequence)`. Yields are reserved from the unreserved earnings of an individual’s historical claims, with no principal waiting period. In Phase 5, newly earned yields can be legally reserved in Phase 6. Parent maturity prefixes in Phase 5 precede new requests in Phase 6, following a unified FIFO order. Only subsequent actual NORMAL parent FIFO prefixes undergo payment via the standard EIP-4895, deducting the original debt and Custody fees at the time of payment to advance the true Withdrawal index; NON-NORMAL cases do not advance the index. Principal/yields must be in strict Gwei units. Gas Priority Fee, operational Vault costs, and E→M ETH Wei Claims are not included in this FIFO queue. Solidity mirror staking, using ordinary CALLs instead of native withdrawals, or additional AddBalance operations for repayment are prohibited.

### 4.4 Native NORMAL Eight-Stage and System Entry

| Stage | System/Contract Interaction and State Boundaries |
| --- | --- |
| 1. Freeze | Freeze parent native configuration, L1Anchor/DA prices, identity, parent RewardPool/FIFO, Bid, T_exec, transactions, etc.; isolate workCL/workEL, combined qualification conversion |
| 2. BeginBlock + Tx | Apply due EL hard-fork transitions, run standard pre-block processing, settle parent penalties into Treasury and conditionally apply the parent L1Origin. Authenticate the Escrow runtime before processing ordinary transactions with their DA fee and BaseFeePart. |
| 3. Withdrawals | Standard EIP-4895 parent FIFO paid-in and CL debt deduction |
| 4. EndBlock export | Export the bounded consecutive Hub prefix, the applicable L2Outbox checkpoint and the candidate's ordered KeyReveal commitments alongside standard execution requests. |
| 5. Economics + Maturity | Winning mark deduction, parent pool fixed rewards, parent Heap mature prefix entry, combined FIFO |
| 6. Consume | Expire due parent requests, activate authenticated reveals, then consume the new Hub prefix in sequence. Verify the Outbox checkpoint and derive the successor native state. |
| 7. SyncFunds | Resolve deposits and debit accepted Bond or Pool principal. Apply the ordered KeyReveal fee resolutions. Admit advances the Tip state. Settle transfers the Tip to the current Coinbase. Refundable Tips remain in the Escrow for the fixed recipient. |
| 8. Publish + FinalizeCandidate | Release the verified new L1Anchor to the subsequent CL, verify actual parent EL projection, funding, and all root/commitments; only candidates, waiting for real results for a joint commit. |

| System Entry | Goal/Permissions | Actual results |
| --- | --- | --- |
| `setOrigin` | L1Origin / SYSTEM_ADDRESS | Only one change is written for projection |
| `dequeue()` | L2RequestHub / SYSTEM_ADDRESS | Truly bounded dequeue and return the normalized request |
| `executionCheckpoint()` | L2Outbox / public read-only query | `(bytes32 sourceDomain, bytes32 root, uint64 globalCount)` |
| `resolve(uint64,address,address,uint64,bool)` | L2DepositEscrow / SYSTEM_ADDRESS | Real result synchronization, no secondary export |
| `resolveKeyRevealFee(uint64,uint8)` | L2DepositEscrow / SYSTEM_ADDRESS | Apply Admit, Settle, Reject or RefundTip in the order derived by CL. Return the Wei for native payout or record the amount claimable by the fixed recipient. |

System: CALL is fixed to directly use CALLER/ORIGIN=SYSTEM_ADDRESS and CALLVALUE/GASPRICE=0, adopting the current block environment; each independent transaction has its own scope for initializing/ending access sets, transient storage, refunds, call identities, etc., without merely resetting the TxContext. Target/selector/real CodeHash, dedicated Gas/bytes/amount/status/provingment budgets are frozen. Ordinary transactions have no right to forge system identities; native balance transfers do not use the system caller as a fund address. Standard upstream system operations inherit independently from historical Forks; the entry point of the inspected system does not consume ordinary tx Gas, has no ordinary Receipt, and does not accept DA. Even after using up all execution Gas, the maximum legal system prefix can still be processed. When Outbox is enabled, a real checkpoint is output every NORMAL (even during suspension/no new messages); when not enabled, it is explicitly absent. Metis exports the Hub prefix, Outbox checkpoint and KeyReveal commitments as distinct EIP-7685 families. Outbox has its own message count. The standard request envelope, ascending type order, omission of empty families and requests_hash rules apply. The EndBlock call of the controlled Generic Profile is fixed to Outbox `executionCheckpoint()`, returning the specification ABI `(bytes32 sourceDomain, bytes32 root, uint64 globalCount)`. Disabling returns results in all zeros and the request is omitted; when enabled, it is encoded in the type `0x71` with the above three characters in sequence, after `0x70` of the Hub and before `0x72` of KeyReveal. See [Message ABI and Hash Domain](messages.md#sc-8).

```text
actual EndBlock request_data == committed EIP-7685 request_data
                             == actual CL consumed bytes
```

Treasury fines and BaseFee, DA withholding, CL principal deductions, standard EIP-4895 uses the actual native state transition without being encapsulated into Solidity deposit/mint. DA Fee is independently deducted into DAFeeVault based on the native configuration of the parent L1Anchor and the current H. For legal transactions, REVERT/OOG still incur standard execution fees and DA; for non-trading system operations, illegal or unselected candidates do not incur deductions. There is no DA signature fee cap, and DA is waived during L1 releases due to bridge calldata. The consensus-specific blocks do not call the above system entries or modify EL. Errors/overlimit outputs, misordering, mismatched real deductions, duplicate consumption, missing required code or deterministic system failures reject candidates; local missing credentials/IO/resource failures cannot be automatically attributed. SC02–05/16, T04/T09/T09D/T15, V03/V30/V33–V39/V52/V75.

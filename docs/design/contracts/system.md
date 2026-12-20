# Authorization, Predeploys, and Native Requests

[System Contract Specification](README.md) / [Design Audit Index](../README.md)

Verify the system caller, request source, and actual fund transfer.

Implementation entry: [contracts/contracts/shared/access](../../../contracts/contracts/shared/access) / [contracts/contracts/l2/requests](../../../contracts/contracts/l2/requests) / [contracts/contracts/l2/system](../../../contracts/contracts/l2/system). Development evidence: [M1 Fee Ledger Ownership at Genesis](../../plans/m1.md#fee-ledger-ownership-at-genesis) / [M4 Installed Height System Calls, Source, and Permissions](../../plans/m4.md#installed-system-calls-sources-and-permissions-at-the-height).

<a id="sc-0"></a>
## 0. Specification level, design boundaries, and implementation baseline

### 0.1 Specification Overview

This document is a special specification for Solidity implementation. The main specification defines the native consensus, the actual CL/EL joint state transition, economics, source, cross-chain asset responsibilities, and release access controls; the DA/ZK special specification defines Replay DA, History/State/DA Proof, full aggregation, and Settlement authentication relationships; the Executor special specification defines off-chain indexing, IMT/Tile/SDK, ordinary transaction scheduling, and operational recovery; the P2P special specification defines the propagation of ordinary transaction preimages and the common Replay Import. This document defines the physical boundaries, logical interfaces, Storage, direct call permissions, deterministic proof inputs, and implementation acceptance of the above rules, without establishing a separate state root, ultimate authority, network identity, native role, or fee rights.

`fresh-genesis` Independent initial state, not dependent on the old chain. `legacy-migrate` A State migration product inherited from the main specification §11 and [metis-l2state](https://github.com/metis-devops/metis-l2state); the closure of the old bridge, all fund transfers and withdrawals, and the migration of L1-associated assets are the responsibilities of the independent migration process. This document only specifies the target contracts for the new bridge to take over the settled assets, layout compatibility, real funds, and activation conditions, without implementing the settlement of the old bridge, processing of old protocol messages, or State conversion algorithms.

Inherits the levels of Protocol Invariant, Protocol Semantics, Implementation Baseline, Activated rules, and Verification Evidence from the main specification §0.2. The interface names, Solidity logic structure, pseudocode, and address candidates used for implementation are not equivalent to frozen selectors, bytecode, precise bit width, or Storage Slot. Deployment, effective range, verification procedures, and historical field explanations are subject to the corresponding historical rules. Machine rules involving native execution differences (including hard fork code installation) are included in both Protocol/Execution Profile and Rust STF, and are not implicitly activated through references in contract documents; cross-document verification is detailed in Appendix F.

### 0.2 Confirmed implementation baseline

| Field | Implementation Baseline |
| --- | --- |
| Solidity Project | Unified Foundry project; OpenZeppelin Contracts / Contracts Upgradeable (only applicable to L1 Proxy); fixed dependencies, reproducible builds; internal library, abstract contracts, shared cross-language vectors |
| L2 Predeploy | Directly install Runtime Code for fixed accounts; no proxy usage required; code updated at the native STF test boundaries for hard forks; regular Owners do not have permission to modify the code. |
| L1 Upgrade | The designated core physical contract adopts ERC-1967 Transparent Proxy; the business Owner and the upgraded Owner of ProxyAdmin are separated in authority; the external Owner implements governance independently, without developing a dedicated governance contract. |
| Immutable Deployment | Versioned Proof Verifier, Asset Adapter, Historical L1 CallerFactory, Dynamic GenericCaller, BridgedERC20, NativeTransfer; L2 Fixed Factory based on hard fork and retains historical derived capabilities |
| Permissions | Independent Ownable two-stage ownership transition; renunciation is prohibited; Owner-only local controls; minimum direct caller authentication; no general writable address Registry |
| Storage | For cross-chain authentication fields, explicitly define namespaces, slots, and versions; other internal states use a compatible Solidity layout; deployment and historical proof explanations are bound to the actual CodeHash. |
| Core System | L1Origin Single-portion Ring History, RequestHub Unique Mapping FIFO, DepositEscrow Real Trust and Refund Mechanism, Treasury and OperationsVault real balances, independent Fee Ledger |
| L1 Settlement | Separate publisher and prover roles. Authenticate actual transaction Blob positions at publication. Accept 1–64 consecutive Batches under one proof, with KZG verification in the DA Guest and ordered publication masks read from Settlement. |
| Historical authentication | The Registry authenticates finality through EIP-4788 and fork-specific SSZ and retains the nonzero history version per checkpoint ID. Native finality independently authenticates each Accepted endpoint under a finalized Ethereum root. |
| Bridge Data | Standard ABI Canonical Envelope; Independent Keccak domain; 32-level Epoch IMT, complete Envelope events, RootIdentity cache, strict Account/Storage MPT, continuous RangeProof (same algorithm with k=1), multi-Root/multi-Range ABI |
| Business Execution | Public E→M and M→E execution; Single MessageState mapping; Actual 1:1 delivery of assets; Generic: Independent CREATE2 Caller, sufficient Gas, zero value, true CALL success status; Shared entry lock |
| Costs and Lifecycle | Source rate snapshot, precise msg.value and expectedSourceDomain/expectedFeeVersion; E→M unified ledger ETH Wei Earn/Claim; M→E shared OperationsVault; bootstrap-first, target preparation; two-stage permanent decommissioning and true state proof refunds |
| Old Asset Bridge Continuity | Only for legacy migration; the old bridge must be closed first and all fund transfers must be settled; real L1 assets are moved to Escrow; L2ETH is compatible with the old layout; the original L2StandardBridge is installed at the same location with the LegacyTokenController; the old representation indicates Token Code/Storage/address remain unchanged; a unified mapping and settlement of the new bridge are implemented without introducing the old message protocol. |
| Acceptance | SC01–SC16; legacy: SC17; main specification T work package and G-A–G-G (legacy: G-H), in conjunction with V/DZ/EX/P2P; activation requires evidence from prototypes, real proofs, both chains’ states, and audits |

### 0.3 Authority and clear non-targeting

| Authoritative | Actual Status | Contract Responsibilities and Boundaries |
| --- | --- | --- |
| CL Native Consensus SMT | Native Validator/Sequencer, Parent Native Configuration, Bond/Reward/Bid, Jail/Slash/Exit, Custody, MaturityHeap/FIFO, Unique L1Anchor, L2 Outbox checkpoint | Solidity only provides genuine native request sources, fund escrow, and general source projections; it does not replicate native qualifications/economic ledgers |
| Metis EVM MPT | Actual Balance/Code/Storage, L1Origin, Hub, Escrow, Bridge Service/State/Refund, FeeLedger, Vault, Outbox | Only legitimate NORMAL conversions modify EL; full ZK covers all actually enabled services. |
| Ethereum History | Truly finalized Beacon/Execution history and historical contract storage | EIP-4788 and Authentication History/Accepted Proof; L2 services utilize the applied L1Origin |
| L1Settlement | Official publication and one [Accepted record](settlement.md#53-stateanchor-and-atomic-acceptrange) per complete range | Ethereum effects may follow acceptance immediately and share its reorg risk. Node finality requires native evidence. |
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
    D2 --> FL["L2FeeLedger"]
    FL --> ETH["L2ETH"]
    D2 --> A2["L2 Adapter / Reserve / Caller"]
    H2["L2Outbox: send / IMT"] -->|"EndBlock checkpoint"| CL
    D2 --> LC["LegacyTokenController (legacy only)"]
    H2 --> LC
    LC --> LT["LegacyStandardERC20 (existing)"]
    CL -->|"Records and authenticated history"| Z["State, Signature, DA with full Blob KZG, History"]
    Z -->|"Aggregate range proof"| S["L1Settlement"]
    DA["Blob transactions"] -->|"BLOBHASH and publication bitmap"| S
    HR["HistoryRegistry"] -->|"Registered checkpoint version"| S
    S --> D1["L1BridgeDispatcher"]
    S -->|"Accepted endpoint"| H1
    D1 --> ES
    D1 --> A1["L1 Adapter / Caller"]
    H2 --> V["L2OperationsVault"]
    HUB -->|"KeyReveal DA fee"| V
    EL["Ordinary DA fee"] --> V
    HUB["L2RequestHub"] <-->|"request_data / sync"| CL
    HUB -->|"lock principal or Tip"| DE["L2DepositEscrow"]
    T["L2Treasury"] -->|"fundRewards"| HUB
```

The cross-chain connections in the diagram indicate authentication facts and Proof input, but do not represent cross-chain synchronization of Solidity CALL. Both chains share a common business and proof library, but do not share physical storage or unified governance access. The actual address of each contract on L1 originates from the Deployment Manifest; the fixed address and code on L2 are installed via Genesis/hard fork verification. The LegacyTokenController and the existing LegacyStandardERC20 path are only used for `legacy-migrate`; New Bridge does not rely on the old Messenger. For the full physical matrix, see Appendix A; for access permissions, see Appendix B.

### 1.2 Security Levels and Upgrade Implementation

| Security Level | Physical Implementation Rules |
| --- | --- |
| P0: Protocol Consensus Trust Boundary | L1Origin, L2RequestHub, L1Settlement, HistoryRegistry, and Approved Verifier/Routing. Native Source, Request ordering, Official DA/Acceptance of Proof, and Root/Message Identity rules are activated only according to the checked protocol version. |
| P1: Funds and Irreversible Consumption | Two Source Bridges, Dispatcher, Escrow/Reserve, Asset Registry/Adapter, Factory, L2ETH/FeeLedger, Applicable LegacyTokenController, DepositEscrow, Treasury, L2OperationsVault. Protect all funds and historical claims, paid amounts, identities, and final state |
| P2: General non-privileged operation | Auxiliary functions that do not hold funds or alter trust boundaries; ordinary parameter management is limited to defined business domains. When co-located with the core system, it follows the highest level of protection. |
| P3: Immutable Auxiliary | NativeTransfer, historical GenericCaller, and other immutable/dynamic code; historical identities and derived capabilities can still be verified |

Fixed L2 P0/P1 code changes only through an approved protocol transition. Governed L1 proxies rely on a protected ProxyAdmin owner separate from business authority. That governance can replace implementations and therefore controls code, dependencies, storage compatibility, historical semantics and the preservation of funds and rights. Authorization checks on a business Owner cannot constrain a replacement implementation. Record the actual authorities, review procedures and [trust boundary](../protocol/versions.md#governed-l1-proxies). External governance may use a multisig, timelock or DAO.

Approved verifier adapters and their programs remain immutable. The Settlement ProxyAdmin owner can [approve and disable proof configurations](settlement.md#73-routing-history-and-permissions) independently of implementation upgrades and Metis activation times. Multiple approved keys can serve the same protocol and history versions. Only enabled keys can authorize new acceptance. A historical record retains its original proof configuration and remains usable for bridge authentication after retirement.

### 1.3 Contract Dependencies and Call Constraints

Fixed L2 Predeploy dependencies use compile-time addresses; L1 dependencies utilize addresses bound to deployment or protected one-time initialization, with historical version routing explained via approved implementations and versions. Business asset mapping is registered and verified by respective Asset Registries; the applicable LegacyTokenController only represents registered legacy assets through fixed core call chains (§12/§21); Generic Caller is derived from historical SourceKey/CREATE2. The Contract Registry is a verifiable Deployment Manifest, not an arbitrary `setAddress` contract. There are no generic business entry points with arbitrary targets/selectors/DELEGATECALL; Transparent Proxy standard proxy distribution is an L1-specified deployment mechanism that does not grant arbitrary delegation capabilities to business parties.
<a id="sc-2"></a>
## 2. Public permissions, types, and cryptography Library

### 2.1 Permission Components

`MetisOwnable2Step` Utilizes the two-stage transfer semantics of the OpenZeppelin Ownable series and prohibits active renounce. The current non-zero Owner can nominate a non-zero `pendingOwner`, cancel the nomination, or replace it. Only the actually nominated address is valid, and the pendingOwner is cleared upon success. Permissions remain with the original Owner before acceptance; after acceptance, the next independent call reads the new Owner. The L1 Proxy implementation uses the applicable initializer and the Upgradeable base library; the Implementation locks the initialization, and the Proxy performs an atomic initialization during the first deployment. The L2 initializes through a real Genesis initial state/hard fork-checked conversion, without exposing the public initializer. The two-stage entity ownership follows the same rules; the effectiveness of native CL entities and historical nominations follow §4.

Only the current local Owner can pause or resume sending or ordinary delivery. Only the destination Dispatcher Owner can restrict or restore an unconsumed message. These controls leave eligible retirement, refunds, historical claims, vault withdrawals and native requests available. See §16–17.

```solidity
// Logical interface/implementation pattern; actual source and ABI fixed by the protocol version.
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
| [BlobCoverage](../../../contracts/contracts/l1/BlobCoverage.sol) | Contiguous transaction `BLOBHASH` slice, position-bound Merkle proof and publication mask | The DA Guest verifies KZG commitments from complete canonical Blobs. L1 checks the aggregate proof against its actual publication masks. |
| [BatchManifest](../../../contracts/contracts/l1/BatchManifest.sol) and [SettlementRange](../../../contracts/contracts/l1/SettlementRange.sol) | BatchID, ordered Batch and publication commitments, AcceptedID | Domain-separated Keccak-256. Use the [specified encodings](settlement.md#ordered-commitments), including the fixed-width count for the Batch list and the dynamic ABI offset for masks. |
| `HistoryHashLib` | CheckpointID and other Metis custom historical identity attributes | Keccak-256 + independent domain; shares a standardized ABI per DA/ZK §10, does not replace the standard Beacon SSZ proof |
| `GasEnvelopeLib` | History: Under fork, layer-by-layer sufficient resources are called. | Do not use ServiceGasUnits or simulation instead of actual inspection |
| `AssetTransferLib` | SafeERC20, true balance difference, standard native payment | Real 1:1, restricted access; funds cannot be used independently |

Internal libraries have no independent contract identity or business authority. Verify runtime size, deployment cost and worst-case call resources under the applicable fork. Review and freeze any required repartitioning without weakening the dependency checks. Each commitment uses its specified ABI, fixed-width concatenation or upstream encoding. Native SSZ/SMT, Ethereum Beacon SSZ, Ethereum RLP/MPT, KZG and bridge Keccak IMT remain independent. Solidity, Go, Rust and TypeScript use shared protocol vectors.
<a id="sc-3"></a>
## 3. L2 Core System Contract

### 3.1 L1Origin (P0)

Responsibilities: Save the unique general EL projection of the verified parent L1Anchor created by CL. It does not store specific assets or messages, nor does it save DA cost fields, Bridge Root/Count, or the second most recent Anchor. The actual source and costs are still verified by CL and HistoryVersion (main specification §1.6, §3.13).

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

Based on actual usage frequency, the circular position is advanced. The capacity `CAPACITY = 16` includes latest, independent of Outbox K, wall clock, and the number of consecutive L1 blocks. The Genesis installation maintains the same initial projection and index/valid count as the actual projection. `OriginIdentity = Keccak256(abi.encode(DOMAIN_L1_ORIGIN, ethereumNetworkIdentity, authenticationVersion, blockNumber, blockHash, stateRoot, timestamp))`: DOMAIN_L1_ORIGIN is the bytes32 ASCII label `METIS_L1_ORIGIN` padded with trailing zeros. All fields participate in authentication. The version is the actual projection authentication schema and rule identity, not the caller's self-report. The index uses the complete OriginIdentity (with clear existence and slot 0 encoding). Different authentication versions can record in the same L1 block. Before coverage, only the index pointing to the evicted position and the complete old identity are deleted. If the same identity re-enters the circular history, the latest position is used as the index, and the old position cannot delete a new index that remains valid. The latest pointer dereferencing records are unique, without creating a complete copy. Historical queries locate by OriginIdentity and recalculate the complete identity in the slots; if the eviction/absence/misleading field or hash indicates a clear failure, no zero root/latest root fallback is returned. Capacity, position, and count use validated integers, without re-winding. `K_origin`: The authentication version and record encoding are frozen by the approved rules. After upgrading, if the new projection identity changes like the Anchor, it is applied normally once.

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

### 3.2 Operations authority (P1)

The core vault inherits BusinessOwner. Genesis sets its nonzero OperationsVaultOwner and clears pendingOwner. Only the current owner can nominate, replace or cancel a successor. Acceptance transfers control of the entire balance. Renunciation is disabled. No other contract derives authority from this role.

### 3.3 L2FeeLedger Ownership (P1)

The Fee Ledger uses BusinessOwner’s two-step ownership transfer. The current Owner controls the outstanding fee balance until the nominee accepts ownership. Any address may submit E→M delivery. SC05/13/14, T03/T17, V13/V21/V75.

### 3.4 L2Treasury (P1)

True `address(this).balance` is usable funds, and the balance ledger is not replicated. The standard BaseFeePart increases the Treasury by transaction, and this is visible in subsequent transactions; the parent PendingTreasuryPenalty is fully recorded in full by CL Custody during the first legal NORMAL BeginBlock, without any callback, ordinary events, or EIP-4895; see §4.4 for details. External transfers also represent true fiscal balances, and no native credit is generated based on them.

| Entry | Permissions and Actions |
| --- | --- |
| `withdraw(recipient, amountWei)` | Owner; positive number and not exceeding the actual balance, recipient is non-zero and not the same, normal security value CALL, successful and event atomic |
| `fundRewardPool(amountGwei)` | The Treasury Owner calls this nonpayable method with a positive uint64 amount in Gwei. Treasury sends exactly that amount from its balance to the Hub’s `fundRewards()` and emits `RewardPoolDeposit` with the returned sequence. The contribution is nonrefundable. |
| `availableBalance()` / `receive()` | Public balance query and ordinary transfers. Receiving funds creates no Hub request. |

Both Owner operations share a reentrancy guard. A reverted call leaves the Treasury balance and queue unchanged. Ordinary network fees still apply. Only NORMAL consumption increases the reward pool. SC04/05, T05/T09/T09D.

### 3.5 L2OperationsVault (P1)

The core predeploy at `0x4200000000000000000000000000000000001103` accepts native METIS through `receive()`. Execution credits ordinary DA fees by balance update. RequestHub pays the fixed KeyReveal DA fee and Outbox pays each M→E service fee by value call. The contract keeps no category balances or claims.

`availableBalance()` returns the actual account balance, including voluntary and forced transfers. The guarded `withdraw(recipient, amountWei)` requires the direct caller to be the current owner, a nonzero recipient other than the vault, and a positive amount within that balance. It transfers value with empty calldata and emits `Withdrawal(owner,recipient,amountWei)` on success. Payment failure or outer revert rolls back the withdrawal and event. A callback cannot reenter or change the authorization of the current payment.

Withdrawals work with no Outbox, with sending disabled or paused, and before L1 publication or settlement. Source sends retain their activation, pause, fee and principal checks. See protocol §4.9 for receipt accounting.
<a id="sc-4"></a>
## 4. Native requests, fund custody, and system calls

### 4.1 L2RequestHub (P0)

The Hub authenticates direct callers and owns the EL→CL request queue. A successful transaction confirms queue admission. CL determines the business outcome against authenticated parent and working state. Slots 0–2 contain the owner, pending owner and instance. Slot 3 packs exported and allocated counters. Slot 4 holds the byte queue mapping. Slot 5 stores the layout ID. Slots 6 and 7 hold creation authorizations and the KeyReveal DA fee. Slot 8 maps permanent Sequencer indices to packed `(address owner, bool exiting, uint64 lastRequest)`. Slot 9 maps indices to `(address nominee, uint64 nomination)`. Genesis populates admission identities starting at index 0.

All member actions share one outstanding slot per index. The Hub requires a live Owner, the correct direct caller and `lastRequest <= exported`. Acceptance requires the matching nominee and nonzero nomination sequence. Only withdrawals remain available during exit. Successful enqueue stores the sequence before external calls. Export releases the slot even when CL rejects the request. A pending key reveal has an independent lifecycle. CL-only outcomes keep the EL queue unchanged.

At the end of NORMAL, the system calls `syncSequencers((uint64,address,bool,address,uint64)[])` once for any changed identities in strictly increasing index order. It preserves the latest request sequence in surviving identities. Final exit deletes both mappings. A queued tail item remains readable by sequence. The maximum batch has 48 entries and 7,748 calldata bytes. Invalid pairings, nominations during exit, malformed deletions and unsupported lengths abort the candidate.

```solidity
uint64 exported;  // last sequence exported
uint64 allocated; // last sequence assigned
mapping(uint64 sequence => bytes) private queue;
```

Pending requests occupy `(exported, allocated]`. Both counters start at zero. The first assigned sequence is one. At occupancy below 120, all authorized requests may enter. At 120–127 only ApproveSequencer, RevokeSequencer, RestoreSequencer, ForceRemoveSequencer, SetParameters and AppointValidator may enter. The first four require an existing member at admission. At 128 reject every enqueue. Check occupancy after each preceding transaction. Failure rolls back funding, authorization and sequence allocation. Keep one global FIFO. Treasury funding and ordinary owner operations use the ordinary limit. The system exports up to 16 at each NORMAL EndBlock. During enqueueing, check the hard capacity of each item and the total capacity of the queue, as well as the standard type/length/required fields. At capacity, transactions that enqueue a request revert atomically. EndBlock exports the oldest consecutive prefix in sequence order. Storage holding consumed preimages is deleted from the queue, without moving the remaining elements; The canonical history can be derived from source transactions, real EIP-7685 outputs, Replay DA, and archive restores. The status deletion only applies to candidates that have been actually exported, consumed in CL order, and jointly committed. It does not remove pending deposits and historical anti-duplication facts.

A future hard fork must preserve the Hub instance and global sequence. Each queued item retains its original enqueue timestamp, bytes and authorization at admission. The active protocol may change only the bounded outer framing. EndBlock, the EIP-7685 commitment and the CL must use identical export bytes. Go and Rust must decode each item using its original schema and admission semantics, then process it in order under the native rules at the consuming Open’s execution time. Never re-encode a pending request, re-authorize it against the current Owner, skip it or reject it solely to drain the queue. Activation requires historical decoders, valid field mappings, the original Escrow request IDs and sequences, and result synchronization. Block activation unless all pending items can be exported and consumed within the new resource limits.

#### 4.1.1 Typed Request Entry

| Logical Entry | True Source and Authentication | Key Points for CL Acceptance |
| --- | --- | --- |
| `appointValidator(beneficiary, keyID, refund, tip)` | Hub Owner, Full Configuration Group | Queues a nonzero KeyID and beneficiary. A change of key requires two-stage activation. |
| `setParameters(uint64 family, uint64[5] values)` | Hub Owner | Family 2 replaces MinBond, MaxBid, SlashBPS, MaxBond and MaxBondBoostBPS. SlashBPS ranges from 0 through 10,000. Family 3 replaces FixedReward, JailSeconds and withdrawal delay with two trailing zero words. Family 5 uses [irreversible execution parameter updates](../protocol/governance.md#execution-parameter-updates). Accepted changes govern H+1. |
| `authorizeSequencer(index, approved)` / `restoreSequencer(index)` | Hub Owner | Require a registered parent target created before enqueue and still registered when consumed. Revoke protects the last recoverable member, including temporarily jailed members. |
| `forceRemoveSequencer(uint64)` | Hub Owner | The same target rules apply. A working Bond below parent MinBond permits irreversible exit. No recipient is supplied. Pending rotations cancel and principal remains withdrawable by the member. |
| `createSequencer(...)` | Hub consumes the caller’s one-time authorization and locks the Bond and Tip in Escrow and pays the OperationsVault | Only after success will the CL permanent SequencerIndex be allocated; initial Permission = true |
| `topUp(uint64)` / `topUpBid(uint64)` | Sequencer Owner sends positive whole Gwei with exactly 36 bytes of calldata. Both recorded addresses equal the direct payer. | Credit Bond or BidBalance respectively. Recheck parent ownership, handoff, existence, exit and arithmetic. Rejection credits the original payer directly. |
| `setSequencerKey(index, keyID, refund, tip)` / `configurePayout(index, recipient)` | Record the actual caller | Consumption H Freeze Owner, Temporary State Order, and Legal New Configuration |
| `nominateOwner(entity, nominee)` / `acceptOwner(entity, nomination)` | Record the actual caller and the required nomination request number. | Parent state: Owner/pendingOwner and order restrictions; new nominations cannot be accepted by H, and old acceptances are rejected after cancellation/removal |
| `request` with `Exit`, `WithdrawPrincipal` or `WithdrawBidBalance` | Sequencer Owner | Use a zero recipient and amount for Exit. Withdrawals reserve a positive amount from the specified balance for a nonzero recipient. |
| `syncSequencers(updates)` | System only | Apply end-of-block admission identities without creating requests. |
| `fundRewards()` | Only the fixed Treasury may send positive whole Gwei, with exactly four bytes of calldata. | Zero Entity and Recipient. Credit the pool after the current reward decision. Overflow invalidates the candidate. |
| `dequeue()` | onlySystem; Unique EndBlock Export | Full prefix and authentic canonical bytes; native inspected consumption |

Kinds 3 and 4 are reserved and invalid. Kind 0 funds Bond, 1 funds the reward pool, 2 withdraws Bond, 5 exits, 16 funds BidBalance, 17 withdraws BidBalance and 18 requests forced removal. The Hub rejects generic deposit calls. A missing member index is invalid. Zero is a valid explicit member index. The Hub records consensus height from `SLOTNUM`. A failed lock or fixed DA fee transfer rolls back queue allocation, the shared slot and creation authorization.

The canonical item binds the enqueue timestamp, network instance, global sequence, operation, actual caller, enqueue height and business fields. RequestID authenticates identity independently of the item’s field validation. Hub Owner authorization holds at enqueue. Member actions also require CL ownership and nomination checks at consumption. A successful handoff bars later old-owner actions. The new Owner may act from the next block. The native ledger retains accepted and rejected records. SC03, T05/T06/T09/T03, V13/V35/V37–V39/V74.

### 4.2 L2DepositEscrow (P1)

Escrow locks exact positive uint64 Gwei amounts by nonzero sequence. It tracks KeyReveal Tips separately. A creation locks principal and Tip under the same sequence with independent status transitions. Pending, MemberPending and Refundable principal and all unsettled Tips contribute to the Wei liability. Escrow must cover the aggregate before resolution or refund.

```solidity
enum Status { Missing, Pending, Accepted, Refundable, Refunded, MemberPending }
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
    M["TopUp or TopUpBid"] --> P["MemberPending"]
    P -->|"accepted"| A["Accepted and debited"]
    P -->|"rejected"| D["Refunded by EndBlock to payer"]
    C["Creation Bond"] --> B["Pending"]
    B -->|"activated"| A
    B -->|"rejected or expired"| R["Refundable"]
    R -->|"claimRefund"| F["Refunded to fixed recipient"]
    T["Treasury funding"] --> W["Pending with zero refund"]
    W --> A
```

| Entry | Permissions and Actions |
| --- | --- |
| `lockDeposit(sequence, payer, refund, amountGwei)` | Fixed Hub. Locks creation principal with a nonzero refund recipient. |
| `lockMemberDeposit(sequence, payer, amountGwei)` | Fixed Hub. Records MemberPending with payer as the recipient. |
| `lockRewardFunding(sequence, payer, amountGwei)` | Fixed Hub. Records Pending with zero refund address. |
| `lockKeyRevealTip(sequence, payer, refund, tip)` | Fixed Hub. Locks exactly the specified Tip in Wei, including a zero Tip. |
| `resolve(sequence, payer, refund, amount, accepted)` | System only. Validates exact terms and coverage. Releases liability on acceptance or direct member refund. Only a rejected creation remains Refundable. |
| `claimRefund(sequence)` | Anyone may trigger a Refundable deposit's fixed-recipient payment. On success the status is Refunded. |
| `deposits(sequence)` | Publicly read the corresponding actual state |

CL adds accepted amounts to Bond, BidBalance or RewardPool. EL checks the original request, lock type, payer, recipient, amount and coverage before resolution. It debits Escrow on acceptance or direct refund. Direct refunds credit the payer without invoking its code. Only rejected or expired creation principal uses a pull refund. Failed calls leave that refund available. Tips have independent fee status. An ordinary or forced transfer never creates a lock. SC04, T05/T06/T09, V10–V12/V37.

V1 uses slots 0–4 for Owner, pending Owner, instance, cursors and queue. The creation authorization mapping starts at slot 5. Slot 6 contains the fixed KeyReveal DA fee. Sequencer and nomination mappings start at slots 7 and 8. Verify the compiler layout and the approved runtime code.

The Hub ABI encodes one static tuple of 512 bytes. The Hub reads block.timestamp and SLOTNUM with checked conversion. The caller supplies neither value. In order, the fields are `enqueuedTime:uint64`, `instance:bytes32`, `sequence:uint64`, `kind:uint8`, `entity:uint64`, `applicant:address`, `recipient:address`, `gweiAmount:uint64`, `enqueuedHeight:uint64`, `values:uint64[5]`, `beneficiary:address` and `keyID:bytes32`. The request kind ordinal follows [Request.sol](../../../contracts/contracts/l2/requests/Request.sol). Go and Rust require the canonical item encoding selected by the authenticated enqueue timestamp for both exported and stored requests. They preserve the actual enqueue height and original bytes across CL-only results. A nonempty `dequeue()` return is emitted under EIP-7685 type `0x70` as ABI `bytes[]`. An empty export omits this family.

```text
RequestID = Keccak256(padRight32("METIS_HUB_REQUEST") ||
                      NetworkInstanceID[32] || HubAddress[20] || LE64(sequence))
```

The Hub address and sequence are concatenated at their native widths. Only the domain label is padded. See the [Go encoder](../../../protocol/request.go) and [Rust encoder](../../../crates/protocol/src/hub.rs).

The Hub accepts a nonzero native consensus `KeyID` in `appointValidator(address,bytes32,address,uint256)`, `setSequencerKey(uint64,bytes32,address,uint256)` and `createSequencer(address,address,bytes32,uint64,uint256)`. Rotation and appointment pay the exact DA fee plus Tip with the actual payer and a caller-supplied nonzero refund address. The Tip record fixes that address at enqueue. The exported Appointment recipient stays the reward beneficiary, and the exported Rotation recipient stays zero. Each exported request has 16 static ABI words. When a NORMAL exports the request within the bounded prefix, it advances the Hub frontier. An appointment retaining the current working Validator KeyID updates the beneficiary immediately. Requests for new bindings enter PendingKey. A creation deposit remains in escrow. The new public key and its proof travel off-chain to a Sequencer. A subsequent NORMAL includes them in the candidate and the execution header commits to their EIP-7685 family. [Two-stage key activation](../protocol/governance.md#two-stage-key-activation)

The creation applicant sends the positive whole-Gwei Bond plus the current Hub KeyReveal DA fee and explicit Tip in Wei. The Hub Owner sets the fixed DA fee using `setKeyRevealDAFee(uint256)`. Rotation and appointment send the fee plus tip. Payment must be exact. The Hub pays the DA fee directly to the OperationsVault and emits `KeyRevealFeeSubmitted` with sequence, payer, refund address, DA fee and Tip after funding succeeds. The Escrow stores each Tip and fixed refund address independently of the Bond and tracks outstanding Wei liability. Third parties may add a positive Tip in PendingAdmission or PendingReveal. The original fixed refund address receives any refund of sponsored Tips. Admit advances the Tip state. The system resolver returns the actual Tip payout for Settle and zero for every other action. Reject and RefundTip record the refundable Tip. Any caller may claim it for the fixed recipient. An unsuccessful transfer restores the claim. [ABI and storage layout](../../../spec/state/key-reveal.json)


### 4.3 Native Withdrawal and Revenue Payment Boundaries

Solidity Hub only sends requests; the actual principal, yields, reserves, maturity dates, and payments are all verified by CL SMT. Main specifications §4.6–4.7: The principal must be a positive integer in Gwei. Upon acceptance, ActiveBond transitions to Pending, with the amount/recipient frozen and `matureAt = T_exec + frozenWithdrawalDelay`. Entries are queued based on the maximum maturity prefix of the parent Heap ordered by `(matureAt, acceptanceSequence)`. Yields are reserved from the unreserved earnings of an individual’s historical claims, with no principal waiting period. In Phase 5, newly earned yields can be legally reserved in Phase 6. Parent maturity prefixes in Phase 5 precede new requests in Phase 6, following a unified FIFO order. Only subsequent actual NORMAL parent FIFO prefixes undergo payment via the standard EIP-4895, deducting the original debt and Custody fees at the time of payment to advance the true Withdrawal index; NON-NORMAL cases do not advance the index. Principal/yields must be in strict Gwei units. Gas Priority Fee, operational Vault costs, and E→M ETH Wei Claims are not included in this FIFO queue. Solidity mirror staking, using ordinary CALLs instead of native withdrawals, or additional AddBalance operations for repayment are prohibited.

### 4.4 Native NORMAL Eight-Stage and System Entry

| Stage | System/Contract Interaction and State Boundaries |
| --- | --- |
| 1. Freeze | Freeze parent native configuration, L1Anchor/DA prices, identity, parent RewardPool/FIFO, Bid, T_exec, transactions, etc.; isolate workCL/workEL, derive eligibility at the signed Open time |
| 2. BeginBlock + Tx | Apply due EL hard-fork transitions, run standard pre-block processing, settle parent penalties into Treasury and conditionally apply the parent L1Origin. Authenticate the Escrow runtime before processing ordinary transactions with their DA fee and BaseFeePart. |
| 3. Withdrawals | Standard EIP-4895 parent FIFO paid-in and CL debt deduction |
| 4. EndBlock export | Export the bounded consecutive Hub prefix. Validate the candidate’s ordered KeyReveal commitments. |
| 5. Economics + Maturity | Winning mark deduction, parent pool fixed rewards, parent Heap mature prefix entry, combined FIFO |
| 6. Consume | Expire due parent requests, activate authenticated reveals, then consume the new Hub prefix in sequence. Derive the changed Hub identities from the final working state. |
| 7. SyncFunds | Credit the parent Coinbase with the funded fixed reward and the parent Validator beneficiary with the winning bid. Resolve deposits including direct refunds, then ordered KeyReveal fees and finally changed admission identities. Balance credits invoke no recipient code. Export the Outbox checkpoint after synchronization, then append the KeyReveal commitments to the execution requests. |
| 8. Publish + FinalizeCandidate | Release the verified new L1Anchor to the subsequent CL, verify actual parent EL projection, funding, and all root/commitments; only candidates, waiting for real results for a joint commit. |

| System Entry | Goal/Permissions | Actual results |
| --- | --- | --- |
| `setOrigin` | L1Origin / SYSTEM_ADDRESS | Only one change is written for projection |
| `dequeue()` | L2RequestHub / SYSTEM_ADDRESS | Truly bounded dequeue and return the normalized request |
| `executionCheckpoint()` | L2Outbox / public read-only query | `(bytes32 sourceDomain, bytes32 root, uint64 globalCount)` |
| `resolve(uint64,address,address,uint64,bool)` | L2DepositEscrow / SYSTEM_ADDRESS | Real result synchronization, no secondary export |
| `resolveKeyRevealFee(uint64,uint8)` | L2DepositEscrow / SYSTEM_ADDRESS | Apply ordered fee actions. |
| `syncSequencers((uint64,address,bool,address,uint64)[])` | L2RequestHub / SYSTEM_ADDRESS | Synchronize changed admission identities. |

System: CALL is fixed to directly use CALLER/ORIGIN=SYSTEM_ADDRESS and CALLVALUE/GASPRICE=0, adopting the current block environment; each independent transaction has its own scope for initializing/ending access sets, transient storage, refunds, call identities, etc., without merely resetting the TxContext. Target/selector/real CodeHash, dedicated Gas/bytes/amount/status/provingment budgets are frozen. Ordinary transactions have no right to forge system identities; native balance transfers do not use the system caller as a fund address. Standard upstream system operations inherit independently from historical Forks; the entry point of the inspected system does not consume ordinary tx Gas, has no ordinary Receipt, and does not accept DA. Even after using up all execution Gas, the maximum legal system prefix can still be processed. When Outbox is enabled, a real checkpoint is output every NORMAL (even during suspension/no new messages); when not enabled, it is explicitly absent. Metis exports the Hub prefix, Outbox checkpoint and KeyReveal commitments as distinct EIP-7685 families. Outbox has its own message count. The standard request envelope, ascending type order, omission of empty families and requests_hash rules apply. The EndBlock call of the controlled Generic deployment is fixed to Outbox `executionCheckpoint()`, returning the specification ABI `(bytes32 sourceDomain, bytes32 root, uint64 globalCount)`. Disabling returns results in all zeros and the request is omitted; when enabled, it is encoded in the type `0x71` with the above three characters in sequence, after `0x70` of the Hub and before `0x72` of KeyReveal. See [Message ABI and Hash Domain](messages.md#sc-8).

```text
actual EndBlock request_data == committed EIP-7685 request_data
                             == actual CL consumed bytes
```

Treasury fines and BaseFee, DA withholding, CL principal deductions, standard EIP-4895 uses the actual native state transition without being encapsulated into Solidity deposit/mint. DA Fee is independently deducted into OperationsVault based on the native configuration of the parent L1Anchor and the current H. For legal transactions, REVERT/OOG still incur standard execution fees and DA; for non-trading system operations, illegal or unselected candidates do not incur deductions. There is no DA signature fee cap, and DA is waived during L1 releases due to bridge calldata. The consensus-specific blocks do not call the above system entries or modify EL. Errors/overlimit outputs, misordering, mismatched real deductions, duplicate consumption, missing required code or deterministic system failures reject candidates; local missing credentials/IO/resource failures cannot be automatically attributed. SC02–05/16, T04/T09/T09D/T15, V03/V30/V33–V39/V52/V75.

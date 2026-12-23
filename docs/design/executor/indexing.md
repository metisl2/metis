# Indexing, Proof Construction, and Publication

[Executor and Proof Data Service Specification](README.md) / [Design Audit Index](../README.md)

Reconstruct the IMT from the source event, verify authentication materials along RootRef, and validate static objects and client certificates.

Implementation entries: [executor/indexer](../../../executor/indexer) / [executor/imt](../../../executor/imt) / [executor/publication](../../../executor/publication) / [sdk/static-reader.ts](../../../sdk/static-reader.ts). Development evidence: [M7 Static Proof and Dual-chain Indexing](../../plans/m7.md#static-proofs-and-cross-chain-indexing).

## 0. Specification Boundaries and Implementation Baseline

### 0.1 Authority and Non-target

Inherits the specification hierarchy from the main specification §0.2. The main specifications §5.3, §5.5, and §6 define identity, assets, messages, IMT, RootIdentity, finality, refunds, fees, and Qiangqiao; DA/ZK define the real Ethereum history, complete STF, Settlement, and native endpoint verification; P2P defines the native network and general transaction propagation. This document defines off-chain engineering activities, without establishing a separate predicate for native validity. Interface names, logical fields, and pseudocode do not represent an frozen ABI or machine Schema.

**Hash boundaries:** Inherit the main specification §9.3.1; custom TreeID/EvidenceID/RootRefID/IntentID, object content summaries, and other custom cryptographic hashes use Keccak-256. RootIdentityID/AcceptedID/MessageID reuse their respective unique identifiers from the specification. The Tile node continues to use the bridge Keccak IMT; standard SSZ/MPT, Ethereum transaction signatures, and external storage/signature interface algorithms maintain their original semantics. ETag or SDK summaries must not be regarded as independent on-chain authorities.

- The Executor Service is a background process. The service signs E→M deliveries using its locally configured signer and spending permission. The Fee Ledger Owner controls accumulated service fees. The L1 Execution Account pays for the gas itself and publicly executes M→E.
- Both directions accept permissionless ordinary transactions. Both directions' targets are verified by Solidity members, authentication roots, and current business status; CDN, caching, service responses, RPC tags, and transaction receipts do not constitute independent sources, consumption, or payment authority. CL does not maintain individual message queues or cursors; P2P has no privileged channels; complete ZK authentication and real L2 preimages along with all state changes are included, without authentication for off-chain scheduling or Tile publishing.
- E→M Only uses the real root that has been applied with L1Origin, or the legally valid on-chain root cache; M→E for initial authentication must be bound to a specific Accepted record, or reuse a protected authenticated RootIdentity. Root coverage does not equal the target being executed. Different needs must be distinguished for common Generic real CALL failures, legal waits, protocol errors, and the state where assets are permanently retired.
- Only the original on-chain entry determines the true final state, rewards, refunds, and permissions. There are no automatic payments, cross-chain reimbursements, forced execution, timeout refunds, chain shutdowns, public takeovers, or disguised asset misappropriation. Bridge operation failures do not turn legitimate NORMAL states into illegal ones. The permanent retention of immutable data is an archival operation obligation, not an unconditional, permanently available cryptographic guarantee.

### 0.2 Selected implementation baseline

| Field | V1 Implementation Baseline |
|---|---|
| Bidirectional Service | E→M Active Scheduling; M→E Active Indexing, Generating/Publishing Authentication and Tile Data; the client can construct and submit its own transaction on demand |
| Source data | E→M indexing verifies finalized Ethereum history. M→E live discovery matches a branch-local Accepted record to installed Metis history. Only native Accepted-finalized evidence authorizes independent archive backfill and permanent publication. |
| IMT | Inherit a 32-layer Keccak Epoch IMT with incremental Frontier; stable nodes are permanently recoverable, eliminating the need to store the entire tree for each Root repeatedly |
| Tile | SumDB concept; h=8, baseLevel=0/8/16/24, total 256×32 bytes, Partial Width independent addressing, Raw Binary; Root unrelated addressing, Go/TS client construction |
| Publish | S3-compatible storage and HTTP CDN. Publish live coverage immediately. Bound permanent collection, retain exact frozen tasks and retry missing evidence independently. Stop affected publication on authenticated conflicts. Complete each sealed epoch and retain immutable historical objects. |
| Authentication materials | Exact Accepted record and canonical RootProof, independent native verification for permanent publication |
| Execute | SourceNonce sequential scanning, non-blocking independent message state, events and backoff recheck; adaptive Gas/DA/byte/resource batching; normal transactions, bidirectional parallel processing |
| Transaction Management | Share the Go Library; each coordinator for a NonceDomain and normal transactions are not included in the transaction; they will be included and then advanced; persistent signing original text, replacement/cancellation/Reorg recovery |
| Persistence | Independent Pebble v2, with module-based Namespace; atomic index submission, task Journal, conditional writing of external objects, and CAS-based index discovery; independent backup and redundant recovery |
| Run | `metis-executor run` selects proof publication, authorized execution, or both through its service configuration. Worker accounts and budgets are scoped independently. Signers use Local Keystore or AWS KMS. |
| Funding Support | Automatic index for two-way refund eligibility; Proof/submission based on needs; Claim queries, reconciliation, unsigned transactions; No ownership or governance keys |
| Delivery | T25, EX01–EX16; Access control for the corresponding direction bridge production, does not block the core bootstrap-first; optional for independent inspection execution |

### 0.3 Terminology

| Name | Standard Meaning |
|---|---|
| TreeID | Identifies the approved source domain, Outbox instance, BridgeVersion, EpochCapacity and depth |
| EpochCount / RootGlobalCount | Inherit from main specification §6.10; count corresponding to the root rather than the latest Outbox count |
| StableNode / Frontier | Immutable Hash of the fully filled subtree / Incremental calculation state for the current append boundary |
| TileFormatVersion / TileRef | Independent offline encoding and object coordinate for a tree, Epoch, level, index and width |
| RootIdentity / AuthenticationEvidence | The primary specification's unique root semantics / specific historical evidence authenticating this root; many-to-one is allowed without altering the root identity |
| RootRef | Immutable ABI reference to a root, tile format and proof evidence for client construction and authentication |
| IndexedCount / AuthenticatedCount / PublishedCount | Continuous source index / Continuous coverage with applicable source proof path / Continuous published and recoverable coverage; Derivative index, none of which are consumption cursors |
| TxIntent / NonceDomain | Durable service submission intent / (ChainInstance, ChainID, SenderAddress), signature and recovered local coordination domain |
## 1. Overall Architecture and Operation Mode

```mermaid
flowchart TD
    L1["Independent Verification of Ethereum CL/EL"] --> I1["L1 Finalized Indexer"]
    L2["Metis Full/Archive Node: CommonHead"] --> I2["L2 Indexer"]
    I1 --> DB["Executor Independent Pebble v2: Envelope / IMT / Journal"]
    I2 --> DB
    DB --> P["Shared IMT / Tile / Proof Builder"]
    L2 --> A["Applied L1Origin / Current Registry"]
    A --> E["E→M Scheduler + Batch Builder"]
    P --> E
    E --> T2["L2 Tx Manager + Signer"]
    T2 --> D2["L2BridgeDispatcher: Ordinary Transactions"]
    Z["Canonical Ethereum and shared T21 evidence"] --> R["M→E root publisher"]
    P --> R
    R --> O["S3 Bucket + HTTP CDN"]
    O --> CDN["HTTP CDN"]
    CDN --> C["Go / TS SDK: Dynamic Proof"]
    C --> D1["L1BridgeDispatcher: Public Execution"]
    C -.-> Q["Optional M→E worker submission, separate release scope"]
    Q --> T1["L1 Tx Manager + Signer"]
    T1 --> D1
```

| Service configuration | Current behavior |
| --- | --- |
| `Proof` | Index installed M→E history and publish authenticated RootRefs, evidence and tiles. |
| `Execution` | Run authorized E→M execution using the configured worker account and spending permission. |
| Both objects | Run both loops in the same process with separate configuration and progress. |

M→E clients can construct and submit their own ordinary Ethereum transactions from static proof data. Optional M→E worker submission is a separate release scope. [Service configuration](../../../cmd/metis-executor/serve.go)

Refund assistant requires the necessary double-link read-only input configured for the enabled function; refund submission and message execution are configured separately. By default, users submit their own submissions. For refund submission via any link, the corresponding link’s working account and authorized budget must be configured. Each configured service observes the applicable authorization, finality and payment conditions. The necessary HistoryRegistry registration is handled by T21’s independent registration operation, which can reuse legally completed registrations by public third parties. The two-way shared library and independent DB Namespace do not share the transaction coordination domain, budget, retry queue, or execution progress. Each module has its own bounded resources and cancellation capabilities; shared processes/DBs/machine failures may still affect both directions simultaneously, and can be deployed separately if necessary. The Executor does not embed CL/EL, does not directly read or write node DB, does not join the core Relay ACL, and does not act as a DA Publisher or Prover.
## 2. Data Sources and Incremental Indexing Across Both Chains

### 2.1 Authentication View and Minimum Input Requirements

Configuration for independently running, validated Ethereum CL/EL, Metis Full/Archive Node, verification of network/G Genesis/historical rules and deployment Manifest; connections use protected RPC/local IPC or bounded public historical services. The trusted read boundary is the configured independent verification node, not arbitrary remote `eth_getLogs`, `finalized`, `safe`, Head self-reporting or Peer majority. The service does not re-implement the full node; when data is obtained from untrusted sources, verification is based on authenticated Header/StateRoot/ReceiptRoot and actual historical code and specification proof; if not confirmed, no action is taken. Ordinary RPC is only used for transmission or query optimization. Each historical read uses a fixed real block Hash/root or equivalent authenticated read handle, and the use of multiple constantly changing latest values is prohibited.

Metis RPC safe and finalized tags resolve only installed anchors under the rules in DA/ZK §13.1. Neither tag selects the Ethereum execution record. Recheck the exact branch record and deployment at the chosen block.

| Logical Input | Content and Responsibilities |
|---|---|
| `ReadEthereumView()` / `ReadFinalizedBlock(ref)` | Independent Ethereum verification results, parent-child and historical forks, complete transaction/receipt, proof-of-state capability; Finalized source index does not process unfinalized leaves |
| `ReadCommonHead()` / `ReadCommittedRange(parent,H,budget)` | Through the protected cross-process reading adapter, obtain the common Head, continuous H, and actual NORMAL execution anchor as defined in P2P §8.5. Only verified jointly installed history can be indexed; no candidate or partially installed data is used. |
| `ReadExecutionBlock(blockRef)` / `ReadReceipts(blockRef)` | True historical EVM blocks and complete receipts/logs; verify according to the corresponding transaction/receipt commitments based on the header, rather than relying solely on filtered results to prove completeness. |
| `ReadOutboxState(blockRef,instance)` / `BuildAccountStorageProof(...)` | Details of the approved historical account, code hash and layout, current and sealed root, counters, and instance shutdown status under StateRoot authentication; provides complete authentication materials |
| `ReadAcceptedRef()` and native evidence | Exact branch record for live use. Independent finalized proof for permanent publication and backfill. |
| `ReadTargetView()` | Permissions, root cache, final state, balance, decommissioned, paid, inclusion of fees and transactions in the system; L2 uses a common Head, and separately reads CL Published L1Anchor and EL Applied L1Origin/available historical records; L1 allows the current unfinalized view and reconciliation with Reorg |

Specific RPC/API/export Schema is pending finalization; the complete OriginIdentity (including authentication version) is required for historical query binding based on Applied L1Origin, and records cannot be selected solely based on Number/Hash. Notifications such as Event `CommonHeadUpdated`, FinalityTracker, L1 new blocks, and WebSocket Log only trigger replenishment. During notifications of duplicates, losses, merges, or out-of-order situations, the authentication view is read periodically, and the data is continuously filled in from the durable Cursor, without permanent lag or rollback of already authenticated history.

**Cross-process read closure (Executor-side adaptation contract).** `ReadCommonHead` is the logical entry point for atomic snapshots within a node, without assuming that an external RPC method with the same name already exists. The Executor’s reading adapter must pin the network/Genesis, actual H/E/BlockID/execution Hash/StateRoot, historical rules, and serviceable range at request start. It uses fixed-hash queries from a configured validating node, checked historical read handles, or verifiable archives. Segmented reading returns a clear continuous prefix, actual parent and end identities, length, and termination reasons; responses spanning multiple `latest` values are not concatenated into a single snapshot. Node notifications only trigger a re-read of authenticated snapshots, without transmitting internal database pointers or elevating authority. Specific cross-process transmission, authentication, resources, and version negotiation are handled according to the actual interface freeze; no new P2P Wire, core ACL, or direct database access are added.

For accepted blocks, complete receipts/Envelopes, necessary historical states or MPTs, the Executor must first obtain a durable local preimage, or confirm that there is a physically accessible and clearly documented historical reference with a defined retention period/responsibility; the reference method must be coordinated with the provider’s pruning strategy (pin/lease or equivalent retention agreement). If the source GC may complete earlier than the reading end and retention cannot be confirmed, copy and verify the necessary data first; if the data is missing, return `UNAVAILABLE` and fill it from the verified archive, without skipping height/nonce. The retention period covers index submission and all pending task dependencies; if renewal fails, a secure copy is performed or acceptance is paused first; only after actual verification of other durable copies and dependency handover will the retention be released. The reading adapter and the provider jointly freeze the actual retention agreement; the Executor verifies access conditions and does not rely on unimplemented and unaccepted remote pin interfaces.

For each finalized Ethereum block, verify the Hub proxy address and runtime CodeHash against Genesis and prove its tree capacity, count and root directly in proxy storage. Apply the same account check when opening Dispatcher refund evidence and historical sealed roots. An `Upgraded` event does not invalidate a verified block or approve a new proxy. [Protected ProxyAdmin governance](../contracts/messages.md) controls implementations and must maintain historical ABI, storage, permissions and semantics. The index verifies historical business state against the authenticated receipts and rejects inconsistencies before advancing the cursor.

### 2.2 Continuous Index and Original Text Extraction

Keep a separate key space per direction, network and historical Outbox instance. The SourceCursor binds the network and Genesis, OutboxInstanceID, BridgeVersion, last scanned block number and hash, IndexedCount, Epoch, count, root, frontier or archive root, and commit level. For Metis retain H, BlockID, E, execution hash and installation identity. Record progress through empty blocks. CL-only heights inherit the execution and Outbox commitments without adding receipts.

```text
IndexNextBlock(verifiedParent, block):
    verify authenticated identity, continuity, protocol version and actual committed/finalized status
    acquire complete canonical transactions, receipts and required execution data
    select actual successful Outbox appends in transaction/log/append order
    verify source address, proxy runtime code hash and canonical Envelope semantics
    require exact expected SourceNonce for each append
    derive MessageID and leaf from full Envelope, not a supplied leaf hash
    append into isolated IMT update; handle rollover and instance close exactly
    compare resulting count/root and affected sealed/final roots to authenticated Outbox state
    persist atomic block index update + cursor with sync; then signal progress
```

The event is merely a positioning/extraction interface and cannot replace the actual lock resources/fees and actual appends with the success of logs or the self-report of SourceNonce. Events that have activated ABI cannot provide a complete Envelope; they must rely on deterministic preimages (including indirect calls) derived from actual transactions, verified Replays, execution outputs, etc., to verify the corresponding historical state. Missing fields are not guessed, but rather inferred based on the outer target of calldata or event hash. T17/T18/T25 ensure the complete recoverable nature of historical outputs. When filtering logs as a fast path, continuous SourceNonce and authentication root/count are still verified. The complete data path can verify ReceiptRoot and the association with the original transaction. If the original text, blocks, root mismatch, incorrect historical code, or insufficient resources are present, the corresponding index is paused for repair. Incorrect source input is rejected first, and real historical conflicts are not automatically triggered due to ordinary RPC conflicts. Actual conflicts in authentication history are stopped safely according to the main specification.

The source reading adapter freezes the deterministic extraction rules and verification vectors of the `RecoverCanonicalEnvelope(blockRef, appendPosition)` procedure for the selected historical ABI. Events that can recover all canonical bytes from the active ABI with a complete authentication receipt are prioritized; if an event only provides a summary or missing fields, the verifiable Replay/execution output or other clear deterministic recovery paths defined by the approved implementation are used. Indirect calls, multiple appends within the same transaction, historical upgrades, and source GC must demonstrate full recoverability; no RPC Trace, self-reported calldata, or permanent online Trace services are considered the only reliable source. The on-chain event ABI and verifiable Replay/execution output are defined by the approved historical implementation and the T17/T18 interfaces; the source reading adapter recovers according to these rules, and if the output cannot be closed, it reports that the interface dependency is incomplete and blocks the corresponding Executor acceptance without creating an Envelope.

### 2.3 Progress and Backtracking

E→M source only follows finalized successors; actual execution requires verification of L1Origin and cache applied by L2. The current CL Published Anchor cannot be used until it is applied. M→E is pre-built from CommonHead. L1 has not been finalized, and Reorg only reverts external derived indices such as Accepted/authentication tasks, but does not revert the already authenticated Metis history. When Accepted is higher than the local H, it is first filled in, followed by verification of H/E, BlockID/execution root, and Outbox identities. Messages that have been skipped cannot be directly inferred from Snapshot; from Genesis/instance activation boundaries, existing authenticated continuous indices, and archive recovery gaps, authenticated reconstruction is allowed. Legacy is the same as ChainID; old trees/signatures/history are not merged.

IndexedCount only represents all previously available and authenticated counts;AuthenticatedCount/PublishedCount are derived from the actual continuous coverage. The coverage intervals are stored under Epoch/RootIdentity categories, and the maximum tail count cannot cover forgiveness of old Epochs or unpublished gaps. Separate records can be retained for historical authenticated root coverages; the current enforceability is rechecked against the target state. There is no ExecutedCursor. Real finality conflicts or authenticated Metis historical conflicts do not automatically switch between states or modify Tiles. Evidence is saved, and unsafe operations affected by these conflicts are stopped; public error data cannot be fabricated to create conflicts.
## 3. Incremental IMT and permanent nodes

### 3.1 Trees and Arithmetic

Follow main §6.1.1, §6.10–6.11 and contract §8–10. The complete SourceDomain, BridgeVersion and capacity K are immutable within the Outbox instance. Preserve the prior root, messages, proofs and tile paths when installing a new instance. V1 hashes the complete canonical Envelope under its leaf domain. Nodes use `Keccak256(left || right)`. Start with the zero bytes32 empty leaf, then recursively hash equal empty children. Depth is 32 for all `1 ≤ K ≤ 2^32`, including non-powers of two.

For zero global count, Epoch and EpochCount are zero. Otherwise use `Epoch = floor((globalCount − 1) / K)` and `EpochCount = globalCount − Epoch * K`. Nonce n selects Epoch `floor(n / K)` and position `n % K`. Check `EpochStartNonce = Epoch * K` and `RootGlobalCount = EpochStartNonce + EpochCount` without uint64 overflow. Use exact integers, including TypeScript bigint. A full tree remains current through the next successful append, which seals it with its existing identity.

### 3.2 Append and Stable Nodes

`Node(level,index)` Coverage in the half-open interval `[index*2^level,(index+1)*2^level)`. When `end <= EpochCount` occurs, the node is fully filled; it remains unchanged permanently within the added authentication history. Boundary nodes across the Count boundary change with the addition, and empty subtrees can be derived according to the protocol. It is prohibited to label partially filled boundary nodes after zero filling as stable nodes.

```text
Append(envelope):
    require exact next global nonce and actual successful source append
    if currentEpochCount == K:
        seal previous epoch's real root and count; start next empty epoch
    i = currentEpochCount
    carry = CanonicalLeafHash(envelope); save stable node (0,i)
    // binary-carry merge with preceding complete subtree only
    level = 0; j = i
    while j is odd:
        carry = Keccak256(frontier[level] || carry)
        clear consumed frontier[level]; j = j >> 1; level++
        if level in {8,16,24}: save stable node (level,j)
    set frontier[level] = carry  // level=32 valid only for full 2^32 tree
    increment epochCount and globalCount with checked arithmetic
    derive root by folding complete frontier subtrees with canonical empty subtrees to depth 32
    // if count==2^32, frontier[32] itself is full root
    verify root/count against actual source state at block boundary
```

Logic Frontier stores the complete subtree required for the binary decomposition of each count (with a special case of level32 using a value of 2^32 full), and the specific internal layout is pending finalization. A single append operation uses O(d) hashing; batch appends and failed rollbacks are not advanced. The entire tree is not rewritten for each historical root. The stable layers 0, 8, 16, and 24 are physically saved, while other stable layers are determined based on the ordered nodes within a Tile. The level32 root is verified using the actual RootIdentity/Frontier and the complete nodes; the level32 Tile is not made publicly available. If K is less than 2^32 or the final shutdown of the instance results in a partial root, the specification uses an empty-filling semantics for the retained count, without creating an artificial Append operation. Nodes from old instances or sealed Epochs, as well as their preimages, remain recoverable. The main specification’s constraints on K and the boundaries of historical upgrades are not affected by the TileFormatVersion.
## 4. Immutable Merkle Tiles

### 4.1 Fixed Layering and Encoding

`uint32 TileFormatVersion` selects the offline representation independently of BridgeVersion. Version 1 uses RAW nodes at levels 0, 8, 16 and 24, tile height 8 and width up to 256. Derive intervening nodes locally. The format can change RootRefID, tile paths and publication progress. It must preserve TreeID, RootIdentityID, MessageID and the on-chain root. Retain the reader and evidence for any formally published objects. Build a fresh development dataset for this encoding.

```go
// The numeric format selects canonical bytes independently of the tree.
// Width must represent 256; Epoch and TileIndex use checked uint64.
type TileRef struct {
    TileFormatVersion uint32
    TreeID        Hash
    Epoch         uint64
    BaseLevel     uint8
    TileIndex     uint64
    Width         uint16
}
```

TreeID commits to the approved source, version, capacity and depth. Its exact ABI is defined in [Static Object Encoding](#develop-static-object-encoding). A change in Epoch, checkpoint, root, proof or tile encoding retains this identity.

Concatenate exact 32-byte nodes in ascending index order starting at `TileIndex * 256`. A complete file contains 8,192 bytes. A partial file contains exactly `32 * Width` bytes for `1 ≤ Width < 256`. Do not emit an empty file, header, padding, internal root or suffix. Verify the decoded HTTP body length and all coordinates and resource bounds.

```text
/v1/tiles/{tileFormatVersion}/{treeID}/{epoch}/{baseLevel}/{tileIndex}
/v1/tiles/{tileFormatVersion}/{treeID}/{epoch}/{baseLevel}/{tileIndex}.p/{width}
```

Use canonical decimal integers and lowercase 0x-prefixed 32-byte hashes. For example, the first full tile at level 0 of Epoch 0 is `/v1/tiles/1/{treeID}/0/0/0` and its two-node prefix is `/v1/tiles/1/{treeID}/0/0/0.p/2`. The service prefix `v1/` is independent of the format number. Serve RAW objects with `application/octet-stream`. Unknown formats and malformed lengths fail closed. Publish authenticated history in the public namespace and isolate staging data. Reject conflicting bytes at the same key. Restore exact bytes from a verified source or stop affected publication.

### 4.2 Incremental Release Collection

For the specified root C=EpochCount, `b ∈ {0,8,16,24}`:

```text
N(b,C) = floor(C / 2^b)          // number of complete nodes at base level
F(b,C) = floor(N(b,C) / 256)     // full tile count
W(b,C) = N(b,C) % 256            // tail width
Required(b,C) = full tiles [0,F) and (tile F, width W) if W>0
```

According to the durable hierarchy defined in §4.3, the cursor calculates the difference between the old and new Count values for the objects, and only generates necessary Partial Tiles that have not been fully published or have an unpublished root width. No additional width is added for each Append or unpublicated root. Taking C=300→350→512→600 as an example: the leaf layer first publishes full0 and `1.p/44`, then adds `1.p/94`, followed by full1, and then `2.p/88`; the old Partial Tiles are permanently retained. The upper layers are calculated based on their respective N values, without erroneous generation due to leaf layer width. Even if the final C=K or actual last count can be restored via a wider object before publication, the precise path of the specification for this RootRef must remain readable (without relying on a variable Manifest in the client). The client is allowed to reuse prefixes of wider Partial/Full Tiles stored locally or accessible. The number of objects, Partial write amplification, and client CPU/bandwidth requirements must be measured empirically; no changes to the selected h=8 or deletion of published versions should be made for cost savings.

### 4.3 Layered Publishing of Cursors and Incremental Workload

According to `(TileFormatVersion, TreeID, Epoch, BaseLevel)` independent persistent object coverage; Envelope according to `(TreeID, Epoch)` independent persistent continuous archive prefix. The following are logical fields, not part of the new public object format:

```go
type TilePublishCursor struct {
    TileFormatVersion uint32
    TreeID        Hash
    Epoch         uint64
    BaseLevel     uint8
    FullTileCount uint64 // [0, FullTileCount) have all passed permanent object validation in S3
    PartialIndex  uint64 // When a "Partial" suffix is present, it equals "FullTileCount".
    PartialWidth  uint16 // 0 indicates no tail; 1..255 indicates the verified maximum tail length
    Generation    uint64 // Local Condition Update and Generation Recovery
}
```

Save the exact keys, width, content identity, verification evidence of completed objects, as well as records of unfinished durable tasks, outside the cursor. `PartialWidth` is only used for tail progress optimization; it cannot prove the existence of a narrower exact partial path, nor can it assume that previous objects are complete based on a larger index, successful upload in one attempt, or a self-reported latest version from the remote side. The Envelope cursor covers only the contiguous range `[0, EnvelopePublishedCount)` of fully verified archived bytes; both it and TilePublishCursor are object-level cursors and do not equate to the RootRef publication progress or target consumption progress.

```text
PlanDelta(C, verifiedCursor, exactObjectLedger):
    for b in [0,8,16,24]:
        F,W = RequiredFullCountAndTailWidth(b,C)
        plan full tiles in [min(F, verifiedCursor[b].FullTileCount), F)
        if W>0 and exact key (b,F,W) not verified:
            plan exact partial (b,F,W)
    plan Envelopes in [min(C, EnvelopePublishedCount), C)
    plan new or missing immutable evidence/root/ref/catalog objects
    return delta + reference to verified prefix coverage and exact dependencies
```

The normal monotonic progression only traverses the aforementioned differences, active tasks, uncompleted tasks, and new authentication materials. If the alternative evidence/form of the old Count requires historical precision, use the precision button to fill in the gaps without reverting to the complete Tile/Envelope cursor. Existing wider objects can be used to generate the required historical precision prefix, but the release still adheres to the precise path guaranteed by §4.2. The cursor/verified object registration is only done after checking the actual bytes and readability in S3 and committing progress atomically (allowing object-by-object or bounded continuous batches); the concurrent Worker/publisher first verifies the level and the actual completed state, and maximum number jumps are prohibited. The frozen task references the verified prefix and its level, records incremental objects, precise tail, and preimages, and does not copy/enumerate the entire historical object set for each new root.

Prefix registration is locally recoverable operational evidence and is not a permanent proof of faultlessness for object storage. Normal releases do not re-execute HEAD/GET/item-wise hashing for all historical objects; independent bounded inspections, spot checks, backups, and full recovery drills verify actual persistence. When missing/damaged objects are detected, affected overrides are isolated, corresponding local availability assumptions are revoked, and accurate objects are restored—no new roots should be published using such overrides until repairs are complete; publicly exposed RootRefs remain unchanged. If cursors/registrations are lost, a continuous prefix is reconstructed from actual objects and authentication history, with full scans being part of the failure recovery path when necessary, but not part of routine normal releases. EX03/EX06/EX13/EX15 verify that requests/readings/verifications when appending fixed deltas do not grow linearly with old history (independent inspections and necessary failure recoveries are counted separately).

## 5. RootRef, authentication materials, and root selection

The Executor stages canonical objects from verified Metis history. The live branch and permanent archive have separate publication eligibility and progress. Both use the following identity rules.

### 5.1 Identity Separation and Object Model

```text
RootIdentity = (SourceDomain, OutboxInstanceID, BridgeVersion,
                EpochCapacity, Epoch, EpochStartNonce,
                EpochCount, RootGlobalCount, Root)  // main §6.10.1
RootIdentityID = Keccak256(abi.encode(DOMAIN_ROOT_IDENTITY, RootIdentity))
EvidenceID     = K(abi.encode(D(ROOT_EVIDENCE), K(RootEvidence)))
RootRef        = abi.encode(RootIdentityID, uint32(TileFormatVersion), EvidenceID)
RootRefID      = K(abi.encode(D(ROOT_REF), K(RootRef)))
```

Use the exact contract §10.2 ABI, checking the approved historical Outbox instance, source domain, bridge version, capacity and Epoch geometry before cache lookup. Anchor or Accepted evidence and offline formats are separate immutable dependencies. New evidence or a different tile format yields a separate RootRef without overwriting the original object. A cache hit authenticates only the root. Still verify membership, current permissions, consumption, fees and principal obligations. Verify all object lengths and content against the authenticated root and approved evidence.

### 5.2 E→M Root Selection

Priority is given to reusing the complete RootIdentity of the selected message from the protected cache in the target chain (actual Storage, complete RootIdentity, and applicable historical domain). A legal cache hit does not require verification of the routing based on the first evidence; this permanent cache remains valid even if the L1Origin record used for the first authentication is evicted. When no hit occurs, the historical Account/Storage MPT from the current available applied L1Origin state is used, following the authentication criteria in §6.10.3 of the specification, covering the current or a sealed Epoch of the configured domain. Verification includes the complete L1Origin identity/StateRoot, Genesis-pinned Hub proxy address and runtime CodeHash, business storage layout, root/count/sealed counts and SourceDomain/K/BridgeVersion; a candidate Anchor that has not yet been applied does not need to be used. If multiple roots are valid, the root with the highest cache availability and lower resource usage is prioritized, followed by the latest available root that covers the required range. A unique root or continuous consumption is not required. For cached roots, the IMT and current state conditions must be recalculated item by item. [ProxyAdmin governance](../protocol/versions.md#governed-l1-proxies) is trusted to preserve historical layout and semantics. No implementation proof participates in opening the Hub state.

E→M AnchorRef binds the fully applied OriginIdentity (including the authentication version); the MPT cache key must contain at least `(SourceNetwork, AnchorRef, StateRoot, OutboxInstance, BridgeVersion, approved layout, normalized StorageProofRequest)`; different states cannot be mixed together, and historical layout/code evidence must remain within the authentication context. The first authentication path checks the anchor availability before signature/broadcast/replacement; when eviction occurs and there is no on-chain root cache, the current available L1Origin is used according to the main specification to prove the applicability of the historical root or the new coverage root, while waiting for missing materials; no general eviction Anchor recovery is provided, and no final state is fabricated. The Executor’s local MPT cache is reconstructable data, and pending tasks are cleaned up via a secure GC after being pinned; the on-chain permanent RootIdentity cache and the long-term recovery obligation for the first authentication preimage remain unchanged.

**BeginBlock and initial authentication timing.** The pre-simulation fixed value represents the currently installed EL state; the next actual NORMAL step first executes the EL conversion that has expired but has not been applied, according to the main specification §3.12.3/§5.6.2, and then applies the projection of the parent Anchor in BeginBlock. Even if the L1 block remains unchanged, changes in the projection authentication version may occupy a new ring position. An initial authentication transaction that has not yet cached the RootIdentity may reference `AnchorRef=A`. If A was evicted from the ring history before this transaction was included, the proof cannot be queried from the source; the hit path that has been legally cached with the RootIdentity no longer relies on A. The CL-only H does not move the EL ring record. The Executor reads the Published and Applied identities, available history records, and applicable `K_origin` from the same authentication CommonHead, to verify the current availability and foreseeable updates of the initial authentication proof. A successful simulation does not guarantee that the records before inclusion will always be retained.

When not cached, prioritize the coverage message and retain the available applied Anchor with a larger remaining amount (taking into account proof construction costs). For sources that are known to be subject to eviction in the next NORMAL phase, select a new root or construct a proof after the new applied Anchor takes effect. If the first authentication source is evicted, rebuild the applicable proof using the current available applied L1Origin as the same legal root, or choose another legal root that still covers the original message; if no material is available, wait. Before signing, broadcasting, and replacement, recheck the applied identity and foreseeable updates, and do not use the unapplied CL Anchor in advance. Updates to the Proof with the same nonce comply with the freezing business intent and responsibility of all signature versions in §9. Actual outer rollback shall not reach a terminal state or Earn. `K_origin` Is configured according to the main specification and active rules; if the first authentication is evicted, retry proof generation, continue using the cached root after the old Anchor is evicted, and for continuous UPDATE, INHERIT/CL-only, and transaction queuing, follow the verification requirements of EX07/EX09/EX11.

#### Develop static object encoding

Let $ D(X) $ be the Keccak-256 hash of the UTF-8 string $ `METIS_X_V1` $. Each tuple is encoded using the standard ABI format, where $ K $ denotes Keccak-256. The $ bytes32 $ in the path uses lowercase $ 0x $ hexadecimal notation, and integers use decimal notation without leading zeros.

| Identity or Object | Encoding |
| --- | --- |
| TileFormatVersion | `uint32(1)` for RAW, height 8 and capacity 256. See §4.1 for full and partial paths. |
| TreeID | `K(abi.encode(D(TREE_ID), sourceDomain, outboxInstanceId, uint32(bridgeVersion), uint64(epochCapacity), uint8(32)))`. BridgeVersion 1 selects the leaf, empty and ordered node rules. |
| RootIdentity | root.bin is the ABI tuple of the contract RootIdentity; the ID follows the contract's naming convention. |
| AcceptedRecord | `record.bin` encodes `(bytes32 batchCommitment, bytes32 proofConfigHash, postAnchor)` with the exact Settlement ABI. |
| RootEvidence | `abi.encode(proof)` with a single dynamic tuple `(uint64 height, bytes32 acceptedID, bytes[] outboxAccount, (bytes[] count, bytes[] root) tree)`. The first word is 32. Empty arrays for direct checkpoint access yield 320 bytes. |
| EvidenceID | `K(abi.encode(D(ROOT_EVIDENCE), K(RootEvidence)))` |
| RootRef | `abi.encode(bytes32 rootIdentityID, uint32 tileFormatVersion, bytes32 evidenceID)` occupies exactly 96 bytes. Reject nonzero padding in the high 28 bytes of the second word. RootRefID is `K(abi.encode(D(ROOT_REF), K(RootRef)))`. |

The [discovery](../../../spec/testvectors/executor/static-discovery.json), [tile](../../../spec/testvectors/imt/tiles.json) and [proof](../../../spec/testvectors/executor/root-proof.json) vectors give the exact paths, reference bytes and batch calldata. Recompute [AcceptedID](../../../contracts/contracts/l1/SettlementRange.sol) as `K(abi.encode(D(ACCEPTED), network, settlementInstance, record.batchCommitment, record.proofConfigHash, record.postAnchor))`. The first record word commits to the ordered list of BatchIDs, including its count even for a singleton. Use the full post-anchor at the final height of the range. H can advance independently of execution height. The Settlement network identifies the Metis network instance. The Registry network is the Ethereum execution genesis hash.

### 5.3 M→E record selection

Read the canonical execution block from the configured CL/EL pair, including the executed parent under Gloas. Pin every query to that block hash with canonicality required. Check chain, genesis, approved proxy accounts and code hashes, registry identity and Settlement instance. Select H with `latestAcceptedHeight()`, then read and recompute that exact record. Recheck prior observations by H and ID. A later endpoint alone does not displace them. Discard an inconsistent read and retry on timeouts or missing RPC data.

Match H, E, BlockID, consensus state root, execution hash and root, Outbox and indexed messages against installed Metis history. If H=1200 and the index ends at 1180, live publication waits. An independently authenticated finalized endpoint may authorize Archive backfill by BlockID to the existing prefix followed by forward verification of every intervening block. This does not advance the node. Halt affected progress on conflict. Keep endpoints without messages. Cover every nonempty Epoch of the configured Outbox through the authenticated endpoint.

For each NORMAL block, verify the execution header and request commitment, then decode the Outbox checkpoint once against the Genesis domain. Match its count and root to the tree reconstructed from authenticated receipts. A CL-only block must preserve the execution anchor and carry no execution material. It inherits the parent checkpoint. For either kind of block at the Archive endpoint, compare the full checkpoint with Accepted before persisting the endpoint or advancing the cursor. Retain the final comparison of the installed snapshot against the complete post-anchor.

Verify a matching current checkpoint directly. A sealed epoch requires the historical account, approved code and count and root storage proofs under that same execution root. Check the bound instance, capacity, domain and sealing count. Reject intermediate partial roots. A protected cache hit only replaces root authentication. All paths verify the exact identity, membership, message and current business checks.

### 5.4 Discovery

Try the covering permanent preference first, then live, other evidence for those identities, and other covering permanent roots. Rebuild the proof for each root. A stale pointer, 404, null, invalid object, missing record, changed ID or disabled path can lead to an alternative or waiting. Permit another mirror and explicit RootRef. Check target canonicality and simulate again before signing.

The static wallet snapshots the configured route and pins one canonical target block per discovery or batch. Every simulation and the returned transaction use that same Dispatcher. Alternate references and explicit ranges in that plan can reuse successful chain, genesis and deployment checks. These include the proxy addresses and runtime code hashes, Dispatcher’s Settlement address, HistoryRegistry address, network and Settlement instance. A new plan repeats those checks even at the same block. Read the root cache for each candidate and verify each required Accepted record and sealed opening independently. After a successful historical opening, the plan can reuse the Outbox address and code hash for other sealed epochs. Each proof must still open the account and storage under its own Accepted state root. Keep all target state reads and simulations bound to the pinned hash with canonicality required.

## 6. Incremental releases, Object Storage, and CDN

### 6.1 Public Data Layout

Paths below are relative to `v1/`. Let `epochDir` be `trees/{treeID}/epochs/{epoch}`.

| Object | Path |
|---|---|
| Complete or exact-width partial tile | §4.1 |
| Canonical Envelope | `{epochDir}/messages/{leafIndex}` |
| AcceptedRecord | `accepted/{acceptedID}/record.bin` |
| RootIdentity | `roots/{rootIdentityID}/root.bin` |
| RootEvidence | `root-evidence/{rootIdentityID}/{evidenceID}.bin` |
| RootRef | `rootrefs/{rootRefID}.bin` |
| First authentication bytes | `first-proofs/{firstEvidenceRef}.bin` |
| Permanent and live preferences | `{epochDir}/latest.json` and `{epochDir}/live.json` |
| Permanent catalogs | `{epochDir}/roots/index.json` and `root-evidence/{rootIdentityID}/index.json` |

Each catalog head points to immutable `pages/{keccak256(raw)}.json` containing a rootRef and optional previous page. Check the original UTF-8 bytes and cap page traversal. Manifests identify tree, epoch, count, tileFormatVersion, rootIdentity, evidence and rootRef. Epoch and count are decimal strings. The format is a JSON integer. Use short TTLs for mutable objects and avoid persistent negative caching. Direct access by reference requires no catalog service.

### 6.2 Publication and recovery

Persist intent and dependencies before any upload. Bind the publication ledger to one S3 region, endpoint and bucket. Create immutable keys conditionally, verify exact bytes, width and metadata in that bucket and reconcile unknown PUT outcomes by readback. Keep every published preimage permanently, including withdrawn references, superseded partial tiles and orphaned first proofs. A width-150 tile cannot discharge a width-100 obligation.

* **Live** schedules immediately, coalescing pending work within an epoch. Equal counts may have distinct evidence. Recheck the recorded canonical block on each poll, including after restart.
  * If the block is absent from this branch or no block was recorded, invalidate the branch cursor and discard live staging and coverage progress. Recheck every published and uncertain reference, including earlier instances and epochs above the new head. An uncertain canonical view cannot authorize withdrawal.
  * Restore the highest surviving acknowledged predecessor for each displaced pointer or withdraw to JSON `null`, including at Genesis. If the predecessor cannot be verified, retain its RootRef for retry before forgetting the displaced intent. Record the new branch only after completing withdrawals and persisting outstanding repairs.
  * Accepted records are append-only on a verified extension. Retry only outstanding predecessors and preserve the new branch's staging progress. Reuse sealed epochs only after the full prefix has been verified in S3. Report outstanding repairs alongside later failures in the same pass. A newly installed endpoint may publish while a predecessor is unavailable.
  * Compare the expected reference and storage version on each CAS attempt and recheck canonicality before writing. A repair can replace a displaced reference or an explicit `null`. A different publication wins. A missing pointer with an acknowledged predecessor remains an error until the withdrawal is restored or an eligible endpoint publishes. Before redirecting a pointer to an acknowledged RootRef, verify its exact preimage in the bucket. This check relies on continued retention of the remaining dependencies.
* **Permanent** requires independently verified native evidence for the endpoint, historical bindings, exact frozen bytes and verified S3 dependencies. Bound collection by the first deadline. Sync each immutable catalog page to the local ledger before upload, verify it in S3 before CAS and merge concurrent changes. On retry of a frozen append, reconcile the original catalog links up to the append anchor before completing missing membership. Restore a missing page only from bytes matching its digest. A missing preimage or conflicting object blocks repair. Never decrease latest count. Add lower counts and alternative evidence to history. Register only verified continuous prefixes across epochs. Rebuild from verified archival tasks. Check a one-shot archive request before freezing its task and freeze before the first PUT. Repair only a completed task with the exact manifest and height. Repair does not advance either upload cursor. A public live object grants no permanent completion or cursor progress.
* **Both** retain independent pending work. Reuse verified bytes when a live reference qualifies for permanent publication. Persist its promotion task before the first PUT and keep it pending across live withdrawals. When native evidence authenticates that height, freeze the exact RootRef for a matching AcceptedID even if the sealed epoch already has an archived proof. A different authenticated AcceptedID retires the pending task and leaves its immutable material intact. A disabled execution route cannot invalidate authenticated historical material. Keep missing proofs pending and stop affected publication on conflicts. Before upgrades prove that every pending message, refund and liability retains an executable path via a protected cache or alternative proof.

### 6.3 First authentication

The first Ethereum cache insertion emits the full canonical tuple including calls made by third parties or inside another contract, batches and WAITING. Match its Keccak digest to the protected cache at the pinned block. Index branch associations separately from permanent bytes and rebuild them after rollback. Independent archival evidence for the same identity may have a different digest. Require neither a first call nor a test transaction to archive a root. Report missing first bytes independently of permanent progress.

## 7. Client-side Proof Construction

### 7.1 Node Resolver

Specify RootRef to fix C=EpochCount, TreeID, Epoch, and TileFormatVersion. This verifies the identity and count of the full root. Only nodes within the valid depth range are parsed; all multiplications and shifts are bounded. Requests for auxiliary nodes (level 0..31) are calculated recursively using the following method. The root level32 is only used for full recalculation or reconciliation with Frontier. It cannot directly return RootRef.Root as the calculation result.

```text
ResolveNode(level, index, C):
    require 0 <= level <= 32 and 0 <= index < 2^(32-level)
    start = index * 2^level; end = start + 2^level
    if start >= C: return CanonicalEmptyHash(level)
    if end <= C and level < 32:
        b = floor(level / 8)*8; delta = level-b
        first = index * 2^delta
        tile = floor(first/256); offset = first%256; n = 2^delta
        N = floor(C/2^b); requiredWidth = min(256, N-tile*256)
        require offset+n <= requiredWidth
        hashes = ReadTileOrVerifiedPrefix(b, tile, requiredWidth)[offset:offset+n]
        return FoldCompleteSubtree(hashes, delta) // left/right Keccak, delta=0 returns hash
    // either partially filled, or full root level 32: derive, never fetch a level32 tile
    require level > 0
    return Keccak256(ResolveNode(level-1, index*2,C) ||
                     ResolveNode(level-1, index*2+1,C))
```

The base alignment of a complete node ensures that the required consecutive 2^delta Hash does not cross a Tile; when the required prefix is sufficient, it is allowed to use a wider valid object at the same coordinate, and the Hash after borrowing C for filling historical boundaries will never be used; the unverified suffix of the wider object remains untrustworthy. The boundary is recursively divided into complete subtrees and empty subtrees. Cases where K is not a perfect square, there are no complete nodes at the upper level, the value reaches 2^32, and the mixing of historical C and new widths are all included in the testing. The client first calculates the budget-based/duplication request positions, and can download in parallel, with limits on the maximum number of Tile/Envelope/Proof requests, bytes, and CPU; Go and TS use the same specification for empty values, and Keccak and integer rules.

### 7.2 Single Leaf and Contiguous RangeProof

```text
BuildRangeProof(rootRef,startNonce,k):
    verify RootIdentity consistency and historical BridgeVersion
    s = startNonce - EpochStartNonce (checked)
    require k>0, s<C, k<=C-s
    load full canonical Envelope for nonce startNonce..startNonce+k-1
    known = map indexed at s+i -> CanonicalLeafHash(envelope_i)
    aux = []
    for level=0..31:
        next = {}
        for each pair intersecting known in increasing left index:
            for missing child (in canonical order):
                value = ResolveNode(level, missingIndex, C); append aux(value)
            next[parentIndex] = Keccak256(left || right)
        known = next
    require known == {0: RootIdentity.Root}
    return canonical full Envelopes and aux in required order
```

Single-leaf walk k=1 logical OR historical rules specifies the single-leaf encoding; direction/version/Nonce/position/leaf identity and real Envelope verification. RangeProof can only be continuous leaves within the same Epoch and RootIdentity, not across Epochs or discontinuous segments. It does not arbitrarily omit specification empty nodes, change auxiliary order, or introduce arbitrary flags. The main specification §6.11 requires explicit empty auxiliary hash, full consumption, and rejection of redundancy/disordered arrangements; the number of auxiliary keys per document is conservatively ≤64 (actually based on position), and the resource limit is fixed according to the applicable BridgeVersion. If Proof is successful, only the members are authenticated. For RootRef, independent authentication must be obtained simultaneously to establish a trusted cache; the target Solidity still verifies the complete Proof and current business operations.

### 7.3 Client Caching and SDK API

Raw Tile Cache is separate from Verified Node Cache. Unverified RootRef values are recalculated for internal consistency only; only an independently verified RootIdentity and a successful full membership proof can verify the actual used full subtree and the verified input nodes. It records the tree domain,Epoch,BridgeVersion,level/index,hash, and the source of the authentication root/evidence; unverified Tiles/suffixes are not promoted to trusted status, nor are they granted access based on the same path/HTTPS or content hash. Dynamic boundary nodes are cached based on the specific C/RootIdentity or recalculated directly; cross-root marking cannot be marked as stable. Fully stable nodes can be reused across the same authentication history; if the real authentication history conflicts, the process stops. Incorrect caches can be isolated and retrieved from alternative sources; if verification fails, no signing or execution occurs. The SDK does not need to persist the entire tree, and the browser can cache according to resource policies.

The [Go delivery client](../../../sdk/bridgeclient/plan.go) derives the tree and Epoch capacity from the approved network. `PlanDelivery` takes ordered source intervals and returns a single unsigned transaction. Split at Epoch boundaries, deduplicate roots by full identity in first-use order and reject duplicate source positions. If splitting exceeds 32 ranges or 256 messages, `SplitRequired` identifies the first excluded position. Only the caller can authorize separate transactions. `PlanProtectedGeneric` accepts one source nonce and requires a successful Generic target call.

A caller can pin an immutable RootRef for any single-Epoch interval and optionally supply its saved membership proof. Only unpinned intervals use discovery. Check the reference, approved tree, canonical Envelope nonces and membership for every interval, including a second interval with the same root. Recompute MessageIDs and charge saved Envelopes to the same byte budget. The first authentication of a RootIdentity within this plan determines its reported reference and opening. No authentication carries over to a new plan. A saved proof removes static reads on a cache hit. A miss still requires the exact evidence and Accepted record.

One plan shares a budget for static HTTP requests, catalog pages and Envelope bytes across mirrors and Epochs. The HTTP counter includes redirects and Tiles. Ethereum RPC reads use the plan deadline. The Go client uses the caller’s deadline when present and otherwise sets 30 seconds. A different opening for the same root must pass the same checks as the preferred opening.

Go serves the Executor, CLI and independent clients. TypeScript serves browsers, Node.js and dApps. For sends, bind the authorized source domain, mapping commitments, fee version and exact value to the reviewed quote. ERC20 approvals name the L1 BridgeEscrow for locks or L2Outbox for burns. An instance or fee change requires a new quote and confirmation.

For execution, obtain a covering RootRef, validate its identity, open the Envelope and verify the range using static Tiles. Read the exact root cache at the approved Dispatcher in a pinned canonical view. On a miss, verify the Accepted record and any historical opening, then include the evidence in the execution call. Simulate the exact calldata and destination at that block with the intended payer, gas limit and EIP-1559 fees. The Go client returns no signable data if simulation reverts or the pinned block loses canonicality before return. Ordinary simulation can succeed with a waiting or failed message. Recheck the block, permissions, fees and message state before signing. The wallet authorizes and funds the transaction. Local membership verification alone cannot establish Ethereum finality. Follow §6.1 when a reference is stale or lacks coverage. An immutable root always retains its original count.

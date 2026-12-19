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
| TreeID | The identity of the chain-side message tree is derived from the full SourceDomain, OutboxInstance, CommitmentVersion, EpochCapacity, and other specification tree identities; it does not include Root, Anchor, or AcceptedID |
| EpochCount / RootGlobalCount | Inherit from main specification §6.10; count corresponding to the root rather than the latest Outbox count |
| StableNode / Frontier | Immutable Hash of the fully filled subtree / Incremental calculation state for the current append boundary |
| TileProfileID / TileRef | Independent chain data format identity / Object positioning with specified tree, Epoch, layer, tile position, and width |
| RootIdentity / AuthenticationEvidence | The primary specification's unique root semantics / specific historical evidence authenticating this root; many-to-one is allowed without altering the root identity |
| RootRef | Immutable root, TileProfile, and evidence location combination; used for client construction and authentication, not added to the chain |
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
    R --> O["Permanent Object Storage + Redundant Mirrors"]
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

Configuration for independently running, validated Ethereum CL/EL, Metis Full/Archive Node, verification of network/G Genesis/historical Profile and deployment Manifest; connections use protected RPC/local IPC or bounded public historical services. The trusted read boundary is the configured independent verification node, not arbitrary remote `eth_getLogs`, `finalized`, `safe`, Head self-reporting or Peer majority. The service does not re-implement the full node; when data is obtained from untrusted sources, verification is based on authenticated Header/StateRoot/ReceiptRoot and actual historical code and specification proof; if not confirmed, no action is taken. Ordinary RPC is only used for transmission or query optimization. Each historical read uses a fixed real block Hash/root or equivalent authenticated read handle, and the use of multiple constantly changing latest values is prohibited.

Metis RPC safe and finalized tags resolve only installed anchors under the rules in DA/ZK §13.1. Neither tag selects the Ethereum execution record. Recheck the exact branch record and deployment at the chosen block.

| Logical Input | Content and Responsibilities |
|---|---|
| `ReadEthereumView()` / `ReadFinalizedBlock(ref)` | Independent Ethereum verification results, parent-child and historical forks, complete transaction/receipt, proof-of-state capability; Finalized source index does not process unfinalized leaves |
| `ReadCommonHead()` / `ReadCommittedRange(parent,H,budget)` | Through the protected cross-process reading adapter, obtain the common Head, continuous H, and actual NORMAL execution anchor as defined in P2P §8.5. Only verified jointly installed history can be indexed; no candidate or partially installed data is used. |
| `ReadExecutionBlock(blockRef)` / `ReadReceipts(blockRef)` | True historical EVM blocks and complete receipts/logs; verify according to the corresponding transaction/receipt commitments based on the header, rather than relying solely on filtered results to prove completeness. |
| `ReadOutboxState(blockRef,instance)` / `BuildAccountStorageProof(...)` | Details of the actual contract/historical implementation, layout, current and sealed root, counters, and instance shutdown status under StateRoot authentication; provides complete authentication materials |
| `ReadAcceptedRef()` and native evidence | Exact branch record for live use. Independent finalized proof for permanent publication and backfill. |
| `ReadTargetView()` | Permissions, root cache, final state, balance, decommissioned, paid, inclusion of fees and transactions in the system; L2 uses a common Head, and separately reads CL Published L1Anchor and EL Applied L1Origin/available historical records; L1 allows the current unfinalized view and reconciliation with Reorg |

Specific RPC/API/export Schema is pending finalization; the complete OriginIdentity (including authentication version) is required for historical query binding based on Applied L1Origin, and records cannot be selected solely based on Number/Hash. Notifications such as Event `CommonHeadUpdated`, FinalityTracker, L1 new blocks, and WebSocket Log only trigger replenishment. During notifications of duplicates, losses, merges, or out-of-order situations, the authentication view is read periodically, and the data is continuously filled in from the durable Cursor, without permanent lag or rollback of already authenticated history.

**Cross-process read closure (Executor-side adaptation contract).** `ReadCommonHead` is the logical entry point for atomic snapshots within a node, without assuming that an external RPC method with the same name already exists. The Executor’s reading adapter must pin the network/Genesis, actual H/E/BlockID/execution Hash/StateRoot, historical Profile, and serviceable range at request start. It uses fixed-hash queries from a configured validating node, checked historical read handles, or verifiable archives. Segmented reading returns a clear continuous prefix, actual parent and end identities, length, and termination reasons; responses spanning multiple `latest` values are not concatenated into a single snapshot. Node notifications only trigger a re-read of authenticated snapshots, without transmitting internal database pointers or elevating authority. Specific cross-process transmission, authentication, resources, and version negotiation are handled according to the actual interface freeze; no new P2P Wire, core ACL, or direct database access are added.

For accepted blocks, complete receipts/Envelopes, necessary historical states or MPTs, the Executor must first obtain a durable local preimage, or confirm that there is a physically accessible and clearly documented historical reference with a defined retention period/responsibility; the reference method must be coordinated with the provider’s pruning strategy (pin/lease or equivalent retention agreement). If the source GC may complete earlier than the reading end and retention cannot be confirmed, copy and verify the necessary data first; if the data is missing, return `UNAVAILABLE` and fill it from the verified archive, without skipping height/nonce. The retention period covers index submission and all pending task dependencies; if renewal fails, a secure copy is performed or acceptance is paused first; only after actual verification of other durable copies and dependency handover will the retention be released. The reading adapter and the provider jointly freeze the actual retention agreement; the Executor verifies access conditions and does not rely on unimplemented and unaccepted remote pin interfaces.

The Ethereum index uses the Genesis Hub and Dispatcher bindings for all historical blocks. Check each `Upgraded` event from either proxy against its fixed implementation before committing the block, including the initial deployment event. Reject a different implementation even if a later event restores the pinned address. Authenticate the proxy account, implementation slot and implementation account against the same state root when opening Hub state or Dispatcher refund evidence. Local index data cannot authorize a replacement.

### 2.2 Continuous Index and Original Text Extraction

For each direction, network, and historical Outbox instance, there is an independent key space; historical instances are retained permanently. The logical SourceCursor records at least the network instance/Genesis, OutboxInstance, historical Profile, last scanned block Number/Hash (L2 also includes H, ConsensusBlockID, E, ExecutionBlockHash, and the installation identity), IndexedCount, current Epoch/Count/Root, Frontier/archive root, and commit level. Even if there are no messages, the verified scanning progress is recorded; L2 CL-only H inherits E/IMT, and no Receipt is fabricated.

```text
IndexNextBlock(verifiedParent, block):
    verify authenticated identity, continuity, profile and actual committed/finalized status
    acquire complete canonical transactions, receipts and required execution data
    select actual successful Outbox appends in transaction/log/append order
    verify source address, historical implementation and canonical Envelope semantics
    require exact expected SourceNonce for each append
    derive MessageID and leaf from full Envelope, not a supplied leaf hash
    append into isolated IMT update; handle rollover and instance close exactly
    compare resulting count/root and affected sealed/final roots to authenticated Outbox state
    persist atomic block index update + cursor with sync; then signal progress
```

The event is merely a positioning/extraction interface and cannot replace the actual lock resources/fees and actual appends with the success of logs or the self-report of SourceNonce. Events that have activated ABI cannot provide a complete Envelope; they must rely on deterministic preimages (including indirect calls) derived from actual transactions, verified Replays, execution outputs, etc., to verify the corresponding historical state. Missing fields are not guessed, but rather inferred based on the outer target of calldata or event hash. T17/T18/T25 ensure the complete recoverable nature of historical outputs. When filtering logs as a fast path, continuous SourceNonce and authentication root/count are still verified. The complete data path can verify ReceiptRoot and the association with the original transaction. If the original text, blocks, root mismatch, incorrect historical code, or insufficient resources are present, the corresponding index is paused for repair. Incorrect source input is rejected first, and real historical conflicts are not automatically triggered due to ordinary RPC conflicts. Actual conflicts in authentication history are stopped safely according to the main specification.

The source reading adapter freezes the deterministic extraction rules and verification vectors of the `RecoverCanonicalEnvelope(blockRef, appendPosition)` profile based on the actual historical profile. Events that can recover all canonical bytes from the active ABI with a complete authentication receipt are prioritized; if an event only provides a summary or missing fields, the verifiable Replay/execution output or other clear deterministic recovery paths defined by the profile are used. Indirect calls, multiple appends within the same transaction, historical upgrades, and source GC must demonstrate full recoverability; no RPC Trace, self-reported calldata, or permanent online Trace services are considered the only reliable source. The on-chain event ABI and verifiable Replay/execution output are defined by the corresponding historical profile and the T17/T18 interfaces; the source reading adapter recovers according to these rules, and if the output cannot be closed, it reports that the interface dependency is incomplete and blocks the corresponding Executor acceptance without creating an Envelope.

### 2.3 Progress and Backtracking

E→M source only follows finalized successors; actual execution requires verification of L1Origin and cache applied by L2. The current CL Published Anchor cannot be used until it is applied. M→E is pre-built from CommonHead. L1 has not been finalized, and Reorg only reverts external derived indices such as Accepted/authentication tasks, but does not revert the already authenticated Metis history. When Accepted is higher than the local H, it is first filled in, followed by verification of H/E, BlockID/execution root, and Outbox identities. Messages that have been skipped cannot be directly inferred from Snapshot; from Genesis/instance activation boundaries, existing authenticated continuous indices, and archive recovery gaps, authenticated reconstruction is allowed. Legacy is the same as ChainID; old trees/signatures/history are not merged.

IndexedCount only represents all previously available and authenticated counts;AuthenticatedCount/PublishedCount are derived from the actual continuous coverage. The coverage intervals are stored under Epoch/RootIdentity categories, and the maximum tail count cannot cover forgiveness of old Epochs or unpublished gaps. Separate records can be retained for historical authenticated root coverages; the current enforceability is rechecked against the target state. There is no ExecutedCursor. Real finality conflicts or authenticated Metis historical conflicts do not automatically switch between states or modify Tiles. Evidence is saved, and unsafe operations affected by these conflicts are stopped; public error data cannot be fabricated to create conflicts.
## 3. Incremental IMT and permanent nodes

### 3.1 Trees and Arithmetic

Strictly inherit from the main specifications §6.1.1, §6.10–6.11 and the smart contract section §8–10: the same Outbox instance has a fixed complete SourceDomain, message/commitment version, K, and tree rules; any semantic change results in a new instance/new domain, while the old instance’s root, original text, and Tile path are permanently preserved; the leaf is derived from the complete Canonical Envelope and the specification leaf domain, the parent node is `Keccak256(left || right)` (a SHA-256 log tree that is not SHA3-256 or SumDB); empty nodes originate from a historical CommitmentVersion. The fixed d=32, K=EpochCapacity (1≤K≤2^32), with no assumption that K is a power of two, and K is not treated as tree depth. `globalCount=0` corresponds to epoch=0, count=0; otherwise, `epoch=(globalCount-1)/K` uses floor division, `epochCount=globalCount-epoch*K` uses the corresponding method. The message nonce corresponds to `epoch=nonce/K, index=nonce%K`; `EpochStartNonce=epoch*K` and `RootGlobalCount=EpochStartNonce+EpochCount`. All operations are bounded, and a check is performed on the global overflow of uint64 counts. The width can represent 2^32 (TS counts use bigint or equivalent exact integers, and using Number to represent uint64 is prohibited). The full tree has not yet undergone a rollover, and the RootIdentity with which the root is later sealed is the same.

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

Logic Frontier stores the complete subtree required for the binary decomposition of each count (with a special case of level32 using a value of 2^32 full), and the specific internal layout is pending finalization. A single append operation uses O(d) hashing; batch appends and failed rollbacks are not advanced. The entire tree is not rewritten for each historical root. The stable layers 0, 8, 16, and 24 are physically saved, while other stable layers are determined based on the ordered nodes within a Tile. The level32 root is verified using the actual RootIdentity/Frontier and the complete nodes; the level32 Tile is not made publicly available. If K is less than 2^32 or the final shutdown of the instance results in a partial root, the specification uses an empty-filling semantics for the retained count, without creating an artificial Append operation. Nodes from old instances or sealed Epochs, as well as their preimages, remain recoverable. The main specification’s constraints on K and the boundaries of historical upgrades are not affected by the TileProfile.
## 4. Immutable Merkle Tiles

### 4.1 Fixed Layering and Encoding

Adopting the immutable tiles, tail Partial Tiles, incremental publishing, and client assembly concepts from Go’s `sumdb/tlog`; it does not reuse its log tree hashing, signing, consistency proof, or tree structure. V1 fixes `TileHeight=8` and `TileCapacity=256`, with the physical layer being 0/8/16/24 (each node covering 1/256/65536/16777216 leaves). The middle layer enables deterministic recovery. `TileProfileID` is separate from `SourceProtocol/CommitmentVersion`, and upgrading the Tile format must not alter the messages or root; older Profiles remain permanently readable.

```go
// logical types; canonical encoding and hash domains frozen in TileProfile
// Width must represent 256; Epoch and TileIndex use checked uint64.
type TileRef struct {
    TileProfileID Hash
    TreeID        Hash
    Epoch         uint64
    BaseLevel     uint8
    TileIndex     uint64
    Width         uint16
}
```

`TreeID` Uses a Keccak-256 algorithm with an independent domain for encoding the specification, binding all parameters such as SourceDomain, OutboxInstance, CommitmentVersion, K, tree depth, and applicable leaf/node/empty tree rules (derived from historical commitment versions). It is not affected by Anchor/AcceptedID, variable permissions, or layout upgrades that alter the commitment identity. [Development Encoding and Domain](#develop-static-object-encoding) defines the specific preimage of this profile. Tile bytes = `Hash[0] || ... || Hash[Width-1]`, with exactly 32 bytes per hash. The index of the actual node is incremented via `TileIndex*256+j`, and there are no SSZ/JSON/Header/additional leaf or trailing bytes, nor an internal root. The total length is 8192 bytes; Partial `32*Width`, where 1≤Width<256; If Width=0, no object is generated. The raw bytes remain fixed (if HTTP transmission encoding is used, the original bytes must be restored). The client verifies the actual length, valid level, width, position, and resource limit.

```text
/v1/tiles/{tileProfileID}/{treeID}/{epoch}/{baseLevel}/{tileIndex}
/v1/tiles/{tileProfileID}/{treeID}/{epoch}/{baseLevel}/{tileIndex}.p/{width}
```

The above describes the logical path structure. Specification numbers/hex codes, path segmentation, and Content-Type must await the freeze of the TileProfile. No ambiguity from aliases or path traversal is allowed. Complete Tiles use non-suffixed specification paths. Partial Tiles only store the prefix of stable nodes; they never include filler nodes. The path does not contain Root/RootCount/AcceptedID. The M→E finalization of the public namespace only allows authenticated specification histories, and pre-built/unpublished data is isolated. If the content at the same path is different, coverage is not allowed. After verifying the source, recovery or safe shutdown can be performed, and CDN cache refresh cannot cover conflicts.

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

According to `(TileProfileID, TreeID, Epoch, BaseLevel)` independent persistent object coverage; Envelope according to `(TreeID, Epoch)` independent persistent continuous archive prefix. The following are logical fields, not part of the new public object format:

```go
type TilePublishCursor struct {
    TileProfileID Hash
    TreeID        Hash
    Epoch         uint64
    BaseLevel     uint8
    FullTileCount uint64 // [0, FullTileCount) have all completed permanent object validation and redundancy
    PartialIndex  uint64 // When a "Partial" suffix is present, it equals "FullTileCount".
    PartialWidth  uint16 // 0 indicates no tail; 1..255 indicates the verified maximum tail length
    Generation    uint64 // Local Condition Update and Generation Recovery
}
```

Save the exact keys, width, content identity, verification/redundancy evidence of completed objects, as well as records of unfinished durable tasks, outside the cursor. `PartialWidth` is only used for tail progress optimization; it cannot prove the existence of a narrower exact partial path, nor can it assume that previous objects are complete based on a larger index, successful upload in one attempt, or a self-reported latest version from the remote side. The Envelope cursor covers only the contiguous range `[0, EnvelopePublishedCount)` of fully verified and redundantly archived bytes; both it and TilePublishCursor are object-level cursors and do not equate to the RootRef publication progress or target consumption progress.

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

The normal monotonic progression only traverses the aforementioned differences, active tasks, uncompleted tasks, and new authentication materials. If the alternative evidence/form of the old Count requires historical precision, use the precision button to fill in the gaps without reverting to the complete Tile/Envelope cursor. Existing wider objects can be used to generate the required historical precision prefix, but the release still adheres to the precise path guaranteed by §4.2. The cursor/verified object registration is only done after checking the actual bytes, readability, and redundant atomic submissions (allowing object-by-object or bounded continuous batches); the concurrent Worker/publisher first verifies the level and the actual completed state, and maximum number jumps are prohibited. The frozen task references the verified prefix and its level, records incremental objects, precise tail, and preimages, and does not copy/enumerate the entire historical object set for each new root.

Prefix registration is locally recoverable operational evidence and is not a permanent proof of faultlessness for object storage. Normal releases do not re-execute HEAD/GET/item-wise hashing for all historical objects; independent bounded inspections, spot checks, backups, and full recovery drills verify actual persistence. When missing/damaged objects are detected, affected overrides are isolated, corresponding local availability assumptions are revoked, and accurate objects are restored—no new roots should be published using such overrides until repairs are complete; publicly exposed RootRefs remain unchanged. If cursors/registrations are lost, a continuous prefix is reconstructed from actual objects and authentication history, with full scans being part of the failure recovery path when necessary, but not part of routine normal releases. EX03/EX06/EX13/EX15 verify that requests/readings/verifications when appending fixed deltas do not grow linearly with old history (independent inspections and necessary failure recoveries are counted separately).

## 5. RootRef, authentication materials, and root selection

The Executor stages canonical objects from verified Metis history. The live branch and permanent archive have separate publication eligibility and progress. Both use the following identity rules.

### 5.1 Identity Separation and Object Model

```text
RootIdentity = (SourceDomain, OutboxInstance, CommitmentVersion,
                EpochCapacity, Epoch, EpochStartNonce,
                EpochCount, RootGlobalCount, Root)  // main §6.10.1
RootIdentityID = Keccak256(abi.encode(DOMAIN_ROOT_IDENTITY, RootIdentity))
EvidenceID     = Keccak256(CanonicalEncode(DOMAIN_EVIDENCE_ID,
                                           evidence descriptor and content identities))
RootRef        = (RootIdentity, TileProfileID, EvidenceRef)
RootRefID      = Keccak256(CanonicalEncode(DOMAIN_ROOT_REF, RootRef))
```

RootIdentityID is the same canonical Keccak-256/ABI identity defined by main specification §6.10.1 and System Contract Specification §10.2; it strictly follows the field order and actual bit-width encoding of the contract RootIdentity. No separate identity should be assigned due to differences in TileProfile, Anchor, Accepted, or evidence. EvidenceID/RootRefID are independent off-chain references, and the canonical fields and domains of the development Profile are as described in [Static Object Encoding](#develop-static-object-encoding). These off-chain references do not replace the actual root authentication in Solidity. EvidenceRef binds to a specific AnchorRef or AcceptedRef, actual proof, and historical Profile, as well as an immutable dependency object identity. RootRef is immutable; the root and evidence are independent, and adding a new evidence generates a new RootRefID without overwriting the original object or changing RootIdentityID. Changes to TileProfile also generate an independent RootRef. The physical cache of root authentication only attests to immutable facts and does not represent current business permissions, consumption, or funds. All published objects must have an verifiable length/content identity and a applicable Codec; the Tile itself is verified through the certified root, and does not trust summaries declared solely by the publisher.

### 5.2 E→M Root Selection

Priority is given to reusing the complete RootIdentity of the selected message from the protected cache in the target chain (actual Storage, complete RootIdentity, and applicable historical domain). A legal cache hit does not require verification of the routing based on the first evidence; this permanent cache remains valid even if the L1Origin record used for the first authentication is evicted. When no hit occurs, the historical Account/Storage MPT from the current available applied L1Origin state is used, following the authentication criteria in §6.10.3 of the specification, covering the current or a sealed Epoch of the configured domain. Verification includes the complete L1Origin identity/StateRoot, Outbox address, actual historical CodeHash, proxy implementation and layout, root/count/sealed counts, SourceDomain/K/CommitmentVersion; a candidate Anchor that has not yet been applied does not need to be used. If multiple roots are valid, the root with the highest cache availability and lower resource usage is prioritized, followed by the latest available root that covers the required range. A unique root or continuous consumption is not required. For cached roots, the IMT and current state conditions must be recalculated item by item.

E→M AnchorRef binds the fully applied OriginIdentity (including the authentication version); the MPT cache key must contain at least `(SourceNetwork, AnchorRef, StateRoot, OutboxInstance, HistoricalProfileID, normalized StorageProofRequest)`; different states cannot be mixed together, and historical layout/code evidence must remain within the authentication context. The first authentication path checks the anchor availability before signature/broadcast/replacement; when eviction occurs and there is no on-chain root cache, the current available L1Origin is used according to the main specification to prove the applicability of the historical root or the new coverage root, while waiting for missing materials; no general eviction Anchor recovery is provided, and no final state is fabricated. The Executor’s local MPT cache is reconstructable data, and pending tasks are cleaned up via a secure GC after being pinned; the on-chain permanent RootIdentity cache and the long-term recovery obligation for the first authentication preimage remain unchanged.

**BeginBlock and initial authentication timing.** The pre-simulation fixed value represents the currently installed EL state; the next actual NORMAL step first executes the EL conversion that has expired but has not been applied, according to the main specification §3.12.3/§5.6.2, and then applies the projection of the parent Anchor in BeginBlock. Even if the L1 block remains unchanged, changes in the projection authentication version may occupy a new ring position. An initial authentication transaction that has not yet cached the RootIdentity may reference `AnchorRef=A`. If A was evicted from the ring history before this transaction was included, the proof cannot be queried from the source; the hit path that has been legally cached with the RootIdentity no longer relies on A. The CL-only H does not move the EL ring record. The Executor reads the Published and Applied identities, available history records, and applicable `K_origin` from the same authentication CommonHead, to verify the current availability and foreseeable updates of the initial authentication proof. A successful simulation does not guarantee that the records before inclusion will always be retained.

When not cached, prioritize the coverage message and retain the available applied Anchor with a larger remaining amount (taking into account proof construction costs). For sources that are known to be subject to eviction in the next NORMAL phase, select a new root or construct a proof after the new applied Anchor takes effect. If the first authentication source is evicted, rebuild the applicable proof using the current available applied L1Origin as the same legal root, or choose another legal root that still covers the original message; if no material is available, wait. Before signing, broadcasting, and replacement, recheck the applied identity and foreseeable updates, and do not use the unapplied CL Anchor in advance. Updates to the Proof with the same nonce comply with the freezing business intent and responsibility of all signature versions in §9. Actual outer rollback shall not reach a terminal state or Earn. `K_origin` Is configured according to the main specification and Activated Profile; if the first authentication is evicted, retry proof generation, continue using the cached root after the old Anchor is evicted, and for continuous UPDATE, INHERIT/CL-only, and transaction queuing, follow the verification requirements of EX07/EX09/EX11.

#### Develop static object encoding

Let $ D(X) $ be the Keccak-256 hash of the UTF-8 string $ `METIS_X_V1` $. Each tuple is encoded using the standard ABI format, where $ K $ denotes Keccak-256. The $ bytes32 $ in the path uses lowercase $ 0x $ hexadecimal notation, and integers use decimal notation without leading zeros.

| Identity or Object | Encoding |
| --- | --- |
| TileProfile | D(TILE_H8_RAW), h=8. For complete and partial tile paths, follow Executor §4.1, with bytes concatenated in node order. |
| TreeID | K(abi.encode(D(TREE_ID), sourceDomain, outboxInstanceId, uint32(commitmentVersion), uint64(epochCapacity), uint8(32))). Commitment version 1 determines leaf, null, and ordered node hashes. |
| RootIdentity | root.bin is the ABI tuple of the contract RootIdentity; the ID follows the contract's naming convention. |
| AcceptedRecord | record.bin is the ABI encoding for batchID, settlementProfileID, and postAnchor. AcceptedID is bound to the Settlement domain, which corresponds to the aforementioned fields. |
| RootEvidence | `abi.encode(proof)` with a single dynamic tuple `(uint64 height, bytes32 acceptedID, bytes[] outboxAccount, (bytes[] count, bytes[] root) tree)`. The first word is 32. Empty arrays for direct checkpoint access yield 320 bytes. |
| EvidenceID | `K(abi.encode(D(ROOT_EVIDENCE), K(RootEvidence)))` |
| RootRef | `abi.encode(rootIdentityID, tileProfileID, evidenceID)` (96 bytes). RootRefID is `K(abi.encode(D(ROOT_REF), K(RootRef)))`. |

See the [discovery](../../../spec/testvectors/executor/static-discovery.json) and [root proof](../../../spec/testvectors/executor/root-proof.json) vectors. Recompute AcceptedID from the Metis network instance, Settlement instance, BatchID, Profile and entire postAnchor under D(ACCEPTED). The Registry network is the Ethereum execution genesis hash. H is the consensus height and can advance independently of execution height.

### 5.3 M→E record selection

Read the canonical execution block from the configured CL/EL pair, including the executed parent under Gloas. Pin every query to that block hash with canonicality required. Check chain, genesis, approved proxies and implementation code, configuration, instances and Profile. Select H with `latestAcceptedHeight()`, then read and recompute that exact record. Recheck prior observations by H and ID. A later endpoint alone does not displace them. Discard an inconsistent read and retry on timeouts or missing RPC data.

Match H, E, BlockID, consensus state root, execution hash and root, Outbox and indexed messages against installed Metis history. If H=1200 and the index ends at 1180, live publication waits. An independently authenticated finalized endpoint may authorize Archive backfill by BlockID to the existing prefix followed by forward verification of every intervening block. This does not advance the node. Halt affected progress on conflict. Keep endpoints without messages. Cover every nonempty Epoch of the configured Outbox through the authenticated endpoint.

For each NORMAL block, verify the execution header and request commitment, then decode the Outbox checkpoint once against the Genesis domain. Match its count and root to the tree reconstructed from authenticated receipts. A CL-only block must preserve the execution anchor and carry no execution material. It inherits the parent checkpoint. For either kind of block at the Archive endpoint, compare the full checkpoint with Accepted before persisting the endpoint or advancing the cursor. Retain the final comparison of the installed snapshot against the complete post-anchor.

Verify a matching current checkpoint directly. A sealed epoch requires the historical account, approved code and count and root storage proofs under that same execution root. Check the bound instance, capacity, domain and sealing count. Reject intermediate partial roots. A protected cache hit only replaces root authentication. All paths verify the exact identity, membership, message and current business checks.

### 5.4 Discovery

Try the covering permanent preference first, then live, other evidence for those identities, and other covering permanent roots. Rebuild the proof for each root. A stale pointer, 404, null, invalid object, missing record, changed ID or disabled path can lead to an alternative or waiting. Permit another mirror and explicit RootRef. Check target canonicality and simulate again before signing.

The static wallet snapshots the configured route and pins one canonical target block per discovery or batch. Every simulation and the returned transaction use that same Dispatcher. Alternate references and explicit ranges in that plan can reuse successful chain, genesis and deployment checks. These include both proxy code hashes, both implementation slots and code hashes, and the Dispatcher and Settlement configuration. A new plan repeats those checks even at the same block. Read the root cache for each candidate and verify each required Accepted record and sealed opening independently. After a successful historical opening, the plan can reuse the Outbox address and code hash for other sealed epochs. Each proof must still open the account and storage under its own Accepted state root. Keep all target state reads and simulations bound to the pinned hash with canonicality required.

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

Each catalog head points to immutable `pages/{keccak256(raw)}.json` containing a rootRef and optional previous page. Check the original UTF-8 bytes and cap page traversal. Preferences identify tree, epoch, count, profile, rootIdentity, evidence and rootRef. Epoch and count are decimal strings. Use short TTLs for mutable objects and avoid persistent negative caching. Direct access by reference requires no catalog service.

### 6.2 Publication and recovery

Persist intent and dependencies before any upload. Create immutable keys conditionally, verify exact bytes, width and metadata on both stores and reconcile unknown PUT outcomes independently. Keep every published preimage permanently, including withdrawn references, superseded partial tiles and orphaned first proofs. A width-150 tile cannot discharge a width-100 obligation.

* **Live** schedules immediately, coalescing pending work within an epoch. Before CAS, recheck canonicality. On reorg or restart recheck every published and uncertain reference, including earlier instances and epochs above the new head. Restore eligible coverage or withdraw to JSON null, including at Genesis. Compare the expected reference and storage version. A stale withdrawal cannot clear its replacement. Equal counts may have distinct evidence. The recorded canonical block authenticates the append-only prefix on an ordinary extension. If it leaves the branch, discard live coverage cursors and check the individual records again. Reuse sealed epochs only after both stores have acknowledged the full prefix.
* **Permanent** requires independently verified native evidence for the endpoint, historical bindings, exact frozen bytes and both replicas. Bound collection by the first deadline. Verify immutable pages before CAS and merge concurrent changes. Never decrease latest count. Add lower counts and alternative evidence to history. Register only verified continuous prefixes across epochs. Rebuild from verified archival tasks. A public live object grants no permanent completion or cursor progress.
* **Both** retain independent pending work. Reuse verified bytes when a live reference qualifies for permanent publication. Persist its promotion task before the first PUT. Match the authenticated endpoint by height and AcceptedID, even when an earlier proof for the sealed epoch is already archived. A disabled execution route cannot invalidate authenticated historical material. Keep missing proofs pending and stop affected publication on conflicts. Before upgrades prove that every pending message, refund and liability retains an executable path via a protected cache or alternative proof.

### 6.3 First authentication

The first Ethereum cache insertion emits the full canonical tuple including calls made by third parties or inside another contract, batches and WAITING. Match its Keccak digest to the protected cache at the pinned block. Index branch associations separately from permanent bytes and rebuild them after rollback. Independent archival evidence for the same identity may have a different digest. Require neither a first call nor a test transaction to archive a root. Report missing first bytes independently of permanent progress.

## 7. Client-side Proof Construction

### 7.1 Node Resolver

Specify RootRef to fix C=EpochCount, TreeID, Epoch, and TileProfile. This verifies the identity and count of the full root. Only nodes within the valid depth range are parsed; all multiplications and shifts are bounded. Requests for auxiliary nodes (level 0..31) are calculated recursively using the following method. The root level32 is only used for full recalculation or reconciliation with Frontier. It cannot directly return RootRef.Root as the calculation result.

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
    verify RootIdentity consistency and historical CommitmentVersion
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

Single-leaf walk k=1 logical OR historical Profile specifies the single-leaf encoding; direction/version/Nonce/position/leaf identity and real Envelope verification. RangeProof can only be continuous leaves within the same Epoch and RootIdentity, not across Epochs or discontinuous segments. It does not arbitrarily omit specification empty nodes, change auxiliary order, or introduce arbitrary flags. The main specification §6.11 requires explicit empty auxiliary hash, full consumption, and rejection of redundancy/disordered arrangements; the number of auxiliary keys per document is conservatively ≤64 (actually based on position), and the resource limit is fixed according to the applicable Profile. If Proof is successful, only the members are authenticated. For RootRef, independent authentication must be obtained simultaneously to establish a trusted cache; the target Solidity still verifies the complete Proof and current business operations.

### 7.3 Client Caching and SDK API

Raw Tile Cache is separate from Verified Node Cache. Unverified RootRef values are recalculated for internal consistency only; only an independently verified RootIdentity and a successful full membership proof can verify the actual used full subtree and the verified input nodes. It records the tree domain,Epoch,CommitmentVersion,level/index,hash, and the source of the authentication root/evidence; unverified Tiles/suffixes are not promoted to trusted status, nor are they granted access based on the same path/HTTPS or content hash. Dynamic boundary nodes are cached based on the specific C/RootIdentity or recalculated directly; cross-root marking cannot be marked as stable. Fully stable nodes can be reused across the same authentication history; if the real authentication history conflicts, the process stops. Incorrect caches can be isolated and retrieved from alternative sources; if verification fails, no signing or execution occurs. The SDK does not need to persist the entire tree, and the browser can cache according to resource policies.

```go
// logical interfaces, not frozen ABI
ReadTile(ctx, ref TileRef) ([]byte, error)
ReadEnvelope(ctx, treeID Hash, epoch uint64, index uint64) (Envelope, error)
ResolveRootRef(ctx, treeID Hash, nonce uint64) (RootRef, error)
ListHistoricalRootRefs(ctx, treeID Hash, epoch uint64, cursor, budget) (RootRefPage, error)
ListRootEvidence(ctx, rootIdentityID Hash, cursor, budget) (EvidencePage, error)
BuildProof(ctx, root RootRef, nonce uint64) (ProofPackage, error)
BuildRangeProof(ctx, root RootRef, startNonce, count uint64) (ProofPackage, error)
ResolveRootEvidence(ctx, root RootRef, targetView BlockRef) (EvidencePackage, error)
BuildExecutionTransactions(ctx, packages []ProofPackage, targetView BlockRef) (TransactionPlan, error)
```

Go serves the Executor, CLI and independent clients. TypeScript serves browsers, Node.js and dApps. For sends, bind the authorized source domain, mapping commitments, fee version and exact value to the reviewed quote. ERC20 approvals name the L1 BridgeEscrow for locks or L2Outbox for burns. An instance or fee change requires a new quote and confirmation.

For execution, obtain a covering RootRef, validate its identity, open the Envelope and verify the range using static Tiles. Read the exact root cache at the approved Dispatcher in a pinned canonical view. On a miss, verify the Accepted record and any historical opening, then include the evidence in the execution call. Recheck permissions, fees and message state before signing. The wallet authorizes and funds the transaction. Local membership verification alone cannot establish Ethereum finality. Follow §6.1 when a reference is stale or lacks coverage. An immutable root always retains its original count.

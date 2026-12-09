# Indexing, Proof Construction, and Publication

[Executor and Proof Data Service Specification V1.0.5](README.md) / [Design Audit Index](../README.md)

Reconstruct the IMT from the source event, verify authentication materials along RootRef, and validate static objects and client certificates.

Implementation entries: [executor/indexer](../../../executor/indexer) / [executor/imt](../../../executor/imt) / [executor/publication](../../../executor/publication) / [sdk/static-reader.ts](../../../sdk/static-reader.ts). Development evidence: [M7 Static Proof and Dual-chain Indexing](../../plans/m7.md#static-proofs-and-cross-chain-indexing).

## 0. Specification Boundaries and Implementation Baseline

### 0.1 Authority and Non-target

Inherits the specification hierarchy from the main specification §0.2. The main specifications §5.3, §5.5, and §6 define identity, assets, messages, IMT, RootIdentity, finality, refunds, fees, and Qiangqiao; DA/ZK define the real Ethereum history, complete STF, Settlement, and Accepted Finality; P2P defines the native network and general transaction propagation. This document defines off-chain engineering activities, without establishing a separate predicate for native validity. Interface names, logical fields, and pseudocode do not represent an frozen ABI or machine Schema.

**Hash boundaries:** Inherit the main specification §9.3.1; custom TreeID/EvidenceID/RootRefID/IntentID, object content summaries, and other custom cryptographic hashes use Keccak-256. RootIdentityID/AcceptedID/MessageID reuse their respective unique identifiers from the specification. The Tile node continues to use the bridge Keccak IMT; standard SSZ/MPT, Ethereum transaction signatures, and external storage/signature interface algorithms maintain their original semantics. ETag or SDK summaries must not be regarded as independent on-chain authorities.

- The Executor Service is a background process. The executor address in the L2 Registry executes E→M, while the owner manages authorization and receives cumulative service fees. The L1 Execution Account pays for the gas itself and publicly executes M→E.
- E→M applies only for normal transactions performed by the Operator; M→E remains a permissionless normal transaction. Both directions' targets are verified by Solidity members, authentication roots, and current business status; CDN, caching, service responses, RPC tags, and transaction receipts do not constitute independent sources, consumption, or payment authority. CL does not maintain individual message queues or cursors; P2P has no privileged channels; complete ZK authentication and real L2 preimages along with all state changes are included, without authentication for off-chain scheduling or Tile publishing.
- E→M Only uses the real root that has been applied with L1Origin, or the legally valid on-chain root cache; M→E for initial authentication must be bound to a specific Accepted-finalized, or reuse a protected authenticated RootIdentity. Root coverage does not equal the target being executed. Different needs must be distinguished for common Generic real CALL failures, legal waits, protocol errors, and the state where assets are permanently retired.
- Only the original on-chain entry determines the true final state, rewards, refunds, and permissions. There are no automatic payments, cross-chain reimbursements, forced execution, timeout refunds, chain shutdowns, public takeovers, or disguised asset misappropriation. Bridge operation failures do not turn legitimate NORMAL states into illegal ones. The permanent retention of immutable data is an archival operation obligation, not an unconditional, permanently available cryptographic guarantee.

### 0.2 Selected implementation baseline

| Field | V1 Implementation Baseline |
|---|---|
| Bidirectional Service | E→M Active Scheduling; M→E Active Indexing, Generating/Publishing Authentication and Tile Data; the client can construct and submit its own transaction on demand |
| Source data | E→M Index independently verifies the Ethereum Finalized history; M→E Index verifies the CommonHead, which is a jointly committed element; only the specific Accepted-finalized coverage is publicly released after it is published. |
| IMT | Inherit a 32-layer Keccak Epoch IMT with incremental Frontier; stable nodes are permanently recoverable, eliminating the need to store the entire tree for each Root repeatedly |
| Tile | SumDB concept; h=8, baseLevel=0/8/16/24, total 256×32 bytes, Partial Width independent addressing, Raw Binary; Root unrelated addressing, Go/TS client construction |
| Publish | S3-compatible Object Storage + HTTP CDN; merged based on Epoch events, with limited waiting time; frozen tasks complete normally, abnormal exit per §6.2 when legal publication is determined to be impossible; Tile required for RootRef is published via durable layered cursor increment, published objects are permanently retained; final root of old Epoch is completed. |
| Authentication materials | Reuse DA/ZK Accepted Finality Proof; MPT based on specific state root and historical layout; M→E Active preparation/Permanently archived, on-chain Accepted/Root authentication as required; T17F Provides historical authentication interface, T21 Operates independently HistoryRegistry registration |
| Execute | SourceNonce sequential scanning, non-blocking independent message state, events and backoff recheck; adaptive Gas/DA/byte/resource batching; normal transactions, bidirectional parallel processing |
| Transaction Management | Share the Go Library; each coordinator for a NonceDomain and normal transactions are not included in the transaction; they will be included and then advanced; persistent signing original text, replacement/cancellation/Reorg recovery |
| Persistence | Independent Pebble v2, with module-based Namespace; atomic index submission, task Journal, conditional writing of external objects, and CAS-based index discovery; independent backup and redundant recovery |
| Run | `metis-executor serve` selects proof publication, authorized execution, or both through its service configuration. Worker accounts and budgets are scoped independently. Signers use Local Keystore or AWS KMS. |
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
    Z["DA/ZK: Accepted / Finality Proof / HistoryRegistry"] --> R["M→E RootRef / Evidence Publisher"]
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

The Metis RPC `safe` tag identifies the installed execution anchor of the highest L1Settlement Accepted record proved in the common Ethereum Safe view, with independently authenticated finalized evidence as a lower bound. The `finalized` tag resolves the installed execution anchor of a specific Accepted record independently authenticated in Ethereum finalized history. See main specification §8.2.2 and DA/ZK §13.1. For bridge payments and the first RootRef release the Executor separately obtains and verifies the specific Accepted-finality proof and the required history and state evidence.

| Logical Input | Content and Responsibilities |
|---|---|
| `ReadEthereumView()` / `ReadFinalizedBlock(ref)` | Independent Ethereum verification results, parent-child and historical forks, complete transaction/receipt, proof-of-state capability; Finalized source index does not process unfinalized leaves |
| `ReadCommonHead()` / `ReadCommittedRange(parent,H,budget)` | Through the protected cross-process reading adapter, obtain the common Head, continuous H, and actual NORMAL execution anchor as defined in P2P §8.5. Only verified jointly installed history can be indexed; no candidate or partially installed data is used. |
| `ReadExecutionBlock(blockRef)` / `ReadReceipts(blockRef)` | True historical EVM blocks and complete receipts/logs; verify according to the corresponding transaction/receipt commitments based on the header, rather than relying solely on filtered results to prove completeness. |
| `ReadOutboxState(blockRef,instance)` / `BuildAccountStorageProof(...)` | Details of the actual contract/historical implementation, layout, current and sealed root, counters, and instance shutdown status under StateRoot authentication; provides complete authentication materials |
| `ReadAcceptedRef()` / `GetAcceptedFinalityEvidence(...)` | DA/ZK §11–13: Specific Accepted, Realistic Finalization, Registration Checkpoint and Proof, Matching Local Historical Anchors; Tracker is not authoritative |
| `ReadTargetView()` | Permissions, root cache, final state, balance, decommissioned, paid, inclusion of fees and transactions in the system; L2 uses a common Head, and separately reads CL Published L1Anchor and EL Applied L1Origin/available historical records; L1 allows the current unfinalized view and reconciliation with Reorg |

Specific RPC/API/export Schema is pending finalization; the complete OriginIdentity (including authentication version) is required for historical query binding based on Applied L1Origin, and records cannot be selected solely based on Number/Hash. Notifications such as Event `CommonHeadUpdated`, FinalityTracker, L1 new blocks, and WebSocket Log only trigger replenishment. During notifications of duplicates, losses, merges, or out-of-order situations, the authentication view is read periodically, and the data is continuously filled in from the durable Cursor, without permanent lag or rollback of already authenticated history.

**Cross-process read closure (Executor-side adaptation contract).** `ReadCommonHead` is the logical entry point for atomic snapshots within a node, without assuming that an external RPC method with the same name already exists. The Executor’s reading adapter must pin the network/Genesis, actual H/E/BlockID/execution Hash/StateRoot, historical Profile, and serviceable range at request start. It uses fixed-hash queries from a configured validating node, checked historical read handles, or verifiable archives. Segmented reading returns a clear continuous prefix, actual parent and end identities, length, and termination reasons; responses spanning multiple `latest` values are not concatenated into a single snapshot. Node notifications only trigger a re-read of authenticated snapshots, without transmitting internal database pointers or elevating authority. Specific cross-process transmission, authentication, resources, and version negotiation are handled according to the actual interface freeze; no new P2P Wire, core ACL, or direct database access are added.

For accepted blocks, complete receipts/Envelopes, necessary historical states or MPTs, the Executor must first obtain a durable local preimage, or confirm that there is a physically accessible and clearly documented historical reference with a defined retention period/responsibility; the reference method must be coordinated with the provider’s pruning strategy (pin/lease or equivalent retention agreement). If the source GC may complete earlier than the reading end and retention cannot be confirmed, copy and verify the necessary data first; if the data is missing, return `UNAVAILABLE` and fill it from the verified archive, without skipping height/nonce. The retention period covers index submission and all pending task dependencies; if renewal fails, a secure copy is performed or acceptance is paused first; only after actual verification of other durable copies and dependency handover will the retention be released. The reading adapter and the provider jointly freeze the actual retention agreement; the Executor verifies access conditions and does not rely on unimplemented and unaccepted remote pin interfaces.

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

The Go Executor authenticates T21's specific Accepted record and registration, verifies indexed Epoch roots against the Accepted anchor, and stages canonical objects and the Inbox job before advancing the sealed Epoch cursor. At publication, it verifies the frozen proof and deployment bindings at the Beacon-finalized execution hash that proves registration.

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

Priority is given to reusing the complete RootIdentity of the selected message from the protected cache in the target chain (actual Storage, complete RootIdentity, and applicable historical domain). A legal cache hit does not require verification of the routing based on the first evidence; this permanent cache remains valid even if the L1Origin record used for the first authentication is evicted. When no hit occurs, the historical Account/Storage MPT from the current available applied L1Origin state is used, following the authentication criteria in §6.10.3 of the specification, including the current Epoch, sealed Epoch, or the last Epoch of the permanently closed instance. Verification includes the complete L1Origin identity/StateRoot, Outbox address, actual historical CodeHash, proxy implementation and layout, root/count/sealed counts, SourceDomain/K/CommitmentVersion; a candidate Anchor that has not yet been applied does not need to be used. If multiple roots are valid, the root with the highest cache availability and lower resource usage is prioritized, followed by the latest available root that covers the required range. A unique root or continuous consumption is not required. For cached roots, the IMT and current state conditions must be recalculated item by item.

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
| FinalityEvidence | ABI encoding: checkpointID, public value bytes, proof bytes. |
| RootEvidence | ABI encoding: uint64 height, acceptedID, FinalityEvidence original summary, AcceptedRecord original summary, as well as bytes[] for Outbox account, count, and root – three groups of historical root elements. When performing direct authentication with the current checkpoint, these three groups are empty. |
| RootRef | ABI encoding includes rootIdentityID, tileProfileID, and evidenceID. EvidenceID and RootRefID are respectively obtained as K(abi.encode(D(ROOT_EVIDENCE), K(raw))) and K(abi.encode(D(ROOT_REF), K(raw)). |

[Static Discovery Vector](../../../spec/testvectors/executor/static-discovery.json)

### 5.3 M→E: A Specific Accepted-finalized Record and Three Proof Layers

| Layer | Authentication Source / Reuse Granularity |
|---|---|
| Accepted Finality | DA/ZK §12: Real finalized Ethereum history, specific AcceptedID, HistoryCheckpointID, approved program and Proof; the same Accepted can cover multiple roots |
| Root Authentication | The current Epoch uses the authenticated Outbox checkpoint from the specific AcceptedRecord. Sealed Epochs and the final Epoch of a closed instance use the complete historical MPT proof under AcceptedEVMStateRoot, including code, implementation, layout, root, and count. An applicable checkpoint path may also be used. Each RootIdentity can have multiple pieces of evidence. |
| IMT Member Proof | A single-leaf/RangeProof for the complete envelope under the specified RootIdentity, dynamically constructed from a Tile, without the need for permanent caching of each complete IMT proof |

Independently authenticate the L1 Finality of the specific Accepted record and match the actual H/E/CL/EL anchors, source instance, root, and count in local CommonHead history. The standard RPC `safe` tag, an unfinalized Accepted record, maximum H, an ordinary receipt, or the RPC `finalized` tag is insufficient on its own. The Prover Host generates an Accepted Finality Proof, and the Executor only requests/obtains and verifies the specific product and binding, without implementing a second Guest. Before the first release of RootRef, prepare the actual Finality certification materials that can be submitted (retain traceable materials even if there is an existing certification cache on the chain), as well as the required historical state proof. Confirm in an independently verified finalized L1 view that the HistoryRegistry checkpoint is validly registered. The registration is actually operated by T21, with independent accounts and fees. The Proof-only service does not require holding the L1 private key. If there is a lack of registration, Proof, historical state, or approval routing, wait for the corresponding release; other tasks can continue, without pre-marking that it is executable.

T17F provides the historical certification interface, applicable historical scope, and recovery verification as defined in DA/ZK §10/§12.1; T21 is responsible for the HistoryRegistry registration task scheduling, independent L1 accounts and budgets, actual submissions, idempotent reconciliation, recovery from reorgs or downtime, and the archive of registration evidence. The Executor continuously monitors the actual registration/finalization status of the applicable checkpoint, the required historical coverage, proof tasks, and the availability of historical materials; if missing, it uses these interfaces to request materials or waits for registration operations to complete, and triggers a retry for the corresponding task upon an alert. EIP-4788’s circular window and historical recovery capabilities after extended downtime must be tested jointly, and it is not assumed that all old history can be proven solely with a new checkpoint. The registration operations are separated from the Executor’s Proof-only service; the latter does not need to configure L1 signature capabilities, nor does it require active submission of Accepted/Root authentication per RootRef.

On the chain, the authentication for `authenticateAcceptedFinality` and RootIdentity is submitted as required, without active consumption of ETH for each RootRef update. During execution, the protected RootIdentity cache is checked first; if not found, `isAcceptedFinalized(acceptedID)` is queried. If necessary, the corresponding Finality Proof is submitted, followed by the root authentication evidence and member Proofs. An AcceptedID or RootIdentity that has been legally cached will not automatically expire when the original Verifier route is disabled; only on a cache miss is the new authentication evidence route verified, and the complete historical domain and current business conditions are still checked. Previously independent finalization facts can be successfully authenticated on the current canonical chain, and the authentication transaction itself does not need to wait for finalization before subsequent transactions can rely on the current real storage; recheck after a reorg and resubmit if needed. It is allowed to merge operations for already activated ABI/inspected wrappers when resources permit, without requiring a new contract entry; a new `acceptRange` cannot authenticate its own finality in the same transaction. When the old authentication path is upgraded and deactivated, the immutable preimage is retained, and an explicit report is provided that the current route is unavailable. Resume execution of historical messages under the main specification using a still-valid authenticated cache or another usable historical root and evidence; permanent publication does not guarantee that any old intermediate root or deactivated Verifier can always be submitted.

### 5.4 Root Discovery and Release Plan

The preferred RootRef is maintained based on TreeID/Epoch. For the currently active Epoch, the latest certified root is selected; for older Epochs, the final sealed root is prioritized. The final root must be selected when the instance is closed and there is still a non-empty Epoch. An empty root does not produce an executable RootRef. For the same RootIdentity across multiple Accepted or CL-only H, there is no need to re-publish Merkle data. When the tree is full and there is no rollover, the same identity can be reused after sealing. When a single Accepted-finalized state spans multiple Epochs, all unpublished final roots (including those from old instances) must be recovered one by one; the current checkpoint root cannot be processed alone. If the old root data is missing, this Epoch/continuous coverage cursor will not progress.

Event-driven merging freezes candidates from the same Epoch that are not yet frozen as the latest verifiable root; a durable `MaxPublishCollectDuration` deadline is set for the first change to be published. New messages, notifications, and restarts do not reset this deadline, and an independent timer triggers when no new blocks are added. When the deadline expires or the Epoch is frozen/instance is shut down, available tasks are frozen first; there is no fake completion deadline in the absence of proof waiting/alarm. Frozen tasks cannot be overwritten with a new root; under normal circumstances, subsequent roots are generated after the original task is completed. Only when it is confirmed that the original task can no longer be legally published is the exception exit rule in §6.2 applied, and delayed old tasks do not cause index rollback. The goal is continuous recoverability with a preferred root and necessary final roots, rather than publishing every Accepted one. Specific time, throughput, and storage budgets are to be determined through actual testing.
## 6. Incremental releases, Object Storage, and CDN

### 6.1 Public Data Layout

S3-compatible Object Storage is a permanent data source, available for HTTP CDN and independent image distribution. The logical structure of the following paths uses specification ID/value encoding (see [Development Static Object Encoding](#develop-static-object-encoding)):

| Object | Path Diagram / Content |
|---|---|
| Tile | §4.1 Complete/Partial specification paths, raw hashes |
| Envelope | `/v1/trees/{treeID}/epochs/{epoch}/messages/{leafIndex}`: Complete canonical bytes, which can be assigned a verifiable index via MessageID without removing the original message content. |
| AcceptedRecord | `/v1/accepted/{acceptedID}/record.bin` :Specific immutable records and identities |
| FinalityEvidence | `/v1/finality/{acceptedID}/{evidenceID}.bin`: checkpoints, historical profiles, approval verification processes, and Proofs, etc., can recover the preimage |
| RootIdentity | `/v1/roots/{rootIdentityID}/root.bin` :Complete Root Identity |
| RootEvidence | `/v1/root-evidence/{rootIdentityID}/{evidenceID}.bin`: Specifically refers to AcceptedRef/FinalityEvidenceRef, checkpoint, or historical MPT and other dependencies |
| RootRef | `/v1/rootrefs/{rootRefID}.bin` :Immutable root and TileProfile, EvidenceRef; dependencies must be parseable |
| Epoch Discovery Index | `/v1/trees/{treeID}/epochs/{epoch}/latest.json`: Current preferred RootRefID, full location, and count; variable, short TTL, and Count are not rolled back |
| Epoch Historical Root Directory | `/v1/trees/{treeID}/epochs/{epoch}/roots/index.json` and immutable pagination objects: found published history based on RootIdentity/RootRefID, Count, TileProfile, and evidence positioning |
| Root Authentication Evidence Directory | `/v1/root-evidence/{rootIdentityID}/index.json` and immutable pagination objects: discovered various publicly available authentication evidence and available RootRefs |

Historical root directories and authentication evidence directories are essential discovery capabilities for public static data services. An auxiliary index filtered by MessageID is still available. The construction of valid proofs with a specified RootRef does not rely on the directory’s online or dynamic API. Specifying RootRef can derive a precise Tile path and Envelope location; RootRefID and all dependencies can be fixed for export. Different evidence/formats use new immutable object IDs; no old RootRef can be covered using the same rootIdentityID path. Public Tiles (including Partial), Envelopes, RootRefs, and authentication preimages are permanently retained; unpublicated temporary products can be safely reconstructed, and normal complete IMT Proofs can be generated on demand without mandatory caching. Content-Type, length, content encoding, and ETag/CAS actual semantics need to be verified through the Object Storage interface. Immutable objects are cached long-term, with a short TTL for the discovery index; a failure/404 does not mean the entire network is unavailable, and incorrect negative caching is not treated as the final result. The client can mirror or directly use the storage source, without being bound to a specific CDN.

**Historical Discovery and Rollback.** The historical root directory of each Epoch has coverage of the actually public RootRef; the evidence directory of each RootIdentity has coverage of publicly available and parseable evidence and RootRef references. It uses a bounded immutable paginated/segmented object (content addressing or equivalent immutable version) with a variable short TTL directory entry, supporting location by Count/identity and paginated traversal, idempotent appending, and independent mirrors. It does not require the client to list S3 buckets, relies on a dynamic query API, or download an unbounded full directory. Both the development Epoch and RootIdentity have static directories. `index.json` refers to `page`, which points to `pages/{keccak256(raw)}.json`, with one `rootRef` and optional `previous` saved per page. Content addressing covers the original UTF-8 JSON bytes, with header pointers appended based on ETag conditions. The `latest.json` of an Epoch records tree, epoch, count, profile, rootIdentity, evidence, and rootRef; the two count fields are decimal strings. Late lower count only appends to the historical directory; new evidence with the same count is found from the same root directory. Object conflicts retain the original bytes and stop the current release. The index in the directory is only a discovery hint and does not replace authentication. The release records and their immutable paginated entries are preserved, and the old root/evidence are not deleted due to non-preferred status, Verifier deactivation, or directory updates. Error/failed routes can be reported via a separate variable hint, but the client must still verify the current target chain route, historical domain, and protected cache judgment.

The client defaults to using the preferred RootRef for coverage messages. When the current authentication path is unavailable, it first checks whether the RootIdentity is legally cached on the chain, then attempts other publicly available authentication evidence/RootRefs under the same root. Finally, it selects another historical root within the still-coverable message range that can be legally used on the current target chain (which may have a lower Count). For each candidate, the TreeID/Epoch/Count/complete root, members, and historical domain are re-verified. A root that has been legally cached is directly reused for authentication; when it is not cached, the verification evidence and the currently approved authentication route are used. If necessary, the Proof is reconstructed instead of simply replacing the Root field of the Proof. Historical rollback does not modify the public latest, does not reduce the Count, nor falsifies the chain authentication. When there is no valid path, the classification is unavailable, and waiting is required for valid evidence/root recovery. If the alternative evidence is not publicly available, the client is not promised the ability to create a new Proof based on the cached data.

### 6.2 Release State Machine and Atomic Visibility

```mermaid
stateDiagram-v2
    [*] --> Observed
    Observed --> FinalityVerified
    FinalityVerified --> Prepared
    Prepared --> Publishing
    Publishing --> Publishing: retry same objects
    Publishing --> Published
    Published --> Discoverable
    Discoverable --> Archived: superseded preference
    Prepared --> SupersededUnpublished: proven unusable route
    Publishing --> SupersededUnpublished: proven unusable and no public RootRef
    Published --> Archived: no longer eligible for preferred discovery
```

`Archived` marks a root as no longer preferred. Historical data is retained verbatim. `SupersededUnpublished` (logical state code `SUPERSEDED_UNPUBLISHED`) is an exceptional terminal state for a job whose RootRef has yet to be exposed. Use it only if the authenticated current historical Profile/Verifier route confirms that the frozen evidence can no longer be legally published and the job cannot recover using its exact original dependencies. Temporary evidence gaps, RPC or object-storage failures, timeouts, new roots, and newer Count values are insufficient. Before ending the job, the same coordinator checks the job generation, workers in flight, and object-storage facts to confirm no old public write can still complete. Reconcile unknown write outcomes first. Missing local logs do not establish that publication never occurred. If a RootRef was written publicly or discovered in the catalog, including after a previously unknown response is resolved, use the Published/Discoverable/Archived retention and recovery path. Do not mark it unpublished again.

If an exception occurs, do not modify the RootRefID, evidence, or the content of the frozen object; retain the original task identity, reason, authentication evidence, actual upload results, and all publicly immutable objects, as well as the ability to stop the primary directory for the old task. Create a new independent task using other valid evidence (which may be the same RootIdentity) or a new root that covers the required messages; the missing necessary historical final root must be restored, and the old Epoch should not be skipped due to an exception termination. Tile/Envelope objects that have been legally archived for durability can be reused, but the RootRef/PublishedCount cannot be determined solely based on the upload of partial objects or the execution of an exception exit. For conflicts in real authentication history, follow the procedure `SAFETY_HALT`; this status cannot be used to override conflicting objects or automatically select a history. Specific steps:

```text
Verify concrete Accepted-finalized + history/profile + root/count against indexed history
    -> verify usable registered checkpoint and exact immutable evidence
    -> freeze RootRef, verified prefix references, exact delta/dependencies and publication intent durably
    -> conditional create missing Tiles / Envelopes / evidence / root descriptor
    -> verify new object bytes and actual readability; satisfy archive redundancy
    -> commit verified object ledger / continuous cursors; check prefix coverage still usable
    -> recheck exact root evidence and approved route; conditional create immutable RootRef
    -> verify RootRef and dependency closure (verified prefix + exact delta/evidence)
    -> append historical root and evidence catalogs; CAS catalog entrances
    -> CAS update per-epoch latest (if still applicable / not lower count)
    -> reconcile public state and mark local task complete
```

Do not perform distributed transactions between Pebble and object storage. First, persist the task and its preimage; external writes are idempotent. When the same key exists, verify the complete content (do not assume that ETag equals the content hash). If the key does not match, reject the overwrite. Verify the authentication source and object damage, and trigger an alert or pause. Only after all dependencies are durable, the content matches, is accessible, and meet the redundancy requirements, can RootRef discovery be enabled. Temporary missing items propagated by CDN are resolved through limited retries and direct origin/mirror recovery, without requiring each object to be cached by CDN. CAS compares the actual version of the discovered object with RootIdentity/count: a lower count prohibits overwriting, while a higher valid count allows progression. With the same count and same root, updates can only be made when a new preferred evidence/form is confirmed to be applicable, and there are no late task overwrite plans. The old object is retained. With the same count but a different root, independent authentication is performed first, and safe stop is triggered in case of real conflicts. Different Epoch/Tree/Profile are not mixed together. Multiple publishers can perform idempotent writes; the actual S3-compatible backend must prove that condition-based writing and CAS are usable. It cannot be assumed that all implementations are consistent. Equivalent protected writing is used only in deployments that have clear evidence of no concurrent writers and equivalent fencing. For DB/network crash recovery, first read the actual object and the discovery index to fill in missing items and verify them. If the upload is successful but the response is unknown, compare according to content; Published does not equal Discoverable. RootRef selection, publishing, and discovery are non-consensus processes.

Appending to the historical root/Evidence directory requires first writing and verifying a new immutable paging object, then using the actual version CAS to update the entry; after a concurrent write fails, re-read and merge the exact RootRefID/EvidenceID that has not yet been included—do not overwrite with the old list and lose other publishers' historical records. Directory appends should only modify necessary incremental pages/indexes to avoid rewriting the entire historical directory along normal paths. The actual object and dependencies of the RootRef are available first, with the historical directory becoming visible before the preferred latest version; during failure recovery, missing directories are supplemented, and delayed historical RootRef entries can be added to the directory but must not revert to the latest version. When routing fails during publishing, verify the true status: unpublished tasks are handled according to exception rules; published objects still have their historical directories completed and raw materials retained, and it can be reported that submission is currently not possible without deletion due to the failure. The published index is not real-time authentication for historical routing, and clients must verify independently. Only roots that have actually completed dependency closure and recorded the published directory can be counted as part of the published historical coverage; `PublishedCount` is not incremented by frozen targets, object-level cursors, the latest maximum Count, or failed unpublished tasks.

### 6.3 Archive Obligations and Attack Boundaries

At least independent redundant archive/mirror, verification inspection and actual restoration proof; prohibit automatic expiration deletion of permanent objects, limit deletion/coverage permissions, isolate public read and write credentials, and enable auditing/version or equivalent protection. When the image is damaged, restore the original object accurately from the authentication history and verified data, without overwriting the same identity with different bytes, and without re-creating another evidence for the already published RootRef. Users can fix the RootRef and complete dependency backups; published data does not rely on the Executor dynamic online API. All availability guarantees are limited by actual archive/web/historical contract routing constraints. CDN malicious tampering, replay of the latest version, and cache poisoning only affect availability after correctness checks; Any root authenticity is guaranteed by existing on-chain proofing rules. The SDK allows the use of old legitimate roots, provided they cover the target message and the current routing is available; it does not claim the latestness of the CDN.

Envelope V1 uses a fixed object per message. The specification path, full byte, and permanent retention responsibility are implemented in accordance with §6.1. It records the actual number of objects, PUT/GET/HEAD request volumes and costs, metadata/storage and archive recovery costs, client single/batch read latency, and CDN hit rate. EX15 uses representative large-scale historical and batch scenarios to validate the cost, throughput, and recovery capabilities of Envelope objects. The client proves that the fixed object path defined by this specification is used for construction and archive recovery.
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

Go library is provided for Executor/CLI/third-party backends; TS SDK is provided for browsers, Node.js, and dApps. If the SDK constructs a source to send transactions, it uses the fixed authentication view’s actual source domain, complete mapping commitments, and quote, binding expectedSourceDomain/expectedFeeVersion and precise value. According to the actual ABI, ERC20 Lock approval is granted via L1BridgeEscrow, and L2 Burn approval is granted via L2Outbox, without approving Adapter/implementation as an alternative authority. After changes in the instance or fee version, a new quote is generated, and users must grant independently. Proof Builder does not rely on dynamic `/getProof`, remote signatures, or variable Tile Manifest. To obtain RootRef → authenticate the root path (or construct the true evidence to be submitted and verify it) → obtain Tile/Envelope → recalculate the proof → check the current target cache/permissions/status → construct the pre-authentication and execute the transaction; users’ wallets must grant independently and pay their own Gas. When browsers cannot directly verify all Ethereum history independently, they clearly use configured verification nodes or verified evidence and on-chain final verification. The local Merkle verification of the SDK cannot be promoted as the authenticated Ethereum finality. If the old RootRef does not cover new messages, it is rediscovered or waited for, without changing the original Count; if the preferred root authentication path fails, it can be rolled back via the static history directory according to §6.1 and reconstructed, and it cannot be deemed executable merely based on latest/CAS.

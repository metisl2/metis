# Technical Baseline, Work Packages, and Acceptance

[Native Protocol Specification](README.md) / [Design Audit Index](../README.md)

Locate protocol acceptance criteria and applicable release access based on work packages and V numbers.

Development entry point: [spec/testvectors](../../../spec/testvectors) / [integration/devnet](../../../integration/devnet). Development evidence is classified under [phase acceptance records](../../plans.md#development-stages) for each work package, and the production access control is detailed in [release plan](../../release.md).

## 9. Technical Baseline and Implementation Specification

### 9.1 Implementation Baseline and Freeze Matrix

This chapter defines the implementation baselines, parameters to be frozen, and necessary verification evidence for each engineering domain. For protocol actions, see §1–8 and §11.

| Engineering Field | Selected Approach | Still need to freeze/verify |
| --- | --- | --- |
| CL / Pacing / Signer | Native single Validator, H=S, independent E, PBTS, Attempt, unique signing responsibility | SSZ Schema, Signature Algorithm/KeyHistory/PoP/Domain/Length, Time and Resource Scope, Normal Rotation and Key Migration Evidence |
| Status Commitment | 256-level Keccak-256 single-stem SMT, standard SSZ (SHA-256) fine-grained Typed Values, Bitmap Proof/Batch Witness | Namespace/KeyIdentity/Type ID/DST/Empty/Exact Proof Bytes, CPU/IO/ZK, Historical Migration |
| CL Business Index | Binary Min-Heap, Head/Tail FIFO, Current Native Configuration, Nomination/parent payout bindings, and Cumulative | Encoding/Capacity/Order/Nomination Number, bounded verification of the registered list, Maximum Load and Forward/Reverse Quantities |
| geth | Lock in the historical execution specifications: the zero PREVRANDAO rule in §1.2 and the transaction-by-transaction BaseFee accounting in §3.3; subsequent adaptation for the target Glamsterdam | Actual Fork/Activation List/Insertion Point/Version/Diff, BAL/Trace, path/hash/Resource |
| Persistence | Pebble v2, default CL/EL independent instance; durable signing records with CommitID and independent signer | Version/Configuration/Coordinator/WAL/COW/GC/Snapshot/Archiving, Power Loss, and Worst-Case IO |
| L1 Authority | Independently verified Ethereum CL/EL; unique L1Anchor, public Plan, parent generic projection, real historical fees; L1HistoryRegistry based on EIP-4788, authentication checkpoint as required | Historical SSZ/Fork, actual execution association in ePBS, trusted starting point, long-term recovery, replacement of co-incident Witness and UTC constraints |
| L1Origin / EL OperationsVault | L1Origin: Independent P0 Predeploy and single-ring records; OperationsVault P1: Core, direct authorization, two-stage Owner, local source rate | K_origin, Storage Layout, ABI, CodeHash, Actual Permissions/Addresses, System-Specific Gas and Real EVM Business Proof Budget |
| Both Sides Outbox | 32-layer Keccak Epoch IMT + single-leaf/RangeProof, with CL-only L2 outbound checkpoint authentication | K, Codec/empty tree, full root identity, historical StorageProof/cache, proof of old messages after eviction and preservation of the last Epoch, actual proof and Gas |
| Bridge | Public execution in both directions, unique results, independently authenticated principal, source-paid local fees, immutable Caller identity, versioned registration and authenticated refunds | ABI, domains, roots, slots, actual runtimes, proofs, fees, upgrade and solvency evidence |
| Executor Service | Independent Go/Pebble v2; h=8 Immutable Tiles, incremental releases, Go/TS SDK; E→M automatic, M→E on demand; dual-chain TxManager, Keystore/AWS KMS | TileFormatVersion, Authentication Input/API, Object Storage/Archive, Batch/Cost Budget, Signing/Recovery/Disaster & Real EX01–EX16 (Executor Specialized) |
| Contract Deployment | §1.7 Physical Matrix: P0–P3, L2ETH Fixed Address, EIP-7997 Permanent NativeTransfer | Actual address collision checks, fixed Salt/no constructed InitCode/compiled bytes/Factory version, upgrade permissions and Fork dependencies |
| DA/Proof/Settlement | Independent Go DA Tool; SSZ Replay/Segment/254-bit Blob/Manifest/Batch-local Accumulator; Rust Stateless STF (native evm2 execution), DA/State/History Aggregation, complete Blob KZG verification in the DA Guest, atomic acceptance of 1–64 Batches, Independent Authorization and Registry proxy and native verification; Asynchronous DA/Proof, core/bridge Access Control | Zstd/NONE, as well as proofing costs, Guest KZG audit, historical Fork/Verifier, actual throughput and maximum legal block/Batch resources, refer to the [DA and Proof Specification](../da-settlement/README.md) |
| P2P Wire | §8.4: go-libp2p, public Kademlia DHT/GossipSub, Hidden Core + specialized Circuit Relay v2, Wire SSZ/Zstd | Dependencies of independent P2P-specific specifications, Wire Profile, Relay ACL/resources/time budget, maximum load, and security evidence |
| RPC | Native authentication is decoupled from transmission, with a four-field Receipt JSON structure | RPC Schema/Historical Index, Resources and Security |

### 9.2 Implementation Specification and Verification Evidence

Each implementation item should establish a clear selection conclusion, applicable conditions, threat model and security relationship, production activation and state migration constraints, CPU/IO/memory/Gas/proof of worst-case cost, upstream differential testing, failure classification, positive and negative Golden Vectors, audit and activation boundaries. This specification records the valid implementation conclusions, dependencies and trust assumptions, materials pending freezing, and acceptance requirements. DA/proof/historical authoritative algorithms and engineering implementations are maintained by the [DA and Proof Specification](../da-settlement/README.md). This project delivers a real Go/Rust/Solidity implementation and joint acceptance according to responsibilities. Missing empirical marking: `PendingEvidence`. Legacy dual roots and non-zero Genesis are described in §11; old bridges are handled separately.

### 9.3 Canonical Bytes and Native Signature Algorithms

The semantics of the specification, SSZ serialization, hash_tree_root, ObjectID/SignDigest, SMT StateKey/ValueRoot/Leaf/Node/Empty, and P2P Wire are separated; fixed width/dynamic upper limit/uniquely parsed, and original invalid inner bytes are retained. Each stable algorithm ID fixes the key encoding, signature encoding and verifier. Go and Rust implement these bindings in native code. The [generated signature registry](../../../spec/protocol/signatures.json) publishes the encodings, lengths and per-version policies for review. The [scheduled version](versions.md) at the authenticated execution time selects separate signing and new enrollment policies. At height H, the authenticated H−1 role leaf selects a KeyID and the corresponding immutable KeyRecord selects the algorithm. Incoming signature bytes carry no algorithm selector. An unsupported version stops verification.

The protocol admits native signatures as SSZ ByteList[65536] and public keys as ByteList[8192]. An algorithm enforces its own encoding and length inside those limits. All currently approved source protocol versions allow only algorithm 1, pure ML-DSA-65 over the existing 32-byte domain-separated digest with an empty FIPS 204 context. Future activation follows §5.6, including worst-case consensus, Wire, DA and proof resource evidence before approval. A protocol version can allow multiple algorithms during role-by-role rotation. Before disabling an algorithm, migrate all roles that still have signing responsibilities. Historical verification continues with the signing rules for the original execution time and authenticated parent keys. The hash algorithm follows the unified baseline in §9.3.1, and the standard SSZ root and Metis custom digest are strictly distinct; other self-built domains have independent versions and are resistant to multiple interpretations.

#### 9.3.1 Default General Hash Algorithm (Hash Policy, Implementation Baseline)

Metis defaults to the Ethereum Keccak-256 as its general hash function. The input is a specification byte, and the output is a fixed 32 bytes (the original digest bytes, not hexadecimal text). The placeholders `Keccak256` and `keccak256` refer to the same algorithm (Ethereum legacy Keccak padding); the use of NIST SHA3-256 is not permitted. Except for the standard inheritances and specific exceptions listed in the following table, Metis’ custom cryptographic hashes, object identity/commitment, data integrity, and content addressing rely on Keccak-256.

| Application Scope | Algorithm and Boundaries |
| --- | --- |
| Native SSZ Object, SSZ Typed Value | Complete standard SSZ type, serialization, `hash_tree_root` (SHA-256 Merkleization, including standard zero padding, list length, and union selector mix-in, etc.); no custom SSZ hasher or modification of the tree structure, reusing the standard ecosystem library. ObjectRoot/HeaderRoot/BodyRoot/ValueRoot are standard SSZ roots. |
| Native identity, signature digest, and byte commitment | Fields such as BlockID/SignDigest, independent ObjectID, AuctionID, candidate PayloadInputCommitment/OriginalBytesHash, and other custom digests are Keccak-256; fields directly defined as standard SSZ roots maintain SSZ semantics and no additional hashing is performed. The signature algorithm follows the approved algorithm specification, and the rules for SignDigest cannot be extended to modify the signature primitive. |
| Consensus State Root | Only 256-layer Keccak-256 Binary SMT: StateKey, LeafHash, NodeHash, and Empty use Keccak-256, while ValueRoot remains the standard SSZ root (§1.3.1); other authentication indices do not introduce a separate root. The current single Validator does not introduce ValidatorSetRoot; in the future, if a custom Validator Set commitment is defined, Keccak-256 will be used by default. If the standard SSZ object root is used, the standard SSZ will be maintained. |
| DA / Settlement / History Custom Commitments | RecordHash, Batch-local rolling accumulator, BatchID, Blob root, BatchCommitment, RangePublicationCommitment, AcceptedID, History facts, CheckpointID, task and content commitments use their specified Keccak-256 transcripts. The DA Guest applies standard Ethereum KZG and versioned hashes to complete Blobs. |
| Bridge and Custom Merkle Tree | The Bridge MessageID/SourceDomain/RootIdentityID, etc., and Epoch IMT use Keccak-256; each custom tree retains its own specification leaf/node/empty tree, proof, and domain, and these cannot be exchanged. |
| P2P / Executor / Local custom summary | The original object, ContentHash/ChunkHash/GossipMessageID, TreeID/EvidenceID/RootRefID and other custom summaries are uniformly encoded using Keccak-256; Wire, off-chain index, and operation IDs are not upgraded to protocol-verified values. IDs assigned via non-hashing methods, physical DB checksums, and upstream storage formats maintain their original semantics. |
| Ethereum and other external protocols | Strictly follow the corresponding historical specifications: Ethereum Beacon SSZ (SHA-256), EIP-4844 Versioned Hash/KZG, EIP-7685 requests_hash (SHA-256), standard EVM Header/MPT/transactions/Receipts/Withdrawals/CREATE2/compiled, libp2p PeerID/DHT, TLS/Noise/HKDF, signature primitives, etc. No changes to upstream commitments, API tags, or internal cryptography should be made based on a unified algorithm. |
| ZK Proof System Internal Structure | According to the approved certification, the system independently evaluates/freezes the backend derived values of internal hashes, Transcripts, ProgramID/VK, and public values/journal; however, Guest must still calculate the Keccak-256 as required by the actual agreement, the standard SSZ SHA-256, and all external commitments, with no substitution of agreement commitments by proof-friendly hashes. |

**Standardize bytes and domains.** Maintain the actual SSZ/ABI/fixed-field encoding of objects and avoid cyclic dependencies; all custom commitments are isolated in separate domains based on object category, purpose, applicable network/instance, and historical versions (bound via actual standard commitment fields or domains), with fixed field widths/endians, dynamic field lengths/boundaries, and unique encodings. The logical `CanonicalEncode` represents an unambiguous encoding fixed by each domain version, without introducing new generic serialization formats; concatenation of dynamic fields without delimiters is prohibited. Explicitly defined fixed-width node concatenations (such as bridge IMTs) and fixed-length complete Blob raw byte digests are bound according to their respective structures or outer domains, without arbitrarily adding prefixes, altering existing formulas, or mixing root/digests of the same length. Hash256/bytes32 are merely types and do not imply identity or verification rules.

**Version and Implementation.** This baseline applies to independent new networks in both fresh-genesis and legacy-migrate builds, and is used uniformly since Genesis. It does not provide a common parallel hash algorithm, runtime algorithm parameters, dynamic negotiation, or automatic fallback. Each native, DA codec, history, signature proof, bridge and Tile format version fixes its own schema, domains and encoding. The settlement configuration binds the approved schedule and proof routes. The P2P Wire Profile is independent. The historical activated specification is validated according to its own semantics. The CL initialization of the new network does not rely on the root of the old chain CL; the responsibilities of migrating the EVM State from existing old chains and the Ethereum execution semantics remain consistent with the original boundaries defined by §11 and the execution rules.

**Golden Vectors and Acceptance Gates.** T01/T02 establish a common specification vector; Go/Rust/Solidity/TypeScript share the same vector set based on their actual application scopes. Standard SSZ and Ethereum inheritance rules use separate standard vectors for cross-verification. The empty input benchmark for Keccak-256 is `c5d2460186f7233c927e7db2dcc703c0e500b653ca82273b7bfad8045d85a470`, while `abc` (UTF-8 original bytes) is `4e03657aea45a94fc7d47ba826c8d667c0d1e6e33a64a036ec44f58fa12d6c45`. Negative examples for error algorithms (including SHA3-256), domain, byte order, boundary, and root types must be tested. The native object root, outer summary, SMT empty tree/single leaf/batch updates, Witness, DA Record/Accumulator/Blob/Challenge, Wire, and bridge/Executor ID must be recalculated independently. Measurements of native CPU/IO, streaming large objects, and the maximum load and proving cost of the actual external Prover backend are required. The protocol hash algorithms are specified, but machine domain/encoding, locking dependencies, specialized cryptographic security, and actual performance are PendingEvidence and not considered valid for production use based on algorithm uniformity or mock estimates. Related items such as T02/T13/T14/T15/T16/T17/T25, V68/V69/V72/V81/V85/V86/V89, DZ01–DZ04/DZ12, SC06–SC10, EX02/EX04/EX05, and G-B/G-E/G-F/G-G are subject to joint review.


### 9.4 Research Tasks and Finalization Date

Phase 0: Priority verification of acyclic Bid/time/Signer/actual geth execution, cross-domain funds, initial Anchor without loops, native configuration for the next H, normal rotation and bounded parent qualification checks, historical authority of EIP-4788, KZG binding, Zstd Guest, real STF proofs from the external Prover, illegality/feasibility of full proof; parallel SSZ/SMT/index/Pebble dual-instance recovery, direct authorization for L1Origin/Registry and real Hub queueing, IMT/Solidity Proof/Caller/fees, DA estimation; it is not about first freezing all specific ABI/constants before creating a prototype. Only after considering the actual load/safety/proof/storage costs, can the precise Schema, Domain, resources, CodeHash/ABI/version be frozen. For production activation, a machine-verifiable rule set must be released, and it can be rechecked historically.

---
## 10. Implementation Plan, Executable Acceptance, and Release Gates

### 10.1 Development Principles and Module Division of Labor

The project uses Go Module, Rust Cargo Workspace, Solidity contracts, and shared machine specifications/test vectors; the Go nodes maintain a minimal geth patch. Tasks are divided into behavior modules. The following table defines the responsibilities of the code, main definitions, work packages, and key verification items; the directory and function names represent logical boundaries, and the actual repository structure is determined by the project implementation specifications. T/L work packages, V test cases, and Gate use stable tracking IDs.

| Code Responsibilities | Main Definition | Work Package | Focus verification |
| --- | --- | --- | --- |
| `protocol` / `state`: SSZ, SMT, Genesis, schedule | §1.2–1.5, §2.5, §5.5 | T01/T02/T06 | V01–V03/V15/V68–V72 |
| `auction` / `signer`: Open/Bid/Selection/RecoveryNotice/Reveal/Result, current round recovery and authentication entry points | §2, §8.1 | T03/T07/T08/T11 | V01–V09/V53–V59/V68 |
| `execution`: geth difference, joint execution phase 8 | §3.1–3.6, §3.12 | T04/T09 | V03/V30/V33–V39 |
| `roles` / `funds`: Native Identity/Hub/Deposit/Bond/Reward/Heap/FIFO | §4, §5 | T03/T05/T06/T09 | V09–V13/V15/V74/V75/V37–V39/V70–V71 |
| `fees`: Meter/Price/Payment/Vault | §3.7–3.11, §4.9 | T09D/T18D/T20 | V28–V34/V40–V43 |
| `contracts/roles` :OperationsVault and Direct Authorization | §1.7, §5.3, §4.9 | T03, T18D | V13/V21/V31/V60/V75 |
| `l1source` :Public L1PublicationPlan/Historical Authority/Parent Image | §1.6, §3.13, §7.3–7.4 | T10/T17F/T09 | V19–V20/V40–V44/V50–V52/V57/V76/V80 |
| `contracts`: Deployment on both sides/Bridge/IMT/Caller/Refund/Cost | §1.7, §6 | T17/T18/T19/T19G | V21–V23/V45–V48/V50–V52/V60–V61/V77–V79 |
| `executor` / `imt` / `tile` / `proof` / `txmanager` / `signer` (Trading) and Go/TS SDK | §6.12, [Executor Specification](../executor/README.md) | T25 | EX01–EX16, corresponding to V/DZ/P2P |
| Go `da` / `settlement` / `witness`; Rust STF/Guest/Host; Solidity Settlement/History/Verifier | §7 | T14/T15/T16/T17F/T21 | V16–V20/V25/V27/V73/V78/V81 |
| `storage` / `p2p` / `rpc` / `ops` | §8 | T12/T13/T20/T21/T23 | V24/V27/V34/V52/V59/V72 |
| Integration/Release, Legacy Tools | §9–11 | T22/T24; L01–L06 | G-A–G-G, only for legacy G-H/V62–V67 |

Differential = differential testing All T work packages verify the initial PendingEvidence. Record the design status as `PendingEvidence → PrototypeVerified → AuditedForActivation → Activated(version)` respectively; the system can be upgraded only when physical/real proof, negative/difference, cost, audit, and responsible parties are all in place. Devnet mock only isolates development; it is not a financial security evidence. The freeze of DA/proof/historical authoritative special interface can serve as a prerequisite for parallel development; the production Gate can only be closed after a complete real integration.

### 10.2 Work Package and Dependencies

The work package defines verifiable implementation outcomes, interface dependencies, and acceptance criteria. First, the module behavior interfaces are frozen, followed by parallel implementation; finally, a real joint acceptance is conducted. Acceptance dependencies are not equivalent to sequential dependencies in coding.

**Development dependencies (parallel execution allowed; does not imply production release):**

```mermaid
flowchart TD
    A["Phase 0: T01/T02 Project and Protocol"] --> B["T03–T08/T11 Native Roles, OperationsVault, Execution/Fund/Competition"]
    A --> F["T17F Historical Authority: Interfaces and Empirical Evidence"]
    B --> C["T09-core / T10-core"]
    F -->|"Interface has been agreed upon, allowing parallel development."| C
    C --> D["T09D/T18D DA Payment and Direct Withdrawal from Registry"]
    B -->|"T03 OperationsVault"| D
    C --> S["T12/T13 Storage and P2P"]
    S --> E["T14 Real DA"]
    C --> P["T15-core / T16-core"]
    D --> P
    E --> P
    F --> P
    A --> G["T17/T18/T19/T19G Parallel Development for Bridges"]
    C --> I["T15-bridge/T16-bridge Integration"]
    G --> I
    P --> I
    F --> I
    P --> K["T20–T24 Core Acceptance Testing"]
    I --> M["T20–T24 Bridge Acceptance Inspection"]
    A --> X["T25 Executor Special Prototype and API Development"]
    G -->|"Frozen bridge behavior interface"| X
    F -->|"History and Proof Interface"| X
    S -->|"Authentication History Reading API"| X
    X --> Y["T25 Real Joint Inspection: By Direction"]
    I --> Y
    Y --> M
```

**Production release dependencies (all applicable evidence is a prerequisite):**

```mermaid
flowchart TD
    C["Core real-world implementation and applicable Gate mechanism"] --> N["Core production: The bridge is disabled."]
    H["legacy only: G-H.PreCutover"] --> N
    O["Legacy only: Evidence prior to the closure/liquidation of the independent old bridge"] --> N
    N --> A["Specific: Accepted-finalized; Cumulative E > Genesis E"]
    A --> L["Legacy only: G-H.PostCutover Core Migration Review"]
    A --> B["Bilateral Specific BootstrapProof"]
    I["True joint verification of bridges, funds/historical sources/comprehensive proof"] --> G["All bridges follow the G-A–G-G, auditing, and profile standards."]
    G --> R{"Both bootstrap-first and bridge access control meet the requirements."}
    X["T25 / EX applicable direction: real test acceptance"] --> R
    B --> R
    R --> J["All directions target RECEIVE_ENABLED"]
    J --> Q["After source authentication criteria are prepared, SEND_ENABLED"]
    METIS["Independent Gate for METIS Fixed Issuance and Actual Reserves"] -->|Only METIS mapping| J
```

The legacy branch shown in the diagram is only applicable for migration deployment, while the fresh branch does not rely on G-H or independent prior bridge evidence. The closure or liquidation of the old bridge is carried out by an independent plan and approved, and its prior inputs are verified before the formal source State is frozen; G-H does not re-evaluate the liquidation of the old bridge. The migration PostCutover is the core acceptance gate for migration deployment and cannot replace the bridge gate. The applicable core Gate can complete capability acceptance in a real prototype/test environment; the first real Accepted-finalized in the target network is evidence for later bridge activation, rather than a self-raising premise that must exist before Genesis. All bridge joint tests can be completed in a controlled environment before formal activation, and production bridge activation cannot serve as a prerequisite. `T09-core/T10-core/T15-core/T16-core` respectively represent the core sub-deliverables of the corresponding T work package; T20–T24 can be carried out in parallel in advance.

**Core and Bridge Independent Acceptance Matrix:**

| Submission/Implementation Phase | Independent verification of delivery output | Pre-development API access (not for production release) | Joint inspection, corresponding to V and Gate |
| --- | --- | --- | --- |
| `T03` OperationsVault / Phase 1 | Direct two-step business ownership, usable before activation. Check installed permissions and actual operating balances. | T02 deployment and native Genesis |
| `T09-core` / Phase 1 | No Bridge NORMAL: Real EVM/Trading-avoiding system joint execution, L1Origin conditional writing, native subsequent configuration, direct EL permissions, Hub EndBlock, real deposits/FIFO/payments and L1Origin image interface | T04–T08 (including T03 in OperationsVault), `T10-core` Freeze source API (can be parallel) | With `T10-core/T15-core` verification, V03/V10–V12/V35/V37–V39/V52/V75 are the active core scenarios; G-A/G-B/G-C correspond to the applicable core sub-ranges |
| `T10-core` / Phase 1–Phase 2 | Only L1Anchor, actual historical successors and costs, UPDATE/INHERIT and parent-compliant projection; no specific bridge service account/Storage is certified | T02/T08, T17F Historical Authentication Interface, `T09-core` Frozen Image Interface (Parallelizable) | Matches `T09-core/T15-core` with V19/V20/V40/V43/V44/V52/V57/V76; G-D/G-E |
| `T15-core` / Phase 2 | Proof of the true and complete status of the three types of consensus results, true NORMAL, funds/DA, enabled sources, and all actual system operations; bridge services that have not been enabled are not required | T03's OperationsVault, core conversion applicable to T04–T12, T18D's operations withdrawal interface, and enabled source verification interfaces for T14 and T17F | Verified with `T09-core/T10-core/T16-core` and T18D for bridge-free scenarios of V16–V18/V31/V35/V43/V74/V75/V58/V81; G-C/G-E core proves access control |
| `T16-core` / Phase 2 | Based on the real Replay DA and `T15-core`, the two independent operation authorization sets of L1, the continuous Range Accepted, and the specific Ethereum Finality; independent FinalityTracker | `T15-core` Verifier interface, T14, T17F applicable authentication interfaces | Matches with `T15-core/T10-core`: V16/V18/V19/V73/V80/V81; G-D/G-E core Settlement access control |
| `T15-bridge` / Phase 3 | Coverage includes actual E→M Executor standard transactions, M→E outbound/settlement, bidirectional messages/assets/normal refunds, as well as the extended full ZK for Claim/Mint. | Completed integration of `T15-core`; T17/T18/T19/T19G has frozen bridge behavior interface, allowing parallel development | Applicable to bridge scenarios for V21–V23/V45–V48/V50–V52/V77–V79, in conjunction with T17/T18/T19/T19G verification; bridge expansion access control for G-E/G-F/G-G |
| `T16-bridge` / Phase 3 | Immediate L1 bridge consumption of Accepted records and settlement proof, historical root/state, and cross-domain mutual exclusion integration | `T16-core` Frozen Accepted interface, T17F bridge historical Finality interface, and bridge contract frozen interface | For `T15-bridge`, T17/T18/T19/T19G verification, apply to V18/V19/V21–V23/V46–V48/V50/V78 bridge scenarios; the bridge expansion access control for G-D/G-E/G-F |
| `T25` / Executor Special Phase 0–4 | Independent Executor, Permanent Tile/RootRef/Evidence, Go/TS SDK, Dual-Chain TxManager/Signer, and Recovery | The agreed interfaces for T17/T18/T19/T19G, T17F, T12/T13/T14/T15/T16 can be developed in parallel | EX01–EX16, corresponding to V/DZ/P2P; in direction G-F/G-G; no core blocking, bootstrap-first |

Only truly inactive and non-applicable bridge services can be excluded from core verification; enabled sources, DA, local roles, and full acceptance of all actual conversions must not be omitted.

The following work package defines deliverables, dependencies, and key acceptance criteria.

#### 10.2.1 Projects, Agreements, and Permissions

##### T01 | Engineering Baseline and Reproducible Build

**Primary deliverables**: Engineering baseline, Keccak-256 as per §9.3.1 and standard SSZ library/inter-language vector baseline, locked geth/Go/compiler and Pebble v2 dependencies/database format, build with reproducible, minimal patch differential, chain identity; §1.7.7 L1/L2 entity contract deployment matrix and address collision/initialization verification, jointly reviewed by T02/T24

**Dependencies and Joint Acceptance**: Initial

**Acceptance Focus**:

- It must be proven feasible through actual API/code, without relying on fabricated upstream functions.
- Lock down the Geth version supporting Pebble v2, the actual Go module version/checksum, 64-bit operating platform, and CL/EL initialization parameters; all new CL/EL databases are initialized according to Pebble v2 and their actual configuration is verified, and the geth EVM rules or historical StateRoot are not altered due to changes in the storage engine selection.

##### T02 | Protocol Semantics, Genesis, and Versioning Authentication

**Primary Deliverables**: Protocol semantics and versioned authentication relationships, §9.3.1 Hash rules, standard SSZ object Schema/`hash_tree_root`, Keccak-256 BlockID/SignDigest/Independent ID, Unique Keccak-256 Binary SMT KeySpace, hashes and proof rules, Genesis/Signature domain, H/E dual height and S=H alias, Initial unified L1Anchor and native configuration, nominations and historical revenue keys, Registry/Owner initial state, implementation and release approval

**Dependencies and Joint Acceptance**:[T01](#t01--engineering-baseline-and-reproducible-build)

**Acceptance Focus**:

- First, present the logical contract and non-loop dependencies; freeze the shared vector and algorithm boundaries defined in §9.3.1, and implement them using the standard SSZ, without introducing any custom SSZ hasher.
- DA Initial L1 Anchor/Parameters must complete parent state binding and independent authentication before the first applicable consensus block, without relying on the first Accepted in this chain.
- Submit the machine Schema for native SSZ Header/Body/bidding objects, live RecoveryNotice and the signed result window, as well as fine-grained status values, with fixed Namespace/KeyPath, Leaf/Node/Empty, Bitmap single leaf/non-existent/Batch Proof, domain-isolated BlockID/SignDigest, and cross-implementation forward and reverse Golden Vectors for independent RecoveryNotice signature domains; historical replay checks the signed window and derives its deadline with checked arithmetic. Live delivery separately verifies the original-height Validator signature and Notice context; the selected structure must not differ from the verified production bytes and costs
- H/E, S=H aliases and T_open/T_exec/T_cons hierarchical entry logic specification; historical state, wire and protocol versions, signatures and verifications are verified according to their active versions, and version transitions use authenticated forward migration. Freezing Metis native results signing, time validation, current H state authentication, and atomic commit relationships; the time mechanism follows the PBTS rules in this document
- Deliverables: §1.7.7 Dual-chain physical deployment matrix, evidence of L2's occupied Predeploy Genesis account, fixed address for L2ETH, and independent identity for EIP-7997 Factory/NativeTransfer; the actual address of L1 and the candidate slots for L2 must include a list of checked/versioned deployments.
- Initialization and authentication of real L1Anchor, general L1Origin projection, native CL configuration/valid identity/parent payout bindings and Registry/Hub/Treasury Owner as initial EL actual permissions, source domain/instances, and activated L2 Outbox starting point; the same Owner of L1Settlement configures two sets of operational authorization collections. The E→M business boundary is described in §6.5.4; new instances with empty configuration, legal migrated instances, and unactivated sources are verified based on real historical relationships.
- Bilateral bridge Keccak IMT continues to be implemented based on independent historical rules; native SSZ, Keccak-256 Binary SMT, and EVM standard states/transaction commitments are verified separately, with no mixing of Root/Proof.

For migrating and deploying joint L03/L04, it is required to submit `L2StateFinalRoot`, a complete state transition Manifest actually executed by `l2state`, and a dual-root golden vector of `TargetExecutionGenesisRoot` to prove that the old EVM ChainID is retained while an independent consensus Genesis/role identity is established; the old `sourceBlockHash` cannot serve as the parent block for execution on this chain, and all changes in account/address usage/balance/code as well as Consensus initialization are traced back to the final output of `l2state`. T02 also requires defining a Manifest/Root/deployment identity for enabling read-only verification and classification rejection; new Genesis instances are not allowed to be deployed retroactively. The old bridge is handled separately.

##### T03 | Role-Based Cryptography and Historical Authorization

**Primary Deliverables**: CL native identity cryptography, Key/PoP/Historical authorization, Owner nomination sequence and next H configuration, historical frozen beneficiary addresses, normal rotation and candidate Coinbase commitment; Independent delivery of L2OperationsVault in Solidity implementation/deployment/permissions/P1 upgrade; OperationsVault undergoes actual authorization review before T18D, Executor is not activated at initial state; Prover integration, configuration, and adjustment are managed by governance capabilities per §5.3.4

**Dependencies and Joint Acceptance**:[T02](#t02--protocol-semantics-genesis-and-versioning-authentication)

**Acceptance Focus**:

- Reject native same-H self-issuance, old Key/Owner, invalid PoP, illegal atomic union configurations, and no valid Validator; verification hub queueing management authorization, legally queued requests for cross-Hub Owner transfer, native entity authorization during consumption, and duplicate nomination sequence submissions are prevented.
- Authenticate the signing key and SequencerIndex independently of the parent RewardBeneficiary. Require the exact beneficiary in the execution header.
- Install a nonzero OperationsVault owner and no pending owner. Check direct authorization, two-step transfer, withdrawal rollback, inability to renounce, independence from workers, Registry and source pricing.
- Check that all three outcomes authenticate the same parent configuration and complete registered set. Only NORMAL can install successor configuration. Recompute eligibility at each signed Open, including retries on the same parent.
- authenticated parent context is atomically frozen and durable saved before this H is first opened, and can be reused in subsequent Attempts of the same H; the normal rotation of the Validator does not require additional submission, signature, or other fees based on the fully submitted parent history and effective H.

#### 10.2.2 Execution, Funding, and Core Consensus

##### T04 | True EVM Execution and Upstream Differential

**Primary Deliverables**: Lock down the historical Ethereum specification and geth, focusing on ensuring upstream compatibility and differential testing in accordance with §0.2; implement the Metis H/E environment, §3.3 cost differences, independent DA, and system calls/requests/Withdrawal integrations. Other work packages reuse the standard test evidence from T04, while still independently verifying Metis services and interactions.

**Dependencies and Joint Acceptance**:[T01](#t01--engineering-baseline-and-reproducible-build)–[T02](#t02--protocol-semantics-genesis-and-versioning-authentication)

**Acceptance Focus**:

- EVM Dual Height/Environment: The specification for `requests_hash` is bound to the output of the real system. Require zero mixHash and zero opcode output for Genesis, NORMAL and signed recovery. Before verifying the condition block of `L1Origin`, the calling identity of the protected system `CALL`, the upper limit of independent resources, `StateRoot`, transaction isolation, and projection remain unchanged, resulting in zero calls or zero writes. The `Registry` allows direct authentication for ordinary transactions, ensures the same block order and callback security, and provides complete `MPT`/`IMT` real gas.
- Run the tests corresponding to the Fork upstream and perform differential testing against geth (transaction access, Gas/fee/refund policies, call semantics, standard commitments, system operations and RPC, etc.); only clear differences such as §0.2/§1.2/§3.3 are allowed. Verify the commitment of the native coinbase and the original candidate, BaseFee based on the actual Gas cost per transaction for settlement into the Treasury, independent DA and real balances/StateRoot; this execution must not include unsettled funds, and subsequent blocks must show the previous transactions. The coverage standards for refunds/minimum fees, REVERT/OOG, Wei precision, `coinbase == Treasury` and similar sub-items and candidate rollbacks are not defined as separate standard algorithms.
- Verify that the standard feature enablement list per §0.2/§3.12.3, standard operations, and the insertion positions of new Metis operations are compatible in terms of complete order, request types, and status commitments; Ethereum Validator requests with undefined business semantics must not be activated or interpreted as Metis requests; protected system CALLs for BeginBlock/EndBlock use independent dedicated Gas Limits, and neither the number of Transactions nor Receipts increases. Cover state roots, Trace/recovery/proof payloads where both the total user Gas limit and system call limits are reached simultaneously.
- DA does not enter intrinsic/Gas/refund; insufficient coverage for additional DA balance, balance spent during user calls/reading Vault, legal call rollbacks and illegal chunking not recorded, proving the true deduction and standard fee eligibility under §3.8 are established
- Verify, based on historical forks, whether the normal EVM can legally destroy and roll back balances, as well as confirm the system's ability to request a complete transaction scope, transient/access set/refund/isolation created within the transaction. It cannot be solely based on setting a new TxContext as evidence for approval.
- NORMAL: Before the Bid, the frozen combination method T_exec has been completed, and the T_cons of the final consensus result does not return to the EVM; the upper and lower bounds of the new Attempt time, the anchor of the latest execution after the penalty block, the second-level second P execution limit, and the differential of the old value during long downtime are all covered by coverage
- **Only `legacy-migrate` **: Provide the actual geth differential for `NonZeroExecutionGenesisBootstrap`. Do not rely on the upstream default assumption that "the Genesis height must be 0 and the genesis block is obtained from canonical(0)". Clearly define `E=G=sourceHeight` ’s Genesis Header/Hash/StateRoot, prevRandao zero value, `E=G+1` ’s parent execution Hash and zero PREVRANDAO, Fork activation coordinate, CanonicalDB/Head/Snapshot/Ancients and RPC boundaries. Reject the fabrication of a Genesis height of 0 as an ancestral chain, the replacement of the new Genesis initialization rule with the old chain mixHash, and old history retrieval. Complete the import of the final State from `l2state` into the first NORMAL, cold start/restart, and different database scheme comparison tests. If failed, block G-H.PreCutover

##### T05 | Deposit, DA governance requests, and refunds

**Primary Deliverables**: Real funds inflow, public investment in the RewardPool, Hub Owner management requests, native entity requests, EVM result synchronization, refunds, and usage of restricted Treasury balances

**Dependencies and Joint Acceptance**:[T03](#t03--role-based-cryptography-and-historical-authorization)–[T04](#t04--true-evm-execution-and-upstream-differential)

**Acceptance Focus**:

- EndBlock only accepts SubBalance and CL credits as payment amounts.
- Rejected deposits are non-withdrawable and eligible for a single EVM refund.
- RequestHub assigns a unique allocated role/govorship/global sequence for deposits and follows the EndBlock specification for sequential queuing; DepositEscrow only holds the actual funds/refunds. The Escrow→Hub authentication queueing is an atomic transaction with the same source payment as the CodeHash, fake seq, replay, sequence gap, and Hub queueing failure rollback – these must be rejected.
- The Hub manages incoming requests, validates the Owner's authentication, and fixes the actual caller/opKind. When consuming CL, it verifies based on historical entry semantics and business conditions. Legal backlog management requests can still be processed even after the Owner transfers ownership. The entity management and principal are frozen based on the identity and temporary status verification during consumption H. Nomination sequence numbers are bound, not granted by H itself, atomic configuration updates take effect H+1. Rejection attempts to fake the caller/management type, entity topups that have not been submitted when the source request is queued (including predicted IDs that have accumulated until creation), fake source queuing H, and topups after withdrawal. Failed real deposits can be refunded.
- Gwei precision, result synchronization, mutual exclusion, and atomic rollback
- For the public RewardPool, all Gwei contributions have no right to redemption, governance, or withdrawal; Treasury Owner only uses real Wei from this pool. Restricted fundRewardPool real payments are rejected for return to Treasury; no CL fake credits or cross-pool usage are created.

##### T06 | Consensus rights, discipline, and payments FIFO

**Primary Deliverables**: Consensus State rights, Bond/Reward/Bid, Penalty, Treasury, fixed rewards and parent pool budget, certified Binary Min-Heap mature capital, monotonic Head/Tail combined with FIFO, native next H configuration, parent beneficiaries, direct credits and registered membership, and incremental accounting accumulation

**Dependencies and Joint Acceptance**:[T03](#t03--role-based-cryptography-and-historical-authorization)–[T05](#t05--deposit-da-governance-requests-and-refunds)

**Acceptance Focus**:

- An auction NORMAL pays the exact winning bid and reserves the fixed reward only when fully covered by the parent RewardPool. Same-height funding first affects the next height. Verify zero bids, coincident beneficiaries and insufficient pools. A Validator NORMAL pays neither credit even with a funded pool.
- Accepting a withdrawal moves Bond or BidBalance into Pending and freezes Recipient, permanent index, execution time and delay. Verify rejection for insufficient funds in the requested account after settlement of the winning bid.
- The principal-only min-heap uses (matureAt, acceptanceSequence). Mature the bounded parent prefix into FIFO. Pay only from the parent FIFO, preserving order and the frozen permanent index, including zero.
- Verify grouped configuration updates in request order. Only the final valid values apply to the next height. Check that changing the minimum does not create exits, enroll new members or rewrite historical records.
- Authenticate all registered members under §2.6, including those without permission, plus actual additional historical records touched by execution. Measure witness bytes, openings and proof resources at 0 and 64 registrations, with other maximum loads combined only where jointly legal.
- FIFO prefix and standard EIP-4895 AddBalance, incremental authentication cumulative sum, and precise conservation; according to §4.1.3 authentication V1 native bridge constant zero issuance, true Reserve transfer, and Wei precision EVM burn, L2ETH/ERC20 represent asset minting and true transfers without miscounting native supply changes

##### T07 | Bid Qualifications and Public Selection

**Primary Deliverables**: actual bidding eligibility, the highest valid Bid within the same Seq, strict bid increase/complete receipt barriers, local deterministic winner selection and public winner authentication, height-driven Attempt rules, and role/economic constraints

**Dependencies and Joint Acceptance**:[T02](#t02--protocol-semantics-genesis-and-versioning-authentication)–[T06](#t06--consensus-rights-discipline-and-payments-fifo)

**Acceptance Focus**:

- Authenticate all parent roles and eligibility inputs, including an empty registered list and an absent last index. Freeze the signed build time before choosing a source.
- Derive every eligible member directly from the authenticated parent and signed Open. Compare to the declared set, reject omissions and duplicates, and test sparse permanent indices including 0 and 64. A positive BidBalance is unnecessary to bid zero.
- Same H unique activity Attempt. Before signing the Open, freeze the public L1PublicationPlan, authenticated parent context, T_open/T_exec, independent deadline, and local P; no Bid. If closed safely after the attempt, retry with the same H. The count of durability does not reset; Jail only allows access based on the frozen T_open.
- Bid collection verification and selected Reveal full delivery/execution verification are carried out in phases; there is no requirement for all bidders to Reveal in advance, nor is there any delay in pre-Bid authentication for publicly sourced and authorized bids
- Verify receipt order and replacement across both Open responses and BidUpdate. Reserve at most 4 distinct checks per member per Attempt, preserving the budget over disconnect and restart. Verify all admitted originals through a bounded fair pool. Require strict valid increases, idempotent replays and first valid receipt at equal price. Check the weighted scan under §2.2 and recovery of the selected input. Verify timeout, incomplete persistence and unresolved signing responsibility independently. Combine V04 with T09/T12/T13/T15.
- The Sequencer compares itself to the Ethereum specification chain identity verified independently before a Bid, distinguishing it from earlier legally finalized ancestors and local synchronization issues that cause real conflicts; if not recognized or confirmed, it does not participate in this Attempt. This local access control does not include additional consensus votes, network rejection, or consensus exceptions verified by the synchronization committee; the responsibilities for signed Bids/Selections remain in accordance with §2.3.

##### T08 | Consensus Decisions and Safe Signing

**Key Deliverables**: Single Validator consensus decision framework, non-loop object root and BlockID/SignDigest for SSZ NativeHeader/Body, No Reveal Jail consensus state, mutual exclusion between §2.9 RecoveryNotice/RecoveryRound and SafeSigner, active shutdown and crash recovery

**Dependencies and Joint Acceptance**:[T07](#t07--bid-qualifications-and-public-selection)

**Acceptance Focus**:

- Complete result commitments, mutually exclusive signatures across result types, and independent state submission frameworks first
- There are differences in native recovery: unSigned draft/only Selection, signed intention for durable sealed production results, signed in progress with unknown result, signed production results and submitted results; First read the complete WAL/Signer/result preimage before processing the Selection. Commit refers to the legal Metis result after local verification as a combined atomic commit.
- When the Open signing is active, freeze the P; before entering the signing boundary of the production result, prepare the system and read the new T_cons only after passing the runtime threshold. When the intention to sign the production result has been durable sealed, the signature is uncertain or the account has been signed out, only restore the original T_cons/BlockID/complete preimage. After the T_cons is assigned, seal the JailUntilTime/CL root with NO_REVEAL; the freezing execution result of NORMAL is not modified.
- The parent state of the current H, subsequent ConsensusStateRoot, execution anchor, time, and result type must be authenticated within the non-loop signing content. The current result can still be verified when the node is in H state. Independent verification, atomic commit, recovery replay, and complete ZK produce the same result for the same specification input. Close/SelectionSigning/delayed signing response paradoxes, key instance migration, and normal H+1 rotation joint validation
- **INVALID_PAYLOAD** The production inspection for real penalties must also be combined with [T11](#t11--objective-illegal-determination-and-h-slash)/[T15](#t15--complete-state-proof-implementation-and-integration) closure; the framework's signature capability cannot be equated to production capability for Slash
- The consensus commitment binds the parent L1Anchor and the public L1PublicationPlan’s UPDATE/INHERIT to the actual specification input. If the auxiliary History Witness does not sign and can verify the same fact, it will be replaced. The real finalized source verification is completed before Open/Bid are issued. For all three verification results, the public Open applies. Only NORMAL releases a new Anchor. If the public Plan contains an error, the Sequencer is not liable. The actual MPT/IMT for ordinary transactions are verified by Solidity.
- §2.9 Similar to Selection, it supports recovery of historical authorizations, independent domains, precise signing preimages, monotonic rounds, actual windows, Notice/old Worker/result intent mutual exclusion, and the original reliability judgment does not exempt; unknown signatures are recovered first, and do not enter Jail automatically due to ACK, restart count, or Relay failure. SafeSigner binds the Result to the current durable window before signing. The Result commits DecisionWindowStart. T_cons meets that start and the derived deadline for NO_REVEAL. Combined T12/T13/T15 execute V54.R01–R22; the success condition includes a unique common Commit after recovery and the continuation of the next H, and it cannot only verify "no dual signing".

##### T09 | NORMAL Joint Execution and EndBlock

**Key Deliverables**: Realistic standard EVM user transactions, non-transaction protocol system calls with a fixed Gas Limit, consensus EIP-7685 EndBlock/CL request consumption and result synchronization, pre-Bid closures, on-demand application of the published L1Origin in the NORMAL BeginBlock of parent CLs, current public sources which are only available after CL release, latest/historical single ring snapshots, and cross-block atomic authentication for CL/EL. E→M is verified and executed via Solidity source verification within ordinary transactions.

**Pre-development requirements**: T04–T08; use the source input/mirror interfaces frozen in T10 and integrate them in parallel with `T10-core`, without requiring all T10 business extensions to be completed first.

**Joint Acceptance**: `T09-core` and `T10-core` implement parent anchor, source freezing, L1Origin condition application, subsequent native configuration, direct EL permissions, and joint root closure; they bridge real Solidity transactions and fees via T17/T19G, T04, and `T15-bridge` joint testing.

**Acceptance Focus**:

- AuctionOpen freezes the public `L1PublicationPlan`; the Sequencer has passed authentication through a public material agreement, undergone independent verification on the Ethereum specification chain, and completed full pre-execution. The current candidate new L1Anchor is only released in CL and does not participate in this H ExecutionBlockHash; ordinary transactions rely on the parent source projection, while the OperationsVault/Owner/fee rates follow the actual call order; the native role is effective only in the next H.
- According to §3.12.3, the fixed eight-stage process: BeginBlock compares with the parent Anchor general projection. Changes are protected for one write operation only, while unchanged zero calls/zero writes are allowed. Subsequently, there are Treasury, ordinary transactions, parent FIFO EIP-4895, EndBlock requests/Outbox, CL economy, sequential consumption, fund synchronization, this H Anchor release, and joint lock root; these include verification of the parent source projection, sequential subsequent native configuration, real EL permissions, and funds.
- An E→M call to `execute`, `executeRange`, or `executeMessages` is a regular user transaction, subject to the independent DA fees outlined in §3.7–3.8; resource and message execution boundaries follow §3.4 and §6.5.4.
- Standard transactions and block resource constraints are verified strictly based on the activated execution rules; the new non-transaction system calls introduced in Metis operate under the dedicated Gas Limit/byte/state and full ZK limits of their respective historical rules, without reserving any capacity for user transaction Gas or generating ordinary Receipts; the E→M Solidity Proof/Caller work is counted only in the corresponding ordinary transaction Gas.
- Transactions not included in Executor, bridge root latency, or L1 settlement delays do not alone render NORMAL invalid; INHERIT is not possible without new authentication materials, and signed UPDATE Anchors are not replaced with actual specification inputs.
- Root/Ledger/Assets/Receipt and all system migrations are only submitted via legitimate NORMAL atomic operations; invalid candidates or failed recoveries must not leave in a half-state.

##### T09D | Independent DA measurement, pricing, and actual receipts

**Key Deliverables**: Standardized DA Meter, parent state L1 price derivation, dual-cost weighting/exchange rate/absolute upper and lower limits, native parameter next H activation, balance/withdrawal, real OperationsVault and independent capacity

**Pre-development steps**: The protocol/execution foundation for T02–T04, as well as the frozen normal transaction/EndBlock interface of `T09-core`; the DA Meter and T09 normal services can be developed concurrently.

**Joint Acceptance**: Completes the full cost deduction process with `T09-core/T10-core` and T17F as certified source accounts, as well as `T15-core/T16-core`, Parent L1Anchor, Receipt/Status Root, and formal certification.

**Acceptance Focus**:

- Production joint [T10](#t10--share-l1-source-with-this-link-in)'s L1Anchor/updating sub-range access and [T17F](#t17f--ethereum-historical-authoritative-certification)'s price source/updating authentication capabilities
- METIS wei/DA Gas, Whole Integer/Fixed-Point Rules, Whole Block Freezing
- The final price is determined solely by the absolute upper and lower limits, without any additional smoothing steps.
- For transactions that are legally included in DA fees but fail to be executed, the fees are still collected according to the freezing rules, without relying on future DA batches or Accepted; E→M bridge operations use real ordinary transactions and independent source service fees, while OperationsVault withdrawals are part of ordinary transactions

#### 10.2.3 Source Access, Illegality, and Operating Foundation

##### T10 | Share L1 source with this link-in

**Primary Deliverables**: L1 Synchronizer/Source Verifier, authentic historical Finality/Header/Fork/subsequent and historical cost verification for the unique L1Anchor, public `L1PublicationPlan`, UPDATE/INHERIT, general L1Origin conditional projection and bounded history for the parent Anchor; the node settlement index is independent. CL does not verify specific Outbox MPTs or message-by-message root reconstruction, while bridge verification is handled by T17 Solidity.

**Development Prerequisites**: The context of T02/T03/T08, the signing interface, and the core source authentication interface of T17F; it shares the frozen parent anchor, mirror, and block-end consumption contract with `T09-core`, and the complete integration via T09 is not required as a development prerequisite.

**Joint Acceptance**: `T10-core` and `T09-core/T15-core` jointly verify the unified Anchor UPDATE/INHERIT, historical costs, and parent projection atomic commits; the true source, finality, and subsequent closure of T17F are also confirmed, while the external settlement index is independently accepted by T16/T20/T21. The bridge extension is also subject to joint acceptance with T17/T18/T19G.

**Acceptance Focus**:

- Certified Ethereum finality, Beacon/Execution association, historical header/fork, trusted starting point, subsequent and fee fields; reject forgery or rollback/high-hash-different hash. Legal historical subsequent can skip intermediate blocks; infinite INHERIT.
- UPDATE's candidate Anchor/specification input signatures are frozen and verified before opening, and independently checked before signing Bid; the auxiliary History Witness does not require signing and can be replaced with the same facts; only published in this H NORMAL mode. EL `L1Origin` BeginBlock is determined solely by whether the parent universal projection has been applied, and the current Plan does not revert; it has an independent Gas Limit/resource cap.
- L1 Synchronizer cache is not an agreed authority; the Sequencer’s independent local verification/hindrance policy only determines whether a Bid is accepted; the accepted Anchor and the actual specification input cannot be replaced; re-generating auxiliary History Witness for the same fact is allowed; the public release plan’s own errors are not attributed to the Sequencer; there is no cryptographic guarantee for absolute UTC latestness.
- Historical L1Origin provides a universal StateRoot and identity query. For unknown/evicted entries, no universal historical Anchor recovery is provided. The verifiability of specific old messages is verified by T17/T18 in accordance with §6.10, and normal output blocks are not blocked due to changes in L1Origin cache.
- The specific source authentication and enforcement responsibilities for bridges are implemented by T17 in accordance with §6.5.4 and §6.10.

##### T11 | Objective illegal determination and H Slash

**Primary Deliverable**: INVALID_PAYLOAD preimage/objective assessment/equivalent to H Slash, complete State Guest proof input and rejection vectors

**Dependencies and Joint Acceptance**:[T06](#t06--consensus-rights-discipline-and-payments-fifo)–[T09](#t09--normal-joint-execution-and-endblock)

**Acceptance Focus**:

- Joint [T15](#t15--complete-state-proof-implementation-and-integration) True and Complete Proof Review
- Must accurately implement Hashing, versioned bounded InvalidityPredicate, and classifications for incomplete evidence/local errors/DoS; it must be consistent with the actual illegitimacy proofs of Rust State Guest, and Guest panics/lack of Witnesses shall not be used as Slash.
- Preimage of the original illegal and attributable state obtained reliably before recovery cannot be eliminated due to restart or new request attempts; the recovery round only allows the original candidate to deliver, without allowing price change or preimage to cover up the illegality. Cases with missing status, unknown signature, public input illegality, or Validator/Relay failures are not disguised as objective illegality or automatic Jail by the Sequencer; this is consistent with §2.9 and V54.R03/R06/R21.

##### T12 | Atomic Storage, Recovery, and Historical Archive

**Primary Deliverables**: Durable persistence based on Pebble v2 for SSZ Typed Value/Keccak-256 Binary SMT Node Store/Batch Witness; Cross-instance coordinated submission and installation progress for checkpoints such as Consensus/EVM/Outbox; Signer Safety durability record (with synchronized WAL or equivalent implementation); Heap/FIFO/native configuration/nomination/parent payout bindings/refund and actual OperationsVault/Owner/fee structures; L1Anchor/role and parameter versions/Anchor update status; Independent index and archive for FinalityTracker; Snapshot/GC

**Dependencies and Joint Acceptance**: [T04](#t04--true-evm-execution-and-upstream-differential),[T06](#t06--consensus-rights-discipline-and-payments-fifo),[T08](#t08--consensus-decisions-and-safe-signing),[T09](#t09--normal-joint-execution-and-endblock)

**Acceptance Focus**:

- Pebble v2 CL/EL independent instances, version/KeySpace/Node Store, synchronized Batch/WAL, and reconstructable Witness all meet replayability code validation criteria; for the same `CommitID`, corresponding H/CL Root/EVM Root/BlockID, the verification single-instance atomic Batch does not rely on cross-instance atomicity assumptions, and after an exception, only a consistent Head is visible
- Power outage: No queueing, no funds, no root half-submission; no duplicate enqueue or payment; preimages signed can be recovered; SMT COW, node sharing, GC, and both complete and pruned Snapshots can reconstruct a unique subsequent root from the specification parent root and batch state, with no isolated nodes, half-state rollback, or cached authority
- Historical prices, fixed reward amounts, and parent pool budgets can be recalculated and will not be overwritten by current parameters.
- authenticated parent context, Attempt allocation/close/SelectionSigning in progress status, precise Open/Selection/delivery evidence, original P/Fence, T_open/T_exec, production result signing intention and complete preimage, in-progress signing, signed results/atomic commit status, and Signer durable signing record verified using the same recovery path; Snapshot does not roll back durable signing responsibility records, and does not treat the old Selection as a new Attempt with no responsibility
- L1Anchor This H released, L1Origin parent projection BeginBlock conditional application, actual OperationsVault/Owner/fee rates, Hub queue/queue/sequential successor native configuration, parent payout bindings, DA/M→E operational funds and real bridge transactions recovered under the same CommitID/full ZK relationship; the current new Anchor is not visible in this EVM in advance.
- The original L1 message, historical RootIdentity/authentication evidence, the actual Blob/Publication, and the Accepted facts can be independently restored over the long term; Snapshots do not reset the final state, paid amounts, or root cache.
- Anchor UPDATE The fixed identity and long-term recoverable input of the actual specification allow the History Witness, which authenticates the same fact, to be reconstructed. The actual bridge MPT/IMT and cache are verified by ordinary transactions. The Snapshot includes authentication for parent CL/EL, L1Origin, native configuration/nomination/returns, OperationsVault/Owner/source rates, funds and history version; FinalityTracker is reconstructed separately. L1 reorg or index loss does not affect CommitID/state root. For real-world finalization conflicts, follow §8.2.2.
- Verification of the backup of the Pebble v2 database and restart recovery; the non-rollback signing responsibility record of Signer cannot be cleared due to local Snapshot or DB rollback; it is necessary to confirm that the geth historical database and Archive/Ancients data are valid and not mistakenly assumed to be managed entirely by the same Pebble KV.
- Persistent Bid includes the complete receipt sequence number, the highest valid item replacement relationship, the deadline barrier, and candidate references. RecoveryRound stores the allocation/notification intent/signing/current window/service facts, as well as the available records for the preimage of this round. Errors are injected via V54.R01–R22 on real new processes, Signer, dual Pebble instances, and Relay. Undrained active stops, upgrades/binary rollbacks, Notice/result signing cut points, old Workers, and half-installations are covered. After the error is resolved, the original result is reinstalled uniquely and the next H begins. Old candidates are cleared, and conflicting unresolved responsibilities/references exist. The failure log does not force all entries into the specification Replay.
- **Only for `legacy-migrate` **: Perform read-only startup validation from the frozen target root on `l2state`; during the initial startup, fully verify the canonical/Genesis StateRoot of `E=G>0`, as well as the protected pre-deployment CodeHash/nonce/Storage/permissions/funds and `LegacyStateDispositionRef`; subsequent restarts should check the history of the Genesis commitment and the current legal Head/status/upgrade relationship, and must not mistake the current Storage/balance, which can legally change, for a migration root error. Reject missing or incorrect migration accounts, and prohibit the startup of automatic patches. Conduct comparative tests for fresh DB, installed DB, full/archive, path/hash, cold restart/cut power/snapshot recovery; do not import old Block/Tx/Receipt/indices or historical hashes into the new database

##### T13 | P2P, Delivery, and Fragment Protection

**Primary Deliverables**: Implementation of P2P, hidden core Relay network, Bid/Reveal preimages delivery, continuous H synchronization, transaction pool network adaptation, and fragment protection, in accordance with §8.4 and the independent [P2P Specification](../network/README.md).

**Dependencies and Joint Acceptance**: [T07](#t07--bid-qualifications-and-public-selection),[T08](#t08--consensus-decisions-and-safe-signing),[T09](#t09--normal-joint-execution-and-endblock),[T11](#t11--objective-illegal-determination-and-h-slash),[T12](#t12--atomic-storage-recovery-and-historical-archive)

**Acceptance Focus**:

- Transmission does not alter the consensus Hash, anti-replay, compression bomb, and overlimit sharding false positives; special features V82–V91, Relay ACL/address isolation, redundant paths, maximum legal bidding delivery, and overall network load are evaluated according to independent P2P specifications, and are not repeated in this document.
- The lack of a comprehensive study on the historical sources of the bridge does not constitute a hard prerequisite for P2P [T10](#t10--share-l1-source-with-this-link-in)/[T17F](#t17f--ethereum-historical-authoritative-certification)
- For the public candidate Anchor, the specification input, the independent replaceable History Witness, and the selected ordinary transaction each have verifiable fragments, sizes, and decompression budgets for MPT/IMT calldata; when reusing an authenticated RootIdentity, the transmission specification reference and member proof are provided, and the historical complete authentication materials can still be used. The transmission of compression does not alter the specification proof, signature input, or illegal original bytes.
- In conjunction with T10/T12/T14/T16/T17F, it enables joint Replay Import for P2P/DA, independent derivative/reorganized recovery based on complete authenticated Batch recovery, archive of original Blob, and access to verifiable Snapshots. The test uses a substitute Witness that does not alter the receipt/signing responsibilities. Complete Batch/historical replays are not installed repeatedly alongside the common Head (P2P V88/V89, DA/ZK DZ08–DZ13).

#### 10.2.4 DA, Complete Proof, and Settlement

##### T14 | DA Release and Recovery

**Primary Deliverables**: Independent Go DA Tool, SSZ Replay Record, Record-aligned Segment, 254-bit Blob, Batch Manifest, Batch-local Keccak-256 Rolling Accumulator, frozen Batch Handoff/independent data acquisition, real publication, long-term DA Archive and joint Replay Import; achieving DA Guest/individual Blob KZG equivalence with T15. In accordance with the [DA and Proof Specification](../da-settlement/README.md) §3–7/13–17.

**Dependencies and Joint Acceptance**: [T02](#t02--protocol-semantics-genesis-and-versioning-authentication),[T03](#t03--role-based-cryptography-and-historical-authorization),[T12](#t12--atomic-storage-recovery-and-historical-archive)

**Acceptance Focus**:

- The real Blob/official publication is bound to the same-byte decoding/KZG commitment verification of Manifest, Accumulator, and single-logic DA Guest, as well as the complete State Proof. It can derive output/Witness non-repeating DA. It verifies out-of-order multiple transactions, repeated/competitive publications, error candidates do not occupy the Accepted height, strict full coverage, and real costs/archive.
- Save the winning SignedBid according to §2.2/§7.2; according to §2.9, the signed decision window start is saved in the Result, and live authorization stays in the signer journal. Combine V04/V54.R19 to verify the actual recovery and the upper bound of a single H input.
- Implement the Go/Rust Codec with cross-language vector, Zstd/NONE candidate, and Guest decompression costs, as well as a security argument and empirical testing for the Guest verification of complete Blob commitments; Version V1 does not include on-chain assembly queues, independent frames, or general cross-Batch deduplication.
- Cover the closed root/source leaf preimages and reconstructable member proofs after Epoch switching within the M→E source execution block, as well as the messages/proofs of ordinary E→M Executor transactions that have been **actually included**; the replay input range follows §7.2. The recoverability of authenticated references shall be verified separately from the storage of only roots/hashes.
- Public UPDATE: signed Anchor/actual specification inputs and ordinary transaction MPT/IMT calldata can be recovered; the same as History Witness can be rebuilt. The revocation of the release does not void historical legal registrations; other authorizations allow publishers to continue distribution, and the authoring entity can use the registration without the need for a release; complete authenticated Batch recovery, joint Replay Import, and the original real Blob can be archived for a long time.
- In accordance with §7.2.5, DA/ZK §7.3/§9.4, after joint T15 acceptance of Prepared, deliverable on a durable basis, notification of loss/chaos/repetition, independent Ethereum/archive acquisition, no need for Prover ACK publication, original Publisher offline recovery, image mismatch rejection and GC retention responsibility; no additional native Batch signature or on-chain authorization is added.

##### T15 | Complete State Proof Implementation and Integration

**Main Deliverables**: Full consensus/EVM state transition from SSZ native object root and Keccak-256 Binary SMT old root to standardized Batch Witness to new root, including DA/fees/funds, historical Verifier/upgrades, and complete ZK proof of stateless execution from the external Prover; proof per §7.1 that L1Origin parent Anchor projections are applied on demand at BeginBlock, along with actual OperationsVault/Owner/fees, Hub queue authorization, and CL sequential consumption/parent successor configuration/parent payout bindings; new sources in this H are only published after authentication by CL, along with latest/historical single-ring identities and retirement, ordinary transaction Gas and independent system CALL Gas Limits, as well as logical atomicity of joint conversions. Physical joint installation and power failure recovery are verified by T12/T23; deliverables include Go Witness Export, Rust CL/EL STF, DA/State/Signature/History Guests, recursive aggregation and genuine Proof, Prover Batch Admission/conditional parent Anchor and advance proof scheduling; per specific sections §6–10/16–17.

**Development Prerequisites**: For T03, the OperationsVault; for T04–T12, the core interfaces applicable/transition implementations; for T18D, the operations withdrawal interface; for T14, the DA release and recovery contract; for T17F, the historical source authentication interface is already enabled. First implement `T15-core`, and T16 does not need to have completed Accepted or all bridge services ready.

**Joint Acceptance**: `T15-core` and `T16-core`, `T09-core/T10-core` are closed with a true proof and Accepted; when the bridge is enabled, `T15-bridge/T16-bridge` further conducts a joint acceptance with T17/T18/T19/T19G for the true E→M/M→E transaction; DA operational fund withdrawals are also subject to joint acceptance with T18D.

**Acceptance Focus**:

- Replay based on the source protocol version: Verify the winning Bid, its historical eligibility, descriptor and Selection. Fully execute the final selected candidate. The full pre-execution for each bid increase is jointly verified by T07/T09; there is no requirement for the Guest to obtain all candidates from the replaced quote. Replay verifies the signed DecisionWindowStart and derived NO_REVEAL deadline under §2.9.4. Live delivery verifies the Notice and round binding. The collecting Validator is responsible for ranking timely valid quotes. T07/T08/T12/T13 review receipt order, clock and availability evidence, and recovery-round history.
- The deterministic relationship between the real parent/current consensus root and H/E, T_open/T_exec/T_cons already signed, valid signatures and historical role authorizations, Bid/Reward/Slash/FIFO/Treasury/Deposit, DA Meter/Parent L1Anchor, complete real geth transactions and EIP-7685 requests are verified; for NORMAL, verify zero PREVRANDAO in the original header and EVM; BaseFee is settled per transaction according to §3.3 and maintains visibility within the block. It is necessary to cover the SSZ object root/BlockID, SMT Key/Leaf/Empty/Bitmap/Batch Multiproof, Min-Heap earliest mature prefix, FIFO Head/Tail, parent and subsequent native configurations, nominations, direct credits, bidding principal, and cumulative real state transitions. It tests the worst-case combination batch ZK cost of Keccak-256 SMT and standard SSZ SHA-256 Merkleization; real-time PBTS receipt checks, healthy clocks, and physical durability meet the evidence boundary requirements of §7.1.2, and are not included in the independent UTC proof commitment.
- Only L1Anchor UPDATE/INHERIT, real historical successor/Fork/cost and signed public input, parent L1Origin general projection is complete with ZK; changes are written, constant zero calls, new Anchor does not return to the block execution. Direct vault owner permissions, ordinary Owner operations, Hub queue authorization/CL consumption and parent qualification checks are all subject to a complete proof; not bound to the future L1 submitter or operation authorization set version.
- Record the full cost of all parent membership openings, including denied and idle members. Check the 64-member limit independently of the number of retired indices. Report additional records needed for requests, payments and key changes separately.
- Replay public E→M transactions in NORMAL with historical projection, account and storage openings, ordered ranges, actual Caller execution, principal movement, fees and results. Preserve atomic rollback and source event attribution. Include authenticated delivery, cancellation and refunds in T15-bridge and T16-bridge.
- The actual charges for DA, Vault balance, the direct withdrawal permissions of the current OperationsVault Owner, and rollbacks belong to T15-core; the fixed METIS charges for M→E, the local rate/version and entry snapshot of L2Outbox, and the matching BridgeFeeCollected and MessageAppended events belong to T15-bridge. The public single/batch consumption for Ethereum Solidity and the final access for L1 certified Ethereum are approved by a joint review of T16-bridge/T18/T17F, and no prior proof of future L1 target execution within the ZK of the source Metis Range is required.
- The full standard execution coverage complies with §0.2/§7.1; Metis non-trading system calls use an independent, deterministic Gas Limit and real SystemResults/Trace/state/proof limits, without consuming block Gas resources from standard trading or generating ordinary Receipts. E→M standard trading does not involve repeated system measurement; source-side ETH Escrow support and capital conservation still require real authentication.
- According to §7.2.5, DA/ZK §9.4, acceptance of independent parent anchors and historical role authentication, Host untrusted input pre-check/rate limiting/deduplication, replaceable Witness, parallel execution of predecessor dependency closure and bounded condition proofing, separation between Verified and submitable; incorrect public key/root/signature, unclosed parent dependency, bad Blob and malicious duplicate tasks cannot bypass the Guest or utilize unbounded resources; Reorg/competitive acceptance followed by review of the actual parent anchor and official coverage, the reused Proof still matches, the task remains frozen without modification.

##### T16 | Settlement and Consecutive Accepted

**Main Deliverables.** The same L1Settlement Owner manages separate `authorizedDAPublishers` and `authorizedProvers` sets. Register only the required Publication data. Atomically accept 1–64 complete ordered Batches, bound to the exact parent StateAnchor, live publication masks and KZG verification in the DA Guest, the History checkpoint, and the final aggregated Proof. Keep an immutable AcceptedRecord, a single cursor, and an independent FinalityTracker.

**Development Prerequisites**: Frozen proof/Verifier interface for T14 and `T15-core`, corresponding historical authoritative certification for T17F; T03 does not need to provide L1 permissions, nor is the complete bridge service required to be completed.

**Joint Acceptance**: `T16-core` and `T15-core/T10-core/T09-core` complete the actual DA, full proof, and continuous Accepted/Finality; when the bridge is enabled, `T16-bridge`, `T15-bridge`, T17/T18/T19/T19G are used to close the two-way fund proof; T20/T21/T23 verify the FinalityTracker independent recovery.

**Acceptance Focus**:

- First real no bridge NORMAL Accepted: Still need to verify the cost field of L1Anchor with DA enabled; no need to wait for bridge asset business to be ready
- Check each immediate caller, wrapper permissions, two-step ownership, revocation and isolation from upgrade governance. Verify all Blob positions, exact parent, rules, ordered list, replay fold, masks and actual checkpoint. Reject duplicates, gaps, stale parents, wrong or disabled programs, mismatched versions and partial Batches. Permit competing publications and a single atomic acceptance of consecutive complete Batches.
- Bind consensus, EVM and full state roots at Settlement. L1Anchor, native configuration, nominations and historical rewards belong to ConsensusStateRoot. The EVM commits owner and pricing state, Vault and principal balances, delivery results and Outbox state. A source root alone cannot establish a target result.
- Authenticate the specific Accepted-finalized record in Ethereum finalized history. Check that a delayed or rebuilt FinalityTracker still binds the exact local BlockID, roots and execution anchor, that reorg preserves installed CL/EL, and that genuine finality conflicts halt affected operations. Bootstrap requires cumulative E > Genesis E. Exercise complete Batch authentication independently through DA Replay and the shared Replay Import path.
- Verify separately for DA Publication, Accepted, and Accepted-finalized: Valid and complete proof that the current range is acceptable but not yet finalized; lacks the historical authentication rejection required by State Proof, and the finality of the new Accepted only blocks payments and activations that depend on finality.
- For joint T14/T15 verification, unpublished Prepared Batch can be proven in advance but must not be accepted. When the parent anchor registration or all Publication/History registration is missing, submissions cannot be made or rejected on-chain. The authorization for calculation opening and submission/formal submission is separate. The predecessor anchor is identical to all others, allowing reuse for subsequent tasks. Different anchors or partial overlaps result in rejection. No additional ACK or Batch signature is required (§7.2.5, DA/ZK §9.4).

##### T17F | Ethereum Historical Authoritative Certification

**Primary deliverables** include independent Ethereum CL/EL verification, permissionless Registry proxy registration via EIP-4788, the Range History Guest covering all required facts, native verification of the registration and specific Accepted endpoint, and recovery from the approved historical trust anchor.

**Dependencies and Joint Acceptance**:[T02](#t02--protocol-semantics-genesis-and-versioning-authentication)

**Acceptance Focus**:

- The true history of L1Anchor authentication: connections with Finality and Beacon/Execution, subsequent and identical BaseFee of the Header, historical fees such as excess_blob_gas, and the initial Fork; malicious committees, rollbacks, incorrect subsequent versions, unknown forks, and lack of historical records do not increase the latestness predicate.
- The signed Anchor and the actual specification input cannot be changed; the auxiliary History Witness can reconstruct or replace the same fact. The finalized source is verified before signing; the post-signing proof ensures the Finality, true UTC, or latestness of the actual signing moment. It is clearly linked to a reliable starting point, EIP-4788 circular window, historical commitments, skipped slots, and the true execution of ePBS.
- According to DA/ZK §10.4, the interface for checkpoint selection/coverage verification, registration transaction construction, and precise registration fact query is provided, along with the frozen historical parameters and recovery evidence. It also covers the T21 verification limited window, unknown transaction results, L1 reorg, and recoverability after a long-term outage. T17F does not replace the actual registration operation acceptance of T21 with an interface delivery.
- On Ethereum, verify the exact stored height and AcceptedID, including an earlier call in the same transaction. Rollback removes any dependent cache, delivery and payment. Verify a subsequent transaction in the same block, a later block and a sibling branch with a different ID. Independently verify the native finalized record for archival and release.
- Deliver the authentic historical certification algorithm and proof (special sections §10/12/17); no alternative to Oracle or general RPC/optimistic/force-update; rejection for unknown Fork; pending without closure remains PendingEvidence. Specific business MPT/IMT is actually verified by Solidity.

#### 10.2.5 Two-way bridges, cost funds, and asset refunds

##### T17 | E→M Solidity Source Verification and Executor Execution

Verify real source events and membership using the Solidity [wire rules and remote storage proofs](../contracts/messages.md). Apply the T17F authenticated projection, exact proxy bindings and range semantics before any execution. Preserve old roots and deployment metadata for historical recovery.

T03, T04, T09-core, T10-core, T17F and the frozen interfaces of T18, T19 and T19G establish the inputs.

**Joint Acceptance**: The actual bridge transactions are released only after the certified Ethereum finality, complete DA/ZK/Settlement, and asset/charge audit for T18/T19/T19G, `T15-bridge/T16-bridge`, and T17F have been completed. The L2 Active Executor is independent from the L1 DA Publisher / Authorized Prover; there is no requirement for them to be part of the same entity.

**Acceptance Focus**:

- E→M Regular transactions read the finalized StateRoot from the universal L1Origin, then fully verify the Outbox Account/Storage MPT, code/governed proxy runtime/layout, root/count or sealed roots, as well as the last Epoch, before performing IMT verification; the authenticated RootIdentity can be cached permanently. Rejection of incorrect anchors/domains/instances/code/layouts/counters, fake caches, or candidate new anchors is allowed for early use.
- In real-world standard EVM transactions, Solidity validates the complete Message Envelope, SourceNonce/Domain/IMT leaf/single leaf and RangeProof, as well as the complete historical MPT/RootIdentity cache, and executes according to any valid message order specified in §6.5.4.
- Verify actual bytes versus prices, stale versions, exact value, fee independence of message identity, and final recipient and supply changes on both chains.
- Inspect the slot-zero result mapping before and after a compatible upgrade. A successful CALL or payment sets Succeeded. A reverted CALL rolls back the batch. A recipient or retirement cancellation sets its distinct code and the latter includes a cutoff. No path pays a submitter from the source fee.
- Check that both orders of clearing a pause and a restriction keep the other control effective.
- Verify source and destination owner permissions independently. Even disabled members require valid proofs. They wait without blocking neighbors in ordinary delivery, unless a retired asset below its cutoff is automatically cancelled. Recipient cancellation remains available under restrictions.
- Verify ETH service fees are already held in L1OperationsVault at send time. Delivery, waiting, cancellation and refunds leave the original fee there.
- Verify Escrow holds ETH principal, and only authenticated asset payments can change L2ETH supply. Compare native transfers and vault receipts independently.
- Separate public submission from the locally configured worker. A change of Dispatcher owner in one action affects subsequent checks while all prior results and source prices remain fixed.
- For the worst-case MPT/IMT Gas/ZK scenarios, the true feasibility of a single message, the K_origin mechanism for old messages that have been eliminated and have no cache, is recovered from the current authentication state via sealed roots or the last Epoch. Instance replacement retains the historical identity. The verifiability of historical messages complies with §6.10.3; if a legal path is missing, the corresponding activation/upgrade is blocked. According to V50/V77 tests, includes WAITING, returning to the final state, the root caches for the new final state and protocol rollback, as well as the consumption and cost states.

##### T18 | M→E Outbox and Operation Bridge Fees

**Primary Deliverables**: M→E 32-layer Keccak Epoch IMT, root/globalCount checkpoint, sealed Epoch state proof, Ethereum Solidity’s root/single-leaf/RangeProof verification and single message/batch sequential execution, per-message results and public executor access; independent `L2OperationsVault` METIS actual fees, L2Outbox local fixed rate/single monotonic FeeVersion and entry snapshot, current OperationsVault Owner authorized withdrawal, P1 code/deployment/upgrade and real balance preservation.

**Development Prerequisites**: The Outbox interface of `T09-core`, the direct Owner query interface of L2OperationsVault on T03, and the shared IMT rules on T17; Target execution integration: The prove/Accepted interface of `T15-core/T16-core` and the applicable Finality capability. Vault payment and withdrawal can be developed independently, without relying on Accepted/Finality.

**Joint Acceptance**: Completes the closed-loop process for historical Root, batch execution, service fees, and asset security in collaboration with T17, T19/T19G, `T15-bridge/T16-bridge`, and T17F.

**Acceptance Focus**:

- With reference to [T17](#t17--em-solidity-source-verification-and-executor-execution)/[T17F](#t17f--ethereum-historical-authoritative-certification) source authentication and [T15](#t15--complete-state-proof-implementation-and-integration)/[T16](#t16--settlement-and-consecutive-accepted) bridge expansion joint inspection; this work package is not considered a development dependency. Source transactions are appended together, with CL appending message by message; operational fund withdrawals follow the standards of real ordinary transactions such as Gas, DA, rollback, and complete ZK acceptance
- Charge the fixed local native METIS price on either kind of M→E send. Collect ETH at the Ethereum source according to the actual Generic data and requested gas or the flat asset price.
- Commit each local send, allowance or native payment, principal movement, Vault receipt, append and log atomically. Failure restores all of them, including the pre-call allowance.
- For modifications to the same block/transaction source rate, the sending entry capture version and amount must be consistent with the actual call order; callbacks cannot produce Append operations across a permanently closed, exclusive nonce. There is also mutual exclusion during source instance switching/sending. The Owner can pause/recover normal sending and the lifecycle operations that are being checked, and only the Owner can pause sending.
- The public and third-party executors can publicly submit proof of message members and invoke the target contract. The legal wrapper/multicall processes multiple messages sequentially, permanently consuming slots and in-transit locks shared across entry points by MessageID. The executor charges with independent authorization and independent settlement, without altering operational funding rules or making deductions from principal or existing bridge fees without authorization. The caller must not modify the parameters of frozen messages or the Caller identity. Different executors using the same SourceKey use their own specification Callers, while the same SourceKey allows sequential reuse. Executors/wrapper do not become the actual target Caller.
- Verify real-length ordered roots, promoted nodes, proof order, rollover, global count, the 96-byte getter, the 97-byte request and the unchanged or inherited checkpoint across Solidity, Go and Rust.
- According to §7.4.2, Solidity specifies the actual finalization qualifications, checkpoints, and historical RootIdentity that are accepted. The L1 actual assets must be rejected immediately after the creation of a new record within acceptRange. The previously independently authenticated finalization registrations and the complete RootIdentity cache can be reused according to §6.10.3. The error ranges, instances, versions, and root caches must not be mixed together. Even if the cache is hit, the member and current business qualifications must still be verified. The cache boundaries for WAITING, state return, and rollback are compliant with V50/V77 requirements.
- Ethereum uses the single executeMessages entry for 1–32 nonempty disjoint ranges, authenticates every member, then executes in input order. Open the exact Accepted checkpoint or a historical complete epoch under the authenticated deployment.

##### T18D | DA Operational Funds and Withdrawals

**Primary Deliverables** include L2OperationsVault deployment, ownership and withdrawal checks, source-specific receipts, balance reconciliation, queries and audit events (§4.9).

Requires the T09D DA payment and the T03 Vault owner, pending owner and transfer interfaces.

**Joint inspection**: Completes the closure of real funds and permissions with T09D and T03/T09-core; completes the proof of the full status of activated DA receipt and withdrawal, as well as the production access control, with T15-core/T16-core. Production inspection does not constitute the L1 final condition for each individual withdrawal.

**Acceptance Focus**:

- According to §4.9, withdrawals of the actual balance, any legitimate Wei amount, external transfers, the current OperationsVault Owner one-time read access authentication, the two-stage handover of OperationsVault Owner, and the refusal of the old Owner are all valid. Worker configuration or Vault ownership changes, L1 two-set work address changes, and Prover adjustments do not alter vault permissions or the balance; withdrawals are rejected solely based on these identities, pendingOwner, or self-reported roles.
- Multiple independent entries or transactions in the same block/transaction, valid vault handover within the recipient callback does not rebind the current amount/recipient; the next entry queries a new OperationsVault Owner; verification of privilege abuse/excess usage/reentry, transfer failure/outer rollback, transaction order, candidate abandonment, and power restoration. Combined with T18 verification, source-specific accounting and isolation from principal are verified.
- When L1 DA has not been released, proof of completion is lacking, or Accepted is not finalized, legitimate withdrawals that meet other security conditions can still be executed; the actual funds are consistent with the EVM root/complete ZK, without generating additional supply or automatic compensation claims.

##### T19 | Asset Reserves, Permanent Retirement, and Refunds

Verify the [asset and custody rules](../contracts/assets.md), exact principal, permanent closure, both cancellation reasons, single-use refunds and long-term backing of each representation.

**Development Prerequisites**: The funding/source protection interface of `T09-core/T10-core`, the frozen message final state and asset mapping interface for T17/T18; real Reserve/Escrow and NativeTransfer can be implemented simultaneously, without requiring a full T17/T18 bridge business acceptance as a prerequisite.

**Joint Acceptance**: A review process with T17/T18/T19G, `T15-bridge/T16-bridge`, and T17F to ensure real payments, refunds, L1 finality, general refunds, and delivery are mutually exclusive, and all assets are preserved.

**Acceptance Focus**:

- Reuse the general source interface of T10, the specific finality of T17F, and the local role interface of T03; independent two-way BootstrapProof, with target reception preparation preceding source transmission; normal local suspension does not revoke reception preparation.
- `L2NativeReserve` Genesis genuine legal funds and disabled permissions; METIS activation requires verification, L1 prohibits new minting (Burn cannot be resubmitted), issuance/upgrading permissions and genuine initial reserves, native supply conservation, and cross-chain settlement as per §6.1.2. T02 and applicable existing State audits provide a true initial state; when there are no active responsibilities, `B0 >= U0`, when responsibilities exist, they are fully counted. `P_EM/P_ME`. The amount of Reserve itself cannot prove L1 support, the supporting principal from old bridges or other domains cannot be counted repeatedly; any lack of compliance only blocks METIS assets, without creating fictitious balances.
- Based on a consistent authentication history, `B >= U + P_EM + P_ME` and `U` include EVM rights that can be redeemed in addition to the Reserve, as well as the complete CL custody rights under §4.1.3. Unassigned RewardPool, pending settlement Treasury, and unpaid reserved amounts are not counted; each pending principal amount is counted only once. For `FAILED`, the actual source refund is still pending, and METIS fees have been included in `U` without an additional addition. Real Lock/Release/Unlock/Refund, CL/EL migration, native Burn, and internal fee transfers respectively demonstrate binding constraints; T25 only uses consumption evidence for derived reconciliation and alerts.
- The true, reserve, and refund relationships of Lock/Burn are verifiable, with dual payments being mutually exclusive; the minimum unit of assets is 1:1, and automatic refunds are not triggered during shortages or safety blockages; the bridge principal is not used for other funding areas.
- Commit the asset movement and Succeeded together. A failure reverts the transaction. A valid retired member below cutoff is cancelled in ordinary mode, even during a pause or disablement. A recipient may also cancel before retirement.
- Any address can initiate E→M asset delivery through a regular transaction, **without NORMAL mandatory floor, service queue, or bounded recheck**; Blocking such as Reserve/Pause must be based on the source and actual business verification, and no false terminal state can be created. Native METIS delivery or refund has been handled through NativeTransfer transit deployed according to §6.6.5, and is permanently consumed/really paid in the same standard transaction; M→E is still executed by the Ethereum public transaction, and L2 does not promise its block entry time
- Refunds require an authenticated cancellation result under Accepted on Ethereum or a retained Applied origin on Metis. Verify the remote deployment, original domain and sender, local Recorded debit and the matching cutoff for retirement.
- Anyone may resubmit after a payout failure. Pay exactly the frozen `refundRecipient`. Use NativeTransfer for ETH and native METIS. Commit the source debit transition, actual payment and PrincipalRefunded together. Reusing historical evidence cannot disburse twice. No principal refund changes the source service fee.
- Verify disjoint Registry, Outbox, Dispatcher and Vault powers. Neither operating funds nor a business owner can authorize a principal payment. Retain the last equivalent withdrawal path, the last deposit path for each original Legacy ERC20 and one binding per representation.

##### T19G | Bidirectional Generic Messages and One-Time Execution

**Primary Deliverables**: Two-way specifications `SourceKey→Caller`, Dispatcher/Factory/Caller historical addresses and code authentication, protected one-time real zero-value target CALL, insufficient/Grantable failure state, asset/Generic shared permanent message consumption and cross-entry anti-reentrancy; E→M is a standard EVM transaction open to any submitter, while M→E retains public Ethereum Solidity transactions.

**Development Prerequisites**: The actual EVM rules for T04, the frozen specification messages/Dispatcher interfaces for T17/T18, the asset Adapter/consumption core interface for T19, and the source identity contract for T17F; the full implementation acceptance of the interworking package is not considered a development prerequisite.

**Joint Acceptance**: Coexistence with the historical identities of T17/T18/T19, `T15-bridge/T16-bridge`, T17F, Gas, real target failure, full-scale ZK, and fund mutual exclusivity.

**Acceptance Focus**:

- Derive Caller from the frozen factory, sender and source domain. Historical deployments and preauthorized addresses must remain valid. Exercise allowances and replies through the local Outbox.
- Commit a success only if the actual CALL succeeds. Ignore returned bytes, including ABI false. A revert, OOG or invalid operation unwinds all earlier effects, including first Caller deployment and authentication.
- Verify max(targetGas,gasFloor) at the last CALL with EIP-150, memory expansion, cold access, delegation, reserve and state gas. Repeat with a different submitter and larger floor using the identical message.
- Test both directions, ordinary and strict executions, full range validation and member-level eligibility. Verify a first call deploying the next target. Strict execution rejects any skip.
- Reject reentry into conflicting business operations. Attempt unauthorized Caller use, deployment, runtime replacement, arbitrary transfers and forged context. Check id, predicted caller and active call commitment before the external call.
- A legitimate Registry rotation does not rebind already processed batches; subsequent independent endpoints use new authorization; message-by-message suspension/decommissioning/asset/consumption checks are not omitted due to endpoint snapshots.

#### 10.2.6 RPC, Operations, Validation, and Publishing

##### T20 | RPC, Cost Breakdown, and SDK

**Primary Deliverables**: Standard execution RPC, request/principal waiting/FIFO/refund processes, DA configuration/estimation, the operations vault, four fields of Receipt, SDK; general L1Origin latest/historical projection queries, distinction between CL Published/EL Applied, independent FinalityTracker; separate queries for bridge RootIdentity/caching/historical proof, without establishing a separate Root authority.

**Dependencies and Joint Acceptance**: First, collaborate with [T04](#t04--true-evm-execution-and-upstream-differential) and [T09D](#t09d--independent-da-measurement-pricing-and-actual-receipts) to verify the consistency of actual charges, balance changes, cost estimates, and historical details

**Acceptance Focus**:

- Directly extend eth_getTransactionReceipt without adding a separate cost breakdown method.
- Four-field Quantity; Historically recalculable and unchangeable Receipt Root
- Track request success, acceptance, enqueueing, and actual payment separately from bridge destination execution state. For the remaining rules, see [T08](#t08--consensus-decisions-and-safe-signing)–[T19G](#t19g--bidirectional-generic-messages-and-one-time-execution).
- Official wallet compatibility prerequisites for pre-activation
- RPC separately presents H/E and S aliases, Attempt/Height context versions, T_open/T_exec/T_cons/Local Commit observation and execution time lag, Production result signing intention/In transit/Signed/Submitted status, P/N operational configuration; Local observation does not impersonate protocol time/Source authority, and unblocked wait is not counted as historical Slot
- Show the progress of certified L1Anchor and applied L1Origin projection, operational lag, and independent external settlement; the `latest` and `history` Getter points to the same record. If the eviction indicates something that does not exist, no result is returned, neither zero nor `latest`. The bridge root `/count/` and certified cache can be derived from specific actual bridge states or verifiable historical evidence, to distinguish between coverage and the actual target state.
- Verify that `safe` projects the highest locally matched Accepted record proved under the common Ethereum Safe state root and that `finalized` projects the highest installed independently authenticated Accepted-finalized record. Exercise the finalized lower bound, lagging installation, an inherited execution height, reorg and a mismatched execution anchor. Verify the extended native RPC reports local and observed confirmation states independently.
- Provides capabilities for verifiable RootIdentity, closed Epoch, single-leaf/RangeProof, and state proof acquisition, as well as M→E Solidity single-message/batch invocation and executor SDK; provides specification Caller parsing/authentication and state creation based on the complete SourceKey, applying authorization to the Caller of the selected source; returns the actual Caller/target per MessageID, execution result/skip reasons, and event location. The success of the outer Receipt does not mean the entire batch is successful; illegal proof or clear error messages based on historical data are also reported.
- Attribute each bridge action to a canonical receipt and matching deployment, event, log index and message ID. Verify the result word independently and show a skipped or reverted execution without claiming delivery.
- Per §8.5.6, query the true available balances of the operations vault, the current valid Owner permission references, independently audited indexes of submitted withdrawals and transaction revenues/external transfers; distinguish between soft confirmations and finalizations based on EVM blocks and finality status.
- Query the OperationsVault Owner/pendingOwner, source rate version, native configuration/nomination/parent payout bindings, Hub Owner, and actual request backlog separately according to the specified authentication blocks; distinguish between queue authorization, consumption authentication, next H effectiveness, and actual payment, without providing fictitious configurations or identities.

##### T21 | External Operation Access and Monitoring

**Key Deliverables**: Go Replay DA/Rust proof-of operation access, two independent authorization sets for L1 operations, actual registration for HistoryRegistry checkpoint operations, independent reporting of actual ETH expenditures and L2 operational funds, historical recovery, Anchor latency, and FinalityTracker; monitoring of deployed historical CodeHash, Proxy/issuance permissions, and NativeTransfer Fork compatibility.

**Dependencies and Joint Acceptance**: [T12](#t12--atomic-storage-recovery-and-historical-archive),[T14](#t14--da-release-and-recovery)–[T18D](#t18d--da-operational-funds-and-withdrawals)

**Acceptance Focus**:

- Distinguish between reasonable and actual costs, Anchor lag and certified Ethereum finality stagnation; local alerts are not consistent with common practice.
- Monitor the actual preparation/proposal/commit delay and execution time lag of configurable P, with testing for multiple valid P/N configurations; no guarantee that all configurations will achieve target throughput, no replacement blocks/slots, no operational alerts modifying historical validity
- ETH operation prepayment and no gap debt; the historical original parameters/proof capabilities can be recovered
- Per DA/ZK §10.4, trigger checkpoint registration by invoking the T17F selection/coverage verification and registration interface using the union of historical facts across all Batches in the settlement range. Evaluate post-acceptance history requirements separately. Manage signature accounts with ETH budgets, Nonce, durable task intentions, idempotent sending, and reconciliation of registration results. For unknown transaction results, first verify specific registrations and transaction identities, then handle duplicate tasks, insufficient fees, L1 reorg, limited EIP-4788 window, and long-term downtime recovery. When replacing checkpoints, rebind the dependent Proof, without modifying or freezing Batch/Anchor.
- Recovery of backlog of delivery registrations, budget, windows, and dependency blocking alerts and recovery Runbooks; registration of real exercises for operational failures and recovery; missing evidence required by State or History blocks `acceptRange`. Missing evidence required only by post-acceptance consumers leaves the independent settlement path available. Operational accounts do not obtain new agreement permissions, and Proof-only Executor does not need to hold L1 private key, so any qualified entity can still submit Registry authentication.
- Alarms do not auto-adjust prices, L1Anchor modifications, changes to fixed rewards, penalties, or deactivation of L2
- Monitoring CL Published/EL Applied, L1 DA/Accepted/Finalized index, availability of independent operation authorization set, availability of actual E→M execution and verification; distinguishing between L1-certified Ethereum finality stagnation and local synchronization failures.
- Actual measurements show normal role rotation, key migration, long-term INHERIT functionality, and independent reconstruction of FinalityTracker; there is no forced catch-up or shutdown due to bridge backlog or the loss of L1 authorization sets.
- Metrics include monitoring the availability of Active Executor transactions, the latency in Bridge Root/Count updates, the backlog of unexecuted messages and the oldest unexecuted time, as well as the execution gas/DA/ZK costs and the historical recoverability of Proofs. These are operational metrics, not ordinary NORMAL effectiveness or the E→M mandatory service progress threshold.
- Before and after the transfer of the Monitoring Hub Owner, records of unconsummed management requests, native nominations, revenue/principal requests, current permissions of the Registry, independent L1/L2 Owner, and actual source rates; regular alerts are not canceled or the authority is modified.
- Monitoring: Anchor release/application time, verified globalCount, unexecuted SourceNonce/MessageID and off-chain observations, Solidity lock root and last Epoch verified coverage, original proof availability, and Executor standard transaction Gas/DA/throughput; "verified root coverage" and "executed final state" are reported separately. Missing Root cache may lead to false reports of no pending messages.

##### T22 | Properties, Differences, and Attack Regression

**Primary Deliverables**: Nature/Formulation/Differential/Attack Regression and External Capability Joint Validation

**Dependencies and Joint Acceptance**:[T04](#t04--true-evm-execution-and-upstream-differential)–[T21](#t21--external-operation-access-and-monitoring)

**Acceptance Focus**:

- Complete positive/negative matrices, differential tests for Go/geth and Rust/evm2, encoding vectors for Solidity/Go/Rust, and real-world proofs; acceptance is based on risk stratification, and E2E does not replace cryptography, state transitions, components, properties, differential testing, and fault testing.
- Joint V44–V48/V50–V52/V73–V81 verification parent L1Origin conditions application, native H+1 configuration and actual EL direct permissions, E→M complete Solidity MPT/IMT, actual Gas/Receipt/DA/Finality status and ETH source receipts, bidirectional RangeProof/historical root, M→E public batch, normal refunds, independent operation authorization set and FinalityTracker; Go/Solidity/ZK cross-language vector alignment.

##### T23 | Real Fault Injection

**Primary Deliverables**: Pebble v2 synchronization, persistent storage, dual-instance asymmetric commit, power outage, network issues, malicious nodes, GC/Snapshot, and remote recovery fault injection

**Dependencies and Joint Acceptance**: [T08](#t08--consensus-decisions-and-safe-signing),[T12](#t12--atomic-storage-recovery-and-historical-archive)–[T14](#t14--da-release-and-recovery),[T21](#t21--external-operation-access-and-monitoring)

**Acceptance Focus**:

- True cross-domain atomicity and H signature security; faults are injected point-by-point during Pebble v2 Batch/WAL synchronization, when CL has been committed but EL has not, when EL has been committed but CL has not, and during the installation of a common CommitID and the release of Head. Restarting only verifies and is idempotent in completing the already signed result or safely stops.
- For test Snapshot import/GC/Compaction, historical root/Node/Witness loss, Signer durable signing records leading and rolling back Snapshots, signing must not be opened incorrectly, duplicate debt collection, early display of Head, or interpreting old state as new root
- Injection of race conditions between Close and SelectionSigning, Signer has signed but response is lost, unsigned drafts/only Selection, production result signing intent is finalized, unknown signatures in transit, crashes at stages such as signed and submitted, clock rollback and long downtime recovery from old execution times; only safe stop in cases of actual signing or finality conflicts, without arbitrarily changing the winner, supplementing Proof, or imposing penalties on the Sequencer
- In Anchor releases, L1Origin conditions, OperationsVault/Owner/fee rates and native configuration/nomination/parent payout bindings changes, Hub queue and Treasury disbursements, actual ordinary transactions MPT/IMT RootIdentity cache, Vault payments/withdrawals, Epoch closure/last Epoch, refund consumption boundary power outage; unsubmitted candidates are ineffective, historical authentication/paid amounts are not lost. Independent injection L1 reorg/index loss and reconstruction of FinalityTracker, verification does not affect CommitID/dual roots.

##### T24 | Devnet,Audit and Publishing

**Primary Deliverables**: Devnet, performance budget, configuration freeze, independent audit, release acceptance

**Dependencies and Joint Acceptance**:[T20](#t20--rpc-cost-breakdown-and-sdk)–[T23](#t23--real-fault-injection), all safety access controls

**Acceptance Focus**:

- According to §1.7.7, for V60–V61, all differences and attack regressions related to the actual L1/L2 physical deployment matrix, the core P1 and direct permissions of the Registry, the queue entry authentication of Hub P0, the respective Owner/upgrade authorities and benefit accounts, Genesis Reserve, address conflicts/upgrade permissions, and the deployment/Fork of NativeTransfer EIP-7997 are included. If actual addresses/CodeHash are not frozen, it cannot be considered a production-ready activation. Both-side Bootstrap/receiving preparation, historical root, METIS fixed release/upgrade authority, and actual reserves are subject to independent access verification.
- Perform reproducible tests by locking Pebble v2/geth/Go dependencies, using the actual database version and production configuration, to achieve Full/Archive recovery, 64-bit platform support, cross-instance CommitID restoration, synchronization of IO/Compaction/GC loads, backup, and recovery from unexpected power outages; batch testing on a single instance cannot replace atomicity evidence from CL/EL.
- Verified Performance, Production Boundaries, Activated versions
- `legacy-migrate`: First, verify the dual roots of the final State, time continuity, Consensus/Execution funding sources, ordinary signatures with the same ChainID, address/code conflicts, and State freezing using `G-H.PreCutover` /L01–L05/V62–V66. Then, verify the independent new Genesis and the new chain status as NORMAL/DA/ZK/Accepted-finalized using `G-H.PostCutover` /L06/V67. Old blocks, transactions, and Receipts are not integrated into the new chain runtime or RPC; independent acceptance is required for old bridge migrations and liquidations, and this gate does not replace them.

##### T25 | Executor Independent Service and Cross-chain Proof Data Service

**Main Deliverables** — Follow the [Executor Specification](../executor/README.md). Deliver the standalone Go `metis-executor`, automatic E→M execution, public M→E proof data and on-demand execution, incremental indexing of authenticated history on both chains, a 32-level Keccak IMT, sparse immutable Tiles with h=8, incremental publication by Epoch, object storage and CDN, Go and TypeScript SDKs, TxManager for both chains, Local Keystore and AWS KMS, independent Pebble v2, refund and Claim helpers, and operational recovery.

**Development Prerequisites**: The frozen behaviors, Envelope, IMT, and target entry points of T17/T18/T19/T19G; the historical authentication, shared native evidence for T17F/T15/T16; the authentication reading, archive, normal transaction, and monitoring interfaces for T12/T13/T14/T20/T21. Once the interfaces are agreed upon, they can operate in parallel, and it is not required to fully implement them on the blockchain before development begins.

**Joint Acceptance**: EX01–EX16 and corresponding V/DZ/P2P, real bridges, historical sources, complete ZK/Settlement, signatures, object recovery, funds and resources, applicable directions for G-F/G-G. E→M automatic execution and M→E CDN/client self-execution are the production prerequisites for the corresponding bridge directions; an optional alternative is to submit for independent acceptance, without blocking the client’s public execution. No Tile, scheduling, or service status should enter the native consensus, formal DA, or payment authority; core startup does not require T25 prerequisites.

### 10.3 Implementation Phase and Parallel Ordering

| Stage | The operational system delivered in this phase | Completion conditions |
| --- | --- | --- |
| Phase 0 Feasibility | Lock the engineering baseline: real geth, SSZ/SMT, non-looping Bid/Time, real funds/DA, minimum L1 historical authority, illegitimacy/complete proof interface | Key security relationships and complete proof of feasibility are established; the initial Anchor has no bootstrapping loop, the next H is in native configuration, MinBond enables bounded authentication transformation, Registry and normal rotation are feasible; the challenge is first verified before being frozen |
| Phase 1 Core Chain | Three types of results, Native identity/economics, T03 OperationsVault, NORMAL, System requests/Deposit/FIFO/Payment, DA/Price/True Vault, Core sources, Storage/Signer/P2P | Independent replay, financial atomization, native configuration next H, direct EL permissions, fees, recovery, L1Origin condition application and CL release; source coverage is already enabled |
| Phase 2 Core Settlement | T14, T15-core/T16-core, T09-core/T10-core, T17F, T18D Actual Replay DA/ZK/Settlement; specifically, the Accepted-finalized proof shows a cumulative E>Genesis E | Authentic historical sources, independent operational authorization set, continuous Accepted status/complete proof; bridge remains Disabled; FinalityTracker independently restored |
| Phase 3 Bridge | T17/T18/T19/T19G, T15-bridge/T16-bridge, T17F bridge expansion, T25 special integration (can be carried out in parallel in advance) | Bidirectional Solidity Proof/True Execution, Historical Root Recovery, Fees, Mutual Exclusivity of Assets/Caller/Regular Refunds, True Finality/Complete ZK, Bidirectional Receipt Preparation, and METIS Independent Access Control; Output the bridge implementation and evidence pending official activation, with no automatic bridge activation at this stage |
| Phase 4 Release | T20–T24: Bridge applies to T25; load/error/independent audit; approved releases; legacy follows L01–L06 | Applies to Gate and real evidence; according to §5.5.3, only after both bootstrap-first and bridge extension audits are passed will the formal bridge preparation be received in the direction before source sending; fresh does not depend on legacy; the official wallet is compatible with non-release access controls |

Phase 0 Early validation: KZG data binding, Zstd Guest, real STF proofs from the external Prover, SMT/MPT Witness, Ethereum historical authority and illegality proof; Phase 2 Core acceptance cannot replace Phase 3 expansion. Each Phase is a sub-delivery of development, not automatically granting production permissions; the core real settlement capability can be tested in a controlled environment first. The first real NORMAL Accepted-finalized in the target network can only be achieved after passing the applicable core production Gate (including the legacy PreCutover, if applicable) and after starting the target network, and it is still a necessary prerequisite for the formal launch. Coding can begin parallel to the time when the interface is frozen; if a bridge function was previously enabled, its real conversion cannot be excluded from the core complete proof. The core acceptance for DA receipt/withdrawal does not require a bridge, but the L2OperationsVault of T03 and the actual OperationsVault Owner Genesis permissions must be delivered first; the vault can be initialized independently, and the bridge execution remains disabled. Only the legacy rehearsal/formal freezing/launch processes are covered in §11; old bridges are handled separately.

### 10.4 Independent Publishing Access Control

Each gate independently constrains production activation. Evaluate the requirements that apply to the scope being enabled. Activate a function only after it passes every applicable gate.

§2.2 The order of valid bid increases and receipts, along with the activation of the recovery window in §2.9, must be approved through G-B/G-C/G-E/G-G: V04, V54.R01–R22, V55/V59, and the corresponding special verification selections/results for P2P/DA, true durable recovery, the bounded replay/proof for the final Notice, and the next H advancement after fault resolution. If a real node/Signer/double database/Relay is not running or complete proof evidence is not available, keep `PendingEvidence`; this cannot be confirmed through document scenarios, unit mocks, or the absence of double-signature claims.

| Gate | Main Acceptance Requirements | Failure/Blockage Boundary |
| --- | --- | --- |
| **G-A:Execution and Funding** | T04 Upstream execution compatibility and geth/Fork differential testing; §1.2 zero PREVRANDAO for Genesis and NORMAL and commitment/replay consistency; §3.3 per-trade BaseFee settlement and visibility/independent DA deduction; the operations vault based on its real balance regardless of bridge activation; authorization withdrawals and rollbacks; non-trading protocol system calls and EIP-7685 EndBlock; deposit/principal maturation and role FIFO; EIP-4895; Treasury/asset conservation; standard block Gas/Header uses the measurement of activated Fork; system CALL executes according to independent Gas Limit and is supported by complete ZK proof; L1Origin is written based on changes; direct owner permissions; Treasury own withdrawals and public RewardPool injection; real Hub/parent payout bindings; E→M complete MPT/IMT as standard transaction, no separate system Gas | No real balance, DA, fees, or receipt synchronization; bridge ordinary transactions and system Gas counting cannot be enabled, and the corresponding path must not be used |
| **G-B:Consensus and Historical Role** | Standard SSZ SHA-256 Object Root, Keccak-256 BlockID/Signature Digest, Binary SMT Specification Key/Proof, §9.3.1 Algorithm Boundaries and Vectors, SignedBid/Selection/H/E/PBTS, Parent Native Configuration Freezing and Next H Activation, Complete parent registry openings and signed-time eligibility for each result, bounded authentication of up to 64 members including unauthorized members, Slash/Jail/Signer Safety, Migration and Normal Rotation for the Same Key, Hub Enqueue/Consumption Authority Verification and Creation/Enqueue H Authentication, Nomination Anti-Replay, Historical Beneficiary and Principal Rights, Registry Core P1 Direct Permissions and Executor Historical ETH Claim/OperationsVault Owner Vault Operation Rights; Public Open Legality and Liability According to §2.3, V76 | Bounded terms, next H transition, bounded parent qualification or actual authorization; halt related signings and affected operations |
| **G-C: Persistence and Recovery** | Locked CL/EL instances of Pebble v2, synchronized Batch/WAL, joint submission coordination of `CommitID`; SMT root/node/heap/FIFO/current native configuration/nomination/parent payout bindings/cumulative, real OperationsVault/Owner/source rate/Hub queue and CL/EVM/DA atomic recovery, Signer durable signing record independent anti-backout, old roots, principal and fee archives, Snapshot/GC non-backout execution, cancellation and refund; ordinary NORMAL and FinalityTracker independent recovery, real finalization conflict stop; FinalityTracker independently rebuilt and authenticated according to §8.2.2, Safe and Finalized derived from authenticated L1Settlement records (V80) | If a single-instance Batch impersonates cross-instance atomicity, has an arbitrary half-installation Head, unclear signature responsibility, or can be reset after recovery without payment/with payment, then no release approval is granted |
| **G-D: The authority of real Ethereum** | True historical Beacon/Execution/Finality/Header/Fork/successor/trustworthy starting point, T17F/T21 checkpoint authentication and registration operations, unified L1Anchor UPDATE/INHERIT, signed Anchor/specification input, fact-equivalent replaceable History Witness, parent projection, EIP-4788 History Registry, fee fields, native Accepted-finalized evidence, exact Ethereum payment records and directional bootstrap; rejection of malicious committees, RPC tags, replacement of signed Anchor or actual specification input, incorrect history/successors; disclosure of UTC restrictions | No real initial anchor blocking core; no new evidence to legally INHERIT; error UPDATE rejection; lack of specific business proof for blocking corresponding payments/activation; real finality conflict stopped |
| **G-E:DA/Complete Proof/Settlement** | Go Replay DA, full coverage of real Manifest/Blob/Publication, Keccak-256 RecordHash/Batch-local Accumulator, real KZG commitment and versioned hash per complete Blob in the DA Guest bound to the same data stream, Rust Stateless STF combined with DA/State/History aggregation, two independent operation authorization sets and historical revocation in L1, complete ordered range of 1–64 Batches, all consecutive real Hs and EVM states, standard SSZ object root along with domain-isolated Keccak-256 BlockID/SMT Batch Witness, actual all users/independent Gas systems/local roles/funds/DA, conditional writes based on parent L1Origin, actual OperationsVault/Owner/fee/Hub enrollment authorization, CL sequential consumption, parent-successor configuration and parent payout bindings, real E→M Solidity MPT/IMT/Asset/Generic/terminal state/source vault receipts, one METIS operations vault along with independent Ethereum Solidity verification for M→E; State Proof is not tied to future submitters; Publication, Accepted, and Accepted-finalized are verified separately per §7.4, without confusing the finalization conditions for historical authority and current acceptance records (V73); DZ01–DZ13, all complete parent membership openings and direct reward credits at a single H along with other maximum legitimate load combinations, maximum legitimate Record/Batch, and real resource closure for single L1 settlements; frozen delivery per §7.2.5, DA/ZK §7.3/§9.4, independent data acquisition, historical role/parent anchor authentication, conditional proof dependencies, and submittable verification | Without real DA binding, historical Verifier, full state transition, continuous parent anchor, or L1 local permission verification, formal Settlement and dependent paths cannot be activated; when necessary checkpoint registration, routing, or historical evidence is missing for this State/History, acceptRange is rejected. |
| **G-F: Bridge, Historical Proof, and Refunds** | Verify both deployments, upgrade controls, fixed L2 code, source-native fees and vaults, complete message and range authentication, historic projections and Accepted records, permanent first proofs and replay, Generic identity and exact CALL gas, one-use principal, activation, retirement, both cancellation reasons, refunds and all-asset solvency. Require SC09–16, T17–19G, V21–23, V45–52, V60–61, V77–79 and the T15/T16 bridge proofs. Apply SC17 and G-H to inherited rights. |
| **G-G:Operation/Load/Audit** | §9.3.1 Standard SSZ/Keccak-256 combination and real resource, cross-language vector and cryptography audits for streaming large objects; L1/L2 Deployment Matrix/CodeHash/InitCodeHash/Proxy permissions, address collisions and enablement status can be repeatedly verified; dependencies of Pebble v2/platform/configuration locking and synchronization, IO, Compaction/GC, Full/Archive and database recovery worst-case loads, worst messages/Proof at the source, Gas usage for normal transactions reaching its independent limit while each protected system’s CALL reaches its own independent limit/DA/ZK costs,Executor disconnection/local normal rotation, complete MPT/IMT worst-case loads, qualification openings for all registered indices including members without permission, witness and proof bounds, core of Registry and Owner/upgrade permissions and parent payout bindings, independent L1/L2 operation, bridge root update delay does not block normal blocks, core and bridge function boundary under legal INHERIT, historical proof archive, T21 HistoryRegistry tasks/account budget/registration reconciliation/window and restructuring recovery, FinalityTracker independent reconstruction and §8.2.2 standard RPC mapping; P2P-specific specification applies G-B/G-C/G-G network identities, delivery recovery, core address isolation, Relay redundancy, maximum legal load and security evidence; bridge scope applies additional acceptance of T25’s dual-chain resources/signatures/Nonce, Pebble recovery, immutable/redundant/CDN, SDK performance and EX applicable operation evidence; Batch Handoff/Admission independent service, notification recovery, throttling/resources/deduplication, pre-prover budget and fault/restructuring recovery | It cannot be claimed to be Production-ready based on Mock, self-reporting, unfrozen database/ABI, billing weights, or Wire Profile. |
| **G-H.PreCutover: Source State Freezing and Target Genesis Preparation (Legacy only)** | L01–L05: Announcement/Contract rectification grace period, final State, and full export of `.l2state`; `l2state`: Actual system contract installation completed, old contracts subject to rectification, historical system storage cleanup and final Root output; dual roots/fund conservation, `LegacyStateDispositionRef`, address/permissions/CodeHash/Storage conflicts, high-risk signature handling for same ChainID, non-zero height geth initialization and startup rejection experiments, old history isolation | **Only the blocking of the new chain Genesis release/formal switch of State migration is allowed**; any changes are not permitted unless there is a first-time overwrite, non-zero height clients are not supported, missing permits for cross-plan handling, or no qualified handling for high-risk signatures. No requirement for existing NORMAL/Accepted-finalized, nor approval for old bridge liquidation. |
| **G-H.PostCutover:New Genesis Post-Concensus/Execution Validation (Only for legacy)** | L06: Upon first startup, fully verify the `l2state` outputs including Genesis Root, deployment CodeHash, Storage, roles, permissions, assets, and historical circular storage; restart to validate frozen Genesis audit proofs, current authentication status, historical upgrades, and the non-zero height canonical starting point; H/E/PBTS/Signer, the first NORMAL execution, as well as DA/complete ZK/Accepted-finalized states, and isolate old historical data related to RPC/BLOCKHASH/EIP-2935 for fund reconciliation | **Only block new chains in migration mode until the acceptance statement is completed**; if verification fails, it must be fail closed before signing, P2P/production deployment, and external services, and the State must not be patched during operation; new bridges are released per §5.5.3, while old bridges are handled separately; fresh is not applicable |

G-H. PreCutover only applies when the old State transitions to the new Genesis; PostCutover only applies when the new chain is actually launched and core acceptance is completed, without any review of the old bridge’s liquidation or shutdown. A formal legacy transition also requires prior acceptance of the closure, liquidation, and asset attribution under the independent "Old Bridge Migration and Liquidation Plan" (smart contract section §21); this external input does not add any new restrictions or obligations for the old bridge. The handling of accounts in the affected Target State remains subject to G-H verification; actual L1 migration and individual asset repayments are verified according to SC17/G-F/G-G standards before the corresponding new bridge assets are activated, without relying on the core self-amplification mechanism for unactivated assets. fresh: not applicable.

### 10.5 Executable Parameter Classification and Freezing Conditions

| Parameter/Behavior Domain | Determined specification semantics | Still required empirical/freezing implementation materials |
| --- | --- | --- |
| Old chain State migration (only for `legacy-migrate`) | **Only final State migration**: The old Block/Tx/Receipt/Logs/Trace and old hash are not migrated to the new chain; all target system contracts and old contracts to be modified undergo a one-time change via `l2state` pre-startup; dual roots, H=S=0/E=G=sourceHeight, monotonic Genesis time, native-only, ConsensusCustody true funds, retaining the old ChainID and independent Genesis; separate old bridge case | Archive verification of offline sources DB/tools/archive, `l2state` Finalize/Manifest/CodeHash/Root, non-zero height geth import and startup read-only access control, EVM/Consensus account-level fund reconciliation, historical ring storage cleanup, high-risk signatures for ChainID, L01–L06/G-H/V62–V67 |
| Consensus/Time/Role | SSZ native object encoding/Root, Keccak-256 single root Binary SMT/fine-grained Value/Hash Key, Heap/FIFO, domain isolated BlockID/signature and H/S/E, PBTS, native parent configuration freeze/subsequent configuration next H, Validator/Sequencer identity, nomination/parent beneficiary, real MinBond/Reward/Jail/withdrawal Duration; Registry P1 direct authorization | Precise SSZ Schema, SMT Domain/Proof/Batch Witness, Signature/PoP/execution rules, Status Index/Complete ZK Load, MinBond boundaries, authenticated registration and the 64-member qualification bound, normal rotation, Registry ABI/Layout/Permissions/Address |
| Persistence and Recovery | **Selected Pebble v2**: Consensus KV independent instance, pebble v2 backend supported by locked version of geth EVM; logical states such as SMT/SSZ authentication and Heap/FIFO are decoupled from the physical database, and cross-CL/EL usage is coordinated via verified CommitID | Dependencies and formats, synchronization of Batch/WAL, Signer’s durable signing records, asymmetric submission for dual instances, Snapshots/GC/historical archive, worst-case IO and full chain recovery; T01/T12/T23, V24/V72, G-C/G-G |
| L1/Price/Synchronization | Only L1Anchor UPDATE/INHERIT, actual historical costs; Parent CL general projection applied under NORMAL BeginBlock condition, current new Anchor only written as CL; Unlimited legal INHERIT, external settlement index independent | Ethereum history Finality/Header/Fork/successors, trusted starting point, signed Anchor/specification input, co-incident Witness, parent projection, complete ZK/attribution, and cross-block recovery; no independent UTC freshness guarantee |
| EVM, System, and DA | Executed according to the standard of reusing after activating Fork; Genesis and NORMAL headers must have zero mixHash under §1.2; BaseFee is added to the Treasury via transaction-specific settlement per §3.3; Execution uses parent-derived Coinbase, independent DA, non-trading EIP-7685/EndBlock/payment and parent L1Origin's BeginBlock applications; the system calls independent resource boundaries, and there are no additional system receipts for E→M. | Fork/geth differences, independent Gas/byte/status proof boundaries for each system's CALLs, combination of full transaction Gas and full system load, complete ZK and balance conservation |
| E→M Source and Execution | L1 instance global SourceNonce/32 layer Keccak Epoch IMT; public regular Metis transaction Solidity complete Account/Storage MPT/historical proxy code and storage layout, RootIdentity and complete Envelope, single leaf/RangeProof/historical sealed/last Epoch, Asset/Generic single real call/permanent terminal state and unique consumption, execution boundary per §6.5.4 | Solidity ABI/CodeHash/StorageProof and cache layout, targetGasLimit and sufficient forwarding by Caller, worst-case cost for batch Gas/Proof/DA/ZK, recovery of old message history proofs |
| E→M cost | Exact source ETH settlement to L1OperationsVault by price version and actual requested gas and data, or the flat asset rate. | Source receipt and log, price history and independent vault reconciliation |
| M→E Costs/Execution | Source L2 real fixed METIS Fee enters the operations vault; current OperationsVault Owner ordinary transaction withdrawal; Ethereum public execution strict verification of Accepted records or authenticated roots, batch Caller/final state | Ethereum Solidity contracts, Gas/Proof/historical versions, Vault permissions/balance/rollback |
| Assets and refunds | Exact principal, separate histories and terminal outcomes, original refund payee, last withdrawal and last Legacy ERC20 deposit preserved per representation | Verified balances, supplies, pending principal and authenticated results under one cut |

The validity of specific protocols, cost units, maximum safety limits, economic initialization, Fork, Version, ABI, forward and backward compatibility, and empirical records for historical migration should be frozen in an approved release. Proof and cost parameters must not rely on Go native execution time, cache hits, or self-reported data; the root/history cache of Bridge cannot generate authenticity independently. The [DA and Proof Specification](../da-settlement/README.md) defines internal encoding/Guest/aggregation/historical authentication and engineering acceptance; this document does not redefine its algorithm.

### 10.6 Core Negative Test Matrix

The full formal acceptance test cases are provided in [Appendix D](#appendix-d-complete-acceptance-test-cases), while the special acceptance tests remain in their respective documents. Formal acceptance covers every applicable requirement in the five numbered suites, the G gates, and the cross-module scenarios in D.13. Citing a specialized test ID establishes neither implementation nor acceptance.

| Acceptance Source | Number and Count | Only content entry point |
| --- | --- | --- |
| Main Specification | V01–V81 contains 79 valid use cases; V14 and V49 remain empty | Appendix D of this document |
| P2P Special Specifications | V82–V91, a total of 10 specific use cases; not included in Appendix D of this document | [P2P Specification Appendix B](../network/operations.md#appendix-b-p2p-special-inspection-test-cases); for combined scenarios with the existing V, refer to Appendix B.1 |
| DA/ZK Special Specification | DZ01–DZ13, a total of 13 acceptance groups; each group includes positive, negative, boundary, and fault/resource scenarios | [DA and Proof Specification §17](../da-settlement/verification.md#17-executable-acceptance-and-production-gates) |
| Executor Specific Specifications | EX01–EX16, a total of 16 inspection groups; categorized by direction and function applicability | [Executor Specification §15](../executor/operations.md#15-dedicated-acceptance-and-release-gates) |
| Special Specifications for Smart Contracts | SC01–SC16; only legacy version, plus SC17, totaling 17 acceptance groups (core and bridge groups depending on actual functionality) | [System Contract Specification Appendix D](../contracts/deployment.md#sc-d) |

Five sets of IDs are maintained separately. Neither the DZ/EX/SC acceptance teams nor the P2P cases or special task groups are considered individual cases, nor are they included in Item 79 of Appendix D of this document. The following table shows the cross-document module index:

| Topic | Acceptance Number | Main Modules |
| --- | --- | --- |
| Consensus results and economic responsibilities | V01–V09 | M01/M02/M05 |
| Funding, Roles, and Bootstrapping | V10–V13/V15 | M03/M04/M05/M10 |
| L1 Source, Proof, and Bridge | V16–V23 | M07/M08a/M08b |
| Recovery, Upgrade, and Load | V24–V27 | M01/M09/M10 |
| DA Billing and RPC | V28–V34 | M03/M06/M09 |
| Requests, Outbox, Deposits, Payments | V35–V39 | M03/M05/M08a |
| Price and specifications | V40–V43 | M05/M06/M07 |
| Unified Anchor, Bridge Execution, and Historical Roots | V44–V48/V50–V52 | M07/M08a/M08b |
| Time, Signing, and Recovery | V53–V59 | M02/M04/M09 |
| Deployment, NativeTransfer | V60–V61 | M08a/M10 |
| Old State Migration (Legacy Only) | V62–V67 | M10 |
| Native authentication, indexing, and storage | V68–V72 | M01/M05/M09 |
| L1 Local Authorization and Replay DA/Comprehensive Proof | V73/V81 | M08b |
| Native lower H configuration and EL direct authorization | V74/V75 | M03/M04/M05 |
| Unified Anchor and Historical Root Authentication | V76/V77 | M07/M08a |
| Bidirectional reception preparation and METIS independent access control | V78/V79 | M08a/M08b/M10 |
| FinalityTracker independent recovery | V80 | M09 |
| P2P network, delivery, synchronization, transaction propagation, and resource security | V82–V91 (P2P-specific specifications) | M01/M02/M03/M09; T13 and associated work packages |
| Replay DA, Complete Proof, Historical Authority, Settlement and Joint Resources | DZ01–DZ13 (DA/ZK Special Inspection Team) | M01/M02/M03/M05/M06/M07/M08a/M08b/M09/M10; T14/T15/T16/T17F and associated work packages |
| Executor standalone service, incremental indexing/Tile/Proof, dual-chain transaction management, and operational recovery | EX01–EX16 (Executor Special Acceptance Team) | M08c/M07/M08a/M08b/M09; T25 and related work packages |
| Solidity Core, Settlement, Bridge, Permissions, Historical Proof, Deployment/Hard Fork, and Funding Responsibilities | SC01–SC16 (Special Acceptance Team for Smart Contracts); only for legacy, additionally SC17 | M03–M08b/M10; T03/T05/T09/T16/T17/T17F/T18/T19/T19G/T24 and related work packages |

### 10.7 Module Delivery and Review Responsibilities

Item T/L Delivery: Behavior, applicable specification, logical input/output and dependencies; Real code/build Commit; Machine Schema/ABI/Hash/Profile (if applicable); Positive and negative Golden Vectors, real balance/root/execution differential, fault injection, performance/cost, audit; Historical upgrades and recovery; Corresponding V/G, actual owner and evidence address. T14/T15/T16/T17F are delivered according to the DA/ZK special specification: Go DA Tool, Rust shared types and native execution, Solidity contracts, public values and machine-readable rules. External Prover delivers Guest, real Proof and production verifier; joint access and audit are included in the release acceptance criteria.
T25 delivers Go services/libraries, Go/TS SDKs, TileFormatVersion/common data, signing and recovery, as well as joint acceptance of the actual directionality for EX01–EX16, based on the [Executor Specification](../executor/README.md); it does not replace the original V/DZ/P2P or SC acceptance.

Smart contracts are delivered as SC01–SC16 per the [System Contract Specification](../contracts/README.md) §20/Appendix D–F (only SC17 for legacy); contracts, native execution, DA/ZK, Executor, and P2P are jointly accepted based on applicable interfaces. Acceptance must be jointly reproduced by relevant real execution/conensus/proof/contract teams; real funds correspond to Go/Solidity/ZK/Settlement, signatures correspond to Validator Signer/Full Node/proof, and historical authority relies on actual Ethereum historical facts. Devnet candidates do not constitute production evidence. Legacy responsibilities follow the L01–L06 Runbook, with old bridges handled separately.

### 10.8 Release and Rollback Boundaries

Core freezing: Genesis/network domain, historical version, SSZ/SMT/signature, H/E/PBTS, native identity/next H configuration/economy, Registry core and actual Owner permissions, geth/Fork/standard feature enablement list, eight-stage/system independent resources, real DA(parent L1Anchor)funding, unified Anchor and parent projection/real EL Registry/Owner/rate, Replay DA/ZK/historical Verifier/L1 two operation authorization sets, storage recovery. Bridge alternative freezing of actual code/asset/domain/IMT/MPT/Caller/fee/ordinary refund, historical root preservation, two-way reception preparation, METIS issuance and reserve independent access control and all applicable Bridge Gate (including T25/EX applicable direction, SC01–SC16 applicable group); do not use mock, interface existence, partial proof or core no Bridge result to directly start Bridge.

Pre-activation candidates can be changed after the design review; once the formal Genesis is released or a valid historical record exists, silent replacement of Genesis/old signature/root/historical rights, consumption, or paid items is not allowed. Abnormal safe shutdown and certified forward repair are permitted. Unfinalized L1 observations are processed according to the specification chain. Legacy items are handled according to G-H.PreCutover/PostCutover; old bridges are independently audited.

---
## Appendix A. Formalized State Relations and Scenario Examples (Specified Semantics)

### A.1 H/E double height and same H retry examples

The following is a schematic, not a fixed genesis height; S is always just another name for the consensus height H:

| Target H (S=H) | Result or attempt | Submitted consensus head | Recent Execution Height | Relationship between Consensus Funds and EVM |
| --- | --- | --- | --- | --- |
| H100 | NORMAL | H100 | E90 | Two domains can be transferred together; normal earnings / withdrawal |
| H101 | INVALID_PAYLOAD | H101 | E90 | Slash Bond, with Treasury Pending; no EVM Block |
| H102 | NO_REVEAL | H102 | E90 | Record Jail under the determined value T_cons; keep "Treasury Pending" unchanged |
| H103 | Attempt 1: No valid bid, safely closed | Still H102 | E90 | No new consensus block or official state; do not skip H103 |
| H103 | Attempt 2 has no valid bid; safely close. | Still H102 | E90 | Only updates the local Attempt lifecycle record for durability; no fund/source status transitions |
| H103 | Attempt 3 is selected and submitted as NORMAL | H103 | E91 | Using the H102 parent consensus state, BeginBlock automatically transfers the pending fines to Treasury; EVM ParentHash refers to E90 |

H102 uses H101 as its parent consensus block; H103 uses H102 as its parent consensus block. During the absence of a Bid wait period, a common target H remains consistent. The Attempt lifecycle records are not part of the DA/Settlement consensus block sequence. `ParentBeaconRoot` of E91 points to the BlockID of H102 according to the native protocol version, while `ParentHash` points to the ExecutionHash of E90.

The Ethereum AcceptedRange from H101 to H103 must cover two consensus-specific state changes and one NORMAL EVM change; the three consensus blocks must not be interpreted as E91–E93. The actual historical states, wire and protocol versions, signatures, and proofs must be rechecked according to their respective active versions; upgrades via certified forward migration preserve existing rights and unique consumption states.

### A.2 Penalties/Automatic Treasury Settlement Conservation

With `Bond_before = 1,200 Gwei`, `MinBond = 1,000 Gwei`, `SlashBPS = 500` and a signed winning price of 40 Gwei, INVALID_PAYLOAD charges 60 Gwei of Bond and 40 Gwei of BidBalance.

```text
Bond_after               = 1,140 Gwei
BidBalance_after         = BidBalance_before - 40 Gwei
PendingTreasuryPenalty   = PendingTreasuryPenalty_before + 100 Gwei
ConsensusCustody_after   = ConsensusCustody_before
EVM.Treasury_after       = EVM.Treasury_before
```

The penalty durably bars the identity from bidding. SlashRestricted persists until restored. Bond and permission remain independent conditions for bidding. Further penalties before the next NORMAL accumulate in `PendingTreasuryPenalty`. At BeginBlock of the next NORMAL, settle the accumulated `PenaltyGwei` once.

```text
ConsensusCustody_after   = ConsensusCustody_before - PenaltyGwei
PendingTreasuryPenalty   = 0
EVM.Treasury_after       = EVM.Treasury_before + PenaltyGwei * 10^9 wei
```

Do not execute the Treasury contract, do not add a fictional Validator index for EIP-4895, and do not generate Receipts for regular users. If NORMAL is not verified/signed and finally submitted, all the above states will be rolled back; correct replay will not result in double payment. **This example only demonstrates accounting and type aspects, without freezing penalty values or status layouts.**

### A.3 Bond, automatic rewards and principal withdrawal

A Sequencer holds Bond of 1,200 Gwei and a separate BidBalance. MinBond is 1,000 Gwei. The winning bid is debited from BidBalance before the following principal request is consumed.

1. In B_req, accept a request for 150 Gwei of Bond. ActiveGwei drops to 1,050 and PendingGwei increases by 150. Freeze the recipient and maturity time using the execution timestamp and parent withdrawal delay.
2. A later NORMAL B_queue whose signed execution time reaches maturity appends the principal to the FIFO when it falls within the released prefix.
3. From the next NORMAL B_pay onward, pay the frozen recipient when the item enters the payable parent FIFO prefix. Include exactly one EIP-4895 withdrawal with the permanent SequencerIndex. Decrease PendingGwei and UnpaidPrincipalGwei by 150.

The Validator receives the actual winning bid and the winning Sequencer receives the funded fixed reward at B_req EndBlock. Both use the parent beneficiaries. Neither payment enters the maturity heap or FIFO.

During long downtime periods, real time can exceed matureAt, but if the original T_exec for B_queue has not expired when recovery starts, the current wall clock or T_cons cannot be used to compensate for the completion time; one must wait until the execution time of a subsequent legal NORMAL meets the required condition. The new parameter and the local target cycle P do not affect the frozen matureAt, nor do they override the FIFO queue height. B_req/B_queue/B_pay are placeholder names for blocks, and are unrelated to the operational release preference N and the target cycle P.

If the Owner instead withdraws 250 Gwei of Bond, 950 Gwei remains. Registration persists, and bidding pauses while this falls below MinBond. A subsequent top-up or lower threshold can restore this condition.

A successful exit or forced removal frees the slot permanently. Reject new funding for that index and keep both principal accounts withdrawable by the Owner. Preserve the original recipients of pending withdrawals.

In a deposit example, the user first transfers 200 Gwei to the system contract and enqueues the deposit. Total EL balance remains unchanged. On acceptance, EndBlock uses SubBalance to deduct `200×10^9 Wei` from the contract and credits both Custody and Bond by 200 Gwei. If business rules reject the request, neither SubBalance nor credit occurs. The EVM request record stores a unique refund entitlement. After actual refund, the request cannot be accepted or refunded again. Both paths are constrained by request identity, actual balances, and atomicity of the outcome.

### A.4 Bridge: Source, Costs, and Failures

Source positions 100 and 101 in the same domain contain a Generic call and an asset. The sender paid the two quoted fees into the local vault. Their leaves are the corresponding message IDs.

A failed CALL rolls back both actions when submitted together. Anyone can independently execute the asset or retry the same Generic payload with a larger gas floor. Position 101 can settle first.

If the asset recipient cancels before delivery, authenticate the resulting word on the source and refund only the principal. If the route is retired at cutoff 102, anyone can cancel 101. An earlier success remains permanent.

### A.5 No Reveal Trust Anti-Example

The Validator actually received a complete invalid Reveal, but deliberately claims "no receipt" and generates NO_REVEAL. Other nodes can independently verify whether the scheduling was signed by an authorized Validator applicable to this H, and whether the Jail was calculated by adding the frozen Duration to the determined value T_cons; however, unless there is an audited delivery evidence protocol, **it is impossible to prove the fact that the Validator received the data over the network before the specified time**.

Therefore, it can only ensure that the authenticated objective INVALID_PAYLOAD must be consistent with H Slash; it cannot claim to completely eliminate all potential malicious Builder economic evasion mechanisms. This risk should be disclosed in the security description, monitoring, governance, and auditing.

### A.6 DA Funds and Cross-chain Message Fees Example

Three successful source sends charged 100, 200 and 301 wei. Verify 601 wei of ETH receipts at L1OperationsVault, even if the target batch is skipped, reverted or never submitted.

The Metis execution transaction pays network gas and DA independently. Its worker receives no protocol payout. On Metis compare the fixed bridge fees, ordinary DA and KeyReveal DA against receipts, other credits and withdrawals at the separate L2 vault.

DA and M→E service fees share L2OperationsVault. Even if no DA or Accepted has been released for the corresponding period, the current legal OperationsVault Owner may still withdraw funds through legal L2 transactions. The rotation of work addresses does not affect the balance. Ethereum target message execution and actual asset release must follow the exact Accepted record and root rules. L1 publishDA and acceptRange are executed by the corresponding authorized addresses. State Proof is verified via an atomic validation with acceptRange, and actual ETH expenditure is not automatically refunded from L2OperationsVault.

### A.7 Parent Anchor: Current release and original configuration are frozen

The parent CL record of NORMAL H_cur is L1Anchor A0; EL latest refers to the earlier P(A_prev), where P is the general projection. Before the first Open, the parent and roles are frozen; during this Attempt, the public L1PublicationPlan is fixed, and UPDATE A1 along with the specification input are also fixed. The independently certified History Witness can replace the same fact. Before the Sequencer signs the Bid, it verifies the public publication plan and its independent Ethereum view, and completes the pre-execution. The DA price is determined using the A0 fee field and the current H parameters; the fixed rewards are based on the parent pool and do not change due to the release of A1.

BeginBlock applies P(A0) based on changes; for normal transactions and post-state in this block, only P(A0) is read. EL business permissions/fees follow the real transaction sequence (see §5.3 for the Registry snapshot). If E→M is included, Solidity can use this StateRoot or still use historical records to verify the complete MPT/IMT, or reference the valid RootIdentity cache. Phase 8 only applies when CL releases A1; EL does not write P(A1), and the parent source projection must be verified. If the current state is INHERIT, P(A0) that has not yet been applied must still be applied.

The special block for intermediate consensus inherits from A1, without writing EL; the next actual NORMAL application uses P(A1). L1 Accepted and finality are reported by the independent FinalityTracker, without altering the current state transition; the specific business still verifies its required true finality. CL native configuration is determined by the submitted parent state, and H's request is accepted for use in H+1; EL permissions follow the actual call order, and the signed responsibilities remain unchanged due to external synchronization.

### A.8 E→M Any order without Admission execution

Authenticate the source deployment and real tree under the retained Applied origin. A later nonce can execute independently of an unavailable earlier target. Changing operator, fee version or source admission limits cannot invalidate historical authorizations.

As shown in the following NORMAL UPDATE A1, the current transaction still uses the parent Anchor projection; no new authentication materials can be used for unlimited INHERIT. For newer messages, verification from the corresponding source is required. For older messages, service can continue with the historical root or permanent legal cache proof based on the current status.

### A.9 Historical Evidence of Same Transaction Across Epochs

The E→M Executor can submit multiple segmented RangeProofs for different Epochs within a single real ordinary transaction; each segment is bound to a unique set of Epoch/RootIdentity/SourceNonce values. The sealed root verifies the complete Account/Storage MPT using the applied or still available historical L1Origin StateRoots as per §6.10.3, or reuses previously authenticated cached data for the same identity. Execution occurs in the order of input without creating message-by-message system transactions; context, business logic, fees, Caller, Claimable values, as well as Gas/Receipt details, follow the rules in §6.6.3 and are consistent with the actual outer submission/rollback process.

### A.10 Historical Root Cross-NORMAL Reuse and Instance Shutdown

With K=4, Epoch 0 remains full at the current Epoch when globalCount=4. Solidity performs the first complete MPT authentication and permanently caches the RootIdentity (Epoch=0, EpochCount=4, RootGlobalCount=4). The next successful Append increases globalCount to 5, and Epoch 0 is sealed; even when globalCount=100 during authentication, the RootIdentity of Epoch 0 remains unchanged. Different valid Anchors can prove the same immutable root, allowing for non-duplicate identity registration. The member Proof still undergoes sequential verification, and the consumption position remains unchanged due to anchor changes or caching.

If the old Anchor has been evicted and has no cache, verify the sealed Epoch root under an applied L1Origin by opening the Genesis-pinned Hub proxy account, runtime CodeHash and the corresponding business slots. Even if the last Epoch is not full when the instance is shut down, the final root/count is retained to ensure that there is a proof path for messages that have not been executed. No guarantee is provided for each old intermediate root or old Anchor.

### A.11 New Attempt, Old Liability Recovery and Original H Effective

Suppose the parent consensus time is `12:00:00.200` and the latest NORMAL has T_exec `12:00:00`. The actual signing time of this Open is `T_open=12:00:00.600`, so the new Attempt's execution-time lower bound is `max(12:00:01,12:00:00)=12:00:01`. If MaxPrebuildLead permits, choose `T_exec=12:00:02` for pre-execution. With local P=2s for this Attempt, the operational gate for timestamping the new consensus result is no earlier than `12:00:02.200`. Also verify original T_open<=new T_cons, parent T_cons<new T_cons, and T_exec<=floor_seconds(T_cons). P=2s is the configuration for this example only. The protocol lower bound for T_exec and historical validity are independent of P.

If this Selection has been signed and the Reveal is valid, the node will only be recovered at `12:20`, while `T_exec=12:00:02` and the original execution result still carry the frozen responsibilities. If there is no signing intention for production results, only the Selection exists, or no draft has been signed, a new T_cons can be read after recovery is complete. When the signing intention for production results has been durable sealed, the signature status is uncertain, or the draft has been signed out, it is necessary to retain the complete preimage, the original T_cons, and BlockID. SAFETY_HALT is triggered in case of a real signing or final conflict. If another unSigned new Attempt is available at `12:20`, the lower bound of its T_exec must use the new floor_seconds (T_open), and the active slow-down time based on the old responsibility recovery rules cannot be used.

If the shutdown crosses the original RevealDeadline and the original delivery/ receipt ruling cannot be reliably recovered, with no result intention or potential result signature and meeting §2.9, it can be marked as H/Selection with r=1. Retain the original deadline and all candidate inputs, and notify according to the original freezing advance/ window to authorize a new delivery opportunity. The original candidate can be fully restored, and the candidate remains valid for execution under the new window record of the preimage, with T_cons not occurring earlier than WindowStart. Only when no delivery occurs within the normal service full window, NO_REVEAL can occur after the actual new deadline closes. If a Validator/Relay fault that cannot be fault attributed occurs again, the next round can be recovered according to the access recovery procedure. If a short restart is performed and the original window is still reliable, round=0 can continue; if there is already a reliable original ruling of legal/illegal/NO_REVEAL, the original ruling continues, and the restart does not grant exemption.

For a NORMAL updating DA parameters, MinBond or native identities, check H=k against its authenticated parent, and H=k+1 against the installed successor. Missing a threshold leaves the member registered. Consensus-only results inherit configuration. Deadlines and maturity use protocol time.
## Appendix B. Unfrozen Implementation Material Registration Rules

### B.1 Agreement Behavior and Materials to Be Frozen

Sections §0.3, §1–9, and §11 govern confirmed behavior and implementation baselines. This appendix records the exact machine-readable implementation materials and actual verification evidence. Items awaiting freeze remain subject to established protocol behavior.

### B.2 Freezing and Activation Process

This project delivers complete Go/Rust/Solidity implementations in accordance with the main specifications, DA/ZK, and P2P-specific specifications. The machine specifications, proof procedures, contracts, and resource constraints are frozen following the following process:

1. Use the agreement and threat models in this document to list the **logical fields that require authentication**, prohibited feedback relationships, and resource limits.
2. The implementation selection is verified using real code, circuits, and on-chain costs to clarify CPU/IO/network, proof constraints, L1 gas, upgradeability, and the costs associated with historical data certification and recovery. If necessary, the comparison of selections is conducted in independent engineering studies; the implementation specification records the selected options and corresponding evidence.
3. The selected SSZ consensus object and fine-grained Value Schema, SMT Namespace/KeyIdentity/Hash Domain/Empty Tree/Single Leaf and Batch Proof, Signature Types and Hash/DST, as well as other necessary ABI are generated by the independent generator. Additionally, the Frozen ChainDomain, Network Instances, Signature Algorithms, Strict Empty Values, and Versions are included, along with the Canonical Bytes, StateKey/ValueRoot/ConsensusStateRoot, HeaderRoot/BodyRoot/BlockID/SignDigest, and the corresponding positive and negative test vectors.
4. Through testing with Go, Solidity, ZK, P2P, storage/DA consistency, and malicious replay attacks, it has been approved for inclusion in the approved rules after audit.
5. Any protocol changes after actual production must ensure continuous protected activation boundary proof status, preservation of financial/consumption responsibilities, and binding of verification procedures to the actual effective scope; activation is not permitted if these conditions are not met.

The frozen results of normalized bytes and parameters must be bound to a specific protocol version, network instance and activation timestamp. Production implementations use only machine specifications and parameters that are activated and applicable to that network and historical H.

### B.3 Index of Items to Be Frozen

| Material | Determined specification behavior | Pending freeze and verification evidence | Responsibilities and Testing |
| --- | --- | --- | --- |
| Native Consensus/Signature and State Authentication | SSZ native object Root/BlockID, single Keccak-256 Binary SMT, fine-grained values, Hash Key, Min-Heap/Head-Tail FIFO/native configuration/nomination/parent payout bindings/cumulative, single Validator, S=H, E only NORMAL, PBTS/Attempt/unique result/§2.9 recovery; §2.2 highest valid bid and quote per Seq/Index sorting | Precise SSZ Schema/Domain/Proof/Batch Witness, RecoveryNotice/Final Result fields and independent signature domains, Frozen Recovery Parameters/Time Boundaries, Signer monotonic iterations and mutual exclusivity, Bid receipt barriers, Pacing, Historical Root migration, ZK/CPU/IO/Gas worst-case load and real failures/Recovery vectors | T01–T08/T12/T15, V01–V13/V15/V53–V59 (including V54.R01–R22)/V68–V72 |
| Persistent Storage and Cross-Domain Recovery | **Selected Pebble v2**: A standalone instance of Consensus KV, where geth Execution uses a locked version of the Pebble v2 backend; the specification of SSZ/SMT/economic indices is decoupled from the DB physical layout | Signing for precise versions of geth/Pebble/Go on 64-bit platforms, with synchronized WAL/Batch, COW/Compaction/GC, `CommitID` dual-instance coordination, independent Signer durable signing records, Snapshots/Archives, power loss and worst-case IO/recovery data | T01/T12/T23/T24, V24/V72, G-C/G-G |
| EVM/System/DA | Standard real EVM transactions/Receipts/Gas, zero PREVRANDAO during execution and replay per §1.2, per-transaction BaseFee settlement and visibility per §3.3, DA Meter/real Vault withdrawals by current Owner, EIP-7685/EndBlock, FIFO/money inflow, L1Origin parent CLs derived from NORMAL BeginBlock conditions/written to historical rings, with only CLs updated currently; strict separation between transaction Gas and CALL limits in independent systems | History: Fork/CodeHash/ABI, System Independence: Gas/Capacity/Worst Case Combination, DA Accuracy, True Rollback and Complete ZK | T04–T16, T18D, V01/V03/V11/V18, V28–V43, V50/V52/V58 |
| L1 Source | Only genuine L1Anchor; historical Finality/Subsequent/Header/Fork/fees; UPDATE/INHERIT; parent general projection; unlimited legal inheritance | Beacon/ePBS/Execution relationships, trusted starting point, signed Anchor/specification input, same fact Witness and UTC constraints, cross-block projection and long-term recovery | T10/T17F, V19/V20/V44/V52/V57/V76 |
| Bidirectional Epoch/RangeProof | 32-layer Keccak IMT, K/latency rollover, complete history MPT/IMT, RootIdentity normalization count and permanent cache | Solidity ABI, historical governed proxy runtime/layout, Proof Gas/byte/Hash vector; K_origin eviction of uncached old messages from the current authentication state proof, closing the instance final Epoch preservation; no general old Anchor recovery | T17/T18/T15-bridge/T19G, V46/V47/V50/V52/V77/G-F |
| E→M transactions and fees | Any submitter can deliver a valid proof. The Hub collects ETH at send time. The Metis submitting account pays normal execution and DA charges. | Actual source Vault, destination receipt and result slots |
| M→E Operational Costs and Execution | Each source sends a fixed amount of METIS Wei into an operations vault for withdrawal by the current legitimate OperationsVault Owner; batch execution of Ethereum public standard transactions must use a specific Accepted record or a valid cached root | Settlement Finality/ABI, Proof/Caller/Anti-reentrance, Vault Real Balance/Direct Owner Withdrawal and Rollback, Source Local Rate Version and Entry Snapshot | T18/T19G, V21/V47/V48 |
| Old State Migration / Genesis (only for legacy) | Deterministic conversion of the final state of the old `.l2state` to standalone execution/conensus Genesis; retention of the old EVM ChainID, native-only components, and the new H/E, with old historical data isolated in archives; the old bridge will be handled separately | L01–L06 Dual Roots, Funding/Role/Code State Differential, Genesis Time, General Signature Compatibility, Historical RPC/BLOCKHASH Isolation and Real NORMAL/Recovery Proofs | G-H.PreCutover/PostCutover/V62–V67 |
| Assets, refunds and activation | Immutable C, withdrawal before deposit preparation, single use of principal, separate pauses, cancellation and refund roles | Approval, balances, supply, debits and authenticated results |
| Native Roles and EL Permissions | CL Parent Configuration and Next H Effective, Nomination/Direct EndBlock Credits, Hub Queueing/Consumption Rights; Registry P1 Core, Direct Authorization, Local Owner | Native Schema/PoP/parent beneficiary addresses, nomination sequence numbers, create/topup creation and queuing for H authentication, bounded proof of every registered member including those without permission, Registry ABI/layout/address, callback, and signing security | T03/T05/T06/T09/T18D, V13/V59/V71/V74/V75/G-B |
| Replay DA / Settlement / FinalityTracker | SSZ Record/Segment/254-bit Blob, Manifest/Batch-local Accumulator, 1–64 complete Batches, Real KZG Binding, Independent DA/Prover Authorization, Finalized range replay; Frozen Batch Delivery, Prover Acceptance and Condition Parent Anchor Not Authoritative | [DA and Proof Specification](../da-settlement/README.md) for the precise Codec/ABI/resources/Proof, History Registry/Verifier, archiving and reorg/index recovery; off-chain delivery/acceptance interfaces, authentication/throttling/independent acquisition, dependency/task deduplication and invalidation review | T14/T15/T16/T17F/T20/T23, V73/V80/V81/G-E, DZ01–DZ13 |

### B.4 Registration fields for each material item

| Field | Filling Requirements |
| --- | --- |
| Objects and Scope | Corresponding section, T/L work package, security invariants of network/function and dependencies |
| Current Status | Register separately the implemented baseline or items to be determined, as well as the verification status: PendingEvidence → PrototypeVerified → AuditedForActivation → Activated(version); match with actual evidence |
| Selection Conclusion and Evidence | Selected solution and applicable conditions, threat model, performance/cost evidence, security boundaries, and pending items |
| Machine Specifications and Evidence | Version/Commit, Schema, ABI and version, Positive/Negative Vectors, Differential/Recovery/Proof/Audit Results |
| Responsibilities and Blocking Items | Actual responsible person, internal and external division of labor, still missing materials, and affected Gate |
| Activation and State Continuity | Network, version, execution timestamp, Approved Procedures and State Migration, Preservation of Existing Claims and Unique Consumption State |

The machine profile binds the actual network, protocol rules, and activation boundaries. It supports authenticating real historical data, verifying state migration, and cannot be reset due to existing claims and unique consumption states.

All fields must contain verifiable facts. If no values, responsible persons, or evidence addresses are available, it should be clearly marked as pending supplementation; examples must not be used to pretend confirmed configurations.

---
## Appendix C. Consistency Review and Mandatory Acceptance Criteria

### C.1 Consensus, Cross-layer, and Funding Timelines

| Invariant | Rejectable Degradation |
| --- | --- |
| Unique signed production result per hour, S=H; E is only promoted by NORMAL; SSZ Header/Body and non-loop BlockID/SignDigest verify the current parent/successor SMT Root | Fictional empty EVM blocks without Bid/penalty, Selection/BlockID conflicts upon checkout, self-referencing of signatures/BlockID, incorrect object usage Domain, discarding already finalized signature intents, modifying frozen T_exec or PBTS Jail by restoring the wall clock |
| The restoration of Selection is governed solely by §2.9; Notice/Current round's decision/Result intent share durability mutuality, and the final result certification corresponds to the actual round and individual Notice. | Restart automatic amnesty, auto-extend Seq, lock old Workers after rotation, open new windows for unknown signatures, override old deadline/candidate/signed results, or lock before the actual deadline of WindowStart/NO_REVEAL |
| Keep one highest valid bid per member and replace it atomically only on a valid strict raise. After intake closes, compare the frozen offers in one pass by larger WeightedScore, larger amount, smaller TieHash and smaller permanent index, in that order. | Illegal price increase override, same-price different candidate or price reduction replacement, selection based on Worker completion order, freezing upon timely and complete receipt without closure, multiple items in the same Seq occupying the set, no re-execution of candidates after price increase |
| CL Parent native configuration is initially frozen at Open, while legal NORMAL acceptance allows subsequent configuration for the next H. All three result types authenticate the same parent eligibility inputs | Effective per wall clock, switch Key/parameters with H Attempt, native self-authorization with H, illegal joint constraints, override Jail/Slash or exit, or incomplete parent registry and eligibility openings |
| §0.2 Execution Inheritance and §3.3/§3.8 Cost Differences, §3.4 System Resource Boundaries | Forgery of Receipts, Implementation of DA Pollution Standards, System Gas Double Counting, Incorrect Coinbase Commitments, BaseFee Not Stored in Treasury, Overpayment or Duplicate Charges |
| Binary SMT, independent Bond and BidBalance, direct EndBlock credits, principal-only min-heap, FIFO and EIP-4895 | Reject unsupported funds, skipped parent prefixes, payment on first maturity, wrong principal index, wrong beneficiary, duplicate settlement or lost Gwei precision. |
| EIP-7685 actual EndBlock, CL sequential requests, and two-domain atomic submissions; Pebble v2 dual-instances are verified via `CommitID` recovery to ensure visibility | Only the Event/RPC request, SubBalance deducted but not yet confirmed, request rejection without response, valid input after a bid submission, candidate not selected but still advances the source root or rights, or assumes cross-instance submission success based on a single instance Pebble Batch. |
| Hub manages queue authentication separately from native consumption authentication, with direct credits and principal withdrawals governed separately. | Fabricated caller/management requests, legal old requests with Hub Owner transition traceback revocation, self-approval for new nominations with H, acceptance of old nominations, predicted new entity ID (including misbinding after backlog), fabricated source queuing H, continuing top-up during EXITING, changing prior credits or already frozen recipients |
| RewardPool publicly discloses actual capital contributions, while Treasury only uses the actual pool balance. | Investor obtains redemption/governing rights, H supplementary parent pool, fictional credit, rejected funds return to original address, arbitrary cross-domain usage |

### C.2 Unified L1 Source, Bidirectional Bridge, and Economics

| Invariant | Rejectable Degradation |
| --- | --- |
| **Unique L1Anchor: Actual historical successor or infinite INHERIT, parent general projection application** | Fallback/Same-height different hash/Forged header/Successor/fee, Replace signed anchor/Actual specification input (can be replaced with factual auxiliary History Witness), Apply current candidate in advance or use local cache instead of historical authentication |
| **Bridge Root update delay does not block legal NORMAL** | Due to accumulated backlog, legacy issues, or no Executor transaction penalties or downtime; using unapplied candidate StateRoot, forged MPT/IMT, or duplicate fee credits |
| Anyone may submit an authenticated ordinary E→M transaction | Reject per-message consensus scheduling, unauthenticated delivery, settlement of user principal from Vault funds, and any assertion that mere evidence or submission proves a successful payment. |
| Exact target CALL in a real EVM transaction | Insufficient gas, stale context, outer rollback, invalid target qualification or treating ABI false as failure |
| Source fees belong to the local operations vault at send time | Missing or duplicate receipt, stale rate, repricing a committed message or using service fees as backing |
| Vault owner can withdraw actual funds with independent authorization | Minting against a fee, worker redirection, loss of principal or unauthorized withdrawals |
| One operations balance with direct owner withdrawals independent of L1 confirmation | Reject overdraws, stale authority, principal diversion, duplicate fees, payment on reverted sends and premature release of L1 assets. |
| Direct business authorization, entry role/fee snapshot, and actual invocation sequence | Unauthorized owner nomination or acceptance, ownership renunciation, callback re-binding for already authorized batches, general pause and history claim/refund cancellation, source sending across permanent shutdown boundary or rate history modification |
| Bidirectional 32-layer Keccak Epoch IMT with strict authentication between source and version domain | Mixing Epoch/K/Count/Root/Source Domain, only accepting self-reported leafHash, permanently losing sealed Epoch historical authentication, cache roots can be arbitrarily overwritten by administrators |
| Cancellation and delivery are mutually exclusive. Only cancellation permits a principal refund. | Wrong cutoff, replay, wrong source, paying the submitter or refunding a Generic call |
| RootIdentity separates from authentication evidence, and old messages retain the legitimate proof path. | Historical proxy runtime/layout mismatch, sealed count changes with the latest globalCount, cache authentication is currently variable, instance shutdown discards the last Epoch |
| Bidirectional reception preparation and METIS independent access control | No specific cumulative E>G; Accepted-finalized means sending without preparation for the target, ordinary pause revocation of preparation, fictional reserves or unrestricted L1 issuance permissions |

### C.2.1 legacy-migrate Independent Invariant

| Invariant (only for legacy) | Rejectable Degradation |
| --- | --- |
| `l2state` Perform all old State adjustments and new system contract installation, and output dual roots/full change acknowledgments; initiate read-only verification | Forcefully impersonate the target Root using the source FinalStateRoot, hash StorageEntry.Key twice, overwrite the old account without considering differences, and deploy/clean up Storage upon first startup or after the first block is added. |
| Native-only and New Consensus: True Conservation of Energy | Old shared ERC20/native dual issuance, Wei margin disappears, copying old EVM balances generates new bonds, unauthorized use of restricted historical funds |
| Source State freezing, new Genesis standalone startup, and bootstrap-first approach | The old State was altered after being frozen, the official Genesis does not match the Manifest, it was falsely claimed that the new chain had been Accepted-finalized before Genesis was released, and NO_REVEAL-only was used in place of the new NORMAL. |
| `E=G=sourceHeight`'s non-zero execution Genesis and startup security checks | Use the default Geth height of 0 for Genesis, populate the parent chain with old history, discover status root/deployment errors only after Signer/P2P/RPC is started, or the node automatically patches unexecuted `l2state` diffs |
| The Independent Old Bridge Project provides account-specific disposal results, whereas this agreement only verifies the Genesis State | No `LegacyStateDispositionRef`, by default legacy account security is retained, and the old bridge debt/message settlement algorithm is copied into this document |
| Maintain the security of the traditional signature with the old EVM ChainID, as well as the isolation of the old history and new/old execution histories provided by EIP-2935 | Treating old Blocks/Receipts as new ancestors due to unchanged ChainID, approving high-risk old signatures based solely on new consensus domains/general risk disclosures, or leaking old Hashes from historical system caches of the old state |

### C.3 Complete Proof, Operation, and Upgrade

| Invariant | Rejectable Degradation |
| --- | --- |
| The complete DA/ZK/Settlement still proves that all submitted real state transitions match the original L1 Finality. | It only proves the successful marking of the bridge Proof by ordinary users, the unverified Solidity IMT/StorageProof, the fees source vault receipts, asset reserves/unique consumption, or it does not prove NO_REVEAL/INVALID_PAYLOAD |
| Official Publication is separate from the only continuously accepted version; the complete ordered range and DA Guest/KZG/State/History are accurately bound together | Error DA permanently occupies height, partial batches are accepted, no proof of equivalent real carrier, any program/VK, advancing Safe based on unreplayed height values |
| The delivery and acceptance verification of the Frozen Batch do not introduce new state authority; historical roles/parent anchors have independent authentication, and the pre-verification is separate from the actual submitability (§7.2.5) | Due to DA identity, Hash, or RPC self-verification of trust root/signature/execution; relies on unclosed predecessor anchor submissions; uses Verified instead of complete official publication, current parent anchor, historical registration, or approval proof; requires mandatory additional Batch signatures, shared keys/DB, or off-chain ACK |
| Recovery adds only bounded authentication of the final Notice actually used. Every outcome authenticates the final round and Notice. | Require the entire chain of failed recovery rounds, claim that one Notice proves the absence of a hidden higher round or proves actual downtime or UTC, omit recovery fields, or change the signed BlockID. |
| **E→M Message Service Progress is Represented by Real Transactions and Target States** | Use the consecutive prefix of SourceNonce, the number of unexecuted messages, or system scheduling as NORMAL legitimacy conditions; or declare unexecuted source messages as successfully delivered |
| Signing stops locally on loss of authority. Public delivery remains available. | Changing worker invalidates historical submissions, transfers rights or loses durable nonce reservations |
| Working funds and source fees are independent of backing. | Assuming execution or the fee receipt authorizes an Ethereum payout |
| Historical rules retain their original interpretation. | Changing a SourceKey or Caller, recomputing old roots using new rules, invalidating historical evidence, or resetting debit and result slots |
| Business owners and P0/P1 upgrade authority separation | Normal Owner can modify core code, setRoot/resetNonce arbitrarily, freely mint or allocate funds across pools, a non-owner can pause or restore service, historical mapping or principal ledger can be reset |
| L1 DA Release/Settlement: Two multi-address authorization sets and State Proof/local role separation | Bind L2 role to formal submission, require publication and acceptance at the same address, revoke historical legitimate Publications, bind Proof to future submitters, skip consecutive parent anchors |
| FinalityTracker Non-consensus | Only mark as final via H, change CommitID/dual roots via L1 reorg or index rebuild, automatically overwrite local history for truly finalized conflicts |

The consistency review must cover the main text, work packages, negative testing, interfaces, charts, terms, and appendices. All historical permissions and funding security are based on real code, gold vectors, differential testing, fault injection, costs, and audits as proof of release approval, rather than relying on document statements.
## Appendix D. Complete Acceptance Test Cases

### D.0 Acceptance Criteria

Appendix D defines 79 valid acceptance cases in V01–V81, with V14 and V49 remaining empty, and the case numbers remain unchanged. Each case must cover positive cases, negative cases, boundaries, and independent reproductions; cases involving L1 or a complete proof must undergo a real joint acceptance. V62–V67 are only applicable for `legacy-migrate`. There are 10 cases in P2P from V82–V91, and 13 acceptance groups in DA/ZK from DZ01–DZ13 are independently maintained without affecting the count in this appendix; for joint access, see [§10.6](#106-core-negative-test-matrix).

#### D.1 Consensus Results, Bidding, and Responsibilities

##### V01 | H/E Dual Height and S Alias

- `SlotNumber=S=ConsensusHeight=H`; in `NORMAL→INVALID_PAYLOAD→NO_REVEAL→NORMAL`, H increases continuously without skipping numbers, E increases only twice, EVM ParentHash/BLOCKHASH are parsed according to the actual execution chain, and SLOTNUM returns H
- With eligible members, a bidless auction, timeout or shutdown leaves H/S/E unchanged. With no eligible members at OpenTime, a Validator NORMAL advances H/S/E once without a Bid. Wall time alone creates no heights.
- After the consensus-specific block, E is not equal to the sum of the Genesis constant and H; the last executed anchor remains unchanged. For subsequent NORMAL blocks, ParentBeaconRoot uses the actual parent consensus BlockID, ParentHash uses the hash of the most recent real EVM block, and PREVRANDAO is always zero.

##### V02 | Uniqueness of Class III Results

- Only NORMAL, NO_REVEAL, and INVALID_PAYLOAD are acceptable for submission; a signed Selection must restore the original winner/responsible party and cannot be skipped without a result or produce a second result.
- After an auction with no valid bid, retry the same H only after confirming there is no signed Selection, no pending signature and a durable safe close. Recheck eligibility at the new OpenTime. Closing an Attempt creates no block and moves no funds.
- If there is insufficient verifiable data, the system will wait or enter SAFETY_HALT state, without creating INVALID_PAYLOAD; if the shutdown/delivery path failure meets §2.9 criteria, it can be recovered using the same delivery window as Selection. Long-term shutdowns and local operation time limits do not form an automatic cancellation agreement.

##### V03 | Bid Preimage, Signer Security and Execution Hash

- The production result of H must be unique; conflicts between the signing intent and signature for the same assigned responsibility must be rejected, and re-broadcasting the already signed object does not constitute a second result. Only drafts that have not reached the production result signing boundary or the Selection path can be read again from T_cons after it becomes ready; the sealed intent, in-transit signature, and the already signed result are all retained in their original form, with original time and BlockID unchanged.
- Reject a different Coinbase even if the supplied execution hash is recomputed. Verify historical payout changes and shared beneficiaries.
- Reject any nonzero Metis mixHash. Verify post-Merge PREVRANDAO returns zero during execution, simulation, tracing and recovery.
- System requests, migration tasks, and requests_hash, as well as the coinbase balance results for each transaction, remain consistent between pre-signing and re-execution phases
- Pre-execution only finalizes candidates and does not proceed with the canonical head; candidates that are not selected or fail overall will not result in official removal from the queue, payment, or credit to a Coinbase balance
- Posterior BidID/Selection/Current BlockID/DA reference does not flow back, Treasury amount remains unchanged, same as H does not cross result types/Parent root/Signature domain re-sign

##### V04 | Local ranking and public winning Bid

- The Validator applies §2.2 to all timely complete bids before signing Selection. Public replay checks the winning BidID, signed quote, descriptor and historical eligibility.
- Each `(AuctionID,SequencerIndex)` will only retain the highest valid item; Legal price increases from 10→12, price cuts from 12→11, different candidates at 12 same price, repetition of the same text, and illegal price increases at 13: only complete, legal, and strict price increases are allowed; other inputs do not override existing valid items. Any new bid after selection does not replace the winner.
- Check decreasing WeightedScore, decreasing actual amount, increasing TieHash and increasing permanent index. Assert exactly max(k − 1, 0) comparisons for k frozen bids. Cover equal scores with differing amounts, unsigned arithmetic limits, zero bids and indices above 63.
- The complete receipt order and Worker completion order are separately reordered, covering scenarios such as complete but slow verification, candidates of the same price but different qualities, descriptors completed before/after the deadline, high prices due to failed signature verification, and unclosed earlier tasks; the result is determined solely by the standardized complete receipt order and verification outcome. Freezing must wait until all timely complete candidate outcomes are finalized. If the SelectionDeadline cannot be safely met, the responsible path is safely closed with a retry using H, and valid bids are not truncated from further selection.
- Execute the same transactions with two different signed amounts and a BidBalance withdrawal. Check that pre-execution commits the correct direct payments, remaining budget and request outcomes independently for each amount.
- Legitimate Bid envelopes/compromises that pass pre-qualification and public source verification may be included in the collection, and rejection shall not occur solely because the complete Payload has not yet been revealed; if delivered or fails to be delivered after selection, respective established penalty procedures will apply, and inclusion in the collection does not preclude the Payload from being illegal.
- Use the Validator’s local receipt log to verify which complete quotes arrived on time and their order. For two auctions with the same winner and different losing bids, compare the signed Record, public snapshot and Proven Replay blob bytes. Independent replay verifies the winner against the signed Selection and historical parent.
- When the Validator’s public L1PublicationPlan and the Sequencer’s independent verification are consistent with the historical Ethereum consensus/execution specification chain, bids can be made normally. Earlier but legally finalized valid successors can still be UPDATED, and the parent Anchor can be legally INHERITED. The local lag strategy does not constitute a predicate for consensus freshness. If the Sequencer’s local synchronization is insufficient or there are real identity conflicts, no bids will be signed, and it will not be Jailed/Slashed. Testing must cover cases where Validator RPC or the malicious Sync Committee’s consistent statement differs from the independent local specification chain. Other valid bids can still be selected normally. When no one submits a bid, the same H security retry mechanism is applied without creating an empty block. Local conflict reports do not affect the legitimacy of the consensus or the access requirements for other Seqs.
- After a valid Bid has been submitted, the signed Selection obligations cannot be revoked merely due to changes in the local view. Existing legal Reveal/INVALID_PAYLOAD/NO_REVEAL and SAFETY_HALT rules are not affected by changes in the diagnostic message.

##### V05 | No Reveal Jail

- The assignable NO_REVEAL decision of the Validator is recorded in the consensus; first freeze the liability and Jail Duration, assign the decision value T_cons, then calculate JailUntilTime and seal the subsequent state of CL
- Signing the intention to recover the sealed production results, the original signing outcome, or the late completion of atomic commits does not count as starting point for Jail; Validator rotation does not erase the recorded jail status
- The Bid access only compares the original AuctionOpen.T_open against the parent JailUntilTime; whether T_exec has reached its scheduled expiration, the actual Bid has been delivered later, or it has expired within an old Open window cannot be lifted in advance.
- NO_REVEAL moves the actual bid into PendingPenalty and leaves Bond and E unchanged. If all members are jailed at the next OpenTime, execute a Validator NORMAL. At JailUntil equality an otherwise qualified member requires an auction.

##### V06 | INVALID_PAYLOAD at the selected height

- For [predicate 6](execution.md#invalid-transaction-admission), compare the first failing index and reason in native and State replay from the same public bytes. Cover competing predicates, changed prefix state, valid REVERT and execution OOG, fee widths and both gas budgets. Reject a signed false penalty, incomplete required reads and failures outside transaction admission.
- Require the full candidate from DA, all KeyReveal obligations, an empty execution opening and no locator. Verify that replay from the original parent preserves both L1 cursors and EL, applies the charges once and settles exactly once on a later NORMAL.
- Original illegal bytes or sufficiently bounded signature evidence required for registered predicates are objectively proven according to the corresponding category
- Charge the actual bid from BidBalance and the ceiling of parent ActiveBondGwei × SlashBPS / 10,000 from Bond exactly once. Increase PendingPenalty by their sum and set SlashRestricted.
- Keep E and the execution state unchanged. Pay no direct credits. Release the pending amount to Treasury before transactions at the next NORMAL.

##### V07 | ExecutionHash Error

- Prove execution hash B by executing the full candidate against the correct parent consensus and EVM state.
- A Validator's self-reported B or a Prover's construction failure alone does not justify slashing.

##### V08 | Delivery/Parsing Failure

- Missing shards, incomplete outer layers, incomplete attribution, excessive compact proof, illegal elements within legal original layers, and local Trie/IO failures are all correctly classified respectively
- Classify each error before deciding whether it supports INVALID. An error alone is insufficient.

##### V09 | Consecutive penalties, parameter changes and Bond

- Verify MinBond as an eligibility threshold. Compute each slash from the parent active Bond and SlashBPS. Cover zero, rounding up and 10,000 BPS. Pending principal stays outside the slash base.
- A MinBond change in H first affects signed Opens at H+1. Increasing the minimum can temporarily remove eligibility. Lowering it can restore eligibility. Neither change writes per-member state or reverses an exit.
- All Attempts at H reuse the authenticated parent and roles. A safe retry selects the rules at its own execution time. historical EXITING events cannot be revived due to reduced thresholds or additional funding.
- Withdraw against the post-bid balance of the selected account. Cover crossing MinBond, recovery by top-up, and rejection of funding after explicit exit or forced removal.
- Exercise independent Bond, BidBalance, permission, Jail and SlashRestricted conditions. Verify that topping up cannot restore permission or clear discipline.
- Check proof completeness at 64 registered members plus retired identities touched by payment. Omit an unauthorized member and require rejection. Verify that retirement alone releases a slot and that its index remains allocated.

#### D.2 Funds, Roles, and Bootstrapping

##### V10 | Treasury Accounting

- After consecutive penalties, verify the first transaction of either NORMAL observes the full parent PendingPenalty in Treasury, in wei. Check the CL debit, EL credit, historical trace and fund reconstruction.
- No CALL, cannot be ordered in parts, cannot be ordered multiple times
- The Treasury Owner applies for a normal EVM transaction, using real Wei (partial or full, settled BaseFee/fees/external transfers). It is a non-zero legal recipient, with a real balance, and either a failure/reentry/candidate rollback; it is not the Owner, cross-pool application, pending fee application, or any external CALL rejection. The restricted fundRewardPool is real Gwei; if rejected, the funds are returned to the Treasury.

##### V11 | Reward / Bid / Wei Tip

- For an auction NORMAL, pay the parent fixed reward only if the parent RewardPool covers it in full, including a zero-price winner. For a Validator NORMAL, both B and R are zero. UPDATE and INHERIT preserve these rules.
- An insufficient pool never delays installation. Both CL-only results charge the winning price without paying rewards. A missing new L1Origin alone creates no penalty.
- The L1Anchor update does not grant additional rewards; recharging with H is still not allowed to support this reward category.
- Unused rewards from the pool will not be treated as outstanding debts and will not be recovered; funds remaining in the pool do not affect legitimate winning bids and standard execution income.
- Verify Coinbase against the parent winner beneficiary for auctions and the parent Validator beneficiary for Validator builds. Check the execution hash against the signed commitments. Settle the actual BaseFeePart into Treasury per transaction under the historical fork. Exclude gas limit reservations and DA fees from that amount.
- In tests without other changes to the Treasury balance, assuming the pre-execution balance is B, `F1 = tx1.finalChargedExecutionGas × block.BaseFee`, tx2 reads and saves Treasury.balance, and must achieve `B + F1`; the user code of tx1 does not see the transactions it has not yet settled. The coverage criteria for refunds/lowest pricing rules, legal REVERT/OOG charging remains, `coinbase == Treasury`, when added correctly, as well as unselected/overall rollback candidates not being formally recorded, are retained.
- The compatibility of standard Priority Fee settlements is verified by T04; this check ensures that the Metis role's earnings do not overlap or mix with standard execution fees and DA/bridge service fees, and that Wei execution fees are not included in the Gwei FIFO.
- Recovery retains the candidate coinbase, fee differences, and actual execution results; repeated installations will not result in a repeat settlement.
- For auctions check the exact parent Validator and winner beneficiaries, including an identical address. Their EndBlock credits equal the bid and funded reward respectively. Zero skips account creation. Both production sources pay priority fees and eligible KeyReveal tips to Coinbase.

##### V12 | Capital conservation, Bond, and Withdrawal

- Acceptance moves the requested Bond or BidBalance to Pending and freezes the recipient and time parameters.
- A later NORMAL enqueues the matured parent prefix. Payment is possible only in a subsequent NORMAL.
- Neither a rotation nor a nomination can redirect a direct reward or alter an accepted withdrawal. Only the authorized Owner may request principal.
- Verify each EIP-4895 index, Gwei amount and balance addition. The validator_index field equals the permanent sequencer index, including zero. EXITED requires EXITING and zero Bond, BidBalance and Pending. Consensus-only results issue no withdrawals.
- For ordinary users, when creating new contracts and triggering SELFDESTRUCT, and exactly 1 wei is destroyed, EVMOwnedNativeWei precisely corresponds to the authenticated EVM burn item, while ConsensusCustody remains unchanged. There is no way to reject legitimate execution or truncate it to Gwei due to lack of bridge elimination.
- Coverage for outer layer rollback does not accumulate burn; actual amounts are not counted as burn for other accounts; EIP-6780 already exists – contracts are destroyed so they are not counted as burn; Treasury BaseFee, zero address balance, Reserve/Deposit/Withdrawal/refunds are not misreported as destroyed; unknown balance differences cannot be balanced.

##### V13 | Local Roles and Historical Authorization

- Native H self-issuance, unverified parent state, old Key, invalid PoP, no valid Validator, and illegal combined configurations are rejected; Hub Owner management queue authorization, entity consumption H freezing Owner, and separate verification for sequential temporary states. Validator lacks an independent entity Owner or integer ID; Coinbase follows the parent Beneficiary independently of the Sequencer Key and Owner.
- Native nomination/acceptance binding: The specific nomination request number for the parent state has been submitted. Options include: old acceptance, new H nomination acceptance, rejection of cancelled/replaced nominations; after successful acceptance, the old Owner will no longer grant self-management/principal rights to this entity, while the new Owner will be granted rights starting from the next H. The parent beneficiaries receive automatic EndBlock credits.
- The current H parent configuration is frozen before the first Open, and becomes effective for the next H. No modifications such as block/retry/P or N do not replace this H role; immediate Slash/Jail/Exit cannot be covered. OperationsVault have independent direct permissions and two-step ownership, as well as governance management by Prover, verified according to V75.

##### V15 | Genesis/Discontinued

- fresh-genesis: Independent certified network identity, initial supply, and the authoritative starting point for native/EL; legacy-migrate: Creates a similarly secure independent Genesis based on §11.
- Require the unique Validator key and beneficiary, approved OperationsVault code and nonzero Owners, Hub and Treasury authority and independently backed supply. Recheck these requirements with the bridge disabled.
- Test explicit empty Fresh registration, omission, null, low Bond, historical exit, empty eligibility, reopening and snapshot recovery. Verify first allocation at zero and permanent index exhaustion. Preserve historical principal and withdrawals.
- A Validator NORMAL requires proof that nobody qualifies at the signed OpenTime. Test jail expiry before and at equality. An eligible offline member requires auction retries at identical height and roots. The last member remains liable for all penalties.

#### D.3 L1 Source, Complete Proof, and Bridge Safety

##### V16 | L1 State Authentication, Executor Execution, and Core Bootstrap

- The unique full authentication L1Anchor features true Ethereum Finality, historical Header/Fork/fee and subsequent developments. THE UPDATE is only released in NORMAL mode, while INHERIT mode is inherited. Error history/fake fields/rollback/hash rejection are rejected. The complete bridge history includes MPT/IMT, which is verified by actual Solidity transactions.
- E→M is initiated by any address through a standard EVM transaction, with Solidity verifying IMT/historical Epoch, fees, and assets, and recording the unique final state; the verification execution boundary is followed by §6.5.4.
- The legal INHERIT NORMAL with no new Anchor, Bridge Root, or specific messages included can continue; the current candidate Anchor is not pre-utilized for trading. Local roles, economic, and real-world business security remain fully validated.
- Genesis true initial L1Anchor/local entity/legitimate Seq; specific BootstrapProof, preparation for two-way target reception, actual asset reserves, historical identity, and true audit are required before the official bridge is activated.

##### V17 | DA/Consensus Interval and Original Text Reuse

- The specification for NORMAL/NO_REVEAL/INVALID_PAYLOAD states states the Replay Input is fully recovered by referencing the published preimage and the examined history. The true execution results and status, the Witness, are derived and do not serve as a duplicate DA authority.
- The complete calldata for actual E→M ordinary transactions (including MPT/IMT) must be restored byte by byte; historical references defined in the source protocol version only reuse originals that can be authenticated and restored from Genesis or prior official DA, without introducing generic cross-Batch deduplication, and there is no requirement to republish derivable Witnesses; the authenticated identity/version/content/sequence of the references and their actual execution must be reconstructible, without skipping budgets, billing, or complete proofs.
- Any remaining native system results do not forge ordinary transactions or receipts; E→M execution is a normal transaction; EL→CL business is REJECTED, preserving the executed source transaction/receipt/fees and the transaction rejection/refund results
- Incorrect reference matching, missing original text, or incorrect authentication for L1 Root/StorageProof, Executor transaction status/fees/cash, rejected M→E historical proof; no required E→M target scheduling, and no block wait/Attempt retries generate false consensus blocks
- Freezing Batch delivery and independent recovery (DA/ZK §7.3): duplicate/disordered/lost notifications, Publisher offline, replaceable images, incorrect Blob/Manifest, partial releases, and old tasks are all processed separately; the preimage is verifiable and retained in a durable manner, with no Prover ACK or additional Batch signature requirements.

##### V18 | Full ZK / Settlement

- Tamper with ConsensusStateRoot, execute increment, system return/requests_hash, withdrawal fees/refunds, maturity/FIFO/payments, EL Outbox/CL checkpoint, native parent subsequent configuration/nomination/parent payout bindings/Hub queue authorization/unified L1Anchor and L1Origin/real Registry, Owner, rate, real Executor bridge transaction Solidity proof/consumption/fees/assets and the M→E historical range breakpoints are all rejected by the final verifier
- L1 price sources, historical forks, governance parameters/activation, DA metrics/actual deductions, L1Anchor update history, as well as independent fixed rewards/parent pool budgets, are all equally thoroughly verified
- The complete proof covers the historical standard execution in §0.2, the consistency between zero PREVRANDAO and execution commitments in §1.2, and the cost differences in §3.3/§3.8. It rejects altering the committed coinbase, nonzero mixHash, inconsistencies in Header/execution values, incorrect Treasury/DA accounting, changing the visibility of per-transaction BaseFees, duplicate settlements, or omitting actual executions.
- In V1, the cumulative net issuance of the native bridge must be zero. Actual Reserve transfers and L2ETH/ERC20 mint/burn transactions cannot be included in this category. The cumulative starting point for EVM burn, actual conversions, and symbolic independence are guaranteed. Forgery, miscalculation, duplicate inclusion, residual accumulation after rollback, or filling in missing amounts with unknown balances are all rejected. Gas errors caused by local state leakage in system requests, as well as creation/termination or execution results, are also rejected.
- Rejection of fake Hub management tags/callers, misuse of the current Owner to replace historical revenue identity, misuse of subsequent Key signatures H, true Registry/rate permissions and entry snapshots, incomplete parent membership authentication, cross-domain usage of Treasury or fictional credit in RewardPool.
- According to §7.2.5 and DA/ZK §9.4, the self-reported parent anchor, Validator public key, current key verification signature, and consistent forged witness do not meet the requirements for historical authority. The complete Guest authentication parent role and state transition are also invalid; a mismatch cannot be submitted.

##### V19 | L1 History – Finality

- Malicious Sync Committee root + self-consistent MPT, replacement of signed Anchors or actual specification inputs (valid History Witnesses confirming the same fact can be used for replacement), incorrect execution of StateRoot/Header, wrong successors, and unclosed unknown Forks/ePBSs are all rejected; disclosing information does not prove the up-to-dateness of historical UTC, and legally finalized successors earlier in time are not considered illegal.
- The local independent specification chain verification of the Sequencer can reject a risky Bid in advance, but even if there are other Sequencers accepting incorrect sources, the final ZK/Settlement Ethereum historical specification chain authentication cannot rely solely on this Bid, the consistent signature of the Sync Committee, or local pending release approval; this local verification is not an additional consensus proof field
- It only proves that StateRoot cannot replace the authentication of the actual Header to which the fee field belongs.

##### V20 | L1 Historical Integrity

- Replacement/omission of authenticated parent context, incorrect parent L1Origin used in actual transaction, unapplied candidate Anchor, forged SourceDomain/RootIdentity/authentication evidence, or incorrect authenticated account, runtime CodeHash or storage layout. Reject each case.
- Already signed: UPDATE Anchor/actual specification input cannot be replaced; auxiliary History Witness can be ex-ante verified for the same fact; certified Ethereum finality, Header/Fork/successive independent certification; self-error in the public release plan cannot be used for Seq Slash. Failure to execute E→M messages does not constitute an omission prefix error.
- Legal early stages, finalized follow-ups, and unlimited INHERIT can all be produced normally. Duplicate same anchors, rewind, same-high different Hash, or forgery costs cannot be considered legal UPDATE; true finality conflicts are resolved.

##### V21 | ETH/METIS Bridge Service Fee

- Reproduce source pricing from each version and actual target gas and data length, including zero fee and maximum valid values. Verify exact native payment, source domain, callback snapshot and atomicity with allowance, debit and append. An equal rate update invalidates a stale quote. Changing limits preserves the version.
- Reconcile ETH and METIS in their own local operating balances. Distinguish withdrawals, donations, DA and KeyReveal DA, execution charges and principal. Failure, cancellation and subsequent execution cannot alter the original fee.

##### V22 | Generic Permissions

- Verify source domain, source sender, CREATE2 address, historical first use and reuse, immutable code, approvals and the three active context fields. Test wrong data and gas, caller replacement, spoofed sources and attempts to acquire SYSTEM or business privileges.
- Exercise an application reply through its local Outbox. Verify dynamic target qualification, empty and delegated accounts, every active precompile, exact cold and warm CALL gas, success with false or large return data, complete rollback on failure, and self-funded retry by another user.

##### V23 | Permanent decommissioning and refunds of assets

- Check source closure at its actual next nonce, including zero. Require another Enabled equivalent path in the same direction before closing withdrawals or Legacy ERC20 deposits. A paused or different representation is ineligible. Verify against the permanent route through older and newer generations.
- Exercise recipient cancellation, permissionless retirement cancellation, disablement, pauses, successful delivery before retirement and both orders of competing operations. Verify the exclusive cutoff and retirement priority. Preserve terminal outcomes and reject replay.
- Authenticate the unique remote result on the original source. A payment failure reverts debit consumption. Refund exactly once to refundRecipient, including while the opposite direction is paused or awaiting activation. Verify all balances, allowances, liabilities and logs.

#### D.4 Recovery, Upgrade, Genesis, and Load

##### V24 | Storage and Security Signatures

- The new Pebble v2 library, locked version, synchronized Batch/WAL, independent CL/EL databases, and the complete root/Head associated with the signed `CommitID` can be reverified after restart; by injecting asymmetric disk writes on each side and a common Head release failure, atomic writes within a single instance do not guarantee success across instances, and joint installations that are not completed shall remain invisible to external systems.
- Power outage before/after any signature, partial logs, Snapshot, path/hash - new process recovery must not be less than half, incorrect signature, items dequeued but not consumed, SubBalance not credited, duplicate mature items enqueued/payment or reset refund/paid status
- The SourceKey/address/code/initialization and Factory/Dispatcher historical authorization are restored along with the status; for restarts, Snapshots, and GC, new addresses are assigned, Caller is not reused on different keys, and the parsing rules for uncreated historical identities can still be restored.
- L1Anchor, parent configuration/valid successor configuration, and Anchor update facts must be restored atomically with the corresponding state; rewards must not be reissued, nor should current prices be used to replace historical ones.

##### V25 | Fork/Codec/Hash Upgrade

- Check the actual ProtocolVersion, DACodecVersion and version-specific ProofConfigHash and independent schedule prefix against the proofs, signatures and roots. Reject unapproved combinations and programs.
- Historical execution, illegality, and terminal state follow the original rules. An approved transition preserves debts, execution and reimbursement rights, and one-time consumption.
- Use the approval process, parent state DA parameters, L1Anchor and Ethereum fork applicable to the range. End both the Batch and the settlement range before a change in ProtocolVersion, including a CL-only activation.
- When SourceKey remains unchanged, the original Caller address and protected source binding are preserved. During Factory/implementation upgrades, no second specification Caller should be generated. Historical messages that have not been executed or created are processed according to the original authentication rules. Gas upgrades do not reduce the target freezing budget. When SourceDomain undergoes a real change, a new key/Caller is used while the responsibilities of the old domain are retained. The upgrade declaration does not equal the external Token allowance, and automatic migration is performed.
- Daily parameter updates must not alter the algorithm or source authentication rules without proper authorization.

##### V26 | Independent Genesis and Bridge Activation

- Genesis Manifest determines the independent network identity, establishes the initial root consensus/execution, defines the real asset supply, and defines the authorized roles and source/target bridge domains; the initial RootIdentity, signatures, and message domains can be recalculated independently across languages
- For the Genesis local initial role and the independent L1 authorization sets, there is no requirement that the chain is already accepted first; the first authenticated parent context does not trigger a bootstrap loop.
- Before the first bridge transaction, verify that the cumulative E > G for BootstrapProof, true finality, the bilateral target RECEIVE_ENABLED precedes the source SEND_ENABLED, true Escrow/Reserve/historical mapping/code/Caller/Factory, isolation of cross-source allowances, and sufficient Gas are all met.
- METIS provides independent fixed issuance/upgrade permissions, a true equal initial reserve, and the cross-chain settlement access control specified in §6.1.2; if these requirements are not met, the asset remains Disabled, without blocking the core or independent assets. Messages from different network domains, paid positions, and the root cannot be impersonated.

##### V27 | Operate at Maximum Load

E→M The maximum valid single transaction can be executed by a normal EVM transaction within the Gas/DA/ZK budget. Complete Solidity Account/Storage MPT, IMT, historical root authentication, and Generic/Asset real-time limits are bounded. NORMAL Does not require the service progress of unexecuted bridge messages as a condition for validity. Invalid Is treated the same as H; bounded. The execution throughput/source latency of the Executor is monitored separately.

#### D.5 Independent DA, Charging, and RPC

##### V28 | Independent DA measurement and dimensions

- Under the same normalized content/version, changes in execution BaseFee, tip, Gas/fee scalars, and signature byte size do not alter the DA unit
- No DA→execution Gas conversion, intrinsic/refund/utilization pollution
- Integer/rounding boundaries are consistent

##### V29 | Actual Charges and Rollbacks

- Coverage of all actual allowed non-Blob standard types
- Increase the DA balance requirement based on the historical standard balance qualification as a baseline; cover all approved transaction types and edge cases where insufficient balance occurs due to additional fees.
- Extra Donations DA
- Legal REVERT/OOG not refunded; transactions that are not included or fail standard access requirements and have not been executed will not incur L2 user fees
- EL→CL Business: REJECTED - No cancellation of already executed source transactions, receipts, or execution fees and applicable DA fees. The entire block is invalid and not recorded in the account.
- The actual execution cost of the Historical execution rules and the total DA received are consistent with §3.7–3.8, and match the distribution among the actual balance, Treasury, and Vault.

##### V30 | Cross-chain messages and regular transactions: cost boundaries

- E→M delivery uses signed standard EVM transactions. Verify the actual ordinary gas and DA charges, including revert, and independently account for the source ETH service payment.
- Inspect gas and DA charges on reverted ordinary transactions separately from the fee on a successful source append. A reverted target transaction changes no delivery results. A later successful retry uses the same original message without a second service fee.
- Reconcile bid and reward credits, principal, source fees, DA receipts, and withdrawals from each local Vault independently.

##### V31 | DA Operating Funds, Rotation, and Withdrawal

- Reconcile ordinary DA, KeyReveal DA and M→E service fees independently against the single L2OperationsVault balance, including multiple sends and zero fees. Verify that withdrawals work before activation and during pauses while disabled sends fail.
- OperationsVault Owner manages the remaining amount after completing the two-stage transfer according to the actual call order in EVM; without a DAEntityId/ActiveDA or private historical operational claims, pendingOwner has no rights before acceptance. The previous OperationsVault Owner, those with only L1 release/settlement work addresses, Executor/Vault Owner, Prover, or self-reported roles cannot withdraw solely under this identity; when the same address has legitimate OperationsVault Owner permissions, it will be handled according to those permissions. Executor rotation, Prover adjustments, and L1 authorization changes do not affect the operating balance or the OperationsVault Owner.
- For multiple calls within the same block/trade, and during recipient callback, the legitimate DA transfer remains valid. The identity/amount/recipient read by the first entry is not re-bound, and a new permission is applied upon the next entry. There is independent re-entry protection, as well as protection against transfer failures and outer rollback. DA transfer does not alter the Executor's historical ETH claims or L1 authorization.
- For block-based charging followed by withdrawal, DA pre-withdrawal for withdrawal transactions, competitive withdrawals, excess/zero amounts, incorrect recipient, failed re-entry and transfer, user rollback, unselected/invalid candidates, replay after power outage all maintain real balances and atomicity; no Mint, Gwei FIFO, cross-Vault or other fund domain usage occurs.
- The L1 DA Publisher/Authorized Prover are each authorized by their respective local sets, and OperationsVault Owner withdrawals do not establish/cancel historical claims due to these sets, actual ETH expenditures, or any changes therein.

##### V32 | Price, integer boundaries, and reasonable costs

- The L1 anchor certified by the authenticated parent and the parent’s effective parameters determine one DAGasPrice before the Bid. The NORMAL that publishes an UPDATE uses its parent Anchor. The next height uses the published successor. Signed and unsigned replay derive both prices independently and reproduce the Vault credits and both state roots. Reject a mismatched ResultBody price even with a valid recomputed BodyRoot, BlockID, signature and DA commitments. Check NO_REVEAL and INVALID_PAYLOAD before their CL-only returns.
- Dual-cost weighting/fixing point exchange rate, rounding, overflow, and absolute upper/lower limits follow the specifications; no additional per-step limiting/smoothing is applied.
- When L1 Finality is stalled, valid anchors are used; native parameters are only provided to the next H for use after being truly received and committed in NORMAL mode, with no block writing an official parent root
- The denominator for cost statistics includes only charging units; a zero denominator does not affect pricing. Excessive tips, duplicate postings, or invalid proofs are not automatically passed on. There are no historical price adjustments, deficit claims, or misappropriation of others' earnings.

##### V33 | DA and Full Resource Budget

- General user transactions (including Executor E→M, Owner ETH Claim, and withdrawals from the operations vault) should follow the same standard block resource constraints as the differential of the activated Fork. The independent DA Meter and fees will be verified separately. For non-transaction-related BeginBlock/EndBlock/Withdrawals and funds, as well as L1Origin parent sources, there are separate Gas and capacity limits for each application, **with no reserved Gas for user transactions**. Test transactions must reach the block resource boundaries of the Fork, and all system CALLs must reach their respective maximum legal loads for execution/proofing/recovery.
- Generic `targetGasLimit`, Dispatcher/Factory/Caller, at each layer of EIP-150: sufficient data/results creation and return, with actual measurement of Gas upper limit writing. The maximum number of messages allowed on the source must be able to be successfully terminated within legitimate normal execution transactions/block resources; it cannot be permanently disabled due to future upgrades; if the external Gas is insufficient, it cannot be falsified, leading to permanent business failure.
- For real Root/Count/MPT/IMT Solidity verifications, the worst possible Gas, Keccak/ZK CPU/IO, batch verifications, and DA true capacity must be evaluated in combination. The Header/Finality/subsequent authentication of the consensus UPDATE, as well as the complete Account/Storage MPT and IMT authentication in ordinary transactions, are counted separately under their respective real stages.

##### V34 | Execution/DA Costs RPC Consistency

- DA extension does not contaminate the semantics of standard RPC execution (see T04 for evidence of standard compatibility)
- Both receipt RPCs reproduce daGasUsed, daGasPrice, daFee and totalNetworkFee without changing receipt bytes or ReceiptRoot. With a missing, short or long index and no private history, authenticate the producing NORMAL across consecutive CL-only results. Check zero price, missing history, conflicting commitments and storage failures separately.
- For the regular transaction execution fee and the DA received receipt, Metis non-trading operations do not create fake receipts; the bridge transaction results are indexed separately from the actual transaction receipt
- Provide capabilities to query configured/estimated/operational Vault balances and withdrawals, without adding a separate method for detailed transaction-by-transaction fee breakdown.
- Obsolete quotes are clearly identifiable. Do not use estimates or maxFeePerGas to mask the DA signature fee cap, nor consider wallet compatibility with official wallets as a requirement for acceptance.

#### D.6 EndBlock, Outbox, Deposits and Payments

##### V35 | EIP-7685 Source, Encoding, and Boundaries

- The fixed caller/zero value/independent system TxContext must be verified; ordinary transactions/Generic shall not be misused nor override the original applicant.
- For Metis new requests, the actual response is returned; standard commitments are bound; the business data transmitted and consumed by CL is consistent byte by byte. The compatibility with standard Envelope/Hash is standardized and reviewed by T04.
- Reject Metis types that conflict with any predefined standard types of Ethereum, unknown/inactive types, invalid data, overlimits, and system failure-induced empty success responses; verify the full request commitments and standard/Metis independent consumption boundaries as described in §3.12.4; the roles, funds, and DA must have the same continuous global sequence prefix from the RequestHub, and cannot be ordered or listed in other queues.
- The management hub owner performs real-time queue entry authentication, and requests that have been legally queued can still be processed according to business conditions even after the owner's transfer; during consumption, the native entity freezes the identity and performs temporary status checks to reject fake management tags/callers, duplicate serial numbers, old nominations/old owners, or self-granted permissions with the same H.
- If multiple valid serial numbers compete for the same claim, the operation will be REJECTED. Invalid due to duplicate queue positions, replayed consumed IDs, or missing prefixes.
- Consensus-specific blocks and block-free waits do not drain resources

##### V36 | Outbox checkpoint

- Source rollback leaves no behind / nonce / lock fee
- The unactivated parent checkpoint is not fictional; it begins from the status of the authentication contract for the first time.
- When NORMAL is enabled, there is exactly one current root/count. Send first, then pause with a new value.
- Daily inheritance limited instance/version, upgrade preserves the established historical responsibilities of this agreement
- Changing the underlying Outbox after data retrieval caused final inconsistency and rejection; historical messages/Proof can be restored.
- V46/V77 require the configured L2 Outbox identity at every execution height, CL-only inheritance and historical record preservation. Reject an identity change, a count reset or a different root at equal count. At rollover verify the sealed root against the Accepted state and the new root against the checkpoint. A future profile introducing instance replacement must preserve historical proof and redemption obligations.

##### V37 | Deposit SubBalance and Refund Rejection

- Accepted sequential transient credits are observable, while actual deduction phases do not repeat credits and are strictly equal in amount.
- Pending principal remains in Escrow. A rejected deposit becomes refundable to its recorded address. An accepted deposit debits exactly the credited principal and closes its refund path.
- A payable Hub submission assigns the sequence and locks the exact principal and any KeyReveal Tip and pays the fixed DA fee atomically. A failed lock or Vault payment restores the queue, payment and any consumed creation authorization. Escrow accepts locks only from the fixed Hub and rejects duplicate records of the same type.
- EndBlock export, consensus consumption, Escrow resolution and native balance changes follow the NORMAL block’s atomic boundary. A failed resolution or deduction rolls back the block.
- A successful KeyReveal submission pays the fixed DA fee to the Vault in the submission block. Check the actual balance and receipt index when admission occurs in a later block. A legal reveal pays the accumulated Tip. Rejection, a beneficiary-only update, automatic rotation cancellation and expiry make the Tip refundable, and the fixed fee stays with the Vault. Check exact payment, zero fees, extra tips in both pending phases, fixed refund recipients, aliasing, and failed or repeated settlement.
- Authenticate both deadline fields, strict ordered enumeration, count and reverse indexes across NORMAL, Snapshot and Proven Replay. Test the last eligible height, the deadline itself, consensus-only delay, frozen governance parameters, checked admission overflow and the 16-expiration plus 16-prefix bound. A missing opening must stop replay before attributing a Status fault.
- The `create` function provides an initial capital; IDs are allocated only after success. The source queue H and the entity creation acceptance H are verified authentically. Topups with an unsubmitted ID are rejected. Even if other creations succeed or old recharge requests accumulate to a later height, those topups cannot enter the subsequently allocated entity. For example, in H100, if A is rejected for creation but B receives the originally expected ID, any recharge with this ID in H100 or earlier is rejected. It is not legal to extend consumption to H101 or higher. Only new queue requests starting from the next H can be used for recharge. Third-party topups belong to the entity capital, and top-ups for EXITING or EXITED entities are rejected and made refundable. The public RewardPool is funded with Gwei, with real deductions, no refund, and the funding cannot be revoked, nor do they have governance, redemption, or claim rights. Funding from the Treasury for rejected amounts is refunded to the Treasury.

##### V38 | Principal time and strict next step

- At acceptance, debit Bond or BidBalance and set matureAt = checked_add(T_exec, parent.WithdrawalDelay). Preserve the frozen recipient and index across retries, ownership changes and exit.
- For subsequent NORMAL M, it retrieves the parent record based only on the T_exec frozen before its own Bid, and it is actually placed in FIFO within the bounded EndBlock; M cannot make payments, with the earliest subsequent NORMAL transaction making the payment.
- Even with zero wait enabled, it cannot bypass the parent state FIFO and the next NORMAL payment; there is no principal cooling period for rewards.
- When resuming from a long shutdown to the previous Selection, even though T_cons/the wall clock has passed matureAt, if the original T_exec has not expired, it will not be marked as mature nor will ExecutionBlockHash be changed; it can only be enqueued after a new valid NORMAL T_exec arrives.
- During the block period, no entries are added to the queue; thereafter, if the Duration, native configuration, or local P is changed, the historical matureAt, existing queue order, and payment responsibilities remain unchanged.

##### V39 | Principal FIFO and bounded progress

- Immature principal and FIFO backlog cannot delay direct rewards.
- Enqueue only the bounded parent maturity prefix and pay only the bounded parent FIFO prefix.
- According to the actual queue order, not the old matureAt order.
- Reject reward or unknown kinds in the principal heap, FIFO and paid records.
- Maturity/requests/payments are each bounded; the maximum prefix that can be paid in parent FIFO is not selected or skipped

#### D.7 Price sources, updates, parameters, and feedback closure

##### V40 | L1Anchor Cost Field and Historical Fork

- For the same StateRoot, if the forged Header/fee fields, BaseFee, and BlobBaseFee are used in different blocks, or if there are errors in the L1 network/execution anchor, incorrect Fork/Blob parameters, or the self-reported BlobBaseFee is used, the request will be rejected.
- The fixed integer vector covering the actual activation boundary of the Fork, which cannot interpret historical L1 prices using the current L2 Fork.

##### V41 | L1Anchor Inheritance, Finality Stagnation, and Reward Independence

- Covering long periods without new Finality, legitimate inheritance of parent L1Anchor, qualified new anchor updates, as well as no block waits and gaps between consensus-specific blocks; no publication cycle or reward expiration status is set
- Under UPDATE and INHERIT, an auction NORMAL uses the same parent fixed amount and pool budget. A Validator NORMAL always has B = R = 0. Absence of a newer L1Origin alone causes neither Slash nor Jail.
- The finalized version allows the submission of new L1Anchor, enabling anchor jumping or earlier legal alternatives. This H pricing remains based on the parent Anchor, and no rewards will be awarded if the parent pool is insufficient.
- The local deployment preferences of the Validator do not affect the reward outcome; there is no Origin reward refresh cycle that can be modified through governance.
- The authenticity of the source for cross-chain messages, local worker signing and spending policy, and local role and asset security rules remain uncompromised; the E→M process is driven by ordinary transactions, and the target scheduling does not constitute a consensus state transition

##### V42 | DA Native Parameter EndBlock Source and Effectiveness for the Next H

- H uses the submitted parent native DA configuration; if there are no valid new acceptance configurations, the current value is inherited and will not be reset due to the lack of updates for this H.
- When a management request is enqueued in the real Hub, the verification of the Owner is required. The verification of CL consumption is subject to protected outputs, request order, and business constraints, and the historical authorization cannot be re-evaluated due to a change in Hub Owner.
- System output, requests_hash, CL order acceptance/rejection and subsequent native configurations are consistent item by item.
- Requests with the same H do not affect the price of this H, native roles, or already awarded rewards; after a legitimate NORMAL request is processed, it takes effect in the next H without requiring additional L1 settlement; consensus-specific blocks inherit configurations, and no block is written as an official parent root.
- Covering the integrity of the atomic configuration group, sequential temporary subsequent configuration joint constraints, multiple valid acceptations within the same group, invalid requests do not override valid results, intermediate MinBond values leave current eligibility and membership intact, following §3.9.3 authentication for current and subsequent configurations.
- Long idle periods do not result in configuration acceptance or fictitious height; for multiple attempts in the same H period, the parent configuration frozen before the first open must be reused, and it cannot be recalculated based on the current wall clock or local P. After NORMAL acceptance and commitment, the new configuration is used for the next H period; consensus-specific blocks inherit the configuration, only verifying common qualifications and applicable disciplinary transitions.
- Handle duplicate/disordered requests, fake configuration updates, misuse of current H successor values, incorrect scales/ranges/limits, zero denominators, and overflows; prevent deadlocks from future required calculations or unauthorized changes to the rules via invalid parameters.

##### V43 | Price source is from the source and pre-execution closure

- The first applicable produced consensus block has obtained independently verified initial L1Anchor/parameters from the parent state, covering cases where the first block is NO_REVEAL/INVALID_PAYLOAD
- The minimum price/updating authority and this link can be closed when the bridge is not active, without relying on the first accepted proof.
- Updating the same L1Anchor does not affect fixed rewards or parent anchor pricing. Requests to add sources, modify parameters, or recalculate economic results after Selection are rejected.
- No selected or rolled-back candidate: non-permanent L1Anchor updates, parameter activation, or reward benefits

#### D.8 Unified L1 source, Epoch, Executor regular trades and result validation

##### V44 | Parent Anchor Pipeline

- UPDATE true historical successors are only issued during the legitimate NORMAL phase 8; when a block transaction only reads the generic projection of its parent Anchor, INHERIT is applied. Rejections occur for errors in Finality/Header/Fork/successors and mismatches in the public preimage.
- Without new authentication materials, unlimited INHERIT is allowed; forging message sources or allowing candidate new Anchors to provide transactions in advance is prohibited. Delays in bridging, verification, and settlement do not block legitimate NORMAL operations; local roles and the economy remain authenticated.
- Consensus-specific blocks inherit from Anchor without writing EL; the next actual NORMAL block compares the parent L1Origin projection and writes conditionally; EL business permissions follow the actual transaction order; signed specifications cannot be replaced, while auxiliary History Witnesses can be used to authenticate the same facts before replacement.

##### V45 | E→M Solidity Normal Transaction and Unique Consumption

- Two L1 source services still share the same global SourceNonce/Canonical Envelope/IMT within the same instance. Replay is not allowed across source domains, but the legal individual or batch messages can be processed in any order under E→M; there is no admittedCursor or threshold requiring admission before execution.
- Allow public execution, replay of skips, independent worker rotation and later self-funded attempts. Only new successes and cancellations emit completion events. Read result and debit under the original domain.
- Re-submission of consumed messages does not create a new source claim, refund, or fee; no system queue is generated due to unexecuted, legal blocking, or Root latency, nor is NORMAL invalidity. Old messages can continue to be authenticated based on the current authentication status or legal root cache, and the legal responsibility cannot be erased due to cache expiration.

##### V46 | Epoch IMT, Counts, and Historical Roots

- Compare the actual-length tree with an independent recursive construction. Exercise K equal to one, a non-power of two and 2^32, every frontier carry, first/last message, uint64 maximum, failed append rollback and an incomplete final epoch. The empty root is zero. Seal the preceding epoch on the first subsequent append.
- Authenticate current and historical roots under an approved deployment. Reconstruct old prefixes from immutable tiles. Require the actual count, root and capacity in storage. Reject a historical partial prefix overwritten by a later count.

##### V47 | Bidirectional ranges and ordered execution

- Validate all members and canonical payloads before interacting with applications. Reconstruct the authenticated root with every sibling consumed once. Reject missing, extra or incorrectly ordered siblings, duplicate positions, empty ranges and cross-epoch intervals.
- Exercise one and 32 ranges, more than 32 total messages, disjoint intervals under one and several roots, mixed kinds and out-of-order execution. Verify current eligibility for every action and rollback of all earlier effects when a later action fails.

##### V48 | EVM results and two-way refunds

- Check the exact result and debit words and canonical events, including a transaction with mixed skips and successes. A reverted transaction commits no result. Check both cancellation codes and every reserved bit.
- On Ethereum use the exact Accepted execution root to prove a Metis result. On Metis use a retained Applied origin to prove an Ethereum result. Verify historical deployment and storage, original domain, nonce, id, sender and both payees. Reject any disagreement. Verify supply conservation under recipient cancellation, retirement, failed refund and retry.

##### V50 | First authentication for historical roots, permanent caching, and recovery of old messages

- The unique CL certified L1Anchor; for normal transactions from the general L1Origin, the applied StateRoot is used to execute the complete Account/Storage MPT. The Outbox historical address, code, proxy identity, layout, root/count, or sealed/last Epoch are verified. Rejection occurs if the error domain/instance/version/anchor/StorageRoot/layout/count is rejected; only the proxy CodeHash or self-reported Root can be verified.
- RootIdentity is separated from authentication evidence; it is permanently cached in protected EVM Storage after the first full authentication, allowing reuse of the same identity across legitimate Anchors. Caching is suspended for identities currently in pause/reserve/Executor/consumption/retirement or those that are unpaid. The first root authentication cache can be submitted for legitimate WAITING states, states that have returned to a final state, or the first legitimate final state; no new consumption/revenue is generated without a new final state. Illegitimate member proofs, subsequent protocol errors, or outer-layer rollbacks revoke the affected range of new caches, while existing caches remain intact; the actual state changes are determined by real transactions and complete ZK proofs.
- **No pre-cache eviction counterexample**: The old Anchor is evicted via K_origin scrolling, the old messages are not executed and the root is not cached. The old sealedEpochRoots or the last root/count of the closed instance are fully verified from the current available authentication state, and legitimate execution is ensured through Solidity/IMT based on the actual historical identity; no general restoration of historical Anchors is allowed. If verification fails, corresponding activation/upgrade/closure is blocked, and the messages are not marked as failed or consumed. The entire tree is checked for no rollover, the last epoch is confirmed to be full, changes to old instances/Codecs/K are addressed, archiving without independent authorization is prevented, and cache forgery is avoided.
- M→E Initial authentication checks the specific Accepted historical root. Subsequent legal cache hits do not require re-verification of the same root proof; incorrect cache identities still result in rejection, and member and current business conditions must still be verified. The full batch verification source is independent of the actual business execution.

##### V51 | E→M execution gas, eligibility and owner handover

- E→M does not have a consensus. BeginBlock message scheduling, category caps, borrowing rounds, fair re-examination, or system Gas stop boundaries are not applicable. Continuous validity (NORMAL) does not mean that a specific Executor transaction must be included. Unexecuted messages can be processed in future normal transactions using any SourceNonce. Bridge Root latency does not invalidate NORMAL.
- At both CALL boundaries check EIP-150, first Caller deployment and post-call gas. Include cold and warm EIP-7702 resolution. The final target receives exactly max(original target gas, transaction floor) with zero value. Target revert or OOG and insufficient enclosing gas each revert the entire batch. Cover delegated destinations and precompiles under the active fork.
- Changing executor, limits or fees preserves prior results, pending debits and source prices. Verify a waiting call can be retried without paying a second protocol fee.
- Accept ownership during a successful application call and pause subsequent delivery. Verify the next action observes the new pause state. Strict mode must revert the entire batch.

##### V52 | L1Origin System Contract and Bounded History

- Given parent CL Published=A1, EVM latest=P(A0), this H UPDATE A2: BeginBlock writes P(A1), user transactions and post-state read P(A1), the CL only publishes A2; currently, INHERIT also applies the parent projection. If the parent is matched, zero calls/zero writes are performed; for consecutive NO_REVEAL/INVALID_PAYLOAD, no EL is written, and the next NORMAL still applies the actual parent projection.
- Independent replay and complete ZK verification `EVM.L1Origin.latest == ProjectL1Origin(parent.L1Anchor)`. Avoid missing or duplicate writes, pre-application of candidates, unchanged CALL, tampering with calldata/domain/state root, overwriting after root sealing, and second Root authority.
- Only the L1Origin history is added for the actual application of the new parent projection. The current release is not written within an EndBlock; there is no EL half-state for results specific to consensus or failed candidates.
- latest refers to the same complete universal record, containing only blockNumber/timestamp/blockHash/stateRoot along with necessary network/authentication version identifiers; K_origin=1, wrapping, slot reuse, valid count, explicit absence of old records, error domain/Number/Hash, and power failure recovery; the latest is not saved repeatedly, nor are bridge-specific root fields saved.
- K_origin: Old messages that have been evicted and have no cache are processed according to V50/V77. Based on the current authentication status, they are identified as old sealed or the last Epoch. If the old Anchor Getter fails explicitly, the latest message is not retried, or there are no messages at all. A lack of a valid proof indicates that the corresponding bridge change is blocked, rather than the normal chain being stopped.
- User transactions, Generic Dispatcher/Caller/Factory, intermediate CALL, RPC simulation and administrator cannot obtain arbitrary root permissions; system entry lacks code, incorrect CodeHash, deterministic failure or budget exceeded cannot be silently skipped
- The Genesis and the first available state after mid-term activation match the authentication parent anchor; when there is no initial anchor, the interface is clearly unavailable, not taking zero values as true roots, and no fake updates or rewards are performed
- Ring-style historical capacity and algorithm belong to the historical profile; changes in operational P/N do not affect existing record explanations; snapshots, power outages, and recovery do not erase the latest anchor points, retain the collection, or alter the eviction boundaries
- Historical Storage values do not exempt the application from its own freshness, anti-replay, local Executor, unique consumption, or current security restrictions. It is important to distinguish between L1 Anchor finalized, CL current release, EL applied, and L2 Accepted-finalized; there is no guarantee of permanent query for any historical Anchor.

#### D.9 Height-Driven, PBTS, and Recovery Consistency

##### V53 | Target Cycle and Agreement Time Boundaries

- Configure valid positive Duration values such as P=100ms, 250ms, 1s, 2s, 5s, etc. The P value is frozen at each AuctionOpen signing. Only new Attempts after the safe shutdown of old Attempts can adopt new values, while existing Open/Selection recoveries are not recalculated. N=0/1/50/192 and running changes do not affect the historical validity of the same signing input.
- New Attempt Rejection T_open <parent.T_cons, T_exec != max(checked_add(parentEL.Time, 1), T_open), T_exec > checked_add(T_open, 1); Coverage, before and after the equal sign, the latest execution anchor after the penalty block, addition overflow, and waiting when no valid integer seconds exist
- All consensus results reject T_cons<T_open or T_cons<=parent.T_cons; all three outcomes reject T_cons < T_exec. P/Fence only restricts local new value scheduling and cannot serve as the lower bound under the T_exec protocol or an oracle for historical validity.
- When using the recovery round, T_cons must not occur earlier than the actual Notice.WindowStart; NO_REVEAL is verified separately according to the actual round’s RevealDeadline and the freeze equal/ receipt close rules. It cannot follow the earlier original deadline or advance Jail. Candidates can be verified in advance, but cannot be sealed earlier; joint V54.R22.
- Candidate preparation is ready. The parent T_cons+frozen P, applicable RecoveryFence and execution time thresholds are outdated, directly entering the allowed new value path without an additional P; no additional sleep block or downgrade proof for preparation over time limit.
- Unix seconds EVM time strictly increases, imposing a limit on continuous NORMAL throughput. Sub-seconds P are not equal to sub-seconds NORMAL; backward clock adjustments or large NTP adjustments cannot falsify future PBTS time or reduce the lower bound for new attempts.

##### V54 | Native signing recovery and old enforcement responsibilities

This use case verifies the actual recoverable recovery paths per §2.9 and §8.1. The following `V54.R01–R22` are sub-scenarios of V54, without introducing new top-level V numbers or altering the count of 79 items in Appendix D. The original Open/Selection/Winner/Quote, parent CL/EL, T_exec, Coinbase, prevRandao, Plan, and historical version values remain unchanged in all recovery scenarios; only the authorized delivery window for legitimate new round notifications is restored, and existing result intentions/signatures are retained as-is.

**Real-world operating requirements.** Requires the Validator using a locked code/machine-readable rules, at least two licensed Sequencers with sufficient Bid budgets, an independent SafeSigner, real CL/EL dual databases, and dedicated Relay processes; candidates and authenticated historical sources that can verify principal/Claim/fee/request visibility must be prepared. Failures can occur through actual process kill/restart, persistent cutover, IO fault injection, Signer request/response blocking, Relay connection loss/restart, and Worker scheduling barrier triggers—no need for a single memory state machine mock. Window parameters should be based on the committed recoverable values; scenarios requiring cross-deadline operations must run at both ends of the actual recorded window boundary. Only one additional Seq scenario can continue after the legal Jail expires; it cannot be mistakenly deemed as a failure or success due to the absence of the next production condition.

| Sub-scenario | Error/Input and Cut Point | Mandatory verifiable results |
| --- | --- | --- |
| V54.R01 | After a short period of downtime, the original Reveal window remains intact, and the Selection/service/full receipt facts can be recovered | Continue from the original window with round=0, no automatic RecoveryNotice; when the original candidate is valid, there is only one NORMAL Commit, and then move on to the next H |
| V54.R02 | Selection has been signed. The Validator/Relay downtime has passed the original RevealDeadline, and neither the original normal service nor the receipt ruling can be reliably restored, with no result intention. | Sign r=1 with H/Selection to meet the lead time and full window requirements; after the winner submits the original candidate, it remains NORMAL, the original T_exec remains unchanged even if the actual recovery time is delayed, E is incremented only once, and the next H proceeds normally. |
| V54.R03 | In the current authorization round, r=0 and r>0 represent reliable legal deliverables, objectively illegal actions, or normal services after restart, which can be attributed to NO_REVEAL; additionally, the late submission of materials from the previous round conflicts with genuine records. | The current round's ruling and actual Notice are restored. No automatic pardon, new windows, or a return of r>0 to 0 will occur. The bytes/objective evidence from the previous round are reused according to the current round's rules. Real conflicts are stopped safely. The legal branch submits the original due result. Only one occurrence of funds/Jail/Slash is allowed. The next H continues according to the actual subsequent state. |
| V54.R04 | The original candidate bytes can be fully recovered, but the original recipient decision cannot be reliably restored; the cache was verified before r=1 started | Keep the original `CompleteReceivedAt` unchanged. Record the complete original available facts in a new valid window; do not force retransmission or re-acquisition of candidates. It must not be finalized before `WindowStart`, followed by `NORMAL` and the next `H`. |
| V54.R05 | r=1 indicates sufficient lead time, normal service throughout the window with the receipt barrier closed, yet the selected Seq is still not delivered | NO_REVEAL is determined no earlier than the actual r=1 RevealDeadline, and the jailing is performed only once based on the final T_cons and the original JailDuration, without Slash/EL; another qualified Seq proceeds to the next H. |
| V54.R06 | r=1 and r=2: Repeatedly killing Validator or interrupting Relay causes the service opportunity/receipt ruling to fail to recover reliably | No penalties for missed deadlines or restarts; first restore the exact original notification, then proceed to higher rounds according to regulations; after the issue is fully resolved and the winner delivers, only the final result is installed, with H/E not increasing due to failed rounds, allowing the next H to continue |
| V54.R07 | RecoveryNotice: Before fsync, after fsync, before the request, and before and after the request, point-by-point kill is performed using a separate persistent Signer; a single column is a durable intent, but the Signer explicitly confirms that it has not been requested/not signed for the branch. | Items that are not durable and confirmed unsigned are processed according to the state machine; for durable intents, even if confirmed as not yet requested/unsigned, only the same round and the same original request are signed/restored, without skipping the intent to start a new round, altering the time, or reusing rounds. Potential signatures are first restored to the original request; after restoration, completion is carried out within the valid window or the next round is initiated per regulations and progress is made. |
| V54.R08 | Signer has signed the notice, response is lost, or the response has arrived but the WAL application is not saved, causing the process to be killed | First, recover the exact signature from the same request; even if the window expires, this round must not be rewritten. Only after verification shows no reliable decision can a higher round be signed. Since there are no conflicting notifications for the same round, production can proceed as usual. |
| V54.R09 | Notice: Durable checkout has been completed but not yet broadcasted, some paths failed to send, or the first available service arrived later than the specified lead time | Do not rely solely on the NO_REVEAL marker; retain the original notice and determine whether to resume a higher round per §2.9; complete the original responsibilities and the next H after the actual service is restored. |
| V54.R10 | Run the prior-round receipt or verification worker, CreateRecoveryNoticeIntent, and FinalizeResult concurrently. Control which write becomes durable first. | Only the branch permitted by the same SafeSigner state machine succeeds. If the new-round intent becomes durable first, the old worker cannot seal a result. If the result intent becomes durable first, the Notice is rejected. Recovery resumes the unique branch with no hidden second result. |
| V54.R11 | The formal result seal intention, before and after fsync, and before and after the result request are killed; coverage: NORMAL/NO_REVEAL/INVALID_PAYLOAD | Preserve the original complete result, BlockID, T_cons, round/Notice, Jail/CL Root when the intention exists or may have been signed; prohibit new windows, and proceed to the next H after the original result is signed/installed successfully. |
| V54.R12 | Results are signed but response is lost, application logs are delayed, no broadcast, or no installation after broadcast | Restore the original result request and signature; do not assume unsigned based on a WAL-less response; only install the original result, and late commits will not alter T_cons/Jail or selected execution inputs, allowing normal continuation in the next hour. |
| V54.R13 | Before and after persistence of CL first drop, EL first drop, joint installation records, and before and after Head release, respectively kill | Only consistent CL/EL Heads with the same CommitID are visible; no partial installation, no repeated dequeuing/payment/seizure—resume the same signing result and continue from the next H; the CL-only variant does not fabricate EL writes |
| V54.R14 | During installation, actively stops when in the "Open", "Bid in transit", "Already Selected", "Notice in transit" or "Already Signed" states; respectively drains successfully or stops without draining | LIVE→QUIESCING→STOPPED→RECOVERING→LIVE; new tasks are halted, and responsibility durability is not cleared; restart is completed via the original window/restored window/signed installation path, and Selection cannot be canceled due to shutdown. |
| V54.R15 | Upgrade during pending liability period, binary switch failure, recovery from an earlier application snapshot | Only programs that can accurately restore pending responsibilities and meet current protocol capabilities are allowed to proceed; Signer/round/submitted status will not be reverted. Signing stops when capabilities are lacking, and upon restoration, only the final result is submitted before continuing. |
| V54.R16 | Only selected Seq restarts or lose local candidates, while Validator/Relay and the original window remain functional | Seq has no authority to extend or issue notifications; it should complete normally if the original state can be restored within the original window, otherwise rely on NO_REVEAL; it must not falsely claim a Validator failure. Subsequently, other Seqs or Seqs that have been legally unlocked can proceed. |
| V54.R17 | Tamper Notice network/H/parent BlockID/AuctionID/SelectionID/ProtocolVersion/frozen parameters/signature domain/time/ReasonCode, or use new Key, Seq, and Relay signatures | All requests with incorrect domains/authorization/illegal parameters are rejected; requests with round=0 are rejected if a Notice is not provided, requests with round>0 are rejected if no Notice is present or if the round number does not match. Only valid requests can proceed after the correct Notice/original result is restored. |
| V54.R18 | Same-round same-image retransmission, same-round different-image, old-round replay, write-back of old Worker/old Peer/old Snapshot after higher rounds, dual-instance round competition | Idempotent with the original input; conflict signatures are halted per security rules; old messages cannot roll back to the current local round or reset the window. Branches without actual conflicts continue after isolating the old instance and restoring original responsibilities |
| V54.R19 | Different numbers of failure recovery rounds are generated, ultimately completing the same Selection with r=N; the maximum number of other valid inputs for single H remains unchanged | Specification Replay includes only the signed decision window and its certified reference. For a single H input, the number of failed rounds does not increase linearly. True Replay/State Proof certification for authorization and conversion does not require the existence of a previous round chain or proof of hidden high rounds. |
| V54.R20 | ACK is lost or rejected, but normal service can be reliably confirmed; in contrast, there is a real Relay failure and no confirmation of normal operation is possible | The absence of ACK does not prevent opening, nor does it alone prove NO_REVEAL; after a complete window, it can be judged according to actual receipt, while the latter must be restored or opened again in accordance with the law. Completion and continuation are achieved after all non-conflicting branches are resolved. |
| V54.R21 | There was already reliable and objective illegality prior to restoration, or legal restoration received the originally promised bound objective illegality; fabricated local missing state/verification timeout | The first two follow the original candidate and historical rules of INVALID_PAYLOAD, with a single slash per H, and do not switch candidates upon restart; the latter does not generate illegal/automatic Jail conditions. After legitimate data is restored, an accurate decision is made and the process continues. |
| V54.R22 | Recover a signed Selection with a later authorized Notice. Prepare a candidate before `WindowStart`, attempt a decision at the old deadline, at the active `RevealDeadline` and after receipt closure. Roll the clock back during verification, then restore it and restart with and without a sealed Result. | Preparation cannot seal a Result before the active start. Delivery through the deadline second is timely. Local NO_REVEAL requires reliable closure of that round. Replay requires T_cons at or after its deadline. Rollback must not reserve a new Result. Resume an unsigned duty with a healthy clock and retain the original time and commitment of any sealed Result. |

**Evidence package and eligibility criteria for each run:** Registration code/build commit, historical profile/frozen recovery parameters, initial H/E/parent root and candidate source hash, actual start/stop/kill/upgrade/rollback commands, fault injection cutover and reproduction steps; Save SafeSigner intent/request ID/exact signature details, application WAL/double-database installation progress and CommitID, records of the original notification/service and receipt barriers per round, original CompleteReceivedAt and the new availability status for the current round, Relay fault and recovery trajectory. The proof phase also saves the specification Replay bytes, true Proof/verification results and the CL/EL root after independent replay; Physical fault logs are not considered as a separate validity predicate for the Guest.

All positive branches that meet the legal recovery criteria must demonstrate: the original responsibility is solely fulfilled, the economic/status effect is correct once, the same result is idempotent installation, and normal production and joint Head releases are completed after the fault is resolved; passing cannot be determined solely by the absence of process crashes, no double signatures observed, being in SAFETY_HALT, or output being PendingEvidence. Negative cases such as real conflicts, unknown signatures, or illegal public inputs should reject unsafe progression, and only after the legal known responsibility is recovered, the corresponding positive assertion can be made. This document defines the test requirements to be executed; all scenarios where no real node fault or proof evidence has been submitted remain in the `PendingEvidence` state, and no claim is made about successful operation.

##### V55 | Attempt and Signature to Resolve Race Condition

- While the eligible set stays nonempty, tens of thousands of consecutive auctions without a valid bid leave H/E/S, funds and L1 checkpoints unchanged. Attempt IDs advance durably without reuse across restarts and snapshots.
- Close and SelectionSigning are concurrent; signatures are generated but responses are lost; the remote Signer leads the application WAL; late Bid/signature responses are injected after closing; no two active Attempts can occur; conflicting Selection or reset of responsibility is not possible. Only when there are no signed requests and no in-progress requests to complete can the retry be closed.
- Bid/Selection/Reveal deadlines are independent of P; the signature time will not be filled in if it expires. Signatures received before the deadline but late broadcast Selection should restore the original delivery/ receipt evidence, and no automatic penalties shall be imposed; A new round notification for the Selection agreement can be signed only when the current window is unreliably validable due to a shutdown/delivery path failure and meets the requirements of §2.9. Unknown signatures, illegal public input, or other conditions that do not meet the recovery requirements will continue to wait/stop, and new windows will not be treated as a general cancellation mechanism.
- When the results of the original window Worker and the recovery notification intent conflict with the production result intent, it follows the same atomic mutual exclusion rules for SafeSigner/current RecoveryRound. The selected responsibility cannot be disabled or Attempted. No new Attempt is created in the new round, and the old round cannot be rolled back; this is consistent with V54.R07–R13/R18.
- The new Attempt can update local P/N, T_open, valid T_exec, and public L1PublicationPlan, but the authenticated parent must be reused. Select the version at the new T_exec. These fields of existing Open/Selection remain unchanged

##### V56 | Effective at the native lower height matches the actual waiting period

- When H=k, DA/economic parameters or MinBond updates are legally accepted; k still uses the frozen parent value. After Commit, k+1 uses the parent’s submitted successor configuration. No false new heights are established in cases of prolonged downtime, no bids, or failure to be selected.
- The configuration in the parent state of the Validator/Sequencer is frozen before the first Open, and no Key/Beneficiary/Permission will be replaced upon H retry. OperationsVault ownership and L1 authorization sets take effect independently through their respective EVM calls.
- Verify that H+1 uses the final accepted minimum. Re-evaluate all registered members on each signed Open without changing membership. Reject funding for retired indices, even after lowering the minimum.
- The duration of Jail starts from T_cons when NO_REVEAL is determined, and is equal to T_open when access is granted; the principal duration starts from T_exec when NORMAL is accepted, and is equal to T_exec of the same NORMAL for subsequent maturing stages. H, Duration, EVM seconds, and protocol precise time must not be exchanged.

##### V57 | Unified Release Schedule and Independent Local Verification

- Each Attempt shall sign only one public L1PublicationPlan. The parent Anchor, UPDATE/INHERIT, and actual specification inputs (auxiliary History Witnesses are not signed in), as well as resource budgets, can be restored and independently verified prior to the Bid; different Sequencers shall not select conflicting public inputs.
- For different Bid proposals under the same public L1PublicationPlan, separate normal transactions and output commitments are frozen; before signing a Bid, the public materials are verified, and the historical identity is checked against the own Ethereum specification chain. The local lag strategy or divergence only determines whether to participate; it does not constitute additional consensus predicates or penalties. The complete MPT/IMT is verified only in actual normal transactions.
- Public source verification and EVM pre-execution can be performed simultaneously; Bid and other operations are all successful. The parent state, T_Exec, transaction sequence, and execution context remain fixed. Different valid candidates do not alter ExecutionBlockHash.
- UPDATE may skip intermediate blocks, but must authenticate true successors/Finality/Header/Fork; legitimate INHERIT does not alter the Anchor and is not triggered by time to halt production; signed UPDATEs cannot replace the Anchor or actual specification inputs, though the same factual History Witness is allowed for replacement, and unselected Attempt plans can only be changed after safe shutdown.
- For the verification of three types of results, the public Open is applicable. The Sequencer is not liable for any errors inherent in the public release plan itself; the authenticity of the latest UTC time must not be proven by a signature clock, signature_slot, or local records.

##### V58 | Current result authentication and non-loop submission

- The current H specification production result must be authenticated with the parent consensus state, the subsequent ConsensusStateRoot, the latest execution anchor, the result type, and T_cons. It must also be bound by a non-looping Canonical Bytes/BlockID/signature relationship. It cannot be authenticated solely based on field names, the current signature, or the final BlockID.
- When stopped at H with no next height, it is still possible to verify the Jail/Slash/funds and execution relationships of the result; there is no need to wait for subsequent blocks to supplement the current result root.
- Seal NO_REVEAL with JailUntil derived from the assigned T_cons. For NORMAL use the pre-execution output bound by the winning Bid or the Validator build. Signing, independent verification, atomic commit, historical replay and proof verification must agree. Preserve the sealed time and state root.
- Execution Genesis and every subsequent NORMAL use zero mixHash. Replay and proof verification enforce this rule independently of the parent BlockID.
- A bidless auction cannot commit. With no eligible member, verify a Validator NORMAL without a Bid. In both production paths validate joint atomic installation locally. Power loss and duplicate commits must leave a single consistent result, account state and execution root.

##### V59 | Validator to Key Migration and Normal Rotation

- Migration of the same key instance must demonstrate that the old Signer is isolated, and restore the irreversible WAL, production result signing intent, all in-transit/signed originals, atomic commit records, and pending Selections; the inability to see the old node does not equate to proof of no signing.
- Planned rotation accepts the complete B configuration at H100. The old A key signs H100, and B signs H101 after verifying the committed H100. No extra handover signature is required. The key is fixed for the current H. Neither another Attempt at the same H nor wall-clock time can change it. Historical earnings belong to the Beneficiary at the time they were earned.
- Wait if parent history is missing. When migrating with the same Key, recover the old signing obligations, potential signatures, and complete installation records, and isolate the old instance. Halt on a real conflict. Production may stop permanently if contact is lost permanently and there is no valid recovery path.
- Retain valid committed results. Recover sealed results, unknown in-flight signing requests, and signed results from the same preimage. A missing local record cannot prove that no signature exists. Reselecting a winner, changing the preimage, clearing signing records, and skipping H are prohibited.
- With the same Key, during migration, the RecoveryRound/Notice intent/signature and current window remain unchanged; the old instance cannot sign again. The new Key does not obtain the RecoveryNotice permission of the old H due to the expiration of the wall clock. For planning stops, upgrades, and rollbacks, follow §2.9.5; unresolved Hs should be completed according to the original rules. After verifying a true recovery via Joint V54.R14–R18, the next H will continue.

#### D.10 L1/L2 Contract Identity, Physical Deployment, and Upgrade

##### V60 | Dual-chain Deployment Matrix, Pre-deployment Slots, and Historical Upgrades

For the current Hub, verify the deployed runtime, layout, permissions, queue, funding and recovery against the registered rules. [M3.12a](../../plans/m3.md#l2-predeploy-upgrade-mechanism) and [M5.2.8a](../../plans/m5.md#l2-predeploy-replay-mechanism) test ordered replacement and historical replay with development runtimes. The first approved replacement must independently satisfy the cross-version requirements below with actual history under [M3.12b](../../plans/m3.md#first-l2-predeploy-hard-fork) and [M5.2.8b](../../plans/m5.md#cross-version-l2-predeploy-replay).

- Ethereum L1, per §1.7.7, separately authenticates the Settlement/Historical Verifier, Finality verification entry point, unique SourceLogOutbox, genuine Escrow, public Dispatcher, mapping and Generic Factory, as well as the Owner for each actual business contract, independent upgrade authority, and two separate sets of operation authorization for Settlement; any error chain domain, error code, address reuse, arbitrarily set root, or ineffective proxy implementation is rejected.
- Verify every predeploy from the [address matrix](../contracts/deployment.md#sc-19) and installed runtime, ownership, supply, nonce, balance and proof-bearing slot. Include the conditional Legacy controller and independent immutable helpers.
- Genesis NativeReserve: Real and legal funds; Release/Lock: Initially disabled; METIS: Sufficient initial reserves, fixed issuance, and independent acceptance per §6.1.2 cross-chain settlement. The bridge activation verification includes specific BootstrapProof, target recipient preparations, and applicable access controls; it cannot rely on Reserve self-authorization.
- Install the nonzero L2OperationsVault owner with no nomination. Verify separate Registry, Outbox and Dispatcher owners and the L1 vault. Cancel, replace and accept nominations. Forbid renunciation of business roles.
- For P0/P1/P2 upgrades, verification follows §1.7.6, §5.6, and the special SC01/16 for smart contracts: - For L2 fixed Predeploy without a proxy or regular upgrade entry, only the actual ordered transition during a hard fork is approved. - For L1, the independent external upgrade Owner with the Transparent Proxy controls ProxyAdmin; actual control capabilities and trust boundaries must be registered, and regular business Owners have no upgrade permissions. - Verification includes CodeHash/Layout, the original Schema/byte size/stable sequence number of the pending Hub, all permissions and cumulative claims of both Registers, historical funds, Caller, RootIdentity, consumption, Claim/refund paid preservation; verification also covers multiple maturity-based upgrades, unselected rollbacks, and previous errors. - The external upgrade Owner has the ability to replace any implementation; the standard Proxy is not described as rejecting all malicious implementations via cryptography. - The release process rejects unapproved implementations. - P2 cannot obtain funds or Hub rights through core co-location upgrades.

##### V61 | The minimal implementation of NativeTransfer and double-chain payments

- According to the locked EIP-7997 specification as defined in §6.6.5, the Factory address/nonce/runtime, Salt, complete initCode without a Constructor, and Runtime CodeHash must pass acceptance tests for deployment on both chains. Any changes to the standard version require differential testing, and the Factory bytes must not be silently replaced. Before the first payment, NativeTransfer must have been deployed in a previous transaction or during Genesis, and neither `0x42` nor Proxy should be used.
- Use only `forward(address payable recipient) public payable { selfdestruct(recipient); }`. The helper has no Owner, address recycling, sweep, or balance-equality check. A public call can transfer only the helper's entire balance at that moment. It cannot consume a bridge message, issue a refund, or create a fee claim.
- The actual Bridge and Escrow/Reserve handling endpoints verify the actual payment amount, recipient, SourceDomain, current permissions for legitimate delivery to the target or unique source refund, as well as anti-duplication status, before forwarding with the value; this covers contracts that reject ordinary CALLs, multiple legitimate payments within the same transaction, Bridge rejection of zero/own addresses, forced transfer of additional balances by third parties and any `forward`, the outermost Revert, Gas, StateRoot, and the actual balance under different Forks. The net increase for the recipient may exceed the amount of this transaction, and the Bridge measurement must not treat the excess balance as part of the Escrow/Reserve principal.
- If a future Fork changes SELFDESTRUCT semantics, first run actual differential tests and pass the upgrade gate. Per-transaction `CREATE + SELFDESTRUCT` must not be silently reintroduced, and NativeTransfer must never serve as a long-term Vault.

#### D.11 Migration of Old Chain State to New Chain – Consensus/Execution Validation (Only for `legacy-migrate`)

- Reconcile each original ERC20 pair with the frozen inventory and both Registry storage roots. Include zero supply, pending approvals and an empty approval root. Reject a standard registration for any such underlying before and after admission. Reject an apparently valid single-direction approval and any replacement token, including after a protected upgrade.
- Exercise deposit, withdrawal and cancellation refunds on the original contracts. With two original tokens for one underlying, reconcile each supply and the shared custody. Close a generation only with a distinct Enabled path for the same token and direction. Verify pause, recovery, old transfers in flight and the successor in both directions.

##### V62 | Compliance Period and Contract Status Compatibility Fix

- When the old chain is still operational, officially announce `MigrationNoticeTime/Height` and `GraceDeadline`, and terminate the shared balance semantics for native/ERC20 contracts. Check the usage in dApps, wallets, proxies, AMMs, lending services, and protected system addresses. During the grace period, developers are allowed to independently upgrade dApp contracts and conduct differential testing on the **still-running old chain**. For **old contracts inherited in the final state that require code/Storage/permission modifications per the new protocol**, such work must be completed via approved `l2state` conversion before the new chain goes live, and cannot rely on transactions or patches after the new chain is launched.
- For the Old Bridge, StopNew, liquidation, and historical debt processing are not included in this test definition. Their implementation evidence is based on the independent Old Bridge project acceptance, and V62 cannot replace them.

##### V63 | `.l2state` ,dual roots and Genesis height/time

- The source final `sourceHeight/sourceBlockHash/sourceStateRoot` and `.l2state` `Summary.FinalStateRoot` must be authenticated separately; Footer/EOF/Verify/Result, hashed `StorageEntry.Key`, account/code/Storage/nonce/balance, path/hash—both cold restarts and second-level reconstruction must pass the forward and reverse vectors.
- The final conversion stage of the same pinned `l2state` must execute and reproducibly apply each authorized change from `L2StateFinalRoot → TargetExecutionGenesisRoot`. The final StateRoot and per-account Manifest must reflect the new protocol's required system contracts and disabled placeholders, approved Code, Storage, Nonce, and Balance changes to inherited contracts, cleanup of historical system storage such as EIP-2935, and the Consensus fund deductions. Reject `0x42` collisions, unauthorized overwrites, modifications deferred to first node startup, incorrect roots, or missing conversions.
- New H=S=0, execute E=G=sourceHeight, first NORMAL E=G+1; consensus-specific blocks do not increase E; `TargetGenesisTimestamp >= SourceFinalExecutionTimestamp` and the first NORMAL `T_exec > TargetGenesisTimestamp`. The old last block can only be an offline SourceRef and cannot serve as a new parent block. `NonZeroExecutionGenesisBootstrap` must use an actual customized geth to verify the E=G Header/StateRoot/canonical starting point, the parent Hash of the first NORMAL block, Fork activation, and cold start/restart/snapshot recovery for Full/Archive along with path/hash; it is forbidden to incorrectly set a non-zero Genesis as height 0 or to fill in gaps using old history.
- Genesis at any height and the first NORMAL require zero mixHash. Reject copied legacy fields and new Genesis self-references. The existence or absence of consensus-specific blocks prior to this does not alter the zero requirement.

##### V64 | Consensus/Execution State Funds and Native-Only Conservation

- All native free EVM balances, target Consensus Bond/RewardPool, parent payout bindings, and account-level actual deductions in the new Genesis must match precisely; `EVMOwnedNativeWei + 10^9 * ConsensusCustodyGwei` adheres to the conservation of certified source supply and approved changes, and the Wei tail cannot be truncated.
- Verify the conversion from the old native/ERC20 dual-type system to a native-only system, ensuring that the supply is not duplicated when handling independent Wrapped or other assets; the rights of the old Validator must not be transferred to the new Validator without authorization.
- This test **does not prove the debt, reserves, or cross-chain liquidation paths of the old bridge**. The funds involved in the old bridge cannot be automatically recognized as available for use in the new chain protocol through State migration acceptance, and further verification is required. The new METIS Reserve cannot be counted as part of the already migrated native supply or the support provided by the old bridge; the asset remains Disabled without a legal and sufficient source of funds.

##### V65 | Normal transactions and authorized signatures that retain ChainID

- While retaining the old EVM ChainID, for standard transactions that are not executed or may be re-broadcast, account Nonce, EIP-155/2930/1559/7702, EIP-712/permit, and contract wallet signatures, a formal review is conducted under the target Genesis/first NORMAL State. These are classified item by item as follows: (1) Still executable and can affect assets or privileges; (2) Still executable but proven to have no corresponding security impact; (3) Invalidated/denied. For items in category (1), there must be executable measures to protect, revoke, or lock down permissions. Specific residual risks that cannot be completely eliminated must be approved and accepted by the authorized entity based on the scope of impact. **The PreCutover cannot be passed by simply issuing a general announcement or vague disclosure.** If the protection/legal risk cannot be proven accepted, the formal Genesis is blocked.
- The new consensus mechanism, `chainDomain`, does not modify the validity of standard EVM transaction signatures. Old blocks/receipts will not be transferred to the new executor, nor will they be isolated in the new bridge format as an alternative evidence for this test.

##### V66 | Complete isolation of old execution history and new system address

- New chain: `eth_getBlock*`, Tx/Receipt/Logs/Trace, and RPC index only cover new Genesis and subsequent versions; `E<G` does not exist on this chain; `E=G` refers to new Genesis. `BLOCKHASH` and EIP-2935 do not return old hashes, and old event/historical state queries are not retrieved from this chain’s RPC to restore the old archive.
- For the EIP-2935 historical hash system Storage, as well as other active system addresses with historical execution headers/Beacon root caches, `l2state` must perform approved reset or independent initial state proofs per address/key. The old value is not readable before the first NORMAL. The standard parent execution block hash for the first NORMAL must be written using the **BlockHash of the new Genesis** (i.e., the Hash of the parent execution block of this NORMAL), not the ParentHash of the new Genesis itself. Standards operations related to the parent consensus root follow the actual parent consensus BlockID mapping in §1.2. `BLOCKHASH(G)` points to the new Genesis within the valid query window, while `BLOCKHASH(E<G)` and the old height within the circular history window must not reveal the old hash; Ring collisions, old empty accounts/CodeHash, and multiple cold restarts all require a negative vector.
- The pre-deployment accounts in the old State that conflict with the new system address, code, Storage, and permissions must be added to the `l2state` inspection conversion list. Accounts related to legacy bridges should only be reviewed under the `LegacyStateDispositionRef` of the independent plan (where StateDelta has been approved or there is a clear, audited non-changeship conclusion), and the actual target code/Storage/permissions identity must be verified, without adhering to the legacy bridge message/consumption/clearing semantics defined in V66. No release approval will be granted unless this conclusion is met or the target state matches the conclusion.

##### V67 | New Genesis release, true NORMAL and recovery

- `G-H.PreCutover` Audit target: The sole source of Genesis, State; `l2state` Actual implementation: All deployments and dual roots/final products of changes to the old State; `LegacyStateDispositionRef` Consensus/Execution conversion; Time/Identity/Code and funding plans; Non-zero Genesis geth import and read-only startup rejection exercises; If not passed, the new Genesis for the migration mode cannot be officially released.
- After release, every new chain launch requires verification of the unchanged Genesis, migration Manifest, non-zero height canonical starting point, and relevant historical account proofs. The first full check includes Genesis CodeHash, Storage, nonce, balance, permissions, and status root. Subsequent restarts follow the authenticated normal execution and version upgrade checks, and the current account cannot be forced to equal the Genesis balance or Storage. Any discrepancies will result in failure before Signer, P2P production, and external RPC are enabled. No automatic deployment, cleanup of old Storage, or first NORMAL repair is possible. After verification, testing restarts, Signer WAL conflicts, H/E/ParentBeaconRoot/PREVRANDAO, NORMAL directly after Genesis or NORMAL after continuous consensus-specific blocks, RPC/historical breakpoints, recovery atomicity, and the full proof of new `Accepted-finalized` are required, passing `G-H.PostCutover`; the old Block/Tx/Receipt has no runtime dependencies.
- At least one new chain must be truly NORMAL in terms of DA/complete ZK/Accepted-finalized, and still adhere to the general bootstrap-first premise of §5.5.3 for New Bridge. The switchover and liquidation of the old bridge are subject to independent plan acceptance, and are not recognized as completed by V67.

#### D.12 Native SSZ, Binary SMT, and State Indexing

##### V68 | SSZ Canonical Bytes,Object Root and Signature Domain

- The standard SSZ SHA-256 Merkleization matches the standard library vector; the Keccak-256 outer layers—BlockID/SignDigest/independent object ID—are consistent with the vector in §9.3.1. SHA3-256, incorrect algorithms, mixed use of root/summary, and error domains/encodings are rejected.

- For legitimate objects of the three types of NativeBlock—AuctionOpen/Bid/Selection/RecoveryNotice—appropriate stable `serialize`/`hash_tree_root`/BodyRoot/HeaderRoot/ObjectID/SignDigest values are generated, ensuring identical byte outputs across implementations; however, different field orders, dynamic length limits, unknown historical schemas, incorrect Domain values, or network instances/Forks are not mutually compatible.
- RecoveryNotice: Verify the independent signing domain, exact authorization and monotonic live round in the live golden vectors. The ResultBody vector checks both evidence selectors and the signed window commitment independently.
- The current BlockID/ValidatorSignature does not carry back the original commitments of the Header/Body; the Genesis network instance freezes its initial Key prior to SMT, and `ParentBeaconRoot` refers to the previous consensus BlockID, without using the most recently computed Hash as a substitute.
- The signature attribution and registration predicate for INVALID_PAYLOAD must be closed; retain necessary illegal inner bytes, and the authenticated descriptor is sufficient to prove a hard timeout, with only this bounded evidence retained. Punishment with unselected or mismatched bytes is not allowed, nor should the original erroneous text be reencoded.

##### V69 | Keccak-256 Binary SMT Roots, Empty Trees, and Formal Proofs

- A single global 256-layer SMT Namespace/KeyIdentity/fine-grained SSZ Value, domain isolation StateKey/Leaf/Node, `Empty[0..256]`, presence/absence, the difference between zero value and non-existence is defined by an independent implementation with the same Root; clearly, the ValueRoot is a standard SSZ SHA-256 root, while Key/Leaf/Node/Empty use Keccak-256; reject incorrect hash algorithms, different path ordering, key types, Schema/Version/network instances, and mixed SSZ/Keccak IMT nodes.
- The single-leaf bitmap only encodes non-default sibling elements, with the same length and bit-length as the parent element. Reductions are applied to redundant empty nodes, additional auxiliary nodes, duplicate Keys, bad value bytes, erroneous Root values, and abnormal paths. The Helper position and ordering in Batch Multiproof are unique, allowing multiple local business writes but ensuring that the final Batch Root remains identical to the individual specifications.
- All structured deletions, zero nodes, empty trees, historically activated roots, state transitions before and after upgrades, and states that can be reconstructed after pruning all have golden vectors.

##### V70 | Principal Min-Heap, Common FIFO, and Bounded Prefix

- After all insertions, minimum pop, and node swaps, the Min-Heap maintains the `(matureAt, acceptanceSequence)` specification order. Each node is authenticated with a unique WithdrawalRecord, and the uncollected/collected states are mutually exclusive. An empty heap, different sequence numbers with the same maturity time, parent maturity prefixes, single/batch budget truncation, long-time absence of blocks, and the presence of NO_REVEAL/INVALID_PAYLOAD do not produce illegal maturity/collection scenarios.
- The new system is currently waiting for the principal to be added to the queue according to the specific rules of this section. A zero principal wait condition allows it to be directly placed in the FIFO position for consumption without being included in the same payment block. The queue only selects the longest valid consecutive payment prefix from the parent `head/tail`, and the Withdrawal Index is specifically allocated for the actual EIP-4895 payment.
- Reject modifications to Heap Root/queue head, out-of-order queue nodes, skipping processable payments, Head/Tail wrapping, duplicate requests after paid items are deleted/duplicate AddBalance, as well as re-queuing or re-paying after recovery.

##### V71 | Native configuration, accounting accumulation, and identity freezing

- Freeze the current configuration at the authenticated parent and validate grouped updates sequentially during NORMAL. The final accepted values take effect at H+1. Consensus-only results inherit configuration. Opening and retrying create no intermediate root.
- Check Key, Beneficiary, Nomination, Permission and Owner separately from Bond and BidBalance. Authenticate Hub authorization at enqueue, the nominated request sequence and the frozen principal recipient. Verify all registered indices.
- Measure the cost of fully opening the authenticated registered list and all 64 member records. Include members without permission. Report execution-specific historical openings and actual writes separately from the read-only auction.
- The cumulative strict compliance of incremental authentication matches each category, such as Bond/Reward/Slash, deposits, and payments, as well as the actual EVM SubBalance/AddBalance. There is no second authoritative payment fund available. Overflowing values, repeated increases or decreases, insufficient budgets, and mismatches in parent beneficiary identities must be rejected.

##### V72 | Current Status: Root, ZK, Persistence, and Historical Upgrades

- Pebble v2 physical nodes' sharing/compaction/GC, snapshots/archive must not alter SSZ/SMT Root, status index or historical Proof; CL/EL `CommitID` and dual roots, Signer cannot roll back signing responsibility records and recoverable Witnesses maintain the same authentication history after a real power outage
- Authenticate the parent, complete SSZ preimage, signed Open, final T_cons, CL root and BlockID for each outcome. NORMAL also commits an execution anchor. NO_REVEAL uses checked addition of positive parent JailSeconds to T_cons, while INVALID_PAYLOAD updates Slash and restriction. Both inherit the parent execution anchor and native configuration.
- Simulate phased power outages, incomplete signatures, COW node submissions/GC/importing Snapshots, cross-domain balance operations and recovery; errors such as incorrect Root corresponding to signed results, partial index writes, inability to rebuild old Roots, loss of paid status, or conflicts during signing with the same H must not occur.
- Complete ZK/Settlement includes true verification of the Root, specification Batch Witness, business index operations, and subsequent Root; worst-case Keccak-256 state batch updates, standard SSZ ValueRoot, and complete combination proof throughput. For the verified state structure changes of the active protocol in the future, verify the continuity of the true state, the relationship between the preceding and subsequent Roots, the approval process, and the effective boundary according to §5.6, without reinterpreting old claims according to new rules; the current hash baseline is implemented directly from the independent Genesis, without additional hash switching or migration acceptance.

### D.13 Cross-module Joint Inspection

For the Executor project, EX01–EX16 remains in the separate specification §15, T25. This section applies to bridge/historical/resources use cases, as well as DA/ZK and P2P joint acceptance processes. The V number, main specification protocol predicates, and core bootstrap-first approach remain unchanged.

| Acceptance Topic | Executable Scenarios and Expectations | Associated Use Cases |
| --- | --- | --- |
| Parent eligibility | Exercise a minimum increase and decrease over a complete registry including a denied member. Verify all three outcomes from the same parent, including signed retries at Jail expiry. Separate temporary disqualification from explicit exit and check rejection of retired top-ups. Record witness and proof costs at maximum joint load. | V02/V09/V56/V71; P2P V91 |
| Valid Premiums and Open Selection | Multiple price increases/decreases/conflicts at the same price/illegal price increases and parity across Seqs; the complete order of deliveries is opposite to the order completed by the Worker; Only the most significant item per Seq is retained. Once all timely receipts have been checked, verify the [weighted comparison](consensus.md#22-public-bid-selection-and-verifiability) with a lower-priced winner, equal scores, equal amounts and a final index tie-break. Increase the price to fully redo the complete CL/EL pre-execution and direct payout, and verify that independent replay authenticates the selected bid and reproduces the execution result. | V04/V03/V11/V43/V55; P2P V86; DA §17 (DZ01/DZ04/DZ07/DZ12) |
| Resume operation after shutdown like Selection | Actual kill/Signer/dual databases/Relay failures, short restarts/cross deadlines/repeated failures, active stop/upgrade/rollback, old Worker and notification/result signing cut-off point; the original reliable decision is retained, and legal recovery only changes the authorization window. After the failure is resolved, the only result is idempotent installation, the correct number of times yields economic benefits, and the next H continues normally; for Replay, only the final Notice is required. | V54.R01–R22/V53/V55/V59; P2P V87; DA §17 (DZ04/DZ10/DZ11/DZ13) |
| Candidate Economic Closure | On one parent and Open, independently execute two bids with one transaction list. Only the winner settles. Compare the selected execution hash, post-bid request outcome, exact direct payouts and custody. Reject substituted beneficiaries or dependence on later signing time. | V03/V11/V35/V43/V58 |
| Bridge Context and Rollback | First, wait legally; then perform a real Generic REVERT, followed by success. There are only two new states with charges, and the context is cleaned up. Subsequently, protocol errors or insufficient external resources are triggered, causing a rollback of all affected batches. No new caches, Caller, consumption, fees, or locks remain. Reentrancy is rejected across entry points or across Callers. | V21/V22/V45/V47/V48/V51 |
| Source Failure Category | Legal INHERIT must retain the original Markdown structure, link targets, code within backticks, protocol identifiers, and numbers. Signed UPDATE Anchors are not replaced with actual specification inputs; genuine errors result in rejection of subsequent/public L1PublicationPlan errors without assigning fault to the Sequencer, and finalization is halted in case of genuine signing/conflicts; the absence of MPT/IMT in actual operations does not affect regular block generation not included in that transaction. | V20/V41/V44/V50/V57/V76 |
| Activation Dependencies | Even after core reaches Accepted-finalized, keep the corresponding bridge direction or asset Disabled until it passes the bridge audit and every applicable gate. Prepare destination reception before enabling source sending. Joint bridge tests must work before production activation. Legacy gates apply only to legacy migration. | V16/V18/V26/V60–V67 (Migration items are only applicable for legacy systems) |
| State authority and interface consistency | PendingBond does not overlap with ReservedUnpaidBondPrincipal; there are no write bypasses due to CL parent/subsequent configurations, real OperationsVault/Owner/fee rates, Hub queues, unique L1Anchor/L1Origin, CommitID, and FinalityTracker delegation. | V12/V24/V52/V70–V72/V74/V75/V80 |
| Native Rotation and Historical Authorization | Last valid successor value in the group, H+1 new Key; Backlog of Hub Owner transfer is not revocable; Old acceptance is rejected after N native parent nominations are canceled/replaced, and after acceptance, the old Owner will no longer grant permissions, with the new Owner starting next H; current payout goes to the parent beneficiary. | V13/V35/V56/V59/V71/V74 |
| EL Instant Access and Fund Isolation | Same block/same transaction rotation, source fee receipt identities, current business restrictions per message, callbacks and outer rollback; two-stage Owner, true withdrawal/public injection by Treasury, source rate version and send/close mutual exclusivity; Registry core lead. | V10/V21/V23/V31/V37/V60/V75 |
| Official Release and Settlement | A releases the actual Blob. After A removes the permission, B or C can call acceptRange, which requires atomic verification of Proof and acceptance of the Range. The actual Publication remains valid; if there is no permission/the parent anchor does not match/duplicate rejection occurs, the State Proof is independent of the submitter. When the currently Accepted state is not finalized, valid acceptances are not blocked, but they cannot be used in services that depend on finalization. In this case, State/History requires necessary registration/routing/factual evidence rejection for acceptRange. T21 fault recovery cannot exempt this check due to the exclusive dependency boundary of Executor. | V17/V18/V73/V81; DA DZ08/DZ09/DZ13 |
| Historical messages and shutdown | Eliminate uncached old Anchors, fully validate old sealed roots using the current state’s MPT, and close the last epoch of the instance; normal suspension does not revoke reception preparation, while mapping retirement does not block other message Appends; changes to K, SourceDomain, or message/compromise semantics within the same instance result in rejection, with new instances counting independently; legitimate WAITING states can retain root caching, and business rollbacks revoke any newly added cache. | V23/V46/V50/V52/V77/V78 |
| Funding and Independent Assets Access | METIS is the authority for the issuance and upgrade of authentic equal amounts of reserves or cross-chain repayments. Any lack of compliance will only block METIS; fabricated funds are prohibited. In accordance with §6.1.2, the full redemption rights, outstanding principal, and refund responsibilities under the EVM/CL outside the Reserve must be verified. No reuse of old bridges or duplicate billing is allowed. Standard delivery, irreversible refunds, and source-paid atomicity are mutually exclusive. | V23/V48/V64/V79; EX14 |
| Independent recovery of external indexes | A reorg withdraws affected Safe or Accepted observations. Rebuild the index without changing CommitID, dual roots or signer commitments. Match tags to exact installed identities according to §8.2.2 and halt on authenticated finality conflict. | V24/V80; DA DZ10/DZ11; P2P V88 |

### D.14 Special Inspection for Source, Roles, Settlement, and Activation

##### V73 | L1 Two independent operation authorization sets and historical release authorizations

- Formal L1Settlement: The same Owner maintains authorizedDAPublishers and authorizedProvers separately. There is a two-stage handover process, with no separate DAAdmin or ProverAdmin roles. Both publication methods require DA publishing rights. `acceptRange` requires formal Prover rights. These two rights do not imply each other. Atomically accept a complete ordered range with authenticated publications, Guest KZG verification, a registered checkpoint and the approved aggregate proof. The Registry registration entry is public, but no new Accepted state is created.
- Revoking the publishing rights of A does not cancel the historical, legitimate, and legal Publication; if A later refuses to publish, another current DA publisher can continue publishing, while B/C can still use this historical registration. Revoking one capability does not affect another; DA ownership changes and Prover adjustments do not automatically sync with the changes to the L1 set. When the publishing rights are unavailable, it only blocks new formal releases; when the Settlement rights are unavailable, it only blocks the corresponding submission/acceptance, but neither will block the legal L2 blocks.
- Any Blob transaction is not automatically considered an official release; it requires binding to real carriers/Manifests/complete coverage/KZG/Accumulators. Duplicate and competitive DA releases are allowed. Errors such as mismatched parent anchors for concurrent submissions, unauthorized calls, incorrect Verifier, or program mismatches will result in rejection. Any Proof Generator can generate or verify proofs, with formal submissions requiring independent authentication. State Proof is not bound to future submitters, authorized set versions, or proof generators; real programs, verification keys and rules must be authenticated.
- Both publication methods and `acceptRange` share the same L1Settlement. Each checks its authorization collection against `msg.sender`. Unauthorized wrappers are rejected, while explicitly authorized contracts invoke in their own identity. The Owner cannot bypass or modify historical records. The P0 checks cover all three entry points, official registrations, and atomic acceptance. General Settlement business management only allows separate updates to both collections (the transfer of ownership follows §5.1). The initial authorization of both collections, the same Owner, and the same code location are verified according to the Deployment Manifest. General list modifications cannot alter the authentication mechanism. Historical Publication/Accepted and registration authorizations remain verifiable. The independent versioned Verifier and the public Registry verification interface maintain their respective verification responsibilities.
- Effective Publication and complete State Proof can form an unfinalized Accepted; without the required historical L1 authority, rejection is required. Without a final proof of the Accepted, no payments or BootstrapProof can be established.
- DA Submitter/Proof Calculator/L1 Authorized Prover can be deployed independently; off-chain authentication only protects service resources and does not grant on-chain authority or proof validity. Unpublished Prepared Batch can be proven in advance; acceptance is only granted when the current complete official Publication, accurate parent anchor, History registration/routing, and Proof are all satisfied.

##### V74 | The native next H activation and normal rotation

- H100 accepts multiple valid Validator or native configuration request sequences. The last valid subsequent value is provided to H101; the old Key/Beneficiary/parameters of H100 are frozen. The new Key of H101 must verify the H100 submission; if no candidate is selected or retrying is performed, there are no formal changes.
- Rejecting illegal joint constraints, lack of a valid Validator, old Key, native same-H self-issuance (including new entities created with their temporary Owner for management/principal application), old nomination sequence/acceptance after cancellation replacement and new nomination acceptance for this H; after acceptance, the old Owner cannot continue the current batch of management/principal, and the new Owner is authorized from the next H. Allow zero qualified Seq; discipline/irreversible withdrawal is not covered, and historical gains remain with the original Beneficiary.
- Authenticate all three outcomes from the same parent registry and configuration. An unsuccessful unsigned Attempt leaves the parent root intact. A successor needs the complete authenticated predecessor before signing. Preserve signing obligations and wait during disconnection.

##### V75 | L1Origin Conditions for Write Access and EL Independent Role Authorization

- L1Origin compares with the general Anchor projection; only one protection setter change is preserved, with zero calls/zero SSTORE; the consensus-specific block does not include EL. The OperationsVault Genesis states and actual permissions are updated in the same order as ordinary EVM calls; L2OperationsVault is the core of DA/core bootstrap, and does not rely on bridge activities. The bridge starts Disabled.
- Each Vault has a nonzero owner, nomination, replacement, cancellation and acceptance. Reject renunciation and unauthorized takeover. An executor, publisher or previous owner gains no withdrawal privilege through its role.
- Verify the current and pending owners of both operating vaults, source pricing and route permissions independently of the executor and funds. The nominee has no powers until acceptance.
- Exercise independent operations in one block and changes of owner, pause and rates within callbacks. An accepted send uses its original fee snapshot. Subsequent calls see the new values.
- Verify the initial code, owners and independent permissions of the two Vaults and L1 roles. Proof configuration changes never confer a business permission. An address holding several roles must satisfy each permission separately.

##### V76 | Unified Anchor and Replaceable Historical Authentication Witness

- INHERIT is infinite, earlier real finalized successors, anchor points, historical cost derivation; incorrect successors, regressions, different Hash values for the same height, error domains/Headers/Forks, forgery, or only RPC/Sync Committee consistent materials rejected.
- Open commitment requires precise UPDATE Anchor and actual specification input; the valid History Witness can be replaced, and replacing Anchor/specification input is rejected; it can be independently verified before a Bid, and real conflicts are resolved. When the public input itself is illegal, NO_REVEAL or INVALID_PAYLOAD penalty results cannot be generated; the verification of three types of results applies to Open, and only NORMAL releases a new Anchor; respectively, illegal public Open and the selected candidate being illegal form positive and negative examples. The former rejects any penalty result, while the latter imposes penalties only when a legal Open and an objective causal predicate hold. It is not allowed to claim that the signed clock independently proves the true UTC or historical latestness.

##### V77 | Historical Identity, Caching, and Instance Shutdown

- K=4, full tree, globalCount=4, consistent with the RootIdentity of Epoch 0 with subsequent sealed state, globalCount=5/100; the root corresponds to RootGlobalCount=4, and any latest count at the time of non-acceptance cannot impersonate the sealed count. Different domains/instances/K/Codec/Epoch/Counts are not allowed to be used interchangeably.
- Reject in-place changes to K, SourceDomain, or message/commit semantics within the same instance; the independent count of the new instance must not reuse the nonce/Epoch of the old instance, and the old messages remain subject to the original historical identity verification.
- True and complete history: MPT, proxy address/runtime CodeHash, layout verification; unauthenticated proxies are rejected. After initial authentication, the root cannot be changed and is permanently cached. The cache reflects the current permissions/status/presence/consumption/changeable decommissioning/unpaid status.
- For the first authentication from both directions, cache submission during valid WAITING/state return, cache hit without subsequent duplicate historical evidence, fake caching, proof of illegal full batch members, and the outermost rollback must pass acceptance checks; no new valid state occurs, so no additional consumption or fees are incurred.
- K_origin: Evicted and without cache, old messages are sealed based on the current available authentication status/current Epoch; the instance is permanently shut down, retaining the last unoccupied or full state without rollover of root and count, and no append is created. Upgrades/replacements must not make the old valid messages unproven; historical query scope follows §6.10.3.

##### V78 | BootstrapProof and Bidirectional Receiving Preparation

- Once per network, operators verify a native Accepted-finalized record binding the network, Settlement, range and both post-state anchors with cumulative E greater than Genesis E. A later consensus-only range can inherit the required execution height. Reject pure Genesis execution history.
- Verify target reception before enabling each source direction, instance and mapping version. Ethereum reads the exact record from Settlement. Metis checks historical Settlement and preparation under an Applied L1Origin. Neither direction needs an already operating bridge. Repeat preparation for a new mapping without repeating network launch.
- The normal Pause/Resume operation does not revoke irreversible preparation facts, nor does it generate refunds or impose obligations to pause synchronization per message; it permanently freezes the exclusive nonce for a specific mapping direction, while other messages continue to be appended. Historical records remain valid after upgrade/ring eviction, and the new mapping version is re-accepted.
- Mixing different functions/mapping versions in the same batch; qualified retirement and independent refunds are still allowed even when regular delivery is suspended. Versions without reception preparation shall not be executed for the first time, and permanently closed versions shall not have their recovery and resending prepared via proof.

##### V79 | METIS Fixed Release, Real Reserves, and Cross-chain Settlement Independent Access

- The official guidelines for the issuance and upgrade of the actual L1 METIS Token strictly prohibit the addition of the 'Mint' function. No resale quotas are generated for 'Burn'. The proof code, permissions, and upgrade paths must remain unobstructed, and source code declarations or balance checks cannot replace these requirements.
- Real Initial Reserve equally supports authentication totalSupply, audit Genesis or subsequent audited activation funding sources and native supply conservation. Additionally, according to §6.1.2, when verification shows no pending transactions, it is `B0 >= U0`; when responsibilities exist, it is `B >= U + P_EM + P_ME`. `U` must cover all rights and interests such as EVM balances and CL principal/returns that can be redeemed outside Reserve. `B` excludes funds that still bear responsibilities of previous bridges or other domains; legacy funds are automatically generated as reserves without inheriting supply.
- Settlement includes cases where the amount of Reserve equals the totalSupply, but there are `B < U` issues, unclaimed/underdeveloped equity or unallocated RewardPool/treasuries that remain unsettled, the old bridge supports reuse, miscombinations at different chain points, unaccounted principal in certain directions during transit, debt reduction after cancellation but before an actual refund, and METIS fees repeatedly recorded as liabilities. The lack of legal funding and the inability to verify the authority to pay or issue funds only blocks METIS, while core and independent assets can still operate.
- Real Reserve/Escrow Lock/Release/Unlock – Minimum unit: 1:1; if insufficient, no delivery or refund; no misrepresentation, no misappropriation of principal; normal two-stage retirement and refund are mutually exclusive; real paid ensures prevention of double payment.
- Check each of the six types of principal flow transfers on the same authentication slice for `B/U/P` changes, and cover the support funds for CL/EL migration, internal fee flow, native Burn, and the transfer of no new responsibilities; the remaining legal support amount does not grant additional usage rights. Real refund failures with pending responsibilities will be settled once upon successful retry. The evidence on T19 matches that on T25/EX14, and no additional cross-chain balance authority during operation is added.

##### V80 | FinalityTracker and Independent Recovery

- Bind Safe, Accepted and Finalized to specific L1Settlement Accepted records and exact local BlockID, CL/EL roots, execution anchor and Outbox. Report observed records beyond local installation separately. Verify that missing Blob access does not affect settlement tags and that offline DA replay checks complete canonical publication coverage independently.
- For unfinalized L1 reorg, index loss, lag, or independent reconstruction or synchronous authentication when Accepted exceeds local H; index reconstruction must not alter the submitted CL/EL status, CommitID, signing responsibility, or block validity. In case of a SAFETY_HALT due to a conflict between truly Accepted-finalized and authenticated history, no automatic fork or overwrite is performed.
- Verify that standard `finalized` returns the installed execution block of a specific Accepted-finalized record and that `safe` uses the installed Accepted endpoint proved under the common Ethereum Safe state root with Finalized as a lower bound. Cover Safe ahead of Finalized, absent candidates, CL-only endpoints sharing E, reorg, wrong BlockID, root or execution hash, and a record ahead of local installation.
- With a Safe Accepted anchor at E80 and an independently authenticated finalized Accepted anchor at E100, both standard tags resolve to E100. The Safe observation retains its own AcceptedID and L1 block hash.
- The index grants no payment authority. Test installation while the index lags or rebuilds. Ethereum uses its branch-local Settlement state. Native authentication remains mandatory for finality labels, permanent archival and network launch.

##### V81 | Replay DA and Complete State Proof

- The bounded evidence required for all derivable specifications of H, original illegal bytes, registered predicates, fixed Anchors of the public UPDATE, and actual specification inputs, as well as the actual ordinary transaction MPT/IMT calldata, are recovered byte by byte according to the source protocol version; the auxiliary History Witness can replace the same fact without being forced to enter Replay; the derivable output/state Witness does not repeat the DA. Rejection is applied for the absence of a preimage, incorrect facts, replaced inputs that have already been signed, or messages that have not been executed as required inputs.
- Bind each unsigned SSZ record, Segment, 254-bit carrier, Manifest, RecordHash, local accumulator and ordered Blob positions to actual Ethereum KZG commitments verified in the DA Guest. Connect DA, State, signature and History proofs for the whole range. Only its final height receives a record. Preserve competing publications, immutable records after revocation and independence from future submitters. Verify DZ01–DZ13 in the [DA and Proof Specification](../da-settlement/README.md).
- All actual CL/EL conversions are fully verified, including three types of results, native parent subsequent configurations/nominations/direct credits/bidding principal, Hub actual queue authorization and consumption, L1Origin, actual OperationsVault/Owner/fees, true MPT/IMT, normal refunds, funds and system operations; no replacement with independent caching, signed self-reporting, partial verification or mock.
- DA/ZK §7.3/§9.4 Positive/Negative combined scenarios: independent data acquisition, deduplication for same frozen semantic tasks, malicious notifications/resource quotas, historical Key rotation, conditional Proof before settlement, actual anchor mismatch with prior conditions, Verified but incomplete Publication/History, reorg or re-calculation of submitability after competitive acceptance; true valid Proof can be submitted from another authorized address. Physical Commit or no dual signature/true receipt cannot be claimed as ZK predicate.
---
## Reference standards and engineering documents

The following standards and engineering documents are used for implementation and acceptance. The actual implementation must still be based on the specific version/Commit; the links themselves do not constitute evidence for production verification.

- [Ethereum Execution Specifications](https://github.com/ethereum/execution-specs),[Ethereum Execution Spec Tests](https://github.com/ethereum/execution-spec-tests): §0.2 historical execution inheritance baseline and T04 upstream compatibility evidence; locked to the actual activated version.
- [PBTS Algorithm](https://github.com/cometbft/cometbft/blob/main/spec/consensus/proposer-based-timestamp/pbts-algorithm.md),[PBTS System Model](https://github.com/cometbft/cometbft/blob/main/spec/consensus/proposer-based-timestamp/pbts-sysmodel.md): Reference materials on the proposer assignment, real-time timeliness, and clock error model; Metis’ time validation, production result signing, recovery, state authentication, and atomic commits are defined in §2 and §8.
- [Ethereum EIP-712](https://eips.ethereum.org/EIPS/eip-712): Structured signature domain and anti-replay mechanism, native signing policy to be independently frozen.
- [Ethereum EIP-7685](https://eips.ethereum.org/EIPS/eip-7685): EL request envelope, type ordering, and requests_hash for execution Header; Metis services and phases are defined in [§3.12](execution.md#312-eip-7685-endblock-request-and-elcl-consumption).
- [Ethereum EIP-7002](https://eips.ethereum.org/EIPS/eip-7002),[EIP-7251](https://eips.ethereum.org/EIPS/eip-7251): Reuse their `0xfffffffffffffffffffffffffffffffffffffffe` system caller convention, refer to system calls/bounded queue export at the end of the block; this chain’s request types, context, permissions, and resource budget are frozen according to [§3.12.2](execution.md#3122-system-calls-and-bounded-output).
- [Ethereum EIP-4895](https://eips.ethereum.org/EIPS/eip-4895): Semantic description of the standard four-field payment for the Gwei Withdrawal role.
- [metis-l2state legacy migration reference](https://github.com/metis-devops/metis-l2state/tree/4d5fd8ae8895fe3b85b8c9591fcbcb6e3bc55ffe): Historical reference only for tools used for migration of the old chain; actual source code, Commit/CLI/reader, `Summary.FinalStateRoot`, and hashed `StorageEntry.Key` semantics must be under L03 locking and auditing.
- [Ethereum EIP-1559](https://eips.ethereum.org/EIPS/eip-1559), [EIP-2718](https://eips.ethereum.org/EIPS/eip-2718), [EIP-2930](https://eips.ethereum.org/EIPS/eip-2930), [EIP-7702](https://eips.ethereum.org/EIPS/eip-7702): EVM Transaction/Header/Fee-related standards, with specific details determined by the actual execution rules; differences related to Metis are described in §3.3; standard behaviors are inherited according to §0.2.
- [Ethereum EIP-4399](https://eips.ethereum.org/EIPS/eip-4399): PREVRANDAO opcode and standard header field semantics; zero mixHash in Metis Genesis and NORMAL, and commitment/replay rules comply with §1.2, T04, V01/V03/V58 acceptance criteria. The delegate code analysis for EIP-7702, special cases of Precompile, and cold/hot access costs follow §6.6.2, V22/V51 acceptance criteria.
- [Ethereum EIP-4844](https://eips.ethereum.org/EIPS/eip-4844),[EIP-7840](https://eips.ethereum.org/EIPS/eip-7840): Cost input for the authentication L1 Header Blob, as well as cost parameters based on historical forks; the actual Blob Packing/KZG content association and the applicability of parameters across all historical forks must be verified.
- [Ethereum JSON-RPC](https://ethereum.org/developers/docs/apis/json-rpc/),[EIP-1474](https://eips.ethereum.org/EIPS/eip-1474):Quantity hexadecimal encoding and standard query semantics; the four-field extension of Metis Receipt is defined in [§8.5](node.md#85-rpc-indexing-and-observability).
- [Ethereum EIP-4788](https://eips.ethereum.org/EIPS/eip-4788): Refer to the protected system BeginBlock writing, bounded historical identity verification, and non-trading Gas; Metis `L1Origin` is written according to the general projection conditions of the parent L1Anchor, with permissions, dedicated Gas, resources, and failure semantics as per §3.13.
- [Ethereum EIP-1186](https://eips.ethereum.org/EIPS/eip-1186): Authentication accounts and Storage values based on the trusted Execution StateRoot; Complete historical Outbox MPTs in Solidity, proxy runtimes/layouts, historical roots/counters, receipt preparation, decommissioning, and final state proofs follow §6 and §7.
- [Ethereum EIP-6780](https://eips.ethereum.org/EIPS/eip-6780), [EIP-6049](https://eips.ethereum.org/EIPS/eip-6049): Used for permanent NativeTransfer contracts to perform SELFDESTRUCT under EIP-6780, enabling repeatable, callback-free payments that transfer only the native balance while retaining the code, and addressing the risk of future changes in operation codes; future forks must re-perform differencing and proofing according to the actual activation rules.
- [Ethereum EIP-7997](https://eips.ethereum.org/EIPS/eip-7997): Standard dependency for factory deployment; Locking the specification version and actual byte verification follow §6.6.5.
- [Ethereum EIP-1153](https://eips.ethereum.org/EIPS/eip-1153),[EIP-2929](https://eips.ethereum.org/EIPS/eip-2929),[EIP-150](https://eips.ethereum.org/EIPS/eip-150): Standard transaction scope and call Gas rules; For Metis system call isolation and bridge target Gas guarantees, see §3.4 and §6.6.
- [Ethereum Light Client Sync Protocol](https://github.com/ethereum/consensus-specs/blob/master/specs/altair/light-client/sync-protocol.md): distinction between real historical finality branch, committee updates, and force-update; fund security must meet the independently certified Ethereum finality requirements outlined in this document.
- [Ethereum EIP-4788](https://eips.ethereum.org/EIPS/eip-4788),[EIP-2935](https://eips.ethereum.org/EIPS/eip-2935): Candidate infrastructure with limited historical Beacon/Execution fact certification; historical Finality certification and recoverability are subject to the rules defined in the source.
- [Ethereum EIP-7732](https://eips.ethereum.org/EIPS/eip-7732) and [Consensus Specifications](https://ethereum.github.io/consensus-specs/): Reference for Ethereum Builder/consensus separation and historical Fork/Execution finalization compatibility, used for L1 source verification.
- [Ethereum SSZ](https://ethereum.github.io/consensus-specs/ssz/simple-serialize/): The SSZ specification encoding and object Merkleization baseline for Metis native objects/Value; [Solidity ABI](https://docs.soliditylang.org/en/latest/abi-spec.html): The actual active contract interface; The native format of Ethereum still adheres to its own standards.
- [P2P Specification](../network/README.md): A standalone P2P technical specification that covers network selection, core node hiding/dedicated Relay, Wire SSZ, Zstd, historical synchronization, resource security, and special acceptance checks; for upstream repositories, standards, and evidence registration, please refer to this document.
- [go-ethereum](https://github.com/ethereum/go-ethereum) and [Execution APIs](https://ethereum.github.io/execution-apis/): Lock the corresponding version before conducting real differential testing and performing compatibility validation.
- [OP Stack Transaction Fees](https://docs.optimism.io/op-stack/transactions/fees): Reference to the compatible boundary for displaying independent L1 fees and wallet fees under signed transactions; Metis DA pricing is defined in §3.9.
- [Executor Specification](../executor/README.md): Independent Executor service, SumDB-style Tile/client proof, dual-chain transaction management and signing, operational recovery, and EX01–EX16.

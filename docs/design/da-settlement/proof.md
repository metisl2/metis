# State Transition Proofs and Ethereum History

[DA, Proof and Settlement Specification](README.md) / [Design Audit Index](../README.md)

This specification defines the authenticated inputs, state transitions and public outputs required of an external prover.

The [native DA relation](../../../crates/da-blob/src/manifest.rs), [execution STF](../../../crates/execution-stf), [History verifier](../../../crates/protocol/src/l1/history.rs), [Rust aggregation checks](../../../crates/da-blob/src/settlement/aggregation.rs) and [Go task checks](../../../prover/statements.go) implement the verification boundaries below. The external prover must deliver the compiled Guests and backend proofs described under [External Prover Delivery](#external-prover-delivery). See [M5 block end MPT and interval Witness](../../plans/m5.md#end-of-block-mpt-and-range-witness) and [M5 signature interval native replay](../../plans/m5.md#native-replay-of-a-signed-range).

## 8. Stateless Witness and complete CL/EL STF

### 8.1 Engineering Boundaries

The Go node exports versioned Witnesses. The Host acquires data and schedules tasks. The Guest independently authenticates each read and executes each transition. Neither the transport nor a host database, trace or claimed root authenticates a value. Stream large inputs or transfer content-addressed files. Do not share mutable databases across the FFI boundary.

```go
type ProofDataSource interface {
    GetReplayRecord(ctx context.Context, height uint64) (*ReplayRecord, error)
    GetStateAnchor(ctx context.Context, height uint64) (*StateAnchor, error)
    BuildTransitionWitness(ctx context.Context, request WitnessRequest) (*WitnessPackage, error)
}
```

A `WitnessRequest` binds the network, `ProtocolVersion`, authenticated parent `StateAnchor`, height range and Record commitment. The package supplies CL SMT leaves, inclusion and absence proofs, auxiliary nodes, EL account and storage MPT paths, code, historical `BLOCKHASH` headers and any external historical evidence. The Guest may share authenticated nodes between transitions while carrying forward the actual updated state. Missing data cannot justify an empty leaf, account or slot. Unused nodes remain subject to resource limits. Verify every code preimage against its account’s `codeHash`. Reads, insertions, deletions and updates must derive the new root from the authenticated old root using canonical trie and header encodings.

The node selects the release schedule approved for the authenticated `NetworkInstanceID` and `GenesisBlockID`. The Guest authenticates the applicable Witness prefix against the independent public input in §9.2. Open the parent CL header against the parent BlockID, or use the verified Genesis time at H0. Authenticate the last EL header against the execution hash, height and state root even after CL-only results. For every Open, check `T_open >= parent.T_cons` and compute `T_exec = max(parentEL.timestamp + 1, T_open)` with checked arithmetic. Apply the Open timing limits. The Open must name `VersionAt(T_exec)`, the signed result header must repeat that execution time, and `T_cons` must reach `T_exec` and exceed the parent consensus time. A NORMAL execution header must have this same timestamp. Use the Open’s original time even if recovery completes after another activation.

Transaction, Origin and queue intervals carry a `uint32 ProtocolVersion`. Bind the interval to its authenticated NORMAL Open, execution header and interval input root. For a transaction prefix, the input root already includes the applicable upgrades and BeginBlock effects. Verify each intermediate root through the final interval output. The Rust [IntervalAnchor](../../../crates/execution-stf/src/lib.rs) also fixes the parent hash, network and execution time independently of the prover’s witness.

### 8.2 State Guest Obligations

State proofs start from the parent anchor in §9 and its Witness. Reconstruct each canonical Record, RecordHash and rolling replay commitment. Verify the Header, Body, BlockID, parent state and frozen Selection. Derive the ordered signature and KeyReveal obligations and execute the transition. The Signature Guest discharges those obligations under §9.2.

| Proof Scope | Action that must be verified |
|---|---|
| Validator NORMAL | Prove complete empty eligibility at signed OpenTime, the parent Validator signature and Coinbase, context-bound original payload, zero winning bid and reward, full NORMAL execution and ordered PoP obligations. |
| CL General | H/E continuity, historical role/parent configuration, BuildContext and, for auctions, Open, eligibility of the selected Bid, Selection and Open commitments through the Result body, actual recovery round and derived signature obligations, deterministic time constraints, read-only qualification of every registered parent member at the signed Open time, bounded resources, Keccak-256 SMT root conversion (including standard SSZ SHA-256 ValueRoot) |
| NORMAL | Apply every pending EL transition in `(parentEL.timestamp, T_exec]` in activation order before standard preprocessing. Authenticate each predecessor, code hash and state update, and charge combined resources. Execute the eight stages under the scheduled fork. Check parent pricing, DA metering and prepayment, zero mixHash, parent beneficiary, base and priority fees, gas, system calls, FIFO/EIP-4895, Hub and Outbox EIP-7685 bytes, custody, successor configuration and both roots. |
| NO_REVEAL | Valid public Open and Selection, historical authorization rulings, actual windows, T_cons/Jail, debit of the actual winning price and permitted CL-only transitions. Inherit EL, Outbox, and L1Anchor |
| INVALID_PAYLOAD | Valid public input, the specific attributable predicate of objective invalidity, at most one Slash per H, and the actual successor CL state. Inherit EL, Outbox, and L1Anchor |
| Funding and Permissions | Real historical benefit claims, Bond/Reward/Bid/Heap/FIFO, Deposits/Refunds/Paid amounts, OperationsVault and source fees, operating receipts and withdrawals, Treasury and supply conservation; no cumulative self-reporting as a substitute for detailed records |
| L1 Source | Authenticate every signed plan and Ethereum fact. UPDATE binds the authentication version of the actual Open. INHERIT and the parent projection retain the historical identity. A CL-only outcome does not write L1Origin. |
| Activated bridge | Prove E→M as ordinary Solidity transactions including compressed MPT proofs, historical roots, IMT ranges, first authentication, Caller context, actual CALL, principal authorization, payment, cancellation and refunds. For M→E prove lock or burn, the source Vault transfer, append and execution checkpoint. Later Ethereum delivery is independent of the source Range. |

For a Hub backlog item, authenticate the queue bytes under the approved code hash and compiled layout. Read `EnqueuedExecutionTime` from the canonical 512-byte item and dispatch using its original execution time. Check the network, sequence, enqueue height, original authorization and timestamp bounds. A same-height enqueue must use the current NORMAL timestamp. Preserve the original bytes, RequestID and refund rights. Apply consumption rules and new-key enrollment at the consuming Open’s execution time. A pending key retains its original deadline.

Cover every enabled standard and custom feature. An inactive bridge has no bridge operations to prove. Authenticate all enabled sources, system contracts and funds. Prove logical atomicity and verify durable commit separately. Replay tests compare Rust evm2 results with geth under the same historical fork. Production Guests and real backend resource limits require separate release evidence.

### 8.3 InvalidityPredicate Registry

Each slashable error requires a version-specific deterministic predicate ID, eligible input, signed attribution path, minimum evidence, hard limits and unambiguous outcome. The table lists logical categories. The applicable protocol version defines each predicate.

| Category | Evidence and Determination |
|---|---|
| Non-canonical encoding | Authenticate the commitment to the original invalid inner bytes and verify deterministic parsing failure |
| Input commitment does not match | Authenticate the original bytes or descriptor of the actual attributable delivery, then verify the commitment relationship and mismatch. Arbitrary third-party forged bytes cannot justify a penalty |
| Hard resource limit exceeded | V1 authenticates the parent policy and complete bytes. Predicate 4 requires a canonical list above the count limit. Predicate 5 requires full execution and excess encoded block size. A local resource failure cannot establish either. |
| InvalidTransaction (source predicate 6) | Bind the signed auction and complete public candidate. Verify all reveals and [replay admission](../protocol/execution.md#invalid-transaction-admission) through the first deterministic failure with authenticated CL and EL reads. Require empty decision evidence and no candidate execution opening. Discard the trial and derive discipline from the parent. System failures cannot establish this predicate. |
| Invalid KeyReveal (source predicate 3) | Authenticate the auction, delivery window, winning Bid and its complete committed candidate bytes. Verify canonical SSZ and check the ordered reveals against the authenticated parent consumption cursor, request statuses and immutable pending requests. Check KeyID, algorithm eligibility and the request-bound public-key and PoP outcomes in order. Bind the first objective failure to the signed locator and to the matching Signature AuthList. A terminal status proves the fault independently of the PoP. Missing or corrupt required openings fail replay. A claim over an empty or fully authenticated list fails before quote or execution checks. The parent execution header authenticates the inherited anchor, and the predicate requires no EL state or candidate execution witness. |
| ExecutionBlockHash is inconsistent | Perform the correct and complete execution and calculation of the actual Header Hash, and compare it with the selected signature commitment. |
| Invalid public Plan, missing Witness, IO, panic, OOM, timeout | Does not constitute objective illegality to Sequencer; reject/wait/safe stop |

A normal transaction REVERT/OOG is a legitimate and actual execution result and does not automatically constitute an illegal Payload. The verification procedure only accepts registered, definite illegal results; Guest panic, Host error, or lack of proof are not legal Slash. For all enabled predicates, there must be a maximum evidence path that can be published and verified; a complete, unbounded malicious input is not required.

## 9. ZK Guest, Recursive Aggregation, and Public Outputs

### 9.1 StateAnchor and task output

```rust
struct StateAnchor {
    consensus_height: u64,
    consensus_block_id: Hash256,
    consensus_state_root: Hash256,
    execution_height: u64,
    execution_block_hash: Hash256,
    execution_state_root: Hash256,
    outbox_checkpoint: Option<OutboxCheckpoint>,
}
struct StateProofOutput {
    // Bind the network, settlement instance, protocol version, BatchID,
    // subrange and approved program route in the public context.
    parent_anchor: StateAnchor,
    post_anchor: StateAnchor,
    auth_before: Hash256,
    auth_after: Hash256,
    replay_before: Hash256,
    replay_after: Hash256,
    history_facts_digest: Hash256,
    schedule_commitment: Hash256,
}
```

The approved Genesis fixes the Metis Outbox domain. At NORMAL EndBlock, an enabled Outbox emits execution request `0x71` after the Hub family. Authenticate the ABI triplet `(bytes32 sourceDomain, bytes32 root, uint64 globalCount)` against RequestsHash. The disabled checkpoint is explicitly absent with zero fields. Once present, its domain must match the configured identity, the global count cannot decrease, and equal counts require identical roots, including at Epoch boundaries. CL Root and the actual EVM Root are authenticated separately, without introducing a third state tree. The native Genesis anchor uses H=0 and E=G. The implemented fresh L1Settlement route starts at E=0 with no Outbox checkpoint, and its first range starts at H=1. A nonzero legacy E belongs to the separate legacy settlement delivery. Pure consensus results only advance H, CL Root, and BlockID, inheriting the entire execution anchor and Outbox; E is advanced only in NORMAL mode. State Guest computes the actual postAnchor and cannot substitute the Manifest’s tail ID or root provided by the Host for this calculation. Subtasks verify conditional state transitions relative to their publicly exposed parentAnchor; the authentication of parent anchors based on real history is completed through evidence of starting points/predecessors in §9.4, aggregation connections in §9.2, and final L1 parent anchor equivalence checks in §11.2—no self-consistent Witness/subproof can be considered an authoritative root on its own.

For local State replay, the [range cursor](../../../crates/execution-stf/src/replay.rs) consumes a single authenticated schedule per range. Cold continuation requires an independently approved joint head and network inputs, the actual CL and EL headers, the Published opening and its authentication version, the Applied root, Origin storage and Outbox context. A preceding conditional result preserves conditional status. Reopen any reused UPDATE with fresh evidence after losing the in-memory candidate. These inputs do not extend the public StateAnchor or replace any aggregation checks.

### 9.2 Prove the connection relationship

The State Guest derives the ordered authentication list from the parent role bindings at each height. The native consensus path verifies each original signature against its historical role key. Apply the Open’s enrollment policy to every NORMAL KeyReveal, including business rejections. An existing role's permission to verify an old signature cannot authorize a new key enrollment. In [Proven Replay](proven-replay.md#signature-journal-and-aggregation), the Signature Guest checks the native signatures off-chain. Aggregation verifies the approved signature program and matches its complete public context to the obligations independently derived by DA and State. The full STF, source range, replay accumulator and Ethereum history facts remain part of the final proof.

| Logical Program | Results that must be calculated or verified |
|---|---|
| DA Guest | Recompute each Ethereum Blob KZG commitment from all 4,096 field elements. Verify the ordered VersionedHashes and BlobHashesRoot, canonical packing and stream, Manifest and BatchID, ReplayCommitment and AuthListCommitment. |
| State Guest | STF for consecutive sub-intervals within one Batch, with incoming and outgoing replay and authentication commitments, StateAnchors, authorized signature obligations and actual historical fact commitments |
| Signature Guest | Verify the full ordered list of native signatures and expose the complete signature journal. |
| History Guest | Authenticate the complete union of Ethereum facts for the settlement range under one registered finalized checkpoint. |
| Aggregation Guest | Verify all approved child programs, VKs, formats and exact outputs. Check each Batch and every join before producing one range journal. |

State proofs may run in parallel. Each covers a nonempty contiguous subrange of one Batch and authenticates its first record against its own actual parent header. Aggregation verifies the network, Settlement instance, BatchID, protocol version and approved historical program route for every child. Every State shard and the aggregate must use the same schedule commitment as the final journal. Begin at the trusted Batch parent anchor. Derive both initial commitments from the full Batch endpoints.

| State fields | Initial commitment | Each height commits | Required Manifest terminal |
|---|---|---|---|
| `ReplayIn`, `ReplayOut` | [Replay A0](publication.md#52-batch-local-rolling-accumulator) with `METIS_REPLAY_INIT_V1` | The height, length and canonical unsigned ReplayRecord through RecordHash | `ReplayCommitment` |
| `AccumulatorIn`, `AccumulatorOut` | [Authentication A0](proven-replay.md#signature-journal-and-aggregation) with `METIS_AUTH_LIST` and the protocol version | The height, count and ordered signature obligation roots | `AuthListCommitment` |

Check height continuity, adjacent anchors and both accumulators at every join. A proof for A → B followed by B → C proves A → C only if the second shard continues both outputs of the first. Missing, overlapping or reordered ranges and prefix-only proofs fail. Match the final anchor to the Batch post-anchor and both terminal values to the authenticated Manifest. Compare the DA proof’s complete range, endpoints and commitments. Bind the Signature journal through its versions, network, range, endpoints and ordered obligations. A retry may reuse a result only for the identical immutable task.

For each State shard, verify the digest of its actual history facts under §10.2. Combine the verified lists, sort them, deduplicate identical entries and reject contradictory facts. Include every required UPDATE, including one in a failed candidate. Match that union to the complete State statement of its Batch. Repeat the same operation across Batches and match the range union to the shared History proof. Authenticate the Ethereum genesis hash, Registry instance, checkpoint ID and HistoryVersion. L1 checks that exact ID against Registry storage.

#### Ordered settlement commitments

A range contains 1 to 64 complete Batches on one network, at one protocol version. Require a nonzero, distinct ID for every Batch. Each Batch retains its own 31.75 MiB encoded and expanded budgets and can occupy up to 256 Blobs. Process one Batch at a time if needed. A local download page or signature proof shard size does not cap the settlement height span. For admission, bound the number of heights per Batch by the expanded budget after reserving four bytes for the segment extent and four for the empty dictionary. Each height uses at least one four-byte record extent and the SSZ encoding of an empty-input ReplayRecord with no fault evidence. Decoding must still enforce the exact byte budgets. Start at the current Accepted parent. Each successive Batch starts at the preceding end height plus one, names the preceding last BlockID, and proves its initial state under the preceding full ten-word post-anchor. Reinitialize both record folds for each Batch. The final post-anchor is the only new Accepted endpoint.

Let `K` denote Keccak-256 and `D(s) = K(UTF8(s))`. Each `B[i]` is the authenticated BatchID and each `R[i]` its replay commitment in ascending height order. Pack `range` as four consecutive unsigned big-endian uint64 values. Bytes `[0,8)` and `[8,16)` contain the first and last heights. Bytes `[16,24)` and `[24,32)` contain the corresponding Open execution times. All four endpoints are inclusive. Execution times must be positive and nondecreasing. A single height requires identical start and end execution times.

```text
BatchCommitment = K(abi.encodePacked(D("METIS_BATCHES_V2"), uint256(n), B))
ReplayCommitment = R[0]
for i = 1 .. n-1:
    ReplayCommitment = K(abi.encode(D("METIS_REPLAYS_V1"), ReplayCommitment, R[i]))
RangePublicationCommitment = K(abi.encode(D("METIS_RANGE_PUBLICATION_V1"), range, uint256[] bitmaps))
```

The packed list has a 32-byte domain, a 32-byte big-endian count and one full word per ID. Even a singleton commits the count and its ID. Its replay value remains unchanged. The bitmap preimage uses standard ABI with the dynamic array offset 96, followed by the count and one uint256 per Batch. Encode each integer as a complete big-endian word with zero left padding. See the independent [1, 2 and 64 Batch vectors](../../../spec/testvectors/da/settlement-ranges.json).

At publication, L1 checks the real transaction BLOBHASH values and their positions under the Manifest root. The DA Guest requires exactly `ceil(encodedLength / 130048)` complete 131,072-byte Blobs. Enforce [254-bit packing](publication.md#41-254-bit-blob-packing), including both high bits of every field prefix and the zero suffix in decoded byte order. Using the approved Ethereum KZG setup, recompute the commitment to the entire Blob at each position and replace the first byte of SHA-256 of its 48-byte commitment with `0x01`. Match the resulting VersionedHash at the same position and reconstruct the ordered BlobHashesRoot. Only authenticated canonical payload bytes may enter decoding and both folds.

Verify exactly one private Published opening per Batch, in Manifest order. Derive the network-specific path for CL namespace 9 and the empty key. Bind the typed value to the original parent ConsensusRoot with the canonical compressed sibling proof. Reject extra, missing, misordered or malformed openings. Connect the first parent to the authenticated State input and each subsequent one to the prior terminal header through the canonical replay folds. No per-Segment opening, additional public word or new contract proof is required.

Process every [conditional Anchor](publication.md#35-conditional-l1anchor) including failed CL-only attempts. The DA relation binds the SSZ tree root to Plan. State checks the parent publication, authentication version, update order, applied origin, costs and transitions. History covers the parent and every distinct required UPDATE fact, including candidates that never became Published. Signature covers its original ordered obligations. The aggregator must match the exact ordered Batch and endpoint statements across these relations.

Apply the [CompactRecord reconstruction and preflight](publication.md#34-compactrecord-da-codec-1) under the authenticated schedule. Charge L, Q and R. Connect compression state, byte offsets, parent fields, dictionary coverage and both folds across accelerator pages and shards. Reset the coding predecessor only at a Segment start. Derive RecordHash from canonical SSZ. Individually proved DA, Signature and State relations must each bind network, approved version and public word four; recursive verification compares each actual child context with that same approved context and route. Joint execution must share one authenticated prefix. A TaskID, a common version number and the five DA statement fields alone cannot establish this connection.

For every verified Manifest the Guest derives `bitmaps[i] = UINT256_MAX >> (256 - blobCount[i])`. L1 reads `publishedBitmap[B[i]]` in that order and rejects zero immediately. A partial nonzero word changes the public commitment and fails proof verification. This check requires neither a historical storage proof of Settlement's own bitmap nor KZG evaluation arguments in the acceptance transaction.

```rust
struct SettlementPublicValues {
    network_instance_id: Hash256,
    settlement_instance_id: Hash256,
    proof_config_hash: Hash256,
    schedule_commitment: Hash256,
    batch_commitment: Hash256,
    replay_commitment: Hash256,
    range_publication_commitment: Hash256,
    history_checkpoint_id: Hash256,
    parent_anchor: StateAnchor,
    post_anchor: StateAnchor,
}
```

The verifier receives exactly 896 bytes from `abi.encode(SettlementPublicValues)`. The first eight words are bytes32 values. Each anchor is a ten-word static ABI tuple with six consensus and execution words followed by four Outbox words. Reject any other length or noncanonical padding. See the [Solidity types](../../../contracts/contracts/l1/SettlementRange.sol), [Rust ABI](../../../crates/da-blob/src/settlement.rs) and [machine-readable layout](../../../spec/da-proven-replay.json).

| Zero-based byte range | Value |
|---|---|
| `[0,64)` | Network and Settlement instance, in order |
| `[64,96)` | Selected enabled program’s actual `ProofConfigHash` |
| `[96,128)` | Selected version's `ScheduleCommitment` |
| `[128,160)` | BatchCommitment of the complete ordered list |
| `[160,192)` | Folded ReplayCommitment |
| `[192,224)` | RangePublicationCommitment |
| `[224,256)` | Single registered HistoryCheckpointID |
| `[256,576)` | Current Accepted parent anchor |
| `[576,896)` | Proven post-anchor |

The Guest derives M and BatchID from the complete verified Manifest under [§5.1](publication.md#51-manifest). Neither compact calldata nor an observed bitmap replaces KZG or history verification. Require fresh approval of the V2 program identities and VK through SettlementConfig even with the unchanged 896-byte public values. At first registration, L1 checks both times in the Manifest's bytes `[112,128)` against the complete approved plan. At `acceptRange`, it checks both times in the range claim, rejects crossings and requires the start time to reach the latest Accepted execution time. The Guest proves the exact range from the ordered Manifests, checks all Open execution times against the actual records and verifies continuity from the authenticated parent. Every record, including a CL-only endpoint, must use the selected version.

The [production proof configuration](../contracts/settlement.md#72-production-configuration-binding) uses eight static ABI words. Encode `uint32` with 28 leading zero bytes and four big-endian bytes. The program commitment binds the aggregation program ID, child-program commitment, verifying-key commitment and backend journal schema.

```text
P = K(abi.encode(
    D("METIS_SETTLEMENT_PROFILE_CONFIG_V1"), uint32(ProtocolVersion),
    uint32(DACodecVersion), D("METIS_DA_BLOB_KZG_V1"), D("METIS_BLOB_ROOT_V1"),
    uint32(HistoryVersion), SettlementProgramCommitment, D("METIS_SETTLEMENT_PUBLIC_VALUES_V2")
))
```

The sole L1 index is `proofConfigs[P]`. The entry supplies the approved verifier, protocol version, HistoryVersion and enabled flag. Protected upgrade governance approves paths separately from appending the Metis schedule. Verify adapter identity and required path availability before activation. Programs with different IDs, VKs or backend schemas can coexist at the same version pair. An enabled old program can still settle its original interval. Disabling it stops new acceptances and retains the original approval and historical records. The submitter selects a hash, with no authority to supply a verifier.

The first two journal words bind the network and Settlement instance. The fixed Registry independently authenticates the checkpoint in the eighth word. Identical rules and programs can share a verifier configuration across deployments while their public journals remain distinct. Changing a proposed activation time leaves this hash and the approved program unchanged. Compile the version's rules in the Guest and supply activation times in the Witness.

For version `v`, derive the fourth word using the following ABI. `prefix` contains every upgrade through the activation of `v`, in order. Each entry is `(uint64 timestamp, uint32 version)`. The dynamic array offset is 96, followed by its length and two complete words per entry. All ABI integers use big-endian encoding with zero left padding.

```text
ScheduleCommitment(v) = Keccak256(abi.encode(
    Keccak256("METIS_SOURCE_PROFILE_SCHEDULE_V1"), uint32(initialVersion), prefix
))
```

The initial version has an empty prefix. V2 adds its own activation. Appending V3 preserves the V1 and V2 commitments, historical programs, VKs, formats and frozen tasks. The Guest recomputes the prefix from the Witness and checks equality with journal bytes `[96,128)` and each State statement. Use this same authenticated plan to decode requests at their enqueue times and apply the ordered EL transitions since the parent execution, including any activations during CL-only outcomes. A missing or altered historical activation changes the prefix. Future approvals cannot extend an old version's validity interval.

Submit `acceptRange(bytes32 proofConfigHash, SettlementClaim claim, bytes proof)`. The claim contains, in order, `bytes32[] batches`, `bytes32 range`, `bytes32 replayCommitment`, `bytes32 historyCheckpointID` and `StateAnchor post`. L1 checks caller authorization, heights, execution and Outbox continuity, reads the nonzero `checkpointVersions[id]` from the fixed Registry and requires the enabled entry for P to match both selected versions. It reconstructs all 28 words with its own parent, schedule prefix and publication masks. The verifier must authenticate that exact journal under the approved backend.

On success, `RangeAccepted` emits the indexed AcceptedID and BatchCommitment, heights, both anchors, actual P and ordered BatchIDs. The only new 384-byte AcceptedRecord stores BatchCommitment at `[0,32)`, P at `[32,64)` and the ten-word post-anchor at `[64,384)`. Recompute `AcceptedID = K(abi.encode(D("METIS_ACCEPTED_V1"), network, instance, BatchCommitment, P, post))` from that record under the authenticated deployment. No intermediate Batch endpoint receives a record. Later activations and program retirement leave this identity unchanged. Submitters, authorization set versions and operational TaskIDs remain outside the journal.

### 9.3 Technology Stack and Host

Metis defines the Witness, STF, public inputs and outputs, task identities, aggregation checks and verifier interfaces. The native Rust execution STF uses evm2. The external Prover selects the proof system and algorithms, the aggregation technique and any zkVM or SDK. A Guest denotes a verification program with the obligations specified here. Recursive aggregation requires the aggregate to verify the approved child proofs and bind their outputs as specified in §9.2.

Before production deployment, approve and freeze the actual backend and version, reproducible Guest builds, ProgramIDs, verification keys, proof formats, verifier dependencies and runtime code hashes. Include any proof wrapper and trusted setup the backend uses. Approval requires security review, measured proving costs and load tests, and [real-proof acceptance](#external-prover-delivery) on L1.

The [Go pull interface](../../../prover/tasks.go) defines task discovery, chunked input reads, artifact delivery, task status and observed settlement status. Query `GetSettlementStatus(target, batchCommitment)` with the approved destination and the ordered list commitment, including for a singleton. The response names the network, commitment, actual ProofConfigHash, AcceptedID, height interval, observed L1 block hash, finality flag and evidence references. Authenticate the underlying L1 record and its finality independently before using it. The Prepared archive continues to serve each Batch by BatchID.

The implementation derives each task identity by concatenating the fields below.

```text
InputDomain = Keccak256("METIS_PROVER_INPUT_V1")
TaskDomain = Keccak256("METIS_TASK_ID_V1")
InputCommitment = Keccak256(InputDomain || VerifyingKeyID || FormatID || SSZ(Inputs))
TaskID = Keccak256(TaskDomain || uint8(Kind) || ProgramID || InputCommitment)
```

The SSZ inputs bind the network and Settlement identities, `ProtocolVersion` as a little-endian uint32, height range, endpoint BlockIDs, parent anchor, `BatchRef`, historical checkpoint, guest-specific statement and ordered dependencies. The 32-byte `BatchRef` at `[180,212)` is the individual BatchID for a Batch child and the complete BatchCommitment for History and SettlementAggregation. The first variable offset is 280. Each dependency binds its TaskID and full verifier route. Every task requires a nonzero statement. Equivalent transport references preserve identity. See the [machine-readable encodings](../../../spec/da-proven-replay.json) and [task identity vector](../../../spec/testvectors/da/prover-task.json).

| Kind | Statement and trusted inputs |
|---|---|
| SignatureLeaf | Both versions, network, exact subrange, ordered obligations and authenticated historical roles |
| SignatureRecursive | Same versions, approved child dependencies, continuous coverage and the combined obligations |
| PublicSignatureRange | ContextID of the independently reconstructed complete journal |
| State | Protocol version, approved schedule prefix, parent anchor, transitions, requests, signature obligations and post-anchor |
| DataAvailability | DA codec version, full Manifest and BatchID, ordered records, Blob coverage, positions and commitments |
| History | History version, Ethereum network, Registry instance, checkpoint and the actual facts used |
| SettlementAggregation | Selected ProofConfigHash, exact public values, ordered approved child proofs and their connections |

For SignatureLeaf, SignatureRecursive, State, DataAvailability, History and SettlementAggregation, calculate `Keccak256(Keccak256(UTF8(domain)) || SSZ(fields))`. Every field is required and nonzero. Version fields are SSZ uint32 values. All other fields are Bytes32. PublicSignatureRange uses the [signature ContextID](proven-replay.md#signature-journal-and-aggregation) directly.

| Kind | Domain | Fields in SSZ order |
|---|---|---|
| SignatureLeaf | `METIS_SIGNATURE_LEAF_V1` | SignatureProofVersion, AccumulatorIn, AccumulatorOut, HistoricalContext |
| SignatureRecursive | `METIS_SIGNATURE_RECURSIVE_V1` | SignatureProofVersion, AccumulatorIn, AccumulatorOut, HistoricalContext |
| State | `METIS_STATE_STATEMENT_V1` | PostAnchor, AccumulatorIn, AccumulatorOut, ReplayIn, ReplayOut, Records, Requests, Authentication, Schedule |
| DataAvailability | `METIS_DA_STATEMENT_V2` | DACodecVersion, BatchID, ReplayCommitment, AuthListCommitment, BlobHashesRoot |
| History | `METIS_HISTORY_STATEMENT_V1` | HistoryVersion, EthereumNetwork, RegistryInstance, Checkpoint, Facts |
| SettlementAggregation | `METIS_SETTLEMENT_STATEMENT_V2` | ProofConfigHash, PublicValuesHash |

The DA Guest checks the [eight-word Manifest](proven-replay.md#publication-and-proof-inputs) and recomputes BatchID over its 256 ABI bytes and domain. All offsets below start at zero within the named word.

* In the second word, `codecAndLength`, require zero bytes at `[0,20)`. Read the big-endian uint32 codec version at `[20,24)` and the big-endian uint64 encoded length at `[24,32)`. Check that length against the recovered stream.
* In the fourth word, `range`, read four big-endian uint64 values at offsets 0, 8, 16 and 24. These are the first height, last height, first Open execution time and last Open execution time, in order. Check the decoded bounds against the records before accepting the Batch.

The DataAvailability statement starts with the unpacked four-byte codec version in little-endian SSZ. BatchID binds all packed fields, including the length and both time endpoints.

`PublicValuesHash` covers all 896 bytes of `abi.encode(SettlementPublicValues)`. The selected proof configuration must equal word three and the verified schedule prefix must equal word four. For each Batch in order, verify one State, DataAvailability and PublicSignatureRange triple in that order. Append one shared History task after all triples. This yields exactly `3n + 1` ordered child dependencies. Reject missing, extra, repeated or reordered children. Match each task ID, program, VK and format to the approved artifacts for P. A new P can authorize a different route without changing earlier task identities.

The State statement is 288 bytes. Each child continues both full-Batch accumulators across its own range. Its eighth field, `Authentication`, is the [history facts digest](#102-history-facts-set) for its interval. For the complete State aggregate this is the digest of the canonical union of the facts used by its shards.

At settlement, [Go CheckSettlement](../../../prover/statements.go) and [Rust check_settlement](../../../crates/da-blob/src/settlement/aggregation.rs) match the ordered triples to each Manifest, then match the shared History task to the full range. Recompute the eight-word checkpoint ID from the Witness and check it against the approved proxy route and registered version. Derive the History statement from the registered HistoryVersion, Ethereum execution genesis hash, Registry instance, checkpoint ID and digest of the verified union across Batches. The approved State and History programs derive and authenticate these facts independently.

`HistoricalContext` is the authenticated CL consensus root immediately before the full signature range. The caller obtains it from the trusted parent independently of the proof worker. Every leaf and recursive task in that tree binds the same starting root. Individual role and key openings still follow the original parent at each height, so a rotation within the tree remains possible. Reject a different context even if the statement commitment and dependency ID both match the substituted child.

Recursive signature tasks connect child folds in order under the same protocol and proof versions. A standalone Signature journal begins at its own `A0`. When combining such journals, authenticate each child’s obligation roots against its own fold and use those roots to extend the combined fold.

State, DA, History and SettlementAggregation require a Settlement identity and BatchRef. Each PublicSignatureRange used in settlement also carries the same Settlement instance and its own BatchID. State and SettlementAggregation require the hash of their full parent anchor. Optional parent hashes in other tasks must match the corresponding parent if supplied. History and SettlementAggregation require the same checkpoint. Each Batch child may omit the checkpoint or name that exact one. Recursive signature and settlement aggregation tasks require child dependencies.

#### Verification responsibilities

The [Go task checks](../../../prover/statements.go) match each statement to the requested task and compare child identities, routes and order with independently approved dependencies. They check signature and State continuity, the DA Manifest and its schedule, the History checkpoint, and the settlement journal against the parent anchor and Batch endpoints. [Public signature delivery](../../../prover/tasks.go) also compares the entire locally derived journal and the delivered artifact and invokes the [configured verifier](../../../internal/proofverify/signature.go). A valid task or artifact hash identifies bytes. Authorization requires the locally approved program, verification key, format and versions.

The Rust libraries expose separate schedule inputs for native replay and proofs. `ReplaySchedule::client(network)` selects the node’s registered release. For a proof, take the network and fourth word from the independent public journal and the version from the approved program. Parse the Witness with `Schedule::new` and call [`SettlementPublicValues::witness_schedule`](../../../crates/da-blob/src/settlement.rs). The Witness must end exactly at the selected activation. Reject an unauthenticated tail even when it would be unused. The Host and L1 check the Batch boundaries against their complete approved plan separately.

Pass the resulting [`ReplaySchedule`](../../../crates/protocol/src/proof_artifact.rs) into DA, Signature and [State replay](../../../crates/execution-stf/src/replay.rs). At Genesis, call `StateParent::from_witness_genesis` with that prefix and the independently approved Genesis BlockID. It checks the network, initial version, Genesis timestamp, Ethereum evidence and reconstructed header. At a later height, use `StateParent::from_approved` with the full authenticated `ParentState` and its consensus header, execution header and published L1 anchor. The caller authenticates the complete parent, including consensus time, Applied, Origin storage root and Outbox context. A Settlement anchor alone cannot supply it.

On reopening, replay validates the [historical Blob schedule](../protocol/architecture.md#162-unique-l1anchor) at the published Anchor’s execution timestamp before it can start or resume a Batch. Shard continuity compares the complete approved Authority after mapping the five [export field names](../../guides/genesis-and-l1.md#l1-source-synchronization-and-the-public-publication-plan) to the corresponding network names. A change to any configured value, including an inactive fork parameter, breaks continuity.

Start each Batch with `batch(version, end)`. Supply one height at a time through `StateReplay::advance` or `advance_export` for the JSON lines exported by the Go node. Call `seal_shard` to collect that shard's History facts, post-state and cumulative replay and signature commitments. To restart inside the same Batch, reopen the approved post-state and call `resume` with the authenticated preceding shard. Preserve the original Batch bounds and both folds. Supply any pending UPDATE again after a cold restart. Call `finish_batch` only after sealing through the Batch end.

Native clients use `RangeReplay::from_genesis` and the registered release for signed replay. Calling `into_state` consumes that cursor and starts conditional replay under the client schedule. Signature verification remains a separate proof obligation.

`ReplayContext.schedule` and `normal::Context.schedule` carry the same checked prefix for role authentication, decoding Hub queues and pending requests by enqueue time, and applying every pending NORMAL transition in order. Transaction and Origin subproofs use `execute_with_schedule`. A matching prefix authorizes the dates only. Replay still requires locally implemented rules for every transition it executes. A Guest uses these explicit inputs without a process-wide schedule override.

The independent replay and Guest checks have the following responsibilities.

| Entry point | Checks and required inputs |
|---|---|
| [`TaskInputs::task_id`, statement commitments and `ProofArtifact::id`](../../../crates/protocol/src/proof_artifact.rs) | Enforce required fields and supported versions, commit to the exact SSZ inputs, verifier route and ordered dependencies, and identify the artifact. The envelope parser checks the signature journal or the settlement journal length. Decode settlement fields with `SettlementPublicValues::decode`. |
| [`SignatureBatchVerifier` and `SignatureAggregation`](../../../crates/protocol/src/signature_batch.rs) | Check the supplied keys, signatures and KeyReveal witnesses against the derived obligations, then reconstruct the expected journal. Aggregation authenticates child roots and recomputes the combined fold. The caller authenticates historical roles, each child proof and its verifier route. |
| [StateBatch::verify_shards](../../../crates/protocol/src/proof_artifact.rs) | Check approved tasks, routes, schedule, range, anchors, both record folds, each shard's opened facts and the Batch union. [Range replay](../../../crates/execution-stf/src/replay.rs) verifies the transitions and records parent and UPDATE facts before applying each result. |
| [BatchManifest::bind_stream_with and available](../../../crates/da-blob/src/manifest.rs) | For a caller that authenticates the Blobs itself. Disabling the `kzg` feature removes the bundled backend; this entry point takes Blobs the caller authenticated, while the DA Guest still recomputes every Blob commitment from all 4,096 field elements. A valid Blob proof is accepted only at Host admission. `bind_stream_with` checks the canonical stream, scheduled records and both folds, and returns a token of that replay for the Manifest's BatchID: it is no statement of availability. `available` checks the expected BatchID and the ordered root and returns the statement. The caller unpacks the stream from the complete ordered Blobs and authenticates each against its versioned hash. `bind_replay_with` authenticates the Blobs itself and ends in the same private `checked_statement`. |
| [BatchManifest::bind_replay_with](../../../crates/da-blob/src/manifest.rs) | Check the expected BatchID, ordered root, [full Blob KZG commitments](../../../crates/da-blob/src/lib.rs), canonical stream, scheduled records and both folds. The single-segment and two-Blob entry points use the same checks. |
| [HistoryCheckpoint::verify and RegisteredCheckpoint::for_program](../../../crates/protocol/src/l1/history.rs) | Match the independently authenticated registration and version. Select program-approved rules. Use `HistoryVerifier::verify_facts` to authenticate one opening per unique fact in slot order using the historical SSZ branches or the registered block itself. |
| [SettlementApproval::check_settlement](../../../crates/da-blob/src/settlement/aggregation.rs) | Match each verified child to the approved program and its dependency. Check every join, the shared History statement and all [range commitments and public words](../../../crates/da-blob/src/settlement.rs). A different parent or checkpoint changes the settlement statement even if AcceptedID stays the same. |

The native implementation uses the Ethereum setup through Alloy and c-kzg. The [development driver](../../../tools/da/accept-local.mjs) runs [verify-da](../../../crates/da-blob/src/bin/verify-da.rs) on the complete ordered Blob archive and compares its output with the range before pinning the development proof. To repeat this check, supply the Go range export and its binary Blob file in Batch order.

```sh
cargo run --locked --quiet -p metis-da-blob --bin verify-da -- "$work/$name.inputs.json" "$work/$name.blobs"
```

Success prints the network, ordered IDs, packed range, three commitments and total Blob count. Truncation, trailing data, altered carriers and mismatched claims fail. This check executes the native DA relation. The [release gates](../../release.md#release-gates) require the actual production Guests, keys and proof verification on the target network.

The [State vector](../../../spec/testvectors/da/state-shards.json) connects H1–3 to H4–6. Its generator independently extracts the six unsigned records from [signed recovery history](../../../spec/testvectors/requests/TestMaximumRecoveryRecords.json), folds them and the obligation roots, and builds the Manifest using a pinned Blob root. Go rebuilds the complete Manifest using one uncompressed segment per record. The anchors and backend digests are test inputs. Negative cases independently replace the initial, intermediate and terminal values of each fold and the facts digest. The checks reject them even after recomputing and approving the altered TaskIDs.

The [proof configuration vector](../../../spec/testvectors/da/settlement-config.json) holds the program fixed while varying the protocol version and the approved prefix. Changing H1 to H2 alone changes ProofConfigHash and leaves each protocol prefix unchanged. Moving V2 from time 1000 to 1001 changes its schedule commitment and preserves its proof configuration. Go and Rust also check the earlier prefixes after adding V3. The [installed history](../../../spec/testvectors/schedule-history.json) supplies consecutive signed Opens before and at V2 activation. Go rejects the combined range, rebuilds each Batch after V3 is announced and rechecks the original settlement tasks and their dependencies. The [aggregation test](../../../crates/da-blob/tests/aggregation.rs) joins two Batches, rebuilds altered child dependencies and rejects a substituted VK, parent, prefix, checkpoint or facts. Later versions in these tests use test-only rules.

The [statement vectors](../../../spec/testvectors/da/statements.json) use the authentication fold, the signature journal, the current-range Manifest and public values, and the independently encoded [History checkpoint](../../../spec/testvectors/da/history-checkpoint.json) in word eight. Their historical signer context and facts digests are sample inputs. The same vector encodes a complete settlement ProofArtifact using the development proof and independent SSZ offsets. Go and Rust compare its identity and reject a shortened journal. The tests mutate every statement digest and the journal fields, exercise changed program, key and format identities, and reverse child dependencies. They reject unsupported codecs, missing fields and trailing bytes. The History statement requires a nonzero version. Admission separately requires the approved rule set and registered version. After rebuilding the source vectors, regenerate and check them with these commands.

```sh
node spec/testvectors/scripts/manifest-abi.mjs > spec/testvectors/da/manifest-abi.json
node spec/testvectors/scripts/settlement-config.mjs > spec/testvectors/da/settlement-config.json
node spec/testvectors/scripts/settlement-ranges.mjs > spec/testvectors/da/settlement-ranges.json
node spec/testvectors/scripts/state-shards.mjs > spec/testvectors/da/state-shards.json
node spec/testvectors/scripts/statements.mjs > spec/testvectors/da/statements.json
go test -count=1 ./prover
cargo test --locked -p metis-protocol --lib --test state_shards --test signature_batch
cargo test --locked -p metis-da-blob
cargo test --release --locked -p metis-execution-stf --lib -- scheduled_execution_fork installed_schedule_history
cargo test --release --locked -p metis-execution-stf --test normal -- request_histories unsigned_state_replays_and_binds_historical_roles source_normals source_update_fees maximum_recovery_settlement capacity_batch
```

The `capacity-range 133` gate and the archived `capacity_batch_133` regression check 133 and 1 Blobs in one acceptance. Both the archived `capacity_batch` test and the live `capacity-range` gate require 256 and 1 Blobs. To check a separate 256-Blob acceptance and its independently accepted successor, use the completed single-Batch run directory. This check expects two receipts and validates each journal, registration, publication extent, calldata and replayed state.

```sh
METIS_CAPACITY_RUN="$work" cargo test --locked -p metis-execution-stf --test normal capacity_single_batch -- --ignored --exact
```

Persistent scheduling belongs to the external Prover. Independent DA, State, Signature and History tasks may proceed once their inputs are available. Aggregation waits for every required sub-proof and the submission path checks the final proof, Publication and current parent anchor. Workers can retry a task with equivalent Witnesses or on a different host while preserving its committed inputs. Local task and artifact status are operational observations. History authority follows verification of the applicable proof and settlement evidence.

#### External Prover Delivery

This repository maintains protocol types, deterministic native replay, Witness export, public input formats, and forward and reverse vectors. The external Prover uses pinned revisions of `metis-protocol`, `metis-execution-stf`, `metis-native-state`, `metis-da-fees` and `metis-da-blob` to implement the Guests, generate and aggregate proofs, verify keys and deliver the on-chain verifiers. During upgrades, this repository provides reversible inputs and expected roots. User transaction ranges start from independently authenticated `IntervalAnchor`, and public values and individual results can be recalculated using repository vectors. [Range Vector](../../../spec/testvectors/wallet-interval) / [Blob Vector](../../../spec/testvectors/da)

The [development driver](../../../tools/da/accept-local.mjs) uses `Keccak256(publicValues)` as test proof bytes. The [development verifier](../../../contracts/contracts/dev/l1/DevelopmentProofFixtures.sol) trusts the fixture writer to pin each exact public-value and proof pair. The production State and Signature Guests must use the shared ResultBody and AuthStatement schemas defined in the machine specification. The State Guest verifies the signed decision window and the Signature Guest derives the winning Bid, Result and ordered KeyReveal PoP obligations. The external delivery supplies reproducible Signature, DA, State, History and Aggregation Guests, child selection rules, ProgramID and VK, exact journal encoding, locked verification dependencies, and the Range adapter with audited runtime hashes. The range adapter must check the exact supplied public values, including the [production proof configuration](../contracts/settlement.md) and independent schedule prefix. The approved program must authenticate the Witness against this prefix and the selected history route. Submit real positive and negative proofs on the target L1, including the maximum legal Batch, multi-Batch settlement, partial publication, registry upgrades and independent program replacement, and record proof artifacts, Ethereum receipts and the independent finality evidence. [Release Plan](../../release.md#release-gates)

##### Native delivery fixtures

Use the [rebuild procedure](../../development.md#rebuild-native-proof-inputs) and the matching revision of the protocol, execution and DA crates with `Cargo.lock`, `go.mod`, `go.sum`, `rust-toolchain.toml` and `pnpm-lock.yaml`. Record the exact source revision or source diff with each run. The following public inputs exercise V1 with an empty upgrade list, History version 1 and no Outbox. Each archive comes from a separate development deployment.

| Index in `spec/testvectors/da/` | Archive in `spec/testvectors/settlement-capacity/` | Batch, zero-based Blob positions in file, L/Q/R (bytes) |
|---|---|---|
| [proof-inputs-maximum.json](../../../spec/testvectors/da/proof-inputs-maximum.json) | [maximum-recovery-history.tar.gz](../../../spec/testvectors/settlement-capacity/maximum-recovery-history.tar.gz) | H6, `[0,9)`, 1,049,036 / 1,049,014 / 1,049,400 |
| [proof-inputs-capacity.json](../../../spec/testvectors/da/proof-inputs-capacity.json) | [history.tar.gz](../../../spec/testvectors/settlement-capacity/history.tar.gz) | H1–39, `[0,133)`, 17,231,360 / 17,230,942 / 17,249,075; H40, `[133,134)`, 428 / 445 / 832 |

**Trust inputs.** Pin the deployment, network, Settlement and Registry instances, Ethereum genesis, source authority, approved program and full activation table independently of the worker. For these fixtures use `history-route.json`, `source/{manifest,authority,commitments,evidence}.json` and the registration in `{Range}.accepted.json`. Authenticate the initial L1 view, Genesis head and each successor before using it. The H6 case needs the preceding `parent-0` acceptance and signed H1–5. Supply production finality and registration proofs independently; the public archives contain selected development evidence.

**Witnesses.** Read `{Range}.inputs.json` in Prepared order. For each Manifest take the ordered `BlobVersionedHashes` and the corresponding complete 131,072-byte slices of `{Range}.blobs` starting at `FirstBlob`. Position numbering in each Batch restarts at zero. Derive the expected low-N-bit `Mask` and separately authenticate actual L1 publication coverage. Use `history/H.ssz`, `history/H.header.rlp`, `history/H.witness.rlp` for capacity and `maximum.json` Steps for the penalty. The signed inputs contain the signatures, signer openings and applicable reveal sidecars. Feed the original bytes and the independently authenticated parent to each relation. A missing preimage stops verification. For new tasks fetch private inputs from the authenticated Prepared and installed-history exports described in the [operator guide](../../guides/da-settlement.md#read-prepared-inputs).

**Expected outputs.** `Batches` lists the exact ABI Manifest, ID, DA and State SSZ statements and 152-byte journal. At each height compare canonical unsigned SSZ with the signed source bytes `[16, LE32(source[4:8]))`, then check `Steps` for length, RecordHash, BlockID, ordered authorization roots and both running commitments. Each listed State covers one whole Batch. Verify the intermediate H39 anchor against the H40 signed parent. The [State shard vector](../../../spec/testvectors/da/state-shards.json) checks split proofs. Compute History over the canonical union of consumed facts. Decode `Children` and `Aggregate` routes and inputs as SSZ using the [task schema](../../../spec/da-proven-replay.json). Require exactly one ordered State, DA and public Signature triple per Batch, then one History child. Authenticate all `3M+1` dependencies and the full 896-byte journal.

**Program selection.** `AcceptedPublicValues`, `AcceptedID`, receipt and calldata belong to the development verifier (`proofConfigHash=0x6310a9012f0404be5b512c196e2b11917bac7ea60a433482d64c5ade016cc552`). `NativePublicValues` changes only `[64,96)` to the V1 hash in [settlement-config.json](../../../spec/testvectors/da/settlement-config.json). It is an offline exercise. Child ProgramID, VK and format are synthetic, respectively 32 repeats of the task kind byte, kind + 10 and kind + 20. The aggregate route comes from the same synthetic configuration. Never submit these values as the recorded acceptance. In both journals the independently derived fourth word is `0x49f8a64d1995017ec614590e9eb557a662d9ef7ee44b1a093f189ad08e2fcc9e`.

Run the unchanged positive fixture before each mutation. Keep all independent expectations fixed unless the row specifies a new outer binding.

| Mutation | First required rejection |
|---|---|
| Drop, repeat or swap a capacity entry, then repeat each change on the journals alone with BatchIDs fixed | The delivery inventory fails count, order, uniqueness or journal-to-Manifest binding. |
| Alter an H6 delivery byte | With original hashes, DA fails the affected KZG position. With new packing, KZG, ordered root and BatchID, DA fails the original terminal identity or folds. With full SSZ and the original descriptor, payload authentication fails. |
| Remove a required key, signature or State preimage | Dictionary coverage, Signature verification or State opening fails at the missing input. A second valid signature cannot restore a damaged original pin. |
| Activate V2 at 1001 instead of 1000 for execution times 1002 and 1099 | Witness prefix authentication fails under the approved fourth word. Rebuild the alternative public values, State, DA and Signature contexts and dependencies together: the approved route and schedule still reject the replacement. A V3 suffix at 1100 is outside the V2 Witness. |
| Change a child program, VK or format and rebuild the dependency | Aggregation rejects the unauthorized route even with consistent task identities. A real backend must also reject a substituted child proof at recursive verification. |
| Flip the first byte of word 21 (offset 640) and re-commit the aggregate statement; separately truncate the journal | The State post-anchor fails to close; the short journal fails the exact ABI extent. |

##### External acceptance record

Copy this table for each proposed release. The evidence column is reserved for external results. Keep the inputs, approved budgets, verification commands, observations, artifact locations and decision together. A missing metric needs a reason. Native timings and the development verifier cannot supply these results.

| Gate | Required evidence | Result / artifact | Status |
|---|---|---|---|
| M5.3.11, .12 | Source revision, dependency locks, approved network and route, reproducible builds of all five Guests, ProgramIDs, VKs, formats, setup, immutable adapter and verifier runtime identities. Show where recursive verification compares the actual child network, approved version and fourth word. Test wrong context, substituted proof, key, public values and damaged proof. | | Awaiting external backend |
| M5.3.11, .14c | Target fork, largest legal Record and Batch, incompressible and maximum penalty inputs, full 256-Blob KZG and independent Merkle review, longest Batch list, partial publication rejection, multi-Batch acceptance, Registry upgrade, program replacement and delayed submission. Record actual ProofConfigHash, calldata, transaction and block limits, gas, receipts and finality. | | Unexecuted |
| M5.3.12, .13d | [Per-Batch signature verification](../../guides/da-settlement.md#checking-a-proof-delivery), positive and negative PoPs, historical authorization, missing witnesses, detached proof recovery before settlement, finalized recovery without original PoPs, dictionary and active keys with Publisher and Prover offline, retention constraints. | | Unexecuted |
| M5.3.13f, .14c | Authenticate a specific finalized maximum acceptance; independently recover H/E, both roots, BlockID, requests, Outbox, fees and all consumed L1 facts, including enabled bridge paths. Preserve backend artifacts and differential results. | | Unexecuted |
| DZ12–13, M8 | Record backend, hardware, toolchain, acceleration, fork, heights, Segment layout, Blob and element counts, warmup and rounds. For DA and the complete proof separately measure KZG, padding, Zstd, field reads, SSZ, Keccak/SHA, dictionary, recursion, peak memory, shard padding, proving and verification time, throughput, queue delay, proof bytes, calldata and gas. Include cycles, constraint rows and accelerator calls where supported. Compare each to its approved budget. | | Unexecuted |

### 9.4 Prover Batch Admission and Speculative Proving

The Host checks inputs before allocating expensive workers. Admission records the source, trust level and outstanding dependencies for each frozen Batch or range. It grants no publication or acceptance authority. The Guest and L1 still enforce their full verification rules.

#### 9.4.1 Task Acceptance and Verification Sequence

1. **Admission limits**. Isolate requests by network and instance. Check the transport identity where required. Validate request size, Manifest count, reference count and encoded lengths before admitting work to a bounded queue. Accept only complete frozen candidates or complete Batches recoverable from official DA. Apply the same checks to an authorized publisher.
2. **Manifest and carrier checks**. Validate the approved DA codec and eight-word ABI, recompute BatchID, and check the network, instances, historical routes, height range, both execution times, parent links, resource budgets and ordered Blob count. Obtain each complete original Blob and verify its Ethereum KZG commitment and versioned hash, either by recomputation or through its valid Blob proof. Verify packing, padding, segments, record count, endpoints and ReplayCommitment under §§3–5. A cache entry must identify the exact bytes and approved rules. Discard a mismatching copy and try another source. The DA Guest repeats the complete KZG and replay checks independently. L1 authenticates publication with BLOBHASH and reads the ordered bitmaps at settlement.
3. **Parent and native authentication**. Establish the starting point and predecessor dependencies under §9.4.2. Verify the complete parent anchor and first-record parent identity. Authenticate roles and eligibility from the parent CL root. Check native signatures, header and body commitments, BlockIDs, selection decisions and parent links as soon as their inputs are available. Derive later roles only from verified parent transitions. A publisher key or an unverified signature marker cannot authenticate a historical role. Reuse prior native verification for the exact same inputs, anchors and version. The Host can defer expensive checks to the State Guest subject to the dependency and resource limits below.
4. **Witness preparation**. Obtain the CL SMT and EL MPT paths, code and historical materials for these records and their exact parent under §8.1. Check format, length, root identities and dependencies. Wait for missing data or retrieve the same evidence from another source. The State Guest authenticates all actual reads and updates. The History Guest authenticates all consumed facts.
5. **Persistent tasks and proving**. Persist the exact Batch contexts, input identities, verified data, dependencies, parent authentication status and retention duties before scheduling. Use §9.3 TaskIDs for deduplication. Produce the per-Batch triples and one shared History proof. Check the complete range under §9.2. A task remains conditional until all its dependencies hold. Worker failures cannot establish INVALID_PAYLOAD.
6. **Pre-submission review**. Refresh the L1 view, authorization, current Accepted parent, publication masks for every Batch, checkpoint registration, current approval of P and both version boundaries. Match the exact proof and journal, including the ordered full masks, before submitting under §11.2. L1 independently enforces the checks in §9.2.

Publication and proving may proceed concurrently. A notification alone cannot reserve a proving worker. Limit downloads to approved locations and protocols. Prevent requests to unauthorized internal addresses and credential forwarding. Bound transfer bytes and duration, decompression, memory, disk, per-identity and global concurrency, queue depth, retries and speculative lead. Check cheap identities, lengths and parent links first. Isolate repeated bad candidates and apply backoff and alerts per publisher even when BatchIDs differ. Operational quotas must still provide a path for every legal Batch and the worst permitted settlement under §15.2.

#### 9.4.2 Authentication Level and Task Dependencies of Parent StateAnchor

| Parent anchor status | Acceptance and Authentication Rules |
|---|---|
| Current Settlement Parent Anchor | Authenticate the pinned Settlement proxy and runtime code under the verified historical Ethereum state root. Read the network, instance and complete AcceptedRecord from its storage. Recompute AcceptedID using that record’s ProofConfigHash. At H=0 use the tested GenesisAnchor. All fields must be verified, and start=parent.H+1. RPCs, events, height, or self-reported root cannot be used alone. The current Accepted may not be finalized yet, reflecting the actual L1 View identity and reconfigurability. |
| Verified successor before acceptance | Connect the trusted starting anchor to the candidate parent by continuous verified native replay or approved State proofs bound to authenticated Ethereum facts. Check all fields, versions, network, instance and actual endpoints. A local full or archive node may supply verified history. A remote assertion alone carries no authority. The result is a derived L2 anchor. Publication and L1 acceptance remain separate. |
| Conditional parent or internal shard boundary | Record the dependency path from the trusted start to the exact frozen interval and expected full anchor. Within §7.1.2 resource limits, provisionally prove work bound to that parent, BatchID and accumulators. Wait if the path, rules or Witness is missing or the lead budget is exhausted. Keep every dependent result conditional until predecessor verification completes. |

The prover can use a locally verified node to authenticate its starting parent. Remote materials require evidence under independently verified roots. Within each Batch, check both adjacent folds and anchors. Across Batches, check the entire StateAnchor, height and BlockID at every join. The single aggregate must start from the current L1 parent and end at the claimed post-anchor. If a predecessor differs from the provisional parent, discard the conditional result and rebuild affected tasks under the actual history. Preserve the original task and proof identities. A signing or Accepted-finalized conflict follows §13.2.

#### 9.4.3 State separation, asynchronous submission, and invalidation handling

```text
Prepared / independently recovered frozen Batch
    -> admission: manifest + blob/replay + parent/dependencies + witness checks
    -> Scheduled / Proving -> Verified proof (possibly conditional)
    -> ready for submission only if:
       verified input/dependency chain + exact current L1 parent
       + complete canonical bitmap for each Batch + approved History route
       + valid range proof + enabled P + current submitter authorization
    -> Submitted -> observed actual Accepted -> independent Finality
```

The Publisher may archive or publish independently while DA, State, signature and History work proceeds. A History proof prepared before registration remains conditional on that exact registration. Track proof verification, parent dependencies, publication, checkpoint registration and submission authority separately. Publication establishes the carrier's presence on L1. A locally verified Artifact establishes its precise statement under the approved verifier. Recompute readiness from these observations at the current L1 view. Submission can precede Ethereum finality. Accepted-finalized still requires §12.

- **Recovery**. Persist tasks under the network and Settlement instance, individual BatchID or range BatchCommitment, complete parent anchor, version and dependencies. Preserve the ordered list and original bytes. Persist recoverable inputs before accepting task metadata. On restart recheck identity, approvals, dependencies, artifacts and the L1 view. Equivalent notifications and role rotations do not change the task. A changed checkpoint or program creates new identities for affected tasks only.
- **Missing inputs and failures**. Wait for the missing data, publication, predecessor proof or registration. Retry without advancing Accepted height or blocking independent work and legitimate L2 production. Reject deterministic format, commitment, signature or STF mismatches. Local I/O failures, timeouts and CPU or GPU limits do not justify penalties. Classify acceptance failures under Appendix A. Enter SAFETY_HALT for actual native signing or finality conflicts.
- **Reorg or competing acceptance**. Recheck the canonical parent, all publications, registration, program status, authorization and predecessor dependencies. Withdraw submission readiness where any prerequisite changed. Reuse verified work only when the exact inputs and route remain valid. Mark a mismatched range STALE_PARENT and rebuild under §7.1.2. Never edit a frozen Batch or claim an arbitrary suffix. If the new Accepted endpoint equals the full parent of a later frozen Batch, that Batch can be reused after its other checks pass. Preserve real history and signing obligations.

## 10. Ethereum History Proof

### 10.1 Validation and Replaceable Witness During Production

Under Main Specification §1.6 the L1Anchor binds a single Ethereum observation. Its fields include the Beacon block root and slot, execution hash and number, state root, timestamp, base fee, Blob base fee, fork version and domain. Verify the initial anchor before the first L2 height. Before signing an Open the Validator independently authenticates the parent, the UPDATE or INHERIT choice and the candidate against Ethereum consensus and execution finality. The Sequencer independently checks that source and candidate pre-execution before signing its Bid. Every replay verifies the actual signed plan.

For each H > 0, State authenticates the DA parameters and Published Anchor at H−1, derives [DAGasPrice](../protocol/execution.md#39-parent-state-l1-cost-pricing-native-parameters-and-l1anchor-updates) and checks the ResultBody field before any CL-only exit. A matching DA fold and valid signatures alone cannot establish pricing. Apply the derived price to NORMAL transactions even when the block publishes an UPDATE.

INHERIT may retain an anchor indefinitely. An UPDATE must advance both the finalized Beacon slot and the execution block number. It may skip intervening blocks. Derive fees from the authenticated execution header under its historical fork. Reject a mix of fields from different headers, self-reported RPC prices, optimistic or forced updates and committee evidence without an authenticated starting point.

Signatures, BlockIDs and Payload commitments bind the anchor and its use in the protocol. Auxiliary History Witnesses are outside the signed commitments and required replay bytes. A producer, node or prover may reacquire a Witness proving the very same fact. Preserve the signed plan, candidate, parent and successor states and original transaction bytes, including any MPT or IMT calldata. Later history evidence cannot establish the actual UTC time, freshness or finality known at signing. Nodes still need the approved Ethereum weak-subjectivity starting point and independent CL and EL verification.

### 10.2 History Facts Set

Each State shard records its starting parent L1Anchor, every actual UPDATE including a candidate that ends in a CL-only result, and the facts consumed during retries. INHERIT reuses the parent. State verifies the full header and all derived fields. The shared fact identifies that exact header by its Ethereum execution hash, slot and Beacon block root. Historical MPT and IMT reads under L1Origin remain State business logic.

For the Ethereum anchor type, sort facts by increasing slot and collapse exact duplicates. Reject empty sets, zero roots, zero execution hashes and same-slot conflicts. Apply the same normalization at shard, Batch and range scope. Each union must use the opened facts of all its verified children. The one-byte type tag is `0x01`. Counts and slots are unsigned big-endian uint64 without ABI padding.

```text
entry = BE64(slot) || BeaconBlockRoot || ExecutionHash
Authentication = K(D("METIS_HISTORY_FACTS_V1") || NetworkInstanceID ||
                   EthereumExecutionGenesisHash || 0x01 || BE64(uniqueCount) ||
                   entry[0] || ... || entry[uniqueCount - 1])
```

The [shared facts vector](../../../spec/testvectors/da/history-facts.json) covers unsorted input and duplicates within and across Batches. The History statement uses the range union as `Facts`.

The complete range uses one authenticated Ethereum Finalized Beacon Checkpoint. Reject a checkpoint older than the greatest required slot. If the slots coincide, require the exact registered Beacon block root. Earlier facts require the full historical path. The History Guest verifies canonical Beacon membership and the SSZ association with the completed execution hash. For each historical opening it hashes the exact RLP header and matches that hash to the fact. State independently authenticates the execution header, state root, fees and signed plan. The joined statements must bind the same hash. UPDATE requires strict execution-number order on this canonical chain without individual proofs of every intermediate header. A builder commitment or self-reported state root cannot establish completion.

### 10.3 L1HistoryRegistry

EIP-4788 supplies a parent Beacon block root for an execution timestamp. Finality requires a separate proof. The 8,191-entry circular buffer expires, so the Registry persists authenticated checkpoint identities. Anyone can submit valid evidence. No business administrator can set a checkpoint root. The Registry authenticates each submission through the following steps.

```text
registerFinalizedCheckpoint(timestamp, observed, epoch, finalized, branch):
    root = EIP4788.get(timestamp)  // Actual execution timestamp; strict success and precise identity
    verify canonical Beacon Block/Header and state_root under root
    verify finalized_checkpoint(epoch, checkpoint_root) under authenticated state_root
    verify actual finalized Beacon Block/Header under checkpoint_root
    derive checkpoint slot, state_root, fork and complete checkpoint identity
    verify supported historical schema and network domain
    write checkpointVersions[id] = HistoryVersion once, preserving existing registrations
```

The [Registry preimage](../contracts/settlement.md#61-l1historyregistry-p0) contains the hashed domain `METIS_HISTORY_CHECKPOINT_V1`, Ethereum execution genesis hash, Registry instance, epoch, finalized slot, Beacon block and state roots and HistoryVersion. Hash all eight static ABI words (256 bytes). The last word contains 28 zero bytes followed by the big-endian uint32 version. Recompute the digest from the Witness and match it to the registered ID in `[224,256)` of the 896-byte journal. Match the registered version and reject zero, unknown versions and mismatched instances.

The authorized History program and VK bind a table keyed by Ethereum execution genesis and HistoryVersion. Each supported pair selects the preset and Gloas SSZ layout. Neither the Host nor the Witness supplies these rules. Registry implementations maintain their own approved constants. Verify agreement independently for every deployment and upgrade.

For example, an independent H1 to H2 upgrade at Metis V1 may leave several enabled P entries for V1/H1 and add an approved V1/H2 entry. The original H1 checkpoint keeps H1 under its original ID. New H2 registrations commit H2 in word eight. An H2 program cannot stand in for H1 by changing the Witness. Retain the historical programs, VKs and rule sets for replay. A compatible proxy upgrade preserves existing mappings. A later Metis V2 activation controls execution times independently of Registry upgrades and program approvals.

The [Rust development program](../../../crates/protocol/src/l1/history.rs) freezes the development and Hoodi Ethereum genesis hashes and their respective H1 rules. It rejects unapproved network and version pairs. [Tests](../../../crates/protocol/src/l1/history/tests.rs) use isolated rules for both presets and an independent H2. These test rules do not approve a production H2 or supply a production Guest.

Require Gloas and Amsterdam at genesis on development networks. Only the [pinned Hoodi profile](../../../spec/protocol/hoodi.json) admits a post-upgrade bootstrap. Require the registration, historical Beacon facts and executed parent to satisfy the approved Gloas and Amsterdam bounds. Reject a pre-upgrade parent even if its child is Gloas. The observation proves the finalized root at generalized index 735 with nine siblings. Skipped slots can place the finalized header before the epoch boundary. Verify Beacon SSZ paths under the selected preset (8 or 32 slots per epoch), including historical summaries and the completed execution parent under Gloas. Reject unknown forks, malformed branches, incorrect indices, forged epochs or slots and substituted roots. Require the same facts digest as the State aggregate.

Authenticate the pinned Registry proxy runtime and `checkpointVersions[id]` under its proven storage root. Preserve the original rules and programs after a compatible upgrade. [ProxyAdmin governance](../protocol/versions.md#governed-l1-proxies) is responsible for implementation approval and historical compatibility. See the [shared checkpoint vector](../../../spec/testvectors/da/history-checkpoint.json).

Prove earlier Beacon membership under the checkpoint's actual state root. For the supported post-Capella genesis, let `W` be 8,192 slots for mainnet or 64 for minimal. Use `block_roots[slot % W]` while `checkpointSlot - slot <= W`. Beyond the window verify the historical summary at `floor(slot / W)`, its block-root vector at `slot % W` and the SSZ list length `floor(checkpointSlot / W)`. The Gloas state indices are 352 for block roots and 2950 for historical summaries. Open the executed parent hash at body index 2856. For the registered block itself, the State fact must already bind an authenticated execution header. Checking a hash against the registered block proves membership only. Use the complete RLP header for historical openings. The bid’s own payload hash cannot substitute for it. The [shared openings](../../../spec/testvectors/checkpoint-history) include recent registrations for both presets and a live historical registration for minimal. [Typed SSZ tests](../../../l1source/checkpoint/history_test.go) check both presets at distances `W` and `W + 1`.

A later checkpoint can replace an expired starting point only with a provable path to every required fact. Reject unsupported historical layouts. Production activation requires verified starting points, supported history ranges, Registry upgrades, retention and recovery after a prolonged registration outage.

### 10.4 HistoryRegistry Registration and Operation

The offline `metis-da settlement checkpoint` command builds and verifies Ethereum execution openings and specific Accepted records. Supply `--checkpoint-id` and `--history-version` from the independently authenticated Registry mapping, `--registration` for its preimage and `--ethereum-genesis-hash` and `--preset` from the approved local network rules. These native verifier inputs are operator trust decisions. The proof program selects its own approved rules internally.

T17F defines checkpoint authentication, coverage and native verification. T21 operates the registration account, ETH budget, durable task journal and shared history collection. Registration remains public. Proof-only Executors consume the same materials as nodes without a signing key.

- **Select a checkpoint**. Cover every fact in the range or every historical Settlement state needed for a specific Accepted endpoint. Prefer an existing registration with a verified path. Otherwise acquire registration evidence within the EIP-4788 window. Bind the Ethereum network, Registry instance, checkpoint ID, actual registration version, required facts and evidence. Share a registration across tasks only after checking each task’s coverage.
- **Persist and submit**. Before broadcasting, durably record the preimage, task, submission intent, account, nonce, budget and exact signed transaction. Recover signing requests and potentially broadcast obligations under the TxManager and Signer rules. For an uncertain outcome, inspect the canonical account nonce, transaction, receipt and Registry entry before retrying. A timeout cannot free a nonce. Reuse a matching canonical registration. A broadcast alone leaves registration pending.
- **Recover from a reorg**. Record the block and transaction identities for inclusion, current registration and Ethereum finality separately. If an unfinalized registration disappears, withdraw its readiness and restore its pending task. Recheck current evidence before retrying. Consumers independently verify registration at their own entry point. Executors require finalized registration before permanent publication under §12.1. Preserve evidence and halt on a true finality conflict. A different checkpoint requires the affected History, native endpoint and aggregation tasks to be recomputed under §9.3. Preserve the ordered frozen Batches, historical facts and old proof identities.
- **Operate and archive**. T21 monitors request backlog and age, remaining EIP-4788 window, account balances and nonces, transaction and registration status, supported routes and evidence availability. Bound retries and alert operators. Preserve checkpoint preimages, first-authentication evidence and required historical material. After an outage select a fresh starting point and reconstruct each affected path. If a legitimate path is unavailable, block dependent proofs, acceptances and services. For DZ08, DZ11 and DZ13 record the responsible operator, budget, account, start and recovery commands, task and evidence IDs, before and after checks, idempotence, reorg handling and alerts. Exercise registration within the window, across eviction and after a prolonged outage.

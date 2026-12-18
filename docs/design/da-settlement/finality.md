# Settlement, Finality, and Recovery

[DA, Proof and Settlement Specification](README.md) / [Design Audit Index](../README.md)

Trace finality from specific Accepted records, node labels, and double-root recovery.

Implementation entry: [contracts/contracts/l1/L1Settlement.sol](../../../contracts/contracts/l1/L1Settlement.sol) / [node/settlement.go](../../../node/settlement.go) / [snapshot/authenticate.go](../../../snapshot/authenticate.go). Development evidence: [M5 Continuous Settlement and Specific Record Finality](../../plans/m5.md#continuous-settlement-and-record-specific-finality) / [M5 Dual Roots Snapshot and Post-Anchoring Replay](../../plans/m5.md#dual-root-snapshot-and-post-anchor-replay).

## 11. L1Settlement Contract Specification

### 11.1 Authoritative Status and Permissions

L1Settlement manages DA publication and Accepted state; verifier is deployed independently, with HistoryRegistry/AcceptedFinalityVerifier also independent. Logical Solidity state (layout, ABI, and precise types to be Profile):

```solidity
mapping(address => bool) authorizedDAPublishers;
mapping(address => bool) authorizedProvers;
// Each set bit authenticates one manifest position.
mapping(bytes32 => uint256) publishedBitmap;
struct AcceptedRecord {
    bytes32 batchID;
    bytes32 settlementProfileID;
    StateAnchor postAnchor;
}
uint64 latestAcceptedHeight;
mapping(uint64 => AcceptedRecord) acceptedRecords;
```

The deployed configuration binds the GenesisAnchor and SettlementInstanceID. Genesis supplies the initial anchor, and Accepted records begin at nonzero batch endpoints. For the implemented fresh deployment, `currentAnchor()` derives H=0, E=0 and an absent Outbox from the four stored Genesis commitments before the first acceptance. After that, the cursor identifies the immutable Accepted record at the range endpoint. The AcceptedID uses the format `Keccak256(abi.encode(Keccak256("METIS_ACCEPTED_V1"), NetworkInstanceID, SettlementInstanceID, batchID, settlementProfileID, postAnchor))`; the start/parent/Blob sequences are bound by the Manifest of the BatchID, and the specific Accepted authentication is derived from this immutable record. There is no root/cursor write allowed by an administrator. The Owner undergoes a two-stage transition, is non-zero, and does not renounce; `setDAPublisher` and `setProver` are independent collections and events, which are not synchronized from the L2 Registry, and neither DAAdmin nor ProverAdmin are added. The msg.sender is directly checked, and the wrapper is authorized to be checked with its own address; unauthorized wrappers do not have permission for external callers. The right to revoke publication does not revoke the historical Publication; the right to revoke Prover does not revoke the legitimate historical Accepted; without authorization, new publication/acceptance is not possible. The ordinary authorization management on L1 does not alter the protocol upgrade permissions.

### 11.2 Acceptance Algorithm

```text
acceptRange(claim, proof):
    require authorizedProvers[msg.sender]
    parent = currentAnchor()
    post = claim.post
    require post.consensus_height > parent.consensus_height
    require valid H/E bounds, CL-only inheritance and Outbox transition
    require approved HistoryRegistry authenticates exact claim.historyCheckpointID
    config = the proof configuration, which must be set
    require claim.batches names 1 to 64 Batches
    require post.consensus_height - parent.consensus_height <= 1024
    require publishedBitmap[id] != 0 for every id in claim.batches
    batch = Keccak256(DOMAIN ‖ number of IDs ‖ claim.batches) (the commitment below)
    construct ProofValues from own network, instance, profile and address, batch and the rest of the
        claim, config's rollup configuration hash and child program key commitments, parent and post
    require the Ziren verifier accepts the proof under config.aggregationVkey over the exact ProofValues
    store immutable AcceptedRecord(batch, profile, post) at post.consensus_height
    advance latestAcceptedHeight atomically
    emit RangeAccepted(parent.H + 1, post.H, AcceptedID, batch, claim.batches, parentAnchor, postAnchor)
```

One call accepts one or more complete contiguous Batches. `claim.batches` lists their BatchIDs in height order. The contract commits to the list as `Keccak256(DOMAIN ‖ n ‖ id_0 ‖ … ‖ id_{n-1})`, with `DOMAIN` the Keccak-256 of `METIS_BATCHES_V2` and the number `n` of the IDs as a 32-byte word. The number and the fixed width of the IDs make the encoding injective: two lists have the same commitment only if they are the same list. The commitment to one Batch is therefore not its BatchID, and no value stands in a list for the Batches it commits to. `claim.replay` commits to the ordered ReplayCommitments by a fold: the first value, then `Keccak256(abi.encode(DOMAIN, previous, next))` for each further Batch, with `DOMAIN` the Keccak-256 of `METIS_REPLAYS_V1`; for one Batch it is its ReplayCommitment. Interior Batch endpoints have no Accepted record.

The Accepted record carries the commitment only. `RangeAccepted` carries the commitment and names the Batches, so a reader takes them from the event and checks that they have the commitment. The list is the only one with that commitment, whatever is registered: this follows from the encoding and needs no lookup. The contract also requires every listed ID to be a registered Batch, one with a nonzero `publishedBitmap`, so that a reader can resolve each of them. A list of Batches that are not completely published or not contiguous has no proof.

One settlement names at most 64 Batches (`MAX_SETTLED_BATCHES`) and advances at most 1,024 consensus heights (`MAX_SETTLED_HEIGHTS`). These are the limits within which a node recovers a settlement as one range: its Manifests fit the bounded reply that carries them to a peer, and its heights fit one signature synchronization.

The contract does not receive the Manifests or KZG openings. The approved proof takes over these checks for every Batch of the claim: the Manifest against the network, codec, limits and source Profile schedule; contiguity from the parent anchor to the post-anchor through each `parentBlockID` and `lastBlockID`; every Blob against the position-bound root its BatchID commits to; and complete publication. For publication it reads `publishedBitmap[BatchID]` in the Settlement's own storage under the execution state root of the history checkpoint's Ethereum block and requires `(1 << N) - 1`. A bit is never cleared, so what the proof read still holds at acceptance. The transaction grows by one word for each Batch, and not with their Blobs.

Any failure will trigger a rollback of the entire call, with no PendingAccepted, challenge period, or manual approval. The verification entry prevents external calls from re-entering and errors; Verifier routing is used for controlled verification calls. The system must not show a semi-accepted state before or after a unique atomic commit. Multiple authorizations exist; only a complete Batch that meets the current cursor and parent anchor can succeed at the same time. Duplicate acceptations, jumps and partial Batches are all rejected. Several complete contiguous Batches can be accepted in one call. The competitive release does not equal the fork selection rules. If an accepted H causes the local Batch prefix to expire, the remaining unaccepted history that has not been covered by a valid continuous task will be replanned according to §7.1.2, without retaining the old Batch acceptance. The authorization Prover can use the historical registrations of other authorization DA Publishers without additional DA rights. The proof calculator can be different from the submitter.

Acceptance can occur before Ethereum marks its transaction Safe or finalized. If the necessary checkpoint registration, approval routing, or historical evidence for State/History Proof is missing, acceptRange must be rejected; legitimate L2 production and DA releases that do not rely on the missing items can continue. The L1 reorganization allows for the revocation of unfinalized Publication/Accepted items. Nodes and operators will rebuild the index based on the actual L1, without rolling back the authenticated history or Signer of the L2. An invalid L1 or proof cannot be bypassed through the owner's permissions.

The Go Submitter uses the configured full Ethereum CL/EL pair to select its live execution view. It checks the approved Settlement deployment and reads its latest Accepted anchor at a single canonical block hash. This view guides Batch preparation and publication. Safe and finalized authentication use their separate reference and evidence requirements.

## 12. Accepted Finality Verification

The standalone `L1AcceptedFinalityVerifier` uses a shared history verification library with §10, a dedicated Accepted Finality Guest, and a protected, independent versioning verifier. The public authentication entry does not require DA Publisher or Prover permissions; it verifies historically immutable facts without creating new Accepteds.

```solidity
function authenticateAcceptedFinality(bytes32 acceptedID,
    bytes32 historyCheckpointID, bytes calldata proof) external;
function isAcceptedFinalized(bytes32 acceptedID) external view returns (bool);
```

Logical authentication: Check the precise HistoryRegistry checkpoint. The Guest recalculates the checkpointID from the actual full checkpoint field, and authenticates the true final Ethereum Execution StateRoot. It authenticates the complete MPT Proof of L1Settlement historical accounts, addresses/instances, code identities, applicable actual proxy implementations, and Storage Layout. Verify specific non-empty AcceptedRecord (H>0, the record exists and the slot matches postAnchor.H), BatchID, Settlement Profile, and all StateAnchor fields from the corresponding acceptedRecords slot. Recalculate the AcceptedID independently. GenesisAnchor does not constitute an Accepted record. Finally, the public values bind the network, contracts/instances, checkpoint, and acceptedID. L1 stores this fact in a permanently idempotent cache after verification by the approved program. When bridge consumption occurs, specific CL/EL/Outbox anchors are bound through the determined AcceptedRecord and authenticated ID. It is not allowed to only check the latest height, events, receipts, the current accepted flag, fixed waiting time, or RPC tags. The Cache only authenticates this immutable historical record, without verifying the current mutable permissions or fund status. The same new acceptRange cannot immediately prove its Finality; previously independently authenticated records can be reused.

M→E: The current Epoch root originates from a specific Accepted-finalized Outbox checkpoint; sealed or closed historical roots and refund final states can be authenticated via the actual historical MPT under the Accepted EVMStateRoot in accordance with Main Spec §§6.7 and §6.10. The bridge still verifies message membership, as well as current consumption/assets/authorizations and refund exclusivity. E→M: L2 Earn/Claim/Mint and OperationsVault withdrawals do not wait for per-transaction L1 finalization. BootstrapProof must prove a specific Accepted-finalized record with cumulative `E > GenesisE`; the bridge is disabled first, with the target receiver preparing ahead of the source sender; it does not rely on the bridge itself being activated. Old chain migrations only inherit an independent Genesis State and cannot reuse the Accepted/Blob cursors from the old chain.

### 12.1 Executor Certification Material Provider Interface

Comply with the [Executor specification](../executor/README.md) §2/§5/§6. DA/ZK shall retain the unique Accepted Finality Guest/Verifier and HistoryRegistry authority; no full ZK algorithm will be replicated within Executor. Logical interface (precise API/encoding pending freeze):

| Entry | Input → Output |
|---|---|
| `ReadAcceptedRecord` | Specific AcceptedID/Historical L1 View → Complete and accurate AcceptedRecord, StateAnchor, and L1 authentication references; does not use the maximum H as a substitute for identity |
| `RequestAcceptedFinalityEvidence` | Specific AcceptedID, Approval History/Verifier Profile, Applicable Checkpoint → Reusable Independent Proof Task and Verifiable Product or Classification Failure |
| `GetAcceptedFinalityEvidence` | Exact Task/AcceptedID and checkpoint/Profile → Complete Proof, public values, registered references, and true verifiable dependencies; not tied to future transaction senders |

Only specific Accepted and actual historical evidence that has been truly finalized can be considered valid. This is consistent with the task identity/product verification in §9.3, and cannot be replaced by unfinalized Accepted, FinalityTracker self-report, events, or missing states. The generation of Proof, historical fact verification, and the separation of on-chain submission from `authenticateAcceptedFinality` are required. The Executor/public can request and verify valid credentials without needing `authorizedProvers`, and do not obtain `acceptRange` permissions. The registration by HistoryRegistry, as per §10.4, is provided by T17F/T21 with a certification interface and actual operation; legitimate registered checkpoints and historical routes must be preserved. Proof-only Executors do not need to hold an L1 private key. The public RootRef release uses a finalized registration verification process; specific Accepted Finality/RootIdentity on-chain verification is required as needed, and there is no need for the DA Tool to send certification transactions for each RootRef. Cached facts still need to retain the original preimage of the first certification and verifiable archive. The same Accepted can support multiple current/archived/closed instance roots and refund MPTs.

When the exclusive product, registration, routing, and historical materials associated with Executor RootRef or Accepted Finality are missing, only the release, authentication, payment, or activation that depend on these items are blocked; legal NORMAL and core DA/Settlement that do not rely on these missing items remain unaffected. If the shared HistoryRegistry, historical routing, or evidence are essential inputs for this State/History Proof, the acceptRange must be rejected according to §11.2 in case of the missing item; legal L2 production and DA releases that do not depend on the missing item can continue. The core bootstrap-first model does not rely on the Executor service, but the formal bridge still needs to obtain the Accepted-finalized authentication required by the specific BootstrapProof. Actually incorporated ordinary calldata continues to be fully authenticated according to §3/§8; Tile/RootRef/CDN are not official DA, StateAnchor, or new public proof inputs.
## 13. Node synchronization, Safe Head, and FinalityTracker

### 13.1 Installed settlement anchors

| Progress | Authority |
| --- | --- |
| Local | The jointly installed CL/EL Common Head |
| Accepted | A specific L1Settlement record observed on the primary canonical execution view |
| Safe | The highest Accepted record proved under the common Ethereum Safe execution state root and matched to local installation |
| Finalized | The highest locally installed Accepted record independently authenticated by Ethereum finality and the approved HistoryRegistry |

The common Safe view inherits the authenticated finalized execution anchor. Each independently operated CL/EL pair caps its view at the fully executed justified checkpoint and its canonical EL Safe header. The verifier pins an execution block hash, opens the approved proxy, implementation and Accepted storage against its state root, then confirms the view again. The Accepted BatchID authenticates the Manifest preimage used to locate the preceding endpoint when the latest record cannot be used. L1 reorganization can withdraw Safe while retaining authenticated finalized evidence.

The standard EVM tags resolve the chosen endpoint to its actual installed execution block, including CL-only endpoints that inherit E. The finalized endpoint is the lower bound for effective Safe. Local matches include BlockID, CL and EL roots, execution hash, and Outbox. A contradiction with authenticated finality halts affected node operations. The native settlement view includes Safe, SafeID, SafeView, Accepted, and Finalized. Settlement proof verification uses the node’s own L1 sources and approved authority.

### 13.2 Independent official DA replay

Replay locates the Manifest and published positions by BatchID in canonical L1 history. Each successful publication must follow the registration and precede the concrete acceptance, ordered by block, transaction and receipt log. A publication's count equals the entire type-3 transaction's ordered hash count. Each transaction hash belongs to position `offset + j` and overlapping positions must agree. Fill every position, rebuild the ordered root, and then authenticate bytes fetched by BatchID and position. Archives and Beacon sources may provide equivalent copies of the same authenticated position. Historical receipt and transaction proofs determine the location and the expected versioned hash. Each downloaded Blob is checked against that hash.

Finalized replay opens the specific Accepted record and approved proxy route against the finalized L1 state root. Parent-linked execution headers connect publication blocks to that authenticated endpoint. The execution header's transaction and receipt roots verify the events and actual Blob hashes, including calls forwarded through wrappers. Safe replay uses the same carrier checks, verifies the complete post-anchor in its temporary workspace, and reconfirms the sampled common Safe block before reporting. Finalized replay installs only after the full requested prefix matches all Accepted anchors. Missing data blocks recovery. Contradictions with independently authenticated Metis history enter SAFETY_HALT.

## 14. Archive, Snapshot, and Recovery

### 14.1 Long-term recoverability

| Component | Save responsibilities |
|---|---|
| Full Node | Current CL/EL status, required historical and recovery data; pruning can be performed after verifying reachability |
| Archive Node | Historical state/Preimage and the reconstructable Witness, as well as the original signing responsibility data, are preserved according to the main specification |
| DA Tool / Builder | Specification for preimages dependent on unfrozen candidates and in-transit frozen tasks, including Record stream or verifiable preimages with clear responsibilities for durable retention, acceptance/waiting/encrypted recovery metadata (§14.2) |
| DA Archive | Complete original Blob/Commitment/Versioned Hash, Manifest, Replay, Publication transactions/block identity, actual Profile/verification program, necessary historical proof, and Accepted/Finality data |
| HistoryRegistry Registration Operation (T21) | §10.4 Requirements/precise checkpoint identity, initial authentication preimage, transaction intent/signature/nonce/specification inclusion and registration status, historical recovery materials and operation records; T17F provides authentication and interfaces |
| Executor Service (Independent) | For special projects, permanently store published Tile/Envelope/RootRef/authentication evidence, allowing reuse of verifiable historical archive; coordinate with the source GC for necessary preimages, without replacing the DA Archive or the source's historical authority |

The Submitter writes the canonical Manifest and every exact original Blob to every configured S3 archive before it can broadcast a publication transaction. Conditional writes are reconciled by reading the exact bytes. Released objects are kept for long-term recovery. After release, it includes the actual L1 source and authentication evidence. Content addressing works with HTTP/Object Storage/CDN/Independent Mirrors; downloads are based on object domain, length, content Hash, KZG, and historical authoritative verification. The archive does not produce consensus or payment authority. Only after having at least independent redundant archives and recovery evidence is it allowed to prune a single copy; service coverage, retention policies, auditing, and failure alerts are operational barriers, and there is no guarantee of unlimited data access. Historical references cannot refer only to private APIs. Signing responsibilities are separate from the minimum data required for published canonical DA. Local obligations such as failed recovery rounds and pending bids must be retained even when omitted from published DA.

Before acceptance by Builder, it must be ensured that the original specification Record meets the conditions for durable storage or reliable retrieval; initially, the DA Tool directly performs durable storage of the specification Record stream. If node/archival object references are used in place of the local original, there must be a durable retention mechanism coordinated with the source GC/cropping (such as explicit pinning/refcounting or equivalent retention protocols), linking to the actual H, BlockID/CommitID, specification length, and content identity, with verification of actual accessibility; merely storing a Hash or a retrievable address without a retention commitment is insufficient. The retention responsibility extends from before acceptance until it is confirmed that other verified durable copies meeting recovery and redundancy requirements exist and that related tasks have been safely transferred; Prepared/broadcast/temporarily Accepted states or local cursor advancement do not constitute permission to delete. During candidate abandonment, competitive replacement, and Reorg, it is also necessary to ensure that remaining historical/frozen tasks can still be recovered, to avoid the inability to rebuild after the active Encoder state is lost or to prevent gaps between source node GC and the transfer of retention responsibilities.

The Snapshot acceleration sync only accepts certified Accepted-finalized StateAnchor. It independently recalculates the CL SMT/EL MPT two roots and feasibility, and authenticates the Header/BlockID, execution hash, Outbox, native economy, permissions, bridge state, and necessary historical inputs for further execution (such as BLOCKHASH window and authenticated parent L1Anchor). The dual roots do not authenticate the historical Header separately; they verify historical data based on the actual state anchor and the specification parent chain, as well as verifiable archive validation. Without sufficient data, no execution or signing is initiated. After confirming no authenticated historical conflicts and unresolved signer/CommitID responsibilities are resolved safely, a joint durable installation checkpoint is performed without re-executing payments or historical conversions; subsequently, H+1 Replay is carried out. A checkpoint install verifies the specific Accepted endpoint. Complete Batch verification is established by independent DA replay. The actual execution anchor that has been installed and has a certified Finality, can participate in the standard RPC finalized/safe mapping according to §13.1. The responsibilities of the Signer are not affected by Snapshot rollback; all historical Witnesses and Replays are still restored via archive authentication.

### 14.2 Independent State Machine

```text
Builder: Collecting -> SealSegment -> DecideBatch -> FinalizeBatch -> Prepared
         ^                             | continue (next segment)
         +-----------------------------+
Publisher: Prepared -> Archived -> Broadcast -> Included
                      ^          retry/reorg -> Broadcast
Prover: Admission -> Scheduled -> Proving -> Verified -> Submitted
                          ^          | retry                  | observe actual Accepted
```

Builder and Publisher use a DA Tool independent of the node’s CL/EL DB for durable task data. Batches that have not been prepared through Collecting/SealSegment/DecideBatch/FinalizeBatch do not have a formal release status. Recovery is based on a verified common Commit specification record, or on a preimage reference, profile, parent-child relationships, acceptance scope, waiting start/timeout, and selected task chain that meets the retention requirements of §14.1. If the cached sealed Segment exists, its range, Header, length, and content summary must be recorded as durable, and verified against the corresponding specification record before reuse. The preimage can be recovered first via durability, and then its acceptance status, range, and retention responsibilities are atomically recorded. The acceptance retry is idempotent for the same H, and Records that have not been accepted remain pending. After a crash, incomplete or unreliable activity compression streams are discarded, and continuous Records are recovered from the last valid sealed Segment boundary, or the entire unfrozen Batch is rebuilt from scratch. There is no requirement for the private Encoder internal state of the persistent database. Rebuilding may produce different compression bytes, and recompression during a fault does not violate normal incremental path requirements. If the necessary preimage is not available, an alert and recovery are triggered, without skipping the H.

After a restart and L1 View update, follow §7.1.2 to re-authenticate the actual accepted parent anchor, verify the integrity of the frozen task, rebuild the continuous coverage, and perform BuildCursor. Then decide whether to resume the active candidate or plan a new approach. Do not use the last local height or the maximum task tail height to cover any gaps. The atomic prepared conversion must be associated with the final range, Manifest/BatchID, all original Blobs, and shard locations of the selected local task chain. Large objects must be written in a durable manner and verified for readability before submitting task metadata. Do not advance the cursor to a non-durable output. Once persistent freezing is successful, the original immutable publishing recovery path is entered. Do not re-compress or use different bytes for the same BatchID. Expired tasks are removed from the current coverage, but the still-dependent frozen products or preimages (§14.1) are not deleted. After Reorg, the task can be re-included as a complete and valid task by checking against the current actual parent anchor. The recovery process does not change the acceptance rules of the chain.

At initial acceptance, the durability record waits for a starting point/budget; during operation, an independent Timer is maintained using monotonic timing or an equivalent mechanism. Upon restart, the remaining budget is resumed from the saved duration (downtime is included), without restarting the cycle from scratch. If the system time is adjusted/restored and the remaining budget cannot be reliably determined, non-empty candidates are conservatively treated as expired, and waiting is not extended. After stopping new acceptances, recovery/sealing is performed based on the full record boundary. Retrying or rebuilding original candidates must not circumvent the expired collection budget through re-planning; the areas that truly require replacement are still re-planned based on continuous history and actual resources. Timing and failures during collection, finalization, and release phases are recorded separately (§7.1.1), and local timers or clocks are not used as sources for consensus time or L1 release deadlines.

Publisher: An independent Pebble v2 task database (isolated from node CL/EL DB), with large object content addressing. First, archive and durably persist the frozen Manifest, Blobs, and segments, as well as the nonce, exact signed transactions, and submission intent, before broadcasting. If the response is lost, check the actual nonce/receipt/transaction/canonical chain. A fee replacement with the same content, republication of missing segments, or continuation by another authorized Publisher is permitted; do not include new Blob content in the old BatchID. Restarting restores from durable records and the current canonical L1 view, and unfinalized Inclusion can be rolled back. Changes to authorization, insufficient funds, nonce competition, and L1 reorgs are reported separately; neither Safe nor Accepted progress is advanced due to successful local broadcasting. After the authorization is revoked, only the still authorized entity can perform new operations.
The Go Publisher can reuse the general `txmanager` / `signer` (Local Keystore, AWS KMS) libraries for the Executor special feature; it also retains the exclusive DA account, Blob/Sidecar/segment preimage, task library, and publishing semantics. It cannot reuse the standard Executor trading strategy to avoid weakening the frozen DA publishing responsibilities or historical authorizations.

Prover implements an independent acceptance index, a persistent DAG, and an Artifact library according to §7.3/§9.4. After a crash, it can reuse artifacts after verifying the artifact and input IDs, approved program identity, conditional parent-anchor dependencies, and retention obligations. If it fails, it can be retried. Before submission, check the current authorization, official publication, History checkpoint, and the Accepted parent anchor again. If the submission response is unknown, recovery is performed based on on-chain facts. When the same Batch is accepted on the canonical chain, the local task is marked as completed, and the acceptRange call is not repeated. If a competing Batch causes the parent anchor to expire, the task is marked as no longer available for submission, and the remaining Range is replanned. After L1 Reorg, the Proof that still matches the original input can be reused, but the canonical publication/History registration and parent anchor need to be rechecked. There are no cross-process distributed transactions. Operation suspension/upgrade can be executed independently, without affecting the frozen Batch, real history, or node signing responsibilities.

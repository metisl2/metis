# Protocol Boundaries for DA and Settlement

[Native Protocol Specification](README.md) / [Design Audit Index](../README.md)

Verify the binding between the original height, execution height, and the accepted records.

Implementation entry: [da/record.go](../../../da/record.go) / [protocol/settlement.go](../../../protocol/settlement.go) / [node/settlement.go](../../../node/settlement.go). Development evidence: [M5 Continuous Settlement and Specific Records Finality](../../plans/m5.md#continuous-settlement-and-record-specific-finality).

## 7. DA, Complete ZK, and Ethereum Settlement

The detailed data protocol, Go DA Tool, Rust Stateless STF/Guest/Host, Solidity contract, historical authority, and special acceptance criteria for this module are defined by [DA and Proof Specification](../da-settlement/README.md). This chapter specifies the system interface and the non-degradable security relationship. The technical direction has been established, while the actual prototype, machine specification, and security audit remain under PendingEvidence. DA, proof, acceptance, and finalization are asynchronous relative to L2 production.

### 7.1 Final settlement of continuous consensus chains

#### 7.1.1 Range Continuity and Execution Sub-chain

```text
require 1 <= len(batches) <= 64
anchor = currentAnchor()  // Genesis before the first acceptance
for batch in batches:  // use the submitted order
    require batch.startHeight == anchor.consensusHeight + 1
    require batch.parentBlockID == anchor.consensusBlockID
    anchor = verifyCompleteBatch(batch, anchor)  // full post-anchor
require anchor == claim.post
```

A settlement range contains **1–64 complete DA Batches** with distinct nonzero BatchIDs in height order. The [aggregate proof](../da-settlement/proof.md#ordered-settlement-commitments) establishes continuity in that order. The first Batch starts at `latestAcceptedHeight + 1` from the exact current StateAnchor. Each subsequent Batch inherits the preceding Batch’s full post-anchor. All Batches share one network, one ProtocolVersion selected by `T_exec` and one authenticated History checkpoint. End both the Batch and the range before a version change, including a CL-only activation.

Verify every committed height exactly once. NORMAL advances H and E by one. NO_REVEAL and INVALID_PAYLOAD advance H and the CL state while inheriting the execution anchor and Outbox. A missing Bid, an Attempt, a RecoveryNotice or a SAFETY_HALT creates no virtual block. The first range starts at H=1. Fresh settlement starts at H=0/E=0. Native legacy Genesis may have nonzero E and requires a separate deployment path.

Competing or repeated whole-group publications are allowed. An accepted range cannot contain gaps, overlaps or partial Batches. [`acceptRange`](../da-settlement/finality.md#112-acceptance-algorithm) verifies the aggregate against the current parent and ordered publication masks, advances the cursor atomically and writes one AcceptedRecord at the final height. Intermediate Batch boundaries receive no record. Failure leaves the cursor and records unchanged.

#### 7.1.2 Complete Proofing Coverage List

| Proof Domain | Required inputs and outputs |
| --- | --- |
| Native Consensus | Verify the shared SSZ ResultBody and signed header, BlockID, winning Bid, Selection, bounded fault evidence and the signed decision window under the rules selected by the signed ExecutionTime. Verify the deterministic execution and native-state transition. |
| CL SMT | Parent Root, Fine-Grained SSZ Key/Value/Empty/Batch Witness, All valid business additions and deletions → subsequent Root; Heap/FIFO, Parent native configuration / subsequent configuration, Native entity ID / creation and acceptance H, Nomination / registration and principal ledger, Cumulative, Bond, BidBalance and registered indices / irreversible Exit/Jail/Slash and direct credits / real capital conservation |
| EL | Full historical execution Fork, all regular transactions, standard commitments, and execution fee differences (BaseFeePart settled per transaction with visibility), zero mixHash and parent-derived Coinbase across the header, EVM and execution commitment, independent DA Meter/pricing/actual deductions, independent Gas/transaction scope and actual results of system CALLs, parent FIFO/EIP-4895, actual EVM StateRoot |
| EL→CL | Authorization for actual Hub management requests when enqueued, caller and source of payment, actual dequeue via EIP-7685, canonical CL authorization and ordered consumption, configuration for the next H, actual debits for accepted requests, refunds for rejected requests, payments, and the Outbox checkpoint. Keep every resulting state change atomic. |
| L1 Authority | The true Ethereum historical Finality, Beacon/Execution relationships, successors, Header/Fork/fee fields, as well as the precise Anchor/actual specification inputs for the parent L1Anchor and the signed public UPDATE/INHERIT; History Witnesses can replace equivalent facts; the Sequencer verifies non-ZK predicates using its local independent view, without claiming independence from the latest UTC time. |
| L1Origin / EL Business Permissions | Parent Anchor generic projection written based on changes or zero invocation, circular identity/elimination, current CL release without backflow to EL; actual OperationsVault/Owner/source rate status, direct permissions, entry snapshot, and EVM callbacks/rollbacks are authenticated via complete state transition |
| Bridge | Verify source identity, both local vault transfers, principal changes, complete ordered message proofs, result and refund transitions in ordinary transactions. Replay the Outbox checkpoint, including unchanged NORMAL and CL-only inheritance. |
| Funding | OperationsVault withdrawals via true receipt/direct authorization, usage of the actual balance in the Treasury, funding from the public RewardPool; fees separated from principal, historical equity, mutually exclusive options for permanent consumption/refunds, indicating genuine asset support; V1 native bridge net issuance at zero, transfer of actual Reserve, and Wei precision EVM burn item certification |

The complete State Guest independently verifies the authenticated parent CL/EL Witnesses, actual inputs, and every deterministic transition, then recomputes the successor roots. The Go node provides versioned Witness Export. Run differential checks between Rust STF/evm2 and geth without trusting the Host Trace or self-reported roots. The DA Guest computes the same ReplayCommitment and AuthListCommitment and authenticates Blob bytes, evaluations, and decoding. The Signature Guest verifies originals off-chain and aggregation binds its journal to the obligations independently derived by DA and State. The History Guest authenticates the historical facts actually consumed. The Aggregation Guest verifies the approved subprograms and all public inputs, contiguous H, parent and child anchors, and the Accumulator. The final proof binds the exact public outputs. Physical clocks, receipt order, actual downtime, WAL/fsync, and durable installation across databases lie outside deterministic proof predicates. Proofs cannot establish the absence of hidden bids or higher rounds, or certify actual UTC. Future M→E execution on the destination is not a prerequisite for the source Range. Prove all enabled operations that actually occur.

#### 7.1.3 Status Authentication Boundary for Accepted Checkpoint

The StateAnchor uniformly binds H/ConsensusBlockID/ConsensusStateRoot, the latest true E/ExecutionBlockHash/EVMStateRoot, and the applicable Outbox checkpoint. AcceptedRecord is immutable, with the network and settlement instance plus BatchCommitment/record-specific ProofConfigHash/StateAnchor forming the AcceptedID. The CL Root authenticates the native state and L1Anchor; the EL Root verifies the true Registry, Hub, bridge final state/result/debit/funds, and historical Outbox. There is no separate ProtocolStateRoot. Pure consensus blocks inherit the execution anchor; actual L1 payments must validate a specific Accepted-finalized EVM Root or authenticate an Outbox checkpoint.

#### 7.1.4 L1Anchor Release, Parent Projection, and Historical Root Authentication

Complete proof for the parent L1Anchor, all actual Plan UPDATEs (including candidates with unpublished consensus-specific blocks), and real historical Finality/Header/Fork/subsequent states. Fixed facts and actual specification inputs are used, and the auxiliary History Witness can replace the same facts. NORMAL phase 8 is released, and EL BeginBlock applies according to the parent projection conditions. Consensus-specific blocks are inherited. Actual ordinary transactions MPT/IMT are verified during a complete EVM execution, without creating additional Go bridge root authorities.

#### 7.1.5 E→M General Execution and Business Availability Boundaries

According to §6.5.4, it must be proven that the real Solidity Proof/asset/Generic/one-time terminal state/fee/Claim/Mint/recovery and real Gas/Receipt/DA are included in the ordinary transaction; if they are not included, it does not constitute a missing conversion. The recovery still requires irreversible target Storage facts and real finality.

### 7.2 Block availability and Ethereum DA

#### 7.2.1 Replay DA’s authoritative preimage

SSZ Replay Record retains Open, winning Bid, Selection, original Candidate bytes, the shared ResultBody and ResultHeader. It preserves exact invalid bytes and bounded fault evidence. Authenticate source inputs and state access using the auxiliary History Witness.

#### 7.2.2 Historical References and Long-Term Archives

V1 does not introduce generic cross-Batch deduplication or recursive references. Historical references in the source protocol only point to independent Genesis or previously formal DA-verifiable and recoverable specification preimages. There is no guarantee that the Ethereum Blob will be stored permanently. The DA Archive preserves the complete Blob, Manifest, and Replay before release, and the actual L1 authentication data after release. Independent mirrors/CDNs only provide verifiable archives; they are not a replacement for DA or a trusted authority. Full Nodes can be pruned, and Archive Nodes support historical Witnesses. The only copy must be independently redundant and have recovery evidence before pruning.

#### 7.2.3 Relationship between preimage, posting, and proofing

Canonical unsigned ReplayRecord bytes enter record-aligned Segments using NONE or a single dictionary-free Zstd frame. The framed segment stream spans Blobs at 127 payload bytes per group of four 254-bit field elements. The Batch-local accumulator commits to the ordered unsigned records. The Manifest binds the network, codec, height range, first and last execution timestamps, parent and last BlockIDs, ReplayCommitment, AuthListCommitment, encoded length and ordered Blob group Merkle root. A publication opens group g, the six consecutive Blobs at offset 6g or all remaining Blobs for a short final group. Reconstruct ProtocolVersion from each signed execution time using the approved schedule. Authorized publishers can perform immutable Publication based on the true L1 Blob transaction registration. Batches can be published across transactions, in disorder, as continuations, repeatedly, or competitively, without a on-chain shard assembly queue or DA height cursor. The complete Manifest is made publicly available for the first time; a check is required for a complete, ordered coverage. The DA Guest recomputes the standard Ethereum KZG commitment over each complete canonical Blob, checks hash positions and padding, and decodes those same bytes. [DA binding](../da-settlement/publication.md#6-blob-binding-and-da-guest) specifies the per-Batch statements, replay fold and full publication masks. Production approval requires the corresponding verified program and proof.

A node can independently observe [continuous finalized publication coverage](../da-settlement/finality.md#finalized-publication-coverage) before a proof is delivered. Only whole published Batches matching installed Replay and AuthList commitments extend this observation. Overlap is allowed for coverage. Settlement still requires the exact accepted parent, consecutive whole Batches and one authenticated record at the end of the range. Publication progress confers no signing, withdrawal, message execution, recovery or pruning authority.

#### 7.2.4 Replay and Independent Recovery

Offline DA replay verifies complete authenticated Blob positions for each Batch before its enclosing range’s acceptance through a specific Accepted-finalized target. It authenticates the canonical Ethereum headers, transactions and receipts, retrieves the original Blobs from DA archives or Beacon copies of the authenticated publications, verifies the Manifest, KZG and Replay commitment, and performs continuous STF replay. Unsigned replay re-executes the native transition against historical roles and installs the canonical replay record with its Accepted replay identity. P2P signed history continues to require the original signed record. The live node derives its settlement tags from Accepted evidence and installed history. An unfinalized L1 reorg rebuilds the external index while preserving installed history and signer commitments. An authenticated signer or Accepted-finalized conflict triggers SAFETY_HALT. A snapshot authenticates a specific Accepted-finalized StateAnchor, recomputes both roots, installs the historical inputs needed for continued execution, and replays from H+1 (§8.3.2).

#### 7.2.5 Batch delivery, Prover acceptance, and early parallel proofing

DA/ZK §7.3/§9.4 is the sole engineering definition for off-chain Batch Handoff, independent acquisition, Prover Batch Admission, and Speculative Proving. After the DA Tool has obtained a immutable Batch with a complete Manifest/BatchID, all Blobs, an atomic Prepared Accumulator, and a responsibility for preserving durable preimages, it can deliver the Batch. Active notifications, queries, and object transfers are not conditions for official Publication or acceptance. The Prover can accept frozen Batches that have not been formally published, or independently recover the official Manifest/Publication from the Ethereum specification transaction/Settlement state. By combining the Blob Sidecar or verifiable archive, the original Blob can be obtained. Witness/History materials are obtained and authenticated independently. Recovery after formal publication does not rely on the online private API of the original Publisher, and the Publisher can publish without waiting for Prover ACK. Unpublished or archived data does not guarantee recoverability. Service identity authentication, throttling, task deduplication, resource protection, and preservation responsibilities are off-chain engineering obligations and do not alter native/on-chain protocol fields or validate validity.

Prover performs Manifest/BatchID/Blob KZG/ReplayCommitment, encoding and resources, parent anchor/native historical signature and roles, Witness/historical fact pre-check during task acceptance, and then executes a full proof for Guest based on approval. Roles must be derived from the corresponding authentication parent CL Root; they do not accept public key lists provided by DA, current roles, or self-report results. If the Host already has a complete verification conclusion, it can reuse the exact identity but cannot replace the verification of Guest. Starting from the currently L1 AcceptedRecord (first Range uses GenesisAnchor) with independent authentication, unsettled subsequent parent anchors are derived through continuous independent verification via STF or approval proof and required historical authentication. When the predecessor is not closed, conditional Proof can only be generated under bounded continuous dependencies and frozen inputs; it cannot serve as authenticated history or a submitable state. DA publication and Proving can proceed simultaneously; Proof `Verified` does not indicate official Publication, Accepted, or Finalized. Before submission, the actual current L1 parent StateAnchor full fields, complete official Publication, History registration, approval routing, the ordered Batch list and final proof, and current submission authorization must be re-verified. Dependencies are pending, erroneous data is rejected, expired parent anchors/Reorg are replanned or reused if they match, and immutable products remain unchanged; real conflict SAFETY_HALT. `acceptRange` follows §7.4.2 for atomic acceptance of 1–64 complete Batches.

### 7.3 Real Ethereum Authority and Historical Timeline

#### 7.3.1 Historical authenticity, credible starting point, and subsequent developments

Node independent verification: Ethereum CL/EL (including a clear trusted starting point); actual verification of the true finalized source before production signing. The independent L1HistoryRegistry verifies the true Finalized Checkpoint in the Beacon State from the native Beacon Root of EIP-4788 and registers it persistently. History Guest is authenticated by a single certified checkpoint to ensure all parent/UPDATE historical facts, actual Beacon/Execution relationships, Header/StateRoot/historical Fork/fees and subsequent steps required for a Batch. The true history commitment of a newer checkpoint can be used to authenticate early blocks, which is strictly verified according to the historical Schema. RPC tags, optimistic/force-update, consensus committee signatures, and builder commitments do not independently prove the execution of the true specification or Finality.

#### 7.3.2 Access Evidence and Enable Boundary

T17F Delivery History: Registry, History Guest, native Registry and Accepted openings, real-time node source interface; must demonstrate the recovery after EIP-4788 eviction, historical SSZ path, skipped slots, ePBS real execution correlation, trusted starting point and real proof, unknown Fork fail closed. T21: Responsible for the actual checkpoint registration operation according to DA/ZK §10.4, jointly verifies the coverage, registration, and long-term recovery with T17F. The auxiliary Witness for the same L1Anchor can be generated empirically; does not prove that the signing moment has been finalized, real UTC, or freshness.

Without an initial Anchor blocking core, if no new source is available, it can be INHERIT. The specific finality blocking depends on the business involved. When the State/History Proof requirement for mandatory checkpoint registration, approval routing, or historical evidence is missing, `acceptRange` must reject it; legal L2 production and DA releases that do not rely on the missing item can continue. Missing post-acceptance openings delay only their consumers. The HistoryRegistry authentication portal remains open, and no new Owner, submission permissions, or active on-chain authentication requirements for each RootRef are added due to operational division of tasks.

#### 7.3.3 L1 Synchronizer and Business Consumption Boundary

§1.6 Definition of Plan, §3.13 Parent Image, §3.9 Price. Currently, in EVM, only parent projections are present; if the source is delayed, INHERIT is legal. The delay strategy of the Sequencer’s independent local verification is not a ZK predicate, and the actual specification history must be verified. Specific business MPT/IMT is certified by Solidity. The node's L1 synchronizer also verifies the external settlement view as specified in DA/ZK §13. It shares authenticated Ethereum source observations with signing while scheduling settlement verification independently of Witness preparation.

### 7.4 Finality of Permissions, DA, and Accepted

#### 7.4.1 Official Submission Permissions

The same L1Settlement Owner manages two independent multi-address collections: `authorizedDAPublishers` and `authorizedProvers`. The two-stage Owner transition follows §5.1. Each publication method directly verifies the DA publishing rights of msg.sender; `acceptRange` directly verifies the formal submission rights of the Prover. Any entity can calculate or verify the Proof independently, but V1 formal acceptance is not Permissionless. The authorized wrapper can call in its own identity, but an unauthorized wrapper cannot impersonate. The identities of L2 OperationsVault Owner, Executor, or Prover are not automatically granted L1 rights. The management entries `setDAPublisher` and `setProver` respectively generate authorization events; the precise ABI and configuration is pending freezing.

Historical legal publications remain valid even after the revocation; other authorized publishers may republish or continue publishing them. The Prover can use any valid official registration, without requiring a DA publishing license. Proof is not bound to future submitters, list versions, or calculators. The entry for historical fact verification in the Registry proxy is publicly available, and no new Accepted entries are created. P0 core, Verifier routing, and protocol-level emergency deactivation are protected; ordinary Owners cannot change roots, bypass the proof, or alter historical routing.

#### 7.4.2 Accepted and finalized payments

Initial registration and `acceptRange` reject reversed or cross-version endpoint times. Proving those times against the actual records, checking every interior Open and carrying the preceding T_cons across batches require independent replay or the approved proof. Each publication derives BatchID from the metadata commitment and reconstructed root, authenticates the complete ordered transaction Blob list with the group inclusion proof, and sets the group’s Blob positions in the Batch bitmap. `acceptRange` reads each current bitmap and verifies the aggregate over their range commitment, the ordered BatchCommitment, folded replay, exact prior anchor, checkpoint and approved program. Zero coverage fails immediately. A nonzero partial mask differs from the full mask derived by the Guest and invalidates the proof. Only the final height receives a record. Failure leaves the entire cursor unchanged. Acceptance may precede Safe and finalized observations.

Accepted-finalized requires [native endpoint authentication](../da-settlement/finality.md#12-accepted-finality-verification). Authenticate the Registry proxy runtime, registration and checkpoint preimage first. Verify the historical path and Settlement record for that exact ID next. The node must match the complete installed anchor before exposing a finalized tag. Permanent publication, recovery and the first network release milestone require independent historical evidence. The milestone requires cumulative E greater than Genesis E.

Ethereum contracts use `readAcceptedRecord(H)` as soon as the record exists. Both Hub and Dispatcher bind the same protected Settlement proxy. Acceptance and any subsequent business effects share the canonical branch and may be rolled back. This trust model relies on the full Range proof, Settlement implementation and upgrade governance. A later finality check cannot repair incorrect acceptance or restore funds moved under an unauthorized upgrade. On Metis an L1 state opening still requires an applied finalized L1Origin.

#### 7.4.3 Bidirectional terminal proofing and refund consumption

For a refund on Ethereum open the Metis Dispatcher result under the selected Accepted execution root. On Metis open the Ethereum Dispatcher result under a retained Applied origin. Authenticate cancellation and any required cutoff against the sending Outbox. Pay the original refund recipient only after consuming its Recorded debit atomically.

### 7.5 External acceptance conditions for proof of native illegality

Require a bounded predicate registered under the source version, authenticated signatures and the original candidate in the private State input. Verify the [first applicable predicate](consensus.md#invalid-keyreveal) before applying the penalty. Only predicates 5 and 2 open a complete candidate execution. Reject missing witnesses, I/O failures, unsupported rules, public plan errors, panics and local timeouts as grounds for punishment. The largest legal penalty must support public DA publication, complete private proof and settlement.

### 7.6 Upgrade, Historical Verifier, and Security Failures

Each settlement range covers one source protocol version. The full approved plan bounds eligibility at both endpoints. [Settlement](../contracts/settlement.md#72-production-configuration-binding) looks up the submitted ProofConfigHash, checks it is enabled for that protocol version and the registered checkpoint’s nonzero HistoryVersion and separately commits its complete schedule prefix in public word four. The proof configuration covers the rules and program. Public words one and two isolate the network and Settlement instance. The eighth word binds the [registered history checkpoint](../contracts/settlement.md#61-l1historyregistry-p0). Registry and Guest independently apply the approved fork and preset for the authenticated Ethereum genesis and HistoryVersion. Several approved programs can serve the same pair. Only an enabled route can accept a new proof. The verifier checks every actual execution time, historical authorization and necessary transition. Preserve earlier verifiers, tasks, records and anchors across later appends. The first production transition requires continuity, coverage, routing and historical message evidence under the [release gates](../../release.md#release-gates).

### 7.7 DA, State Proof, and Settlement Minimum Interfaces

| Logical Entry | Input → Verifiable output / Reject |
| --- | --- |
| PublishDA / VerifyDAPublication | Current authorization, complete registration or registered metadata commitment, entire group of actual transaction Blobs and group proof → authenticated bitmap positions and event |
| AnnouncePreparedBatch / ListPreparedBatches / GetPreparedBatch / GetBlob | Fully durable frozen batch → Untrusted delivery, querying, and verifiable original objects; supports independent sources (DA/ZK §7.3) |
| ResolvePreparedBatchInputs | Freeze Prepared Batch, original Blob, historical rules → Validate/decode unique specification Replay input; do not authenticate official Publication; unavailable without proper certification |
| ResolveDAInputs | Official complete Batch and original Blob → Unique specification for Replay input; Invalid inputs are not valid, maintaining formal DA source semantics |
| AdmitBatch / AuthenticateParentAnchor | Unreliable request, starting point and prior evidence → Local acceptance/condition dependence/waiting/rejection (DA/ZK §9.4) |
| CheckSubmissionReadiness | Verified Proof, parent dependency, current inspection L1 View/Publication/History/Authorization → Can be submitted or categorized for pending/denied; not Accepted |
| BuildTransitionWitness | Parent StateAnchor, range, and Record commitment → untrusted, independently authenticatable Witness |
| RequestStateProof / VerifyStateProof | Contiguous records within one Batch, authenticated parent, Witness and History facts → State proof with both anchors and the replay and authentication folds |
| SettlementAggregation | Ordered State, DA and signature proofs for every complete Batch and one shared History proof → aggregate proof and exact Settlement public values |
| AcceptRange | Current authorizedProvers, enabled P, ordered claim, current bitmaps, registered checkpoint, exact parent anchor and aggregate proof → one atomic endpoint |
| RegisterFinalizedCheckpoint / VerifyHistoricalL1Source | Ethereum's true native authority, fixed Anchor, and verifiable Witness → Verified checkpoint/historical fact |
| ObserveFinalization / VerifyAccepted | Actual finalized checkpoint and specific Accepted Storage proof → immutable authenticated fact for the AcceptedID. Local observation does not authorize payment. |
| ImportReplay / FinalityTracker | Authentication Replay and independent L1 confirmation facts → simultaneous installation/derivation of Head |
| Bridge Proof Verification | StateRoot has been applied, or specific Accepted and historical identity/member proof has been applied → Real-world business verification; The success of Proof does not replace payment. |
| CostReport | Actual Expenses / Classification / Exchange Rate / Payment Unit → Calibration Report, no direct price adjustment or payment authority |

All precise ABI, encoding, versions, resources, and costs are based on empirical evidence referenced by the [DA and Proof Specification](../da-settlement/README.md); no mock data is used as a substitute. Missing information, unknown history, uncertain illegal activities, old parent anchors, unauthorized use, Reorg, and actual conflicts are strictly distinguished.

---

### Carrier and program selection

Select the [conditional carrier](../da-settlement/publication.md#35-conditional-l1anchor) by the approved DACodecVersion at publication. The historical ProofConfigHash separately selects the verified Settlement relation. Only full [Accepted-finalized evidence](../da-settlement/finality.md#accepted-finalized-recovery-of-l1anchor) and local approval for the exact deployment and program permit offline substitution for native UPDATE history.

### Private invalid candidates

Only Settlement covering the exact public projection under an approved [State relation](../da-settlement/proof.md#invalid-candidate-relation) can establish a private candidate fault for recovery. DA publication and isolated signature approval never do. Use coordinated historical protocol, codec, signature and proof routes at a formal change. Close old batches before activation and retain old verification and replay rules. Rebuild development V1 in a fresh directory.

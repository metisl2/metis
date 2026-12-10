# Protocol Boundaries for DA and Settlement

[Native Protocol Specification V1.17.11](README.md) / [Design Audit Index](../README.md)

Verify the binding between the original height, execution height, and the accepted records.

Implementation entry: [da/record.go](../../../da/record.go) / [protocol/settlement.go](../../../protocol/settlement.go) / [node/settlement.go](../../../node/settlement.go). Development evidence: [M5 Continuous Settlement and Specific Records Finality](../../plans/m5.md#continuous-settlement-and-record-specific-finality).

## 7. DA, Complete ZK, and Ethereum Settlement

The detailed data protocol, Go DA Tool, Rust Stateless STF/Guest/Host, Solidity contract, historical authority, and special acceptance criteria for this module are defined by [DA and Proof Specification](../da-settlement/README.md) V2.0.13. This chapter specifies the system interface and the non-degradable security relationship. The technical direction has been established, while the actual prototype, machine Profile, and security audit remain under PendingEvidence. DA, proof, acceptance, and finalization are asynchronous relative to L2 production.

### 7.1 Final settlement of continuous consensus chains

#### 7.1.1 Range Continuity and Execution Sub-chain

```text
range = one complete DA Batch
range.start == previousAccepted.end + 1
range.parentAnchor == previousAccepted.StateAnchor
for each real committed H in range:
    verify block and complete state transition
    E += (result == NORMAL ? 1 : 0)
```

Cover NORMAL, NO_REVEAL, and INVALID_PAYLOAD without gaps. The absence of a Bid, an Attempt, a RecoveryNotice, or a SAFETY_HALT does not create a virtual block. A consensus-only Range advances H and the CL Root while inheriting the execution anchor and Outbox. Competing or overlapping DA publications are allowed. Settlement atomically accepts a single complete Batch from the exact parent anchor. It cannot accept across Batches or settle a partial Batch. Split Batches at source STF Profile boundaries. The first range starts at H=1. The current fresh settlement deployment starts at H=0/E=0. The native legacy Genesis can use a nonzero E, which is outside that deployment path.

#### 7.1.2 Complete Proofing Coverage List

| Proof Domain | Required inputs and outputs |
| --- | --- |
| Native Consensus | SSZ Header, Body, BlockID, and SignDigest. Open and Attempt. Verify the winning SignedBid, Selection and fault-attribution evidence. Authenticate decisionRecoveryRound and the final SignedRecoveryNotice actually used. Verify deterministic constraints on signed T_open, T_exec, T_cons, and the relevant WindowStart, actual parent and child H/E, valid signatures, historical local authorization and HeightContext, and the applicable public L1PublicationPlan. P/N do not define a fixed period for historical validity. |
| CL SMT | Parent Root, Fine-Grained SSZ Key/Value/Empty/Batch Witness, All valid business additions and deletions → subsequent Root; Heap/FIFO, Parent native configuration / subsequent configuration, Native entity ID / creation and acceptance H, Nomination / historical beneficiary ledger, Cumulative, Bond/EverBondQualified / irreversible Exit/Jail/Slash/Reward / real capital conservation |
| EL | Full historical execution Fork, all regular transactions, standard commitments, and execution fee differences (BaseFeePart settled per transaction with visibility), consistency between the candidate prevRandao original value and the Header/EVM return/execution commitment (without verifying randomness or source of values), independent DA Meter/pricing/actual deductions, independent Gas/transaction scope and actual results of system CALLs, parent FIFO/EIP-4895, actual EVM StateRoot |
| EL→CL | Authorization for actual Hub management requests when enqueued, caller and source of payment, actual dequeue via EIP-7685, canonical CL authorization and ordered consumption, configuration for the next H, actual debits for accepted requests, refunds for rejected requests, payments, and the Outbox checkpoint. Keep every resulting state change atomic. |
| L1 Authority | The true Ethereum historical Finality, Beacon/Execution relationships, successors, Header/Fork/fee fields, as well as the precise Anchor/actual specification inputs for the parent L1Anchor and the signed public UPDATE/INHERIT; History Witnesses can replace equivalent facts; the Sequencer verifies non-ZK predicates using its local independent view, without claiming independence from the latest UTC time. |
| L1Origin / EL Business Permissions | Parent Anchor generic projection written based on changes or zero invocation, circular identity/elimination, current CL release without backflow to EL; actual Registry/Owner/source rate status, direct permissions, entry snapshot, and EVM callbacks/rollbacks are authenticated via complete state transition |
| Bridge | E→M: Actual normal transactions; Solidity full MPT/IMT, RootIdentity cache, actual assets/Generic CALL, sufficient funds and terminal state/consumption/refund/ETH Earn, historical Owner Claim/Mint; M→E: Source Lock/Burn/actual fees/tree/checkpoint; L1 conditions for subsequent consumption |
| Funding | Two independent Vault withdrawals via true receipt/direct authorization, usage of the actual balance in the Treasury, funding from the public RewardPool; fees separated from principal, historical equity, mutually exclusive options for permanent consumption/refunds, indicating genuine asset support; V1 native bridge net issuance at zero, transfer of actual Reserve, and Wei precision EVM burn item certification |

The complete State Guest independently verifies the authenticated parent CL/EL Witnesses, actual inputs, and every deterministic transition, then recomputes the successor roots. The Go node provides versioned Witness Export. Run differential checks between Rust STF/REVM and geth without trusting the Host Trace or self-reported roots. The DA Guest computes the same ReplayCommitment and AuthListCommitment and authenticates Blob bytes, evaluations, and decoding. The Signature Guest verifies originals off-chain and aggregation binds its journal to the obligations independently derived by DA and State. The History Guest authenticates the historical facts actually consumed. The Aggregation Guest verifies the approved subprograms and all public inputs, contiguous H, parent and child anchors, and the Accumulator. The final proof binds the exact public outputs. Physical clocks, receipt order, actual downtime, WAL/fsync, and durable installation across databases lie outside deterministic proof predicates. Proofs cannot establish the absence of hidden bids or higher rounds, or certify actual UTC. Future M→E execution on the destination is not a prerequisite for the source Range. Prove all enabled operations that actually occur.

#### 7.1.3 Status Authentication Boundary for Accepted Checkpoint

The StateAnchor uniformly binds H/ConsensusBlockID/ConsensusStateRoot, the latest true E/ExecutionBlockHash/EVMStateRoot, and the applicable Outbox checkpoint. AcceptedRecord is immutable, with BatchID/Settlement Profile/StateAnchor forming the AcceptedID. The CL Root authenticates the native state and L1Anchor; the EL Root verifies the true Registry, Hub, bridge final state/consumption/RefundEntitlement/funds, and historical Outbox. There is no separate ProtocolStateRoot. Pure consensus blocks inherit the execution anchor; actual L1 payments must validate a specific Accepted-finalized EVM Root or authenticate an Outbox checkpoint.

#### 7.1.4 L1Anchor Release, Parent Projection, and Historical Root Authentication

Complete proof for the parent L1Anchor, all actual Plan UPDATEs (including candidates with unpublished consensus-specific blocks), and real historical Finality/Header/Fork/subsequent states. Fixed facts and actual specification inputs are used, and the auxiliary History Witness can replace the same facts. NORMAL phase 8 is released, and EL BeginBlock applies according to the parent projection conditions. Consensus-specific blocks are inherited. Actual ordinary transactions MPT/IMT are verified during a complete EVM execution, without creating additional Go bridge root authorities.

#### 7.1.5 E→M General Execution and Business Availability Boundaries

According to §6.5.4, it must be proven that the real Solidity Proof/asset/Generic/one-time terminal state/fee/Claim/Mint/recovery and real Gas/Receipt/DA are included in the ordinary transaction; if they are not included, it does not constitute a missing conversion. The recovery still requires irreversible target Storage facts and real finality.

### 7.2 Block availability and Ethereum DA

#### 7.2.1 Replay DA’s authoritative preimage

SSZ Replay Record: Recovers all non-derivable signing contents, winning Bid, Selection, selected original transaction/candidate prevRandao, final actual RecoveryNotice, ruling, and bounded illegality evidence; original illegal bytes cannot be re-encoding. The auxiliary History Witness is independent of signatures and forced DA bytes, and the normal transaction calldata is non-replaceable. The certain-derivable Header part, Receipt, Withdrawal, EIP-7685, State Witness, result, and state delta can be reconstructed without repeated publication; the unified source Schema is verified according to the approved Profile. The DA Tool is an independent Go service that only retrieves data from Full/Archive Nodes that have complete source verification and common Commit evidence; Validator/Sequencer do not wait for publication.

#### 7.2.2 Historical References and Long-Term Archives

V1 does not introduce generic cross-Batch deduplication or recursive references. Historical references in the source protocol only point to independent Genesis or previously formal DA-verifiable and recoverable specification preimages. There is no guarantee that the Ethereum Blob will be stored permanently. The DA Archive preserves the complete Blob, Manifest, and Replay before release, and the actual L1 authentication data after release. Independent mirrors/CDNs only provide verifiable archives; they are not a replacement for DA or a trusted authority. Full Nodes can be pruned, and Archive Nodes support historical Witnesses. The only copy must be independently redundant and have recovery evidence before pruning.

#### 7.2.3 Relationship between preimage, posting, and proofing

Canonical unsigned ReplayRecord bytes enter record-aligned Segments using NONE or a single dictionary-free Zstd frame. The framed segment stream spans Blobs at 31 payload bytes per field element. The Batch-local accumulator commits to the ordered unsigned records. The Manifest binds the network, codec, range, parent and last BlockIDs, ReplayCommitment, AuthListCommitment, encoded length and positional Blob Merkle root. The source STF Profile comes from the approved schedule and Open commitments. Authorized publishers can perform immutable Publication based on the true L1 Blob transaction registration. Batches can be published across transactions, in disorder, as continuations, repeatedly, or competitively, without a on-chain shard assembly queue or DA height cursor. The complete Manifest is made publicly available for the first time; a check is required for a complete, ordered coverage. DA Guest calculates a Keccak-256 digest for the same complete Blob bytes, uses a custom Fiat–Shamir Challenge based on the wide Keccak-256 Hash-to-Field, evaluates the specification KZG, and decodes it; the native L1 Blob-based Opening verification is performed, and the aggregated proof publicly binds the OpeningDigest/ReplayCommitment accurately. For specific algorithms and security arguments, see section 4–7. It cannot be activated without auditing.

#### 7.2.4 Replay and Independent Recovery

Offline DA replay verifies complete authenticated Blob positions before each Batch’s acceptance through a specific Accepted-finalized target. It authenticates the canonical Ethereum headers, transactions and receipts, retrieves the original Blobs from DA archives or Beacon copies of the authenticated publications, verifies the Manifest, KZG and Replay commitment, and performs continuous STF replay. Unsigned replay re-executes the native transition against historical roles and installs the canonical replay record with its Accepted replay identity. P2P signed history continues to require the original signed record. The live node derives its settlement tags from Accepted evidence and installed history. An unfinalized L1 reorg rebuilds the external index while preserving installed history and signer commitments. An authenticated signer or Accepted-finalized conflict triggers SAFETY_HALT. A snapshot authenticates a specific Accepted-finalized StateAnchor, recomputes both roots, installs the historical inputs needed for continued execution, and replays from H+1 (§8.3.2).

#### 7.2.5 Batch delivery, Prover acceptance, and early parallel proofing

DA/ZK §7.3/§9.4 is the sole engineering definition for off-chain Batch Handoff, independent acquisition, Prover Batch Admission, and Speculative Proving. After the DA Tool has obtained a immutable Batch with a complete Manifest/BatchID, all Blobs, an atomic Prepared Accumulator, and a responsibility for preserving durable preimages, it can deliver the Batch. Active notifications, queries, and object transfers are not conditions for official Publication or acceptance. The Prover can accept frozen Batches that have not been formally published, or independently recover the official Manifest/Publication from the Ethereum specification transaction/Settlement state. By combining the Blob Sidecar or verifiable archive, the original Blob can be obtained. Witness/History materials are obtained and authenticated independently. Recovery after formal publication does not rely on the online private API of the original Publisher, and the Publisher can publish without waiting for Prover ACK. Unpublished or archived data does not guarantee recoverability. Service identity authentication, throttling, task deduplication, resource protection, and preservation responsibilities are off-chain engineering obligations and do not alter native/on-chain protocol fields or validate validity.

Prover performs Manifest/BatchID/Blob KZG/ReplayCommitment, encoding and resources, parent anchor/native historical signature and roles, Witness/historical fact pre-check during task acceptance, and then executes a full proof for Guest based on approval. Roles must be derived from the corresponding authentication parent CL Root; they do not accept public key lists provided by DA, current roles, or self-report results. If the Host already has a complete verification conclusion, it can reuse the exact identity but cannot replace the verification of Guest. Starting from the currently L1 AcceptedRecord (first Range uses GenesisAnchor) with independent authentication, unsettled subsequent parent anchors are derived through continuous independent verification via STF or approval proof and required historical authentication. When the predecessor is not closed, conditional Proof can only be generated under bounded continuous dependencies and frozen inputs; it cannot serve as authenticated history or a submitable state. DA publication and Proving can proceed simultaneously; Proof `Verified` does not indicate official Publication, Accepted, or Finalized. Before submission, the actual current L1 parent StateAnchor full fields, complete official Publication, History registration, approval routing, KZG Openings/final Proof, and current submission authorization must be re-verified. Dependencies are pending, erroneous data is rejected, expired parent anchors/Reorg are replanned or reused if they match, and immutable products remain unchanged; real conflict SAFETY_HALT. `acceptRange` still follows §7.4.2 for complete single Batch serial atomic acceptance, without adding cross-Batch acceptance, Partial Settlement, or early proof authority.

### 7.3 Real Ethereum Authority and Historical Timeline

#### 7.3.1 Historical authenticity, credible starting point, and subsequent developments

Node independent verification: Ethereum CL/EL (including a clear trusted starting point); actual verification of the true finalized source before production signing. The independent L1HistoryRegistry verifies the true Finalized Checkpoint in the Beacon State from the native Beacon Root of EIP-4788 and registers it persistently. History Guest is authenticated by a single certified checkpoint to ensure all parent/UPDATE historical facts, actual Beacon/Execution relationships, Header/StateRoot/historical Fork/fees and subsequent steps required for a Batch. The true history commitment of a newer checkpoint can be used to authenticate early blocks, which is strictly verified according to the historical Schema. RPC tags, optimistic/force-update, consensus committee signatures, and builder commitments do not independently prove the execution of the true specification or Finality.

#### 7.3.2 Access Evidence and Enable Boundary

T17F Delivery History: Registry, History Guest, Accepted Finality Guest/Verifier, real-time node source interface; must demonstrate the recovery after EIP-4788 eviction, historical SSZ path, skipped slots, ePBS real execution correlation, trusted starting point and real proof, unknown Fork fail closed. T21: Responsible for the actual checkpoint registration operation according to DA/ZK §10.4, jointly verifies the coverage, registration, and long-term recovery with T17F. The auxiliary Witness for the same L1Anchor can be generated empirically; does not prove that the signing moment has been finalized, real UTC, or freshness.

Without an initial Anchor blocking core, if no new source is available, it can be INHERIT. The specific finality blocking depends on the business involved. When the State/History Proof requirement for mandatory checkpoint registration, approval routing, or historical evidence is missing, `acceptRange` must reject it; legal L2 production and DA releases that do not rely on the missing item can continue. Only the Executor/AcceptedFinality-specific materials are missing; this does not block the DA/Settlement that does not depend on these materials. The HistoryRegistry authentication portal remains open, and no new Owner, submission permissions, or active on-chain authentication requirements for each RootRef are added due to operational division of tasks.

#### 7.3.3 L1 Synchronizer and Business Consumption Boundary

§1.6 Definition of Plan, §3.13 Parent Image, §3.9 Price. Currently, in EVM, only parent projections are present; if the source is delayed, INHERIT is legal. The delay strategy of the Sequencer’s independent local verification is not a ZK predicate, and the actual specification history must be verified. Specific business MPT/IMT is certified by Solidity. The node's L1 synchronizer also verifies the external settlement view as specified in DA/ZK §13. It shares authenticated Ethereum source observations with signing while scheduling settlement verification independently of Witness preparation.

### 7.4 Finality of Permissions, DA, and Accepted

#### 7.4.1 Official Submission Permissions

The same L1Settlement Owner manages two independent multi-address collections: `authorizedDAPublishers` and `authorizedProvers`. The two-stage Owner transition follows §5.1. `publishDA` directly verifies the DA publishing rights of msg.sender; `acceptRange` directly verifies the formal submission rights of the Prover. Any entity can calculate or verify the Proof independently, but V1 formal acceptance is not Permissionless. The authorized wrapper can call in its own identity, but an unauthorized wrapper cannot impersonate. The identities of L2 DA Owner, Executor, or Prover are not automatically granted L1 rights. The management entries `setDAPublisher` and `setProver` respectively generate authorization events; the precise ABI/Profile is pending freezing.

Historical legal publications remain valid even after the revocation; other authorized publishers may republish or continue publishing them. The Prover can use any valid official registration, without requiring a DA publishing license. Proof is not bound to future submitters, list versions, or calculators. The entry for historical fact verification in L1HistoryRegistry and L1AcceptedFinalityVerifier is publicly available, and no new Accepted entries are created. P0 core, Verifier routing, and protocol-level emergency deactivation are protected; ordinary Owners cannot change roots, bypass the proof, or alter historical routing.

#### 7.4.2 Accepted and finalized payments

`publishDA` derives BatchID from the Manifest, authenticates the transaction Blob hashes with the canonical range proof, and unions the positions into the Batch bitmap. `acceptRange` verifies full bitmap coverage, the continuous parent StateAnchor, historical Profile, all packed KZG openings, the History checkpoint and the complete aggregate Proof before atomically writing the AcceptedRecord and advancing the cursor. There is no partial state in case of failure. Acceptance can precede the Ethereum Safe and finalized views.

The specific "Accepted-finalized" is verified by an independent L1AcceptedFinalityVerifier: the authenticated Ethereum Finalized Beacon Checkpoint → the actual historical Execution StateRoot → the settlement history of accounts/code/layout/Accepted Storage via ZK proofs → a permanent cache of the exact AcceptedID. Anyone can submit a valid verification; administrators are not allowed to setFinalized, the current accepted flag, receipts, RPC tags, or self-authorization for a new acceptRange. The cache only verifies immutable historical facts, while actual bridge operations still verify members, current permissions, and funds. E→M L2 Earn/Claim/Mint and operating the Vault are not subject to per-transaction finalization. Bootstrap must be specific "Accepted-finalized" and have a cumulative E>Genesis E.

#### 7.4.3 Bidirectional terminal proofing and refund consumption

§6.7 Refund Definition: E→M Target: Metis Accepted-finalized EVM Storage, M→E Target: Realized Finalized Ethereum Storage; Verification: Irreversible FAILED_FINAL/RefundEntitlement, Original Amount, Identity/History Mapping/Amount/Frozen Recipient, Current Unpaid, Actual Payment, and Equity Consumption Atomic. WAITING/TTL/Ordinary Receipt or Source IMT does not replace the permanent final state.

### 7.5 External acceptance conditions for proof of native illegality

Each penaltyable error must be defined by a clearly registered InvalidityPredicate from the source profile, with bounded resources, an authentication signature, and necessary original illegal bytes; when the signature descriptor proves the hard limit, the bounded descriptor evidence is retained; the execution hash must be fully correct. Public Plan errors, without a Witness/IO/panic/local timeout, or where it is proven that the completion is not objectively illegal, are not considered illegal. The maximum legal penalty block must be able to be published, fully proven, and settled.

### 7.6 Upgrade, Historical Verifier, and Security Failures

The historical source rules cannot be altered; Batch is divided at the source STF Profile boundary. The Settlement Profile binds the legal source/DA Codec/History Profile, as well as the approval process ID/VK/Verifier; ordinary Prover cannot freely select a process. The historical routing is retained, and the protected emergency deactivation path for vulnerabilities must not modify the Accepted state; state migration must be verified as being consistent with the pre- and post-migration conditions. DA/Settlement does not block legitimate L2 production; unknown versions, missing credentials, and incomplete evidence are not accepted.

### 7.7 DA, State Proof, and Settlement Minimum Interfaces

| Logical Entry | Input → Verifiable output / Reject |
| --- | --- |
| PublishDA / VerifyDAPublication | Current authorization, complete Manifest/BatchID, real Blob and Merkle range proof → authenticated bitmap positions and event |
| AnnouncePreparedBatch / ListPreparedBatches / GetPreparedBatch / GetBlob | Fully durable frozen batch → Untrusted delivery, querying, and verifiable original objects; supports independent sources (DA/ZK §7.3) |
| ResolvePreparedBatchInputs | Freeze Prepared Batch, original Blob, historical Profile → Validate/decode unique specification Replay input; do not authenticate official Publication; unavailable without proper certification |
| ResolveDAInputs | Official complete Batch and original Blob → Unique specification for Replay input; Invalid inputs are not valid, maintaining formal DA source semantics |
| AdmitBatch / AuthenticateParentAnchor | Unreliable request, starting point and prior evidence → Local acceptance/condition dependence/waiting/rejection (DA/ZK §9.4) |
| CheckSubmissionReadiness | Verified Proof, parent dependency, current inspection L1 View/Publication/History/Authorization → Can be submitted or categorized for pending/denied; not Accepted |
| BuildTransitionWitness | Parent StateAnchor, range, and Record commitment → untrusted, independently authenticatable Witness |
| RequestStateProof / VerifyStateProof | Complete Batch/Replay/Witness/History Facts → Signature/DA/State/History Aggregated Proof and Precise Public Output |
| AcceptRange | Current authorizedProvers, full coverage, KZG Openings, History checkpoint, exact parent anchor, and aggregated Proof → atomically Accepted |
| RegisterFinalizedCheckpoint / VerifyHistoricalL1Source | Ethereum's true native authority, fixed Anchor, and verifiable Witness → Verified checkpoint/historical fact |
| ObserveFinalization / VerifyAcceptedFinality | Actual finalized checkpoint and specific Accepted Storage proof → immutable authenticated fact for the AcceptedID. Local observation does not authorize payment. |
| ImportReplay / FinalityTracker | Authentication Replay and independent L1 confirmation facts → simultaneous installation/derivation of Head |
| Bridge Proof Verification | StateRoot has been applied, or specific Accepted-finalized and historical identity/member proof has been applied → Real-world business verification; The success of Proof does not replace payment. |
| CostReport | Actual Expenses / Classification / Exchange Rate / Payment Unit → Calibration Report, no direct price adjustment or payment authority |

All precise ABI, encoding, Profile, resources, and costs are based on the DA/ZK V2.0.13 empirical data; no mock data is used as a substitute. Missing information, unknown history, uncertain illegal activities, old parent anchors, unauthorized use, Reorg, and actual conflicts are strictly distinguished.

---

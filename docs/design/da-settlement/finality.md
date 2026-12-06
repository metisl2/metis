# Settlement, Finality, and Recovery

[DA, Proof and Settlement Specification V2.0.13](README.md) / [Design Audit Index](../README.md)

Trace finality from specific Accepted records, node labels, and double-root recovery.

Implementation entry: [contracts/contracts/l1/L1Settlement.sol](../../../contracts/contracts/l1/L1Settlement.sol) / [node/settlement.go](../../../node/settlement.go) / [snapshot/authenticate.go](../../../snapshot/authenticate.go). Development evidence: [M5 Continuous Settlement and Specific Record Finality](../../plans/m5.md#continuous-settlement-and-record-specific-finality) / [M5 Dual Roots Snapshot and Post-Anchoring Replay](../../plans/m5.md#dual-root-snapshot-and-post-anchor-replay).

## 11. L1Settlement Contract Specification

### 11.1 Authoritative Status and Permissions

The same physical contract management DA Registry and Accepted state; verifier is deployed independently, with HistoryRegistry/AcceptedFinalityVerifier also independent. Logical Solidity state (layout, ABI, and precise types to be Profile):

```solidity
mapping(address => bool) authorizedDAPublishers;
mapping(address => bool) authorizedProvers;
// Non-zero count indicates registration; max count is limited by the Profile.
mapping(bytes32 => uint32) registeredBatchBlobCounts;
mapping(bytes32 => bool) registeredPublications;
struct AcceptedRecord {
    bytes32 batchID;
    bytes32 settlementProfileID;
    StateAnchor postAnchor;
}
uint64 latestAcceptedHeight;
mapping(uint64 => AcceptedRecord) acceptedRecords;
```

The GenesisAnchor and SettlementInstanceID are authenticated by the deployed Profile, and the Genesis Accepted is not forged. When H=0, the real GenesisAnchor is read; subsequently, latest points to the real immutable record. The AcceptedID uses the format `Keccak256(abi.encode(DOMAIN_ACCEPTED, NetworkInstanceID, SettlementInstanceID, batchID, settlementProfileID, postAnchor))`; the start/parent/Blob sequences are bound by the Manifest of the BatchID, and the specific Accepted authentication is derived from this immutable record. There is no root/cursor write allowed by an administrator. The Owner undergoes a two-stage transition, is non-zero, and does not renounce; `setDAPublisher` and `setProver` are independent collections and events, which are not synchronized from the L2 Registry, and neither DAAdmin nor ProverAdmin are added. The msg.sender is directly checked, and the wrapper is authorized to be checked with its own address; unauthorized wrappers do not have permission for external callers. The right to revoke publication does not revoke the historical Publication; the right to revoke Prover does not revoke the legitimate historical Accepted; without authorization, new publication/acceptance is not possible. The ordinary authorization management on L1 does not alter the protocol upgrade permissions.

### 11.2 Acceptance Algorithm

```text
acceptRange(manifest, publications, openings, publicValues, proof):
    require authorizedProvers[msg.sender]
    require protected settlement route enabled
    parse strict manifest; compute BatchID; check network/profile/resource limits
    require registeredBatchBlobCounts[BatchID] == len(manifest.blob_versioned_hashes) > 0
    require manifest.start_height == latestAcceptedHeight + 1 (checked)
    require publicValues.parent_anchor == currentAcceptedOrGenesisAnchor() // all fields
    require manifest.parent_block_id == parent.consensus_block_id
    require manifest.end_height == publicValues.post_anchor.consensus_height
    require manifest.last_block_id == publicValues.post_anchor.consensus_block_id
    require publicValues matches BatchID, ReplayCommitment, domain, authorized profiles
    require valid H/E bounds (full equality/transition certified by final proof)
    verify ordered Publication coverage for complete Manifest from registered IDs
    verify OpeningDigest matches PublicValues and every KZG Opening (§6)
    require approved HistoryRegistry authenticates exact historyCheckpointID
    require approved historical verifier validates proof over exact PublicValues
    store immutable AcceptedRecord at manifest.end_height
    advance latestAcceptedHeight atomically
    emit RangeAccepted(start, end, AcceptedID, BatchID, authenticated anchors)
```

Any failure will trigger a rollback of the entire call, with no PendingAccepted, challenge period, or manual approval. The verification entry prevents external calls from re-entering and errors; Verifier routing is used for controlled verification calls. The system must not show a semi-accepted state before or after a unique atomic commit. Multiple authorizations exist; only a complete Batch that meets the current cursor and parent anchor can succeed at the same time. Duplicate acceptations, jumps, partial Batches, and cross-Batch aggregate acceptations are all rejected. The competitive release does not equal the fork selection rules. If an accepted H causes the local Batch prefix to expire, the remaining unaccepted history that has not been covered by a valid continuous task will be replanned according to §7.1.2, without retaining the old Batch acceptance. The authorization Prover can use the historical registrations of other authorization DA Publishers without additional DA rights. The proof calculator can be different from the submitter.

The acceptance does not require the current transaction to be in an Ethereum Safe/Finalized state, nor does it require the local node to have advanced the strict DA Safe Head. If the necessary checkpoint registration, approval routing, or historical evidence for State/History Proof is missing, acceptRange must be rejected; legitimate L2 production and DA releases that do not rely on the missing items can continue. The L1 reorganization allows for the revocation of unfinalized Publication/Accepted items. Nodes and operators will rebuild the index based on the actual L1, without rolling back the authenticated history or Signer of the L2. An invalid L1 or proof cannot be bypassed through the owner's permissions.
## 12. Accepted Finality Verification

The standalone `L1AcceptedFinalityVerifier` uses a shared history verification library with §10, a dedicated Accepted Finality Guest, and a protected, independent versioning verifier. The public authentication entry does not require DA Publisher or Prover permissions; it verifies historically immutable facts without creating new Accepteds.

```solidity
function authenticateAcceptedFinality(bytes32 acceptedID,
    bytes32 historyCheckpointID, bytes calldata proof) external;
function isAcceptedFinalized(bytes32 acceptedID) external view returns (bool);
```

Logical authentication: Check the precise HistoryRegistry checkpoint. The Guest recalculates the checkpointID from the actual full checkpoint field, and authenticates the true final Ethereum Execution StateRoot. It authenticates the complete MPT Proof of L1Settlement historical accounts, addresses/instances, code identities, applicable actual proxy implementations, and Storage Layout. Verify specific non-empty AcceptedRecord (H>0, the record exists and the slot matches postAnchor.H), BatchID, Settlement Profile, and all StateAnchor fields from the corresponding acceptedRecords slot. Recalculate the AcceptedID independently. GenesisAnchor does not constitute an Accepted record. Finally, the public values bind the network, contracts/instances, checkpoint, and acceptedID. L1 stores this fact in a permanently idempotent cache after verification by the approved program. When bridge consumption occurs, specific CL/EL/Outbox anchors are bound through the determined AcceptedRecord and authenticated ID. It is not allowed to only check the latest height, events, receipts, the current accepted flag, fixed waiting time, or RPC tags. The Cache only authenticates this immutable historical record, without verifying the current mutable permissions or fund status. The same new acceptRange cannot immediately prove its Finality; previously independently authenticated records can be reused.

M→E: The current Epoch root originates from a specific Accepted-finalized Outbox checkpoint; sealed or closed historical roots and refund final states can be authenticated via the actual historical MPT under the Accepted EVMStateRoot in accordance with Main Spec §§6.7 and §6.10. The bridge still verifies message membership, as well as current consumption/assets/authorizations and refund exclusivity. E→M: L2 Earn/Claim/Mint and the two operational Vaults do not wait for per-transaction L1 finalization. BootstrapProof must prove a specific Accepted-finalized record with cumulative `E > GenesisE`; the bridge is disabled first, with the target receiver preparing ahead of the source sender; it does not rely on the bridge itself being activated. Old chain migrations only inherit an independent Genesis State and cannot reuse the Accepted/Blob cursors from the old chain.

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

### 13.1 Four Types of Progress

| Head | Define |
|---|---|
| Local | Verified and jointly installed real Metis CL/EL results, distinguishing signed from installed versions |
| Strict DA Safe ( `L1_DA_SAFE` ) | The complete official Batch in independently verified Ethereum Safe View, after restoration, carrier/Replay verification, and formation of a continuous historical prefix from full STF replay |
| Accepted (`L1_ACCEPTED`) | The actual contiguous Batch or StateAnchor accepted by L1Settlement on canonical Ethereum; only after matching with the locally installed history can the corresponding block be marked. |
| Finalized (`L1_FINALIZED`) | The locally installed local history matches the specific Accepted complete identity, and this Accepted has been independently verified as an authentic Ethereum Finality; the node index does not replace on-chain payment verification. |

Run Ethereum CL and EL independently to obtain verified Safe and Finalized views. Optimistic views and RPC `safe` tags carry no final authority. Strict DA Safe and Accepted can advance independently and need not satisfy `L1_DA_SAFE >= L1_ACCEPTED`. When Accepted exceeds the locally installed H, report only the L1 observation and pending sync status. Height alone does not establish local acceptance or finality.

Standard EVM RPC tags map to authenticated, jointly installed local history. `finalized` uses the latest actual execution anchor corresponding to the specific Accepted-finalized record. For `safe`, consider the strict DA Safe and finalized candidates. Verify each candidate's network and instance, actual BlockID, CL and EL roots, execution hash, and ancestry in the same authenticated local history. If both candidates pass, use the newer actual execution anchor. If only one valid anchor is available, use it. If neither has a valid installed anchor, report that the tag has yet to be reached and return no fabricated block. A candidate without evidence of identity or ancestry is ineligible. Handle actual authentication conflicts by halting safely under §13.2. Never merge different histories by taking the maximum H or E. Consensus-only blocks map to the execution anchor they inherit. A higher H does not create a new E, and the same E must have the same execution identity.

This RPC mapping does not advance strict `L1_DA_SAFE`. An Accepted-finalized record or an installed Snapshot is insufficient evidence of full Batch recovery and Replay. The mapping does not confer bridge payment rights. Query strict DA Safe, Accepted, Finalized, H/E, and their authentication evidence separately. After an L1 reorg, recompute the external index and RPC mapping from actual evidence. Preserve the authenticated local history and Signer state.

The development derivation process independently verifies settlement history from a view jointly confirmed by the full CL and EL. It can replay in a separate database and then atomically publish the index for nodes run by the same operator. RPC pins the installed identity before checking the specific Accepted record. Conflicting identities at the same height are handled under §13.1. After an unfinalized fork, recompute external observations and build cursors while retaining the frozen preimages. [Development Acceptance](../../plans/m5.md#continuous-settlement-and-record-specific-finality)

### 13.2 DA Derivation and Common Replay Import

```text
OnEthereumViewUpdate(view):
    authenticate view and relevant official publication/settlement events + state
    resolve manifest by BatchID (from L1 event/canonical ABI bytes)
    collect complete publication coverage in the chosen Safe View
    retrieve each original blob, verify commitment/versioned hash and identity
    validate strict packing/segments/records and replay commitment
    verify entire batch against authenticated parent via common Replay Import
    extend only continuous DA-safe history; recompute on view reorg
```

Complete Batch Safe: All necessary publications must be based on actual canonical transactions and events, plus their corresponding registration in the verified contract, all established within the authenticated Safe View; Only when the Manifest text is publicly available, all positions are accessible and correct, the complete Batch is successfully verified and replayed can advance to the strict DA Safe Head; Partial releases or only partial verification do not advance the process. Historical data with the same canonical BlockID/Root and complete STF verification evidence can reuse previous verification conclusions; The Snapshot checkpoint installation is not a verification evidence for each H STF, but still verifies the complete DA encoding, Replay, preimage identity, and the current L1 carrier coverage; It is not possible to compare only the maximum H. A complete and valid Batch can overlap with other Batches, deduplicated by actual BlockID and advanced from the same prefix that has been continuously certified; No partial Batch Settlement is introduced.

Common entry point is consistent with P2P: verify the source history Schema, true parent state/historical source, full specification preimage, signing, complete STF; call the main specification for a idempotent installation with `CommitSignedResult`. If there is no history, recovery can be performed, and lagging nodes can obtain Replay from the official DA + archive without requiring additional signing by Validator or Sequencer; leading nodes can independently compare with the history. When a genuine conflicting signature within the native unique signing responsibility domain is authenticated, SAFETY_HALT is triggered and evidence is preserved, without requiring both branches to be fully executed; any Publisher with error data or invalid signatures only rejects candidates, and cannot trigger any DoS chain stop. Similar shutdown occurs for genuine Accepted-finalized conflicts with authenticated history. Unfinalized L1 Reorg only recalculates the external index, without automatically rolling back installed CL/EL or signer.

FinalityTracker stores reconstructable Range/Checkpoint entries, along with actual BlockID/CL Root/ExecutionAnchor/Outbox, L1 publication/accepted/finality evidence, and confirmation levels, linking them to actual Ethereum block hash/tx/log/authentication status. The maximum height is only for query optimization purposes. It is derived from both the strict DA Safe and standard RPC safe, with mappings verified according to §13.1 for complete identity and ancestral relationships. Within the same Safe View, available official publications and archives are attempted first, and the next recoverable H is determined based on the actual recovered continuous prefix. Other candidate heights clear old gaps. The observer publishes progress and the first identifiable gap along with the settlement index, which is displayed by the node according to §8.2.2 of the main specification. The Tracker does not participate in CommitID, state root, block validity, or Bridge payment rights. The node also independently reports CL Published L1Anchor and EL Applied L1Origin.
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

Ethereum does not guarantee permanent Blob storage. The DA Archive durably preserves the exact original Blob before publication. After release, it includes the actual L1 source and authentication evidence. Content addressing works with HTTP/Object Storage/CDN/Independent Mirrors; downloads are based on object domain, length, content Hash, KZG, and historical authoritative verification. The archive does not produce consensus or payment authority. Only after having at least independent redundant archives and recovery evidence is it allowed to prune a single copy; service coverage, retention policies, auditing, and failure alerts are operational barriers, and there is no guarantee of unlimited data access. Historical references cannot refer only to private APIs. Signing responsibilities are separate from the minimum data required for published canonical DA. Local obligations such as failed recovery rounds and pending bids must be retained even when omitted from published DA.

Before acceptance by Builder, it must be ensured that the original specification Record meets the conditions for durable storage or reliable retrieval; initially, the DA Tool directly performs durable storage of the specification Record stream. If node/archival object references are used in place of the local original, there must be a durable retention mechanism coordinated with the source GC/cropping (such as explicit pinning/refcounting or equivalent retention protocols), linking to the actual H, BlockID/CommitID, specification length, and content identity, with verification of actual accessibility; merely storing a Hash or a retrievable address without a retention commitment is insufficient. The retention responsibility extends from before acceptance until it is confirmed that other verified durable copies meeting recovery and redundancy requirements exist and that related tasks have been safely transferred; Prepared/broadcast/temporarily Accepted states or local cursor advancement do not constitute permission to delete. During candidate abandonment, competitive replacement, and Reorg, it is also necessary to ensure that remaining historical/frozen tasks can still be recovered, to avoid the inability to rebuild after the active Encoder state is lost or to prevent gaps between source node GC and the transfer of retention responsibilities.

The Snapshot acceleration sync only accepts certified Accepted-finalized StateAnchor. It independently recalculates the CL SMT/EL MPT two roots and feasibility, and authenticates the Header/BlockID, execution hash, Outbox, native economy, permissions, bridge state, and necessary historical inputs for further execution (such as BLOCKHASH window and authenticated parent L1Anchor). The dual roots do not authenticate the historical Header separately; they verify historical data based on the actual state anchor and the specification parent chain, as well as verifiable archive validation. Without sufficient data, no execution or signing is initiated. After confirming no authenticated historical conflicts and unresolved signer/CommitID responsibilities are resolved safely, a joint durable installation checkpoint is performed without re-executing payments or historical conversions; subsequently, H+1 Replay is carried out. Only installing checkpoints does not mean the previous Batch has been fully verified, and strict DA Safe is not enhanced. The actual execution anchor that has been installed and has a certified Finality, can participate in the standard RPC finalized/safe mapping according to §13.1. The responsibilities of the Signer are not affected by Snapshot rollback; all historical Witnesses and Replays are still restored via archive authentication.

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

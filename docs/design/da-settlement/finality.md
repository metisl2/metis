# Settlement, Finality, and Recovery

[DA, Proof and Settlement Specification](README.md) / [Design Audit Index](../README.md)

Trace finality from specific Accepted records, node labels, and double-root recovery.

Implementation entry: [contracts/contracts/l1/L1Settlement.sol](../../../contracts/contracts/l1/L1Settlement.sol) / [node/settlement.go](../../../node/settlement.go) / [snapshot/authenticate.go](../../../snapshot/authenticate.go). Development evidence: [M5 Continuous Settlement and Specific Record Finality](../../plans/m5.md#continuous-settlement-and-record-specific-finality) / [M5 Dual Roots Snapshot and Post-Anchoring Replay](../../plans/m5.md#dual-root-snapshot-and-post-anchor-replay).

## 11. L1Settlement Contract Specification

### 11.1 Authoritative Status and Permissions

L1Settlement manages DA publication and the Accepted cursor. The Range verifier and HistoryRegistry proxy are separate deployments. The [approved storage layout](../contracts/settlement.md#52-manifest-publication-and-real-blobhash) fixes the network and instance at slots 5 and 6, `proofConfigs` at 7, upgrades at 8, the publication bitmap at 10 and Accepted records at 12. Slot 13 packs the initial version and latest Accepted execution time. The schedule prefix mapping occupies slot 14.

```solidity
struct ProofConfig {
    address verifier;
    uint32 protocolVersion;
    uint32 historyVersion;
    bool enabled;
}
struct AcceptedRecord {
    bytes32 batchCommitment;
    bytes32 proofConfigHash;
    StateAnchor postAnchor;
}
mapping(bytes32 proofConfigHash => ProofConfig) public proofConfigs;
mapping(uint32 => bytes32) scheduleCommitments;
mapping(uint64 => AcceptedRecord) acceptedRecords;
```

Initialization approves the first proof program and version prefix. The protected ProxyAdmin owner can approve additional program commitments for an existing version pair. Verify the adapter and recompute P = ProofConfigHash from the approved program, protocol and history rules. The unique key P is permanent. Its slot holds verifier, protocol version, history version and enabled at byte offsets 0, 20, 24 and 28 from the low end. Disabling P stops future submissions through that route and leaves all records and checkpoint versions intact. Delayed submission requires an enabled matching route and the exact proof for its P.

A separate `appendUpgrade` requires the next consecutive version, an enabled route for the active Registry version, and a strictly increasing activation later than both the last accepted execution time and Ethereum block time plus one second. Retain the full old plan. Before either protocol or independent Registry activation, verify coverage for outstanding and future obligations, match the approved Guest rules to each Registry deployment, and coordinate finality, clock skew, prebuilt work and signed Opens. Keep the necessary old programs available.

The separate nonzero business Owner uses two-step transfer, cannot renounce, and manages `authorizedDAPublishers` and `authorizedProvers` independently through `setDAPublisher` and `setProver`. Check the immediate caller, including wrappers. Revocation affects future calls. The business Owner cannot approve or disable configurations, append upgrades, set a root or advance the cursor manually.

Before the first acceptance, `currentAnchor()` derives H=0, E=0 and an absent Outbox from the four Genesis commitments. Later it reads the immutable endpoint at `latestAcceptedHeight`. Each 384-byte record contains BatchCommitment at [0,32), actual ProofConfigHash at [32,64), and the ten-word PostAnchor at [64,384). The second word equals the third public word.

```text
AcceptedID = K(abi.encode(D("METIS_ACCEPTED_V1"), NetworkInstanceID,
               SettlementInstanceID, BatchCommitment, ProofConfigHash, PostAnchor))
```

### 11.2 Acceptance Algorithm

Select one version from the full approved schedule at both L2 execution times. Publication supplies each 256-byte Manifest. Acceptance supplies one claim for 1–64 consecutive complete Batches, including the singleton case. Its packed range is four consecutive unsigned big-endian 64-bit values in start height, end height, start execution time, end execution time order. The proof establishes these bounds from the actual Manifests and records, every Open’s applicable rules, the first parent, intermediate anchors, CL-only inheritance, historical requests and transitions. All Batches share one authenticated checkpoint. See [Blob and list commitments](publication.md#6-blob-binding-and-da-guest).

```text
acceptRange(bytes32 P, SettlementClaim claim, bytes proof)
    require authorizedProvers[msg.sender]
    (ids, range, replay, checkpoint, post) = claim
    (start, end, firstTime, lastTime) = unpackRange(range)
    require 1 <= ids.length <= 64 and start == latestAcceptedHeight + 1
    require end >= start and ids.length <= end - start + 1
    require latestAcceptedExecutionTime <= firstTime <= lastTime
    v = versionAt(firstTime)
    require versionAt(lastTime) == v
    h = historyRegistry.checkpointVersions(checkpoint)
    config = proofConfigs[P]
    require h != 0 and config.enabled and (config.protocolVersion, config.historyVersion) == (v,h)
    parent = currentAnchor()
    require post.H == end, nonzero block ID and consensus root
    require 0 <= post.E - parent.E <= end - parent.H
    check fixed-domain Outbox continuity and exact EL and Outbox inheritance if E unchanged
    masks = [publishedBitmap[id] for id in ids]
    require all masks nonzero
    batches = BatchCommitment(ids)
    publication = RangePublicationCommitment(range, masks)
    values = abi.encode(network, instance, P, scheduleCommitments[v], batches,
                        replay, publication, checkpoint, parent, post)
    require exact ABI true from config.verifier for values and proof
    acceptedRecords[end] = (batches, P, post)
    latestAcceptedHeight = end
    latestAcceptedExecutionTime = lastTime
    emit RangeAccepted(AcceptedID, batches, start, end, parent, post, P, ids)
```

The public values occupy 896 bytes. The eight leading words precede the parent at [256,576) and post at [576,896). The Guest derives the expected full masks from authenticated Blob counts. A partial nonzero L1 mask changes word seven and fails proof verification. Only the final endpoint creates a record. Every failure reverts the call. A competing acceptance changes the required parent. Replan uncovered work under §7.1.2. A Prover can use another authorized Publisher’s publications.

Acceptance can occur before Ethereum marks its transaction Safe or finalized. If the necessary checkpoint registration, approval routing, or historical evidence for State/History Proof is missing, acceptRange must be rejected; legitimate L2 production and DA releases that do not rely on the missing items can continue. The L1 reorganization allows for the revocation of unfinalized Publication/Accepted items. Nodes and operators will rebuild the index based on the actual L1, without rolling back the authenticated history or Signer of the L2. An invalid L1 or proof cannot be bypassed through the owner's permissions.

The Go Submitter uses the configured full Ethereum CL/EL pair to select its live execution view. It checks the approved Settlement deployment and reads its latest Accepted anchor at a single canonical block hash. This view guides Batch preparation and publication. Safe and finalized authentication use their separate reference and evidence requirements.

## 12. Accepted Finality Verification

Two proofs of history serve different decisions. Before acceptance, the Registry proxy must contain the exact checkpoint in the Range public values. The History Guest covers the parent and every required UPDATE candidate, including results without NORMAL execution. After acceptance, a checkpoint must cover the actual Ethereum state containing the record. The first check cannot establish the second.

### 12.1 Native endpoint verification and T21

Genesis and the approved route fix governed L1 proxy addresses and runtime CodeHashes. Deployment checks and audit records also verify the initial implementation addresses and code, ProxyAdmin and UpgradeOwner. Runtime authentication directly trusts protected ProxyAdmin governance. A historical state proof establishes the proxy account and its storage at that root. It does not establish which implementation preserved the intended semantics. Governance must authorize upgrades, audit implementation code and dependencies, preserve layouts, history and business semantics, and control privilege transfers separately from business ownership. Incompatible layout or protocol changes require a formal protocol upgrade. This trust applies only to those governed proxies. Continue to verify proof programs, verifier identities and non-proxy code as specified.

1. Authenticate a finalized Ethereum execution state from the approved trust anchor using FinalizedEvidence. Check the Registry proxy and runtime CodeHash under that root. Prove the canonical nonzero uint32 `checkpointVersions[checkpointID]` under its storage root. Require the same version in the [eight-word preimage](../contracts/settlement.md#61-l1historyregistry-p0) and recompute its ID. Match the Ethereum genesis and Registry instance. Use independently approved rules for that genesis and version, with the slot of each historical object selecting its SSZ layout. This checkpoint may be newer than the one used for settlement.
2. Verify the historical SSZ path from that checkpoint to the execution state containing the Accepted endpoint. Use the fork’s payload or executed-parent semantics. Open the Settlement proxy and check its runtime CodeHash under this second state root. Prove slots 5 and 6 for the network and instance and all twelve words beginning at `keccak256(abi.encode(uint64(height), uint256(12)))`. Check the endpoint and Outbox. Preserve the record’s own ProofConfigHash and recompute AcceptedID. Reject a missing or substituted word. No current or initial configuration lookup, implementation slot or implementation account proof participates in either opening. Never splice witnesses across the two roots.
3. Index by network, Settlement instance, H, AcceptedID and checkpoint. Preserve independently authenticated alternatives for the same ID. Compare the exact range endpoints in incoming Finalized facts and recovery archives against authenticated local Finalized facts, reauthenticated recovery intervals, installed certificates including those attached to signed history, snapshots and retained rotation checkpoints. Check each common endpoint before reading the replay cursor or retrieving DA, even when the last endpoint agrees. For a mounted archive, compare the entire authenticated chain before selecting the requested prefix. This includes common endpoints beyond the target. A requested ID alone supplies no evidence. When two independently valid IDs conflict at one endpoint in the same deployment, preserve both and halt affected operations. Reject a different deployment without halting, including when the first observation after restart has no shared endpoint. An interior height, coverage index, replay cursor, malformed candidate or unavailable RPC cannot establish a conflict.

T21 maintains a shared recoverable collection for all endpoints, including those with no messages. Journal requests and registrations before submission, recover by checking canonical inclusion, and retain registration preimages, finalized root evidence, SSZ history and Settlement openings. Rebuild derived indices by verification. A file, event, receipt or process exit code never establishes authority. Nodes, DA recovery and permanent publishers independently verify the same evidence. Snapshot import requires its own authenticated trust input.

Live Ethereum execution uses the record on the chosen branch immediately. It does not advance node finality, authorize Archive backfill, permit pruning or satisfy the network release gate. Missing post-acceptance evidence delays those consumers while independent work continues.

## 13. Node synchronization, Safe Head, and FinalityTracker

### 13.1 Installed settlement anchors

| Progress | Authority |
| --- | --- |
| Local | The jointly installed CL/EL Common Head |
| `daFinalized` | Highest continuous finalized publication coverage matched to local installation |
| Accepted | A specific L1Settlement record observed on the primary canonical execution view |
| Safe | The highest Accepted record proved under the common Ethereum Safe execution state root and matched to local installation |
| Finalized | The highest locally installed Accepted record independently authenticated by Ethereum finality and the approved HistoryRegistry |

The common Safe view inherits the authenticated finalized execution anchor. Each independently operated CL/EL pair caps its view at the fully executed justified checkpoint and its canonical EL Safe header. The verifier pins an execution block hash, verifies the approved proxy account and code against its state root, proves the network, instance and latest height at slots 5, 6 and 4, and opens the complete Accepted record, then confirms the view again. When the latest endpoint cannot be used, authenticate the ordered Manifest preimages against the Accepted BatchCommitment. The first Manifest locates the preceding endpoint. L1 reorganization can withdraw Safe while retaining authenticated finalized evidence.

The standard EVM tags resolve the chosen endpoint to its actual installed execution block, including CL-only endpoints that inherit E. The finalized endpoint is the lower bound for effective Safe. Local matches include BlockID, CL and EL roots, execution hash, and Outbox. A contradiction with authenticated finality halts affected node operations. The native settlement view includes Safe, SafeID, SafeView, Accepted, and Finalized. A snapshot supplies Accepted when the canonical observation is absent or older than the base. If a covered observation fails the local block or Outbox match, report no Accepted and a zero AcceptedID while retaining the independent Finalized floor. Observations ahead of Local disclose the anchor with zero Time on the wire. Settlement proof verification uses the node’s own L1 sources and approved authority.

The [node](../../../node/settlement.go) checks every newly covered Finalized endpoint against installed history. Within the same Settlement instance and state checkpoint, it can reuse a successful match on the append-only history when the AcceptedID, block anchor and Outbox opening are unchanged. The current observation supplies the registration and Batch metadata. Reopening the node or changing the checkpoint requires a fresh pass. The node compares cumulative CL and EL Pebble WAL input within one open session. A successful signed append can advance both counters for the matched prefix only if they still matched before installation. Other observed writes require a fresh pass at the next publication, even if they only changed an index. A read error leaves the last successful observation in place and triggers a full retry. These counters only control reuse. They cannot authenticate history or detect a device failure that produces no write.

Each publication also rechecks one previously matched height, moving from higher to lower heights and wrapping at the oldest. With a stable set of N distinct installed endpoints, N successful publications cover the set. The full diagnostic view reopens all covered records immediately. The [status response](../../guides/node-observability.md) records the time, installed height, requested bounds and error of the latest full check or failed publication. Pinned readers select a matched predecessor within their own installed history. Safe can still be withdrawn independently.

#### Finalized publication coverage

The [DA worker](../../../internal/l1sync/da.go) takes the higher of its validated durable endpoint and the Finalized record projected onto this installation after identity, Outbox and conflict checks. A locally matched authenticated Snapshot qualifies. Reusing this prefix relies on approved Settlement proofs binding each full mask and all intervening history. A later Accepted record cannot supply an intermediate endpoint.

The [installed view](../../../node/settlement.go) caches the checked Finalized floor, the effective DA endpoint and the next authenticated height above Local. Settlement publication and installation across that height refresh the projection. Installation checks every newly reached authenticated endpoint and reuses previous matches on the same append-only history. An idle poll reads the cached floor. A failed read for a new DA endpoint leaves the previous observation available to RPC, Safe and Accepted updates. If installation reaches a conflicting authenticated Finalized record, the node publishes the committed head as halted and returns the safety halt and any evidence storage error to the installer.

Start at the greater of the proxy deployment block and the CL Published L1Anchor execution number at the prefix, inclusive. With no prefix start at deployment. A CL-only endpoint inherits the installed execution publication. Later Batches may already have been published before acceptance. Neither the acceptance block, the EL Applied L1Origin nor the latest local publication determines the start.

Scan through the authenticated dual-reference finalized execution tip. The [bitmap proof](publication.md#72-authenticated-blob-coverage) may use a newer authenticated root covering the entire window. For each canonical Manifest independently, require one supported scheduled version, legal height and Open execution-time bounds and the installed parent and tail BlockIDs. Fold every unsigned ReplayRecord in order using the local schedule and compare both commitments and both Open times. Bound the walk by the minimum record size and the accumulated expanded byte lower bound. An unavailable prefix across a Snapshot leaves the entire Batch pending.

Merge verified intervals by increasing start H while the next start minus one is at most the current endpoint. Preserve disjoint suffixes and never truncate a Batch at Local. Retain confirmed progress on transient failures. See the [durable index](../../../storage/README.md#settlement-observations).

Full and compact repeats can refer to a registration below the scan floor. Resolve the preimage by BatchID from BatchRegistered, including for wrapper calls. Recompute the metadata commitment and ID before matching coverage. Treat a valid g before registration as a lookup hint only. Once N is known require g < ceil(N/6). A nonzero bitmap containing complete groups can support Compact. Partial groups and bits beyond N leave the candidate pending without advancing the prefix. A successful search for that BatchID through a fixed target can retire an unresolved lookup. For both forward and repair scans, halve the query width on an explicit block range or result size limit. Preserve the start, lookup and fixed repair target. Advance only through a successful page. A failed single block still requires failover or backoff. Keep known partial Manifests. A new publication can trigger another lookup. Gaps and persistent lag behind Local trigger bounded forward sweeps over all registrations, alternating the preferred EL even on a fixed target. A full sweep retires missing registrations only through its fixed target. Hints observed above that target remain pending. A registration queues a fresh proof. An empty window grants no coverage.

Recovery authenticates each AcceptedID with the historical ProofConfigHash
in its own record. The deployment identity, approved History rules, scheduled
protocol version and codec select an independently reviewed program. Disabling
new submissions does not revoke historical verification. A later release has
no authority over an earlier interval. Approval to replay without signature
sidecars and approval to reconcile a signing journal are separate decisions.
Authenticated observation suffices to compare conflicting statements.
For every unsigned height, keep the independent Signature Proof reference
and finalized certificate binding together whenever both are installed.
Installation order and the current observer or signer approval do not
change which bindings survive. Recheck approval when completing a pending
installation. When releasing native signatures, bind any installed Signature
Proof to the same replay input in the release batch.

At restart, reopen all required L1 identities. Match each installed
endpoint independently of permission to use unsigned records. Check every
unsigned startup dependency, including complete intervals crossing the
execution anchor. Only the unrelated local history of a rotated observer
may wait until first trusted use under [§8.3.1](../protocol/node.md#831-materials-required-for-the-recovery-closure-must-be-included).
Before use, reject missing authentication and inconsistent replay digests. Reopen the entire bound
finalized certificate and check every Batch commitment even if independent
evidence authorizes the replay. A change in approval leaves a verified
Signature Proof usable for replay and journal reconciliation over its own
coverage. An approved certificate can authorize replay if the independent
proof artifact is unavailable. Reclaiming original CL signatures and releasing
custody require signer approval even without a local signer. Immediately
before relinquishing Prepared custody, recheck signer approval for each
Accepted interval that intersects the Batch, including partial overlaps in
a competing partition.
The GC watermark only bounds the eligible heights. Journal retirement still requires
its own archive and signing checks.
Neither supplies the native History Witness required by a Codec 1 UPDATE.

The publication verifier keeps the authenticated endpoint and ordered Batch
inputs private. Changing any exposed Manifest, Blob hash or location invalidates
the result. A Safe verification is provisional and cannot issue a durable proof.
Finalized evidence retains the route, checkpoint openings, execution ancestry,
receipts, transactions and range events. Stored pages are shared by content
and reauthenticated as untrusted input when reopened. Local release decisions
are never deserialized. The production release table starts empty.

The local finalized index stores the native registration and Accepted
openings alongside each record. Authenticate every opening and compare its
deployment, History version, ProofConfigHash, BatchCommitment, full endpoint
and Outbox before exposing the index after restart. A missing opening makes
the index incomplete. It supplies no evidence of a conflicting finality.
Indexing a verified L1 fact does not require permission to replay unsigned
history with that program.

Log omissions may understate progress. Only independent recovery verifies that the posted bytes decode to the declared history and are retrievable.

### 13.2 Independent official DA replay

Replay locates the Manifest and published positions by BatchID in canonical L1 history. Each successful publication must follow the registration and precede the concrete acceptance, ordered by block, transaction and receipt log. Verify the proxy, both topics, and exact 256-byte registration or 32-byte group data. Require the type-3 transaction's entire ordered hash count to equal min(6,N−offset) at offset=6g. Distinguish wrapper calls sharing a transaction-local Blob list by block hash, transaction hash and log index. Each transaction hash belongs to position `offset + j` and overlapping positions must agree. Fill every position, rebuild the ordered root, and then authenticate bytes fetched by BatchID and position. Archives and Beacon sources may provide equivalent copies of the same authenticated position. Historical receipt and transaction proofs determine the location and the expected versioned hash. Each downloaded Blob is checked against that hash.

An authenticated `RangeAccepted` receipt gives the indexed AcceptedID and BatchCommitment, both anchors, height bounds, ProofConfigHash and the **ordered list** of BatchIDs. Check its emitting proxy, transaction and receipt roots against parent-linked canonical headers. Verify the proxy code, network and instance at the relevant blocks, including calls through wrappers. Recompute the list commitment even for one Batch. Rebuild each complete record, compare its ID, check the next parent, and match the target to the authenticated Settlement storage proof. A different proof program at the next endpoint leaves the parent unchanged.

Resolve registration and complete publication separately for **every** listed Batch. Check the exact order and height, time and parent links from the preceding endpoint. Never fetch a Blob by BatchCommitment. For Safe, replay in a temporary workspace, match the post-anchor and reconfirm the sampled common Safe block. For Finalized, verify the full requested prefix and all anchors before installation. Archive and P2P boundaries may split transport into smaller pieces. Staging or restarting that work confers no earlier finality, signature reclamation or trust in an intermediate height. Missing evidence leaves the whole affected range pending. Preserve contradictions with independently authenticated Metis history and enter SAFETY_HALT.

## 14. Archive, Snapshot, and Recovery

### 14.1 Long-term recoverability

| Component | Save responsibilities |
|---|---|
| Full Node | Current CL/EL status, required historical and recovery data; pruning can be performed after verifying reachability |
| Archive Node | Historical state/Preimage and the reconstructable Witness, as well as the original signing responsibility data, are preserved according to the main specification |
| DA Tool / Builder | Specification for preimages dependent on unfrozen candidates and in-transit frozen tasks, including Record stream or verifiable preimages with clear responsibilities for durable retention, acceptance/waiting/encrypted recovery metadata (§14.2) |
| DA Archive | For each Batch retain the original Blobs, commitments, versioned hashes, Manifest, Replay and publication transactions and block identities. For each accepted range retain the ordered BatchIDs, approved protocol version, proof configuration, schedule prefix, verifier, historical proof and Accepted/Finality data. |
| HistoryRegistry Registration Operation (T21) | §10.4 Requirements/precise checkpoint identity, initial authentication preimage, transaction intent/signature/nonce/specification inclusion and registration status, historical recovery materials and operation records; T17F provides authentication and interfaces |
| Executor Service (Independent) | For special projects, permanently store published Tile/Envelope/RootRef/authentication evidence, allowing reuse of verifiable historical archive; coordinate with the source GC for necessary preimages, without replacing the DA Archive or the source's historical authority |

The Submitter writes the canonical Manifest and every exact original Blob to one configured S3 bucket before it can broadcast a publication transaction. Conditional writes are reconciled by reading the exact bytes. Released objects are kept for long-term recovery. After release, it includes the actual L1 source and authentication evidence. Content addressing works with HTTP/Object Storage/CDN/Independent Mirrors; downloads are based on object domain, length, content Hash, KZG, and historical authoritative verification. The archive does not produce consensus or payment authority. Pruning requires independent archival redundancy and verified recovery. A successful upload alone cannot authorize pruning. Operators must monitor service coverage, retention, audits and failure alerts. Historical references cannot refer only to private APIs. Signing responsibilities are separate from the minimum data required for published canonical DA. Local obligations such as failed recovery rounds and pending bids must be retained even when omitted from published DA.

Before acceptance by Builder, it must be ensured that the original specification Record meets the conditions for durable storage or reliable retrieval; initially, the DA Tool directly performs durable storage of the specification Record stream. If node/archival object references are used in place of the local original, there must be a durable retention mechanism coordinated with the source GC/cropping (such as explicit pinning/refcounting or equivalent retention protocols), linking to the actual H, BlockID/CommitID, specification length, and content identity, with verification of actual accessibility; merely storing a Hash or a retrievable address without a retention commitment is insufficient. The retention responsibility extends from before acceptance until it is confirmed that other verified durable copies meeting recovery and redundancy requirements exist and that related tasks have been safely transferred; Prepared/broadcast/temporarily Accepted states or local cursor advancement do not constitute permission to delete. During candidate abandonment, competitive replacement, and Reorg, it is also necessary to ensure that remaining historical/frozen tasks can still be recovered, to avoid the inability to rebuild after the active Encoder state is lost or to prevent gaps between source node GC and the transfer of retention responsibilities.

The Snapshot acceleration sync only accepts certified Accepted-finalized StateAnchor. It independently recalculates the CL SMT/EL MPT two roots and feasibility, and authenticates the Header/BlockID, execution hash, Outbox, native economy, permissions, bridge state, and necessary historical inputs for further execution (such as BLOCKHASH window and authenticated parent L1Anchor). The dual roots do not authenticate the historical Header separately; they verify historical data based on the actual state anchor and the specification parent chain, as well as verifiable archive validation. Without sufficient data, no execution or signing is initiated. After confirming no authenticated historical conflicts and unresolved signer/CommitID responsibilities are resolved safely, a joint durable installation checkpoint is performed without re-executing payments or historical conversions; subsequently, H+1 Replay is carried out. A checkpoint install verifies the specific Accepted endpoint. Independent DA replay verifies every Batch in the skipped ranges. The actual execution anchor that has been installed and has a certified Finality, can participate in the standard RPC finalized/safe mapping according to §13.1. The responsibilities of the Signer are not affected by Snapshot rollback; all historical Witnesses and Replays are still restored via archive authentication.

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

Builder and Publisher use a DA Tool independent of the node’s CL/EL DB for durable task data. Batches that have not been prepared through Collecting/SealSegment/DecideBatch/FinalizeBatch do not have a formal release status. Recovery is based on a verified common Commit specification record, or on a preimage reference, protocol schedule, parent-child relationships, acceptance scope, waiting start/timeout, and selected task chain that meets the retention requirements of §14.1. If the cached sealed Segment exists, its range, Header, length, and content summary must be recorded as durable, and verified against the corresponding specification record before reuse. The preimage can be recovered first via durability, and then its acceptance status, range, and retention responsibilities are atomically recorded. The acceptance retry is idempotent for the same H, and Records that have not been accepted remain pending. After a crash, incomplete or unreliable activity compression streams are discarded, and continuous Records are recovered from the last valid sealed Segment boundary, or the entire unfrozen Batch is rebuilt from scratch. There is no requirement for the private Encoder internal state of the persistent database. Rebuilding may produce different compression bytes, and recompression during a fault does not violate normal incremental path requirements. If the necessary preimage is not available, an alert and recovery are triggered, without skipping the H.

After a restart and L1 View update, follow §7.1.2 to re-authenticate the actual accepted parent anchor, verify the integrity of the frozen task, rebuild the continuous coverage, and perform BuildCursor. Then decide whether to resume the active candidate or plan a new approach. Do not use the last local height or the maximum task tail height to cover any gaps. The atomic prepared conversion must be associated with the final range, Manifest/BatchID, all original Blobs, and shard locations of the selected local task chain. Large objects must be written in a durable manner and verified for readability before submitting task metadata. Do not advance the cursor to a non-durable output. Once persistent freezing is successful, the original immutable publishing recovery path is entered. Do not re-compress or use different bytes for the same BatchID. Expired tasks are removed from the current coverage, but the still-dependent frozen products or preimages (§14.1) are not deleted. After Reorg, the task can be re-included as a complete and valid task by checking against the current actual parent anchor. The recovery process does not change the acceptance rules of the chain.

At initial acceptance, the durability record waits for a starting point/budget; during operation, an independent Timer is maintained using monotonic timing or an equivalent mechanism. Upon restart, the remaining budget is resumed from the saved duration (downtime is included), without restarting the cycle from scratch. If the system time is adjusted/restored and the remaining budget cannot be reliably determined, non-empty candidates are conservatively treated as expired, and waiting is not extended. After stopping new acceptances, recovery/sealing is performed based on the full record boundary. Retrying or rebuilding original candidates must not circumvent the expired collection budget through re-planning; the areas that truly require replacement are still re-planned based on continuous history and actual resources. Timing and failures during collection, finalization, and release phases are recorded separately (§7.1.1), and local timers or clocks are not used as sources for consensus time or L1 release deadlines.

Publisher: An independent Pebble v2 task database (isolated from node CL/EL DB), with large object content addressing. First, archive and durably persist the frozen Manifest, Blobs, and segments, as well as the nonce, exact signed transactions, and submission intent, before broadcasting. If the response is lost, check the actual nonce/receipt/transaction/canonical chain. A fee replacement with the same content, republication of missing segments, or continuation by another authorized Publisher is permitted; do not include new Blob content in the old BatchID. Restarting restores from durable records and the current canonical L1 view, and unfinalized Inclusion can be rolled back. Changes to authorization, insufficient funds, nonce competition, and L1 reorgs are reported separately; neither Safe nor Accepted progress is advanced due to successful local broadcasting. After the authorization is revoked, only the still authorized entity can perform new operations.
The Go Publisher can reuse the general `txmanager` / `signer` (Local Keystore, AWS KMS) libraries for the Executor special feature; it also retains the exclusive DA account, Blob/Sidecar/segment preimage, task library, and publishing semantics. It cannot reuse the standard Executor trading strategy to avoid weakening the frozen DA publishing responsibilities or historical authorizations.

Prover implements an independent acceptance index, a persistent DAG, and an Artifact library according to §7.3/§9.4. After a crash, it can reuse artifacts after verifying the artifact and input IDs, approved program identity, conditional parent-anchor dependencies, and retention obligations. If it fails, it can be retried. Before submission, check the current authorization, official publication, History checkpoint, and the Accepted parent anchor again. If the submission response is unknown, reconcile the canonical Accepted record and its RangeAccepted event against the intended range, ordered BatchCommitment, actual ProofConfigHash and anchors. Mark a matching settlement complete without repeating `acceptRange`. A shared BatchID alone cannot identify the settlement. If a competing range advances the cursor past the expected parent, mark the submission stale and [replan from the new parent](proof.md#943-state-separation-asynchronous-submission-and-invalidation-handling). Reuse only complete Batches that still satisfy the continuity checks. After L1 Reorg, the Proof that still matches the original input can be reused, but the canonical publication/History registration and parent anchor need to be rechecked. There are no cross-process distributed transactions. Operation suspension/upgrade can be executed independently, without affecting the frozen Batch, real history, or node signing responsibilities.

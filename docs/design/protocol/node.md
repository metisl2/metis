# Joint Installation, Recovery, and RPC

[Native Protocol Specification](README.md) / [Design Audit Index](../README.md)

Track commonly visible headers from cross-library submissions to verify the actual coverage of RPC tags against historical data.

Implementation entry: [node/node.go](../../../node/node.go) / [node/snapshot_install.go](../../../node/snapshot_install.go) / [chainview](../../../chainview) / [rpc](../../../rpc). Development evidence: [M2 Consensus Conversion and Node Installation](../../plans/m2.md#consensus-conversion-and-node-installation) / [M4 Common Head Release and Concurrent RPC](../../plans/m4.md#common-head-publication-and-concurrent-rpc) / [M5 Snapshot Authentication and Node Installation Recheck](../../plans/m5.md#snapshot-authentication-and-node-installation-recheck).

## 8. Node operation, P2P, storage recovery, and RPC

The node module separates **signing responsibilities, agreement status, derived indices, and network transmission**. The core goal is to ensure that no downtime point allows for dual signing, half-installation, repeated economic settlement, or loss of historical verification capability.

### 8.1 Consensus Signature Security and Persistence

#### 8.1.1 Durable records before signing

All signings for Open, Selection, RecoveryNotice, and final production results follow the process: precise preimage and historical context → durable signing intent/non-rollback signing responsibility records → signing request → signing results and delivery; the production result is then verified and combined for installation. The non-rollback signing responsibility records can override WAL/installed Head; normal state rollback/Snapshot cannot revoke already sealed or potential signing responsibilities, nor can it roll back the recovery cycle.

| Signing Party | Logic content that must be preserved for long-term storage |
| --- | --- |
| Height/Attempt | H, Parent BlockID, authenticated parent, first Open and historical evidence, LastAllocatedAttempt/ActiveAttempt, lifecycle, proof of closure |
| Open | Exact bytes, T_open/T_exec, P/Policy/Fence events along with their original observation times, hard deadlines, public L1PublicationPlan, resource directories; real-time source verification materials can be independently and durably preserved and do not belong to the signature original |
| Selection | BidSet, winner, original Bid and execution commitment, signing time/RevealDeadline, signing intent/request ID/response/broadcast and actual delivery record |
| Bid receipt and replacement | Complete recipient linearization sequence numbers, original SignedBid/required descriptors, conclusions for each candidate admission, the highest valid item per Seq and replacement relationships, deadline barriers, and unclosed tasks; references/cleanup responsibilities for replaced candidates |
| RecoveryNotice | Original Selection/historical parameter references, allocated/current RecoveryRound, exact Notice/signing intent/request ID/response, service opportunities, and complete original state of this round available; original receipt time retained |
| Reveal/Production Results | The complete original specification text or the corresponding adjudication/objective cause-and-effect preimage, the sealed complete value/T_cons/BlockID/subsequent root/Jail, the signer's durable signing record, request/signature, verification, and installation progress |
| Restore Data | Parent CL/EL, historical local role and version, fixed L1Anchor/L1PublicationPlan specification inputs, replaceable historical authentication Witnesses with the same facts, ordinary transactions and complete MPT/IMT/RootIdentity authentication evidence, system results, and rollback closure |

If there is a lack of raw materials or an unclear signing fact, it cannot reconstruct another preimage; safety stop is triggered. Restarting a new L1 view or the wall clock does not re-generate the original T_exec, L1PublicationPlan, or the funds/mature/execution hash; the already signed candidate values are not randomly generated again. Safety stop is triggered in case of a genuine signing or a historical finality conflict.

#### 8.1.2 Selection: Responsibility and Production Outcome Signature Security

| Status | Executable actions |
| --- | --- |
| Unselected Attempt | No potential Selection, and the file is reopened only after safe shutdown; retains the same H context and monotonous numbering |
| SelectionSigning/Result unknown | Resume the same request, do not close/switch winners |
| SELECTED, no production results intended/potential signatures | Retain the current responsibility and execution input; the current authorization round can still be relied upon for adjudication, and the window can continue to be used during the same round; when the shutdown/delivery path failure makes the current round unreliable for adjudication, only follow §2.9 to open a new Selection window |
| RecoveryNotice: Intent/signature is in progress or unknown | Seal for the same notification request; do not rewrite this round, and do not allow the old round Worker seal results; only start a higher round if the conditions are met after expiration |
| The current recovery window has been authorized. | Original candidate delivery/availability facts, rulings, and T_cons follow this round verification; the result intent and the next notification intent are mutually exclusive under the same state machine |
| The production outcome intent has been finalized. | The original full value/T_cons/BlockID/CL Root/Jail cannot be modified; only a recovery of the original signing is possible. |
| Production result signature in transit/unknown | Same request and signer conclusion; may have been signed, no separate signing required |
| Signed or installed | Only verification, resending, and idempotent installation with the same complete result |

Each network instance/H can have at most one irreversible Selection and one production result; this Selection may have multiple monotonic recovery rounds as described in §2.9, but only one Notice can be assigned to each round. No new rounds can be added after any result is intended to be established. The conflict domain must be bound to the network/H/historical Validator and object purpose, but changing the parent BlockID, type, host, key, or version does not clear the responsibility; the three result types are mutually exclusive. The purposes of Open/Selection/RecoveryNotice/Result are verified separately. The NO_REVEAL Jail is only derived by T_cons during the first seal attempt and cannot be recalculated after a later Commit. Historical signatures are not reissued due to changes in the current role.

Validator and Sequencer can use a local ML-DSA-65 key from [Metis Keystore V1](../keystore-v1.md) or an immutable AWS KMS ML-DSA-65 key ARN. Both authenticate the public key against the operator configuration and the applicable role. Remove Coinbase from operator.json. The parent member determines the payout. KMS receives the same 32-byte digest as a pure ML-DSA message with an empty context. Restrict the key’s signing permission to the active operator and fence the old operator before transferring its signing journal.

The local backend signs deterministically. Before calling the remote backend for a journaled signing duty, sync a pending dispatch record. Send the signing request once and bound it by the earlier of the caller deadline and three seconds. Commit the accepted signature and removal of the dispatch record together before releasing the response. A confirmed pre-dispatch cancellation or explicit refusal clears the dispatch record and retains the original intent. A Selection reserved by the remote backend also records that it is unsigned. The dispatch record overrides this evidence while a request can have signed. After the cutoff, an expired Selection with durable proof that it is unsigned can be discarded atomically with advancing the Attempt. A retry through a local key clears that evidence before dispatch. A verified timely response survives caller cancellation for exact recovery, with no reply to that canceled caller. An ambiguous response retains the dispatch record and stops operator signing across restart and key changes. An authentic response rejected by a cutoff or safety guard stays in the journal as withheld evidence. A withheld response cannot open a new Attempt or serve as an accepted signature.

#### 8.1.3 Attempt, Height Context, and Close Mutuality

`OPEN/BID_SET_FROZEN -> CLOSED` and `BID_SET_FROZEN -> SELECTION_SIGNING -> SELECTED` are mutually exclusive due to the same durable security state machine and signer. If the parent has not been committed separately, there are no signed selections, no completed in-transit requests, no production result responsibilities, and they are newly assigned after the disk is closed. Only clearly unsigned and non-removable requests can be canceled; the lack of response in local WAL or failure of deadline/broadcast does not indicate absence of signing. CLOSED rejects late tasks; conflicting valid signatures must be recovered/stopped. After the deadline for Selection, no new signing/backfilling occurs, but the original valid signature can be resend. If no normal delivery opportunity is provided, NO_REVEAL is not automatically applied. The ordinary H context does not change role due to a new Attempt or late verification.

The local bid journal distinguishes intake that has not started, intake in progress, and completed intake. Before reserving the first Selection, the Signer holds the journal lock and requires completed intake and the exact signed Open for the active Attempt. It checks the canonical recovery material against the Selection preimage, both AuctionIDs against the Open, WinningBid against the BidID, and the signing and reveal deadlines. The local clock must reach SignedTime before the first reservation and before retrying an unsigned Selection. A stored signature remains recoverable after clock rollback or deadline expiry. The auction validates eligibility, bid signatures and ranking against the parent. Once reserved, the original Selection material takes precedence over the bid journal, including after receipt or metadata loss.

Before reusing a Bid signature, the Sequencer checks the stored candidate against the Bid commitment and authenticates its KeyReveal witnesses against the parent requests without repeating EVM execution. Selected delivery independently checks the stored bytes against the winning descriptor and verifies witness availability, including on recovery rounds.

When reconciling an authenticated Validator result, check all signed auction duties at H before treating an intent or a Bid as inconclusive. A signed Open, Selection or delivery authorization establishes a conflict even if an unfinished Result or a Bid exists. Retain both originals and halt, including when a Sequencer rejoins imported history. With only an unsigned Open or Bid context, retain the authenticated next header across restart and pause conflicting signing for reconciliation. A verified full Record supplies its own authenticated signing context. A standalone header still requires independent parent key verification.

Validator production enters SAFETY_HALT on a conflicting signing duty, an invalid stored signature, or an unresolved signing response during history checks, Result recovery or live production. For every signing slot, a signature without its intent blocks both recovery and replacement of the missing intent. Bid revision and Notice round scans match signatures to intents by exact amount or round. Recovery checks the reserved header, its body and auction commitments, and the record’s signer keys against the parent roles. Undecodable materials, inconsistent commitments, invalid winning bids, mismatched candidate bytes and a completed replay yielding a different header or body are signing conflicts. Transient read failures, including unavailable local public keys, remain retryable.

After Selection, the Signer serializes Notice reservation, final delivery write and Result reservation under the same durable journal lock. Unavailable KeyReveal preimages on a live delivery allow redelivery. Before issuing a new Notice or reusing a prepared candidate, the Validator checks the retained envelope against the winning descriptor and verifies witness availability. A corrupt prepared copy is a signing conflict. Its original receipt time remains distinct from the availability judgment in the new window. If the clock precedes that receipt time, retain the prepared candidate and retry without reserving a new Notice. Once the judgment is durable, malformed receipt bytes, a candidate that differs from the winning descriptor or unavailable required witnesses are signing conflicts even before Result reservation. A temporary read failure or a local clock behind a valid judgment permits retry. The [delivery journal](../../../storage/README.md) records the judgment kind and exact payload length. A truncated receipt is a signing conflict even at the inclusive deadline. The Signer requires the corresponding receipt before reserving or reusing a NO_REVEAL Result. For Direct absence, it also checks the service start and CircuitJudgment against the selected auction, authorized round and complete service window. The Direct absence receipt and CircuitJudgment must exist together at the same height and round. Recovery, receipt writes and Notice reservation reject either surviving half as a signing conflict and preserve the evidence.

A fresh Result request binds the expected round and exact body root to the current persisted window. The retained Result signing material includes the local authorization, unsigned Record and its necessary witnesses. Recovery resumes that exact request. A locally sealed Result in a recovery round requires the original Notice intent and signature to match its frozen authorization. The Signer verifies each completed Notice signature with its local public key. Result recovery, pending installation and installed history checks reject missing or damaged duties as signing conflicts even if a separate authorization copy exists.

Before Result reservation an unsigned Notice remains resumable when its preimage decodes, matches the height, round, Open and Selection, and starts after the preceding deadline. A malformed or inconsistent intent is a signing conflict. A temporary journal read failure permits retry. Before replay or signature reuse, the Signer checks that the stored Record carries exactly the KeyReveal witnesses required by its authentication statements. The Signer verifies the stored openings and the expected outcome of each obligation. A missing, extra or substituted witness in frozen materials is a signing conflict. A committed invalid proof remains valid evidence of the corresponding fault.

#### 8.1.4 Recovery Order and Fault Verification

```text
Recover():
    read and reconcile committed parent, app WAL, safe signer,
        installed heads, result intent/request/signature, Attempt/Selection state,
        bid admission order/barrier, recovery round and notice intent/request/signature
    if result installed:
        verify identical result; repair only derived indices; reannounce
    else if result signed:
        verify exact original; install/reannounce idempotently
    else if result intent exists or signing could have happened:
        restore exact original intent and signer result; stop if unresolved
    else if selection signing unknown:
        resolve exact request; stop if unresolved
    else if unfinished durable recovery notice intent exists
            or recovery notice signing is in flight/unknown:
        resolve exact notice request and preserve its round/window; stop if unresolved
        // Also resume the same intent when the signer confirms the request was not sent/signed.
        re-enter recovery; never rewrite an expired notice
    else if valid Selection exists:
        restore original winner/Open/inputs/T_exec and current authorized window
        if reliable delivery/verdict for current authorized round exists:
            continue that round's verdict with its exact notice and authenticated evidence
        // Old-round bytes/objective evidence may be reused only under current-round rules.
        else if current authorized window remains usable and its service/receipt facts are reliable:
            resume original-candidate delivery in that same round
        else if current pending round meets §2.9 fault conditions and original rules allows recovery:
            seal/sign next RecoveryNotice; serve/reuse original candidate in that window
        else: wait or SAFETY_HALT
        reverify; seal only for current round, after applicable WindowStart and PBTS gates
    else if active Attempt:
        restore original Open/deadlines or close safely
    else:
        allocate next Attempt at same pending H; reuse parent and roles, select rules at new T_exec
```

The above formula must check all records simultaneously, rather than returning results based on a single field. Any conflict shall be resolved first; illegal public Open, missing historical permissions, or unknown signature details are not conditions that allow direct window opening. Installed results are not repeated in economic settlement. Active stop is performed according to §2.9.5 via QUIESCING; without being emptied, all responsibilities must be retained through durability; after recovery is completed, the same result and verification after the next H continue. Actual fault injection includes fsync/device loss, signer lead, various cut points for Notice/result signatures, late worker, cross-cutting deadlines, repeated Validator/Relay faults, half-submission in dual databases, old values late in Commit, damaged Snapshots, upgrade/binary rollback, conflicts across parent/type/domain, and dual signatures; complete scenarios and advancement assertions are detailed in V54.R01–R22. Fence is only restored based on the original event and time, and does not infinitely delay due to restart; the new window does not overwrite the original Fence.

### 8.2 Cross-domain Atomic Storage and Local State Progress

#### 8.2.1 Atomic commit scope

NORMAL Atomic installation range: Real CL SMT/Typed Values/Index/Accounting/Block/Preimage; EL Real block, StateRoot, Standard transaction/Receipt/Withdrawal/requests_hash, System operations; All requests/Transfer/Refund/Credit, Parent L1Origin condition application, Actual OperationsVault/Owner/Source rate, next native configuration, registered indices and principal ledger, This H L1Anchor release, Outbox, Actual bridge transaction state/Consumption/Caller/Cost and one operating balance. Candidate pre-execution does not release Head. Special blocks for consensus only advance CL and inherit the latest real execution anchor, no additional storage for bridge Admission.

#### 8.2.2 Report Local State and External Settlement Progress Separately

Production, signed recovery, single-record replay and range installation finish against the actual installed head before releasing the coordinator. Retire active auctions through the installed H, refresh routing on success, progress or a safety halt, and wake both maintenance tasks when H advances. An overlapping publication can still establish the first receipt time or expose a conflict. A partial replay must account for any prefix already published.

Range installation and state rotation drain pinned state readers before taking the node coordinator. Production resolves outstanding signer duties under the signer coordinator before considering a fresh Open. Readiness and public auction callbacks belong to one production attempt. Shutdown cancels and drains history installations before closing the signer journal or node stores.

Report local signed H, jointly installed H, actual E, and Accepted, Safe and Finalized separately. `CONSENSUS_DECIDED` and `EVM_EXECUTED` track distinct outcomes. CL Published L1Anchor and EL Applied L1Origin are distinct observations. The reconstructable `FinalityTracker` binds L1Settlement evidence to the exact installed BlockID, roots, execution anchor and Outbox. Safe uses a specific Accepted record proved under the common Ethereum Safe state root. Finalized uses independently authenticated Ethereum finality and the approved HistoryRegistry. Accepted records ahead of local H are reported as observations while P2P fills the gap. The index has no authority over block validity, CommitID or payments. Offline DA recovery authenticates finalized Batch publications and replays unsigned inputs through the shared CL/EL state transition. The complete verified workspace is installed atomically. P2P continues to authenticate native signed results.

**Standard EVM RPC confirmation.** `safe` and `finalized` use locally installed L1Settlement Accepted records authenticated in the common Ethereum Safe view and in Ethereum finalized history, respectively. Resolve the records to their actual execution heights. Use the authenticated finalized endpoint as the lower bound for `safe`. See [Settlement Finality](../da-settlement/finality.md#13-node-synchronization-safe-head-and-finalitytracker).



`metis_getSettlementHeads` always includes `daFinalized`. With two L1 references and a Settlement route, this is the highest [continuous publication endpoint](../da-settlement/finality.md#finalized-publication-coverage) confirmed in the same installed view. It returns the full local Head with numeric `H`, `E`, `Time` and 32-byte `BlockID`, `ConsensusRoot`, `ExecutionHash`, `ExecutionRoot`. It is null when disabled or before a positive H is confirmed. An enabled node reports at least its locally matched Finalized Head, including an authenticated Snapshot, and never exceeds Local.H. There is no ordering with Safe. A CL-only result can advance H while retaining E and its hash. No execution tag uses this field.

`metis_getSettlementHeads` returns `executionTags.safe` and `executionTags.finalized` in the same installed view. The `number` for each item represents the hexadecimal count of execution height E, and the `hash` is the corresponding execution block hash. Tags without a valid anchor are denoted as `null`. `safe.source` takes either `safeSettlement` or `finalizedSettlement`, selected based on the consensus height H of the valid anchor; if H is the same, the latter is chosen. CL-only can change the source while maintaining the same execution block.



| External Settlement Index Status | Node Processing |
| --- | --- |
| Local index lag, Accepted is lower than local H | Normal independent synchronization; no change to block validity |
| L1 Unfinalized Record Reorg | Deriving the index from the specification L1 for reconstruction, without rolling back authenticated CL/EL or resetting the signing responsibility |
| L1 Accepted: Exceeds local sync count | Obtain and verify the missing history; finality is not determined based on height |
| Real: Accepted-finalized and certified local history conflict | SAFETY_HALT, maintain original history and responsibilities; do not automatically select a fork or coverage |

A recovery worker forwards authenticated contradictions to the live installation coordinator. The coordinator rechecks the two Ethereum openings or the precise finalized endpoint against installed history, including intermediate endpoints and known snapshot AcceptedIDs. A matching later tip cannot resolve an earlier conflict. Persist the conflicting material before discarding temporary work, keep the installed Head and signer obligations, stop signing and revoke routes. Restart preserves the halt. A malformed record, missing Witness, stale cursor or different signature for the same authenticated header provides no conflicting authority.

The specific L1 payment is still independently verified to ensure its authenticity (§7.4.2).

#### 8.2.3 Pebble v2 Persistence Implementation Baseline

- From Genesis, the CL and EL history databases have used separate Pebble v2 instances. The CL history database stores the preimage of Genesis, signed records, Witness, submissions, and local recovery records. The original execution request for each NORMAL request, the historical DA price per transaction block, and the Vault funding flow are stored in CL based on the execution block hash. The EL history database stores execution blocks, receipts, BAL, codes, and derived indices in the locked geth version format.
- The rotatable state directory also includes a Pebble v2 instance, as well as a freezer for geth state and Trie history. This instance stores geth Path MPT and CL native snapshots in an independent key space, which are validated based on their respective roots. The results for consensus are verified and inherited, and the writing is limited to the native snapshot key space within the CL history database and state database. The state rotation retains two versions of the history database. Physical layout, compaction/GC, and caching do not determine the specification key, root, or business index. [Physical Layout and Key Definition](../../../storage/README.md)
- `CommitID` Exam Coordinator persistent association H, parent-child CL Root, real EL Root/ExecutionBlockHash, BlockID, both parties' preparation/installation progress. Synchronization Batch/WAL or equivalent durable semantics ensure related writes. Cross-database shared releases are completed by the coordinator, with the remote signer and archive being persistently stored separately.

```text
prepare exact verified signed result + recoverable transition
persist durable CommitID and required evidence
sync/install each participating DB for SAME CommitID
verify both installed roots and required index/financial invariants
publish common Head only after both durable and consistent
```

The above equation represents the common visibility/recovery constraint, which does not pre-freeze the coordinator’s internal algorithms or fix the write order between the two databases. If one side writes to disk first while the other has not completed: restart the process to idempotently complete the same valid signed result, or maintain the original consistent state corresponding to the common head and safely stop; unilateral publishing, re-signing, duplicate payments, or backfilling of roots are not allowed. The consensus-specific result is only CL, but it is also protected by Signer Safety and installation progress. The signer’s independent and non-rollbackable signing responsibility records, along with their remote in-transit status, are not equivalent to ordinary database transactions.

Locking down Go/geth/Pebble v2 version, DB format, initialization/platform/parameters, verification of synchronous IO, power outage, asymmetric writing, reachability of historical root/Proof/Witness, Snapshot/GC/Compaction/worst capacity. No claim of Commit without a synchronized OS cache. The legacy DB startup only imports/verifies the frozen migration State; metadata initialization does not modify account status. T01/T12/T23/T24, V24/V72, G-C/G-G.

### 8.3 Data Availability, Archive, GC, and Snapshot

#### 8.3.1 Materials required for the recovery closure must be included

| Category | Long-term recoverable facts |
| --- | --- |
| Consensus | Every signed record retains the BuildContext, production body, candidate and Result signature. Only auction records include Open and Selection preimages, the winning Bid signature and the signed decision window start. Participants keep the original signed Open, Selection and applicable RecoveryNotice, signing duties, delivery barriers and Bid revisions in their local journals. |
| EVM/DA | Real Transactions/Receipt/Withdrawal/EIP-7685 Original Text, System Trace, Actual Fees, DA Binding and Verification Input |
| L1 Source | Fixed L1Anchor/Plan and replaceable Ethereum Finality/Header/Fork/successor verification materials, trusted starting points; original true Blob, Manifest, Publication/Accepted/Verifier, along with reconstructed data from History Registry and FinalityTracker, are archived separately. |
| Bridge | Actual regular transactions: Envelope/MPT/IMT/RootIdentity authentication evidence, historical Caller/Factory/real target results, Outbox/encrypted tree and last Epoch, permanent result and source debit, regular refunds and paid amounts, receipt preparation/decommissioning |
| Funding | Native registration and principal ledger/Nomination/Heap/FIFO/Current configuration/Total/Paid, Owner/Source rate/True Hub queue, OperationsVault receipts and withdrawals, Ethereum vault credits and historical entities, True Reserve/Escrow and retirement/refund |

Allowed for reconstruction via verifiable archive/historical reference; does not allow keeping only a hash, cache, or a generic receipt success flag. See §7.2 for the range of input for replay. All signed Bids correspond to the original candidates, which must be durable; being replaced by a subsequent bid increase does not automatically remove their potential selection/recovery references. Cleanup must be mutually exclusive with references, tasks, and the original responsibilities. Local signing/success audit records for failed recovery rounds are saved according to the operating responsibility, and there is no requirement for the entire round to enter the regular H-based specification Replay. The DA Archive saves the complete original Blob/Manifest before release; verification of independent redundant archives and recovery is performed before creating a single copy for pruning. Snapshots rely on the specific Accepted-finalized StateAnchor authentication CL/EL dual roots and cannot replace the native signing responsibilities.

A disposable replay may evaluate a transition conditionally. Publishing its
generation requires verified evidence for the entire prefix, each ordered
Manifest and each Accepted endpoint including its Outbox. A single descriptor
selects the L1 proof and the last complete AcceptedID installed under it.
Only the generation switch publishes the descriptor, cursor and CL/EL data.
Reopen the complete L1 publication proof and bind its deployment and
Accepted identities before using its intervals. Check local records, ordered
commitments and current authority before replaying any unsigned row.
If permission is withdrawn, require independent coverage of each dependent
height with the same record identity.
Resuming skips only complete, reauthenticated intervals above the imported
snapshot. Any supplied overlapping History is checked at its original parent.
A signing journal also needs explicit permission for each unsigned interval.

**Authentication after state rotation.** Let S be the imported snapshot
height (Genesis by default), C the current verified state checkpoint and T
the jointly installed Common Head. Only a non-signing node with C > S may
defer authentication of retained records in (S,C] outside the transitive
dependencies of startup. Authenticate Genesis, the original snapshot,
C including CL/EL roots, source and Outbox, deployment and finality facts,
durable halt evidence, WAL and pending range intents. Fully execute (C,T]
and compare the result with the installed head. A proof used across C
still requires its complete interval. Rotation preserves S and the distinct
rule for a proof crossing an imported snapshot. Signing requires complete
state retention and reconciliation of all duties.

An endpoint can use an authenticated checkpoint, executed history or an
independently opened Settlement anchor. Bind the height and network,
recomputed BlockID, commit, EL hash, number and root and required Outbox.
For other endpoints authenticate the underlying Replay first. A local
commit, locator or coverage hint alone establishes no authority. Trusted
reads, including offline tools, must apply the [history rules](../da-settlement/proven-replay.md#authentication-of-retained-history)
before use. A missing row, failed read, damaged binding or insufficient
approval blocks dependent operations. Independent history remains usable.
Preserve and halt on confirmed contradictory authenticated observations,
including observations made before a later Witness failure.

#### 8.3.2 Snapshot Import and Service Coverage

The SSZ Value/SMT Node/Witness reachable through CL Root is consistent with the root level. It includes Heap ordering, FIFO Head/Tail/unpaid/anti-duplication, native configuration, nominations, registration, discipline, historical payment records and cumulative totals; the same recent EL Anchor, real EVM Registry/Owner/rate/fund hub queue, Bridge/Outbox, L1Origin historical projection and parent L1Anchor, as well as signing responsibilities, are recovered simultaneously. Before GC/Compaction/Archive pruning, the required historical reachability is proven, but old benefits/unpaid/global counts/RootIdentity are not cleared, or the history is replaced with a new Owner/Executor. When there is a lack of historical bridge Proof, affected messages are rejected, and consumed/recoveries or mandatory block output obligations are not reported. Signer security does not rely on ordinary Snapshot rollbacks. FinalityTracker is rebuilt independently and is not a Snapshot state authentication field.

The accelerated Snapshot imported from the network must be bound to a specific Accepted-finalized StateAnchor. Independent calculations involve two anchors, and the Header/BlockID, execution hash, Outbox, and historical inputs required for further execution (such as the BLOCKHASH window, authenticated parent L1Anchor, and historical rules) associated with this anchor must be authenticated. A mere state root calculation cannot prove the historical Header or its link; necessary historical data must be obtained from the authenticated anchor, the specification parent chain, and verifiable archives. The durable joint installation can only occur when there are no conflicts locally and all pending signer/CommitID responsibilities have been safely resolved. The Snapshot cannot overwrite already submitted history or re-implement payments. Snapshot installation authenticates the checkpoint state. Independent DA replay verifies the state transitions of every Batch in the skipped settlement ranges.

The development snapshot uses locally approved Genesis, Settlement routing, HistoryRegistry checkpoint, and AcceptedID as inputs. CL dynamically sorts the leaf paths and saves Namespace and SSZ values. The snapshot includes separate public-key openings sorted by KeyID for the authenticated KeyRecord set. The importer checks each network-bound preimage and persists it before publishing the snapshot. Openings already available for pending requests are listed separately and must match an authenticated pending KeyID. EL transfers accounts, storage, and code based on the secure trie key, along with the ancestor required by the anchor block body and BLOCKHASH. An observer in either history mode verifies and installs both databases in a private staging directory on the target file system, then publishes them together before the first run. Replay resumes at H+1. Status reports the state anchor and the first installed replay input independently. Signed P2P header pages advertise the first retained original signed record. The records, receipts, and Witnesses before the anchor are provided by the archive. [Import step](../../guides/full-and-archive.md#start-a-node-from-a-finalized-snapshot)

### 8.4 P2P is decoupled from native Canonical Bytes

Full state rotation selects an installed Accepted-finalized checkpoint C within both retention windows and pins the current Common Head T. Verify retained finality certificates and their Outbox against that published view while the private state cursor executes the suffix. Pin a fresh published view when catching up under the coordinator. Two configured Archive peers independently serve a snapshot identified by AcceptedID and its registered Ethereum checkpoint ID, along with replay materials. Each Archive can export a fully authenticated checkpoint while another checkpoint waits for evidence. Verify C through T in isolated stores using only one peer’s data per store, including any resumed Witness or signature proof chunks. Each peer also proves the retired interval from the preceding authenticated base. Snapshot pages are limited to 64 KiB and the current transfer limit is 16 GiB. The client authenticates the imported snapshot and resulting Common Head. Recheck eligibility and the local target at publication. Any failed check prevents deletion. Later Witness eviction can recheck a gap below the rotated state boundary by replaying the required overlap from each Archive against an authenticated base.

P2P is responsible for Open/L1PublicationPlan/evidence, Bid/Selection/Reveal/Block, Replay DA/Anchor historical certification materials, external settlement index data, transactions, and large object transmissions. **Selected technical baseline**: All nodes use a unified `go-libp2p` Host; geth independent devp2p/RLPx, discv4/discv5, and EL network synchronization are discontinued. The public network follows `NetworkInstanceID` by using an isolated Kademlia DHT (only Peer Routing, Value/Provider Record is prohibited) and GossipSub (StrictNoSign, content deduplication); network identity uses independent Ed25519 Node Key/PeerID. QUIC v1/TLS 1.3 is preferred. Configured TCP endpoints use Noise and Yamux for fallback.

**Core Topology**: Each Validator or Sequencer is a hidden core node. Configure one or two distinct Circuit Relay v2 Gateway PeerIDs for private operation and two for public operation. Core-to-core communication uses Direct Stream over the pre-built end-to-end secure Circuit. Inbound from the core network, direct dialing between cores (including rollback mechanisms), public DHT/GossipSub, direct address announcements, and AutoNAT/Hole Punching are prohibited. The Gateway automatically derives bounded Relay ACLs based on the authenticated CL role and `SignedRolePeerRecord`, without relying on core IP allowlists. In public production, each bidding pair must have two mutually accessible Gateway paths in independent fault domains. One shared Gateway suffices for a private pair. Public propagation and object access are handled by the Gateway, and ordinary public peers cannot directly access the core via relay. The Relay has no native signing, fault attribution, or state authority; however, the operator can still monitor core outbound IP and traffic metadata.

**Transmission and Synchronization**: Metis custom messages use a separate Wire SSZ and a specification-specific Uvarint length prefix. Compression categories follow the P2P-specific specification §4.6: control objects, all Gossip messages, and single rawtx Push/Submit blocks are not compressed; for Direct Stream, Reveal/CandidateInput, Plan/authentication materials, and real-time Body are compressed based on independent data payload conditions; background data such as historical synchronization, Snapshots, Witnesses, and archive are defaulted to use independent Zstd (`klauspost/compress/zstd`). Services that allow compression must provide a `NONE` rollback mechanism; overall Wire Frame, control fields, or cross-object context compression is prohibited. No fixed compression ratio, preimage alteration, or extension of the original deadline can be assumed. New delivery windows can only be authorized by independent signing notifications according to §2.9. Background large objects can use content addressing and ChunkManifest. Bidding uses targeted delivery, durable ACK, and preimage recovery; public blocks use SignedHeader announcements and Body/preimage retrieval, with continuous H verification and joint installation of CL/EL. Transactions reuse the geth TxPool (including DA access differences) and Push + Inventory/Pull. The independent version of the Wire Profile does not alter the source history SSZ Canonical Bytes/Root/SignDigest/original invalid bytes. The full design, permissions, resource protection, delivery/synchronization interfaces, machine specification, and specific acceptance criteria are provided in the [P2P Specification](../network/README.md); dependent versions, Relay quotas, maximum Reveal delivery, address leakage protection, and failover evidence remain `PendingEvidence`. P2P replays signed records through CommitSignedResult. Finalized DA replay uses the authenticated unsigned record store and the same deterministic joint transition. Both paths independently authenticate historical source Witnesses against the same anchors.

Receiving order: Verify length/quantity/decompression ratio/CPU and reconstruction budget before allocating memory; verify chain domain/networks, H/Attempt/Parent block/BuildContext/common frozen references, versions, original uncompressed bytes of the specification; independent role signatures and cross-type mutual exclusives; PeerID/session signatures cannot replace roles. The public L1PublicationPlan data can be fully retrieved before the Bid; the complete MPT/IMT Proof belongs to actual ordinary transaction calldata. Reject unknown/repeated ambiguous fields, cross RootIdentity/Epoch/code cache misuse, reencoding responsibility original or preimage speculation. Network failures are separated from objective illegality.

### 8.5 RPC, Indexing, and Observability

#### 8.5.1 RPC Boundary

The [method and role table](../../guides/node-rpc.md) and [wire samples](../../../spec/testvectors/native-rpc.json) describe the current JSON layouts. Permanent block, receipt, log and record reads use one published history without acquiring the state generation. A state query holds its generation until its final state access. A nested native head keeps the numeric H and E. Only the flat CommonHead response adds the hexadecimal `height` for H.

The node retains one verified predecessor ledger bound to the complete parent head. A replacement generation supplies its own predecessor or clears it at the authenticated base. Older request, key binding and retired member queries reconstruct the full ledger from the installed base and check the target head. Native RPC shares one replay slot across transports, including system call replay. Queued queries release the old generation, honor cancellation and resolve the requested H against the newly pinned history and its actual retention floor. No request can substitute the latest head for a missing historical target.

`metis_getNativeConfig(height)` reads the post-state at consensus height H and the authenticated header for its E from one view. Missing history returns an error. The `execution` object reports `currentGasLimit`, `nextGasLimit`, `targetGasLimit`, `maxTransactions` and `maxCandidateBytes` as hex quantities. `limits` contains the static [protocol bounds](../../../spec/state/execution.json), `gasLimitBoundDivisor` and the separate transaction and block encoding ceilings. A CL-only height reuses the last execution header.

The same response reports `lastSequencerIndex`, `maxSequencers`, `registeredSequencerIndices`, `minBondGwei`, `maxBidGwei`, `maxBondGwei`, `maxBondBoostBPS`, `slashBPS` and `jailSeconds`. The registered indices reflect the installed post-state. The active indices use the signed BuildContext parent and OpenTime. At Genesis the source, open time, active indices, auction and winner are null. A Validator NORMAL reports `productionSource=validator`, `activeSequencerIndices=[]`, open time, execution time and version, with null auction and winner. An auction reports `productionSource=auction` and the actual winner, including index zero. The post-state `lastSequencerIndex` remains null until the first activation. Anchor queries to consensus H even across CL-only heights sharing E.

`metis_getKeyUsage(KeyID,H)` checks the historical Validator key and the Sequencer reverse index, including bindings retained after exit. A pending claim does not occupy a key. Bind results to the requested head and fail on unavailable history. Read the request outcome, deposit and Tip independently. Only a successful creation assigns an index. The SDK’s `preflightKeyRequest` in [native.ts](../../../sdk/native.ts) pins admission, key occupancy, queue cursors, registry and rotation reads to H and contract reads to E. Repeat the check if the head changes. No slot or key is reserved. The request rejection reason is a nonzero namespace 18 code exactly for rejected key requests.

`metis_getSequencer(index, height?)` accepts index zero. It reports the historical Owner, beneficiary, operator, nomination, active Bond, BidBalance, pending principal, permission, restrictions, original JailUntil and registration and exit flags. The authenticated role snapshot supplies registered members, including their pending key rotation, and the last allocated index. An unassigned index returns null. Historical queries for retired members use the ledger at the requested height and return a history error if replay data is unavailable. The Validator has its own fields in the native configuration. `metis_getCustody` returns the five Gwei totals for Bond, BidBalance, reward pool, pending penalty and unpaid principal. Rewards are paid directly, with no beneficiary accrual RPC.

`metis_getRequest(sequence, height?)` pins a single installed CommonHead. CL comes from H. The Hub queue and Escrow come from its execution root. The node verifies the installed runtime and layout, `exported == ConsumedSequence <= allocated` and at most 128 queued entries. Sequence zero and sequences above allocated return null. Inconsistent cursors, missing required records, mismatched amounts and incompatible status pairs fail. Unavailable historical layouts return `-32001` at the requested H. Missing history never falls back to the latest state. `metis_getRequestQueue(height?)` applies the same layout and cursor checks before returning the Hub, its Owner, pending Owner and three sequence cursors.

| Phase | Response |
| --- | --- |
| `queued` | Original item authenticated against the enqueue-height schema, including explicit Entity zero. The `original` object carries schema, instance, enqueue height, values, beneficiary and KeyID. Status, acceptance, maturity and payment position fields are null. |
| `consumed` | Authenticated CL disposition, including pending key requests. Migrated unpaid principal retains its approved ID without an Escrow lock. |

`depositStatus` reports the same-head Escrow state separately from the CL result. MemberPending (5) becomes Accepted (2) or directly Refunded (4). Treasury Pending (1) only becomes Accepted. Creation principal can remain Pending, become Accepted or pass through Refundable (3) to Refunded. `keyRevealFee` tracks the independently refundable Tip.

An omitted `eth_estimateGas` block reference projects the next GasLimit and Base Fee with the latest Coinbase. An explicit reference, including `latest`, and ordinary `eth_call` use the referenced header. `metis_estimateTransactionFees` uses the next environment at the estimated OpenTime and scheduled execution time. Use the parent Validator beneficiary when eligibility is empty. For auctions use the configured eligible member or, without a configured index, the smallest eligible index. A configured ineligible index cannot supply an auction estimate. Return the projected source, Coinbase, open time, execution time and version. Recheck the actual header before inclusion. Keep simulated values out of signing and settlement. Bound projected estimates and pool admission by `min(Current, Next, 2^32 - 1)`. Fail estimates requiring more gas. The separate Amsterdam execution gas ceiling of 16,777,216 does not cap total transaction gas.

The standard `eth_*` retains the actual EVM Header/Tx/Receipt/Gas/Proof/Trace. Native H, winning Bid, Jail/Slash, fund/system results, DA/bridge/conensus finality use restricted extensions. No blocks are fabricated for Bid waiting/Attempt/SAFETY_HALT; consensus-specific blocks report H and inheritance execution anchors without generating EVM Header/Receipt. The legacy standard RPC only covers new E=G Genesis and subsequent NORMAL versions, without querying or concatenating old Block/Tx/Receipt/log/Trace/Filter/hash; for E<G, the standard semantics of not-found/null/empty or explicitly unavailable are applied, while for E=G only the new Genesis is returned, with old hash/txHash not reflecting historical data; BLOCKHASH/EIP-2935 refer only to the history of this chain. New and old instances are configured separately and cannot merge caches using the same ChainID.

HTTP, WebSocket and local IPC dispatch against the same installed view and share the node's execution resources. HTTP and WS expose independent namespace lists. IPC exposes the role's complete API. Administrative operations and metrics are served on a separate loopback listener. [Node endpoint configuration](../../guides/full-and-archive.md#json-rpc-endpoints)

Every role exposes local `/head` and `/status`. Each request reads Head, L1 source and halt state from one published History without acquiring the production coordinator. Status reads the state and replay boundaries at that Head and queries the current transaction index, log index and Witness pruning progress. Log coverage is capped at the installed E. Remote claims, verifier publications and signing checks carry their own observation time or height. These samples may lag the installed Head. Record the local advance time when a new CommonHead is published, including completion of a pending write during startup. Loading an already published Head does not count. Report the pending signing duty at the sampled parent separately from the recovery stage. Only a validated saved auction can enter Open or Selection recovery. The last fresh Open check refers only to its parent. Production must still reconcile outstanding duties and recheck progress and the lease before a new Open. The process ID on `/ready` identifies the process independently of synchronization or production. [Local status](../../guides/node-observability.md#read-local-status)

On WS and IPC, `eth_subscribe` supports `newHeads` and `logs`. When CommonHead advances atomically, every execution height in `(previous.E, current.E]` becomes eligible once, including all NORMAL blocks in a signed or Accepted-finalized range. A consensus-only installation, an already installed prefix or a failed attempt before publication produces zero execution notifications. Record the interval and subscription membership at publication. Each connection reads canonical headers and receipt logs in ascending E order outside the installation coordinator. Delivery follows the subscription response and respects cancellation during a range. The `logs` subscription requires a filter object. An empty object selects all new logs. Address lists accept up to 100 entries, and address and topic matching follow `eth_getLogs`. Live log ranges start at or after execution Genesis. Each connection counts pending execution heights, excluding the entire interval in delivery. Admit a complete interval when fewer than 128 heights are pending, even if that interval crosses the threshold. If at least 128 heights are pending at the next execution publication, disconnect that client. It can recover from its last processed execution height using block and log queries. State rotation drains RPC readers that pin the retiring state database. A cancelled request waiting for state access releases its replay slot without waiting for the writer. After a generation change, a queued historical read rechecks the retention floor in the generation it acquires. Headers, receipts and subscription delivery use the permanent history stores and can proceed during rotation.

Standard JSON-RPC provides network and client identification, raw transactions, and queries for EIP-2930 Access list. Raw transactions can also match node transaction pools when queried by hash. The Metis execution header includes an empty block list. The Access list and `debug_traceCall` default to using the block post-state of the installed execution block, operating in independent state. Geth Trace supports single transaction queries, full block queries by block number or hash, and mock calls. The full block response is returned in the order of execution transactions. When simulating with `txIndex`, it operates on the state within the blocks before the transaction.

Amsterdam traces include geth's `regularGasUsed`, `stateGasUsed`, and `gasRefund` settlement fields. Opcode steps can also report `stateGasReservoir` and a signed `stateGasCost`, with negative values representing a refill. Transaction traces verify the replayed receipt before returning the trace.

`debug_executionWitness` Reads the installed NORMAL EL Witness. `debug_transactionPrefixWitness` Collects the interval Witness according to the retained parent state. Both queries are constrained by local Witness and state retention ranges. They share debug concurrency, timeouts, and a 16 MiB result budget. `debug_executionWitness(block)` Returns the headers, codes, state, and keys of geth ExtWitness. `debug_transactionPrefixWitness(block, txCount)` Accepts a hex count ranging from 1 to the number of transactions within the block, and returns Public, Transactions, Nodes, Codes, Headers, and Audit; the ancestor RLP is sorted in descending order from the parent header. The prefix collects individual proof nodes from the private trie based on the retained parent state, verifying the installed receipts. It includes the start point of the consumer's independent authentication interval, the historical execution version, the Genesis height, and the signed execution block corresponding to the ordered transactions. [Full block and interval re-run](../../plans/m5.md#end-of-block-mpt-and-range-witness)

The public `eth_getProof` accepts up to 1,024 storage keys per request. Invalid hexadecimal, decoded keys longer than 32 bytes and requests above this count return JSON-RPC invalid parameters (`-32602`). Valid short keys are left-padded for the storage trie lookup.

EIP-7928 BAL query: Fix a published CommonHead, and according to the specification, read the height and hash of the block from the local EL library. `eth_getBlockAccessList`: Decode the stored RLP into an account access array for Execution APIs, where indices, balances, and nonces are represented in hexadecimal numbers, while Storage keys and values are in 32-byte hexadecimal, and the code is a hexadecimal byte string. `eth_getBlockAccessListRaw`: Directly return the hexadecimal byte string of the same RLP. Both processes receive the block number, hash, tag, or block object in EIP-1898 format. `safe` and `finalized`: Use the anchor resolution method in §8.2.2. Hash queries are always limited to the published specification chain. `requireCanonical`: Both values use this range. The query relies only on the execution header and BAL lines. `pending`, unknown hash, unpublished block, block without a BAL commitment or original text return `null`. The stored empty BAL returns `[]` and `"0xc0"` respectively. When the local execution header is missing within the published height, `execution header unavailable` is returned based on the height, such as the height within the chain before the snapshot retention window. [Execution APIs](https://ethereum.github.io/execution-apis/api/methods/eth_getBlockAccessList/) / [EIP-7928](https://eips.ethereum.org/EIPS/eip-7928)

The historical transaction Trace restores the true execution environment of this NORMAL state from the installed execution parent state and signed native history, sequentially verifying and replaying the involved typed receipts. It returns "unavailable" when the required materials are missing from the known history. For the `BLOCKHASH` within the EVM query window of this instance, it returns "unavailable" if the required ancestor header is missing, and returns zero for queries prior to Genesis execution. The standard transaction Trace only describes user transactions; non-transaction system operations are provided through native queries.

#### 8.5.2 Observability

The [node telemetry interface](../../guides/node-observability.md) defines process-local counters, installed-state gauges, monotonic durations and local trace correlation. Signing, installation and remote declarations have separate observation points. A startup WAL replay that publishes a new CommonHead contributes one installation. Readers can scrape the last published head and its L1 origin during an active production round. JSON-RPC returns code `-32001` for unavailable published execution headers, block bodies, receipts and indexed transactions, preserving the diagnostic message for each missing data type. The node derives consensus and finality exclusively from authenticated protocol inputs.

| Metrics | Must distinguish between |
| --- | --- |
| Production | H/S/E, Attempt/Signing/Installation, Three types of results, Wait/Safe stop, PBTS/Fence, Current RecoveryRound/Notice/Authorization window and LIVE/QUIESCING/STOPPED/RECOVERING |
| Source | CL Published L1Anchor / EL Applied L1Origin, historical cost fields/timestamp, candidate UPDATE/legal INHERIT, lag alarm; external DA/Accepted/Finalized reported by independent FinalityTracker |
| Bridge | Source has coverage ≠ Target transaction included ≠ Target permanent final state ≠ Accepted-finalized ≠ L1 paid; Real message position/txHash, RootIdentity/Epoch, Waiting/insufficient/permanent consumption, Real Caller/targetSuccess, Asset/refund/source paid |
| Costs | Reconstruct local service fees per version, both Vault receipts and withdrawals, DA income and independent credits. Keep transaction expenses and principal separate. |
| Execution and System | Standard transaction Gas/Receipt are separate from the dedicated Gas/Trace/Result for non-transaction systems; fictional admittedCursor/isAdmitted or system bridge Receipt are not provided |
| Permissions and Requests | Specified block real OperationsVault Owner/pendingOwner, source rate, each contract Owner, native parent configuration/frozen H/subsequent configuration, beneficiary ledger, nomination number, Hub backlog and before/after legal management requests; distinguish from queuing/acceptance/come into effect/paid |

#### 8.5.3 Standard Interface and Metis Fee Boundaries

DA is not included in gasUsed, GasPrice, BaseFee, GASPRICE, gasleft(), and eth_estimateGas; the standard receipt encoding/Root remains unchanged, and the coinbase matches the parent member. Additionally, the real DA balance/estimated context is provided.

#### 8.5.4 Receipt: Formal Four-Field Format

| JSON Field | Define | Unit |
| --- | --- | --- |
| daGasUsed | History: Meter, Actual Billing, DaGas | DA Gas |
| daGasPrice | NORMAL Frozen DAGasPrice | METIS wei/DA Gas |
| daFee | daGasUsed × daGasPrice, consistent with actual Vault transactions | METIS wei |
| totalNetworkFee | Actual standard execution fee + daFee | METIS wei |

After activation, each genuine standard Receipt (including legal REVERT/OOG) is recorded in EIP-1474 Quantity; the zero value is not null. It does not include value/bridge service fees or other asset transfers. Future standard resource fees will be extended according to the new protocol version. Only JSON and reconstructable indexes are expanded, without modifying RLP/typed receipt or Trie. Therefore, the standard Receipt includes four fields for proof, but not automatic proof.

#### 8.5.5 Special Results, History, and Unavailable Data

For unknown or unindexed transactions, `eth_getTransactionReceipt` returns null. An indexed transaction with a missing receipt returns `-32001` (`indexed receipt unavailable`). Both fee receipt methods return `-32001` (`historical DA price unavailable`) when the historical price cannot be read or its encoding is invalid. An encoded zero price is valid. For native non-transaction/consensus-specific results, there is no standard Receipt. The fee index is bound to the block, transaction position, and historical Meter/price context. Reorganization/recovery/reconstruction must match the actual fees recorded, not just txHash or current price. The target network implements the same DA Meter and Receipt rules starting from the first NORMAL.

**Replay inputs for provers.** `metis_getReplayInput`, `metis_getReplayWitness` and `metis_getReplayConfig` only read installed rows: they never re-index or re-execute, and they do not acquire the state generation. `metis_getReplayParent` opens the native and execution state of H, so it holds a state generation, shares the replay slot of the native RPC and honors cancellation while it waits.

- `metis_getReplayInput(H)` returns `head` (the common Head at H), `record` (exact SSZ signed record, = `H.ssz`; null for a height the node recovered without signatures), `replay` (the SSZ replay record: the same record without its signatures, which an unsigned replay consumes), `witnessLength`, `witnessHash` (Keccak256 of the complete Witness), `witnessPartBytes` (4 MiB) and `witnessParts`, `header` (execution header RLP of a NORMAL, = `H.header.rlp`, else null), `candidateHeader` (execution header RLP of the candidate an InvalidPayload rejected for its execution hash or its block size, = `H.candidate-header.rlp`, which the replay of that height executes. On a successful call, `candidateHeader` is null unless replay requires the header of a rejected candidate. If the Witness has been pruned, the call fails with `-32001`), `requests` (the ordered execution requests that `header` or `candidateHeader` commits to, = `H.requests.json` for a NORMAL and `H.candidate-requests.json` for a rejected candidate; an empty list when that header commits to none, and null when the height has neither header. For a rejected candidate they are the candidate's, not those of the execution block the height inherits, which `metis_getOutboxBlock` serves), `history` (the `l1source.History` JSON archived with H, = `H.history.json`, else null), `pendingHistory` (the History of the successor planned by record H but not yet published in the state of H, else null) and `published` (the L1 source published in the state of H: its anchor root, finalized Beacon root, fork version, slot, execution block hash, number, state root and time, base fee and blob fee, the authentication version it was authenticated under and its input).
- `metis_getReplayWitness(H, part)` returns Witness bytes `[part·witnessPartBytes, (part+1)·witnessPartBytes)`. Concatenating parts `0..witnessParts-1` gives `H.witness.rlp`.
- `metis_getReplayParent(H)` returns what a replay started after H (`open_parent`) reads of H: `header`, the SSZ result header of H; `executionHeader`, the RLP of the execution header that result header names by hash, which gives the Head's execution height and state root because the result header carries neither; and two openings in the state of H, which the Witness of H+1 opens only when H+1 touches them: `sourceFrontier`, the RLP native frontier opening the published L1 source leaf (`L1_ANCHOR`) under H's consensus root, and `originNodes`, the trie nodes of L1Origin's account, its header slot, its network identity and its latest record under H's execution root. It needs the native and execution state of H, within the node's state retention. Where the stored native state of H does not open the source leaf, as on a node that stored H before it kept that opening, the node replays the ledger from its installed base up to H, which costs as much as the other queries that reconstruct a past ledger.
- `metis_getReplayConfig()` returns the exact `manifest.json`, `authority.json`, `evidence.json` and `commitments.json` bytes of the network directory the node started with.

H = 0, H above the installed head and a part outside the Witness return -32602. H at or before a snapshot history base returns -32001, and so does a call when a stored row it needs is gone: `metis_getReplayInput(H)` when the replay record, header commit, execution requests, execution header, Witness or candidate opening (which pruning removes together), archived History, source input or parent publication is gone; `metis_getReplayWitness(H, part)` when the Witness or the segment holding the part is gone; and `metis_getReplayParent(H)` when the replay record, header commit, native state, parent publication or a row of the ledger replay it may run is gone. A field is null only where H needs no such row.

A `metis_getReplayInput` result carries the signed record and the replay record, so for a large record it passes the 32 MiB a geth WebSocket client reads by default. HTTP has no such limit; a WebSocket client raises its own (`WithWebsocketMessageSizeLimit`).

#### 8.5.6 Configuration, Estimation, and Operational Funding Query

| Work Name (ABI/RPC schema to be finalized) | Output |
| --- | --- |
| metis_getDAFeeConfig | Parent DA parameters and Ethereum fee inputs, the successor execution time and version, forecast status, and any verified NORMAL charge |
| metis_estimateTransactionFees | Execute Gas estimation and cap budget, DA unit/price/cost, total estimated cost/required balance, parent state, H and predicted execution time and version; Send Max takes into account two types of budgets |
| metis_getFeeVaults | Treasury and OperationsVault, their BalanceWei, Owner and PendingOwner fields, Flows, BlockHash, InstalledAt, CommonHead, Safe, Accepted and Finalized at the selected execution block (§4.9). |
| Role and Permission Query | Specified authentication block: actual CL native configuration, permanent identities, nominations and principal, as well as EL OperationsVault Owner/pendingOwner, source rate, request queue, and actual processing results; unsubmitted candidates are not considered in the formal status |

`metis_getDAFeeConfig(H)` uses the actual successor’s signed execution time if it exists. Otherwise it sets `Predicted` and reports an estimated execution time and protocol version. A known zero price is explicitly encoded as `"PriceWei":0` in both quotes and `Charged`. `PredictionError` explains an unsupported forecast. In that case the response omits the forecast price but still carries authenticated parent parameters and available historical charges. `Source.L1ExecutionTime` is the Ethereum timestamp. `Charged` uses the actual NORMAL with an installed parent. CL-only heights incur no charge. At a NORMAL snapshot base, `ChargeUnavailable` is true and `Charged` is null. Earlier history remains unavailable.

`metis_estimateTransactionFees` identifies the simulated context with `parentBlockId`, `height`, `executionTime` and `protocolVersion`. Numeric fields are hex quantities. Recheck the chosen Open, execution budget, DA fee and nonce before submitting a transaction. Each Attempt selects a fresh affordable prefix per sender, including after a retry on the same parent.

#### 8.5.7 Wallet fee compatibility statement (not release lock)

If standard wallets such as MetaMask are not modified, they may not correctly display total fees, balance budgets, or Send Max limits; extended RPC does not mean automatic adaptation. SDKs, browsers, and dApps must use executionFee + daFee, and there is no independent DA cap for user signatures. End-to-end compatibility with official wallets is not a gatekeeping mechanism imposed by protocols or ordinary users; it simply discloses the actual costs, without altering the standard Gas or Receipt cover fees.

### 8.6 Chain termination, recovery, and single Validator confidence margin

#### 8.6.1 Block-Free Wait and Original Responsive Recovery

For recovery, first verify signing and installation facts under §8.1. Handle no Bid, temporary Jail, the parent configuration frozen for the same H, late Commit/Pacing, and the original T_exec under §2 and §5.7. If UPDATE evidence is unavailable, choose INHERIT before signing Open. Once Open is signed, keep its original Plan or close it safely and retry if there is no signing obligation. An existing Selection fixes the Plan and winner. Validator downtime or a missed broadcast does not automatically justify NO_REVEAL. If the current round's delivery decision cannot be recovered reliably and there is no result-signing obligation, explicitly reopen a window for the same Selection under §2.9. Continue a reliable current-round decision without rolling back the round. Resolve unknown signing requests first or halt. Preserve the timestamp of sealed values. Follow §2.9.5 for planned shutdowns and upgrades. Stopping new production still allows DA and ZK work for already valid contiguous blocks.

#### 8.6.2 E→M Execution Activity and Source Updates

Bridge backlog / Executor missing / Root lag does not block legal normal state; unified UPDATE/INHERIT follows §1.6. In case of missing, any address can deliver messages. A service operator can change the configured worker. Chain termination/overdue deadline does not trigger cancellation or refund proof.

#### 8.6.3 Migration and normal rotation of Validator instance

Migrate strictly in accordance with §5.4 using the same Key instance and proceed with the next H rotation after normal acceptance of H; the old signer must be isolated, durable signing records, original signing responsibilities, and the complete authentication parent history must all be verified—recovery cannot be achieved by copying WAL or modifying the role table. If potential signatures cannot be confirmed, proceed no further, and do not reselect, create blocks, or reset signing records. Normal replacement of the Executor does not alter historical Earn/origin values, and changes in OperationsVault Owner handover or Prover adjustments do not affect their permissions or claims.

#### 8.6.4 Single Validator Usability Boundaries

Published winner/Monitoring/Attribution Preimage reduces operational risks; there is no guarantee of traditional committee time or an objective consensus when the network is not available. Permitted Sequencer does not guarantee timely block inclusion for any specific transaction; the protocol does not require the mandatory inclusion of any L2 rawtx. A complete ZK proof has been submitted for true conversion, without forcing users/Executors/public executors to submit transactions or guaranteeing the success of target CALL.

---

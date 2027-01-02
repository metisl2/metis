# Auctions, Fault Attribution, and Signing Recovery

[Native Protocol Specification](README.md) / [Design Audit Index](../README.md)

Trace a result from the authenticated parent and signed build time through source selection, execution and the signing journal.

Implementation entry points: [consensus/round.go](../../../consensus/round.go) / [node/auction.go](../../../node/auction.go) / [signer/journal.go](../../../signer/journal.go). Development evidence: [M2 operator signature recovery](../../plans/m2.md#operator-signature-recovery) / [M3 auction authorization and signature logs](../../plans/m3.md#bidding-authorization-and-signature-logs).

## 2. Slots, Auctions, and Independent Consensus State Transitions

**Module Contract:** Given the submitted parent state, authenticated parent roles, the scheduled rules for the signed execution time, and the ability to recover the preimage, it generates a unique `SignedBlock` and subsequent root that can be independently verified. Bidding, signing security, and state transitions do not use RPC self-reporting or runtime timeout as evidence of validity.

### 2.1 Unique Results and Legal Boundaries

| Result | CL Transition | EL Transition |
| --- | --- | --- |
| NORMAL | H+1. Process requests, principal payments and publication. For an auction debit the winning price and reserve the covered fixed reward. | E+1. Execute transactions, L1 inputs, withdrawals and system calls. |
| NO_REVEAL | H+1. Move the signed winning price from BidBalance to PendingPenalty. For positive parent JailSeconds, set JailUntil to checked_add(T_cons, JailSeconds). | Inherit the execution anchor. No reward, request or payment. |
| INVALID_PAYLOAD | H+1. Charge the winning price and the proportional Bond penalty in §2.4. Set SlashRestricted. | Inherit the execution anchor. No reward, request or payment. |
| No valid bid | Close an unsigned Attempt and retry the same height. Preserve any signing responsibility. | No change. |
| SAFETY_HALT | Running/verification safety stop, not a valid block type | No |

Recover every existing signing, delivery or joint installation duty first. For a fresh build, authenticate both parent anchors, the Validator, the complete registration list and its member records, the scheduled execution rules, publication plan and parent resource limits. Compute eligibility once at the signed `BuildContext.OpenTime`. Missing evidence stops production. Changes installed at H first affect eligibility at H+1.

* If the eligible set is nonempty, only an auction is legal. A zero BidBalance still permits bidding zero. Offline members and invalid or absent bids never grant the Validator ordering authority.
* With an empty set, only Validator production is legal. This includes all members being jailed, exited, underfunded or restricted. Execute a complete NORMAL with the parent Validator beneficiary as Coinbase. No Open, Selection, Bid, auction window, fixed reward or winning price exists. Empty ordinary transactions still require all system steps. A failed local draft cannot produce a penalty.
* Recheck every new height. JailUntil is exclusive. Qualification at equality requires auction even if the last result was a Validator build. A later execution or final decision time never changes the frozen source.

Validator production and auction results share the same Validator signature domain and unique network/height responsibility. Persist the exact result preimage, original input, reveal evidence and publication evidence before signing. A sealed result survives restart unchanged. Resolve uncertain responses before proceeding. Authenticated auction duties and a Validator result at the same height conflict in either arrival order. Retain conflicting evidence and halt. Invalid announcements confer no authority.

### 2.2 Public Bid, Selection, and Verifiability

A member may raise a bid by signing a fully re-executed candidate. The Validator evaluates each member’s highest valid offer with the weighted comparison below.

```mermaid
sequenceDiagram
    participant V as Validator
    participant S as Sequencers
    participant D as Durable Signer/Store
    V->>D: Freeze parent and roles + Allocate Attempt + Open intent
    V->>S: Signed AuctionOpen + L1PublicationPlan
    Note over S: Independent source verification + full EVM pre-execution
    S->>V: SignedBid (input commitment / execution hash / bid amount)
    V->>D: Freeze BidSet + Selection intent
    V->>S: SignedSelection
    S->>V: Reveal (original canonical bytes)
    Note over V: Specify NORMAL / NO_REVEAL / INVALID_PAYLOAD
    V->>D: Meet timing threshold and seal T_cons and the unique result
    D-->>V: Signature for the same result
    V->>D: Verify and commit jointly
    V-->>S: Authenticated production result
```

**Open input.** Before signing at H, retain the authenticated parent CL and EL heads, parameters including MinBond, roles, beneficiaries and signing responsibilities. Every retry must match the first Open and parent state. Each Attempt independently freezes its OpenTime, ExecutionTime, ProtocolVersion, L1PublicationPlan, resource limits, deadlines, pacing and recovery rules. Recheck UPDATE evidence and commit its actual projection at this Attempt. Auxiliary history witnesses are replaceable. See [time selection and recovery](versions.md#auction-and-recovery).

```text
BuildContextHash = Keccak256(Domain("METIS_BUILD_CONTEXT") || SSZ(Open))
AuctionID = Keccak256(Domain("METIS_AUCTION_ID") || Open.NetworkInstanceID ||
                      LE64(Open.Height) || Open.Parent.BlockID ||
                      LE64(Open.Attempt) || BuildContextHash)
```

`Domain(label)` is the ASCII label right-padded with zeros to 32 bytes. The complete unsigned Open is the BuildContext preimage, including its NetworkInstanceID, ProtocolVersion, parent Head, publication-plan commitment and pacing. One immutable Open is allowed per Attempt.

**Bid accepted.** All conditions must be met simultaneously:

- The member belongs to the eligible set derived in §2.6. A registered identity uses an explicit Sequencer role and its permanent uint64 index, including zero.
- The amount is an integer Gwei in [0, min(parent.MaxBid, parent.Member[index].BidBalanceGwei)]. Zero remains legal with an empty balance. Neither same-height funding nor any part of ActiveBond enlarges this budget.
- Signatures, Open/H/Attempt, Input/Output commitments, qualifications, complete required original byte descriptor and phase resource check passed; fully delivered within the BidDeadline; a receipt is considered complete only if a SignedBid is received with its candidate descriptor. A valid Bid only indicates that it can be bid on, and does not prove the legality of Reveal.
- The Sequencer must have completed public L1PublicationPlan verification, independent Ethereum specification chain validation, and candidate full pre-execution before signing the Bid; these processes can run in parallel, but signing must wait for all of them to succeed.

**Bid Commitment.** `PayloadInputCommitment` binds the exact Open and publication-plan commitment through AuctionID, plus the candidate descriptor. KeyReveal commitments are part of the original candidate bytes. The unique computational relationship between the original byte descriptor and the commitment is described in [P2P Special §5.1](../network/auction.md#51-payloadinputcommitment-and-original-byte-authentication). This is frozen by the source protocol version (T02). The Go consensus, P2P, Replay DA, and Rust STF must use the same rules and are not redefined by the Wire Profile or DA codec. `ExecutionBlockHash` is bound to the actual pre-execution header (including the parent member’s Coinbase and zero mixHash). Signatures also authenticate the chain domain, parent CL/EL, H/Attempt, Role/Key, quote, parent L1Anchor, transactions, and version. The current new L1PublicationPlan only affects CL publication and does not participate in the hash of the current block EL. E→M MPT/IMT Proof is located in the selected ordinary transaction calldata.

**Raises and delivery.** The initial Open response and later independent `BidUpdate` requests carry the same complete SignedBid encoding. Validate the sender’s route against the parent, eligible index and Open, then verify the Bid signature independently. The Validator assigns a receipt sequence when the final byte arrives. The update acknowledgment confirms durable recording only. Verification may run concurrently, but merge decisions in receipt order. The first valid offer at a price wins within one index. Replace it only with a strictly higher valid offer. Each raise re-executes the entire candidate and signs its new descriptor and execution hash. Recovery resends the stored highest signed bytes unchanged and retains delivery material for each distinct signed bid that could be selected.

**Deadline and freeze.** Receive through the end of the BidDeadline second, including outstanding complete handoffs. Reserve a member’s check and persist the original bytes and receipt facts atomically before dispatch. Count at most 4 distinct proposals per eligible index per Attempt across paths and restarts. A duplicate keeps its first receipt and costs no new check. Reject proposal 5 explicitly. The maximum is 256 checks with 64 eligible members. Dispatch fairly across indices using a bounded worker pool. Complete validation before signing, including timely packets finishing verification after the receipt cutoff. Unknown checks or missing journal facts prohibit selection from a subset. Sign only through the end of the SelectionDeadline second. Closing and signing exclude one another. Retry only after confirming no possible Selection responsibility. Recover an existing intent and its original material or enter SAFETY_HALT when its status cannot be resolved.

**Selection.** Freeze one valid bid per participating member. Compute the following comparison key in unsigned 256-bit arithmetic using only parent values and the signed amount `B` in Gwei.

```text
span = MaxBondGwei - MinBondGwei
extra = min(ActiveGwei, MaxBondGwei) - MinBondGwei
WeightedScore = B * (10000 * span + MaxBondBoostBPS * extra)
TieHash = Keccak256(ASCII("METIS_BID_TIE_V1") || ParentBlockID[32] || LE64(H) || LE64(SequencerIndex))
```

Prefer the larger WeightedScore, then larger actual B, smaller TieHash in unsigned byte order, then smaller permanent index. One traversal compares k frozen bids exactly max(k − 1, 0) times, at most 63. Do not sort the eligible set or bids. Attempt does not enter TieHash. The winner pays exactly B on NORMAL. No bid means retry, and a zero bid can win. The Validator compares the private receipt set locally. Replay verifies the signed winning offer against the historical parent and Selection. The Selection binds the signed Open and AuctionID, BidID, publication plan, frozen height context, role and payout identity, signing time and original Reveal deadline. A RecoveryNotice only reopens delivery of the original winner’s exact input.

### 2.3 Original Delivery and Fault Attribution

Both branches authenticate the common build inputs before executing. For auctions, also require a valid Open, Selection, winning Bid, original descriptor, historic role permissions and applicable delivery authorization. A public input failure cannot justify a Sequencer penalty. Recover any outstanding responsibility under §2.8 and §8.1. The following attribution rules apply only to auctions.

| Branch | Decision | Verification Requirements |
| --- | --- | --- |
| NORMAL | The complete preimage delivered within the original window or the valid recovery window of §2.9 with complete authentication can be used, and the specification replay equals the commitment | Real parent state, original text, historical rules, EVM/CL output is consistent; the signed decision window and deterministic state transition |
| NO_REVEAL | The responsible party for valid selection establishes the authority, and the authorized Validator makes a decision on incomplete delivery in accordance with the frozen delivery rules. | Open and Selection commitments, historical winner and Validator, signed decision window, empty original input, jail duration and resulting roots |
| INVALID_PAYLOAD | The objective and bounded illegal predicate of valid signature attribution and registration holds true | Publish the complete original candidate. Bind the required authentication evidence and independently derive the predicate. An ExecutionBlockHash mismatch requires the correct execution result. |
| Unverifiable / Local failure | Missing necessary status/data/permissions, IO/Verification Budget timeout, or Validator downtime or unclear responsibility | First, restore the original responsibility; only when the conditions of §2.9 are met shall a new delivery window be explicitly opened; otherwise, proceed with SAFETY_HALT or wait, and no arbitrary confiscation is allowed. |

If a fragment is missing and the delivery is incomplete, NO_REVEAL is formed only in the case of a certified Selection, delivery ruling, historical authorization, or before Jail. Additionally, if there are independent objective excess/illegal proofs, INVALID_PAYLOAD may occur. It is not possible to re-encode the intentionally undecodable original text and then assign liability. The illegality that can be penalized must be a bounded InvalidityPredicate registered in the source version. Every registered V1 INVALID_PAYLOAD decision retains the entire original input, including an undecodable payload or an unexecuted suffix. A descriptor outside the authenticated limit is ineligible at Bid admission. For each enabled predicate, there must be a maximum evidence path that can be published and fully proven. Local resource failures do not constitute a basis for punishment. Unbroadcasted signatures by the Validator, long pauses, and lost receipt records do not automatically impose punishment on the Sequencer. The original deadline remains unchanged; if the current delivery ruling cannot be reliably recovered and there is no result for signing, a new Selection window is explicitly authorized according to §2.9, without overwriting the old time. If the current authorization round has a reliable legal delivery, objective illegality, or NO_REVEAL is assignable, the ruling and actual Notice of the round continue. It is not possible to forgive due to restart or roll back to round=0; the materials from the previous round are reused only under the rules of the current round according to §2.9. A mere local L1 view disagreement or the Sequencer’s own restart does not revoke the signed valid Bid, nor does it automatically postpone or exempt the Reveal responsibility.

#### Invalid payload predicate order

All results authenticate the execution parent and the [execution policy](execution.md#31-two-synchronization-state-transitions-in-normal) before judgment. The BuildContext byte budget must equal the parent value. A descriptor exceeding it is ineligible. Missing evidence, an invalid Open or a local resource failure cannot prove a candidate fault.

| Order | Predicate | Required evidence after signature and descriptor binding |
| --- | --- | --- |
| 1 | 1 InvalidCandidateSSZ | Exact noncanonical bytes, no reveal or execution opening |
| 2 | 4 InvalidTransactionCount | Canonical list longer than the authenticated parent limit, no reveal or execution opening |
| 3 | 3 InvalidKeyReveal | First objective fault and the required prefix of openings |
| 4 | 6 InvalidTransaction | All reveals valid, complete original candidate and the [first admission failure](execution.md#invalid-transaction-admission) against the authenticated parent, no candidate Header or requests |
| 5 | 5 InvalidExecutionBlockSize | Valid reveals, reconstructed Header, requests and execution Witness, RLP strictly over 8 MiB regardless of signed hash |
| 6 | 2 InvalidExecutionHash | Same reconstruction with legal size and a different execution hash |

Reject unproven execution errors. The price is authenticated in the winning Bid. Predicates 6, 5 and 2 require the signed winning price and an isolated NORMAL trial. Authenticate the parent, historical roles, publication plan and price, Open, Bid, Selection, delivery window and the descriptor of the complete delivered bytes before judging a transaction. Predicate 6 (`INVALID_TRANSACTION`) requires every KeyReveal to pass, including the last one even when transaction zero fails. Stop at the first failed admission. Only a completed trial can establish 5 or 2. A valid candidate cannot establish 6. The transaction index and reason are local diagnostics. The signed and unsigned decisions use `DecisionEvidence.None` with no transaction locator.

Discard the entire trial and start from the original parent. Commit only the disciplinary transition, preserving E, the execution hash and state, the gas limit and the prior policy. No candidate request or NORMAL payment takes effect.

#### Invalid KeyReveal

To establish predicate 3, authenticate the public Open, winning Sequencer signature, Selection and applicable delivery window from the historical parent. Match the complete candidate bytes to the descriptor committed by the winning Bid. A candidate that fails canonical SSZ decoding takes predicate 1. For a canonical candidate within the parent count limit, check its KeyReveal list against the parent before executing the candidate to verify its proposed execution hash.

A sequence must increase strictly, lie in the authenticated consumed prefix starting at one, and identify a request whose parent status is PendingKey. For each such request, open its immutable request and lifecycle record, the pending count and sequence vector, and its matching reverse index. A candidate height at or above the authenticated deadline establishes a Status fault. Then compare the KeyID, check the historical algorithm policy and then open the detached public key and PoP against their candidate commitments. Verify the key encoding and request-bound PoP in order. The first established violation proves predicate 3. Missing or substituted Sidecars, corrupt parent openings, unverifiable signatures, candidate bytes that fail attribution, and local verification failures stop replay without a slash. After specific Accepted finality, replay validates all reproducible checks and applies the proven cryptographic outcome using its committed locator. An empty list satisfies the reveal check. NORMAL still expires due parent requests. A valid reveal may still receive a business rejection during NORMAL execution.

Predicate 3 carries the zero-based reveal index and fault stage as two `uint8` fields. It uses selector 1 of `DecisionEvidence`. Every other predicate uses selector 0 (None). Replay verifies that the locator identifies the first authenticated fault according to the Candidate rules.

Reject a predicate 3 claim over an empty or fully authenticated KeyReveal list before attempting execution. The authenticated parent execution header anchors the Open's execution time. Checking the claim requires no EL trie nodes, EL code, or candidate execution output. For a repeated reveal of a terminal request, the authenticated parent status establishes the fault even if the original PoP was valid.

Predicate 3 applies the same price and Bond charges as other invalid payloads. Preserve EL, unresolved requests and deposits. Retain the evidence for the first failing stage.


### 2.4 Same Height: Slash, Jail, and anti-duplication

For both CL-only results move the signed price B from the winner’s BidBalance to PendingPenalty exactly once. For INVALID_PAYLOAD additionally move `ceil(parent.ActiveBondGwei × parent.SlashBPS / 10000)` from ActiveBond to PendingPenalty. Use wide arithmetic. The auction weight cap has no effect on this base. Restrict the member even at zero BPS. Preserve in-flight principal, its recipient, and pending rotations. The next NORMAL releases the entire parent penalty to Treasury before ordinary transactions.

NO_REVEAL uses the actual sealed T_cons and parent JailSeconds. Reject overflow and preserve existing discipline for zero duration. Reopening at JailUntil restores the time condition only.

### 2.5 Production block authentication content and hash no-loop rules

The signed header binds the parent, execution time, result, CL root, EL hash and SSZ body root. Every H > 0 commits to DAGasPrice, including both CL-only outcomes. Both producers and all replays with parent state derive and check it from the authenticated parent parameters and published L1Anchor. The 292-byte BuildContext and four-byte Production offset precede the eight-byte LE price. Production starts at byte 304. Only the Result signature binds the new field through BodyRoot. Open, AuctionID, Bid and candidate payload commitments keep their inputs. A History Witness opens that anchor. Only auctions have a DecisionWindowStart. Both CL-only kinds preserve the prior EL and L1 anchors.

#### 2.5.1 SSZ Object Root, BlockID, and Signature Digest (Implementation Baseline)

```text
HeaderRoot = SSZ.hash_tree_root(UnsignedNativeBlockHeader)  // standard SSZ
BodyRoot   = SSZ.hash_tree_root(UnsignedNativeBlockBody)             // standard SSZ
BlockID    = Keccak256(HeaderRoot || Domain("METIS_BLOCK_ID"))
SignDigest = Keccak256(HeaderRoot || Domain("METIS_BLOCK_SIGN"))
SignedBlock = (ResultHeader, ResultBody, OriginalInput, detached witnesses)
```

The fixed-size auction objects encode the following fields in order. Integers use little-endian SSZ encoding.

| Object | Fields in encoding order |
| --- | --- |
| Parent Head (152 bytes) | `H, E, Time` (uint64), then `BlockID, ConsensusRoot, ExecutionHash, ExecutionRoot` (Bytes32) |
| Open (324 bytes) | `ValidatorKeyID, NetworkInstanceID` (Bytes32), `ProtocolVersion` (uint32), Parent Head, `Height, Attempt, OpenTime, ExecutionTime, BidDeadline, SelectionDeadline, RevealWindow, Pacing` (uint64), `PublicationPlan` (Bytes32), `MaxCandidateBytes` (uint64) |
| Bid (144 bytes) | `SequencerKeyID, AuctionID` (Bytes32), `SequencerIndex, Amount` (uint64), `Payload, ExecutionHash` (Bytes32) |
| Selection (80 bytes) | `AuctionID, WinningBid` (Bytes32), `SignedTime, RevealDeadline` (uint64) |

The ordinary Result header is a fixed 185-byte SSZ container. Its fields in order are NetworkInstanceID (the 32-byte Genesis network instance), Kind (uint8), Height, Time and ExecutionTime (uint64), then ParentID, ConsensusRoot, ExecutionHash and BodyRoot (bytes32). The Validator signs this header for all three outcomes. ExecutionTime equals the signed Open time for execution and cannot exceed Time. Both signed Record and ReplayRecord encode the same body and use its SSZ root directly. The original decision starts at Selection.SignedTime. A recovered start must be strictly greater than Selection.RevealDeadline plus the one-second notice lead. Checked addition of Open.RevealWindow to the start gives the decision deadline. Historical NO_REVEAL requires the result timestamp at or after that deadline.

```text
BuildContext = (ValidatorKeyID, NetworkInstanceID, ProtocolVersion, Parent,
    Height, OpenTime, ExecutionTime, Pacing, PublicationPlan, MaxCandidateBytes)
ResultBody = Container[Context: BuildContext, Production: Union[AuctionProduction, ValidatorProduction], DAGasPrice: uint64]
AuctionProduction = (Attempt, BidDeadline, SelectionDeadline, RevealWindow, WinningBid,
    Descriptor, Selection, DecisionWindowStart, Predicate, Evidence)
ValidatorProduction = Container[Payload: Bytes32]
ReplayRecord = (ResultHeader, ResultBody, OriginalInput)
Record = (ReplayRecord, Signatures, SignerKeys, KeyRevealWitnesses)
DecisionEvidence = Union[None, KeyRevealFaultLocator]
```

The 292-byte BuildContext preserves Open field order after removing the four auction-only uint64s. Production selector 0 reconstructs the original 324-byte Open, selector 1 binds the Validator payload. Reject every other selector. Only predicate 3 carries a fault locator. The [SSZ layouts](../../../spec/da-proven-replay.json) define the order and bounds.

CandidateInput is a pair of variable lists, ordered transactions and KeyReveal commitments. The empty encoding is `0800000008000000`. The price belongs exclusively to the Bid. Hash the exact original descriptor with AuctionID for auctions or the SSZ tree root of BuildContext for Validator production, even without reveals. A missing delivery has length zero and is legal only for NO_REVEAL. Verify the body root, binding and source independently of detached signatures.

Each stage signs its own domain-separated digest. Verifiers resolve the Validator and each Sequencer from the authenticated parent state and check the algorithm of its immutable KeyRecord against the signing policy selected at the authenticated execution time. Every attached native signature uses SSZ ByteList[65536]. Live auction and delivery participants verify the original Open, Selection and applicable RecoveryNotice signatures and retain them in signing journals, delivery authorizations and conflict evidence. Historical replay verifies the winning Bid and Result signatures and commits to the Open and Selection preimages through BodyRoot. Slot equals Height. NORMAL advances the parent execution number by one and authenticates the execution number and state root through the execution header hash. CL-only results inherit the complete parent execution anchor.

BidID and SelectionID are `Keccak256(Domain(label) || SSZ.hash_tree_root(unsigned object))` with labels `METIS_BID_ID` and `METIS_SELECTION_ID`. Result BlockID puts `Domain("METIS_BLOCK_ID")` after HeaderRoot. The Open, Bid, Selection, Result and RecoveryNotice signing digests also put their respective padded domains after the unsigned SSZ root. Their labels are `METIS_OPEN_SIGN`, `METIS_BID_SIGN`, `METIS_SELECTION_SIGN`, `METIS_BLOCK_SIGN` and `METIS_RECOVERY_NOTICE_SIGN`. V1 uses pure ML-DSA-65 over the 32-byte digest with empty context and a 3,309-byte signature. KeyReveal PoP uses the separate [request-bound digest](governance.md#two-stage-key-activation). A different valid signature on the same preimage preserves every stage ID, BodyRoot, BlockID and successor state root. The signer's journal identifies conflicting preimages under the same responsibility and persists the original response before release. Historical proof generation and L1 publication run independently of live production.

For each conflicting Result, authenticate the parent Validator, open the original KeyID with its algorithm and public key, and select the signing policy at that header’s ExecutionTime. Two distinct authenticated headers at the same H and network establish equivocation even across a version boundary. Reauthenticate a retained header before using it to establish a conflict after a release change. Missing historical authorization is insufficient evidence.

Retain authenticated next-height Opens, including direct Opens received before the publication witness, and the strongest verified Selection across restarts. A local unsigned intent fences signing and installation until reconciled. It cannot establish double signing. Compare authenticated observations with the signed Result or the first new proven or finalized replay input before publishing CommonHead. Only authenticated conflicts trigger a persistent safety halt. Retain both authorizations and the corresponding proof or finality evidence. A compatible installation clears the pending observation in the same batch as CommonHead.

For a completed height, verify a delayed Open, Selection or Notice using the historical Validator and that Attempt’s execution time. An earlier Open without a Selection is compatible with a later successful retry. A competing Selection or a retry after an installed Selection establishes a conflict even without a Notice. Only verified Notices enter the completed recovery inventory. An offline Accepted replay can authenticate the observer’s historical role binding. Resuming a signer still requires the original online evidence. Full import also verifies the parent EL time, Open, BodyRoot and window. Snapshot recovery binds the header to the Accepted BlockID and uses its authenticated execution time.

### 2.6 Height Effective, Eligibility Frozen, and Resource Restrictions

Freeze the authenticated parent configuration and identities for H. Read the parent’s last allocated index, registered list, auction parameters and discipline configuration. Authenticate every registered member’s identity, Bond, permission, discipline and required key bindings, even for members that cannot bid. The list is strictly ascending and contains at most 64 permanent indices. Indices can be sparse and exceed 63. Registration persists through funding changes, Jail, loss of permission or a raised MinBond. Successful activation appends an index, while exit or forced removal deletes one and preserves its historical records.

```text
recoverable(m) = !m.Exiting && !m.Exited && m.Permission && !m.SlashRestricted
                 && m.ActiveGwei >= parent.MinBondGwei
eligible(m, open) = recoverable(m) && m.JailUntil <= open.OpenTime
A = [i for i in parent.RegisteredSequencers if eligible(parent.Member[i], open)]
```

Opening an auction reads the parent root directly. Every eligible member may bid. A change to MinBond affects future qualification without scanning or rewriting retired members. Historical records touched by requests or payments require their own openings. A failed candidate leaves the parent intact. No opening, retry or verification writes an intermediate root.

With eligible members offline, retry the same H. With no eligible member, build a Validator NORMAL under §2.1. Preserve the same pacing, version selection and publication checks.
Before signing the Bid, verify the public L1PublicationPlan, local roles/economic qualifications, all candidate inputs, and resource limits. Coding, signing, proofing, EVM, state access, system operations, and ZK inputs are bounded. The signing/delivery deadlines for each authorized window are hard boundaries; §2.9 only allows explicit authorization for the next recovery window, and the old deadline cannot be modified. VerificationBudget/ConsensusBudget/SchedulerReserve are performance targets, and their sum does not have to equal P; exceeding the verification budget only extends production time, and it cannot be considered illegal.

#### 2.6.1 Implementation Entry for Consensus-Specific Results

```text
BuildConsensusOnlyDraft(parentCL, selected, verifiedResponsibility):
    require verified public Open is valid under the historical rules
    require selected is the unique valid Selection
    require verifiedResponsibility binds selected, historical local authorization,
            verified public Open inputs and frozen height context
    require selected.winner in eligibleSet(parentCL, selected.Open)
    workCL = ForkCL(parentCL)
    TransferWinningBidToPendingPenalty(workCL, selected.winner)
    switch verifiedResponsibility.kind:
        INVALID_PAYLOAD:
            ApplySlashOnce(workCL, selected, verifiedResponsibility.objectiveEvidence)
            // Proportional debit and restriction at H.
        NO_REVEAL:
            // Jail depends on T_cons; defer only this bounded field transition
            prepare frozenJailDuration and accountable identity
        otherwise: reject; do not manufacture a result
    inherit parent latest execution anchor, L2 Outbox checkpoint and L1Anchor
    return ConsensusOnlyDraft(workCL, verifiedResponsibility, deferredTimeFields)
```

After reaching the assignment threshold in §2.7, NO_REVEAL with positive JailSeconds writes a Jail entry using the original frozen Duration and the actual T_cons value, then seals it; INVALID_PAYLOAD uses the verified CL successor state. Both outcomes inherit from the parent L1Anchor and do not execute the EVM or process payment/regular requests. The actual sealing, signing, installation, and recovery are uniformly handled in §8.1–8.2.

### 2.7 Target Cycle, PBTS and Production Result Timing Thresholds

P is the local positive duration, which is configurable (including sub-second intervals as defined by the running schema). Each login triggers the P/policy version; if security is not selected for reopening, a new P can be applied, and the established responsibilities remain unchanged. Historical validity does not rely on a fixed P cycle.

Use the actual signed window start for each Result kind. The original window starts at `Selection.SignedTime`. A recovered decision starts at the active Notice’s `WindowStart`.

```text
PacingGate = parent.T_cons + frozenP
ExecutionGate = exact_time(T_exec)
DecisionWindowGate = ResultBody.DecisionWindowStart
DecisionRevealDeadline = checked_add(DecisionWindowGate, Open.RevealWindow)
NoRevealGate = resultKind == NO_REVEAL ? DecisionRevealDeadline : NotApplicable
EarliestResultTime = max(PacingGate, applicableRecoveryFence, applicableExecutionGate, applicableDecisionWindowGate, applicableNoRevealGate)
require no durably sealed production-result signing intent for H
wait until verifiedCandidate && healthyClock && now >= EarliestResultTime
T_cons = readClock()
check T_cons > parent.T_cons && T_cons >= T_open
check T_exec <= T_cons
check T_cons >= DecisionWindowGate
if resultKind == NO_REVEAL:
    check T_cons >= DecisionRevealDeadline and deadline is closed under frozen boundary rules
finalize bounded CL-only time fields and result root
persist exact signing intent; sign same result; verify; commit once
```

Do not write future times first and then wait. After time assignment, there is no need to wait for new Proof/unlimited execution. In NORMAL mode, the posterior T_cons is not read during pre-execution and business hours. During the first real-time propagation, the R time for receiving PBTS inspection is:

```text
T_cons - PRECISION <= R <= T_cons + MSGDELAY + PRECISION
```

The exact time and network budget are fixed by the approved network rules; historical synchronization and the verified signed results preserve the original relationship without negating the current R. The seal intent, whether in progress or already signed, can only be recovered using the same T_cons/BlockID. For old results with delays such as Commit, events like local `RecoveryFence = durableCommitObservationTime + frozenP` can be configured, and the persistent original event/time/P/policy remains unchanged even after restart; there is no Bid. After shutdown, the threshold is exceeded, and the current H is prepared directly without resuming the cycle. Fence does not prove the external UTC.

### 2.8 Attempt Lifecycle and Recovery Entry

```mermaid
stateDiagram-v2
    [*] --> OPEN_PREPARED
    OPEN_PREPARED --> OPEN
    OPEN --> BID_SET_FROZEN
    OPEN --> CLOSED: No signing obligation and safe to close
    BID_SET_FROZEN --> CLOSED: No Selection or potential signature
    BID_SET_FROZEN --> SELECTION_SIGNING: Persist intent first
    SELECTION_SIGNING --> SELECTED: Recover the same signature
    SELECTED --> RECOVERY_NOTICE_SIGNING: §2.9 conditions met, persist new-round intent first
    RECOVERY_NOTICE_SIGNING --> SELECTED: Recover the same notice and retain the original Selection
    SELECTED --> RESULT_SEALED: Complete verification and PBTS timestamping
    RESULT_SEALED --> SIGNED: Sign only the same preimage
    SIGNED --> COMMITTED: Verify and install jointly
```

This is similar to an activity Attempt for the Selection that can be continued. It is mutually exclusive with the SelectionSigning atomic operation; it can only be reopened after confirming that the parent has not committed otherwise, there are no signed/completed in-progress selections, no production-related responsibilities exist, and the ledger is closed. If the signature is not found in the application WAL, a broadcast failure, or expiration, it does not indicate no signature; the status is unknown SAFETY_HALT. After closing, late tasks are rejected, and real signature conflicts must be recovered/stopped.

To restore, first verify the parent status, signer, WAL, installation, and preimage, then proceed with restoration per §8.1.4. Prioritize existing production results/intent to finalize, followed by restoring potential RecoveryNotice signatures and the original Selection, and finally handle active Opens; only attempt anew if no responsibility exists. Only the original Selection without finalized/potential result signatures may read the new T_cons when ready, and T_exec/the winner/already reliably established accountability/Plan/execution hash must not be altered. New delivery windows for the same Selection are governed solely by §2.9, and cannot be reopened via an Attempt.

### 2.9 Shutdown Recovery and Selection Delivery Window

This section contains the sole primary definitions for the downtime recovery delivery window, proactive shutdowns, and escalation handling of unresolved responsibilities. P2P is responsible for notification transmission, preimage services, and local fact recording; SafeSigner is responsible for irreversible responsibilities; complete proof verifies the ultimately used authorization as specified in this section, without additional recovery semantics defined by network implementations.

#### 2.9.1 Recovery Access and Indefinite Liability

The delivery window for the original Selection is denoted as `RecoveryRound=0`. Only when the Validator is down, the delivery path fails, or the corresponding recovery failure prevents the normal delivery opportunity/receipt decision for the current recovery round from being reliably restored, and there is no confirmed intention to seal production results, no signed results that can be completed in progress, or no signed results, can the freeze of the Validator by the original H allow **the same H and the same Selection** to sign the next recovery window. First, read the complete parent state, Signer, WAL, preimage, and installation records; the absence of records in application logs alone cannot be used to determine no signing responsibility. If the signing facts are unclear, restore the same request; if ambiguity remains, stop. If the current authorization window is still available and the service/receipt facts are reliable, continue the original candidate receipt and decision for this round. There is no automatic addition of a new round due to a short restart, nor is a new round applied based solely on the old failure with round=0.

A reliable and legitimate delivery, objective illegality or attributable NO_REVEAL yields a ruling for the current authorization. The journal retains its round and Notice. The signed Result carries the actual window start in consensus seconds.

If the recovery window is not advanced for H/S/E, no new Attempt, Selection, or result type will be created. The original Open, selected Bid, winner, quote, complete CandidateInput/Sidecar, T_exec, L1PublicationPlan, parent CL/EL, and ProtocolVersion remain unchanged. The parent state, historical beneficiary identity, and economic parameters remain unchanged. The original Selection and its RevealDeadline are retained permanently. The new window is explicitly authorized only through a signing notification, without altering any old fields or resetting the old receipt time. When restoring an existing result intent or signature, only the original value can be restored, validated, and installed; signing a new window is prohibited.

#### 2.9.2 RecoveryNotice and Window Authorization

For each original Selection, the `RecoveryRound>0` is assigned a durable allocation in the SafeSigner liability record; it is not reused or rewound. It does not depend on the application Head that may be rolled back. The logical fields of `RecoveryNotice` are as follows, with precise SSZ, field width, signature domain, allowed ReasonCode, and time/capacity ranges defined by the applicable historical rules:

```text
RecoveryNotice = {
    NetworkInstanceID, H, ParentConsensusBlockID,
    AuctionID, SelectionID,
    RecoveryRound, NoticeTime, WindowStart, RevealDeadline,
    ReasonCode
}
SignedRecoveryNotice = (RecoveryNotice, OriginalHeightValidatorSignature)
```

SelectionID authenticates the original Selection. Resolve the Validator, notice lead, window and allowed range from the original Open, parent and historical rules. The notice omits its own ID and signature, future result ID, candidate and execution hash.

`NoticeTime` is read when the health clock and signing preparation are ready; `WindowStart` must meet the required advance notice for the frozen payment; `RevealDeadline` must accommodate the complete delivery window for the frozen payment. First, ensure a durable seal and a precise signing intention, then request the signature, save the response, and publish the original bytes. ACK is not a hard requirement for opening the window; however, to be set to NO_REVEAL, it must be reliably confirmed that the notification and the original Selection/ Candidate delivery service provide normal service opportunities within the required advance notice and the entire authorization window, and that the complete receipt task before the deadline is closed. A sending marker, a lack of ACK, or a relay timeout are not sufficient to prove the above facts.

The Sequencer authenticates the Notice using the original height's Validator key and the frozen selection context. Only the highest authenticated round can authorize delivery. A later arrival for an older compatible round can still be retained. The journal compares it with the nearest known rounds and keeps the first signed object for each round. Repeated encodings or signatures over the same authenticated objects are idempotent. Conflicting authenticated preimages or incompatible signed windows trigger Safety Halt with both authorizations as evidence. Propagation latency and clock quality remain local operating assumptions.

The unsigned `RecoveryNotice` occupies 170 bytes. Hashes are 32 bytes. Height, round and times are uint64. ReasonCode is uint16 and equals 1 for interrupted delivery. V1 uses a one-second notice lead. SignedRecoveryNotice adds an offset of 174 to the bounded signature. Live DeliveryRecovery uses a uint64 round and a Union[None, SignedRecoveryNotice] at offset 12. The original window uses round and selector zero. A positive round uses selector one and equals the round inside the Notice.

The Notice ID and signing digest are respectively `Keccak256(NoticeRoot || Domain("METIS_RECOVERY_NOTICE_ID"))` and `Keccak256(NoticeRoot || Domain("METIS_RECOVERY_NOTICE_SIGN"))`. The original height Validator is used in the historical usage domain. Even if the encoding complies with the Schema, authorization, signature, window, and reason still need to be verified according to the original rules. [SSZ and summary acceptance](../../plans/m1.md#m12-recovery-notification-ssz)

#### 2.9.3 Preimage Reuse, Refault, and Judgment

The recovery round still only accepts the exact preimage of the originally selected commitment. The originally recovered and independently verified original candidate can be reused, eliminating the need to transmit the same bytes again; the original `CompleteReceivedAt` remains unchanged, while a record is made in this recovery round indicating the availability of the complete preimage bound to the original candidate. Preparation and verification are allowed before the window starts, and the availability of the preimage for that round must be confirmed within the valid window; delayed receipts outside the window must not be disguised as timely deliveries within the original window. A complete and legitimate preimage can become NORMAL if it is valid and available in this round, reproducible consistently, and meets the timing thresholds, without waiting for RevealDeadline; objectively illegal cases form INVALID_PAYLOAD based on established bounded evidence.

When this round expires, normal service opportunities and reliable delivery decisions are available, yet the winner has not provided the complete preimage, a NO_REVEAL for this round can be declared. If the Validator/Relay fails again, preventing reliable restoration of delivery opportunities or decisions, it is not permissible to rely solely on the expiration of the deadline, lack of ACK, or restart count for punishment; no signature responsibility is incurred, and if the conditions for proceeding are met, the process continues to the next round. When a new notification is issued but the response is lost, the application has not yet recorded it, or the window has expired, the same signature request and precise notification should be restored first; only after eliminating uncertainty and confirming that a reliable decision cannot be made in the original round should a higher round be initiated, and the time for the same round cannot be rewritten.

#### 2.9.4 SafeSigner: Mutual Exclusion, Final Results, and Bounded Proofs

The intention of the recovery notification, the seal of the current window’s ruling/result, and the Worker’s write in the original window all enter the same serialized durable safety state machine: `(NetworkInstanceID,H,SelectionID)`. Before assigning a new round, another check is performed to ensure there are no sealed results/potential signatures; each Worker update or result seal must match the current responsible round: `expectedRecoveryRound`. After the new round’s notification intention is established, the tasks of the old round cannot seal results any longer; once a result intention is established, the new notification request must be rejected. The pending notification signature first recovers the same request; two restarts, dual instances, late responses, or snapshot rollbacks cannot bypass this mutual exclusion. A normal termination only produces one of the three existing results, and at most one H’s final result.

Under the journal lock, a fresh Result must match the completed frozen Selection, winner and durable delivery judgment. The worker supplies the expected round. SafeSigner reads the latest reserved round and its completed signature, derives the window start from the persisted Selection or Notice, checks `DecisionWindowStart` and recomputes BodyRoot before reserving the height-wide Result duty. SafeSigner retains that authorization and the exact unsigned Record with its witnesses to resume the same signing request. Initial signing, recovery and signed import require one witness per KeyReveal authentication statement. NO_REVEAL and invalid candidate SSZ require none. For an invalid KeyReveal, the first fault and its stage determine the required prefix. A fresh Notice cannot reserve a round after a Result intent or a final delivery judgment.

Historical replay first authenticates the parent context, Open and winning Bid and checks the exact Selection binding. All additions below reject uint64 overflow. NoticeLead is one second in the supported historical ruless.

```text
require checked_add(Selection.SignedTime, Open.RevealWindow) == Selection.RevealDeadline
if DecisionWindowStart != Selection.SignedTime:
    require DecisionWindowStart > checked_add(Selection.RevealDeadline, NoticeLead)
DecisionRevealDeadline = checked_add(DecisionWindowStart, Open.RevealWindow)
require T_cons > Parent.T_cons and T_cons >= DecisionWindowStart
require T_cons >= T_exec
NO_REVEAL: require T_cons >= DecisionRevealDeadline
```

Timely complete delivery at the deadline retains priority. A complete Candidate can yield NORMAL or INVALID_PAYLOAD after the delivery deadline. Jail uses the final consensus time and the frozen duration. Replay, DA and ZK authenticate the signed decision window and deterministic transition. Live signers enforce service opportunities, authorization ordering and mutual exclusion.

#### 2.9.5 Active stop, upgrade, and recovery to LIVE

The planned shutdown follows the `LIVE → QUIESCING → STOPPED → RECOVERING → LIVE` procedure. WHEN QUIESCING, stop creating new Open, candidate/Bid, or other new production tasks, and try to clear pending signatures, selected deliveries, and joint installations. If this cannot be done, stop the process after fully saving the parent state, candidates, current round/notification/receipt facts, all signing intentions, and installation progress, without requiring the shutdown mechanism to produce a result or cancel the Selection. WHEN STOPPED, no signing will be initiated. WHEN RECOVERING, first follow §8.1.4 to restore the original responsibilities and necessary services. If the current authorization window (including round=0) is still usable, the original candidate delivery/judgment can continue in a restricted recovery state, without requiring a new Notice to be signed or entering LIVE first. After completing the original result or restoring the current valid authorization window, return to LIVE based on network readiness conditions. If the process exits abnormally, directly proceed with the same recovery process.

Before upgrading, pending responsibilities can be durably retained and paused; the program switch must fully preserve the precise input of pending responsibilities, the Signer format, and recovery capabilities. After upgrading, the program first restores and completes pending responsibilities according to the original rules before creating new subsequent responsibilities, with no requirement to clear all responsibilities prior to the upgrade; binary rollbacks must not affect Signer responsibilities, RecoveryRound, or submitted statuses. Programs that cannot restore precise pending responsibilities or do not meet current protocol capabilities are prohibited from entering the production signing path. Node downtime, which is not role rotation, on-chain governance, or bridge suspension, does not alter the permissions and fund handling specified in §5.

---

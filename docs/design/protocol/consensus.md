# Auctions, Fault Attribution, and Signing Recovery

[Native Protocol Specification V1.17.11](README.md) / [Design Audit Index](../README.md)

Trace the unique decision at one height through parent-state eligibility, Selection, the delivery window, and the signing journal.

Implementation entry points: [consensus/round.go](../../../consensus/round.go) / [node/auction.go](../../../node/auction.go) / [signer/journal.go](../../../signer/journal.go). Development evidence: [M2 operator signature recovery](../../plans/m2.md#operator-signature-recovery) / [M3 auction authorization and signature logs](../../plans/m3.md#bidding-authorization-and-signature-logs).

## 2. Slots, Auctions, and Independent Consensus State Transitions

**Module Contract:** Given the submitted parent state, historical Profile, frozen H context, and the ability to recover the preimage, it generates a unique `SignedBlock` and subsequent root that can be independently verified. Bidding, signing security, and state transitions do not use RPC self-reporting or runtime timeout as evidence of validity.

### 2.1 Unique Results and Legal Boundaries

| Result | CL Transition | EL Transition |
| --- | --- | --- |
| NORMAL | H+1; Common Qualification Conversion, Winning Bid, Fixed Reward, Request/Payment, Subsequent Native Configuration, L1Anchor Release | E+1; Complete and accurate EVM and system transition |
| NO_REVEAL | H+1; Inherits the parent's native configuration, with a joint qualification conversion; Set as Jail only according to T_cons responsibilities | None, inherit the execution anchor; no Slash/Bid/Reward/regular requests |
| INVALID_PAYLOAD | H+1; Inherits the parent's original configuration, with a joint qualification conversion; Same as H, objective full Slash → PendingTreasuryPenalty | None, inherit the execution anchor; no Bid/Reward/regular requests |
| No valid bid found | Safe close the selected Attempt, same as H retry; no state update | No |
| SAFETY_HALT | Running/verification safety stop, not a valid block type | No |

All three types of determined results accurately verify the current MinBond-derived economic eligibility and irreversible exit; only NORMAL accepts native configuration requests and writes them into the parent configuration of the next H. Consensus-specific blocks inherit the native configuration and do not execute regular requests, EVM operations, or additional funding actions. Once selected, bidding cannot be reopened, the winner cannot be changed, or cancellation due to timeout is not allowed; when downtime prevents reliable adjudication within the original delivery window, the delivery window can only be explicitly restored for the same selection per §2.9. Unsafe progression is rejected in the absence of necessary prior states, originals, permissions, conflict signatures, or local failures.

### 2.2 Public Bid, Selection, and Verifiability

The highest valid quote per Sequencer, strict mark-up rules, and Index parity rules apply to all real Hs.

```mermaid
sequenceDiagram
    participant V as Validator
    participant S as Sequencers
    participant D as Durable Signer/Store
    V->>D: Freeze HeightContext + Allocate Attempt + Open intent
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

**Open input.** For this H, the durable parameters of `HeightContextRef` (parent BlockID/StateRoot, valid native parameters of the H parent state/MinBond, native identity/beneficiary address, historical Profile, and applicable FrozenRecoveryParametersID) are frozen before the first signing of Open. These parameters are reused with H Attempt. Additionally, the parent execution anchor and the public L1PublicationPlan (precise Anchor and actual specification input; the auxiliary History Witness is not committed) are frozen for each Attempt. Also frozen are T_open/T_exec, BidDeadline, SelectionDeadline, RevealWindow, specification resource limit, P/strategy/Fence operation records, historical Profile, and Validator signature domain.

```text
AuctionID = Keccak256(CanonicalEncode(DST_AUCTION_ID, chainDomain, H,
                                    parentConsensusBlockID, Attempt, BuildContextHash))
```

`chainDomain` must be bound to an actual `NetworkInstanceID` and cannot use only the EVM ChainID. `BuildContextHash` is a Keccak-256 hash of a frozen BuildContext as an independent domain; its canonical form is frozen from the source Protocol Profile and does not reference its own AuctionID, current Bid/Selection, result signature, or BlockID. One immutable Open per Attempt. P is only used for auditing.

**Bid accepted.** All conditions must be met simultaneously:

- This H freezes local Permission, parent state real economic qualifications, and non-exit/price restriction; compare with Jail `T_open >= JailUntilTime`, cannot use T_exec or late wall clock.
- A positive integer Gwei bid, not exceeding MaxBid and the available amount where the parent Bond exceeds MinBond (§4.2). Current deposits, rewards, and future withdrawals cannot supplement this budget.
- Signatures, Open/H/Attempt, Input/Output commitments, qualifications, complete required original byte descriptor and phase resource check passed; fully delivered within the BidDeadline; a receipt is considered complete only if a SignedBid is received along with all required descriptors. A valid Bid only indicates that it can be bid on, and does not prove the legality of Reveal.
- The Sequencer must have completed public L1PublicationPlan verification, independent Ethereum specification chain validation, and candidate full pre-execution before signing the Bid; these processes can run in parallel, but signing must wait for all of them to succeed.

**Bid Commitment.** `PayloadInputCommitment` is bound to the precise Open/BuildContext, public L1PublicationPlan, complete sidecar specification input; the unique computational relationship between the original byte descriptor and the commitment is described in [P2P Special §5.1](../network/auction.md#51-payloadinputcommitment-and-original-byte-authentication). This is frozen by the source Protocol Profile (T02). The Go consensus, P2P, Replay DA, and Rust STF must use the same rules and are not redefined by the Wire Profile or DA Codec Profile. `ExecutionBlockHash` is bound to the actual pre-execution header (including the Sequencer’s chosen coinbase and the fixed prevRandao). Signatures also authenticate the chain domain, parent CL/EL, H/Attempt, Role/Key, quote, parent L1Anchor, transactions, and version. prevRandao reuses the above inputs and execution commitments without adding any independent signature fields or random proof. The current new L1PublicationPlan only affects CL publication and does not participate in the hash of the current block EL. E→M MPT/IMT Proof is located in the selected ordinary transaction calldata.

**Valid Bid increase for the same Sequencer.** For each `(AuctionID, SequencerIndex)`, only the highest valid Bid is retained as the final collection item. The complete receipt event is linearized by the same coordinator and assigned a local order; full access validation such as signing/descriptor/criteria can occur concurrently, but state updates are merged in the order of the complete receipt. The order in which Workers complete their tasks does not determine which candidate should be adopted. The first complete valid Bid is established; only after full validation is successful and the bid is significantly higher can an atomic replacement occur. Invalid bid increases cannot cover the original valid item; re-transmission of the same specification text is idempotent; different candidates with the same bid or a bid increase do not replace the original, and thus do not automatically trigger Slash. Increasing the bid affects the CL/EL economics and the result of the same block request, and the Sequencer must use the new bid to complete the full pre-execution described in §3, as well as sign a new candidate commitment and ExecutionBlockHash. It cannot simply modify the bid field or reuse the un recalculated execution hash.

**Deadline and Collection Freeze.** Only candidates that have fully received the SignedBid and all required descriptors within the BidDeadline are processed; the access decision for all such candidates must be closed before the freeze, and then the highest valid value from each Sequencer is selected. A Worker’s slower performance cannot be used to ignore its candidate’s selection, nor can a high bid covering additional items obtained after the deadline be considered a complete selection. All processing and selection signing are still subject to the SelectionDeadline; if the candidate cannot be safely closed and no Selection/possible signature exists, the safe close with a retry as per §2.8 is performed, and if there are potential responsibilities, recovery is carried out first. The final collection capacity is calculated based on the number of different SequencerIndex; bid messages and validation work are still subject to the existing byte/CPU/concurrency/queue budgets aggregated by role, and no additional resources are obtained from replacing one item. The original Bid/candidate and delivery materials replaced are saved according to the signing responsibility, recovery reference, and safety cleanup conditions, and are not deleted unconditionally at the moment of replacement.

**Selection.** The final BidSet after freezing can have at most one item per SequencerIndex, sorted in `(-bidAmountGwei, SequencerIndex)` order, i.e., quotes are sorted in descending order, and permanent SequencerIndex are sorted in ascending order when the price is equal; the first item in a non-empty set is the sole winner. The Validator compares all timely eligible offers locally and publishes only the winning SignedBid. Independent replay verifies the winner against the historical parent and signed Selection. Ranking all received bids is the responsibility of the collecting Validator. Unselected bids incur no payment, reward or delivery penalty. A general Bid with multiple signings is not considered a Slash. Selection is bound to the exact Open/AuctionID, winning BidID, L1PublicationPlan, freezing height context, role/credit beneficiary identity, actual signing time, and the original RevealDeadline. It must be signed in by the SelectionDeadline by an active Attempt; in progress/unknown results can be recovered, but no additional signings or data filling occurs. Once the signing responsibility for Selection is established, replacement is not allowed; the originally signed bytes can be replayed, and any selected inputs cannot be changed. The RecoveryNotice under §2.9 only authorizes a new delivery window for this original Selection.

### 2.3 Original Delivery and Fault Attribution

All three determined results must be based on legal public Open (including `L1PublicationPlan` and its exact signed specification input); auxiliary History Witness for separate authentication, valid Selection, and applicable historical permissions. When the public input provided by the Validator is illegal, no NO_REVEAL or INVALID_PAYLOAD penalty results for the Sequencer shall be generated; if there is or may exist a signing responsibility, recovery or safe shutdown shall be performed in accordance with §2.8/§8.1. Objective attribution must distinguish between public input errors and errors with the selected candidate itself.

| Branch | Decision | Verification Requirements |
| --- | --- | --- |
| NORMAL | The complete preimage delivered within the original window or the valid recovery window of §2.9 with complete authentication can be used, and the specification replay equals the commitment | Real parent state, original text, historical profile, EVM/CL output is consistent; authentication actual decisionRecoveryRound and the used Notice |
| NO_REVEAL | The responsible party for valid selection establishes the authority, and the authorized Validator makes a decision on incomplete delivery in accordance with the frozen delivery rules. | Selection, Identity, H/Attempt, Reason, Evidence, Jail Duration/T_cons and subsequent roots |
| INVALID_PAYLOAD | The objective and bounded illegal predicate of valid signature attribution and registration holds true | Preserve the predicate's required signatures and original invalid bytes or sufficient bounded authentication evidence; independent replayability proof; the ExecutionBlockHash error must prove the correct execution result |
| Unverifiable / Local failure | Missing necessary status/data/permissions, IO/Verification Budget timeout, or Validator downtime or unclear responsibility | First, restore the original responsibility; only when the conditions of §2.9 are met shall a new delivery window be explicitly opened; otherwise, proceed with SAFETY_HALT or wait, and no arbitrary confiscation is allowed. |

If a fragment is missing and the delivery is incomplete, NO_REVEAL is formed only in the case of a certified Selection, delivery ruling, historical authorization, or before Jail. Additionally, if there are independent objective excess/illegal proofs, INVALID_PAYLOAD may occur. It is not possible to re-encode the intentionally undecodable original text and then assign liability. The illegality that can be penalized must be a bounded InvalidityPredicate registered in the source Profile. If the signing descriptor itself is sufficient to certify a hard excess, only the evidence that can prove this predicate is retained; otherwise, the necessary original illegal bytes are retained. For each enabled predicate, there must be a maximum evidence path that can be published and fully proven. Local resource failures do not constitute a basis for punishment. Unbroadcasted signatures by the Validator, long pauses, and lost receipt records do not automatically impose punishment on the Sequencer. The original deadline remains unchanged; if the current delivery ruling cannot be reliably recovered and there is no result for signing, a new Selection window is explicitly authorized according to §2.9, without overwriting the old time. If the current authorization round has a reliable legal delivery, objective illegality, or NO_REVEAL is assignable, the ruling and actual Notice of the round continue. It is not possible to forgive due to restart or roll back to round=0; the materials from the previous round are reused only under the rules of the current round according to §2.9. A mere local L1 view disagreement or the Sequencer’s own restart does not revoke the signed valid Bid, nor does it automatically postpone or exempt the Reveal responsibility.

#### Invalid KeyReveal

To establish predicate 3, authenticate the public Open, winning Sequencer signature, Selection and applicable delivery window from the historical parent. Match the complete candidate bytes to the descriptor committed by the winning Bid. A candidate that fails canonical SSZ decoding takes predicate 1. For a canonical candidate, check its KeyReveal list against the parent before checking the quote or executing the candidate to verify its proposed execution hash.

A sequence must increase strictly, lie in the authenticated consumed prefix starting at one, and identify a request whose parent status is PendingKey. For each such request, open its immutable preimage, compare the KeyID, check the historical algorithm policy and then open the detached public key and PoP against their candidate commitments. Verify the key encoding and request-bound PoP in order. The first established violation proves predicate 3. Missing or substituted Sidecars, corrupt parent openings, unverifiable signatures, candidate bytes that fail attribution, and local verification failures stop replay without a slash. After specific Accepted finality, replay validates all reproducible checks and applies the proven cryptographic outcome using its committed locator. An empty list satisfies the check and leaves the pending requests intact. A valid reveal may still receive a business rejection during NORMAL execution.

Predicate 3 carries the zero-based reveal index and fault stage as two `uint8` fields. The result body and unsigned ReplayRecord encode this pair in the decision evidence union. Selectors 0 and 1 identify no recovery notice and an actual recovery notice. Selectors 2 and 3 add the fault locator to these respective cases. The signed result body root commits to the unsigned notice and locator. A validator's signed result with a locator that differs from the first established fault fails replay. The locator has no role in authorizing a delivery window.

Reject a predicate 3 claim over an empty or fully authenticated KeyReveal list before checking the candidate quote or attempting execution. The authenticated parent execution header anchors the Open's execution time. Checking the claim requires no EL trie nodes, EL code, or candidate execution output. For a repeated reveal of a terminal request, the authenticated parent status establishes the fault even if the original PoP was valid.

Predicate 3 advances consensus height and charges the winning Sequencer the slash frozen by the parent, once per height. The transition inherits the parent execution height, hash and state root and preserves every pending request and deposit. All reveals in the rejected candidate remain unapplied. The next NORMAL settles the pending penalty under §3.5. [Wire and predicate registry](../../../spec/state/key-reveal.json)


### 2.4 Same Height: Slash, Jail, and anti-duplication

INVALID_PAYLOAD: The same liability H is subject to a full penalty Gwei, which is only deducted once. MinBond must be sufficient to cover the maximum liability at the same height; the PendingTreasuryPenalty is reduced proportionally from the valid Bond, while Custody remains unchanged; if the threshold is not met, the system exits according to §4.2. For continuous limit orders, recovery only takes effect when a legitimate native management request for reentry to the next H is made, and it is not an irreversible exit. Subsequent first NORMAL steps result in a full Treasury settlement (§3.5); no additional penalties are applied, and no historical risk reserves are retained.

NO_REVEAL: Only Jail, no Slash. After reaching the §2.7 timing threshold, `JailUntilTime = T_cons + frozenJailDuration` is calculated together with the common CL conversion for sealing. Unsealed drafts do not trigger Jail; once sealed, the original T_cons/term/root cannot be modified; Commit does not recalculate later. Subsequent new Attempts will freeze T_open, while old Open will not be unblocked retroactively. If all members are temporarily in Jail, the unselected Attempts can be safely closed, and waiting is required without creating a block to advance H; changing the Validator does not remove Jail.

### 2.5 Production block authentication content and hash no-loop rules

The signed header identifies the network, result kind, consensus height and time, parent BlockID, consensus state root, execution hash and body root. Replay uses the authenticated parent Head and the Open, winning Bid and Selection committed by the body to validate the frozen profiles, publication plan, candidate or ruling and state transition. Execution derives the DA price from the authenticated parent native parameters and published L1Anchor. An independently verifiable History Witness can open the committed L1Anchor. Section 2.9 binds the final recovery round and its actual notice. Round zero has no notice. For a positive round the result commits to the final notice and carries its original signature. Both CL-only kinds inherit the parent's execution anchor and L1Anchor and charge no execution fees.

#### 2.5.1 SSZ Object Root, BlockID, and Signature Digest (Implementation Baseline)

```text
HeaderRoot = SSZ.hash_tree_root(UnsignedNativeBlockHeader)  // standard SSZ
BodyRoot   = SSZ.hash_tree_root(UnsignedNativeBlockBody)             // standard SSZ
BlockID    = Keccak256(HeaderRoot || BlockIDDomain)
SignDigest = Keccak256(HeaderRoot || BlockSigningDomain)
SignedBlock = (UnsignedNativeBlockHeader, NativeBlockBody, ValidatorSignature)
```

The ordinary Result header is a fixed 177-byte SSZ container. Its fields in order are NetworkID (the 32-byte Genesis network instance), Kind (uint8), Height and Time (uint64), then ParentID, ConsensusRoot, ExecutionHash and BodyRoot (bytes32). The validator signs the SSZ header, which commits to the unsigned result body. The signed record body encodes OpenRoot, SelectionRoot, Payload, ExecutionHash, Predicate and Recovery (DecisionRecovery) in that SSZ order. BodyRoot commits to the corresponding unsigned body, whose final fields are Predicate, DecisionRecoveryRound and DecisionEvidence. DecisionEvidence includes the unsigned RecoveryNotice for the final round when present. Selection commits to the winning BidID. The candidate descriptor commits to every byte of the candidate input, including transaction signatures and fixed KeyReveal commitments. The signed archive preserves original candidate bytes for attribution and the exact detached witnesses required to verify them.

Each stage signs its own domain-separated digest. Verifiers resolve the Validator and each Sequencer from the authenticated parent state and check the algorithm of its immutable KeyRecord against the trusted source Protocol Profile. Every attached native signature uses SSZ ByteList[65536]. Live auction and delivery participants verify the original Open and Selection signatures and retain them in signing journals, delivery authorizations and conflict evidence. Historical replay verifies the winning Bid, any final RecoveryNotice and Result. It checks Open and Selection against their signed body commitments and the authenticated parent. Slot equals Height. NORMAL advances the parent execution number by one and authenticates the execution number and state root through the execution header hash. CL-only results inherit the complete parent execution anchor. Repeated references to the winning bid share one verification obligation.

BidID and SelectionID hash the domain and unsigned SSZ root. A different valid signature on the same preimage preserves every stage ID, BodyRoot, BlockID and successor state root. The signer's journal identifies conflicting preimages under the same responsibility and persists the original response before release. Historical proof generation and L1 publication run independently of live production.

Result conflict detection authenticates signatures with the Validator key from the installed parent and the scheduled Protocol Profile at the signed height. Two distinct authenticated headers for the same network and height establish equivocation even when they refer to different parents or Open commitments. Full import validates both profiles declared in Open against the Genesis schedule at consensus height H, including results that inherit the parent execution height. The Result authenticates those declarations through BodyRoot and OpenRoot. Snapshot recovery verifies the header against the accepted BlockID and selects rules from the trusted schedule.

### 2.6 Height Effective, Eligibility Frozen, and Resource Restrictions

The valid native identity and parameters of the current H are taken from the parentCL submitted by the developer. Before the first Open of this H, HeightContext is derived and frozen for durability, and can be reused with H Attempt. During the NORMAL phase, configurations that are valid for 6 are only written as an isolated subsequent state; after a joint Commit, they are available for H+1 (§3.9.3, §5.2). First, MinBond derives the economic eligibility/irreversible exit of all affected entities, and then a Bid is received; only the valid result is written as the formal subsequent Root.

**Common height conversion: All three results use the same implementation.** `DeriveHeightTransition` is a read-only derived version; `ApplyHeightTransition` only modifies the isolated candidate CL, and is not a formal submission. H freezes the context upon its first Open, and is reused in subsequent Attempts. An economic exit derived version cannot be cleared by subsequent deposits, lower thresholds, or retries.

```text
height = DeriveHeightTransition(parentCL, H, frozenHeightContext)
// height: frozen parent native configuration + derived bond eligibility/irreversible exits
// parent root remains unchanged; Bid validation reads derived eligibility
CanBid = CheckLocalPermission(...) && CheckEconomicEligibility(height, ...)
         && CheckJailAtOpen(...) && CheckPositiveBidBudget(...)

ApplyHeightTransition(workCL, height):
    require workCL is isolated candidate derived from the authenticated parent
    require current height uses the frozen authenticated parent native configuration
    apply derived EverBondQualified updates and irreversible exit facts
    // no new requests, payouts, EVM calls or extra penalties
```

NORMAL applies the common transformation in the candidate phase 1 (§3.12.3); NO_REVEAL/INVALID_PAYLOAD apply the same function in their respective isolated CL transformations, and then derive Jail or Slash according to §2.4. Subsequent operations such as Slash, withdrawal, deposit, and actual principal settlement continue to update economic and exit facts in their respective designated locations. No height transformation is applied, and no new exit facts are covered. No Bid, unselected candidates, invalid candidates, or uncompleted Commit do not record a formal parent state; results specific to consensus do not apply any NORMAL phase. The physical order in which precise states are written can vary according to implementation arrangements, but it must result in the same subsequent root and accepted results.

**MinBond overall conversion single H resource upper bound.** The MinBond H in effect must cover all affected entities in the common height conversion, including historical Sequencers with no permission and those not participating in a Bid. The initial economic compliance and irreversible exit are effective under the same H, and no part of the identity can be selected or postponed to a subsequent request/height. The examined implementation Profile must freeze the scale of reachable states and parameter constraints, the representation of authentication states, and the conversion scheme, and prove the upper bound of the number of affected entities per H, the actual entity/SMT writes, Witness bytes, Go/Rust execution, and the cost of the complete state proof. The authentication index can only reduce positioning costs; it cannot replace the resource evidence for actual state writes and complete proofs. Unauthenticated local scans or claims of only complexity passing the check are not allowed.

The above upper bound must cover three types of results and combinations of other valid maximum loads for H, and must remain valid during the permitted state growth and MinBond update range; it cannot be estimated solely based on the current Permission set or the current test data volume. The specific boundaries and implementation details are jointly defined by T06/T07/T15/T22, and are included in V09/V56/V71, G-B/G-E/G-G. When the implementation of the worst-case combination for a missing single H and a complete proof evidence are available, the relevant Profile remains at `PendingEvidence`, without altering the semantics of the subsequent H’s effectiveness, first compliance, or irreversible withdrawal.

Before signing the Bid, verify the public L1PublicationPlan, local roles/economic qualifications, all candidate inputs, and resource limits. Coding, signing, proofing, EVM, state access, system operations, and ZK inputs are bounded. The signing/delivery deadlines for each authorized window are hard boundaries; §2.9 only allows explicit authorization for the next recovery window, and the old deadline cannot be modified. VerificationBudget/ConsensusBudget/SchedulerReserve are performance targets, and their sum does not have to equal P; exceeding the verification budget only extends production time, and it cannot be considered illegal.

#### 2.6.1 Implementation Entry for Consensus-Specific Results

```text
BuildConsensusOnlyDraft(parentCL, selected, verifiedResponsibility):
    require verified public Open is valid under the historical profile
    require selected is the unique valid Selection
    require verifiedResponsibility binds selected, historical local authorization,
            verified public Open inputs and frozen height context
    height = DeriveHeightTransition(parentCL, selected.H, frozenHeightContext)
    workCL = ForkCL(parentCL)
    ApplyHeightTransition(workCL, height)
    switch verifiedResponsibility.kind:
        INVALID_PAYLOAD:
            ApplySlashOnce(workCL, selected, verifiedResponsibility.objectiveEvidence)
            // same H, full Gwei, update discipline and economic eligibility
        NO_REVEAL:
            // Jail depends on T_cons; defer only this bounded field transition
            prepare frozenJailDuration and accountable identity
        otherwise: reject; do not manufacture a result
    inherit parent latest execution anchor, L2 Outbox checkpoint and L1Anchor
    return ConsensusOnlyDraft(workCL, verifiedResponsibility, deferredTimeFields)
```

After reaching the assignment threshold in §2.7, NO_REVEAL writes a Jail entry using the original frozen Duration and the actual T_cons value, then seals it; INVALID_PAYLOAD uses the verified CL successor state. Both outcomes inherit from the parent L1Anchor and do not execute the EVM or process payment/regular requests. The actual sealing, signing, installation, and recovery are uniformly handled in §8.1–8.2.

### 2.7 Target Cycle, PBTS and Production Result Timing Thresholds

P is the local positive duration, which is configurable (including sub-second intervals as defined by the running schema). Each login triggers the P/policy version; if security is not selected for reopening, a new P can be applied, and the established responsibilities remain unchanged. Historical validity does not rely on a fixed P cycle.

For result assignment and validation, use `decisionRecoveryRound` / `actualRecoveryNotice` in accordance with their frozen time rules. The original window has `round=0`, while the recovery window requires verification based on actual Notice.

```text
PacingGate = parent.T_cons + frozenP
ExecutionGate = NORMAL ? exact_time(T_exec) : NotApplicable
DecisionWindowGate = decisionRecoveryRound > 0 ? actualRecoveryNotice.WindowStart : NotApplicable
DecisionRevealDeadline = decisionRecoveryRound > 0 ? actualRecoveryNotice.RevealDeadline : selection.RevealDeadline
NoRevealGate = resultKind == NO_REVEAL ? DecisionRevealDeadline : NotApplicable
EarliestResultTime = max(PacingGate, applicableRecoveryFence, applicableExecutionGate, applicableDecisionWindowGate, applicableNoRevealGate)
require no durably sealed production-result signing intent for H
wait until verifiedCandidate && healthyClock && now >= EarliestResultTime
T_cons = readClock()
check T_cons > parent.T_cons && T_cons >= T_open
if NORMAL: check T_exec <= floor_seconds(T_cons)
if decisionRecoveryRound > 0: check T_cons >= actualRecoveryNotice.WindowStart
if resultKind == NO_REVEAL:
    check T_cons >= DecisionRevealDeadline and deadline is closed under frozen boundary rules
finalize bounded CL-only time fields and result root
persist exact signing intent; sign same result; verify; commit once
```

Do not write future times first and then wait. After time assignment, there is no need to wait for new Proof/unlimited execution. In NORMAL mode, the posterior T_cons is not read during pre-execution and business hours. During the first real-time propagation, the R time for receiving PBTS inspection is:

```text
T_cons - PRECISION <= R <= T_cons + MSGDELAY + PRECISION
```

The exact time and network budget are pending in the Profile; historical synchronization and the verified signed results preserve the original relationship without negating the current R. The seal intent, whether in progress or already signed, can only be recovered using the same T_cons/BlockID. For old results with delays such as Commit, events like local `RecoveryFence = durableCommitObservationTime + frozenP` can be configured, and the persistent original event/time/P/policy remains unchanged even after restart; there is no Bid. After shutdown, the threshold is exceeded, and the current H is prepared directly without resuming the cycle. Fence does not prove the external UTC.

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

When there is a reliable and legitimate delivery of the current authorization recovery round, or when objective illegality or NO_REVEAL is attributable, proceed with the ruling for that round, retaining its actual round number and Notice (round=0 indicates absent). Responsibility shall not be avoided by restarting, nor shall r>0 be reverted to the original window. The complete original state of previous rounds and objective evidence remain intact, but can only be reused based on the available facts, attribution, and timing rules of the current round; rulings from replaced rounds cannot be directly restored. If persistent records show that the rulings/signing responsibilities of mutually exclusive previous rounds and the intent of the new Notice coexist simultaneously, recovery shall be carried out based on the actual conflict in responsibility or safe termination shall be applied, without resolving it by reverting rounds or fabricating new results. Only when verification takes a long time and the facts of complete delivery remain reliable does it constitute a reason to reopen the window. A single Sequencer cannot authorize the reopening of the window on its own due to restarts, loss of candidates, or requests for extensions.

If the recovery window is not advanced for H/S/E, no new Attempt, Selection, or result type will be created. The original Open, selected Bid, winner, quote, complete CandidateInput/Sidecar, T_exec, prevRandao, coinbase, L1PublicationPlan, parent CL/EL, and SourceProtocolProfileID will remain at their original values; HeightContext, historical beneficiary identity, and economic parameters remain unchanged. The original Selection and its RevealDeadline are retained permanently. The new window is explicitly authorized only through a signing notification, without altering any old fields or resetting the old receipt time. When restoring an existing result intent or signature, only the original value can be restored, validated, and installed; signing a new window is prohibited.

#### 2.9.2 RecoveryNotice and Window Authorization

For each original Selection, the `RecoveryRound>0` is assigned a durable allocation in the SafeSigner liability record; it is not reused or rewound. It does not depend on the application Head that may be rolled back. The logical fields of `RecoveryNotice` are as follows, with precise SSZ, field width, signature domain, allowed ReasonCode, and time/capacity ranges defined by the applicable historical Profile:

```text
RecoveryNotice = {
    NetworkInstanceID, H, ParentConsensusBlockID,
    AuctionID, SelectionID, SourceProtocolProfileID,
    RecoveryRound, NoticeTime, WindowStart, RevealDeadline,
    FrozenRecoveryParametersID, ReasonCode
}
SignedRecoveryNotice = (RecoveryNotice, OriginalHeightValidatorSignature)
```

`SelectionID` The historical specification identity of the Selection authentication; a notification uses an independent RecoveryNotice signing field, signed by the original H to freeze the ValidatorKey, without utilizing the current wall clock role, Relay, Seq, or the newly added self-issuance Key. The notification does not include its own ID/signature, future result ID, nor does it return Open, Bid, candidate input, or ExecutionBlockHash. The minimum notification lead time, complete Reveal window, and allowed range used for recovery are frozen in the historical context of the original H, bound by `FrozenRecoveryParametersID`, and not subject to any arbitrary parameter adjustments after a failure.

`NoticeTime` is read when the health clock and signing preparation are ready; `WindowStart` must meet the required advance notice for the frozen payment; `RevealDeadline` must accommodate the complete delivery window for the frozen payment. First, ensure a durable seal and a precise signing intention, then request the signature, save the response, and publish the original bytes. ACK is not a hard requirement for opening the window; however, to be set to NO_REVEAL, it must be reliably confirmed that the notification and the original Selection/ Candidate delivery service provide normal service opportunities within the required advance notice and the entire authorization window, and that the complete receipt task before the deadline is closed. A sending marker, a lack of ACK, or a relay timeout are not sufficient to prove the above facts.

The selected Seq first obtains the prior history Validator signature and all identity/time bindings for each notification, and processes newly delivered tasks only according to the highest-verified local recovery round; idempotent retransmissions are performed using the same source in the same round, while retransmissions using different sources in the same round are rejected and handled as genuine signature conflicts—older notifications cannot roll back to the current round. The true propagation latency and clock quality of notifications remain the operational trust boundaries for a single Validator, with no claim of objective delivery across the entire network or UTC certification.

Development `RecoveryNotice` Encodes NetworkInstanceID, H, ParentConsensusBlockID, AuctionID, SelectionID, SourceProtocolProfileID, RecoveryRound, NoticeTime, WindowStart, RevealDeadline, FrozenRecoveryParametersID, and ReasonCode in sequence. The ByteVector[32] is 8 bytes, H, rounds, and time are uint64, while the reason code is uint16. The total length is 234 bytes. The object root is calculated using the standard SSZ. The signature notice includes a little-end offset of 238, followed by ByteList[65536] signature bytes. The final result shares a uint64 round and a Union[None, SignedRecoveryNotice], with a fixed offset of 12. The original window is round 0/selectionor 0, and the recovery window is positive round/selectionor 1. The rounds inside and outside are the same.

The ID and signature of the development notification are respectively `Keccak256(NoticeRoot || NoticeIDDomain)` and `Keccak256(NoticeRoot || NoticeSigningDomain)`. The original height Validator is used in the historical usage domain. Even if the encoding complies with the Schema, authorization, signature, window, and reason still need to be verified according to the historical Profile. [SSZ and summary acceptance](../../plans/m1.md#m12-recovery-notification-ssz)

#### 2.9.3 Preimage Reuse, Refault, and Judgment

The recovery round still only accepts the exact preimage of the originally selected commitment. The originally recovered and independently verified original candidate can be reused, eliminating the need to transmit the same bytes again; the original `CompleteReceivedAt` remains unchanged, while a record is made in this recovery round indicating the availability of the complete preimage bound to the original candidate. Preparation and verification are allowed before the window starts, and the availability of the preimage for that round must be confirmed within the valid window; delayed receipts outside the window must not be disguised as timely deliveries within the original window. A complete and legitimate preimage can become NORMAL if it is valid and available in this round, reproducible consistently, and meets the timing thresholds, without waiting for RevealDeadline; objectively illegal cases form INVALID_PAYLOAD based on established bounded evidence.

When this round expires, normal service opportunities and reliable delivery decisions are available, yet the winner has not provided the complete preimage, a NO_REVEAL for this round can be declared. If the Validator/Relay fails again, preventing reliable restoration of delivery opportunities or decisions, it is not permissible to rely solely on the expiration of the deadline, lack of ACK, or restart count for punishment; no signature responsibility is incurred, and if the conditions for proceeding are met, the process continues to the next round. When a new notification is issued but the response is lost, the application has not yet recorded it, or the window has expired, the same signature request and precise notification should be restored first; only after eliminating uncertainty and confirming that a reliable decision cannot be made in the original round should a higher round be initiated, and the time for the same round cannot be rewritten.

#### 2.9.4 SafeSigner: Mutual Exclusion, Final Results, and Bounded Proofs

The intention of the recovery notification, the seal of the current window’s ruling/result, and the Worker’s write in the original window all enter the same serialized durable safety state machine: `(NetworkInstanceID,H,SelectionID)`. Before assigning a new round, another check is performed to ensure there are no sealed results/potential signatures; each Worker update or result seal must match the current responsible round: `expectedRecoveryRound`. After the new round’s notification intention is established, the tasks of the old round cannot seal results any longer; once a result intention is established, the new notification request must be rejected. The pending notification signature first recovers the same request; two restarts, dual instances, late responses, or snapshot rollbacks cannot bypass this mutual exclusion. A normal termination only produces one of the three existing results, and at most one H’s final result.

Logical Interface `VerifyDecisionRecoveryEvidence` Unifies the verification process for actual delivery rounds: Final Result Body Authentication `decisionRecoveryRound` and `actualRecoveryNotice`; When round=0, Notice must be absent, and the decision is made based on the original Selection window; when round>0, it must be bound to the exact SignedRecoveryNotice used in the final actual use. All network/H/Parent Identity/Auction/Selection/Profile/freeze parameters, original H Validator authorization, current round and specification time relationships must be verified, and `T_cons >= actualRecoveryNotice.WindowStart` must be checked; before WindowStart, only preparation/verification is possible, and the round result cannot be sealed. NO_REVEAL also requires T_cons not to occur earlier than the actual RevealDeadline of the round (take original Selection for round=0, take actual Notice for round>0), equal signs and receipt deadline closing conditions are verified according to the freeze history boundary; Jail cannot be initiated prematurely. NO_REVEAL still calculates Jail once using the final T_cons and the original freeze JailDuration; NORMAL uses the original T_exec and the complete candidate execution results.

Replay DA and full ZK only require the inclusion of this final Notice or its certified recoverable reference; they do not need to include all notifications, ACKs, WALs, or fault records from failed recovery rounds. The number of rounds does not imply unbounded growth in single H proofs. Full proofing, authentication, final authorization, and deterministic state transitions do not prove the actual UTC, that the shutdown actually occurred, that the real network has not received the receipt, physical persistence, or the existence of hidden higher recovery rounds. Monotonic signing and isolation of old rounds are verified by SafeSigner and actual running fault evidence; real conflicts still stop according to the original rules.

#### 2.9.5 Active stop, upgrade, and recovery to LIVE

The planned shutdown follows the `LIVE → QUIESCING → STOPPED → RECOVERING → LIVE` procedure. WHEN QUIESCING, stop creating new Open, candidate/Bid, or other new production tasks, and try to clear pending signatures, selected deliveries, and joint installations. If this cannot be done, stop the process after fully saving the parent state, candidates, current round/notification/receipt facts, all signing intentions, and installation progress, without requiring the shutdown mechanism to produce a result or cancel the Selection. WHEN STOPPED, no signing will be initiated. WHEN RECOVERING, first follow §8.1.4 to restore the original responsibilities and necessary services. If the current authorization window (including round=0) is still usable, the original candidate delivery/judgment can continue in a restricted recovery state, without requiring a new Notice to be signed or entering LIVE first. After completing the original result or restoring the current valid authorization window, return to LIVE based on network readiness conditions. If the process exits abnormally, directly proceed with the same recovery process.

Before upgrading, pending responsibilities can be durably retained and paused; the program switch must fully preserve the precise input of pending responsibilities, the Signer format, and recovery capabilities. After upgrading, the program first restores and completes pending responsibilities according to the original rules before creating new subsequent responsibilities, with no requirement to clear all responsibilities prior to the upgrade; binary rollbacks must not affect Signer responsibilities, RecoveryRound, or submitted statuses. Programs that cannot restore precise pending responsibilities or do not meet current protocol capabilities are prohibited from entering the production signing path. Node downtime, which is not role rotation, on-chain governance, or bridge suspension, does not alter the permissions and fund handling specified in §5.

---

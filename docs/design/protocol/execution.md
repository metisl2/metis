# Execution, System Calls, and Fees

[Native Protocol Specification](README.md) / [Design Audit Index](../README.md)

Verify the pre-execution and replay according to the NORMAL dependency order. Note that the check fees are derived from the parent state, and the EndBlock request is consumed only once.

Implementation entries: [execution/candidate.go](../../../execution/candidate.go) / [execution/fees.go](../../../execution/fees.go) / [node/replay.go](../../../node/replay.go) / [crates/execution-stf](../../../crates/execution-stf). Development evidence: [M2 Consensus Conversion and Node Installation](../../plans/m2.md#consensus-conversion-and-node-installation) / [M4 Cost Reconciliation and Operating Funds](../../plans/m4.md#cost-reconciliation-and-operating-funds) / [M5 Block End MPT and Interval Witness](../../plans/m5.md#end-of-block-mpt-and-range-witness).

## 3. Executable semantics, EVM compatibility, and deterministic input closures

### 3.1 Two Synchronization State Transitions in NORMAL

#### Execution resource limits

Authenticate the parent execution header by hash and its state root against the same common head as the native configuration. Let G be that header's GasLimit and T the parent target. Reject unless `30_000_000 <= G <= T <= 2^63-1` and the [other limits](governance.md#execution-parameter-updates) are valid. The unique next NORMAL uses `G + min(T - G, floor(G / 1024) - 1)`. Base Fee derives from the unmodified parent. A CL-only decision keeps the last execution header. The current NORMAL always uses the prior policy, even if it accepts a new target.

The candidate SSZ includes two four-byte offsets (eight fixed bytes), four bytes per transaction offset, raw envelopes and 74 bytes per reveal commitment. Static limits are 65,536 transactions, 1 MiB per transaction, 16 commitments and 8 MiB overall. The parent may impose lower count and byte limits. Independently cap the assembled block at 8 MiB of canonical RLP, including the Header, transaction list, empty ommers and withdrawals. Legacy transactions are lists and typed envelopes are RLP strings. BAL, receipts, requests and sidecars are separate. Validate BAL and both Amsterdam gas dimensions using the derived limit. Reject transactions declaring more than 4,294,967,295 total gas. Before each transaction, the remaining execution budget must cover the lesser of its declared gas and 16,777,216, and the remaining state budget must cover its full declared gas. Reserving the sum of all declared gas during candidate selection is a local policy.

On Metis, `block.prevrandao` is always zero. It provides no entropy. Hashing this constant cannot add entropy. Do not use it for randomness or Merge detection. Check any nonzero branch when porting contracts. Keep post-Merge rules active, with zero difficulty and an explicit zero randomness word. Ethereum L1 headers retain their authenticated values.

For COINBASE, address warming, priority fees and settled Reveal Tips, use the winning Sequencer’s RewardBeneficiary for an auction and the Validator’s reward beneficiary for a Validator build. Resolve both from the authenticated parent of the frozen BuildContext. A Sequencer Owner may change its beneficiary through ConfigurePayout. A consensus-only outcome leaves the last execution header intact.

NORMAL is the CL + EL conversion for the same candidate. The common Head advances after verifying production eligibility, the winning Selection for an auction, the full transition and required signatures, and installing both layers together. The following logical interface defines data ownership and phase boundaries, without fixing the Go API, field width, or serialization format.

| Object | Producer / Freezing Time | Must include or bind | Clearly not included |
| --- | --- | --- | --- |
| Parent context | Before production at H | Authenticated parent CL/EL, active roles, beneficiaries, native parameters and MinBond | Rules specific to the next Attempt |
| BuildContext | Validator, before building or opening an auction | ValidatorKeyID, NetworkInstanceID, ProtocolVersion, parent Head, height, T_open, T_exec, pacing, PublicationPlan commitment and MaxCandidateBytes | Attempt, auction deadlines, candidate, Bid, Selection or Result signature |
| Signed Open | Validator, auction only | BuildContext, Attempt, Bid and Selection deadlines, RevealWindow and Open signature | Current Bid, Result |
| CandidateInput | Producer, bound by the production payload | Original ordered transactions and KeyReveal commitments | Current Bid signature, Selection or BidSet, T_cons |
| ExecutionResult | Pre-execution/Independent replay | EVM block/Header/Hash, StateRoot, transaction/Receipt/Withdrawal/requests commitments and actual system results | Current consensus result ID/Signature, Posterior T_cons |
| ConsensusDraft | Same isolation pre-execution | Successor CL service status, common height conversion, candidate Bid/Reward, payment/request/funds, L1Anchor result publication, recovery materials | Formal winner ruling, current result signature, formal installed state |
| SignedBid | Sequencer | Original candidate input commitments and real ExecutionBlockHash, quotes, identity, public L1PublicationPlan, and applicable historical context | Subsequent Selection, T_cons |
| Selection / Reveal | Validator / Selected Sequencer | Unique winner from a single pass over the highest valid amount per Sequencer, frozen beneficiary identity, original hard deadline; Reveal provides the original specification input for the selected commitment | New quote/trade/payee after Selection, or new Plan |
| RecoveryNotice | Original H Freeze Validator, sealed according to §2.9 durability requirements | Same H/Parent Identity/Auction/Selection and its original Open, monotonic rounds, signing time, window, and freeze/restore parameters | New Attempt/Winner/Candidate execution input, own ID/Signature or future results |
| VerifiedResponsibility / VerifiedTransition | Validator or independent verifier | For auctions, use the current authenticated delivery authorization. Historical auctions use the signed window start, original Selection and attributable evidence. A Validator build requires an empty eligible set and a complete NORMAL transition. | No new production decision during replay |
| UnsignedConsensusResult / SignedBlock | Validator with Rights | Determine T_cons, native root and execution anchor. Bind the verified source and its payload. Only auctions include a decision window. Seal the header after checking the signing journal. | Additional auction authority for a Validator build |

The temporary joint output `CandidateTransition = (ExecutionResult, ConsensusDraft, recoverableInputs)` has no economic effect until installation.

```text
parentContext = AuthenticateParent(parentCL, parentEL)
T_exec = max(checkedAdd(parentEL.Time, 1), T_open)
rules = schedule.RequireVersion(T_exec)
eligible = AuthenticateAllRegisteredMembers(parentCL).EligibleAt(T_open)
if eligible.empty:
    build = FreezeBuildContext(parentContext, rules, T_open, T_exec, VerifyPublicationPlan(parent, rules, evidence))
    transition = PreExecuteNormal(parentCL, parentEL, build, candidateInput, noBid)
    return SealValidatorNormalAfterPacing(build, transition, candidateInput)
open = PrepareAttempt(parentContext, VerifyPublicationPlan(parent, rules, evidence), T_open, T_exec, rules, resources)
// Sequencer: both source verification (including independent L1 view) and
// candidate pre-execution must succeed before signing; no state is committed.
transition = PreExecuteNormal(parentCL, parentEL, open, candidateInput)
RequireBidSigningGates(open, candidateInput, transition)
bid = SignBid(open, candidateInput, transition.ExecutionResult)
// Validator: close all timely complete admission tasks and keep the highest
// valid bid per SequencerIndex. Select the winner in one pass using §2.2.
if no valid bid: CloseAttemptSafelyAndRetrySameHeight(); return
selection = Select(open, frozenBidSet)  // durable intent, valid deadline, unique responsibility
deliveryAuthorization = OriginalWindow(selection, open, rules)
// Original delivery window: round=0, notice=absent.
responsibility = ResolveSelectedResponsibility(parent, selection, deliveryAuthorization, deliveryEvidence)
switch responsibility.kind:
    NORMAL: verifiedTransition = responsibility.replayedCandidateTransition
    NO_REVEAL, INVALID_PAYLOAD:
        verifiedTransition = BuildConsensusOnlyDraft(parentCL, selection, responsibility)
    otherwise: enter §2.9/§8.1 recovery or wait/SAFETY_HALT; return
// Validator: only after the complete verified transition and pacing/clock gate.
T_cons = AssignConsensusTimeWhenReady(verifiedTransition)  // §2.7
ValidateDecisionWindow(selection, DecisionWindowStart, T_cons)
exactResult = FinalizeConsensusResult(verifiedTransition, T_cons, DecisionWindowStart)
SealResult(exactResult)  // persist exact original and signing intent
signedResult = SignSameResult(exactResult)
VerifySignedResult(signedResult, verifiedTransition)
CommitSignedResult(signedResult, verifiedTransition) -> installedHead
```

Each pre-execution uses the authenticated parent beneficiaries and simulates the entire NORMAL settlement. An auction credits the winning bid and funded fixed reward directly. A Validator build skips those credits. Both commit all execution writes in the execution hash. Discard the fork on failure or when another candidate wins.

Every strict increase before Selection requires re-execution and a new signed commitment. The price affects both the Validator balance and the available principal for a bidding-balance withdrawal. Recovery after Selection retains the committed price and input.

**Stage Isolation.** The above main process is only applicable to new results without an intention of signing. Any existing or potential signing responsibilities shall first go through the recovery entry point in §8.1, without re-running the assignment or selection process. `ResolveSelectedResponsibility`: Performs the authentication delivery process per §2.3; `VerifyReveal`: A branch for replaying the full preimage; NO_REVEAL: Does not require a fabricated full Reveal; INVALID_PAYLOAD: Must have independent and objective causal evidence. `PrepareAttempt` and `Select`: The signing rollout rules are described in §2.8/§8.1. Candidate pre-execution, independent replay, final seal, signing, and installation cannot be combined into an interface that bypasses the liability check. T_cons and the current consensus signature only belong to the final result and are not part of the candidate execution; NO_REVEAL/INVALID_PAYLOAD: Builds a CL-only draft per §2.6.1. E→M: A normal transaction with no protocol-level Admission, target scheduling, or system receipt.

### 3.2 Bid Pre-execution Closure and Prohibited Loops

| It must be determined before the Bid. | Source |
| --- | --- |
| Block Environment | H/E/Parent CL/EL, standard historical fork, GasLimit, BaseFee, frozen T_exec; parent member Coinbase and zero PREVRANDAO (§1.2) |
| Native Roles/ economies | Authenticated parent at H−1, Parent Native Configuration, MinBond, Bid/Reward Parent Pool, Treasury Pending; Registry and Source Rate are determined by the parent EL and actual transaction order |
| L1 Services and Pricing | Parent L1Anchor, Current EVM L1Origin, Parent Anchor Historical Costs Field |
| Public Release | The current L1PublicationPlan/candidate UPDATE Anchor and actual specification inputs are frozen, with independently verified and finalized facts; the auxiliary History Witness can be replaced; the candidate new Anchor only changes the subsequent CL |
| Regular Transactions | Order, original bytes, source of regular Executor transactions—MPT/IMT Proof calldata, coinbase, DA metrics and balances, standard execution inputs |
| System Operation | Parent FIFO payment, mature T_exec, independent system CALL, EndBlock request prefix, Outbox checkpoint, cross-domain actual deduction and result synchronization |

Do not allow return: current BidID/signature and its posteriori derived summary, Selection/selected set, RecoveryRound/RecoveryNotice, current BlockID/signature, posteriori T_cons, future DA release/compression/bill/actual submitter, future Accepted/new role, posteriori local time. Legitimate bid increases before Selection must be fully executed according to the new offer; T_exec for selected candidates may be delayed due to downtime, but execution and maturity are determined based on the original values, and no input can be inserted through the recovery window; real signing or final conflict will be stopped. The time range is unique according to §1.2; Coinbase is frozen to the parent RewardBeneficiary.

### 3.3 EVM Compatibility and Costs

In addition to the standard inheritance under §0.2 and the environment mapping under §1.2, there is only a clear cost difference: each ordinary transaction is calculated by multiplying the actual billing Execution Gas of the historical Fork (after processing standard refunds and applying the applicable minimum billing rules) by the block BaseFee, resulting in `BaseFeePartWei`; during this standard settlement phase, it is at the same stage as the Priority Fee settlement, with the balance without CALL operations being added to the Genesis fixed Treasury instead of being destroyed. This calculation does not use gasLimit, pre-withheld budget, or DA Gas; it is not aggregated at the end of the block, and it is not automatically extended to future standard resource fees.

During this user code execution, the unsettled BaseFee is not seen as an incoming payment in advance; subsequent transactions in the same block can utilize the Treasury balance that has been settled from previous transactions. Legal REVERT/OOG still undergo standard actual fees for settlement; unselected, illegal, or overall rollback candidates do not generate any incoming payments. This operation does not produce additional CALL, Log, or Receipt, nor does it overlap with the BeginBlock entry in the parent penalty under §3.5. The Priority Fee is still settled to the candidate coinbase according to standard procedures, without any Gwei conversion, block-end aggregation, or special allocation; when coinbase equals Treasury, both amounts are added together based on their actual values, without coverage or duplicate entries. Standard signature transactions also incur an independent DA Fee (§3.7–3.8); E→M, `executeMessage(s)`, Claim, and Vault withdrawals are all ordinary transactions, and no fake source EOA is created.

### 3.4 Execution Gas, State Operations, and System Calls

| Operation | Resources and Commitments |
| --- | --- |
| Standard EVM Transactions (including bridges, governance, and refunds) | Standard execution: Gas, Receipt, and transaction block capacity; independent DA fees |
| Metis BeginBlock L1Origin, Treasury, EndBlock Hub/Outbox, Native migration | Non-trading operations; each has its own fixed and independent Gas Limit, as well as limits for quantity/byte/status/proof; do not consume normal trading Gas, and do not generate normal Receipts or fees |
| Role EIP-4895 Payment | Standard Withdrawal semantics, parent FIFO capacity, does not consume normal transaction gas |
| Upstream standard operations have been activated. | Inherits from the fork scheduled at the actual execution time, not following the new system call rules introduced in this chain |

Each protected CALL has a fixed caller/target/selector/code, a dedicated Gas Limit, an independent system transaction scope, and can initialize and terminate access sets, transient storage, refunds, call identities, etc. It cannot simply reset the TxContext. It uses the current block environment; changing the system GasPrice to 0 does not alter the block environment. The actual state results are sent to the EVM Root and the complete ZK. When the transaction Gas is exhausted, the prefix of the specification system is still processed; it cannot be temporarily reduced. The worst combination must be tested in practice. The Generic targetGasLimit is the full Gas guarantee for layered CALLs in real ordinary transactions, independently of the source price.

### 3.5 NORMAL: Treasury Automatic Settlement

At BeginBlock, the next NORMAL credits Treasury with the full parent penalty balance before user transactions. This includes the winning prices from NO_REVEAL and INVALID_PAYLOAD and the bond penalties from INVALID_PAYLOAD. The credit executes no callback and creates no EIP-4895 withdrawal or claim.

```text
p = parent.Custody.PendingPenaltyGwei
if p > 0:
    EVM.Balance(fixedTreasury) += p * 10^9 wei
// EndBlock accounts for that credit in the same NORMAL transition.
CL.Custody.PendingPenaltyGwei = 0
```

Rollback required/unselected: stateless; retry within the same parent avoids duplicate payments. The BaseFee is a separate actual source and cannot be counted repeatedly.

**Treasury self-balance withdrawal.** The `L2Treasury` Owner can call `withdraw(recipient, amountWei)` via standard EVM, checking the direct caller, a positive Wei value, a recipient that is neither zero nor itself, and the actual balance limit; the Treasury withdrawal entry shares reentrancy protection, ensures successful real value CALLs, and generates audit events, with no payment in case of failure or outer rollback. It allows withdrawal of actually recorded BaseFee, settled fines, and externally transferred funds, even the entire pool balance; it does not wait for L1 finality, does not use EIP-4895, and does not affect pending fines, Bonds, RewardPool, bridge funds, or other Vaults. The Owner can call `fundRewardPool(amountGwei)` to send a positive `amountGwei × 10^9` Wei from the Treasury to the Hub’s Treasury-only `fundRewards()` entry. Contributions are nonrefundable. The consuming NORMAL credits the pool after the current reward decision. Overflow invalidates the candidate. Withdrawals and funding share fund protection and cannot re-enter other withdrawal entries. This entry does not allow arbitrary specification of external targets/calldata, CALL/DELEGATECALL, or direct creation of CL credits; both regular withdrawals and funding are protected by P1 implementation.

### 3.6 State transition results, failure categories, and forced replay

| Type | Processing |
| --- | --- |
| Objective, illegal, and causable | Real INVALID_PAYLOAD Evidence; Same as H Slash |
| Selected and authorized items not yet delivered for arbitration | NO_REVEAL, winning price and Jail |
| Missing requirements, local IO/timeout/panic, unclear signature responsibilities | Reject unsafe progression/waiting; no automatic Slash |
| Legal regular transaction REVERT/OOG | Actual receipt, processed normally with DA fee settlement |
| EL→CL business request fails to meet requirements | REJECTED; non-rollback transactions, no queue congestion |
| Bridge legal wait, real target failure, protocol error | Processed separately per §6.6; cannot be replaced with Receipt or API error states |

Independently replay and verify the parent CL/EL, historical rules/roles/sources/prices, original inputs, actual executions and system calls, as well as full fund and source distributions/subsequent roots. A validator cannot substitute a signature with the preimage in absence of it; specific enumeration names are not frozen.

#### Invalid transaction admission

V1 predicate 6 applies only to an attributable Auction candidate in the [predicate order](consensus.md#invalid-payload-predicate-order). Use the historical protocol version, authenticated parent CL and EL roots, execution header, rules, parent DA price and signed winning Bid. Verify the publication plan under the same History rules as NORMAL. A proposed UPDATE cannot set this height's price. Run NORMAL preparation in isolation, including parent eligibility and payments, fork actions, system calls, parent L1Origin projection and pending Treasury credit. Use the same block environment, including Coinbase, base fee, time, gas limit and BLOCKHASH ancestors.

Visit the original transaction byte strings in order. For each transaction the following checks are exhaustive and ordered for the Amsterdam profile. Stop at its first failure. Never decode a later envelope first.

1. Accept an RLP legacy list or type 1, 2 or 4. Any other explicit type, including 0 and 3, is unsupported. Reject malformed or noncanonical encodings, trailing data and out-of-range encoded fields. Enforce uint64 nonce and gas, uint256 signature scalars and typed chain ID. Type 4 also bounds fees and value to uint256 at decode.
2. Check the chain ID when protected, then recover the sender from the original signing preimage under the historical signer rules. Accept unprotected legacy signatures where allowed. Enforce gas price or fee cap, priority fee and value widths in that order. A 129–256 bit fee is representable. Do not truncate it to a host integer.
3. Meter DA under §3.7. Require the sender to cover the charge before checking the nonce. Transfer that charge to the Operations Vault in the trial.
4. Require the exact current sender nonce below `2^64−1`, total gas at most `2^32−1`, and an empty sender code or a valid delegation. Require tip ≤ cap and cap ≥ base fee. Type 4 requires a nonempty authorization list. Apply normal authorization processing, including skipping individual ineffective authorizations. Creation initcode is limited to 131,072 bytes.
5. Reserve `min(gasLimit, 2^24)` against remaining block execution gas and `gasLimit` against remaining state gas. The post-DA balance must cover `gasLimit × feeCap + value` with exact arithmetic. A product or sum above uint256 cannot be funded. Debit the effective gas purchase under the fork rules. Check intrinsic gas, calldata floor and the execution cap using the historical gas schedule.
6. Execute an admitted transaction to completion. Carry its effects into the next check, including nonce, balance, code, receipts, actual gas usage and both remaining budgets. REVERT and execution out-of-gas are admissible outcomes. Reaching the end of the list without a fault rules out predicate 6.

Before signing, independently reproduce the same first failure and disciplinary root from the collected joint Witness. Reopen the CL and EL parent, verify the frozen inputs and replay the original envelopes. Include all required reads through the failure, even read-only paths. A missing proof, account opening, code, storage or ancestor, a state read error, a failed system step, cancellation, timeout, local resource exhaustion or an unclassified error leaves the fault unproven. A generic transaction error is insufficient. A stage that fails before a state read needs no proof for that unread value.

Discard all temporary writes, fees, receipts, projections and requests. Apply only [§2.4 discipline](consensus.md) to the original parent. Preserve the execution anchor, Outbox, Published and Applied. Accumulate penalties until the next NORMAL credits Treasury once. The [machine-readable registry](../../../spec/state/execution.json) and [shared cases](../../../spec/testvectors/invalid-transaction.json) define the checked boundaries.

### 3.7 Independent DA Gas, Prices, and Billing Objects

In V1, an independent DA metric is used for access non-Blob standard transactions, without adding any signature field, transaction type, DA fee cap, or Gas dimension. The coverage includes the additional DA and L1 proof submission/verification costs, as well as necessary common fixed overheads, but does not cover off-chain proving computations.

```text
billableDaGas(tx) = normalizedDaGas(tx, meterVersion)
                 = typeFixedUnits + variableContentUnits
daGasPrice = DAGasPrice(H)                    // METIS wei / DA Gas
daFeeWei = billableDaGas * daGasPrice
totalNetworkFeeWei = standardExecutionFeeWei(tx) + daFeeWei
```

Select the DA meter at the execution header timestamp for inclusion, replay, receipts and vault accounting. The V1 meter supports legacy, EIP-2930, EIP-1559 and EIP-7702 transactions. Each pays 128 units for its envelope plus one per calldata byte. Each access-list entry adds 20 units for the address and 32 per storage key. Each authorization adds 125 units for the chain ID, address, nonce and signature. Metering counts these fields independently of their encoded scalar lengths. The stability before and after signing remains consistent, and Send Max/edit Gas do not create loops. Precise units, fields, rounding, limits, and rejection vectors are defined in the meter specification; actual compression, future Batch, or local dictionaries are not considered. The normal transaction DA is not exempted due to target address, user tags, RPC, or previous publication on L1. Non-trading system operations, consensus-specific blocks, and block-free waits do not receive user DA.

### 3.8 Balance Check, Withdrawal, Execution, and Refund

```text
requiredBalanceWei = standardRequiredBalanceWei(tx) + daFeeWei
```

The standard balance eligibility includes the value and the execution resource fees required by historical Fork/transaction types; DA true deduction is recorded in L2OperationsVault, occurring after the access check, before executing user code, and outside the range that can be rolled back by the user. The exact position relative to the standard pre- deduction is frozen by the protocol rules, ensuring both types of fee eligibility are valid. Legal transactions such as REVERT/OOG still incur DA; illegal/unselected candidates do not submit any deductions. The transaction pool/estimation/execution share the frozen context, and re-verification occurs when the price or version change; standard Receipt codes and GASPRICE remain unchanged.

### 3.9 Parent State L1 Cost Pricing, Native Parameters, and L1Anchor Updates

#### 3.9.1 Pricing Authority, Dimensions, and Source of Validation

DAGasPrice (METIS wei/DA Gas) is a derived execution input. The actual charge and the RPC receipt use this value. Every signed ResultBody and unsigned DA ReplayRecord includes the uint64 price, including zero. Verify this field against the formula below before accepting any result, even when no transactions execute. Only NORMAL can install a new EL block and charge users. Standard EVM headers, receipt encodings and transaction signatures remain unchanged. The parent L1Anchor is bound to the actual finalized Ethereum Execution Header, historical L1 Forks, and chain domains; along with the Header, it receives inputs for BaseFee and Blob fee, with BlobBaseFee derived based on the current Forks (including excess_blob_gas, etc.). It is prohibited for RPC to report Blob prices, mixing two L1 blocks, using the current L2 Fork, or interpreting history with a fixed Cancun constant. A single StateRoot does not prove the Header fee field.

#### 3.9.2 Confirmed Dual-Cost Weighting Formula

```text
Params_H = ParentConsensusState.NativeParameters.DA
Origin_H = ParentConsensusState.L1Anchor
costNumerator = (Origin_H.BlobBaseFee * Params_H.blobWeight
                 + Origin_H.BaseFee * Params_H.executionWeight) * Params_H.ethToMetisRate
rawDAGasPrice = ceil_div(costNumerator, Q * Q)
DAGasPrice(H) = min(Params_H.maxDAGasPrice, max(Params_H.minDAGasPrice, rawDAGasPrice))
```

The current version sets Q = 1,000,000. `blobWeight/Q` and `executionWeight/Q` express L1 gas per DA Gas. `ethToMetisRate/Q` expresses METIS wei per ETH wei. The L1 cost is expressed in ETH wei/ corresponding gas, with min/max indicating METIS wei/DA Gas. The implementation uses wide integer arithmetic, rounds up once at the final division and clamps the result to the configured range. The exchange rate is positive and at least one weight must be nonzero. Either weight may individually be zero. The uint64 minimum and maximum must satisfy min ≤ max. Actual batch costs, traffic, and L2 BaseFee/Priority Fee are not included in the formula.

#### 3.9.3 Native configuration acceptance, next H activation, and height freezing

Hub Owner refers to the native parameters actually consumed during the CL submission process, as certified by actual EVM queuing: DA pricing, MinBond/bidding economics, fixed rewards, discipline, principal waiting and [Family 5 execution limits](governance.md#execution-parameter-updates). The configuration group updates in atomic units based on joint constraints (such as MinBond/MaxSlash, DA weight/rate/upper and lower limits). Each parameter is checked against the complete allowed domain and joint safety constraints during Phase 6 of the CL based on sequential temporary subsequent configurations; the final valid value is used for the next H. No future height or additional protocol governance advance is allowed, and the general governance delay is implemented by the Owner themselves. The V1 schedule limits Jail and principal waiting time to 0 to 2⁶³−1 seconds during both Genesis and configuration acceptance, and any violation results in the rejection of the entire update.

```text
H = parent.H + 1
Params_H = parent.NativeParameters
// Phase 6, only NORMAL: validate complete atomic group against successor config
successor.NativeParameters = ApplyAcceptedNativeUpdatesInRequestOrder(parent.NativeParameters)
// successful joint Commit: successor configuration is effective at H+1
```

`effectiveHeight = acceptanceHeight + 1` represents a derived relationship within the protocol, not a request for unrestricted input. The acceptance of H instead of the source transaction queueing H determines its validity; this H’s frozen configuration applies to all signatures, bidding, prices, rewards, penalties, withdrawal waiting periods, economic eligibility, and valid authorization for native entities. In Phase 6, it is still necessary to review the temporary order records to verify the business prerequisites for each request, the accepted Owner handover, and the combined constraints of atomic subsequent configurations. No temporary new Owner/Key/parameters can replace the frozen permissions or economic rules of this H. An empty attempt leaves the parent unchanged. CL-only results retain configuration and apply discipline. A MinBond change affects the next Open without writing eligibility. Historical parent root, formal specification requests, and historical rules verify the actual configuration. There is no index for activating independent ordinary configurations. There is no DA signature fee cap; the estimation is not a commitment, and maxFeePerGas only applies the rate.

#### 3.9.4 Unified L1Anchor Updates

Cost input proceeds with a valid UPDATE for a unique L1Anchor (§1.6); public UPDATE is actually verified and freezes the precise candidate Anchor and specification input before Open (the auxiliary History Witness can be replaced), and the current H uses the price derived from the parent Anchor and parent parameters. A committed NORMAL publishes the new Anchor for pricing at H+1. CL-only results inherit the previous Anchor. INHERIT allows unlimited continuation, without requiring the latest finalized Header or independent observation validity period; repeated same Header/rollback cannot be used as an UPDATE, and conflicts with the same high and different Hash or true finality are handled according to §1.6. The use of the parent authentication cost field for new materials is required. Historical Forks and the true fields of Header must be certified by T17F; the signature clock does not independently prove historical UTC.

#### 3.9.5 L1 Price Inheritance and Independent Fixed Rewards

```text
fixedRewardGwei(H) = source == Auction && result == NORMAL
                    && parent.RewardPoolGwei >= configuredFixedRewardGwei(H)
                    ? configuredFixedRewardGwei(H) : 0
```

Reprice with the inherited L1 input and current parameters when no new anchor is supplied. Only an auction NORMAL can pay a fixed reward from the parent pool. A shortfall pays zero and creates no debt. Anchor updates earn no separate payment.

### 3.10 Cost-based approach, system operations, and operational responsibilities

The cost report is independent of pricing: actual expenses and reasonable costs are separated, including recording window, closed/unclosed, exchange direction/accuracy, two types of METIS operational revenues, and actual DA Gas charges. Reasonable costs include newly added DA under review, necessary L1 proof submission/verification and common fixed costs, normal bounded retry; excess priority fee, invalid proof, avoidable resending/batching does not auto-transfer. Off-chain proving costs do not auto-enter into DA reasonable costs or on-chain pricing; reuse of original text paragraphs does not count towards the charge denominator, zero units cannot be estimated, and closed costs are not treated as zero. E→M source ETH service fees enter L1OperationsVault at send time. Delivery senders pay their Metis execution and DA fees. The L1 operator actually bears the ETH costs, while the OperationsVault Owner manages the shared DA and M→E balance. Governance can provide additional budgets, without automatic cross-chain fee allocation or exchange, and no guarantee of balance across different ranges.

### 3.11 Minimum behavior interface of the fee module

| Logical Responsibilities | Input → Output |
| --- | --- |
| DeriveDAPrice | Parent L1Anchor's historical cost field/Fork + H parameter/algorithm version → frozen price and source |
| MeterDA | Standardize transaction content, measurement version → billableDaGas |
| ValidateAndChargeFees | Standard Input/DA Context → Balance Eligibility, Actual Charges, and Execution Results |
| AcceptDAParameters / ParamsAtH | Hub manages real queue access permissions, request/atomic configuration groups/consumption sequence numbers → sequential subsequent configuration; the current H refers to the parent configuration |
| EvaluateFixedReward | Production source, result kind, parent pool and configured fixed reward → reward in Gwei |
| ReportCost | Expense receipts/Actual charges/Exchange rates → Operational report, no price adjustment permissions |
| Vault.withdraw / availableBalance | current OperationsVault Owner, actual balance/recipient/amountWei → regular actual withdrawal or query (§4.9) |
| Dispatcher.executeMessages / refundAsset | §6.5/6.8 Solidity Proofs, Operations/Expenses, Historical Owner → Atomic Final State or Debt Collection/Mint |

DA pricing only consumes the historical cost field of verified parent L1Anchor; `VerifyL1PublicationPlan` and `VerifyL1AnchorUpdate` belong to the source module, and the main interface definitions can be found in §1.6.7.

### 3.12 EIP-7685 EndBlock request and EL→CL consumption

#### 3.12.1 Channels, Sources, and Request Families

Only formal path: Real source EVM business → NORMAL EndBlock system call → specification request_data → EIP-7685 executionRequests/requests_hash → CL sequential consumption → Real data migration/result synchronization → Joint root sealing. Non-NORMAL paths are not executed. Two types of Metis requests:

| Type | Actual output |
| --- | --- |
| Hub Order Set | Validator appointment, membership and ownership, two principal types, Treasury funding and governance | Ordered prefix of at most 16 |
| Outbox checkpoint | Fix the pair of `currentEpochRoot/globalCount`, independent request family, does not occupy Hub sequence number. |

The Hub assigns `globalRequestSequence` and exports a bounded FIFO prefix. Each [typed submission](../contracts/system.md#411-typed-request-entry) emits `RequestQueued` with the sequence, caller and kind. Members pay for their own top-ups. Only the Treasury contributes to the reward pool. Creation locks Bond and Tip separately under one sequence and refund address. Each payable key submission locks its Tip in Escrow and pays the fixed DA fee to the OperationsVault. A failed lock or payment rolls back the sequence, member slot, payments, logs and any creation authorization consumed by the call. The `requestId` is derived from the chain domain/Hub’s historical identity/global sequence number, excluding the current unknown BlockHash or signature. Each authentication entry includes necessary fields such as the original enqueue timestamp, stable Hub instance identity, original specification bytes, `opKind`, genuine caller, applicable entity/beneficiary identity/recipient/amount, complete configuration set, or nomination request sequence number. Management requests are directly authenticated by the actual Hub entry point for the Owner; topup requests are simultaneously authenticated by the actual source enqueueing H (using the SLOTNUM of the genuine execution environment, without accepting self-reported values from callers); CL verifies the genuine inspected output and historical entry semantics as well as sequential business constraints, without re-authenticating by the Hub Owner at the time of consumption. Entity self-management and principal requests are authenticated based on §5.2’s identity freezing and temporary status checks. Parameters must not fabricate payment fields; Events must not replace actual call outputs. Top-level type sorting does not alter the business order within the Hub.

#### 3.12.2 System Calls and Bounded Output

For a configured bridge call `executionCheckpoint()` (0x2265bd78) on every NORMAL. Require exactly 96 bytes. Before the first Metis route is enabled all bytes are zero and the request is absent. From first enablement onward emit 0x71 followed by S, root and a uint64 count in ABI words even when paused or unchanged. At zero count the root is zero. CL-only inherits the complete checkpoint. Reject disappearance, duplicate request, wrong identity, decreasing count or different root at equal count.

```text
SYSTEM_ADDRESS = 0xfffffffffffffffffffffffffffffffffffffffe
CALLER = SYSTEM_ADDRESS
ORIGIN = SYSTEM_ADDRESS
CALLVALUE = 0
GASPRICE = 0
```

The protected queue/result synchronization entry checks directly against msg.sender and a zero value, eliminating the need for tx.origin. The target, CodeHash, selector, order, independent Gas, state, quantity, bytes, and proof limit are fixed by the protocol rules. The user's business identity retains the original applicant/settler/recipient. Ordinary transactions, Generic/Proxy, and RPC simulations cannot grant privileges; native balance operations such as SubBalance/AddBalance do not treat the caller as a funding address. BeginBlock L1Origin is also protected, but does not enter the request batch.

The maximum consecutive prefix allowed per export by the Hub, with a residual queue; the configuration must accommodate at least the maximum single-item capacity, and continuous NORMAL operation requires progress. No truncation, arbitrary subset, or rearrangement is permitted. With Outbox enabled, it outputs the actual root/count of currently active instances for each NORMAL cycle, even when paused or with no new leaves; new values are still output even if the same block is sent first and then paused. The identity of checkpoint instances is authenticated using the corresponding Open’s protocol version and the actual contract identity, without adding additional output tuple fields. If an instance is upgraded or replaced as part of an inspection, the last root/count of the old instance remains provably consistent with historical archived roots; the new instance has an independent count and does not involve cross-instance comparison for monotonicity. CL does not append leaf by leaf; sealed Epochs are verified separately per §6.10. The first output originates from Genesis or a legally activated true starting point; N/A when not activated. Consensus-specific blocks inherit existing values.

System failure, missing required contracts, error/limit-exceeded output, duplicate locations/consumed IDs, or missing prefixes/disordered sequences are considered protocol errors (liability per §3.6); local certificate absence does not result in automatic penalties. Legally formatted sources with unmet business requirements are marked as REJECTED, occupying slots and terminating the process; subsequent rejections occur after competing claims. Rejections do not revoke source transactions or actual transaction fees; no arbitrary business branches are discarded in the Outbox.

#### 3.12.3 The fixed dependency order for NORMAL

This is the unique business timing shared by Sequencer pre-execution, Validator/Full Node replay, storage coordinator, and the complete ZK. All inputs that affect the execution hash are frozen before the Bid; the candidate state is isolated from the submitted parent state.

| Stage | Call/Convert | Output and Boundaries |
| --- | --- | --- |
| 1. Freeze | Deriving from the parent state: native parameters, native identity and beneficiary addresses, parent L1Anchor, DAGasPrice, parent RewardPool, Bid, parent FIFO maximum payment prefix; frozen T_exec, candidate transactions, parent member Coinbase, zero mixHash, public L1PublicationPlan | The execution environment follows §1.2; the new Anchor of the current L1PublicationPlan only follows CL; it is derived and applies a common height transformation in an isolated CL, with the parent state remaining unchanged |
| 2. BeginBlock + Tx | Apply due EL hard-fork transitions (§5.6.2) and standard pre-block processing. Settle parent penalties into Treasury, apply the parent L1Origin when it changes and authenticate the fixed Escrow runtime before user transactions. Execute transactions and deduct their DA fees, with each BaseFeePart credited to Treasury (§3.3). | Transactions see the parent source projection and the frozen ordinary transaction DA price. Subsequent transactions can see previous BaseFee credits. E→M MPT/IMT applies only to ordinary transactions. System resources are accounted for independently. |
| 3. Withdrawals | In the standard payment phase, Phase 1 parent FIFO prefix, actual EIP-4895, with corresponding CL unpaid principal and custody | New reservations cannot pay in the same block. |
| 4. EndBlock export | Export the Hub prefix, applicable Outbox checkpoint and the candidate’s ordered KeyReveal list | Get real EIP-7685 data/commitment; does not consume transaction gas |
| 5. Economics + maturity | Debit B from bidding principal and R from the parent pool. Mature up to 16 parent heap entries. | Withdrawals reserved later in this block see the reduced principal. |
| 6. Consume | Expire due parent pending requests by sequence, activate authenticated reveals, then consume the new Hub prefix in sequence and authenticate the Outbox checkpoint | Apply group 2 after the final membership is known. New zero-delay reservations enter the next payment prefix in request order. |
| 7. SyncFunds | Credit both frozen beneficiaries, resolve deposits and key fees, synchronize the final identity changes. | All writes enter the post-transaction BAL at N+1. An error discards the candidate. |
| 8. Publish + FinalizeCandidate | Release verified L1Anchor UPDATE/INHERIT; verify the registered list and next parameters, sequential subsequent native configuration, and actual funds; verify that EL L1Origin equals the parent Anchor projection; lock down CL/EL, Withdrawal/requests_hash/execution hash | L1Origin is only written under the BeginBlock condition; the new Anchor uses the earliest NORMAL application; all rollbacks are applied for candidates that have not been submitted. |

```text
// Logical Pseudocode: No specification for Go API or additional state authority
ctx = FreezeInputs(parent, open, sequencerIndex, candidateInput)
workCL, workEL = ForkCandidate(parentCL, parentEL)
VerifyRegisteredSetAndWinner(parentCL, open, sequencerIndex)
ApplyDueELUpgradesInOrder(workEL, authenticatedParentExecution, ctx) // §5.6.2
ApplyInOrder(workEL, schedule.UpgradesBetween(parentEL.Time, open.ExecutionTime))
StandardPreBlock(workEL, rules)
SettleAllParentPenalties(workCL, workEL)
ApplyParentL1OriginIfChanged(workEL, ProjectL1Origin(ctx.parentL1Anchor))
AuthenticateEscrowRuntime(workEL, rules)
ExecuteStandardTransactionsWithDA(workEL, ctx.txs, ctx.daFeeContext) // per-tx BaseFee settlement: §3.3
PayParentFIFOUsingEIP4895(workCL, workEL, ctx.frozenPayments)
requests = EncodeExecutionRequests(ExportHubAndOutbox(workEL, ctx.systemBudgets), candidateInput.keyReveals)
SimulateCandidateBidAndFixedReward(workCL, ctx.candidateEconomics) // §3.1
EnqueueMatureParentPrincipal(workCL, ctx.parentHeap, ctx.T_exec, ctx.maturityBudget)
expired = ExpireDueParentKeyRequests(workCL, ctx.derivedHeight)
results = ResolveParentKeyRevealsThenConsumeHubPrefix(workCL, requests, ctx, expired)
CreditFrozenBeneficiaries(workEL, ctx.candidateEconomics)
ResolveDepositsAndDebitAcceptedPrincipal(workEL, results.deposits, ctx)
ApplyOrderedKeyRevealFeeResolutions(workEL, results.keyRevealFees, ctx)
SyncChangedSequencerIdentities(workEL, results.identities, ctx)
PublishOrInheritL1Anchor(workCL, ctx.verifiedPublicationPlan)
VerifySuccessorNativeConfigAndFunds(workCL, ctx, results)
VerifyAppliedOriginEqualsParentProjection(workEL, ctx.parentL1Anchor)
return CandidateTransition(ExecutionResult(workEL, requests),
                           ConsensusDraft(workCL), recoverableInputs)
```

In the pseudo-code standard block, the operations at the end and the calculations for Header/Receipt/Withdrawal/requests_hash are frozen at the exact relative position based on the actual fork; the enabled standard operations must not be omitted or rearranged. Upstream conflicts with the eight-stage process must be resolved in the protocol rules and after performing differential testing before activation. T_cons only assigns values at the final consensus seal stage, and does not return to the above pseudo-code; NO_REVEAL/INVALID_PAYLOAD uses the independent allowed CL conversion, so this entry is not executed.

The `FinalizeCandidate` step only generates replayable `CandidateTransition` objects and does not constitute an intent to finalize the result; the final `FinalizeConsensusResult`, `SealResult`, and Sign operations are executed only after responsible verification and PBTS timing are completed (§3.1, §8.1).

#### 3.12.4 Encoding, Header Commitments, and Cross-layer Delivery

Family `0x70` carries the exported Hub prefix, `0x71` the enabled Outbox checkpoint and `0x72` the fixed-element SSZ list of KeyReveal commitments in winning-candidate order. Each element is 74 bytes. Omit empty families and hash the remaining families in ascending type order according to EIP-7685. [KeyReveal encoding](../../../spec/state/key-reveal.json) The new type in Metis does not conflict with Ethereum standard values; the Ethereum Validator service is not enabled automatically, and end-to-end processing must be defined independently via the protocol rules. Unknown/ inactive types are rejected. The actual enabled standard output shares a unique commitment with Metis, but does not occupy a Hub sequence number or budget. The checkpoint remains non-empty output.

The Genesis manifest initializes the fixed Wei price in RequestHub through `KeyRevealDAFeeWei`. The Hub Owner can update it by EVM transaction. Each payable submission uses the price installed at its execution position and pays that amount through the Hub to the fixed OperationsVault. The ordinary transaction DA price still derives from the authenticated parent parameters and L1 anchor.

CL produces up to 80 fee actions. The 64 parent slots can each produce one terminal action, and each of the 16 Hub prefix items can produce one action. Preserve CL transition order, including Admit followed by RefundTip for the same sequence when a later successful ownership acceptance or Exit automatically cancels the pending rotation in the same prefix. The authenticated Escrow runtime returns one uint256. Settle returns the actual Tip payout. Every other action returns zero. EL checks the output length, action and gross backing, and applies checked balance updates for distinct Escrow and Coinbase addresses. An aliased payout extinguishes the liability with zero net balance change. Balance changes join the block access list and Witness. Reject and RefundTip grant Tip pull refunds to the address fixed at enqueue. The submission fee stays in the OperationsVault. A legal Reveal settles the Tip even when activation fails a business rule. Consensus-only transitions inherit EL. [Fee actions and selectors](../../../spec/state/key-reveal.json)


```text
Actual execution result: Metis request_data
    == EIP-7685 The Metis request_data bound to the commitment
    == CL Actual Consumption Bytes
```

Verify the complete list (not just a subset of Metis); Event/self-reported Hash does not prove the true source. Engine API executionRequests is reusable, but the standard getPayload/newPayload cannot replace the joint processing of this chain. requests_hash and Outbox historical sealed root are not the same proof.

#### 3.12.5 Consumption, Rollbacks, and Recoverability

Commonly used terms: Hub queue authentication, actual queue entry, original content, consumption results, subsequent native configurations, nominations, benefit accounts, funds, cumulative total, this H L1Anchor, parent L1Origin projection, actual EL Registry, Owner, source rate, bridge transaction final state, benefits, Claims, refunds, Treasury and OperationsVault, Outbox, subsequent CL/EL root. Rejected queue entries with no consumption, actual deductions not recorded, paid but not deducted, accepted and refunded, duplicate queue entries/payments, candidate half-submission. Replay DA can reconstruct intermediate data without repeated publication; it must allow independent replay of all true sources and results.

### 3.13 L1Origin System Contract and Historical Status Root Query

#### 3.13.1 Location, Authentication, and Identity Management

Unique protected EVM general L1 historical state source: Predeploy, no verification of specific business contracts or individual bridge messages, no fees/consumption/refund operations. `ProjectL1Origin(anchor)` logical output, `(blockNumber,timestamp,blockHash,stateRoot)` and necessary network/authentication version original files; Beacon and fee fields of CL Anchor are verified by CL/historical rules, not stored repeatedly in EL. latest and historical Getter reference refer to the same record; no independent Bridge Root Oracle or bridge-specific fields. ABI name is pending freeze.

#### 3.13.2 Parent source application, current publication, and visibility within blocks

```text
ParentPublished(H) = parentCL.L1Anchor
AppliedInExecution(H) = ProjectL1Origin(ParentPublished(H)) // NORMAL
PublishedInConsensus(H) = UpdateOrInherit(ParentPublished(H), plan(H))
if EVM.L1Origin.latest != AppliedInExecution(H):
    SystemSetL1Origin(AppliedInExecution(H)) // once, BeginBlock
else:
    // zero setter, zero history change
```

Compare the complete projection identity and version, not just Number/StateRoot; first verify that the old image is a legitimate historical projection. The newly released version and the parent projection use the same legitimate NORMAL atomic commit but may differ by one stage.

| Parent CL / EL | Current L1 Publication Plan | User transactions and post-state | Subsequent CL |
| --- | --- | --- | --- |
| A1 / P(A0) | UPDATE A2 | Write P(A1), Read P(A1) | A2 |
| A1 / P(A0) | INHERIT | Write P(A1), Read P(A1) | A1 |
| A1 / P(A1) | UPDATE A2 | No, read P(A1) | A2 |
| A1 / P(A1) | INHERIT | No, read P(A1) | A1 |
| Results for Consensus Use | Do not publish | Do not write or output EVM blocks | Inherit parent Anchor |

A represents a complete L1Anchor, and P is its general projection. After any number of dedicated consensus blocks, the next NORMAL still applies the actual parent source. The current CL Published is separate from EL Applied RPC; no new writable CL application cursor is added. The current candidate Anchor cannot serve as an EVM input for this block. EL business permissions and rates are determined by the actual normal transaction status (§5.1, §5.3, §6.8).

#### 3.13.3 Latest Anchors and Bounded History

Selected ring: Up to `K_origin` **applied** complete records (including latest), independent of Outbox K, P/N, and wall clocks. It stores the latest pointer/sequence/valid count and identity verification metadata, but does not store a second complete latest. Only when a new projection of the parent Anchor is applied, the atomic coverage position/propagation pointer/range/old invalid records are handled; no calls, no SSTORE, and no movement occur during matching. The identity of complete records is determined by the `OriginIdentity = Keccak256(abi.encode(DOMAIN_L1_ORIGIN, ethereumNetworkIdentity, authenticationVersion, blockNumber, blockHash, stateRoot, timestamp))` index and recalculation slots, distinguishing different authentication versions on the same block; coverage only deletes the index that still points to the evicted complete identity and position, without accidentally removing a still valid new position. Unknown, evicted, domain/authentication version/Number/Hash errors result in a clear failure or found=false, and no latest/zero root is restored. Historical data only includes applied records, and no fixed number of days is guaranteed; evicted records do not provide general historical Anchor recovery. For the proof path of bridge historical messages, see §6.10.3.

#### 3.13.4 System Permissions, Initialization, and Failures

Fixed SYSTEM_ADDRESS sets a direct zero value, with independent system transactions and dedicated Gas Limit; Code, target, ABI, resources, and historical algorithms are defined by the protocol version. Only the complete parent Anchor projection is required; no external callbacks, Outbox Append, payments, or requests are allowed. If the contract, code, deterministic revert, or limit exceeds the allowed range, the candidate cannot be submitted legally; local failures follow §3.6. Genesis initializes the actual initial Anchor projection and pointers; upgrade authentication uses the old or new layout/retained scope. If there is no initial trusted source, the applicable feature cannot be started; a correct parent projection must be present before the first NORMAL transaction.

#### 3.13.5 dApp State Proof and Boundaries

Read the authenticated L1 ExecutionStateRoot → EIP-1186 AccountProof → StorageRoot → specified StorageProof; the dApp must impose its own constraints on the network/address/historical code/agent/layout, available anchors/quality, permissions, and anti-replay measures. StateRoot is not a Receipt/Event/any eth_call proof. For the first root authentication of the Bridge, a complete historical Account/Storage MPT and identity verification must be performed, followed by the IMT verification; the authenticated, immutable RootIdentity can be reused according to §6.10. The L1 Anchor is finalized, which is different from the L2 Accepted-finalized that carries it.

---

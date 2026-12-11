# Stake, Rewards, and Cross-Domain Funds

[Native Protocol Specification](README.md) / [Design Audit Index](../README.md)

Track the principal, rewards, and payment queues, and verify the actual fund changes and effective heights on both sides.

Development entry: [state/ledger.go](../../../state/ledger.go) / [state/reward.go](../../../state/reward.go) / [execution/vaults.go](../../../execution/vaults.go). Development evidence: [M3 Consensus and Review of the Origin Economy Entry](../../plans/m3.md#consensus-and-re-evaluation-of-natural-economic-entries).

## 4. Consensus State, Bonds, Rewards, and Cross-domain Funds

This module is the sole migration contract between CL funds and the actual balance of EL. Fund applications, business processing, entitlement reservations, maturity, actual queuing, and actual payments must be recorded separately; facts occurring at different stages cannot be combined into a single "successful" status.

### 4.1 Unique Financial Authority and Accounting Dimension

#### 4.1.1 Asset Ownership and Unit

| Equity / Capital | Authoritative | Unit |
| --- | --- | --- |
| ActiveBond, Unpaid PendingBond, RewardPool, SequencerReward, ValidatorBid, PendingTreasuryPenalty | CL SMT | Integer Gwei |
| Native account, execution fees, Treasury, DepositEscrow, L2NativeReserve | EL Actual Balance | METIS Wei |
| DA fee and M→E source service fee | Independent DAFeeVault, BridgeFeeVault Actual Balances | METIS Wei |
| E→M Source Service Fee Reserve | L1 Bridge ETH Escrow Revenue Share Allocation | ETH Wei |
| E→M Executor Historical Returns, Specialized Mint | EL L2FeeLedger, L2ETH | ETH Wei / 18 decimals smallest unit |

`1 Gwei = 10^9 wei`. The principal and role rewards are strictly fixed at Gwei, without truncation of Wei fractional amounts. Standard trading Priority Fee, DA/M→E operational funds, and E→M ETH rewards are not included in the role Gwei FIFO.

#### 4.1.2 Rights, Reserves, and Paid Amounts

Entitlement refers to actual assets or claims, while Reservation only freezes or classifies the original equity. Settlement, however, represents actual payments. PendingBond is removed from ActiveBond upon acceptance, without counting as additional principal; the unpaid principal that has reached maturity and is in FIFO is considered part of the same ReservedUnpaidBondPrincipal. Escrow remains an EVM balance whether accepted or rejected, and only upon acceptance and actual deduction does it count as CL.

#### 4.1.3 Exact Conservation

```text
ConsensusCustodyGwei = RewardPoolAvailable
    + SUM(SequencerActiveBond)
    + SUM(ReservedUnpaidBondPrincipal)
    + SUM(SequencerRewardClaimable)
    + SUM(ValidatorBidClaimable)
    + PendingTreasuryPenalty
    + OTHER_EXPLICITLY_AUTHORIZED_CONSENSUS_ENTITLEMENTS

EVMOwnedNativeWei + 10^9 * ConsensusCustodyGwei
    = GenesisOrMigratedNativeSupplyWei + VerifiedNativeSupplyDeltaWei
VerifiedNativeSupplyDeltaWei
    = VerifiedBridgeNativeSupplyDeltaWei - VerifiedEVMNativeBurnWei
```

The cumulative changes in supply are calculated starting from the same authentication boundary, with each block connected to its parent cumulative total. The native METIS bridge in V1 only performs Reserve Lock/Release operations, and `VerifiedBridgeNativeSupplyDeltaWei` remains zero. The transfer of Reserve balance is not considered an issuance; L2ETH/ERC20 indicates that asset minting does not count towards this category. This parameter can only be modified after explicit native minting rules are defined through separate verification and version-based activation; it cannot be implicitly enabled by existing bridges/adapters or general governance mechanisms. EVM burn refers to the actual destruction submitted during historical forks, not based on net balance or number of operations, and represents non-negative Wei cumulative total. The special blocks for consensus remain unchanged. BaseFee entering the Treasury, zero-address transfers (when the balance is still in the same state), normal transfers, Deposit, Withdrawal, Vault, and refunds are not automatically treated as burn. Each item has independent authentication, and no overstatement can be made based on differences.

Certification cumulative includes proof of synchronization with subsequent detail adjustments in the same SMT incremental maintenance, Genesis/upgrade full reconciliation. Cumulative does not represent another payment authority. Historical claimable amounts include unpaid reservations, which are not added repeatedly. E→M ETH Claim/Mint refers to asset issuance supported by L1 ETH, not METIS issuance. It cannot be repeated as L1 FeeClaim. Legacy initial Custody corresponds to the actual EVM balance in Genesis after deducting the target amount, and old bridge funds cannot be misappropriated (§11). This section covers the native supply of L2 certification; METIS asset bridges must also independently meet the requirements of L1 support (§6.1.2), the right to issue Reserve externally, and the relationship between outstanding principal repayments.

### 4.2 Bond, Bidding Eligibility, and Withdrawal

#### 4.2.1 Competitive Assets and Liability Cap

```text
MinBondGwei >= MaxSlashLiabilityOfOneSelectedHeightGwei
AvailableBidGwei = max(0, ActiveBondGwei - MinBondGwei)
0 < WinningBidGwei <= min(MaxBidGwei, AvailableBidGwei)
```

H is processed before MinBond and parent Bond are processed by Bid; no new deposits or rewards are applied to this H. If there is a MinBond but no positive excess, Bid is not required, and automatic exit is not necessary. Only the current pending height can temporarily freeze its liability; the settled height is fully settled without future penalty. Once the principal is settled, it leaves ActiveBond, and further bidding, withdrawals, or penalty for old liabilities cannot occur.

#### 4.2.2 Irreversible Exit

| Conditions | Convert |
| --- | --- |
| The new identity has never been BondQualified, and the Bond compliance has not met requirements. | Can be topped up according to legal requirements |
| Legal Voluntary Exit | Whether BondQualified or not, proceed to EXITING |
| EverBondQualified is true, Slash/Principal withdrawal approved/Effective MinBond increase results in insufficiency | Immediate and Irreversible EXITING |
| EXITING, and ActiveBond=0, all unpaid, PendingBond=0 | EXITED (Not dependent on whether the historical Reward has been completed) |

Exit is not equivalent to immediate payment. If both a return of principal and a withdrawal request are applied for simultaneously, a clear withdrawal request is generated. EXITING/EXITED does not accept new deposits, and cannot be reactivated due to reduced requirements, owner/key changes, or governance recovery; SequencerIndex will never be reused. The entity owner of EXITING can still apply for the remaining unreserved principal, and historical beneficiaries can still claim their funds. When the exiting entity settles the principal through legal conversion (including the last actual payment of principal), it is immediately certified as EXITED. There is no waiting for historical earnings, nor is the entity or historical claims deleted.

#### 4.2.3 Height is active, no block waiting, and same batch operations

Per H, MinBond and the eligibility of all affected identities are derived from the parent’s current configuration; the last legally valid subsequent configuration in Phase 6 only takes effect in the next H, and intermediate invalid values neither trigger the first economic compliance nor cause exit. `EverBondQualified` is set to true when the actual effective Bond reaches the MinBond for that H, unaffected by Permission, Key, Jail, Slash price restrictions, or whether an actual Bid was made, and it never resets. Genesis initialization, common height conversions (including MinBond reductions that enable entities that never met the threshold to do so for the first time), and real create/topup and other economic state changes must verify this fact based on the effective thresholds; subsequent withdrawals in the same H cannot erase the fact that the threshold was previously met. CanBid is derived per §5.2.1. Triggered exits cannot be bypassed even in the absence of blocks; the first legally valid result is certified without creating intermediate Roots; production stops if there are no positive effective Bids accepted. CL requests are immediately evaluated for eligibility/exit based on the temporary economic state after each success and the frozen parameters for that H, not just the balance at the end of the batch; if EXITING is triggered first in the same batch, topups are rejected and refunds issued, with authorization and balance checked in reverse order based on actual sequence. Protocol height is separate from Jail T_open.

### 4.3 Winning Bid and Fixed Sequencer Reward

| Revenue | Source | Release Time/Identity |
| --- | --- | --- |
| ValidatorBidClaimable[earningBeneficiary] | Winner Real Parent Surplus Bond | NORMAL Phase 5: One click to return to base H; freeze; Validator RewardBeneficiary |
| SequencerRewardClaimable[SequencerIndex, earningBeneficiary] | Publicly disclosed real donations to RewardPool (non-inflationary) | NORMAL: Per §3.9.5, when the parent pool is fully funded, a fixed full amount in Gwei is allocated, with the RewardBeneficiary frozen for the winner |

Consensus-specific blocks, blocks without a source, unbidded items, and unsubmitted candidates do not generate revenue. No partial reward or debt is provided if the parent pool is insufficient; recharges to the same block do not receive compensation; the update with L1Anchor is completely independent. The Validator does not refresh rewards or provide additional fixed block rewards via source. Historical revenue does not change ownership due to Owner/Key/RewardBeneficiary, penalties, withdrawal, or succession. Claims are handled according to §4.6, and EVM balance is not automatically distributed.

### 4.4 At the Same Height: Slash and Treasury Equity to Be Recorded

In the case of INVALID_PAYLOAD, the current H penalty amount is transferred from ActiveBond to PendingTreasuryPenalty, while CL Custody remains unchanged. No repetition or installment payments are allowed, and historical Reward or unrelated Pending items are not involved. The first subsequent NORMAL state must follow §3.5: there is no callback, and all funds are fully transferred to the fixed Treasury, reducing Custody, without following FIFO/Claim or creating a fake validator_index.

### 4.5 Real Deposit: EVM → Consensus

#### 4.5.1 Source, Hosting, and Acceptance

```mermaid
flowchart TD
    A["Payable RequestHub transaction"] --> B["Hub assigns sequence and locks funds in DepositEscrow"]
    B --> C["NORMAL EndBlock: Continuous prefix of Hub"]
    C --> D{"CL Sequential Check"}
    D -->|ACCEPTED| E["Temporary Bond/Pool + Custody"]
    E --> F["Real SubBalance + accepted result"]
    D -->|REJECTED| G["No CL credit; the principal remains in escrow, with a registered sole refund right."]
    G --> H["Refund to the recorded address"]
```

The Hub records the actual applicant, assigns a unique sequence and forwards the positive whole-Gwei principal to DepositEscrow. Creation also locks its KeyReveal fee under the same sequence in a separate record. If a lock reverts, the source transaction restores the payment and queue state, including any consumed creation authorization. Pending deposits stay locked until resolution. A successful creation allocates the next permanent SequencerIndex. A top-up can be accepted only if its target was created before the top-up’s enqueue height and remains eligible under §5.2.1. Accepted third-party top-ups increase the entity’s bond without creating a separate claim for the payer. A rejected deposit becomes refundable to its recorded address.

A KeyReveal fee starts in PendingAdmission with both the fixed DA fee and Tip in liability. Admit pays the DA Vault and leaves the remaining Tip in PendingReveal. A legal included reveal pays the Tip to the current NORMAL Coinbase, even if the native activation rejects. Reject before admission or a beneficiary-only Validator update makes the entire fee refundable. Automatic rotation cancellation and expiry after admission make only the accumulated Tip refundable. A funded creation's refundable Bond is resolved separately. Pull refunds use the recorded amount and original refund address and decrease liability on successful claim. The vault index uses the authenticated Hub export and post-state fee records to attribute gross DA fees to their admission NORMAL. It records the Tip in the reveal NORMAL when a vault is Coinbase. [Fee state machine](../../../spec/state/key-reveal.json)

Anyone can fund RewardPool through the Hub’s payable `deposit(FundRewards, 0, refund)` entry. Treasury uses the same entry through its restricted `fundRewardPool` function. The Hub validates the contribution and locks it in Escrow. An accepted donation is irreversible and grants no governance, redemption, reward collection or parameter modification rights. The Hub Owner manages reward parameters. New deposits do not fund the parent height’s rewards.

#### 4.5.2 Actual migration of the recipient item

```text
acceptedAmountWei = acceptedAmountGwei * 10^9
// Phase 6, at the first legal acceptance:
ConsensusCustodyGwei += acceptedAmountGwei
ActiveBondGwei or RewardPoolAvailableGwei += acceptedAmountGwei
// Phase 7, after verifying that the request is actually hosted:
StateDB.SubBalance(depositSystemContract, acceptedAmountWei)
```

One credit per request; sources can combine actual deductions, but authentication is required per request. A reserved amount for acceptance in temporary status is set, and remaining balance is not reused. Only the corresponding principal amount can be deducted; no use of irrelevant assets or forced transfers for compensation is allowed. Not related to fee/burn/Mint; CL and EL equal atom, overall failure rollback.

#### 4.5.3 Result Synchronization and Refunds

EndBlock synchronizes the Escrow source record using the same Hub serial number/requestId. Once accepted, the contract refund eligibility is permanently lost after the actual deduction; for rejected cases, no deduction or credit is made, and the original principal remains in Escrow, establishing a unique claim right for the verified payer/refund address. Subsequent actual refund transactions deduct the balance, pay to the frozen address, and release the atomic units, ensuring security; failures do not invalidate the claim rights. No user callbacks or secondary export requests are generated for result synchronization. Rejected, refunded, and accepted statuses are mutually exclusive—upgrades or recoveries do not clear these statuses; no FIFO processing by role applies. The ABI and specific layout are to be defined in the Profile.

### 4.6 Principal Withdrawal and Reward Claim

#### 4.6.1 Request Status

| Logical State | Facts |
| --- | --- |
| REQUESTED | Source Transaction has been added to the queue; original equity has not been frozen |
| RESERVED | CL is legally accepted and prevents duplication; the principal can wait until maturity/expected entry into the queue/already in FIFO |
| PAID | Actual EVM balance has increased, and the source debt has been deducted |
| REJECTED | Conditions not met, no reservation available |

```mermaid
flowchart TD
    A["Requested: Regular Transaction"] --> B{"CL EndBlock Rights/Balance"}
    B -->|Reject| R[REJECTED]
    B -->|Principal| P["RESERVED:ActiveBond→PendingBond; Frozen, matureAt"]
    B -->|Revenue| C["RESERVED: Reserved claims that have been earned but not yet reserved"]
    P --> H["MaturityHeap: Waiting for maturity and budget"]
    H --> F["Actually entering the common FIFO"]
    C --> F
    P -->|Activated Zero-Wait Exception| F
    F --> W["Subsequent NORMAL parent FIFO actual EIP-4895"]
    W --> Z[PAID]
```

#### 4.6.2 Principal Acceptance and Maturity Timeline

The valid Owner grants authorization (revocation of permission, Jail, Slash price freeze without loss of principal management) during consumption under §5.2; at the time of acceptance, the H Bid has been pre-settled. Based on the real entity, the positive amountGwei, available ActiveBond, and legal recipient are verified, with funds transferred from ActiveBond to Pending. The frozen entity principal identity, amountGwei, recipient, accepted H/serial number, waiting version, and:

```text
acceptedProtocolTime = exact_time(T_exec)
matureAt = acceptedProtocolTime + frozenWithdrawalDelay
```

Duration is the valid value accepted by H. The precise unit/range/outflow is determined by the Profile; it cannot be canceled, revised, or replaced with T_cons/recovery wall clock/block count. Immediate derivation for exit. No blocks/special consensus blocks are not processed for maturity and payment; the old NORMAL mode still uses the original T_exec. Wait in the non-punishment window.

#### 4.6.3 Revenue Claims

The paid amount is only applicable to the actual historical claim key `0 < amountGwei <= Claimable - Reserved` and valid recipients; it is stored in a common FIFO in the order of consumption, with no principal waiting period; the reserved amount does not increase Custody, and the paid amount is deducted only after Claimable/reserved are deducted. The Validator earnings are directly collected by the earningBeneficiary address through the Hub; the Sequencer earnings are collected by the historical beneficiary address corresponding to (SequencerIndex, earningBeneficiary), and a valid recipient can be specified. Historical Claims are independent of the current identity, entity Owner, Key, Permission, CanBid, and Exit; freezing the recipient does not require reassigning due to changes. The new earnings from this candidate in Phase 5 can be legally reserved in Phase 6.

#### 4.6.4 Maturity principal deposit

V1 utilizes a certified Binary Min-Heap. `MaturityHeapMeta.size` and `MaturityHeapNode[heapIndex]` are located in the same SMT. The sorting key is strictly `(matureAt, acceptanceSequence)`, and each node is bound to a unique RequestID, which is cross-verified with the amount/reservation/location in the WithdrawalRecord. push/popMin operates through parent-child comparisons and array swaps, with O(log N) heap node access (excluding SMT/Proof); the cached iteration order is not authoritative.

```text
// NORMAL phase 5: Only parent Heap
while heap not empty and budget permits next item:
    x = heap.min()
    if x.matureAt > exact_time(T_exec): break
    heap.popMin(); appendFIFO(x); updateWithdrawalPosition(x)
// Phase 6: Consumption order by Hub
accepted positive-delay principal -> heap.push(record)
accepted reward/Bid claim -> appendFIFO(record)
accepted principal with enabled zero delay -> appendFIFO(record)
```

Phase 5: Take the longest valid consecutive prefix; no skipping of earlier items or full scan. Items that are due but not in the queue due to unmet budget. The actual queue insertion records cannot be falsified; Heap/FIFO is mutually exclusive, and pop/append/position changes are atomic. Zero wait is applicable only when the activated parameters permit, and does not fill in the parent maturity stage. All new items in this block are not subject to payment.

#### 4.6.5 Common FIFO and subsequent NORMAL payments

`PaymentQueueMeta{head,tail,nextWithdrawalIndex}` tracks the contiguous unpaid entries in `[head,tail)`. `PaymentQueueItem[sequence]` binds RequestID, payment type, the actual claim key, frozen recipient, amountGwei, validator_index, and actual enqueue E. Assign each enqueue sequence once. It increases monotonically without wraparound. Order strictly by actual enqueue sequence, with stage 5 before stage 6, regardless of business priority, old request times, or RoundRobin. Once accepted or enqueued, revocation, Jail, Exit, or Owner or RewardBeneficiary changes cannot change the amount, recipient, matureAt, or position. Capacity, request reception, mature enqueueing, and actual payment have separate deterministic budgets. Continuing NORMAL blocks and positive capacity guarantee progress on the prefix. Canonically split any item outside standard numeric ranges before acceptance so it cannot block the head or require skipping.

### 4.7 Payment for Role Funds via EIP-4895

#### 4.7.1 Standard Fields and Index

| Field | Mapping |
| --- | --- |
| index | The entire chain is unique, and the actual output is only achieved through the Withdrawal process, advancing to nextWithdrawalIndex. |
| validator_index | 0 = Validator income; ≥1 = permanent SequencerIndex |
| address | Frozen recipient |
| amount | Integer Gwei |

`validator_index` This is solely for standard output classification. WithdrawalRecord must be separately bound to a real historical debt identity, principal entity, and frozen recipient; it does not infer rights from standard Withdrawal operations. The request serial number and FIFO queue serial number do not occupy the payment index, are not associated with Treasury, or result in a failed create of a fabricated identity.

#### 4.7.2 Parent queue prefix and actual payment

Phase 1: Freeze the maximum continuous prefix allowed by the parent FIFO capacity; Phase 3: Pay according to the standard Withdrawal position after user transactions. Each item is labeled as `paymentExecutionHeight > enqueueExecutionHeight`. Real items are labeled as `WithdrawalBalanceDeltaWei = amountGwei × 10^9`. This does not replace the total net change of the account, nor does it involve AddBalance after standard EIP-4895. The corresponding PendingBond or historical Claimable, as well as reservations and equal amounts, are deducted from Custody based on the frozen debt key. When the principal is settled, the exit status is updated according to §4.2.2, the Head/index is advanced, the PAID field is recorded, along with the Withdrawal Root, EL/CL root, and System Result/proof of atomicity. Paid items can be deleted, but the fact of paid items and historical roots must be retained permanently to prevent duplicate payments. Non-NORMAL items do not proceed to payment or queuing. Treasury and operation/bridge Claim do not follow this path.

### 4.8 Upgrade constraints related to economic conditions

General: Next H native configuration, unchanged accepted Bid, historical penalties/exit, historical returns/beneficiaries, accepted/rejected/refunded, processing time/Duration/matureAt, FIFO/index/paid, received DA/bridge fees and historical price/parent pool results. When upgrading the agreement and migrating to the new version, it is necessary to preserve the current native configuration, entity ID assignment and creation processing H, EverBondQualified, nominations, historical beneficiary keys, and all rights; the historical Profile should also be retained. The upgrade cannot use new economic parameters for backtracking and reallocation of historical funds.

### 4.9 DA and M→E Operating Fund Withdrawals

#### 4.9.1 Ownership of funds and actual payments

The DA fee is fully and accurately deposited into `L2DAFeeVault` per §3.8, while the fixed service fee for M→E is deposited into a separate `L2BridgeFeeVault` per §6.8.2. Both pools are managed by DA operational roles, which separately record actual receipts, external transfers, and withdrawals. They are physically isolated and cannot be interchanged or misused for bridge funds. Both pools serve as operational funds and do not generate private claims based on the historical roles of DA/Executor/Prover. The ETH earnings from E→M belong exclusively to the Executor entity and are recorded in the FeeLedger. The DA Vault is a core DA function, whereas the BridgeFeeVault is activated only when M→E is enabled; withdrawals are not permitted if it is not enabled. Ordinary bridge suspensions do not apply to operational withdrawals; functional activation, actual balance, and the inherent security conditions of that entry must still be met. The balance includes voluntary/mandatory transfers, but external transfers are not considered protocol fee income and do not generate separate cumulative income claims.

#### 4.9.2 Authorization Withdrawals and Balance Conservation

```text
withdraw(recipient, amountWei):  // logical ordinary nonpayable entry
    EnterVaultGuard()
    require featureEnabled && applicableSafetyAllows
    authorizedDAOwner = L2DARegistry.owner()
    require msg.sender == authorizedDAOwner
    capture amountWei, recipient
    require 0 < amountWei <= address(this).balance
    require recipient != zero && recipient != address(this)
    value CALL(recipient, amountWei)
    require transferSuccess
    emit withdrawal event
    ExitVaultGuard()
```

The availableBalance for each of the two Vaults is used to query the actual balance; the permissions are directly checked in `L2DARegistry.owner()`, without querying the Executor Registry. During a single withdrawal at the entry authentication, the DA Owner and amount/recipient are fixed; in a legitimate callback, the transfer of the DA Owner affects a separate entry point, without altering the current authorization. There is independent re-entry protection and a rollback mechanism for failed transfers. Only the current legitimate DA Owner can make withdrawals; Executor Owner/Operator, previous DA Owner, Prover, and L1 release or settlement addresses cannot make withdrawals based solely on their own credentials, and do not use tx.origin or self-reported roles. Payments are performed via a normal security value CALL (not a forced path for bridge NativeTransfer), and are only processed within this Vault; failures or outer Revert rollbacks result in expenses/events, while normal transaction fees/DA are still collected. Withdrawals are allowed for the actual balance at the time of the transaction, as well as for DA fees collected before the execution of this transaction. The actual expenditure amount is measured, without misjudgment based on net balance. General bridge suspension does not apply; there are no Mint, Gwei FIFO, SYSTEM_ADDRESS, Hub, or L1 confirmation conditions; it is consistent with the full EVM/ZK atomicity, and the native supply/Custody remain unchanged. Payments based on L1 actual assets still require finality.

#### 4.9.3 Handover and Operation Responsibilities

DA Owner, after the two-stage handover per §5.3.1, manages the remaining funds in the two pools as the new legal Owner. The previous owner does not retain any personal claims related to historical operations; paid transfers and the E→M history earned by the Executor are unaffected. Changes in Executor Operator/Owner rotation, Prover adjustments, and L1 work address authorization do not automatically alter the balance of DA Owner or the two Vaults. DA Owner can withdraw all real balances even before the DA/proof release, and must ensure continuity of budget for release and settlement. No protocol-based automatic compensation, recovery, or bill revaluation rights are granted. The authority to release L1 DA and submit for settlement, as well as the actual ETH expenditure, are independent of this Vault. No L2 payment rights are automatically established based on operational authorization sets or actual L1 costs; for cost boundaries, see §3.10.

---

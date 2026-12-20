# Stake, rewards and cross-domain funds

[Native Protocol Specification](README.md) / [Design Audit Index](../README.md)

[Native accounting](../../../state/request.go) · [Execution settlement](../../../execution/settlement.go) · [Acceptance](../../plans/m3.md#acceptance-evidence)

## 4. Consensus state, principal and rewards

### 4.1 Ownership, units and conservation

The CL tree owns whole Gwei of active Bond, bidding principal, unpaid principal, the reward pool and pending Treasury penalties. All EL accounts, including DepositEscrow and the bridge reserve, hold actual native wei. Locked deposits are EL funds until acceptance and debit. OperationsVault owns ordinary DA, KeyReveal DA and M→E fees. L1 ETH reserves, L2ETH and FeeLedger rights have separate accounting.

For each NORMAL, let D be principal and pool funding accepted and actually debited from Escrow, P the entire parent penalty, W the paid parent FIFO prefix, R the fixed payout and B the winning SignedBid amount. For a Validator build use B = R = 0, even when the pool is funded. Coinbase receives transaction priority fees and settled KeyReveal Tips. Q denotes newly reserved principal. D, P, W, R, B, Q and the CL balances are in Gwei. EL and total supply changes are in wei. Convert to wide integers before summing or multiplying.

```text
Bond'            = Bond + D_bond - Q_bond
BidBalance'      = BidBalance + D_bid - B - Q_bid
UnpaidPrincipal' = UnpaidPrincipal + Q_bond + Q_bid - W
RewardPool'      = RewardPool + D_pool - R
PendingPenalty'  = 0
ΔCL              = D - P - W - R - B
ΔEL_wei          = (P + W + R + B - D) × 10^9
ΔSupply_wei      = ΔEL_wei + ΔCL × 10^9 = 0
```

Compare the aggregate principal changes with the actual changes to each touched member. At Genesis and snapshot import reconcile all permanent members. Sum EL closing minus opening balances once per changed address. Transfers within EL, priority fees, direct refunds and Tips cancel in that total. Check each payment source and destination separately even if recipients coincide.

Under Amsterdam (EIP-8246), SELFDESTRUCT preserves any remaining balance at transaction finalization, including when a newly created contract self-destructs to its own address. Transfers to the zero address and BaseFee paid to Treasury retain their value. A mismatch, incomplete execution evidence or arithmetic failure invalidates the entire candidate.

### 4.2 Bond, bidding and registration

Each permanent index owns independent ActiveGwei and BidBalanceGwei. Qualification uses Bond. At signed OpenTime, a bidder must be registered, permitted, unrestricted, out of jail and above or at the parent minimum. A valid price satisfies `0 <= B <= min(MaxBid, BidBalanceGwei)`. An empty bidding balance permits zero. Slashing and bidding debit separate balances. Voting or bidding weight never increases the amount charged.

The complete registration list is sorted, unique and limited to 64 entries. Eligibility is derived again for every Open, including a retry. Falling below the threshold, suspension, jail or revocation retains a slot. An Owner exit or a valid forced removal releases the slot and clears the nomination and pending rotation. A departing Owner can withdraw remaining principal. Settlement removes the Hub identity but preserves the permanent record, index and operator key binding. Only an accepted key change releases the old operator key.

### 4.3 Winning price and fixed reward

For a Validator NORMAL use the parent Validator beneficiary as Coinbase. Set B and R to zero even with a funded pool. For an auction NORMAL use the parent winner beneficiary as Coinbase. Debit the signed winning price B from the winner’s BidBalance before consuming withdrawal requests. Reserve the parent fixed reward R only if the parent RewardPool covers it in full. Otherwise R is zero. A zero winning price still permits a funded reward.

At EndBlock debit the reserved R from the pool, credit Coinbase with R and credit the parent Validator beneficiary with B. Convert Gwei to wei, skip zero credits and accumulate both if the addresses coincide. The credits execute no recipient code, consume no user gas, generate no receipt, log or EIP-4895 withdrawal, and enter the post-transaction BAL and execution root. User transactions cannot spend EndBlock income earlier in the block.

A new payout address, Validator, parameter change or pool contribution affects subsequent heights only. Re-execute a raised price even with identical transaction bytes. Abandoned drafts and unselected candidates leave balances unchanged. Only an installed NORMAL pays the direct credits. Each installed CL-only result charges the winner under §4.4.

### 4.4 Penalties

Both CL-only outcomes move the actual winning price from BidBalance to PendingPenalty. INVALID_PAYLOAD also transfers `ceil(parent.ActiveBondGwei × parent.SlashBPS / 10000)` from Bond to PendingPenalty and sets the restriction. NO_REVEAL applies the parent jail duration to consensus time. Neither result advances E, matures principal or pays rewards. The next NORMAL releases all pending penalties to Treasury before user transactions. Recovery reuses the authenticated parent and signed decision.

### 4.5 Funding

Only the installed Owner can submit `topUp(index)` or `topUpBid(index)` for a registered member. Lock positive whole Gwei with that payer as refund recipient. The two kinds share the member request slot with principal withdrawals, payout, nomination, acceptance, rotation and exit. On business rejection, refund the recorded payer directly during EndBlock, without invoking code. A creation instead locks Bond until its key is accepted, rejected, expired or cancelled. Rejected creation principal and refundable KeyReveal Tips retain separate Escrow refund paths.

Only Treasury can call Hub `fundRewards()`. Its Owner directs each contribution through `fundRewardPool(uint64)` from available Treasury funds. A malformed funding record or an unmatched lock invalidates the candidate. Accepted funding leaves Escrow once. EndBlock resolves payments, deposits and key fees in order and synchronizes the final changed identities.

### 4.6 Principal reservations and maturity

Kinds 2 and 17 request Bond and bidding principal respectively. The installed Owner specifies the recipient and a positive whole-Gwei amount. EXITING members may withdraw either principal. On acceptance debit that balance and credit the member’s shared PendingGwei and aggregate unpaid principal. Freeze the recipient, source kind, sequence, execution time and delay. Reject an amount above the remaining balance. Kinds 3 and 4 are reserved and invalid.

At most 16 mature parent entries move from the heap ordered by (matureAt, sequence) to FIFO per NORMAL. Equality at the execution timestamp is mature. A zero delay appends a new reservation directly. Otherwise freeze matureAt at acceptance. No newly enqueued item can be paid in the same execution block.

### 4.7 EIP-4895 principal payments

Pay at most 16 consecutive parent FIFO entries after transactions. Withdrawal.Index is the global payment counter starting at zero. Withdrawal.Validator is the permanent SequencerIndex, including zero. Deduct each paid amount from PendingGwei and UnpaidPrincipal, mark its request paid and advance the head and counter exactly once. An EXITING member with zero Bond, bidding balance and pending principal becomes EXITED. Delete its Hub identity while preserving its native history.

### 4.8 Upgrade boundaries

These development rules replace the earlier state layout in place. Rebuild approved Genesis, contracts, signed histories, witnesses and proof inputs together. An existing deployment cannot mix these state roots with prior binaries. Future activation must preserve settled payments, reserved principal, the FIFO cursor, member allocation history and authenticated source state.

### 4.9 DA and M→E Operating Fund Withdrawals

#### 4.9.1 Ownership of funds and actual payments

Ordinary DA fees (§3.8), fixed KeyReveal DA fees and fixed M→E service fees (§6.8.2) share the actual native balance of L2OperationsVault. Pricing and attribution remain independent. No historical DA, Executor or Prover role earns a private claim. Treasury income, ETH service claims in FeeLedger, Reserve principal and DepositEscrow liabilities remain separate.

#### 4.9.2 Authorization and reconciliation

The current owner can withdraw any positive amount up to the actual balance, including DA prepaid before code execution in the same transaction. The recipient must be nonzero and distinct from the vault. The guarded entry authenticates msg.sender once and pays by ordinary value CALL. A failed transfer or outer revert cancels payment and its event. Neither bridge activation nor L1 publication, Accepted or Finalized is required.

For each installed execution block, read balances under the authenticated parent and post-state roots. Reconcile exact Wei amounts as follows.

```text
Closing = Opening + DAFeeWei + KeyRevealFees + BridgeFees
        + Tips + KeyRevealTips + RolePayments + ExternalIn - Withdrawals
```

DAFeeWei uses metered units and the block DA price for all included transactions, including REVERT and OOG. Only successful receipts from the fixed Hub, Outbox and vault count for KeyRevealFeeSubmitted, BridgeFeeCollected and Withdrawal respectively. Match each bridge payment to the same receipt’s canonical MessageAppended by message ID and amount. Count priority and settled KeyReveal tips when the vault is Coinbase and actual role payments by destination. The residual ExternalIn includes voluntary and forced transfers and must be nonnegative. It creates no fee revenue or separate spending entitlement.

#### 4.9.3 Handover and Operation Responsibilities

Acceptance under §5.3.1 gives the successor control of all remaining funds. A handover during a callback affects subsequent entries only. The previous owner retains no claim or withdrawal authority.

---

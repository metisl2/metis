# Cross-Chain Messages and Fund Consumption

[Native Protocol Specification V1.17.11](README.md) / [Design Audit Index](../README.md)

Mutually exclusive states for tracking source messages, authentication root, target consumption, and refunds.

Development entry: [protocol/bridge](../../../protocol/bridge) / [contracts/contracts/shared/bridge](../../../contracts/contracts/shared/bridge). Development evidence: [M6 Native Asset Two-way Messages and Refunds](../../plans/m6.md#native-asset-two-way-messages-and-refunds).

## 6. Ethereum ↔ Metis Cross-chain Protocol

**Bridge module responsibilities:** Verify the complete source text and historical root, establish a unique business state based on actual assets or Generic operations, and strictly manage real reserves, revenues, and refunds. CL is responsible for unifying L1Anchor and the real L2 outbound checkpoint; the specific bridge source is verified by Solidity. V1 supports bidirectional ASSET_TRANSFER and zero value GENERIC_CALL; it is enabled based on direction and applicable feature/asset version, and remains DISabled unless restricted.

### Bidirectional execution path

| Stage | E→M (Ethereum → Metis) | M→E (Metis → Ethereum) |
| --- | --- | --- |
| Source sending | L1 Hub Atomic Lock Capital / Lock ETH Fees / Additional IMT | L2 Outbox Regular Transactions: Lock/Burn; Fixed METIS Fees: BridgeFeeVault; Additional IMT |
| Root Authentication | L1 Finality/Header→CL L1Anchor→Next NORMAL L1Origin→Solidity Full History MPT/IMT | NORMAL EndBlock checkpoint→Sequential DA/ZK/Accepted→Ethereum Finality; Historical Independent Verification |
| Executor | Current valid exclusive authorization executor | Ethereum Public Third-Party/Users |
| Execution Method | Metis standard transactions, Solidity verification and operations, standard Gas/Receipt/DA | Ethereum standard transaction, Solidity verification: specific Accepted-finalized and member Proof |
| Costs | The first legal final state full amount of ETH Wei is recorded in the Executor unified ledger; subsequently, Owner Claim → L2ETH | Real-time transmission will incur actual charges; DA Owner manages and operates the Vault; Public target executors pay for L1 Gas. |
| Refund | Target FAILED_FINAL/RefundEntitlement After being processed by Metis Accepted-finalized, L1 source bridge payment | Target L1 FAILED_FINAL/RefundEntitlement After obtaining the verified L1 status certificate by Metis source bridge payment |

```mermaid
sequenceDiagram
    participant L as Ethereum Source Hub
    participant C as Metis CL
    participant O as L1Origin
    participant P as Executor Operator
    participant D as L2BridgeDispatcher
    participant F as L2FeeLedger
    L->>L: Lock asset/ETH fee + Append canonical leaf
    L-->>C: Finality + Header + successor authentication
    C->>C: NORMAL H publishes L1Anchor
    C->>O: Next NORMAL BeginBlock applies parent projection
    P->>D: Ordinary transaction with Envelope + full MPT/IMT or cached authenticated root
    D->>O: Read authenticated snapshot
    D->>D: Verify source / consume once / record actual terminal outcome
    D->>F: Record full ETH Wei Earn in the unified ledger
    Note over F: Subsequent Registry Owner Claim, atomic debt cancellation and Mint L2ETH
```

### 6.1 Business boundaries, unique messages, and authentic authorization

#### 6.1.1 Message Identity and Consumption

Each Outbox on both ends has an independent network domain and a global uint64 SourceNonce within the instance; L1 Asset/Generic shares the current active Source Log and sequence numbers within the instance, and is not reset due to type/entry/Epoch. The source contract has exclusive sequence number allocation; a specification leaf is created only after the source transaction is successful, along with actual locked capital/deletion and actual service fees. The same Outbox instance has a fixed complete SourceDomainDescriptor, SourceDomain, MessageVersion, CommitmentVersion, K, and tree commitment semantics; any changes require a new instance/new domain, and the old instance permanently closes Append. The source sends verifies the user's expectedSourceDomain and expectedFeeVersion; instance switching rejects old transactions even with the same rate/version, without changing the user's expected Caller identity. Both directions of messages are bound:

| Logical Fields | Function |
| --- | --- |
| SourceDomain | Source chain/Genesis instance, target chain/instance, direction, Outbox instance, message, and commitment version |
| SourceNonce | Global location and identity within the same Outbox instance, non-target execution cursor |
| sourceSender | Source real call entity; used for Generic SourceKey |
| MessageType / Payload | Asset: Historical AssetID/MappingVersion/Direction, Quantity, Recipient/RefundRecipient, Source Responsibility; Generic: Target, calldata, targetGasLimit and other frozen parameters |
| SourceFee | Actual charged amount, historical rate version, and unique recalculation basis (E→M standard byte count/ServiceGasUnits) |

```text
MessageID = Keccak256(abi.encode(DOMAIN_MESSAGE_ID, SourceDomain, SourceNonce,
                                 MessageType, PayloadHash))
```

For each source send, normal delivery, decommissioning termination, and refund, check the corresponding direction, instance, version, and current local eligibility according to §5.5.3, §6.7, and §6.9. SourceDomain, PayloadHash, MessageID, LeafHash, and SourceKey use the unique ABI, independent domain, and Keccak-256 formula specified in §8 for smart contract-specific cases; IMT Leaf has a separate domain and cannot self-reference. MessageID is a stable index and does not replace the full Envelope authentication. Solidity recalculates the real leaf, and the authentication includes the complete envelope, Payload, source real lock asset fees, historical identity/mapping, and nonce/position; it cannot rely on the reported leafHash. The precise Codec/ABI/type width, as well as Go/Solidity/ZK Golden Vectors, are pending Profile. The target permanent outcome/consumed/necessary summary is the only consumption state; there is no independent CL state tree or admittedCursor; an empty state indicates no consumption has occurred.

#### 6.1.2 Asset Scope and Reserve Relationship

| Assets | E→M | M→E |
| --- | --- | --- |
| Standard ERC20 | L1 Actual Escrow Lock → L2 Restricted Representation Token Mint | L2 Burn → L1 Escrow Unlock |
| ETH | L1 ETH Lock → L2ETH 18 decimals Mint (Separated from regular Bridge Mint and fee-specific Mint permissions) | L2ETH Burn → L1 Actual ETH Unlock |
| METIS ERC20 | L1 ERC20 Lock → L2NativeReserve Native METIS Release | L2 Native METIS Lock: Reserve → L1 ERC20 Unlock |

V1 is a standard ERC20/ETH/METIS that is only audited and locked by historical codes/behavior; it does not allow Fee-on-Transfer, Rebase, unlocked upgradeable agents, or hazardous callback assets. It supports mapping freeze of both end addresses, categories, Adapters, the same decimals, 1:1 smallest unit, and historical direction; no rounding or fractional part. The source verification checks the actual balance difference or real Burn/Lock; the positive amount is bounded, and the recipient/refundRecipient is non-zero and deliverable. Locking assets/fees/leaf atoms; full rollback if failed. The Asset does not include any business-related CALL.

The complete immutable mapping configuration calculation for the Asset Registry on both sides, `MappingCommitment = Keccak256(abi.encode(DOMAIN_ASSET_MAPPING, CanonicalMappingDescriptor))`, includes network, asset/mapping version, type, tokens/native identities on both sides, adapter/code, decimals, direction, and frozen assets/billing weight rules; the standards for preparation and source activation must be consistent with actual commitments. The designated L1 METIS ERC20 cannot be registered as an ordinary ERC20 or another AssetID; L2ETH and L2NativeReserve only support their respective specification assets, and duplicate support is prohibited. For details, refer to the smart contract section §12.1.

METIS Asset Bridge V1 requires L1 METIS ERC20 fixed issuance: new Minting is prohibited, and ordinary Burn does not result in reissuance of quota; the actual token issuance authority and upgrade authority must ensure this constraint, and cannot be assumed merely based on balance or source code declarations. The true initial support amount of L2NativeReserve must be equal to the certified L1 totalSupply; Genesis and subsequent verified activation must prove the real source of funds, the conservation of original supply, and the following cross-chain repayment constraints (see §11 for legacy). V1 has no automatic reserve replenishment or reissuance mechanism; when there is a lack of issuance/upgrade constraint evidence or no legal full support, METIS Asset Bridge remains Disabled/PendingEvidence. It does not fabricate Genesis balance, and does not block core or independently accessed other assets through gateways. Subsequent activation must be proven by a separate verified Profile of the real source of funds and all responsibilities at that time.

**METIS Cross-Chain Settlement Constraints.** Native supply conservation and the requirement for an initial equal reserve are verified separately and cannot substitute for the actual support from L1 for redeemable rights. All amounts below are expressed in METIS' minimum unit; a causally consistent accounting snapshot must be selected from the authentication histories of both chains, and target deliveries or source refunds must be linked to successful original transmissions within that snapshot, without combining mismatched asynchronous balances and message statuses.

| Symbol | Certified Accounting Scope |
| --- | --- |
| `B` | The actual capital support belonging to this bridge in L1 METIS Escrow; after deducting the portion still responsible for the old bridge or other areas, the same asset cannot receive duplicate support |
| `U` | All native METIS payout rights existing outside of L2NativeReserve or that can be formed through legitimate internal settlements; including the corresponding EVM balances, as well as the principal, yields, unallocated RewardPool, Treasury pending settlement, and other CL rights converted from the full `ConsensusCustodyGwei` per `10^9` as per §4.1.3. The same underlying rights are counted only once across CL/EL, regardless of whether they can be claimed/withdrawn at the current time, and are not excluded due to being locked, pending maturity, or reserved without payment. |
| `P_EM` | E→M principal liability for a successful send awaiting destination delivery or actual source refund |
| `P_ME` | M→E principal liability for a successful send awaiting destination delivery or actual source refund |

```text
// no in-flight principal at activation
B0 >= U0

// activation with existing liabilities and every subsequent accounting cut
B >= U + P_EM + P_ME
```

Each payment amount only goes into the applicable in-transit responsibility within its respective category; if the target is `FAILED_FINAL` or a created RefundEntitlement has been created but the source refund has not yet been actually processed, it remains recorded in the corresponding `P`. Actual delivery and source refunds are mutually exclusive, and only after fulfilling one of them does the in-transit responsibility for the payment amount cease. METIS service fees are recorded in `U` based on their actual balance or CL rights, without adding additional fee obligations; ETH service fees are verified according to their independent ledger, and are not mixed into the METIS payment relationship.

| Atomic Business Facts | Accounting changes (principal: `a`) |
| --- | --- |
| E→M Source Lock | `B += a; P_EM += a` |
| E→M Target: Reserve Release | `U += a; P_EM -= a`, Reserve reduction by equal amount |
| E→M Actual Source Refund | `B -= a; P_EM -= a` |
| M→E Source Lock into Reserve | `U -= a; P_ME += a`, Reserve increase by the same amount |
| M→E Target Escrow Unlock | `B -= a; P_ME -= a` |
| M→E Actual Source Refund | `U += a; P_ME -= a`, Reserve reduction by equal amount |

True fund transfers between CL/EL, as well as legitimate internal transfers such as Bond/Reward/Treasury/fees, must not alter the total count of the same rights. Reducing the actual native burn of `U` or avoiding the inflow of additional support funds can create a support surplus; this surplus does not grant automatic disbursement, top-up, or reissue privileges. T19 is responsible for activating evidence, ensuring conservation through conversion, and conducting negative verification, while T02 and applicable existing state audits provide the true initial state. This relationship represents activation and accounting invariants, without introducing conditions such as global cross-chain balance queries, consensus states, or requiring the latest balance from another chain for each transaction; T25 only derives reconciliations and alerts from verified facts and does not serve as an authority for funds or operations.

Bridge funds cannot be used for Bond/Reward/Treasury/Operation pools. A sufficient amount of legal transactions is an invariant quantity; no single transaction/window/unpaid exposure limits are set at the source. The target verifies the actual balance step by step; insufficient amounts trigger a safe block, no overdrawing or fake Minting occurs. Refunds are made in reverse of the original responsibility. Supply/Escrow/Reserve/and in-transit debts are reconciled using the same authentication history, without using asynchronous snapshots.

The principal of L1 ETH and the E→M service fee can be escrowed together, but the revenue is distributed strictly according to the status: unearned, earned but not Minted, already Minted and circulating L2ETH, in-progress Burn/Unlock, and refunds are mutually exclusive. After Minting, the fees can only be claimed through the verified L2ETH Burn→L1 Unlock process; they cannot be retrieved from L1 via FeeClaim.

#### 6.1.3 Generic and Protected Targets

```text
SourceKey = (complete SourceDomain, authenticated sourceSender)
```

The same exact SourceKey corresponds to a permanently unique Caller; different source domains/senders never share the same permission entity. When the source Router is sourceSender, the isolation unit is that Router, and its internal user authentication is handled by the source application. The target sees `msg.sender = Caller(SourceKey)`, without using the source EOA, Executor, or shared Dispatcher identity, nor altering the source sender’s nonce/balance on the target chain.

| Component | Responsibilities |
| --- | --- |
| Dispatcher | Verify the full message and source, ensure single consumption, and confirm final state; authenticate the SourceKey; manage cross-entry activity locks and target distribution |
| CallerFactory | Only trusted Dispatcher calls; derived, created, initialized, and validated CodeHash/Source uniquely according to historical rules, and registered; no public rush for initialization/external callbacks |
| GenericCaller | For the only-trusted Dispatcher, it invokes messages for its own activities; validates MessageID, commitments, SourceKey, specification address, and target/calldata/targetGasLimit; returns a bounded result for the real zero value CALL. |

When the Caller address/creation rules are activated in the source domain, they are frozen (can be resolved even if not deployed); existing code verifies identity/historical code, not just code.length. Creation occurs during actual service implementation after meeting these requirements, blocking, and full budget criteria; no additional creation occurs for duplicates/waiting. If creation fails or the code identity does not match, the protocol fails, and business waiting/target REVERT is not counted. Any public forward, borrowing of target DELEGATECALL/CALLCODE, destruction/reconstruction, or modification of SourceKey, as well as sharing the Dispatcher for any target bypass, are prohibited. Upgrading retains the old key address and the original creation capability of the historical Caller that has not been created yet; new keys are formed only in the new SourceDomain, and existing external allowances are not migrated.

Caller has a static source that can be verified; dynamic elements such as MessageID/Source/Target are valid only during this activity, and are explicitly cleared upon termination. If it fails, the real frame is rolled back; if not active, the previous valid context cannot be restored. The application verifies the Caller’s identity and source according to the Specification, and does not trust any contract self-report. The allowance of A cannot be borrowed by B/public performers; Caller does not have automatic governance/Bond/Treasury/Reserve/Outbox privileges; the target Router must verify the authorization method/Source/Repetition. In-flight anti-replay mechanisms across Caller/entry points prevent callback initiation for unauthorized messages. Normal target applications’ internal calls still follow the real EVM permissions.

### 6.2 Historical Source Authenticity of Ethereum → Metis

The authoritative path consists of two levels:

1. CL follows the certification requirements of §1.6 for authentic L1 Finality, historical Header/Fork, and subsequent relationships. NORMAL H releases L1Anchor, and the subsequent NORMAL BeginBlock applies the parent general projection.
2. Executor ordinary transactions in Solidity shall, in accordance with §6.10–6.11, verify the complete history of Account/Storage MPTs (including accounts, code/proxy implementations and layouts, root/count or sealed roots), RootIdentity, complete Envelopes, and IMT leaf/RangeProofs from the applied StateRoot of L1Origin; only authenticated and immutable root identities may be reused for legitimate caching. Unapplied candidate Anchors, self-declared values from Executor/RPCs, or unauthenticated caches shall not be used.

No requirement for continuous nonce; root delay allows normal NORMAL INHERIT. The success of Proof does not indicate the target has been executed; consumption/costs/assets are only established when an actual final state atomic commit occurs. A Full Node and a complete ZK replay represent actual normal transactions.

### 6.3 History: L1Origin Completeness

The StateRoot of L1Origin only provides a general basis for authenticating historical states; specifically, it verifies the account identity of business consumers, historical codes/implementations, Storage Layout, required state values, and applicable permissions. The actual historical facts are not equivalent to current variable facts or the absolute latest status in UTC. The L1 Anchor authentication is defined in §1.6/§7.3, with a price in §3.9, and local roles in §5; if a new Anchor is missing, it can INHERIT. For specific businesses, proof of rejection of affected operations is required, and it is not required to treat this as a normal output obligation.

### 6.4 Source authentication, normal transaction execution, and final settlement

E→M’s Earn/Claim/Mint mechanisms do not wait for the L2 execution block to be Accepted-finalized; the legal soft state can be used for subsequent L2 normal transactions. For L1’s actual ETH/ERC20/METIS unlocking, E→M principal refunds, and M→E public target execution, the specific target or source Metis state must be Accepted-finalized. The bridge Receipt/Event/source root cannot replace the permanent final state in protected Storage, RefundEntitlement, and the actual payment state. Complete recoverable information includes Envelope, RootIdentity/Proof, real standard transactions/Receipt/Gas, Caller/target results, assets and rewards; the M→E EndBlock only verifies the current root/count, while sealed history serves as additional proof. The source sending of M→E is locked or destroyed only after success, with actual fees and additional items added, and a failure at the outer layer triggers a rollback.

### 6.5 E→M General transaction execution and unique consumption

#### 6.5.1 Two Types of Messages and Unified Source Serial Number

L1 Source Log shares a shared Asset/Generic nonce; a common Solidity consumer core and a divisible adapter; any valid message order, with application dependencies handled by the target business. Individual or same-Epoch proof does not require the establishment of a global continuous service.

#### 6.5.2 Execution Entry and Authorization

`executeMessage/executeMessages` The initial execution is only permitted for currently authenticated and authorized executors. After entering shared execution protection, the executor is directly read from the L2ExecutorRegistry, and the direct caller is verified. The benefits are recorded in a unified ledger. tx.origin, revoked Operator, and entities using Proxy/Caller/Claim/Adapter to bypass the direct identity check are prohibited. Contracts legally designated as Operators are the direct authorized entities, and their internal call permissions are managed by those contracts. Historical ETH claims and refunds, governance, and M→E payments for legitimate users are processed according to their respective permissions, and are not subject to this unnecessary exclusive blocking. For lost accounts, normal rotation follows §5.3 Registry procedures, without adding new public timeout executions or protocol-mediated Gas payments.

#### 6.5.3 Proof, Bulk, and Transaction Rollbacks

Logical interface `executeMessages(batch, rootIdentities, authenticationEvidence, proofs)` represents a regular transaction; a single instance can reuse the same protected consumption core. The returned/internal classification must be distinguished from `ALREADY_TERMINAL`, `WAITING`, and three new legal final states, protocol errors (roll back); these are logical results, not new enum additions on the chain, state queues, or ABI commitments.

```text
executeMessages(batch, rootIdentities, authenticationEvidence, proofs):
    EnterExecutionGuard()  // same guard across aliases/Dispatcher/Caller/Adapter/Proxy
    require msg.sender == L2ExecutorRegistry.executor()


    VerifyAllRootIdentitiesAndFullMessagesBeforeService(batch, rootIdentities, authenticationEvidence, proofs)
    RejectDuplicateInputsAndInvalidPositions(batch)
    earned = 0
    for message in verified order:
        RequireReceivePreparedForHistoricalVersion(message)
        if existing terminal or already settled:
            if existing result may be returned: report existing result; continue
            else: revert affected batch
        VerifyTerminalAndPaymentExclusion(message)
        // do not treat a pause limited to normal delivery as a ban on retirement
        if eligible permanently retired asset direction:
            RequireApplicableTerminalizationSafety(message)
            RequireCompleteTerminalRecordingResources()
            EnterMessageContext(message)
            CommitTerminalAndConsumption(FAILED_FINAL, uniqueRefundEntitlement)
        else:
            if normal delivery is legitimately blocked under NormalDeliveryAllowed(message): report WAITING; continue
            // no active context, target CALL, consumption or fee for waiting
            VerifyBusinessResponsibilityAndFullGasEnvelope(message) // Asset or Generic
            EnterMessageContext(message)
            result = ExecuteProtectedAssetOrGeneric(message)
            // only true Asset delivery or true successful low-level CALL -> SUCCEEDED
            // captured real Generic target REVERT/OOG or other standard execution failure -> GENERIC_FAILED_FINAL
            // Caller/Adapter/outer gas or protocol error -> revert affected batch
            require result is SUCCEEDED or GENERIC_FAILED_FINAL
            CommitTerminalAndConsumption(result)
        earned = CheckedAdd(earned, authenticatedHistoricalFullSourceFeeETHWei)
        ExitMessageContext()  // restore prior inactive context; no stale identity
    if earned != 0: AccrueExecutorFeeOnce(earned)
    ExitExecutionGuard()
```

Coverage: Coverage; Settlement: Settlement; Recovery: Recovery Execution protection covers all synonymous entries and the entire batch, including proof/cache, Caller creation, Adapter, FeeLedger writes; internal trusted forwarding is executed only within the authorized context of the current active message, and cannot re-enter public entries or start other messages. `EnterMessageContext` is the protected dynamic context of the bridge itself, not a new EVM system transaction; Generic binds MessageID/SourceKey/Caller/target/calldata/gas. The permanently retired branch only records the final state and rights, does not create Caller, and does not execute target; the active context is only used for this protected processing. Each normal return branch must release the obtained context and locks; skipping and waiting do not create an active target context; protocol errors recover all related states and locks through real rollback, and cannot swallow exceptions while retaining a half-state. If the actual outermost transaction fails, all new root caches, services, Caller creation, consumption, claims, and locks are rolled back; ordinary Gas/DA are settled according to §3.8.

The Registry rotation in legitimate callbacks does not alter the authorization for the current entry; the next independent call will use the new permissions. Before processing each message, check for suspension, decommissioning, and mutual exclusions between assets and permanent consumption/payment based on the current business status; irreversible lifecycle operations on the target are mutually exclusive with affected active deliveries; during the protected periods of message business eligibility verification, actual delivery, final state determination, and necessary accounting, it is prohibited to establish a contrary decommissioning status before submitting the current delivery. Subsequent messages require re-checking of the actual business status.

| Category | Processing and Persistence Boundaries |
| --- | --- |
| Permanent state / Fully settled | Return to original result or rejection; no repeated consumption/fee |
| Legal waiting (including undeployed targets and only normal delivery suspension) | No calls, no termination, no charges; Report additional safety incidents if Reserve is insufficient |
| Real Generic target failed and outer submission | `GENERIC_FAILED_FINAL`, consumption, full fee; allow continuation to the next item |
| Two-stage permanent decommissioning has taken effect; no actual delivery has occurred yet | `FAILED_FINAL`, Unique Refund Benefits, Consumption, Full Fees; Comply with the security requirements inherent in this entry point |
| Illegal source, unauthorized access, insufficient external resources, Caller/Adapter error | Roll back the affected protocol batch; cannot disguise it as a legitimate target, failure |

First complete the relevant proofs before providing services; the required Gas, returned bytes, and batch ledger work for target execution and result registration must be bounded and actually preserved. Batch shared standard transaction access sets or transient storage, etc., do not create system transactions for each message. The Earn entry point of `L2FeeLedger` only accepts certified Dispatcher real state accumulation and is based on the final submission of the same transaction; ordinary Owner/Executor cannot write profits independently. The above pseudocode is not fixed to Solidity ABI/exceptional implementations; specific lock storage, Gas envelope, and rollback evidence are frozen by T17/T19/T19G. M→E corresponds to the same public execution path for reuse of the same consumption/context protection and failure categories, but follows §6.10.3 for the first authentication of specific Accepted-finalized or reuse of its legal root cache, without E→M Executor checks or ETH Earn (§6.11.3).

`NormalDeliveryAllowed` Check the current general delivery conditions according to §5.5.3; review the facts of irreversible shutdown, original responsibilities, and termination entry points, as well as the inherent safety conditions, and do not use the suspension of general delivery as a basis for rejection. Historical refunds are determined independently according to §6.7.

#### 6.5.4 There is no mandatory Admission and message service progress.

E→M is independently executed by the current L2Executor on any authenticated historical message; the message progress is determined by the permanent final state of the target Solidity. CL does not maintain per-message access, consumption queues, forced service scheduling, or dedicated Receipt/Gas. Items that are not included, not processed, or in backlog are not considered consensus violations; retries are only applied to messages that have not been permanently consumed. Changes to root/Executor/ABI/Epoch do not reset previous consumption.

### 6.6 Assets, Generic, One-time Execution, and Final States

The handling and fixation of native ETH and METIS, as well as NativeTransfer, are described in [Contract Special Section §12](../contracts/assets.md#sc-12). Fund authentication is covered in [Contract Special Section §18.3](../contracts/assets.md#183-metis-fixed-issuance-and-independent-solvency-gates).

#### 6.6.1 Eligibility and Completed Results

| Real-world business facts | Target Result | Consumption | E→M Cost | Principal refund rights |
| --- | --- | --- | --- | --- |
| Actual Asset Mint/Release or successful Generic CALL per specifications | SUCCEEDED | Permanent | Full Amount Earn | No |
| Generic real target: CALL REVERT/OOG and other standard execution failures, with successful outer layer. | GENERIC_FAILED_FINAL | Permanent | Full Amount Earn | No |
| Two-phase permanent decommissioning of asset mapping direction: undelivered, true responsibility | FAILED_FINAL | Permanent | Full Amount Earn | Only RefundEntitlement |
| Temporary pause, legally undeployed target, reserve safety block, etc. waiting | Not executed | No | No | No |
| Illegal Proof/Overreach, Insufficient outer Gas, Caller/Adapter protocol error, Outer Revert | Rollback | No | No | No |
| Permanent state / Fully settled | Original State | Do not consume again | No additions | No repetition |

Asset is prioritized for permanent decommissioning over a temporary suspension that only freezes normal delivery, but cannot violate the safety conditions inherent in refunds or termination of access. General waiting can be resubmitted without requiring the PENDING queue; a insufficient actual balance is considered a security issue.

#### 6.6.2 General Transaction Gas and Condition Checks

Before the target CALL, prove that all layers (Dispatcher/Factory/Caller/target) can actually provide the frozen targetGasLimit in execution gas at target CALL entry under the historical EIP-150 rules. Under EIP-8037 each child inherits the available transaction-wide state-gas reservoir. Budget supported callbacks for an empty reservoir. Historical envelopes keep their original execution gas and fee. Additionally, allow for the creation, result/context, limited return data, and subsequent accounting safe exit resources. There must be no reduction in the target Gas to simulate OOG and cause permanent failure. The maximum legal workload of the source must be able to be processed within the upper limit of the target's normal transactions, and the upgrade continues to support historical messages. When EIP-7702 is enabled, the full call budget must also include the cold/hot access costs incurred during the actual Fork parsing, which should not be deducted from the frozen targetGasLimit. The failure of Caller creation is a protocol error; ServiceGasUnits does not determine the actual access to target resources.

The no-code validation for business targets follows the rules for loading CALL codes from actually activated Fork. Direct calls to Profile access via Precompile are executed according to their standard semantics; when the actual loaded code is empty for other targets, a legal wait period applies, without initiating target CALLs, consuming messages, or generating Earn. When EIP-7702 is enabled, only the standard delegation resolution process is applied to the specification delegation indicator; whether the delegation is assigned to an empty code account or to a Precompile that is considered empty according to these rules, the same wait rules apply. It is not allowed to grant release merely because the target account has a non-empty delegation indicator, nor is recursive resolution of the delegation chain or loops permitted. If the loaded code is non-empty after a single resolution, the final state is determined based on the actual CALL result as defined in §6.6.3. This check does not infer the internal forwarding path of ordinary proxies, and does not guarantee the success of the target application.

#### 6.6.3 Generic Source identity, real CALL, and transaction scope

After passing the eligibility and code checks outlined in §6.6.2, use §6.1.3’s unique Caller to invoke `CALL(target, gas=targetGasLimit, value=0, calldata)`. The true success is determined by the actual CALL; if the return value is false, or if the internal forwarding through a regular proxy reaches an empty implementation but the external target CALL succeeds, it is still considered SUCCEEDED, without further inference on whether the application task is completed. Only when standard CALLs such as real target REVERT/OOG fail and are caught, and the external submission is made, it becomes GENERIC_FAILED_FINAL; if the Caller/Dispatcher itself has an error, a rollback occurs, and the target failure is not recorded. Each message can have at most one **successful real CALL** submitted, and no retry occurs in the permanent final state; blocked CALLs are not consumed. The unified in-flight lock and individual recovery bridge context are protected, and reentrancy or repeated consumption/consumption across Dispatcher/Caller/Factory/Asset/Adapter/Proxy/aliased entries is not allowed. Batch rollback is handled according to §6.11.3.

#### 6.6.4 Assets, permanent decommissioning, and actual payments

Verify the freeze mapping and source responsibility; the immutable Adapter is limited only by the fixed core. STATICCALL outputs a structured operation plan; it does not hold funds, user allowances, or asset disposition rights. The fixed L1BridgeEscrow is the actual spender of ERC20 Lock (users authorizing the Escrow); L2Outbox directly calls the Token Burn (real consumers' allowances for Outbox), directly locking the native Reserve. The fixed Dispatcher on each chain directly calls Escrow/Reserve/Token for delivery or source refunds, while FeeLedger handles independent fees for Mint. For fund/Token checks, the actual caller, current active operation, and unique responsibility are required; borrowing Adapter/implementation allowances or independent payments are prohibited. The full call matrix is provided in the Smart Contract section §12.2. Consumption/amount/results are atomic with real Mint/Burn or Reserve/Escrow payments; consumption/amount/results are also atomic. There is no bypass for ordinary EIP-4895 or any SubBalance. The final paid amount for native ETH/METIS follows §6.6.5; L2ETH represents an ERC20 asset and does not use NativeTransfer. After retirement and legal approval, a single real transaction can be terminated, retaining the refundRecipient, original amount, and unique responsibility at the time of sending. Waiting, administrative marking, or disconnection does not establish a refund. FAILED_FINAL Earn covers all fees, with the principal amount refunded as a separate target; the final proof is also provided.

#### 6.6.5 NativeTransfer: Permanent deployment of auxiliary contracts and native payment without callbacks (Implementation Baseline; Byte to be frozen)

Fixed Minimum Logic Source Code:

```solidity
contract NativeTransfer {
    function forward(address payable recipient) public payable {
        selfdestruct(recipient);
    }
}
```

The two chains are respectively deployed once according to the standard CREATE2 using EIP-7997 Factory `0x4e59b44847b379578588920cA78FbF26c0B4956C`, fixed Salt (candidate `keccak256("Metis.NativeTransfer.v1")`), and a complete InitCode without construction parameters. It must lock the Factory specification version/runtime/nonce, compiler/optimization/metadata, Salt, InitCodeHash, RuntimeCodeHash, address, and actual EIP-6780 Fork; it cannot be used for new transactions, each temporary CREATE+SELFDESTRUCT, Proxy, reclaim address, or sweep. For future Fork differential tests, if the requirements are not met, the disable rule applies.

For each normal delivery or final refund payment of native ETH or METIS on the Bridge, the bridge performs the same checks for an EOA or a contract recipient. It validates the actual reserves and liability, `amountWei>0`, and a nonzero recipient distinct from NativeTransfer, then invokes `NativeTransfer.forward{value: amountWei}(recipient)`. Mark paid or consumed only if the forward and the outer call both succeed. The call does not execute recipient.receive/fallback. The helper contract has no Owner or funding authority. Anyone can call forward. An existing accidental balance may be forwarded together with the payment. Account for only the actual amountWei spent on this call and exclude preexisting balance from reserves and income. The recipient's net increase need not equal the business amount. Ordinary user transfers, EIP-4895, and operating Vaults are outside this mandatory path. Acceptance covers deployed code, repeated calls including within one transaction, contracts that reject payments, preexisting balances, outer reverts, identity mismatches, rejection of zero or self recipients, actual gas, and conservation of funds.

### 6.7 Permanent decommissioning and refunds of assets

#### 6.7.1 Conditions for a standard refund

The only business predicate that allows the formation of an asset is the **two-stage permanent decommissioning** of the complete `AssetID + MappingVersion + Direction`.

```mermaid
flowchart TD
    A["Source-side inspected Owner endpoint: Stop new transmissions in this mapping direction"] --> B["Realization Finalization: closeSourceNonce Exclusive Boundary"]
    B --> C["Target verification source disabled + Finality: permanently disable undelivered directions"]
    C --> D["Verify historical messages item by item: nonce < closeSourceNonce"]
    D --> E{"Undelivered/unpaid, and safety conditions are met?"}
    E -->|Yes| F["FAILED_FINAL + consumed + RefundEntitlement"]
    E -->|Successful or settled| G["Maintain the original result"]
    F --> H["Prove the target’s true final state; the source bridge will only provide a refund according to its original responsibility."]
```

Phase 1: Only specific `AssetID+MappingVersion+Direction` new deliveries will be stopped, and the source domain/Outbox instance along with the current globalCount will be frozen as an exclusive `closeSourceNonce` measure; other assets or Generic that share the Outbox can still append. Phase 2: The target will verify the authenticity of the source, finalize the shutdown, and undergo irreversible decommissioning.

Permanently shutting down the source and instance switching that affects transmissions must be mutually exclusive with ongoing protected transmissions (including asset callbacks and cross-asset Registry/source bridge call paths); the frozen closeSourceNonce must cover all previously legitimate transmissions and exclude any new transmissions of that version thereafter. The permanent decommissioning of the target also cannot conflict with active deliveries that are affected. Relevant contracts and trusted call paths work together to maintain the actual state, and ordinary role/rate changes do not require global governance locks; the transmission entry point verifies the current transmission eligibility and fixes the rate for that instance; ordinary transmission pauses/rate changes affect subsequent independent transmissions in accordance with the actual call order, without altering the rates and authorization snapshots already in protected transmission mode. Permanent shutdown and instance switching must adhere to the above exclusivity rules and must not be added across exclusive boundaries. The source/target Owner can only execute locally restricted entry points, and the target must verify the true final shutdown of the counterpart; the registration/preparation/enabling of new asset versions must follow §5.5.3 and the actual Profile, and historical mappings must not be modified.

Target permanent decommissioning record binding:

```text
RetirementBoundary = (SourceDomain, OutboxInstance, AssetID,
                      MappingVersion, MappingCommitment, Direction, CloseSourceNonce)
```

Old messages are delivered according to the legal status at the time of the target, before Phase 2; early FAILED_FINAL is not allowed. Real undelivered messages that match the domain/instance/version/direction and have a nonce less than the exclusive boundary can be terminated one by one without a full scan or continuous prefix. SUCCEEDED remains unchanged; decommissioning is irreversible, and a new MappingVersion can be used for re-support. First, check the existing terminal state/source responsibility mutual exclusion and the security conditions inherent in this entry, then decide whether to permanently decommission, or whether to pause/await normal delivery. Only the pause of normal delivery does not hide the legal decommissioning termination. The permanent shutdown of the entire Outbox instance is an independent operation, and all sealed roots and the last Epoch are preserved according to §6.10.

The source principal liability is determined in accordance with §17.2 of the Smart Contract Special Section, `SourceAssetCommitment = Keccak256(abi.encode(DOMAIN_SOURCE_ASSET, MessageID, SourceDomain, SourceNonce, AssetID, MappingVersion, MappingCommitment, LockOrBurnType, Amount, RefundRecipient))`; LockOrBurnType is determined by the certified Envelope direction and frozen mapping, excluding hidden fields that cannot be recalculated for the target. Source’s successful real Lock/Burn and Append atomic operations are preserved; the target recalculates from the certified Envelope and historical mapping, with refunds matched to the actual source storage commitment. RefundEntitlement is bound to the complete SourceDomain/MessageID/historical mapping/direction, original amount, lock termination liability, decommissioning proof, and the refunded recipient of the frozen amount; closing delivery eligibility does not result from upgrade/replay revival. Anyone can submit a legal refund Proof for Gas, and payments are only made to the frozen address. Generic REVERT/OOG/GENERIC_FAILED_FINAL, general pause, unready reserves, TTL, disconnection, and individual administrator judgments are not basis for principal refunds. A 1:1 principal refund is provided, without refunding any earned service fees.

| Direction | Refund Verification and Payment |
| --- | --- |
| E→M | For the specific Metis Accepted-finalized EVMStateRoot, the target bridge historical Account/Storage Proof→irreversible FAILED_FINAL + RefundEntitlement; the L1 source bridge verifies the true original Lock/recipient/unpaid items, which must be returned to Escrow. |
| M→E | L1Origin applies Ethereum finalized StateRoot → L1 target bridge Account/Storage Proof (including historical implementation/layout) → irreversible FAILED_FINAL + RefundEntitlement; L2 source bridge verifies the original Lock/Burn before unlocking/returning/restoring the assets. |

A target failure must be a permanent state for a successful submission; a rollback CALL is not a refund proof. Actual refund balance, rights deduction, permanent paid atomic; rights are retained in case of failure. Historical irreversible proof can be reused, but the current unpaid amount in the source must be checked. The source message/cursor cannot be rebuilt.

**Planned Retirement and Historical Repurchase Path.** The ability to perform normal repurchase from M→E is reviewed based on the actual redemption responsibilities (specifically, Token and underlying assets/support funds; ETH involves fixed L2ETH and fee responsibilities, while METIS involves the same native equity and Reserve), rather than a single MappingVersion. Closing sending, target retirement, Outbox instance switching, mapping/Adapter/code changes must not cause assets with historical responsibilities to lose the last activated path that can fulfill the real Burn/Lock→L1 Unlock according to original responsibilities. The conditions for allowing the exit of old versions are:

- Existing supported continuation path: The complete configuration on both sides of the new mapping/instance is consistent, and the specific BootstrapProof and target receiving preparation/source sending setup have been established (new source can be enabled during the same atomic switch when switching instances; target preparation must be completed first). It supports the original **same** representation of Token (fixed L2ETH for ETH, same native rights and Reserve for METIS), as well as the same real L1 asset/reserve responsibility. It has the correct old asset authorization, Burn/Lock, Unlock, and necessary historical refund capabilities. There is no requirement for the old holder to exchange coins or migrate allowance (identity remains unchanged), and no duplicate calculation of the same supported funds. A new version that supports only a new Token cannot serve as the continuation path for the old Token. The unfinished old messages retain the original mapping and delivery/decommission/refund authentication paths.
- Or: All real responsibilities have been settled. This is proven by a consistent authentication double-chain section, indicating that the representation supply for this responsibility category (including CL/EL rights under METIS) is zero, all outstanding principal amounts are cleared, and any remaining Burn/Lock refund responsibilities are zero. Additionally, ETH must prove that all unearned E→M service fees and unclaimed debts are settled, including the ETH fees paid for Generic/other asset E→M. The source of new responsibilities, pending Mint/Recovery and fee sources must be permanently closed or excluded from future generation by verified rules; a single-point observation with zero balance/supply cannot serve as proof of settlement. Settlement cannot be replaced by manual write-offs, pauses, permanent chain stops, or incorrect transfers of reserves.

This is a planned closure and release gate. Each side checks the historical configuration, activated continuation path, and verifiable state evidence. An ordinary Owner's assertion or a MappingVersion increase is insufficient. Within the same protection boundary as sending and closure, the source checks that the continuation path is currently enabled locally, its configuration is frozen, and the destination's actual readiness is authenticated. The destination enters permanent retirement only after authenticating finalized evidence of the corresponding source closure. A historical proof cannot establish current availability on the other chain. Sequence closure so that every committed source state with outstanding liabilities still has a continuation path. Switching and closure share the same protection boundary. To prove complete settlement of cross-chain liabilities, T19 supplies an authenticated accounting cut, complete details, and evidence that no new liabilities can arise. Freeze the executable closure predicate and its input encoding in an approved Profile. Keep that path disabled while either is unfrozen. Passing an off-chain audit cannot substitute for on-chain checks. If evidence is incomplete or the executable predicate is unfrozen, keep the last redemption path open or use the existing ordinary pause. Do not add a global SolvencyOracle or require each normal transaction to synchronize liabilities across both chains. Apply the same gate to any later closure of a continuation path, including sequential closures across versions or instances. Security incidents may pause affected paths under existing rules. This provides no guarantee of forced inclusion, exit after a chain halt, or permanent availability, and adds no timeout refund.

#### 6.7.2 Final state, refunds, and actual payments are mutually exclusive

Target SUCCEEDED and FAILED_FINAL are mutually exclusive. SUCCEEDED is only established after the actual asset is delivered and the consumption atom is completed; the registered pending delivery claim does not replace the paid amount. The source refund is based solely on the irreversible FAILED_FINAL target and the unique RefundEntitlement, and is verified against the actual original Lock/Burn, the frozen recipient, and the current unpaid status of the source. For native ETH/METIS, the actual refund follows §6.6.5 NativeTransfer; for other assets, it follows the verified mapping. The actual balance is deducted, the rights are consumed, and the permanent paid atom fails, with the refund entitlement retained. No additional payments are allowed due to old evidence, upgrades, root changes, or re-entries through cross-inlets. Historical irreversible evidence can be reused, but the current variable state is not authenticated. The closure of facts, refund entitlements, and paid protections must follow a legitimate proof path.

### 6.8 Bridge Service Fees and Fund Management

#### 6.8.1 E→M Fees, Execution, and Delayed Concentrated Claims

L1 Source successfully sent the full amount of ETH fees for the real lock, entering a state where the current Base/Byte/Gas rates and FeeVersion of L1BridgeHub are fixed before external asset calls, and the historical pricing basis is frozen. The calculation formula for the fees to be frozen (precision and allowed range are determined by the Profile):

```text
FeeETHWei(m) = BaseFeeETHWei
             + BytePriceETHWei * CanonicalMessageBytes(m)
             + GasPriceETHWei * ServiceGasUnits(m)
```

CanonicalMessageBytes refers to the complete specification Envelope bytes (excluding the outer Proof/ABI) to prevent the cost field from becoming too long and causing loops. ServiceGasUnits is determined by the source frozen message parameters of the historical Profile (Generic targetGasLimit / Asset mapping version), and it only represents pricing weights, not system Gas or the actual target Receipt.gasUsed/access limits. The source lock fee, original text, and asset are atomic, and it is not recalculated based on future actual costs, batches, or new rates.

**Revenue = The historical full fees from the first legal submission of SUCCEEDED/GENERIC_FAILED_FINAL/FAILED_FINAL, 100% belongs to the Executor for unified accounting. The Seq/Validator does not allocate this special fee; waiting, rollback, not included, repeated submissions yield no revenue. Even the permanent decommissioning will stop providing services, and any earned fees will not be refunded along with the principal. The accounting is written once per batch based on the unique consumed/outcome threshold, with no other separate feeClaimed per message. Earn corresponds to the true final state/asset/refund rights/consumption atoms.**

```text
claimETH(recipient, amountWei):
    require msg.sender == L2ExecutorRegistry.owner()
    capture recipient, amountWei
    require valid nonzero recipient
    require positive amount within claimableETHWei()
    totalClaimedETHWei += amountWei
    L2ETH.mintL1BridgeFee(recipient, amountWei)   // only authorized fee domain
    // atomic debit + exact Mint; any failure reverts
```

Once earned, it can be claimed immediately. For subsequent ordinary Owner transactions, the claimable range is flexible (default: full amount). The payment address is specified by the legal Owner. It is not until the "Accepted-finalized" phase to be considered complete. Changing keys or revoking rights does not affect the remaining balance to be claimed; after the Owner accepts the transfer, they take over all remaining balances. L2FeeLedger is physically and economically isolated from two other Vaults. `L2ETH` is exclusive, and `mintL1BridgeFee` only allows actual protected `L2FeeLedger` debt deduction calls. The Dispatcher can only update FeeLedger through the real final state Earn, and cannot bypass debt deduction to directly charge service fees. The permissions for exclusive Mint and ordinary Bridge Mint cannot be exchanged. Neither Executor, DA, nor Prover have the right to freely Mint. The cumulative Claim ≤ the initial final state Earn. The cumulative fees for Mint and actual Claims match exactly, and double claiming is not allowed. L1 ETH actual asset reserves are distributed according to unearned/earned, unMinted/minted/ordinary principal and in-transit repayments. L2 soft-state Claims do not grant the right to receive actual L1 ETH in advance.

#### 6.8.2 M→E METIS Service Fees and Operating Funds

The fixed METIS Wei service fees and versions for each M→E source message created successfully under the same standard L2 transaction are captured by the protected sending entry point of L2Outbox. They are placed in the independent BridgeFeeVault, along with Lock/Burn/Ye atomic elements. Source transaction rollback common cancellation service fee/message/principal; ordinary execution/DA still charged. Historical amount/version fixed; Target failure, retirement/principal refund does not create a refund right. It is handled by the current DA Owner of L2DARegistry under §4.9 ordinary withdrawal, not relying on target execution, DA/ZK/Accepted/Finality; The feature must have been officially activated. Public L1 target executors pay for Ethereum gas out of their own funds, without automatic reimbursement from the principal/operational pool.

#### 6.8.3 Execution fees, DA fees, adjustment fees and actual transactions

E→M Executor/Owner’s execute/claim actually pays the standard METIS execution + DA; the source ETH fees are not paid on behalf of others or refunded based on gasUsed. M→E sends standard execution/DA along with a fixed fee for successful messages. L1BridgeHub Owner directly modifies the unit prices of E→M Base/Byte/Gas, while L2Outbox Owner directly modifies the fixed Wei fee for M→E; all operate according to the normal EVM invocation order within the activated and legal allowed domain. The FeeVersion of each source instance is monotonically increasing, non-reusable or re-rotated; the initial version and actual fee rates are initialized; each legal configuration change updates the version, and charging, locking assets, and message commitments use the same snapshot (§5.3.3) for the sending entry point. New configurations are sent independently for reading in the same block or same transaction, and the previously sent amounts/versions and responsibilities are not revised; the sending entry strictly matches expectedSourceDomain and expectedFeeVersion, and the exact msg.value; the quote returns the current domain/version and pricing basis; the upgrade of the same source instance cannot reset or reuse FeeVersion, and the new instance is initialized according to the independent source domain, while the old fee version remains interpreted as the original source instance. Through real historical status, standard transactions, and archive verification, there is no mandatory requirement for a separate historical fee mapping. Measurement/algorithm/allowed domain/identity/payment timing changes follow the inspected Profile. The cost of both currencies and exchange rate risk operations are borne, and batch cost calibration is based on real Proof/Caller; it does not guarantee profit per item or repeated coverage of the same DA cost. The actual ETH payer in L1, the DA Owner in L2, and Executor/Owner are independent, not requiring the same economic entity, and do not automatically distribute or reimburse across chains.

#### 6.8.4 Unearned Revenue and Liability Preservation

Temporary suspension/timeouts/Executor non-execution or permanent disconnection do not automatically waive the E→M fee; it remains a genuine unpaid liability that may linger for a long time and must not be misused for governance purposes. The full historical fee is due upon legal first completion, and earned fees are not canceled due to principal refunds or bridge closures.

#### 6.8.5 Public Enforcement and Charges in Other Directions

E→M: The exclusive execution mode always requires the current authorization from Executor; it cannot be bypassed using historical aliases/wrapper/Asset Claim. M→E: Public Ethereum access allows third-party peripheral services to arrange tasks, but the protocol does not cover gas fees or operate the Vault for the executor; legal historical Claims/refunds are independent of the exclusive execution permissions.

### 6.9 Business Suspension, Governance, and Post-Upgrade Debt

The actual source bridge on both sides and the target Dispatcher maintain the local normal transmission or delivery pause state according to §5.1/§5.4; the Owner can pause/recover and configure the optional Pauser, with the scope being the entire bridge/Generic/asset/direction. A normal pause does not result in TTL refunds, does not cancel receive preparations, and does not automatically synchronize the counterparty; it does not block the legitimate permanent decommissioning process, the established refunds, historical ETH claims, operational Vaults, native requests, Treasury, or entity management, and each entry still executes its own proofing, activation, balance and security invariant. The Owner of the asset Registry/source bridge/target bridge can only register new mappings according to their actual responsibilities, complete the inspected receive/send activation, and the two-stage permanent decommissioning (§5.5.3, §6.7); they cannot bypass the actually activated Profile, BootstrapProof, target receive preparations, METIS fixed issuance/reserves/cross-chain repayments, or P0/P1 access controls. They cannot rewrite historical mappings, any root/terminal/paid, free Minting, or usage bridge principal. The Owners on both sides are independent, and the cross-chain Caller does not automatically have governance rights. Upgrading preserves the already activated instances, old domains/codecs/Caller, historical asset reserves/fees/claims/terminals/paid, and receive preparations; new instances cannot reset old debts. The old bridge plan is not included in the new protocol upgrade.

### 6.10 Bidirectional Epoch-based IMT and Root Authentication

#### 6.10.1 Specification Tree and Identity

Two independent depths of 32, Keccak-256, append-only Epoch IMT. The leaves are derived from the complete Canonical Envelope and domain/nonce according to the specification; node `Keccak256(left || right)`, cannot be exchanged between left and right. The root identity is separate from the initial authentication evidence:

```text
RootIdentity = (SourceDomain, OutboxInstance, CommitmentVersion,
                EpochCapacity, Epoch, EpochStartNonce,
                EpochCount, RootGlobalCount, Root)
RootIdentityID = Keccak256(abi.encode(DOMAIN_ROOT_IDENTITY, RootIdentity))
AuthenticationEvidence_E2M = (AnchorRef, OutboxAddress, historical code/implementation,
                              AccountProof, StorageProof, applicable historical profile)
AuthenticationEvidence_M2E = (AcceptedRef, FinalityEvidenceRef,
                              authenticated checkpoint or historical Account/Storage Proof,
                              applicable historical profile)
EpochStartNonce = Epoch * EpochCapacity
RootGlobalCount = EpochStartNonce + EpochCount
```

RootGlobalCount is the global count associated with the root node, and is not the latest Outbox count during authentication. For sealed Epochs, EpochCount=K, and RootGlobalCount=(Epoch+1)*K; this is derived from the inspected instance and the K specification. When the tree is full but there is no rollover, it has the same RootIdentity as the subsequent sealed root. Authentication evidence may include the actual Outbox globalCount to prove the relationship between the root and the count, without mixing in the root identity. RootIdentityID uses the unique ABI, independent fields, and complete fields specific to smart contract, as described in §10.2; the on-chain cache, Go/Rust/TS, and Executor reuse this identity, and it does not change depending on the specific evidence, Accepted, or TileProfile. The fields, instance, K, Epoch/Count, and Codec are not reused. Historical code/implementation and Storage Layout are authenticated by the evidence and historical Profile. For leaf/tree-empty/tree-full/position/specification count, Solidity/Go/ZK Golden Vectors are required; CL does not create a separate tree.

All Epoch and counting formulas are defined within the domain of a fixed K value and the global SourceNonce within the Outbox instance.

#### 6.10.2 Capacity and Delay Switching

```text
1 <= K <= 2^32
if globalCount == 0: epoch=0; epochCount=0
else:
    epoch = floor((globalCount-1)/K)
    epochCount = globalCount - epoch*K
message n: require n < globalCount
    messageEpoch = floor(n/K)
    leafIndex = n % K
```

A full tree remains the current root. The next successful append atomically seals the old root in `sealedEpochRoots` and starts a new Epoch. With K=4, count=4 means Epoch 0 has four leaves. After appending nonce 4 successfully, count=5 means Epoch 1 has one leaf. A reverted append neither switches Epochs nor increments the nonce. K=2^32 requires a field wide enough to represent the full count. Reject uint64 global count or nonce overflow without wrapping. K, the full SourceDomainDescriptor, SourceDomain, message and commitment versions, and tree commitment rules are immutable within an Outbox instance. Any change requires a new instance and SourceDomain through validated activation, starting at count zero. Permanently close the old instance to new appends, retaining its final roots and count, outstanding message obligations, and historical Caller identities. The new instance must meet the activation gates for the applicable direction and version (§5.5.3), maintain a single active source, and satisfy historical redemption safeguards in §6.7.1. Validate Codec and Layout changes using the historical Profile. A layout upgrade that preserves commitment semantics and identities can retain the existing instance. EndBlock commits root and count without an additional Epoch field. Permanently closing an Outbox preserves all sealedEpochRoots and its final currentEpochRoot/globalCount, including a partial Epoch or a full Epoch that has yet to roll over. Closure neither fabricates an append nor resets the nonce.

Fresh Genesis fixes an initial instance and an optional successor for each direction. The successor inherits the chain and network identities, message and commitment versions and directions from both ends, while independently configuring the instance ID, K, and switch execution block number. L1 is bounded by the source block number; L2 is bounded by E, with CL-only heights inheriting the previous full execution anchor. Starting from the switch block, the only permissible source for additions is the successor. CL, snapshots, interval replay, and L1Settlement select acceptable domains based on the E of the authentication anchor. The count within the same domain is monotonic, and the root with the same count remains unchanged; switching can start with a zero count in a new tree. Enabled predecessor functions must first prove that the successor has the same function ready at the target; assets are checked item by item according to the same mapping commitments. Each instance assigns a nonce starting from its own zero count. Old domains retain the Epoch, the last partial root, counts, and retired records, with deliveries and refunds using the original envelope domain.


#### 6.10.3 Bidirectional historical root authentication and permanent caching

| Root | E→M Solidity | M→E Solidity |
| --- | --- | --- |
| Current Epoch | L1Origin has applied StateRoot → Historical Outbox AccountProof/Code/Implementation/StorageRoot → Current root/count StorageProof | Specified the accepted-finalized authentication Outbox checkpoint current root/count |
| Save as Epoch | Currently available: L1Origin StateRoot → Complete historical Account/Storage MPT → sealedEpochRoots and standard sealing count | AcceptedEVMStateRoot → Outbox history Account/Code/Implementation/StorageProof → sealedEpochRoots and specification sealing count |
| Shut down the instance finally, Epoch | The final root/count of the old instance and historical identity are available under the current L1 authentication status. | Specific Accepted-finalized EVM Root/authentication checkpoint: final root/count of old instances and historical identity |
| Verified RootIdentity | In protected EVM Storage, the previously strictly certified complete immutable root identity is preserved. | Same unchangeable root identity that has been specifically accepted-finalized certified. |

The initial authentication must fully verify the binding between the evidence and RootIdentity; the agent CodeHash cannot replace the historical implementation address/CodeHash with the actual Storage Layout authentication. Agents that cannot authenticate the historical implementation and layout cannot be considered as active authoritative sources. Rejection of incorrect domains/instants/code/versions/K/Count/Epoch/Anchor/StorageRoot, cross-anchor concatenation, administrator setRoot, caller self-reporting, and cases where the block has not applied a candidate Anchor. A valid RootIdentity can be cached permanently and reused across different valid Anchors; the cache only authenticates immutable roots and counts, without indicating current pauses, reserves, Executors, consumption, current decommissioning status, or unassigned state. For M→E initial authentication, it must prove a specific Accepted-finalized status; the cache retains its traceable authentication identity. When a valid complete RootIdentity is encountered later, there is no need for re-submission or verification of the same historical Finality/MPT evidence. The preimage of the initial authentication must be recoverable over a long period; the cache includes actual transactions in the chain, and changes in Metis state are included in the complete ZK, without consumption or revenue generation.

```text
AuthenticateRoot(direction, rootIdentity, evidence):
    verify full immutable identity and applicable historical domain
    if validAuthenticatedRootExists(rootIdentity):
        reuse certified identity
    else:
        require approved evidence verification route enabled
        if direction == M2E: verify concrete Accepted-finalized
        else: verify applied L1Origin identity
        verify historical root authentication against rootIdentity
        cache authenticated rootIdentity
    return authenticated rootIdentity
```

Both directions first authenticate the entire RootIdentity and all members, then check the current execution conditions item by item. A valid cache hit does not require the Verifier route to be enabled during the initial authentication; deactivation only blocks new authentication, but does not automatically revoke existing valid checkpoint, AcceptedID, and RootIdentity. If a security incident proves that the authenticated fact is affected, it will be handled according to the protected protocol, and ordinary Owners are not allowed to clear the cache or modify historical Accepted/paid entries. A valid cache hit only replaces the immutable historical source proof that has been authenticated, but does not replace the current member proof, current permissions, suspension, decommissioning, reserve, terminal state, and paid checks. Root authentication can be submitted independently during transactions in a valid WAITING or terminal state return, without generating new consumption or revenue; when there is an invalid proof, protocol error, or outer rollback, any new cache writes within the rollback range must be revoked. Caches that have been submitted in advance are not affected.

When L1Origin is in an eviction state with no cache, priority is given to retrieving from the currently available L1Origin certified old archived root, the current Epoch, or the last Epoch that has been permanently closed. No general recovery for any historical Anchor is provided. Each valid old message must maintain a verifiable member path, but it is not guaranteed that any old intermediate IMT Root or any old Anchor can be permanently accessed. For instance replacement/upgrade/closure operations, the code/layout, root, and count valid proof paths of the old instance must be preserved under the current certified state, or a valid cache sufficient to cover the old message must exist. No pre-registration or offline archive is required for each message. If it cannot be proven that the uncached old message can still be executed, the corresponding activation/upgrade/closure is blocked, and it is not marked as consumed or failed.

#### 6.10.4 Consistency Acceptance

Empty/Full/First and Last Leaves, Next Leaf Rollover, Cross-Epoch, Source Rollback, Count Bitwidth, Normalized RootGlobalCount, Last Epoch, Fully Historical MPT/Proxy Implementation, Error Domain/Instance/K/Count/Anchor, Cache Binding, Recovery of Evicted and Uncached Old Messages, Actual Solidity Gas/Receipt/DA vs. Complete ZK. V46/V47/V50/V52/V77 are applicable for testing;

### 6.11 Contiguous Range Proof for Continuous Messages

#### 6.11.1 Proof Objects and Domains

The support range of continuous k>0 leaves of RootIdentity, same as Epoch and same authentication, is proven by Single Leaf Proof. d=32, starting s, requires `s < epochCount` and `k <= epochCount - s` (anti-overflow); each leaf recalculates the complete Envelope, nonce=`epochStart+s+i`. Bounded number of messages/preimage/auxiliary nodes/CPU/IO/Gas/ZK. Cross-Epoch segmentation is mandatory; RangeProof only authenticates members, does not prove execution or refunds, does not omit original messages, and does not mix different RootIdentity.

#### 6.11.2 Auxiliary Nodes and Validation Rules

```text
known = {s+i: CanonicalLeafHash(fullEnvelope[i]) for i in 0..k-1}
for level in 0..d-1:
    next = {}
    for each pair intersecting known, by increasing left index:
        use known children when present
        for missing child: consume next auxiliary hash at its derived position
        next[parentIndex] = Keccak256(left || right)
    known = next
require exactly all auxiliary hashes consumed, exactly one root remains
require root == authenticated RootIdentity.Root
```

Auxiliary positions are derived uniquely from (d,s,k), in ascending order of bottom-up, same-level index; left and right are fixed, and parents are deduplicated; arbitrary path flags, omissions/redundancies, misordering, or transposition are not allowed. V1 requires an auxiliary hash with a specification for empty subtrees; omission/compression requires a new Profile. The number of auxiliary elements ≤ 2d (d=32 is a conservative value of 2048 bytes), and verification has an O(k+d) hash cost; for 64-alignment, when s and k=64, 26 hashes = 832 bytes, excluding the original text/state proof/business. The batch threshold is based on empirical results.

#### 6.11.3 Two-way Solidity batch execution per message

- E→M: Verify the entry and capture ordinary transactions of the current Registry executor. First, follow §6.10.3 for a complete source/RangeProof/single-leaf verification, then check the final state/settlement/decommissioning/waiting/complete resources one by one in the verified order, and apply §6.5–6.8; the total ETH Wei income from all new legal final states is accumulated in a unified ledger; the execution order follows §6.5.4.
- M→E: Public Ethereum ordinary transactions (allow wrapper/multicall). Follow §6.10.3 for initial authentication, specific Accepted-finalized, and RootIdentity, or use a legitimate permanent cache to verify all members. Each legitimate target is a CALL/Asset. If the real Generic fails, it can continue after reaching a final state. If it has reached a final state or is in a legitimate block, it will not be executed. The public does not obtain the Caller permission or operating funds.
- Two-way: Reject duplicate inputs within a batch, misaligned/reordered/mixed counts; across Epochs, process in true input order; enforce activity locks across entry points, restore context item by item, and ensure mutual exclusion between permanent consumption and payment. Invalid proofs, protocol mismatches, or insufficient outer layers will roll back affected batches; outer-layer failures will revoke all newly added caches/assets/Caller/terminal states/returns for the transaction; independent system transactions must not be forged. The success of a single proof or a range of proofs does not constitute proof that the target has been paid.

#### 6.11.4 Acceptance Scope

k=1/0, Alignment/Non-alignment, Left/Right boundaries, First/last leaf, Auxiliary nodes fully consumed, Count overflow, Tampering/Rearrangement/Repetition, Across Epoch, Misanchored/Historical code, Recovery after eviction, Real regular transaction Gas/DA/Receipt, Executor/Owner rotation, Full-fee Earn/Claim/Mint, Public M→E and real Ethereum Finality, Caller isolation and layer-by-layer Gas, Real target failure state and outer rollback, Actual asset reserve/regular refund/Permanent payment are mutually exclusive. For detailed acceptance cases, see Appendix D (§10.6 is the classification index). Actual proof/Gas cost, not textual estimates, determines the resource limit.

### 6.12 Executor Independent Service and Cross-chain Proof Data

The under-the-floor project is defined as [Executor specification](../executor/README.md) V1.0.5. The unified Go program operates independently in two directions: E→M for active execution; M→E for active indexing, building, and publishing Proof materials, with the public client either executing independently or optionally authorizing submission (disabled by default). Both directions reuse incremental IMT, Proof Builder, Batch Builder, and TxManager/Signer for implementation, as well as independent accounts, Nonces, tasks, budget, and recovery. The E→M index is based on the real Ethereum Finalized, while the M→E index is based on the CommonHead from the verified common commit. It uses protected nodes/archive interfaces and does not directly access node CL/EL DB. It includes independent Pebble v2 durable records without adding protocol-level message-based cursors.

M→E adopts Immutable Tiles + Incremental Updates + Client-side Proof Construction: Fixed Keccak nodes at h=8, Level 0/8/16/24, independent width addressing for Raw Binary and Partial Tiles, permanent object storage + CDN; new authentic RootRef is published in Epoch format, and is made public only after the specific Accepted-finalized and complete materials are available; historical snapshots and closed instances must have a recoverable last root. RootIdentity is separate from the evidence; RootRef/TileProfile are off-chain objects; Go/TS SDK dynamically assembles the original §6.11 Proof based on the specified RootRef, without changing on-chain IMT, ABI semantics, message identity, paid or complete ZK. The Accepted Finality Proof reuses DA/ZK, with active preparation and on-chain authentication as needed. CDN/object services do not replace the true historical authority; invalid old paths can recover legitimate historical messages according to §6.10.3.

E→M Scheduler skips WAITING, performs real-time settlement for each message, and uses Gas/DA drivers for batch processing; the dual-chain TxManager first performs a durable signature before broadcasting, with each account being processed individually without being included in the transaction. Processing includes replacement/Reorg/cancellation. Supports Local Keystore and AWS KMS. Single-instance signing, with optional hot standby; Owner permissions are isolated. Provides a index for bidirectional refunds, and Proof/submissions can be done as needed. Claim only includes queries/settlement and unSigned constructions. No automatic cross-chain reimbursement, independent charging contracts, or permission changes. T25 and EX01–EX16 comply with §5.5.3/§10.4 for joint acceptance; service downtime does not interrupt legal NORMAL, and no refunds or mandatory inclusion are generated.

---

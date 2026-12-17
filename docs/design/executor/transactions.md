# Scheduling, Signing, and Reconciliation

[Executor and Proof Data Service Specification](README.md) / [Design Audit Index](../README.md)

Track the working account, nonce, replacement, and final cost attribution for the two-chain transactions.

Implementation entries: [executor/scheduler](../../../executor/scheduler) / [txmanager](../../../txmanager) / [internal/signing](../../../internal/signing). Development evidence: [M7 Real Transactions and Independent Wallets](../../plans/m7.md#real-transactions-and-standalone-wallet) / [M7 Network-Mixed Scheduling](../../plans/m7.md#competing-l2-deliveries).

## 8. Message scheduling and adaptive batching

### 8.1 E→M Automatic Scheduling and Message Status

Scan messages with continuous indices and valid authentication paths in the order defined by SourceNonce; each message is treated as an independent entity, legal pending items or in-transit items can be skipped, and subsequent messages can continue. Multiple instances and Epoch use a bounded fair round robin mechanism, with the earliest available item prioritized (within the same level based on nonce); low-cost items are not permanently starved based on revenue. The scanning cursor is only locally accelerated, and periodic checks are performed to identify missed items and items whose timeout has expired. Ready/Waiting tasks are reconstructed from authoritative target states and durable journals; it is not assumed that prior consumption occurred based on task completion or the maximum nonce executed. Local scheduling reservations and atomic updates for each MessageID are handled separately; late workers cannot overwrite new states. Versions replaced by the same nonce still reflect the same business intent.

| Local Logic Status | Behavior (not a chain-based enum) |
|---|---|
| `INDEXED` / `WAITING_SOURCE` | The original text has been obtained; awaiting legitimate root coverage and evidence; L1Origin is not applied or has been deprecated, please reselect. |
| `READY` | Under current local conditions, the execution task can be created, but it cannot be guaranteed to still work when included. |
| `RESERVED` / `IN_FLIGHT` | Durable association with TxIntent/all signature versions; no new nonce allocated until resolved |
| `WAITING` | Actual or pre-verified legal waiting period, with details of the reason and the recheck deadline; no consumption, no Earn |
| `NoExecutableTarget` (local stop reason) | The E→M indexed worker stopped retrying an unreserved Generic message under its configured wait policy. The message remains deliverable and its locked fee awaits on-chain settlement. [Worker configuration](../../../cmd/metis-executor/transactions.md#waiting-for-a-generic-target-to-deploy) |
| `TERMINAL` | According to the specific authentication objectives of Storage, the actual implementations are `SUCCEEDED` / `GENERIC_FAILED_FINAL` / `FAILED_FINAL`; for asset failures, refer to the refund index. |
| `UNAVAILABLE` / `QUARANTINED` | Missing credentials, suspected protocol error, abnormal reserve, or local failure; waiting for recovery/isolation alarm, not an on-chain final state |

After a successful real transaction is processed, verify the authoritative consumed/outcome values and necessary RefundEntitlement/Earn records per MessageID; a successful outer-layer Receipt must not mark WAITING or skip all entries as a new final state. Only when a genuine Generic target REVERT/OOG is detected and the outer layer is successfully submitted will it be classified as `GENERIC_FAILED_FINAL` (with no retries or refunds). Outer-layer REVERT/OOG, invalid Proof, Caller/Adapter errors, or insufficient Gas are not considered business final states; legitimate retirement branches are checked according to the main specifications and are not obscured by ordinary delivery pauses. Simulation failures shall not establish a final state, and genuine Generic failures should not result in permanent discarding or intentional reduction of target Gas usage. Insufficient Reserve constitutes a security incident, requiring isolation of affected assets/mappings without granting refunds. The E→M target utilizes truly committed Storage, and Earn/Claim operations do not wait for Accepted-finalized status; the current soft final state for L1 execution and refunds can be reverted with L1 Reorg, but once truly finalized, it cannot be reverted (conflicts are halted).

### 8.2 Events and Bounded Retry

| Reason for delay | Re-trigger Trigger |
|---|---|
| L1Origin: Not covered yet; historical root/Proof is missing | Applied Anchor changes, authentication material recovery, scheduled recheck |
| Target code is not ready, paused, or has changed in status | Target block/event notification and actual Storage/Historical Fork code condition recheck |
| Reserve is insufficient | Security Alert, Actual Reserve Recovery, and Manual/Inspected Recovery |
| Operator rights revoked, insufficient account balance/budget | Legal Registry rotation, replenishment, budget/fee recovery; stop new signing for affected accounts |
| RPC/IO/Network Issues | Bounded exponential backoff, jitter, alternative authentication data source, periodic recheck |

Maintain a persistent due-time index with limited concurrency, per-round budgets, and maximum backoff intervals; avoid hot polling and full scans. Recheck the actual status and durability limits in case of missed events, clock anomalies, or restarts. Do not adopt a strategy of automatic failure/deletion after a maximum message count; continue categorizing and waiting once operational alert thresholds are exceeded, as forced inclusion or execution by deadline cannot be guaranteed.

### 8.3 Batch Builder

```text
SelectReadyMessages -> ResolveAuthenticatedRoots -> GroupByEpochAndRootIdentity
    -> SplitContiguousRanges -> BuildFullProofs -> ComputeResourceEnvelope
    -> SimulateAtPinnedTargetView -> FinalizeBatch -> TxManager.Submit
```

The same Range contains only complete consecutive Envelopes with the same Epoch and RootIdentity. For example, 102, 104–106, and 108–109 are three separate single-leaf/RangeProof items. If the ABI supports multiple segments, they should be combined into a single transaction in a fixed order. Duplicate MessageID, position jumps, or implicit reordering are not allowed across ranges. If the ABI only supports a single segment, they should be submitted separately without bypassing the contract through guesswork interfaces or wrappers. The Dispatcher processes verified members in order. Members already terminal at inclusion are skipped. The worker reconciles their stored outcomes with zero newly earned fees in its receipt. Legal waits remain unconsumed. The actual behavior of Generic/Asset/Caller and the inheritance of the main specification §6.5–6.11 from cross-entry locks do not require additional independent system transactions.

- The adaptive batch is constrained by specific parameters from the actual historical Profile, such as individual Gas cap, block limit, calldata/trade size, MPT/IMT/Finality verification costs, message content/quantity, first Caller deployment, cold/hot access, EIP-150 layer-level sufficient forwarding and applicable EIP-7702 parsing costs, bounded returns, and safe exit/Earn write resource constraints. The source has a maximum valid single message with an executable path; if it cannot be closed, it is considered an implementation/configuration error, and the message is not deemed illegal. Estimation and simulation must include a real outer call structure, and the batch should not be reduced by freezing targetGasLimit.
- L2 is separately counted as an additional fee for the standard Execution Gas and the specification DA Meter (not part of GasLimit). It is used to check balances, applicable history/current execution, and the DA limit. L1 is included in ETH Gas and the independent pre-fork transactions required for authentication; it does not replace network fees with message service fees. It can be expanded/split based on resources, with bounded collection wait times and independent Timers. A single valid message will not always wait indefinitely due to the pursuit of batching.
- In the fixed authentication target view simulation, record the pre-check reasons, upper limit of Gas/estimation, and version. Before signing, review the current root cache/permissions, business status, balance/budget, and ABI. The simulation may differ from the actual result due to changes in status. E→M must be checked against §5.2 to determine the new Anchor that may be applied in the next actual NORMAL BeginBlock, as well as the eviction risks of the uncached proof. The success of the simulation does not mean that the historical records will be used when it is actually incorporated. Generic CALL is still a legal service path in the case of a real failure. The outer rollback is based on the actual status; after identifying the cause, select a root again, reduce the batch size, or isolate the faulty items. Do not blindly resend the same permanent error or treat failure as already executed. Keep the original signing text and each actual business result. When it is actually incorporated, settle Gas/DA according to the agreement.

### 8.4 M→E Execute on demand

Do not run the automatic consumption queue; automatically maintain messages, Tiles, authentication materials, and RootRef. The user specifies the MessageID/nonce range, and the SDK or on-demand service uses the Batch Builder to construct a complete transaction plan for signing (if necessary, includes pre-authentication with Accepted Finality, root authentication, and execution). The client can construct the plan independently without using the Executor online service. The optional submission is disabled by default; when enabled, it must follow the authorization and budget requirements in §10/§13, reconstructing calldata and verifying original elements such as payee, Caller, target, amount, and frozen Gas based on a legitimate message identity. It does not accept any target, any calldata, or transfer instructions, and does not modify the message on behalf of the user. Self-execution by the user does not require this operational authorization or Executor on-chain role. The independent L1 and L2 TxManager can progress simultaneously, and any pre-dependent constraints only apply to the corresponding tasks.
## 9. Dual-Chain Transaction Manager

### 9.1 Shared Libraries and Coordination Domains

For sharing purposes, Go `txmanager` coordinates accounts and `internal/signing` signs frozen requests; the DA Tool is reusable and does not depend on Executor business or DB. `NonceDomain=(ChainInstance, ChainID, SenderAddress)` includes actual network instances/Genesis; legacy signatures with the same ChainID can still be replayed on the old chain, and offline isolation does not affect the EVM signing domain. Deployment should avoid reusing work accounts/signing capabilities across old and new chains, and legacy signatures should be handled according to the main specification G-H. Each domain has a fencing local coordinator; normally, there is a maximum number of transactions not included in the transaction (this counts as one transaction in the multi-substitution version of Nonce); the next Nonce can be assigned only after actual inclusion, without waiting for finalized status. Two domains operate concurrently. Other processes/human wallets must not share accounts with the same coordinator; a default independent work account is used (L1 DA Publisher, Prover, L1 Execution Account, and L2 Operator are separate). V1 uses ordinary activated EVM signing transactions, with EIP-1559 being prioritized; the protocol permissions of the contract Operator remain valid, but direct EOA signing with local Keystore/KMS cannot impersonate the contract msg.sender. Verification of the contract call adaptation is required for use, and arbitrary contract wallets are not supported by default.

### 9.2 Transaction Intent and Signing Preimage

```text
TxIntent = (IntentID, NonceDomain, Purpose, historical/target Profile,
            ordered immutable business identity / MessageIDs or proof dependency,
            destination, value, policy and authorization reference)
SigningRequest = (IntentID, nonce, version, exact unsigned transaction bytes or
                  canonical full signing fields, signing digest, sender, key identity)
SignedVersion = (SigningRequest, exact signed rawtx, TxHash, fees, gasLimit,
                 proof/root identity, broadcast attempts, observed inclusion)
```

Compute IntentID as Keccak-256 of RLP `[tag, genesisExecutionBlockHash, chainID, sender, nonce, purpose, profile, authorization, to, value, identity]`. For `METIS_EXECUTOR_TX_INTENT_V1`, identity is the ordered list of MessageIDs. For `METIS_CANCEL_TX_INTENT_V1`, identity is the original IntentID. For `METIS_DA_TX_INTENT_V1`, identity is `[network, targetKey, batchID, index, versionedHash]` using the settlement target key from `da.SettlementTarget.Key`. Embed each identity as its RLP item. Gas prices, gas limits and replaceable proofs belong to the signed version. Verify every signed field, digest, recovered sender and sidecar before persisting a broadcastable version. Cancellation requires independent permission for a zero-value self-transfer. Owner operations stay outside the working key interface.

```text
PersistIntent + reserve nonce atomically and durably
    -> persist exact SigningRequest before signer call
    -> sign (sign-only backend)
    -> verify result; persist exact SignedVersion with sync
    -> broadcast persisted bytes; persist attempt / response
    -> reconcile from authenticated chain view
```

There are no distributed transactions in signing, network, or on-chain execution. The signer must not broadcast on its own. If the signature response is lost and confirmed by a controlled boundary as not being persisted, exposed, or broadcasted, the same durable request can be re-signed; the same signature bytes are not guaranteed. Persisted, broadcasted, or potentially broadcasted versions must be recovered from the Journal to obtain the exact rawtx, without guessing the TxHash through re-signing. For unknown broadcast responses, they are treated as potentially sent, and the original value is retained. It is not allowed to determine whether the transaction has been included or the business is completed based on timeout, `already known`, `nonce too low`, or `pending nonce`.

### 9.3 State Machine and Real Chain Alignment

```mermaid
stateDiagram-v2
    [*] --> Prepared
    Prepared --> NonceReserved
    NonceReserved --> Signed: persist exact rawtx
    Signed --> Broadcast
    Broadcast --> Signed: validated same-nonce replacement
    Broadcast --> Included: authenticated canonical inclusion
    Included --> Confirmed
    Confirmed --> Finalized
    Included --> Broadcast: L1 reorg / reconcile
    Confirmed --> Broadcast: L1 reorg / reconcile
```

A lagging Ethereum finalized tag pauses spending and preserves the saved checkpoint. Require a view reaching the checkpoint before comparing its canonical hash. A confirmed hash conflict freezes the account even when the tag lags and nonce ownership appears unchanged.

`Confirmed` is the local policy; L1 `Finalized` refers to the actual Ethereum finalized history, while L2 represents the corresponding actual E/H that has been specifically accepted-finalized covered and matches the real history. L2 is normally included as part of the jointly committed real NORMAL (not TxPool or candidates), and does not introduce automatic L2 Reorg. When receipt.status=0, the nonce and network fees are actually consumed (if included in the real chain), but no new bridge final state is created; when status=1, the actual storage must be checked message by message. Observations of the latest canonical L1 chain can be rolled back, and the conflict between truly finalized authentication facts triggers a safe stop.

Restart, unknown broadcast, nonce exception, RPC connection loss, or new View: Fixed authentication target view, read the actual account nonce, all known versions of transactions/Receipts, and the actual canonical block identity, verify the true transactions occupied by the nonce (scan authentication history/archive if necessary); cannot proceed with a single pending value or consider unknown occupation as successful. One of the known replacement versions is included for subsequent verification of actual business state, permissions, and remaining tasks; the old version may still be included even if replaced. If there is unknown external transaction occupation or the Journal/history is incomplete, freeze the account for a new signing and alert, only continue after recovering the true occupation and all affected message states, no automatic nonce jump. Can replay the durable original bytes or replace according to rules. When authorization expires, stop new signing/active broadcasting and automatic replay per §9.5, check old in-transit transactions, which may still be included or truly rolled back; a legal new Operator uses independent authorization/coordination domain for re-verification.

A head below a recorded inclusion height cannot establish removal. Keep the journal cursor and canonical charges until a pinned view supplies a different block hash at that height. Apply this rule to external occupations and local transactions alike. If the observed nonce is below the initial account baseline, suspend submission and resample without recording a new unknown occupation. Resume only after the normal chain, nonce and pool checks succeed. Existing freezes remain binding.

Persist the nonce, height and block hash of an unknown occupation. A reorg can move the lowest unknown nonce. Update the freeze to that position even when its reason is unchanged. If the occupation disappears, only an explicit Ethereum reconciliation can clear the freeze after checking the canonical cursor, pending attribution, finality and removal of the recorded head. Require a pinned head at or above the frozen height and a different canonical hash at that height. A shorter RPC history leaves the freeze intact. A history conflict stays frozen.

For each nonce between the canonical cursor and the pending nonce, require a pending transaction hash matching a durable broadcast attempt. Pause active sending on a discrepancy and continue observing. A positive pool lookup suppresses automatic rebroadcast after an ambiguous RPC response, including when the hash first appears during the final reconciliation before submission. An explicit operator replay can still send the saved bytes. If the hash disappears, wait for the absence backoff before replay. A lost replay response preserves earlier acceptance evidence even when the hash was never observed in the pool. Only canonical evidence can establish consumption. Resuming an interrupted automatic replacement requires current replacement permission even if the signature was already saved. Resume the exact request without another fee bump. For an interrupted manual replacement with no returned signature, require a fresh replace operation ID targeting the preceding signed hash and recheck the frozen request under its original authorization and signing attempt limit. Reusing an operation ID only reads its recorded result. For a stale accepted transaction missing from the pool, prefer an eligible automatic replacement over replay so a failed preflight of the original proof cannot prevent proof renewal. If an automatic replacement exceeds a unit price, maximum network fee, budget or retained balance limit before the signing request is persisted, evaluate replay with replacement disabled. An authorization, identity or simulation failure cannot trigger this fallback. Require current replay permission, pool absence, backoff, remaining attempts and sufficient execution and Blob fee caps. Recheck the saved call through normal simulation and spending controls. Manual operations and persisted signing requests retain their original action.

L1 Reorg may revoke multiple subsequent nonces, pre-authentication, and soft final states; rebuild the canonical nonce and inclusion records, while all potentially valid historical signature versions remain intact. Priority is given to the lowest unresolved nonce, and new allocations are suspended until the normal inclusion mode is restored. For tasks that depend on revoked authentication, root cache, or permissions, a recheck is performed to restore previous dependencies; if subsequent signed transactions block the required nonce, the original responsibility is first removed via controlled replacement/cancellation or real inclusion, without silently changing business intent. L2 External FinalityTracker performs a rollback of non-rolled execution/nonce/final states that were installed together. Historical conflicts of real authentication cannot be handled automatically via a standard reorg.

### 9.4 Replacement, Cancellation, and Prerequisite Dependencies

Standard nonce fee bump is determined based on the locked node transaction pool rules and the real cost market, subject to time, number of times, budget, and priority fee caps. The replacement of fees for each re-verification of rights, resources, and balances is not guaranteed to succeed. Sender/Chain/Nonce/To/Value/and the order of message collections are preserved; GasLimit can be adjusted through sufficient resources for re-verification, while fee cap/priority fee changes according to strategies. Usually, calldata remains unchanged; for E→M, when L1Origin is evicted, or the legitimate root/proof or cache path changes, it is allowed to maintain the fully frozen business intent, update the Proof, and re-verify the nonce replacement; for M→E, if the authentication path also changes, only the update of legitimate evidence for the same business and target is allowed. All versions are independently persistent, without assuming that new broadcasts automatically revoke old versions; the originally signed bytes are not modified. When the budget exceeds the limit, it waits/alerts, but does not automatically reduce targetGasLimit, skip messages, or mark the state as terminated.

Keep the proposed MessageID, reservation and due key together on I/O retries until nonce ownership is known. When a Prepared transaction takes the same nonce for other messages, verify the saved proposal against the indexed envelope and release that provisional binding. This applies both before and after inclusion. When the account is unfrozen, detach a provisional row if the current nonce has no journal entry or if explicit reconciliation proved external consumption with no local signing request. Update the due key and reserved batch in one durable write. A retry carries forward only the nonce still held on disk. Moving a batch invalidates its remaining scan candidates. Release an unsigned row only if its exact due key still holds that nonce. A confirmed binding requires membership in the journal intent. A changed envelope or unexplained mismatch stops the scan.

For a single Indexed message or a batch, exact replay and interrupted signing reuse the frozen calldata and proof. Only initial submission and new replacement require fresh proof construction. Preview and execution both check the existing reservation for an exact retry, including the current DA estimate against its frozen reserve. A new version requires its own reservation.

When recovering a signed E→M batch, keep every message in its original order. Before applying a manual Indexed rebroadcast or replacement, reconstruct the signed positions, release stale reservations and set the batch retry deadline. Released positions must be due before the deferred batch even when the discovery window contains only one row. A new Indexed replacement rebuilds the authentication and membership proofs from the signed envelopes at the current applied origin, preserving the original message order, destination and nonce. Preview leaves the index and scheduling state unchanged. A public delivery may already have settled a member at the pinned head. If at least one member still needs delivery, recheck readiness and principal reserves for the outstanding members and apply the local signing and spending permissions and fee budget to the entire transaction. If every member is terminal, the worker waits for inclusion or an independently authorized cancellation.

Controlled cancellation is not automatic by default: When the operator has explicit authorization and still complies with the protected signature policy, standard nonce cancellation is allowed (e.g., zero-value self-transfers cannot carry any business call). If the cancellation signature is missing, require an explicit retry with a fresh operation ID, original intent ID, nonce, latest one-based version, signing digest and the same independent cancellation authorization. Retry at the saved fees within the signing attempt limit. Only an explicit rebroadcast naming the original intent ID, nonce and latest signed cancellation hash may replay a cancellation. Recheck the independent permission under the same cancellation authorization and use the stored signature without a fee bump. Cancellation itself requires gas, and there is no guarantee of being prioritized for inclusion; verify the actual version usage and all associated MessageID. Unconsumed items can be rescheduled, and cancellation cannot be used to claim failure/reimbursement. If permissions are revoked, no new bridge execution will be signed; cancellations are processed based on the actual account's legal permissions and separate operation approvals. Unsigned drafts that are confirmed not suitable for broadcasting can be safely released from the reserved space; signed or unknown in transit cannot be released based on TTL.

M→E can be executed on demand following the `authenticateAcceptedFinality -> executeMessage(s)` (including root authentication) dependency order; existing caches can skip the corresponding steps. The current actual specification can be incorporated before attempting further steps, without waiting for the pre-transaction to be finalized; when Reorg is used for cancellation, a review and recovery process must be carried out. Merging the original entry points is only possible when an approved ABI/wrapper and a single resource permit are in place; the actual registration by HistoryRegistry and the specific Accepted-finalized proof cannot be bypassed. The completion of a task is confirmed by authoritative on-chain facts, not by local signature or broadcast responses.

### 9.5 Expiration of submission authorization and responsibilities for signed transactions

The operational authorization for `TxIntent` is a local expenditure permit, not the on-chain validity period for EVM transactions. When the authorization is revoked, expired, modified, or a request is canceled, the new signing for this task, normal fee replacement, Proof update, initial active broadcast, automatic replay, and subsequent dependent transactions are frozen in a durable manner within the same authorization/Nonce coordination domain. Re-verification is required before signing, before calling the signer, and before broadcasting. The late Worker will be rejected through a level of denial. Already sent Sign requests or broadcast requests cannot be assumed to have been withdrawn: delays in the signing response must be checked, and the exact signature must be saved or the unexposed fact must be recorded, and it cannot be used as a new active broadcast. If the broadcast result is unknown, it should be treated as possibly sent. It is not possible to revoke signed transactions by deleting the Journal or releasing the request ID.

For any rawtx that has been broadcast, exposed, or for which broadcast cannot be ruled out, continue to monitor all replacement versions, the true canonical nonce/transaction/Receipt, the current message/refund status, and the potential maximum expenditure; even if services are discontinued or authorization has expired, older versions may still be included first or become valid again after L1 Reorg. Continue to account for the risk reserves associated with the respective nonce and authorization; do not consider them failed, refunded, unspent, or assign the same nonce to unrelated tasks due to timeouts/revocations. Unsigned drafts that can be proven to have no potential signing/broadcast responsibilities are released in accordance with §9.4 for security reasons, while other responsibilities must be released only after true inclusion, controlled cancellation via independently authorized same-nonce processes, or verification that they are not exposed externally and lack in-transit signatures/broadcasts. Cancellation incurs actual costs and requires separate operational approval and budgeting, and must not be carried out based on the original expired authorization or automatic retry strategies; continue to monitor for the possibility that older versions may win. Responsibilities and budgets for reconstruction after reorg may be established, and old signatures should not be discarded prematurely just because cancellation inclusion was observed.

If it is later necessary to resume the original service, obtain a valid authorization again, verify the actual on-chain status and original intent, and permanently record the new permission; it is not permissible to assume an extension of the old authorization, unfreeze the service, or bypass existing nonce requirements. Legitimate members of the public submitting requests are not subject to the operational authorization restrictions imposed by the Executor.
## 10. Signatures, Deployment, and Budget

### 10.1 Two Formal Signature Backend Options

| Backend | Implementation Baseline |
|---|---|
| Local Keystore | Metis Keystore V1 file with a local secp256k1 key; protected for both production deployment and development; private key decryption is only allowed within necessary processes, with restrictions on file/process permissions, password secret, secure backups, and log leakage |
| AWS KMS | Asymmetric `ECC_SECG_P256K1`, `SIGN_VERIFY`, fixed Key ARN; AWS SDK Go compatibility, private key not exported; `GetPublicKey` / `Sign` and other necessary permissions, IAM and Key Policy minimized |

`TransactionSigner` must expose `Address()` along with the protected `SignTransaction(ctx, SigningRequest)`; no digest signing should be exposed via regular APIs. L1 and L2 each configure their own backends and identities. Requirements for KMS signing:

```text
keySpec = ECC_SECG_P256K1; keyUsage = SIGN_VERIFY
hash = historical geth transaction signer.Hash(unsignedTx)  // actual Ethereum signing digest
KMS.Sign(KeyId=fixedKeyARN, SigningAlgorithm=ECDSA_SHA_256,
         MessageType=DIGEST, Message=hash[32])
strict ASN.1 DER decode -> valid 1<=r,s<n (secp256k1 order)
if s>n/2: s=n-s
recover candidate Ethereum yParity 0/1 from exact digest and normalized r,s
require unique recovered configured public key and address
attach signature via historical geth signer.WithSignature equivalent
verify exact sender, chainID, transaction fields, low-S and raw bytes/hash
```

`DIGEST` Prohibit KMS re-hashing; algorithm tags must not change the Ethereum Keccak signature digest to SHA-256. When opening the signer, use `GetPublicKey` to verify DER/SPKI, check secp256k1/KeyUsage/Key ARN, public key, and derived address; the Alias can be dynamically changed. Strict r/s range, no trailing DER, after low-S normalization, perform recovery of yParity (if recovery is required before normalization, corresponding adjustments must be made). If there is no valid Ethereum 0/1 recovery result, the signature is rejected. Each durable signing attempt issues at most one KMS Sign request. Disable SDK retries for Sign. The account coordinator alone may authorize a new attempt for the same unsigned request within its limit. Never guess v. Sign according to historical Legacy/EIP-155/typed signer rules to avoid manual errors in chainID/v. KMS non-deterministic signing: restart to re-sign persisted or potentially broadcast original content; handle the timeout, throttling, permission revocation, and key status of the real Sign API separately. KMS does not understand transaction semantics. Implement allowlist, business/cost policies, and fencing via application signing entry/network isolation, and the caller cannot obtain any signature through IAM. Do not treat KMS itself as a Nonce coordinator. In case of KMS failure, Keystore/accounts are not automatically switched. Both backend types require real signing, recovery of sender, transaction inclusion, and security policy testing.

```yaml
# logical config; secrets delivered out-of-band; no literal passwords in config/logs
mode: bidirectional
signers:
  l2:
    type: keystore
    address: "0x..."
    keystore_file: /keys/executor-l2.json
    password_file: /secrets/keystore-password
  l1:
    type: aws-kms
    address: "0x..."
    region: us-east-1
    key_arn: "arn:aws:kms:..."
execution:
  e2m:
    enabled: true
    max_gas_price: ...
    max_tx_cost_metis: ...
    daily_budget_metis: ...
    min_account_balance_metis: ...
  m2e:
    proof_publishing: true
    relay_enabled: false
    max_gas_price: ...
    max_tx_cost_eth: ...
    daily_budget_eth: ...
    min_account_balance_eth: ...
```

### 10.2 Permissions and Revenue Sharing

| Work Identity | Responsibilities / Constraints |
|---|---|
| L2 Operator | The automated worker signs with its configured sender and pays METIS execution and DA fees; normal refunds can be submitted under an independent authorization/budget. |
| L1 Execution Account | Optional M→E/Refund/Required Public Certification; Pay your own ETH Gas, no automatic L1 DA/Prover rights |
| Fee Ledger Owner | Query/Unsigned Claim helper; the accumulated ETH Wei debt belongs to the current legal owner, and the service does not hold its signature rights |
| OperationsVault Owner / Bridge Owner / Upgrade Authority | No access to the work signing agent; independent wallet, multi-signature or governance capabilities; the OperationsVault Owner controls operating funds |
| L1 DA Publisher / Authorized Prover | Independent authorization and accounts; not inherited by Executor; the public authentication portal of HistoryRegistry is operated and registered independently by T21, and can be reused for legitimate public registrations |

Users or third parties can execute in either direction and pay the destination transaction fees. For E→M, the full ETH wei fee earns credit in the unified ledger on the first actual transition to any of the three terminal outcomes (claimable as L2ETH). There is no gas reimbursement, and the worker configuration has no effect on claims; M→E: Fixed METIS source service fees are added to an OperationsVault. Off-chain proving, CDN/cloud object storage, HistoryRegistry registration, Accepted/Root authentication, execution gas, DA Fee are recorded as actual costs and responsible parties; no automatic compensation using principal or existing fund pools, no automatic conversion, no Paymaster/Gasless/extra charge contracts. Disabling optional L1 submission on behalf of users does not block production of public proofs. T21: Configures an independent operator as the payment party and budget for HistoryRegistry registration; supplying registrations does not require proactively authenticating every root on-chain.

Independent chain/account budgets are configured based on the smallest integer unit (METIS wei, ETH wei, Gas price in corresponding currency). They limit single transaction resources/cost total, Gas prices, daily budget, minimum available balance, concurrency and retries. Before submission, it represents the maximum potential expenditure that may still be included in the nonce reserve; if certain parts of the L2 DA do not demonstrate a finite upper bound, the risks are specified as per previous records, and the approved operational reserve is used instead of a fabricated hard limit. For each alternative version of the nonce, the comparable expenditure reserve is taken as the maximum value rather than a sum, with different nonces being summed; factors such as value, GasLimit×fee cap, additional L2 DA budget, and necessary pre-authentication are considered. The daily budget is based on the actual expenses in the canonical history plus pending reserves, and a re-conciliation and re-accounting are performed. There is no signing fee cap for L2 DA (main specification §3.7–3.9), while `maxFeePerGas` only limits the standard execution rate; the actual DA price after signing may change due to future H parent state parameters/L1Anchor or valid Profile. Local `max_tx_cost_metis`, daily budget, and current estimates are not the mandatory maximum total expenditure on the chain. The budget record must be divided into: (a) standard signing transaction resources, which can be constrained by the cost in the signing field/applicable rules (including value); (b) current DA estimation and operational reserve (based on actual Meter for complete transactions, historical/current Profile, current and known applicable configuration limits and safety margins); (c) the maximum DA expenditure that can be demonstrated under all possible future states/Profiles (if not demonstrated, clearly state `UNBOUNDED_BY_SIGNED_TX`, without fabricating a finite hard limit). The current `maxDAGasPrice` only restricts the currently applicable native parameters and does not automatically restrict future governance adjustable configurations. In cases where the applicable scope and transaction measurement for the future cannot be determined, only the explicitly marked local operational risk budget (accepted by operational authorization) or rejection of signing/submission requests requiring strict maximum total expenditure can be used; the estimated/balance/account limit should not be described as a transaction signing fee cap.

For the E→M worker, the account day is the UTC date of the pinned canonical execution block. The day ledger sums actual execution and DA fees included that day and all unresolved operating reservations, including those from earlier dates. Competing versions reserve their maximum per nonce; distinct nonces add. The account must retain its configured minimum balance after all pending exposure. Each authorization ID also caps its lifetime actual fees and unresolved exposure under that ID. A receipt charges the winning version alone. A canonical rollback reverses that charge and restores the pending versions. The nonce coordinator checks the proposed reservation and persists it before signing, and rechecks current limits before active replay.

For native METIS delivery, the worker resolves the actual target mapping and retirement branch at one installed head, then totals the principal to release from the same reserve across distinct messages. If insufficient, the durable incident identifies the source domain, asset ID, mapping version, messages, required amount, available balance, and block hash. Mint and retirement branches do not spend this reserve. Operators request recovery after replenishment. The worker checks remaining unconsumed releases at the current authenticated head before clearing the incident. Other mappings remain schedulable.

Transport failures, including an RPC that exhausts the scan deadline, reschedule the affected message with a persisted failure count and a due time measured from the failure. Speculative batch preparation leaves time for eligible single messages in the same scan. Equal jitter chooses a delay from the upper half of an exponential window, starting at the configured retry interval and saturating at the configured ceiling. Successful rechecks clear the failure count. The outer execution loop uses the same delay rule for transient service errors.

Upon signing, proactive broadcasting, replacement, replay, or changes to the new CommonHead/pricing/configuration/Profile, review the budget and balance. When risks increase, suspend new signing and proactive submissions for affected accounts, retain signed versions, and handle them in accordance with §9.4/§9.5; no guarantee can be provided that old transactions will not be broadcast by third parties or ultimately not included. Actual costs are determined based on standardized inclusion and actual execution/DA fee reconciliation; when actual expenses exceed the allocated amount, record the difference and trigger alerts, stop new tasks exceeding the limit, and reallocate the budget. It is prohibited to truncate actual costs, erase allocated amounts, or fabricate refunds. Distinguish between soft confirmations, actual incurred expenses, pending allocations, and revenue currencies; insufficient balance/excessive costs result in waiting, with alerts issued but no protocol termination/refund generated.
## 11. Refund, Claim, and Operations Reconciliation

### 11.1 Two-way Refund Eligibility and Proof

The automatic indexing target is truly permanent. `FAILED_FINAL + RefundEntitlement` (only when the asset is legally decommissioned in a dual-stage process and not delivered; Generic failures, suspensions, timeouts, insufficient reserves, or disconnections are not valid). Refunds can be structured and submitted as needed, with the default payment to be made by the user. Authorized submission is carried out using the actual source chain, with TxManager and an independent budget in place. Refund proof is based on the protected state of MPT, without the need for additional IMT/Tile.

| Direction | Legal Authentication and Payment |
|---|---|
| E→M | L2 specific Accepted-finalized EVMStateRoot → target bridge history Account/Storage MPT, code/implementation/layout, irreversible FAILED_FINAL + RefundEntitlement → L1 source bridge verifies original Lock/current unpaid amount, and makes actual payment to the frozen refundRecipient |
| M→E | Ethereum has finalized the historical L1 Origin StateRoot → L1 target bridge history MPT/identity/irreversible final state and rights → L2 source bridge verification original Lock/Burn/current unpaid items, paid according to original responsibilities to the frozen refundRecipient |

`BuildRefundProof(messageID, targetView)` Retains the full identity, historical MappingCommitment, SourceAssetCommitment recalculated from the authentication Envelope/frozen mapping per §17.2 of the smart contract section, original amount/frozen recipient, specific historical finality and verified Account/Storage evidence; according to the exclusivity and payment path defined in §6.7 of the main specification, the authenticated history can be reused but the current source paid remains unverified. M→E: When evicted, the old L1Origin re-proves the irreversible rights from the current available authentication state, and any old Anchor cannot be used; E→M: Reuses the Accepted Finality product. If it is readable but unverified or unproven, it must wait; Storage evidence cannot be replaced with Receipt/event. If the refund fails, the true rights are retained, and any earned fees are not refunded; the service has no ability to change the payment address arbitrarily.

The local `TERMINAL_FAILED -> REFUND_WAITING_FINALITY -> REFUND_PROVABLE -> REFUND_SUBMITTED -> REFUNDED` are only derived states; ultimately, the actual permanent paid status and true canonical state of the source bridge must be verified. If the L1 Reorg is not finalized, the corresponding local state is reverted and dependencies are rechecked; distinctions are made between submitted, partially paid, and fully paid states to avoid duplicate payments. Reconstruction is done based on actual on-chain facts and transaction journals, rather than relying on local states for authorization.

### 11.2 Claim Auxiliary and Reconciliation

According to the execution block, query the real `L2FeeLedger` claimableETHWei, the Fee Ledger Owner at that block, actual Earn/Claim/Mint, and transaction fees; the earned amount can be claimed immediately, and subsequent normal transactions by the Owner support full or legal partial claims. `BuildUnsignedClaim(recipient,amountWei)`: Read the current real Owner/claimable, verify non-zero payees and positive ranges, construct an unsigned plan, and prompt to recheck during signing; only the actual legal Owner can sign/invoke. The service does not automatically claim, hold Owner keys, or handle withdrawals such as OperationsVault, or exchange/cross-chain transfer of operational funds; queries and reconciliations can display the real Vault balance/income, external inflows and outflows (separated from historical ETH claims). The ledger state/Claim/Earn is not directly formed from speculative Gas or Receipts; actual on-chain data is reported according to specific blocks and final level.

The bridge funding reconciliation follows the initial state and operational invariant of METIS as defined in the main specification §6.1.2. It obtains the funding evidence and the same dual-chain authentication segment defined in T19 through the configured verification node/archive. Non-recoverable native assets beyond reserves include applicable CL assets; in-transit principal, old debt usage, and independent fees are classified according to the main specification, and the target `FAILED_FINAL` is not equal to the source refunded amount. T19 evidence for planned decommissioning or instance switching must include old representation assets, unearned/untendered ETH, all in-transit liabilities, METIS CL/EL assets, and legitimate recovery or true settlement relationships; Executor only derives reconciliations and cannot approve the closure of the final recovery path. Executor only saves the derived reconciliation results, specific status identities, and evidence references; missing materials are returned to `UNAVAILABLE`, and no asynchronous balance concatenation or local estimation claims of sufficient funds are made, nor are claims created, balances adjusted, or alternative asset activation gates set based on this. Abnormal authentication funds are isolated, alarmed, and recovered according to the classification of security events in §8.

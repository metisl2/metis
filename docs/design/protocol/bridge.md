# Cross-chain messages and principal

[Protocol](README.md) · [Contracts](../contracts/README.md) · [Executor](../executor/README.md)

## 6. Ethereum ↔ Metis Cross-chain Protocol

One append-only stream per direction orders both asset transfers and zero-value calls. Execution order is independent of append order. Anyone can submit a proof. The following invariants apply to each approved historical instance.

| Property | Enforced at |
| --- | --- |
| A source position binds one action, its actual sender and one immutable identity | [Source and destination codecs](../contracts/messages.md#sc-8) |
| Each authenticated message succeeds at most once. A reverted call consumes nothing | [Dispatcher](../contracts/messages.md#sc-11) |
| The sum of deliveries and refunds per principal is at most one | [Destination result and source debit](../contracts/assets.md#sc-17) |
| Deposits require an equivalent withdrawal. Permanent closure preserves a withdrawal for the same rights and a deposit for each original Legacy ERC20 | [Lifecycle](../contracts/assets.md#sc-16) |
| Every underlying covers all issued rights and unsettled transfers independently | [Solvency](../contracts/assets.md#sc-18) |

### 6.1 Business boundaries, unique messages, and authentic authorization

The sending Outbox owns local admission, price, tree and debits. The receiving Dispatcher owns preparation, consumption, cancellation and root authentication. On the sending chain the Dispatcher coordinates refunds using the local Outbox. The Registry binds assets without custody. A fixed Escrow, Reserve, token or Controller checks each principal movement. Business Owners cannot choose these dependencies. Generic targets trust only the [predicted Caller](../contracts/assets.md#sc-14).

### 6.2 Historical Source Authenticity of Ethereum → Metis

Trust Ethereum finality as authenticated by Metis consensus. Verify the approved proxy account and requested storage under a retained Applied projection. The proxy runtime identifies the proxy. Upgrades depend on protected governance preserving the approved storage and historical meaning. A separate implementation slot proof cannot establish these semantics.

### 6.3 History: L1Origin Completeness

Genesis installs record zero. Apply the parent Published projection at NORMAL BeginBlock. Use the full [Origin identity](../contracts/system.md#31-l1origin-p0) and 16-entry ring. CL-only blocks inherit it. After eviction rebuild a proof under a retained projection or use an authenticated message root. Business facts still need their own proofs.

### 6.4 Source authentication, normal transaction execution, and final settlement

For Metis → Ethereum use the exact nonzero consensus endpoint and AcceptedID in the approved Settlement. Verify the authenticated checkpoint or open the approved historical predeploy under that record’s execution root. Canonical branch reversions undo dependent transactions. Native verification and Accepted-finalized are required for permanent publication and formal startup. A later change in authorized proof programs does not invalidate past records. Proof and data services, signers, RPC servers and local databases have no authority to certify remote facts.

### 6.5 Execution

Authenticate [every range](../contracts/messages.md#sc-11), then process in submission order as an ordinary EVM transaction. Either chain accepts direct execution, batched execution and third-party retries through the same entry. The outer payer funds network costs, including Metis DA where applicable. Consensus neither schedules nor guarantees delivery.

### 6.6 Assets, Generic, One-time Execution, and Final States

Successful zero-value CALL and exact principal settlement both commit Succeeded. A failed execution unwinds the Dispatcher and its callees. Any party may retry indefinitely with a budget at least as large as the original. Applications enforce their own deadlines, nonces, authorization and price conditions. Only assets can be cancelled. A pause or per-message disablement limits ordinary delivery.

### 6.7 Permanent decommissioning and refunds of assets

Permanent closure requires a distinct Enabled successor for the same representation and direction for all withdrawals and for Legacy ERC20 deposits. Protect each original token separately, even at zero supply. A temporary pause preserves the route. The target recipient can cancel before success. After authenticated retirement anyone can cancel below the exclusive cutoff. Only proof of a terminal cancellation authorizes refund of the recorded principal to its original refund recipient. Publication delays, elapsed time and absence of success have no such effect. See [refund ordering](../contracts/assets.md#sc-17).

### 6.8 Bridge Service Fees and Fund Management

At append the source Vault receives the exact local service fee. Delivery, cancellation and refund have no effect on that payment. Reconcile ordinary execution and DA expenditure separately from service income, donations and withdrawals. The [price and quote rules](../contracts/assets.md#sc-15) apply independently on each chain.

### 6.9 Business Suspension, Governance, and Post-Upgrade Debt

Use two-step transferable business ownership and separate upgrade authority. Preserve historical domains, layouts, balances, Caller addresses including undeployed ones, message preimages, result and debit slots and the ability to authenticate future cancellations. Preserve [both directions for each original Legacy ERC20](legacy.md#bridge-inventory-and-opening-commitments), including across domain or implementation changes. Each deployment fixes the domain and capacity. No runtime instance switch is permitted.

Before an incompatible protocol transition, authenticate the last root and count of each outgoing domain and the new initial checkpoint. Retain complete data and either readable historical trees under later projections or prior authenticated coverage of every needed root. An empty, exactly full or permanently partial final Epoch must remain usable. With capacity 300 and final count 305 the final five leaves open against count 305 with no auxiliaries. Old domains retain writable results and debits and one source of principal. Rehearse first delivery, first Caller deployment, later cancellation, refund and replay after projection eviction. Require formal activation evidence for the actual pair of versions.

### 6.10 Bidirectional Epoch-based IMT and Root Authentication

[Tree and proof rules](../contracts/messages.md#sc-9) use the actual number of leaves. The tuple `(S,K,R,root)` identifies a root. Matching first-proof digests persist per deployment. Each execution rechecks membership.

### 6.11 Contiguous Range Proof for Continuous Messages

Each of 1–32 nonempty ranges fits its own Epoch. Global nonce intervals are disjoint even across roots. Preserve segment order. Only real siblings enter the proof. The number of messages is bounded by actual transaction resources.

### 6.12 Executor Independent Service and Cross-chain Proof Data

A keyless Publisher and optional Worker can operate independently. Ethereum → Metis defaults to automated delivery. Metis → Ethereum requires permanent public proof data and defaults to self-service. Both directions support independent rebuilding and unsigned transaction preparation. Preserve the source receipts, immutable Tile prefixes, first proofs including internal calls, historical deployments, approved layouts and finality material. See [indexing](../executor/indexing.md), [worker recovery](../executor/transactions.md) and [acceptance](../../plans/m7.md).

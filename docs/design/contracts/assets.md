# Assets, fees, refunds and solvency

[Contract index](README.md) · [Messages](messages.md) · [ABI](../../../contracts/contracts/shared/bridge/Bridge.sol)

<a id="sc-12"></a>
## 12. Asset registration and custody

Each independent Registry Owner registers an atomic batch. Require strictly increasing positive generation per underlying, allowing gaps. Direction mask 1 permits deposits, 2 withdrawals, 3 both. Match local code, authority, precision and identities. Only ETH uses a zero L1 address and code hash. L2 code hashes are always nonzero. ETH pairs with L2ETH, designated METIS with NativeReserve, both 18 decimals. Reserve these identities. Ordinary and historical tokens require nonzero underlying and representation. Exclude WrappedMetis in migration and reject Controller representations from ordinary admission.

```text
Dmap = H(T("METIS_ASSET_DOMAIN_V1"), l1Network,l2Network,l1Registry,l1Hub,
         l1Dispatcher,l1Escrow,l2Registry,l2Outbox,l2Dispatcher,l2NativeReserve,nativeTransfer)
ordinary C = H(T("METIS_ASSET_MAPPING_V1"), Dmap, uint8(kind), registration)
inherited C = H(T("METIS_LEGACY_MAPPING_APPROVAL_V1"), Dmap, uint8(kind), registration,
                legacyController, legacyControllerCodeHash, funding)
```

The frozen asset domain always orders Ethereum before Metis. Use the actual proxy addresses and fixed predeploys. Registration and funding fields follow the ABI. These static mapping preimages occupy 320 and 544 bytes. Persist one binding per representation (underlying, kind, decimals), a route per C (representation, generation, permissions) and a maximum generation per underlying. Unknown routes fail. Old bindings and routes remain readable. Only Metis records the unique standard representation and approved historical code hashes. Discover routes through approved logs and manifests, then verify the on-chain route.

For migration, install the [complete original ERC20 inventory](../protocol/legacy.md#bridge-inventory-and-opening-commitments) in both Registries before any approval can be used. Keep slots 0–3 intact. Slot 4 maps each original L2 contract to its L1 underlying and slot 5 records each reserved underlying. Reserve both identities even if custody, supply or the initial approval root is zero. Only an exact original pair with `directions = 3` can register as Legacy. Exclude either reserved address in its respective role from standard registration at every generation. Multiple original tokens for one underlying remain distinct. A new standard representation remains available for an unrelated underlying.

Escrow checks exact ETH or ERC20 transfers and aggregates ordinary and Legacy ERC20 principal in `lockedERC20[token]`. Donations create no spending allowance. ETH, designated METIS and native Reserve use independently verified balances. Require both nonzero recipient roles and positive amount. On Ethereum exclude Escrow as payee and NativeTransfer for ETH. On Metis exclude Reserve and NativeTransfer for native METIS. Check both eventual payees already at quote and send. NativeTransfer is the fixed previously deployed no-callback helper.

### One-use principal authorization

An Outbox authorizes debits and a Dispatcher authorizes payouts. The fund independently resolves C, permitted direction, actual local token, authority, purpose and amount. For ETH token is zero. For native METIS it is Reserve. For Legacy the fund is Controller and token is the historical representation. A debit binds the original payer, even when the Controller must burn from Outbox. Use ABI bytes4 selectors and these exact transcripts.

```text
debit  = H(selector,id,C,token,payer,amount)
payout = H(selector,id,C,uint8(purpose),token,actualRecipient,amount)
pendingPrincipal = H(fund,actionHash)
```

Use one initially empty transient slot per authority. Before moving principal, the fund calls `consumePrincipal`. Verify the nonzero pending value against the actual caller and action, clear it and return without external calls. Require consumption before returning from the operation. Derive recipient from the original asset and purpose. Delivery pays recipient and refund pays refundRecipient. Keep separate Outbox and Dispatcher locks, including conflicting permanent lifecycle changes. The callback does not reacquire the lock. Serialize ERC20 balance windows in Escrow and historical mint/burn in Controller. Permit a Generic application to reply via its local Outbox. Prevent upgrades inside a business operation.

<a id="sc-13"></a>
## 13. L2ETH and represented tokens

L2ETH retains the historical address ending 000A, layout, supply, balance, allowance, metadata and supported reads. Standard token deployment uses factory `0x4e59b44847b379578588920cA78FbF26c0B4956C`, salt `H(T("METIS_BRIDGED_ERC20_CREATE2_V1"),l1Network,l1Token)` and BridgedERC20 creation code followed by ABI arguments (l1Token,name,symbol,decimals). Anyone can deploy. On first registration Metis verifies the actual metadata, address, runtime and binding. Ethereum verifies its local underlying and requires matching C through readiness.

Depositors approve Escrow. Withdrawing token holders approve the Metis Outbox. Verify exact payer and payee changes, allowance and supply. Standard representations consume allowance and burn directly. For historical tokens verify transfer to Outbox without supply change before authorizing Controller to burn exactly that increase. Preserve prior balances. Check historical binding, code, bridge authority and exact supply delta on mint and burn. Legacy admission and opening follow [§21](deployment.md#sc-21).

<a id="sc-14"></a>
## 14. GenericCaller, CREATE2 and Gas guarantees

The immutable Factory predicts CREATE2 using SourceKey as salt and GenericCaller creation code followed by ABI arguments (dispatcher,S,sourceSender). Only its fixed Dispatcher with the matching active address may deploy or reuse. Persist the runtime hash per key. Reject missing or changed registered code. Preserve initcode across compatible upgrades, including uncreated preauthorized addresses.

Dispatcher transiently sets id, predicted caller and `H(T("METIS_GENERIC_CALL_V1"),id,SourceKey,target,data,uint64(effective))`. Caller checks its immutable dispatcher, domain and sender against the live authorization before a zero-value CALL. Clear after return. Effective gas is max(targetGas,gasFloor) per Generic message. No source limit applies at execution. After copying data and accounting for warm, cold and delegation costs require available A to satisfy `A-floor(A/64)>=effective` and `A>=effective+reserve`. Forward exactly effective. Ignore all return data including false. Revert on CALL failure.

Check eligibility immediately before execution. Reject zero at send. Direct Amsterdam precompiles 1 through 17 and 256 are callable. Ordinary empty code waits. For exactly 23 bytes beginning ef0100 follow one delegation for qualification. A delegated precompile or empty code waits. Other nonempty code is eligible, including another indicator. Use actual fork semantics and no address blacklist. No Caller receives SYSTEM or business powers by default.

<a id="sc-15"></a>
## 15. Service pricing and local operating funds

Ethereum charges `baseFee + bytePrice*data.length + gasPrice*targetGas` or a flat assetFee. Metis charges fixedFee for either kind. Require nonzero local uint64 feeVersion, increment on every fee change including equal prices and reject overflow. Owner-set limits require positive maxTargetGas and permit zero maxDataBytes. Limit updates preserve the fee version. Only admit positive targetGas within the actual limits. Return quote, status and pause even for inactive paths. No approval uses two zero addresses.

Under the sending lock verify domain, fee version, admission, limits and exact value including native principal where applicable. Snapshot price and version, payer, terms, nonce and id before mutable calls. Debit assets, pay nonzero service fees to the fixed local operations Vault, append, mark asset debit Recorded and emit once including zero-fee sends. Any failure rolls back all effects. Repricing during a callback affects subsequent quotes. Verify Vault receipts independently of forced credits, DA fees and owner withdrawals.

<a id="sc-16"></a>
## 16. Bootstrap, Lifecycle, and Pause

Anyone may prove Bootstrap once on Metis under a retained Applied Origin. Freeze the Settlement proxy identity, network, instance and Genesis execution height G. Authenticate slots 5,6 followed by 12 words at `H(uint64(height),uint256(12))`. Check the complete permanent Accepted record, ID, positive H and executionHeight>G. Save the Ethereum block number and Verified stage. This reuse depends on immutable instance bindings, durable historical records and approved upgrade semantics. Require a projection at least that recent for subsequent sending activation only. Ethereum uses its own exact post-Genesis Settlement record. Owners prepare receivers before senders prove the matching Prepared storage. Generic is independent per domain. First actual Metis sending enablement permanently advances to SendEnabledOnce.

For each C, Ethereum first prepares withdrawal W and Metis enables W. Metis prepares deposits C only with a locally Enabled withdrawal for the same actual representation, underlying, precision and authority. W can equal C. Ethereum then verifies Prepared(C). Withdrawal-only registration remains valid for non-Legacy kinds. For a Legacy ERC20, staged activation does not change the bidirectional permission mask. Verify both directions before accepting continuity. Per-route pause toggles Enabled and Paused. Global sending pause blocks new sends. Global delivery pause and reversible id disablement limit ordinary delivery. Neither blocks cancellation or refund.

<a id="sc-17"></a>
## 17. Permanent decommissioning of assets and refunds

Both Outboxes use `closeAssetSending(bytes32 commitment, bytes32 successor)`. Close Enabled or Paused at the actual next nonce. For every withdrawal and every Legacy ERC20 deposit, require a different Enabled successor on the local source domain in that direction for the identical representation. This preserves its immutable underlying, kind and precision. A successor may be older. Reject a missing, self, paused, closed or different token path, including another original token with the same underlying. Ethereum requires a zero successor for other deposits. Pausing the last path is reversible. Permanently closing it is forbidden. Until receiver retirement proved by the exact source Closed word, existing transfers remain deliverable. Retirement is permanent.

Authenticate one asset range to cancel. Before retirement only the target recipient can cancel it. After retirement anyone may cancel a nonce strictly below cutoff. Retirement takes precedence even for the recipient. Reject invalid boundaries. Both paths allow Disabled. Preserve every terminal outcome. For a refund the source Dispatcher forwards the original fields and single remote Dispatcher result proof to its local Outbox. Only this Dispatcher may consume. Recreate id with the **sending** domain. Require Recorded and either recipient cancellation or matching local Closed cutoff and legal nonce for retirement cancellation. Change to Refunded, return id only and authorize payment of the original principal. Failed payment rolls back consumption. No reverse route or current activation required. Successful delivery leaves Recorded on the source.

<a id="sc-18"></a>
## 18. Capital conservation and cross-chain settlement

At finalized Ethereum F prove the latest Accepted height at F, record and ID. Independently verify the corresponding native finality and installed dual roots. Published and Applied origins must belong to the same history through F. Authenticate complete receipts, positions, deployments, holdings and representation inventory. Missing evidence yields an unconfirmed result. Label any earlier complete cut with its own time.

For each underlying require `B >= R + P_EM + P_ME`. Ordinary B is the lesser of attributable balance and lockedERC20. ETH and METIS use attributable Escrow balances. R counts all distinct representation supplies once, including unapproved inherited balances. ETH uses total L2ETH supply. METIS uses `sum(EL balances) - Reserve + ConsensusCustodyGwei * 10^9`. Include Treasury and Vault, count wrapped collateral once, exclude duplicate rewards and wrapped supply. Fresh Reserve equals verified fixed issuance and initial backing covers rights outside Reserve. Verify issuance, burn restrictions and upgrade authority independently.

For Recorded debit and any result except Succeeded count the amount in its source direction, including pending refunds. Refunded requires cancellation and contributes zero. Reject contradictory or missing debits. Every completed bridge movement preserves the margin after isolating independent changes. Before first Fresh activation take an authenticated post-Genesis cut with Ethereum count zero and Metis Absent.

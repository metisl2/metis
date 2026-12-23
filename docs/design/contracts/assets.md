# Assets, Fees, Refunds, and Solvency

[System Contract Specification](README.md) / [Design Audit Index](../README.md)

For asset tracking lock, minting, payments, and refunds, verify the accounts after failed calls.

Implementation entry: [contracts/contracts/l1/L1BridgeEscrow.sol](../../../contracts/contracts/l1/L1BridgeEscrow.sol) / [contracts/contracts/l2/assets](../../../contracts/contracts/l2/assets) / [contracts/contracts/shared/GasEnvelope.sol](../../../contracts/contracts/shared/GasEnvelope.sol). Development evidence: [M6 METIS operational payment](../../plans/m6.md#metis-operational-payment) / [M6 native asset two-way messages and refunds](../../plans/m6.md#native-asset-two-way-messages-and-refunds).

<a id="sc-12"></a>
## 12. Asset Mapping, Adapter, Escrow, and Reserve

### 12.1 Asset Mapping Registry (P1)

L1AssetMappingRegistry and L2AssetAdapterRegistry are deployed independently, reusing mapping logic to authenticate assets and adapters on both sides based on historical AssetID/MappingVersion; they do not share cross-chain mutable Storage. The Owner is only responsible for registering new mappings for review and coordinating their lifecycle, and cannot modify frozen configurations or dispose of principal. New assets in V1 only support auditable, historically locked standard ERC20, ETH, and METIS tokens; assets with Fee-on-Transfer, Rebase, risky callbacks, or those whose historical behavior cannot be guaranteed are rejected. Only genuine existing assets under `legacy-migrate` can be continued through special audits per §21.6 (including verified external upgradable ERC20 trust boundaries), and the scope of admission for ordinary new assets shall not be expanded, nor shall the actual 1:1 disposition and historical authentication requirements be relaxed. Asset identity does not depend on Symbol/Name.

```solidity
enum AssetType { Invalid, ERC20, ETH, METIS }
enum RepresentationKind { Invalid, BridgedERC20, LegacyStandardERC20, L2ETH, NativeMETIS }
struct AssetMapping {
    bytes32 assetId;
    uint32 mappingVersion;
    AssetType assetType;
    RepresentationKind representationKind;
    address l1Token;
    address l2Token;
    address l1Adapter;
    address l2Adapter;
    uint8 decimals;
    // complete immutable mapping descriptor additionally binds network domains,
    // approved code/behavior identities, L2 disposition component identity,
    // direction support and asset responsibility rules
}
```

```text
AssetID = Keccak256(abi.encode(DOMAIN_ASSET_ID, L1NetworkIdentity,
                              AssetType, L1AssetIdentity))
```

ETH utilizes the native asset identity by default, while METIS employs a real L1 ERC20 identity along with METIS categories. Address sentinels/identity codes are fixed by the approved deployment. L2 METIS is native-only and does not create shared balance ERC20 mirrors. MappingVersion is assigned monotonically per asset and cannot be reused. Token/Adapter configurations, categories, RepresentationKind, the identity of the actual L2 asset components, decimals, historical direction, applicable code/behavior rules, and execution responsibilities cannot be altered after registration. True custody of the same underlying asset across versions cannot be counted as separate support funds. Ordinary MappingVersions may update adapters and supported directions for the same standard representation. Registering, enabling or switching versions leaves the Hub fee schedule unchanged. Each version preserves the original token and outstanding responsibilities. Lifecycle management is separated from mapping configuration; preparation, activation, deactivation, and retirement are covered in §16–17.

Two chains are calculated under the same specification `MappingCommitment = Keccak256(abi.encode(DOMAIN_ASSET_MAPPING, CanonicalMappingDescriptor))` to determine the complete immutable configuration commitment. The descriptor includes information on the two-chain network instance, AssetID/MappingVersion/AssetType/RepresentationKind, actual token/native asset identity, adapter addresses on both sides and approved immutable code identities, actual L2 component addresses and approved codes/historical compatible identities, decimals, support directions, frozen asset operations and responsibility rules. Identities that reference approved historical rules are not included in variable Owner, rates, suspension or lifecycle. Only one complete commitment is allowed for the same AssetID/MappingVersion; both sides are bound to this commitment via ReceivePrepared and SendEnabled. The source must ensure that the finalized storage proof and local configuration are strictly consistent, and cannot rely solely on ID/version comparison or the counterparty’s self-report. For actual execution/decommissioning/refund processes, the historical configuration bound at the time is used. The Envelope uniquely resolves this commitment through SourceDomain + AssetID/MappingVersion, without adding duplicate message fields.

The V1 `ERC20Mapping` tuple occupies 17 ABI words in this order.

```solidity
(bytes32 l1Network, bytes32 l2Network, bytes32 assetId, uint32 version,
 uint8 assetType, uint8 representationKind, address l1Token, address l2Token,
 address l1Adapter, address l2Adapter, bytes32 l1TokenCode, bytes32 l2TokenCode,
 bytes32 l1AdapterCode, bytes32 l2AdapterCode, uint8 decimals, uint8 directions,
 address l1Escrow)
```

With `D = keccak256("METIS_ASSET_MAPPING_V1")`, ordinary registration commits to `keccak256(abi.encode(D, m))`. An approved Legacy mapping commits to `keccak256(abi.encode(D, m, migrationApproval))` with the verified approval leaf. Both use the tuple above and exclude the fee schedule.

L1 ETH has a unique identity as ETH; designated L1 METIS ERC20 must be used exclusively for METIS, and cannot be registered as a standard ERC20 or another AssetID; L2ETH only supports the standard ETH; L2NativeReserve only supports the standard METIS. One indicates that a Token must not be bound to an incompatible underlying asset or responsibility; the same underlying asset can have multiple historical versions sharing the same actual support, but cannot be counted repeatedly as a reserve. Both sides verify this uniqueness and the isolation of the asset access during registration, preparation for receipt, activation for sending, and historical mapping consumption. Configurations where AssetType does not match RepresentationKind or where the identity of the handling component is inconsistent are rejected. `LegacyStandardERC20` only matches the actual old Token that passed the migration review under §21; the approved historical asset identity, applicable code/behavior, and handling component are frozen on both sides; the Owner cannot obtain the old bridge privileges through registration of a new Token in bytecode or the replacement of an asset category. WrappedMetis is not registered as an independent bridge asset.

| Assets | E→M | M→E |
| --- | --- | --- |
| ERC20 / BridgedERC20 | Actual L1 Escrow Lock → BridgedERC20 Mint | BridgedERC20 Burn → L1 Escrow Unlock |
| ERC20 / LegacyStandardERC20 (only for legacy) | Actual L1 Escrow Lock → LegacyTokenController calls the old Token Mint | Outbox Actual Authorization Acquisition → LegacyTokenController Burn → L1 Escrow Unlock |
| ETH / L2ETH | Actual L1 ETH Lock → L2ETH Mint | L2ETH Burn → Actual L1 ETH Unlock |
| METIS / NativeMETIS | Actual L1 METIS ERC20 Lock → L2NativeReserve native Release | L2 native METIS Lock enters reserve → L1 METIS ERC20 unlocks |

The smallest unit is the same, with the same number of decimals, 1:1, without exchange rates, conversions, or rounding. The source positive bounded amount, frozen combination recipient/refundRecipient, does not support any CALL; check both addresses, historical mappings, actual locking/termination, and cost atomic commits. For METIS independent fixed issuance and reserve access, see §18; for the continuation of old assets, see §21. SC12/15/16 (legacy also SC17); T17/T18/T19, V23/V48/V79.

### 12.2 Independent Immutable Adapter

The Adapter is deployed in an independent, immutable versioned format. It provides a deterministic asset operation plan through the restricted `STATICCALL`, without holding funds, allowances, Mint/Burn or payment permissions, and does not integrate into the core business via DELEGATECALL. The approval includes the actual implementation address, CodeHash, and applicable assets/directions; new Adapters use a new MappingVersion. Existing Adapters and their rules remain intact, and the historical semantics cannot be replaced by ordinary Owners. The Adapter does not authenticate the root, does not set up consumption, fees, or refund rights, and does not initiate actual asset dispositions.

```solidity
interface IAssetAdapter {
    function planLockOrBurn(AssetContext calldata context)
        external view returns (AssetOperationPlan memory);
    function planMintOrRelease(AssetContext calldata context)
        external view returns (AssetOperationPlan memory);
    function planRefundPrincipal(AssetContext calldata context)
        external view returns (AssetOperationPlan memory);
}
```

`AssetContext` Binding operation type, actual MessageID (derived by the source after the complete Envelope is frozen), domain/nonce, MappingCommitment, original Lock/Burn type, actual payer (applicable to the source-side operation), amount, and frozen recipient/refundRecipient. The Adapter only accepts the actual fixed Hub/Outbox or Dispatcher calls for verification of historical mappings and active context. The plan only allows operations specified in the specification enumeration and assets/amounts/payment addresses defined in the freeze configuration; RepresentationKind uniquely determines the actual components and operation rules allowed, without returning any target/calldata; the core independent verification plan and authentication context match field by field, and then directly calls the fixed authority. Rejection error plans, Adapter call failures, unauthorized access, and any forwarding; must not be disguised as a legitimate Failed.

| Business Operations | Actual Solidity call chain and permissions |
| --- | --- |
| L1 ERC20/METIS Lock | L1BridgeHub → L1BridgeEscrow; Escrow is the true spender of `safeTransferFrom(payer, escrow, amount)`, and the user grants authorization to Escrow; Hub is bound to the true payer, and Escrow verifies the Hub and active sending context as well as the actual funding receipt |
| L1 ETH Lock / Service Fee | L1BridgeHub → L1BridgeEscrow With precise value, the true responsibilities are recorded separately based on the authenticated principal/ fees; service fees cannot be refunded as principal |
| L2 BridgedERC20/L2ETH Burn | L2Outbox directly invokes the corresponding representation of the Token, `burnBridgeAsset(payer, amount)`; the Token checks the fixed Outbox, the current active context, and the actual allowance of the payer for Outbox, followed by an equal amount of Burn |
| L2 LegacyStandardERC20 Burn | L2Outbox is the actual spender of `safeTransferFrom(payer, Outbox, amount)`; after real authorization acquisition → LegacyTokenController → the original Token `burn(Outbox, amount)`, verify the actual balance discrepancy and supply, see §21.5 |
| L2 native METIS Lock | L2Outbox → L2NativeReserve with precise principal value; the fixed L2Outbox fee goes to OperationsVault and are not managed by the Adapter |
| E→M BridgedERC20/L2ETH Mint | L2BridgeDispatcher directly calls the history representation Token: `mintBridgeAsset`; Token only accepts a fixed Dispatcher and an authenticated current delivery responsibility, and does not accept an Adapter |
| E→M LegacyStandardERC20 Mint | L2BridgeDispatcher → LegacyTokenController → Original Token `mint(recipient, amount)` ;Verify the historical mapping, actual assets, and current delivery responsibilities, and confirm the accurate amount for Minting |
| E→M native METIS Release | L2BridgeDispatcher → L2NativeReserve → NativeTransfer; Reserve ensures a fixed Dispatcher and activity delivery context |
| M→E ETH/ERC20/METIS Unlock | L1BridgeDispatcher → L1BridgeEscrow → NativeTransfer or actual ERC20 transfer; the Escrow verification is fixed for Dispatcher and activity delivery context |
| E→M Principal Refund | L1BridgeDispatcher (Source-side refund) → L1BridgeEscrow → NativeTransfer/Original ERC20 transfer; Independent refund responsibility and exclusive paid protection |
| M→E Principal Refund | L2BridgeDispatcher (Source-side refund) → L2NativeReserve, original BridgedERC20/L2ETH `restoreBridgeBurn`, or LegacyTokenController `restoreBridgeBurn` → original LegacyStandardERC20 `mint(refundRecipient, amount)`; only the original Lock/Burn reversal is performed, without invoking the normal asset Mint business entry point |
| E→M Service Fee Mint | L2FeeLedger directly calls L2ETH `mintL1BridgeFee`; atomic debt payment, the Adapter/Dispatcher lacks this permission |

Escrow/Reserve/BridgedERC20/L2ETH and applicable LegacyTokenController perform independent verification of the actual caller, fixed verification address, current protected operation type/asset responsibility/parameters and necessary states; the unmodified LegacyStandardERC20 is only authenticated using the original fixed bridge address, with the Controller implementing new bridge activity contexts and one-time transactions; a single corresponding transaction is allowed for a single activity operation (trusted call chain or protected one-time context), and a full rollback occurs in case of failure. The L1 Proxy address is actually the actual caller/spender; the implementation address and Adapter address are not alternatives to it. Allowances granted by ordinary users to other contracts, old L2StandardBridge, old Adapter, or implementation cannot be borrowed. Adapter independent calls to fund transactions or bypassing activity contexts are prohibited. The fixed transaction identity ensures that changes in historical Adapters do not reset user authorizations; allowances for different tokens do not inherit across tokens. SC12/13/15.

### 12.3 L1BridgeEscrow (P1)

Independent protected Transparent Proxy manages actual L1 ETH, standard ERC20, METIS ERC20, as well as the actual ETH service fees from E→M. The principal ETH and service fees can be physically pooled together, with liabilities clearly distinguished (§18); the remaining balance is not mistaken for freely available funds. Fixed L1BridgeHub directly calls Lock, while fixed L1BridgeDispatcher directly calls Unlock/Refund; Escrow itself executes actual Token transferFrom/transfer or NativeTransfer (§12.2); the source actual responsibilities are described in §17.2. There is no business Owner to arbitrarily withdraw/sweep/execute/setBalance, and no claims are created due to unexpected transfers. The actual balance and the corresponding fund responsibility must be established simultaneously; no overdrawing, minting, or duplicate support from other domains. General ERC20 uses SafeERC20; if the verification of the actual Escrow balance differs from the delivered amount to the recipient, the entire process will roll back; refunds are reversed according to the original responsibilities. Native ETH payments follow §12.5.

`legacy-migrate`'s actual L1 migration funds are directly placed into this Escrow. The true balance and inheritance responsibilities will be verified in accordance with §21. No additional entry point for handling migration-specific funds will be created, nor will any old ledger or new bridge records be established. Normal operations remain Disabled until the corresponding assets pass the access controls outlined in §16/§18.

### 12.4 L2NativeReserve (P1)

Independent fixed Predeploy, Genesis installation of legitimate and legal METIS support balance and protected disabled initial state; Release/Lock activation requires METIS access control, and no fabricated balance is allowed. E→M real native Release, M→E actual native Lock, and original fund refunds are directly locked by fixed L2Outbox or directly released/refunded by fixed L2BridgeDispatcher (§12.2); no use of ordinary EIP-4895, any StateDB.SubBalance, or native Mint bypass. Insufficient balance is due to security blocking, unspent, not Earn/automatic refund. Only use the real balance of this Reserve, without using Consensus Bond/RewardPool, Treasury or OperationsVault. No general withdrawal, Owner fund replenishment, or administrator asset transfer; external legitimate support funds must not create fabricated supply or new rights, and must be reconciled according to §18.

### 12.5 NativeTransfer (P3)

For double-chain native bridge payouts (normal delivery and principal refunds), a permanently deployed, immutable, publicly callable callback-free helper code is uniformly used:

```solidity
contract NativeTransfer {
    function forward(address payable recipient) public payable {
        selfdestruct(recipient);
    }
}
```

Under Main Specification §6.6.5, deploy the contract permanently once with CREATE2 through the EIP-7997 Factory `0x4e59b44847b379578588920cA78FbF26c0B4956C`, a fixed Salt (candidate `keccak256("Metis.NativeTransfer.v1")`), and the complete InitCode with no constructor arguments. The exact factory identity, Salt, InitCodeHash, RuntimeCodeHash, Nonce, compiler, optimization, metadata, and applicable EIP-6780 Fork still need to be frozen. Deploy and verify it before first use. Same-transaction creation and use, per-payment creation or destruction, proxies, and recycled addresses are prohibited. If a future Fork fails to provide the required behavior, keep the incompatible payment path disabled.

Before the call, there are authentication responsibilities, actual reserves, positive amounts, a recipient that is non-zero and not a NativeTransfer itself, and not a corresponding actual payment pool itself. The related non-deliverable addresses are checked according to the historical mapping during the source creation, and the Owner cannot arbitrarily expand the blacklist later. When calling `NativeTransfer.forward{value: amountWei}(recipient)`, the recipient.receive/fallback mechanism is not executed; a true payment is only established when it is successful and submitted at the outer layer. The auxiliary contract does not verify the bridge’s permissions or MessageID, allowing anyone to forward. Any existing balance may also be transferred out, and the bridge measures only the actual business expenditure amountWei, ignoring the auxiliary balance as principal/income, nor does it require the recipient’s net increase to match the business amount exactly. ERC20/L2ETH does not use NativeTransfer; Treasury/Operation Vault/DepositEscrow ordinary payments and CL EIP-4895 maintain their established paths. SC12/16, V60/V61, true multiple calls, repeated calls for the same transaction, rejected contracts, pre-stored balances, outer layer rollbacks, and future Fork differential testing.
<a id="sc-13"></a>
## 13. L2ETH and represented tokens

### 13.1 Fix L2ETH (P1)

Address: `0x420000000000000000000000000000000000000A`; Standard ERC20, 18 decimals, unified balance/allowance/totalSupply. `fresh-genesis` and `legacy-migrate` use the same Runtime Code and the same Storage Layout compatible with old OVM_ETH (§21.4); fixed dependencies or compatible implementations must prove the historical layout, and cannot be directly replaced with an ERC20 base class with an incompatible layout. "fresh" initializes the historical `l1Token/l2Bridge` field to zero, while "legacy" retains the old balance, allowance, totalSupply, metadata, and historical fields. The read-only getters in `l1Token()`/`l2Bridge()` are not used as a basis for new bridge authorization; the old `mint/burn` selector cannot manage assets, and the ERC165 declaration does not support the deprecated bridge management interface. The Genesis initial supply must have evidence of real ETH support, and the code only passes the Genesis installation and subsequent hard fork protocol upgrades, without using a Proxy. General transfers/approve/transferFrom follow standard ERC20, without increasing the free Minting rights for Minter or Owner. Assets, fees, and refunds use separate, protected authorization entries:

| Logical Entry | Unique Permissions and Business Responsibilities |
| --- | --- |
| `mintBridgeAsset(recipient, amount)` | Fixed L2BridgeDispatcher direct invocation, real E→M ETH principal message successful; no use of fees Mint |
| `mintL1BridgeFee(recipient, amountWei)` | Only fix the L2FeeLedger; the actual Claim debt deduction atom is left as is. |
| `burnBridgeAsset(from, amount)` | Directly call the fixed L2Outbox; actual consumption occurs when the payer exceeds the allowance for Outbox, and the actual balance and user authorization cannot be arbitrarily used to burn other people's assets. |
| `restoreBridgeBurn(recipient, amount)` | Force L2BridgeDispatcher to directly call the principal recovery entry, matching the original burn, irreversible target failure, and current unpaid amount. |

Mint/Burn/Recovery: Changes the supply/balance in a real equal manner; the outer rollback does not take effect. Ordinary assets cannot be exchanged between Mint and Fee Mint; Dispatcher cannot directly mint service fees. Executor/DA/Prover/Owner have no freedom to mint. After fee Claim, it has the same supply as ordinary L2ETH; subsequently, ETH can only be cashed out through real M→E Burn→L1 Unlock, and service fees cannot be directly extracted from L1.

### 13.2 BridgedERC20

An ordinary ERC20 has one immutable standard Metis representation per AssetID. The L2 Registry is authoritative. Anyone can deploy the standard token through the Genesis EIP-7997 factory. For the first ordinary registration the Registry reconstructs the expected CREATE2 address using these inputs:

```text
factory  = 0x4e59b44847b379578588920cA78FbF26c0B4956C
salt     = keccak256(abi.encode(keccak256("METIS_BRIDGED_ERC20_CREATE2_V1"), assetId))
initCode = default-profile BridgedERC20.creationCode ++ abi.encode(l1Token, name, symbol, decimals)
```

The candidate supplies its display name and symbol through the ERC20 getters. The Registry uses the descriptor's underlying address and precision, checks the local code hash, underlying and precision, and requires the deployed address to equal its prediction. Successful registration atomically binds the AssetID to that address. Read the binding with `standardRepresentation(assetId)` on L2. A matching prior deployment by another account is eligible. Name and symbol affect the address through constructor encoding. MappingVersion is independent of the deployment.

All subsequent ordinary versions require the bound address. Owner approval selects routes and adapters. Dispatchers and the Outbox authorize mint, burn and refund through their existing authenticated message dispositions. L1 validates its local token, adapter and custody. Each direction authenticates the peer preparation for the complete version commitment before sending. A holder retains the same balance, spender and allowance across an ordinary route upgrade. In-flight delivery and refund use the original version. The historical redemption and backing rules in §17.1 also apply to approved legacy representations of the same underlying. SC12/14/15/16, T17/T18/T19.

### 13.3 LegacyStandardERC20 (only for legacy-migrate)

Old chain instance `L2StandardERC20`, which has passed migration validation, inherits the actual account address, Code, Storage, Nonce, normal balance, allowance, metadata, and supply; it does not undergo re-deployment, mass token conversion, or modification of its `l2Bridge` fields. The actual old Token’s `l1Token()`, `l2Bridge()`, decimals, CodeHash, layout, and actual historical behavior are verified item by item, and neither the base contract source code nor the Token List can replace the deployment evidence. `l2Bridge` must be the old L2StandardBridge address (LegacyTokenController after migration), and its old `mint/burn` is only used through the protected new bridge path of this Controller. The general ERC20 authorization remains valid, but is not automatically rebind to the new Outbox. Details on the Controller, registration, actual disposition, and redemption rules are provided in §21.5–6; the new bridge asset Mint and refund Restore are mutually exclusive business entries, both calling on the real `mint` of the original Token, without changing the old Token Code. SC17; T17/T18/T19/T24.
<a id="sc-14"></a>
## 14. GenericCaller, CREATE2 and Gas guarantees

### 14.1 Source Identity and Factory

The same exact SourceKey (§8.3) is permanently unique as GenericCaller in the target chain, and different SourceDomain/sourceSender do not share the permission subject; the Caller addresses in the two chains do not need to be identical. When the source Router is the actual sender, the isolated unit is referred to as Router. For the target, see `msg.sender=Caller(SourceKey)`; it does not replace the source EOA, Executor, or Dispatcher. The balance/nonce of the source sender in the target chain remains unchanged.

CallerFactory only accepts the current active Generic message from a trusted Dispatcher. A standard CREATE2 address is calculated based on the frozen historical Factory address, Salt=SourceKey, and complete InitCode (including the fixed Dispatcher, SourceDomain/sourceSender, and Caller historical versions) when the source domain is activated.

```text
CallerAddress = last20(Keccak256(0xff || FactoryAddress || Salt || InitCodeHash))
```

Using a complete immutable Caller, static source is bound during construction phase, without using Proxy/Clone, and public initialization or arbitrary calls are not allowed. The specification address can be resolved even before the account is created; it is created only after actual service begins and passes qualification/code-free waiting checks as well as a full budget review. Existing accounts must verify the actual code/source and expected address, not just the code length; creation/identity mismatch results in protocol failure. The L1 historical Factory is immutable, and the L2 fixed Factory hard fork upgrade retains the old domain's InitCode/address and the actual derived capability of the uncreated historical Caller; a new domain forms a new key, and the old external allowance is not migrated or rebound. The Factory has no general creation mechanism for arbitrary code/external callback entries.

### 14.2 Activity Context and API

```solidity
struct ActiveMessageContext {
    bytes32 messageID;
    bytes32 sourceKey;
    address caller;
    bytes32 callCommitment;
    bool active;
}
interface IGenericCaller {
    function sourceDomain() external view returns (bytes32);
    function sourceSender() external view returns (address);
    function execute(bytes32 messageID, address target, bytes calldata data,
                     uint64 targetGasLimit) external returns (bool success);
}
```

After passing the qualification, Dispatcher binds the Specification Caller address and the current MessageID/SourceKey/target/calldata/targetGasLimit (callCommitment uses independent fields of the specification). It only allows the current protected call chain to execute. Factory verifies the current active context and creates/verifies the corresponding address; Caller only accepts a fixed Dispatcher, verifies its own source, address, active message, and parameter commitments, and then performs a real zero-value CALL. Static sources can be queried permanently; dynamic values such as MessageID/Source/target can only return real values during active periods. Normal exit clears them, and exceptions are rolled back based on the real EVM; the previous valid dynamic identity cannot be retrieved. The target dApp independently verifies the Specification Caller address, source, and application permissions, and does not trust any contract self-report. Caller does not inherit Ownable, has no public forward, any ETH expenditure, DELEGATECALL/CALLCODE, destruction, or identity rebinding. Internal calls on ordinary targets are executed according to actual EVM rules, without adding any system privileges.

### 14.3 Real-Full CALL Gas

Both source Owners can call `setGenericLimits(uint64,uint64)` on their own Outbox. The target gas ceiling must be positive. Zero requested gas is legal. Count decoded calldata bytes, including the selector for ABI calls. Zero bytes permits only empty calldata. Before raising either ceiling verify cold first delivery at both maxima under the applicable fork, including proof, Caller creation and accounting.

The source envelope fixes `targetGasLimit` as the execution gas delivered at entry to the zero-value target CALL. After input memory expansion and fork-specific overhead (including cold EIP-7702 delegation), the Caller requires `G - floor(G/64) >= targetGasLimit` and retains its return reserve. EIP-8037 forwards the transaction's available state-gas reservoir to child frames. Its balance depends on the enclosing transaction and earlier operations. A callback budget must therefore cover the intended work with an empty reservoir, including cold writes and state creation. Each submitted envelope keeps its original execution budget and fee terms across changes to the source maximum.

The outer transaction must fund proof verification, first-use Caller deployment, context cleanup, outcomes and batch fee accounting. Failure in those layers reverts the transaction and leaves the message eligible for delivery. The maximum supported source workload must fit an ordinary target transaction. Verify this with actual execution.

Based on the actual CALL code loading rules, the targets are determined as follows: Normal non-empty codes can be executed; Direct Precompile access under the execution fork is executed according to standard semantics; Other empty code loading targets are in the WAITING state. When EIP-7702 is enabled, only one delegation is resolved according to historical rules, and Precompile to or treated as empty code by delegation still remains in the WAITING state; The delegation indicator itself is not considered a valid target code, and recursive parsing is not performed. The internal business forwarding in normal proxies is determined by the actual CALL, and it is not inferred whether the application operation has been completed.

Source quotation and submission accept nonzero precompile addresses under the usual Generic fee and gas rules. On the controlled Osaka/Amsterdam deployment, the destination Dispatcher requires executable bytecode. Direct precompiles with empty bytecode therefore remain in WAITING with an open outcome.

### 14.4 Results, returned data, and failures

Formal specification Low-level: `CALL(target, targetGasLimit, value=0, calldata)`, only uses real success bits. By default, V1 does not copy target returndata; it only returns the formal success bits required by the protocol to avoid return-data bomb. The return value of the outer Caller is strictly validated with a fixed length, but the implementation and resources require verification. When CALL returns as Succeeded, it includes cases where ABI returns false or there are no business effects inside the ordinary agent but CALL succeeds. Standard failures such as real target REVERT or OOG are captured, and if submitted externally, it results in Failed. Errors from Caller, Factory, or Dispatcher, insufficient resource availability, or other protocol errors for rollback do not wrap the error as target false. WAITING states such as not deployed or paused do not trigger CALL, consumption, or Earn. Each message can have at most one successful submission of real CALL; external rollback has no formal final state, and Generic that has already reached its final state is not automatically retried, nor is a principal refund generated. Cross-entry activity locks follow §11.4, and assets and Generic calls share the same message status mapping (§11.3). SC13; T19G, V22/V45/V51, EX08–EX10/16.
<a id="sc-15"></a>
## 15. Bridge fees, FeeLedger and operating funds

### 15.1 Source rate, quotation, and actual charges

The L1BridgeHub Owner sets the E→M tariff in one call. The three prices in ETH wei apply to the base charge, each byte and each unit of gas. All assets and mapping versions share the fourth field, `uint64 assetServiceGasUnits`, initially 50,000. The L2Outbox Owner sets the fixed fee in METIS wei for M→E. Each change increments `uint64 FeeVersion` within that source instance and emits the new rate. Reject overflow and stale quotes, including a return to earlier rate values. Capture the fee, version, domain and business parameters before calling external assets. A callback that updates rates affects later sends. Changing the fee algorithm or the source domain requires a reviewed upgrade.

`BridgeVersion` fixes the format of both payloads. Each `uint32 MappingVersion` independently identifies the approved asset terms. Bind delivery, retirement, principal accounting and refunds to the original AssetID, mapping version, direction, nonce boundary and payees. A new mapping leaves the Outbox nonce sequence, consumed messages and historical refund rights intact.

```text
E2M FeeETHWei = baseFee + bytePrice * CanonicalMessageBytes
                        + gasPrice * ServiceGasUnits
M2E FeeMETISWei = fixedFee
```

`CanonicalMessageBytes` measures the entire canonical Envelope excluding the outer transaction ABI and proof. Compute the encoded length, calculate the fee with checked arithmetic and verify that the final encoding retains that length. `ServiceGasUnits` uses the frozen Generic targetGasLimit or the common Hub asset weight at send time. This pricing weight gives no execution guarantee. Retain the rate history and state evidence needed to recompute the committed charge.

A zero asset weight retains the base and byte terms. Each successful `setFees` call, including a repeated tuple, advances the global Hub feeVersion once. Overflow reverts the entire write. The Hub emits a complete FeeConfigUpdated snapshot at initialization and at each subsequent version. Audit by the Envelope version even if an authorized callback writes a newer configuration before MessageAppended. Outer failure rolls the callback back too. Registration and Generic limit changes leave the version intact. L2 has only its independent fixed fee.

The sending entry provides `expectedSourceDomain` and `expectedFeeVersion`, which must match the current source domain and fee version respectively. `quoteAssetFee` / `quoteGenericFee` publicly returns the current SourceDomain, fee amount, FeeVersion, and pricing basis; the Asset quote is bound to a specified AssetID/MappingVersion and MappingCommitment. The quote is not a future commitment. `msg.value` exact payment; no excess or refund callback is accepted:

| Send | Precise value |
| --- | --- |
| L1 ETH Asset | ETH Principal + ETH Service Fee |
| L1 ERC20/METIS Asset or Generic | ETH Service Fee |
| L2 native METIS Asset | METIS Principal Amount + METIS Service Fee |
| L2 ERC20/L2ETH Asset or Generic | METIS Service Fees |

E→M: The actual full fee enters the protected ETH-backed funds in L1BridgeEscrow; M→E: The actual fixed fee enters the L2OperationsVault. Asset locking/destruction, fee collection, and Append are atomic operations—on failure, the service fee and principal conversion are reversed. Regular transaction execution fees (with separate DA for Metis) follow the actual rules. Historical fees are not repriced based on future rates, exchange rates, actual Gas costs, batch processing, decommissioning, or refunds. V1 does not include automatic payment, cross-chain reimbursement, refunds, Paymaster, or additional operational fee contracts. SC09/14, V21/V28–V34/V75, EX14/16.

### 15.2 L2FeeLedger (P1)

The Fee Ledger tracks source ETH fees in wei and uses `BusinessOwner` for two-step ownership transfer. The current Owner controls claims. The ledger settles claims in L2ETH through the dedicated mint entry.

```solidity
// Logical state, including inherited ownership.
address owner;
address pendingOwner;
uint256 totalEarnedETHWei;
uint256 totalClaimedETHWei;
```

```text
totalClaimedETHWei <= totalEarnedETHWei
claimableETHWei() == totalEarnedETHWei - totalClaimedETHWei
```

For each E→M message the first committed transition to `Succeeded` or `Failed` earns its full historical ETH fee. Only L2BridgeDispatcher may call `accrueExecutorFee(amountWei)`. It sums eligible fees with checked arithmetic and accrues the batch total once inside the guarded call. Skipped messages, duplicates and outer reverts add nothing. The ledger reconciles cumulative amounts without enumerating messages, creating individual claims or allocating fees to validators, sequencers, DA providers or provers. The accrued balance persists through Fee Ledger ownership transfers. Unearned fees remain liabilities even during pauses, loss of connectivity and shutdown. None of those events authorizes a refund or withdrawal.

```text
claimETH(recipient, amountWei):
    enter claim guard
    require msg.sender == L2FeeLedger.owner()
    capture identity/recipient/amount; require nonzero recipient, positive amount <= claimable
    totalClaimedETHWei += amountWei
    L2ETH.mintL1BridgeFee(recipient, amountWei) // fixed fee-only mint
    emit actual ExecutorFeeClaimed; exit guard
```

`claimAllETH(recipient)` Reuse the same core, with full actual amount read at the entrance, still requiring positive values; public queries for `claimableETHWei` and cumulative amounts. Earned funds can be claimed via regular transactions, without Gwei conversion or different block levels being accepted-finalized; failed real rollbacks result in debt/supply/event issues. Only the current Fee Ledger Owner can claim the balance and choose the recipient. Worker changes leave the balance available to that Owner. L2 soft Claim does not grant the right to pay real ETH in advance during L1. SC14; T17 is responsible for the independent FeeLedger, EX14/16.

### 15.3 M→E Operating Funds and Independent Costs

T18 and T18D share L2OperationsVault (§3.5). Only the fixed service fee goes to this vault. The asset principal follows its mapping’s Lock or Burn rules. Each successful append has one matching BridgeFeeCollected event, including zero fees. The vault owner gains no rights over principal or ETH claims.
<a id="sc-16"></a>
## 16. Bootstrap, Lifecycle, and Pause

### 16.1 Core Bootstrap and Specific BootstrapProof

Start with bridge sending disabled and NORMAL execution, DA and Settlement independently operational. Once per network and Settlement instance, release operators authenticate a specific Accepted-finalized record with `postAnchor.executionHeight > GenesisExecutionHeight` using native evidence. A later consensus-only record may carry that execution anchor. Retain this evidence for subsequent routes.

Prepare receiving before enabling sending separately for each direction, Outbox instance, asset and MappingVersion or Generic version. Ethereum verifies the exact Accepted state and the receiving readiness opening. On Metis, Generic and asset activation both require proofs of the Settlement record and Ethereum Dispatcher readiness under the same applied L1Origin state root. For each readiness or refund opening, including messages from sealed Epochs, authenticate the Dispatcher proxy address and code hash against the Genesis binding under that opening’s state root. Prove readiness or terminal status and entitlement directly in the authenticated proxy storage. Protected ProxyAdmin governance preserves historical storage and semantics across compatible upgrades.

```mermaid
flowchart LR
    A["Genesis: Disabled"] --> B["real NORMAL / DA / full ZK"]
    B --> C["specific Accepted-finalized; E > G"]
    C --> D["target RECEIVE_ENABLED"]
    D --> E["source verifies prepared fact"]
    E --> F["source SEND_ENABLED"]
```

For E→M, L2BridgeDispatcher records receiving readiness. L1BridgeHub verifies that fact against the Metis execution state root in the selected Accepted record. For M→E, L1BridgeDispatcher records readiness and L2Outbox verifies it against the Ethereum state root of an Applied L1Origin. Bind each opening to the network, bridge instance, SourceDomain, direction and the asset’s exact AssetID, MappingVersion and MappingCommitment (§12.1) or the Generic feature version. Readiness persists in the receiving Dispatcher independently of pauses. Neither direction requires the other to start first.

```solidity
function enableReceiving(bytes32 lifecycleKey, bytes calldata bootstrapProof) external;
function enableSending(bytes32 lifecycleKey, bytes calldata bootstrapProof,
                       bytes calldata receivePreparedProof) external;
```

The Owner can only trigger the inspection entry point; it does not skip actual deployment, historical data, Bootstrap, target receiving preparation, or functional allowed domains. On-chain verification confirms the actual verifiable facts; real audits, maximum resources, Executor operations, and other G access controls are first approved by the release process and are not fabricated as independent verifiable facts on the chain. T25 E→M automatic services and M→E permanent public proof data/client self-execution require directional joint approval; optional submission is not a prerequisite for M→E initiation. Core bootstrap-first does not rely on an unenabled bridge or online Executor. METIS also has fixed release, reserve, and payment access controls. The inheritance assets of `legacy-migrate` must also meet §21 requirements for closure/clearance, layout, real migration, special asset access, and payment approval; only directional independent release passes through full departmental bans. Assets that have not completed approval remain Disabled/PendingEvidence, and cannot be directly activated through migration. SC15/16 (legacy also includes SC17); V26/V78/V79, DZ13, EX16.

### 16.2 Permanent Lifecycle and Local Pause

| State Domain | Legal Conversion |
| --- | --- |
| Source sending | DISABLED → ENABLED → CLOSED (irreversible shutdown); separately from instance-wide shutdown for specific asset directions |
| Target recipient | DISABLED → PREPARED → RETIRED (only for legally permanent decommissioning of assets); RETIRED implies historical context |
| Local pause | The source Owner controls all new sends on that chain. The destination Owner independently controls all ordinary delivery there. |
| Message restriction | The destination Owner may switch a single asset or Generic ID between `None` and `Disabled`. |

LifecycleKey must be bound to the complete network, bridge instance, domain, direction, asset mapping version, and MappingCommitment (or Generic feature version), without mixing different historical identities. Source `SendEnabled` indicates it has been legally activated and not permanently shut down; actual execution requires further verification of local suspension/business conditions. For standard delivery, historical ReceivePrepared, non-Retired, non-DeliveryPaused, and actual business safety conditions are required. For decommissioning, historical preparation, legally irreversible Retired, actual non-delivery, and inherent proof/permissions/resources are required; standard delivery suspension does not cover legal decommissioning. Legal refunds only follow the actual conditions specified in §17, and are not affected by standard suspension; historical ETH Claim, operational Vault, Treasury, native requests, and entity management also do not inherit bridge standard suspension.

Apply [the per-message check](messages.md#113-message-status-and-delivery-controls) after verifying proofs. Neither resuming nor lifting a restriction can reverse permanent retirement. The two-stage retirement branch precedes both restrictions. No wait creates a timeout refund. See SC01 and SC15, main specification §5.4 and §6.9.

<a id="sc-17"></a>
## 17. Permanent decommissioning of assets and refunds

### 17.1 Two-stage permanent decommissioning and exclusive boundaries

The only business predicate that results in Asset Failed is a legitimate two-stage permanent decommissioning of the complete AssetID + MappingVersion + Direction combination, which is not due to timeout, pause, insufficient reserve, missing Executor, or failure of a regular target. The source inspection Owner entry `closeAssetSending(lifecycleKey, redemptionEvidence)` permanently disables the new sending of a specific mapping direction after meeting the applicable redemption preservation conditions, with the actual Outbox instance and the globalCount at that time being exclusive. `closeSourceNonce` allows other assets/Generic to still share Outbox addition; there is no deactivation of the Epoch/nonce for a single asset. The source shutdown and instance switching are mutually exclusive with all affected sending and asset callbacks.

```solidity
struct RetirementBoundary {
    bytes32 sourceDomain;
    bytes32 outboxInstanceId;
    bytes32 assetId;
    uint32 mappingVersion;
    bytes32 mappingCommitment;
    uint8 direction;
    uint64 closeSourceNonce;
}
function closeAssetSending(bytes32 lifecycleKey,
                           bytes calldata redemptionEvidence) external;
function retireAssetReceiving(RetirementBoundary calldata boundary,
                              bytes calldata sourceClosureProof) external;
```

The target Owner must prove source closure under an Applied L1Origin for E→M or a specific Accepted execution state for M→E. Retirement excludes delivery callbacks and permanently records the boundary for the full historical MappingCommitment. The proof must match the local mapping, domain, instance and direction.

Messages may still complete normally before target retirement. Afterwards a submitter must prove membership for each undelivered message below `closeSourceNonce`. Check terminal states and payment exclusivity first, then apply retirement before ordinary pauses. The first E→M terminal transition credits the full fee to the Executor ledger. M→E execution remains public. No administrator can fail individual messages or reactivate a retired version. A new MappingVersion needs its own preparation and activation. Preserve all old roots and liabilities.

**Planned Retirement and Historical Repurchase Path.** The ability to perform normal repurchase from M→E is reviewed based on actual redemption responsibilities (specifically, Token and underlying assets/support funds; ETH involves fixed L2ETH and fee responsibilities, while METIS involves the same native equity and Reserve). Closing sending, target retirement, Outbox instance switching, mapping/Adapter/code changes must not cause assets still under historical responsibility to lose the last activated path that can fulfill the real Burn/Lock→L1 Unlock according to original responsibilities. This condition also protects the supply of LegacyStandardERC20 and its new bridge responsibilities inherited from migration; the LegacyTokenController, the mapped version, and the authorized intake/Burn/Restore paths that depend on the last legal repurchase must not be arbitrarily disabled or replaced. The conditions allowing the exit of the old version are:

- Existing supported continuation path: The complete configuration on both sides of the new mapping/instance is consistent, and the specific BootstrapProof and target receiving preparation/source sending setup have been established (new source can be enabled during the same atomic switch when switching instances; target preparation must be completed first). It supports the original **same** representation of Token (fixed L2ETH for ETH, same native rights and Reserve for METIS), as well as the same real L1 asset/reserve responsibility. It has the correct old asset authorization, Burn/Lock, Unlock, and necessary historical refund capabilities. There is no requirement for the old holder to exchange coins or migrate allowance (identity remains unchanged), and no duplicate calculation of the same supported funds. A new version that supports only a new Token cannot serve as the continuation path for the old Token. The unfinished old messages retain the original mapping and delivery/decommission/refund authentication paths.
- Or: All real responsibilities have been settled. This is proven by a consistent authentication double-chain section, indicating that the representation supply for this responsibility category (including CL/EL rights under METIS) is zero, all outstanding principal amounts are cleared, and any remaining Burn/Lock refund responsibilities are zero. Additionally, ETH must prove that all unearned E→M service fees and unclaimed debts are settled, including the ETH fees paid for Generic/other asset E→M. The source of new responsibilities, pending Mint/Recovery and fee sources must be permanently closed or excluded from future generation by verified rules; a single-point observation with zero balance/supply cannot serve as proof of settlement. Settlement cannot be replaced by manual write-offs, pauses, permanent chain stops, or incorrect transfers of reserves.

This is a planned shutdown and a release gate; both parties shall verify based on actual historical configurations, activated continuity paths, and verifiable evidence of status, rather than relying on self-declared information from ordinary Owners or merely an increased MappingVersion as proof of continuity. On the source side, it is necessary to verify the current local activation status, frozen configurations, and the actual readiness of the authenticated peer within the same sending/shutdown protection domain; on the target side, permanent decommissioning can only occur based on the actual finalized shutdown fact from the source, without inferring the current availability of the peer from historical evidence. The normal shutdown sequence must ensure that no jointly submitted source status exists in a situation where responsibility exists but no continuity path is available; all switching and shutdowns are subject to the same protection domain. Full cross-chain liability settlement requires T19 to provide an authenticated cross-chain state cut, complete details, and evidence of no further debt accumulation; the actual verifiable shutdown predicate and input encoding must be approved and frozen for that deployment, with default disabling if unfrozen—passing off-chain audits alone cannot substitute for the required on-chain conditions. When the necessary evidence cannot be provided or the corresponding executable shutdown conditions are not frozen, permanent shutdown of the last redemption path shall not be enabled; normal redemption or use of existing standard suspension shall be retained. No new global SolvencyOracle shall be created, nor shall each normal transaction be required to synchronize liabilities across both chains. If future shutdown of continuity paths continues, the same conditions shall apply; sequential shutdowns via multiple versions/instances are not permitted as a workaround. Security incidents may suspend affected paths according to existing rules, but no guarantee is provided for forced inclusion, exit after a chain halt, or permanent availability, nor does this introduce timeout refunds.

### 17.2 Source Principal Liability and Permanent Paid Amount

Source Hub/Outbox is saved in a real Lock/Burn, charged, or Append atomic path.

```solidity
mapping(bytes32 => bytes32) sourceAssetCommitments; // indexed by MessageID
// source-side Dispatcher: sole refund payment protection
mapping(bytes32 => bool) refundPaid;
```

The source principal commitment is derived solely from the certified Canonical Envelope and its unique historical mapping.

```text
SourceAssetCommitment = Keccak256(abi.encode(
    DOMAIN_SOURCE_ASSET, MessageID, SourceDomain, SourceNonce,
    AssetID, MappingVersion, MappingCommitment, LockOrBurnType,
    Amount, RefundRecipient))
```

`LockOrBurnType` Is uniquely determined by the source direction and frozen AssetType/MappingCommitment, with SourceDomain bound to the instance/direction. MessageID binds all Envelopes (including actual sender, recipient, and fees). It does not include hidden managed transactions, future TxHash, payment flags, or other variable fields that cannot be recalculated via authenticated Envelopes and frozen configurations. The source records this commitment after the actual Lock/Burn succeeds and is saved after Append for the same transaction; the target verifies the semantic of the historical source contract and IMT members before recalculating the same value, without requiring independent StorageProof for each principal. The source refund is recalculated and compared with the actual source Storage to verify existence and unpaid amounts. It cannot be set or replaced by administrators; no storage copies are created for each complete Envelope. All source refund entries share a unique `refundPaid`, which is uniformly authenticated and protected by the source side Dispatcher (the source Hub/Outbox only provides protected original responsibilities; Escrow/Reserve/Token only pay according to the inspected path). There are no disconnected paid authorities maintained in different Adapters or old/new entries. After permanent payment, the anti-duplication and historical proof capabilities are retained, and upgrades cannot reset them.

### 17.3 Target: RefundEntitlement

```solidity
struct RefundEntitlement {
    bytes32 sourceDomain;
    bytes32 messageID;
    bytes32 assetId;
    uint32 mappingVersion;
    uint256 amount;
    address refundRecipient;
    bytes32 sourceAssetCommitment;
    bytes32 retirementBoundaryID;
}
mapping(bytes32 => bytes32) refundEntitlements; // target Dispatcher: canonical commitment
```

The full domain and Boundary bind the direction and instance. The `sourceAssetCommitment` binds the original Lock/Burn liability. The destination recomputes this commitment uniquely from the authenticated Envelope and frozen MappingCommitment under §17.2. Self-reported commitments and additional hidden fields are rejected. The same transaction records destination `Status.Failed` from `None` or `Disabled`, permanent consumption, and the unique complete entitlement commitment, and publishes the full `RefundEntitlementCreated` event data. The entitlement must be established when failure is recorded. Prior successful deliveries are unaffected. Finalizing retirement creates no Caller and makes no call to the target. The refund entitlement establishes the unique irreversible fact that principal was never delivered. Actual source payment is a separate fact. The destination entitlement remains provable from its actual Storage over the long term, including after ordinary pauses, upgrades, or eviction of old roots.

### 17.4 Public Refunds and Actual Payments

Open the exact original Envelope and historical mapping commitment. Neither source nor destination consults a current asset weight to validate principal, entitlement or payment. The original service fee remains earned.

```solidity
function refund(bytes calldata originalEnvelope,
                RefundEntitlement calldata entitlement,
                bytes calldata targetStateProof) external;
```

```text
refund:
    enter shared refund/payment guard
    parse full canonical original asset Envelope; recompute MessageID and responsibility
    authenticate concrete finalized target state and historical Dispatcher identity/layout
    verify status word 2 at keccak256(abi.encode(messageID, uint256(0))) and exact RefundEntitlement commitment
    verify full source domain/mapping/amount/refundRecipient/retirement and source commitment
    require actual sourceAssetCommitments match and current refundPaid == false
    pay exact original principal via approved original Lock/Burn reversal path
    atomically record permanent refundPaid and actual PrincipalRefunded; exit guard
```

| Direction | Final Target State Certification | Real Source Refund |
| --- | --- | --- |
| E→M | Execution state root of the exact Metis Accepted record → Target Dispatcher History Account/Storage Proof | L1 ETH/ERC20/METIS ERC20 Escrow: Original Money Return |
| M→E | The truly finalized StateRoot of Ethereum has been applied to the complete history proxy/Storage Proof of the Dispatcher from L1Origin to the target. | L2 native Reserve Release or Inspection-Enabled Recovery ERC20/L2ETH Burn |

Any submitter may submit on behalf of Gas, and the recipient must be the refundRecipient frozen by the source, with no alternative designated. For Native ETH/METIS payments under §12.5, other assets are subject to fixed escrow/tokens or the applicable LegacyTokenController audit, using the historical Adapter operation plan (§12.2). Payments/paid are atomic; failures/outer rollbacks preserve original rights; the target Failed is not canceled, messages are not reopened, Append is not performed again, and previously earned fees are not returned. Target success and Failed are permanently mutually exclusive; the actual refund from the source can only be based on irreversible failures and genuine responsibilities. Historical irreversible evidence can be reused, but the current unpaid amount from the source must be verified each time; the evicted L1Origin re-proves its permanent rights from the current valid authentication status, and cannot be replaced with any old root, Receipt/Event, or source IMT for the target state proof. Executor constructs `BuildRefundProof` as needed, without creating a Refund Tile, and does not hold the Owner key. SC15; T19, V23/V48/V78, EX12/14/16.
<a id="sc-18"></a>
## 18. Capital conservation and cross-chain settlement

### 18.1 Real native supply and pool isolation

The CL `ConsensusCustodyGwei` and EL actual METIS Wei under the main specification §4.1 are conserved together (1 Gwei=10^9 Wei), with real deposits/raw withdrawals/fines being proportionally converted across domains; standard fees, DA, and Treasury/operational pools are based on the actual EL balance flow, without establishing additional native assets. The bridge principal is independent of native Bond/Reward/Bid, operational funds, and Treasury; L2FeeLedger is an ETH Wei debt and not part of METIS. The actual source of each principal, whether from Lock/Burn, target delivery, or actual refunds, as well as historical fees, are classified by certified aspects, and target Failed or Claim intentions are not considered paid amounts. The actual available balance is independently verified by each fund contract; if the balance is insufficient, a fail closed/safe block occurs, and neither Minting nor usage of other pools occurs automatically.

### 18.2 ETH Support Relationship

Verify the actual ETH-backed balance `B_ETH` belonging to this bridge (including existing backed funds that have completed migration and belong to this bridge, excluding those not covered by other domains), using the same causally consistent dual-chain accounting framework—each item is counted only once.

| Category | Meaning |
| --- | --- |
| `P_EM` | ETH principal locked successfully at the source and still awaiting delivery or a source refund |
| `F_unearned` | The real lock E→M service fee has been established, and the first legal final state has not yet occurred. |
| `F_claimable` | Unclaimed/Unminted ETH Wei debt |
| `S_ETH` | L2ETH Total Supply (both the principal and minting fees are unified) |
| `P_ME` | ETH principal that has been burned but not yet actually unlocked or recovered from the source |

```text
B_ETH >= P_EM + F_unearned + F_claimable + S_ETH + P_ME
```

| Atomic Business Facts | Category Changes (Amount a) |
| --- | --- |
| E→M ETH Source Lock | B_ETH += a; P_EM += a |
| E→M Source Service Fee Lock-in | B_ETH += a; F_unearned += a |
| ETH Target Asset Mint | P_EM -= a; S_ETH += a |
| First terminal transition | F_unearned -= a; F_claimable += a |
| FeeLedger Claim/Mint | F_claimable -= a; S_ETH += a |
| M→E L2ETH Burn | S_ETH -= a; P_ME += a |
| M→E Actual L1 Unlock | B_ETH -= a; P_ME -= a |
| E→M Source: ETH, Actual Refund | B_ETH -= a; P_EM -= a |
| M→E Burn: Actual Recovery of Principal | P_ME -= a; S_ETH += a |

Disabled assets remain in transit. After retirement, principal stays in transit until payment on the source chain. Earn is not revoked due to principal refunds. ETH fees are only redeemable through normal verification processes like Burn/Unlock after Minting, and there is no L1 FeeClaim. L1 does not need to synchronize the L2 Earn/Claim categories for each operation; real escrow custody, current actual balance, legal cross-chain proof, and unique payment rules jointly protect the above categories, and off-chain audits reconstruct these categories based on authentication history. The overall escrow balance or remaining support capacity is not considered as an allowance for arbitrary spending. Standard ERC20 is independently verified based on the underlying asset to determine actual support and all historical supply/in-transit principal (excluding ETH fee categories). Multiple representations of the same underlying asset Token (including LegacyStandardERC20) are counted separately according to their actual Token identity, and the same Token is not counted multiple times due to MappingVersion; the actual support balance is counted only once based on the underlying asset.

### 18.3 METIS Fixed Issuance and Independent Solvency Gates

Fresh: The initial support evidence before activation uses the same Ethereum finalized execution root and its recorded specific Accepted L2 root. Verify both the Hub and Escrow proxy addresses and runtime code hashes against Genesis. Prove the Hub checkpoint, Escrow liabilities and token backing at that same Ethereum state. Deployment audit verifies the Hub’s immutable Escrow dependency. Governance must preserve it across upgrades. The code and funding opening for both chains are also verified separately. The fixed issuance volume is equal to the initial Reserve; the Escrow is funded and covers circulation outside the Reserve. The delivery and refunds during the operation period still follow the respective messages, final states, and payment eligibility verification. [Controlled Acceptance](../../plans/m6.md#native-asset-startup-capital)

V1 L1 METIS ERC20 must have a fixed issuance; new Mint is prohibited, and a normal Burn does not create an allowance to reissue. The real Token code, issuance permissions, and upgrade authority must be proven, and cannot be inferred based on source code or balance. The real initial support amount of L2NativeReserve in `fresh-genesis` is equal to the certified L1 totalSupply, proving the legal funding source and conservation of native supply. The actual initial reserve balance and legal native initial state in `legacy-migrate` are determined by the main specification §11 and metis-l2state. This document verifies the actual initial state, complete native rights, and legal supply conservation, without specifying a State conversion or initial balance construction algorithm. Other domain usage cannot be supported repeatedly. Verify both deployment modes as follows.

```text
B0 >= U0                        // initial cut; no new in-flight principal
B >= U + P_EM + P_ME            // all actual consistent accounting cuts
```

`B` represents the actual METIS support principal for this bridge on L1 (including the funds from completed migration, after deducting liabilities in other domains that this bridge has not assumed); `U` refers to all native redemption entitlements outside the L2 Reserve, including existing entitlements and those that can arise from valid internal settlements, including the actual EVM balance and the complete CL ConsensusCustodyGwei×10^9 (principal, returns, unallocated pool, pending settlement Treasury, other rights – no double counting across domains). `P_EM/P_ME` denotes the principal that has been successfully sent in each direction but not yet delivered/refunded from the source. U already includes METIS service fees, and no additional fee liabilities are added. The actual native support balance applicable to WrappedMetis is included within the U’s EL rights, without adding its ERC20 totalSupply. The target Failed remains counted as principal in transit, as it has not been refunded.

| Business Facts | Change (a is the principal) |
| --- | --- |
| E→M Source Lock | B+=a; P_EM+=a |
| E→M Reserve Release | U+=a; P_EM-=a |
| E→M Actual Source Refund | B-=a; P_EM-=a |
| M→E Lock: Put into Reserve | U-=a; P_ME+=a |
| M→E L1 Unlock | B-=a; P_ME-=a |
| M→E Actual Source Refund | U+=a; P_ME-=a |

CL/EL legal internal transfers do not alter the total count of the same rights; reducing the actual legal Burn of U or not adding new legal support funds into the available balance does not trigger automatic disbursement, coinage, or reissuance. When there is a lack of fixed issuance, sufficient real support, or evidence of consistent repayment, the METIS mapping remains Disabled/PendingEvidence, without blocking core and other assets accessed through independent gateways. T19 is responsible for activating evidence, converting non-variable values, and conducting operational audits; T02/T24 provide real initial evidence. This relationship does not add any real-time query for the balance on another chain, SolvencyOracle, CL status, or new block obligations for each transaction. Executor only derives authentication reconciliation and alerts; UNAVAILABLE without relevant data. SC12/14/15/16, V79, EX14, G-A/G-F/G-G.

### 18.4 Initial support for legacy assets (only for legacy-migrate)

After the old bridge is closed and all fund transfers and settlement are completed, the actual L2 supply and Reserve outside the target Genesis inheritance must be reconciled with the actual L1 support funds received, in accordance with §21.7. The new bridge starts with no sent undelivered principal or historical fee claims; all subsequent new obligations are converted in good faith according to §18.1–18.3, and no separate liability account is created due to the asset originating from the old chain. Assets with insufficient support cannot be activated; their existing obligations are not removed, nor can they be compensated by the support balance of other assets or fabricated supply. SC17.

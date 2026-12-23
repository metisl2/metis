# Bridge Messages, Historical Proofs, and Execution

[System Contract Specification](README.md) / [Design Audit Index](../README.md)

Verify message domain, historical layout, range proof, and unique consumption on the target side.

Implementation entry: [contracts/contracts/shared/proofs](../../../contracts/contracts/shared/proofs) / [L1 source message queuing](../../../contracts/contracts/l1/L1BridgeHub.sol) / [L1 target execution and principal delivery](../../../contracts/contracts/l1/L1BridgeDispatcher.sol) / [contracts/contracts/l2/bridge](../../../contracts/contracts/l2/bridge). development evidence: [M6 historical messages and agent permissions](../../plans/m6.md#historical-messages-and-agent-permissions) / [M6 native asset two-way messages and refunds](../../plans/m6.md#native-asset-two-way-messages-and-refunds).

<a id="sc-8"></a>
## 8. Bridge Envelope and Canonical Commitments

### 8.1 SourceDomain, message types, and source locations

Both directions use the same logical ABI/Codec; independent source domains and Outbox instances are present. L1BridgeHub and L2Outbox are each uniquely assigned the global `uint64 SourceNonce` within their instances. The Asset/Generic count is shared and is not reset based on type, FeeVersion, Owner, or Epoch. SourceNonce equals the globalCount before successful addition; it does not represent the target execution cursor.

```solidity
struct SourceDomainDescriptor {
    uint256 sourceChainId;
    bytes32 sourceNetworkInstanceId;
    uint256 targetChainId;
    bytes32 targetNetworkInstanceId;
    bytes32 outboxInstanceId;
    uint32 bridgeVersion;
    uint8 direction;
}
enum MessageType { Invalid, AssetTransfer, GenericCall }
struct SourceFee {
    uint64 feeVersion;
    uint256 amountWei;
    uint64 canonicalMessageBytes;
    uint64 serviceGasUnits;
}
struct Envelope {
    bytes32 sourceDomain;
    uint64 sourceNonce;
    address sourceSender;
    MessageType messageType;
    SourceFee sourceFee;
    bytes payload;
}
```

`SourceDomain = Keccak256(abi.encode(Keccak256("METIS_SOURCE_DOMAIN_V1"), descriptor))`. The approved descriptor occupies seven ABI words (224 bytes). Its two network instances bind the source and destination, even on chains with equal chain IDs. An Outbox accepts only its configured direction and `BridgeVersion`. Version 1 selects the Envelope and payload encodings, MessageID, SourceKey, leaf, ordered nodes, empty tree, depth, range proof and RootIdentity rules. Reject any unsupported version before trusting the source or a cached root.

The descriptor, domain and EpochCapacity are immutable within an instance. Changing them or the tree semantics requires permanent closure to new appends and a new instance with a new domain and counter. Retain the old messages, Caller identities, proofs and unsettled obligations. Compatible code or layout changes must preserve these commitments and the evidence needed to verify them. A fee or Owner update retains the domain. `sourceSender` is the caller of the source entry. A Router calling that entry manages its own user permissions.

### 8.2 Payload and Canonical Bytes

| Payload | Required fields and their behaviors |
| --- | --- |
| AssetTransfer | AssetID, MappingVersion, applicable direction, amount (minimum unit), recipient, refundRecipient. The original Lock/Burn type that can be refunded is uniquely derived from the direction and freezing configuration; no additional business calls are required. |
| GenericCall | Target, complete calldata, frozen execution gas at CALL entry (targetGasLimit), and fixed zero call value. State gas follows the destination fork. |

`CanonicalEnvelope = abi.encode(Envelope)` ;The inner Payload also uses the standard ABI encoding based on its type. Unknown types, invalid domains/addresses/currencies, non-canonical dynamic offsets/trailing bytes, resource overruns, and non-canonical re-encoding of the inner layer are rejected. Source fees, FeeVersion, and required pricing fields use fixed-width ABI fields; the full encoding length for E→M remains unchanged regardless of the fee value (§15). Pricing fields where M→E is not applicable are uniquely standardized by the Codec, and ambiguous encoding is prohibited. The complete Envelope and recomputable pricing basis are recovered from event and historical state; a mandatory historical rate Mapping is not required. The Schema, actual enum, bit width, strict parsing rules, and domain constants in Appendix E are frozen.

In the development ABI, direction 0 corresponds to E→M, and direction 1 corresponds to M→E; the message type AssetTransfer is 1, and GenericCall is 2. Both the inner and outer layers encode a single tuple. The Generic Payload uses `(address target, bytes data, uint64 targetGasLimit)`, and the SourceFee uses `(uint64 feeVersion, uint256 amountWei, uint64 canonicalMessageBytes, uint64 serviceGasUnits)`. For E→M require the length of the canonical Envelope. Generic also requires units equal to the payload targetGasLimit. Asset units are the authenticated source snapshot and have no mapping constraint. M→E requires both fields to be zero for both kinds. Check the trusted domain and direction before using the message. A cached root still requires the position, membership proof and original bytes. [Generic shared vector](../../../spec/testvectors/bridge/generic.json)

### 8.3 Domain Isolation Commitment

```text
PayloadHash = Keccak256(abi.encode(DOMAIN_MESSAGE_PAYLOAD,
                        sourceSender, sourceFee, payload))
MessageID   = Keccak256(abi.encode(DOMAIN_MESSAGE_ID,
                        sourceDomain, sourceNonce, messageType, PayloadHash))
LeafHash    = Keccak256(abi.encode(DOMAIN_IMT_LEAF, CanonicalEnvelope))
SourceKey   = Keccak256(abi.encode(DOMAIN_SOURCE_KEY, sourceDomain, sourceSender))
```

The development domain uses Keccak-256 as the corresponding ASCII label, with the usage being `METIS_SOURCE_DOMAIN_V1`, `METIS_MESSAGE_PAYLOAD_V1`, `METIS_MESSAGE_ID_V1`, `METIS_IMT_LEAF_V1`, and `METIS_SOURCE_KEY_V1` respectively. The call commitment uses `Keccak256(abi.encode(Keccak256("METIS_GENERIC_CALL_V1"), target, data, targetGasLimit))`.

AssetTransfer inner tuple is set to `(bytes32 assetId, uint32 mappingVersion, uint8 direction, uint256 amount, address recipient, address refundRecipient)`. The direction matches that of the source domain, with positive amounts encoded in the smallest unit, and both the payee and refund addresses are non-zero values. [Shared Asset Vector](../../../spec/testvectors/bridge/asset.json)

Envelope does not include its derived MessageID/LeafHash; all target entries are recalculated from the full specification text, and the Hash is reported by the sender. AssetID, RootIdentityID, original principal liability, and refund/retirement commitments use separate fields. The source principal commitment is calculated and stored from the actual asset liability after the derivation of the full MessageID (§17); it is not allowed to refill the Envelope with the derived liability summary that contains the MessageID to create a loop. SourceKey only determines the historical Generic Caller identity and is not a message consumption key. Versioned encoding cannot retroactively reinterpret old messages. SC09; T17/T18/T25, EX01/02/04.

### 8.4 Source send atomicity and events

The source contract constructs the Envelope and leaf from the typed send operation. The SDK uses the following V1 entry points.

```solidity
function sendAsset(bytes32 assetId, uint32 mappingVersion, uint256 amount,
                   address recipient, address refundRecipient,
                   bytes32 expectedSourceDomain, uint64 expectedFeeVersion) external payable returns (bytes32 messageID);
function sendGeneric(address target, bytes calldata data, uint64 targetGasLimit,
                     bytes32 expectedSourceDomain, uint64 expectedFeeVersion) external payable returns (bytes32 messageID);
```

The actual sourceSender, SourceNonce, SourceDomain, payment amount, and version are derived from legitimate source entries, and callers cannot directly set these authoritative fields using input data. The asset identity must match the current legitimate sending mapping and the actual permissions of the chain; Generic targets and Gas/byte resources must fall within the limits of the approved source instance.

The business Owner of each source changes its own `maxTargetGas` and `maxDataBytes` together via `setGenericLimits(uint64,uint64)`. The Hub initializer, Outbox constructor and each successful update emit `GenericLimitsUpdated(uint64 maxTargetGas, uint64 maxDataBytes)`. A zero target ceiling reverts. A user may request zero gas. A zero data ceiling permits only empty calldata. Both bounds are inclusive. Count the complete target calldata including any selector against the byte limit. Quotes and sends use the current bounds. A limit update leaves the fee version and prior messages intact.

The source entry locks the actual sending eligibility, current source domain/instance, FeeVersion, and rate before external asset calls are made. It compares expectedSourceDomain with the current source domain and expectedFeeVersion with the current fee version. Any mismatch results in a rollback (including reusing old rate values or version numbers for new instances). The specification message is generated based on the actual call order. Locking assets/terminating, actual charging, source responsibility, nonce/IMT Append, and identical EVM transaction atomic commits are all atomic operations. Any failure results in no message being established, the count not changing, or the root being sealed. The source does not have limits on single transactions, windows, or uncollected exposure transactions; the amount is still constrained by the representable range, actual funds, and deterministic resource constraints. Permanent shutdown/instance switching must be mutually exclusive with sending (§16–17).

```solidity
event MessageAppended(bytes32 indexed messageID, bytes32 indexed sourceDomain,
                      uint64 indexed sourceNonce, bytes envelope);
event EpochSealed(bytes32 indexed domain, uint64 indexed epoch, bytes32 root, uint64 globalCount);
event AssetSendingClosed(bytes32 indexed id, RetirementBoundary boundary);
```

`EpochSealed` is emitted when the next append starts a new epoch and seals the full prior epoch. Asset closure emits the per-mapping retirement boundary.

`envelope` must be a complete Canonical Bytes, including internal call parameters and actual fees, rather than just a summary or outer calldata. The Executor can directly recover indirect calls/multiple Append operations from the actual complete Receipt, and verify the authentication root/count/affected snapshot root and consecutive nonce by block by block; the event serves as the original reference, and does not replace Storage or actual lock assets/destruction proofs. L2 uses CommonHead to index jointly installed history, and CL-only does not create fake Receipts; L1 only indexes real finalized sources. Permanent Envelope/Tile/RootRef/evidence are archived by the Executor, and not all historical calldata are stored on the chain; the original principal commitment and refund rights/reserved payments remain intact. SC09/10, EX01/03/06.
<a id="sc-9"></a>
## 9. Epoch IMT and RangeProof

### 9.1 Unified Tree Structure and Storage

```solidity
struct IMTState {
    uint64 globalCount;
    bytes32 currentEpochRoot;
    bytes32[32] frontier;
    mapping(uint64 => bytes32) sealedEpochRoots;
}
```

Both directions use a depth-32 ordered Epoch IMT with node hash `Keccak256(left || right)` and the EmptyHash sequence of the approved BridgeVersion. Each direction has a fixed instance, SourceDomain, BridgeVersion, tree rules and capacity `1 <= K <= 2^32`. K need not be a power of two. Determine whether an Epoch is sealed from the authenticated global count and verify its storage proof. A hash value alone cannot establish existence. The current Epoch, count and next nonce follow from globalCount as follows.

```text
globalCount == 0: epoch=0; epochCount=0
otherwise: epoch=floor((globalCount-1)/K); epochCount=globalCount-epoch*K
message n: epoch=floor(n/K); leafIndex=n%K
EpochStartNonce=epoch*K
RootGlobalCount=EpochStartNonce+EpochCount
```

The global count/nonce/multi-addition operations rely on the checked integer value. The EpochCount for `2^32` must have sufficient width. The tree remains the current root until a rollover occurs; it is sealed and switched only after the next successful Append operation. The count of all sealed Epochs is set to K. It cannot be reversed.

### 9.2 Append and Seal

```text
Append(canonicalEnvelope):
    require live source instance, authorized successful source operation
    nonce = globalCount; require checked globalCount+1
    derive epoch/count; require Envelope.sourceDomain == immutable instance SourceDomain
    require Envelope.nonce == nonce
    if count == K:
        seal exact previous currentEpochRoot at epoch, emit EpochSealed
        reset active frontier logical state; epoch++; count=0
    leaf = CanonicalLeafHash(canonicalEnvelope)
    compute incremental Keccak append from frontier and historical empty nodes
    update used frontier levels and derive exact 32-level zero-padded root
    if count+1 == 2^32: store complete root directly (no frontier[32] access)
    globalCount++; currentEpochRoot = resultingRoot
    emit exact MessageAppended
```

The count determines which Frontier entries are valid. Rollover must ignore stale entries from the previous Epoch. A full Epoch remains current until the next successful append seals it and opens the next Epoch. A reverted append leaves the count, current root and sealed roots unchanged. The Executor reconstructs intermediate roots from ordered leaves and retained nodes at levels 0/8/16/24. Test K=1, non-power-of-two values, K=2^32, the last leaf, the next append and multiple rollovers in a block. A change to K, the source descriptor or commitment semantics requires a separately approved new instance and domain under [§6.10](../protocol/bridge.md). Preserve all outstanding obligations and historical proofs.

Fresh Genesis binds `L1OutboxInstanceID` and `L1BridgeVersion` to Ethereum→Metis and `L2OutboxInstanceID` and `L2BridgeVersion` to Metis→Ethereum. Both use `EpochCapacity`. The source tree starts at `base = keccak256(abi.encode(keccak256("METIS_OUTBOX_TREE_V1"), sourceDomain))`. Capacity and global count occupy the low two uint64 fields of the base slot, respectively. The current root is at base+2 and the sealed root mapping is at base+35. `checkpointFor(domain)` returns the current root, global count and K for the bound domain. `sealedRoot(domain, epoch)` only returns earlier Epochs. Preparation, sending, retirement and delivery must match the configured domain. Mapping version replacement keeps the same nonce sequence and retirement boundary. The Metis→Ethereum Dispatcher checks the matching Accepted checkpoint directly or authenticates a sealed Epoch through the approved Outbox account and storage under that record’s execution state root.


EndBlock follows the [system entry and request encoding](system.md#44-native-normal-eight-stage-and-system-entry) for `L2Outbox.executionCheckpoint()`. Every NORMAL exports the enabled domain's checkpoint even when sending is paused or the tree is unchanged. A disabled domain has no Outbox request. CL-only heights inherit the checkpoint. The source domain commits to the bridge version, and the count determines the Epoch. CL keeps no additional tree or frontier. SC10, T17/T18/T25, V46/V77, EX02.

### 9.3 Contiguous RangeProof (same as algorithm when k=1)

```solidity
struct RangeProof {
    uint64 startNonce;
    bytes[] envelopes;
    bytes32[] auxiliaryHashes;
}
```

Maintain the same authentication RootIdentity and Epoch. Define `s=startNonce-EpochStartNonce` and `k=envelopes.length`; verify the subtraction operation, and for `k>0 && s<epochCount && k<=epochCount-s`, recalculate the entire tree item by item and validate the nonce, position, and domain/version. Cross-Epoch and discontinuous messages are segmented into independent Ranges. The auxiliary position is entirely derived by `(d,s,k)`, in ascending order of layer index from leaves to the root, explicitly including the Hash of empty subtrees, without providing any path flags.

```text
known = contiguous leaves at positions s..s+k-1
for level=0..31:
    determine left and right missing children from interval boundaries
    visit intersecting pairs by increasing left index
    consume canonical auxiliary hash for each missing child in that order
    hash left || right; deduplicate parents into next contiguous interval
    known = next
require exactly one root at position 0 and all auxiliaryHashes consumed
require root == authenticated RootIdentity.root
```

Solidity uses a continuous memory array for layer-by-layer folding, with constraints on the preimage, number of messages, auxiliary numbers, and memory/CPU/Gas usage. The number of auxiliary numbers is conservatively ≤64, and the O(k+d) hash is calculated based on message encoding. Disordered or undercounted nodes, out-of-bounds cases, cross-Epoch usage, or boundary Hash concatenations using the subsequent count are rejected. Null values and historical counts follow the same rules as vectors in Go/TS/Rust. Proof only verifies members, without checking current executability, terminal state, or payment. SC10; V47/V50, EX04.
<a id="sc-10"></a>
## 10. History: MPT and RootIdentity Authentication

### 10.1 Ethereum Account/Storage MPT

V1 authenticates account and storage proofs with `MPTProofLib` and `RLPReaderLib`. Require one authenticated historical state root and the layout specified for each operation.

```solidity
struct StorageSlotProof { bytes32 slot; bytes[] proof; }
struct AccountStorageProof {
    bytes[] accountProof;
    StorageSlotProof[] storageProofs;
}
```

The account address is determined by the historical deployment/business identity; the slot is determined by the approved Layout, indicating that the address/slot provided by the submitter can only serve as a reference, and cannot determine which field represents root/count, receipt preparation, terminal state, or rights. Verification criteria: `Keccak256(address)` – account Trie path, real account RLP (nonce/balance/storageRoot/codeHash), path of the original Storage Slot from `Keccak256(slot)`, real RLP Storage value/existence. Strict handling of compact nibble path, branch/extension/leaf, embedded node/Hash reference, canonical RLP length, termination and complete proof consumption, existence/not existence, and standard empty tree. Missing verification cannot be interpreted as unverified non-existence or zero value; business presence/zero semantics are verified according to the actual Layout. RPC: `value/storageHash/codeHash` – only used for constructing prompts, not as an authority. The original slot of `eth_getProof` and the hashed Trie Key cannot be used interchangeably.

| Historical Account Types | Required Authentication |
| --- | --- |
| L1 General Immutable Deployment | Actual account exists, CodeHash, historical layout, and required slots for completion |
| Governed L1 transparent proxy | Prove the Genesis address and runtime CodeHash at the historical state root. Use that account’s StorageRoot to prove all required identity and business slots. |
| L2 fixed system contract | Prove the direct runtime CodeHash, applicable historical version and layout, and all required business slots. |

[`DeploymentProof`](../../../contracts/contracts/shared/proofs/DeploymentProof.sol) authenticates the approved address and runtime before returning the storage root. For Settlement, HistoryRegistry, Hub, Dispatcher and Escrow, the protocol trusts the protected ProxyAdmin governance. Deployment acceptance and audit verify the initial implementation address and CodeHash, ProxyAdmin, UpgradeOwner and separation from ordinary business Owners. Runtime evidence contains the proxy account proof and business storage proofs. It omits the ERC-1967 implementation slot and implementation account.

The E→M root proof ABI is `(bytes32 originIdentity, bytes[] account, (bytes[] count, bytes[] root) tree)`. A first opening verifies the Hub account under the retained origin and both business paths under its storage root. For E→M, the first evidence reference is `keccak256(abi.encode(proof.originIdentity, sourceHub, proof))`, where `sourceHub` is the approved static `(address account, bytes32 codeHash)` tuple. The readiness proof is `(bytes[] account, bytes[] prepared)`. Source retirement and Dispatcher refund openings use the same account proof with their own required slots. The Accepted proof ABI is `(bytes[] account, bytes[][2] config, bytes[][12] record)`. The two configuration openings identify the network and Settlement instance.

A historical state proof establishes the proxy’s state at that block. Governance is responsible for upgrade authorization, implementation code and dependencies, storage layout, authority transfers, and continuity of all historical state and business semantics. A change incompatible with these rules requires a formal protocol upgrade. Verifier program checks and code checks for non-proxy contracts continue to apply.

Under the applied L1 origin, [`AcceptedStorage`](../../../contracts/contracts/shared/proofs/AcceptedStorage.sol) checks the Settlement network and instance at slots 5 and 6. Use a nonzero range endpoint H. Open all twelve words starting at `keccak256(abi.encode(uint64(H), uint256(12)))`. The first two words are the ordered BatchCommitment, including for a singleton, and the actual ProofConfigHash. The remaining ten words encode the post-anchor. Recompute [AcceptedID](settlement.md#ordered-commitments) using the verified identities and this exact record. Substituting one constituent BatchID, another configuration or a different anchor fails authentication. The historical proof needs no live approval lookup.

The bridge authenticates the endpoint and its Outbox. Nodes recovering the underlying history must additionally open the full ordered Batch list and verify every publication before advancing. Use the same MPT verification for roots, readiness, source closure and refunds with their specific identities and slots. Enforce proof byte, node, path and gas limits. Reject malformed or mixed-root evidence. SC11, T17/T18/T17F/T19, V50/V52/V77/V78 and EX07/12 apply.

### 10.2 RootIdentity and Evidence Identity

```solidity
struct RootIdentity {
    bytes32 sourceDomain;
    bytes32 outboxInstanceId;
    uint32 bridgeVersion;
    uint64 epochCapacity;
    uint64 epoch;
    uint64 epochStartNonce;
    uint64 epochCount;
    uint64 rootGlobalCount;
    bytes32 root;
}
struct RootAuthenticationRecord { bool authenticated; bytes32 firstEvidenceRef; }
mapping(bytes32 => RootAuthenticationRecord) authenticatedRoots;
```

`RootIdentityID = Keccak256(abi.encode(Keccak256("METIS_ROOT_IDENTITY_V1"), RootIdentity))`. Solidity, Go, Rust and TypeScript use this same nine-word tuple. Before looking up a cached root, check the approved historical source domain, Outbox instance, bridge version and capacity K. Require `0 < EpochCount <= K`, `EpochStartNonce = Epoch * K` and `RootGlobalCount = EpochStartNonce + EpochCount` with checked uint64 arithmetic. The count belongs to the selected root. A full current Epoch retains its identity after sealing. An empty tree has no member proofs.

First use requires an authenticated checkpoint or historical opening. Preserve the original evidence, including its Anchor or Accepted record and deployment binding. Multiple proof objects may authenticate the same root. A cached execution still verifies the complete message and membership. The cache exposes no administrative root setter or routine expiry. Changing the off-chain `TileFormatVersion` or `RootRef` cannot change the cache key.

### 10.3 Bidirectional Root Authentication Path

| Root Type | E→M (Metis Solidity) | M→E (Ethereum Solidity) |
| --- | --- | --- |
| Current Epoch | L1Origin’s applied real history: StateRoot → complete L1BridgeHub proxy account, code hash and storage MPT → root/count | Exact Accepted record and L2 Outbox checkpoint, matching the complete historical instance/version |
| Save as Epoch | Available with L1Origin applied → complete MPT and sealed root from historical Outbox; verify actual sealing conditions and standard count K | Exact Accepted EVMStateRoot → Historical Outbox MPT, sealed root/count relationship |
| Final Epoch on permanent shutdown | Preserve the final root, count and historical deployment evidence. | Preserve the matching Accepted checkpoint and proofs of earlier sealed roots. |
| Cached root already | The complete RootIdentityID and applicable historical domain are consistent, making reusability valid as a true immutable fact; there is no requirement that the initial evidence routing must remain active. | Reuse the exact RootIdentity authenticated on this Ethereum branch, even after the original proof route closes. |

E→M requires an applied L1Origin. M→E reads the exact range endpoint H and AcceptedID from Settlement. Internal Batch boundaries have no Accepted record. A maximum height, log, receipt or Safe tag cannot authenticate a root. Require the matching checkpoint or an ordered historical account and storage proof against that same record. Reject arbitrary intermediate partial roots.

An uncached root can be authenticated for the first time after the proof configuration that accepted its endpoint has been disabled, or after a compatible proxy upgrade. The endpoint’s original record and Outbox evidence remain authoritative. Recheck membership, eligibility and permanent outcomes on every use, including cache hits. The upgrade or configuration change cannot create a second entitlement.

```text
AuthenticateRoot(identity, evidence):
    check full immutable identity and applicable historical source domain
    if valid authenticated cache hit: return certified identity
    require an approved historical bridge source and supported evidence format
    verify exact historical source under direction-specific authority
    verify root/count/epoch and actual deployment/layout
    cache full identity ID + first evidence ref; return certified identity
```

On the first successful root authentication the Ethereum Dispatcher stores the digest and emits `FirstRootProof(identity, digest, proof)` with the complete `abi.encode(proof)`. This includes batch, indirect and third-party calls and a normal WAITING result. A rollback discards the event and cache. A cache hit checks the exact identity and retains the original digest. Every attempt still verifies the message membership and current execution rules.

The first time the uncached root is in the next NORMAL BeginBlock may be evicted due to updates in the parent projection. The Executor reads the Published/Applied, available records, and K_origin of the same CommonHead authentication, and then selects the actual available root/evidence or waits, without using the unapplied Anchor in advance. When the old Anchor is evicted and there is no cache, the legal root of the old sealed root, the last Epoch, or other covers of old messages from the current available authentication state is proven; no general recovery for any old Anchor/intermediate root is provided. For instance replacement/upgrade/close operations, all actual verifiable paths (or truly cached covers) of all legal old messages must be preserved, otherwise the change will be blocked. A lack of requirements only blocks the affected business, not an ordinary BeginBlock violation. SC10/11, V50/V77, EX05/07/09/11.
<a id="sc-11"></a>
## 11. Bidirectional Bridge Execution and Batch ABI

### 11.1 Physical Responsibilities and Access Permissions

L1BridgeHub E→M Gateway and the unique active L1 Outbox; L2Outbox M→E Gateway and the unique active L2 Outbox are responsible for real source sending, source rates, original principal obligations, and inspection shutdown. L1BridgeDispatcher handles the public execution of M→E independently; L2BridgeDispatcher handles the public execution of E→M independently. Both Dispatcher systems share the verification/consumption core, refund authentication, and real source refund paid protection; source hubs/outboxes provide real original obligations, without requiring a separate independent funding payment bypass. L1 Escrow, L2 Reserve/Token, and the applicable LegacyTokenController only perform fixed core-authorized real asset dispositions; immutable Adapters only provide inspected read-only operation plans (§12.2). Ordinary transactions follow the order of execution, with transaction Gas/Receipt, DA, and standard CALL inheriting the real Fork.

### 11.2 Multi-Root / Multi-Range Execution ABI

```solidity
struct RootInput {
    RootIdentity identity;
    bytes authenticationEvidence;
}
struct MessageRange {
    uint32 rootIndex;
    uint64 startNonce;
    bytes[] envelopes;
    bytes32[] auxiliaryHashes;
}
struct ExecutionBatch {
    RootInput[] roots;
    MessageRange[] ranges;
}
function executeMessages(ExecutionBatch calldata batch) external;
// executeMessage is a single-message convenience entry using the same core
```

A single batch supports multiple Root and multiple Range values; each Range contains independent continuous leaves with the same Epoch/RootIdentity, and verification is performed identically when k=1. Non-consecutive or across Epochs are combined using independent Ranges, allowing reuse of the same RootInput. Strict checks are applied on rootIndex and resource limits. Within a batch, duplicate MessageID values and nonces/positions of the same source instance (even if they are from different roots or Ranges) are checked for overlap in the bounded range; no permanent duplicate tracking ledger is established. No message is served until all roots and members are verified. The execution order strictly follows the order of the incoming Ranges and the leaves within them. There is no implicit sorting by nonce, and continuous consumption is not required. The application depends on the target business processing.

Both Dispatchers validate the complete identity and derive the cache key once per referenced `RootInput`. On a miss, the direction-specific verifier checks canonical proof encoding and authenticates that same identity before recording the first evidence. The Ethereum Dispatcher emits those exact bytes and their digest in `FirstRootProof`. A hit preserves the original evidence. Every range still requires its own membership proof, and execution uses the current pause, authorization, replay and fee rules.

The development ABI’s `executeMessages` is limited to 1–32 nonempty, disjoint ranges in caller order. Supply 1 to as many roots as ranges and reference every root at least once. The uncached root's authenticationEvidence is direction-specific `abi.encode(RootProof)`, while the cached root can provide empty bytes. `executeRange` is a convenience entry point for a single root with continuous segments. Contract limitations include the remaining leaf nodes of this Epoch, up to 64 auxiliary hashes with a depth of 32, as well as the actual transaction and block resource limits. The Executor sizes new submissions against the scan window, work account permissions, gas, DA and byte budgets.

The Ethereum Dispatcher also exposes `executeGenericOrRevert(RootIdentity, RootProof, bytes, bytes32[])` for single-message wallet delivery. It uses the same root authentication, member proof and activity lock as `execute`. Only a fresh, successful Generic target CALL commits. A skipped delivery reverts with `GenericNotDelivered()`. A failed target CALL reverts with `GenericTargetFailed()`. The revert unwinds first-use root authentication, Caller creation, target effects and outcome writes. Another submitter can independently use the ordinary public entry points.

### 11.3 Message status and delivery controls

Both Dispatchers inherit `MessageState` before any other base with persistent storage. The L1 proxy and both L2 deployment variants share the `MessageState` prefix. Later fields depend on the deployment. For example, slot 10 holds `outboxCodeHash` on L1 and `_pendingOwner` on L2. The L2 Settlement and Hub bindings start at slots 11 and 15.

```solidity
enum Status { None, Succeeded, Failed, Disabled }
mapping(bytes32 messageID => Status) public messageStatus;
function setMessageDisabled(bytes32 id, bool disabled) external;
event MessageDisabled(bytes32 indexed messageID, bool disabled);
event MessageExecuted(bytes32 indexed messageID, Status status);
```

The mapping starts at slot 0. A storage proof opens `keccak256(abi.encode(messageID, uint256(0)))` on the destination Dispatcher. The [shared vector](../../../spec/testvectors/bridge/message-status.json) fixes the key and values. This mapping alone determines consumption. `isTerminal` returns true only for `Succeeded` and `Failed`.

| Stored value | Entry condition | Can the Owner change it? | E→M fee |
| --- | --- | --- | --- |
| `None = 0` | Initial state or restriction lifted | Yes | None |
| `Succeeded = 1` | Actual asset delivery or successful Generic CALL | No | Full fee once |
| `Failed = 2` | Ordinary Generic target failure with outer commit, or eligible asset retirement | No | Full fee once |
| `Disabled = 3` | Ordinary delivery blocked for this ID | Yes | None |

Only the current destination Owner can set or clear the restriction. It may be applied before root authentication without supplying proof. Repeating the current setting has no effect. Either request on a terminal ID reverts with `MessageAlreadyTerminal()`. A change emits only `MessageDisabled` and leaves the root cache, pause flags, fee ledger and principal untouched.

1. Authenticate every root and verify every member, including disabled members. Reject duplicate or overlapping inputs before service. A cached root never caches delivery eligibility.
2. In input order, verify the historical preparation, payload and route. Recheck status, applicable restrictions, asset eligibility and resources for each member, including after a permitted callback. Skip terminal messages. For a retired asset, require a verified closure and a source nonce below the exclusive cutoff. Record `Failed` and the exact `RefundEntitlement` atomically from either `None` or `Disabled`.
3. Otherwise skip disabled messages, paused ordinary delivery and Generic calls without executable target code. Leave the status unchanged. A skipped member creates no Caller, transfers no principal and earns no fee. Continue with the next member.
4. Deliver the asset or make the protected target call. A committed failure of an ordinary Generic target writes `Failed` without a refund. Protocol errors, insufficient resources or failed asset delivery revert the batch. The Ethereum wallet entry described above reverts on both skipped and failed calls.
5. Emit `MessageExecuted` only for each new terminal result. Accrue the sum of those E→M source fees once. An outer revert unwinds all effects including new caches and fees. M→E retains its source METIS charge and has no destination Earn. Any submitter may deliver on Ethereum and pays the transaction gas.

### 11.4 Public Queries and Shared Protection

| Query Responsibilities (Logic) | Authoritative return |
| --- | --- |
| Outbox `checkpoint` / Historical Sorted Root Query | Current active instance: root/count; actual snapshotting/closure of the root and existence of the specified historical instance and Epoch |
| Dispatcher `messageStatus(messageID)` | Current status. Only 1 and 2 consume the message. |
| Dispatcher `deliveryPaused()` and `retirementCutoff(assetId, version)` | Local delivery flag and exclusive source nonce for the immutable inbound domain. Zero permits no retirement. |
| Source `sendingPaused()` | Local restriction on new sends in this direction |
| Dispatcher `isRootAuthenticated(identity)` | The complete RootIdentityID corresponds to the actual cache and the applicable historical identity; it does not represent the current executable state |
| Source Hub/Outbox `getSourceAssetCommitment(messageID)` | Actual Source Principal Liability Commitment and Existence |
| Destination entitlement proof and source Dispatcher `refundPaid(messageID)` | This chain's commitment to corresponding target rights, source refund, permanent paid |
| Source Bridge/Dispatcher Lifecycle Query | Specific scope operations include preparation, activation, deactivation, decommissioning, and local pause, as well as the permanent boundary. |
| CallerFactory specification address query | Historical SourceKey corresponds to the actual derived address of the CREATE2 rules, deployment is not required. |

When reading invalid instances or unregistered business states, it is necessary to clearly distinguish between the absence of values and the legal zero value using the frozen ABI. The query is only for reading the actual state and as a supplementary tool for the SDK; historical business authentication still relies on verifying the actual Storage/CodeHash and applicable proof.

**Shared protection and external invocation.**

All synonyms of the Dispatcher execution entry points, Proof/cache, Caller/Adapter/Factory, and batch accounting share a same execution protection mechanism; legitimate internal forwarding is limited to the current active context, and unauthenticated messages cannot be initiated. Refunds use the corresponding shared funds/paid protection mechanism; normal asset payments, refunds, and permanent lifecycle changes do not result in mutually exclusive conditions. All sends via Hub/Outbox and Append share the same send protection mechanism; permanent shutdown of Asset Registry or instance switching must be coordinated by the corresponding locked authority, and cross-boundary Append operations cannot be performed during external asset callbacks; permanent decommissioning of targets and affected deliveries are mutually exclusive. Changes to ordinary roles/rates do not require global governance locks, and the next independent entry point reads the new status. Ordinary permissions cannot be enhanced due to the Generic Caller identity; internal calls must check fixed addresses, historical deployments, and the current active context, and cannot rely solely on any legal Adapter address. The actual lock layout and call matrix are verified according to Append B/E. SC12–15; V21–V23/V45/V47/V48/V51/V75, EX08/09/10/12/16.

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
    uint32 messageVersion;
    uint32 commitmentVersion;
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

`SourceDomain = Keccak256(abi.encode(DOMAIN_SOURCE_DOMAIN, descriptor))`, the complete descriptor is derived from the approved historical identity (bound network instance/Genesis) and is not a free parameter for the caller. The complete SourceDomainDescriptor, SourceDomain, MessageVersion, CommitmentVersion, and EpochCapacity (including tree depth/leaf/node/EmptyHash rules) of the same Outbox instance are immutable; any change in any field or tree commitment semantics requires permanent shutdown of the old instance and creation of a new OutboxInstance and new SourceDomain, with independent counting. Only compatible code/Layout upgrades that do not alter the above identity/commitment semantics and preserve historical evidence, as well as normal Owner/rate changes, retain the original domain. The same ChainID or historical data on an old chain does not generate a same-domain environment. `sourceSender` is the actual source service entry caller; when the Router serves as the source entity, its internal user permissions are managed by this Router, and the bridge does not use the outer EOA.

### 8.2 Payload and Canonical Bytes

| Payload | Required fields and their behaviors |
| --- | --- |
| AssetTransfer | AssetID, MappingVersion, applicable direction, amount (minimum unit), recipient, refundRecipient. The original Lock/Burn type that can be refunded is uniquely derived from the direction and freezing configuration; no additional business calls are required. |
| GenericCall | Target, complete calldata, frozen execution gas at CALL entry (targetGasLimit), and fixed zero call value. State gas follows the destination fork. |

`CanonicalEnvelope = abi.encode(Envelope)` ;The inner Payload also uses the standard ABI encoding based on its type. Unknown types, invalid domains/addresses/currencies, non-canonical dynamic offsets/trailing bytes, resource overruns, and non-canonical re-encoding of the inner layer are rejected. Source fees, FeeVersion, and required pricing fields use fixed-width ABI fields; the full encoding length for E→M remains unchanged regardless of the fee value (§15). Pricing fields where M→E is not applicable are uniquely standardized by the Codec, and ambiguous encoding is prohibited. The complete Envelope and recomputable pricing basis are recovered from event and historical state; a mandatory historical rate Mapping is not required. The Schema, actual enum, bit width, strict parsing rules, and domain constants in Appendix E are frozen.

In the development ABI, direction 0 corresponds to E→M, and direction 1 corresponds to M→E; the message type AssetTransfer is 1, and GenericCall is 2. Both the inner and outer layers encode a single tuple. The Generic Payload uses `(address target, bytes data, uint64 targetGasLimit)`, and the SourceFee uses `(uint64 feeVersion, uint256 amountWei, uint64 canonicalMessageBytes, uint64 serviceGasUnits)`. The two pricing fields in E→M represent the full outer layer byte count and the frozen targetGasLimit (the asset service units is determined based on historical mapping); both in M→E are zero. [Generic shared vector](../../../spec/testvectors/bridge/generic.json)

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

Type-safe business interfaces are provided by the source bridges on both sides, and any Append with self-declared Envelope/leaf is not allowed. The following is the logical ABI for SDK integration; asset responsibility additional fields, type widths, and selectors are frozen according to the Profile:

```solidity
function sendAsset(bytes32 assetId, uint32 mappingVersion, uint256 amount,
                   address recipient, address refundRecipient,
                   bytes32 expectedSourceDomain, uint64 expectedFeeVersion) external payable returns (bytes32 messageID);
function sendGeneric(address target, bytes calldata data, uint64 targetGasLimit,
                     bytes32 expectedSourceDomain, uint64 expectedFeeVersion) external payable returns (bytes32 messageID);
```

The actual sourceSender, SourceNonce, SourceDomain, payment amount, and version are derived from legitimate source entries, and callers cannot directly set these authoritative fields using input data. The asset identity must match the current legitimate sending mapping and the actual permissions of the chain; Generic targets and Gas/byte resources must fall within the legitimate domain allowed by the historical Profile.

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

Shared increment on both sides, `EpochIMTLib`, with fixed depth d=32, node `Keccak256(left || right)`; The EmptyHash sequence is frozen according to the historical CommitmentVersion, without using exchangeable pairs or another tree structure. K=EpochCapacity, `1 <= K <= 2^32`, does not require a square of the base value, and the instance lifecycle is immutable; the full source domain, message/commitment versions, and tree rules are also immutable (§8.1). The existence of sealed records is determined by the specification count/historical instance relationship and actual storage authentication; zero Hash is not considered a separate existence predicate. The tree state of each Outbox instance is independent; when the same physical contract supports multiple historical instances, the current tree state and the sealed root are isolated per instance identity, and the last root/count of the closed instance remains practically proven, `checkpoint`. The current Epoch/Count and the next nonce are derived from the unique globalCount of this instance:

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

The valid position of Frontier is determined by the count; during switching, invalid old nodes must not be consumed by the new tree (physical cleanup or equivalent specification coverage is frozen by the Layout). No full tree or each historical intermediate root is preserved on-chain; off-chain, incremental recovery can be performed layer by layer for complete nodes, with the Executor physical stability layers set to 0/8/16/24 and independent of the TileProfile. Tests are conducted for K=1, non-power-of-two values, K=2^32, full trees/next leaf, and multiple rollovers within the same block. If the switch fails, the count is not saved, and the instance is stopped permanently, halting Append. The last currentEpochRoot/globalCount (including those not switched or full) and all sealed roots are retained. If either the K or SourceDomainDescriptor field, or theCodec/CommitmentVersion changes, a new instance/new domain, independent counting, and revalidation of the direction/version access control are required, and the old responsibilities are not reset. The instance switch is atomic: the old Append is permanently stopped, and the new instance is enabled. Preparation for the target instance occurs before the switch, ensuring a single active instance that meets the conditions for preserving the historical redemption path as per §17.1. The old and new roots, code, and historical proof paths must remain legal and recoverable.

Each direction of Fresh Genesis can specify a successor. When the construction parameter `InstanceTransition(successorInstance, successorCapacity, activationBlock)` is all zero, there is only an initial domain; when a successor is specified, a new non-zero instance of K and the source execution block switch height are fixed. The source contracts on both sides use the domain-specific tree under the same address. Set `base = keccak256(abi.encode(keccak256("METIS_OUTBOX_TREE_V1"), sourceDomain))`: the capacity and count are respectively located in the first and second uint64 starting from the lower bit of the base slot. The current root is located at base+2, and the sealed root is located in the epoch mapping with a slot at base+35. `checkpointFor(domain)` can read the root, count, K, and deadline block number of the approved instance. The activation of the successor requires proof that the actual target is prepared; the activation of the predecessor also requires that the same functionality verification for the successor has been completed. The decommissioning entry explicitly specifies the domain, allowing the permanent decommissioning and refund of original messages based on the final count of the closed instance. The recipient M→E can authenticate the historical Outbox deployments on the activated Accepted-finalized EVM StateRoot of the successor, and then open the slot of the predecessor’s exclusive tree. [Genesis Instances and Historical Roots](#sc-9)


L2Outbox `checkpoint() external view returns (bytes32 root, uint64 globalCount)`; EndBlock outputs the true current checkpoint read-only, with the applicable instance identity authenticated by historical Profiles, without an Epoch field; it outputs regardless of whether there is a pause or no changes. CL does not append leaf by leaf, nor does it maintain a sealed root/IMT Frontier. SC10; T17/T18/T25, V46/V77, EX02.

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

Strict usage required: `MPTProofLib` / `RLPReaderLib`. For V1, standard independent AccountProof/StorageProof (not custom MPT Multiproof) is used. The real authentication StateRoot must be established first, and all account and slot evidence are bound to the same historical root and actual Profile. Logical type:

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
| L1 Transparent Proxy | Proxy runtime CodeHash, ERC-1967 implementation slot under the same conditions, actual implementation address and independent account CodeHash proof, approval Layout/activation boundary and all business slots; verification must cover the proxy runtime as well. |
| L2 Fixed System Contract | Actual direct runtime CodeHash, hard fork historical version/Layout, and complete business slots; no Proxy implementation slot |

The proxy certificate package includes an independent AccountProof for the implementation account under the same authentication StateRoot; it cannot be concatenated across historical root levels. The actual implementation and behavior of historical Proxy/ordinary assets must be verifiable; unverifiable paths must not be activated. The MPT library is used for root, Bootstrap, receipt preparation, permanent shutdown of the source, and refunds; different services are defined according to their required slots and identities, and are not generic self-reporting service validators. Pre-existing resource limitations include proof bytes/node count, RLP/path length, number of slots, memory/Gas; malicious proof fail closed. SC11, T17/T18/T17F/T19, V50/V52/V77/V78, EX07/12.

### 10.2 RootIdentity and Evidence Identity

```solidity
struct RootIdentity {
    bytes32 sourceDomain;
    bytes32 outboxInstanceId;
    uint32 commitmentVersion;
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

`RootIdentityID = Keccak256(abi.encode(DOMAIN_ROOT_IDENTITY, RootIdentity))`, derived from the independent domain and the complete canonical RootIdentity (the unique computational relationship of the primary specification §6.10.1, which is fixed in this document regarding the actual ABI); Go/Rust/TypeScript and Solidity share the same specification identity (the Executor does not redefine this ID). All fields are validated, applicable instances/historical K, counting arithmetic (`EpochStartNonce=Epoch*K; RootGlobalCount=EpochStartNonce+EpochCount`), root categories, and actual historical authentication. RootGlobalCount is the corresponding count for this root, not the latest Outbox count when no evidence exists. The full tree currently has the same identity as the later sealed root. An empty tree does not provide member execution paths. `firstEvidenceRef` includes the precise Anchor/Accepted from the initial authentication, historical Profile, and actual evidence identity; the preimage must be permanently recoverable, with evidence allowing one-to-many relationships without altering the root identity. The cache key promises the complete identity, providing/recomputing the full structure during execution; there are no administrator setRoot, normal deletion/expiration/refresh operations. The off-chain RootRef/TileProfileID is not an on-chain authority or a new root.

### 10.3 Bidirectional Root Authentication Path

| Root Type | E→M (Metis Solidity) | M→E (Ethereum Solidity) |
| --- | --- | --- |
| Current Epoch | L1Origin’s applied real history: StateRoot → complete L1BridgeHub Account/implementation/Storage MPT → root/count | Specific Accepted-finalized authentication L2 Outbox checkpoint, matching the complete historical instance/version |
| Save as Epoch | Available with L1Origin applied → complete MPT and sealed root from historical Outbox; verify actual sealing conditions and standard count K | Specific: Accepted-finalized EVMStateRoot → Historical Outbox MPT, sealed root/count relationship |
| Shut down the instance finally, Epoch | Available L1Origin → Actual deactivation facts, final root/count, and historical deployments | Specific Accepted-finalized checkpoint (applicable) or historical EVM MPT → Close facts, final root/count |
| Cached root already | The complete RootIdentityID and applicable historical domain are consistent, making reusability valid as a true immutable fact; there is no requirement that the initial evidence routing must remain active. | Same; the initial authentication has been bound to a specific Accepted-finalized |

Initial E→M authentication may not use a CL Anchor that has yet to be applied in the block. M→E may not rely on an ordinary Accepted record, the maximum H, Safe, or a receipt. The proof material structure must include at least AnchorRef or a specific AcceptedRef/FinalityEvidenceRef, the actual source contract/historical profile, the corresponding checkpoint or complete AccountStorageProof; the E→M AnchorRef must uniquely bind the applied OriginIdentity (including the authentication version); specific ABI uses canonical types and bounded evidence bytes, with strict validation of the historical path selected for the current operation. Do not confuse ordinary MPT with ZK History Witness; the actual calldata of a real ordinary transaction must be signed, propagated, and replayed in its original form.

```text
AuthenticateRoot(identity, evidence):
    check full immutable identity and applicable historical source domain
    if valid authenticated cache hit: return certified identity
    require approved evidence verification route enabled
    verify exact historical source under direction-specific authority
    verify root/count/epoch and actual deployment/layout
    cache full identity ID + first evidence ref; return certified identity
```

The authentication integration Dispatcher serves as the execution entry point, where M→E specific Accepted Finality authentication can be submitted as needed via an independent public entry point; pre-registration for each individual is not required. Legitimate WAITING/terminated transactions can retain their true new root cache (without consumption or earning); invalid proofs, protocol errors, or outer-layer rollbacks will revoke the newly added cache, while previously submitted caches remain unaffected. Once a match is found, the previously eliminated first L1Origin is not reused, nor is it required that the Verifier used for the initial authentication remain enabled; historical message domains, complete root identities, current members and permissions, suspension, retirement, reserve/terminated/paid status still need to be verified. Disabling the initial proof verification route only blocks new authentication created through that route; it does not automatically revoke previously legally authenticated specific AcceptedID, RootIdentity, or checkpoints. If a security incident proves that existing authentications are affected, they shall be handled in accordance with an independent protected protocol, and ordinary Owners are not allowed to clear caches, roll back previously paid transactions, or alter Accepted values.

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

The development ABI’s `executeMessages` is limited to 32 segments and 256 messages; RootInput must be referenced by at least one segment. The uncached root's authenticationEvidence is direction-specific `abi.encode(RootProof)`, while the cached root can provide empty bytes. `executeRange` is a convenience entry point for a single root with continuous segments. Contract limitations include the remaining leaf nodes of this Epoch, up to 64 auxiliary hashes with a depth of 32, as well as the actual transaction and block resource limits. The Executor uniformly adopts an operational limit of 256 messages for the above automatic submissions, which can be further reduced based on the Gas, DA, and byte budget of the work account.

The Ethereum Dispatcher also exposes `executeGenericOrRevert(RootIdentity, RootProof, bytes, bytes32[])` for single-message wallet delivery. It uses the same finality, member proof and activity lock as `execute`. Only a fresh, successful Generic target CALL commits. A skipped delivery reverts with `GenericNotDelivered()`. A failed target CALL reverts with `GenericTargetFailed()`. The revert unwinds first-use root authentication, Caller creation, target effects and outcome writes. Another submitter can independently use the ordinary public entry points.

### 11.3 Terminal States and Current Business Conditions

```solidity
enum Outcome { None, Succeeded, GenericFailedFinal, FailedFinal }
function outcomes(bytes32 id) public view returns (Outcome);
// consumed iff outcomes(id) != Outcome.None
```

The Outcome is stored as a uint256 at `Keccak256(abi.encode(Keccak256("METIS_MESSAGE_OUTCOME_SLOT_V1"), messageID))`. Outcome is the only permanent consumption authority; there is no independent consumed mapping or ExecutedCursor. WAITING/ALREADY_TERMINAL applies only to this result, without adding any new permanent message queue. The terminal state cannot be reset. `RefundEntitlement`: Only when Asset is in a valid two-stage permanent decommissioning state without delivery, an atomic relationship is established with FailedFinal (§17).

| Business Facts | New Outcome | E→M Earn | Processing |
| --- | --- | --- | --- |
| True Mint/Release or true Generic CALL success | Succeeded | Full amount | Permanent consumption |
| Failed to capture the real Generic target CALL; outer layer succeeded. | GenericFailedFinal | Full amount | Permanent consumption, no refunds |
| Legal permanent decommissioned Asset, actually not delivered/unsatisfied | FailedFinal | Full amount | Permanent consumption + exclusive refund benefits |
| Temporary Pause / Legal No-Code / Reserve Safety Block | None | No | WAITING; Insufficient reserves due to security incidents |
| Closed/Paid | Original State | No additions | Return original result or skip; no rework |
| Illegal Proof/Overreach/Insufficient external resources/Protocol Caller or Adapter error | Rollback | No | Do not disguise as target failure |

```text
executeBatch(batch):
    enter shared execution guard

    verify all roots, full envelopes, range proofs, duplicates and positions
    earned = 0
    for m in actual input order:
        require historical ReceivePrepared
        if already terminal or paid: report existing; continue
        verify actual business responsibility and terminal/payment exclusion
        if eligible permanent asset retirement:
            require terminalization safety and full recording resources
            enter protected message context
            record FailedFinal and unique RefundEntitlement atomically
        else:
            if legitimate current delivery blocking: report Waiting; continue
            check full resource envelope and actual business conditions
            enter protected message context
            execute actual Asset or Generic through protected path
            require Succeeded or GenericFailedFinal
            record actual outcome
        if E2M: earned += authenticated historical full source fee (checked)
        emit new terminal event; clear message context
    if E2M and earned > 0: FeeLedger.accrueExecutorFee(earned)
    exit shared guard
```

Any address can query `outcomes(messageID)` before submission. After proof verification, the Dispatcher skips every previously terminal message, including when the whole batch is terminal. The costs associated with the new final state of the entire batch are recorded in a unified ledger, even if the Registry is modified via a legal callback. M→E does not check Executor, and there is no corresponding target ETH Earn; the public pays the ETH Gas themselves. Before processing each message, the current normal pause, permanent decommissioning, asset eligibility, real final state/unpaid items, and resources are rechecked. The decommissioning ends before the normal delivery pause/waiting, but does not bypass its inherent proof/permissions/safety conditions. CALLer is only created when actual service of Generic is performed; WAITING/final state/asset decommissioned do not create or CALL. If the real target fails, the next message can continue; if the protocol exception causes a rollback, the entire affected batch is reset, and if the outermost layer fails, all newly added caches, assets, CALLer, consumption, refunds, fees, and locks are revoked; the real normal Gas/DA are still settled according to the rules. There are no independent system transactions per message or half-submission across transactions.

### 11.4 Public Queries and Shared Protection

| Query Responsibilities (Logic) | Authoritative return |
| --- | --- |
| Outbox `checkpoint` / Historical Sorted Root Query | Current active instance: root/count; actual snapshotting/closure of the root and existence of the specified historical instance and Epoch |
| Dispatcher `getOutcome(messageID)` / `isConsumed(messageID)` | Actual permanent Outcome; consumption derived from Outcome |
| Dispatcher `isRootAuthenticated(identity)` | The complete RootIdentityID corresponds to the actual cache and the applicable historical identity; it does not represent the current executable state |
| Source Hub/Outbox `getSourceAssetCommitment(messageID)` | Actual Source Principal Liability Commitment and Existence |
| Dispatcher `getRefundEntitlement(messageID)` / `isRefundPaid(messageID)` | This chain's commitment to corresponding target rights, source refund, permanent paid |
| Source Bridge/Dispatcher Lifecycle Query | Specific scope operations include preparation, activation, deactivation, decommissioning, and permanent pause, as well as the permanent boundary. |
| CallerFactory specification address query | Historical SourceKey corresponds to the actual derived address of the CREATE2 rules, deployment is not required. |

When reading invalid instances or unregistered business states, it is necessary to clearly distinguish between the absence of values and the legal zero value using the frozen ABI. The query is only for reading the actual state and as a supplementary tool for the SDK; historical business authentication still relies on verifying the actual Storage/CodeHash and applicable proof.

**Shared protection and external invocation.**

All synonyms of the Dispatcher execution entry points, Proof/cache, Caller/Adapter/Factory, and batch accounting share a same execution protection mechanism; legitimate internal forwarding is limited to the current active context, and unauthenticated messages cannot be initiated. Refunds use the corresponding shared funds/paid protection mechanism; normal asset payments, refunds, and permanent lifecycle changes do not result in mutually exclusive conditions. All sends via Hub/Outbox and Append share the same send protection mechanism; permanent shutdown of Asset Registry or instance switching must be coordinated by the corresponding locked authority, and cross-boundary Append operations cannot be performed during external asset callbacks; permanent decommissioning of targets and affected deliveries are mutually exclusive. Changes to ordinary roles/rates do not require global governance locks, and the next independent entry point reads the new status. Ordinary permissions cannot be enhanced due to the Generic Caller identity; internal calls must check fixed addresses, historical deployments, and the current active context, and cannot rely solely on any legal Adapter address. The actual lock layout and call matrix are verified according to Append B/E. SC12–15; V21–V23/V45/V47/V48/V51/V75, EX08/09/10/12/16.

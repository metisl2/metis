# Settlement, Historical Authentication, and Verifiers

[System Contract Specification](README.md) / [Design Audit Index](../README.md)

[L1Settlement](../../../contracts/contracts/l1/L1Settlement.sol) authenticates Blob publications and accepts consecutive ranges. [HistoryRegistry](../../../contracts/contracts/l1/HistoryRegistry.sol) registers finalized Beacon checkpoints. The [verifier interface](../../../contracts/contracts/l1/IProofVerifier.sol) binds an approved program to the exact range journal. See [continuous settlement and record-specific finality](../../plans/m5.md#continuous-settlement-and-record-specific-finality) and [single-transaction resource bounds](../../plans/m5.md#single-transaction-settlement-and-resource-bounds) for evidence and remaining gates.

Throughout this specification `K(data) = keccak256(data)` and `D(label) = K(bytes(label))`. Byte intervals are zero-based and half-open.

<a id="sc-5"></a>
## 5. L1 Settlement and DA Publication

### 5.1 L1Settlement (P0) Unique Physical Authority

One Transparent Proxy handles official DA publication, atomic acceptance of **1–64 complete Batches per range** and immutable Accepted history. The business Owner transfers authority in two steps and cannot renounce it. It manages two independent sets with `setDAPublisher(address,bool)` and `setProver(address,bool)`. Both reject zero addresses and emit authorization events. Revocation leaves prior publications and records intact.

Anyone may compute a proof. Only an authorized DA publisher may call `publishDA` or `publishDACompact` and only an authorized prover may call `acceptRange`. Each entry point checks the immediate `msg.sender`, including a wrapper. Membership in either set gives no rights in the other. L2 roles, checkpoint submitters and bridge Executors gain no implicit permissions. The business Owner cannot change a verifier, root, Accepted cursor or historical route. [Protected upgrade governance](#73-routing-history-and-permissions) controls program approvals, retirement and activation.

```solidity
struct ProofConfig {
    IProofVerifier verifier;
    uint32 protocolVersion;
    uint32 historyVersion;
    bool enabled;
}
mapping(address => bool) public authorizedDAPublishers;
mapping(address => bool) public authorizedProvers;
mapping(bytes32 => uint256) public publishedBitmap;
mapping(bytes32 proofConfigHash => ProofConfig) public proofConfigs;
mapping(uint32 version => bytes32) public scheduleCommitments;
ProtocolUpgrade[] public upgrades;
uint64 public latestAcceptedHeight;
uint64 public latestAcceptedExecutionTime;
mapping(uint64 => AcceptedRecord) private acceptedRecords;
```

Fresh deployment starts at H=0, E=0 with no Outbox checkpoint. `genesisAnchor()` returns the four initial commitments. `currentAnchor()` derives the initial anchor until the first acceptance, then reads the latest Accepted endpoint. A successful call creates **one** record at its final consensus height. `readAcceptedRecord(endHeight)` returns the record and its AcceptedID. Genesis, unknown heights and internal Batch endpoints have no record and the query reverts. There is no reverse AcceptedID mapping, separate latest anchor, pending acceptance state, Blob store, DA height cursor or L1 finality cursor. Starting from a nonzero legacy execution height requires the separate cutover gate. SC06–08, T14/T16/T17F apply.

### 5.2 Manifest, Publication, and Real BLOBHASH

The [BatchManifest ABI](../../../contracts/contracts/l1/BatchManifest.sol) has eight inline words. Keep separate semantic fields in Go and Rust and pack them at the ABI and BatchID boundaries. The [DA specification](../da-settlement/publication.md#41-254-bit-blob-packing) defines the 127-byte payload per group of four field elements, replay commitment and position-bound Blob root.

```solidity
struct BatchManifest {
    bytes32 networkInstanceId;
    uint96 codecAndLength;
    bytes32 authListCommitment;
    bytes32 range;
    bytes32 parentBlockId;
    bytes32 lastBlockId;
    bytes32 replayCommitment;
    bytes32 blobHashesRoot;
}
```

For the following table, number words from zero. All integer fields are unsigned and big-endian. Word 1 is `(uint96(daCodecVersion) << 64) | uint96(encodedLength)`. Word 3 concatenates four `uint64` values into one `bytes32`. A Solidity `uint64[4]` would take four ABI words and is invalid here.

| Word | Bytes within word | Bytes in Manifest | Encoding |
| --- | --- | --- | --- |
| 1 | `[0,20)` | `[32,52)` | Twenty zero padding bytes |
| 1 | `[20,24)` | `[52,56)` | `BE32(daCodecVersion)` |
| 1 | `[24,32)` | `[56,64)` | `BE64(encodedLength)` before Blob padding |
| 3 | `[0,8)` | `[96,104)` | `BE64(startHeight)` |
| 3 | `[8,16)` | `[104,112)` | `BE64(endHeight)` |
| 3 | `[16,24)` | `[112,120)` | `BE64(startExecutionTime)` of the first Open |
| 3 | `[24,32)` | `[120,128)` | `BE64(endExecutionTime)` of the last Open |

Include CL-only Opens at either end. Require a standalone Manifest of exactly 256 bytes and zero padding in word 1 before unpacking. Decode the codec from `codecAndLength >> 64` and the length from the low 64 bits. Read the four consecutive eight-byte lanes of `range` in table order. The Solidity `uint96` decoder rejects noncanonical padding in `publishDA`. The [shared ABI vectors](../../../spec/testvectors/da/manifest-abi.json) cover the integer limits and a distinctive byte pattern.

```text
M = K(D("METIS_BATCH_METADATA_V1") || abi.encode(manifest)[0:224])
BatchID = K(abi.encode(D("METIS_BATCH_V2"), M, manifest.blobHashesRoot))
```

Concatenate the domain and first seven words directly for M. The outer BatchID preimage has three static words. `publishDA` has selector `0xd1951ee2`. For `k` range-proof siblings, canonical calldata is `356 + 32k` bytes. `BatchRegistered` stores the 256-byte Manifest in a dynamic `bytes` field, giving 320 bytes of event data including the offset and length.

```solidity
function publishDA(BatchManifest calldata manifest, uint32 offset, bytes32[] calldata rangeProof)
    external returns (bytes32 batchID);
function publishDACompact(bytes32 metadataCommitment, uint64 totalAndOffset, bytes32[] calldata rangeProof)
    external returns (bytes32 batchID);
event BatchRegistered(bytes32 indexed batchID, bytes manifest);
event DAPublished(bytes32 indexed batchID, uint32 offset, uint32 count);
```

The compact selector is `0xcd12ea18`, with `132 + 32k` bytes. With Batch size `total = N`, set `totalAndOffset = (uint64(total) << 32) | uint64(offset)`. Require 1–256 total and offset below N. Reconstruct the count-bound root with the same BLOBHASH rules, then compute the ID with the supplied metadata commitment. Revert if the slot-10 bitmap is zero. Full calls always check length and root. Only a successful full call can create the first nonzero bitmap. Registration and coverage are atomic. Emit registration before the interval event. Both methods skip version checks for a nonzero bitmap, including after an upgrade append. Acceptance rechecks the actual range.

On first registration check the network, codec 1, nonzero authentication commitment and Blob root, `1 <= encodedLength <= 33,292,288` and `1 <= startHeight <= endHeight`. Require nondecreasing execution times with the same `versionAt` under the full approved schedule. Ethereum inclusion time does not select the protocol. The encoded and expanded Batch budgets remain independently binding in the Guest.

The [ordered tree](../da-settlement/publication.md#51-manifest) contains exactly N real leaves. Split each subtree of size n > 1 after the largest power of two below n. Visit left before right and consume one inner digest for each maximal disjoint subtree. Open all intersecting leaves with global indices, including fully covered subtrees. The 14-node maximum gives 804 bytes for Full and 580 for Compact.

For `N = 1 + floor((encodedLength - 1) / (4096 / 4 × 127))`, the supported maximum is 256 Blobs, one per bit of the publication word. Authenticate every actual transaction `BLOBHASH` as the contiguous slice starting at `offset` using the [range proof](../../../contracts/contracts/l1/BlobCoverage.sol). Require a nonempty slice entirely inside `[0,N)`, with no extra transaction Blobs or unused proof nodes. Bit `i`, numbered from the least significant bit, records position `i`. Union the slice into `publishedBitmap[BatchID]`. Emit `BatchRegistered` only on the first publication and `DAPublished` on every success. Repeated, overlapping or out-of-order slices can add download sources. A corrected Manifest requires coverage for its own BatchID. A well-formed declaration alone establishes no state transition or actual execution time.

#### Settlement storage

Solidity storage offsets below count from the least significant end of a slot. For a mapping rooted at slot `s`, the value starts at `K(abi.encode(key, uint256(s)))` with the declared key type. The [layout check](../../../tools/da/accepted-layout.mjs) compares the compiled artifact to this arrangement.

| Slot | Contents |
| --- | --- |
| 0–3 | Genesis consensus block ID, consensus root, execution block hash and state root |
| 4 | `uint64 latestAcceptedHeight` |
| 5, 6 | `network` and `settlementInstance` |
| 7 | `proofConfigs` keyed solely by `bytes32 proofConfigHash`. Each value fits one slot with verifier address at byte 0, protocol version at 20, history version at 24 and enabled flag at 28. |
| 8 | `upgrades.length`. Entry `i` occupies `K(abi.encode(uint256(8))) + i` with `uint64 timestamp` at byte 0 and `uint32 version` at byte 8. |
| 9, 10, 11 | Publisher authorization by address, publication bitmap by BatchID and prover authorization by address |
| 12 | `acceptedRecords` keyed by `uint64 endHeight`. The value occupies twelve consecutive slots. |
| 13 | `uint32 initialProtocolVersion` at byte 0 and `uint64 latestAcceptedExecutionTime` at byte 4 |
| 14 | `scheduleCommitments` keyed by `uint32 protocolVersion` |

An Accepted opening authenticates the proxy account, slots 5 and 6 and all twelve words starting at `K(abi.encode(uint64(endHeight), uint256(12)))`. A latest-height query also authenticates slot 4. Verification of an old record needs its own proof configuration hash and no read of slot 7.

### 5.3 StateAnchor and Atomic acceptRange

```solidity
struct OutboxCheckpoint {
    bool present;
    bytes32 identity;
    bytes32 root;
    uint64 count;
}
struct StateAnchor {
    uint64 consensusHeight;
    bytes32 consensusBlockID;
    bytes32 consensusStateRoot;
    uint64 executionHeight;
    bytes32 executionBlockHash;
    bytes32 executionStateRoot;
    OutboxCheckpoint outbox;
}
struct SettlementClaim {
    bytes32[] batches;
    bytes32 range;
    bytes32 replayCommitment;
    bytes32 historyCheckpointID;
    StateAnchor post;
}
struct AcceptedRecord {
    bytes32 batchCommitment;
    bytes32 proofConfigHash;
    StateAnchor postAnchor;
}
function acceptRange(bytes32 proofConfigHash, SettlementClaim calldata claim, bytes calldata proof)
    external;
event RangeAccepted(
    bytes32 indexed acceptedID, bytes32 indexed batchCommitment,
    uint64 start, uint64 end, StateAnchor parent, StateAnchor post,
    bytes32 proofConfigHash, bytes32[] batches
);
```

The selector is `0x11b5d767`. The caller supplies an approved configuration hash, the ordered list of BatchIDs, the packed range across all Batches, the replay fold, one registered checkpoint ID, the post-anchor and the proof. The range uses the same four BE64 lanes as the Manifest, from the first Batch’s start through the last Batch’s end. The contract obtains the parent, protocol version, prefix, verifier, registered history version and actual publication bitmaps itself.

For `n` BatchIDs and `p` proof bytes, canonical calldata occupies `4 + 32 × (19 + n + ceil(p / 32))` bytes. Relative to the argument block after the selector, the dynamic claim begins at offset 96 and the proof at `576 + 32n`. Inside the claim the BatchID array begins at offset 448. Both dynamic values have a 32-byte length. Zero-pad the proof on the right to a word boundary. With a 32-byte development proof this yields **676 bytes for one Batch** at any supported Blob count and **2,692 bytes for 64 Batches**. The event has two indexed values in addition to its signature. Its data contains 24 head words, followed by the list length and the ordered IDs.

#### Ordered commitments

```text
BatchCommitment = K(abi.encodePacked(D("METIS_BATCHES_V2"), uint256(n), batches))

ReplayCommitment = manifests[0].replayCommitment
for each subsequent manifest in height order:
    ReplayCommitment = K(abi.encode(D("METIS_REPLAYS_V1"),
                                   ReplayCommitment, manifest.replayCommitment))

RangePublicationCommitment = K(abi.encode(D("METIS_RANGE_PUBLICATION_V1"),
                                          range, uint256[] bitmaps))

AcceptedID = K(abi.encode(D("METIS_ACCEPTED_V1"), NetworkInstanceID,
                          SettlementInstanceID, BatchCommitment, ProofConfigHash, postAnchor))
```

The Batch commitment contains a 32-byte domain, 32-byte big-endian count and `n` consecutive 32-byte IDs. There is no dynamic offset. A singleton still commits the list and count, while its replay fold is the original replay commitment. The publication commitment uses standard ABI with domain, range, array offset 96, length `n` and one big-endian 256-bit bitmap per Batch. See the [1, 2 and 64 Batch vectors](../../../spec/testvectors/da/settlement-ranges.json).

**L1** reads each actual mask from its own storage in the supplied order and rejects zero. **The DA Guest** verifies each canonical full Blob against its KZG commitment, binds versioned hashes to their positions and ordered root, checks length and padding, and reconstructs the Manifest and BatchID. For its authenticated Blob count `N` it independently uses `UINT256_MAX >> (256 - N)`. A partial publication changes the public commitment. The Guest needs no historical proof of Settlement's bitmap. The acceptance call takes no Manifest or point openings and makes no KZG point-evaluation call. A host-supplied digest or a development fixture cannot satisfy the production [DA proof obligation](../da-settlement/publication.md#61-security-relationships).

#### Public values and acceptance

The contract constructs the [896-byte public values](../../../contracts/contracts/l1/SettlementRange.sol) internally with `abi.encode`. Each of the first eight fields is `bytes32`. Both anchors use ten static words in declaration order. Left-pad unsigned integers and the canonical boolean with zeroes. The verifier requires the complete 28 words and rejects trailing bytes, 864-byte journals and proofs of earlier semantics.

| Bytes | Field | Source |
| --- | --- | --- |
| `[0,32)` | `network` | Settlement proxy |
| `[32,64)` | `instance` | Settlement proxy |
| `[64,96)` | `proofConfigHash` | Selected approved key |
| `[96,128)` | `scheduleCommitment` | Prefix through the applicable protocol version |
| `[128,160)` | `batchCommitment` | Ordered IDs and count |
| `[160,192)` | `replayCommitment` | Proven fold supplied in the claim |
| `[192,224)` | `rangePublicationCommitment` | Packed range and actual ordered masks |
| `[224,256)` | `historyCheckpointID` | Registered ID supplied in the claim |
| `[256,576)` | `parent` | `currentAnchor()` |
| `[576,896)` | `post` | Proven final anchor supplied in the claim |

```text
require authorizedProvers[msg.sender]
(start, end, firstTime, lastTime) = unpackRange(claim.range)
require 1 <= n <= 64 and 1 <= start <= end and n <= end - start + 1
require start - 1 == latestAcceptedHeight
require latestAcceptedExecutionTime <= firstTime <= lastTime
v = versionAt(firstTime)
require versionAt(lastTime) == v
h = historyRegistry.checkpointVersions(claim.historyCheckpointID)
config = proofConfigs[proofConfigHash]
require h != 0 and config.enabled and config.protocolVersion == v and config.historyVersion == h
parent = currentAnchor()
require post.consensusHeight == end and nonzero post consensus block ID and state root
require 0 <= post.executionHeight - parent.executionHeight <= end - parent.consensusHeight
require valid Outbox continuity and CL-only inheritance
for each BatchID in claim.batches in order:
    append publishedBitmap[BatchID] to bitmaps and reject zero
build the journal above with scheduleCommitments[v] and the three ordered commitments
require exact ABI true from config.verifier.verify(journal, proof)
store AcceptedRecord(BatchCommitment, proofConfigHash, post) at end
advance latestAcceptedHeight to end and latestAcceptedExecutionTime to lastTime
emit RangeAccepted with AcceptedID, BatchCommitment, both heights and anchors, key and ordered IDs
```

An absent Outbox has zero identity, root and count. A present Outbox must match the nonzero immutable `outboxDomain`. Once present, it remains present with the same identity. Its global count cannot decrease. An unchanged count preserves the root across Epochs. If execution height stays fixed, inherit the execution block hash, state root and full Outbox from the parent.

The aggregate proof authenticates every Batch in full and exactly once. It verifies the true first parent and last block, continuity of all heights, adjacent anchors and programs, every Open time and rule, a common authenticated checkpoint and the exact replay inputs consumed by State. The DA and Signature statements bind the same authentication obligations. Preserve enqueue-time rules and all ordered EL transitions since the parent execution, including those deferred by CL-only results. A missing, duplicated, reordered, overlapping or cross-version Batch fails verification. The per-Batch encoded and expanded budgets still apply. The number of Batches and the span in heights are distinct. There is no independent 1,024-height settlement cap.

The 384-byte record stores `BatchCommitment` at `[0,32)`, the actual verified `ProofConfigHash` at `[32,64)` and the post-anchor at `[64,384)`. A reader recomputes AcceptedID from the authenticated network, instance and these twelve words. It never substitutes another program’s hash. The ordered IDs in the event must open the record’s first word. Recover and verify all Manifests and their publications in that order before advancing the range or retiring inputs. Missing evidence cannot authorize a partial advance.

A revert discards every change and event. Competing authorized provers can succeed only against the current cursor and parent. A stale proof cannot accept a suffix. Unavailable checkpoint or proof data blocks that acceptance. Missing Executor-only evidence does not block independent paths. L1 acceptance can precede Safe and finalized views. An L1 reorganization may displace publications and acceptances without rewriting authenticated Metis history. SC07, T15/T16, DZ03/07/09/12/13 and V16–V20/V73 apply.

<a id="sc-6"></a>
## 6. Ethereum Historical Authentication and Accepted Finality

### 6.1 L1HistoryRegistry (P0)

Anyone may register a finalized checkpoint on the Registry proxy. The EIP-4788 ring supplies a recent parent Beacon block root. The Registry verifies finality through a bounded fork-specific SSZ branch and permanently retains the successful registration.

```solidity
struct Header {
    uint64 slot;
    uint64 proposerIndex;
    bytes32 parentRoot;
    bytes32 stateRoot;
    bytes32 bodyRoot;
}
mapping(bytes32 id => uint32) public checkpointVersions;
function registerFinalizedCheckpoint(
    uint256 timestamp, Header calldata observed, uint64 epoch,
    Header calldata finalized, bytes32[] calldata branch
) external returns (bytes32 id);
event CheckpointRegistered(bytes32 indexed id, uint64 epoch, uint64 slot,
                           bytes32 blockRoot, bytes32 stateRoot, uint32 historyVersion);
```

Require an exact 32-byte EIP-4788 result equal to the SSZ root of `observed`. Use `observed.slot / slotsPerEpoch` and `gloasEpoch` to select generalized index 169 before Gloas or 735 from Gloas onward. The branch starts at the finalized header’s SSZ root. Its first sibling is the checkpoint epoch as little-endian uint64 followed by 24 zero bytes. Require the exact depth and observed state root, `epoch <= observed.slot / slotsPerEpoch`, a nonzero finalized state root and `finalized.slot <= epoch × slotsPerEpoch`. Skipped slots may put the finalized block before the epoch boundary.

```text
HistoryCheckpointID = K(abi.encode(D("METIS_HISTORY_CHECKPOINT_V1"),
    EthereumExecutionGenesisHash, RegistryInstanceID, uint64(epoch), uint64(finalized.slot),
    SSZ.hash_tree_root(finalized), finalized.stateRoot, uint32(HistoryVersion)))
```

The preimage contains **eight static words (256 bytes)**. The domain, genesis and instance occupy the first 96 bytes. Each epoch and slot has 24 zero bytes before its big-endian uint64. The next two words hold the finalized block and state roots. The last word at `[224,256)` contains 28 zero bytes followed by the big-endian uint32 history version. The preset and Gloas epoch select the approved verification rules separately. Use the observation slot for the registration branch and each historical object's own slot for its SSZ layout. The observation and finalized header can span a fork.

The proxy stores `checkpointVersions` at mapping slot 0. A zero value means unregistered. First registration writes the implementation’s nonzero history version and emits `CheckpointRegistered`. Repeating a valid registration checks the branch again and preserves the entry. Authenticate the proxy, then the full canonical word at `K(abi.encode(id, uint256(0)))`. Require equality with the version in the [registration preimage](../../../l1source/checkpoint/registration.go). The event and current implementation version alone cannot authenticate an old registration.

The History Guest recomputes the ID and compares it to public bytes `[224,256)`. The authenticated Ethereum execution genesis and history version select the immutable program’s reviewed Beacon preset, fork schedule and SSZ paths. Reject unsupported pairs. The Host and Witness have no authority to supply rules. Authenticate the full set of facts for the range, including the parent anchor, every required UPDATE candidate, unpublished penalty candidates and actual consumption. Use the applicable `block_roots`, `historical_roots`, `historical_summaries` or other approved paths. Authenticate execution headers, fees and Beacon-to-execution links, including the executed ePBS payload where applicable. A builder commitment cannot establish execution.

The pre-acceptance checkpoint establishes proof inputs. A later [native finality check](../da-settlement/finality.md#12-accepted-finality-verification) authenticates the exact Accepted record under finalized Ethereum state. Independent CL and EL sources still verify live history. A replacement historical Witness must preserve all signed commitments. Historical proofs provide no wall-clock or latest-signing guarantee.

T17F covers historical authentication and reads. T21 covers registration, actual Ethereum accounts, ETH budgets, operational reconciliation, window expiry, reorg recovery and preimage archival. A proof-only Executor needs no L1 signing key or per-root registration transaction. Expired evidence requires a still-verifiable historical path. New checkpoints may leave old facts unavailable. SC08, DZ08/11/13, EX07 and V19/V20/V76 apply.

### 6.2 Deployment and historical interpretation

Deploy the Registry implementation with the Ethereum genesis, Registry instance, Gloas epoch, slots per epoch and nonzero history version. Use 8 slots for minimal or 32 for mainnet. Construct a Transparent Proxy with a separate upgrade owner and nonempty calldata for the read-only `historyVersion()` call. This writes no initializer state. The initial implementation reports H1. A scheduled fork can change the applicable SSZ path within one approved history version. Verify all five getters through the proxy, deployed runtimes, ERC-1967 implementation and admin slots, ProxyAdmin and its owner. A direct registration on an implementation has no effect on the proxy.

The [governed proxy trust boundary](../protocol/versions.md#governed-l1-proxies) applies to both Settlement and HistoryRegistry. Runtime account proofs authenticate the fixed proxy address and runtime CodeHash under the historical L1 root. Verify business storage under that account's storage root. Governance must preserve layout and meaning across upgrades, including registrations whose EIP-4788 observations have expired. Historical authentication requires no Genesis implementation slot or implementation account proof. Initial implementation and authority checks remain mandatory for deployment and audit.

Hub and Dispatcher bind the Settlement proxy in their implementation code. Business governance cannot redirect reads. For Ethereum execution, query `readAcceptedRecord(H)` using an actual range endpoint. Check the exact ID and take state from that return. A successful acceptance is usable later in that transaction, later in the block or in a later block. A revert unwinds the enclosing transaction. A canonical branch switch unwinds effects in displaced blocks.

<a id="sc-7"></a>
## 7. Versioned ZK Verifier

### 7.1 Immutable Unified Verification Interface

```solidity
interface IProofVerifier {
    function verify(bytes calldata publicValues, bytes calldata proof)
        external view returns (bool);
}
interface ISettlementVerifier is IProofVerifier {
    function proofConfigHash() external view returns (bytes32);
}
```

Each approved immutable adapter verifies an aggregate proof covering State, Signature, DA and History for the complete range. Before production deployment, freeze the proof system and version, reproducible program builds, ProgramIDs, VKs, journal and backend encoding, adapter runtime and every security-critical dependency, including any proof wrapper and trusted setup. Require independent review, measured proving costs and real L1 proof acceptance under DA/ZK §9 and §15.

The adapter and its dependencies must exclude arbitrary upgrades, caller-selected verifier addresses, general forwarding and empty verification. The Settlement contract uses `STATICCALL` and accepts only a successful return of exactly one 32-byte word equal to 1. Exceptions, false, missing, malformed or surplus return data all fail closed.

### 7.2 Production configuration binding

Use standard Solidity ABI for each preimage below. Identifiers are `bytes32` unless another type is shown.

```text
ScheduleCommitment = K(abi.encode(D("METIS_SOURCE_PROFILE_SCHEDULE_V1"),
    uint32(initialProtocolVersion), (uint64 timestamp, uint32 version)[] upgradesThroughVersion))

SettlementProgramCommitment = K(abi.encode(D("METIS_SETTLEMENT_PROGRAM_V1"),
    aggregationProgramID, childProgramsCommitment, verificationKeyCommitment,
    backendJournalSchema))

ProofConfigHash = K(abi.encode(D("METIS_SETTLEMENT_PROFILE_CONFIG_V1"),
    uint32(ProtocolVersion), uint32(DACodecVersion), D("METIS_DA_BLOB_KZG_V1"),
    D("METIS_BLOB_ROOT_V1"), uint32(HistoryVersion), SettlementProgramCommitment,
    D("METIS_SETTLEMENT_PUBLIC_VALUES_V2")))

FreshSettlementInstanceID = K(abi.encode(D("METIS_SETTLEMENT_INSTANCE_V1"),
    uint256(ethereumChainID), ethereumGenesisHash, address(settlementProxy)))
```

The [proof configuration](../../../contracts/contracts/l1/SettlementConfig.sol) has **eight static preimage words (256 bytes)**. The three versions occupy `[32,64)`, `[64,96)` and `[160,192)`, each a big-endian uint32 after 28 zero bytes. The KZG and public-value tags identify full Blob verification in the DA Guest and the ordered range journal. All four production program fields must be nonzero. Bind the actual aggregate ProgramID, ordered child programs, VK and backend journal schema. Zero program commitment is reserved for development fixtures.

The same versions and program can share a configuration hash across deployments. Each network independently approves the adapter, Registry, deployment and Guest rules. Check the Guest release’s Ethereum genesis, history version, preset and Gloas epoch against the Registry and the exact program commitment. The first two public words bind Metis network and Settlement instance. Word eight binds the approved Registry’s historical checkpoint. Identical configurations confer no right to replay a proof across these identities.

For version `v` include the initial version and the full ordered activation prefix through `v`. The dynamic array offset is 96, followed by the length and two words per activation. V1 has an empty list. V2 includes V2’s activation. Appending V3 preserves both earlier commitments. The Guest verifies the Witness prefix against journal bytes `[96,128)` and `StateStatement.Schedule`, including each shard and the aggregate. Compile the rules independently of candidate activation dates. Moving a proposed V2 activation changes only the schedule commitment in the [shared vector](../../../spec/testvectors/da/settlement-config.json). The full approved on-chain schedule limits eligibility at submission. An installed activation cannot move.

### 7.3 Routing, History, and Permissions

```solidity
struct ProofApproval { IProofVerifier verifier; bytes32 configHash; }
struct ProtocolUpgrade { uint64 timestamp; uint32 version; }
function approveProofConfig(uint32 version, uint32 historyVersion, ProofApproval calldata config,
                            bytes32 program) external;
function disableProofConfig(bytes32 proofConfigHash) external;
function appendUpgrade(ProtocolUpgrade calldata entry, bytes32 proofConfigHash) external;
event ProofConfigInstalled(uint32 indexed version, uint32 indexed historyVersion,
                           address verifier, bytes32 configHash, bytes32 program);
event ProofConfigDisabled(bytes32 indexed proofConfigHash);
event ProtocolUpgradeAppended(uint32 indexed version, uint64 timestamp);
```

Initialization installs the independently reviewed initial configuration in the same mapping as every later approval and stores the empty prefix. Verify the initial plan at the original deployment and authorization blocks. Later governance preserves Genesis and the original deployment record. Only the protected owner of Settlement’s current ProxyAdmin may perform the three operations below. A caller who is also the business Owner is rejected.

| Operation | Selector | Required effect |
| --- | --- | --- |
| `approveProofConfig` | `0x9955cfe1` | Require `version >= initialProtocolVersion`, a nonzero history version, deployed verifier code and an unused nonzero key. Recompute the key from both versions, codec and program. Production additionally requires the exact adapter `proofConfigHash()` and a nonzero program. Store an enabled configuration and emit `ProofConfigInstalled`. |
| `disableProofConfig` | `0xfe260542` | Require an enabled key. Clear only `enabled` and emit `ProofConfigDisabled`. Unregistered, already disabled or later reapproved keys fail. |
| `appendUpgrade` | `0x7488be38` | Require the consecutive next version and an enabled key matching that version and `historyRegistry.historyVersion()`. Require activation strictly beyond the prior activation, `block.timestamp + 1` and `latestAcceptedExecutionTime`. Append the entry, commit its prefix and emit `ProtocolUpgradeAppended`. |

ProofConfigHash is the sole index. Several keys can coexist for the same protocol and history versions. A new program, VK or verifier release requires its own approved program binding and unused key. A verifier address alone cannot change the hash or overwrite the prior route. While enabled, each old route remains usable for delayed work in its valid interval. Disabling blocks future submissions only. It preserves the reserved key, versions, verifier, frozen proofs, records, AcceptedIDs and bridge rights. Governance must plan for unfinished work and retain necessary active routes or coordinate replacement proofs before retirement.

Before scheduling an activation, allow for finality, release distribution, clock differences and prebuilding. Clear incompatible signed Opens, bids, selections and recovery obligations. The one-second on-chain horizon is a minimum. Both publication and acceptance use the full plan at both endpoints. An older prefix cannot authorize a range crossing its boundary. Later appends leave prior programs, proofs, tasks, BatchIDs and DA publication authority unchanged.

For an independent H1 to H2 change, approve enabled H2 routes for every protocol version still needed from `versionAt(latestAcceptedExecutionTime)` through the latest installed version, including announced future versions. Compare the new implementation’s Ethereum genesis, Registry instance, version, preset and fork schedule to independently approved Guest rules and programs. Upgrade the existing Registry proxy through its protected ProxyAdmin. Preserve all H1 registrations and necessary prior H1 routes. A delayed V1 submission referencing an H1 checkpoint requires V1/H1. A V1 submission referencing a newly registered H2 checkpoint requires V1/H2. The Metis schedule is unchanged. See the [governance procedure](../../guides/l1-deployment.md#upgrade-the-history-registry). SC07/08/16 and DZ07–09/13 apply.

#### First change of settlement configuration

Before the first production transition, coordinate client, contract, verifier and replay approvals. C1 and C2 denote the previous and replacement proof routes. Require separate evidence for all six properties.

1. Authenticate the deployment and verify historical C1 records and AcceptedIDs with the actual C1 proof configuration in each record.
2. Complete frozen and published C1 work under the enabled historical path. Preserve tasks, proofs, public values, ordered BatchIDs and their range commitment.
3. Accept the first C2 range directly after its legal predecessor, with a matching parent and height.
4. Reject substitutions of configuration, verifier or historical evidence. Reject an obsolete route beyond its approved interval or after disablement.
5. Authenticate a previously uncached C1 bridge root after the transition and consume its message once. Check authorization, terminal status, payment and duplicate rejection, with an already cached root as a control.
6. Preserve both Genesis commitments, initial deployment commitments, instance identities, Accepted history and message rights.

The first settlement of a legacy network with execution height G greater than zero has a separate gate. It must authenticate the actual Genesis parent at E=G. Fresh settlement and legacy node replay do not establish that property.

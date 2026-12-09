# Settlement, Historical Authentication, and Verifiers

[System Contract Specification V1.1.2](README.md) / [Design Audit Index](../README.md)

Review batches, historical facts, verification programs, and public inputs at their contract entry points.

Implementation entry: [contracts/contracts/l1/L1Settlement.sol](../../../contracts/contracts/l1/L1Settlement.sol) / [contracts/contracts/l1/HistoryRegistry.sol](../../../contracts/contracts/l1/HistoryRegistry.sol) / [contracts/contracts/l1/IProofVerifier.sol](../../../contracts/contracts/l1/IProofVerifier.sol). Development evidence: [M5 Continuous Settlement and Specific Record Finality](../../plans/m5.md#continuous-settlement-and-record-specific-finality) / [M5 Single Settlement and Resource Boundaries](../../plans/m5.md#single-transaction-settlement-and-resource-bounds).

<a id="sc-5"></a>
## 5. L1 Settlement and DA Publication

### 5.1 L1Settlement (P0) Unique Physical Authority

A single Transparent Proxy instance handles official DA registration, acceptance of one complete Batch per call, and immutable Accepted history. Ownership transfers in two steps. The Owner manages two independent address sets through `setDAPublisher(address,bool)` and `setProver(address,bool)`. Each call checks Owner authorization directly, emits its own event, and forbids authorizing the zero address. `publishDA` and `acceptRange` directly verify the actual `msg.sender`, and the authorized wrapper is itself the authorized principal; for ordinary computation/verification Proof, anyone can perform it, but only an authorized Prover can call the official `acceptRange` entry point. L2 roles, historical authentication submitters, and Executors do not automatically possess membership in either set. Revocation does not delete existing legal Publication/Accepted. An ordinary Owner cannot change the verification program, Accepted Cursor, root, or historical routing.

```solidity
mapping(address => bool) authorizedDAPublishers;
mapping(address => bool) authorizedProvers;
mapping(bytes32 => uint256) publishedBitmap;
uint64 latestAcceptedHeight;
mapping(uint64 => AcceptedRecord) acceptedRecords;
// fixed GenesisAnchor / NetworkInstanceID / SettlementInstanceID and bound dependencies
```

No blob slots, variable Batch completion status, DA height cursor, PendingAccepted, independent latest anchor copy or FinalizedHeight. The current L1Settlement deployment starts at the fresh Genesis anchor H=0, E=0 with no Outbox checkpoint. H=0 has no Accepted record. Nonzero legacy settlement requires the applicable legacy cutover scope. Historical records are stored based on the actual accepted Range end H, one per Batch, and the existence of records is verified by valid slot/non-empty status. Query `genesisAnchor()`, `latestAcceptedHeight()`, `currentAnchor()` (the derived GenesisAnchor at H=0), and `readAcceptedRecord(endHeight)` (the record and its AcceptedID). Unknown/intermediate height/Genesis is explicitly rejected in the Accepted query. No support is provided for the duplicate mapping between AcceptedID and Record. SC06–08, T14/T16/T17F.

### 5.2 Manifest, Publication, and Real BLOBHASH

Manifest field, 31-byte Blob Packing, Replay Commitment and Hash domain follow DA/ZK §4–7; Solidity logic fields are as follows:

```solidity
struct BatchManifest {
    bytes32 networkInstanceId;
    uint32 daCodecVersion;
    bytes32 authListCommitment;
    uint64 startHeight;
    uint64 endHeight;
    bytes32 parentBlockId;
    bytes32 lastBlockId;
    bytes32 replayCommitment;
    uint64 encodedLength;
    bytes32 blobHashesRoot;
}
```

Derive BatchID and the position-bound Blob root using [DA/ZK §5 and §7.2](../da-settlement/publication.md#72-authenticated-blob-coverage). The static Manifest has ten ABI words.

```solidity
function publishDA(BatchManifest calldata manifest, uint32 offset, bytes32[] calldata rangeProof)
    external returns (bytes32 batchID);
event BatchRegistered(bytes32 indexed batchID, bytes manifest);
event DAPublished(bytes32 indexed batchID, uint32 offset, uint32 count);
```

Every call validates the Manifest against the configured network, codec, limits and source Profile schedule and authenticates the full ordered sequence of transaction Blob hashes as a contiguous Manifest range. A successful call unions these positions into the Batch bitmap. First publication also emits the Manifest. Repeated or overlapping publications can provide additional download sources at unchanged positions. The bitmap occupies slot 10 and the Accepted mapping occupies slot 12 in the current implementation. Independent historical verification binds the layout to the approved implementation.

### 5.3 StateAnchor and Atomic acceptRange

```solidity
struct StateAnchor {
    uint64 consensusHeight;
    bytes32 consensusBlockID;
    bytes32 consensusStateRoot;
    uint64 executionHeight;
    bytes32 executionBlockHash;
    bytes32 executionStateRoot;
    OutboxCheckpoint outboxCheckpoint; // explicit absent/present + authenticated identity/root/count
}
struct AcceptedRecord {
    bytes32 batchID;
    bytes32 settlementProfileID;
    StateAnchor postAnchor;
}
```

OutboxCheckpoint is explicitly absent, and the assumption that it is not enabled based on zero root is incorrect; the actual Outbox identity in history is bound to the approval source Profile and checkpoint, and the current Outbox cannot be used alone. AcceptedID is derived from a complete record according to DA/ZK §11.1:

```text
Keccak256(abi.encode(DOMAIN_ACCEPTED, NetworkInstanceID, SettlementInstanceID,
                     batchID, settlementProfileID, postAnchor))
```

SettlementPublicValues binds network/settlement instance/Profile, BatchID, ReplayCommitment, OpeningDigest, historyCheckpointID, and the complete parentAnchor/postAnchor (DA/ZK §9.2). It does not bind to future submitters or list versions. The contract constructs these values before verifying the proof, and the record becomes immutable only after all verifications succeed.

```solidity
function acceptRange(
    BatchManifest calldata manifest, bytes calldata packedOpenings, bytes32 historyCheckpointID,
    StateAnchor calldata post, bytes calldata proof
) external;
```

```text
acceptRange:
    require authorizedProvers[msg.sender], approved enabled historical route
    recompute BatchID from the Manifest
    validate Manifest and derive its positive Blob count N
    require publishedBitmap[BatchID] == (1 << N) - 1
    require manifest.startHeight == latestAcceptedHeight + 1 (checked)
    read parentAnchor from currentAnchor()
    require manifest.parentBlockID == parent.consensusBlockID
    require manifest.endHeight == postAnchor.H && manifest.lastBlockID == postAnchor.BlockID
    check H/E bounds, CL-only inheritance and the Outbox transition
    require fixed HistoryRegistry has exact authenticated historyCheckpointID
    require exactly 160 * N opening bytes and rebuild blobHashesRoot from the commitments
    verify every actual KZG Opening and canonical OpeningDigest
    construct the canonical PublicValues from configuration, Manifest, verified openings,
        checkpoint ID, current parent and proposed post-anchor
    require exactly an ABI true from the fixed aggregation verifier
    require no preexisting record at endHeight
    store AcceptedRecord; advance latestAcceptedHeight atomically
    emit RangeAccepted(startHeight,endHeight,AcceptedID,BatchID,parentAnchor,postAnchor)
```

The acceptance event identifies the Batch and both anchors. The preceding successful publication logs and their authenticated Blob transactions provide position coverage for independent replay. Each opening contributes the exact 192-byte EIP-4844 point-evaluation input, including the derived versioned hash. The precompile must return the canonical field element count and BLS scalar modulus. The OpeningDigest and the approved Guest bind the same position, Blob hash and evaluations to the exact full Blob witness through [DA/ZK §6.1](../da-settlement/publication.md#61-security-relationships).

The Verifier uses controlled `STATICCALL` / equivalent read-only verification to strictly check the actual returns; unknown/disabled routes, exceptions, incorrect PublicValues, and failures are all rejected. A full acceptRange rollback occurs, with no partial acceptance or manual approval; only complete continuous Batches can be accepted. Pure consensus Batches can be legally advanced to H while E does not increase; precise conversion and Outbox inheritance are based on a complete proof authentication. Multiple Prover competitors only allow the success of a verifiable parent anchor and cursor validators, and cannot capture the suffix of an old Batch. The Accepted transaction can precede the Ethereum Safe and finalized views; unfinalized L1 Reorg can revert actual records, and the already authenticated Metis history cannot be rewritten based on this. Rejection occurs if the necessary History checkpoint/route/proof is missing; only the exclusive materials for Executor are missing, which does not block other legal paths. SC07, T15/T16; DZ03/07/09/12/13, V16–V20/V73.
<a id="sc-6"></a>
## 6. Ethereum Historical Authentication and Accepted Finality

### 6.1 L1HistoryRegistry (P0)

The current deployment uses a standalone immutable registry with permissionless checkpoint registration. Based on the Ethereum EIP-4788 parent Beacon Block Root, directly executes the bounded Solidity SSZ Proof verification and permanently registers the true finalized checkpoint; the EIP-4788 ring buffer is not a permanent root storage, nor does it provide direct Finality authentication.

```solidity
struct HistoryCheckpoint {
    uint64 epoch;
    uint64 slot;
    bytes32 beaconBlockRoot;
    bytes32 beaconStateRoot;
    bytes32 historyProfileID;
}
mapping(bytes32 => HistoryCheckpoint) checkpoints;
// explicit presence encoding frozen with layout
function registerFinalizedCheckpoint(uint64 timestamp, bytes calldata evidence)
    external returns (bytes32 checkpointID);
function getCheckpoint(bytes32 checkpointID) external view returns (HistoryCheckpoint memory);
function isRegistered(bytes32 checkpointID) external view returns (bool);
```

```text
registerFinalizedCheckpoint:
    query EIP4788 using actual execution timestamp; strict success and root identity
    authenticate actual Beacon Block/Header and state_root against returned root
    authenticate finalized_checkpoint(epoch, checkpoint_root) in that state
    authenticate actual finalized Beacon Header/Block against checkpoint_root
    derive actual slot, state_root, historical fork/profile and complete identity
    enforce supported network, precise historical SSZ schema and canonical proof paths
    checkpointID = Keccak256(abi.encode(DOMAIN_HISTORY_CHECKPOINT, EthereumNetworkIdentity,
                              RegistryInstanceID, epoch, slot, BeaconBlockRoot,
                              BeaconStateRoot, HistoryProfileID))  // DA/ZK §10.3
    persist immutable checkpoint (idempotent), emit registration
```

The registry selects the generalized index from the observed slot and the configured Fulu/Gloas schedule. It verifies the epoch and finalized header against the EIP-4788 root. A skipped slot can place the finalized header before the checkpoint epoch boundary. There is no setRoot, no administrator-identified latest root, no registration or self-reporting of finalizedHeight by each Anchor/Execution Header. The new Profile and SSZ path are upgraded along with the protected implementation, and historical records remain queryable and non-repetitive.

History Guest uses this checkpoint actual field to calculate the checkpointID independently. Through historical `block_roots` / `historical_roots` / `historical_summaries` and other verification paths, the complete Batch History Facts Set (parent Anchor, all applicable; UPDATE includes unpublished penalty blocks candidates and actual consumption facts) is authenticated. It requires authentication of the real execution Header, fees, and Beacon/Execution relationships (including the real payload of future ePBS), and does not consider the builder commitment as execution completion. The aggregated proof binds the actual checkpointID, and the L1Settlement query records it accurately. The CL real-time source is still verified by independent Ethereum CL/EL entities, not synchronized by a HistoryRegistry replacement node; the auxiliary fact History Witness can be replaced, while the signed Anchor/real common calldata remains unchanged. History Proof does not verify the actual UTC or the latest signing moment.

T17F provides authentication and query interfaces; T21 operates independently for registration, actual Ethereum working accounts, ETH budgets, power-based reconciliation, Reorg/window/downgrade recovery, and preimage archive. It does not require the proof-only Executor to hold an L1 private key, and does not actively submit authentication for each RootRef. Expired queries must be recovered from historically accessible paths that are still verifiable, and it is not guaranteed that updating checkpoints will cover all old history. SC08; DZ08/11/13, EX07, V19/V20/V76.

### 6.2 L1AcceptedFinalityVerifier (P0)

The current deployment uses a standalone finality contract with immutable references to the Settlement proxy and finality adapter. Anyone can submit evidence. There is no duplication of AcceptedRecord/StateAnchor/proofs, nor is there a separate latest FinalizedHeight.

```solidity
mapping(bytes32 => bool) finalizedAccepted;
function authenticateAcceptedFinality(bytes32 acceptedID,
    bytes32 historyCheckpointID, bytes calldata proof) external;
function isAcceptedFinalized(bytes32 acceptedID) external view returns (bool);
```

The initial authentication requires an accurately registered checkpoint; Accepted Finality Guest recalculates the ID based on the actual checkpoint identity to verify the genuine finalized Ethereum Execution StateRoot, including the actual L1Settlement historical accounts, addresses/instances, proxy runtime, actual historical implementation addresses and account CodeHash, applicable Layout, and non-empty immutable AcceptedRecords corresponding to the endHeight slot (H>0, with the slot matching postAnchor.H), thereby recomputing a complete AcceptedID. After approving an independent Verifier to authenticate the precise binding of public values to the network, contracts/instances, checkpoints, and acceptedID, a permanently immutable record of `true` is created, and the authentication event is made public. The routing of proofs is subject to inspection based on the approved historical Profile and the standardized identity of the actual proofs/public values; arbitrary Verifiers called by the requester are not accepted; specific ABIs are defined in Appendix E. First, the complete identity and genuine, still valid cache are checked; if a match is found, a potentially idempotent response is returned, without requiring the initial Verifier routing to remain active or repeated proofing; only in the case of no match is the current approved evidence routing verified. Historical facts are not altered. Setting Finalized, the current accepted flag, Receipt, RPC tags, the latest height, or fixed wait times are not allowed as substitutes for genuine authentication. The same new acceptRange cannot self-verify its Finality.

When consuming L1 services, read the actual `readAcceptedRecord(endHeight)` and recalculate the complete AcceptedID, check `isAcceptedFinalized`, and use the **same** EVMStateRoot/OutboxCheckpoint authenticated with the real record; do not concatenate the authenticated ID with any self-reported anchor. L2 uses the historical L1Settlement MPT under the applied real finalized L1Origin StateRoot to authenticate specific Accepteds (including actual proxy implementation and layout); there is no need to copy the L1 Finality cache. After a transaction is successfully incorporated into the current canonical chain, it can rely on its real Storage without waiting for that transaction to be finalized; recheck after L1 Reorg. The publication of off-chain RootRef requires independent verification of specific Accepted-finalized status and finalized checkpoint registration (Executor §5.3, DA/ZK §12.1). Authentication does not grant current mutable business permissions/funds or membership; caches, originals, and historical paths are protected by upgrades. SC08/11/15, DZ09/13, EX05/07.
<a id="sc-7"></a>
## 7. Versioned ZK Verifier

### 7.1 Immutable Unified Verification Interface

```solidity
interface IProofVerifier {
    function verify(bytes calldata publicValues, bytes calldata proof)
        external view returns (bool);
}
```

StateProofVerifier[v] verifies the complete aggregation State/DA/History Proof; FinalityProofVerifier[v] verifies the independent specific Accepted Finality Proof. In each actual deployment, the ProgramID/VK, proof system, public values bytes, and canonical backend journal/hash, as well as the real Runtime CodeHash and all security-related verification dependencies, are locked in. The adapter itself and the underlying actual proofing code/route cannot be upgraded arbitrarily, and no external verifier that can be changed arbitrarily is called. The verification entry point is fail closed; the return type/length and success semantics are strict. Controlled external addresses, arbitrary calldata forwarding, or empty verification are not allowed. SP1 + REVM is a selected prototype direction. The actual Groth16 wrapper, version, trusted setup, program/construction hash, real proving cost, and security are frozen according to DA/ZK §9 and §15. It cannot be activated until proven.

### 7.2 Production Profile Binding

In the formulas below, `D(label) = keccak256(bytes(label))`. Each outer hash uses standard Solidity ABI encoding, including the dynamic schedule offset and length. All identifiers are `bytes32` unless a type is shown.

```text
SourceSchedule = keccak256(abi.encode(D("METIS_SOURCE_PROFILE_SCHEDULE_V1"),
    profiles: (uint64 firstH, bytes32 sourceProfileID)[]))

Program = keccak256(abi.encode(D("METIS_SETTLEMENT_PROGRAM_V1"),
    aggregationProgramID, childProgramsCommitment, verificationKeyCommitment,
    backendJournalSchema))

SettlementProfileID = keccak256(abi.encode(D("METIS_SETTLEMENT_PROFILE_CONFIG_V1"),
    metisNetwork, SourceSchedule, uint32(codec), D("METIS_KZG_BINDING_V1"), D("METIS_BLOB_ROOT_V1"),
    address(historyRegistry), ethereumGenesisHash, historyInstance, historyProfile,
    uint64(gloasEpoch), uint64(slotsPerEpoch), Program, D("METIS_SETTLEMENT_PUBLIC_VALUES_V1")))

FreshSettlementInstanceID = keccak256(abi.encode(D("METIS_SETTLEMENT_INSTANCE_V1"),
    uint256(ethereumChainID), ethereumGenesisHash, address(settlementProxy)))
```

The program fields are nonzero. The external release fixes the serialization used for the aggregation ProgramID, the commitment to the ordered child program and VK selection rules, the final verification key commitment, and the identifier of the canonical backend journal/hash schema. `METIS_SETTLEMENT_PUBLIC_VALUES_V1` identifies the existing fixed Solidity public-value layout. The [Proven Replay Manifest](../da-settlement/proven-replay.md#publication-and-proof-inputs) uses codec 1 and the existing BatchID domain. Production approval requires the aggregate program to authenticate the off-chain Signature Proof. The HistoryRegistry network is the Ethereum genesis hash and the Settlement network is the Metis NetworkInstanceID. H selects the source STF Profile and E selects the Outbox domain.

In a production initializer the contract derives the schedule commitment from the input schedule and reads the HistoryRegistry parameters from the fixed route. It compares the result to the selected Settlement Profile and the range adapter's `profileID()`. The deployment plan checks the Ethereum chain and genesis, pins both external adapter runtime hashes and verifies the deployed configuration at export. The finality contract constructor also requires its adapter to declare the same profile. The adapter metadata is a consistency check. Production acceptance must verify that the audited immutable adapter and Guest enforce these exact program, schedule, HistoryRegistry and journal bindings, including the selected source Profile for every signed Open. The [configuration vector](../../../spec/testvectors/da/settlement-profile.json) fixes the encoding with test inputs. Approval of an actual Profile ID requires the external artifacts and joint verification.

### 7.3 Routing, History, and Permissions

The core implementation code of Settlement/HistoryRegistry/AcceptedFinalityVerifier defines the approved version and the available historical range, linking the precise network/instance, source STF, Codec, History/Settlement Profile, the program, and the real Verifier address/CodeHash. Protected L1 Transparent Proxy upgrades enable the addition of approved routes or emergency deactivation paths for vulnerabilities; it does not provide ordinary Owner `setVerifier`, optional VK, or writable dynamic route Registry. The protected upgrade retains the identity/historical evidence of the old program, the real Accepted, and irreversible authentication records, without reinterpreting historical Proof with new semantics; unknown/incorrect versions/deactivated paths reject new verification. The handling of historical safety incidents and approved facts falls under protocol safety events, and cannot be modified by ordinary Owner to alter existing Accepted or granted rights. The emergency deactivation response depends on the external upgrade Owner, and no automatic response is claimed. DA Batch is split at the actual source STF Profile boundary; an inactive program does not affect unrelated legal L2 operations. SC07/08/16, DZ07–09/13; main specification §7.6.

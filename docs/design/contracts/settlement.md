# Settlement, Historical Authentication, and Verifiers

[System Contract Specification](README.md) / [Design Audit Index](../README.md)

Review batches, historical facts, verification programs, and public inputs at their contract entry points.

Implementation entry: [contracts/contracts/l1/L1Settlement.sol](../../../contracts/contracts/l1/L1Settlement.sol) / [contracts/contracts/l1/HistoryRegistry.sol](../../../contracts/contracts/l1/HistoryRegistry.sol) / [contracts/contracts/l1/IProofVerifier.sol](../../../contracts/contracts/l1/IProofVerifier.sol). Development evidence: [M5 Continuous Settlement and Specific Record Finality](../../plans/m5.md#continuous-settlement-and-record-specific-finality) / [M5 Single Settlement and Resource Boundaries](../../plans/m5.md#single-transaction-settlement-and-resource-bounds).

<a id="sc-5"></a>
## 5. L1 Settlement and DA Publication

### 5.1 L1Settlement (P0) Unique Physical Authority

A single Transparent Proxy instance handles official DA registration, acceptance of one or more complete contiguous Batches per call, and immutable Accepted history. Ownership transfers in two steps. The Owner manages two independent address sets through `setDAPublisher(address,bool)` and `setProver(address,bool)`. Each call checks Owner authorization directly, emits its own event, and forbids authorizing the zero address. `publishDA` and `acceptRange` directly verify the actual `msg.sender`, and the authorized wrapper is itself the authorized principal; for ordinary computation/verification Proof, anyone can perform it, but only an authorized Prover can call the official `acceptRange` entry point. L2 roles, historical authentication submitters, and Executors do not automatically possess membership in either set. Revocation does not delete existing legal Publication/Accepted. An ordinary Owner cannot change the verification program, Accepted Cursor, root, or historical routing.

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

Every call validates the Manifest against the configured network, codec and limits. It checks that the entire Manifest height range belongs to one configured source-profile interval. It authenticates the full ordered sequence of transaction Blob hashes as a contiguous Manifest range. A successful call unions these positions into the Batch bitmap. First publication also emits the Manifest. Repeated or overlapping publications can provide additional download sources at unchanged positions. The bitmap occupies slot 10 and the Accepted mapping occupies slot 12 in the current implementation. Independent historical verification binds the layout to the approved implementation.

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
struct AcceptedRecord {
    bytes32 batchID;
    bytes32 settlementProfileID;
    StateAnchor postAnchor;
}
```

An absent Outbox has `present = false` and zero identity, root and count. A present Outbox must use the domain scheduled at the post-anchor execution height. A present parent cannot transition to absent. Within the same domain, the count cannot decrease and an unchanged count preserves the root. When E does not advance, the execution hash, state root and entire Outbox tuple must equal the parent's. See DA/ZK §11.1 for AcceptedID.

```text
Keccak256(abi.encode(Keccak256("METIS_ACCEPTED_V1"), NetworkInstanceID, SettlementInstanceID,
                     batchID, settlementProfileID, postAnchor))
```

SettlementPublicValues binds network/settlement instance/Profile, the Batch commitment, the replay commitment, historyCheckpointID, and the complete parentAnchor/postAnchor (DA/ZK §9.2). It does not bind to future submitters or list versions. The contract constructs these values before verifying the proof, and the record becomes immutable only after all verifications succeed.

```solidity
struct SettlementClaim {
    bytes32[] batches;           // BatchIDs in height order, at least one
    bytes32 replay;              // ReplayCommitment, or the fold of the ordered ReplayCommitments
    bytes32 historyCheckpointID;
    StateAnchor post;
}
function acceptRange(SettlementClaim calldata claim, bytes calldata proof) external;
function proofPublicValues(SettlementClaim calldata claim) external view returns (bytes memory);
```

```text
acceptRange(claim, proof):
    require authorizedProvers[msg.sender]
    parent = currentAnchor()
    post = claim.post
    require post.consensus_height > parent.consensus_height
    require valid H/E bounds, CL-only inheritance and Outbox transition
    require approved HistoryRegistry authenticates exact claim.historyCheckpointID
    config = the proof configuration, which must be set
    require claim.batches names 1 to 64 Batches
    require post.consensus_height - parent.consensus_height <= 1024
    require publishedBitmap[id] != 0 for every id in claim.batches
    batch = Keccak256(DOMAIN ‖ number of IDs ‖ claim.batches) (the commitment below)
    construct ProofValues from own network, instance, profile and address, batch and the rest of the
        claim, config's rollup configuration hash and child program key commitments, parent and post
    require the Ziren verifier accepts the proof under config.aggregationVkey over the exact ProofValues
    store immutable AcceptedRecord(batch, profile, post) at post.consensus_height
    advance latestAcceptedHeight atomically
    emit RangeAccepted(parent.H + 1, post.H, AcceptedID, batch, claim.batches, parentAnchor, postAnchor)
```

One call accepts one or more complete contiguous Batches. `claim.batches` lists their BatchIDs in height order. The contract commits to the list as `Keccak256(DOMAIN ‖ n ‖ id_0 ‖ … ‖ id_{n-1})`, with `DOMAIN` the Keccak-256 of `METIS_BATCHES_V2` and the number `n` of the IDs as a 32-byte word. The number and the fixed width of the IDs make the encoding injective: two lists have the same commitment only if they are the same list. The commitment to one Batch is therefore not its BatchID, and no value stands in a list for the Batches it commits to. `claim.replay` commits to the ordered ReplayCommitments by a fold: the first value, then `Keccak256(abi.encode(DOMAIN, previous, next))` for each further Batch, with `DOMAIN` the Keccak-256 of `METIS_REPLAYS_V1`; for one Batch it is its ReplayCommitment. Interior Batch endpoints have no Accepted record.

The Accepted record carries the commitment only. `RangeAccepted` carries the commitment and names the Batches, so a reader takes them from the event and checks that they have the commitment. The list is the only one with that commitment, whatever is registered: this follows from the encoding and needs no lookup. The contract also requires every listed ID to be a registered Batch, one with a nonzero `publishedBitmap`, so that a reader can resolve each of them. A list of Batches that are not completely published or not contiguous has no proof.

One settlement names at most 64 Batches (`MAX_SETTLED_BATCHES`) and advances at most 1,024 consensus heights (`MAX_SETTLED_HEIGHTS`). These are the limits within which a node recovers a settlement as one range: its Manifests fit the bounded reply that carries them to a peer, and its heights fit one signature synchronization.

The contract does not receive the Manifests or KZG openings. The approved proof takes over these checks for every Batch of the claim: the Manifest against the network, codec, limits and source Profile schedule; contiguity from the parent anchor to the post-anchor through each `parentBlockID` and `lastBlockID`; every Blob against the position-bound root its BatchID commits to; and complete publication. For publication it reads `publishedBitmap[BatchID]` in the Settlement's own storage under the execution state root of the history checkpoint's Ethereum block and requires `(1 << N) - 1`. A bit is never cleared, so what the proof read still holds at acceptance. The transaction grows by one word for each Batch, and not with their Blobs.

The acceptance event carries the Batch commitment and both anchors. The preceding registration logs supply the member Manifests, whose BatchIDs must have the event's commitment, and the publication logs and their authenticated Blob transactions provide position coverage for independent replay. `proofPublicValues` returns the exact bytes the proof of the next settlement must commit for a claim.

The Verifier uses controlled `STATICCALL` / equivalent read-only verification to strictly check the actual returns; unknown/disabled routes, exceptions, incorrect PublicValues, and failures are all rejected. A full acceptRange rollback occurs, with no partial acceptance or manual approval; only complete continuous Batches can be accepted. Pure consensus Batches can be legally advanced to H while E does not increase; precise conversion and Outbox inheritance are based on a complete proof authentication. Multiple Prover competitors only allow the success of a verifiable parent anchor and cursor validators, and cannot capture the suffix of an old Batch. The Accepted transaction can precede the Ethereum Safe and finalized views; unfinalized L1 Reorg can revert actual records, and the already authenticated Metis history cannot be rewritten based on this. Rejection occurs if the necessary History checkpoint/route/proof is missing; only the exclusive materials for Executor are missing, which does not block other legal paths. SC07, T15/T16; DZ03/07/09/12/13, V16–V20/V73.
<a id="sc-6"></a>
## 6. Ethereum Historical Authentication and Accepted Finality

### 6.1 L1HistoryRegistry (P0)

The current deployment uses a standalone immutable registry with permissionless checkpoint registration. Based on the Ethereum EIP-4788 parent Beacon Block Root, directly executes the bounded Solidity SSZ Proof verification and permanently registers the true finalized checkpoint; the EIP-4788 ring buffer is not a permanent root storage, nor does it provide direct Finality authentication.

```solidity
struct Header {
    uint64 slot;
    uint64 proposerIndex;
    bytes32 parentRoot;
    bytes32 stateRoot;
    bytes32 bodyRoot;
}
mapping(bytes32 id => bool) public registered;
function registerFinalizedCheckpoint(
    uint256 timestamp, Header calldata observed, uint64 epoch,
    Header calldata finalized, bytes32[] calldata branch
) external returns (bytes32 id);
event CheckpointRegistered(bytes32 indexed id, uint64 epoch, uint64 slot,
                           bytes32 blockRoot, bytes32 stateRoot);
```

The EIP-4788 result at the supplied execution timestamp must be exactly the SSZ root of `observed`. The registry uses the observed slot and immutable preset and Gloas epoch to select generalized index 169 (Fulu layout) or 735 (Gloas layout). The branch starts at the finalized header's SSZ root. Its first sibling is the padded little-endian checkpoint epoch. The branch must reach the observed state root at exactly the configured depth. The finalized slot may precede the epoch boundary if slots were skipped.

```text
CheckpointID = Keccak256(abi.encode(Keccak256("METIS_HISTORY_CHECKPOINT_V1"),
    EthereumExecutionGenesisHash, RegistryInstanceID, epoch, finalized.slot,
    SSZ.hash_tree_root(finalized), finalized.stateRoot, HistoryProfileID))
```

The storage entry is a boolean at `registered[CheckpointID]`. The first successful registration emits the preimage fields that are not immutable deployment parameters. Callers retain the complete preimage and can rederive the ID offline. Repeat submissions authenticate the branch again and leave the existing flag unchanged. See the [registry](../../../contracts/contracts/l1/HistoryRegistry.sol) and [Go checkpoint opening](../../../l1source/checkpoint/registration.go).

History Guest uses this checkpoint actual field to calculate the checkpointID independently. Through historical `block_roots` / `historical_roots` / `historical_summaries` and other verification paths, the complete Batch History Facts Set (parent Anchor, all applicable; UPDATE includes unpublished penalty blocks candidates and actual consumption facts) is authenticated. It requires authentication of the real execution Header, fees, and Beacon/Execution relationships (including the real payload of future ePBS), and does not consider the builder commitment as execution completion. The aggregated proof binds the actual checkpointID, and the L1Settlement query records it accurately. The CL real-time source is still verified by independent Ethereum CL/EL entities, not synchronized by a HistoryRegistry replacement node; the auxiliary fact History Witness can be replaced, while the signed Anchor/real common calldata remains unchanged. History Proof does not verify the actual UTC or the latest signing moment.

T17F provides authentication and query interfaces; T21 operates independently for registration, actual Ethereum working accounts, ETH budgets, power-based reconciliation, Reorg/window/downgrade recovery, and preimage archive. It does not require the proof-only Executor to hold an L1 private key, and does not actively submit authentication for each RootRef. Expired queries must be recovered from historically accessible paths that are still verifiable, and it is not guaranteed that updating checkpoints will cover all old history. SC08; DZ08/11/13, EX07, V19/V20/V76.

### 6.2 L1AcceptedFinalityVerifier (P0)

The current deployment uses a standalone finality contract with immutable references to the Settlement proxy and finality adapter. Anyone can submit evidence. There is no duplication of AcceptedRecord/StateAnchor/proofs, nor is there a separate latest FinalizedHeight.

```solidity
mapping(bytes32 => bool) public isAcceptedFinalized;
function authenticateAcceptedFinality(bytes32 acceptedID,
    bytes32 historyCheckpointID, bytes calldata proof) external;
event AcceptedFinalized(bytes32 indexed acceptedID, bytes32 indexed checkpoint);
```

For a new ID the verifier receives six static ABI words (192 bytes), in order: Metis network ID, Settlement contract address, Settlement instance ID, Settlement Profile ID, checkpoint ID and AcceptedID. The call checks registry membership and requires exactly ABI true from the pinned verifier. A cached ID returns before checking the supplied checkpoint or proof.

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

StateProofVerifier[v] verifies the aggregate proof covering State, Signature, DA and History. FinalityProofVerifier[v] independently verifies finality for a specific Accepted record. The external Prover supplies both adapters and their underlying verification implementations. Before production deployment, approve and freeze each route’s proof system and version, program build hash, ProgramID/VK, exact public values encoding, backend journal or hash binding, runtime code hashes and all security-critical dependencies. This includes any proof wrapper and trusted setup the route uses. Require security review, measured proving costs and real L1 proof acceptance under DA/ZK §9 and §15 before activation.

For the range proof, the verifier and the program keys are the Settlement's [proof configuration](#72-production-profile-binding), which only the protected upgrade path sets.

Neither the adapter nor its dependencies may allow arbitrary upgrades, caller-selected verifier addresses, arbitrary calldata forwarding or empty verification. Verification fails closed. Only a successful call returning exactly one 32-byte word equal to 1 counts as success.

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

**Proof configuration.** The Settlement keeps the Ziren verifier of its range proofs and the programs in its own storage as one proof configuration. The verifier is not fixed in the implementation, so a new verifier does not need a new implementation; `rangeVerifier()` returns the one of the configuration:

```solidity
struct ProofConfig {
    address verifier;                 // Ziren verifier acceptRange calls, a contract
    bytes32 aggregationVkey;          // Ziren key of the aggregation program
    bytes32 rangeVkeyCommitment;      // range program the aggregation program verifies
    bytes32 daVkeyCommitment;         // DA program
    bytes32 signatureVkeyCommitment;  // Signature program
    bytes32 rollupConfigHash;         // network configuration the range program replays under
}
function setProgramKeys(address verifier, bytes32 aggregationVkey, bytes32 rangeVkeyCommitment, bytes32 daVkeyCommitment, bytes32 signatureVkeyCommitment) external;
function setProofConfig(ProofConfig calldata config) external;
function withdrawProofConfig() external;
function proofConfig() external view returns (ProofConfig memory);
```

`acceptRange` has the configuration's verifier verify the proof under the configuration's `aggregationVkey`, over the Settlement's public values extended with the Settlement's address and the configuration's rollup configuration hash and child key commitments (`SettlementProofValues`). A proof that read another contract's storage, verified other child programs or replayed under another configuration commits other bytes. The initializer sets the genesis configuration.

For the production profile, `Program` commits to that genesis configuration and the verifier: `aggregationProgramID` is its aggregation key, `childProgramsCommitment = keccak256(abi.encode(D("METIS_ZIREN_CHILD_PROGRAMS_V1"), rangeVkeyCommitment, daVkeyCommitment, signatureVkeyCommitment, rollupConfigHash))`, `verificationKeyCommitment` is the `VERIFIER_HASH` of the Ziren verifier and `backendJournalSchema = D("METIS_ZIREN_SETTLEMENT_PROOF_VALUES_V1")`. The implementation holds the commitment as `settlementProgram`, and a production initializer requires the genesis configuration and the verifier to produce it. The verifier's address is not committed, its key hash is. The profile therefore identifies the programs and the verifier the Settlement started with. A configuration set later, with the same verifier or another, changes neither `settlementProgram` nor `settlementProfile`.

**Program upgrade.** The configuration is in storage because a Ziren upgrade gives every program a new key, and can bring a new verifier, and happens more often than the Settlement changes. `setProgramKeys`, `setProofConfig` and `withdrawProofConfig` accept only the proxy's ERC-1967 admin as caller. The admin is the ProxyAdmin, which calls only through `upgradeAndCall`, so the upgrade owner sets the new keys, and the new verifier if there is one, by calling `upgradeAndCall(proxy, currentImplementation, setProgramKeys(...))`. The business Owner cannot set or withdraw the configuration.

A program upgrade and a change of the network configuration are separate calls. `rollupConfigHash` commits to the execution profile, the Hub upgrade heights, the Outbox schedule and the L1 authority, and a new Ziren or program version changes none of them. The L1 authority enters it as `l1AuthorityHash(L1Authority)`: the ABI encoding of the fields of `authority.json` that the range program reads, so the file's other fields, its key order and its spacing do not change the hash. `setProgramKeys` therefore takes the verifier and the four keys only and keeps the hash in place, so a program upgrade cannot change the network configuration by mistake. A new program version alone passes the verifier in place. `setProofConfig` sets all six values and is the only call that changes the hash: it is for a change of the network configuration and for setting a configuration after a withdrawal.

Setting the configuration, its verifier included, changes no implementation address or code, no profile and no Accepted record, and leaves registered Batches and `publishedBitmap` in place. A node that authenticates the Settlement's history by the code of its proxy and implementation therefore reads the blocks before and after the change under one route. The verifier that replaces the one in place is as trusted as an implementation: only the upgrade path sets it, and it is reviewed like one. `L1AcceptedFinalityVerifier`, its verifier and the bridges, which are bound to the Settlement's implementation and profile, are untouched, and a Batch published before the change settles after it.

There is one configuration and no overlap. `setProgramKeys` and `setProofConfig` require every value nonzero and the verifier to be a contract, and replace the configuration in the same transaction: a proof in flight under the replaced one no longer settles, and its range is proven again under the new one. `withdrawProofConfig` clears the configuration, for example for a faulty program; it then reads as all zero and `acceptRange` rejects every range until `setProofConfig` sets one. `setProgramKeys` is rejected while it is withdrawn, since there is no hash to keep. A configuration that was replaced or withdrawn is not accepted again unless the upgrade path sets it again.

The program fields are nonzero. The external release fixes the serialization used for the aggregation ProgramID, the commitment to the ordered child program and VK selection rules, the final verification key commitment, and the identifier of the canonical backend journal/hash schema. `METIS_SETTLEMENT_PUBLIC_VALUES_V1` identifies the existing fixed Solidity public-value layout. The [Proven Replay Manifest](../da-settlement/proven-replay.md#publication-and-proof-inputs) uses codec 1 and the existing BatchID domain. Production approval requires the aggregate program to authenticate the off-chain Signature Proof. The HistoryRegistry network is the Ethereum genesis hash and the Settlement network is the Metis NetworkInstanceID. H selects the source STF Profile and E selects the Outbox domain.

In a production initializer the contract derives the schedule commitment from the input schedule and reads the HistoryRegistry parameters from the fixed route. It compares the result to the selected Settlement Profile, and requires `settlementProgram` to equal the commitment of the genesis proof configuration and the `VERIFIER_HASH` of its verifier. The deployment plan checks the Ethereum chain and genesis, pins the runtime hashes of the range verifier and the finality adapter and verifies the deployed configuration at export. The finality contract constructor requires its adapter to declare the same profile. The adapter metadata is a consistency check. Production acceptance must verify that the audited verifier, finality adapter and Guest enforce these exact program, schedule, HistoryRegistry and journal bindings, including the selected source Profile for every signed Open. The [configuration vector](../../../spec/testvectors/da/settlement-profile.json) fixes the encoding with test inputs. Approval of an actual Profile ID requires the external artifacts and joint verification.

### 7.3 Routing, History, and Permissions

The core implementation code of Settlement/HistoryRegistry/AcceptedFinalityVerifier defines the approved version and the available historical range, linking the precise network/instance, source STF, Codec, History/Settlement Profile, the program, and the real Verifier address/CodeHash. Protected L1 Transparent Proxy upgrades enable the addition of approved routes or emergency deactivation paths for vulnerabilities; it does not provide ordinary Owner `setVerifier`, optional VK, or writable dynamic route Registry. The protected upgrade retains the identity/historical evidence of the old program, the real Accepted, and irreversible authentication records, without reinterpreting historical Proof with new semantics; unknown/incorrect versions/deactivated paths reject new verification. The handling of historical safety incidents and approved facts falls under protocol safety events, and cannot be modified by ordinary Owner to alter existing Accepted or granted rights. The emergency deactivation response depends on the external upgrade Owner, and no automatic response is claimed. DA Batch is split at the actual source STF Profile boundary; an inactive program does not affect unrelated legal L2 operations. SC07/08/16, DZ07–09/13; main specification §7.6.

// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

/// @dev Execution Outbox commitment. When absent, the identity, root and count are zero.
struct OutboxCheckpoint {
    bool present;
    bytes32 identity;
    bytes32 root;
    uint64 count;
}

/// @dev Couples a consensus state with its execution state and Outbox checkpoint.
struct StateAnchor {
    uint64 consensusHeight;
    bytes32 consensusBlockID;
    bytes32 consensusStateRoot;
    uint64 executionHeight;
    bytes32 executionBlockHash;
    bytes32 executionStateRoot;
    OutboxCheckpoint outbox;
}

/// @dev Records the post-state of an accepted range under its settlement profile.
struct AcceptedRecord {
    /// @dev `batchCommitment` of the IDs of the settled Batches. It is the ID of no Batch, also for one Batch.
    bytes32 batchID;
    bytes32 settlementProfileID;
    StateAnchor postAnchor;
}

/// @dev Public inputs passed to the verifier for contiguous registered Batches extending the current anchor.
///      `batch` commits to the ordered Batch IDs with `batchCommitment`, and `replay` to their replay commitments
///      with `chainDigest`, which for a single Batch is its replay commitment. The proof checks every Blob against
///      the position-bound root its BatchID commits to, and that `publishedBitmap` covers every position of every
///      Batch in the settlement's storage under the history checkpoint. `acceptRange` takes the `SettlementClaim`
///      part, commits to its Batch IDs and derives the rest from its own state. The Ziren proof commits these
///      fields within `SettlementProofValues`.
struct SettlementPublicValues {
    bytes32 network;
    bytes32 instance;
    bytes32 profile;
    bytes32 batch;
    bytes32 replay;
    bytes32 historyCheckpointID;
    StateAnchor parent;
    StateAnchor post;
}

/// @dev Verifier, programs and configuration of a range proof. `L1Settlement` keeps one, which only its protected
///      upgrade path sets. It is kept in storage, apart from the settlement profile, because a Ziren upgrade gives
///      the programs new keys, and can bring a new verifier, and is more frequent than a change of the settlement.
struct ProofConfig {
    /// @dev Ziren verifier `acceptRange` calls with the aggregation key. A contract. It is here and not in the
    ///      implementation, so that a new verifier is set like new program keys and leaves the implementation's
    ///      address and code as they are.
    address verifier;
    /// @dev Ziren key of the aggregation program, whose proof `acceptRange` verifies.
    bytes32 aggregationVkey;
    /// @dev Commitment to the range program key the aggregation program verifies every state proof against.
    bytes32 rangeVkeyCommitment;
    /// @dev Commitment to the DA program key the aggregation program verifies every DA proof against.
    bytes32 daVkeyCommitment;
    /// @dev Commitment to the Signature program key the aggregation program verifies every signature proof against.
    bytes32 signatureVkeyCommitment;
    /// @dev Hash of the network configuration the range program replays under: the execution profile, the Hub
    ///      upgrade heights, the Outbox schedule and the L1 authority. The program takes the configuration as input
    ///      and commits this hash, so pinning it fixes every field: a proof made under another configuration commits
    ///      another hash and is rejected. Computed by `rollupConfigHash(RollupConfig)`, which defines it. It must
    ///      carry the settlement's Outbox schedule (`outboxDomain`, `successorOutboxDomain`, `outboxActivationE`):
    ///      the proof, not `acceptRange`, checks the Outbox identity against it.
    /// @dev It is not what ties a proof to this settlement: `network`, `instance`, `settlement` and `parent` of
    ///      `SettlementProofValues` do that.
    bytes32 rollupConfigHash;
}

/// @dev Whether every value of a proof configuration is set. A withdrawn configuration reads as an invalid one.
/// @param c Proof configuration.
/// @return Whether all six values are nonzero. Whether the verifier has code is for the settlement to check.
function isValidProofConfig(ProofConfig memory c) pure returns (bool) {
    return c.verifier != address(0) && c.aggregationVkey != 0 && c.rangeVkeyCommitment != 0 && c.daVkeyCommitment != 0
        && c.signatureVkeyCommitment != 0 && c.rollupConfigHash != 0;
}

/// @dev One execution fork of the L1 authority that can carry a blob schedule.
struct L1BlobFork {
    /// @dev Whether the fork has an activation time.
    bool hasTime;
    /// @dev Activation time. Ignored without one.
    uint64 time;
    /// @dev Whether the fork has a blob schedule.
    bool hasSchedule;
    /// @dev Most blobs of a block. Ignored without a schedule.
    uint64 max;
    /// @dev Blob base fee update fraction. Ignored without a schedule.
    uint64 baseFeeUpdateFraction;
}

/// @dev Number of forks of `L1Authority.blobForks`.
uint256 constant L1_BLOB_FORKS = 7;

/// @dev The Ethereum whose finalized history the network's L1 sources are: the fields of `authority.json` the
///      range program reads. The file's other fields, its key order and its spacing are not part of it.
struct L1Authority {
    /// @dev Beacon preset: 0 mainnet, 1 minimal.
    uint8 preset;
    /// @dev Execution chain ID.
    uint64 chainId;
    /// @dev Hash of the execution Genesis block.
    bytes32 executionGenesis;
    /// @dev Beacon Genesis time.
    uint64 genesisTime;
    /// @dev Beacon Genesis validators root.
    bytes32 genesisValidatorsRoot;
    /// @dev Seconds of a slot.
    uint64 slotSeconds;
    /// @dev Fulu activation epoch.
    uint64 fuluEpoch;
    /// @dev Gloas activation epoch, `type(uint64).max` for none.
    uint64 gloasEpoch;
    /// @dev Root of the light client's trusted checkpoint header.
    bytes32 checkpoint;
    /// @dev Fulu fork version.
    bytes4 forkVersion;
    /// @dev Whether there is a Gloas fork version.
    bool hasGloasVersion;
    /// @dev Gloas fork version. Ignored without one.
    bytes4 gloasVersion;
    /// @dev Whether Osaka has an activation time.
    bool hasOsaka;
    /// @dev Osaka activation time. Ignored without one.
    uint64 osakaTime;
    /// @dev Whether Amsterdam has an activation time.
    bool hasAmsterdam;
    /// @dev Amsterdam activation time. Ignored without one.
    uint64 amsterdamTime;
    /// @dev Cancun, Prague and BPO1 to BPO5, in this order.
    L1BlobFork[L1_BLOB_FORKS] blobForks;
}

/// @dev Domain tag of `l1AuthorityHash`.
bytes32 constant L1_AUTHORITY_TAG = keccak256("METIS_L1_AUTHORITY_V1");

/// @dev Hash of an L1 authority, a word of `rollupConfigHash`: the tag and the fields in their order, 52 words. An
///      absent value hashes as a zero word. Same as the range program's `authority_hash`, with shared vectors.
///      The words are encoded in three parts because one `abi.encode` of 52 values does not fit the stack.
/// @param a L1 authority.
/// @return L1 authority hash.
function l1AuthorityHash(L1Authority memory a) pure returns (bytes32) {
    bytes memory words = abi.encode(
        L1_AUTHORITY_TAG,
        a.preset,
        a.chainId,
        a.executionGenesis,
        a.genesisTime,
        a.genesisValidatorsRoot,
        a.slotSeconds,
        a.fuluEpoch,
        a.gloasEpoch,
        a.checkpoint,
        a.forkVersion
    );
    words = bytes.concat(
        words,
        abi.encode(
            a.hasGloasVersion,
            a.hasGloasVersion ? a.gloasVersion : bytes4(0),
            a.hasOsaka,
            a.hasOsaka ? a.osakaTime : 0,
            a.hasAmsterdam,
            a.hasAmsterdam ? a.amsterdamTime : 0
        )
    );
    for (uint256 i; i < L1_BLOB_FORKS; ++i) {
        L1BlobFork memory f = a.blobForks[i];
        words = bytes.concat(
            words,
            abi.encode(
                f.hasTime,
                f.hasTime ? f.time : 0,
                f.hasSchedule,
                f.hasSchedule ? f.max : 0,
                f.hasSchedule ? f.baseFeeUpdateFraction : 0
            )
        );
    }
    return keccak256(words);
}

/// @dev Network configuration the range program replays under, the preimage of `ProofConfig.rollupConfigHash`.
struct RollupConfig {
    /// @dev Metis network instance ID.
    bytes32 instance;
    /// @dev Execution chain ID.
    uint64 chainId;
    /// @dev Execution profile ID of the Genesis manifest.
    bytes32 executionProfile;
    /// @dev Hub upgrade heights, zero for none.
    uint64[2] hubUpgrades;
    /// @dev Execution height of Genesis.
    uint64 executionGenesis;
    /// @dev Whether the network has an Outbox.
    bool hasOutbox;
    /// @dev Initial Outbox domain (`L1Settlement.outboxDomain`). Ignored without an Outbox.
    bytes32 outboxInitial;
    /// @dev Whether a successor Outbox domain is scheduled. Ignored without an Outbox.
    bool hasSuccessor;
    /// @dev Execution height at which the successor takes effect (`outboxActivationE`). Ignored without a successor.
    uint64 successorActivationE;
    /// @dev Successor Outbox domain (`successorOutboxDomain`). Ignored without a successor.
    bytes32 successorDomain;
    /// @dev The L1 authority.
    L1Authority authority;
}

/// @dev Domain tag of `rollupConfigHash`.
bytes32 constant ROLLUP_CONFIG_TAG = keccak256("METIS_ROLLUP_CONFIG_V1");

/// @dev Hash the range program commits for its configuration, and `ProofConfig.rollupConfigHash` pins. Thirteen
///      words; an absent Outbox or successor hashes as zero words. Same as the range program's `RollupConfig::hash`,
///      with shared vectors.
/// @param c Network configuration.
/// @return Rollup configuration hash.
function rollupConfigHash(RollupConfig memory c) pure returns (bytes32) {
    bool successor = c.hasOutbox && c.hasSuccessor;
    return keccak256(
        abi.encode(
            ROLLUP_CONFIG_TAG,
            c.instance,
            c.chainId,
            c.executionProfile,
            c.hubUpgrades[0],
            c.hubUpgrades[1],
            c.executionGenesis,
            c.hasOutbox,
            c.hasOutbox ? c.outboxInitial : bytes32(0),
            successor,
            successor ? c.successorActivationE : 0,
            successor ? c.successorDomain : bytes32(0),
            l1AuthorityHash(c.authority)
        )
    );
}

/// @dev Public values the aggregation program commits: `SettlementPublicValues` with the address of the settlement
///      whose storage it read the Batch publications from, and the rollup configuration hash and child program key
///      commitments of the proof configuration. `L1Settlement` fills these in.
struct SettlementProofValues {
    bytes32 network;
    bytes32 instance;
    address settlement;
    bytes32 profile;
    bytes32 batch;
    bytes32 replay;
    bytes32 historyCheckpointID;
    bytes32 rollupConfigHash;
    bytes32 rangeVkeyCommitment;
    bytes32 daVkeyCommitment;
    bytes32 signatureVkeyCommitment;
    StateAnchor parent;
    StateAnchor post;
}

/// @dev Domain tag of `childProgramsCommitment`.
bytes32 constant ZIREN_CHILD_PROGRAMS_TAG = keccak256("METIS_ZIREN_CHILD_PROGRAMS_V1");
/// @dev Identifies the ABI encoding of `SettlementProofValues` as the journal of the aggregation program.
bytes32 constant ZIREN_JOURNAL_SCHEMA = keccak256("METIS_ZIREN_SETTLEMENT_PROOF_VALUES_V1");

/// @dev Commitment to the programs the aggregation program verifies and the configuration they run under.
/// @param c Proof configuration.
/// @return `keccak256(abi.encode(ZIREN_CHILD_PROGRAMS_TAG, rangeVkeyCommitment, daVkeyCommitment,
///         signatureVkeyCommitment, rollupConfigHash))`.
function childProgramsCommitment(ProofConfig memory c) pure returns (bytes32) {
    return keccak256(
        abi.encode(
            ZIREN_CHILD_PROGRAMS_TAG,
            c.rangeVkeyCommitment,
            c.daVkeyCommitment,
            c.signatureVkeyCommitment,
            c.rollupConfigHash
        )
    );
}

/// @dev What a prover claims in `acceptRange`: the settlement public values `L1Settlement` cannot derive from its
///      own state. The network, instance, profile and parent anchor are the contract's own.
struct SettlementClaim {
    /// @dev IDs of the settled Batches, in height order. The contract commits to them with `batchCommitment`.
    bytes32[] batches;
    /// @dev Replay commitment of the ordered Batches, folded under `REPLAYS_TAG`.
    bytes32 replay;
    /// @dev Registered history checkpoint the proof authenticates Ethereum under.
    bytes32 historyCheckpointID;
    /// @dev Anchor after the last Batch.
    StateAnchor post;
}

/// @dev Domain of the commitment to the Batch IDs of one settlement (`batchCommitment`).
bytes32 constant BATCHES_TAG = keccak256("METIS_BATCHES_V2");
/// @dev Fold tag of the replay commitments of the Batches of one settlement (`chainDigest`).
bytes32 constant REPLAYS_TAG = keccak256("METIS_REPLAYS_V1");

/// @dev Extend the ordered commitment to the replay commitments by the next Batch's value. The first Batch's
///      value is used as-is, so a single-Batch settlement commits to exactly that Batch's value. The Batch IDs
///      are committed with `batchCommitment`, not with this fold.
/// @param tag Fold tag for the committed field.
/// @param previous Commitment to the preceding Batches.
/// @param next Value of the next Batch.
/// @return Commitment to the Batches through `next`.
function chainDigest(bytes32 tag, bytes32 previous, bytes32 next) pure returns (bytes32) {
    return keccak256(abi.encode(tag, previous, next));
}

/// @dev Commit to ordered Batch IDs: the hash of `BATCHES_TAG`, their number and the IDs, each one word. The
///      number and the fixed width make the encoding injective, so two lists commit to the same value only if
///      they are the same list: no value stands for several IDs, and the commitment to one Batch is not its
///      ID. `L1Settlement` rejects an empty list before calling.
/// @param batches Batch IDs in height order, at least one.
/// @return Commitment an Accepted record and the proof's public values carry.
function batchCommitment(bytes32[] calldata batches) pure returns (bytes32) {
    return keccak256(abi.encodePacked(BATCHES_TAG, batches.length, batches));
}

/// @dev Bind an accepted record to the network and settlement instance.
/// @param network Metis network instance ID.
/// @param instance Settlement instance ID.
/// @param r Accepted batch, profile and post-state.
/// @return Accepted record identifier.
function acceptedID(bytes32 network, bytes32 instance, AcceptedRecord memory r) pure returns (bytes32) {
    return keccak256(
        abi.encode(keccak256("METIS_ACCEPTED_V1"), network, instance, r.batchID, r.settlementProfileID, r.postAnchor)
    );
}

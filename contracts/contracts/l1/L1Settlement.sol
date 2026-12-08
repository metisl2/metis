// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Ownable2StepUpgradeable} from "@openzeppelin/contracts-upgradeable/access/Ownable2StepUpgradeable.sol";
import {BatchManifest, batchId, publicationId} from "./BatchManifest.sol";

import {HistoryRegistry} from "./HistoryRegistry.sol";
import {IProofVerifier, IProfiledProofVerifier, verifyProof} from "./IProofVerifier.sol";
import {productionSettlementProfile, settlementInstanceID} from "./SettlementProfile.sol";
import {
    AcceptedRecord,
    StateAnchor,
    SettlementPublicValues,
    Opening,
    verifyOpenings,
    openingHashes,
    acceptedID
} from "./SettlementRange.sol";

/// @notice Official publication and settlement registry for one configured settlement profile.
contract L1Settlement is Ownable2StepUpgradeable {
    uint256 internal constant BLOB_CAPACITY = 4096 * 31;
    uint256 internal constant MAX_BATCH_BYTES = 16 << 20;
    uint32 internal constant CODEC_VERSION = 1;
    uint8 internal constant RAW_REPLAY_MODE = 1;

    /// @dev Consensus and execution commitments for the fresh-genesis profile at H=0 and E=0 with no Outbox.
    struct GenesisAnchor {
        bytes32 consensusBlockID;
        bytes32 consensusStateRoot;
        bytes32 executionBlockHash;
        bytes32 executionStateRoot;
    }

    /// @notice Commitments used until the first range is accepted.
    GenesisAnchor public genesisAnchor;
    /// @notice Consensus height of the latest accepted range endpoint. Zero denotes genesis.
    uint64 public latestAcceptedHeight;
    /// @notice Metis network instance committed to by accepted batches.
    bytes32 public network;
    /// @notice Instance identifier used to scope publications and Accepted records.
    bytes32 public settlementInstance;
    /// @notice Profile governing the settlement statement.
    bytes32 public settlementProfile;

    struct SourceProfileRange {
        uint64 start;
        bytes32 profile;
    }
    /// @notice Genesis-approved source profile schedule, ordered by first consensus height.
    SourceProfileRange[] public sourceProfiles;
    /// @notice Whether an address may register and publish DA blobs.
    mapping(address => bool) public authorizedDAPublishers;
    /// @notice Number of manifest blobs for a registered batch. Zero denotes an unregistered batch.
    mapping(bytes32 => uint32) public batchBlobCount;
    /// @notice Whether the publication identifier was registered from an actual blob transaction.
    mapping(bytes32 => bool) public publications;

    /// @notice Emitted when the owner sets an address's DA publication permission.
    /// @param publisher Address whose DA permission was set.
    /// @param authorized Whether it can publish DA.
    event DAPublisherUpdated(address indexed publisher, bool authorized);
    /// @notice Emitted on initial registration with the canonical ABI-encoded manifest.
    /// @param batchID Identifier of the registered manifest.
    /// @param manifest Canonical ABI-encoded batch descriptor.
    event BatchRegistered(bytes32 indexed batchID, bytes manifest);
    /// @notice Records the blob versioned hashes from an authorized transaction at a declared batch offset.
    /// @param batchID Batch carrying the declared slice.
    /// @param publicationID Identifier committing to the instance, batch, offset and hashes.
    /// @param blobOffset First position of this slice in the batch.
    event DAPublished(bytes32 indexed batchID, bytes32 indexed publicationID, uint32 blobOffset);

    /// @notice The manifest fails the configured batch constraints.
    error InvalidManifest();
    /// @notice Invalid publisher configuration, blob slice or publication coverage.
    error InvalidPublication();
    /// @notice The caller lacks the required publication or proving permission, or a prover address is zero.
    error Unauthorized();

    /// @notice Whether an address may submit a range for acceptance.
    mapping(address => bool) public authorizedProvers;
    mapping(uint64 => AcceptedRecord) private acceptedRecords;
    /// @notice Registry of Ethereum finality checkpoints accepted for range proofs.
    HistoryRegistry public immutable historyRegistry;
    /// @notice Verifier for the range proof and its public values.
    IProofVerifier public immutable rangeVerifier;
    /// @notice Commitment to the fixed external program configuration. Zero selects the development profile.
    bytes32 public immutable settlementProgram;
    /// @notice Initial outbox identity used for present checkpoints. Zero disables present checkpoints.
    bytes32 public immutable outboxDomain;
    /// @notice Successor outbox identity, or zero when no transition is scheduled.
    bytes32 public immutable successorOutboxDomain;
    /// @notice Execution height at which the successor domain takes effect, or zero when unset.
    uint64 public immutable outboxActivationE;

    /// @notice Return the outbox identity selected at a given execution height.
    /// @param executionHeight Metis execution height E.
    /// @return Initial or successor outbox identity at that height.
    function outboxDomainAt(uint64 executionHeight) public view returns (bytes32) {
        return outboxActivationE != 0 && executionHeight >= outboxActivationE ? successorOutboxDomain : outboxDomain;
    }

    /// @notice Emitted when the owner sets an address's proof submission permission.
    /// @param prover Address whose range submission permission was set.
    /// @param authorized Whether it can submit a range.
    event ProverUpdated(address indexed prover, bool authorized);
    /// @notice Records the accepted interval, its batch and Accepted IDs, and both endpoint anchors.
    /// @param start First consensus height in the range.
    /// @param end Last consensus height in the range.
    /// @param accepted Identifier of the new Accepted record.
    /// @param batch Registered batch ID.
    /// @param parent Anchor immediately before the range.
    /// @param post Anchor at the accepted endpoint.
    /// @param publicationIDs Registered publications in batch order.
    event RangeAccepted(
        uint64 start,
        uint64 end,
        bytes32 indexed accepted,
        bytes32 indexed batch,
        StateAnchor parent,
        StateAnchor post,
        bytes32[] publicationIDs
    );
    /// @notice The range, anchor, proof inputs or verifier configuration fail settlement validation.
    error InvalidRange();

    /// @notice Set the implementation's proof dependencies and execution Outbox identity schedule.
    /// @param history Ethereum history registry.
    /// @param verifier Range-proof verifier.
    /// @param outboxDomain_ Initial Outbox identity or zero.
    /// @param successor_ Scheduled successor identity or zero.
    /// @param activationE_ Successor activation execution height or zero.
    /// @param program_ Production program commitment, or zero for development.
    constructor(
        HistoryRegistry history,
        IProofVerifier verifier,
        bytes32 outboxDomain_,
        bytes32 successor_,
        uint64 activationE_,
        bytes32 program_
    ) {
        if (address(history).code.length == 0 || address(verifier).code.length == 0) {
            revert InvalidRange();
        }
        if (
            (successor_ == 0) != (activationE_ == 0)
                || (successor_ != 0 && (outboxDomain_ == 0 || successor_ == outboxDomain_))
        ) revert InvalidRange();
        outboxDomain = outboxDomain_;
        successorOutboxDomain = successor_;
        outboxActivationE = activationE_;
        historyRegistry = history;
        rangeVerifier = verifier;
        settlementProgram = program_;
        _disableInitializers();
    }

    /// @notice Initialize the settlement proxy with its owner, protocol identities and genesis commitments.
    /// @param owner_ Initial business owner.
    /// @param network_ Metis network instance ID.
    /// @param instance_ Settlement instance ID.
    /// @param settlementProfile_ Settlement proof profile ID.
    /// @param profiles Ordered source profile activation heights, starting at H1.
    /// @param anchor Genesis consensus and execution commitments.
    // A malformed entry invalidates the entire profile, manifest or publication range.
    // forge-lint: disable-next-item(require-revert-in-loop)
    function initialize(
        address owner_,
        bytes32 network_,
        bytes32 instance_,
        bytes32 settlementProfile_,
        SourceProfileRange[] calldata profiles,
        GenesisAnchor calldata anchor
    ) external initializer {
        if (
            network_ == 0 || instance_ == 0 || settlementProfile_ == 0 || profiles.length == 0 || profiles[0].start != 1
        ) revert InvalidManifest();
        if (
            anchor.consensusBlockID == 0 || anchor.consensusStateRoot == 0 || anchor.executionBlockHash == 0
                || anchor.executionStateRoot == 0
        ) revert InvalidManifest();
        if (settlementProgram != 0) {
            bytes32 schedule = keccak256(abi.encode(keccak256("METIS_SOURCE_PROFILE_SCHEDULE_V1"), profiles));
            if (
                instance_ != settlementInstanceID(block.chainid, historyRegistry.network(), address(this))
                    || settlementProfile_
                        != productionSettlementProfile(
                            network_, schedule, CODEC_VERSION, RAW_REPLAY_MODE, historyRegistry, settlementProgram
                        ) || IProfiledProofVerifier(address(rangeVerifier)).profileID() != settlementProfile_
            ) revert InvalidRange();
        }
        genesisAnchor = anchor;
        __Ownable_init(owner_);
        network = network_;
        settlementInstance = instance_;
        settlementProfile = settlementProfile_;
        for (uint256 i; i < profiles.length; ++i) {
            if (profiles[i].profile == 0 || (i > 0 && profiles[i].start <= profiles[i - 1].start)) {
                revert InvalidManifest();
            }
            sourceProfiles.push(profiles[i]);
        }
    }

    function matchesSourceRange(BatchManifest calldata m) private view returns (bool) {
        for (uint256 i = sourceProfiles.length; i > 0; --i) {
            SourceProfileRange storage r = sourceProfiles[i - 1];
            if (m.endHeight >= r.start) return m.startHeight >= r.start;
        }
        return false;
    }

    /// @notice Always reverts. Transfer ownership through the two-step process.
    function renounceOwnership() public pure override {
        revert OwnableInvalidOwner(address(0));
    }

    /// @notice As owner, grant or revoke DA publication authority.
    /// @param publisher Nonzero publisher address.
    /// @param authorized Whether publication is permitted.
    function setDAPublisher(address publisher, bool authorized) external onlyOwner {
        if (publisher == address(0)) revert InvalidPublication();
        // The update emits the address and its resulting authorization below.
        // forge-lint: disable-next-line(missing-events-access-control)
        authorizedDAPublishers[publisher] = authorized;
        emit DAPublisherUpdated(publisher, authorized);
    }

    /// @notice Register a batch if necessary and publish a slice from the current blob transaction.
    /// @param manifest Canonical batch descriptor.
    /// @param offset Starting blob position within the batch.
    /// @param count Exact number of blobs in this transaction.
    /// @return id Canonical identifier of the batch.
    // The encoded-length bound limits the manifest to 133 blobs.
    // forge-lint: disable-next-item(unsafe-typecast)
    function publishBatch(BatchManifest calldata manifest, uint32 offset, uint32 count) external returns (bytes32 id) {
        if (!authorizedDAPublishers[msg.sender]) revert Unauthorized();
        id = batchId(manifest);
        uint32 total = batchBlobCount[id];
        if (total == 0) {
            if (
                manifest.networkInstanceId != network || !matchesSourceRange(manifest)
                    || manifest.daCodecVersion != CODEC_VERSION || manifest.replayMode != RAW_REPLAY_MODE
                    || manifest.authListCommitment == 0 || manifest.startHeight == 0
                    || manifest.endHeight < manifest.startHeight || manifest.encodedLength == 0
                    || manifest.encodedLength > MAX_BATCH_BYTES || manifest.blobHashesCommitment == 0
            ) revert InvalidManifest();
            total = uint32(1 + (uint256(manifest.encodedLength) - 1) / BLOB_CAPACITY);
            batchBlobCount[id] = total;
            emit BatchRegistered(id, abi.encode(manifest));
        }
        publishSlice(id, offset, count, total);
    }

    /// @notice Publish a slice for a registered batch using the current blob transaction.
    /// @param id Registered batch identifier.
    /// @param offset Starting blob position within the batch.
    /// @param count Exact number of blobs in this transaction.
    function publishDA(bytes32 id, uint32 offset, uint32 count) external {
        if (!authorizedDAPublishers[msg.sender]) revert Unauthorized();
        publishSlice(id, offset, count, batchBlobCount[id]);
    }

    /// @dev Record the actual blob hashes. Acceptance matches them to the manifest.
    // A missing blob invalidates the entire publication.
    // forge-lint: disable-next-item(require-revert-in-loop)
    function publishSlice(bytes32 id, uint32 offset, uint32 count, uint32 total) private {
        if (count == 0 || uint256(offset) + count > total || blobhash(count) != 0) revert InvalidPublication();
        bytes32[] memory hashes = new bytes32[](count);
        for (uint256 i; i < count; ++i) {
            hashes[i] = blobhash(i);
            if (hashes[i] == 0) revert InvalidPublication();
        }
        bytes32 publication = publicationId(settlementInstance, id, offset, hashes);
        publications[publication] = true;
        emit DAPublished(id, publication, offset);
    }

    /// @notice As owner, grant or revoke range submission authority.
    /// @param prover Nonzero prover address.
    /// @param authorized Whether range submission is permitted.
    function setProver(address prover, bool authorized) external onlyOwner {
        if (prover == address(0)) revert Unauthorized();
        // The update emits the address and its resulting authorization below.
        // forge-lint: disable-next-line(missing-events-access-control)
        authorizedProvers[prover] = authorized;
        emit ProverUpdated(prover, authorized);
    }

    /// @notice Read an existing Accepted record at its nonzero range endpoint.
    /// @param height Consensus height of the accepted endpoint.
    /// @return record Stored batch, profile and post-state anchor.
    /// @return id Network- and instance-bound Accepted identifier.
    function readAcceptedRecord(uint64 height) external view returns (AcceptedRecord memory record, bytes32 id) {
        record = acceptedRecords[height];
        if (height == 0 || record.postAnchor.consensusHeight != height) revert InvalidRange();
        id = acceptedID(network, settlementInstance, record);
    }

    /// @notice Read the latest accepted state anchor, or the configured genesis anchor before acceptance.
    /// @return anchor Current consensus, execution and Outbox commitments.
    function currentAnchor() public view returns (StateAnchor memory anchor) {
        if (latestAcceptedHeight != 0) return acceptedRecords[latestAcceptedHeight].postAnchor;
        GenesisAnchor storage g = genesisAnchor;
        anchor.consensusBlockID = g.consensusBlockID;
        anchor.consensusStateRoot = g.consensusStateRoot;
        anchor.executionBlockHash = g.executionBlockHash;
        anchor.executionStateRoot = g.executionStateRoot;
    }

    /// @notice As an authorized prover, extend the accepted chain by one verified contiguous batch.
    /// @dev Checks exact registered publication coverage, KZG openings, a registered history checkpoint and the
    ///      configured range proof before advancing the anchor.
    /// @param manifest Descriptor of the registered batch.
    /// @param publicationLengths Ordered lengths of the registered publications covering all manifest blobs.
    /// @param openings KZG openings in manifest order.
    /// @param historyCheckpointID Registered history checkpoint committed to by the proof.
    /// @param post Proposed post-state anchor.
    /// @param proof Proof over the canonical public values reconstructed by the settlement contract.
    function acceptRange(
        BatchManifest calldata manifest,
        uint32[] calldata publicationLengths,
        Opening[] calldata openings,
        bytes32 historyCheckpointID,
        StateAnchor calldata post,
        bytes calldata proof
    ) external {
        if (!authorizedProvers[msg.sender]) revert Unauthorized();
        bytes32 id = batchId(manifest);
        uint32 total = batchBlobCount[id];
        if (total == 0 || total != openings.length) revert InvalidRange();
        StateAnchor memory parent = currentAnchor();
        if (
            manifest.startHeight != latestAcceptedHeight + 1 || manifest.parentBlockId != parent.consensusBlockID
                || manifest.endHeight != post.consensusHeight || manifest.lastBlockId != post.consensusBlockID
                || post.executionHeight < parent.executionHeight
                || post.executionHeight - parent.executionHeight > manifest.endHeight - parent.consensusHeight
                || (post.outbox.present
                        ? outboxDomain == 0 || post.outbox.identity != outboxDomainAt(post.executionHeight)
                        : post.outbox.identity != 0 || post.outbox.root != 0 || post.outbox.count != 0)
                || (parent.outbox.present
                    && (!post.outbox.present
                        || (post.outbox.identity == parent.outbox.identity && post.outbox.count < parent.outbox.count)
                        || (post.outbox.identity == parent.outbox.identity
                            && post.outbox.count == parent.outbox.count
                            && post.outbox.root != parent.outbox.root)))
        ) {
            revert InvalidRange();
        }
        if (
            parent.executionHeight == post.executionHeight
                && (parent.executionBlockHash != post.executionBlockHash
                    || parent.executionStateRoot != post.executionStateRoot
                    || keccak256(abi.encode(parent.outbox)) != keccak256(abi.encode(post.outbox)))
        ) revert InvalidRange();
        if (!historyRegistry.registered(historyCheckpointID)) revert InvalidRange();
        bytes32[] memory hashes = openingHashes(openings);
        if (keccak256(abi.encode(hashes)) != manifest.blobHashesCommitment) revert InvalidRange();
        bytes32[] memory publicationIDs = verifyCoverage(id, hashes, publicationLengths);
        SettlementPublicValues memory values = SettlementPublicValues(
            network,
            settlementInstance,
            settlementProfile,
            id,
            manifest.replayCommitment,
            verifyOpenings(hashes, openings),
            historyCheckpointID,
            parent,
            post
        );
        if (!verifyProof(rangeVerifier, abi.encode(values), proof)) revert InvalidRange();
        AcceptedRecord memory record = AcceptedRecord(id, settlementProfile, post);
        acceptedRecords[manifest.endHeight] = record;
        latestAcceptedHeight = manifest.endHeight;
        emit RangeAccepted(
            manifest.startHeight,
            manifest.endHeight,
            acceptedID(network, settlementInstance, record),
            id,
            parent,
            post,
            publicationIDs
        );
    }

    /// @dev Require adjacent registered publication slices to cover every manifest blob exactly once.
    // A malformed entry invalidates the entire profile, manifest or publication range.
    // forge-lint: disable-next-item(require-revert-in-loop)
    function verifyCoverage(bytes32 id, bytes32[] memory hashes, uint32[] calldata publicationLengths)
        private
        view
        returns (bytes32[] memory ids)
    {
        if (publicationLengths.length > hashes.length) revert InvalidPublication();
        ids = new bytes32[](publicationLengths.length);
        uint32 offset = 0;
        for (uint256 i; i < publicationLengths.length; ++i) {
            uint32 count = publicationLengths[i];
            if (count == 0 || uint256(offset) + count > hashes.length) revert InvalidPublication();
            bytes32[] memory slice = new bytes32[](count);
            for (uint256 j; j < count; ++j) {
                slice[j] = hashes[uint256(offset) + j];
            }
            ids[i] = publicationId(settlementInstance, id, offset, slice);
            if (!publications[ids[i]]) revert InvalidPublication();
            offset += count;
        }
        if (offset != hashes.length) revert InvalidPublication();
    }
}

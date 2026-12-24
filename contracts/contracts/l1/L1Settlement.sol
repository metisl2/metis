// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Ownable2StepUpgradeable} from "@openzeppelin/contracts-upgradeable/access/Ownable2StepUpgradeable.sol";
import {ProxyAdmin} from "@openzeppelin/contracts/proxy/transparent/ProxyAdmin.sol";
import {ERC1967Utils} from "@openzeppelin/contracts/proxy/ERC1967/ERC1967Utils.sol";
import {BatchManifest, batchId, unpackCodecAndLength, unpackRange} from "./BatchManifest.sol";

import {
    MAX_BATCH_BLOBS,
    unpackTotalAndGroupIndex,
    BLOBS_PER_GROUP,
    groupLeaf,
    groupProofRoot,
    InvalidBlobRangeProof
} from "./BlobCoverage.sol";
import {HistoryRegistry} from "./HistoryRegistry.sol";
import {IProofVerifier, ISettlementVerifier, verifyProof} from "./IProofVerifier.sol";
import {productionProofConfigHash, settlementInstanceID} from "./SettlementConfig.sol";
import {
    AcceptedRecord,
    StateAnchor,
    SettlementPublicValues,
    SettlementClaim,
    batchCommitment as commitBatches,
    rangePublicationCommitment,
    acceptedID as recordID
} from "./SettlementRange.sol";

/// @notice Official publication and settlement registry with version-specific proof configurations.
contract L1Settlement is Ownable2StepUpgradeable {
    uint256 internal constant BLOB_CAPACITY = 4096 / 4 * 127;
    uint256 internal constant MAX_BATCH_BYTES = MAX_BATCH_BLOBS * BLOB_CAPACITY;
    uint32 internal constant CODEC_VERSION = 1;
    /// @notice Maximum number of BatchIDs in a single proof and receipt.
    uint256 public constant MAX_BATCHES = 64;

    /// @dev Consensus and execution commitments for the fresh-genesis configuration at H=0 and E=0 with no Outbox.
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
    /// @notice Instance identifier bound into public values and Accepted records.
    bytes32 public settlementInstance;

    /// @dev Approval input. Recompute the key from the approved program and rule versions.
    struct ProofApproval {
        IProofVerifier verifier;
        bytes32 configHash;
    }

    /// @dev Single slot. The verifier, two versions and enabled flag start at byte offsets 0, 20, 24, 28.
    struct ProofConfig {
        IProofVerifier verifier;
        uint32 protocolVersion;
        uint32 historyVersion;
        bool enabled;
    }

    /// @notice ProofConfigHash is the sole key. Disabled entries remain reserved permanently.
    mapping(bytes32 proofConfigHash => ProofConfig) public proofConfigs;

    struct ProtocolUpgrade {
        uint64 timestamp;
        uint32 version;
    }
    /// @notice Upgrades ordered by inclusive L2 execution timestamp.
    ProtocolUpgrade[] public upgrades;
    /// @notice Whether an address may register and publish DA blobs.
    mapping(address => bool) public authorizedDAPublishers;
    /// @notice Positions authenticated by successful Blob transactions for the batch.
    mapping(bytes32 => uint256) public publishedBitmap;

    /// @notice Emitted when the owner sets an address's DA publication permission.
    /// @param publisher Address whose DA permission was set.
    /// @param authorized Whether it can publish DA.
    event DAPublisherUpdated(address indexed publisher, bool authorized);
    /// @notice Emitted on initial registration with the canonical ABI-encoded manifest.
    /// @param batchID Identifier of the registered manifest.
    /// @param manifest Canonical ABI-encoded batch descriptor.
    event BatchRegistered(bytes32 indexed batchID, BatchManifest manifest);
    /// @notice Records the authenticated positions covered by the current Blob transaction.
    event DAPublished(bytes32 indexed batchID, uint32 groupIndex);

    /// @notice The manifest fails the configured batch constraints.
    error InvalidManifest();
    /// @notice Invalid publisher configuration, blob slice or publication coverage.
    error InvalidPublication();
    /// @notice The caller lacks the required publication or proving permission, or a prover address is zero.
    error Unauthorized();

    /// @notice Whether an address may submit a range for acceptance.
    mapping(address => bool) public authorizedProvers;
    mapping(uint64 => AcceptedRecord) private acceptedRecords;
    /// @notice Initial version before the first upgrade. Stored after the historical mappings.
    uint32 public initialProtocolVersion;
    /// @notice Inclusive execution-time watermark of the last accepted Manifest, packed in slot 13.
    uint64 public latestAcceptedExecutionTime;
    /// @notice Historical schedule prefix for public word 4. Computed exactly once per version.
    mapping(uint32 version => bytes32) public scheduleCommitments;
    /// @notice Registry of Ethereum finality checkpoints accepted for range proofs.
    HistoryRegistry public immutable historyRegistry;
    /// @notice Only development deployments may use a fixture in place of a bound production program.
    bool public immutable development;
    /// @notice Fixed outbox identity used for present checkpoints. Zero disables present checkpoints.
    bytes32 public immutable outboxDomain;
    /// @notice Emitted when the owner sets an address's proof submission permission.
    /// @param prover Address whose range submission permission was set.
    /// @param authorized Whether it can submit a range.
    event ProverUpdated(address indexed prover, bool authorized);
    /// @notice One record for the entire accepted interval, with ordered BatchIDs for recovery.
    event RangeAccepted(
        bytes32 indexed acceptedID,
        bytes32 indexed batchCommitment,
        uint64 start,
        uint64 end,
        StateAnchor parent,
        StateAnchor post,
        bytes32 proofConfigHash,
        bytes32[] batches
    );
    /// @notice The range, anchor, proof inputs or verifier configuration fail settlement validation.
    error InvalidRange();

    /// @notice A proof route has been approved, independently of a Metis activation time.
    event ProofConfigInstalled(
        uint32 indexed version, uint32 indexed historyVersion, address verifier, bytes32 configHash, bytes32 program
    );
    /// @notice Future submissions under this hash are disabled. Prior records remain valid.
    event ProofConfigDisabled(bytes32 indexed proofConfigHash);
    /// @notice A consecutive protocol version has been scheduled for its inclusive L2 execution time.
    event ProtocolUpgradeAppended(uint32 indexed version, uint64 timestamp);

    modifier onlyUpgradeOwner() {
        if (msg.sender == owner() || msg.sender != ProxyAdmin(ERC1967Utils.getAdmin()).owner()) revert Unauthorized();
        _;
    }

    /// @notice Fix the history and Outbox dependencies and disallow development fixtures on production deployments.
    constructor(HistoryRegistry history, bytes32 outboxDomain_, bool development_) {
        if (address(history).code.length == 0) revert InvalidRange();
        outboxDomain = outboxDomain_;
        historyRegistry = history;
        development = development_;
        _disableInitializers();
    }

    /// @notice Install only the Genesis version. Future plans are separate protected actions.
    function initialize(
        address owner_,
        bytes32 network_,
        bytes32 instance_,
        uint32 initialVersion,
        ProofApproval calldata config,
        bytes32 program,
        GenesisAnchor calldata anchor
    ) external initializer {
        if (network_ == 0 || instance_ == 0 || initialVersion == 0) {
            revert InvalidManifest();
        }
        if (
            anchor.consensusBlockID == 0 || anchor.consensusStateRoot == 0 || anchor.executionBlockHash == 0
                || anchor.executionStateRoot == 0
        ) revert InvalidManifest();
        if (!development && instance_ != settlementInstanceID(block.chainid, historyRegistry.network(), address(this)))
        {
            revert InvalidRange();
        }
        genesisAnchor = anchor;
        __Ownable_init(owner_);
        network = network_;
        settlementInstance = instance_;
        initialProtocolVersion = initialVersion;
        installConfig(initialVersion, historyRegistry.historyVersion(), config, program);
        commitSchedule(initialVersion);
    }

    /// @notice Approve a verifier for one pair without changing either active version.
    /// @dev Approve the necessary combinations before upgrading the Registry or scheduling a
    /// Metis release. Old checkpoints always select the history version stored at registration.
    function approveProofConfig(uint32 version, uint32 historyVersion, ProofApproval calldata config, bytes32 program)
        external
        onlyUpgradeOwner
    {
        installConfig(version, historyVersion, config, program);
    }

    /// @notice Append a strictly future activation for a version with an approved route.
    /// @dev Only the current owner of the transparent proxy's ProxyAdmin can append. The one-second
    /// prebuild horizon is a minimum. Governance must also clear any outstanding signed Opens and
    /// coordinate release, clock skew and finality before an affected round can be opened.
    function appendUpgrade(ProtocolUpgrade calldata entry, bytes32 proofConfigHash) external onlyUpgradeOwner {
        uint256 count = upgrades.length;
        // The protocol measures the prebuild horizon from the current L1 block time.
        // forge-lint: disable-next-item(block-timestamp)
        if (
            uint256(entry.version) != uint256(initialProtocolVersion) + count + 1
                || (count != 0 && entry.timestamp <= upgrades[count - 1].timestamp)
                || entry.timestamp <= block.timestamp + 1 || entry.timestamp <= latestAcceptedExecutionTime
        ) revert InvalidManifest();
        requireRoute(proofConfigHash, entry.version, historyRegistry.historyVersion());
        upgrades.push(entry);
        commitSchedule(entry.version);
        emit ProtocolUpgradeAppended(entry.version, entry.timestamp);
    }

    // Only initialization and consecutive protocol appends change schedule prefixes.
    function commitSchedule(uint32 version) private {
        scheduleCommitments[version] =
            keccak256(abi.encode(keccak256("METIS_SOURCE_PROFILE_SCHEDULE_V1"), initialProtocolVersion, upgrades));
    }

    function installConfig(uint32 version, uint32 historyVersion, ProofApproval calldata config, bytes32 program)
        private
    {
        if (
            version < initialProtocolVersion || historyVersion == 0
                || address(proofConfigs[config.configHash].verifier) != address(0)
                || address(config.verifier).code.length == 0 || config.configHash == 0
                || config.configHash != productionProofConfigHash(version, CODEC_VERSION, historyVersion, program)
        ) revert InvalidRange();
        // Development fixtures have no immutable adapter metadata. They still use the canonical key.
        if (
            !development
                && (program == 0
                    || ISettlementVerifier(address(config.verifier)).proofConfigHash() != config.configHash)
        ) {
            revert InvalidRange();
        }
        proofConfigs[config.configHash] = ProofConfig(config.verifier, version, historyVersion, true);
        emit ProofConfigInstalled(version, historyVersion, address(config.verifier), config.configHash, program);
    }

    /// @notice Irreversibly stop new acceptances under one configuration, preserving all prior records.
    function disableProofConfig(bytes32 proofConfigHash) external onlyUpgradeOwner {
        ProofConfig storage config = proofConfigs[proofConfigHash];
        if (!config.enabled) revert InvalidRange();
        config.enabled = false;
        emit ProofConfigDisabled(proofConfigHash);
    }

    function requireRoute(bytes32 key, uint32 version, uint32 historyVersion) private view returns (IProofVerifier) {
        ProofConfig memory config = proofConfigs[key];
        if (
            !config.enabled || config.protocolVersion != version || historyVersion == 0
                || config.historyVersion != historyVersion
        ) {
            revert InvalidRange();
        }
        return config.verifier;
    }

    /// @notice Number of approved activations after the initial version.
    function upgradeCount() external view returns (uint256) {
        return upgrades.length;
    }

    /// @notice Select the protocol using L2 execution time, independent of Ethereum inclusion time.
    function versionAt(uint64 timestamp) public view returns (uint32) {
        uint256 lo = 0;
        uint256 hi = upgrades.length;
        while (lo < hi) {
            uint256 mid = lo + (hi - lo) / 2;
            if (upgrades[mid].timestamp <= timestamp) lo = mid + 1;
            else hi = mid;
        }
        return lo == 0 ? initialProtocolVersion : upgrades[lo - 1].version;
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

    /// @notice Register and publish, or continue an existing Batch with its full preimage.
    function publishDA(BatchManifest calldata manifest, uint32 groupIndex, bytes32[] calldata proof)
        external
        returns (bytes32 id)
    {
        if (!authorizedDAPublishers[msg.sender]) revert Unauthorized();
        (uint32 codec, uint64 length) = unpackCodecAndLength(manifest.codecAndLength);
        if (length == 0 || length > MAX_BATCH_BYTES) revert InvalidManifest();
        uint256 total = 1 + (uint256(length) - 1) / BLOB_CAPACITY;
        (bytes32 root, uint256 mask) = publication(total, groupIndex, proof);
        if (root != manifest.blobHashesRoot) revert InvalidBlobRangeProof();
        id = batchId(manifest);
        uint256 old = publishedBitmap[id];
        if (old == 0) {
            (uint64 start, uint64 end, uint64 first, uint64 last) = unpackRange(manifest.range);
            if (
                manifest.networkInstanceId != network || codec != CODEC_VERSION || manifest.authListCommitment == 0
                    || root == 0 || start == 0 || end < start || first > last || versionAt(first) != versionAt(last)
            ) revert InvalidManifest();
            emit BatchRegistered(id, manifest);
        }
        recordPublication(id, old, groupIndex, mask);
    }

    /// @notice Continue a registered Batch. Set totalAndGroupIndex to (uint64(total) << 32) | uint64(groupIndex).
    function publishDACompact(bytes32 metadataCommitment, uint64 totalAndGroupIndex, bytes32[] calldata proof)
        external
        returns (bytes32 id)
    {
        if (!authorizedDAPublishers[msg.sender]) revert Unauthorized();
        (uint32 total, uint32 groupIndex) = unpackTotalAndGroupIndex(totalAndGroupIndex);
        (bytes32 root, uint256 mask) = publication(total, groupIndex, proof);
        id = batchId(metadataCommitment, root);
        uint256 old = publishedBitmap[id];
        if (old == 0) revert InvalidPublication();
        recordPublication(id, old, groupIndex, mask);
    }

    function publication(uint256 total, uint32 groupIndex, bytes32[] calldata proof)
        private
        view
        returns (bytes32 root, uint256 mask)
    {
        if (total == 0 || total > MAX_BATCH_BLOBS || groupIndex > (total - 1) / BLOBS_PER_GROUP) {
            revert InvalidPublication();
        }
        uint256 offset = groupIndex * BLOBS_PER_GROUP;
        uint256 count = total - offset;
        if (count > BLOBS_PER_GROUP) count = BLOBS_PER_GROUP;
        bytes32[] memory hashes = new bytes32[](count);
        for (uint256 i; i < count; ++i) {
            hashes[i] = blobhash(i);
            // Every position in the group must be backed by a Blob in this transaction.
            // forge-lint: disable-next-line(require-revert-in-loop)
            if (hashes[i] == 0) revert InvalidPublication();
        }
        if (blobhash(count) != 0) revert InvalidPublication();
        root = groupProofRoot(total, groupIndex, groupLeaf(groupIndex, hashes, 0, count), proof);
        mask = ((uint256(1) << count) - 1) << offset;
    }

    function recordPublication(bytes32 id, uint256 old, uint32 groupIndex, uint256 mask) private {
        uint256 updated = old | mask;
        if (updated != old) publishedBitmap[id] = updated;
        emit DAPublished(id, groupIndex);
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
    /// @return record Stored Batch commitment, configuration hash and post-state anchor.
    /// @return id Network- and instance-bound Accepted identifier.
    function readAcceptedRecord(uint64 height) external view returns (AcceptedRecord memory record, bytes32 id) {
        record = acceptedRecords[height];
        if (height == 0 || record.postAnchor.consensusHeight != height) revert InvalidRange();
        id = recordID(network, settlementInstance, record);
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

    /// @notice Extend the current anchor by a contiguous nonempty list of published Batches.
    /// @dev The proof binds every Manifest, time, height, parent link, replay and canonical Blob to
    /// the same protocol interval. For each authenticated Blob count the Guest expects the full
    /// publication mask. We supply the exact current L1 masks, including any incomplete ones.
    /// @param proofConfigHash An enabled approved program for the two selected rule versions.
    /// @param claim Ordered BatchIDs, packed range, replay commitment, checkpoint and final anchor.
    /// @param proof Proof over the canonical public values reconstructed by the settlement contract.
    function acceptRange(bytes32 proofConfigHash, SettlementClaim calldata claim, bytes calldata proof) external {
        if (!authorizedProvers[msg.sender]) revert Unauthorized();
        (uint64 startHeight, uint64 endHeight, uint64 startTime, uint64 endTime) = unpackRange(claim.range);
        uint256 count = claim.batches.length;
        if (
            count == 0 || count > MAX_BATCHES || startHeight == 0 || startHeight - 1 != latestAcceptedHeight
                || endHeight < startHeight || count > uint256(endHeight) - startHeight + 1
                || startTime < latestAcceptedExecutionTime || endTime < startTime
        ) revert InvalidRange();
        uint32 version = versionAt(startTime);
        if (versionAt(endTime) != version) revert InvalidRange();
        IProofVerifier verifier =
            requireRoute(proofConfigHash, version, historyRegistry.checkpointVersions(claim.historyCheckpointID));
        StateAnchor memory parent = currentAnchor();
        StateAnchor calldata post = claim.post;
        if (
            endHeight != post.consensusHeight || post.consensusBlockID == 0 || post.consensusStateRoot == 0
                || post.executionHeight < parent.executionHeight
                || post.executionHeight - parent.executionHeight > endHeight - parent.consensusHeight
                || (post.outbox.present
                        ? outboxDomain == 0 || post.outbox.identity != outboxDomain
                        || (post.outbox.count == 0 && post.outbox.root != 0)
                        : post.outbox.identity != 0 || post.outbox.root != 0 || post.outbox.count != 0)
                || (parent.outbox.present
                    && (!post.outbox.present
                        || post.outbox.identity != parent.outbox.identity
                        || post.outbox.count < parent.outbox.count
                        || (post.outbox.count == parent.outbox.count && post.outbox.root != parent.outbox.root)))
        ) revert InvalidRange();
        if (
            parent.executionHeight == post.executionHeight
                && (parent.executionBlockHash != post.executionBlockHash
                    || parent.executionStateRoot != post.executionStateRoot
                    || keccak256(abi.encode(parent.outbox)) != keccak256(abi.encode(post.outbox)))
        ) revert InvalidRange();

        uint256[] memory bitmaps = new uint256[](count);
        // A zero mask always means publication is missing. The proof enforces completeness.
        // forge-lint: disable-next-item(require-revert-in-loop)
        for (uint256 i; i < count; ++i) {
            bitmaps[i] = publishedBitmap[claim.batches[i]];
            if (bitmaps[i] == 0) revert InvalidRange();
        }
        bytes32 batches = commitBatches(claim.batches);
        SettlementPublicValues memory values = SettlementPublicValues(
            network,
            settlementInstance,
            proofConfigHash,
            scheduleCommitments[version],
            batches,
            claim.replayCommitment,
            rangePublicationCommitment(claim.range, bitmaps),
            claim.historyCheckpointID,
            parent,
            post
        );
        if (!verifyProof(verifier, abi.encode(values), proof)) revert InvalidRange();
        AcceptedRecord memory record = AcceptedRecord(batches, proofConfigHash, post);
        acceptedRecords[endHeight] = record;
        latestAcceptedHeight = endHeight;
        latestAcceptedExecutionTime = endTime;
        emit RangeAccepted(
            recordID(network, settlementInstance, record),
            batches,
            startHeight,
            endHeight,
            parent,
            post,
            proofConfigHash,
            claim.batches
        );
    }
}

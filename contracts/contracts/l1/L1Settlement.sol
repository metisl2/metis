// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Ownable2StepUpgradeable} from "@openzeppelin/contracts-upgradeable/access/Ownable2StepUpgradeable.sol";
import {ERC1967Utils} from "@openzeppelin/contracts/proxy/ERC1967/ERC1967Utils.sol";
import {IZKMVerifier, IZKMVerifierWithHash} from "@zkm-contracts/IZKMVerifier.sol";
import {BatchManifest, batchId} from "./BatchManifest.sol";

import {authenticateBlobRange} from "./BlobCoverage.sol";
import {HistoryRegistry} from "./HistoryRegistry.sol";
import {
    SettlementProgram,
    productionSettlementProfile,
    settlementInstanceID,
    settlementProgramCommitment
} from "./SettlementProfile.sol";
import {
    AcceptedRecord,
    ProofConfig,
    StateAnchor,
    SettlementProofValues,
    SettlementClaim,
    acceptedID,
    batchCommitment,
    childProgramsCommitment,
    isValidProofConfig,
    GENESIS_PROOF_CONFIG,
    ZIREN_JOURNAL_SCHEMA
} from "./SettlementRange.sol";

/// @notice Official publication and settlement registry for one configured settlement profile.
contract L1Settlement is Ownable2StepUpgradeable {
    uint256 internal constant BLOB_CAPACITY = 4096 * 31;
    uint256 internal constant MAX_BATCH_BYTES = 16 << 20;
    uint32 internal constant CODEC_VERSION = 1;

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
    /// @notice Instance identifier bound into opening challenges and Accepted records.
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
    /// @notice Positions authenticated by successful Blob transactions for the batch.
    /// @dev A settlement proof reads `publishedBitmap[id]` at `keccak256(abi.encode(id, PUBLISHED_BITMAP_SLOT))`
    ///      under an Ethereum state root. An upgrade can move the mapping, but the approved proof program then
    ///      has to read the new slot.
    mapping(bytes32 => uint256) public publishedBitmap;
    /// @notice Storage slot of `publishedBitmap`.
    uint256 public constant PUBLISHED_BITMAP_SLOT = 10;

    /// @notice Emitted when the owner sets an address's DA publication permission.
    /// @param publisher Address whose DA permission was set.
    /// @param authorized Whether it can publish DA.
    event DAPublisherUpdated(address indexed publisher, bool authorized);
    /// @notice Emitted on initial registration with the canonical ABI-encoded manifest.
    /// @param batchID Identifier of the registered manifest.
    /// @param manifest Canonical ABI-encoded batch descriptor.
    event BatchRegistered(bytes32 indexed batchID, bytes manifest);
    /// @notice Records the authenticated positions covered by the current Blob transaction.
    event DAPublished(bytes32 indexed batchID, uint32 offset, uint32 count);

    /// @notice The manifest fails the configured batch constraints.
    error InvalidManifest();
    /// @notice Invalid publisher configuration, blob slice or publication coverage.
    error InvalidPublication();
    /// @notice The caller lacks the required publication or proving permission, or a prover address is zero.
    error Unauthorized();

    /// @notice Whether an address may submit a range for acceptance.
    mapping(address => bool) public authorizedProvers;
    mapping(uint64 => AcceptedRecord) private acceptedRecords;

    /// @dev An approved proof configuration and, once it is being replaced, when it stops.
    struct ApprovedProofConfig {
        ProofConfig config;
        /// @dev L1 timestamp from which submissions under it are rejected. Zero while it has no retirement time.
        uint64 retiresAt;
    }

    /// @dev Proof configurations by name. Approving one selects which aggregation, range, DA and Signature programs
    ///      can authorize a settlement, so only the protected upgrade path writes here (`onlyUpgradeAuthority`): the
    ///      Owner cannot add, change or retire one. They are kept in storage, not in the implementation, because
    ///      Ziren is upgraded more often than the settlement changes and every upgrade gives the programs new
    ///      keys: approving one changes neither the implementation's address or code nor `settlementProfile`. At
    ///      most two are accepted at a time: the current one, and the one it replaced until its retirement time.
    /// @dev Declared after every other state variable, so the slots proofs and Accepted-record verifiers read
    ///      (`latestAcceptedHeight`, `settlementProfile`, `publishedBitmap`, the Accepted records) keep their
    ///      positions.
    mapping(bytes32 => ApprovedProofConfig) private _proofConfigs;
    /// @notice Name of the proof configuration approved last. It has no retirement time unless it is withdrawn.
    bytes32 public currentProofConfig;
    /// @notice Name of the proof configuration the current one replaced, or zero.
    bytes32 public previousProofConfig;

    /// @notice Registry of Ethereum finality checkpoints accepted for range proofs.
    HistoryRegistry public immutable historyRegistry;
    /// @notice Ziren verifier of the range proof.
    address public immutable rangeVerifier;
    /// @notice Commitment to the proof configuration and verifier the settlement is initialized with. Zero selects
    ///         the development profile.
    /// @dev `settlementProfile` commits to it. A configuration approved later changes neither.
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
    /// @notice Records the accepted interval, its batch commitment and Accepted ID, and both endpoint anchors.
    /// @param start First consensus height in the range.
    /// @param end Last consensus height in the range.
    /// @param accepted Identifier of the new Accepted record.
    /// @param batch The single registered Batch ID, or the `chainDigest` of the Batch IDs.
    /// @param parent Anchor immediately before the range.
    /// @param post Anchor at the accepted endpoint.
    event RangeAccepted(
        uint64 start, uint64 end, bytes32 indexed accepted, bytes32 indexed batch, StateAnchor parent, StateAnchor post
    );
    /// @notice Names the Batches of an Accepted record, in height order. Emitted with every `RangeAccepted`.
    /// @dev The record and `RangeAccepted` carry only the commitment to these IDs. A reader takes the IDs from
    ///      here and checks them against that commitment.
    /// @param accepted Identifier of the Accepted record.
    /// @param batches IDs of the settled Batches.
    event BatchesAccepted(bytes32 indexed accepted, bytes32[] batches);
    /// @notice The range, anchor, proof inputs or verifier configuration fail settlement validation.
    error InvalidRange();
    /// @notice Emitted when a proof configuration is approved.
    /// @param configName Name of the configuration.
    /// @param config Program keys and rollup configuration hash approved under the name.
    event ProofConfigApproved(bytes32 indexed configName, ProofConfig config);
    /// @notice Emitted when a proof configuration gets a retirement time.
    /// @param configName Name of the configuration.
    /// @param retiresAt L1 timestamp from which submissions under it are rejected.
    event ProofConfigRetired(bytes32 indexed configName, uint64 retiresAt);
    /// @notice The configuration name is zero or taken, a configuration value is zero, the retirement time is
    ///         zero, or the configuration to retire is neither the current nor the previous one.
    error InvalidProofConfig();

    /// @notice Set the implementation's proof dependencies and execution Outbox identity schedule.
    /// @param history Ethereum history registry.
    /// @param verifier Range-proof verifier.
    /// @param outboxDomain_ Initial Outbox identity or zero.
    /// @param successor_ Scheduled successor identity or zero.
    /// @param activationE_ Successor activation execution height or zero.
    /// @param program_ Production commitment to the genesis proof configuration and the verifier, or zero for
    ///        development.
    // The verifier must have code, so it is not the zero address.
    // forge-lint: disable-next-item(missing-zero-check)
    constructor(
        HistoryRegistry history,
        address verifier,
        bytes32 outboxDomain_,
        bytes32 successor_,
        uint64 activationE_,
        bytes32 program_
    ) {
        if (address(history).code.length == 0 || verifier.code.length == 0) {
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
    /// @param genesisProofConfig Proof configuration approved under `GENESIS_PROOF_CONFIG`. In production
    ///        `settlementProgram` commits to it and to the verifier's key hash.
    // A malformed entry invalidates the entire profile, manifest or publication range.
    // forge-lint: disable-next-item(require-revert-in-loop)
    function initialize(
        address owner_,
        bytes32 network_,
        bytes32 instance_,
        bytes32 settlementProfile_,
        SourceProfileRange[] calldata profiles,
        GenesisAnchor calldata anchor,
        ProofConfig calldata genesisProofConfig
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
                            network_, schedule, CODEC_VERSION, historyRegistry, settlementProgram
                        )
                    || settlementProgram
                        != settlementProgramCommitment(
                            SettlementProgram(
                                genesisProofConfig.aggregationVkey,
                                childProgramsCommitment(genesisProofConfig),
                                IZKMVerifierWithHash(rangeVerifier).VERIFIER_HASH(),
                                ZIREN_JOURNAL_SCHEMA
                            )
                        )
            ) revert InvalidRange();
        }
        genesisAnchor = anchor;
        __Ownable_init(owner_);
        _approveProofConfig(GENESIS_PROOF_CONFIG, genesisProofConfig, 0);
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

    function manifestBlobCount(BatchManifest calldata manifest) private view returns (uint256) {
        if (
            manifest.networkInstanceId != network || manifest.daCodecVersion != CODEC_VERSION
                || manifest.authListCommitment == 0 || manifest.blobHashesRoot == 0 || manifest.startHeight == 0
                || manifest.endHeight < manifest.startHeight || manifest.encodedLength == 0
                || manifest.encodedLength > MAX_BATCH_BYTES || !matchesSourceRange(manifest)
        ) revert InvalidManifest();
        return 1 + (uint256(manifest.encodedLength) - 1) / BLOB_CAPACITY;
    }

    /// @notice Authenticate all Blobs in the current transaction and record their Batch positions.
    function publishDA(BatchManifest calldata manifest, uint32 offset, bytes32[] calldata rangeProof)
        external
        returns (bytes32 id)
    {
        if (!authorizedDAPublishers[msg.sender]) revert Unauthorized();
        uint256 total = manifestBlobCount(manifest);
        if (offset >= total) revert InvalidPublication();
        uint32 count = 0;
        uint256 remaining = total - offset;
        while (count < remaining && blobhash(count) != 0) ++count;
        if (count == 0 || blobhash(count) != 0) revert InvalidPublication();
        authenticateBlobRange(manifest.blobHashesRoot, total, offset, count, rangeProof);
        id = batchId(manifest);
        uint256 old = publishedBitmap[id];
        uint256 updated = old | (((uint256(1) << count) - 1) << offset);
        if (old == 0) emit BatchRegistered(id, abi.encode(manifest));
        if (updated != old) publishedBitmap[id] = updated;
        emit DAPublished(id, offset, count);
    }

    /// @dev The proxy's admin: the ProxyAdmin of a transparent proxy. It calls only through `upgradeAndCall`, so a
    ///      proof configuration is approved or retired by the upgrade owner, with the implementation as argument
    ///      and the call as data. Passing the current implementation leaves it in place.
    modifier onlyUpgradeAuthority() {
        _onlyUpgradeAuthority();
        _;
    }

    function _onlyUpgradeAuthority() private view {
        if (msg.sender != ERC1967Utils.getAdmin()) revert Unauthorized();
    }

    /// @notice On the upgrade path, approve a proof configuration under a new name, for example for a new program
    ///         version. It becomes the current one.
    /// @dev The configuration it replaces stays accepted until `previousRetiresAt`, for proofs in flight. The one
    ///      before that, if it is still accepted, is retired at once, so at most two are accepted at a time. A
    ///      name cannot be approved twice, also not after its retirement. The implementation, `settlementProfile`,
    ///      the published Batches and the Accepted records do not change.
    /// @param configName Nonzero name that was never approved.
    /// @param config Program keys and rollup configuration hash, all nonzero.
    /// @param previousRetiresAt Nonzero L1 timestamp from which submissions under the replaced configuration are
    ///        rejected. A time that has passed retires it at once.
    function approveProofConfig(bytes32 configName, ProofConfig calldata config, uint64 previousRetiresAt)
        external
        onlyUpgradeAuthority
    {
        if (previousRetiresAt == 0) revert InvalidProofConfig();
        _approveProofConfig(configName, config, previousRetiresAt);
    }

    /// @notice On the upgrade path, set the time from which proofs under the current or the previous configuration
    ///         are rejected.
    /// @dev A time that has passed withdraws it at once, for example for a faulty program. The time can be set
    ///      again, earlier or later. An older configuration stays retired.
    /// @param configName Name of the current or the previous configuration.
    /// @param retiresAt Nonzero L1 timestamp from which submissions under it are rejected.
    function retireProofConfig(bytes32 configName, uint64 retiresAt) external onlyUpgradeAuthority {
        if (configName == 0 || (configName != currentProofConfig && configName != previousProofConfig)) {
            revert InvalidProofConfig();
        }
        _retireProofConfig(configName, retiresAt);
    }

    function _retireProofConfig(bytes32 configName, uint64 retiresAt) private {
        if (retiresAt == 0) revert InvalidProofConfig();
        _proofConfigs[configName].retiresAt = retiresAt;
        emit ProofConfigRetired(configName, retiresAt);
    }

    function _approveProofConfig(bytes32 configName, ProofConfig calldata config, uint64 previousRetiresAt) private {
        if (configName == 0 || isValidProofConfig(_proofConfigs[configName].config) || !isValidProofConfig(config)) {
            revert InvalidProofConfig();
        }
        bytes32 replaced = currentProofConfig;
        if (replaced != 0) {
            bytes32 older = previousProofConfig;
            uint64 olderRetiresAt = _proofConfigs[older].retiresAt;
            // Still accepted: the replaced one would be the third. A retirement time is set days ahead, so the
            // seconds a block proposer can shift the timestamp do not matter. The timestamp fits 64 bits.
            // forge-lint: disable-next-line(block-timestamp, unsafe-typecast)
            if (older != 0 && block.timestamp < olderRetiresAt) _retireProofConfig(older, uint64(block.timestamp));
            _retireProofConfig(replaced, previousRetiresAt);
            previousProofConfig = replaced;
        }
        _proofConfigs[configName].config = config;
        currentProofConfig = configName;
        emit ProofConfigApproved(configName, config);
    }

    /// @notice The proof configuration accepted under a name now.
    /// @dev All zero for a name that was never approved, and for a configuration from its retirement time on.
    /// @param configName Name of the configuration.
    /// @return Program keys and rollup configuration hash.
    function proofConfigs(bytes32 configName) external view returns (ProofConfig memory) {
        return _proofConfig(configName);
    }

    /// @notice L1 timestamp from which submissions under a configuration are rejected.
    /// @param configName Name of the configuration.
    /// @return Zero if it has no retirement time or was never approved.
    function proofConfigRetiresAt(bytes32 configName) external view returns (uint64) {
        return _proofConfigs[configName].retiresAt;
    }

    function _proofConfig(bytes32 configName) private view returns (ProofConfig memory c) {
        ApprovedProofConfig storage approved = _proofConfigs[configName];
        // forge-lint: disable-next-line(block-timestamp)
        if (approved.retiresAt == 0 || block.timestamp < approved.retiresAt) c = approved.config;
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

    /// @notice As an authorized prover, extend the accepted chain by one or more verified contiguous Batches.
    /// @dev The prover supplies the claim and names a proof configuration.
    ///
    ///      The claim lists the IDs of the Batches. The contract commits to them (`batchCommitment`), stores the
    ///      commitment in the Accepted record and emits the IDs in `BatchesAccepted`. It requires every listed ID
    ///      to be a registered Batch, so the list is the only one that folds to the commitment.
    ///
    ///      The contract builds the proof's public values from its own state (`proofPublicValues`): its network,
    ///      instance, profile and address, the configuration's rollup configuration hash and child program key
    ///      commitments, and its current anchor as the parent. A proof made for another settlement, parent or
    ///      configuration commits other bytes and is rejected.
    ///
    ///      The contract checks the prover's permission, that the configuration is accepted now, that the history
    ///      checkpoint is registered, and the relation of the two anchors: the heights move forward and the
    ///      Outbox follows the configured identities.
    ///
    ///      The proof checks that the Batches are contiguous from the parent anchor to the post-anchor, each
    ///      Manifest against the source Profile schedule, every Blob against the position-bound root its BatchID
    ///      commits to, and that every position of every Batch is published. It reads `publishedBitmap` in this
    ///      contract's storage, at `PUBLISHED_BITMAP_SLOT`, under the state root of the checkpoint's Ethereum
    ///      block. A bit is never cleared, so what the proof read still holds.
    ///
    ///      The transaction grows by one word for each Batch, and not with their Blobs.
    /// @param configName Name of the proof configuration the proof was made under.
    /// @param claim Batch IDs, replay commitment, history checkpoint and proposed post-anchor.
    /// @param proof Ziren proof of the configuration's aggregation program over `proofPublicValues`.
    function acceptRange(bytes32 configName, SettlementClaim calldata claim, bytes calldata proof) external {
        if (!authorizedProvers[msg.sender]) revert Unauthorized();
        StateAnchor memory parent = currentAnchor();
        StateAnchor calldata post = claim.post;
        if (
            post.consensusHeight <= parent.consensusHeight || post.executionHeight < parent.executionHeight
                || post.executionHeight - parent.executionHeight > post.consensusHeight - parent.consensusHeight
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
        if (!historyRegistry.registered(claim.historyCheckpointID)) revert InvalidRange();
        ProofConfig memory config = _proofConfig(configName);
        if (!isValidProofConfig(config)) revert InvalidRange();
        // An ID of a registered Batch has a nonzero bitmap. A commitment to several IDs has none, so the list
        // cannot name the commitment to some of its Batches in their place and still fold to the same value.
        for (uint256 i = 0; i < claim.batches.length; ++i) {
            if (publishedBitmap[claim.batches[i]] == 0) revert InvalidRange();
        }
        bytes32 batch = _batchCommitment(claim.batches);
        try IZKMVerifier(rangeVerifier)
            .verifyProof(config.aggregationVkey, _proofPublicValues(config, parent, batch, claim), proof) {}
        catch {
            revert InvalidRange();
        }
        AcceptedRecord memory record = AcceptedRecord(batch, settlementProfile, post);
        acceptedRecords[post.consensusHeight] = record;
        latestAcceptedHeight = post.consensusHeight;
        bytes32 accepted = acceptedID(network, settlementInstance, record);
        emit RangeAccepted(parent.consensusHeight + 1, post.consensusHeight, accepted, batch, parent, post);
        emit BatchesAccepted(accepted, claim.batches);
    }

    /// @notice The exact bytes the proof of the next settlement must commit, under a configuration: this
    ///         settlement's network, instance, address and profile, the claim, the configuration's rollup
    ///         configuration hash and child program key commitments, and the current anchor as the parent.
    /// @dev The prover names a configuration but does not supply its values. A proof made under another rollup
    ///      configuration, or by an aggregation program that verified other range, DA or Signature programs,
    ///      commits other bytes and is rejected. Reverts for a name that is not accepted now. The result changes
    ///      with every settlement.
    /// @param configName Name of the proof configuration.
    /// @param claim Batch IDs, replay commitment, history checkpoint and post-anchor, as passed to `acceptRange`.
    /// @return ABI encoding of the `SettlementProofValues`.
    function proofPublicValues(bytes32 configName, SettlementClaim calldata claim)
        external
        view
        returns (bytes memory)
    {
        ProofConfig memory config = _proofConfig(configName);
        if (!isValidProofConfig(config)) revert InvalidRange();
        return _proofPublicValues(config, currentAnchor(), _batchCommitment(claim.batches), claim);
    }

    /// @dev `batchCommitment` of a list that names at least one Batch.
    function _batchCommitment(bytes32[] calldata batches) private pure returns (bytes32) {
        if (batches.length == 0) revert InvalidRange();
        return batchCommitment(batches);
    }

    function _proofPublicValues(
        ProofConfig memory config,
        StateAnchor memory parent,
        bytes32 batch,
        SettlementClaim calldata claim
    ) private view returns (bytes memory) {
        return abi.encode(
            SettlementProofValues({
                network: network,
                instance: settlementInstance,
                settlement: address(this),
                profile: settlementProfile,
                batch: batch,
                replay: claim.replay,
                historyCheckpointID: claim.historyCheckpointID,
                rollupConfigHash: config.rollupConfigHash,
                rangeVkeyCommitment: config.rangeVkeyCommitment,
                daVkeyCommitment: config.daVkeyCommitment,
                signatureVkeyCommitment: config.signatureVkeyCommitment,
                parent: parent,
                post: claim.post
            })
        );
    }
}

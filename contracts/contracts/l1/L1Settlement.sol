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
    ZIREN_JOURNAL_SCHEMA
} from "./SettlementRange.sol";

/// @notice Official publication and settlement registry for one configured settlement profile.
contract L1Settlement is Ownable2StepUpgradeable {
    uint256 internal constant BLOB_CAPACITY = 4096 * 31;
    uint256 internal constant MAX_BATCH_BYTES = 16 << 20;
    uint32 internal constant CODEC_VERSION = 1;
    /// @notice Most Batches one settlement names.
    /// @dev A node reads the Manifests of one settlement in a bounded reply, so a settlement of more could be
    ///      accepted here and not recovered there.
    // TODO: The value is to be confirmed. Adjust it once the node's limits are final.
    uint256 public constant MAX_SETTLED_BATCHES = 64;
    /// @notice Most consensus heights one settlement advances.
    /// @dev The heights a node synchronizes as one range.
    // TODO: The value is to be confirmed. Adjust it once the node's limits are final.
    uint64 public constant MAX_SETTLED_HEIGHTS = 1024;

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

    /// @dev The one proof configuration. It selects which verifier and which aggregation, range, DA and Signature
    ///      programs can authorize a settlement, so only the protected upgrade path writes here
    ///      (`onlyUpgradeAuthority`): the Owner cannot set or withdraw it. It is kept in storage, not in the
    ///      implementation, because Ziren is upgraded more often than the settlement changes, and every upgrade
    ///      gives the programs new keys and can bring a new verifier. Setting it changes neither the
    ///      implementation's address or code nor `settlementProfile`. There is never a second one: a new
    ///      configuration replaces it at once, so a configuration that was replaced or withdrawn cannot become
    ///      accepted again unless the upgrade path sets it again. All zero while withdrawn.
    /// @dev Declared after every other state variable, so the slots proofs and Accepted-record verifiers read
    ///      (`latestAcceptedHeight`, `settlementProfile`, `publishedBitmap`, the Accepted records) keep their
    ///      positions.
    ProofConfig private _proofConfig;

    /// @notice Registry of Ethereum finality checkpoints accepted for range proofs.
    HistoryRegistry public immutable historyRegistry;
    /// @notice Commitment to the proof configuration, with its verifier, the settlement is initialized with. Zero
    ///         selects the development profile.
    /// @dev `settlementProfile` commits to it. A configuration set later changes neither.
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
    /// @notice Records the accepted interval, its Accepted ID, its Batches and both endpoint anchors.
    /// @dev The Accepted record carries only the commitment to the Batch IDs. A reader takes the IDs from here
    ///      and checks them against the commitment.
    /// @param start First consensus height in the range.
    /// @param end Last consensus height in the range.
    /// @param accepted Identifier of the new Accepted record.
    /// @param batchCommitment Commitment to `batches` (`batchCommitment`), as in the Accepted record.
    /// @param batches IDs of the settled Batches, in height order.
    /// @param parent Anchor immediately before the range.
    /// @param post Anchor at the accepted endpoint.
    event RangeAccepted(
        uint64 start,
        uint64 end,
        bytes32 indexed accepted,
        bytes32 indexed batchCommitment,
        bytes32[] batches,
        StateAnchor parent,
        StateAnchor post
    );
    /// @notice The range, anchor, proof inputs or verifier configuration fail settlement validation.
    /// @dev Also whatever the verifier's call fails with, running out of gas included: a settlement sent with too
    ///      little gas for the verification reverts with this error and its proof may be valid.
    error InvalidRange();
    /// @notice Emitted when the proof configuration is set.
    /// @param config Verifier, program keys and rollup configuration hash accepted from now on.
    event ProofConfigSet(ProofConfig config);
    /// @notice Emitted when the proof configuration is withdrawn. No range is accepted until one is set.
    event ProofConfigWithdrawn();
    /// @notice A value of the proof configuration is zero, its verifier has no code, program keys are set while it
    ///         is withdrawn, or the verifier a production settlement is initialized with gives no key hash.
    error InvalidProofConfig();

    /// @notice Set the implementation's proof dependencies and execution Outbox identity schedule.
    /// @param history Ethereum history registry.
    /// @param outboxDomain_ Initial Outbox identity or zero.
    /// @param successor_ Scheduled successor identity or zero.
    /// @param activationE_ Successor activation execution height or zero.
    /// @param program_ Production commitment to the genesis proof configuration and the verifier, or zero for
    ///        development.
    constructor(
        HistoryRegistry history,
        bytes32 outboxDomain_,
        bytes32 successor_,
        uint64 activationE_,
        bytes32 program_
    ) {
        if (address(history).code.length == 0) revert InvalidRange();
        if (
            (successor_ == 0) != (activationE_ == 0)
                || (successor_ != 0 && (outboxDomain_ == 0 || successor_ == outboxDomain_))
        ) revert InvalidRange();
        outboxDomain = outboxDomain_;
        successorOutboxDomain = successor_;
        outboxActivationE = activationE_;
        historyRegistry = history;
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
    /// @param genesisProofConfig Proof configuration the settlement starts with. In production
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
        // Before the production check below calls the verifier: one without code is named as such.
        _setProofConfig(genesisProofConfig);
        if (settlementProgram != 0) {
            bytes32 verifierHash;
            // A contract that is no Ziren verifier is named as such too.
            try IZKMVerifierWithHash(genesisProofConfig.verifier).VERIFIER_HASH() returns (bytes32 hash) {
                verifierHash = hash;
            } catch {
                revert InvalidProofConfig();
            }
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
                                verifierHash,
                                ZIREN_JOURNAL_SCHEMA
                            )
                        )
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
    ///      proof configuration is set or withdrawn by the upgrade owner, with the implementation as argument
    ///      and the call as data. Passing the current implementation leaves it in place.
    modifier onlyUpgradeAuthority() {
        _onlyUpgradeAuthority();
        _;
    }

    function _onlyUpgradeAuthority() private view {
        if (msg.sender != ERC1967Utils.getAdmin()) revert Unauthorized();
    }

    /// @notice On the upgrade path, replace the proof configuration with its rollup configuration hash, for a
    ///         change of the network configuration or after a withdrawal.
    /// @dev The configuration it replaces stops being accepted in the same transaction: a proof in flight under
    ///      it no longer settles and its range is proven again. The implementation, `settlementProfile`, the
    ///      published Batches and the Accepted records do not change. A new program version alone uses
    ///      `setProgramKeys`, which cannot change the hash.
    /// @param config Verifier, program keys and rollup configuration hash, all nonzero. The verifier has code.
    function setProofConfig(ProofConfig calldata config) external onlyUpgradeAuthority {
        _setProofConfig(config);
    }

    /// @notice On the upgrade path, replace the verifier and the program keys for a new Ziren or program version.
    ///         The rollup configuration hash stays.
    /// @dev A new program version replays under the same network configuration, so it does not pass the hash and
    ///      cannot change it by mistake. Rejected while the configuration is withdrawn, when there is no hash to
    ///      keep. In everything else as `setProofConfig`, and it emits `ProofConfigSet` with the hash it kept.
    /// @param verifier Ziren verifier of the range proof, a contract. A new program version alone passes the
    ///        one in place (`rangeVerifier`).
    /// @param aggregationVkey Ziren key of the aggregation program, nonzero.
    /// @param rangeVkeyCommitment Commitment to the range program key, nonzero.
    /// @param daVkeyCommitment Commitment to the DA program key, nonzero.
    /// @param signatureVkeyCommitment Commitment to the Signature program key, nonzero.
    function setProgramKeys(
        address verifier,
        bytes32 aggregationVkey,
        bytes32 rangeVkeyCommitment,
        bytes32 daVkeyCommitment,
        bytes32 signatureVkeyCommitment
    ) external onlyUpgradeAuthority {
        _setProofConfig(
            ProofConfig(
                verifier,
                aggregationVkey,
                rangeVkeyCommitment,
                daVkeyCommitment,
                signatureVkeyCommitment,
                _proofConfig.rollupConfigHash
            )
        );
    }

    /// @notice On the upgrade path, withdraw the proof configuration, for example for a faulty program.
    /// @dev No range is accepted until `setProofConfig` sets one.
    function withdrawProofConfig() external onlyUpgradeAuthority {
        delete _proofConfig;
        emit ProofConfigWithdrawn();
    }

    function _setProofConfig(ProofConfig memory config) private {
        if (!isValidProofConfig(config) || config.verifier.code.length == 0) revert InvalidProofConfig();
        _proofConfig = config;
        emit ProofConfigSet(config);
    }

    /// @notice The proof configuration accepted now.
    /// @return Verifier, program keys and rollup configuration hash. All zero while it is withdrawn.
    function proofConfig() external view returns (ProofConfig memory) {
        return _proofConfig;
    }

    /// @notice Ziren verifier of the range proof: that of the proof configuration.
    /// @return The verifier, or the zero address while the configuration is withdrawn.
    function rangeVerifier() external view returns (address) {
        return _proofConfig.verifier;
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
    /// @dev The prover supplies the claim.
    ///
    ///      The claim lists the IDs of the Batches. The contract commits to them (`batchCommitment`), stores the
    ///      commitment in the Accepted record and emits both in `RangeAccepted`. The commitment binds their
    ///      number and each of them, so the list is the only one with that commitment. The contract also requires
    ///      every listed ID to be a registered Batch.
    ///
    ///      The contract builds the proof's public values from its own state (`proofPublicValues`): its network,
    ///      instance, profile and address, the configuration's rollup configuration hash and child program key
    ///      commitments, and its current anchor as the parent. A proof made for another settlement, parent or
    ///      configuration commits other bytes and is rejected.
    ///
    ///      The contract checks the prover's permission, that a proof configuration is set, that the history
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
    /// @param claim Batch IDs, replay commitment, history checkpoint and proposed post-anchor.
    /// @param proof Ziren proof of the proof configuration's aggregation program over `proofPublicValues`.
    function acceptRange(SettlementClaim calldata claim, bytes calldata proof) external {
        if (!authorizedProvers[msg.sender]) revert Unauthorized();
        StateAnchor memory parent = currentAnchor();
        StateAnchor calldata post = claim.post;
        // The heights move forward, within the limit, and execution by no more than consensus.
        if (
            post.consensusHeight <= parent.consensusHeight
                || post.consensusHeight - parent.consensusHeight > MAX_SETTLED_HEIGHTS
                || post.executionHeight < parent.executionHeight
                || post.executionHeight - parent.executionHeight > post.consensusHeight - parent.consensusHeight
        ) revert InvalidRange();
        // The Outbox is under the identity configured for its height, or absent and empty.
        if (post.outbox.present
                ? outboxDomain == 0 || post.outbox.identity != outboxDomainAt(post.executionHeight)
                : post.outbox.identity != 0 || post.outbox.root != 0 || post.outbox.count != 0) revert InvalidRange();
        // An Outbox stays. Under one identity it does not shrink, and it has another root only if it grew.
        if (
            parent.outbox.present
                && (!post.outbox.present
                    || (post.outbox.identity == parent.outbox.identity && post.outbox.count < parent.outbox.count)
                    || (post.outbox.identity == parent.outbox.identity
                        && post.outbox.count == parent.outbox.count
                        && post.outbox.root != parent.outbox.root))
        ) revert InvalidRange();
        if (
            parent.executionHeight == post.executionHeight
                && (parent.executionBlockHash != post.executionBlockHash
                    || parent.executionStateRoot != post.executionStateRoot
                    || keccak256(abi.encode(parent.outbox)) != keccak256(abi.encode(post.outbox)))
        ) revert InvalidRange();
        if (!historyRegistry.registered(claim.historyCheckpointID)) revert InvalidRange();
        ProofConfig memory config = _proofConfig;
        if (!isValidProofConfig(config)) revert InvalidRange();
        // First, so that the loop below is over a list within `MAX_SETTLED_BATCHES`.
        bytes32 batch = _batchCommitment(claim.batches);
        // An ID of a registered Batch has a nonzero bitmap, so the list names nothing a reader cannot resolve.
        for (uint256 i = 0; i < claim.batches.length; ++i) {
            if (publishedBitmap[claim.batches[i]] == 0) revert InvalidRange();
        }
        try IZKMVerifier(config.verifier)
            .verifyProof(config.aggregationVkey, _proofPublicValues(config, parent, batch, claim), proof) {}
        catch {
            revert InvalidRange();
        }
        AcceptedRecord memory record = AcceptedRecord(batch, settlementProfile, post);
        acceptedRecords[post.consensusHeight] = record;
        latestAcceptedHeight = post.consensusHeight;
        bytes32 accepted = acceptedID(network, settlementInstance, record);
        emit RangeAccepted(
            parent.consensusHeight + 1, post.consensusHeight, accepted, batch, claim.batches, parent, post
        );
    }

    /// @notice The exact bytes the proof of the next settlement must commit: this settlement's network, instance,
    ///         address and profile, the claim, the proof configuration's rollup configuration hash and child
    ///         program key commitments, and the current anchor as the parent.
    /// @dev The prover does not supply the configuration's values. A proof made under another rollup
    ///      configuration, or by an aggregation program that verified other range, DA or Signature programs,
    ///      commits other bytes and is rejected. Reverts while the configuration is withdrawn. The result changes
    ///      with every settlement.
    /// @param claim Batch IDs, replay commitment, history checkpoint and post-anchor, as passed to `acceptRange`.
    /// @return ABI encoding of the `SettlementProofValues`.
    function proofPublicValues(SettlementClaim calldata claim) external view returns (bytes memory) {
        ProofConfig memory config = _proofConfig;
        if (!isValidProofConfig(config)) revert InvalidRange();
        return _proofPublicValues(config, currentAnchor(), _batchCommitment(claim.batches), claim);
    }

    /// @dev `batchCommitment` of a list that names at least one Batch and at most `MAX_SETTLED_BATCHES`.
    function _batchCommitment(bytes32[] calldata batches) private pure returns (bytes32) {
        if (batches.length == 0 || batches.length > MAX_SETTLED_BATCHES) revert InvalidRange();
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

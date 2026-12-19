// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

/// @notice Permissionless Fulu/Gloas finalized checkpoint registration from EIP-4788.
contract HistoryRegistry {
    address internal constant BEACON_ROOTS = 0x000F3df6D732807Ef1319fB7B8bB8522d0Beac02;
    bytes32 internal constant DOMAIN = keccak256("METIS_HISTORY_CHECKPOINT_V1");
    uint256 internal constant FULU_FINALIZED_ROOT = 169;
    uint256 internal constant GLOAS_FINALIZED_ROOT = 735;

    /// @dev Fields of a BeaconBlockHeader in SSZ order.
    struct Header {
        uint64 slot;
        uint64 proposerIndex;
        bytes32 parentRoot;
        bytes32 stateRoot;
        bytes32 bodyRoot;
    }

    /// @notice Ethereum genesis hash bound into checkpoint IDs.
    bytes32 public immutable network;
    /// @notice History registry instance bound into checkpoint IDs.
    bytes32 public immutable instance;
    /// @notice Nonzero version of the reviewed Ethereum history rules in this implementation.
    uint32 public immutable historyVersion;
    /// @notice First epoch using the Gloas BeaconState layout.
    uint64 public immutable gloasEpoch;
    /// @notice Slots per epoch for the configured Beacon preset.
    uint64 public immutable slotsPerEpoch;
    /// @notice Slot 0 retains the rules used at first registration. Zero means unregistered.
    mapping(bytes32 id => uint32) public checkpointVersions;

    /// @notice The configuration or the submitted checkpoint evidence is invalid.
    error InvalidCheckpoint();
    /// @notice Emitted on the first successful registration of a checkpoint.
    /// @param id Registry checkpoint ID.
    /// @param epoch Finalized checkpoint epoch.
    /// @param slot Finalized header slot.
    /// @param blockRoot SSZ root of the finalized header.
    /// @param stateRoot Beacon state root in that header.
    /// @param historyVersion Rules in force at first registration of this checkpoint.
    event CheckpointRegistered(
        bytes32 indexed id, uint64 epoch, uint64 slot, bytes32 blockRoot, bytes32 stateRoot, uint32 historyVersion
    );

    /// @dev The deployment fixes the checkpoint identity parameters and the supported Beacon fork schedule.
    /// @param network_ Ethereum execution genesis hash.
    /// @param instance_ History registry instance ID.
    /// @param gloasEpoch_ First epoch using the Gloas layout.
    /// @param slotsPerEpoch_ Slots per epoch for the minimal or mainnet preset.
    /// @param historyVersion_ Approved version of the rules, including the Beacon preset and fork schedule.
    constructor(
        bytes32 network_,
        bytes32 instance_,
        uint64 gloasEpoch_,
        uint64 slotsPerEpoch_,
        uint32 historyVersion_
    ) {
        if ((slotsPerEpoch_ != 8 && slotsPerEpoch_ != 32) || network_ == 0 || instance_ == 0 || historyVersion_ == 0) {
            revert InvalidCheckpoint();
        }
        network = network_;
        instance = instance_;
        historyVersion = historyVersion_;
        gloasEpoch = gloasEpoch_;
        slotsPerEpoch = slotsPerEpoch_;
    }

    /// @notice Authenticate and register a finalized Beacon checkpoint. Anyone can submit the evidence.
    /// @dev Each submission requires the observed root to be available through EIP-4788 and verifies the SSZ
    ///      branch for the observed slot. Successful repeat submissions return the existing ID.
    /// @param timestamp Execution timestamp used to read the EIP-4788 parent Beacon block root.
    /// @param observed Beacon header whose root matches the EIP-4788 result.
    /// @param epoch Finalized checkpoint epoch in the observed state.
    /// @param finalized Beacon header committed to by that checkpoint.
    /// @param branch SSZ siblings from the finalized block root to the observed state root, starting with the
    ///        checkpoint epoch.
    /// @return id Checkpoint identifier bound to the network, registry instance and rule version.
    // The branch must end at the root at exactly the supplied depth.
    // forge-lint: disable-next-item(require-revert-in-loop)
    function registerFinalizedCheckpoint(
        uint256 timestamp,
        Header calldata observed,
        uint64 epoch,
        Header calldata finalized,
        bytes32[] calldata branch
    ) external returns (bytes32 id) {
        (bool ok, bytes memory data) = BEACON_ROOTS.staticcall(abi.encode(timestamp));
        if (!ok || data.length != 32 || abi.decode(data, (bytes32)) != headerRoot(observed)) {
            revert InvalidCheckpoint();
        }
        uint256 index = observed.slot / slotsPerEpoch >= gloasEpoch ? GLOAS_FINALIZED_ROOT : FULU_FINALIZED_ROOT;
        // The first sibling is the SSZ epoch of Checkpoint(epoch, root).
        if (
            branch.length == 0 || branch[0] != le64(epoch) || epoch > observed.slot / slotsPerEpoch
                || finalized.slot > uint256(epoch) * slotsPerEpoch || finalized.stateRoot == 0
        ) revert InvalidCheckpoint();
        bytes32 blockRoot = headerRoot(finalized);
        bytes32 node = blockRoot;
        for (uint256 i = 0; i < branch.length; ++i) {
            if (index <= 1) revert InvalidCheckpoint();
            node = index & 1 == 1 ? pair(branch[i], node) : pair(node, branch[i]);
            index >>= 1;
        }
        if (index != 1 || node != observed.stateRoot) revert InvalidCheckpoint();
        // Eight static ABI words. Word 8 [224,256) is the immutable HistoryVersion as a
        // zero-padded big-endian uint32. The approved rules for this version fix the
        // Beacon preset and fork schedule. A later implementation preserves all old entries.
        id = keccak256(
            abi.encode(DOMAIN, network, instance, epoch, finalized.slot, blockRoot, finalized.stateRoot, historyVersion)
        );
        if (checkpointVersions[id] == 0) {
            checkpointVersions[id] = historyVersion;
            emit CheckpointRegistered(id, epoch, finalized.slot, blockRoot, finalized.stateRoot, historyVersion);
        }
    }

    /// @notice Compute the SSZ hash-tree-root of a Beacon header.
    /// @param h Header fields.
    /// @return Beacon block root.
    function headerRoot(Header calldata h) public pure returns (bytes32) {
        bytes32 zeroPair = pair(0, 0);
        return pair(
            pair(pair(le64(h.slot), le64(h.proposerIndex)), pair(h.parentRoot, h.stateRoot)),
            pair(pair(h.bodyRoot, 0), zeroPair)
        );
    }

    /// @dev Hash an ordered pair of SSZ nodes.
    function pair(bytes32 left, bytes32 right) private pure returns (bytes32) {
        return sha256(abi.encode(left, right));
    }

    /// @dev Encode an SSZ uint64 as a little-endian chunk padded to 32 bytes.
    function le64(uint64 n) private pure returns (bytes32 result) {
        for (uint256 i = 0; i < 8; ++i) result |= bytes32((uint256(n) >> (8 * i) & 0xff) << (248 - 8 * i));
    }
}

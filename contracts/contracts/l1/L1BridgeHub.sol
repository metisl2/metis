// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;
import {AssetMappingRegistry} from "../shared/bridge/AssetMappingRegistry.sol";
import {AssetDisposition} from "../shared/bridge/AssetDisposition.sol";
import {assetPreparationSlot} from "../shared/bridge/AssetEndpoint.sol";

import {Ownable2StepUpgradeable} from "@openzeppelin/contracts-upgradeable/access/Ownable2StepUpgradeable.sol";
import {GenericOutbox} from "../shared/bridge/GenericOutbox.sol";
import {BridgeCodec as B} from "../shared/bridge/BridgeCodec.sol";
import {EpochIMT} from "../shared/proofs/EpochIMT.sol";
import {DeploymentProof} from "../shared/proofs/DeploymentProof.sol";
import {StateProof} from "../shared/proofs/StateProof.sol";
import {L1Settlement} from "./L1Settlement.sol";
import {AcceptedRecord} from "./SettlementRange.sol";
import {L1BridgeEscrow} from "./L1BridgeEscrow.sol";

import {genericPreparationSlot} from "../shared/bridge/GenericDelivery.sol";

/// @notice Ethereum source for bridge messages and escrow-backed principal sent to Metis.
contract L1BridgeHub is GenericOutbox, Ownable2StepUpgradeable {
    AssetMappingRegistry private immutable assetRegistry;
    /// @notice Ethereum custody contract for source-side principal and ETH service fees.
    L1BridgeEscrow public immutable escrow;
    /// @notice Settlement proxy used to authenticate Metis receiver state.
    L1Settlement public immutable settlement;
    /// @notice Approved Metis Dispatcher account used for receive-preparation proofs.
    address public immutable receiver;
    /// @notice Approved code hash of the Metis receiver.
    bytes32 public receiverCodeHash;
    /// @notice Metis genesis execution height excluded from bootstrap evidence.
    uint64 public immutable genesisExecutionHeight;

    /// @notice Billed gas units for every new asset transfer, independent of the mapping version.
    uint64 public assetServiceGasUnits;

    /// @notice Records the new version and rates of the source fee schedule.
    /// @param sourceDomain Domain selected when the schedule changed.
    /// @param version New fee schedule version.
    /// @param baseFee Base fee in wei.
    /// @param bytePrice Fee in wei per canonical envelope byte.
    /// @param gasPrice Fee in wei per billed service gas unit.
    /// @param assetServiceGasUnits Billed gas units shared by all assets.
    event FeeConfigUpdated(
        bytes32 indexed sourceDomain,
        uint64 indexed version,
        uint256 baseFee,
        uint256 bytePrice,
        uint256 gasPrice,
        uint64 assetServiceGasUnits
    );

    bytes32 private transient feeMessage;
    uint256 private transient feeAmount;
    bool private transient lockingFee;
    /// @notice Records the source domain and Accepted ID that enabled Generic sending.
    /// @param sourceDomain Domain enabled for Generic sending.
    /// @param acceptedID Accepted ID proving receiver preparation.
    event SendEnabled(bytes32 indexed sourceDomain, bytes32 indexed acceptedID);

    /// @dev Bridge dependencies and bootstrap height for the implementation.
    struct Config {
        AssetMappingRegistry registry;
        L1BridgeEscrow escrow;
        L1Settlement settlement;
        address receiver;
        uint64 genesisExecutionHeight;
    }

    /// @notice Bind the implementation to the Ethereum-to-Metis route.
    /// @param descriptor Fixed source domain descriptor.
    /// @param cfg Registry, escrow, settlement, receiver and genesis height.
    constructor(B.SourceDomain memory descriptor, Config memory cfg) GenericOutbox(descriptor) {
        require(
            descriptor.direction == B.Direction.EthereumToMetis && address(cfg.escrow) != address(0)
                && cfg.receiver != address(0) && cfg.settlement.network() == descriptor.targetNetworkInstanceId,
            InvalidSend()
        );
        assetRegistry = cfg.registry;
        escrow = cfg.escrow;
        settlement = cfg.settlement;
        receiver = cfg.receiver;
        genesisExecutionHeight = cfg.genesisExecutionHeight;
        _disableInitializers();
    }

    /// @notice Set the proxy owner, initial fees, Outbox tree capacity and approved receiver code hash.
    /// @param admin Initial business owner.
    /// @param capacity Maximum leaves per Outbox epoch.
    /// @param gasLimit Initial Generic target gas ceiling.
    /// @param dataLimit Initial Generic calldata byte ceiling.
    /// @param base Base ETH fee in wei.
    /// @param perByte ETH fee in wei per canonical envelope byte.
    /// @param perGas ETH fee in wei per billed service gas unit.
    /// @param assetUnits Initial billed gas units for all assets.
    /// @param approvedReceiverCode Expected Metis Dispatcher code hash.
    function initialize(
        address admin,
        uint64 capacity,
        uint64 gasLimit,
        uint64 dataLimit,
        uint256 base,
        uint256 perByte,
        uint256 perGas,
        uint64 assetUnits,
        bytes32 approvedReceiverCode
    ) external initializer {
        require(approvedReceiverCode != 0, InvalidSend());
        receiverCodeHash = approvedReceiverCode;
        __Ownable_init(admin);
        _initializeTree(capacity);
        _setGenericLimits(gasLimit, dataLimit);
        _setFees(base, perByte, perGas, assetUnits);
    }

    /// @notice Always reverts. Transfer ownership through the two-step process.
    function renounceOwnership() public pure override {
        revert OwnableInvalidOwner(address(0));
    }

    /// @notice Update both ceilings for new Generic messages without changing the fee version.
    /// @param gasLimit Maximum gas requested at target entry, strictly positive.
    /// @param dataLimit Maximum target calldata length in bytes, including any selector.
    function setGenericLimits(uint64 gasLimit, uint64 dataLimit) external onlyOwner {
        _setGenericLimits(gasLimit, dataLimit);
    }

    /// @dev Read the common asset weight for a new quote or send.
    function _assetUnits() internal view override returns (uint64) {
        return assetServiceGasUnits;
    }

    /// @notice As owner, update the ETH fee schedule and advance its version.
    /// @param base Base fee in wei.
    /// @param perByte Fee in wei per canonical envelope byte.
    /// @param perGas Fee in wei per billed service gas unit.
    /// @param assetUnits Gas weight shared by all asset transfers, including zero.
    function setFees(uint256 base, uint256 perByte, uint256 perGas, uint64 assetUnits) external onlyOwner {
        _setFees(base, perByte, perGas, assetUnits);
    }

    /// @dev Initialization and later changes each publish one complete fee snapshot.
    function _setFees(uint256 base, uint256 perByte, uint256 perGas, uint64 assetUnits) private {
        _setFee(base, perByte, perGas);
        assetServiceGasUnits = assetUnits;
        emit FeeConfigUpdated(sourceDomain, feeVersion, base, perByte, perGas, assetUnits);
    }

    /// @notice As owner, set whether new messages are paused.
    /// @param paused True to pause sending, false to resume.
    function pauseSending(bool paused) external onlyOwner {
        _setSendingPaused(paused);
    }

    /// @notice As owner, enable Generic sending after proving that the Metis receiver prepared the domain.
    /// @param domain Source domain to enable.
    /// @param height Accepted consensus endpoint used for the proof.
    /// @param accepted Accepted ID at that endpoint.
    /// @param accountProof Metis receiver account proof.
    /// @param preparedProof Proof of the receiver's Generic preparation slot.
    function enableSending(
        bytes32 domain,
        uint64 height,
        bytes32 accepted,
        bytes[] calldata accountProof,
        bytes[] calldata preparedProof
    ) external onlyOwner {
        bytes32 root = remoteReceiverStorageRoot(height, accepted, accountProof);
        (, uint256 ready) = StateProof.storageSlot(root, genericPreparationSlot(domain), preparedProof);
        require(ready == 1, InvalidSend());
        _enableGeneric(domain);
        emit SendEnabled(domain, accepted);
    }

    /// @notice As owner, enable an asset route after proving its matching preparation on Metis.
    /// @param domain Source domain to enable.
    /// @param asset Asset identifier.
    /// @param version Mapping version.
    /// @param height Accepted consensus endpoint used for the proof.
    /// @param accepted Accepted ID at that endpoint.
    /// @param accountProof Metis receiver account proof.
    /// @param preparedProof Proof of the receiver's asset preparation slot.
    function enableAssetSending(
        bytes32 domain,
        bytes32 asset,
        uint32 version,
        uint64 height,
        bytes32 accepted,
        bytes[] calldata accountProof,
        bytes[] calldata preparedProof
    ) external nonReentrant onlyOwner {
        bytes32 root = remoteReceiverStorageRoot(height, accepted, accountProof);
        (, uint256 commitment) =
            StateProof.storageSlot(root, assetPreparationSlot(domain, asset, version), preparedProof);
        _enableAsset(domain, asset, version, bytes32(commitment));
    }

    /// @notice Open the approved Metis receiver account under a post-genesis Accepted anchor.
    /// @param height Accepted consensus endpoint.
    /// @param accepted Expected Accepted ID.
    /// @param accountProof Receiver account opening under the Accepted execution state root.
    /// @return Authenticated receiver storage root.
    function remoteReceiverStorageRoot(uint64 height, bytes32 accepted, bytes[] calldata accountProof)
        public
        view
        returns (bytes32)
    {
        (AcceptedRecord memory record, bytes32 id) = settlement.readAcceptedRecord(height);
        require(id == accepted && record.postAnchor.executionHeight > genesisExecutionHeight, InvalidSend());
        return DeploymentProof.storageRoot(
            DeploymentProof.Deployment(receiver, receiverCodeHash), record.postAnchor.executionStateRoot, accountProof
        );
    }

    /// @notice Read the transient fee context consumed by escrow during a source send.
    /// @return Message ID being charged.
    /// @return Fee amount in wei.
    /// @return Whether a fee lock is in progress.
    function activeFeeLock() external view returns (bytes32, uint256, bool) {
        return (feeMessage, feeAmount, lockingFee);
    }

    /// @dev Bind the fee transfer to the current message for the duration of the escrow call.
    function _collectFee(bytes32 id, uint256 fee) internal override {
        feeMessage = id;
        feeAmount = fee;
        lockingFee = true;
        escrow.lockFee{value: fee}(id);
        delete feeMessage;
        delete feeAmount;
        delete lockingFee;
    }

    /// @dev Return the approved Ethereum asset registry.
    function _registry() internal view override returns (AssetMappingRegistry) {
        return assetRegistry;
    }

    /// @notice As owner, permanently close sending for an asset version at the current Outbox boundary.
    /// @param domain Source domain being closed.
    /// @param asset Asset identifier.
    /// @param version Mapping version being closed.
    /// @param successor Unused by the Ethereum-to-Metis close operation.
    function closeAssetSending(bytes32 domain, bytes32 asset, uint32 version, uint32 successor)
        external
        nonReentrant
        onlyOwner
    {
        _closeAssetSending(domain, asset, version, successor);
    }

    /// @dev Lock ETH or ERC20 principal in escrow according to the route.
    function _takePrincipal(AssetDisposition memory ctx) internal override {
        require(ctx.refundRecipient != address(escrow), InvalidSend());
        if (ctx.token == address(escrow)) escrow.lockETH{value: ctx.amount}(ctx);
        else escrow.lockERC20(ctx);
    }
}

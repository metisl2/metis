// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;
import {LegacyDisposition} from "./LegacyDisposition.sol";
import {AssetMappingRegistry} from "../../shared/bridge/AssetMappingRegistry.sol";
import {AssetDisposition} from "../../shared/bridge/AssetDisposition.sol";
import {assetPreparationSlot} from "../../shared/bridge/AssetEndpoint.sol";
import {L2_ASSET_ADAPTER_REGISTRY} from "../system/SystemAddresses.sol";
import {L2NativeReserve} from "./L2NativeReserve.sol";
import {L2_NATIVE_RESERVE} from "../system/SystemAddresses.sol";
import {BridgedERC20} from "../assets/BridgedERC20.sol";

import {BusinessOwner} from "../../shared/access/BusinessOwner.sol";
import {GenericOutbox} from "../../shared/bridge/GenericOutbox.sol";
import {genericPreparationSlot} from "../../shared/bridge/GenericDelivery.sol";
import {BridgeCodec as B} from "../../shared/bridge/BridgeCodec.sol";
import {EpochIMT} from "../../shared/proofs/EpochIMT.sol";
import {DeploymentProof} from "../../shared/proofs/DeploymentProof.sol";
import {StateProof} from "../../shared/proofs/StateProof.sol";
import {AcceptedStorage} from "../../shared/proofs/AcceptedStorage.sol";
import {AcceptedRecord} from "../../l1/SettlementRange.sol";
import {L1Origin} from "../origin/L1Origin.sol";
import {L1_ORIGIN, L2_OPERATIONS_VAULT} from "../system/SystemAddresses.sol";

/// @notice Metis source for messages sent to Ethereum, with native METIS service fees and an execution checkpoint for
///         settlement.
contract L2Outbox is GenericOutbox, BusinessOwner {
    /// @notice Native service fee paid for one appended source message.
    /// @param messageId Identity committed by MessageAppended.
    /// @param amountWei Amount received by the operations vault, including zero.
    event BridgeFeeCollected(bytes32 indexed messageId, uint256 amountWei);

    /// @notice Records the new version and rates of the source fee schedule.
    /// @param sourceDomain Domain selected when the schedule changed.
    /// @param version New fee schedule version.
    /// @param baseFee Base fee in wei.
    /// @param bytePrice Fee in wei per canonical envelope byte.
    /// @param gasPrice Fee in wei per billed service gas unit.
    event FeeConfigUpdated(
        bytes32 indexed sourceDomain, uint64 indexed version, uint256 baseFee, uint256 bytePrice, uint256 gasPrice
    );

    AcceptedStorage.Route private settlement;
    DeploymentProof.Deployment private receiver;

    /// @notice Metis genesis execution height excluded from bootstrap evidence.
    uint64 public immutable genesisExecutionHeight;
    /// @notice Records the source domain, Accepted ID and L1 origin used to enable Generic sending.
    /// @param sourceDomain Domain enabled for Generic sending.
    /// @param acceptedID Accepted record used for post-genesis bootstrap.
    /// @param originIdentity Applied Ethereum origin authenticating both bootstrap and preparation.
    event SendEnabled(bytes32 indexed sourceDomain, bytes32 indexed acceptedID, bytes32 originIdentity);

    /// @dev Source gas and data limits, tree capacity, genesis execution height and initial fixed fee.
    struct Config {
        uint64 maxTargetGas;
        uint64 maxDataBytes;
        uint64 capacity;
        uint64 genesisE;
        uint256 fixedFee;
    }

    /// @notice Configure the Metis-to-Ethereum route, its historical proof sources.
    /// @param admin Initial business owner.
    /// @param descriptor Fixed source domain descriptor.
    /// @param cfg Source limits, tree capacity, genesis height and fixed fee in wei.
    /// @param route Approved Ethereum settlement deployment and identity.
    /// @param target Approved Ethereum Dispatcher proxy.
    constructor(
        address admin,
        B.SourceDomain memory descriptor,
        Config memory cfg,
        AcceptedStorage.Route memory route,
        DeploymentProof.Deployment memory target
    ) GenericOutbox(descriptor) BusinessOwner(admin) {
        require(
            descriptor.direction == B.Direction.MetisToEthereum && route.network == descriptor.sourceNetworkInstanceId
                && route.instance != 0 && route.deployment.account != address(0) && route.deployment.codeHash != 0
                && target.account != address(0) && target.codeHash != 0,
            InvalidSend()
        );
        settlement = route;
        receiver = target;
        genesisExecutionHeight = cfg.genesisE;
        _initializeTree(cfg.capacity);
        _setGenericLimits(cfg.maxTargetGas, cfg.maxDataBytes);
        _setFixedFee(cfg.fixedFee);
    }

    /// @dev Proof of the receiver deployment and its Generic or asset preparation slot.
    struct ReceiveProof {
        bytes[] account;
        bytes[] prepared;
    }

    /// @dev Bind post-genesis settlement and the receiver deployment to the same applied L1 origin.
    function _receiverStorageRoot(
        bytes32 originIdentity,
        bytes32 id,
        AcceptedRecord calldata record,
        AcceptedStorage.Proof calldata bootstrap,
        bytes[] calldata account
    ) private view returns (bytes32) {
        require(record.postAnchor.executionHeight > genesisExecutionHeight, InvalidSend());
        bytes32 stateRoot = L1Origin(L1_ORIGIN).getStateRoot(originIdentity);
        AcceptedStorage.verify(stateRoot, settlement, record, id, bootstrap);
        return DeploymentProof.storageRoot(receiver, stateRoot, account);
    }

    /// @notice As owner, enable Generic sending using proven Ethereum receive preparation and post-genesis settlement.
    /// @param domain Source domain to enable.
    /// @param originIdentity Retained L1 origin used for both proofs.
    /// @param id Expected Accepted ID.
    /// @param record Claimed post-genesis Accepted record.
    /// @param bootstrap Historical settlement deployment and Accepted record proofs.
    /// @param proof Historical receiver deployment and Generic preparation proofs.
    function enableSending(
        bytes32 domain,
        bytes32 originIdentity,
        bytes32 id,
        AcceptedRecord calldata record,
        AcceptedStorage.Proof calldata bootstrap,
        ReceiveProof calldata proof
    ) external onlyOwner {
        bytes32 storageRoot = _receiverStorageRoot(originIdentity, id, record, bootstrap, proof.account);
        (, uint256 ready) = StateProof.storageSlot(storageRoot, genericPreparationSlot(domain), proof.prepared);
        require(ready == 1, InvalidSend());
        _enableGeneric(domain);
        emit SendEnabled(domain, id, originIdentity);
    }

    /// @notice As owner, enable an asset route using its proven Ethereum preparation and post-genesis settlement.
    /// @param domain Source domain to enable.
    /// @param asset Asset identifier.
    /// @param version Mapping version.
    /// @param originIdentity Retained L1 origin used for both proofs.
    /// @param id Expected Accepted ID.
    /// @param record Claimed post-genesis Accepted record.
    /// @param bootstrap Historical settlement deployment and Accepted record proofs.
    /// @param proof Historical receiver deployment and asset preparation proofs.
    function enableAssetSending(
        bytes32 domain,
        bytes32 asset,
        uint32 version,
        bytes32 originIdentity,
        bytes32 id,
        AcceptedRecord calldata record,
        AcceptedStorage.Proof calldata bootstrap,
        ReceiveProof calldata proof
    ) external nonReentrant onlyOwner {
        bytes32 storageRoot = _receiverStorageRoot(originIdentity, id, record, bootstrap, proof.account);
        (, uint256 commitment) =
            StateProof.storageSlot(storageRoot, assetPreparationSlot(domain, asset, version), proof.prepared);
        _enableAsset(domain, asset, version, bytes32(commitment));
    }

    /// @notice Update both ceilings for new Generic messages without changing the fee version.
    /// @param gasLimit Maximum gas requested at target entry, strictly positive.
    /// @param dataLimit Maximum target calldata length in bytes, including any selector.
    function setGenericLimits(uint64 gasLimit, uint64 dataLimit) external onlyOwner {
        _setGenericLimits(gasLimit, dataLimit);
    }

    /// @dev Metis charges only the fixed native fee.
    function _assetUnits() internal pure override returns (uint64) {
        return 0;
    }

    /// @notice As owner, set the fixed service fee and advance its version.
    /// @param fee Fixed fee in native METIS wei.
    function setFixedFee(uint256 fee) external onlyOwner {
        _setFixedFee(fee);
    }

    /// @dev Preserve the Metis fixed fee and its event independently of the Ethereum schedule.
    function _setFixedFee(uint256 fee) private {
        _setFee(fee, 0, 0);
        emit FeeConfigUpdated(sourceDomain, feeVersion, fee, 0, 0);
    }

    /// @notice As owner, set whether new messages are paused.
    /// @param paused True to pause sending, false to resume.
    function pauseSending(bool paused) external onlyOwner {
        _setSendingPaused(paused);
    }

    /// @notice Read the current domain's settlement commitment for EndBlock.
    /// @dev All zeros denote Disabled. A Generic or asset send path must have been enabled for the selected domain.
    /// @return identity Active source domain, or zero when disabled.
    /// @return root Current epoch root.
    /// @return count Total leaves across epochs for the selected domain.
    function executionCheckpoint() external view returns (bytes32 identity, bytes32 root, uint64 count) {
        bytes32 domain = sourceDomain;
        if (enabled[domain] || hasEnabledAsset[domain]) {
            EpochIMT.Tree storage tree = EpochIMT.treeAt(domain);
            return (domain, tree.root, tree.globalCount);
        }
        return (0, 0, 0);
    }

    /// @dev Pay the service fee into the operations vault.
    function _collectFee(bytes32 messageId, uint256 fee) internal override {
        // The destination is a fixed system contract.
        // forge-lint: disable-next-line(arbitrary-send-eth)
        (bool paid,) = L2_OPERATIONS_VAULT.call{value: fee}("");
        require(paid, InvalidSend());
        // The fixed vault receive function performs no external calls.
        // forge-lint: disable-next-line(reentrancy-events)
        emit BridgeFeeCollected(messageId, fee);
    }

    /// @notice Open the approved Ethereum Dispatcher proxy under an applied L1 origin.
    /// @param origin Retained L1 origin identity.
    /// @param proof Receiver proxy account proof.
    /// @return Authenticated receiver storage root.
    function remoteReceiverStorageRoot(bytes32 origin, bytes[] calldata proof) external view returns (bytes32) {
        return DeploymentProof.storageRoot(receiver, L1Origin(L1_ORIGIN).getStateRoot(origin), proof);
    }

    /// @dev Return the fixed Metis asset registry.
    function _registry() internal pure override returns (AssetMappingRegistry) {
        return AssetMappingRegistry(L2_ASSET_ADAPTER_REGISTRY);
    }

    /// @notice As owner, permanently close sending for an asset version at the current Outbox boundary.
    /// @param domain Source domain being closed.
    /// @param asset Asset identifier.
    /// @param version Mapping version being closed.
    /// @param successor Enabled replacement mapping version on the active domain.
    function closeAssetSending(bytes32 domain, bytes32 asset, uint32 version, uint32 successor)
        external
        nonReentrant
        onlyOwner
    {
        _closeAssetSending(domain, asset, version, successor);
    }

    /// @dev Lock native METIS in reserve or burn the bridged representation according to the route.
    function _takePrincipal(AssetDisposition memory ctx) internal virtual override {
        // The destination is a fixed system contract.
        // forge-lint: disable-next-line(arbitrary-send-eth)
        if (ctx.token == L2_NATIVE_RESERVE) L2NativeReserve(L2_NATIVE_RESERVE).lockNative{value: ctx.amount}(ctx);
        else BridgedERC20(ctx.token).burnBridgeAsset(ctx);
    }
}

/// @notice Migration profile endpoint for accepted historical token mappings.
contract LegacyL2Outbox is L2Outbox, LegacyDisposition {
    constructor(
        address admin,
        B.SourceDomain memory descriptor,
        Config memory cfg,
        AcceptedStorage.Route memory route,
        DeploymentProof.Deployment memory target
    ) L2Outbox(admin, descriptor, cfg, route, target) {}

    function _takePrincipal(AssetDisposition memory ctx) internal override {
        if (!_beginLegacy(ctx, activeAssetDisposition)) {
            super._takePrincipal(ctx);
            return;
        }
        _collectLegacyBurn(ctx);
    }
}

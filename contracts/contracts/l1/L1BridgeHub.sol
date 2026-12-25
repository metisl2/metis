// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {
    IL1Outbox,
    IRegistry,
    SourceDomain,
    Direction,
    AssetTransfer,
    AssetKind,
    SendStatus,
    StateOpening
} from "../shared/bridge/Bridge.sol";
import {Principal} from "../shared/bridge/Principal.sol";
import {GenericOutbox} from "../shared/bridge/GenericOutbox.sol";
import {OutboxStorage, IAcceptedRecords} from "../shared/proofs/OutboxStorage.sol";
import {DeploymentProof} from "../shared/proofs/DeploymentProof.sol";
import {L2_BRIDGE_DISPATCHER} from "../l2/system/SystemAddresses.sol";
import {AcceptedRecord} from "./SettlementRange.sol";

contract L1BridgeHub is GenericOutbox, IL1Outbox {
    struct Config {
        IRegistry registry;
        address escrow;
        IAcceptedRecords settlement;
        address dispatcher;
        address vault;
        uint64 genesisExecutionHeight;
    }
    IAcceptedRecords public immutable settlement;
    uint64 public immutable genesisExecutionHeight;
    address public constant receiver = L2_BRIDGE_DISPATCHER;
    bytes32 public receiverCodeHash;
    uint256 public baseFee;
    uint256 public bytePrice;
    uint256 public gasPrice;
    uint256 public assetFee;

    constructor(SourceDomain memory d, Config memory cfg)
        GenericOutbox(address(0), d, cfg.registry, cfg.escrow, cfg.vault, cfg.dispatcher)
    {
        require(
            d.direction == Direction.EthereumToMetis && cfg.settlement.network() == d.targetNetworkInstanceId,
            InvalidSend()
        );
        settlement = cfg.settlement;
        genesisExecutionHeight = cfg.genesisExecutionHeight;
    }

    function initialize(
        address admin,
        uint64 capacity,
        uint64 gasLimit,
        uint64 byteLimit,
        uint256 base,
        uint256 perByte,
        uint256 perGas,
        uint256 asset,
        bytes32 approvedReceiverCode
    ) external initializer {
        require(approvedReceiverCode != 0, InvalidSend());
        receiverCodeHash = approvedReceiverCode;
        _initializeOwner(admin);
        _init(capacity, gasLimit, byteLimit);
        _setFees(base, perByte, perGas, asset);
    }

    function setFees(uint256 base, uint256 perByte, uint256 perGas, uint256 asset) external onlyOwner {
        _setFees(base, perByte, perGas, asset);
    }

    function _setFees(uint256 base, uint256 perByte, uint256 perGas, uint256 asset) private {
        baseFee = base;
        bytePrice = perByte;
        gasPrice = perGas;
        assetFee = asset;
        emit FeesChanged(++feeVersion, base, perByte, perGas, asset);
    }

    function _genericFee(uint64 gasLimit, uint256 bytesLength) internal view override returns (uint256) {
        return baseFee + bytePrice * bytesLength + gasPrice * gasLimit;
    }

    function _assetFee() internal view override returns (uint256) {
        return assetFee;
    }

    function _read(uint64 height, bytes32 id, bytes32 slot, StateOpening calldata p, bool enabling)
        private
        view
        returns (uint256)
    {
        AcceptedRecord memory record = OutboxStorage.accepted(settlement, height, id);
        if (enabling) require(record.postAnchor.executionHeight > genesisExecutionHeight, InvalidRoute());
        return OutboxStorage.read(
            DeploymentProof.Deployment(receiver, receiverCodeHash), record.postAnchor.executionStateRoot, slot, p
        );
    }

    // The owner check only reads state and runs before entering the guard.
    // forge-lint: disable-next-line(non-reentrant-not-first)
    function enableGenericSending(uint64 h, bytes32 id, StateOpening calldata p) external onlyOwner nonReentrant {
        _enableGeneric(_read(h, id, OutboxStorage.genericSlot(sourceDomain), p, true));
    }

    function enableAssetSending(bytes32 c, uint64 h, bytes32 id, StateOpening calldata p)
        external
        onlyOwner
        // forge-lint: disable-next-line(non-reentrant-not-first)
        nonReentrant
    {
        _enableAsset(c, _read(h, id, OutboxStorage.routeSlot(sourceDomain, c), p, true));
    }

    // forge-lint: disable-next-line(non-reentrant-not-first)
    function closeAssetSending(bytes32 c, bytes32 successor) external onlyOwner nonReentrant {
        Principal.Asset memory asset = Principal.resolve(registry, c, true);
        if (asset.kind == AssetKind.Legacy) {
            // The registry fixes one underlying, kind and precision for this exact token.
            require(
                c != successor && sendRoute[sourceDomain][successor].status == SendStatus.Enabled
                    && Principal.resolve(registry, successor, true).representation == asset.representation,
                InvalidRoute()
            );
        } else {
            require(successor == 0, InvalidRoute());
        }
        _close(c);
    }

    function consumeRefund(
        uint64 nonce,
        address sender,
        AssetTransfer calldata t,
        uint64 h,
        bytes32 acceptedID,
        StateOpening calldata p
    ) external nonReentrant returns (bytes32 id) {
        id = _refundable(nonce, sender, t);
        _consume(id, nonce, t.mappingCommitment, _read(h, acceptedID, OutboxStorage.resultSlot(id), p, false));
    }
}

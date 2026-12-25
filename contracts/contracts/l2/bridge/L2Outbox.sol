// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {
    IL2Outbox,
    IRegistry,
    SourceDomain,
    Direction,
    AssetTransfer,
    StateOpening,
    StateOpenings,
    SendStatus,
    BootstrapStage,
    Bootstrap
} from "../../shared/bridge/Bridge.sol";
import {GenericOutbox} from "../../shared/bridge/GenericOutbox.sol";
import {Principal} from "../../shared/bridge/Principal.sol";
import {OutboxStorage} from "../../shared/proofs/OutboxStorage.sol";
import {EpochIMT} from "../../shared/proofs/EpochIMT.sol";
import {DeploymentProof} from "../../shared/proofs/DeploymentProof.sol";
import {AcceptedStorage} from "../../shared/proofs/AcceptedStorage.sol";
import {AcceptedRecord} from "../../l1/SettlementRange.sol";
import {L1Origin} from "../origin/L1Origin.sol";
import {
    L1_ORIGIN,
    L2_OPERATIONS_VAULT,
    L2_ASSET_MAPPING_REGISTRY,
    L2_BRIDGE_DISPATCHER
} from "../system/SystemAddresses.sol";

contract L2Outbox is GenericOutbox, IL2Outbox {
    struct Config {
        uint64 maxTargetGas;
        uint64 maxDataBytes;
        uint64 capacity;
        uint64 genesisE;
        uint256 fixedFee;
    }
    AcceptedStorage.Route private settlement;
    DeploymentProof.Deployment private receiver;
    Bootstrap public bootstrap;
    uint256 public fixedFee;
    uint64 public immutable genesisExecutionHeight;
    bytes32 private immutable ethereumNetwork;

    constructor(
        address admin,
        SourceDomain memory d,
        Config memory cfg,
        AcceptedStorage.Route memory route,
        DeploymentProof.Deployment memory target,
        address l1Escrow
    )
        GenericOutbox(
            admin, d, IRegistry(L2_ASSET_MAPPING_REGISTRY), l1Escrow, L2_OPERATIONS_VAULT, L2_BRIDGE_DISPATCHER
        )
    {
        require(
            admin != address(0) && d.direction == Direction.MetisToEthereum
                && route.network == d.sourceNetworkInstanceId && route.instance != 0
                && route.deployment.account != address(0) && route.deployment.codeHash != 0
                && target.account != address(0) && target.codeHash != 0,
            InvalidSend()
        );
        settlement = route;
        receiver = target;
        ethereumNetwork = d.targetNetworkInstanceId;
        genesisExecutionHeight = cfg.genesisE;
        _init(cfg.capacity, cfg.maxTargetGas, cfg.maxDataBytes);
        _setFees(cfg.fixedFee);
    }

    function _genericFee(uint64, uint256) internal view override returns (uint256) {
        return fixedFee;
    }

    function _assetFee() internal view override returns (uint256) {
        return fixedFee;
    }

    function setFees(uint256 fee) external onlyOwner {
        _setFees(fee);
    }

    function _setFees(uint256 fee) private {
        fixedFee = fee;
        emit FeesChanged(++feeVersion, fee);
    }

    function _origin(bytes32 id) private view returns (L1Origin.Origin memory o) {
        o = L1Origin(L1_ORIGIN).getOrigin(id);
        require(o.ethereumNetworkIdentity == ethereumNetwork, InvalidRoute());
    }

    function proveBootstrap(
        bytes32 originID,
        bytes32 acceptedID,
        AcceptedRecord calldata record,
        StateOpenings calldata p
    ) external nonReentrant {
        require(
            bootstrap.stage == BootstrapStage.Unverified && record.postAnchor.executionHeight > genesisExecutionHeight,
            InvalidRoute()
        );
        L1Origin.Origin memory o = _origin(originID);
        AcceptedStorage.verify(o.stateRoot, settlement, record, acceptedID, p);
        bootstrap = Bootstrap(o.blockNumber, BootstrapStage.Verified);
        emit BootstrapVerified(originID, acceptedID, o.blockNumber);
    }

    function _prepared(bytes32 originID, bytes32 slot, StateOpening calldata p) private returns (uint256 word) {
        L1Origin.Origin memory o = _origin(originID);
        require(
            bootstrap.stage != BootstrapStage.Unverified && o.blockNumber >= bootstrap.l1BlockNumber, InvalidRoute()
        );
        word = OutboxStorage.read(receiver, o.stateRoot, slot, p);
        if (bootstrap.stage == BootstrapStage.Verified) bootstrap.stage = BootstrapStage.SendEnabledOnce;
    }

    // The owner check only reads state and runs before entering the guard.
    // forge-lint: disable-next-line(non-reentrant-not-first)
    function enableGenericSending(bytes32 originID, StateOpening calldata p) external onlyOwner nonReentrant {
        _enableGeneric(_prepared(originID, OutboxStorage.genericSlot(sourceDomain), p));
    }

    // forge-lint: disable-next-line(non-reentrant-not-first)
    function enableAssetSending(bytes32 c, bytes32 originID, StateOpening calldata p) external onlyOwner nonReentrant {
        _enableAsset(c, _prepared(originID, OutboxStorage.routeSlot(sourceDomain, c), p));
    }

    // forge-lint: disable-next-line(non-reentrant-not-first)
    function closeAssetSending(bytes32 c, bytes32 successor) external onlyOwner nonReentrant {
        require(
            c != successor && sendRoute[sourceDomain][successor].status == SendStatus.Enabled
                && Principal.equivalent(registry, c, false, successor),
            InvalidRoute()
        );
        _close(c);
    }

    function consumeRefund(
        uint64 nonce,
        address sender,
        AssetTransfer calldata t,
        bytes32 originID,
        StateOpening calldata p
    ) external nonReentrant returns (bytes32 id) {
        id = _refundable(nonce, sender, t);
        uint256 word = OutboxStorage.read(receiver, _origin(originID).stateRoot, OutboxStorage.resultSlot(id), p);
        _consume(id, nonce, t.mappingCommitment, word);
    }

    function executionCheckpoint() external view returns (bytes32, bytes32, uint64) {
        if (bootstrap.stage != BootstrapStage.SendEnabledOnce) return (0, 0, 0);
        EpochIMT.Tree storage tree = trees[sourceDomain];
        return (sourceDomain, EpochIMT.root(tree), tree.globalCount);
    }
}

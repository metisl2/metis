// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {
    IL2Dispatcher,
    IL2Outbox,
    IRegistry,
    IGenericCallerFactory,
    AssetTransfer,
    SourceDomain,
    Direction,
    StateOpening,
    SendStatus,
    BootstrapStage
} from "../../shared/bridge/Bridge.sol";
import {GenericDelivery} from "../../shared/bridge/GenericDelivery.sol";
import {Principal} from "../../shared/bridge/Principal.sol";
import {DeploymentProof} from "../../shared/proofs/DeploymentProof.sol";
import {OutboxStorage} from "../../shared/proofs/OutboxStorage.sol";
import {L1Origin} from "../origin/L1Origin.sol";
import {L1_ORIGIN, L2_OUTBOX, L2_CALLER_FACTORY, L2_ASSET_MAPPING_REGISTRY} from "../system/SystemAddresses.sol";

interface ILocalOutbox is IL2Outbox {
    function sourceDomain() external view returns (bytes32);
}

contract L2BridgeDispatcher is GenericDelivery, IL2Dispatcher {
    ILocalOutbox private constant LOCAL = ILocalOutbox(L2_OUTBOX);
    DeploymentProof.Deployment private sourceHub;
    bytes32 private immutable ethereumNetwork;

    constructor(
        address admin,
        SourceDomain memory source,
        DeploymentProof.Deployment memory h,
        uint64 capacity,
        address l1Escrow
    )
        GenericDelivery(
            admin,
            source,
            capacity,
            IGenericCallerFactory(L2_CALLER_FACTORY),
            IRegistry(L2_ASSET_MAPPING_REGISTRY),
            l1Escrow
        )
    {
        require(
            admin != address(0) && source.direction == Direction.EthereumToMetis && h.account != address(0)
                && h.codeHash != 0,
            InvalidDelivery()
        );
        sourceHub = h;
        ethereumNetwork = source.sourceNetworkInstanceId;
    }

    function hub() external view returns (address) {
        return sourceHub.account;
    }

    function hubCodeHash() external view returns (bytes32) {
        return sourceHub.codeHash;
    }

    // Only the bootstrap stage controls activation.
    function _started() private view {
        // forge-lint: disable-next-line(unused-return)
        (, BootstrapStage stage) = LOCAL.bootstrap();
        require(stage != BootstrapStage.Unverified, InvalidRoute());
    }

    // The owner check only reads state and runs before entering the guard.
    // forge-lint: disable-next-line(non-reentrant-not-first)
    function prepareGenericReceiving() external onlyOwner nonReentrant {
        _started();
        _prepareGeneric();
    }

    // The owner check is read-only. Only the withdrawal status matters here.
    // forge-lint: disable-next-line(non-reentrant-not-first)
    function prepareAssetReceiving(bytes32 c, bytes32 withdrawal) external onlyOwner nonReentrant {
        _started();
        // forge-lint: disable-next-line(unused-return)
        (SendStatus status,) = LOCAL.sendRoute(LOCAL.sourceDomain(), withdrawal);
        require(status == SendStatus.Enabled && Principal.equivalent(registry, c, true, withdrawal), InvalidRoute());
        _prepareAsset(c);
    }

    function _state(bytes32 originID) private view returns (bytes32) {
        L1Origin.Origin memory o = L1Origin(L1_ORIGIN).getOrigin(originID);
        require(o.ethereumNetworkIdentity == ethereumNetwork, InvalidDelivery());
        return o.stateRoot;
    }

    function retireAssetReceiving(bytes32 c, bytes32 originID, StateOpening calldata opening)
        external
        onlyOwner
        // forge-lint: disable-next-line(non-reentrant-not-first)
        nonReentrant
    {
        _retire(c, OutboxStorage.read(sourceHub, _state(originID), OutboxStorage.routeSlot(sourceDomain, c), opening));
    }

    function _authenticate(OutboxStorage.Claim memory claim, bytes calldata proof) internal override {
        bytes32 originID = abi.decode(proof, (bytes32));
        OutboxStorage.verifyApplied(sourceHub, _state(originID), originID, claim, proof);
        emit RootAuthenticated(claim.count, claim.root, keccak256(proof));
    }

    function refundAsset(
        uint64 nonce,
        address sender,
        AssetTransfer calldata t,
        bytes32 originID,
        StateOpening calldata opening
    ) external nonReentrant {
        bytes32 id = LOCAL.consumeRefund(nonce, sender, t, originID, opening);
        _refund(id, t);
    }
}

// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {
    IL1Dispatcher,
    IL1Outbox,
    IRegistry,
    IGenericCallerFactory,
    AssetTransfer,
    SourceDomain,
    Direction,
    StateOpening
} from "../shared/bridge/Bridge.sol";
import {GenericDelivery} from "../shared/bridge/GenericDelivery.sol";
import {DeploymentProof} from "../shared/proofs/DeploymentProof.sol";
import {OutboxStorage, IAcceptedRecords} from "../shared/proofs/OutboxStorage.sol";
import {L2_OUTBOX} from "../l2/system/SystemAddresses.sol";

contract L1BridgeDispatcher is GenericDelivery, IL1Dispatcher {
    IAcceptedRecords public immutable settlement;
    uint64 public immutable genesisExecutionHeight;
    address public constant outbox = L2_OUTBOX;
    IL1Outbox public immutable localHub;
    bytes32 public outboxCodeHash;

    constructor(
        SourceDomain memory source,
        uint64 capacity,
        IGenericCallerFactory f,
        IAcceptedRecords records,
        uint64 genesisE,
        IRegistry r,
        IL1Outbox h,
        address l1Escrow
    ) GenericDelivery(address(0), source, capacity, f, r, l1Escrow) {
        require(
            source.direction == Direction.MetisToEthereum && records.network() == source.sourceNetworkInstanceId
                && address(h) != address(0),
            InvalidDelivery()
        );
        settlement = records;
        genesisExecutionHeight = genesisE;
        localHub = h;
    }

    function initialize(address admin, bytes32 approvedCode) external initializer {
        require(approvedCode != 0, InvalidDelivery());
        _initializeOwner(admin);
        outboxCodeHash = approvedCode;
    }

    function _postGenesis(uint64 height, bytes32 id) private view {
        require(
            OutboxStorage.accepted(settlement, height, id).postAnchor.executionHeight > genesisExecutionHeight,
            InvalidRoute()
        );
    }

    // The owner check only reads state and runs before entering the guard.
    // forge-lint: disable-next-line(non-reentrant-not-first)
    function prepareGenericReceiving(uint64 height, bytes32 id) external onlyOwner nonReentrant {
        _postGenesis(height, id);
        _prepareGeneric();
    }

    // forge-lint: disable-next-line(non-reentrant-not-first)
    function prepareAssetReceiving(bytes32 c, uint64 height, bytes32 id) external onlyOwner nonReentrant {
        _postGenesis(height, id);
        _prepareAsset(c);
    }

    function retireAssetReceiving(bytes32 c, uint64 height, bytes32 id, StateOpening calldata opening)
        external
        onlyOwner
        // forge-lint: disable-next-line(non-reentrant-not-first)
        nonReentrant
    {
        bytes32 state = OutboxStorage.accepted(settlement, height, id).postAnchor.executionStateRoot;
        _retire(
            c,
            OutboxStorage.read(
                DeploymentProof.Deployment(outbox, outboxCodeHash),
                state,
                OutboxStorage.routeSlot(sourceDomain, c),
                opening
            )
        );
    }

    function _authenticate(OutboxStorage.Claim memory claim, bytes calldata proof) internal override {
        OutboxStorage.verifyAccepted(settlement, DeploymentProof.Deployment(outbox, outboxCodeHash), claim, proof);
        emit RootAuthenticated(claim.count, claim.root, proof);
    }

    function refundAsset(
        uint64 nonce,
        address sender,
        AssetTransfer calldata t,
        uint64 height,
        bytes32 acceptedID,
        StateOpening calldata opening
    ) external nonReentrant {
        bytes32 id = localHub.consumeRefund(nonce, sender, t, height, acceptedID, opening);
        _refund(id, t);
    }
}

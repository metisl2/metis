// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;
import {InstanceTransition} from "../shared/bridge/OutboxInstances.sol";
import {AssetMappingRegistry} from "../shared/bridge/AssetMappingRegistry.sol";
import {AssetDisposition} from "../shared/bridge/AssetDisposition.sol";
import {
    Outcome,
    RetirementBoundary,
    RefundEntitlement,
    EntitlementProof,
    closureSlot
} from "../shared/bridge/AssetRetirement.sol";
import {StateProof} from "../shared/proofs/StateProof.sol";
import {assetPreparationSlot} from "../shared/bridge/AssetEndpoint.sol";
import {L1BridgeEscrow} from "./L1BridgeEscrow.sol";
import {L1BridgeHub} from "./L1BridgeHub.sol";

import {Ownable2StepUpgradeable} from "@openzeppelin/contracts-upgradeable/access/Ownable2StepUpgradeable.sol";
import {BridgeCodec as B} from "../shared/bridge/BridgeCodec.sol";
import {GenericDelivery} from "../shared/bridge/GenericDelivery.sol";
import {GenericCallerFactory} from "../shared/bridge/GenericCallerFactory.sol";
import {HistoricalDeployment} from "../shared/proofs/HistoricalDeployment.sol";
import {OutboxStorage} from "../shared/proofs/OutboxStorage.sol";
import {AcceptedRecord, OutboxCheckpoint} from "./SettlementRange.sol";
import {L1Settlement} from "./L1Settlement.sol";

/// @notice Delivers Metis-to-Ethereum messages against accepted Outbox commitments and pays authenticated refunds.
contract L1BridgeDispatcher is GenericDelivery, Ownable2StepUpgradeable {
    AssetMappingRegistry private immutable assetRegistry;
    L1BridgeHub private immutable localHub;
    L1BridgeEscrow private immutable escrow;
    /// @notice Settlement proxy storing the Accepted records used by this dispatcher.
    L1Settlement public immutable settlement;
    /// @notice Metis genesis execution height excluded from receive preparation.
    uint64 public immutable genesisExecutionHeight;
    /// @notice Approved historical Metis Outbox account.
    address public immutable outbox;
    /// @notice Approved code hash for historical Outbox account proofs.
    bytes32 public outboxCodeHash;
    /// @notice Records the domain and Accepted ID used to prepare Generic receiving.
    /// @param sourceDomain Domain prepared for Generic receiving.
    /// @param acceptedID Post-genesis Accepted record used for preparation.
    event ReceivePrepared(bytes32 indexed sourceDomain, bytes32 indexed acceptedID);

    /// @notice Bind the implementation to the Metis-to-Ethereum route, proof sources and custody contracts.
    /// @param source Initially deployed source domain descriptor.
    /// @param capacity Maximum leaves per source epoch.
    /// @param factory Source-scoped Caller factory.
    /// @param settlement_ Approved Settlement proxy.
    /// @param genesisE Metis genesis execution height.
    /// @param registry Local asset mapping registry.
    /// @param hub Local source Hub used to authenticate refunds and identify escrow.
    /// @param historicalOutbox Approved Metis Outbox account.
    /// @param transition Optional source domain successor schedule.
    constructor(
        B.SourceDomain memory source,
        uint64 capacity,
        GenericCallerFactory factory,
        L1Settlement settlement_,
        uint64 genesisE,
        AssetMappingRegistry registry,
        L1BridgeHub hub,
        address historicalOutbox,
        InstanceTransition memory transition
    ) GenericDelivery(source, capacity, factory, transition) {
        require(
            source.direction == B.Direction.MetisToEthereum && source.targetChainId == block.chainid
                && settlement_.network() == source.sourceNetworkInstanceId && historicalOutbox != address(0),
            InvalidDelivery()
        );
        settlement = settlement_;
        genesisExecutionHeight = genesisE;
        assetRegistry = registry;
        localHub = hub;
        escrow = hub.escrow();
        outbox = historicalOutbox;
        _disableInitializers();
    }

    /// @notice Set the proxy owner and approved Outbox code hash.
    /// @param admin Initial business owner.
    /// @param source Source descriptor matching the implementation's primary domain.
    /// @param approvedOutboxCode Expected Metis Outbox code hash.
    function initialize(address admin, B.SourceDomain calldata source, bytes32 approvedOutboxCode)
        external
        initializer
    {
        require(B.domain(source) == primaryDomain && approvedOutboxCode != 0, InvalidDelivery());
        __Ownable_init(admin);
        outboxCodeHash = approvedOutboxCode;
    }

    /// @notice Always reverts. Transfer ownership through the two-step process.
    function renounceOwnership() public pure override {
        revert OwnableInvalidOwner(address(0));
    }

    /// @dev Load the Accepted record at the given height and check its identifier.
    function _accepted(uint64 height, bytes32 id) private view returns (AcceptedRecord memory record) {
        bytes32 actual;
        (record, actual) = settlement.readAcceptedRecord(height);
        require(id == actual, InvalidDelivery());
    }

    /// @notice As owner, permanently prepare a source domain for Generic receiving using post-genesis
    ///         settlement evidence.
    /// @param domain Source domain to prepare.
    /// @param height Accepted consensus endpoint.
    /// @param id Accepted ID at that endpoint.
    function enableReceiving(bytes32 domain, uint64 height, bytes32 id) external onlyOwner {
        require(
            !receivePrepared(domain) && _accepted(height, id).postAnchor.executionHeight > genesisExecutionHeight,
            InvalidDelivery()
        );
        _prepare(domain);
        emit ReceivePrepared(domain, id);
    }

    /// @notice As owner, prepare a registered asset mapping for receiving using post-genesis settlement
    ///         evidence.
    /// @param domain Source domain to prepare.
    /// @param asset Asset identifier.
    /// @param version Mapping version.
    /// @param height Accepted consensus endpoint.
    /// @param id Accepted ID at that endpoint.
    function prepareAsset(bytes32 domain, bytes32 asset, uint32 version, uint64 height, bytes32 id)
        external
        nonReentrant
        onlyOwner
    {
        require(_accepted(height, id).postAnchor.executionHeight > genesisExecutionHeight, InvalidDelivery());
        _prepareAsset(domain, asset, version);
    }

    /// @notice As owner, pause or resume ordinary delivery. Retirement entitlements and refunds remain available.
    /// @param paused True to pause delivery, false to resume.
    function pauseDelivery(bool paused) external onlyOwner {
        deliveryPaused = paused;
        emit DeliveryPaused(paused);
    }

    /// @dev Accepted reference and, when needed, historical Outbox account and tree proofs.
    struct RootProof {
        uint64 height;
        bytes32 acceptedID;
        bytes[] outboxAccount;
        OutboxStorage.Proof tree;
    }

    /// @notice Authenticate a root and attempt delivery of one Metis message.
    /// @param r Source root identity and tree shape.
    /// @param proof Evidence required on the first authentication of this root.
    /// @param canonical Canonical message envelope.
    /// @param aux Merkle siblings for the message position.
    function execute(
        RootIdentity calldata r,
        RootProof calldata proof,
        bytes calldata canonical,
        bytes32[] calldata aux
    ) external nonReentrant {
        _authenticate(r, proof);
        _deliver(r, canonical, aux);
    }

    /// @notice The Generic message was already terminal or cannot currently be delivered.
    error GenericNotDelivered();
    /// @notice The target CALL failed and the protected delivery was rolled back.
    error GenericTargetFailed();

    /// @notice Commit a single Generic delivery only when this invocation successfully calls the target.
    /// @param r Source root identity and tree shape.
    /// @param proof Evidence required on the first authentication of this root.
    /// @param canonical Canonical Generic message envelope.
    /// @param aux Merkle siblings for the message position.
    function executeGenericOrRevert(
        RootIdentity calldata r,
        RootProof calldata proof,
        bytes calldata canonical,
        bytes32[] calldata aux
    ) external nonReentrant {
        _authenticate(r, proof);
        B.Envelope memory e = _verifyMessage(r, canonical, aux);
        require(e.messageType == B.MessageType.GenericCall, InvalidDelivery());
        (bool delivered,) = _deliverVerified(e, canonical.length);
        require(delivered, GenericNotDelivered());
        require(outcomes(B.messageID(e)) == Outcome.Succeeded, GenericTargetFailed());
    }

    /// @notice Authenticate a root and attempt delivery of a contiguous range of Metis messages in order.
    /// @param r Source root identity and tree shape.
    /// @param proof Evidence required on the first authentication of this root.
    /// @param canonicals Canonical envelopes in ascending position order.
    /// @param aux Merkle range boundary nodes.
    function executeRange(
        RootIdentity calldata r,
        RootProof calldata proof,
        bytes[] calldata canonicals,
        bytes32[] calldata aux
    ) external nonReentrant {
        _authenticate(r, proof);
        _deliverRange(r, canonicals, aux);
    }

    /// @notice Attempt delivery of ordered ranges under one or more authenticated Metis roots.
    /// @param batch Root evidence and ordered message ranges.
    function executeMessages(ExecutionBatch calldata batch) external nonReentrant {
        _deliverBatch(batch);
    }

    /// @dev Decode canonical RootProof evidence for an uncached batch root.
    function _authenticateBatchRoot(RootInput calldata input) internal override {
        if (authenticatedRoots[_identity(input.identity)].authenticated) return;
        bytes calldata evidence = input.authenticationEvidence;
        require(evidence.length >= 32 && bytes32(evidence[:32]) == bytes32(uint256(32)), InvalidDelivery());
        // abi.encode(RootProof) starts with the offset to its dynamic tuple.
        RootProof calldata proof;
        assembly ("memory-safe") { proof := add(evidence.offset, 32) }
        require(keccak256(evidence) == keccak256(abi.encode(proof)), InvalidDelivery());
        _authenticate(input.identity, proof);
    }

    /// @notice Exact first proof, including internal and batch calls that only reach waiting.
    event FirstRootProof(bytes32 indexed identity, bytes32 indexed digest, bytes proof);

    /// @dev Authenticate a root from the Accepted checkpoint or from an allowed historical Outbox opening, then cache
    ///      it.
    function _authenticate(RootIdentity calldata r, RootProof calldata proof) private {
        bytes32 key = _identity(r);
        if (!authenticatedRoots[key].authenticated) {
            AcceptedRecord memory record = _accepted(proof.height, proof.acceptedID);
            OutboxCheckpoint memory c = record.postAnchor.outbox;
            require(c.present, InvalidDelivery());
            bool current = c.identity == r.sourceDomain;
            if (current && c.count == r.rootGlobalCount) {
                require(c.root == r.root, InvalidDelivery());
            } else {
                require(
                    current
                        ? (c.count > r.rootGlobalCount && r.epochCount == r.epochCapacity)
                        : (r.sourceDomain == primaryDomain && c.identity == successorDomain && activationBlock != 0
                                && record.postAnchor.executionHeight >= activationBlock),
                    InvalidDelivery()
                );
                bytes32 storageRoot = HistoricalDeployment.storageRoot(
                    HistoricalDeployment.Deployment(outbox, outboxCodeHash),
                    record.postAnchor.executionStateRoot,
                    proof.outboxAccount
                );
                OutboxStorage.verify(storageRoot, r, proof.tree);
            }
            bytes memory encoded = abi.encode(proof);
            bytes32 digest = keccak256(encoded);
            _certify(key, digest);
            emit FirstRootProof(key, digest, encoded);
        }
    }

    /// @notice As owner, set the retirement cutoff from a proven source closure.
    /// @param b Claimed source closure boundary.
    /// @param height Accepted consensus endpoint.
    /// @param accepted Accepted ID at that endpoint.
    /// @param sourceAccount Proof of the historical Metis Outbox account.
    /// @param closed Proof of the Outbox's committed closure boundary.
    function retireAssetReceiving(
        RetirementBoundary calldata b,
        uint64 height,
        bytes32 accepted,
        bytes[] calldata sourceAccount,
        bytes[] calldata closed
    ) external nonReentrant onlyOwner {
        bytes32 state = _accepted(height, accepted).postAnchor.executionStateRoot;
        bytes32 root = HistoricalDeployment.storageRoot(
            HistoricalDeployment.Deployment(outbox, outboxCodeHash), state, sourceAccount
        );
        (, uint256 value) =
            StateProof.storageSlot(root, closureSlot(b.sourceDomain, b.assetId, b.mappingVersion), closed);
        _retire(b, bytes32(value));
    }

    /// @notice Pay Ethereum principal once to the original refund recipient using proven remote entitlement.
    /// @param raw Canonical original Ethereum-to-Metis asset envelope.
    /// @param entitlement Refund entitlement recorded by the Metis dispatcher.
    /// @param height Accepted consensus endpoint.
    /// @param accepted Accepted ID at that endpoint.
    /// @param receiverAccount Proof of the Metis receiver account.
    /// @param proof Entitlement and permanent outcome storage proofs.
    function refund(
        bytes calldata raw,
        RefundEntitlement calldata entitlement,
        uint64 height,
        bytes32 accepted,
        bytes[] calldata receiverAccount,
        EntitlementProof calldata proof
    ) external nonReentrant {
        bytes32 root = localHub.remoteReceiverStorageRoot(height, accepted, receiverAccount);
        _refund(raw, entitlement, root, proof);
    }

    /// @dev Return the approved Ethereum asset registry.
    function _registry() internal view override returns (AssetMappingRegistry) {
        return assetRegistry;
    }

    /// @dev Release the delivered principal from Ethereum escrow.
    function _deliverPrincipal(AssetDisposition memory ctx) internal override {
        if (ctx.token == address(escrow)) escrow.releaseETH(ctx);
        else escrow.releaseERC20(ctx);
    }

    /// @dev Release the refundable principal from Ethereum escrow to the committed refund recipient.
    function _refundPrincipal(AssetDisposition memory ctx) internal override {
        if (ctx.token == address(escrow)) escrow.refundETH(ctx);
        else escrow.refundERC20(ctx);
    }
}

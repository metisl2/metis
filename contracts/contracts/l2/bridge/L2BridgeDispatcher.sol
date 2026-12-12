// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;
import {LegacyDisposition} from "./LegacyDisposition.sol";
import {LegacyTokenController, LEGACY_TOKEN_CONTROLLER} from "./LegacyTokenController.sol";
import {InstanceTransition} from "../../shared/bridge/OutboxInstances.sol";
import {AssetMappingRegistry} from "../../shared/bridge/AssetMappingRegistry.sol";
import {AssetDisposition} from "../../shared/bridge/AssetDisposition.sol";
import {
    RetirementBoundary,
    RefundEntitlement,
    EntitlementProof,
    closureSlot
} from "../../shared/bridge/AssetRetirement.sol";
import {StateProof} from "../../shared/proofs/StateProof.sol";
import {assetPreparationSlot} from "../../shared/bridge/AssetEndpoint.sol";
import {L2_ASSET_ADAPTER_REGISTRY} from "../system/SystemAddresses.sol";
import {L2_NATIVE_RESERVE} from "../system/SystemAddresses.sol";
import {L2NativeReserve} from "./L2NativeReserve.sol";
import {BridgedERC20} from "../assets/BridgedERC20.sol";
import {L2Outbox} from "./L2Outbox.sol";
import {L2_OUTBOX} from "../system/SystemAddresses.sol";

import {BusinessOwner} from "../../shared/access/BusinessOwner.sol";
import {BridgeCodec} from "../../shared/bridge/BridgeCodec.sol";
import {AcceptedStorage} from "../../shared/proofs/AcceptedStorage.sol";
import {AcceptedRecord} from "../../l1/SettlementRange.sol";
import {L1Origin} from "../origin/L1Origin.sol";
import {GenericDelivery} from "../../shared/bridge/GenericDelivery.sol";
import {GenericCallerFactory} from "../../shared/bridge/GenericCallerFactory.sol";
import {HistoricalDeployment} from "../../shared/proofs/HistoricalDeployment.sol";
import {OutboxStorage} from "../../shared/proofs/OutboxStorage.sol";
import {L2FeeLedger} from "./L2FeeLedger.sol";
import {L1_ORIGIN, L2_CALLER_FACTORY, L2_FEE_LEDGER} from "../system/SystemAddresses.sol";

/// @notice Delivers Ethereum-to-Metis bridge messages and pays proven refunds of Metis-to-Ethereum principal.
/// @dev Authenticates Ethereum state under an applied L1 origin. The fee ledger accrues the source fee when a
///      message first reaches a terminal outcome, including permanent failure.
contract L2BridgeDispatcher is BusinessOwner, GenericDelivery {
    /// @notice Metis genesis execution height excluded from receive preparation.
    uint64 public immutable genesisExecutionHeight;
    AcceptedStorage.Route private settlement;
    HistoricalDeployment.Proxy private sourceHub;
    /// @notice Invalid deployment binding or insufficient post-genesis bootstrap evidence.
    error InvalidBootstrap();
    /// @notice Records the source domain, Accepted ID and L1 origin used to prepare Generic receiving.
    /// @param sourceDomain Domain prepared for Generic receiving.
    /// @param acceptedID Post-genesis Accepted record used for preparation.
    /// @param originIdentity Applied Ethereum origin authenticating the Accepted record.
    event ReceivePrepared(bytes32 indexed sourceDomain, bytes32 indexed acceptedID, bytes32 originIdentity);

    /// @notice Bind the Dispatcher to Metis ownership, Ethereum source deployments and the source domain schedule.
    /// @param admin Initial business owner.
    /// @param source Initial Ethereum-to-Metis source descriptor.
    /// @param genesisE Metis genesis execution height.
    /// @param route Approved Ethereum settlement proxy, identity and profile.
    /// @param hub Approved Ethereum source Hub proxy and implementation.
    /// @param capacity Maximum leaves per source Outbox epoch.
    /// @param transition Optional source domain successor schedule.
    constructor(
        address admin,
        BridgeCodec.SourceDomain memory source,
        uint64 genesisE,
        AcceptedStorage.Route memory route,
        HistoricalDeployment.Proxy memory hub,
        uint64 capacity,
        InstanceTransition memory transition
    ) BusinessOwner(admin) GenericDelivery(source, capacity, GenericCallerFactory(L2_CALLER_FACTORY), transition) {
        require(
            source.direction == BridgeCodec.Direction.EthereumToMetis && source.targetChainId == block.chainid
                && source.targetNetworkInstanceId == route.network && route.network != 0 && route.instance != 0
                && route.profile != 0 && route.deployment.proxy.account != address(0)
                && route.deployment.implementation.account != address(0) && route.deployment.proxy.codeHash != 0
                && route.deployment.implementation.codeHash != 0,
            InvalidBootstrap()
        );
        require(
            hub.proxy.account != address(0) && hub.implementation.account != address(0) && hub.proxy.codeHash != 0
                && hub.implementation.codeHash != 0,
            InvalidBootstrap()
        );
        sourceHub = hub;
        genesisExecutionHeight = genesisE;
        settlement = route;
    }

    /// @notice As owner, prepare an Ethereum source domain for Generic receiving after proving a post-genesis Accepted
    ///         record.
    /// @param domain Source domain to prepare.
    /// @param originIdentity Retained L1 origin providing the settlement state root.
    /// @param id Expected Accepted ID.
    /// @param record Claimed post-genesis Accepted record.
    /// @param proof Historical settlement deployment and Accepted record proofs.
    function enableReceiving(
        bytes32 domain,
        bytes32 originIdentity,
        bytes32 id,
        AcceptedRecord calldata record,
        AcceptedStorage.Proof calldata proof
    ) external onlyOwner {
        require(
            record.postAnchor.executionHeight > genesisExecutionHeight && !receivePrepared(domain), InvalidBootstrap()
        );
        bytes32 root = L1Origin(L1_ORIGIN).getStateRoot(originIdentity);
        AcceptedStorage.verify(root, settlement, record, id, proof);
        _prepare(domain);
        emit ReceivePrepared(domain, id, originIdentity);
    }

    /// @notice As owner, prepare a registered asset mapping after proving a post-genesis Accepted record.
    /// @param domain Source domain to prepare.
    /// @param asset Asset identifier.
    /// @param version Mapping version.
    /// @param originIdentity Retained L1 origin providing the settlement state root.
    /// @param id Expected Accepted ID.
    /// @param record Claimed post-genesis Accepted record.
    /// @param proof Historical settlement deployment and Accepted record proofs.
    function prepareAsset(
        bytes32 domain,
        bytes32 asset,
        uint32 version,
        bytes32 originIdentity,
        bytes32 id,
        AcceptedRecord calldata record,
        AcceptedStorage.Proof calldata proof
    ) external nonReentrant onlyOwner {
        require(record.postAnchor.executionHeight > genesisExecutionHeight, InvalidBootstrap());
        AcceptedStorage.verify(L1Origin(L1_ORIGIN).getStateRoot(originIdentity), settlement, record, id, proof);
        _prepareAsset(domain, asset, version);
    }

    /// @dev L1 origin reference and proofs of the approved Hub deployment and its Outbox commitment.
    struct RootProof {
        bytes32 originIdentity;
        HistoricalDeployment.ProxyProof deployment;
        OutboxStorage.Proof tree;
    }

    /// @notice As owner, pause or resume ordinary delivery. Retirement entitlements and refunds remain available.
    /// @param paused True to pause delivery, false to resume.
    function pauseDelivery(bool paused) external onlyOwner {
        deliveryPaused = paused;
        emit DeliveryPaused(paused);
    }

    /// @notice Attempt permissionless delivery of one proven Ethereum message.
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
        (bool earned, uint256 fee) = _deliver(r, canonical, aux);
        if (earned) L2FeeLedger(L2_FEE_LEDGER).accrueExecutorFee(fee);
    }

    /// @notice Attempt permissionless delivery of a contiguous Ethereum message range in order.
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
        uint256 earned = _deliverRange(r, canonicals, aux);
        if (earned != 0) L2FeeLedger(L2_FEE_LEDGER).accrueExecutorFee(earned);
    }

    /// @notice Attempt permissionless delivery of ordered ranges under authenticated Ethereum roots.
    /// @param batch Root evidence and ordered message ranges.
    function executeMessages(ExecutionBatch calldata batch) external nonReentrant {
        uint256 earned = _deliverBatch(batch);
        if (earned != 0) L2FeeLedger(L2_FEE_LEDGER).accrueExecutorFee(earned);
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

    /// @dev Open the source Hub and Outbox commitment under a retained L1 origin on first use.
    function _authenticate(RootIdentity calldata r, RootProof calldata proof) private {
        bytes32 key = _identity(r);
        if (!authenticatedRoots[key].authenticated) {
            bytes32 stateRoot = L1Origin(L1_ORIGIN).getStateRoot(proof.originIdentity);
            bytes32 storageRoot = HistoricalDeployment.proxyStorageRoot(sourceHub, stateRoot, proof.deployment);
            OutboxStorage.verify(storageRoot, r, proof.tree);
            _certify(key, keccak256(abi.encode(proof.originIdentity, sourceHub, proof)));
        }
    }

    /// @notice As owner, set the retirement cutoff from a source closure proven under L1Origin.
    /// @param b Claimed source closure boundary.
    /// @param origin Retained L1 origin identity.
    /// @param sourceAccount Proof of the historical Ethereum source Hub deployment.
    /// @param closed Proof of the Hub's committed closure boundary.
    function retireAssetReceiving(
        RetirementBoundary calldata b,
        bytes32 origin,
        HistoricalDeployment.ProxyProof calldata sourceAccount,
        bytes[] calldata closed
    ) external nonReentrant onlyOwner {
        bytes32 root = HistoricalDeployment.proxyStorageRoot(
            sourceHub, L1Origin(L1_ORIGIN).getStateRoot(origin), sourceAccount
        );
        (, uint256 value) =
            StateProof.storageSlot(root, closureSlot(b.sourceDomain, b.assetId, b.mappingVersion), closed);
        _retire(b, bytes32(value));
    }

    /// @notice Pay Metis principal once to the original refund recipient using proven remote entitlement.
    /// @param raw Canonical original Metis-to-Ethereum asset envelope.
    /// @param entitlement Refund entitlement recorded by the Ethereum Dispatcher.
    /// @param origin Retained L1 origin identity.
    /// @param receiverAccount Proof of the Ethereum receiver deployment.
    /// @param proof Entitlement and permanent outcome storage proofs.
    function refund(
        bytes calldata raw,
        RefundEntitlement calldata entitlement,
        bytes32 origin,
        HistoricalDeployment.ProxyProof calldata receiverAccount,
        EntitlementProof calldata proof
    ) external nonReentrant {
        bytes32 root = L2Outbox(L2_OUTBOX).remoteReceiverStorageRoot(origin, receiverAccount);
        _refund(raw, entitlement, root, proof);
    }

    /// @dev Return the fixed Metis asset registry.
    function _registry() internal pure override returns (AssetMappingRegistry) {
        return AssetMappingRegistry(L2_ASSET_ADAPTER_REGISTRY);
    }

    /// @dev Release native METIS principal or mint the bridged token representation.
    function _deliverPrincipal(AssetDisposition memory ctx) internal virtual override {
        if (ctx.token == L2_NATIVE_RESERVE) L2NativeReserve(ctx.token).releaseNative(ctx);
        else BridgedERC20(ctx.token).mintBridgeAsset(ctx);
    }

    /// @dev Refund native METIS principal or restore the burned token representation.
    function _refundPrincipal(AssetDisposition memory ctx) internal virtual override {
        if (ctx.token == L2_NATIVE_RESERVE) L2NativeReserve(ctx.token).refundNative(ctx);
        else BridgedERC20(ctx.token).restoreBridgeBurn(ctx);
    }
}

/// @notice Migration profile endpoint for accepted historical token mappings.
contract LegacyL2BridgeDispatcher is L2BridgeDispatcher, LegacyDisposition {
    constructor(
        address admin,
        BridgeCodec.SourceDomain memory source,
        uint64 genesisE,
        AcceptedStorage.Route memory route,
        HistoricalDeployment.Proxy memory hub,
        uint64 capacity,
        InstanceTransition memory transition
    ) L2BridgeDispatcher(admin, source, genesisE, route, hub, capacity, transition) {}

    function _deliverPrincipal(AssetDisposition memory ctx) internal override {
        if (!_beginLegacy(ctx, activeAssetDisposition)) {
            super._deliverPrincipal(ctx);
            return;
        }
        LegacyTokenController(LEGACY_TOKEN_CONTROLLER).mintBridgeAsset(ctx.token, ctx.account, ctx.amount);
    }

    function _refundPrincipal(AssetDisposition memory ctx) internal override {
        if (!_beginLegacy(ctx, activeAssetDisposition)) {
            super._refundPrincipal(ctx);
            return;
        }
        LegacyTokenController(LEGACY_TOKEN_CONTROLLER).restoreBridgeBurn(ctx.token, ctx.account, ctx.amount);
    }
}

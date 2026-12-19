// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {StorageSlot} from "@openzeppelin/contracts/utils/StorageSlot.sol";
import {ReentrancyGuardTransient} from "@openzeppelin/contracts/utils/ReentrancyGuardTransient.sol";
import {NATIVE_METIS} from "./AssetMappingRegistry.sol";
import {BridgeCodec as B} from "./BridgeCodec.sol";
import {GenericCaller, IGenericDispatcher, ActiveMessageContext, commitCall} from "./GenericCaller.sol";
import {GenericCallerFactory} from "./GenericCallerFactory.sol";
import {EpochIMT} from "../proofs/EpochIMT.sol";

import {AssetEndpoint, assetPreparationSlot} from "./AssetEndpoint.sol";
import {
    RetirementBoundary,
    RefundEntitlement,
    EntitlementProof,
    Outcome,
    boundaryID,
    principalCommitment,
    entitlementSlot,
    outcomeSlot,
    refundCommitment
} from "./AssetRetirement.sol";
import {StateProof} from "../proofs/StateProof.sol";
import {AssetRoute} from "./AssetMappingRegistry.sol";
import {AssetOperation, AssetDisposition} from "./AssetDisposition.sol";

/// @notice Local source interface for verifying refund evidence against original custody.
interface ISourceAssetPrincipal {
    /// @notice Bind a proven remote refund entitlement to locally committed source principal.
    /// @param raw Canonical source envelope.
    /// @param entitlement Destination refund terms.
    /// @param remoteStorageRoot Authenticated receiver storage root.
    /// @param proof Permanent outcome and refund entitlement storage proofs.
    /// @return ctx Authorized principal refund disposition.
    function verifyRefund(
        bytes calldata raw,
        RefundEntitlement calldata entitlement,
        bytes32 remoteStorageRoot,
        EntitlementProof calldata proof
    ) external view returns (AssetDisposition memory ctx);
}

/// @dev Derive the destination storage slot recording Generic readiness for the source domain.
function genericPreparationSlot(bytes32 domain) pure returns (bytes32) {
    return keccak256(abi.encode(keccak256("METIS_GENERIC_RECEIVE_PREPARED_V1"), domain));
}

/// @notice Delivers authenticated bridge messages, records permanent outcomes and pays source-side asset refunds.
/// @dev After message validation, delivery skips recorded outcomes, ordinary delivery while paused, and Generic
///      targets without executable code. These skips leave the outcome and fees unchanged.
abstract contract GenericDelivery is IGenericDispatcher, ReentrancyGuardTransient, AssetEndpoint {
    /// @dev Binds a root to its source domain, Outbox instance and epoch positions.
    struct RootIdentity {
        bytes32 sourceDomain;
        bytes32 outboxInstanceId;
        uint32 bridgeVersion;
        uint64 epochCapacity;
        uint64 epoch;
        uint64 epochStartNonce;
        uint64 epochCount;
        uint64 rootGlobalCount;
        bytes32 root;
    }

    /// @dev For a new root, authenticationEvidence is abi.encode of the destination Dispatcher's RootProof.
    ///      A previously authenticated root ignores the evidence field.
    struct RootInput {
        RootIdentity identity;
        bytes authenticationEvidence;
    }

    /// @dev Ordered contiguous envelopes and their range opening under one indexed root.
    struct MessageRange {
        uint32 rootIndex;
        uint64 startNonce;
        bytes[] envelopes;
        bytes32[] auxiliaryHashes;
    }

    /// @dev All roots must be used. Ranges execute in the supplied order with disjoint positions per source domain.
    ///      A batch contains 1 to 32 ranges and at most 256 messages.
    struct ExecutionBatch {
        RootInput[] roots;
        MessageRange[] ranges;
    }
    uint256 internal constant MAX_BATCH_RANGES = 32;
    uint256 internal constant MAX_BATCH_MESSAGES = 256;

    /// @dev Cached root authentication and reference to the evidence first used.
    struct CertifiedRoot {
        bool authenticated;
        bytes32 firstEvidenceRef;
    }
    /// @notice Fixed source domain accepted by this Dispatcher, including before receive preparation.
    bytes32 public immutable sourceDomain;
    bytes32 internal immutable sourceInstance;
    B.Direction internal immutable sourceDirection;
    uint32 internal immutable sourceBridgeVersion;
    /// @notice Source epoch capacity in leaves.
    uint64 public immutable epochCapacity;
    /// @notice Factory used to derive or deploy each source-scoped Caller.
    GenericCallerFactory public immutable callerFactory;
    /// @notice Cached authentication and initial evidence reference keyed by root identity hash.
    mapping(bytes32 => CertifiedRoot) public authenticatedRoots;

    /// @dev Stored retirement boundary identifier and first excluded source nonce.
    struct RetirementCutoff {
        bytes32 id;
        uint64 exclusiveNonce;
    }
    mapping(bytes32 domain => mapping(bytes32 asset => mapping(uint32 version => RetirementCutoff))) private retired;
    /// @notice Whether the local principal refund for a message has been paid.
    mapping(bytes32 id => bool) public refundPaid;
    ActiveMessageContext private context;
    /// @notice Whether ordinary message delivery is paused. Retirement entitlements and proven refunds remain
    ///         available.
    bool public deliveryPaused;
    /// @notice The delivery configuration, authentication, message range or refund is invalid.
    error InvalidDelivery();
    /// @notice Emitted when a message first reaches a permanent outcome.
    /// @param messageID Executed message identifier.
    /// @param outcome Permanent outcome recorded by the dispatcher.
    event MessageExecuted(bytes32 indexed messageID, Outcome outcome);
    /// @notice Records a root's first authentication evidence reference.
    /// @param identity Domain-separated root identity hash.
    /// @param firstEvidenceRef Commitment to the evidence used for first authentication.
    event RootAuthenticated(bytes32 indexed identity, bytes32 indexed firstEvidenceRef);
    /// @notice Emitted when the owner changes the ordinary delivery pause.
    /// @param paused New delivery pause state.
    event DeliveryPaused(bool paused);

    /// @notice Configure the source domain, proof shape and local Caller factory.
    /// @param source Source descriptor.
    /// @param capacity Epoch capacity in leaves.
    /// @param factory Local source-scoped Caller factory.
    constructor(B.SourceDomain memory source, uint64 capacity, GenericCallerFactory factory) {
        require(capacity != 0 && capacity <= 1 << 32 && address(factory) != address(0), InvalidDelivery());
        sourceDomain = B.domain(source);
        sourceInstance = source.outboxInstanceId;
        sourceDirection = source.direction;
        sourceBridgeVersion = source.bridgeVersion;
        epochCapacity = capacity;
        callerFactory = factory;
    }

    /// @notice Read the exact Generic call authorization while delivery is in progress.
    /// @inheritdoc IGenericDispatcher
    function activeMessageContext() external view returns (ActiveMessageContext memory) {
        return context;
    }

    /// @notice Read whether Generic receiving was prepared for a source domain.
    /// @param domain Source domain.
    /// @return Whether the domain's preparation slot is set.
    function receivePrepared(bytes32 domain) public view returns (bool) {
        return StorageSlot.getBooleanSlot(genericPreparationSlot(domain)).value;
    }

    /// @dev Persist Generic receive preparation for a configured source domain.
    function _prepare(bytes32 domain) internal {
        require(domain == sourceDomain, InvalidDelivery());
        StorageSlot.getBooleanSlot(genericPreparationSlot(domain)).value = true;
    }

    /// @dev Validate the root tuple against the configured source and epoch geometry, then derive its identifier.
    // An invalid root invalidates the entire batch, including cached entries.
    // forge-lint: disable-next-item(require-revert-in-loop)
    function _identity(RootIdentity calldata r) internal view returns (bytes32) {
        require(
            r.sourceDomain == sourceDomain && r.outboxInstanceId == sourceInstance
                && r.bridgeVersion == sourceBridgeVersion && r.epochCapacity == epochCapacity
                && r.epochStartNonce == r.epoch * r.epochCapacity && r.epochCount > 0 && r.epochCount <= r.epochCapacity
                && r.rootGlobalCount == r.epochStartNonce + r.epochCount,
            InvalidDelivery()
        );
        return keccak256(abi.encode(keccak256("METIS_ROOT_IDENTITY_V1"), r));
    }

    /// @dev Cache successful root authentication with its evidence reference.
    function _certify(bytes32 id, bytes32 ref) internal {
        authenticatedRoots[id] = CertifiedRoot(true, ref);
        emit RootAuthenticated(id, ref);
    }

    /// @dev Verify the single-message range opening and attempt delivery of the authenticated envelope.
    function _deliver(RootIdentity calldata r, bytes calldata raw, bytes32[] calldata aux)
        internal
        returns (bool earned, uint256 fee)
    {
        return _deliverVerified(_verifyMessage(r, raw, aux), raw.length);
    }

    /// @dev Bind the canonical envelope to its occupied position under the authenticated root.
    function _verifyMessage(RootIdentity calldata r, bytes calldata raw, bytes32[] calldata aux)
        internal
        pure
        returns (B.Envelope memory e)
    {
        e = B.decodeEnvelope(raw, r.sourceDomain);
        bytes32[] memory leaves = new bytes32[](1);
        leaves[0] = B.leaf(raw);
        EpochIMT.verifyRange(r.root, r.epochCount, e.sourceNonce - r.epochStartNonce, leaves, aux);
    }

    /// @dev Verify consecutive source positions and attempt delivery in order.
    function _deliverRange(RootIdentity calldata r, bytes[] calldata raws, bytes32[] calldata aux)
        internal
        returns (uint256 totalFee)
    {
        _verifyRange(r, raws, aux);
        return _executeVerifiedRange(r.sourceDomain, raws);
    }

    /// @dev Require canonical envelopes with consecutive nonces and a valid IMT range opening.
    // Reject invalid entries before committing any part of the batch.
    // forge-lint: disable-next-item(require-revert-in-loop)
    function _verifyRange(RootIdentity calldata r, bytes[] calldata raws, bytes32[] calldata aux)
        private
        pure
        returns (uint64 first)
    {
        require(raws.length != 0 && raws.length <= r.epochCount, InvalidDelivery());

        bytes32[] memory leaves = new bytes32[](raws.length);
        for (uint256 i; i < raws.length; ++i) {
            B.Envelope memory e = B.decodeEnvelope(raws[i], r.sourceDomain);
            if (i == 0) first = e.sourceNonce;
            require(e.sourceNonce == uint256(first) + i, InvalidDelivery());
            leaves[i] = B.leaf(raws[i]);
        }
        EpochIMT.verifyRange(r.root, r.epochCount, first - r.epochStartNonce, leaves, aux);
    }

    /// @dev Execute an already verified range and sum fees for newly terminal messages.
    function _executeVerifiedRange(bytes32 domain, bytes[] calldata raws) private returns (uint256 totalFee) {
        for (uint256 i; i < raws.length; ++i) {
            (, uint256 fee) = _deliverVerified(B.decodeEnvelope(raws[i], domain), raws[i].length);
            totalFee += fee;
        }
    }

    /// @dev Validate every range, reject overlapping source positions and authenticate all roots before executing any
    ///      message.
    // Reject invalid entries before committing any part of the batch.
    // forge-lint: disable-next-item(require-revert-in-loop)
    function _deliverBatch(ExecutionBatch calldata batch) internal returns (uint256 totalFee) {
        uint256 n = batch.ranges.length;
        require(
            n != 0 && n <= MAX_BATCH_RANGES && batch.roots.length != 0 && batch.roots.length <= n, InvalidDelivery()
        );

        uint256 usedRoots = 0;
        uint256 messageCount = 0;
        for (uint256 i; i < n; ++i) {
            MessageRange calldata part = batch.ranges[i];
            require(part.rootIndex < batch.roots.length, InvalidDelivery());
            RootIdentity calldata r = batch.roots[part.rootIndex].identity;
            uint256 width = part.envelopes.length;
            messageCount += width;
            require(messageCount <= MAX_BATCH_MESSAGES, InvalidDelivery());
            uint256 end = uint256(part.startNonce) + width;
            for (uint256 j; j < i; ++j) {
                MessageRange calldata prev = batch.ranges[j];
                require(
                    end <= prev.startNonce || uint256(prev.startNonce) + prev.envelopes.length <= part.startNonce,
                    InvalidDelivery()
                );
            }
            require(_verifyRange(r, part.envelopes, part.auxiliaryHashes) == part.startNonce, InvalidDelivery());
            usedRoots |= 1 << part.rootIndex;
        }
        require(usedRoots == (1 << batch.roots.length) - 1, InvalidDelivery());
        for (uint256 i; i < batch.roots.length; ++i) {
            RootInput calldata input = batch.roots[i];
            bytes32 key = _identity(input.identity);
            if (!authenticatedRoots[key].authenticated) _authenticateBatchRoot(key, input);
        }
        for (uint256 i; i < n; ++i) {
            MessageRange calldata part = batch.ranges[i];
            totalFee += _executeVerifiedRange(batch.roots[part.rootIndex].identity.sourceDomain, part.envelopes);
        }
    }

    /// @dev Authenticate an uncached batch root using its validated identity key and chain-specific proof.
    function _authenticateBatchRoot(bytes32 key, RootInput calldata input) internal virtual;

    /// @dev Enforce receive preparation and apply the authenticated envelope under its action-specific rules.
    // Reject invalid entries before committing any part of the batch.
    // forge-lint: disable-next-item(require-revert-in-loop)
    function _deliverVerified(B.Envelope memory e, uint256 size) internal returns (bool, uint256) {
        bytes32 id = B.messageID(e);
        if (e.messageType == B.MessageType.AssetTransfer) {
            B.AssetTransfer memory a = B.assetAction(e, sourceDirection);
            AssetRoute memory route = _checkedRoute(a);
            B.validateFee(e.sourceFee, a.direction, size, route.serviceGasUnits);
            require(
                StorageSlot.getBytes32Slot(assetPreparationSlot(e.sourceDomain, a.assetId, a.mappingVersion)).value
                    == route.commitment,
                InvalidDelivery()
            );
            return _deliverAsset(e, a, route, id);
        }
        B.GenericCall memory call = B.genericAction(e, sourceDirection, size);
        require(receivePrepared(e.sourceDomain), InvalidDelivery());
        if (outcomes(id) != Outcome.None || deliveryPaused || !_executable(call.target)) return (false, 0);
        return _call(e, call, id);
    }

    /// @dev Authorize one exact call from its source-scoped Caller.
    ///      A completed attempt records the EVM result and earns the fee.
    // Verified messages execute sequentially through their source-scoped Callers.
    // The dispatcher holds its reentrancy guard across every callback and fee update.
    // forge-lint: disable-next-item(calls-loop, reentrancy-no-eth)
    function _call(B.Envelope memory e, B.GenericCall memory a, bytes32 id) private returns (bool, uint256) {
        address caller = callerFactory.callerAddress(e.sourceDomain, e.sourceSender);
        context = ActiveMessageContext(
            id,
            B.sourceKey(e.sourceDomain, e.sourceSender),
            caller,
            commitCall(a.target, a.data, a.targetGasLimit),
            true
        );
        GenericCaller service = callerFactory.getOrCreate(e.sourceDomain, e.sourceSender);
        // The typed outer call propagates a caller resource failure. Its inner
        // call independently guarantees the frozen target gas before invoking it.
        bool success = service.execute(id, a.target, a.data, a.targetGasLimit);
        delete context;
        _setOutcome(id, success ? Outcome.Succeeded : Outcome.GenericFailedFinal);
        return (true, e.sourceFee.amountWei);
    }

    /// @notice Read the recorded permanent outcome for a source message.
    /// @param id Message identifier.
    /// @return Recorded terminal outcome, or None.
    function outcomes(bytes32 id) public view returns (Outcome) {
        return Outcome(StorageSlot.getUint256Slot(outcomeSlot(id)).value);
    }

    /// @dev Write the verified terminal outcome and emit the execution event.
    function _setOutcome(bytes32 id, Outcome result) private {
        StorageSlot.getUint256Slot(outcomeSlot(id)).value = uint256(result);
        // Guarded delivery records the terminal outcome after the external operation completes.
        // forge-lint: disable-next-line(reentrancy-events)
        emit MessageExecuted(id, result);
    }

    /// @notice Records the authenticated closure boundary used to retire receiving for an asset version.
    /// @param id Authenticated source closure ID.
    /// @param boundary Route and its exclusive nonce cutoff.
    event AssetReceivingRetired(bytes32 indexed id, RetirementBoundary boundary);
    /// @notice Records the refund terms for an undelivered asset message below its retired route's nonce cutoff.
    /// @param id Permanently failed asset message ID.
    /// @param entitlement Exact refund terms, bound to source custody and the retirement boundary.
    event RefundEntitlementCreated(bytes32 indexed id, RefundEntitlement entitlement);
    /// @notice Records completed source principal payment to the fixed refund recipient.
    /// @param id Original source message ID.
    /// @param recipient Fixed source refund recipient.
    /// @param amount Principal paid in smallest asset units.
    event PrincipalRefunded(bytes32 indexed id, address indexed recipient, uint256 amount);

    /// @dev Match the proven source closure to the prepared route and store its exclusive nonce cutoff.
    function _retire(RetirementBoundary calldata b, bytes32 provenClosure) internal {
        require(
            b.direction == sourceDirection && b.sourceDomain == sourceDomain && b.outboxInstanceId == sourceInstance
                && boundaryID(b) == provenClosure
                && StorageSlot.getBytes32Slot(assetPreparationSlot(b.sourceDomain, b.assetId, b.mappingVersion)).value
                    == b.mappingCommitment && b.mappingCommitment != 0
                && retired[b.sourceDomain][b.assetId][b.mappingVersion].id == 0,
            InvalidDelivery()
        );
        retired[b.sourceDomain][b.assetId][b.mappingVersion] = RetirementCutoff(provenClosure, b.closeSourceNonce);
        emit AssetReceivingRetired(provenClosure, b);
    }

    /// @dev Deliver principal once or record a refund entitlement for a pre-closure message on a retired route.
    // Reject invalid entries before committing any part of the batch.
    // Guarded delivery records the terminal outcome after the external operation completes.
    // forge-lint: disable-next-item(reentrancy-events, require-revert-in-loop)
    function _deliverAsset(B.Envelope memory e, B.AssetTransfer memory a, AssetRoute memory route, bytes32 id)
        private
        returns (bool, uint256)
    {
        if (outcomes(id) != Outcome.None) return (false, 0);
        RetirementCutoff memory b = retired[e.sourceDomain][a.assetId][a.mappingVersion];
        if (b.id != 0) {
            require(e.sourceNonce < b.exclusiveNonce, InvalidDelivery());
            RefundEntitlement memory entitlement = RefundEntitlement(
                e.sourceDomain,
                id,
                a.assetId,
                a.mappingVersion,
                a.amount,
                a.refundRecipient,
                principalCommitment(e, a, route.commitment, route.assetType),
                b.id
            );
            StorageSlot.getBytes32Slot(entitlementSlot(id)).value = refundCommitment(entitlement);
            _setOutcome(id, Outcome.FailedFinal);
            emit RefundEntitlementCreated(id, entitlement);
        } else {
            if (deliveryPaused) return (false, 0);
            AssetOperation operation = a.direction == B.Direction.EthereumToMetis && route.assetType != NATIVE_METIS
                ? AssetOperation.Mint
                : AssetOperation.Release;
            _deliverPrincipal(_beginDisposition(e, a, route, operation));
            _finishDisposition();
            _setOutcome(id, Outcome.Succeeded);
        }
        return (true, e.sourceFee.amountWei);
    }

    /// @dev Verify remote entitlement against local custody and atomically mark and pay the source refund.
    function _refund(
        bytes calldata raw,
        RefundEntitlement calldata entitlement,
        bytes32 remoteStorageRoot,
        EntitlementProof calldata proof
    ) internal {
        ISourceAssetPrincipal origin = ISourceAssetPrincipal(_registry().source());
        AssetDisposition memory ctx = origin.verifyRefund(raw, entitlement, remoteStorageRoot, proof);
        bytes32 id = entitlement.messageID;
        require(!refundPaid[id], InvalidDelivery());
        AssetRoute memory route = _registry().route(entitlement.assetId, entitlement.mappingVersion);
        refundPaid[id] = true;
        _approvePlan(entitlement.assetId, entitlement.mappingVersion, route.adapter, ctx);
        _refundPrincipal(ctx);
        _finishDisposition();
        emit PrincipalRefunded(id, ctx.refundRecipient, ctx.amount);
    }

    /// @notice Records the mapping commitment prepared for the source domain and asset version.
    /// @param domain Source domain prepared for the route.
    /// @param asset Asset identifier.
    /// @param version Prepared mapping version.
    /// @param commitment Approved mapping commitment.
    event AssetReceivePrepared(
        bytes32 indexed domain, bytes32 indexed asset, uint32 indexed version, bytes32 commitment
    );

    /// @dev Commit receive preparation for a registered mapping and the configured source direction.
    function _prepareAsset(bytes32 domain, bytes32 asset, uint32 version) internal {
        require(domain == sourceDomain, InvalidDelivery());
        AssetRoute memory r = _registry().route(asset, version);
        require((r.directions & (uint8(1) << uint8(sourceDirection))) != 0, InvalidDelivery());
        StorageSlot.Bytes32Slot storage slot = StorageSlot.getBytes32Slot(assetPreparationSlot(domain, asset, version));
        require(slot.value == 0, InvalidDelivery());
        slot.value = r.commitment;
        emit AssetReceivePrepared(domain, asset, version, r.commitment);
    }

    /// @dev Mint or release principal under the active delivery disposition.
    function _deliverPrincipal(AssetDisposition memory ctx) internal virtual;

    /// @dev Pay or remint principal to the original refund recipient under the active disposition.
    function _refundPrincipal(AssetDisposition memory ctx) internal virtual;

    // The Generic development profile admits regular bytecode targets. Read one
    // level of delegation, as Amsterdam does for actual EIP-7702 calls.
    /// @dev Check for target bytecode, following one EIP-7702 delegation when present.
    // Read the three-byte delegation prefix and the following twenty-byte address.
    // forge-lint: disable-next-item(unsafe-typecast)
    function _executable(address target) private view returns (bool) {
        uint256 size = target.code.length;
        if (size != 23) return size != 0;
        bytes32 prefix;
        assembly ("memory-safe") {
            extcodecopy(target, 0, 0, 23)
            prefix := mload(0)
        }
        if (bytes3(prefix) != hex"ef0100") return true;
        return address(bytes20(prefix << 24)).code.length != 0;
    }
}

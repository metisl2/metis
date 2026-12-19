// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {SafeCast} from "@openzeppelin/contracts/utils/math/SafeCast.sol";
import {ReentrancyGuardTransient} from "@openzeppelin/contracts/utils/ReentrancyGuardTransient.sol";
import {EpochIMT} from "../proofs/EpochIMT.sol";
import {NATIVE_METIS, NATIVE_ETH} from "./AssetMappingRegistry.sol";
import {originalOperation} from "./AssetRetirement.sol";
import {BridgeCodec as B} from "./BridgeCodec.sol";

import {AssetEndpoint} from "./AssetEndpoint.sol";
import {StateProof} from "../proofs/StateProof.sol";
import {
    RetirementBoundary,
    RefundEntitlement,
    EntitlementProof,
    Outcome,
    boundaryID,
    closureSlot,
    entitlementSlot,
    outcomeSlot,
    principalCommitment,
    refundCommitment
} from "./AssetRetirement.sol";
import {AssetRoute} from "./AssetMappingRegistry.sol";
import {AssetOperation, AssetDisposition} from "./AssetDisposition.sol";
import {StorageSlot} from "@openzeppelin/contracts/utils/StorageSlot.sol";

/// @notice Appends canonical Generic and asset messages to source-domain epoch trees and accounts for fees and
///         principal.
abstract contract GenericOutbox is ReentrancyGuardTransient, AssetEndpoint {
    using EpochIMT for EpochIMT.Tree;

    /// @notice Bridge direction of this source.
    B.Direction public immutable direction;
    /// @notice Maximum requested target gas for a Generic message.
    uint64 public immutable maxTargetGas;
    /// @notice Maximum Generic payload calldata length in bytes.
    uint64 public immutable maxDataBytes;

    /// @notice Source domain for all epochs.
    bytes32 public immutable sourceDomain;
    /// @notice Outbox instance bound to this domain.
    bytes32 public immutable outboxInstance;

    mapping(bytes32 => bool) internal enabled;
    mapping(bytes32 => bool) internal hasEnabledAsset;
    /// @notice Whether new Generic and asset sends are paused.
    bool public sendingPaused;

    /// @notice Current source fee version. A send must bind this version.
    uint64 public feeVersion;
    /// @notice Base source service fee in wei of the source native currency.
    uint256 public baseFee;
    /// @notice Source fee in wei per canonical envelope byte. Zero on Metis.
    uint256 public bytePrice;
    /// @notice Source fee in wei per billed service gas unit. Zero on Metis.
    uint256 public gasPrice;

    /// @notice Emitted when the owner changes the sending pause.
    /// @param paused New sending pause state.
    event SendingPaused(bool paused);
    /// @notice Records a message's identifier and exact canonical envelope at its source nonce.
    /// @param messageID Appended message identifier.
    /// @param sourceDomain Domain of the source Outbox.
    /// @param sourceNonce Zero-based position across the domain's epochs.
    /// @param envelope Canonical ABI-encoded message bytes.
    event MessageAppended(
        bytes32 indexed messageID, bytes32 indexed sourceDomain, uint64 indexed sourceNonce, bytes envelope
    );
    /// @notice Emitted when the next append seals a full prior epoch.
    /// @param domain Outbox source domain.
    /// @param epoch Index of the sealed epoch.
    /// @param root Final root of the sealed epoch.
    /// @param globalCount Cumulative leaf count at the end of that epoch.
    event EpochSealed(bytes32 indexed domain, uint64 indexed epoch, bytes32 root, uint64 globalCount);
    /// @notice Records the new version and rates of the source fee schedule.
    /// @param sourceDomain Domain selected when the schedule changed.
    /// @param version New fee schedule version.
    /// @param baseFee Base fee in wei.
    /// @param bytePrice Fee in wei per canonical envelope byte.
    /// @param gasPrice Fee in wei per billed service gas unit.
    event FeeConfigUpdated(
        bytes32 indexed sourceDomain, uint64 indexed version, uint256 baseFee, uint256 bytePrice, uint256 gasPrice
    );
    /// @notice The source configuration, send terms, route or outbound operation is invalid.
    error InvalidSend();

    /// @notice Configure the local source domain and Generic message limits.
    /// @param descriptor Source descriptor.
    /// @param maxTargetGas_ Maximum execution gas a new Generic envelope may request at target CALL entry.
    /// @param maxDataBytes_ Maximum length of Generic target calldata.
    constructor(B.SourceDomain memory descriptor, uint64 maxTargetGas_, uint64 maxDataBytes_) {
        require(
            descriptor.sourceChainId == block.chainid && descriptor.outboxInstanceId != 0
                && descriptor.sourceNetworkInstanceId != 0 && descriptor.targetNetworkInstanceId != 0
                && descriptor.messageVersion != 0 && descriptor.commitmentVersion != 0 && maxTargetGas_ != 0,
            InvalidSend()
        );
        sourceDomain = B.domain(descriptor);
        outboxInstance = descriptor.outboxInstanceId;
        direction = descriptor.direction;
        maxTargetGas = maxTargetGas_;
        maxDataBytes = maxDataBytes_;
    }

    /// @dev Record the owner-authorized send pause state.
    function _setSendingPaused(bool paused) internal {
        sendingPaused = paused;
        emit SendingPaused(paused);
    }

    /// @notice Report whether Generic sending was enabled for the current domain.
    /// @dev Sending also requires the separate pause to be clear.
    /// @return Whether Generic sending was enabled.
    function sendEnabled() public view returns (bool) {
        return enabled[sourceDomain];
    }

    /// @dev Initialize the source tree with a fixed epoch capacity.
    function _initializeTree(uint64 capacity) internal {
        EpochIMT.treeAt(sourceDomain).initialize(capacity, 0);
    }

    /// @dev Permanently enable Generic sending for the source domain.
    function _enableGeneric(bytes32 domain) internal {
        require(domain == sourceDomain && !enabled[domain], InvalidSend());
        enabled[domain] = true;
    }

    /// @dev Update the fee rates and advance their version, enforcing fixed fees on Metis.
    function _setFee(uint256 base, uint256 perByte, uint256 perGas) internal {
        require(direction == B.Direction.EthereumToMetis || (perByte == 0 && perGas == 0), InvalidSend());
        ++feeVersion;
        baseFee = base;
        bytePrice = perByte;
        gasPrice = perGas;
        emit FeeConfigUpdated(sourceDomain, feeVersion, base, perByte, perGas);
    }

    /// @notice Read the latest tree commitment for the current domain.
    /// @return root Current epoch root.
    /// @return globalCount Number of leaves appended across all epochs of this domain.
    function checkpoint() external view returns (bytes32 root, uint64 globalCount) {
        EpochIMT.Tree storage tree = EpochIMT.treeAt(sourceDomain);
        return (tree.root, tree.globalCount);
    }

    /// @notice Read the tree commitment and capacity for the source domain.
    /// @param domain Source domain.
    /// @return root Current epoch root for the domain.
    /// @return globalCount Number of leaves across all epochs for the domain.
    /// @return capacity Maximum leaves in an epoch.
    function checkpointFor(bytes32 domain) external view returns (bytes32 root, uint64 globalCount, uint64 capacity) {
        require(domain == sourceDomain, InvalidSend());
        EpochIMT.Tree storage tree = EpochIMT.treeAt(domain);
        return (tree.root, tree.globalCount, tree.capacity);
    }

    /// @notice Read a sealed epoch root for the supplied domain.
    /// @param domain Configured source domain.
    /// @param epoch Index of an already sealed epoch.
    /// @return Historical epoch root.
    function sealedRoot(bytes32 domain, uint64 epoch) external view returns (bytes32) {
        require(domain == sourceDomain, InvalidSend());
        EpochIMT.Tree storage tree = EpochIMT.treeAt(domain);
        require(tree.globalCount != 0 && epoch < (tree.globalCount - 1) / tree.capacity, InvalidSend());
        return tree.sealedRoots[epoch];
    }

    /// @notice Quote the fee and version for submitting a Generic call.
    /// @dev The quote can be read while sending is disabled or paused.
    /// @param target Destination call address.
    /// @param data Destination calldata.
    /// @param targetGasLimit Requested call gas on the destination chain.
    /// @return domain Current source domain.
    /// @return amountWei Required source fee in wei.
    /// @return version Current fee schedule version.
    /// @return canonicalMessageBytes Billed envelope bytes, or zero for a fixed Metis fee.
    /// @return serviceGasUnits Billed gas units, or zero for a fixed Metis fee.
    function quoteGenericFee(address target, bytes calldata data, uint64 targetGasLimit)
        external
        view
        returns (
            bytes32 domain,
            uint256 amountWei,
            uint64 version,
            uint64 canonicalMessageBytes,
            uint64 serviceGasUnits
        )
    {
        B.Envelope memory e = _genericEnvelope(target, data, targetGasLimit);
        return (
            sourceDomain,
            e.sourceFee.amountWei,
            e.sourceFee.feeVersion,
            e.sourceFee.canonicalMessageBytes,
            e.sourceFee.serviceGasUnits
        );
    }

    /// @dev Build and price a Generic envelope at the current domain and next nonce.
    function _genericEnvelope(address target, bytes calldata data, uint64 targetGasLimit)
        private
        view
        returns (B.Envelope memory e)
    {
        require(
            target != address(0) && data.length <= maxDataBytes && targetGasLimit <= maxTargetGas && feeVersion != 0,
            InvalidSend()
        );
        e = B.Envelope(
            sourceDomain,
            EpochIMT.treeAt(sourceDomain).globalCount,
            msg.sender,
            B.MessageType.GenericCall,
            B.SourceFee(feeVersion, baseFee, 0, 0),
            abi.encode(B.GenericCall(target, data, targetGasLimit))
        );
        _price(e, targetGasLimit);
    }

    /// @dev Add Ethereum byte and gas charges to the envelope's base fee.
    function _price(B.Envelope memory e, uint64 units) private view {
        if (direction == B.Direction.EthereumToMetis) {
            uint64 size = SafeCast.toUint64(abi.encode(e).length);
            e.sourceFee.canonicalMessageBytes = size;
            e.sourceFee.serviceGasUnits = units;
            e.sourceFee.amountWei += bytePrice * size + gasPrice * units;
        }
    }

    /// @notice Pay the exact source fee and append a Generic message.
    /// @param target Destination call address.
    /// @param data Destination calldata.
    /// @param targetGasLimit Gas requested for the target call.
    /// @param expectedSourceDomain Domain returned by the source quote.
    /// @param expectedFeeVersion Fee version returned by the source quote.
    /// @return id Appended message identifier.
    function sendGeneric(
        address target,
        bytes calldata data,
        uint64 targetGasLimit,
        bytes32 expectedSourceDomain,
        uint64 expectedFeeVersion
    ) external payable nonReentrant returns (bytes32 id) {
        require(
            sendEnabled() && !sendingPaused && expectedSourceDomain == sourceDomain && expectedFeeVersion == feeVersion,
            InvalidSend()
        );
        B.Envelope memory e = _genericEnvelope(target, data, targetGasLimit);
        require(msg.value == e.sourceFee.amountWei, InvalidSend());
        return _append(e);
    }

    /// @dev Collect the fee and append the canonical message leaf, sealing a full prior epoch if needed.
    function _append(B.Envelope memory e) private returns (bytes32 id) {
        bytes memory canonical = abi.encode(e);
        id = B.messageID(e);
        _collectFee(id, e.sourceFee.amountWei);
        EpochIMT.Tree storage tree = EpochIMT.treeAt(e.sourceDomain);
        uint64 count = tree.globalCount;
        if (count != 0 && count % tree.capacity == 0) {
            emit EpochSealed(e.sourceDomain, count / tree.capacity - 1, tree.root, count);
        }
        tree.append(B.leaf(canonical));
        emit MessageAppended(id, e.sourceDomain, count, canonical);
    }

    /// @dev Locate the storage slot committing to source enablement for a given mapping.
    function _assetEnabledSlot(bytes32 domain, bytes32 asset, uint32 version)
        internal
        pure
        returns (StorageSlot.Bytes32Slot storage)
    {
        return StorageSlot.getBytes32Slot(
            keccak256(abi.encode(keccak256("METIS_ASSET_SEND_ENABLED_V1"), domain, asset, version))
        );
    }

    /// @notice Records the approved mapping commitment enabled for a source domain.
    /// @param domain Source domain enabled for the route.
    /// @param asset Asset identifier.
    /// @param version Enabled mapping version.
    /// @param commitment Approved mapping commitment.
    event AssetSendEnabled(bytes32 indexed domain, bytes32 indexed asset, uint32 indexed version, bytes32 commitment);

    /// @dev Enable an asset mapping after its remote commitment matches the local route.
    function _enableAsset(bytes32 domain, bytes32 asset, uint32 version, bytes32 commitment) internal {
        require(domain == sourceDomain, InvalidSend());
        AssetRoute memory r = _registry().route(asset, version);
        require(
            r.commitment == commitment && r.directions & (uint8(1) << uint8(direction)) != 0
                && _assetEnabledSlot(domain, asset, version).value == 0,
            InvalidSend()
        );
        _assetEnabledSlot(domain, asset, version).value = commitment;
        hasEnabledAsset[domain] = true;
        emit AssetSendEnabled(domain, asset, version, commitment);
    }

    /// @notice Read the source principal commitment associated with a message.
    /// @param id Asset message identifier.
    /// @return Principal commitment, or zero if absent.
    function sourceAssetCommitment(bytes32 id) public view returns (bytes32) {
        return _principalSlot(id).value;
    }

    /// @dev Locate the source principal commitment slot for a message.
    function _principalSlot(bytes32 id) private pure returns (StorageSlot.Bytes32Slot storage) {
        return StorageSlot.getBytes32Slot(keccak256(abi.encode(keccak256("METIS_SOURCE_PRINCIPAL_SLOT_V1"), id)));
    }

    /// @dev Build an asset envelope and price it using the registered route's service gas units.
    function _assetEnvelope(B.AssetTransfer memory a, AssetRoute memory r) private view returns (B.Envelope memory e) {
        require(
            a.amount != 0 && a.recipient != address(0) && a.refundRecipient != address(0) && feeVersion != 0,
            InvalidSend()
        );
        e = B.Envelope(
            sourceDomain,
            EpochIMT.treeAt(sourceDomain).globalCount,
            msg.sender,
            B.MessageType.AssetTransfer,
            B.SourceFee(feeVersion, baseFee, 0, 0),
            abi.encode(a)
        );
        _price(e, r.serviceGasUnits);
    }

    /// @notice Quote the current source fee and mapping commitment for an asset transfer.
    /// @dev The quote uses placeholder payees. Actual sending also checks enablement, pause, closure and payees.
    /// @param assetId Asset identifier.
    /// @param version Registered mapping version.
    /// @return domain Current source domain.
    /// @return mappingCommitment Commitment to the approved route.
    /// @return fee Version, amount and billed units of the source fee.
    function quoteAssetFee(bytes32 assetId, uint32 version)
        external
        view
        returns (bytes32 domain, bytes32 mappingCommitment, B.SourceFee memory fee)
    {
        B.AssetTransfer memory a = B.AssetTransfer(assetId, version, direction, 1, address(this), address(this));
        AssetRoute memory r = _checkedRoute(a);
        return (sourceDomain, r.commitment, _assetEnvelope(a, r).sourceFee);
    }

    /// @notice Lock or burn exact source principal, pay the source fee and append an asset message.
    /// @dev Supply exactly the source fee in msg.value, plus principal when the source asset is native.
    /// @param assetId Asset identifier.
    /// @param version Mapping version enabled for sending and still open on the current source domain.
    /// @param amount Positive principal in smallest asset units.
    /// @param recipient Destination principal recipient.
    /// @param refundRecipient Source principal recipient if refunded.
    /// @param expectedSourceDomain Domain returned by the source quote.
    /// @param expectedFeeVersion Fee version returned by the source quote.
    /// @return id Appended message identifier.
    function sendAsset(
        bytes32 assetId,
        uint32 version,
        uint256 amount,
        address recipient,
        address refundRecipient,
        bytes32 expectedSourceDomain,
        uint64 expectedFeeVersion
    ) external payable nonReentrant returns (bytes32 id) {
        require(
            !sendingPaused && expectedSourceDomain == sourceDomain && expectedFeeVersion == feeVersion, InvalidSend()
        );
        B.AssetTransfer memory a = B.AssetTransfer(assetId, version, direction, amount, recipient, refundRecipient);
        AssetRoute memory r = _checkedRoute(a);
        require(
            _assetEnabledSlot(sourceDomain, assetId, version).value == r.commitment
                && StorageSlot.getBytes32Slot(closureSlot(sourceDomain, assetId, version)).value == 0,
            InvalidSend()
        );

        B.Envelope memory e = _assetEnvelope(a, r);
        bool native = direction == B.Direction.EthereumToMetis ? r.assetType == NATIVE_ETH : r.assetType == NATIVE_METIS;
        require(msg.value == e.sourceFee.amountWei + (native ? amount : 0), InvalidSend());
        AssetOperation operation = originalOperation(direction, r.assetType);
        AssetDisposition memory ctx = _beginDisposition(e, a, r, operation);
        _takePrincipal(ctx);
        _finishDisposition();
        id = _append(e);
        _principalSlot(id).value = principalCommitment(e, a, r.commitment, r.assetType);
    }

    /// @notice Records the permanent closure and exclusive nonce boundary for an asset version and domain.
    /// @param id Committed retirement boundary ID.
    /// @param boundary Closed route and first excluded source nonce.
    event AssetSendingClosed(bytes32 indexed id, RetirementBoundary boundary);

    /// @dev Commit the next nonce as the closure cutoff, requiring a live compatible replacement for Metis-to-Ethereum.
    function _closeAssetSending(bytes32 domain, bytes32 asset, uint32 version, uint32 successor) internal {
        require(domain == sourceDomain, InvalidSend());
        AssetRoute memory r = _registry().route(asset, version);
        StorageSlot.Bytes32Slot storage closed = StorageSlot.getBytes32Slot(closureSlot(domain, asset, version));
        require(_assetEnabledSlot(domain, asset, version).value == r.commitment && closed.value == 0, InvalidSend());
        if (direction == B.Direction.MetisToEthereum) {
            AssetRoute memory replacement = _registry().route(asset, successor);
            require(
                successor != version && replacement.token == r.token && replacement.l1Escrow == r.l1Escrow
                    && _assetEnabledSlot(domain, asset, successor).value == replacement.commitment
                    && StorageSlot.getBytes32Slot(closureSlot(domain, asset, successor)).value == 0,
                InvalidSend()
            );
        }
        RetirementBoundary memory boundary = RetirementBoundary(
            domain, outboxInstance, asset, version, r.commitment, direction, EpochIMT.treeAt(domain).globalCount
        );
        closed.value = boundaryID(boundary);
        emit AssetSendingClosed(closed.value, boundary);
    }

    /// @notice Match the original asset send to a proven destination failure and refund entitlement.
    /// @dev The caller supplies an already authenticated destination storage root.
    /// @param raw Canonical original source asset envelope.
    /// @param entitlement Terms recorded by the destination.
    /// @param remoteStorageRoot Authenticated destination Dispatcher storage root.
    /// @param proof Storage openings for the terminal outcome and entitlement.
    /// @return ctx Exact principal refund disposition.
    function verifyRefund(
        bytes calldata raw,
        RefundEntitlement calldata entitlement,
        bytes32 remoteStorageRoot,
        EntitlementProof calldata proof
    ) external view returns (AssetDisposition memory ctx) {
        AssetRoute memory r = _registry().route(entitlement.assetId, entitlement.mappingVersion);
        (B.Envelope memory e, B.AssetTransfer memory a) =
            B.decodeSourceAsset(raw, entitlement.sourceDomain, direction, r.serviceGasUnits);
        bytes32 id = B.messageID(e);
        require(
            entitlement.messageID == id && entitlement.assetId == a.assetId
                && entitlement.mappingVersion == a.mappingVersion && entitlement.amount == a.amount
                && entitlement.refundRecipient == a.refundRecipient
                && entitlement.sourceAssetCommitment == principalCommitment(e, a, r.commitment, r.assetType)
                && sourceAssetCommitment(id) == entitlement.sourceAssetCommitment,
            InvalidSend()
        );
        (, uint256 terminal) = StateProof.storageSlot(remoteStorageRoot, outcomeSlot(id), proof.terminal);
        (, uint256 value) = StateProof.storageSlot(remoteStorageRoot, entitlementSlot(id), proof.entitlement);
        require(
            terminal == uint256(Outcome.FailedFinal) && bytes32(value) == refundCommitment(entitlement), InvalidSend()
        );
        AssetOperation op = originalOperation(direction, r.assetType) == AssetOperation.Lock
            ? AssetOperation.RefundLock
            : AssetOperation.RestoreBurn;
        ctx = AssetDisposition(
            id,
            entitlement.sourceDomain,
            e.sourceNonce,
            r.commitment,
            op,
            r.token,
            a.refundRecipient,
            a.amount,
            a.recipient,
            a.refundRecipient
        );
    }

    /// @dev Lock or burn the principal specified by the active source disposition.
    function _takePrincipal(AssetDisposition memory ctx) internal virtual;

    /// @dev Collect the exact service fee in the native currency of the source chain.
    function _collectFee(bytes32 messageID, uint256 amount) internal virtual;
}

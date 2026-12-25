// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {
    IDispatcher,
    IGenericCaller,
    IGenericCallerFactory,
    IRegistry,
    IEscrow,
    IRepresentation,
    IReserve,
    SourceDomain,
    Envelope,
    MessageType,
    GenericCall,
    AssetTransfer,
    AssetKind,
    Direction,
    MessageRange,
    MessageResult,
    ReceiveRoute,
    ReceiveStatus,
    ResultCode,
    Payout
} from "./Bridge.sol";
import {BridgeOwner} from "./BridgeOwner.sol";
import {PrincipalAuthority, Principal} from "./Principal.sol";
import {BridgeCodec as B} from "./BridgeCodec.sol";
import {EpochIMT} from "../proofs/EpochIMT.sol";
import {OutboxStorage} from "../proofs/OutboxStorage.sol";
import {LEGACY_TOKEN_CONTROLLER} from "../../l2/bridge/LegacyTokenController.sol";

abstract contract GenericDelivery is IDispatcher, BridgeOwner, PrincipalAuthority {
    // Historical storage openings depend on this order and the enum encodings.
    mapping(bytes32 => MessageResult) public result;
    mapping(bytes32 => mapping(bytes32 => ReceiveRoute)) public receiveRoute;
    mapping(bytes32 => bool) public genericPrepared;
    mapping(uint64 => mapping(bytes32 => bytes32)) public authenticatedRoots;
    bool public paused;

    bytes32 public immutable sourceDomain;
    uint64 public immutable epochCapacity;
    IGenericCallerFactory public immutable factory;
    IRegistry public immutable registry;
    address public immutable escrow;
    bool internal immutable deposit;
    bytes32 private transient activeID;
    address private transient activeCaller;
    bytes32 private transient activeCommitment;

    constructor(
        address admin,
        SourceDomain memory source,
        uint64 capacity,
        IGenericCallerFactory f,
        IRegistry r,
        address l1Escrow
    ) BridgeOwner(admin) {
        require(
            source.targetChainId == block.chainid && source.sourceNetworkInstanceId != 0
                && source.targetNetworkInstanceId != 0 && source.outboxInstanceId != 0 && source.sourceChainId != 0
                && capacity != 0 && capacity <= EpochIMT.MAX_CAPACITY && address(f) != address(0)
                && address(r) != address(0) && l1Escrow != address(0),
            InvalidDelivery()
        );
        sourceDomain = B.domain(source);
        epochCapacity = capacity;
        factory = f;
        registry = r;
        escrow = l1Escrow;
        deposit = source.direction == Direction.EthereumToMetis;
    }

    function pauseDelivery(bool value) external onlyOwner {
        paused = value;
        emit DeliveryPaused(value);
    }

    // The owner check only reads state and runs before entering the guard.
    // forge-lint: disable-next-line(non-reentrant-not-first)
    function setMessageDisabled(bytes32 id, bool value) external onlyOwner nonReentrant {
        require(result[id].code == (value ? ResultCode.None : ResultCode.Disabled), InvalidDelivery());
        result[id].code = value ? ResultCode.Disabled : ResultCode.None;
        emit MessageDisabled(id, value);
    }

    function _prepareGeneric() internal {
        require(!genericPrepared[sourceDomain], InvalidRoute());
        genericPrepared[sourceDomain] = true;
        emit GenericPrepared(sourceDomain);
    }

    function _prepareAsset(bytes32 c) internal {
        require(receiveRoute[sourceDomain][c].status == ReceiveStatus.Unprepared, InvalidRoute());
        Principal.resolve(registry, c, deposit);
        receiveRoute[sourceDomain][c].status = ReceiveStatus.Prepared;
        emit ReceiveRouteChanged(c, ReceiveStatus.Prepared, 0);
    }

    function _retire(bytes32 c, uint256 word) internal {
        require(receiveRoute[sourceDomain][c].status == ReceiveStatus.Prepared, InvalidRoute());
        uint64 cutoff = OutboxStorage.closed(word);
        receiveRoute[sourceDomain][c] = ReceiveRoute(ReceiveStatus.Retired, cutoff);
        emit ReceiveRouteChanged(c, ReceiveStatus.Retired, cutoff);
    }

    function _authenticate(OutboxStorage.Claim memory claim, bytes calldata proof) internal virtual;

    // Floor to the first nonce of the epoch. Any invalid leaf rejects the entire range.
    function _verify(MessageRange calldata part) private {
        uint64 r = part.rootCount;
        // forge-lint: disable-next-line(require-revert-in-loop)
        require(r != 0, InvalidDelivery());
        // forge-lint: disable-next-line(divide-before-multiply)
        uint64 base = ((r - 1) / epochCapacity) * epochCapacity;
        // forge-lint: disable-next-item(require-revert-in-loop)
        require(
            part.startNonce >= base && part.startNonce < r && part.messages.length != 0
                && part.messages.length <= r - part.startNonce,
            InvalidDelivery()
        );
        bytes32[] memory leaves = new bytes32[](part.messages.length);
        // forge-lint: disable-next-item(require-revert-in-loop)
        for (uint64 i; i < leaves.length; ++i) {
            Envelope calldata e = part.messages[i];
            uint64 nonce = part.startNonce + i;
            if (e.messageType == MessageType.GenericCall) {
                require(genericPrepared[sourceDomain], InvalidRoute());
                B.genericAction(e.payload);
            } else {
                require(e.messageType == MessageType.AssetTransfer, InvalidDelivery());
                AssetTransfer memory t = B.assetAction(e.payload);
                Principal.Asset memory a = Principal.resolve(registry, t.mappingCommitment, deposit);
                Principal.validatePayees(a.kind, t, deposit, escrow);
                ReceiveRoute memory route = receiveRoute[sourceDomain][t.mappingCommitment];
                require(
                    route.status == ReceiveStatus.Prepared
                        || (route.status == ReceiveStatus.Retired && nonce < route.cutoff),
                    InvalidRoute()
                );
            }
            leaves[i] = B.messageID(sourceDomain, nonce, e);
        }
        bytes32 root = EpochIMT.rangeRoot(r - base, part.startNonce - base, leaves, part.auxiliaryHashes);
        if (authenticatedRoots[r][root] == 0) {
            _authenticate(OutboxStorage.Claim(sourceDomain, epochCapacity, r, root), part.rootProof);
            authenticatedRoots[r][root] = keccak256(part.rootProof);
        }
    }

    // Invalid ranges and failed calls revert the batch. Strict delivery also rejects skips.
    function executeMessages(MessageRange[] calldata ranges, uint64 gasFloor, bool requireAll) external nonReentrant {
        require(ranges.length != 0 && ranges.length <= 32, InvalidDelivery());
        for (uint256 i; i < ranges.length; ++i) {
            MessageRange calldata cur = ranges[i];
            _verify(cur);
            for (uint256 j; j < i; ++j) {
                MessageRange calldata other = ranges[j];
                // forge-lint: disable-next-item(require-revert-in-loop)
                require(
                    cur.startNonce + cur.messages.length <= other.startNonce
                        || other.startNonce + other.messages.length <= cur.startNonce,
                    InvalidDelivery()
                );
            }
        }
        for (uint256 i; i < ranges.length; ++i) {
            MessageRange calldata cur = ranges[i];
            for (uint64 j; j < cur.messages.length; ++j) {
                bool delivered = _deliver(cur.startNonce + j, cur.messages[j], gasFloor);
                // forge-lint: disable-next-line(require-revert-in-loop)
                require(delivered || !requireAll, InvalidDelivery());
            }
        }
    }

    function _pending(ResultCode code) private pure returns (bool) {
        return code == ResultCode.None || code == ResultCode.Disabled;
    }

    // The guarded batch records success only after the call or payout succeeds.
    function _deliver(uint64 nonce, Envelope calldata e, uint64 gasFloor) private returns (bool) {
        bytes32 id = B.messageID(sourceDomain, nonce, e);
        ResultCode code = result[id].code;
        if (!_pending(code)) return false;
        if (e.messageType == MessageType.AssetTransfer) {
            AssetTransfer memory t = abi.decode(e.payload, (AssetTransfer));
            ReceiveRoute memory route = receiveRoute[sourceDomain][t.mappingCommitment];
            if (route.status == ReceiveStatus.Retired) {
                _cancel(id, ResultCode.CancelledByRetirement, route.cutoff);
                return false;
            }
            if (paused || code == ResultCode.Disabled) return false;
            _pay(id, Payout.Delivery, t);
        } else {
            if (paused || code == ResultCode.Disabled) return false;
            GenericCall memory g = B.genericAction(e.payload);
            if (!isExecutableTarget(g.target)) return false;
            _call(id, e.sourceSender, g, g.targetGas > gasFloor ? g.targetGas : gasFloor);
        }
        result[id].code = ResultCode.Succeeded;
        // forge-lint: disable-next-line(reentrancy-events)
        emit MessageExecuted(id);
        return true;
    }

    function cancelAsset(MessageRange calldata one) external nonReentrant {
        require(
            one.messages.length == 1 && one.messages[0].messageType == MessageType.AssetTransfer, InvalidCancellation()
        );
        _verify(one);
        Envelope calldata e = one.messages[0];
        bytes32 id = B.messageID(sourceDomain, one.startNonce, e);
        require(_pending(result[id].code), InvalidCancellation());
        AssetTransfer memory t = abi.decode(e.payload, (AssetTransfer));
        ReceiveRoute memory route = receiveRoute[sourceDomain][t.mappingCommitment];
        if (route.status == ReceiveStatus.Retired) {
            _cancel(id, ResultCode.CancelledByRetirement, route.cutoff);
        } else {
            require(msg.sender == t.recipient, InvalidCancellation());
            _cancel(id, ResultCode.CancelledByRecipient, 0);
        }
    }

    // Guarded cancellation records the terminal result before emitting.
    function _cancel(bytes32 id, ResultCode code, uint64 cutoff) private {
        result[id] = MessageResult(code, cutoff);
        // forge-lint: disable-next-line(reentrancy-events)
        emit AssetCancelled(id, code, cutoff);
    }

    // A refund is final only after the guarded payout succeeds.
    function _refund(bytes32 id, AssetTransfer calldata t) internal {
        _pay(id, Payout.Refund, t);
        // forge-lint: disable-next-line(reentrancy-events)
        emit PrincipalRefunded(id, t.refundRecipient, t.amount);
    }

    // Each guarded delivery consumes a single payout authorization before recording success.
    function _pay(bytes32 id, Payout purpose, AssetTransfer memory t) private {
        Principal.Asset memory a =
            Principal.resolve(registry, t.mappingCommitment, purpose == Payout.Delivery ? deposit : !deposit);
        if (!deposit) {
            bool eth = a.kind == AssetKind.ETH;
            _authorize(
                escrow,
                Principal.payout(
                    eth ? IEscrow.payETH.selector : IEscrow.payERC20.selector, id, purpose, a.underlying, t
                )
            );
            // forge-lint: disable-next-line(calls-loop, reentrancy-no-eth)
            if (eth) IEscrow(escrow).payETH(id, purpose, t);
            // forge-lint: disable-next-line(calls-loop, reentrancy-no-eth)
            else IEscrow(escrow).payERC20(id, purpose, t);
        } else if (a.kind == AssetKind.METIS) {
            _authorize(
                a.representation, Principal.payout(IReserve.payNative.selector, id, purpose, a.representation, t)
            );
            // forge-lint: disable-next-line(calls-loop, reentrancy-no-eth)
            IReserve(a.representation).payNative(id, purpose, t);
        } else {
            address fund = a.kind == AssetKind.Legacy ? LEGACY_TOKEN_CONTROLLER : a.representation;
            _authorize(
                fund, Principal.payout(IRepresentation.mintBridgeAsset.selector, id, purpose, a.representation, t)
            );
            // forge-lint: disable-next-line(calls-loop, reentrancy-no-eth)
            IRepresentation(fund).mintBridgeAsset(id, purpose, t);
        }
        _consumed();
    }

    function activeGenericCall() external view returns (bytes32, address, bytes32) {
        return (activeID, activeCaller, activeCommitment);
    }

    // Guarded batch execution verifies the caller and requires each target call to succeed.
    function _call(bytes32 id, address sender, GenericCall memory g, uint64 effective) private {
        // forge-lint: disable-next-line(calls-loop)
        address predicted = factory.callerAddress(sourceDomain, sender);
        activeID = id;
        activeCaller = predicted;
        activeCommitment = B.callHash(id, B.sourceKey(sourceDomain, sender), g.target, g.data, effective);
        // forge-lint: disable-next-line(calls-loop, reentrancy-no-eth, require-revert-in-loop)
        require(factory.getOrCreate(sourceDomain, sender) == predicted, InvalidDelivery());
        // forge-lint: disable-next-line(calls-loop, reentrancy-no-eth)
        IGenericCaller(predicted).execute(g.target, g.data, effective);
        activeID = 0;
        activeCaller = address(0);
        activeCommitment = 0;
    }

    function _precompile(address target) private pure returns (bool) {
        return (uint160(target) >= 1 && uint160(target) <= 17) || uint160(target) == 0x100;
    }

    // Extract the three-byte delegation marker and the following twenty-byte address.
    function isExecutableTarget(address target) public view returns (bool) {
        if (_precompile(target)) return true;
        uint256 size = target.code.length;
        if (size != 23) return size != 0;
        bytes32 prefix;
        assembly ("memory-safe") {
            extcodecopy(target, 0, 0, 23)
            prefix := mload(0)
        }
        // forge-lint: disable-next-line(unsafe-typecast)
        if (bytes3(prefix) != hex"ef0100") return true;
        // forge-lint: disable-next-line(unsafe-typecast)
        address delegated = address(bytes20(prefix << 24));
        return !_precompile(delegated) && delegated.code.length != 0;
    }
}

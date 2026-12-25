// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {IERC20} from "@openzeppelin/contracts/token/ERC20/IERC20.sol";
import {
    IOutbox,
    IRegistry,
    IRepresentation,
    IReserve,
    IEscrow,
    SourceDomain,
    Envelope,
    MessageType,
    AssetKind,
    AssetTransfer,
    Direction,
    SendRoute,
    SendStatus,
    DebitStatus
} from "./Bridge.sol";
import {BridgeCodec as B} from "./BridgeCodec.sol";
import {BridgeOwner} from "./BridgeOwner.sol";
import {Principal, PrincipalAuthority} from "./Principal.sol";
import {EpochIMT} from "../proofs/EpochIMT.sol";
import {OutboxStorage} from "../proofs/OutboxStorage.sol";
import {LEGACY_TOKEN_CONTROLLER} from "../../l2/bridge/LegacyTokenController.sol";

abstract contract GenericOutbox is IOutbox, BridgeOwner, PrincipalAuthority {
    using EpochIMT for EpochIMT.Tree;
    // Proof-bearing mappings occupy slots 0 through 3 on both chains.
    mapping(bytes32 => EpochIMT.Tree) internal trees;
    mapping(bytes32 => mapping(bytes32 => SendRoute)) public sendRoute;
    mapping(bytes32 => bool) public genericEnabled;
    mapping(bytes32 => DebitStatus) public debit;
    bool public paused;
    uint64 public feeVersion;
    uint64 public maxTargetGas;
    uint64 public maxDataBytes;

    bytes32 public immutable sourceDomain;
    bool internal immutable deposit;
    address public immutable escrow;
    IRegistry public immutable registry;
    address public immutable vault;
    address public immutable dispatcher;

    constructor(
        address admin,
        SourceDomain memory d,
        IRegistry r,
        address l1Escrow,
        address operations,
        address localDispatcher
    ) BridgeOwner(admin) {
        require(
            d.sourceChainId == block.chainid && d.targetChainId != 0 && d.sourceNetworkInstanceId != 0
                && d.targetNetworkInstanceId != 0 && d.outboxInstanceId != 0 && address(r) != address(0)
                && l1Escrow != address(0) && operations != address(0) && localDispatcher != address(0),
            InvalidSend()
        );
        sourceDomain = B.domain(d);
        deposit = d.direction == Direction.EthereumToMetis;
        registry = r;
        escrow = l1Escrow;
        vault = operations;
        dispatcher = localDispatcher;
    }

    function _init(uint64 capacity, uint64 gasLimit, uint64 byteLimit) internal {
        trees[sourceDomain].initialize(capacity);
        _limits(gasLimit, byteLimit);
    }

    function checkpoint() external view returns (bytes32, uint64, uint64) {
        EpochIMT.Tree storage tree = trees[sourceDomain];
        return (tree.root(), tree.globalCount, tree.capacity);
    }

    function sealedRoot(uint64 epoch) external view returns (bytes32) {
        return trees[sourceDomain].sealedRoot(epoch);
    }

    function _limits(uint64 gasLimit, uint64 byteLimit) private {
        require(gasLimit != 0, InvalidSend());
        maxTargetGas = gasLimit;
        maxDataBytes = byteLimit;
        emit GenericLimitsChanged(gasLimit, byteLimit);
    }

    function setGenericLimits(uint64 gasLimit, uint64 byteLimit) external onlyOwner {
        _limits(gasLimit, byteLimit);
    }

    function pauseSending(bool value) external onlyOwner {
        paused = value;
        emit SendingPaused(value);
    }

    function setAssetSendingPaused(bytes32 c, bool value) external onlyOwner {
        SendRoute storage route = sendRoute[sourceDomain][c];
        require(route.status == (value ? SendStatus.Enabled : SendStatus.Paused), InvalidRoute());
        route.status = value ? SendStatus.Paused : SendStatus.Enabled;
        emit SendRouteChanged(c, route.status, 0);
    }

    function _enableGeneric(uint256 word) internal {
        require(word == 1 && !genericEnabled[sourceDomain], InvalidRoute());
        genericEnabled[sourceDomain] = true;
        emit GenericEnabled(sourceDomain);
    }

    function _enableAsset(bytes32 c, uint256 word) internal {
        require(word == 1 && sendRoute[sourceDomain][c].status == SendStatus.Disabled, InvalidRoute());
        Principal.resolve(registry, c, deposit);
        sendRoute[sourceDomain][c].status = SendStatus.Enabled;
        emit SendRouteChanged(c, SendStatus.Enabled, 0);
    }

    function _close(bytes32 c) internal {
        SendRoute storage route = sendRoute[sourceDomain][c];
        require(route.status == SendStatus.Enabled || route.status == SendStatus.Paused, InvalidRoute());
        route.status = SendStatus.Closed;
        route.cutoff = trees[sourceDomain].globalCount;
        emit SendRouteChanged(c, SendStatus.Closed, route.cutoff);
    }

    function _genericFee(uint64 targetGas, uint256 length) internal view virtual returns (uint256);
    function _assetFee() internal view virtual returns (uint256);

    function quoteGeneric(uint64 targetGas, uint256 length) public view returns (bytes32, uint64, uint256, bool, bool) {
        require(targetGas > 0 && targetGas <= maxTargetGas && length <= maxDataBytes, InvalidSend());
        return (sourceDomain, feeVersion, _genericFee(targetGas, length), genericEnabled[sourceDomain], paused);
    }

    function _asset(AssetTransfer calldata t) private view returns (Principal.Asset memory a) {
        a = Principal.resolve(registry, t.mappingCommitment, deposit);
        Principal.validatePayees(a.kind, t, deposit, escrow);
    }

    function _native(AssetKind kind) private view returns (bool) {
        return deposit ? kind == AssetKind.ETH : kind == AssetKind.METIS;
    }

    function quoteAsset(AssetTransfer calldata t)
        external
        view
        returns (bytes32, uint64, uint256, uint256, address, address, SendStatus, bool)
    {
        Principal.Asset memory a = _asset(t);
        bool native = _native(a.kind);
        uint256 fee = _assetFee();
        return (
            sourceDomain,
            feeVersion,
            fee,
            native ? fee + t.amount : fee,
            native ? address(0) : (deposit ? a.underlying : a.representation),
            native ? address(0) : (deposit ? escrow : address(this)),
            sendRoute[sourceDomain][t.mappingCommitment].status,
            paused
        );
    }

    function _admit(bytes32 expected, uint64 version) private view returns (uint64 nonce) {
        require(!paused && expected == sourceDomain && version == feeVersion && version != 0, InvalidSend());
        nonce = trees[sourceDomain].globalCount;
        require(nonce < type(uint64).max, InvalidSend());
    }

    function sendGeneric(address target, bytes calldata data, uint64 targetGas, bytes32 expected, uint64 version)
        external
        payable
        nonReentrant
        returns (bytes32 id)
    {
        uint64 nonce = _admit(expected, version);
        (,, uint256 fee, bool enabled,) = quoteGeneric(targetGas, data.length);
        require(enabled && target != address(0) && msg.value == fee, InvalidSend());
        Envelope memory e = Envelope(msg.sender, MessageType.GenericCall, abi.encode(target, data, targetGas));
        id = B.messageID(sourceDomain, nonce, e);
        _append(id, nonce, e, version, fee);
    }

    function sendAsset(AssetTransfer calldata t, bytes32 expected, uint64 version)
        external
        payable
        nonReentrant
        returns (bytes32 id)
    {
        uint64 nonce = _admit(expected, version);
        require(sendRoute[sourceDomain][t.mappingCommitment].status == SendStatus.Enabled, InvalidRoute());
        Principal.Asset memory a = _asset(t);
        uint256 fee = _assetFee();
        require(msg.value == (_native(a.kind) ? fee + t.amount : fee), InvalidSend());
        Envelope memory e = Envelope(msg.sender, MessageType.AssetTransfer, abi.encode(t));
        id = B.messageID(sourceDomain, nonce, e);
        _take(id, t, a);
        _append(id, nonce, e, version, fee);
    }

    // The registered native reserve receives exactly the authorized principal.
    function _take(bytes32 id, AssetTransfer calldata t, Principal.Asset memory a) private {
        bytes32 c = t.mappingCommitment;
        uint256 amount = t.amount;
        if (deposit) {
            bool eth = a.kind == AssetKind.ETH;
            _authorize(
                escrow,
                Principal.debit(
                    eth ? IEscrow.lockETH.selector : IEscrow.lockERC20.selector, id, c, a.underlying, msg.sender, amount
                )
            );
            if (eth) IEscrow(escrow).lockETH{value: amount}(id, c, msg.sender, amount);
            else IEscrow(escrow).lockERC20(id, c, msg.sender, amount);
        } else if (a.kind == AssetKind.METIS) {
            _authorize(
                a.representation,
                Principal.debit(IReserve.lockNative.selector, id, c, a.representation, msg.sender, amount)
            );
            // forge-lint: disable-next-line(arbitrary-send-eth)
            IReserve(a.representation).lockNative{value: amount}(id, c, msg.sender, amount);
        } else {
            address fund = a.representation;
            if (a.kind == AssetKind.Legacy) {
                Principal.transferExact(IERC20(a.representation), msg.sender, address(this), amount);
                fund = LEGACY_TOKEN_CONTROLLER;
            }
            _authorize(
                fund,
                Principal.debit(IRepresentation.burnBridgeAsset.selector, id, c, a.representation, msg.sender, amount)
            );
            IRepresentation(fund).burnBridgeAsset(id, c, msg.sender, amount);
        }
        _consumed();
    }

    // The guarded send emits only after principal collection and tree insertion.
    function _append(bytes32 id, uint64 nonce, Envelope memory e, uint64 version, uint256 fee) private {
        if (fee != 0) {
            (bool ok,) = vault.call{value: fee}("");
            require(ok, InvalidSend());
        }
        trees[sourceDomain].append(id);
        if (e.messageType == MessageType.AssetTransfer) debit[id] = DebitStatus.Recorded;
        // forge-lint: disable-next-line(reentrancy-events)
        emit MessageAppended(id, nonce, e.sourceSender, e.messageType, e.payload, version, fee);
    }

    function _refundable(uint64 nonce, address sender, AssetTransfer calldata t) internal view returns (bytes32 id) {
        require(msg.sender == dispatcher, InvalidRefund());
        id = B.messageID(sourceDomain, nonce, Envelope(sender, MessageType.AssetTransfer, abi.encode(t)));
        require(debit[id] == DebitStatus.Recorded, InvalidRefund());
    }

    // The guarded refund emits PrincipalRefunded after payment. This is debit state, not a role.
    function _consume(bytes32 id, uint64 nonce, bytes32 c, uint256 word) internal {
        SendRoute memory route = sendRoute[sourceDomain][c];
        OutboxStorage.checkCancellation(word, nonce, route.status, route.cutoff);
        // forge-lint: disable-next-line(missing-events-access-control)
        debit[id] = DebitStatus.Refunded;
    }
}

// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {ReentrancyGuardTransient} from "@openzeppelin/contracts/utils/ReentrancyGuardTransient.sol";
import {Vm} from "forge-std/Vm.sol";
import {L2_OPERATIONS_VAULT} from "../contracts/l2/system/SystemAddresses.sol";
import {BridgeFixture} from "./BridgeFixture.sol";
import {
    AssetKind,
    AssetTransfer,
    StateOpening,
    Envelope,
    MessageType,
    MessageRange,
    SendStatus,
    IOutbox
} from "../contracts/shared/bridge/Bridge.sol";
import {BridgeCodec as B} from "../contracts/shared/bridge/BridgeCodec.sol";
import {L1BridgeHub} from "../contracts/l1/L1BridgeHub.sol";
import {ERC20} from "@openzeppelin/contracts/token/ERC20/ERC20.sol";
import {Registration} from "../contracts/shared/bridge/Bridge.sol";

contract RepricingToken is ERC20 {
    L1BridgeHub immutable hub;

    constructor(L1BridgeHub h) ERC20("Hook", "H") {
        hub = h;
        _mint(msg.sender, 100);
    }

    function accept() external {
        hub.acceptOwnership();
    }

    function transferFrom(address from, address to, uint256 amount) public override returns (bool) {
        try hub.sendGeneric(address(this), "", 1, hub.sourceDomain(), hub.feeVersion()) {
            revert();
        } catch (bytes memory err) {
            require(bytes4(err) == ReentrancyGuardTransient.ReentrancyGuardReentrantCall.selector);
        }
        hub.setFees(5, 6, 7, 8);
        hub.pauseSending(true);
        return super.transferFrom(from, to, amount);
    }
}

contract BridgePricingTest is BridgeFixture {
    function testGlobalRepriceAndLimitChanges() external {
        _bootstrap();
        (bytes32 domain, uint64 version, uint256 fee, bool enabled, bool paused) = hub.quoteGeneric(100000, 3);
        assertEq(fee, 300016);
        assertEq(domain, em);
        assertFalse(enabled);
        assertFalse(paused);
        vm.expectRevert();
        hub.sendGeneric{value: fee}(USER, hex"010203", 100000, domain, version);
        l2.prepareGenericReceiving();
        (bytes32 state, StateOpening memory p) = _slot(address(l2), _m(em, 2));
        (uint64 h, bytes32 id) = _accept(state);
        hub.enableGenericSending(h, id, p);
        hub.setGenericLimits(80000, 3);
        vm.expectRevert();
        hub.sendGeneric{value: fee}(USER, hex"010203", 100000, domain, version);
        hub.setGenericLimits(100000, 3);
        assertEq(hub.feeVersion(), version);
        vm.expectRevert();
        hub.sendGeneric{value: fee + 1}(USER, hex"010203", 100000, domain, version);
        vm.expectRevert();
        hub.sendGeneric{value: fee}(USER, hex"010203", 100000, me, version);
        hub.sendGeneric{value: fee}(USER, hex"010203", 100000, domain, version);
        hub.setFees(10, 2, 3, 17);
        vm.expectRevert();
        hub.sendGeneric{value: fee}(USER, hex"010203", 100000, domain, version);
        assertEq(address(vault).balance, fee);
        hub.setFees(0, 0, 0, 0);
        hub.setGenericLimits(1, 0);
        vm.expectRevert();
        hub.sendGeneric(address(0), "", 1, domain, 3);
        for (uint160 i = 1; i <= 17; ++i) hub.sendGeneric(address(i), "", 1, domain, 3);
        hub.sendGeneric(address(256), "", 1, domain, 3);
        (, uint64 g,) = hub.checkpoint();
        assertEq(g, 19);
    }

    function _zeroFee(IOutbox source, bytes32 domain, address pool) private {
        vm.expectRevert(IOutbox.InvalidSend.selector);
        source.setGenericLimits(0, 1);
        source.setGenericLimits(1, 0);
        vm.expectRevert(IOutbox.InvalidSend.selector);
        source.quoteGeneric(0, 0);
        vm.expectRevert(IOutbox.InvalidSend.selector);
        source.quoteGeneric(1, 1);
        vm.expectRevert(IOutbox.InvalidSend.selector);
        source.sendGeneric(USER, hex"00", 1, domain, 2);
        (, uint64 version, uint256 fee, bool enabled,) = source.quoteGeneric(1, 0);
        assertEq(version, 2);
        assertEq(fee, 0);
        assertTrue(enabled);

        // A zero-value CALL would still run this reverting fallback.
        vm.etch(pool, hex"5f5ffd");
        vm.recordLogs();
        bytes32 id = source.sendGeneric(USER, "", 1, domain, version);
        Vm.Log[] memory logs = vm.getRecordedLogs();
        assertEq(logs.length, 1);
        assertEq(logs[0].emitter, address(source));
        assertEq(logs[0].topics[0], IOutbox.MessageAppended.selector);
        assertEq(logs[0].topics[1], id);
        assertEq(logs[0].topics[2], 0);
        assertEq(logs[0].topics[3], bytes32(uint256(uint160(address(this)))));
        bytes memory payload = abi.encode(USER, bytes(""), uint64(1));
        assertEq(logs[0].data, abi.encode(MessageType.GenericCall, payload, uint64(2), uint256(0)));
        (bytes32 root, uint64 count,) = source.checkpoint();
        assertEq(root, id);
        assertEq(count, 1);
        assertEq(pool.balance, 0);
    }

    function testZeroFeeSkipsBothVaultsButEmitsExactlyOnce() external {
        _bootstrap();
        l2.prepareGenericReceiving();
        (bytes32 state, StateOpening memory p) = _slot(address(l2), _m(em, 2));
        (uint64 h, bytes32 accepted) = _accept(state);
        hub.enableGenericSending(h, accepted, p);
        l1.prepareGenericReceiving(h, accepted);
        (state, p) = _slot(address(l1), _m(me, 2));
        outbox.enableGenericSending(_apply(state), p);
        hub.setFees(0, 0, 0, 0);
        outbox.setFees(0);
        _zeroFee(hub, em, address(vault));
        _zeroFee(outbox, me, L2_OPERATIONS_VAULT);
    }

    function testSamePriceInvalidatesAssetQuote() external {
        bytes32 c = _both(AssetKind.ETH);
        AssetTransfer memory t = AssetTransfer(c, 30, USER, RETURN);
        hub.setFees(10, 2, 3, 17);
        vm.expectRevert();
        hub.sendAsset{value: 47}(t, em, 1);
        hub.setAssetSendingPaused(c, true);
        (,,, uint256 value,,, SendStatus status, bool paused) = hub.quoteAsset(t);
        assertEq(value, 47);
        assertEq(uint8(status), 3);
        assertFalse(paused);
        vm.expectRevert();
        hub.sendAsset{value: 47}(t, em, 2);
        hub.setAssetSendingPaused(c, false);
        vm.expectRevert();
        hub.sendAsset{value: 48}(t, em, 2);
        hub.sendAsset{value: 47}(t, em, 2);
        assertEq(address(escrow).balance, 30);
    }

    function testCallbackAndExactFeeRollback() external {
        _bootstrap();
        RepricingToken hook = new RepricingToken(hub);
        Registration[] memory entries = new Registration[](1);
        entries[0] = Registration(address(hook), address(731), 1, 3, 18, address(hook).codehash, "code");
        r1.register(entries);
        bytes32 c = keccak256(
            abi.encode(keccak256("METIS_ASSET_MAPPING_V1"), r1.assetDomain(), AssetKind.Standard, entries[0])
        );
        // Isolate L1 pricing using a separately authenticated remote preparation.
        bytes32 key = _route(em, c);
        vm.store(address(l2), key, bytes32(uint256(1)));
        (bytes32 state, StateOpening memory p) = _slot(address(l2), key);
        (uint64 h, bytes32 accepted) = _accept(state);
        hub.enableAssetSending(c, h, accepted, p);
        hook.approve(address(escrow), 20);
        hub.transferOwnership(address(hook));
        hook.accept();
        AssetTransfer memory t = AssetTransfer(c, 20, USER, RETURN);
        bytes memory runtime = address(vault).code;
        vm.etch(address(vault), hex"5f5ffd");
        vm.expectRevert();
        hub.sendAsset{value: 17}(t, em, 1);
        assertEq(hub.feeVersion(), 1);
        assertFalse(hub.paused());
        assertEq(hook.allowance(address(this), address(escrow)), 20);
        assertEq(escrow.lockedERC20(address(hook)), 0);
        vm.etch(address(vault), runtime);
        bytes32 id = B.messageID(em, 0, Envelope(address(this), MessageType.AssetTransfer, abi.encode(t)));
        vm.expectEmit(address(hub));
        emit IOutbox.MessageAppended(id, 0, address(this), MessageType.AssetTransfer, abi.encode(t), 1, 17);
        assertEq(hub.sendAsset{value: 17}(t, em, 1), id);
        assertTrue(hub.paused());
        assertEq(hub.feeVersion(), 2);
        assertEq(hub.assetFee(), 8);
        assertEq(address(vault).balance, 17);
        assertEq(hook.balanceOf(address(escrow)), 20);
    }
}

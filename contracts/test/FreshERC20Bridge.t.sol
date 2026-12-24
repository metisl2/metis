// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {BridgeFixture} from "./BridgeFixture.sol";
import {
    AssetKind,
    AssetTransfer,
    MessageRange,
    ResultCode,
    DebitStatus,
    SendStatus,
    StateOpening,
    BootstrapStage
} from "../contracts/shared/bridge/Bridge.sol";
import {
    L2_OUTBOX,
    L2_BRIDGE_DISPATCHER,
    L2_OPERATIONS_VAULT,
    L2_NATIVE_RESERVE,
    L2_ETH
} from "../contracts/l2/system/SystemAddresses.sol";
import {IERC20} from "@openzeppelin/contracts/token/ERC20/IERC20.sol";

contract FreshERC20BridgeTest is BridgeFixture {
    function testPrincipalRoundTripAndRealSpenders() external {
        bytes32 c = _both(AssetKind.Standard);
        AssetTransfer memory a = AssetTransfer(c, 30, USER, RETURN);
        (,, uint256 fee, uint256 value, address approval, address spender, SendStatus status, bool paused) =
            hub.quoteAsset(a);
        assertEq(fee, 17);
        assertEq(value, 17);
        assertEq(approval, address(token));
        assertEq(spender, address(escrow));
        assertEq(uint8(status), 1);
        assertFalse(paused);
        token.approve(spender, 30);
        bytes32 id = hub.sendAsset{value: 17}(a, em, 1);
        assertEq(uint256(vm.load(address(hub), _m(id, 3))), 1);
        assertEq(escrow.lockedPrincipal(address(token)), 30);
        assertEq(token.allowance(address(this), spender), 0);
        assertEq(address(vault).balance, 17);
        MessageRange[] memory rr = _range(true, 0, address(this), a);
        l2.executeMessages(rr, 0, true);
        assertEq(rep.totalSupply(), 30);
        assertEq(rep.balanceOf(USER), 30);
        assertEq(uint256(vm.load(address(l2), _m(id, 0))), 1);
        l2.executeMessages(rr, 0, false);
        assertEq(rep.totalSupply(), 30);
        a.recipient = RETURN;
        (,,, value, approval, spender,,) = outbox.quoteAsset(a);
        assertEq(value, 13);
        assertEq(approval, address(rep));
        assertEq(spender, L2_OUTBOX);
        vm.deal(USER, 13);
        vm.startPrank(USER);
        rep.approve(spender, 30);
        bytes32 withdrawal = outbox.sendAsset{value: 13}(a, me, 1);
        vm.stopPrank();
        assertEq(rep.totalSupply(), 0);
        assertEq(rep.balanceOf(USER), 0);
        assertEq(rep.allowance(USER, spender), 0);
        assertEq(L2_OPERATIONS_VAULT.balance, 13);
        l1.executeMessages(_range(false, 0, USER, a), 0, true);
        assertEq(token.balanceOf(RETURN), 30);
        assertEq(escrow.lockedERC20(address(token)), 0);
        assertEq(uint8(hub.debit(id)), 1);
        assertEq(uint8(outbox.debit(withdrawal)), 1);
    }

    function testRetiredDisabledDepositCancelRefundAndReplay() external {
        bytes32 c = _both(AssetKind.Standard);
        AssetTransfer memory a = AssetTransfer(c, 30, USER, RETURN);
        token.approve(address(escrow), 30);
        bytes32 id = hub.sendAsset{value: 17}(a, em, 1);
        hub.setAssetSendingPaused(c, true);
        hub.closeAssetSending(c, 0);
        hub.setFees(5, 5, 5, 5);
        (bytes32 state, StateOpening memory p) = _slot(address(hub), _route(em, c));
        l2.retireAssetReceiving(c, _apply(state), p);
        l2.pauseDelivery(true);
        l2.setMessageDisabled(id, true);
        MessageRange[] memory rr = _range(true, 0, address(this), a);
        vm.expectRevert();
        l2.executeMessages(rr, 0, true);
        assertEq(uint256(vm.load(address(l2), _m(id, 0))), 4);
        l2.executeMessages(rr, 0, false);
        assertEq(uint256(vm.load(address(l2), _m(id, 0))), 0x103);
        assertEq(rep.totalSupply(), 0);
        vm.expectRevert();
        l2.cancelAsset(rr[0]);
        (state, p) = _slot(address(l2), _m(id, 0));
        (uint64 h, bytes32 accepted) = _accept(state);
        hub.pauseSending(true);
        l1.pauseDelivery(true);
        vm.expectRevert();
        hub.consumeRefund(0, address(this), a, h, accepted, p);
        a.refundRecipient = USER;
        vm.expectRevert();
        l1.refundAsset(0, address(this), a, h, accepted, p);
        a.refundRecipient = RETURN;
        vm.prank(address(99));
        l1.refundAsset(0, address(this), a, h, accepted, p);
        assertEq(token.balanceOf(RETURN), 30);
        assertEq(address(vault).balance, 17);
        assertEq(uint8(hub.debit(id)), uint8(DebitStatus.Refunded));
        vm.expectRevert();
        l1.refundAsset(0, address(this), a, h, accepted, p);
    }

    function testNativeWithdrawalOnlyRecipientRefundAndVaultRevert() external {
        _bootstrap();
        bytes32 c = _register(AssetKind.METIS, 1, 2);
        _withdrawal(c);
        AssetTransfer memory a = AssetTransfer(c, 30, USER, RETURN);
        bytes memory runtime = L2_OPERATIONS_VAULT.code;
        vm.etch(L2_OPERATIONS_VAULT, hex"5f5ffd");
        uint256 beforeBalance = L2_NATIVE_RESERVE.balance;
        vm.expectRevert();
        outbox.sendAsset{value: 43}(a, me, 1);
        assertEq(L2_NATIVE_RESERVE.balance, beforeBalance);
        (, uint64 count,) = outbox.checkpoint();
        assertEq(count, 0);
        vm.etch(L2_OPERATIONS_VAULT, runtime);
        bytes32 id = outbox.sendAsset{value: 43}(a, me, 1);
        assertEq(L2_NATIVE_RESERVE.balance, beforeBalance + 30);
        MessageRange[] memory rr = _range(false, 0, address(this), a);
        l1.pauseDelivery(true);
        l1.setMessageDisabled(id, true);
        vm.expectRevert();
        l1.cancelAsset(rr[0]);
        vm.prank(USER);
        l1.cancelAsset(rr[0]);
        (bytes32 state, StateOpening memory p) = _slot(address(l1), _m(id, 0));
        bytes32 origin = _apply(state);
        vm.deal(L2_NATIVE_RESERVE, 0);
        vm.expectRevert();
        l2.refundAsset(0, address(this), a, origin, p);
        assertEq(uint8(outbox.debit(id)), 1);
        vm.deal(L2_NATIVE_RESERVE, beforeBalance + 30);
        l2.refundAsset(0, address(this), a, origin, p);
        assertEq(RETURN.balance, 30);
        assertEq(L2_NATIVE_RESERVE.balance, beforeBalance);
        assertEq(L2_OPERATIONS_VAULT.balance, 13);
        assertEq(uint8(outbox.debit(id)), 2);
        vm.expectRevert();
        l2.refundAsset(0, address(this), a, origin, p);
    }

    function testUpperHalfCountAndMaximumCutoffInRawStorage() external {
        bytes32 c = _both(AssetKind.ETH);
        bytes32 header = _m(em, 0);
        uint256 count = uint256(1) << 63;
        // A unit epoch needs no previous peaks. Advance the count to the last
        // position below each boundary and perform the actual append.
        vm.store(address(hub), header, bytes32(((count - 1) << 64) | 1));
        AssetTransfer memory t = AssetTransfer(c, 30, USER, RETURN);
        hub.sendAsset{value: 47}(t, em, 1);
        assertEq(uint256(vm.load(address(hub), header)), (count << 64) | 1);
        count = type(uint64).max;
        vm.store(address(hub), header, bytes32(((count - 1) << 64) | 1));
        hub.sendAsset{value: 47}(t, em, 1);
        vm.expectRevert();
        hub.sendAsset{value: 47}(t, em, 1);
        hub.closeAssetSending(c, 0);
        assertEq(uint256(vm.load(address(hub), _route(em, c))), (count << 8) | 2);
        (bytes32 state, StateOpening memory p) = _slot(address(hub), _route(em, c));
        l2.retireAssetReceiving(c, _apply(state), p);
        assertEq(uint256(vm.load(address(l2), _route(em, c))), (count << 8) | 2);
        l2.executeMessages(_range(true, type(uint64).max - 1, address(this), t), 0, false);
        (bytes32 id,,) = hub.checkpoint();
        assertEq(uint256(vm.load(address(l2), _m(id, 0))), (count << 8) | 3);
        assertEq(address(escrow).balance, 60);
    }

    function testPreparationAndLastEquivalentWithdrawal() external {
        _bootstrap();
        bytes32 first = _register(AssetKind.ETH, 1, 3);
        bytes32 second = _register(AssetKind.ETH, 9, 2);
        bytes32 other = _register(AssetKind.Standard, 2, 2);
        vm.expectRevert();
        l2.prepareAssetReceiving(first, first);
        _withdrawal(other);
        vm.expectRevert();
        l2.prepareAssetReceiving(first, other);
        _withdrawal(first);
        vm.expectRevert();
        outbox.closeAssetSending(first, first);
        vm.expectRevert();
        outbox.closeAssetSending(first, other);
        _withdrawal(second);
        outbox.setAssetSendingPaused(first, true);
        vm.expectRevert();
        outbox.closeAssetSending(second, first);
        outbox.setAssetSendingPaused(first, false);
        outbox.closeAssetSending(second, first);
        vm.expectRevert();
        outbox.closeAssetSending(first, second);
        assertEq(uint256(vm.load(L2_OUTBOX, _route(me, second))), 2);
        _deposit(first, first);
        AssetTransfer memory a = AssetTransfer(first, 20, USER, RETURN);
        bytes32 id = hub.sendAsset{value: 37}(a, em, 1);
        vm.expectRevert();
        hub.closeAssetSending(first, second);
        hub.closeAssetSending(first, 0);
        l2.executeMessages(_range(true, 0, address(this), a), 0, true);
        assertEq(IERC20(L2_ETH).balanceOf(USER), 20);
        (bytes32 state, StateOpening memory p) = _slot(address(hub), _route(em, first));
        l2.retireAssetReceiving(first, _apply(state), p);
        assertEq(uint256(vm.load(address(l2), _m(id, 0))), 1);
        assertEq(address(escrow).balance, 20);
    }
}

// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {BridgeFixture} from "./BridgeFixture.sol";
import {AssetTransfer, AssetKind, MessageRange, StateOpening, Payout} from "../contracts/shared/bridge/Bridge.sol";
import {L2_ETH, L2_OUTBOX, L2_OPERATIONS_VAULT} from "../contracts/l2/system/SystemAddresses.sol";
import {L2BridgeETH} from "../contracts/l2/bridge/L2BridgeETH.sol";
import {nativeTransferAddress} from "../contracts/shared/NativeTransfer.sol";

contract ETHBackingTest is BridgeFixture {
    L2BridgeETH constant eth = L2BridgeETH(L2_ETH);

    function testBackingThroughRefundFeeCollectionAndRedemption() external {
        bytes32 c = _both(AssetKind.ETH);
        AssetTransfer memory t = AssetTransfer(c, 30, USER, RETURN);
        bytes32 id = hub.sendAsset{value: 47}(t, em, 1);
        MessageRange[] memory rr = _range(true, 0, address(this), t);
        assertEq(address(escrow).balance, 30);
        assertEq(address(vault).balance, 17);
        vm.prank(USER);
        l2.cancelAsset(rr[0]);
        (bytes32 state, StateOpening memory p) = _slot(address(l2), _m(id, 0));
        (uint64 h, bytes32 accepted) = _accept(state);
        l1.refundAsset(0, address(this), t, h, accepted, p);
        assertEq(RETURN.balance, 30);
        assertEq(eth.totalSupply(), 0);
        assertEq(address(escrow).balance, 0);
        hub.sendAsset{value: 47}(t, em, 1);
        l2.executeMessages(_range(true, 1, address(this), t), 0, true);
        assertEq(eth.totalSupply(), 30);
        assertEq(eth.balanceOf(USER), 30);
        assertEq(address(vault).balance, 34);
        vm.deal(USER, 13);
        t.recipient = RETURN;
        vm.startPrank(USER);
        eth.approve(L2_OUTBOX, 30);
        outbox.sendAsset{value: 13}(t, me, 1);
        vm.stopPrank();
        assertEq(eth.allowance(USER, L2_OUTBOX), 0);
        assertEq(eth.totalSupply(), 0);
        assertEq(L2_OPERATIONS_VAULT.balance, 13);
        l1.executeMessages(_range(false, 0, USER, t), 0, true);
        assertEq(RETURN.balance, 60);
        assertEq(address(escrow).balance, 0);
    }

    function testUnauthorizedPrincipalAndBothPayeeRoles() external {
        bytes32 c = _both(AssetKind.ETH);
        AssetTransfer memory t = AssetTransfer(c, 1, USER, RETURN);
        vm.expectRevert();
        eth.mintBridgeAsset("id", Payout.Delivery, t);
        vm.expectRevert();
        escrow.lockETH{value: 1}("id", c, USER, 1);
        t.refundRecipient = nativeTransferAddress();
        vm.expectRevert();
        hub.quoteAsset(t);
        vm.expectRevert();
        hub.sendAsset{value: 18}(t, em, 1);
        t.refundRecipient = RETURN;
        t.recipient = address(escrow);
        vm.expectRevert();
        outbox.quoteAsset(t);
        assertEq(address(escrow).balance, 0);
    }
}

// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Test} from "forge-std/Test.sol";
import {IERC20Errors} from "@openzeppelin/contracts/interfaces/draft-IERC6093.sol";
import {L1BridgeEscrow, IActiveFeeLock} from "../contracts/l1/L1BridgeEscrow.sol";
import {L2BridgeETH} from "../contracts/l2/bridge/L2BridgeETH.sol";
import {L2FeeLedger} from "../contracts/l2/bridge/L2FeeLedger.sol";
import {NativeTransfer, nativeTransferAddress} from "../contracts/shared/NativeTransfer.sol";
import {L2_BRIDGE_DISPATCHER, L2_OUTBOX, L2_FEE_LEDGER, L2_ETH} from "../contracts/l2/system/SystemAddresses.sol";
import {
    AssetOperation,
    AssetDisposition,
    IAssetDispositionContext,
    InvalidAssetDisposition
} from "../contracts/shared/bridge/AssetDisposition.sol";

/// @dev Fixture recipient that rejects ordinary ETH transfers.
contract RejectETHFallback {
    /// @dev Revert if recipient code is invoked during payment.
    receive() external payable {
        revert();
    }
}

/// @dev Checks shared ETH escrow backing, L2 supply and the distinct principal and fee authorities.
contract ETHBackingTest is Test {
    address hub = makeAddr("L1 Hub");
    address dispatcher = makeAddr("L1 dispatcher");
    address payer = makeAddr("payer");
    address refund = makeAddr("refund recipient");
    L2BridgeETH eth = L2BridgeETH(L2_ETH);
    L2FeeLedger ledger = L2FeeLedger(L2_FEE_LEDGER);
    L1BridgeEscrow escrow;

    function setUp() external {
        escrow = new L1BridgeEscrow(hub, dispatcher, address(0));
        deployCodeTo("L2BridgeETH.sol:L2BridgeETH", L2_ETH);
        deployCodeTo("L2FeeLedger.sol:L2FeeLedger", abi.encode(payer), L2_FEE_LEDGER);
        (bool ok,) = address(0x4e59b44847b379578588920cA78FbF26c0B4956C)
            .call(abi.encodePacked(keccak256("Metis.NativeTransfer.v1"), type(NativeTransfer).creationCode));
        assertTrue(ok);
        vm.deal(hub, 160);
    }

    function context(uint64 nonce, AssetOperation op, address token, address account, uint256 amount)
        private
        view
        returns (AssetDisposition memory ctx)
    {
        ctx = AssetDisposition(
            bytes32(uint256(nonce) + 1),
            bytes32(uint256(1)),
            nonce,
            bytes32(uint256(2)),
            op,
            token,
            account,
            amount,
            account,
            refund
        );
    }

    function activate(address authority, AssetDisposition memory ctx) private {
        vm.mockCall(
            authority,
            abi.encodeCall(IAssetDispositionContext.activeAssetDisposition, ()),
            abi.encode(keccak256(abi.encode(ctx)))
        );
        vm.prank(authority);
    }

    function lock(uint64 nonce, uint256 principal, uint256 fee) private {
        AssetDisposition memory ctx = context(nonce, AssetOperation.Lock, address(escrow), payer, principal);
        activate(hub, ctx);
        escrow.lockETH{value: principal}(ctx);
        vm.mockCall(hub, abi.encodeCall(IActiveFeeLock.activeFeeLock, ()), abi.encode(ctx.messageID, fee, true));
        vm.prank(hub);
        escrow.lockFee{value: fee}(ctx.messageID);
    }

    function testBackingThroughRefundFeeClaimAndRedemption() external {
        lock(0, 100, 7);
        lock(1, 50, 3);
        assertEq(address(escrow).balance, 160);
        assertEq(escrow.totalLockedFeeWei(), 10);

        AssetDisposition memory ctx = context(0, AssetOperation.Mint, L2_ETH, payer, 100);
        activate(L2_BRIDGE_DISPATCHER, ctx);
        eth.mintBridgeAsset(ctx);
        ctx = context(1, AssetOperation.RefundLock, address(escrow), refund, 50);
        activate(dispatcher, ctx);
        escrow.refundETH(ctx);
        assertEq(refund.balance, 50);
        assertEq(address(escrow).balance, eth.totalSupply() + 10);

        vm.prank(L2_BRIDGE_DISPATCHER);
        ledger.accrueExecutorFee(10);
        vm.prank(payer);
        ledger.claimAllETH(payer);
        assertEq(ledger.claimableETHWei(), 0);
        assertEq(address(escrow).balance, eth.balanceOf(payer));

        address recipient = address(new RejectETHFallback());
        ctx = context(0, AssetOperation.Burn, L2_ETH, payer, 110);
        ctx.recipient = recipient;
        vm.prank(payer);
        eth.approve(L2_OUTBOX, 110);
        activate(L2_OUTBOX, ctx);
        eth.burnBridgeAsset(ctx);
        assertEq(eth.allowance(payer, L2_OUTBOX), 0);
        assertEq(eth.totalSupply(), 0);

        vm.deal(nativeTransferAddress(), 5);
        ctx.operation = AssetOperation.Release;
        ctx.account = recipient;
        ctx.token = address(escrow);
        activate(dispatcher, ctx);
        escrow.releaseETH(ctx);
        assertEq(address(escrow).balance, 0);
        assertEq(recipient.balance, 115);
        assertEq(nativeTransferAddress().balance, 0);
        assertEq(nativeTransferAddress().codehash, keccak256(type(NativeTransfer).runtimeCode));
    }

    function testSeparateTokenAuthoritiesAndRestoreRecipient() external {
        AssetDisposition memory ctx = context(0, AssetOperation.Mint, L2_ETH, payer, 19);
        activate(L2_FEE_LEDGER, ctx);
        vm.expectRevert(InvalidAssetDisposition.selector);
        eth.mintBridgeAsset(ctx);
        activate(L2_BRIDGE_DISPATCHER, ctx);
        eth.mintBridgeAsset(ctx);
        ctx.operation = AssetOperation.Burn;
        activate(L2_OUTBOX, ctx);
        vm.expectRevert(abi.encodeWithSelector(IERC20Errors.ERC20InsufficientAllowance.selector, L2_OUTBOX, 0, 19));
        eth.burnBridgeAsset(ctx);
        vm.prank(payer);
        eth.approve(L2_OUTBOX, 19);
        activate(L2_OUTBOX, ctx);
        eth.burnBridgeAsset(ctx);
        ctx.operation = AssetOperation.RestoreBurn;
        activate(L2_BRIDGE_DISPATCHER, ctx);
        vm.expectRevert(InvalidAssetDisposition.selector);
        eth.restoreBridgeBurn(ctx);
        ctx.account = refund;
        activate(L2_BRIDGE_DISPATCHER, ctx);
        eth.restoreBridgeBurn(ctx);
        assertEq(eth.balanceOf(refund), 19);
        assertEq(eth.balanceOf(payer), 0);
        assertEq(eth.totalSupply(), 19);
    }

    function testUnauthenticatedLockAndInvalidNativePayoutLeaveEscrowIntact() external {
        AssetDisposition memory ctx = context(0, AssetOperation.Lock, address(escrow), payer, 5);
        activate(hub, ctx);
        vm.expectRevert(InvalidAssetDisposition.selector);
        escrow.lockETH{value: 4}(ctx);
        activate(hub, ctx);
        escrow.lockETH{value: 5}(ctx);
        ctx = context(1, AssetOperation.Release, address(escrow), nativeTransferAddress(), 5);
        activate(dispatcher, ctx);
        vm.expectRevert(InvalidAssetDisposition.selector);
        escrow.releaseETH(ctx);
        ctx.account = payer;
        ctx.recipient = payer;
        vm.prank(dispatcher);
        vm.expectRevert(InvalidAssetDisposition.selector);
        escrow.releaseETH(ctx);
        vm.etch(nativeTransferAddress(), hex"00");
        activate(dispatcher, ctx);
        vm.expectRevert(InvalidAssetDisposition.selector);
        escrow.releaseETH(ctx);
        assertEq(address(escrow).balance, 5);
    }
}

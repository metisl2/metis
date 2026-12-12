// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;
import {Test} from "forge-std/Test.sol";
import {L2FeeLedger} from "../contracts/l2/bridge/L2FeeLedger.sol";
import {L2BridgeETH} from "../contracts/l2/bridge/L2BridgeETH.sol";
import {
    L2_FEE_LEDGER,
    L2_BRIDGE_DISPATCHER,
    L2_ETH,
    L2_OUTBOX,
    L2_DA_REGISTRY
} from "../contracts/l2/system/SystemAddresses.sol";
import {L2BridgeFeeVault} from "../contracts/l2/bridge/L2BridgeFeeVault.sol";
import {Unauthorized} from "../contracts/l2/system/SystemAccess.sol";

/// @dev Checks shared service fees, ownership rotation and failed-mint rollback.
contract GenericFeesTest is Test {
    function testClaimAfterRotationAndMintRollback() external {
        address owner = makeAddr("fee ledger owner");
        address next = makeAddr("successor");
        deployCodeTo("L2FeeLedger.sol:L2FeeLedger", abi.encode(owner), L2_FEE_LEDGER);
        L2FeeLedger ledger = L2FeeLedger(L2_FEE_LEDGER);
        vm.prank(owner);
        vm.expectRevert(L2FeeLedger.InvalidAccrual.selector);
        ledger.accrueExecutorFee(73);
        vm.prank(L2_BRIDGE_DISPATCHER);
        ledger.accrueExecutorFee(73);
        vm.prank(owner);
        vm.expectRevert();
        ledger.claimAllETH(owner);
        assertEq(ledger.claimableETHWei(), 73);
        assertEq(ledger.totalClaimedETHWei(), 0);
        deployCodeTo("L2BridgeETH.sol:L2BridgeETH", L2_ETH);
        L2BridgeETH eth = L2BridgeETH(L2_ETH);
        vm.prank(L2_BRIDGE_DISPATCHER);
        vm.expectRevert(Unauthorized.selector);
        eth.mintL1BridgeFee(owner, 1);
        vm.prank(next);
        vm.expectRevert(L2FeeLedger.InvalidClaim.selector);
        ledger.claimAllETH(next);
        vm.prank(owner);
        ledger.claimETH(owner, 19);
        vm.prank(owner);
        ledger.transferOwnership(next);
        assertEq(ledger.owner(), owner);
        assertEq(ledger.pendingOwner(), next);
        vm.prank(next);
        vm.expectRevert(L2FeeLedger.InvalidClaim.selector);
        ledger.claimAllETH(next);
        vm.prank(next);
        ledger.acceptOwnership();
        assertEq(ledger.owner(), next);
        assertEq(ledger.pendingOwner(), address(0));
        assertEq(ledger.claimableETHWei(), 54);
        vm.prank(owner);
        vm.expectRevert(L2FeeLedger.InvalidClaim.selector);
        ledger.claimAllETH(owner);
        vm.prank(next);
        ledger.claimAllETH(next);
        assertEq(ledger.totalEarnedETHWei(), 73);
        assertEq(ledger.totalClaimedETHWei(), 73);
        assertEq(eth.totalSupply(), 73);
        assertEq(eth.balanceOf(owner), 19);
        assertEq(eth.balanceOf(next), 54);
    }
}

/// @dev Checks native bridge fee withdrawal against source activation and the current DA owner.
contract BridgeVaultTest is Test {
    function testWithdrawalRequiresSendingAndCurrentDAOwner() external {
        L2BridgeFeeVault vault = new L2BridgeFeeVault();
        address dao = makeAddr("DA owner");
        address payable recipient = payable(makeAddr("recipient"));
        vm.deal(address(vault), 31);
        vm.mockCall(
            L2_OUTBOX, abi.encodeWithSignature("executionCheckpoint()"), abi.encode(bytes32(0), bytes32(0), uint64(0))
        );
        vm.mockCall(L2_DA_REGISTRY, abi.encodeWithSignature("owner()"), abi.encode(dao));
        vm.prank(dao);
        vm.expectRevert(L2BridgeFeeVault.SendingDisabled.selector);
        vault.withdraw(recipient, 31);
        assertEq(address(vault).balance, 31);
        vm.mockCall(L2_OUTBOX, abi.encodeWithSignature("sendEnabled()"), abi.encode(false));
        vm.mockCall(
            L2_OUTBOX,
            abi.encodeWithSignature("executionCheckpoint()"),
            abi.encode(bytes32(uint256(1)), bytes32(uint256(2)), uint64(1))
        );
        vm.expectRevert();
        vault.withdraw(recipient, 31);
        vm.prank(dao);
        vault.withdraw(recipient, 31);
        assertEq(recipient.balance, 31);
    }
}

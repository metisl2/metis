// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;
import {Test} from "forge-std/Test.sol";
import {L2FeeLedger} from "../contracts/l2/bridge/L2FeeLedger.sol";
import {L2BridgeETH} from "../contracts/l2/bridge/L2BridgeETH.sol";
import {L2_FEE_LEDGER, L2_BRIDGE_DISPATCHER, L2_ETH} from "../contracts/l2/system/SystemAddresses.sol";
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

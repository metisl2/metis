// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Test} from "forge-std/Test.sol";
import {L1Origin} from "../contracts/l2/origin/L1Origin.sol";
import {SYSTEM_CALLER, L2_DA_REGISTRY} from "../contracts/l2/system/SystemAddresses.sol";
import {Unauthorized} from "../contracts/l2/system/SystemAccess.sol";
import {L2DARegistry} from "../contracts/l2/roles/L2DARegistry.sol";
import {L2FeeLedger} from "../contracts/l2/bridge/L2FeeLedger.sol";
import {L2ETH} from "../contracts/l2/assets/L2ETH.sol";
import {L2DAFeeVault} from "../contracts/l2/assets/L2DAFeeVault.sol";

/// @dev Checks token metadata, L1 origin history and DA owner rotation against genesis assumptions.
contract GenesisTest is Test {
    function testL2ETHMetadata() external {
        L2ETH token = new L2ETH();
        assertEq(token.name(), "Ether");
        assertEq(token.symbol(), "WETH");
    }

    function testOriginIndexAcrossRepeatedIdentityAndEviction() external {
        L1Origin.Origin memory first =
            L1Origin.Origin(1, 2, bytes32(uint256(3)), bytes32(uint256(4)), bytes32(uint256(5)), bytes32(uint256(6)));
        L1Origin origin = new L1Origin(first);
        bytes32 original = origin.identity(first);
        L1Origin.Origin memory next = origin.latest();
        next.authenticationVersion = bytes32(uint256(7));
        vm.expectRevert(Unauthorized.selector);
        origin.setOrigin(next);
        vm.startPrank(SYSTEM_CALLER);
        origin.setOrigin(first);
        assertEq(origin.recordCount(), 1);
        origin.setOrigin(next);
        origin.setOrigin(first);
        for (uint64 i = 3; i <= origin.CAPACITY(); ++i) {
            next.blockNumber = i;
            origin.setOrigin(next);
        }
        assertEq(origin.getStateRoot(original), first.stateRoot);
        next.blockNumber++;
        origin.setOrigin(next);
        assertEq(origin.getStateRoot(original), first.stateRoot);
        next.blockNumber++;
        origin.setOrigin(next);
        assertEq(origin.getOrigin(origin.identity(next)).blockNumber, next.blockNumber);
        vm.expectRevert();
        origin.getOrigin(original);
        vm.stopPrank();
    }

    function testDAWithdrawalFollowsOwnerAcceptance() external {
        address next = makeAddr("da owner");
        address feeOwner = makeAddr("fee ledger owner");
        deployCodeTo("L2DARegistry.sol:L2DARegistry", abi.encode(address(this)), L2_DA_REGISTRY);
        L2FeeLedger ledger = new L2FeeLedger(feeOwner);
        L2DAFeeVault vault = new L2DAFeeVault();
        vm.deal(address(vault), 2 ether);
        L2DARegistry(L2_DA_REGISTRY).transferOwnership(next);
        vm.prank(next);
        vm.expectRevert();
        vault.withdraw(payable(next), 1 ether);
        vault.withdraw(payable(next), 1 ether);
        assertEq(next.balance, 1 ether);
        vm.prank(next);
        L2DARegistry(L2_DA_REGISTRY).acceptOwnership();
        vm.expectRevert();
        vault.withdraw(payable(next), 1 ether);
        vm.startPrank(feeOwner);
        vm.expectRevert();
        vault.withdraw(payable(next), 1 ether);
        vm.expectRevert();
        vault.withdraw(payable(feeOwner), 1 ether);
        vm.stopPrank();
        vm.prank(next);
        vault.withdraw(payable(next), 1 ether);
        assertEq(next.balance, 2 ether);
        assertEq(vault.availableBalance(), 0);
        assertEq(ledger.owner(), feeOwner);
    }
}

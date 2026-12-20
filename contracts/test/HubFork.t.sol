// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Test} from "forge-std/Test.sol";
import {Ownable} from "@openzeppelin/contracts/access/Ownable.sol";
import {L2RequestHub} from "../contracts/l2/requests/L2RequestHub.sol";
import {Request} from "../contracts/l2/requests/Request.sol";
import {SYSTEM_CALLER, L2_DEPOSIT_ESCROW} from "../contracts/l2/system/SystemAddresses.sol";
import {Unauthorized} from "../contracts/l2/system/SystemAccess.sol";
import {EscrowFork, HubForkV2, HubForkV3} from "./fixtures/HubFork.sol";

contract HubForkTest is Test {
    function testFullQueueReplacement() external {
        bytes32 instance = bytes32(uint256(42));
        address nextOwner = address(7);
        L2RequestHub hub = new L2RequestHub(address(this), instance, 19);
        hub.authorizeSequencerCreation(nextOwner);
        hub.transferOwnership(nextOwner);
        for (uint64 i; i < 128; ++i) {
            hub.setParameters(i, [uint64(1), 0, 0, 0, 0]);
        }
        HubForkV3 upgraded = HubForkV3(address(hub));
        vm.etch(address(hub), type(HubForkV2).runtimeCode);
        vm.expectRevert(Unauthorized.selector);
        upgraded.migrateV2();
        vm.prank(SYSTEM_CALLER);
        upgraded.migrateV2{gas: 200_000}();
        assertEq(upgraded.firstNewSequence(), 129);
        vm.etch(address(hub), type(HubForkV3).runtimeCode);
        vm.expectRevert(Unauthorized.selector);
        upgraded.migrateV3();
        vm.prank(SYSTEM_CALLER);
        // Running the Hub migration before the same-fork Escrow replacement fails.
        vm.expectRevert();
        upgraded.migrateV3();
        vm.etch(L2_DEPOSIT_ESCROW, type(EscrowFork).runtimeCode);
        vm.prank(SYSTEM_CALLER);
        upgraded.migrateV3{gas: 200_000}();
        assertEq(upgraded.inheritedQueue(), keccak256(abi.encode(instance, uint64(0), uint256(129), uint256(0))));
        assertEq(hub.keyRevealDAFee(), 19);
        assertTrue(hub.creationAuthorized(nextOwner));
        assertEq(hub.owner(), address(this));
        assertEq(hub.pendingOwner(), nextOwner);
        vm.prank(nextOwner);
        hub.acceptOwnership();
        vm.expectRevert(abi.encodeWithSelector(Ownable.OwnableUnauthorizedAccount.selector, address(this)));
        hub.restoreSequencer(0);
        for (uint64 i; i < 8; ++i) {
            vm.prank(SYSTEM_CALLER);
            bytes[] memory prefix = hub.dequeue();
            assertEq(prefix.length, 16);
            for (uint64 j; j < 16; ++j) {
                Request memory item = abi.decode(prefix[j], (Request));
                assertEq(item.sequence, 16 * i + j + 1);
                assertEq(item.applicant, address(this));
                assertEq(item.instance, instance);
            }
        }
        vm.prank(nextOwner);
        assertEq(hub.setParameters(1, [uint64(1), 0, 0, 0, 0]), 129);
    }

    function testMissingAndRepeatedMigration() external {
        vm.etch(L2_DEPOSIT_ESCROW, type(EscrowFork).runtimeCode);
        HubForkV3 hub = new HubForkV3();
        vm.startPrank(SYSTEM_CALLER);
        vm.expectRevert(HubForkV2.InvalidMigration.selector);
        hub.migrateV3();
        hub.migrateV2();
        vm.expectRevert(HubForkV2.InvalidMigration.selector);
        hub.migrateV2();
        hub.migrateV3();
        vm.expectRevert(HubForkV2.InvalidMigration.selector);
        hub.migrateV3();
        vm.stopPrank();
    }
}

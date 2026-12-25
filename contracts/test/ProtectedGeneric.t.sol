// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {DispatcherFixture} from "./GenericDelivery.t.sol";
import {Envelope, MessageRange, ResultCode} from "../contracts/shared/bridge/Bridge.sol";

contract StrictDeliveryTest is DispatcherFixture {
    function testWaitingAndDisabledMustActuallyDeliver() external {
        address target = makeAddr("empty");
        (MessageRange[] memory ranges, bytes32 first, bytes32 second, bytes32 root) =
            pair(action(false), message(target, "", 160000));
        vm.expectRevert();
        d.executeMessages(ranges, 0, true);
        assertEq(app.calls(), 0);
        assertEq(d.authenticatedRoots(2, root), 0);
        check(first, ResultCode.None);
        check(second, ResultCode.None);
        d.executeMessages(ranges, 0, false);
        check(first, ResultCode.Succeeded);
        check(second, ResultCode.None);
        vm.etch(target, hex"5a5f5500");
        ranges[0].rootProof = "";
        vm.expectRevert();
        d.executeMessages(ranges, 0, true);
        d.executeMessages(ranges, 0, false);
        assertEq(uint256(vm.load(target, 0)), 159998);
        check(second, ResultCode.Succeeded);
        assertEq(app.calls(), 1);
    }

    function testRejectedMembersNeverAuthenticate() external {
        MessageRange[] memory rr = new MessageRange[](1);
        Envelope memory malformed = action(false);
        malformed.payload = bytes.concat(malformed.payload, hex"00");
        rr[0] = one(malformed, 0, 2);
        vm.expectRevert();
        d.executeMessages(rr, 0, false);
        rr[0] = one(action(false), 0, 3);
        vm.expectRevert();
        d.cancelAsset(rr[0]);
        rr[0].messages = new Envelope[](0);
        vm.expectRevert();
        d.executeMessages(rr, 0, false);
        vm.expectRevert();
        d.executeMessages(new MessageRange[](0), 0, false);
    }
}

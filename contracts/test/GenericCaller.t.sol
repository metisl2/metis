// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {DispatcherFixture, Application} from "./GenericDelivery.t.sol";
import {GenericCaller} from "../contracts/shared/bridge/GenericCaller.sol";
import {MessageRange, Envelope} from "../contracts/shared/bridge/Bridge.sol";

contract TargetDeployer {
    function deploy() external {
        new Application();
    }
}

contract GenericCallerTest is DispatcherFixture {
    function testFrozenIdentityAndRealCall() external {
        assertNotEq(factory.callerAddress(source, address(this)), caller);
        assertNotEq(factory.callerAddress(bytes32("elsewhere"), sender), caller);
        vm.expectRevert();
        factory.getOrCreate(source, sender);
        MessageRange[] memory rr = new MessageRange[](1);
        rr[0] = one(action(false), 0, 2);
        d.executeMessages(rr, 0, true);
        GenericCaller g = GenericCaller(caller);
        assertEq(address(g.dispatcher()), address(d));
        assertEq(g.sourceDomain(), source);
        assertEq(g.sourceSender(), sender);
        vm.expectRevert();
        g.execute(address(app), "", 1);
        vm.prank(address(d));
        vm.expectRevert();
        g.execute(address(app), "", 1);
        rr[0] = one(action(false), 64, 3);
        bytes memory code = caller.code;
        vm.etch(caller, hex"00");
        vm.expectRevert();
        d.executeMessages(rr, 0, false);
        vm.etch(caller, "");
        vm.expectRevert();
        d.executeMessages(rr, 0, false);
        vm.etch(caller, code);
        d.executeMessages(rr, 0, true);
        assertEq(app.last(), caller);
        assertEq(app.calls(), 2);
    }

    function testEarlierMessageDeploysLaterTarget() external {
        TargetDeployer creator = new TargetDeployer();
        address target = vm.computeCreateAddress(address(creator), 1);
        assertFalse(d.isExecutableTarget(target));
        (MessageRange[] memory ranges,,,) = pair(
            message(address(creator), abi.encodeCall(creator.deploy, ()), 4000000),
            message(target, abi.encodeCall(app.act, (false)), 500000)
        );
        d.executeMessages(ranges, 0, true);
        assertEq(Application(target).calls(), 1);
    }
}

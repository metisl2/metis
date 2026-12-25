// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Application, DispatcherFixture} from "./GenericDelivery.t.sol";
import {IGenericCaller, Envelope, MessageRange, ResultCode} from "../contracts/shared/bridge/Bridge.sol";
import {BridgeCodec} from "../contracts/shared/bridge/BridgeCodec.sol";

contract BridgeTargetDeployment {
    function install() external {
        new Application();
    }
}

contract BridgeTargetsTest is DispatcherFixture {
    function testCheckCodeWhenEachMessageRuns() external {
        BridgeTargetDeployment installer = new BridgeTargetDeployment();
        address target = vm.computeCreateAddress(address(installer), 1);
        assertFalse(d.isExecutableTarget(target));
        (MessageRange[] memory rr, bytes32 a, bytes32 b,) = pair(
            message(address(installer), abi.encodeCall(installer.install, ()), 1000000),
            message(target, abi.encodeCall(app.act, (false)), 300000)
        );
        d.executeMessages(rr, 0, true);
        assertTrue(d.isExecutableTarget(target));
        assertEq(Application(target).last(), caller);
        assertEq(Application(target).calls(), 1);
        check(a, ResultCode.Succeeded);
        check(b, ResultCode.Succeeded);
    }

    function testDelegationResolvesOneHopAndKeepsOriginalTarget() external {
        address authority = makeAddr("authority");
        address second = makeAddr("second");
        bytes memory data = abi.encodeCall(app.act, (false));
        Envelope memory e = message(authority, data, 300000);
        bytes32 id = BridgeCodec.messageID(source, 0, e);
        MessageRange[] memory rr = new MessageRange[](1);
        rr[0] = one(e, 0, 2);

        vm.etch(authority, abi.encodePacked(hex"ef0100", address(4)));
        d.executeMessages(rr, 0, false);
        check(id, ResultCode.None);
        assertEq(caller.code.length, 0);
        rr[0].rootProof = "";
        vm.etch(authority, abi.encodePacked(hex"ef0100", second));
        d.executeMessages(rr, 0, false);
        check(id, ResultCode.None);

        // The second designator is code at the first delegate. Executing
        // it fails. A second resolution would invoke the application.
        vm.etch(second, abi.encodePacked(hex"ef0100", address(app)));
        assertTrue(d.isExecutableTarget(authority));
        vm.expectRevert(IGenericCaller.CallFailed.selector);
        d.executeMessages(rr, 0, false);
        check(id, ResultCode.None);
        assertEq(caller.code.length, 0);

        vm.etch(authority, abi.encodePacked(hex"ef0100", address(app)));
        d.executeMessages(rr, 0, true);
        check(id, ResultCode.Succeeded);
        assertEq(Application(authority).last(), caller);
        assertEq(Application(authority).calls(), 1);
        assertEq(app.calls(), 0);
        d.executeMessages(rr, 0, false);
        assertEq(Application(authority).calls(), 1);
    }

    function testOrdinaryShortCodeAndBridgeAsApplication() external {
        address target = makeAddr("short");
        // CALLER, CALLVALUE and ADDRESS in separate storage slots. The
        // 23-byte runtime runs as an ordinary program.
        vm.etch(target, bytes.concat(hex"335f55346001553060025500", new bytes(11)));
        assertEq(target.code.length, 23);
        (MessageRange[] memory rr, bytes32 a, bytes32 b,) = pair(
            message(target, "", 300000), message(address(d), abi.encodeCall(d.isExecutableTarget, (target)), 160000)
        );
        vm.deal(caller, 1 ether);
        d.executeMessages(rr, 0, true);
        assertEq(caller.balance, 1 ether);
        assertEq(vm.load(target, 0), bytes32(uint256(uint160(caller))));
        assertEq(vm.load(target, bytes32(uint256(1))), 0);
        assertEq(vm.load(target, bytes32(uint256(2))), bytes32(uint256(uint160(target))));
        check(a, ResultCode.Succeeded);
        check(b, ResultCode.Succeeded);
        MessageRange[] memory limited = new MessageRange[](1);
        limited[0] = one(message(address(d), abi.encodeCall(d.pauseDelivery, (true)), 160000), 64, 3);
        vm.expectRevert(IGenericCaller.CallFailed.selector);
        d.executeMessages(limited, 0, false);
        assertFalse(d.paused());
        check(BridgeCodec.messageID(source, 64, limited[0].messages[0]), ResultCode.None);
    }
}

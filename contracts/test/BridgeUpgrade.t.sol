// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {DispatcherFixture} from "./GenericDelivery.t.sol";
import {ITransparentUpgradeableProxy} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {ProxyAdmin} from "@openzeppelin/contracts/proxy/transparent/ProxyAdmin.sol";
import {MessageRange, Envelope, ResultCode} from "../contracts/shared/bridge/Bridge.sol";
import {BridgeCodec as B} from "../contracts/shared/bridge/BridgeCodec.sol";
import {DevelopmentERC20} from "../contracts/dev/l1/DevelopmentERC20.sol";

contract BridgeUpgradeTest is DispatcherFixture {
    function _upgrade() private {
        ProxyAdmin admin = ProxyAdmin(vm.computeCreateAddress(address(d), 1));
        assertEq(admin.owner(), address(this));
        admin.upgradeAndCall(ITransparentUpgradeableProxy(address(d)), address(implementation()), "");
        assertEq(d.owner(), address(this));
        assertEq(d.sourceDomain(), source);
        assertEq(factory.callerAddress(source, sender), caller);
    }

    function testFirstConsumptionAfterLaterAcceptanceAndUpgrade() external {
        DevelopmentERC20 token = new DevelopmentERC20("Credit", "CR", address(this));
        token.approve(caller, 20);
        Envelope memory e =
            message(address(token), abi.encodeCall(token.transferFrom, (address(this), sender, 10)), 500000);
        MessageRange[] memory ranges = new MessageRange[](1);
        ranges[0] = one(e, 0, 2);
        bytes32 id = B.messageID(source, 0, e);
        d.setMessageDisabled(id, true);
        d.executeMessages(ranges, 0, false);
        bytes32 digest = d.authenticatedRoots(1, id);
        assertEq(digest, keccak256(ranges[0].rootProof));
        MessageRange memory later = one(e, 64, 3);
        _upgrade();
        assertEq(d.authenticatedRoots(1, id), digest);
        check(id, ResultCode.Disabled);
        assertEq(caller.code.length, 0);
        d.setMessageDisabled(id, false);
        ranges[0].rootProof = "";
        d.executeMessages(ranges, 0, true);
        check(id, ResultCode.Succeeded);
        assertEq(token.allowance(address(this), caller), 10);
        bytes32 runtime = caller.codehash;
        _upgrade();
        d.executeMessages(ranges, 0, false);
        assertEq(token.balanceOf(sender), 10);
        ranges[0] = later;
        d.executeMessages(ranges, 0, true);
        assertEq(caller.codehash, runtime);
        assertEq(token.allowance(address(this), caller), 0);
        assertEq(token.balanceOf(sender), 20);
    }

    function testMissingOutboxBindingAndOwnerProtection() external {
        vm.expectRevert();
        d.initialize(address(this), "changed");
        vm.expectRevert();
        d.renounceOwnership();
        d.transferOwnership(sender);
        d.transferOwnership(address(0));
        vm.prank(sender);
        vm.expectRevert();
        d.acceptOwnership();
        assertEq(d.owner(), address(this));
    }
}

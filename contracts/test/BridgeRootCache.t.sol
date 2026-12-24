// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {BridgeFixture} from "./BridgeFixture.sol";
import {AssetTransfer, AssetKind, MessageRange, MessageType, Envelope} from "../contracts/shared/bridge/Bridge.sol";

contract BridgeRootCacheTest is BridgeFixture {
    function testWaitingRootSurvivesOriginEviction() external {
        bytes32 c = _both(AssetKind.Standard);
        token.approve(address(escrow), 60);
        AssetTransfer memory t = AssetTransfer(c, 30, USER, RETURN);
        bytes32 id = hub.sendAsset{value: 17}(t, em, 1);
        MessageRange[] memory rr = _range(true, 0, address(this), t);
        bytes32 origin = abi.decode(rr[0].rootProof, (bytes32));
        l2.setMessageDisabled(id, true);
        vm.expectRevert();
        l2.executeMessages(rr, 0, true);
        assertEq(l2.authenticatedRoots(1, id), 0);
        l2.executeMessages(rr, 0, false);
        bytes32 first = keccak256(rr[0].rootProof);
        assertEq(l2.authenticatedRoots(1, id), first);
        assertEq(vm.load(address(l2), _m(id, uint256(_m(bytes32(uint256(1)), 3)))), first);
        hub.sendAsset{value: 17}(t, em, 1);
        assertEq(hub.sealedRoot(0), id);
        assertEq(hub.sealedRoot(1), 0);
        for (uint256 i; i < 16; ++i) _apply(keccak256(abi.encode(i)));
        vm.expectRevert();
        origins.getOrigin(origin);
        MessageRange[] memory later = _range(true, 0, address(this), t);
        l2.executeMessages(later, 0, false);
        assertEq(l2.authenticatedRoots(1, id), first);
        rr[0].rootProof = "";
        rr[0].messages[0].sourceSender = USER;
        vm.expectRevert();
        l2.executeMessages(rr, 0, false);
        rr[0].messages[0].sourceSender = address(this);
        l2.setMessageDisabled(id, false);
        l2.executeMessages(rr, 0, true);
        assertEq(rep.balanceOf(USER), 30);
    }

    function testFirstSealedProofAfterOriginEviction() external {
        bytes32 c = _both(AssetKind.Standard);
        token.approve(address(escrow), 60);
        AssetTransfer memory t = AssetTransfer(c, 30, USER, RETURN);
        bytes32 id = hub.sendAsset{value: 17}(t, em, 1);
        MessageRange[] memory old = _range(true, 0, address(this), t);
        hub.sendAsset{value: 17}(t, em, 1);
        for (uint256 i; i < 16; ++i) _apply(keccak256(abi.encode(i)));
        vm.expectRevert();
        l2.executeMessages(old, 0, false);
        l2.executeMessages(_range(true, 0, address(this), t), 0, true);
        assertEq(uint256(vm.load(address(l2), _m(id, 0))), 1);
        assertEq(rep.balanceOf(USER), 30);
    }
}

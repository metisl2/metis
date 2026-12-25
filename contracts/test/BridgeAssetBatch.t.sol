// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {BridgeFixture} from "./BridgeFixture.sol";
import {
    IOutbox,
    IDispatcher,
    IRepresentation,
    AssetKind,
    AssetTransfer,
    Envelope,
    MessageRange,
    ResultCode
} from "../contracts/shared/bridge/Bridge.sol";
import {EpochIMT} from "../contracts/shared/proofs/EpochIMT.sol";
import {IERC20} from "@openzeppelin/contracts/token/ERC20/IERC20.sol";
import {L2_OPERATIONS_VAULT} from "../contracts/l2/system/SystemAddresses.sol";

contract BridgeAssetBatchTest is BridgeFixture {
    function _beforeInstall() internal override {
        fixtureCapacity = 2;
    }

    function _deliver(bool deposit, bytes32 c) private {
        IOutbox source = deposit ? IOutbox(address(hub)) : IOutbox(address(outbox));
        IDispatcher target = deposit ? IDispatcher(address(l2)) : IDispatcher(address(l1));
        IERC20 received = deposit ? IERC20(address(rep)) : IERC20(address(token));
        AssetTransfer memory t = AssetTransfer(c, 30, address(this), RETURN);
        bytes32 s = deposit ? em : me;
        bytes32 a = source.sendAsset{value: deposit ? 17 : 13}(t, s, 1);
        MessageRange memory early = _range(deposit, 0, address(this), t)[0];
        if (deposit) hub.setFees(10, 2, 3, 29);
        else outbox.setFees(29);
        bytes32 b = source.sendAsset{value: 29}(t, s, 2);
        MessageRange memory full = _range(deposit, 1, address(this), t)[0];
        bytes32 root = keccak256(abi.encode(a, b));
        (bytes32 actual, uint64 count,) = source.checkpoint();
        assertEq(count, 2);
        assertEq(actual, root);
        target.setMessageDisabled(a, true);
        uint256 balance = received.balanceOf(address(this));
        uint256 saved = vm.snapshotState();
        for (uint256 mode; mode < 2; ++mode) {
            // Open both leaves together, then on a separate branch prove
            // the first under the historical singleton and the second under R=2.
            MessageRange[] memory rr = new MessageRange[](mode + 1);
            if (mode == 0) {
                Envelope[] memory messages = new Envelope[](2);
                messages[0] = early.messages[0];
                messages[1] = full.messages[0];
                rr[0] = MessageRange(2, full.rootProof, 0, messages, new bytes32[](0));
            } else {
                rr[0] = early;
                rr[1] = full;
                rr[1].auxiliaryHashes = new bytes32[](1);
                rr[1].auxiliaryHashes[0] = a;
            }
            rr[0].auxiliaryHashes = new bytes32[](1);
            vm.expectRevert(EpochIMT.InvalidRange.selector);
            target.executeMessages(rr, 0, false);
            rr[0].auxiliaryHashes = new bytes32[](0);
            vm.expectRevert(IDispatcher.InvalidDelivery.selector);
            target.executeMessages(rr, 0, true);
            assertEq(target.authenticatedRoots(2, root), 0);
            assertEq(received.balanceOf(address(this)), balance);
            vm.expectEmit(address(target));
            emit IDispatcher.MessageExecuted(b);
            target.executeMessages(rr, 0, false);
            assertEq(target.authenticatedRoots(2, root), keccak256(rr[mode].rootProof));
            if (mode == 1) assertEq(target.authenticatedRoots(1, a), keccak256(rr[0].rootProof));
            for (uint256 i; i < rr.length; ++i) rr[i].rootProof = "";
            target.executeMessages(rr, 0, false);
            assertEq(uint256(vm.load(address(target), _m(a, 0))), uint8(ResultCode.Disabled));
            assertEq(uint256(vm.load(address(target), _m(b, 0))), uint8(ResultCode.Succeeded));
            assertEq(received.balanceOf(address(this)), balance + 30);

            target.setMessageDisabled(a, false);
            if (deposit) {
                vm.mockCallRevert(
                    address(rep), abi.encodeWithSelector(IRepresentation.mintBridgeAsset.selector), hex"abcd"
                );
            } else {
                deal(address(token), address(escrow), 0);
            }
            vm.expectRevert();
            target.executeMessages(rr, 0, false);
            assertEq(uint256(vm.load(address(target), _m(a, 0))), 0);
            assertEq(received.balanceOf(address(this)), balance + 30);
            if (deposit) {
                vm.clearMockedCalls();
            } else {
                assertEq(escrow.lockedERC20(address(token)), 30);
                assertEq(escrow.lockedPrincipal(address(token)), 0);
                deal(address(token), address(escrow), 30);
            }
            vm.expectEmit(address(target));
            emit IDispatcher.MessageExecuted(a);
            target.executeMessages(rr, 0, false);
            target.executeMessages(rr, 0, false);
            assertEq(uint256(vm.load(address(target), _m(a, 0))), uint8(ResultCode.Succeeded));
            assertEq(received.balanceOf(address(this)), balance + 60);
            if (mode == 0) assertTrue(vm.revertToState(saved));
        }
    }

    function testDisabledMembersAndFailedPrincipalRemainRetryableInBothDirections() external {
        bytes32 c = _both(AssetKind.Standard);
        uint256 start = token.balanceOf(address(this));
        token.approve(address(escrow), 60);
        _deliver(true, c);
        assertEq(rep.totalSupply(), 60);
        assertEq(token.allowance(address(this), address(escrow)), 0);
        rep.approve(address(outbox), 60);
        _deliver(false, c);
        assertEq(rep.allowance(address(this), address(outbox)), 0);
        assertEq(token.balanceOf(address(this)), start);
        assertEq(escrow.lockedERC20(address(token)), 0);
        assertEq(token.balanceOf(address(escrow)), 0);
        assertEq(rep.totalSupply(), 0);
        assertEq(address(vault).balance, 46);
        assertEq(L2_OPERATIONS_VAULT.balance, 42);
    }
}

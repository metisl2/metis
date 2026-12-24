// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {BridgeFixture} from "./BridgeFixture.sol";
import {ITransparentUpgradeableProxy} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {ProxyAdmin} from "@openzeppelin/contracts/proxy/transparent/ProxyAdmin.sol";
import {L1BridgeHub} from "../contracts/l1/L1BridgeHub.sol";
import {
    IRegistry,
    IOutbox,
    Envelope,
    AssetKind,
    AssetTransfer,
    DebitStatus,
    IDispatcher,
    MessageRange,
    ResultCode,
    StateOpening
} from "../contracts/shared/bridge/Bridge.sol";

abstract contract AssetUpgradeFixture is BridgeFixture {
    function _upgrade(address proxy, string memory name, bytes memory args) private {
        ProxyAdmin admin = ProxyAdmin(vm.computeCreateAddress(proxy, 1));
        assertEq(admin.owner(), address(this));
        admin.upgradeAndCall(ITransparentUpgradeableProxy(proxy), deployCode(name, args), "");
    }

    function _install() internal {
        vm.chainId(1);
        _upgrade(address(escrow), "L1BridgeEscrow.sol:L1BridgeEscrow", abi.encode(hub, l1, metis, r1));
        _upgrade(
            address(l1),
            "L1BridgeDispatcher.sol:L1BridgeDispatcher",
            abi.encode(outbound, fixtureCapacity, l1.factory(), records, uint64(10), r1, hub, escrow)
        );
        _upgrade(
            address(hub),
            "L1BridgeHub.sol:L1BridgeHub",
            abi.encode(
                inbound,
                L1BridgeHub.Config(IRegistry(address(r1)), address(escrow), records, address(l1), address(vault), 10)
            )
        );
        assertEq(hub.sourceDomain(), em);
        assertEq(l1.sourceDomain(), me);
        assertEq(hub.owner(), address(this));
        vm.chainId(3);
    }
}

contract BridgeAssetUpgradeTest is AssetUpgradeFixture {
    function testPendingDepositAndPriorSpendersSurviveReplacementRoute() external {
        bytes32 prior = _both(AssetKind.Standard);
        token.approve(address(escrow), 60);
        AssetTransfer memory t = AssetTransfer(prior, 30, address(this), RETURN);
        hub.sendAsset{value: 17}(t, em, 1);
        MessageRange[] memory pending = _range(true, 0, address(this), t);
        rep.approve(address(outbox), 30);
        bytes32 replacement = _register(AssetKind.Standard, 2, 2);
        assertNotEq(replacement, prior);
        _withdrawal(replacement);
        outbox.closeAssetSending(prior, replacement);
        _install();

        l2.executeMessages(pending, 0, true);
        assertEq(rep.balanceOf(address(this)), 30);
        assertEq(token.allowance(address(this), address(escrow)), 30);
        assertEq(rep.allowance(address(this), address(outbox)), 30);
        assertEq(escrow.lockedPrincipal(address(token)), 30);
        vm.expectRevert();
        outbox.sendAsset{value: 13}(t, me, 1);
        t.mappingCommitment = replacement;
        outbox.sendAsset{value: 13}(t, me, 1);
        l1.executeMessages(_range(false, 0, address(this), t), 0, true);
        assertEq(rep.totalSupply(), 0);
        assertEq(rep.allowance(address(this), address(outbox)), 0);
        assertEq(token.allowance(address(this), address(escrow)), 30);
        assertEq(escrow.lockedERC20(address(token)), 0);
        assertEq(token.balanceOf(address(escrow)), 0);
    }

    function testPriorDebitAndUncachedRootRemainRefundable() external {
        bytes32 c = _both(AssetKind.Standard);
        token.approve(address(escrow), 60);
        AssetTransfer memory t = AssetTransfer(c, 30, USER, RETURN);
        bytes32 first = hub.sendAsset{value: 17}(t, em, 1);
        MessageRange[] memory prior = _range(true, 0, address(this), t);
        l2.setMessageDisabled(first, true);
        l2.executeMessages(prior, 0, false);
        bytes32 digest = keccak256(prior[0].rootProof);
        assertEq(l2.authenticatedRoots(1, first), digest);
        bytes32 second = hub.sendAsset{value: 17}(t, em, 1);
        MessageRange[] memory pending = _range(true, 1, address(this), t);
        assertEq(l2.authenticatedRoots(2, second), 0);
        _install();
        assertEq(escrow.lockedERC20(address(token)), 60);
        assertEq(hub.sealedRoot(0), first);
        (bytes32 root, uint64 count, uint64 k) = hub.checkpoint();
        assertEq(root, second);
        assertEq(count, 2);
        assertEq(k, 1);

        l2.setMessageDisabled(first, false);
        prior[0].rootProof = "";
        l2.executeMessages(prior, 0, true);
        assertEq(rep.balanceOf(USER), 30);
        vm.expectEmit(address(l2));
        emit IDispatcher.AssetCancelled(second, ResultCode.CancelledByRecipient, 0);
        vm.prank(USER);
        l2.cancelAsset(pending[0]);
        assertEq(l2.authenticatedRoots(2, second), keccak256(pending[0].rootProof));
        (bytes32 state, StateOpening memory p) = _slot(address(l2), _m(second, 0));
        (uint64 h, bytes32 accepted) = _accept(state);
        vm.expectEmit(address(l1));
        emit IDispatcher.PrincipalRefunded(second, RETURN, 30);
        l1.refundAsset(1, address(this), t, h, accepted, p);
        _install();
        l2.executeMessages(pending, 0, false);
        vm.expectRevert();
        l1.refundAsset(1, address(this), t, h, accepted, p);
        assertEq(uint8(hub.debit(second)), uint8(DebitStatus.Refunded));
        assertEq(token.balanceOf(RETURN), 30);
        assertEq(escrow.lockedPrincipal(address(token)), rep.totalSupply());
        assertEq(escrow.lockedPrincipal(address(token)), 30);
        assertEq(address(vault).balance, 34);
    }
}

contract BridgeEpochUpgradeTest is AssetUpgradeFixture {
    function _beforeInstall() internal override {
        fixtureCapacity = 3;
    }

    function _checkpoint(bytes32 wantRoot, uint64 wantCount) private view {
        (bytes32 root, uint64 count, uint64 capacity) = hub.checkpoint();
        assertEq(root, wantRoot);
        assertEq(count, wantCount);
        assertEq(capacity, 3);
    }

    function testAppendThroughEmptyPartialAndFullUpgrades() external {
        bytes32 c = _both(AssetKind.Standard);
        token.approve(address(escrow), 120);
        AssetTransfer memory t = AssetTransfer(c, 30, USER, RETURN);
        _install();
        _checkpoint(0, 0);
        bytes32 a = hub.sendAsset{value: 17}(t, em, 1);
        MessageRange[] memory prior = _range(true, 0, address(this), t);
        _install();
        _checkpoint(a, 1);
        bytes32 b = hub.sendAsset{value: 17}(t, em, 1);
        bytes32 pair = keccak256(abi.encode(a, b));
        _checkpoint(pair, 2);
        bytes32 third = hub.sendAsset{value: 17}(t, em, 1);
        bytes32 root = keccak256(abi.encode(pair, third));
        _install();
        _checkpoint(root, 3);
        assertEq(hub.sealedRoot(0), 0);
        vm.expectEmit(address(hub));
        emit IOutbox.EpochSealed(0, root);
        bytes32 next = hub.sendAsset{value: 17}(t, em, 1);
        _checkpoint(next, 4);
        assertEq(hub.sealedRoot(0), root);
        assertEq(l2.authenticatedRoots(1, a), 0);
        assertEq(l2.authenticatedRoots(3, root), 0);

        // Recover nonce 0 from the original projection. Open nonces 1 and 2
        // together from the sealed root under an origin after rollover.
        l2.executeMessages(prior, 0, true);
        MessageRange[] memory rest = new MessageRange[](2);
        Envelope[] memory messages = new Envelope[](2);
        messages[0] = prior[0].messages[0];
        messages[1] = messages[0];
        bytes32[] memory siblings = new bytes32[](1);
        siblings[0] = a;
        rest[0] = MessageRange(3, _proof(2), 1, messages, siblings);
        rest[1] = _range(true, 3, address(this), t)[0];
        l2.executeMessages(rest, 0, true);
        assertEq(l2.authenticatedRoots(3, root), keccak256(rest[0].rootProof));
        rest[0].rootProof = "";
        rest[1].rootProof = "";
        l2.executeMessages(rest, 0, false);
        assertEq(rep.balanceOf(USER), 120);
        assertEq(rep.totalSupply(), 120);
        assertEq(escrow.lockedPrincipal(address(token)), 120);
        assertEq(token.balanceOf(address(escrow)), 120);
        assertEq(token.allowance(address(this), address(escrow)), 0);
        assertEq(address(vault).balance, 68);
    }
}

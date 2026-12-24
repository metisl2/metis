// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {BridgeFixture} from "./BridgeFixture.sol";
import {BridgeCodec as B} from "../contracts/shared/bridge/BridgeCodec.sol";
import {
    AssetKind,
    AssetTransfer,
    DebitStatus,
    Envelope,
    IDispatcher,
    IOutbox,
    MessageRange,
    MessageType,
    ResultCode,
    StateOpening
} from "../contracts/shared/bridge/Bridge.sol";
import {L2_OPERATIONS_VAULT, L2_NATIVE_RESERVE} from "../contracts/l2/system/SystemAddresses.sol";
import {ReentrancyGuardTransient} from "@openzeppelin/contracts/utils/ReentrancyGuardTransient.sol";

contract ReplyApplication {
    bytes32 public reply;
    address public caller;

    function respond(IDispatcher d, IOutbox outbox, bytes32 source) external {
        (, address who,) = d.activeGenericCall();
        require(msg.sender == who);
        caller = who;
        try d.executeMessages(new MessageRange[](0), 0, false) {
            revert();
        } catch (bytes memory err) {
            require(bytes4(err) == ReentrancyGuardTransient.ReentrancyGuardReentrantCall.selector);
        }
        reply = outbox.sendGeneric{value: 13}(address(4), hex"beef", 40000, source, 1);
    }

    function cancel(IDispatcher d, MessageRange calldata r) external {
        d.cancelAsset(r);
    }
}

contract BridgeCallbacksTest is BridgeFixture {
    function testAuthenticatedReplyRollbackAndThirdPartyRetry() external {
        _bootstrap();
        l2.prepareGenericReceiving();
        (bytes32 state, StateOpening memory p) = _slot(address(l2), _m(em, 2));
        (uint64 h, bytes32 accepted) = _accept(state);
        hub.enableGenericSending(h, accepted, p);
        (bytes32 s,,) = outbox.executionCheckpoint();
        assertEq(s, 0);
        l1.prepareGenericReceiving(h, accepted);
        (state, p) = _slot(address(l1), _m(me, 2));
        outbox.enableGenericSending(_apply(state), p);
        ReplyApplication app = new ReplyApplication();
        vm.deal(address(app), 13);
        bytes memory data = abi.encodeCall(app.respond, (l2, outbox, me));
        (,, uint256 fee,,) = hub.quoteGeneric(10000, data.length);
        bytes32 id = hub.sendGeneric{value: fee}(address(app), data, 10000, em, 1);
        Envelope[] memory items = new Envelope[](1);
        items[0] = Envelope(address(this), MessageType.GenericCall, abi.encode(address(app), data, uint64(10000)));
        MessageRange[] memory rr = new MessageRange[](1);
        rr[0] = MessageRange(1, _proof(0), 0, items, new bytes32[](0));
        hub.setGenericLimits(1, 0);
        vm.expectRevert();
        l2.executeMessages(rr, 50, false);
        assertEq(l2.authenticatedRoots(1, id), 0);
        assertEq(address(app).balance, 13);
        assertEq(address(vault).balance, fee);
        assertEq(L2_OPERATIONS_VAULT.balance, 0);
        vm.prank(USER);
        l2.executeMessages(rr, 800000, true);
        assertEq(app.caller(), l2.factory().callerAddress(em, address(this)));
        assertEq(address(app).balance, 0);
        assertEq(L2_OPERATIONS_VAULT.balance, 13);
        assertEq(address(vault).balance, fee);
        (bytes32 active, address who, bytes32 commitment) = l2.activeGenericCall();
        assertEq(active, 0);
        assertEq(who, address(0));
        assertEq(commitment, 0);
        vm.prank(RETURN);
        l2.executeMessages(rr, 800000, false);
        items[0] =
            Envelope(address(app), MessageType.GenericCall, abi.encode(address(4), bytes(hex"beef"), uint64(40000)));
        bytes32 reply = B.messageID(me, 0, items[0]);
        assertEq(app.reply(), reply);
        (bytes32 root, uint64 count,) = outbox.checkpoint();
        assertEq(count, 1);
        assertEq(root, reply);
        (h, accepted) = _accept(0);
        rr[0] = MessageRange(1, abi.encode(h, accepted), 0, items, new bytes32[](0));
        vm.expectEmit(address(l1));
        emit IDispatcher.MessageExecuted(reply);
        l1.executeMessages(rr, 0, true);
        (ResultCode r,) = l1.result(reply);
        assertEq(uint8(r), uint8(ResultCode.Succeeded));
    }

    function testClosedWithdrawalRecipientAndRetirementCompete() external {
        _bootstrap();
        bytes32 first = _register(AssetKind.METIS, 1, 2);
        bytes32 next = _register(AssetKind.METIS, 2, 2);
        _withdrawal(first);
        _withdrawal(next);
        ReplyApplication app = new ReplyApplication();
        AssetTransfer memory t = AssetTransfer(first, 30, address(app), RETURN);
        uint256 beforeBalance = L2_NATIVE_RESERVE.balance;
        bytes32 id = outbox.sendAsset{value: 43}(t, me, 1);
        MessageRange[] memory rr = _range(false, 0, address(this), t);
        outbox.closeAssetSending(first, next);
        vm.expectRevert();
        l1.cancelAsset(rr[0]);
        assertTrue(metis.transfer(address(escrow), 30));
        uint256 saved = vm.snapshotState();
        // Source closure alone still permits execution. Even a subsequent
        // retirement cannot reopen the paid message for cancellation.
        vm.expectEmit(address(l1));
        emit IDispatcher.MessageExecuted(id);
        l1.executeMessages(rr, 0, true);
        assertEq(metis.balanceOf(address(app)), 30);
        assertEq(escrow.lockedPrincipal(address(metis)), 0);
        vm.expectRevert();
        app.cancel(l1, rr[0]);
        {
            (bytes32 closed, StateOpening memory proof) = _slot(address(outbox), _route(me, first));
            (uint64 closedHeight, bytes32 record) = _accept(closed);
            l1.retireAssetReceiving(first, closedHeight, record, proof);
        }
        vm.expectRevert();
        app.cancel(l1, rr[0]);
        l1.executeMessages(rr, 0, false);
        assertEq(uint256(vm.load(address(l1), _m(id, 0))), 1);
        assertEq(metis.balanceOf(address(app)), 30);
        {
            (bytes32 paid, StateOpening memory outcome) = _slot(address(l1), _m(id, 0));
            bytes32 applied = _apply(paid);
            vm.expectRevert();
            l2.refundAsset(0, address(this), t, applied, outcome);
        }
        assertEq(uint8(outbox.debit(id)), uint8(DebitStatus.Recorded));
        assertEq(RETURN.balance, 0);
        assertTrue(vm.revertToState(saved));

        vm.expectEmit(address(l1));
        emit IDispatcher.AssetCancelled(id, ResultCode.CancelledByRecipient, 0);
        app.cancel(l1, rr[0]);
        assertEq(uint256(vm.load(address(l1), _m(id, 0))), 2);
        l1.executeMessages(rr, 0, false);
        assertEq(escrow.lockedPrincipal(address(metis)), 30);
        assertEq(metis.balanceOf(address(app)), 0);
        assertEq(uint256(vm.load(address(l1), _m(id, 0))), 2);
        assertTrue(vm.revertToState(saved));
        (bytes32 state, StateOpening memory p) = _slot(address(outbox), _route(me, first));
        (uint64 h, bytes32 accepted) = _accept(state);
        l1.retireAssetReceiving(first, h, accepted, p);
        vm.expectEmit(address(l1));
        emit IDispatcher.AssetCancelled(id, ResultCode.CancelledByRetirement, 1);
        app.cancel(l1, rr[0]);
        assertEq(uint256(vm.load(address(l1), _m(id, 0))), 0x103);
        (state, p) = _slot(address(l1), _m(id, 0));
        bytes32 origin = _apply(state);
        vm.expectRevert();
        l2.refundAsset(0, address(app), t, origin, p);
        vm.expectRevert();
        l2.refundAsset(1, address(this), t, origin, p);
        assertEq(uint8(outbox.debit(id)), uint8(DebitStatus.Recorded));
        assertEq(metis.balanceOf(address(app)), 0);
        assertEq(escrow.lockedPrincipal(address(metis)), 30);
        vm.expectEmit(address(l2));
        emit IDispatcher.PrincipalRefunded(id, RETURN, 30);
        l2.refundAsset(0, address(this), t, origin, p);
        assertEq(RETURN.balance, 30);
        assertEq(L2_NATIVE_RESERVE.balance, beforeBalance);
        assertEq(L2_OPERATIONS_VAULT.balance, 13);
        assertEq(uint8(outbox.debit(id)), uint8(DebitStatus.Refunded));
        vm.expectRevert();
        l2.refundAsset(0, address(this), t, origin, p);
    }
}

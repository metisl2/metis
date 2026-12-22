// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Test} from "forge-std/Test.sol";
import {SafeCast} from "@openzeppelin/contracts/utils/math/SafeCast.sol";
import {Ownable} from "@openzeppelin/contracts/access/Ownable.sol";
import {ReentrancyGuardTransient} from "@openzeppelin/contracts/utils/ReentrancyGuardTransient.sol";
import {L2Treasury} from "../contracts/l2/assets/L2Treasury.sol";
import {L2RequestHub} from "../contracts/l2/requests/L2RequestHub.sol";
import {SequencerRequests} from "../contracts/l2/requests/SequencerRequests.sol";
import {RequestQueue} from "../contracts/l2/requests/RequestQueue.sol";
import {RequestFunding, KeyReveal} from "../contracts/l2/requests/RequestFunding.sol";
import {
    AuctionParameters,
    DAPricing,
    RewardParameters,
    ExecutionLimits
} from "../contracts/l2/requests/RequestCodec.sol";
import {Request, RequestKind} from "../contracts/l2/requests/Request.sol";
import {L2DepositEscrow} from "../contracts/l2/requests/L2DepositEscrow.sol";
import {
    SYSTEM_CALLER,
    L2_OPERATIONS_VAULT,
    L2_DEPOSIT_ESCROW,
    L2_TREASURY,
    L2_REQUEST_HUB
} from "../contracts/l2/system/SystemAddresses.sol";
import {Unauthorized} from "../contracts/l2/system/SystemAccess.sol";

/// @dev Checks capacity and export order for the execution request queue.
contract RequestHubTest is Test {
    L2RequestHub private hub;

    function setUp() external {
        hub = new L2RequestHub(address(this), bytes32(uint256(1)), 0);
        for (uint64 i; i < hub.QUEUE_CAPACITY() / 2; ++i) {
            hub.proposeKeyRevealTimeout(i + 1);
        }
    }

    function testUnknownGovernanceMemberDoesNotAllocate() external {
        uint64 before = hub.allocated();
        vm.expectRevert(SequencerRequests.UnauthorizedMember.selector);
        hub.authorizeSequencer(0, true);
        vm.expectRevert(SequencerRequests.UnauthorizedMember.selector);
        hub.authorizeSequencer(0, false);
        vm.expectRevert(SequencerRequests.UnauthorizedMember.selector);
        hub.restoreSequencer(0);
        vm.expectRevert(SequencerRequests.UnauthorizedMember.selector);
        hub.forceRemoveSequencer(0);
        assertEq(hub.allocated(), before);
    }

    function testFullQueuePreservesFrontier() external {
        uint64 capacity = 128;
        assertEq(hub.QUEUE_CAPACITY(), capacity);
        for (uint64 i = hub.allocated(); i < capacity; ++i) {
            assertEq(hub.proposeKeyRevealTimeout(i + 1), i + 1);
        }
        vm.expectRevert(RequestQueue.RequestQueueFull.selector);
        hub.proposeKeyRevealTimeout(1);
        assertEq(hub.allocated(), capacity);
        assertEq(hub.exported(), 0);
        vm.expectRevert(Unauthorized.selector);
        hub.dequeue();
        vm.prank(SYSTEM_CALLER);
        bytes[] memory prefix = hub.dequeue();
        assertEq(prefix.length, 16);
        for (uint64 i; i < prefix.length; ++i) {
            Request memory r = abi.decode(prefix[i], (Request));
            assertEq(r.sequence, i + 1);
            assertEq(r.entity, 4);
            assertEq(r.values[0], i + 1);
            assertEq(r.applicant, address(this));
        }
        assertEq(hub.proposeKeyRevealTimeout(1), capacity + 1);
    }
}

/// @dev Checks refund retry after a recipient rejects payment.
contract DepositRefundTest is Test {
    bool private acceptRefund;

    /// @dev Accept or reject the fixture refund according to the test flag.
    receive() external payable {
        require(acceptRefund);
    }

    function testRefundCanBeRetriedAfterRecipientReverts() external {
        deployCodeTo(
            "L2RequestHub.sol:L2RequestHub", abi.encode(address(this), bytes32(uint256(1)), uint256(0)), L2_REQUEST_HUB
        );
        deployCodeTo("L2DepositEscrow.sol:L2DepositEscrow", L2_DEPOSIT_ESCROW);
        L2DepositEscrow escrow = L2DepositEscrow(L2_DEPOSIT_ESCROW);
        L2RequestHub hub = L2RequestHub(L2_REQUEST_HUB);
        hub.authorizeSequencerCreation(address(this));
        uint64 sequence =
            hub.createSequencer{value: 30 gwei}(address(this), 30, KeyReveal(keccak256("first"), address(this), 0));
        // A second deposit can fund a duplicate transfer if the status check regresses.
        hub.authorizeSequencerCreation(address(this));
        hub.createSequencer{value: 30 gwei}(
            address(this), 30, KeyReveal(keccak256("second"), makeAddr("second recipient"), 0)
        );
        vm.prank(SYSTEM_CALLER);
        escrow.resolve(sequence, address(this), address(this), 30, false);

        uint256 before = address(this).balance;
        vm.expectCall(address(this), 30 gwei, "");
        vm.expectRevert(L2DepositEscrow.RefundTransferFailed.selector);
        escrow.claimRefund(sequence);
        (,,, L2DepositEscrow.Status status) = escrow.deposits(sequence);
        assertEq(uint8(status), uint8(L2DepositEscrow.Status.Refundable));
        assertEq(address(escrow).balance, 60 gwei);
        assertEq(address(this).balance, before);

        acceptRefund = true;
        vm.prank(makeAddr("refund caller"));
        escrow.claimRefund(sequence);
        (,,, status) = escrow.deposits(sequence);
        assertEq(uint8(status), uint8(L2DepositEscrow.Status.Refunded));
        vm.expectRevert(L2DepositEscrow.DepositNotRefundable.selector);
        escrow.claimRefund(sequence);
        assertEq(address(escrow).balance, 30 gwei);
        assertEq(address(this).balance, before + 30 gwei);
    }
}

/// @dev Checks funded admission, system resolution and treasury spending.
contract FundedRequestTest is Test {
    L2DepositEscrow private escrow = L2DepositEscrow(L2_DEPOSIT_ESCROW);
    L2RequestHub private hub = L2RequestHub(L2_REQUEST_HUB);
    uint64 private nested;
    bool private attempted;

    function setUp() external {
        deployCodeTo(
            "L2RequestHub.sol:L2RequestHub", abi.encode(address(this), bytes32(uint256(1)), uint256(0)), L2_REQUEST_HUB
        );
        deployCodeTo("L2DepositEscrow.sol:L2DepositEscrow", L2_DEPOSIT_ESCROW);
        SequencerRequests.IdentityUpdate[] memory updates = new SequencerRequests.IdentityUpdate[](2);
        updates[0] = SequencerRequests.IdentityUpdate(0, address(this), false, address(0), 0);
        updates[1] = SequencerRequests.IdentityUpdate(1, address(this), false, address(0), 0);
        vm.prank(SYSTEM_CALLER);
        hub.syncSequencers(updates);
    }

    function testProposalEncoding() external {
        hub.proposeDAPricing(DAPricing(1, 2, 3, 4, 5));
        hub.proposeAuctionParameters(AuctionParameters(6, 7, 8, 9, 10));
        hub.proposeRewardParameters(RewardParameters(11, 12, 13));
        hub.proposeKeyRevealTimeout(14);
        hub.proposeExecutionLimits(ExecutionLimits(90_000_000, 0, 2 << 20));

        uint64[5][5] memory words = [
            [uint64(1), 2, 3, 4, 5],
            [uint64(6), 7, 8, 9, 10],
            [uint64(11), 12, 13, 0, 0],
            [uint64(14), 0, 0, 0, 0],
            [uint64(90_000_000), 0, 2 << 20, 0, 0]
        ];
        vm.prank(SYSTEM_CALLER);
        bytes[] memory items = hub.dequeue();
        assertEq(items.length, 5);
        for (uint64 i; i < items.length; ++i) {
            assertEq(items[i].length, 512);
            Request memory r = abi.decode(items[i], (Request));
            assertEq(uint8(r.kind), 6);
            assertEq(r.entity, i + 1);
            assertEq(abi.encode(r.values), abi.encode(words[i]));
            assertEq(r.recipient, address(0));
            assertEq(r.gweiAmount, 0);
            assertEq(r.beneficiary, address(0));
            assertEq(r.keyID, bytes32(0));
        }
    }

    function testOnlyHubOwnerCanProposeParameters() external {
        address caller = makeAddr("non-owner");
        bytes memory unauthorized = abi.encodeWithSelector(Ownable.OwnableUnauthorizedAccount.selector, caller);
        vm.startPrank(caller);
        vm.expectRevert(unauthorized);
        hub.proposeDAPricing(DAPricing(1, 2, 3, 4, 5));
        vm.expectRevert(unauthorized);
        hub.proposeAuctionParameters(AuctionParameters(100, 200, 50, 1_000, 500));
        vm.expectRevert(unauthorized);
        hub.proposeRewardParameters(RewardParameters(1, 60, 600));
        vm.expectRevert(unauthorized);
        hub.proposeKeyRevealTimeout(256);
        vm.expectRevert(unauthorized);
        hub.proposeExecutionLimits(ExecutionLimits(90_000_000, 0, 0));
        vm.stopPrank();
        assertEq(hub.allocated(), 0);
    }

    function testWithdrawalsRequireRecipientAndPositiveAmount() external {
        vm.expectRevert(SequencerRequests.ZeroRequestRecipient.selector);
        hub.withdrawBond(0, address(0), 1);
        vm.expectRevert(SequencerRequests.ZeroRequestAmount.selector);
        hub.withdrawBidBalance(0, address(this), 0);
        assertEq(hub.allocated(), 0);
    }

    function testMemberRequestSlot() external {
        address outsider = makeAddr("outsider");
        vm.deal(outsider, 1 gwei);
        vm.startPrank(outsider);
        vm.expectRevert(SequencerRequests.UnauthorizedMember.selector);
        hub.topUp{value: 1 gwei}(0);
        vm.expectRevert(SequencerRequests.UnauthorizedMember.selector);
        hub.topUpBid{value: 1 gwei}(0);
        vm.expectRevert(SequencerRequests.UnauthorizedMember.selector);
        hub.configurePayout(1, outsider);
        vm.expectRevert(SequencerRequests.UnauthorizedMember.selector);
        hub.withdrawBond(1, outsider, 1);
        vm.expectRevert(SequencerRequests.UnauthorizedMember.selector);
        hub.nominateOwner(0, outsider);
        vm.expectRevert(SequencerRequests.UnauthorizedMember.selector);
        hub.setSequencerKey(0, KeyReveal(keccak256("key"), outsider, 0));
        vm.stopPrank();

        assertEq(hub.topUp{value: 2 gwei}(0), 1);
        vm.expectRevert(SequencerRequests.MemberRequestPending.selector);
        hub.topUpBid{value: 3 gwei}(0);
        vm.expectRevert(SequencerRequests.MemberRequestPending.selector);
        hub.exitSequencer(0);
        vm.expectRevert(SequencerRequests.MemberRequestPending.selector);
        hub.configurePayout(0, outsider);
        assertEq(hub.topUpBid{value: 3 gwei}(1), 2);
        assertEq(hub.forceRemoveSequencer(0), 3);
        assertEq(escrow.escrowLiability(), 5 gwei);
        vm.prank(SYSTEM_CALLER);
        bytes[] memory items = hub.dequeue();
        for (uint64 i; i < 2; ++i) {
            Request memory r = abi.decode(items[i], (Request));
            assertEq(r.entity, i);
            assertEq(r.applicant, address(this));
            assertEq(r.recipient, address(this));
            assertEq(uint8(r.kind), i == 0 ? 0 : 16);
            (address payer, address refund, uint64 amount, L2DepositEscrow.Status status) = escrow.deposits(i + 1);
            assertEq(amount, 2 + i);
            assertEq(payer, r.applicant);
            assertEq(refund, r.recipient);
            assertEq(uint8(status), 5);
            vm.prank(SYSTEM_CALLER);
            escrow.resolve(i + 1, payer, refund, amount, false);
            (,,, status) = escrow.deposits(i + 1);
            assertEq(uint8(status), 4);
            vm.expectRevert(L2DepositEscrow.DepositNotRefundable.selector);
            escrow.claimRefund(i + 1);
            vm.prank(SYSTEM_CALLER);
            vm.expectRevert(L2DepositEscrow.DepositNotPending.selector);
            escrow.resolve(i + 1, payer, refund, amount, true);
        }
        assertEq(escrow.escrowLiability(), 0);
        assertEq(hub.topUpBid{value: 2 gwei}(0), 4);
    }

    function testHubExportCursor() external {
        // Reach a nonzero cursor through real admissions and system exports.
        for (uint64 i; i < 88; ++i) hub.restoreSequencer(0);
        vm.startPrank(SYSTEM_CALLER);
        for (uint256 i; i < 88; i += hub.BATCH_SIZE()) hub.dequeue();
        vm.stopPrank();
        assertEq(hub.allocated(), 88);
        assertEq(hub.exported(), 88);
        for (uint64 i; i < 16; ++i) hub.restoreSequencer(0);
        assertEq(hub.topUp{value: 2 gwei}(0), 105);
        vm.prank(SYSTEM_CALLER);
        hub.dequeue();
        assertEq(hub.exported(), 104);
        vm.expectRevert(SequencerRequests.MemberRequestPending.selector);
        hub.withdrawBond(0, address(this), 1);

        uint256 parent = vm.snapshotState();
        vm.prank(SYSTEM_CALLER);
        hub.dequeue();
        assertTrue(vm.revertToState(parent));
        assertEq(hub.exported(), 104);
        vm.expectRevert(SequencerRequests.MemberRequestPending.selector);
        hub.exitSequencer(0);

        for (uint256 i; i < 2; ++i) {
            if (i == 1) assertTrue(vm.revertToState(parent));
            vm.startPrank(SYSTEM_CALLER);
            hub.dequeue();
            escrow.resolve(105, address(this), address(this), 2, i == 0);
            vm.stopPrank();
            (,, uint64 last) = hub.sequencers(0);
            assertEq(last, 105);
            assertEq(hub.exported(), last);
            assertEq(hub.withdrawBond(0, address(this), 1), 106);
        }
    }

    function testBidTopUpAcrossGovernanceReserve() external {
        for (uint64 i; i < 119; ++i) hub.restoreSequencer(0);
        assertEq(hub.topUpBid{value: 5 gwei}(0), 120);
        uint256 balance = address(this).balance;
        for (uint64 occupancy = 120; occupancy < 128; ++occupancy) {
            vm.expectRevert(RequestQueue.RequestQueueFull.selector);
            hub.topUpBid{value: 3 gwei}(1);
            (,, uint64 last) = hub.sequencers(1);
            assertEq(last, 0);
            assertEq(hub.allocated(), occupancy);
            assertEq(hub.exported(), 0);
            assertEq(escrow.escrowLiability(), 5 gwei);
            assertEq(address(escrow).balance, 5 gwei);
            assertEq(address(this).balance, balance);
            assertEq(hub.restoreSequencer(0), occupancy + 1);
        }
    }

    function testHubCapacityAndOrderedExport() external {
        for (uint64 i; i < 117; ++i) hub.restoreSequencer(0);
        hub.authorizeSequencerCreation(address(this));
        hub.createSequencer{value: 2 gwei}(address(this), 2, KeyReveal(keccak256("create"), address(this), 0));
        vm.deal(L2_TREASURY, 3 gwei);
        vm.prank(L2_TREASURY);
        hub.fundRewards{value: 3 gwei}();
        assertEq(hub.topUpBid{value: 5 gwei}(0), 120);
        vm.deal(L2_TREASURY, 3 gwei);
        vm.expectRevert(RequestQueue.RequestQueueFull.selector);
        vm.prank(L2_TREASURY);
        hub.fundRewards{value: 3 gwei}();
        assertEq(L2_TREASURY.balance, 3 gwei);
        assertEq(hub.authorizeSequencer(0, true), 121);
        assertEq(hub.authorizeSequencer(0, false), 122);
        assertEq(hub.restoreSequencer(0), 123);
        assertEq(hub.forceRemoveSequencer(0), 124);
        assertEq(hub.proposeAuctionParameters(AuctionParameters(1, 2, 50, 4, 0)), 125);
        assertEq(hub.appointValidator(address(this), KeyReveal(keccak256("validator"), address(this), 0)), 126);
        assertEq(hub.restoreSequencer(0), 127);
        hub.authorizeSequencerCreation(address(this));
        vm.expectRevert(RequestQueue.RequestQueueFull.selector);
        hub.createSequencer{value: 2 gwei}(address(this), 2, KeyReveal(keccak256("reserved"), address(this), 0));
        assertTrue(hub.creationAuthorized(address(this)));
        assertEq(hub.restoreSequencer(0), 128);
        vm.expectRevert(RequestQueue.RequestQueueFull.selector);
        hub.restoreSequencer(0);
        vm.expectRevert(RequestQueue.RequestQueueFull.selector);
        hub.createSequencer{value: 2 gwei}(address(this), 2, KeyReveal(keccak256("overflow"), address(this), 0));
        assertTrue(hub.creationAuthorized(address(this)));
        assertEq(escrow.escrowLiability(), 10 gwei);
        assertEq(hub.allocated(), 128);

        for (uint64 batch; batch < 8; ++batch) {
            vm.expectRevert(SequencerRequests.MemberRequestPending.selector);
            hub.exitSequencer(0);
            vm.prank(SYSTEM_CALLER);
            bytes[] memory items = hub.dequeue();
            assertEq(items.length, 16);
            for (uint64 i; i < 16; ++i) {
                Request memory r = abi.decode(items[i], (Request));
                assertEq(r.sequence, 16 * batch + i + 1);
                assertEq(r.enqueuedExecutionTime, block.timestamp);
            }
        }
        assertEq(hub.exported(), 128);
        assertEq(hub.exitSequencer(0), 129);
        vm.prank(SYSTEM_CALLER);
        bytes[] memory next = hub.dequeue();
        assertEq(abi.decode(next[0], (Request)).enqueuedExecutionTime, block.timestamp);
    }

    function testNominationAdmission() external {
        address nominee = makeAddr("nominee");
        uint64 sequence = hub.nominateOwner(0, nominee);
        vm.prank(nominee);
        vm.expectRevert(SequencerRequests.UnauthorizedMember.selector);
        hub.acceptOwner(0, sequence);
        vm.prank(SYSTEM_CALLER);
        hub.dequeue();
        SequencerRequests.IdentityUpdate[] memory updates = new SequencerRequests.IdentityUpdate[](1);
        updates[0] = SequencerRequests.IdentityUpdate(0, address(this), false, nominee, sequence);
        vm.prank(SYSTEM_CALLER);
        hub.syncSequencers(updates);
        vm.expectRevert(SequencerRequests.UnauthorizedMember.selector);
        hub.acceptOwner(0, sequence);
        vm.startPrank(nominee);
        vm.expectRevert(SequencerRequests.UnauthorizedMember.selector);
        hub.acceptOwner(0, sequence + 1);
        assertEq(hub.acceptOwner(0, sequence), 2);
        vm.stopPrank();
        vm.expectRevert(SequencerRequests.MemberRequestPending.selector);
        hub.nominateOwner(0, address(0));
        vm.prank(SYSTEM_CALLER);
        hub.dequeue();
        updates[0] = SequencerRequests.IdentityUpdate(0, nominee, true, address(0), 0);
        vm.prank(SYSTEM_CALLER);
        hub.syncSequencers(updates);
        vm.expectRevert(SequencerRequests.UnauthorizedMember.selector);
        hub.withdrawBond(0, address(this), 1);
        vm.startPrank(nominee);
        vm.expectRevert(SequencerRequests.UnauthorizedMember.selector);
        hub.nominateOwner(0, address(this));
        vm.expectRevert(SequencerRequests.UnauthorizedMember.selector);
        hub.exitSequencer(0);
        assertEq(hub.withdrawBidBalance(0, address(this), 1), 3);
        vm.stopPrank();
    }

    function testRemovalWithQueuedTail() external {
        for (uint64 i; i < 15; ++i) hub.restoreSequencer(0);
        assertEq(hub.forceRemoveSequencer(0), 16);
        assertEq(hub.topUpBid{value: 2 gwei}(0), 17);
        vm.startPrank(SYSTEM_CALLER);
        bytes[] memory batch = hub.dequeue();
        assertEq(batch.length, 16);
        Request memory removal = abi.decode(batch[15], (Request));
        assertEq(uint8(removal.kind), 18);
        assertEq(removal.applicant, address(this));
        assertEq(removal.recipient, address(0));
        assertEq(removal.gweiAmount, 0);
        SequencerRequests.IdentityUpdate[] memory updates = new SequencerRequests.IdentityUpdate[](1);
        updates[0] = SequencerRequests.IdentityUpdate(0, address(this), true, address(0), 0);
        hub.syncSequencers(updates);
        vm.stopPrank();
        (,, uint64 last) = hub.sequencers(0);
        assertEq(last, 17);
        vm.expectRevert(SequencerRequests.MemberRequestPending.selector);
        hub.withdrawBond(0, address(this), 1);
        updates[0] = SequencerRequests.IdentityUpdate(0, address(0), false, address(0), 0);
        vm.startPrank(SYSTEM_CALLER);
        hub.syncSequencers(updates);
        batch = hub.dequeue();
        vm.stopPrank();
        assertEq(batch.length, 1);
        Request memory tail = abi.decode(batch[0], (Request));
        assertEq(tail.sequence, 17);
        assertEq(tail.applicant, address(this));
        assertEq(tail.recipient, address(this));
        assertEq(hub.exported(), 17);
        vm.expectRevert(SequencerRequests.UnauthorizedMember.selector);
        hub.withdrawBidBalance(0, address(this), 1);
    }

    function testRejectRetiredAndMalformedCalls() external {
        bytes[] memory bad = new bytes[](16);
        bad[0] = abi.encodeWithSelector(bytes4(0x931bc15d), uint8(0), uint64(0), address(this));
        bad[1] = abi.encodeWithSignature("topUp(uint64,address)", uint64(0), address(this));
        bad[2] = abi.encodeWithSignature("topUpBid(uint64,address)", uint64(0), address(this));
        bad[3] = abi.encodeWithSignature("fundRewards(address)", address(this));
        bad[4] = abi.encodePacked(hub.topUp.selector);
        bad[5] = abi.encodePacked(abi.encodeCall(hub.topUp, (0)), hex"00");
        bad[6] = abi.encodePacked(abi.encodeCall(hub.topUpBid, (1)), hex"00");
        bad[7] = abi.encodePacked(abi.encodeCall(hub.fundRewards, ()), hex"00");
        bad[8] = abi.encodePacked(abi.encodeCall(hub.forceRemoveSequencer, (0)), hex"00");
        bad[9] = abi.encodePacked(abi.encodeCall(hub.withdrawBond, (0, address(this), 1)), hex"00");
        bad[10] = abi.encodePacked(abi.encodeCall(hub.exitSequencer, (0)), hex"00");
        bad[11] = abi.encodePacked(abi.encodeCall(hub.withdrawBidBalance, (0, address(this), 1)), hex"00");
        bad[12] = abi.encodeWithSignature("setParameters(uint64,uint64[5])", uint64(4), [uint64(10), 0, 0, 0, 0]);
        bad[13] = abi.encodeWithSignature(
            "setSequencerKey(uint64,bytes32,address,uint256)", 0, keccak256("key"), address(this), 0
        );
        bad[14] = abi.encodeWithSignature(
            "appointValidator(address,bytes32,address,uint256)", address(this), keccak256("key"), address(this), 0
        );
        bad[15] = abi.encodeWithSignature(
            "createSequencer(address,address,bytes32,uint64,uint256)",
            address(this),
            address(this),
            keccak256("key"),
            1,
            0
        );
        hub.authorizeSequencerCreation(address(this));
        vm.deal(L2_TREASURY, 1 gwei);
        for (uint256 i; i < bad.length; ++i) {
            if (i == 7) vm.prank(L2_TREASURY);
            (bool ok,) = address(hub).call{value: i < 8 || i == 15 ? 1 gwei : 0}(bad[i]);
            assertFalse(ok);
        }
        for (uint8 k; k <= 19; k++) {
            (bool ok,) = address(hub)
                .call(
                    abi.encodeWithSignature(
                        "request(uint8,uint64,address,uint64)",
                        k,
                        uint64(0),
                        k == 5 ? address(0) : address(this),
                        uint64(k == 5 ? 0 : 1)
                    )
                );
            assertFalse(ok);
        }
        address nonAdmin = makeAddr("member");
        vm.prank(nonAdmin);
        vm.expectRevert(abi.encodeWithSelector(Ownable.OwnableUnauthorizedAccount.selector, nonAdmin));
        hub.forceRemoveSequencer(0);
        assertEq(hub.allocated(), 0);
        assertEq(escrow.escrowLiability(), 0);
    }

    function testHubIdentitySync() external {
        SequencerRequests.IdentityUpdate[] memory updates = new SequencerRequests.IdentityUpdate[](2);
        updates[0] = SequencerRequests.IdentityUpdate(64, address(this), false, address(0), 0);
        vm.expectRevert(Unauthorized.selector);
        hub.syncSequencers(updates);
        vm.startPrank(SYSTEM_CALLER);
        vm.expectRevert(SequencerRequests.InvalidIdentityUpdate.selector);
        hub.syncSequencers(new SequencerRequests.IdentityUpdate[](0));
        vm.expectRevert(SequencerRequests.InvalidIdentityUpdate.selector);
        hub.syncSequencers(new SequencerRequests.IdentityUpdate[](49));
        for (uint64 i; i < 6; ++i) {
            updates[1] = SequencerRequests.IdentityUpdate(
                i < 2 ? 64 - i : 65,
                i >= 4 ? address(0) : address(this),
                i >= 3,
                i == 2 || i == 4 ? address(0) : address(this),
                i == 4 ? 0 : 1
            );
            vm.expectRevert(SequencerRequests.InvalidIdentityUpdate.selector);
            hub.syncSequencers(updates);
        }
        (address owner,,) = hub.sequencers(64);
        assertEq(owner, address(0));
        updates[1] = SequencerRequests.IdentityUpdate(type(uint64).max, address(this), false, address(0), 0);
        bytes memory good = abi.encodeCall(hub.syncSequencers, (updates));
        (bool ok,) = address(hub).call(bytes.concat(good, hex"00"));
        assertFalse(ok);
        good[68] = 0x01;
        (ok,) = address(hub).call(good);
        assertFalse(ok);
        hub.syncSequencers(updates);
        vm.stopPrank();
        assertEq(hub.topUp{value: 1 gwei}(64), 1);
        assertEq(hub.withdrawBond(type(uint64).max, address(this), 1), 2);
    }

    function testRewardFundingCannotBeRejectedOrClaimed() external {
        vm.deal(L2_TREASURY, 3 gwei);
        vm.prank(L2_TREASURY);
        uint64 seq = hub.fundRewards{value: 3 gwei}();
        vm.startPrank(SYSTEM_CALLER);
        vm.expectRevert(L2DepositEscrow.InvalidRewardFunding.selector);
        escrow.resolve(seq, L2_TREASURY, address(0), 3, false);
        assertEq(escrow.escrowLiability(), 3 gwei);
        escrow.resolve(seq, L2_TREASURY, address(0), 3, true);
        vm.stopPrank();
        assertEq(escrow.escrowLiability(), 0);
        vm.expectRevert(L2DepositEscrow.DepositNotRefundable.selector);
        escrow.claimRefund(seq);
    }

    function testOnlyHubMayLockFunds() external {
        vm.expectRevert(L2DepositEscrow.UnauthorizedHub.selector);
        escrow.lockDeposit{value: 1 gwei}(1, address(this), address(this), 1);
        vm.expectRevert(L2DepositEscrow.UnauthorizedHub.selector);
        escrow.lockKeyRevealTip(1, address(this), address(this), 0);
        vm.expectRevert(L2DepositEscrow.UnauthorizedHub.selector);
        escrow.lockMemberDeposit{value: 1 gwei}(1, address(this), 1);
        vm.expectRevert(L2DepositEscrow.UnauthorizedHub.selector);
        escrow.lockRewardFunding{value: 1 gwei}(1, L2_TREASURY, 1);
        assertEq(hub.allocated(), 0);
        assertEq(escrow.escrowLiability(), 0);
    }

    function testInvalidDepositTerms() external {
        vm.expectRevert(RequestFunding.UnauthorizedTreasury.selector);
        hub.fundRewards{value: 1 gwei}();
        vm.expectRevert(SequencerRequests.UnauthorizedMember.selector);
        hub.topUp{value: 1 gwei}(2);
        vm.expectRevert(RequestFunding.ZeroDepositAmount.selector);
        hub.topUp(1);
        uint256 excessGwei = uint256(type(uint64).max) + 1;
        vm.deal(address(this), excessGwei * 1 gwei);
        vm.expectRevert(abi.encodeWithSelector(SafeCast.SafeCastOverflowedUintDowncast.selector, uint8(64), excessGwei));
        hub.topUp{value: excessGwei * 1 gwei}(1);
        assertEq(hub.allocated(), 0);
        assertEq(escrow.escrowLiability(), 0);
    }

    function testEscrowLocksValidateTermsAndRejectDuplicateRecords() external {
        uint64 sequence = 1;
        address payer = address(this);
        address refund = makeAddr("refund");
        vm.deal(L2_REQUEST_HUB, 1 ether);
        vm.startPrank(L2_REQUEST_HUB);
        vm.expectRevert(L2DepositEscrow.ZeroEscrowSequence.selector);
        escrow.lockDeposit(0, payer, refund, 1);
        vm.expectRevert(L2DepositEscrow.ZeroPayer.selector);
        escrow.lockDeposit(sequence, address(0), refund, 1);
        vm.expectRevert(L2DepositEscrow.ZeroRefundAddress.selector);
        escrow.lockDeposit(sequence, payer, address(0), 1);
        vm.expectRevert(L2DepositEscrow.ZeroDepositPrincipal.selector);
        escrow.lockDeposit(sequence, payer, refund, 0);
        vm.expectPartialRevert(L2DepositEscrow.InvalidDepositPayment.selector);
        escrow.lockDeposit(sequence, payer, refund, 1);
        vm.expectRevert(L2DepositEscrow.ZeroEscrowSequence.selector);
        escrow.lockKeyRevealTip(0, payer, refund, 0);
        vm.expectRevert(L2DepositEscrow.ZeroPayer.selector);
        escrow.lockKeyRevealTip(sequence, address(0), refund, 0);
        vm.expectRevert(L2DepositEscrow.ZeroRefundAddress.selector);
        escrow.lockKeyRevealTip(sequence, payer, address(0), 0);
        vm.expectRevert(abi.encodeWithSelector(L2DepositEscrow.InvalidKeyRevealTipPayment.selector, 0, 1));
        escrow.lockKeyRevealTip(sequence, payer, refund, 1);
        escrow.lockDeposit{value: 1 gwei}(sequence, payer, refund, 1);
        escrow.lockKeyRevealTip(sequence, payer, refund, 0);
        vm.expectRevert(L2DepositEscrow.DepositAlreadyRecorded.selector);
        escrow.lockDeposit{value: 1 gwei}(sequence, payer, refund, 1);
        vm.expectRevert(L2DepositEscrow.KeyRevealFeeAlreadyRecorded.selector);
        escrow.lockKeyRevealTip(sequence, payer, refund, 0);
        vm.stopPrank();
        assertEq(hub.allocated(), 0);
        assertEq(escrow.escrowLiability(), 1 gwei);
    }

    function testDepositLockFailureRollsBackQueueAndValue() external {
        address refund = makeAddr("refund");
        vm.deal(L2_REQUEST_HUB, 1 gwei);
        vm.prank(L2_REQUEST_HUB);
        escrow.lockDeposit{value: 1 gwei}(1, address(this), refund, 1);

        uint256 payerBalance = address(this).balance;
        vm.expectRevert(L2DepositEscrow.DepositAlreadyRecorded.selector);
        hub.topUp{value: 2 gwei}(1);
        assertEq(hub.allocated(), 0);
        assertEq(hub.exported(), 0);
        assertEq(address(this).balance, payerBalance);
        assertEq(L2_REQUEST_HUB.balance, 0);
        assertEq(L2_DEPOSIT_ESCROW.balance, 1 gwei);
        assertEq(escrow.escrowLiability(), 1 gwei);
        vm.prank(SYSTEM_CALLER);
        assertEq(hub.dequeue().length, 0);
    }

    function testWholeGweiAdmission() external {
        hub.authorizeSequencerCreation(address(this));
        for (uint256 k; k < 2; ++k) {
            uint256[3] memory values = [uint256(1 gwei - 1), 1 gwei + 1, 1 gwei];
            for (uint256 i; i < values.length; ++i) {
                uint256 amount = values[i];
                uint64 before = hub.allocated();
                uint256 balance = address(escrow).balance;
                bool valid = amount == 1 gwei;
                if (!valid) {
                    if (k == 0) vm.expectRevert(RequestFunding.FractionalGweiDeposit.selector);
                    else if (amount < 1 gwei) vm.expectPartialRevert(RequestFunding.InsufficientBondPayment.selector);
                    else vm.expectPartialRevert(RequestFunding.InvalidCreationFeePayment.selector);
                }
                if (k == 0) {
                    hub.topUp{value: amount}(1);
                } else {
                    hub.createSequencer{value: amount}(
                        address(this), 1, KeyReveal(keccak256("key commitment"), address(this), 0)
                    );
                }
                assertEq(hub.allocated(), before + (valid ? 1 : 0));
                assertEq(address(escrow).balance, balance + (valid ? amount : 0));
            }
        }
    }

    function testResolveBindsTermsAndCaller() external {
        address refund = makeAddr("refund");
        hub.authorizeSequencerCreation(address(this));
        uint64 seq = hub.createSequencer{value: 1 gwei}(address(this), 1, KeyReveal(keccak256("key"), refund, 0));
        vm.expectRevert(Unauthorized.selector);
        escrow.resolve(seq, address(this), refund, 1, false);
        vm.startPrank(SYSTEM_CALLER);
        for (uint256 i; i < 3; ++i) {
            if (i == 0) vm.expectRevert(L2DepositEscrow.DepositPayerMismatch.selector);
            else if (i == 1) vm.expectRevert(L2DepositEscrow.DepositRefundAddressMismatch.selector);
            else vm.expectRevert(L2DepositEscrow.DepositAmountMismatch.selector);
            escrow.resolve(seq, i == 0 ? refund : address(this), i == 1 ? address(this) : refund, i == 2 ? 2 : 1, false);
            (,,, L2DepositEscrow.Status status) = escrow.deposits(seq);
            assertEq(uint8(status), uint8(L2DepositEscrow.Status.Pending));
            assertEq(address(escrow).balance, 1 gwei);
        }
        escrow.resolve(seq, address(this), refund, 1, true);
        vm.expectRevert(L2DepositEscrow.DepositNotPending.selector);
        escrow.resolve(seq, address(this), refund, 1, false);
        (,,, L2DepositEscrow.Status finalStatus) = escrow.deposits(seq);
        assertEq(uint8(finalStatus), uint8(L2DepositEscrow.Status.Accepted));
        vm.stopPrank();
        vm.expectRevert(L2DepositEscrow.DepositNotRefundable.selector);
        escrow.claimRefund(seq);
    }

    /// @dev Attempt a nested refund claim during the outer refund callback.
    receive() external payable {
        if (nested == 0) return;
        attempted = true;
        uint64 seq = nested;
        nested = 0;
        vm.expectRevert(ReentrancyGuardTransient.ReentrancyGuardReentrantCall.selector);
        escrow.claimRefund(seq);
    }

    function testRefundCallbackPreservesOtherClaim() external {
        hub.authorizeSequencerCreation(address(this));
        uint64 first =
            hub.createSequencer{value: 2 gwei}(address(this), 2, KeyReveal(keccak256("key1"), address(this), 0));
        hub.authorizeSequencerCreation(address(this));
        uint64 second =
            hub.createSequencer{value: 3 gwei}(address(this), 3, KeyReveal(keccak256("key2"), address(this), 0));
        vm.startPrank(SYSTEM_CALLER);
        escrow.resolve(first, address(this), address(this), 2, false);
        escrow.resolve(second, address(this), address(this), 3, false);
        vm.stopPrank();
        nested = second;
        uint256 before = address(this).balance;
        escrow.claimRefund(first);
        assertTrue(attempted);
        assertEq(address(this).balance, before + 2 gwei);
        (,,, L2DepositEscrow.Status status) = escrow.deposits(second);
        assertEq(uint8(status), uint8(L2DepositEscrow.Status.Refundable));
        escrow.claimRefund(second);
        assertEq(address(this).balance, before + 5 gwei);
        assertEq(address(escrow).balance, 0);
    }

    function testTreasuryPaymentErrors() external {
        deployCodeTo("L2Treasury.sol:L2Treasury", abi.encode(address(this)), L2_TREASURY);
        L2Treasury treasury = L2Treasury(payable(L2_TREASURY));
        address payable recipient = payable(makeAddr("recipient"));
        vm.deal(address(treasury), 1 gwei);

        vm.expectRevert(L2Treasury.InvalidWithdrawalRecipient.selector);
        treasury.withdraw(payable(address(0)), 1 gwei);
        vm.expectRevert(L2Treasury.InvalidWithdrawalRecipient.selector);
        treasury.withdraw(payable(address(treasury)), 1 gwei);
        vm.expectRevert(L2Treasury.ZeroWithdrawalAmount.selector);
        treasury.withdraw(recipient, 0);
        bytes memory insufficientBalance =
            abi.encodeWithSelector(L2Treasury.InsufficientTreasuryBalance.selector, 2 gwei, 1 gwei);
        vm.expectRevert(insufficientBalance);
        treasury.withdraw(recipient, 2 gwei);

        // Escrow accepts funds through its lock functions. A direct payment fails.
        vm.expectRevert(L2Treasury.WithdrawalTransferFailed.selector);
        treasury.withdraw(payable(address(escrow)), 1 gwei);
        vm.expectRevert(L2Treasury.ZeroRewardPoolDeposit.selector);
        treasury.fundRewardPool(0);
        vm.expectRevert(insufficientBalance);
        treasury.fundRewardPool(2);

        assertEq(treasury.availableBalance(), 1 gwei);
        assertEq(recipient.balance, 0);
        assertEq(hub.allocated(), 0);
        assertEq(address(escrow).balance, 0);
        assertEq(escrow.escrowLiability(), 0);
    }

    function testTreasurySpending() external {
        deployCodeTo("L2Treasury.sol:L2Treasury", abi.encode(address(this)), L2_TREASURY);
        L2Treasury treasury = L2Treasury(payable(L2_TREASURY));
        address payable recipient = payable(makeAddr("recipient"));
        vm.deal(address(treasury), 2 gwei);
        vm.startPrank(recipient);
        vm.expectRevert(abi.encodeWithSelector(Ownable.OwnableUnauthorizedAccount.selector, recipient));
        treasury.withdraw(recipient, 1 gwei);
        vm.expectRevert(abi.encodeWithSelector(Ownable.OwnableUnauthorizedAccount.selector, recipient));
        treasury.fundRewardPool(1);
        vm.stopPrank();
        treasury.withdraw(recipient, 1 gwei);
        assertEq(recipient.balance, 1 gwei);
        assertEq(treasury.availableBalance(), 1 gwei);
        treasury.fundRewardPool(1);
        assertEq(treasury.availableBalance(), 0);
        assertEq(address(escrow).balance, 1 gwei);
        (address payer, address refund, uint64 amount, L2DepositEscrow.Status status) = escrow.deposits(1);
        assertEq(payer, address(treasury));
        assertEq(refund, address(0));
        assertEq(amount, 1);
        assertEq(uint8(status), uint8(L2DepositEscrow.Status.Pending));
        vm.prank(SYSTEM_CALLER);
        Request memory request = abi.decode(hub.dequeue()[0], (Request));
        assertEq(request.sequence, 1);
        assertEq(uint8(request.kind), uint8(RequestKind.FundRewards));
        assertEq(request.entity, 0);
        assertEq(request.applicant, payer);
        assertEq(request.recipient, refund);
        assertEq(request.gweiAmount, amount);
    }
}

contract KeyRevealFeeTest is Test {
    uint256 private constant DA_FEE = 77;
    uint256 private constant TIP = 11;
    uint64 private constant BOND_GWEI = 3;
    bytes32 private constant KEY_ID = keccak256("key commitment");

    L2RequestHub private constant HUB = L2RequestHub(L2_REQUEST_HUB);
    L2DepositEscrow private constant ESCROW = L2DepositEscrow(L2_DEPOSIT_ESCROW);
    address private applicant = makeAddr("applicant");
    address private beneficiary = makeAddr("beneficiary");
    address private sponsor = makeAddr("sponsor");
    bool private refundRejected;
    uint64 private nestedClaim;

    function setUp() external {
        deployCodeTo(
            "L2RequestHub.sol:L2RequestHub", abi.encode(address(this), bytes32(uint256(1)), uint256(0)), L2_REQUEST_HUB
        );
        deployCodeTo("L2DepositEscrow.sol:L2DepositEscrow", L2_DEPOSIT_ESCROW);
        deployCodeTo("L2OperationsVault.sol:L2OperationsVault", abi.encode(address(this)), L2_OPERATIONS_VAULT);
        vm.deal(applicant, 10 ether);
        vm.deal(sponsor, 1 ether);
        setDAFee(DA_FEE);
        SequencerRequests.IdentityUpdate[] memory updates = new SequencerRequests.IdentityUpdate[](2);
        updates[0] = SequencerRequests.IdentityUpdate(0, address(this), false, address(0), 0);
        updates[1] = SequencerRequests.IdentityUpdate(1, applicant, false, address(0), 0);
        vm.prank(SYSTEM_CALLER);
        HUB.syncSequencers(updates);
    }

    function setDAFee(uint256 fee) private {
        HUB.setKeyRevealDAFee(fee);
    }

    function assertFee(uint64 sequence, address payer, address refund, uint256 tip, L2DepositEscrow.FeeStatus status)
        private
        view
    {
        (address heldPayer, address heldRefund, uint256 heldTip,, L2DepositEscrow.FeeStatus heldStatus) =
            ESCROW.keyRevealFees(sequence);
        assertEq(heldPayer, payer);
        assertEq(heldRefund, refund);
        assertEq(heldTip, tip);
        assertEq(uint8(heldStatus), uint8(status));
    }

    function testCreationAuthorizationAndExactPayment() external {
        uint256 value = uint256(BOND_GWEI) * 1 gwei + DA_FEE + TIP;
        vm.expectRevert(abi.encodeWithSelector(Ownable.OwnableUnauthorizedAccount.selector, applicant));
        vm.prank(applicant);
        HUB.authorizeSequencerCreation(applicant);
        HUB.authorizeSequencerCreation(applicant);
        HUB.revokeSequencerCreation(applicant);
        vm.expectRevert(RequestFunding.CreationNotAuthorized.selector);
        vm.prank(applicant);
        HUB.createSequencer{value: value}(beneficiary, BOND_GWEI, KeyReveal(KEY_ID, sponsor, TIP));

        HUB.authorizeSequencerCreation(applicant);
        setDAFee(DA_FEE + 1);
        vm.expectRevert(
            abi.encodeWithSelector(RequestFunding.InvalidCreationFeePayment.selector, DA_FEE + TIP, DA_FEE + 1, TIP)
        );
        vm.prank(applicant);
        HUB.createSequencer{value: value}(beneficiary, BOND_GWEI, KeyReveal(KEY_ID, sponsor, TIP));
        vm.expectRevert(RequestFunding.ZeroBeneficiary.selector);
        vm.prank(applicant);
        HUB.createSequencer{value: value + 1}(address(0), BOND_GWEI, KeyReveal(KEY_ID, sponsor, TIP));
        vm.expectPartialRevert(RequestFunding.InvalidCreationFeePayment.selector);
        vm.prank(applicant);
        HUB.createSequencer{value: value + 1}(beneficiary, BOND_GWEI, KeyReveal(KEY_ID, sponsor, type(uint256).max));
        vm.expectRevert(RequestFunding.ZeroRefundAddress.selector);
        vm.prank(applicant);
        HUB.createSequencer{value: value + 1}(beneficiary, BOND_GWEI, KeyReveal(KEY_ID, address(0), TIP));
        vm.expectRevert(RequestFunding.ZeroKeyID.selector);
        vm.prank(applicant);
        HUB.createSequencer{value: value + 1}(beneficiary, BOND_GWEI, KeyReveal(bytes32(0), sponsor, TIP));
        vm.expectRevert(RequestFunding.ZeroBondAmount.selector);
        vm.prank(applicant);
        HUB.createSequencer{value: DA_FEE + 1 + TIP}(beneficiary, 0, KeyReveal(KEY_ID, sponsor, TIP));
        assertTrue(HUB.creationAuthorized(applicant));
        assertEq(HUB.allocated(), 0);
        assertEq(address(ESCROW).balance, 0);
        assertEq(L2_OPERATIONS_VAULT.balance, 0);
        assertEq(ESCROW.escrowLiability(), 0);
        assertFee(1, address(0), address(0), 0, L2DepositEscrow.FeeStatus.Missing);

        vm.prank(applicant);
        uint64 sequence = HUB.createSequencer{value: value + 1}(beneficiary, BOND_GWEI, KeyReveal(KEY_ID, sponsor, TIP));
        assertFalse(HUB.creationAuthorized(applicant));
        vm.expectRevert(RequestFunding.CreationNotAuthorized.selector);
        vm.prank(applicant);
        HUB.createSequencer{value: value + 1}(beneficiary, BOND_GWEI, KeyReveal(KEY_ID, sponsor, TIP));
        assertEq(HUB.allocated(), 1);
        assertEscrowBalances(uint256(BOND_GWEI) * 1 gwei + TIP, 0);
        assertEq(L2_OPERATIONS_VAULT.balance, DA_FEE + 1);
        assertFee(sequence, applicant, sponsor, TIP, L2DepositEscrow.FeeStatus.PendingAdmission);
        (address payer, address refund, uint64 amount, L2DepositEscrow.Status status) = ESCROW.deposits(sequence);
        assertEq(payer, applicant);
        assertEq(refund, sponsor);
        assertEq(amount, BOND_GWEI);
        assertEq(uint8(status), uint8(L2DepositEscrow.Status.Pending));

        vm.prank(SYSTEM_CALLER);
        bytes[] memory prefix = HUB.dequeue();
        assertEq(prefix[0].length, 512);
        Request memory r = abi.decode(prefix[0], (Request));
        assertEq(r.enqueuedExecutionTime, block.timestamp);
        assertEq(uint8(r.kind), 8);
        assertEq(r.applicant, applicant);
        assertEq(r.recipient, sponsor);
        assertEq(r.beneficiary, beneficiary);
        assertEq(r.keyID, KEY_ID);
        assertEq(r.gweiAmount, BOND_GWEI);
    }

    function testQueueCapacityDoesNotConsumeCreationAuthorization() external {
        uint64 capacity = HUB.QUEUE_CAPACITY();
        for (uint64 i; i < capacity; ++i) {
            HUB.proposeKeyRevealTimeout(1);
        }
        HUB.authorizeSequencerCreation(applicant);
        vm.expectRevert(RequestQueue.RequestQueueFull.selector);
        vm.prank(applicant);
        HUB.createSequencer{value: 1 gwei + DA_FEE}(beneficiary, 1, KeyReveal(KEY_ID, applicant, 0));
        vm.expectRevert(RequestQueue.RequestQueueFull.selector);
        vm.prank(applicant);
        HUB.topUp{value: 1 gwei}(1);
        assertTrue(HUB.creationAuthorized(applicant));
        assertEq(HUB.allocated(), capacity);
        assertEq(L2_OPERATIONS_VAULT.balance, 0);
        assertEq(ESCROW.escrowLiability(), 0);
        assertEq(address(ESCROW).balance, 0);
    }

    function testSecondCreationLockFailureRollsBackBondAndAuthorization() external {
        vm.deal(L2_REQUEST_HUB, TIP);
        vm.prank(L2_REQUEST_HUB);
        ESCROW.lockKeyRevealTip{value: TIP}(1, sponsor, sponsor, TIP);
        HUB.authorizeSequencerCreation(applicant);

        uint256 initialBalance = applicant.balance;
        vm.expectCall(
            L2_DEPOSIT_ESCROW,
            uint256(BOND_GWEI) * 1 gwei,
            abi.encodeCall(L2DepositEscrow.lockDeposit, (1, applicant, sponsor, BOND_GWEI))
        );
        vm.expectRevert(L2DepositEscrow.KeyRevealFeeAlreadyRecorded.selector);
        vm.prank(applicant);
        HUB.createSequencer{value: uint256(BOND_GWEI) * 1 gwei + DA_FEE}(
            beneficiary, BOND_GWEI, KeyReveal(KEY_ID, sponsor, 0)
        );

        assertTrue(HUB.creationAuthorized(applicant));
        assertEq(HUB.allocated(), 0);
        assertEq(HUB.exported(), 0);
        assertEq(applicant.balance, initialBalance);
        assertEq(L2_REQUEST_HUB.balance, 0);
        assertEscrowBalances(TIP, 0);
        assertEq(L2_OPERATIONS_VAULT.balance, 0);
        (,,, L2DepositEscrow.Status status) = ESCROW.deposits(1);
        assertEq(uint8(status), uint8(L2DepositEscrow.Status.Missing));
        assertFee(1, sponsor, sponsor, TIP, L2DepositEscrow.FeeStatus.PendingAdmission);
        vm.prank(SYSTEM_CALLER);
        assertEq(HUB.dequeue().length, 0);
    }

    function testVaultRejectionRollsBackFundingAndQueue() external {
        vm.etch(L2_OPERATIONS_VAULT, hex"60006000fd");
        HUB.authorizeSequencerCreation(applicant);
        uint256 value = uint256(BOND_GWEI) * 1 gwei + DA_FEE + TIP;
        uint256 before = applicant.balance;
        vm.expectCall(L2_OPERATIONS_VAULT, DA_FEE, "");
        vm.expectRevert(RequestFunding.KeyRevealDAFeeTransferFailed.selector);
        vm.prank(applicant);
        HUB.createSequencer{value: value}(beneficiary, BOND_GWEI, KeyReveal(KEY_ID, sponsor, TIP));
        assertEq(applicant.balance, before);
        assertTrue(HUB.creationAuthorized(applicant));
        assertEq(HUB.allocated(), 0);
        assertEscrowBalances(0, 0);
        assertEq(L2_OPERATIONS_VAULT.balance, 0);
        (,,, L2DepositEscrow.Status status) = ESCROW.deposits(1);
        assertEq(uint8(status), uint8(L2DepositEscrow.Status.Missing));
        assertFee(1, address(0), address(0), 0, L2DepositEscrow.FeeStatus.Missing);

        deployCodeTo("L2OperationsVault.sol:L2OperationsVault", abi.encode(address(this)), L2_OPERATIONS_VAULT);
        vm.expectEmit(true, true, true, true, L2_REQUEST_HUB);
        emit RequestFunding.KeyRevealFeeSubmitted(1, applicant, sponsor, DA_FEE, TIP);
        vm.prank(applicant);
        assertEq(HUB.createSequencer{value: value}(beneficiary, BOND_GWEI, KeyReveal(KEY_ID, sponsor, TIP)), 1);
    }

    function testFuzzLiabilityAcrossIndependentResolutions(
        uint32 rawBond,
        uint32 rawTopUp,
        uint64 tip,
        uint64 extraTip,
        uint64 surplus,
        bool acceptBond,
        bool settleFee,
        bool acceptTopUp
    ) external {
        uint64 bond = uint64(rawBond) + 1;
        uint64 topUp = uint64(rawTopUp) + 1;
        uint256 bondWei = uint256(bond) * 1 gwei;
        uint256 topUpWei = uint256(topUp) * 1 gwei;
        uint256 initialFee = DA_FEE + tip;
        uint256 tipIncrease = uint256(extraTip) + 1;

        vm.deal(L2_DEPOSIT_ESCROW, surplus);
        vm.deal(applicant, bondWei + initialFee + topUpWei);
        vm.deal(sponsor, tipIncrease);
        HUB.authorizeSequencerCreation(applicant);
        vm.startPrank(applicant);
        uint64 sequence =
            HUB.createSequencer{value: bondWei + initialFee}(beneficiary, bond, KeyReveal(KEY_ID, beneficiary, tip));
        uint64 topUpSequence = HUB.topUp{value: topUpWei}(1);
        vm.stopPrank();
        assertEscrowBalances(bondWei + tip + topUpWei, surplus);
        assertEq(L2_OPERATIONS_VAULT.balance, DA_FEE);

        vm.prank(sponsor);
        ESCROW.increaseKeyRevealTip{value: tipIncrease}(sequence);
        uint256 fullTip = uint256(tip) + tipIncrease;
        assertEscrowBalances(bondWei + fullTip + topUpWei, surplus);

        vm.prank(SYSTEM_CALLER);
        ESCROW.resolve(sequence, applicant, beneficiary, bond, acceptBond);
        assertFee(
            sequence, applicant, beneficiary, uint256(tip) + tipIncrease, L2DepositEscrow.FeeStatus.PendingAdmission
        );
        uint256 heldBond = acceptBond ? 0 : bondWei;
        // Model the native execution debit using the specified principal.
        if (acceptBond) vm.deal(L2_DEPOSIT_ESCROW, L2_DEPOSIT_ESCROW.balance - bondWei);
        assertEscrowBalances(heldBond + fullTip + topUpWei, surplus);

        if (settleFee) admitFee(sequence);
        vm.prank(SYSTEM_CALLER);
        uint256 chargedTip = ESCROW.resolveKeyRevealFee(sequence, settleFee ? 2 : 3);
        assertEq(chargedTip, settleFee ? uint256(tip) + tipIncrease : 0);
        uint256 heldFee = settleFee ? 0 : fullTip;
        if (settleFee) vm.deal(L2_DEPOSIT_ESCROW, L2_DEPOSIT_ESCROW.balance - chargedTip);
        assertEscrowBalances(heldBond + heldFee + topUpWei, surplus);
        (,,, L2DepositEscrow.Status status) = ESCROW.deposits(sequence);
        assertEq(uint8(status), uint8(acceptBond ? L2DepositEscrow.Status.Accepted : L2DepositEscrow.Status.Refundable));

        vm.prank(SYSTEM_CALLER);
        ESCROW.resolve(topUpSequence, applicant, applicant, topUp, acceptTopUp);
        vm.deal(L2_DEPOSIT_ESCROW, L2_DEPOSIT_ESCROW.balance - topUpWei);
        (,,, status) = ESCROW.deposits(topUpSequence);
        assertEq(uint8(status), uint8(acceptTopUp ? L2DepositEscrow.Status.Accepted : L2DepositEscrow.Status.Refunded));
        assertEscrowBalances(heldBond + heldFee, surplus);

        uint256 before = beneficiary.balance;
        if (!settleFee) ESCROW.claimKeyRevealFeeRefund(sequence);
        vm.expectRevert(L2DepositEscrow.DepositNotRefundable.selector);
        ESCROW.claimRefund(topUpSequence);
        if (!acceptBond) ESCROW.claimRefund(sequence);
        assertEq(beneficiary.balance, before + heldBond + heldFee);
        assertEscrowBalances(0, surplus);
    }

    function admitFee(uint64 sequence) private {
        vm.prank(SYSTEM_CALLER);
        assertEq(ESCROW.resolveKeyRevealFee(sequence, 1), 0);
        (,,, uint256 refundable, L2DepositEscrow.FeeStatus status) = ESCROW.keyRevealFees(sequence);
        assertEq(refundable, 0);
        assertEq(uint8(status), uint8(L2DepositEscrow.FeeStatus.PendingReveal));
    }

    function assertEscrowBalances(uint256 liability, uint256 surplus) private view {
        assertEq(ESCROW.escrowLiability(), liability);
        assertEq(L2_DEPOSIT_ESCROW.balance, liability + surplus);
        assertEq(L2_REQUEST_HUB.balance, 0);
    }

    function testHubFeeLocksBindPaymentAndPayer() external {
        vm.expectRevert(abi.encodeWithSelector(Ownable.OwnableUnauthorizedAccount.selector, applicant));
        vm.prank(applicant);
        HUB.setKeyRevealDAFee(0);
        vm.expectRevert(L2DepositEscrow.UnauthorizedHub.selector);
        ESCROW.lockKeyRevealTip(1, applicant, applicant, 0);
        vm.expectRevert(
            abi.encodeWithSelector(RequestFunding.InvalidKeyRevealFeePayment.selector, DA_FEE + TIP + 1, DA_FEE, TIP)
        );
        vm.prank(applicant);
        HUB.setSequencerKey{value: DA_FEE + TIP + 1}(1, KeyReveal(KEY_ID, sponsor, TIP));
        vm.expectRevert(abi.encodeWithSelector(Ownable.OwnableUnauthorizedAccount.selector, applicant));
        vm.prank(applicant);
        HUB.appointValidator{value: DA_FEE}(beneficiary, KeyReveal(KEY_ID, sponsor, 0));
        vm.expectRevert(RequestFunding.ZeroRefundAddress.selector);
        vm.prank(applicant);
        HUB.setSequencerKey{value: DA_FEE + TIP}(1, KeyReveal(KEY_ID, address(0), TIP));
        vm.expectRevert(RequestFunding.ZeroRefundAddress.selector);
        HUB.appointValidator{value: DA_FEE}(beneficiary, KeyReveal(KEY_ID, address(0), 0));
        assertEq(HUB.allocated(), 0);
        assertEq(L2_REQUEST_HUB.balance, 0);
        assertEq(L2_DEPOSIT_ESCROW.balance, 0);

        vm.expectEmit(true, true, true, true, L2_REQUEST_HUB);
        emit RequestQueue.RequestQueued(1, applicant, RequestKind.SetSequencerKey);
        vm.prank(applicant);
        uint64 rotation = HUB.setSequencerKey{value: DA_FEE + TIP}(1, KeyReveal(KEY_ID, sponsor, TIP));
        vm.expectRevert(
            abi.encodeWithSelector(RequestFunding.InvalidKeyRevealFeePayment.selector, DA_FEE - 1, DA_FEE, 0)
        );
        HUB.appointValidator{value: DA_FEE - 1}(beneficiary, KeyReveal(KEY_ID, applicant, 0));
        vm.etch(L2_OPERATIONS_VAULT, hex"60006000fd");
        setDAFee(0);
        uint64 appointment = HUB.appointValidator(beneficiary, KeyReveal(KEY_ID, applicant, 0));
        assertFee(rotation, applicant, sponsor, TIP, L2DepositEscrow.FeeStatus.PendingAdmission);
        assertFee(appointment, address(this), applicant, 0, L2DepositEscrow.FeeStatus.PendingAdmission);
        (,,, L2DepositEscrow.Status rotationPrincipal) = ESCROW.deposits(rotation);
        (,,, L2DepositEscrow.Status appointmentPrincipal) = ESCROW.deposits(appointment);
        assertEq(uint8(rotationPrincipal), uint8(L2DepositEscrow.Status.Missing));
        assertEq(uint8(appointmentPrincipal), uint8(L2DepositEscrow.Status.Missing));
        assertEscrowBalances(TIP, 0);
        assertEq(L2_OPERATIONS_VAULT.balance, DA_FEE);
        assertEq(L2_REQUEST_HUB.balance, 0);

        vm.expectRevert(L2DepositEscrow.KeyRevealFeeAlreadyRecorded.selector);
        vm.prank(L2_REQUEST_HUB);
        ESCROW.lockKeyRevealTip(appointment, applicant, applicant, 0);

        admitFee(appointment);
        vm.prank(SYSTEM_CALLER);
        uint256 tip = ESCROW.resolveKeyRevealFee(appointment, 4);
        assertEq(tip, 0);
        refundRejected = true;
        ESCROW.claimKeyRevealFeeRefund(appointment);
        assertFee(appointment, address(this), applicant, 0, L2DepositEscrow.FeeStatus.Refunded);
        assertEq(ESCROW.escrowLiability(), TIP);
    }

    function testContractPayersCanChooseIndependentRefundAddress() external {
        refundRejected = true;
        uint256 payment = DA_FEE + TIP;
        uint64 rotation = HUB.setSequencerKey{value: payment}(0, KeyReveal(KEY_ID, sponsor, TIP));
        uint64 appointment = HUB.appointValidator{value: payment}(beneficiary, KeyReveal(KEY_ID, sponsor, TIP));
        assertFee(rotation, address(this), sponsor, TIP, L2DepositEscrow.FeeStatus.PendingAdmission);
        assertFee(appointment, address(this), sponsor, TIP, L2DepositEscrow.FeeStatus.PendingAdmission);
        vm.startPrank(SYSTEM_CALLER);
        ESCROW.resolveKeyRevealFee(rotation, 3);
        ESCROW.resolveKeyRevealFee(appointment, 3);
        vm.stopPrank();
        uint256 before = sponsor.balance;
        vm.startPrank(applicant);
        ESCROW.claimKeyRevealFeeRefund(rotation);
        ESCROW.claimKeyRevealFeeRefund(appointment);
        vm.stopPrank();
        assertEq(sponsor.balance, before + 2 * TIP);
        assertEq(L2_OPERATIONS_VAULT.balance, 2 * DA_FEE);
        assertEq(ESCROW.escrowLiability(), 0);
        assertEq(L2_DEPOSIT_ESCROW.balance, 0);
    }

    function testSettlementChecksGrossSolvencyAndReturnsLatestTip() external {
        vm.prank(applicant);
        uint64 sequence = HUB.setSequencerKey{value: DA_FEE + TIP}(1, KeyReveal(KEY_ID, sponsor, TIP));
        vm.prank(sponsor);
        ESCROW.increaseKeyRevealTip{value: 2}(sequence);
        uint256 gross = TIP + 2;
        HUB.topUp{value: 1 gwei}(0);
        uint256 liability = gross + 1 gwei;

        vm.expectRevert(Unauthorized.selector);
        ESCROW.resolveKeyRevealFee(sequence, 1);
        vm.startPrank(SYSTEM_CALLER);
        vm.expectRevert(L2DepositEscrow.KeyRevealFeeNotPending.selector);
        ESCROW.resolveKeyRevealFee(sequence, 2);
        vm.expectRevert(L2DepositEscrow.KeyRevealFeeNotPending.selector);
        ESCROW.resolveKeyRevealFee(sequence, 4);
        vm.expectRevert(L2DepositEscrow.InvalidKeyRevealFeeAction.selector);
        ESCROW.resolveKeyRevealFee(sequence, 5);
        vm.expectRevert(L2DepositEscrow.KeyRevealFeeNotPending.selector);
        ESCROW.resolveKeyRevealFee(sequence + 2, 1);
        vm.deal(L2_DEPOSIT_ESCROW, liability - 1);
        vm.expectPartialRevert(L2DepositEscrow.EscrowUnderfunded.selector);
        ESCROW.resolveKeyRevealFee(sequence, 1);
        assertFee(sequence, applicant, sponsor, TIP + 2, L2DepositEscrow.FeeStatus.PendingAdmission);
        vm.deal(L2_DEPOSIT_ESCROW, liability);
        uint256 tip = ESCROW.resolveKeyRevealFee(sequence, 1);
        assertEq(tip, 0);
        assertEq(ESCROW.escrowLiability(), liability);
        assertEq(L2_DEPOSIT_ESCROW.balance, liability);
        vm.expectRevert(L2DepositEscrow.KeyRevealFeeNotPending.selector);
        ESCROW.resolveKeyRevealFee(sequence, 1);
        vm.expectRevert(L2DepositEscrow.KeyRevealFeeNotPending.selector);
        ESCROW.resolveKeyRevealFee(sequence, 3);
        tip = ESCROW.resolveKeyRevealFee(sequence, 2);
        assertEq(tip, TIP + 2);
        assertEq(ESCROW.escrowLiability(), 1 gwei);
        assertFee(sequence, applicant, sponsor, TIP + 2, L2DepositEscrow.FeeStatus.Settled);
        vm.expectRevert(L2DepositEscrow.KeyRevealFeeNotPending.selector);
        ESCROW.resolveKeyRevealFee(sequence, 2);
        vm.stopPrank();

        vm.expectRevert(L2DepositEscrow.KeyRevealFeeNotPending.selector);
        ESCROW.increaseKeyRevealTip{value: 1}(sequence);
        vm.expectRevert(L2DepositEscrow.KeyRevealFeeNotRefundable.selector);
        ESCROW.claimKeyRevealFeeRefund(sequence);
    }

    function testRefundsKeepIndependentEntitlementsAndOriginalRecipient() external {
        uint256 payment = uint256(BOND_GWEI) * 1 gwei + DA_FEE + TIP;
        HUB.authorizeSequencerCreation(applicant);
        vm.prank(applicant);
        uint64 sequence =
            HUB.createSequencer{value: payment}(beneficiary, BOND_GWEI, KeyReveal(KEY_ID, address(this), TIP));
        vm.prank(sponsor);
        ESCROW.increaseKeyRevealTip{value: 3}(sequence);
        vm.expectRevert(L2DepositEscrow.ZeroTipIncrease.selector);
        ESCROW.increaseKeyRevealTip(sequence);

        vm.startPrank(SYSTEM_CALLER);
        ESCROW.resolve(sequence, applicant, address(this), BOND_GWEI, false);
        uint256 tip = ESCROW.resolveKeyRevealFee(sequence, 3);
        vm.stopPrank();
        assertEq(tip, 0);
        assertFalse(HUB.creationAuthorized(applicant));
        assertEq(ESCROW.escrowLiability(), payment - DA_FEE + 3);
        assertEq(L2_DEPOSIT_ESCROW.balance, payment - DA_FEE + 3);

        refundRejected = true;
        vm.expectRevert(L2DepositEscrow.RefundTransferFailed.selector);
        vm.prank(sponsor);
        ESCROW.claimKeyRevealFeeRefund(sequence);
        assertFee(sequence, applicant, address(this), TIP + 3, L2DepositEscrow.FeeStatus.Refundable);
        assertEq(ESCROW.escrowLiability(), payment - DA_FEE + 3);
        assertEq(L2_DEPOSIT_ESCROW.balance, payment - DA_FEE + 3);

        refundRejected = false;
        nestedClaim = sequence;
        uint256 refundBalance = address(this).balance;
        uint256 sponsorBalance = sponsor.balance;
        vm.prank(sponsor);
        ESCROW.claimKeyRevealFeeRefund(sequence);
        assertEq(nestedClaim, 0);
        assertEq(L2_OPERATIONS_VAULT.balance, DA_FEE);
        assertEq(address(this).balance, refundBalance + TIP + 3);
        assertEq(sponsor.balance, sponsorBalance);
        assertEq(ESCROW.escrowLiability(), uint256(BOND_GWEI) * 1 gwei);
        assertFee(sequence, applicant, address(this), TIP + 3, L2DepositEscrow.FeeStatus.Refunded);
        vm.expectRevert(L2DepositEscrow.KeyRevealFeeNotRefundable.selector);
        ESCROW.claimKeyRevealFeeRefund(sequence);
        vm.prank(sponsor);
        ESCROW.claimRefund(sequence);
        assertEq(L2_DEPOSIT_ESCROW.balance, 0);
        assertEq(ESCROW.escrowLiability(), 0);
    }

    function testRefundToEscrowReleasesLiabilityWithoutExternalCall() external {
        uint256 payment = uint256(BOND_GWEI) * 1 gwei + DA_FEE + TIP;
        HUB.authorizeSequencerCreation(applicant);
        vm.prank(applicant);
        uint64 sequence =
            HUB.createSequencer{value: payment}(beneficiary, BOND_GWEI, KeyReveal(KEY_ID, L2_DEPOSIT_ESCROW, TIP));
        vm.startPrank(SYSTEM_CALLER);
        ESCROW.resolve(sequence, applicant, L2_DEPOSIT_ESCROW, BOND_GWEI, false);
        ESCROW.resolveKeyRevealFee(sequence, 3);
        vm.stopPrank();
        ESCROW.claimRefund(sequence);
        ESCROW.claimKeyRevealFeeRefund(sequence);
        assertEq(L2_DEPOSIT_ESCROW.balance, payment - DA_FEE);
        assertEq(L2_OPERATIONS_VAULT.balance, DA_FEE);
        assertEq(ESCROW.escrowLiability(), 0);
        assertFee(sequence, applicant, L2_DEPOSIT_ESCROW, TIP, L2DepositEscrow.FeeStatus.Refunded);
    }

    receive() external payable {
        require(!refundRejected);
        if (nestedClaim != 0) {
            uint64 sequence = nestedClaim;
            nestedClaim = 0;
            vm.expectRevert(ReentrancyGuardTransient.ReentrancyGuardReentrantCall.selector);
            ESCROW.claimRefund(sequence);
        }
    }
}

// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Test} from "forge-std/Test.sol";
import {Ownable} from "@openzeppelin/contracts/access/Ownable.sol";
import {ReentrancyGuardTransient} from "@openzeppelin/contracts/utils/ReentrancyGuardTransient.sol";
import {L2Treasury} from "../contracts/l2/assets/L2Treasury.sol";
import {L2RequestHub} from "../contracts/l2/requests/L2RequestHub.sol";
import {Request, RequestKind} from "../contracts/l2/requests/Request.sol";
import {L2DepositEscrow} from "../contracts/l2/requests/L2DepositEscrow.sol";
import {SYSTEM_CALLER, L2_DEPOSIT_ESCROW, L2_REQUEST_HUB} from "../contracts/l2/system/SystemAddresses.sol";
import {Unauthorized} from "../contracts/l2/system/SystemAccess.sol";

/// @dev Checks capacity and export order for the execution request queue.
contract RequestHubTest is Test {
    L2RequestHub private hub;

    function setUp() external {
        hub = new L2RequestHub(address(this), bytes32(uint256(1)));
        for (uint64 i; i < hub.QUEUE_CAPACITY() / 2; ++i) {
            hub.request(RequestKind.ClaimBid, 0, address(this), i + 1);
        }
    }

    function testFullQueuePreservesFrontier() external {
        uint64 capacity = hub.QUEUE_CAPACITY();
        for (uint64 i = hub.allocated(); i < capacity; ++i) {
            assertEq(hub.request(RequestKind.ClaimBid, 0, address(this), i + 1), i + 1);
        }
        vm.expectRevert();
        hub.request(RequestKind.ClaimBid, 0, address(this), 1);
        vm.expectRevert(Unauthorized.selector);
        hub.dequeue();
        vm.prank(SYSTEM_CALLER);
        bytes[] memory prefix = hub.dequeue();
        assertEq(prefix.length, hub.BATCH_SIZE());
        for (uint64 i; i < prefix.length; ++i) {
            Request memory r = abi.decode(prefix[i], (Request));
            assertEq(r.sequence, i + 1);
            assertEq(r.gweiAmount, i + 1);
            assertEq(r.applicant, address(this));
        }
        assertEq(hub.request(RequestKind.ClaimBid, 0, address(this), 1), capacity + 1);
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
        deployCodeTo("L2RequestHub.sol:L2RequestHub", abi.encode(address(this), bytes32(uint256(1))), L2_REQUEST_HUB);
        deployCodeTo("L2DepositEscrow.sol:L2DepositEscrow", L2_DEPOSIT_ESCROW);
        L2DepositEscrow escrow = L2DepositEscrow(L2_DEPOSIT_ESCROW);
        uint64 sequence = escrow.deposit{value: 30 gwei}(RequestKind.TopUp, 3, address(this));
        // A second deposit can fund a duplicate transfer if the status check regresses.
        escrow.deposit{value: 30 gwei}(RequestKind.TopUp, 3, makeAddr("second recipient"));
        vm.prank(SYSTEM_CALLER);
        escrow.resolve(sequence, address(this), address(this), 30, false);

        uint256 before = address(this).balance;
        vm.expectCall(address(this), 30 gwei, "");
        vm.expectRevert();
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
        vm.expectRevert();
        escrow.claimRefund(sequence);
        assertEq(address(escrow).balance, 30 gwei);
        assertEq(address(this).balance, before + 30 gwei);
    }
}

/// @dev Checks escrow-only admission, whole-Gwei funding, system resolution and treasury spending.
contract FundedRequestTest is Test {
    L2DepositEscrow private escrow = L2DepositEscrow(L2_DEPOSIT_ESCROW);
    L2RequestHub private hub = L2RequestHub(L2_REQUEST_HUB);
    uint64 private nested;
    bool private attempted;

    function setUp() external {
        deployCodeTo("L2RequestHub.sol:L2RequestHub", abi.encode(address(this), bytes32(uint256(1))), L2_REQUEST_HUB);
        deployCodeTo("L2DepositEscrow.sol:L2DepositEscrow", L2_DEPOSIT_ESCROW);
    }

    function testOnlyEscrowMayQueueFundedRequests() external {
        vm.expectRevert(bytes(""));
        hub.enqueueDeposit(RequestKind.TopUp, 1, address(this), address(this), 1);
        vm.expectRevert(bytes(""));
        hub.enqueueCreation(address(this), address(this), 1, address(this), keccak256("key commitment"));
        assertEq(hub.allocated(), 0);
    }

    function testWholeGweiAdmission() external {
        for (uint256 k; k < 2; ++k) {
            for (uint256 amount = 1 gwei - 1; amount <= 1 gwei + 1; ++amount) {
                uint64 before = hub.allocated();
                uint256 balance = address(escrow).balance;
                bool valid = amount == 1 gwei;
                if (!valid) vm.expectRevert(bytes(""));
                if (k == 0) {
                    escrow.deposit{value: amount}(RequestKind.TopUp, 1, address(this));
                } else {
                    escrow.createSequencer{value: amount}(address(this), address(this), keccak256("key commitment"));
                }
                assertEq(hub.allocated(), before + (valid ? 1 : 0));
                assertEq(address(escrow).balance, balance + (valid ? amount : 0));
            }
        }
    }

    function testResolveBindsTermsAndCaller() external {
        address refund = makeAddr("refund");
        uint64 seq = escrow.deposit{value: 1 gwei}(RequestKind.TopUp, 1, refund);
        vm.expectRevert(Unauthorized.selector);
        escrow.resolve(seq, address(this), refund, 1, false);
        vm.startPrank(SYSTEM_CALLER);
        for (uint256 i; i < 3; ++i) {
            vm.expectRevert(bytes(""));
            escrow.resolve(seq, i == 0 ? refund : address(this), i == 1 ? address(this) : refund, i == 2 ? 2 : 1, false);
            (,,, L2DepositEscrow.Status status) = escrow.deposits(seq);
            assertEq(uint8(status), uint8(L2DepositEscrow.Status.Pending));
            assertEq(address(escrow).balance, 1 gwei);
        }
        escrow.resolve(seq, address(this), refund, 1, true);
        vm.expectRevert(bytes(""));
        escrow.resolve(seq, address(this), refund, 1, false);
        (,,, L2DepositEscrow.Status finalStatus) = escrow.deposits(seq);
        assertEq(uint8(finalStatus), uint8(L2DepositEscrow.Status.Accepted));
        vm.stopPrank();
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
        uint64 first = escrow.deposit{value: 2 gwei}(RequestKind.TopUp, 1, address(this));
        uint64 second = escrow.deposit{value: 3 gwei}(RequestKind.TopUp, 1, address(this));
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

    function testTreasurySpending() external {
        L2Treasury treasury = new L2Treasury(address(this));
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
        assertEq(refund, address(treasury));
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

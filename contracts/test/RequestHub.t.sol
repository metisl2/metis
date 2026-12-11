// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Test} from "forge-std/Test.sol";
import {stdError} from "forge-std/StdError.sol";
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
        uint64 capacity = 128;
        assertEq(hub.QUEUE_CAPACITY(), capacity);
        for (uint64 i = hub.allocated(); i < capacity; ++i) {
            assertEq(hub.request(RequestKind.ClaimBid, 0, address(this), i + 1), i + 1);
        }
        vm.expectRevert();
        hub.request(RequestKind.ClaimBid, 0, address(this), 1);
        vm.expectRevert();
        hub.cancelKeyRequest(1);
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
        hub.authorizeSequencerCreation(address(this));
        for (uint256 k; k < 2; ++k) {
            for (uint256 amount = 1 gwei - 1; amount <= 1 gwei + 1; ++amount) {
                uint64 before = hub.allocated();
                uint256 balance = address(escrow).balance;
                bool valid = amount == 1 gwei;
                if (!valid) vm.expectRevert(bytes(""));
                if (k == 0) {
                    escrow.deposit{value: amount}(RequestKind.TopUp, 1, address(this));
                } else {
                    escrow.createSequencer{value: amount}(
                        address(this), address(this), keccak256("key commitment"), 1, 0
                    );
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
        deployCodeTo("L2RequestHub.sol:L2RequestHub", abi.encode(address(this), bytes32(uint256(1))), L2_REQUEST_HUB);
        deployCodeTo("L2DepositEscrow.sol:L2DepositEscrow", L2_DEPOSIT_ESCROW);
        vm.deal(applicant, 10 ether);
        vm.deal(sponsor, 1 ether);
        setDAFee(DA_FEE);
    }

    function setDAFee(uint256 fee) private {
        vm.prank(SYSTEM_CALLER);
        ESCROW.setKeyRevealDAFee(fee);
    }

    function assertFee(
        uint64 sequence,
        address payer,
        address refund,
        uint256 daFee,
        uint256 tip,
        L2DepositEscrow.FeeStatus status
    ) private view {
        (address heldPayer, address heldRefund, uint256 heldDA, uint256 heldTip, L2DepositEscrow.FeeStatus heldStatus) =
            ESCROW.keyRevealFees(sequence);
        assertEq(heldPayer, payer);
        assertEq(heldRefund, refund);
        assertEq(heldDA, daFee);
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
        vm.expectRevert();
        vm.prank(applicant);
        ESCROW.createSequencer{value: value}(sponsor, beneficiary, KEY_ID, BOND_GWEI, TIP);

        HUB.authorizeSequencerCreation(applicant);
        setDAFee(DA_FEE + 1);
        vm.expectRevert();
        vm.prank(applicant);
        ESCROW.createSequencer{value: value}(sponsor, beneficiary, KEY_ID, BOND_GWEI, TIP);
        vm.expectRevert();
        vm.prank(applicant);
        ESCROW.createSequencer{value: value + 1}(sponsor, address(0), KEY_ID, BOND_GWEI, TIP);
        vm.expectRevert(stdError.arithmeticError);
        vm.prank(applicant);
        ESCROW.createSequencer{value: value + 1}(sponsor, beneficiary, KEY_ID, BOND_GWEI, type(uint256).max);
        assertTrue(HUB.creationAuthorized(applicant));
        assertEq(HUB.allocated(), 0);
        assertEq(address(ESCROW).balance, 0);
        assertEq(ESCROW.escrowLiability(), 0);
        assertFee(1, address(0), address(0), 0, 0, L2DepositEscrow.FeeStatus.Missing);

        vm.prank(applicant);
        uint64 sequence = ESCROW.createSequencer{value: value + 1}(sponsor, beneficiary, KEY_ID, BOND_GWEI, TIP);
        assertFalse(HUB.creationAuthorized(applicant));
        vm.expectRevert();
        vm.prank(applicant);
        ESCROW.createSequencer{value: value + 1}(sponsor, beneficiary, KEY_ID, BOND_GWEI, TIP);
        assertEq(HUB.allocated(), 1);
        assertEq(address(ESCROW).balance, value + 1);
        assertEq(ESCROW.escrowLiability(), value + 1);
        assertFee(sequence, applicant, sponsor, DA_FEE + 1, TIP, L2DepositEscrow.FeeStatus.Pending);
        (address payer, address refund, uint64 amount, L2DepositEscrow.Status status) = ESCROW.deposits(sequence);
        assertEq(payer, applicant);
        assertEq(refund, sponsor);
        assertEq(amount, BOND_GWEI);
        assertEq(uint8(status), uint8(L2DepositEscrow.Status.Pending));

        vm.prank(SYSTEM_CALLER);
        bytes[] memory prefix = HUB.dequeue();
        assertEq(prefix[0].length, 512);
        Request memory r = abi.decode(prefix[0], (Request));
        assertEq(r.schema, bytes32("METIS_REQUEST_KEY_REVEAL"));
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
            HUB.request(RequestKind.ClaimBid, 0, address(this), 1);
        }
        HUB.authorizeSequencerCreation(applicant);
        vm.expectRevert();
        vm.prank(applicant);
        ESCROW.createSequencer{value: 1 gwei + DA_FEE}(applicant, beneficiary, KEY_ID, 1, 0);
        assertTrue(HUB.creationAuthorized(applicant));
        assertEq(HUB.allocated(), capacity);
        assertEq(ESCROW.escrowLiability(), 0);
        assertEq(address(ESCROW).balance, 0);
    }

    function testHubFeeLocksBindPaymentAndPayer() external {
        vm.expectRevert(Unauthorized.selector);
        ESCROW.setKeyRevealDAFee(0);
        vm.expectRevert();
        ESCROW.lockKeyRevealFee{value: DA_FEE}(1, applicant, 0);
        vm.expectRevert();
        vm.prank(applicant);
        HUB.setSequencerKey{value: DA_FEE + TIP + 1}(1, KEY_ID, TIP);
        vm.expectRevert(abi.encodeWithSelector(Ownable.OwnableUnauthorizedAccount.selector, applicant));
        vm.prank(applicant);
        HUB.appointValidator{value: DA_FEE}(beneficiary, KEY_ID, 0);
        assertEq(HUB.allocated(), 0);
        assertEq(L2_REQUEST_HUB.balance, 0);
        assertEq(L2_DEPOSIT_ESCROW.balance, 0);

        vm.prank(applicant);
        uint64 rotation = HUB.setSequencerKey{value: DA_FEE + TIP}(1, KEY_ID, TIP);
        setDAFee(0);
        uint64 appointment = HUB.appointValidator(beneficiary, KEY_ID, 0);
        assertFee(rotation, applicant, applicant, DA_FEE, TIP, L2DepositEscrow.FeeStatus.Pending);
        assertFee(appointment, address(this), address(this), 0, 0, L2DepositEscrow.FeeStatus.Pending);
        assertEq(ESCROW.escrowLiability(), DA_FEE + TIP);
        assertEq(L2_DEPOSIT_ESCROW.balance, DA_FEE + TIP);
        assertEq(L2_REQUEST_HUB.balance, 0);

        vm.expectRevert();
        vm.prank(L2_REQUEST_HUB);
        ESCROW.lockKeyRevealFee(appointment, applicant, 0);
        vm.expectRevert();
        vm.prank(L2_REQUEST_HUB);
        ESCROW.lockKeyRevealFee(appointment + 1, applicant, 0);

        vm.prank(SYSTEM_CALLER);
        (uint256 daFee, uint256 tip) = ESCROW.resolveKeyRevealFee(appointment, 2);
        assertEq(daFee, 0);
        assertEq(tip, 0);
        refundRejected = true;
        ESCROW.claimKeyRevealFeeRefund(appointment);
        assertFee(appointment, address(this), address(this), 0, 0, L2DepositEscrow.FeeStatus.Refunded);
        assertEq(ESCROW.escrowLiability(), DA_FEE + TIP);
    }

    function testCancellationAuthenticatesOwnerAtEnqueue() external {
        uint64 target = HUB.appointValidator{value: DA_FEE}(beneficiary, KEY_ID, 0);
        vm.expectRevert();
        HUB.cancelKeyRequest(0);
        vm.expectRevert();
        HUB.cancelKeyRequest(target + 1);

        uint64 ownerCancel = HUB.cancelKeyRequest(target);
        HUB.transferOwnership(applicant);
        vm.prank(applicant);
        HUB.acceptOwnership();
        uint64 formerOwnerCancel = HUB.cancelKeyRequest(target);
        vm.prank(applicant);
        uint64 successorCancel = HUB.cancelKeyRequest(target);

        vm.prank(SYSTEM_CALLER);
        bytes[] memory prefix = HUB.dequeue();
        assertEq(prefix.length, 4);
        uint64[3] memory cancelSequences = [ownerCancel, formerOwnerCancel, successorCancel];
        address[3] memory cancelApplicants = [address(this), address(this), applicant];
        uint64[3] memory cancelMarkers = [uint64(1), 0, 1];
        for (uint256 i; i < cancelSequences.length; ++i) {
            Request memory r = abi.decode(prefix[i + 1], (Request));
            uint64[5] memory values = [target, cancelMarkers[i], 0, 0, 0];
            assertEq(
                prefix[i + 1],
                abi.encode(
                    Request({
                        schema: bytes32("METIS_REQUEST_KEY_REVEAL"),
                        instance: bytes32(uint256(1)),
                        sequence: cancelSequences[i],
                        kind: RequestKind.CancelKeyRequest,
                        entity: 0,
                        applicant: cancelApplicants[i],
                        recipient: address(0),
                        gweiAmount: 0,
                        enqueuedHeight: uint64(block.slotnum),
                        values: values,
                        beneficiary: address(0),
                        keyID: bytes32(0)
                    })
                )
            );
            assertEq(uint8(r.kind), 16);
            assertFee(r.sequence, address(0), address(0), 0, 0, L2DepositEscrow.FeeStatus.Missing);
        }
    }

    function testSettlementChecksGrossSolvencyAndReturnsLatestTip() external {
        vm.prank(applicant);
        uint64 sequence = HUB.setSequencerKey{value: DA_FEE + TIP}(1, KEY_ID, TIP);
        vm.prank(sponsor);
        ESCROW.increaseKeyRevealTip{value: 2}(sequence);
        uint256 gross = DA_FEE + TIP + 2;
        ESCROW.deposit{value: 1 gwei}(RequestKind.TopUp, 1, address(this));
        uint256 liability = gross + 1 gwei;

        vm.expectRevert(Unauthorized.selector);
        ESCROW.resolveKeyRevealFee(sequence, 1);
        vm.startPrank(SYSTEM_CALLER);
        vm.expectRevert();
        ESCROW.resolveKeyRevealFee(sequence, 3);
        vm.expectRevert();
        ESCROW.resolveKeyRevealFee(sequence + 2, 1);
        vm.deal(L2_DEPOSIT_ESCROW, liability - 1);
        vm.expectRevert();
        ESCROW.resolveKeyRevealFee(sequence, 1);
        assertFee(sequence, applicant, applicant, DA_FEE, TIP + 2, L2DepositEscrow.FeeStatus.Pending);
        vm.deal(L2_DEPOSIT_ESCROW, liability);
        (uint256 daFee, uint256 tip) = ESCROW.resolveKeyRevealFee(sequence, 1);
        assertEq(daFee, DA_FEE);
        assertEq(tip, TIP + 2);
        assertEq(ESCROW.escrowLiability(), 1 gwei);
        assertEq(L2_DEPOSIT_ESCROW.balance, liability);
        assertFee(sequence, applicant, applicant, DA_FEE, TIP + 2, L2DepositEscrow.FeeStatus.Settled);
        vm.expectRevert();
        ESCROW.resolveKeyRevealFee(sequence, 2);
        vm.stopPrank();

        vm.expectRevert();
        ESCROW.increaseKeyRevealTip{value: 1}(sequence);
        vm.expectRevert();
        ESCROW.claimKeyRevealFeeRefund(sequence);
    }

    function testRefundsKeepIndependentEntitlementsAndOriginalRecipient() external {
        uint256 payment = uint256(BOND_GWEI) * 1 gwei + DA_FEE + TIP;
        HUB.authorizeSequencerCreation(applicant);
        vm.prank(applicant);
        uint64 sequence = ESCROW.createSequencer{value: payment}(address(this), beneficiary, KEY_ID, BOND_GWEI, TIP);
        vm.prank(sponsor);
        ESCROW.increaseKeyRevealTip{value: 3}(sequence);
        vm.expectRevert();
        ESCROW.increaseKeyRevealTip(sequence);

        vm.startPrank(SYSTEM_CALLER);
        ESCROW.resolve(sequence, applicant, address(this), BOND_GWEI, false);
        (uint256 daFee, uint256 tip) = ESCROW.resolveKeyRevealFee(sequence, 2);
        vm.stopPrank();
        assertEq(daFee, DA_FEE);
        assertEq(tip, TIP + 3);
        assertFalse(HUB.creationAuthorized(applicant));
        assertEq(ESCROW.escrowLiability(), payment + 3);
        assertEq(L2_DEPOSIT_ESCROW.balance, payment + 3);

        refundRejected = true;
        vm.expectRevert();
        vm.prank(sponsor);
        ESCROW.claimKeyRevealFeeRefund(sequence);
        assertFee(sequence, applicant, address(this), DA_FEE, TIP + 3, L2DepositEscrow.FeeStatus.Refundable);
        assertEq(ESCROW.escrowLiability(), payment + 3);

        refundRejected = false;
        nestedClaim = sequence;
        uint256 refundBalance = address(this).balance;
        uint256 sponsorBalance = sponsor.balance;
        vm.prank(sponsor);
        ESCROW.claimKeyRevealFeeRefund(sequence);
        assertEq(nestedClaim, 0);
        assertEq(address(this).balance, refundBalance + DA_FEE + TIP + 3);
        assertEq(sponsor.balance, sponsorBalance);
        assertEq(ESCROW.escrowLiability(), uint256(BOND_GWEI) * 1 gwei);
        assertFee(sequence, applicant, address(this), DA_FEE, TIP + 3, L2DepositEscrow.FeeStatus.Refunded);
        vm.expectRevert();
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
        uint64 sequence = ESCROW.createSequencer{value: payment}(L2_DEPOSIT_ESCROW, beneficiary, KEY_ID, BOND_GWEI, TIP);
        vm.startPrank(SYSTEM_CALLER);
        ESCROW.resolve(sequence, applicant, L2_DEPOSIT_ESCROW, BOND_GWEI, false);
        ESCROW.resolveKeyRevealFee(sequence, 2);
        vm.stopPrank();
        ESCROW.claimRefund(sequence);
        ESCROW.claimKeyRevealFeeRefund(sequence);
        assertEq(L2_DEPOSIT_ESCROW.balance, payment);
        assertEq(ESCROW.escrowLiability(), 0);
        assertFee(sequence, applicant, L2_DEPOSIT_ESCROW, DA_FEE, TIP, L2DepositEscrow.FeeStatus.Refunded);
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

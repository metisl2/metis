// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {L2_REQUEST_HUB} from "../system/SystemAddresses.sol";

import {ReentrancyGuardTransient} from "@openzeppelin/contracts/utils/ReentrancyGuardTransient.sol";
import {SystemAccess} from "../system/SystemAccess.sol";

/// @notice Escrows native METIS for Hub requests and pays refunds after rejection.
contract L2DepositEscrow is ReentrancyGuardTransient, SystemAccess {
    uint8 private constant SETTLE_KEY_REVEAL_FEE = 1;
    uint8 private constant REFUND_KEY_REVEAL_FEE = 2;

    error UnauthorizedHub();
    error ZeroEscrowSequence();
    error ZeroPayer();
    error ZeroRefundAddress();
    error ZeroDepositPrincipal();
    error DepositAlreadyRecorded();
    error InvalidDepositPayment(uint256 suppliedWei, uint256 principalWei);
    error KeyRevealFeeAlreadyRecorded();
    error InvalidKeyRevealFeePayment(uint256 suppliedWei, uint256 daFeeWei, uint256 tipWei);
    error KeyRevealFeeNotPending();
    error ZeroTipIncrease();
    error EscrowUnderfunded(uint256 balanceWei, uint256 liabilityWei);
    error InvalidKeyRevealFeeAction();
    error DepositNotPending();
    error DepositAmountMismatch();
    error DepositPayerMismatch();
    error DepositRefundAddressMismatch();
    error DepositNotRefundable();
    error KeyRevealFeeNotRefundable();
    error RefundTransferFailed();

    /// @notice Records the original KeyReveal DA fee, tip and refund terms in Wei.
    event KeyRevealFeeLocked(
        uint64 indexed sequence, address indexed payer, address indexed refund, uint256 daFee, uint256 tip
    );

    /// @notice Records an additional contribution to a pending KeyReveal tip in Wei.
    event KeyRevealTipIncreased(uint64 indexed sequence, address indexed contributor, uint256 amount);

    /// @notice Records a refund to the fixed recipient in Wei.
    event KeyRevealFeeRefundClaimed(uint64 indexed sequence, address indexed refund, uint256 amount);

    /// @dev Status of an escrow record from admission through system resolution and any refund.
    enum Status {
        /// @dev No deposit was recorded for the sequence.
        Missing,
        /// @dev Deposit is recorded and awaiting system resolution.
        Pending,
        /// @dev System accepted the request and the escrow will not refund it.
        Accepted,
        /// @dev System rejected the request and the recorded recipient may be paid.
        Refundable,
        /// @dev Refund has been paid to the recorded recipient.
        Refunded
    }

    /// @dev Tracks the payer, fixed refund recipient, whole-Gwei amount and resolution status.
    struct Deposit {
        address payer;
        address refund;
        uint64 amount;
        Status status;
    }

    /// @notice Deposit terms and status for a Hub sequence. An unrecorded sequence returns status Missing.
    mapping(uint64 sequence => Deposit) public deposits;

    /// @notice The KeyReveal DA fee in Wei frozen for the installed execution block.
    uint256 public keyRevealDAFee;

    /// @dev A KeyReveal fee has a lifecycle independent of any bond deposit with the same sequence.
    enum FeeStatus {
        Missing,
        Pending,
        Settled,
        Refundable,
        Refunded
    }

    struct KeyRevealFee {
        address payer;
        address refund;
        uint256 daFeeWei;
        uint256 tipWei;
        FeeStatus status;
    }

    /// @notice KeyReveal fee terms and status for a Hub sequence. An unrecorded sequence returns Missing.
    mapping(uint64 sequence => KeyRevealFee) public keyRevealFees;

    /// @notice Total Wei owed by pending and refundable deposits and KeyReveal fees.
    uint256 public escrowLiability;

    modifier onlyHub() {
        require(msg.sender == L2_REQUEST_HUB, UnauthorizedHub());
        _;
    }

    /// @notice Lock a request's whole-Gwei principal.
    /// @param sequence Sequence allocated by the Hub.
    /// @param payer The original payer.
    /// @param refund Fixed recipient of any refund.
    /// @param amountGwei Principal in whole Gwei.
    function lockDeposit(uint64 sequence, address payer, address refund, uint64 amountGwei) external payable onlyHub {
        require(sequence != 0, ZeroEscrowSequence());
        require(payer != address(0), ZeroPayer());
        require(refund != address(0), ZeroRefundAddress());
        require(amountGwei > 0, ZeroDepositPrincipal());
        require(deposits[sequence].status == Status.Missing, DepositAlreadyRecorded());
        uint256 principalWei = uint256(amountGwei) * 1 gwei;
        require(msg.value == principalWei, InvalidDepositPayment(msg.value, principalWei));

        deposits[sequence] = Deposit(payer, refund, amountGwei, Status.Pending);
        // This liability is observable through the deposit record.
        // forge-lint: disable-next-line(missing-events-arithmetic)
        escrowLiability += msg.value;
    }

    /// @notice Lock the current KeyReveal DA fee and tip.
    /// @param sequence Sequence allocated by the Hub.
    /// @param payer The original payer.
    /// @param refund Fixed recipient of any refund.
    /// @param tip Additional Wei escrowed for the block that includes the reveal.
    function lockKeyRevealFee(uint64 sequence, address payer, address refund, uint256 tip) external payable onlyHub {
        require(sequence != 0, ZeroEscrowSequence());
        require(payer != address(0), ZeroPayer());
        require(refund != address(0), ZeroRefundAddress());
        require(keyRevealFees[sequence].status == FeeStatus.Missing, KeyRevealFeeAlreadyRecorded());
        uint256 daFee = keyRevealDAFee;
        require(msg.value >= daFee && msg.value - daFee == tip, InvalidKeyRevealFeePayment(msg.value, daFee, tip));

        keyRevealFees[sequence] = KeyRevealFee(payer, refund, daFee, tip, FeeStatus.Pending);
        escrowLiability += msg.value;
        emit KeyRevealFeeLocked(sequence, payer, refund, daFee, tip);
    }

    /// @notice Add a positive amount in Wei to a pending tip while keeping the original refund terms.
    /// @param sequence Pending KeyReveal fee sequence.
    function increaseKeyRevealTip(uint64 sequence) external payable {
        KeyRevealFee storage held = keyRevealFees[sequence];
        require(held.status == FeeStatus.Pending, KeyRevealFeeNotPending());
        require(msg.value > 0, ZeroTipIncrease());
        held.tipWei += msg.value;
        escrowLiability += msg.value;
        emit KeyRevealTipIncreased(sequence, msg.sender, msg.value);
    }

    /// @notice Install the fee frozen by the execution layer for a NORMAL block.
    /// @param fee KeyReveal DA charge in Wei.
    function setKeyRevealDAFee(uint256 fee) external onlySystem {
        keyRevealDAFee = fee;
    }

    /// @notice Resolve a pending fee once. The execution layer moves balances for a settlement.
    /// @param sequence Pending KeyReveal fee sequence.
    /// @param action Settlement (1) or refundable without moving funds (2).
    /// @return daFee Frozen DA charge in Wei.
    /// @return tip Original tip plus any contributions in Wei.
    function resolveKeyRevealFee(uint64 sequence, uint8 action)
        external
        onlySystem
        returns (uint256 daFee, uint256 tip)
    {
        KeyRevealFee storage held = keyRevealFees[sequence];
        require(held.status == FeeStatus.Pending, KeyRevealFeeNotPending());
        require(address(this).balance >= escrowLiability, EscrowUnderfunded(address(this).balance, escrowLiability));
        daFee = held.daFeeWei;
        tip = held.tipWei;
        if (action == SETTLE_KEY_REVEAL_FEE) {
            held.status = FeeStatus.Settled;
            // The system call has no transaction receipt. The record exposes the terminal status.
            // forge-lint: disable-next-line(missing-events-arithmetic)
            escrowLiability -= daFee + tip;
        } else {
            require(action == REFUND_KEY_REVEAL_FEE, InvalidKeyRevealFeeAction());
            held.status = FeeStatus.Refundable;
        }
    }

    /// @notice As the system caller, resolve a pending deposit once. This call only updates its status.
    /// @param sequence Hub sequence of the deposit.
    /// @param payer Original payer, matching the escrow record.
    /// @param refund Fixed refund recipient, matching the escrow record.
    /// @param amount Original amount in whole Gwei, matching the escrow record.
    /// @param accepted True marks the deposit Accepted; false makes it eligible for claimRefund.
    function resolve(uint64 sequence, address payer, address refund, uint64 amount, bool accepted) external onlySystem {
        Deposit storage held = deposits[sequence];
        require(held.status == Status.Pending, DepositNotPending());
        require(held.amount == amount, DepositAmountMismatch());
        require(held.payer == payer, DepositPayerMismatch());
        require(held.refund == refund, DepositRefundAddressMismatch());
        require(address(this).balance >= escrowLiability, EscrowUnderfunded(address(this).balance, escrowLiability));
        held.status = accepted ? Status.Accepted : Status.Refundable;
        if (accepted) {
            // The system call has no transaction receipt. The record exposes the terminal status.
            // forge-lint: disable-next-line(missing-events-arithmetic)
            escrowLiability -= uint256(amount) * 1 gwei;
        }
    }

    /// @notice Anyone may trigger a rejected deposit's refund to its recorded recipient.
    /// @dev A failed transfer reverts the status change, leaving the refund claimable.
    /// @param sequence Rejected Hub deposit sequence.
    function claimRefund(uint64 sequence) external nonReentrant {
        Deposit storage held = deposits[sequence];
        require(held.status == Status.Refundable, DepositNotRefundable());
        held.status = Status.Refunded;
        payRefund(held.refund, uint256(held.amount) * 1 gwei);
    }

    /// @notice Anyone may trigger a KeyReveal fee refund to its recorded recipient.
    /// @param sequence Refundable KeyReveal fee sequence.
    function claimKeyRevealFeeRefund(uint64 sequence) external nonReentrant {
        KeyRevealFee storage held = keyRevealFees[sequence];
        require(held.status == FeeStatus.Refundable, KeyRevealFeeNotRefundable());
        held.status = FeeStatus.Refunded;
        uint256 amount = held.daFeeWei + held.tipWei;
        payRefund(held.refund, amount);
        // The shared nonReentrant guard prevents an intervening refund claim.
        // forge-lint: disable-next-line(reentrancy-events)
        emit KeyRevealFeeRefundClaimed(sequence, held.refund, amount);
    }

    function payRefund(address recipient, uint256 amount) private {
        require(address(this).balance >= escrowLiability, EscrowUnderfunded(address(this).balance, escrowLiability));
        // The claim status records the removal of the liability.
        // forge-lint: disable-next-line(missing-events-arithmetic)
        escrowLiability -= amount;
        if (recipient == address(this) || amount == 0) return;
        // Pay the refund address recorded when this deposit was accepted.
        // forge-lint: disable-next-line(arbitrary-send-eth)
        (bool paid,) = payable(recipient).call{value: amount}("");
        require(paid, RefundTransferFailed());
    }
}

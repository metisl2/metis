// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {L2_REQUEST_HUB} from "../system/SystemAddresses.sol";

import {ReentrancyGuardTransient} from "@openzeppelin/contracts/utils/ReentrancyGuardTransient.sol";
import {SystemAccess} from "../system/SystemAccess.sol";

/// @notice Escrows native METIS for Hub requests and pays refunds after rejection.
contract L2DepositEscrow is ReentrancyGuardTransient, SystemAccess {
    uint8 private constant ADMIT_KEY_REVEAL_FEE = 1;
    uint8 private constant SETTLE_KEY_REVEAL_FEE = 2;
    uint8 private constant REJECT_KEY_REVEAL_FEE = 3;
    uint8 private constant REFUND_KEY_REVEAL_TIP = 4;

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

    /// @dev A KeyReveal fee has a lifecycle independent of any bond deposit with the same sequence.
    enum FeeStatus {
        Missing,
        PendingAdmission,
        PendingReveal,
        Settled,
        Refundable,
        Refunded
    }

    struct KeyRevealFee {
        address payer;
        address refund;
        uint256 daFeeWei;
        uint256 tipWei;
        uint256 refundableWei;
        FeeStatus status;
        bool daFeePaid;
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
    /// @param daFee Fixed DA fee in Wei confirmed by the Hub.
    /// @param tip Additional Wei escrowed for the block that includes the reveal.
    function lockKeyRevealFee(uint64 sequence, address payer, address refund, uint256 daFee, uint256 tip)
        external
        payable
        onlyHub
    {
        require(sequence != 0, ZeroEscrowSequence());
        require(payer != address(0), ZeroPayer());
        require(refund != address(0), ZeroRefundAddress());
        require(keyRevealFees[sequence].status == FeeStatus.Missing, KeyRevealFeeAlreadyRecorded());
        require(msg.value >= daFee && msg.value - daFee == tip, InvalidKeyRevealFeePayment(msg.value, daFee, tip));

        keyRevealFees[sequence] = KeyRevealFee(payer, refund, daFee, tip, 0, FeeStatus.PendingAdmission, false);
        escrowLiability += msg.value;
        emit KeyRevealFeeLocked(sequence, payer, refund, daFee, tip);
    }

    /// @notice Add a positive amount in Wei to a pending tip while keeping the original refund terms.
    /// @param sequence Pending KeyReveal fee sequence.
    function increaseKeyRevealTip(uint64 sequence) external payable {
        KeyRevealFee storage held = keyRevealFees[sequence];
        require(
            held.status == FeeStatus.PendingAdmission || held.status == FeeStatus.PendingReveal,
            KeyRevealFeeNotPending()
        );
        require(msg.value > 0, ZeroTipIncrease());
        held.tipWei += msg.value;
        escrowLiability += msg.value;
        emit KeyRevealTipIncreased(sequence, msg.sender, msg.value);
    }

    /// @notice Apply one fee transition. The execution layer transfers the returned amounts.
    /// @param sequence Hub sequence of the fee.
    /// @param action Admit (1), Settle (2), Reject (3) or RefundTip (4).
    /// @return daPaidWei Amount payable to the DA Vault in this transition.
    /// @return tipPaidWei Amount payable to Coinbase in this transition.
    function resolveKeyRevealFee(uint64 sequence, uint8 action)
        external
        onlySystem
        returns (uint256 daPaidWei, uint256 tipPaidWei)
    {
        KeyRevealFee storage held = keyRevealFees[sequence];
        require(address(this).balance >= escrowLiability, EscrowUnderfunded(address(this).balance, escrowLiability));
        if (action == ADMIT_KEY_REVEAL_FEE) {
            require(held.status == FeeStatus.PendingAdmission, KeyRevealFeeNotPending());
            held.status = FeeStatus.PendingReveal;
            held.daFeePaid = true;
            daPaidWei = held.daFeeWei;
        } else if (action == SETTLE_KEY_REVEAL_FEE) {
            require(held.status == FeeStatus.PendingReveal, KeyRevealFeeNotPending());
            held.status = FeeStatus.Settled;
            tipPaidWei = held.tipWei;
        } else if (action == REJECT_KEY_REVEAL_FEE) {
            require(held.status == FeeStatus.PendingAdmission, KeyRevealFeeNotPending());
            held.status = FeeStatus.Refundable;
            held.refundableWei = held.daFeeWei + held.tipWei;
        } else {
            require(action == REFUND_KEY_REVEAL_TIP, InvalidKeyRevealFeeAction());
            require(held.status == FeeStatus.PendingReveal, KeyRevealFeeNotPending());
            held.status = FeeStatus.Refundable;
            held.refundableWei = held.tipWei;
        }
        // System calls do not emit transaction receipts. The fee record exposes the transition.
        // forge-lint: disable-next-line(missing-events-arithmetic)
        if (daPaidWei != 0 || tipPaidWei != 0) escrowLiability -= daPaidWei + tipPaidWei;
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
        uint256 amount = held.refundableWei;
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

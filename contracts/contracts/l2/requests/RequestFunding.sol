// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {SafeCast} from "@openzeppelin/contracts/utils/math/SafeCast.sol";
import {L2_OPERATIONS_VAULT, L2_DEPOSIT_ESCROW, L2_TREASURY} from "../system/SystemAddresses.sol";
import {RequestQueue} from "./RequestQueue.sol";
import {RequestCodec} from "./RequestCodec.sol";

struct KeyReveal {
    bytes32 keyID;
    address refund;
    uint256 tipWei;
}

interface IRequestEscrow {
    function lockMemberDeposit(uint64 sequence, address payer, uint64 amountGwei) external payable;
    function lockRewardFunding(uint64 sequence, address payer, uint64 amountGwei) external payable;
    function lockDeposit(uint64 sequence, address payer, address refund, uint64 amountGwei) external payable;
    function lockKeyRevealTip(uint64 sequence, address payer, address refund, uint256 tip) external payable;
}

/// @dev All locks and Vault payments share the submission's transaction and sequence.
abstract contract RequestFunding is RequestQueue {
    IRequestEscrow internal constant ESCROW = IRequestEscrow(L2_DEPOSIT_ESCROW);

    error ZeroApplicant();
    error UnauthorizedTreasury();
    error ZeroRefundAddress();
    error ZeroDepositAmount();
    error FractionalGweiDeposit();
    error ZeroBeneficiary();
    error ZeroKeyID();
    error CreationNotAuthorized();
    error ZeroBondAmount();
    error InsufficientBondPayment(uint256 suppliedWei, uint256 bondWei);
    error InvalidCreationFeePayment(uint256 suppliedFeeWei, uint256 daFeeWei, uint256 tipWei);
    error InvalidKeyRevealFeePayment(uint256 suppliedFeeWei, uint256 daFeeWei, uint256 tipWei);
    error KeyRevealDAFeeTransferFailed();

    event SequencerCreationAuthorizationChanged(address indexed applicant, bool authorized);
    event KeyRevealDAFeeUpdated(uint256 oldFee, uint256 newFee);
    event KeyRevealFeeSubmitted(
        uint64 indexed sequence, address indexed payer, address indexed refund, uint256 daFee, uint256 tip
    );

    mapping(address applicant => bool) public creationAuthorized;
    /// @notice The fixed KeyReveal DA fee in Wei charged when a request is submitted.
    uint256 public keyRevealDAFee;

    constructor(uint256 initialKeyRevealDAFee) {
        keyRevealDAFee = initialKeyRevealDAFee;
    }

    /// @notice Set the KeyReveal DA fee for subsequent submissions.
    function setKeyRevealDAFee(uint256 newFee) external onlyOwner {
        uint256 oldFee = keyRevealDAFee;
        keyRevealDAFee = newFee;
        emit KeyRevealDAFeeUpdated(oldFee, newFee);
    }

    /// @notice Authorize an applicant to enqueue one funded creation request.
    /// @param applicant Intended caller of the creation entry point.
    function authorizeSequencerCreation(address applicant) external onlyOwner {
        require(applicant != address(0), ZeroApplicant());
        // forge-lint: disable-next-line(missing-events-access-control)
        creationAuthorized[applicant] = true;
        emit SequencerCreationAuthorizationChanged(applicant, true);
    }

    /// @notice Withdraw an applicant's unused authorization.
    /// @param applicant Intended caller of the creation entry point.
    function revokeSequencerCreation(address applicant) external onlyOwner {
        require(applicant != address(0), ZeroApplicant());
        // forge-lint: disable-next-line(missing-events-access-control)
        delete creationAuthorized[applicant];
        emit SequencerCreationAuthorizationChanged(applicant, false);
    }

    /// @notice Lock a nonrefundable Treasury contribution for the reward pool.
    function fundRewards() external payable returns (uint64 sequence) {
        require(msg.data.length == 4, InvalidCalldata());
        require(msg.sender == L2_TREASURY, UnauthorizedTreasury());
        uint64 amount = depositGwei();
        sequence = enqueue(RequestCodec.rewardFunding(amount), ORDINARY_LIMIT);
        ESCROW.lockRewardFunding{value: msg.value}(sequence, msg.sender, amount);
    }

    function depositGwei() internal view returns (uint64) {
        require(msg.value > 0, ZeroDepositAmount());
        require(msg.value % 1 gwei == 0, FractionalGweiDeposit());
        return SafeCast.toUint64(msg.value / 1 gwei);
    }

    /// @notice Consume one authorization and lock the Bond and Tip with the same refund address.
    function createSequencer(address beneficiary, uint64 bondGwei, KeyReveal calldata reveal)
        external
        payable
        returns (uint64 sequence)
    {
        require(creationAuthorized[msg.sender], CreationNotAuthorized());
        require(beneficiary != address(0), ZeroBeneficiary());
        require(bondGwei != 0, ZeroBondAmount());
        uint256 bondWei = uint256(bondGwei) * 1 gwei;
        uint256 daFee = checkKeyReveal(reveal, bondWei);
        // forge-lint: disable-next-line(missing-events-access-control)
        delete creationAuthorized[msg.sender];
        emit SequencerCreationAuthorizationChanged(msg.sender, false);
        sequence = enqueue(RequestCodec.creation(beneficiary, bondGwei, reveal.keyID, reveal.refund), ORDINARY_LIMIT);
        ESCROW.lockDeposit{value: bondWei}(sequence, msg.sender, reveal.refund, bondGwei);
        fundKeyReveal(sequence, reveal, daFee);
    }

    /// @dev Compare the fee portions by subtraction so even a maximal Tip gets a payment error.
    function checkKeyReveal(KeyReveal calldata reveal, uint256 bondWei) internal view returns (uint256 daFee) {
        require(reveal.keyID != bytes32(0), ZeroKeyID());
        require(reveal.refund != address(0), ZeroRefundAddress());
        require(msg.value >= bondWei, InsufficientBondPayment(msg.value, bondWei));
        daFee = keyRevealDAFee;
        uint256 feeWei = msg.value - bondWei;
        if (feeWei < daFee || feeWei - daFee != reveal.tipWei) {
            if (bondWei != 0) revert InvalidCreationFeePayment(feeWei, daFee, reveal.tipWei);
            revert InvalidKeyRevealFeePayment(feeWei, daFee, reveal.tipWei);
        }
    }

    // Both destinations are fixed system contracts. Each payment is a portion of msg.value.
    // forge-lint: disable-next-item(reentrancy-events)
    function fundKeyReveal(uint64 sequence, KeyReveal calldata reveal, uint256 daFee) internal {
        ESCROW.lockKeyRevealTip{value: reveal.tipWei}(sequence, msg.sender, reveal.refund, reveal.tipWei);
        if (daFee != 0) {
            // forge-lint: disable-next-line(arbitrary-send-eth)
            (bool paid,) = L2_OPERATIONS_VAULT.call{value: daFee}("");
            require(paid, KeyRevealDAFeeTransferFailed());
        }
        emit KeyRevealFeeSubmitted(sequence, msg.sender, reveal.refund, daFee, reveal.tipWei);
    }
}

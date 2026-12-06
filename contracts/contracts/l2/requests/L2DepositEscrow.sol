// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {SafeCast} from "@openzeppelin/contracts/utils/math/SafeCast.sol";
import {L2_REQUEST_HUB} from "../system/SystemAddresses.sol";

import {ReentrancyGuardTransient} from "@openzeppelin/contracts/utils/ReentrancyGuardTransient.sol";
import {SystemAccess} from "../system/SystemAccess.sol";
import {L2RequestHub} from "./L2RequestHub.sol";
import {RequestKind} from "./Request.sol";

/// @notice Escrows native METIS for Hub requests and pays refunds after rejection.
contract L2DepositEscrow is ReentrancyGuardTransient, SystemAccess {
    L2RequestHub internal constant HUB = L2RequestHub(L2_REQUEST_HUB);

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

    /// @notice Submit a bond top-up or reward-pool deposit. Send a positive whole number of Gwei.
    /// @param kind Bond top-up or reward-pool funding.
    /// @param entity Sequencer ID for a top-up, or zero for reward-pool funding.
    /// @param refund Fixed recipient paid by a successful claimRefund call after rejection.
    /// @return sequence Hub sequence identifying both the request and the escrow record.
    function deposit(RequestKind kind, uint64 entity, address refund) external payable returns (uint64 sequence) {
        require(refund != address(0) && msg.value > 0 && msg.value % 1 gwei == 0);
        uint64 amount = SafeCast.toUint64(msg.value / 1 gwei);
        sequence = HUB.enqueueDeposit(kind, entity, msg.sender, refund, amount);
        deposits[sequence] = Deposit(msg.sender, refund, amount, Status.Pending);
    }

    /// @notice Escrow a positive whole number of Gwei as the initial bond and request creation of a sequencer.
    /// @param refund Nonzero address entitled to any refund.
    /// @param beneficiary Address designated to receive sequencer rewards.
    /// @param keyID Network-scoped native consensus KeyID.
    /// @return sequence Hub sequence used to resolve this deposit or claim its refund.
    function createSequencer(address refund, address beneficiary, bytes32 keyID)
        external
        payable
        returns (uint64 sequence)
    {
        require(refund != address(0) && msg.value > 0 && msg.value % 1 gwei == 0);
        uint64 amount = SafeCast.toUint64(msg.value / 1 gwei);
        sequence = HUB.enqueueCreation(msg.sender, refund, amount, beneficiary, keyID);
        deposits[sequence] = Deposit(msg.sender, refund, amount, Status.Pending);
    }

    /// @notice As the system caller, resolve a pending deposit once. This call only updates its status.
    /// @param sequence Hub sequence of the deposit.
    /// @param payer Original payer, matching the escrow record.
    /// @param refund Fixed refund recipient, matching the escrow record.
    /// @param amount Original amount in whole Gwei, matching the escrow record.
    /// @param accepted True marks the deposit Accepted; false makes it eligible for claimRefund.
    function resolve(uint64 sequence, address payer, address refund, uint64 amount, bool accepted) external onlySystem {
        Deposit storage held = deposits[sequence];
        require(held.status == Status.Pending && held.amount == amount && held.payer == payer && held.refund == refund);
        held.status = accepted ? Status.Accepted : Status.Refundable;
    }

    /// @notice Anyone may trigger a rejected deposit's refund to its recorded recipient.
    /// @dev A failed transfer reverts the status change, leaving the refund claimable.
    /// @param sequence Rejected Hub deposit sequence.
    function claimRefund(uint64 sequence) external nonReentrant {
        Deposit storage held = deposits[sequence];
        require(held.status == Status.Refundable);
        held.status = Status.Refunded;
        // Pay the refund address recorded when this deposit was accepted.
        // forge-lint: disable-next-line(arbitrary-send-eth)
        (bool paid,) = payable(held.refund).call{value: uint256(held.amount) * 1 gwei}("");
        require(paid);
    }
}

// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {RequestFunding, KeyReveal} from "./RequestFunding.sol";
import {RequestCodec, DAPricing, AuctionParameters, RewardParameters, ExecutionLimits} from "./RequestCodec.sol";

/// @dev Network-wide proposals use the governance reserve. CL evaluates each against the working state.
abstract contract GovernanceRequests is RequestFunding {
    /// @notice Propose DA weights, the conversion rate and price bounds in Wei per DA gas.
    function proposeDAPricing(DAPricing calldata pricing) external onlyOwner returns (uint64) {
        return enqueue(RequestCodec.daPricing(pricing), QUEUE_CAPACITY);
    }

    /// @notice Propose Bond limits, the bid cap, slash rate and maximum Bond boost.
    function proposeAuctionParameters(AuctionParameters calldata params) external onlyOwner returns (uint64) {
        return enqueue(RequestCodec.auction(params), QUEUE_CAPACITY);
    }

    /// @notice Propose the fixed reward, jail duration and principal withdrawal delay.
    function proposeRewardParameters(RewardParameters calldata params) external onlyOwner returns (uint64) {
        return enqueue(RequestCodec.rewards(params), QUEUE_CAPACITY);
    }

    /// @notice Propose a timeout in consensus heights for subsequent admissions.
    function proposeKeyRevealTimeout(uint64 timeoutHeights) external onlyOwner returns (uint64) {
        return enqueue(RequestCodec.keyRevealTimeout(timeoutHeights), QUEUE_CAPACITY);
    }

    /// @notice Propose strictly increasing execution limits. Zero leaves a limit unchanged.
    function proposeExecutionLimits(ExecutionLimits calldata limits) external onlyOwner returns (uint64) {
        return enqueue(RequestCodec.execution(limits), QUEUE_CAPACITY);
    }

    /// @notice Propose a validator key and reward beneficiary and pay for the reveal.
    function appointValidator(address beneficiary, KeyReveal calldata reveal)
        external
        payable
        onlyOwner
        returns (uint64 sequence)
    {
        require(beneficiary != address(0), ZeroBeneficiary());
        uint256 daFee = checkKeyReveal(reveal, 0);
        sequence = enqueue(RequestCodec.appointment(beneficiary, reveal.keyID), QUEUE_CAPACITY);
        fundKeyReveal(sequence, reveal, daFee);
    }
}

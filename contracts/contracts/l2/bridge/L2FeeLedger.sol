// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;
import {ReentrancyGuardTransient} from "@openzeppelin/contracts/utils/ReentrancyGuardTransient.sol";
import {L2_BRIDGE_DISPATCHER, L2_ETH} from "../system/SystemAddresses.sol";
import {BusinessOwner} from "../../shared/access/BusinessOwner.sol";

/// @notice L2 Ether minting interface used by the executor fee ledger.
interface IFeeMint {
    /// @notice Mint L2 Ether to settle a claim for earned Ethereum service fees.
    /// @param recipient Recipient chosen by the fee ledger owner.
    /// @param amountWei Claimed fee in wei.
    function mintL1BridgeFee(address recipient, uint256 amountWei) external;
}

/// @notice Tracks earned Ethereum service fees and settles claims in L2 Ether.
contract L2FeeLedger is BusinessOwner, ReentrancyGuardTransient {
    /// @notice Cumulative fees earned in wei.
    uint256 public totalEarnedETHWei;
    /// @notice Cumulative fees claimed in wei.
    uint256 public totalClaimedETHWei;
    /// @notice The fee accrual caller is not the fixed Dispatcher.
    error InvalidAccrual();
    /// @notice The caller, recipient or amount is invalid for the fee claim.
    error InvalidClaim();
    /// @notice Records fees credited to the ledger.
    /// @param amountWei Fee accrued in wei.
    event ExecutorFeeAccrued(uint256 amountWei);
    /// @notice Records fees minted for a claim and the recipient.
    /// @param recipient L2 Ether mint recipient.
    /// @param amountWei Fee claimed in wei.
    event ExecutorFeeClaimed(address indexed recipient, uint256 amountWei);

    constructor(address initialOwner) BusinessOwner(initialOwner) {}

    /// @notice Unclaimed service fees in wei.
    function claimableETHWei() public view returns (uint256) {
        return totalEarnedETHWei - totalClaimedETHWei;
    }

    /// @notice Credit service fees to the ledger. Only the fixed Dispatcher may call.
    /// @param amountWei Fee earned in wei.
    function accrueExecutorFee(uint256 amountWei) external {
        require(msg.sender == L2_BRIDGE_DISPATCHER, InvalidAccrual());
        totalEarnedETHWei += amountWei;
        emit ExecutorFeeAccrued(amountWei);
    }

    /// @notice As fee ledger owner, claim part of the earned fees as L2 Ether.
    /// @param recipient Nonzero mint recipient.
    /// @param amountWei Positive fee amount in wei, capped at the unclaimed balance.
    function claimETH(address recipient, uint256 amountWei) public nonReentrant {
        require(
            msg.sender == owner() && recipient != address(0) && amountWei > 0 && amountWei <= claimableETHWei(),
            InvalidClaim()
        );
        // ExecutorFeeClaimed records the increase after a successful mint.
        // forge-lint: disable-next-line(missing-events-access-control)
        totalClaimedETHWei += amountWei;
        IFeeMint(L2_ETH).mintL1BridgeFee(recipient, amountWei);
        // The claim guard covers the mint and its completion event.
        // forge-lint: disable-next-line(reentrancy-events)
        emit ExecutorFeeClaimed(recipient, amountWei);
    }

    /// @notice As fee ledger owner, claim the entire positive fee balance as L2 Ether.
    /// @param recipient Nonzero mint recipient.
    function claimAllETH(address recipient) external {
        claimETH(recipient, claimableETHWei());
    }
}

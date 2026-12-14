// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {L2_REQUEST_HUB} from "../system/SystemAddresses.sol";

import {ReentrancyGuardTransient} from "@openzeppelin/contracts/utils/ReentrancyGuardTransient.sol";
import {BusinessOwner} from "../../shared/access/BusinessOwner.sol";

/// @dev RequestHub entry point used for reward-pool funding.
interface IRewardDeposit {
    /// @notice Submit a funded request to the Hub.
    /// @return Assigned Hub sequence.
    function fundRewards() external payable returns (uint64);
}

/// @notice Holds treasury METIS for owner-authorized withdrawals and reward-pool deposits.
contract L2Treasury is BusinessOwner, ReentrancyGuardTransient {
    IRewardDeposit private constant HUB = IRewardDeposit(L2_REQUEST_HUB);

    error InvalidWithdrawalRecipient();
    error ZeroWithdrawalAmount();
    error InsufficientTreasuryBalance(uint256 requestedWei, uint256 balanceWei);
    error WithdrawalTransferFailed();
    error ZeroRewardPoolDeposit();

    /// @notice Emitted after a treasury payment succeeds.
    /// @param recipient Address receiving native METIS.
    /// @param amountWei Amount paid in wei.
    event Withdrawal(address indexed recipient, uint256 amountWei);
    /// @notice Associates a funding request with its Hub sequence and amount in Gwei.
    /// @param sequence Assigned Hub request sequence.
    /// @param amountGwei Deposited native METIS in whole Gwei.
    event RewardPoolDeposit(uint64 indexed sequence, uint64 amountGwei);

    /// @notice Set the initial treasury owner.
    /// @param admin Initial business owner.
    constructor(address admin) BusinessOwner(admin) {}
    /// @notice Accept native METIS.
    receive() external payable {}

    /// @return Spendable treasury balance in wei.
    function availableBalance() external view returns (uint256) {
        return address(this).balance;
    }

    /// @notice As treasury owner, transfer native METIS to a recipient.
    /// @param recipient Payable destination other than the zero address or the treasury.
    /// @param amountWei Positive amount in wei, up to the current treasury balance.
    function withdraw(address payable recipient, uint256 amountWei) external nonReentrant onlyOwner {
        require(recipient != address(0) && recipient != address(this), InvalidWithdrawalRecipient());
        require(amountWei != 0, ZeroWithdrawalAmount());
        require(amountWei <= address(this).balance, InsufficientTreasuryBalance(amountWei, address(this).balance));
        (bool paid,) = recipient.call{value: amountWei}("");
        require(paid, WithdrawalTransferFailed());
        // The guarded operation emits its result after the payment or deposit succeeds.
        // forge-lint: disable-next-line(reentrancy-events)
        emit Withdrawal(recipient, amountWei);
    }

    /// @notice As treasury owner, submit a reward-pool funding request through the Hub.
    /// @dev A successful call emits the Hub sequence and locks a nonrefundable contribution.
    /// @param amountGwei Whole Gwei of native METIS to deposit.
    function fundRewardPool(uint64 amountGwei) external nonReentrant onlyOwner {
        require(amountGwei != 0, ZeroRewardPoolDeposit());
        uint256 amountWei = uint256(amountGwei) * 1 gwei;
        require(amountWei <= address(this).balance, InsufficientTreasuryBalance(amountWei, address(this).balance));
        uint64 sequence = HUB.fundRewards{value: amountWei}();
        // The guarded operation emits its result after the payment or deposit succeeds.
        // forge-lint: disable-next-line(reentrancy-events)
        emit RewardPoolDeposit(sequence, amountGwei);
    }
}

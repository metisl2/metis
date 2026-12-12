// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {ReentrancyGuardTransient} from "@openzeppelin/contracts/utils/ReentrancyGuardTransient.sol";
import {BusinessOwner} from "../../shared/access/BusinessOwner.sol";

/// @notice Holds native METIS for operations, including DA and outbound bridge fees.
contract L2OperationsVault is BusinessOwner, ReentrancyGuardTransient {
    error InvalidRecipient();
    error InvalidAmount();
    error PaymentFailed();

    /// @param initialOwner Nonzero owner authorized to withdraw operating funds.
    constructor(address initialOwner) BusinessOwner(initialOwner) {}

    /// @notice Emitted after payment to the recipient, recording the owner that authorized it.
    /// @param owner Current owner authorizing the withdrawal.
    /// @param recipient Address receiving native METIS.
    /// @param amountWei Amount paid in wei.
    event Withdrawal(address indexed owner, address indexed recipient, uint256 amountWei);

    /// @notice Accept native METIS into the vault balance.
    receive() external payable {}

    /// @return Available native balance in wei.
    function availableBalance() external view returns (uint256) {
        return address(this).balance;
    }

    /// @notice As the current owner, pay the recipient from the vault balance.
    /// @param recipient Payable destination other than the zero address or this vault.
    /// @param amountWei Positive amount in wei, up to the current vault balance.
    // Only the current owner can select the payee.
    // The withdrawal guard covers the payment and its completion event.
    // forge-lint: disable-next-item(arbitrary-send-eth, reentrancy-events)
    function withdraw(address payable recipient, uint256 amountWei) external nonReentrant onlyOwner {
        require(recipient != address(0) && recipient != address(this), InvalidRecipient());
        require(amountWei != 0 && amountWei <= address(this).balance, InvalidAmount());
        (bool paid,) = recipient.call{value: amountWei}("");
        require(paid, PaymentFailed());
        emit Withdrawal(msg.sender, recipient, amountWei);
    }
}

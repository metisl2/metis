// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {BusinessOwner} from "../../shared/access/BusinessOwner.sol";

/// @notice The owner designates the automated worker and controls earned Ethereum service fees.
contract L2ExecutorRegistry is BusinessOwner {
    /// @notice Registered E→M worker. Zero disables automated signing.
    address public executor;

    event ExecutorChanged(address indexed previousExecutor, address indexed newExecutor);

    // Zero is the disabled worker state.
    // forge-lint: disable-next-line(missing-zero-check)
    constructor(address initialOwner, address initialExecutor) BusinessOwner(initialOwner) {
        executor = initialExecutor;
    }

    /// @notice Rotate the automated worker, or disable its signing with address(0).
    // Zero is the disabled worker state.
    // forge-lint: disable-next-line(missing-zero-check)
    function setExecutor(address newExecutor) external onlyOwner {
        emit ExecutorChanged(executor, newExecutor);
        executor = newExecutor;
    }
}

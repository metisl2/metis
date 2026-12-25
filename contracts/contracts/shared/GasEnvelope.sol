// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

/// @notice Zero-value CALL with a frozen execution gas budget and explicit outer reserve.
library GasEnvelope {
    /// @notice The available gas cannot deliver the requested budget while retaining the reserve.
    error InsufficientCallGas();

    // Amsterdam cold access to both the target and its EIP-7702 implementation.
    uint256 internal constant COLD_ACCOUNT_GAS = 3000;
    // Covers the fixed stack arithmetic and branches between GAS and CALL.
    uint256 internal constant CALL_OVERHEAD = 2 * COLD_ACCOUNT_GAS + 256;

    /// @dev Execute a zero-value call only when the requested target gas and reserve can be supplied.
    /// @param target Destination account.
    /// @param data Calldata supplied to the target.
    /// @param targetGas Requested gas for the target call.
    /// @param reserve Gas reserved for the calling frame.
    /// @return success EVM success status of the target call.
    function callExact(address target, bytes calldata data, uint64 targetGas, uint64 reserve)
        internal
        returns (bool success)
    {
        bytes4 insufficient = InsufficientCallGas.selector;
        uint256 overhead = CALL_OVERHEAD;
        assembly ("memory-safe") {
            let input := mload(0x40)
            calldatacopy(input, data.offset, data.length)
            let available := gas()
            if lt(available, overhead) {
                mstore(0, insufficient)
                revert(0, 4)
            }
            available := sub(available, overhead)
            if or(lt(sub(available, div(available, 64)), targetGas), lt(available, add(targetGas, reserve))) {
                mstore(0, insufficient)
                revert(0, 4)
            }
            success := call(targetGas, target, 0, input, data.length, 0, 0)
        }
    }
}

// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

address constant DETERMINISTIC_FACTORY = 0x4e59b44847b379578588920cA78FbF26c0B4956C;
bytes32 constant NATIVE_TRANSFER_SALT = keccak256("Metis.NativeTransfer.v1");

/// @notice Forwards the entire balance without invoking recipient code.
/// @dev Requires EIP-6780 and deployment in an earlier transaction.
contract NativeTransfer {
    /// @notice Transfer this helper's full native balance, including msg.value, without invoking recipient code.
    /// @param recipient Address receiving the native balance.
    function forward(address payable recipient) external payable {
        // The helper forwards its balance to the supplied recipient without invoking recipient code.
        // forge-lint: disable-next-line(arbitrary-send-eth)
        selfdestruct(recipient);
    }
}

/// @notice Canonical CREATE2 deployment in the controlled Ethereum and Metis profiles.
/// @return Predicted address of the approved NativeTransfer helper.
function nativeTransferAddress() pure returns (address) {
    address factory = DETERMINISTIC_FACTORY;
    bytes32 initCodeHash = keccak256(type(NativeTransfer).creationCode);
    return
        address(
            uint160(uint256(keccak256(abi.encodePacked(bytes1(0xff), factory, NATIVE_TRANSFER_SALT, initCodeHash))))
        );
}

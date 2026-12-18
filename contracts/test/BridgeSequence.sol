// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

/// @dev Local fork fixture for authorized acceptance and nested delivery in one transaction.
contract BridgeSequence {
    function run(address settlement, bytes calldata acceptance, address dispatcher, bytes calldata delivery) external {
        (bool accepted,) = settlement.call(acceptance);
        require(accepted, "acceptance");
        (bool delivered,) = dispatcher.call(delivery);
        require(delivered, "delivery");
    }
}

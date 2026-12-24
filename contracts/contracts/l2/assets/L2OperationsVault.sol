// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {OperationsVault} from "../../shared/OperationsVault.sol";

contract L2OperationsVault is OperationsVault {
    constructor(address initialOwner) OperationsVault(initialOwner) {}
}

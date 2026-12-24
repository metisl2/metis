// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Ownable2StepUpgradeable} from "@openzeppelin/contracts-upgradeable/access/Ownable2StepUpgradeable.sol";
import {ReentrancyGuardTransient} from "@openzeppelin/contracts/utils/ReentrancyGuardTransient.sol";

/// @dev Namespaced ownership keeps the proof-bearing mappings at their fixed slots.
///      L1 implementations lock themselves. Genesis constructs L2 with the owner installed.
abstract contract BridgeOwner is Ownable2StepUpgradeable, ReentrancyGuardTransient {
    constructor(address genesisOwner) {
        _disableInitializers();
        if (genesisOwner != address(0)) _transferOwnership(genesisOwner);
    }

    function _initializeOwner(address admin) internal onlyInitializing {
        __Ownable_init(admin);
        __Ownable2Step_init();
    }

    function renounceOwnership() public pure override {
        revert OwnableInvalidOwner(address(0));
    }
}

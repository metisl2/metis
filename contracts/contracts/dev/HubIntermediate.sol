// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {HubInitial} from "./HubInitial.sol";

/// @dev Predecessor runtime for the independent hard-fork history.
contract HubIntermediate is HubInitial {
    /// @notice Deploy the intermediate development Hub release.
    /// @param admin Initial Hub owner.
    /// @param network Network instance bound into requests.
    constructor(address admin, bytes32 network, uint256 initialKeyRevealDAFee)
        HubInitial(admin, network, initialKeyRevealDAFee)
    {}

    /// @notice Return the intermediate Hub release number.
    /// @return Release one.
    function release() public pure override returns (uint256) {
        return 1;
    }
}

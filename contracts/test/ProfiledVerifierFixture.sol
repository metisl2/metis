// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {IProfiledProofVerifier} from "../contracts/l1/IProofVerifier.sol";

/// @dev Exercises deployment metadata on a disposable chain. Rejects all proof submissions.
contract ProfiledVerifierFixture is IProfiledProofVerifier {
    bytes32 public immutable profileID;

    constructor(bytes32 profile) {
        profileID = profile;
    }

    function verify(bytes calldata, bytes calldata) external pure returns (bool) {
        return false;
    }
}

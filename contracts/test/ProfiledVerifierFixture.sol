// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {IProfiledProofVerifier} from "../contracts/l1/IProofVerifier.sol";
import {IZKMVerifierWithHash} from "@zkm-contracts/IZKMVerifier.sol";

/// @dev Exercises deployment metadata on a disposable chain: a finality verifier with a profile, and a Ziren
///      verifier with a key hash. Rejects all proof submissions.
contract ProfiledVerifierFixture is IProfiledProofVerifier, IZKMVerifierWithHash {
    bytes32 public immutable profileID;

    error Rejected();

    constructor(bytes32 profile) {
        profileID = profile;
    }

    function VERIFIER_HASH() external pure returns (bytes32) {
        return keccak256("Metis.Test.VerifierHash");
    }

    function verify(bytes calldata, bytes calldata) external pure returns (bool) {
        return false;
    }

    function verifyProof(bytes32, bytes calldata, bytes calldata) external pure {
        revert Rejected();
    }
}

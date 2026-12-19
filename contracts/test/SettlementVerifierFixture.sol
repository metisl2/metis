// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {ISettlementVerifier} from "../contracts/l1/IProofVerifier.sol";

/// @dev Exercises deployment metadata on a disposable chain. Rejects all proof submissions.
contract SettlementVerifierFixture is ISettlementVerifier {
    bytes32 public immutable proofConfigHash;

    constructor(bytes32 configHash) {
        proofConfigHash = configHash;
    }

    function verify(bytes calldata, bytes calldata) external pure returns (bool) {
        return false;
    }
}

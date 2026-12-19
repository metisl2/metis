// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

/// @notice Verifier configured for a specific statement and public-input encoding.
interface IProofVerifier {
    /// @notice Check whether a proof is accepted for the supplied public values.
    /// @param publicValues Canonically encoded public inputs for the configured statement.
    /// @param proof Proof bytes in the verifier's format.
    /// @return Whether the verifier accepts the pair.
    function verify(bytes calldata publicValues, bytes calldata proof) external view returns (bool);
}

/// @notice Production adapter for a fixed and audited Settlement configuration.
interface ISettlementVerifier is IProofVerifier {
    /// @notice Identify the configuration the adapter actually verifies.
    function proofConfigHash() external view returns (bytes32);
}

/// @dev Require the exact ABI encoding of a successful boolean response.
function verifyProof(IProofVerifier verifier, bytes memory values, bytes calldata proof) view returns (bool) {
    (bool success, bytes memory result) =
        address(verifier).staticcall(abi.encodeCall(IProofVerifier.verify, (values, proof)));
    return success && result.length == 32 && abi.decode(result, (uint256)) == 1;
}

// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {IProofVerifier} from "../../l1/IProofVerifier.sol";
import {IZKMVerifier} from "@zkm-contracts/IZKMVerifier.sol";

/// Local devnet fixture writer pins the exact public output and proof for each completed native replay.
contract DevelopmentProofFixtures is IProofVerifier, IZKMVerifier {
    address private immutable writer = msg.sender;
    mapping(bytes32 => bool) private fixtures;
    /// @notice The caller is not the fixture writer.
    error Unauthorized();
    /// @notice The pair is not pinned.
    error Rejected();

    /// @notice As deployer, register an exact public-value and proof pair.
    /// @dev The development fixture relies on the deployer to supply pairs from completed native replay.
    /// @param values Encoded public inputs.
    /// @param proof Development proof fixture.
    function pin(bytes calldata values, bytes calldata proof) external {
        if (msg.sender != writer) revert Unauthorized();
        fixtures[keccak256(abi.encode(values, proof))] = true;
    }

    /// @notice Check whether the exact pair is pinned by the development fixture writer.
    /// @param values Encoded public inputs.
    /// @param proof Development proof fixture.
    /// @return Whether the pair is pinned.
    function verify(bytes calldata values, bytes calldata proof) external view returns (bool) {
        return fixtures[keccak256(abi.encode(values, proof))];
    }

    /// @notice As a Ziren verifier, accept exactly the pinned pairs, whatever the program key.
    /// @param values Encoded public inputs.
    /// @param proof Development proof fixture.
    function verifyProof(bytes32, bytes calldata values, bytes calldata proof) external view {
        if (!fixtures[keccak256(abi.encode(values, proof))]) revert Rejected();
    }
}

// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {StateProof} from "./StateProof.sol";

/// @notice Opens approved historical accounts under an authenticated execution state root.
/// @dev A governed L1 proxy owns its storage. Its upgrade authority must preserve the storage
///      layout and semantics. Historical proofs authenticate the proxy, independently of its implementation.
library DeploymentProof {
    /// @dev Approved account address and runtime code hash.
    struct Deployment {
        address account;
        bytes32 codeHash;
    }

    /// @dev Require the historical account to exist with the approved runtime hash and return its storage root.
    /// @param approved Expected account and code hash.
    /// @param stateRoot Authenticated execution state root.
    /// @param accountProof Account trie opening.
    /// @return Proven account storage root.
    function storageRoot(Deployment memory approved, bytes32 stateRoot, bytes[] calldata accountProof)
        internal
        pure
        returns (bytes32)
    {
        (bool exists, StateProof.Account memory opened) = StateProof.account(stateRoot, approved.account, accountProof);
        require(exists && opened.codeHash == approved.codeHash, StateProof.InvalidProof());
        return opened.storageRoot;
    }
}

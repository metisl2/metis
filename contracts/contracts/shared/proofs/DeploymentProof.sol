// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {ERC1967Utils} from "@openzeppelin/contracts/proxy/ERC1967/ERC1967Utils.sol";
import {StateProof} from "./StateProof.sol";

/// @notice Opens approved historical contracts under an authenticated Ethereum-compatible state root.
library DeploymentProof {
    /// @dev Approved account address and runtime code hash.
    struct Deployment {
        address account;
        bytes32 codeHash;
    }

    /// @dev Approved ERC-1967 proxy and implementation deployment pair.
    struct Proxy {
        Deployment proxy;
        Deployment implementation;
    }

    /// @dev Openings for the proxy account, implementation slot and implementation account at one state root.
    struct ProxyProof {
        bytes[] proxyAccount;
        bytes[] implementationSlot;
        bytes[] implementationAccount;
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

    /// @dev Check both code hashes and the proxy's historical ERC-1967 implementation slot.
    /// @param route Approved proxy and implementation pair.
    /// @param stateRoot Authenticated execution state root.
    /// @param proof Openings of both accounts and the implementation slot.
    /// @return root Proven proxy storage root.
    function proxyStorageRoot(Proxy memory route, bytes32 stateRoot, ProxyProof calldata proof)
        internal
        pure
        returns (bytes32 root)
    {
        root = storageRoot(route.proxy, stateRoot, proof.proxyAccount);
        (, uint256 implementation) =
            StateProof.storageSlot(root, ERC1967Utils.IMPLEMENTATION_SLOT, proof.implementationSlot);
        require(implementation == uint160(route.implementation.account), StateProof.InvalidProof());
        storageRoot(route.implementation, stateRoot, proof.implementationAccount);
    }
}

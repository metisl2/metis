// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {AcceptedRecord, acceptedID} from "../../l1/SettlementRange.sol";
import {DeploymentProof} from "./DeploymentProof.sol";
import {StateOpenings} from "../bridge/Bridge.sol";
import {StateProof} from "./StateProof.sol";

/// @notice Historical L1Settlement layout used for bootstrap under an applied L1Origin.
library AcceptedStorage {
    // Historical openings use identity and record storage only. The schedule and proof routes may grow.
    uint256 internal constant NETWORK_SLOT = 5;
    uint256 internal constant INSTANCE_SLOT = 6;
    uint256 internal constant ACCEPTED_RECORDS_SLOT = 12;

    /// @dev Settlement proxy bound to its network and instance. Each record carries its own proof configuration.
    struct Route {
        DeploymentProof.Deployment deployment;
        bytes32 network;
        bytes32 instance;
    }

    /// @dev Verify an Accepted record under an authenticated Ethereum execution state root.
    /// @param stateRoot Authenticated Ethereum execution state root.
    /// @param route Approved historical settlement deployment and identity.
    /// @param record Claimed Accepted record at its recorded consensus height.
    /// @param id Expected Accepted ID.
    /// @param proof Historical deployment, configuration and Accepted record openings.
    // Every storage opening must match the accepted record.
    function verify(
        bytes32 stateRoot,
        Route memory route,
        AcceptedRecord calldata record,
        bytes32 id,
        StateOpenings calldata proof
    ) internal pure {
        bytes32 storageRoot = DeploymentProof.storageRoot(route.deployment, stateRoot, proof.account);
        require(proof.values.length == 14 && proof.values[0].length != 0, StateProof.InvalidProof());
        uint64 height = record.postAnchor.consensusHeight;
        require(height != 0 && acceptedID(route.network, route.instance, record) == id, StateProof.InvalidProof());
        bytes32[12] memory words = abi.decode(abi.encode(record), (bytes32[12]));
        uint256 base = uint256(keccak256(abi.encode(height, ACCEPTED_RECORDS_SLOT)));
        (, uint256 network) = StateProof.storageSlot(storageRoot, bytes32(NETWORK_SLOT), proof.values[0]);
        require(bytes32(network) == route.network, StateProof.InvalidProof());
        bytes memory first = proof.values[0][0];
        (, uint256 instance) = StateProof.storageTail(storageRoot, bytes32(INSTANCE_SLOT), first, proof.values[1]);
        require(bytes32(instance) == route.instance, StateProof.InvalidProof());
        for (uint256 i; i < words.length; ++i) {
            bytes32 slot;
            unchecked {
                slot = bytes32(base + i);
            }
            (, uint256 value) = StateProof.storageTail(storageRoot, slot, first, proof.values[i + 2]);
            // forge-lint: disable-next-line(require-revert-in-loop)
            require(bytes32(value) == words[i], StateProof.InvalidProof());
        }
    }
}

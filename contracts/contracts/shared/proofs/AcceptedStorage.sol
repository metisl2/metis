// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {AcceptedRecord, acceptedID} from "../../l1/SettlementRange.sol";
import {HistoricalDeployment} from "./HistoricalDeployment.sol";
import {StateProof} from "./StateProof.sol";

/// @notice Historical L1Settlement layout used for bootstrap under an applied L1Origin.
library AcceptedStorage {
    // The genesis source-profile schedule uses slot 8 with out-of-line elements.
    uint256 internal constant NETWORK_SLOT = 5;
    uint256 internal constant INSTANCE_SLOT = 6;
    uint256 internal constant PROFILE_SLOT = 7;
    uint256 internal constant ACCEPTED_RECORDS_SLOT = 12;

    /// @dev Approved historical settlement proxy and implementation, bound to network, instance and profile.
    struct Route {
        HistoricalDeployment.Proxy deployment;
        bytes32 network;
        bytes32 instance;
        bytes32 profile;
    }

    /// @dev Settlement deployment proof and ordered storage openings for configuration and Accepted record fields.
    struct Proof {
        HistoricalDeployment.ProxyProof deployment;
        bytes[][3] config;
        bytes[][12] record;
    }

    /// @dev Verify an Accepted record under an authenticated Ethereum execution state root.
    /// @param stateRoot Authenticated Ethereum execution state root.
    /// @param route Approved historical settlement deployment and identity.
    /// @param record Claimed Accepted record at its recorded consensus height.
    /// @param id Expected Accepted ID.
    /// @param proof Historical deployment, configuration and Accepted record openings.
    function verify(
        bytes32 stateRoot,
        Route memory route,
        AcceptedRecord calldata record,
        bytes32 id,
        Proof calldata proof
    ) internal pure {
        bytes32 storageRoot = HistoricalDeployment.proxyStorageRoot(route.deployment, stateRoot, proof.deployment);
        requireWord(storageRoot, bytes32(NETWORK_SLOT), route.network, proof.config[0]);
        requireWord(storageRoot, bytes32(INSTANCE_SLOT), route.instance, proof.config[1]);
        requireWord(storageRoot, bytes32(PROFILE_SLOT), route.profile, proof.config[2]);
        uint64 height = record.postAnchor.consensusHeight;
        require(
            height != 0 && record.settlementProfileID == route.profile
                && acceptedID(route.network, route.instance, record) == id,
            StateProof.InvalidProof()
        );
        bytes32[12] memory words = abi.decode(abi.encode(record), (bytes32[12]));
        uint256 base = uint256(keccak256(abi.encode(height, ACCEPTED_RECORDS_SLOT)));
        for (uint256 i; i < words.length; ++i) {
            requireWord(storageRoot, bytes32(base + i), words[i], proof.record[i]);
        }
    }

    /// @dev Require a proven storage word to equal the expected value, interpreting proven absence as zero.
    // Every proven storage word must match the accepted record.
    // forge-lint: disable-next-item(require-revert-in-loop)
    function requireWord(bytes32 storageRoot, bytes32 slot, bytes32 expected, bytes[] calldata proof) private pure {
        (, uint256 word) = StateProof.storageSlot(storageRoot, slot, proof);
        require(bytes32(word) == expected, StateProof.InvalidProof());
    }
}

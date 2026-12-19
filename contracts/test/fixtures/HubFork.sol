// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {L2RequestHub} from "../../contracts/l2/requests/L2RequestHub.sol";
import {L2DepositEscrow} from "../../contracts/l2/requests/L2DepositEscrow.sol";
import {L2_DEPOSIT_ESCROW} from "../../contracts/l2/system/SystemAddresses.sol";

/// @dev A code-only replacement. Read the inherited liability without a migration.
contract EscrowFork is L2DepositEscrow {
    function backedLiability() external view returns (uint256) {
        require(address(this).balance >= escrowLiability, EscrowUnderfunded(address(this).balance, escrowLiability));
        return escrowLiability;
    }
}

/// @dev Test runtimes for the same predeploy. No constructor runs at activation.
contract HubForkV2 is L2RequestHub {
    error InvalidMigration();

    uint256 public firstNewSequence;

    constructor() L2RequestHub(address(1), bytes32(uint256(1)), 0) {}

    function migrateV2() external onlySystem {
        require(firstNewSequence == 0, InvalidMigration());
        firstNewSequence = uint256(allocated) + 1;
    }
}

contract HubForkV3 is HubForkV2 {
    bytes32 public inheritedQueue;

    function migrateV3() external onlySystem {
        require(firstNewSequence != 0 && inheritedQueue == bytes32(0), InvalidMigration());
        inheritedQueue = keccak256(
            abi.encode(instance, exported, firstNewSequence, EscrowFork(L2_DEPOSIT_ESCROW).backedLiability())
        );
    }
}

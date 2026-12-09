// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {BLOB_ROOT} from "./BlobCoverage.sol";
import {HistoryRegistry} from "./HistoryRegistry.sol";

/// @dev Identifies the exact external program and verifier configuration approved for production.
struct SettlementProgram {
    bytes32 aggregationProgramID;
    bytes32 childProgramsCommitment;
    bytes32 verificationKeyCommitment;
    bytes32 backendJournalSchema;
}

error InvalidSettlementProgram();

/// @dev Commit the production proof artifacts independently of the adapter's deployment address.
function settlementProgramCommitment(SettlementProgram memory program) pure returns (bytes32) {
    if (
        program.aggregationProgramID == 0 || program.childProgramsCommitment == 0
            || program.verificationKeyCommitment == 0 || program.backendJournalSchema == 0
    ) revert InvalidSettlementProgram();
    return keccak256(abi.encode(keccak256("METIS_SETTLEMENT_PROGRAM_V1"), program));
}

/// @dev Bind a production profile to the actual L1 history route and the ordered Metis STF schedule.
function productionSettlementProfile(
    bytes32 network,
    bytes32 sourceSchedule,
    uint32 codec,
    HistoryRegistry history,
    bytes32 program
) view returns (bytes32) {
    return keccak256(
        abi.encode(
            keccak256("METIS_SETTLEMENT_PROFILE_CONFIG_V1"),
            network,
            sourceSchedule,
            codec,
            keccak256("METIS_KZG_BINDING_V1"),
            BLOB_ROOT,
            address(history),
            history.network(),
            history.instance(),
            history.historyProfile(),
            history.gloasEpoch(),
            history.slotsPerEpoch(),
            program,
            keccak256("METIS_SETTLEMENT_PUBLIC_VALUES_V1")
        )
    );
}

/// @dev Identify a fresh Settlement proxy on its Ethereum chain. Existing proxies retain their stored IDs.
function settlementInstanceID(uint256 chainID, bytes32 genesis, address proxy) pure returns (bytes32) {
    return keccak256(abi.encode(keccak256("METIS_SETTLEMENT_INSTANCE_V1"), chainID, genesis, proxy));
}

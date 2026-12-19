// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {BLOB_ROOT} from "./BlobCoverage.sol";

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

/// @dev Eight static ABI words (256 bytes). The approved program depends on protocol and history
/// versions. Network, instance, activation prefix and checkpoint are independent public inputs.
function productionProofConfigHash(uint32 protocolVersion, uint32 codec, uint32 historyVersion, bytes32 program)
    pure
    returns (bytes32)
{
    return keccak256(
        abi.encode(
            keccak256("METIS_SETTLEMENT_PROFILE_CONFIG_V1"),
            protocolVersion,
            codec,
            keccak256("METIS_DA_BLOB_KZG_V1"),
            BLOB_ROOT,
            historyVersion,
            program,
            keccak256("METIS_SETTLEMENT_PUBLIC_VALUES_V2")
        )
    );
}

/// @dev Identify a fresh Settlement proxy on its Ethereum chain. Existing proxies retain their stored IDs.
function settlementInstanceID(uint256 chainID, bytes32 genesis, address proxy) pure returns (bytes32) {
    return keccak256(abi.encode(keccak256("METIS_SETTLEMENT_INSTANCE_V1"), chainID, genesis, proxy));
}

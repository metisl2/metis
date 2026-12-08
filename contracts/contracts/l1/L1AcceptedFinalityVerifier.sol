// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {L1Settlement} from "./L1Settlement.sol";
import {IProofVerifier, IProfiledProofVerifier, verifyProof} from "./IProofVerifier.sol";

/// @notice Records proof that a particular Metis Accepted record was included in finalized Ethereum state.
contract L1AcceptedFinalityVerifier {
    /// @notice Settlement deployment whose Accepted records can be authenticated.
    L1Settlement public immutable settlement;
    /// @notice Proof verifier for the Accepted finality statement.
    IProofVerifier public immutable verifier;
    /// @notice Whether a proof has authenticated this Accepted ID.
    mapping(bytes32 => bool) public isAcceptedFinalized;
    /// @notice Emitted when an Accepted ID is first authenticated against a registered checkpoint.
    /// @param acceptedID Authenticated Accepted record ID.
    /// @param checkpoint Registered Ethereum checkpoint used by the proof.
    event AcceptedFinalized(bytes32 indexed acceptedID, bytes32 indexed checkpoint);
    /// @notice The deployment binding, checkpoint or Accepted finality proof is invalid.
    error InvalidEvidence();

    /// @notice Bind the settlement deployment and its separate finality verifier.
    /// @param settlement_ Ethereum settlement contract.
    /// @param verifier_ Verifier distinct from the settlement range verifier.
    constructor(L1Settlement settlement_, IProofVerifier verifier_) {
        if (
            address(settlement_).code.length == 0 || address(verifier_).code.length == 0
                || address(verifier_) == address(settlement_.rangeVerifier())
        ) revert InvalidEvidence();
        if (
            settlement_.settlementProgram() != 0
                && IProfiledProofVerifier(address(verifier_)).profileID() != settlement_.settlementProfile()
        ) revert InvalidEvidence();
        settlement = settlement_;
        verifier = verifier_;
    }

    /// @notice Register finalized evidence for an Accepted ID. Anyone can submit the proof.
    /// @dev An already authenticated ID returns immediately. The proof binds the concrete settlement deployment and
    ///      registered history checkpoint.
    /// @param acceptedID Accepted record identifier bound into the proof.
    /// @param checkpoint Registered Ethereum finality checkpoint ID.
    /// @param proof Proof of the Accepted record under that checkpoint.
    function authenticateAcceptedFinality(bytes32 acceptedID, bytes32 checkpoint, bytes calldata proof) external {
        if (isAcceptedFinalized[acceptedID]) return;
        if (acceptedID == 0 || !settlement.historyRegistry().registered(checkpoint)) revert InvalidEvidence();
        bytes memory values = abi.encode(
            settlement.network(),
            address(settlement),
            settlement.settlementInstance(),
            settlement.settlementProfile(),
            checkpoint,
            acceptedID
        );
        if (!verifyProof(verifier, values, proof)) revert InvalidEvidence();
        isAcceptedFinalized[acceptedID] = true;
        emit AcceptedFinalized(acceptedID, checkpoint);
    }
}

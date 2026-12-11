// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {L2RequestHub} from "../l2/requests/L2RequestHub.sol";

import {Request} from "../l2/requests/Request.sol";

/// @dev Predecessor runtime for the independent hard-fork history.
contract HubInitial is L2RequestHub {
    /// @notice Deploy the initial development Hub release.
    /// @param admin Initial Hub owner.
    /// @param network Network instance bound into requests.
    /// @param initialKeyRevealDAFee Initial fixed KeyReveal DA fee in Wei.
    constructor(address admin, bytes32 network, uint256 initialKeyRevealDAFee)
        L2RequestHub(admin, network, initialKeyRevealDAFee)
    {
        layoutID = keccak256("METIS_HUB_LAYOUT_BYTES_QUEUE");
    }

    /// @notice Return the schema identifier used by the initial release.
    /// @return Initial request schema identifier.
    function requestSchema() public pure override returns (bytes32) {
        return "METIS_REQUEST_INITIAL";
    }

    // The initial schema encodes the tuple fields as top-level ABI arguments.
    /// @dev Encode the initial schema as top-level ABI arguments.
    function encodeRequest(Request memory r) internal pure override returns (bytes memory) {
        return abi.encode(
            r.schema,
            r.instance,
            r.sequence,
            r.kind,
            r.entity,
            r.applicant,
            r.recipient,
            r.gweiAmount,
            r.enqueuedHeight,
            r.values,
            r.beneficiary,
            r.keyID
        );
    }

    /// @notice Return the initial Hub release number.
    /// @return Release zero.
    function release() public pure virtual override returns (uint256) {
        return 0;
    }
}

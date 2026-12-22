// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {RequestQueue} from "./RequestQueue.sol";
import {RequestFunding} from "./RequestFunding.sol";
import {GovernanceRequests} from "./GovernanceRequests.sol";
import {SequencerRequests} from "./SequencerRequests.sol";

/// @notice Queues execution-layer requests for ordered processing by consensus.
/// @dev The returned sequence and RequestQueued confirm admission. Consensus decides the outcome after export.
///      All requests share one FIFO. The final eight positions are reserved for governance.
contract L2RequestHub is SequencerRequests, GovernanceRequests {
    constructor(address admin, bytes32 network, uint256 initialKeyRevealDAFee)
        RequestQueue(admin, network)
        RequestFunding(initialKeyRevealDAFee)
    {}
}

// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

/// @dev Both Dispatchers put messageStatus first. Refund proofs open this mapping on the destination.
function messageStatusSlot(bytes32 messageID) pure returns (bytes32) {
    return keccak256(abi.encode(messageID, uint256(0)));
}

/// @notice Per-message state shared by both destination Dispatchers.
/// @dev Must precede every other base with persistent storage. Status values are part of the proof format.
abstract contract MessageState {
    enum Status {
        None,
        Succeeded,
        Failed,
        Disabled
    }

    /// @notice Destination status. Disabled messages are still unconsumed.
    mapping(bytes32 messageID => Status) public messageStatus;

    /// @notice The message has already reached an irreversible state.
    error MessageAlreadyTerminal();

    /// @notice The owner changed the restriction on ordinary delivery of one message.
    event MessageDisabled(bytes32 indexed messageID, bool disabled);

    /// @notice A delivery or asset retirement recorded the first permanent result.
    event MessageExecuted(bytes32 indexed messageID, Status status);

    /// @dev Disabled is reversible and does not prevent a proven retirement from creating a refund.
    function isTerminal(Status status) internal pure returns (bool) {
        return status == Status.Succeeded || status == Status.Failed;
    }

    function _setMessageDisabled(bytes32 id, bool disabled) internal {
        Status current = messageStatus[id];
        require(!isTerminal(current), MessageAlreadyTerminal());
        Status next = disabled ? Status.Disabled : Status.None;
        if (current == next) return;
        messageStatus[id] = next;
        emit MessageDisabled(id, disabled);
    }

    /// @dev Delivery checks eligibility before entering the guarded operation and commits after it succeeds.
    function _finishMessage(bytes32 id, Status result) internal {
        messageStatus[id] = result;
        // The shared guard covers the target call and its result.
        // forge-lint: disable-next-line(reentrancy-events)
        emit MessageExecuted(id, result);
    }
}

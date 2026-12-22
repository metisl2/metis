// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {SafeCast} from "@openzeppelin/contracts/utils/math/SafeCast.sol";
import {BusinessOwner} from "../../shared/access/BusinessOwner.sol";
import {SystemAccess} from "../system/SystemAccess.sol";
import {Request, RequestKind} from "./Request.sol";

/// @dev One sequence space for all submissions, including governance.
abstract contract RequestQueue is SystemAccess, BusinessOwner {
    error InvalidCalldata();
    error RequestQueueFull();

    /// @notice Identifies a submission. Consensus determines its outcome after export.
    event RequestQueued(uint64 indexed sequence, address indexed applicant, RequestKind indexed kind);

    uint256 public constant BATCH_SIZE = 16;
    uint64 public constant QUEUE_CAPACITY = 128;
    uint64 public constant GOVERNANCE_RESERVE = 8;
    uint64 internal constant ORDINARY_LIMIT = QUEUE_CAPACITY - GOVERNANCE_RESERVE;

    bytes32 public instance;
    /// @notice Last sequence exported to consensus. Occupied sequences are (exported, allocated].
    uint64 public exported;
    uint64 public allocated;
    mapping(uint64 sequence => bytes) private queue;

    constructor(address admin, bytes32 network) BusinessOwner(admin) {
        instance = network;
    }

    /// @dev Capture the direct caller and the original schema's execution time exactly once.
    function enqueue(Request memory r, uint64 limit) internal returns (uint64 sequence) {
        require(allocated - exported < limit, RequestQueueFull());
        sequence = ++allocated;
        r.sequence = sequence;
        r.instance = instance;
        r.applicant = msg.sender;
        r.enqueuedExecutionTime = SafeCast.toUint64(block.timestamp);
        // Consensus-only results advance H without advancing block.number.
        r.enqueuedHeight = SafeCast.toUint64(block.slotnum);
        queue[sequence] = abi.encode(r);
        emit RequestQueued(sequence, msg.sender, r.kind);
    }

    /// @notice Export the oldest consecutive prefix with its original admission bytes.
    function dequeue() external onlySystem returns (bytes[] memory prefix) {
        uint256 count = allocated - exported;
        if (count > BATCH_SIZE) count = BATCH_SIZE;
        prefix = new bytes[](count);
        for (uint256 i; i < count; ++i) {
            uint64 sequence = ++exported;
            prefix[i] = queue[sequence];
            delete queue[sequence];
        }
    }
}

// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {StateProof} from "./StateProof.sol";
import {DeploymentProof} from "./DeploymentProof.sol";
import {StateOpening, SendStatus, ResultCode} from "../bridge/Bridge.sol";
import {AcceptedRecord, OutboxCheckpoint} from "../../l1/SettlementRange.sol";

interface IAcceptedRecords {
    function readAcceptedRecord(uint64 height) external view returns (AcceptedRecord memory record, bytes32 id);
    function network() external view returns (bytes32);
}

/// @notice Remote facts are selected by the operation and pinned deployment.
library OutboxStorage {
    function accepted(IAcceptedRecords settlement, uint64 height, bytes32 expected)
        internal
        view
        returns (AcceptedRecord memory record)
    {
        bytes32 id;
        (record, id) = settlement.readAcceptedRecord(height);
        require(height != 0 && record.postAnchor.consensusHeight == height && id == expected, StateProof.InvalidProof());
    }

    function routeSlot(bytes32 source, bytes32 commitment) internal pure returns (bytes32) {
        return keccak256(abi.encode(commitment, keccak256(abi.encode(source, uint256(1)))));
    }

    function genericSlot(bytes32 source) internal pure returns (bytes32) {
        return keccak256(abi.encode(source, uint256(2)));
    }

    function resultSlot(bytes32 id) internal pure returns (bytes32) {
        return keccak256(abi.encode(id, uint256(0)));
    }

    function read(DeploymentProof.Deployment memory deployment, bytes32 state, bytes32 slot, StateOpening calldata p)
        internal
        pure
        returns (uint256 value)
    {
        bytes32 storageRoot = DeploymentProof.storageRoot(deployment, state, p.account);
        (, value) = StateProof.storageSlot(storageRoot, slot, p.value);
    }

    // Decode the low status byte and the next 64 bits after checking padding.
    function closed(uint256 word) internal pure returns (uint64) {
        // forge-lint: disable-next-line(unsafe-typecast)
        require(word >> 72 == 0 && uint8(word) == uint8(SendStatus.Closed), StateProof.InvalidProof());
        // forge-lint: disable-next-line(unsafe-typecast)
        return uint64(word >> 8);
    }

    function checkCancellation(uint256 word, uint64 nonce, SendStatus status, uint64 cutoff) internal pure {
        if (word == uint8(ResultCode.CancelledByRecipient)) return;
        require(
            status == SendStatus.Closed && nonce < cutoff
                && word == ((uint256(cutoff) << 8) | uint8(ResultCode.CancelledByRetirement)),
            StateProof.InvalidProof()
        );
    }

    struct Claim {
        bytes32 source;
        uint64 capacity;
        uint64 count;
        bytes32 root;
    }

    // Extract the two 64-bit counters and reject nonzero high bits.
    function verify(bytes32 storageRoot, Claim memory c, bytes[] memory header, bytes[] memory tail)
        internal
        pure
        returns (uint64 g)
    {
        bytes32 t = keccak256(abi.encode(c.source, uint256(0)));
        (, uint256 packed) = StateProof.storageSlot(storageRoot, t, header);
        // forge-lint: disable-next-line(unsafe-typecast)
        g = uint64(packed >> 64);
        // forge-lint: disable-next-item(unsafe-typecast)
        require(
            packed >> 128 == 0 && uint64(packed) == c.capacity && c.capacity != 0 && c.count != 0
                && (g == c.count || (g > c.count && c.count % c.capacity == 0)),
            StateProof.InvalidProof()
        );
        bytes32 slot;
        unchecked {
            slot = keccak256(abi.encode((c.count - 1) / c.capacity, uint256(t) + 1));
        }
        (, uint256 value) = StateProof.storageTail(storageRoot, slot, header[0], tail);
        require(bytes32(value) == c.root, StateProof.InvalidProof());
    }

    function verifyApplied(
        DeploymentProof.Deployment memory hub,
        bytes32 state,
        bytes32 origin,
        Claim memory c,
        bytes calldata raw
    ) internal pure {
        (bytes32 supplied, bytes[] memory account, bytes[] memory header, bytes[] memory tail) =
            abi.decode(raw, (bytes32, bytes[], bytes[], bytes[]));
        require(
            origin == supplied && keccak256(raw) == keccak256(abi.encode(origin, account, header, tail)),
            StateProof.InvalidProof()
        );
        verify(DeploymentProof.storageRoot(hub, state, account), c, header, tail);
    }

    function verifyAccepted(
        IAcceptedRecords settlement,
        DeploymentProof.Deployment memory outbox,
        Claim memory c,
        bytes calldata raw
    ) internal view {
        (uint64 height, bytes32 id) = abi.decode(raw, (uint64, bytes32));
        AcceptedRecord memory record = accepted(settlement, height, id);
        OutboxCheckpoint memory cp = record.postAnchor.outbox;
        require(cp.present && cp.identity == c.source && cp.count >= c.count && c.count != 0, StateProof.InvalidProof());
        if (cp.count == c.count) {
            require(raw.length == 64 && cp.root == c.root, StateProof.InvalidProof());
            return;
        }
        (,, bytes[] memory account, bytes[] memory header, bytes[] memory tail) =
            abi.decode(raw, (uint64, bytes32, bytes[], bytes[], bytes[]));
        require(keccak256(raw) == keccak256(abi.encode(height, id, account, header, tail)), StateProof.InvalidProof());
        bytes32 storageRoot = DeploymentProof.storageRoot(outbox, record.postAnchor.executionStateRoot, account);
        require(verify(storageRoot, c, header, tail) == cp.count, StateProof.InvalidProof());
    }
}

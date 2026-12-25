// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Hashes} from "@openzeppelin/contracts/utils/cryptography/Hashes.sol";
import {IOutbox} from "../bridge/Bridge.sol";

/// @notice Ordered actual-length tree. Only set bits of the local count own live peaks.
library EpochIMT {
    uint64 internal constant DEPTH = 32;
    uint64 internal constant MAX_CAPACITY = uint64(1) << DEPTH;
    error InvalidEpoch();
    error InvalidRange();

    struct Tree {
        uint64 capacity;
        uint64 globalCount;
        mapping(uint64 => bytes32) roots;
        bytes32[32] frontier;
    }

    function initialize(Tree storage tree, uint64 capacity) internal {
        require(tree.capacity == 0 && capacity != 0 && capacity <= MAX_CAPACITY, InvalidEpoch());
        tree.capacity = capacity;
    }

    function root(Tree storage tree) internal view returns (bytes32) {
        uint64 g = tree.globalCount;
        return g == 0 ? bytes32(0) : tree.roots[(g - 1) / tree.capacity];
    }

    function sealedRoot(Tree storage tree, uint64 epoch) internal view returns (bytes32) {
        uint64 g = tree.globalCount;
        if (g == 0 || epoch >= (g - 1) / tree.capacity) return 0;
        return tree.roots[epoch];
    }

    function append(Tree storage tree, bytes32 node) internal {
        uint64 g = tree.globalCount;
        uint64 k = tree.capacity;
        require(k != 0 && g < type(uint64).max, InvalidEpoch());
        uint64 epoch = g / k;
        uint64 n = g % k;
        if (n == 0 && g != 0) emit IOutbox.EpochSealed(epoch - 1, tree.roots[epoch - 1]);
        uint64 bits = n;
        uint256 level = 0;
        while (bits & 1 != 0) {
            node = Hashes.efficientKeccak256(tree.frontier[level], node);
            bits >>= 1;
            ++level;
        }
        if (n + 1 < k) tree.frontier[level] = node;
        while (bits != 0) {
            if (bits & 1 != 0) node = Hashes.efficientKeccak256(tree.frontier[level], node);
            bits >>= 1;
            ++level;
        }
        tree.roots[epoch] = node;
        tree.globalCount = g + 1;
    }

    /// @dev Compute a range root in place, consuming siblings left then right on each level.
    // Missing or surplus siblings invalidate the entire range proof.
    function rangeRoot(uint64 n, uint64 start, bytes32[] memory leaves, bytes32[] calldata aux)
        internal
        pure
        returns (bytes32)
    {
        uint256 width = leaves.length;
        // forge-lint: disable-next-item(require-revert-in-loop)
        require(
            n <= MAX_CAPACITY && start < n && width != 0 && width <= n - start && aux.length <= 2 * DEPTH,
            InvalidRange()
        );
        uint256 used = 0;
        // forge-lint: disable-next-item(require-revert-in-loop)
        while (n > 1) {
            uint256 src = 0;
            uint256 dst = 0;
            if (start & 1 != 0) {
                require(used < aux.length, InvalidRange());
                leaves[dst++] = Hashes.efficientKeccak256(aux[used++], leaves[src++]);
            }
            while (src + 1 < width) {
                leaves[dst++] = Hashes.efficientKeccak256(leaves[src], leaves[src + 1]);
                src += 2;
            }
            if (src < width) {
                if (start + width == n) {
                    leaves[dst++] = leaves[src];
                } else {
                    require(used < aux.length, InvalidRange());
                    leaves[dst++] = Hashes.efficientKeccak256(leaves[src], aux[used++]);
                }
            }
            start >>= 1;
            n = (n + 1) >> 1;
            width = dst;
        }
        // forge-lint: disable-next-line(require-revert-in-loop)
        require(used == aux.length && width == 1, InvalidRange());
        return leaves[0];
    }
}

// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {RLP} from "@openzeppelin/contracts/utils/RLP.sol";
import {Test} from "forge-std/Test.sol";
import {Hashes} from "@openzeppelin/contracts/utils/cryptography/Hashes.sol";
import {EpochIMT} from "../contracts/shared/proofs/EpochIMT.sol";
import {StateProof} from "../contracts/shared/proofs/StateProof.sol";
import {GasEnvelope} from "../contracts/shared/GasEnvelope.sol";

/// @dev Exposes internal proof, epoch tree and gas-envelope operations to the tests.
contract ProofHarness {
    using EpochIMT for EpochIMT.Tree;
    EpochIMT.Tree internal tree;

    /// @dev Open an account or its absence under the supplied root.
    function account(bytes32 root, address who, bytes[] calldata nodes)
        external
        pure
        returns (bool, StateProof.Account memory)
    {
        return StateProof.account(root, who, nodes);
    }

    /// @dev Open a storage word or its absence under the supplied root.
    function storageSlot(bytes32 root, bytes32 slot, bytes[] calldata nodes) external pure returns (bool, uint256) {
        return StateProof.storageSlot(root, slot, nodes);
    }

    /// @dev Verify an individual position in an epoch root.
    function leaf(bytes32 root, uint64 count, uint64 index, bytes32 value, bytes32[] calldata siblings) external pure {
        bytes32[] memory row = new bytes32[](1);
        row[0] = value;
        require(EpochIMT.rangeRoot(count, index, row, siblings) == root, EpochIMT.InvalidRange());
    }

    /// @dev Verify consecutive positions using the supplied boundary hashes.
    function range(bytes32 root, uint64 count, uint64 start, bytes32[] calldata leaves, bytes32[] calldata aux)
        external
        pure
    {
        require(EpochIMT.rangeRoot(count, start, leaves, aux) == root, EpochIMT.InvalidRange());
    }

    /// @dev Initialize the fixture tree for the selected capacity.
    function init(uint64 capacity) external {
        tree.initialize(capacity);
    }

    /// @dev Append a leaf and expose the resulting current root.
    function append(bytes32 leafHash) external returns (bytes32) {
        tree.append(leafHash);
        return tree.root();
    }

    /// @dev Expose the current root and cumulative leaf count.
    function checkpoint() external view returns (bytes32, uint64) {
        return (tree.root(), tree.globalCount);
    }

    /// @dev Read a prior epoch's sealed root.
    function sealedRoot(uint64 epoch) external view returns (bytes32) {
        return tree.sealedRoot(epoch);
    }

    /// @dev Run a zero-value target call with the fixture's gas budget and reserve.
    function exact(address target, bytes calldata input, uint64 gasLimit, uint64 reserve) external returns (bool) {
        return GasEnvelope.callExact(target, input, gasLimit, reserve);
    }
}

// The frontier for 2^32 - 1 identical zero leaves can be constructed without
// issuing billions of transactions. Every occupied subtree is a zero subtree.
/// @dev Seeds the full-depth tree just before its final possible leaf in an epoch.
contract FullEpochBoundary is ProofHarness {
    /// @dev Populate the frontier and count for the final leaf at depth 32.
    function prepare() external {
        EpochIMT.initialize(tree, uint64(1) << 32);
        tree.globalCount = (uint64(1) << 32) - 1;
        bytes32 node;
        for (uint256 level; level < 32; ++level) {
            tree.frontier[level] = node;
            node = Hashes.efficientKeccak256(node, node);
        }
    }
}

/// @dev Checks ordered tree openings, rollover, historical trie proofs and exact-gas call behavior.
contract ProofFeasibilityTest is Test {
    ProofHarness private harness = new ProofHarness();

    function testOrderedTreeAndRollover() external {
        harness.init(300);
        (bytes32 empty,) = harness.checkpoint();
        assertEq(empty, hex"0000000000000000000000000000000000000000000000000000000000000000");
        bytes32 root;
        for (uint256 n = 1; n <= 300; ++n) {
            root = harness.append(bytes32(n));
            if (n == 255) assertEq(root, hex"01cb7ef13c26313882dadece31e9b5f074a40f965fb2f2a05eb826851b9caae0");
            if (n == 256) assertEq(root, hex"82ccd71e240adc7c42a07bc902154cae179b52889190ecf926f86ad4ae6255fe");
            if (n == 257) assertEq(root, hex"73dd9d0e1de1524b1f28a8ffc4ca9cb58768b18fe9f455f061b5151a61799e13");
        }
        assertEq(root, hex"0c1418965e898a1a58acfb7c8aacbb526f9810b113e2afefa2374e085491c8ab");
        assertEq(harness.sealedRoot(0), bytes32(0));
        assertEq(
            harness.append(bytes32(uint256(1))), hex"0000000000000000000000000000000000000000000000000000000000000001"
        );
        assertEq(harness.sealedRoot(0), root);
    }

    function testFullDepthAndUnitEpochs() external {
        FullEpochBoundary boundary = new FullEpochBoundary();
        boundary.prepare();
        bytes32 zeroRoot = hex"27ae5ba08d7291c96c8cbddcc148bf48a6d68c7974b94356f53754ef6171d757";
        assertEq(boundary.append(0), zeroRoot);
        assertEq(boundary.sealedRoot(0), bytes32(0));
        bytes32 first = boundary.append(bytes32(uint256(1)));
        assertEq(boundary.sealedRoot(0), zeroRoot);
        harness.init(1);
        assertEq(harness.append(bytes32(uint256(1))), first);
        harness.append(bytes32(uint256(2)));
        assertEq(harness.sealedRoot(0), first);
    }

    function testCountOverflowAndLargeRange() external {
        harness.init(1);
        vm.store(address(harness), 0, bytes32((uint256(type(uint64).max) << 64) | 1));
        vm.expectRevert(EpochIMT.InvalidEpoch.selector);
        harness.append(bytes32(uint256(1)));
        string memory json = vm.readFile("../spec/testvectors/bridge/ranges.json");
        bytes32[] memory aux = vm.parseJsonBytes32Array(json, ".cases[81].aux");
        assertEq(aux.length, 62);
        bytes32[] memory leaves = new bytes32[](2);
        leaves[0] = leaves[1] = bytes32(uint256(1));
        harness.range(vm.parseJsonBytes32(json, ".cases[81].root"), uint64(1) << 32, (uint64(1) << 31) - 1, leaves, aux);
    }

    function testLastLeafOfFullEpoch() external {
        // A complete epoch of zero leaves except for a final uint256(1).
        bytes32 root = hex"2b9039372c4045ca0acb192c060723178377cb83a6f07d845c612f6423773cab";
        uint64 count = uint64(1) << 32;
        bytes32 value = bytes32(uint256(1));
        bytes32[] memory siblings = new bytes32[](32);
        for (uint256 i = 1; i < 32; ++i) {
            siblings[i] = Hashes.efficientKeccak256(siblings[i - 1], siblings[i - 1]);
        }
        bytes32[] memory leaves = new bytes32[](1);
        leaves[0] = value;
        harness.range(root, count, count - 1, leaves, siblings);
        harness.leaf(root, count, count - 1, value, siblings);
        vm.expectRevert(EpochIMT.InvalidRange.selector);
        harness.leaf(root, count, count - 2, value, siblings);
        vm.expectRevert(EpochIMT.InvalidRange.selector);
        harness.leaf(root, count - 1, count - 1, value, siblings);
        vm.expectRevert(EpochIMT.InvalidRange.selector);
        harness.leaf(root, count + 1, count - 1, value, siblings);
        vm.expectRevert(EpochIMT.InvalidRange.selector);
        harness.leaf(root, count, count - 1, value, new bytes32[](31));
        vm.expectRevert(EpochIMT.InvalidRange.selector);
        harness.leaf(root, count, count - 1, value, new bytes32[](33));
    }

    function testRangeConsumesBoundaryNodesInOrder() external {
        harness.init(7);
        bytes32 root;
        for (uint256 i = 1; i <= 5; ++i) root = harness.append(bytes32(i));
        bytes32[] memory leaves = new bytes32[](3);
        for (uint256 i; i < 3; ++i) leaves[i] = bytes32(i + 2);
        // Leaf five promotes twice before joining the four-leaf left subtree.
        bytes32[] memory aux = new bytes32[](2);
        aux[0] = bytes32(uint256(1));
        aux[1] = bytes32(uint256(5));

        harness.range(root, 5, 1, leaves, aux);
        (aux[0], aux[1]) = (aux[1], aux[0]);
        vm.expectRevert(EpochIMT.InvalidRange.selector);
        harness.range(root, 5, 1, leaves, aux);
        vm.expectRevert(EpochIMT.InvalidRange.selector);
        harness.range(root, 5, 3, leaves, aux);
    }

    function testExactDelegatedGasAndOuterFailure() external {
        address delegate = makeAddr("implementation");
        address authority = makeAddr("delegation");
        vm.etch(delegate, hex"5a5f5500"); // Record the first GAS opcode.
        vm.etch(authority, abi.encodePacked(hex"ef0100", delegate));
        vm.cool(authority);
        vm.cool(delegate);
        uint64 budget = 120000;
        assertTrue(harness.exact(authority, "", budget, 3000));
        assertEq(uint256(vm.load(authority, 0)), budget - 2);
        assertTrue(harness.exact(authority, "", budget + 1, 3000));
        assertEq(uint256(vm.load(authority, 0)), budget - 1);
        // This outer budget can cover one cold lookup plus EIP-150, but not two.
        vm.cool(authority);
        vm.cool(delegate);
        (bool outer, bytes memory data) =
            address(harness).call{gas: budget + 7000}(abi.encodeCall(harness.exact, (authority, "", budget, 1000)));
        assertFalse(outer);
        assertEq(bytes4(data), GasEnvelope.InsufficientCallGas.selector);
        assertEq(uint256(vm.load(authority, 0)), budget - 1);
        vm.etch(delegate, hex"5f5ffd");
        assertFalse(harness.exact(authority, "", budget, 3000));
        vm.etch(delegate, hex"5f5f5260205ff3"); // ABI false but successful CALL.
        assertTrue(harness.exact(authority, "", budget, 3000));
    }

    function testTwoLayerGasAndIgnoredReturnData() external {
        address target = makeAddr("target");
        vm.etch(target, hex"5a5f5500");
        uint64 budget = 120000;
        bytes memory action = abi.encodeCall(harness.exact, (target, bytes(""), budget, 3000));
        assertTrue(harness.exact(address(harness), action, 150000, 5000));
        assertEq(uint256(vm.load(target, 0)), budget - 2);
        assertFalse(harness.exact(address(harness), action, 100000, 5000));
        vm.etch(target, hex"fe");
        assertFalse(harness.exact(target, "", budget, 3000));
        vm.etch(target, hex"6101005ff3");
        assertTrue(harness.exact(target, "", budget, 3000));
    }

    function testEmbeddedBranchAndCanonicalPath() external {
        bytes32 slot = bytes32(uint256(4));
        bytes32 key = keccak256(abi.encode(slot));
        bytes[] memory children = new bytes[](17);
        for (uint256 i; i < 17; ++i) children[i] = hex"80";
        uint256 last = uint256(key) & 15;
        children[last] = hex"c22001"; // Empty suffix and included storage value 1.
        children[last ^ 1] = hex"c22002";
        bytes[] memory extension = new bytes[](2);
        extension[0] = RLP.encode(bytes32((uint256(1) << 252) | (uint256(key) >> 4)));
        extension[1] = RLP.encode(children); // Under 32 bytes, nested directly in the extension.
        bytes[] memory proof = new bytes[](1);
        proof[0] = RLP.encode(extension);
        (bool exists, uint256 value) = harness.storageSlot(keccak256(proof[0]), slot, proof);
        assertTrue(exists);
        assertEq(value, 1);
        extension[0] = RLP.encode(bytes(hex"01")); // Invalid low nibble in an even path.
        proof[0] = RLP.encode(extension);
        vm.expectRevert(StateProof.InvalidProof.selector);
        harness.storageSlot(keccak256(proof[0]), slot, proof);
        bytes[] memory empty = new bytes[](0);
        (exists, value) = harness.storageSlot(keccak256(hex"80"), slot, empty);
        assertFalse(exists);
        assertEq(value, 0);
        vm.expectRevert(StateProof.InvalidProof.selector);
        harness.storageSlot(bytes32(uint256(1)), slot, empty);
    }
}

// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {RLP} from "@openzeppelin/contracts/utils/RLP.sol";
import {Memory} from "@openzeppelin/contracts/utils/Memory.sol";

/// @notice Account and storage openings under a caller-authenticated Ethereum MPT root.
library StateProof {
    using RLP for Memory.Slice;
    using Memory for Memory.Slice;

    /// @notice The trie opening, path or leaf value is invalid.
    error InvalidProof();

    bytes32 internal constant EMPTY_TRIE = keccak256(hex"80");
    uint256 private constant KEY_NIBBLES = 64;
    // A secure-trie branch has sixteen child references and no value. Account
    // leaves contain a four-field RLP account; storage leaves contain one word.
    uint256 private constant MAX_NODE_BYTES = 17 * 33 + 3;

    /// @dev Decoded Ethereum account fields, including the committed storage root and code hash.
    struct Account {
        uint64 nonce;
        uint256 balance;
        bytes32 storageRoot;
        bytes32 codeHash;
    }

    /// @dev Verify account inclusion or absence at the secure trie key for an address.
    /// @param root Authenticated execution state root.
    /// @param who Ethereum account address.
    /// @param proof Ordered RLP nodes for the trie opening.
    /// @return exists Whether the account exists.
    /// @return result Decoded account, or the zero-valued struct for proven absence.
    // The nonce bound and both hash lengths are checked before conversion.
    // forge-lint: disable-next-item(unsafe-typecast)
    function account(bytes32 root, address who, bytes[] memory proof)
        internal
        pure
        returns (bool exists, Account memory result)
    {
        bytes memory leaf;
        (exists, leaf) = _open(root, keccak256(abi.encodePacked(who)), proof);
        if (!exists) return (false, result);
        Memory.Slice[] memory fields = RLP.decodeList(leaf);
        require(fields.length == 4, InvalidProof());
        uint256 nonce = _uint(fields[0]);
        require(nonce <= type(uint64).max, InvalidProof());
        result.nonce = uint64(nonce);
        result.balance = _uint(fields[1]);
        bytes memory storageRoot = fields[2].readBytes();
        bytes memory codeHash = fields[3].readBytes();
        require(storageRoot.length == 32 && codeHash.length == 32, InvalidProof());
        result.storageRoot = bytes32(storageRoot);
        result.codeHash = bytes32(codeHash);
    }

    /// @dev Verify and decode the storage word at a raw Solidity slot.
    /// @param storageRoot Authenticated account storage root.
    /// @param rawSlot Storage slot before secure-trie hashing.
    /// @param proof Ordered RLP nodes for the trie opening.
    /// @return exists Whether the slot is present in the trie.
    /// @return value Proven word, or zero for proven absence.
    // Reject malformed nodes and paths anywhere in the opening.
    // The canonical nonzero word is at most 32 bytes.
    // forge-lint: disable-next-item(require-revert-in-loop, unsafe-typecast)
    function storageSlot(bytes32 storageRoot, bytes32 rawSlot, bytes[] memory proof)
        internal
        pure
        returns (bool exists, uint256 value)
    {
        bytes memory leaf;
        (exists, leaf) = _open(storageRoot, keccak256(abi.encode(rawSlot)), proof);
        if (!exists) return (false, 0);
        bytes memory data = RLP.decodeBytes(leaf);
        require(
            data.length > 0 && data.length <= 32 && data[0] != 0 && RLP.encode(data).length == leaf.length,
            InvalidProof()
        );
        value = uint256(bytes32(data)) >> (8 * (32 - data.length));
    }

    /// @dev A later path under this same storage root omits exactly the first node.
    function storageTail(bytes32 root, bytes32 slot, bytes memory first, bytes[] memory tail)
        internal
        pure
        returns (bool, uint256)
    {
        // Reject an overlong sibling path before allocating the reconstructed proof.
        // forge-lint: disable-next-line(require-revert-in-loop)
        require(tail.length <= KEY_NIBBLES, InvalidProof());
        bytes[] memory proof = new bytes[](tail.length + 1);
        proof[0] = first;
        for (uint256 i; i < tail.length; ++i) proof[i + 1] = tail[i];
        return storageSlot(root, slot, proof);
    }

    /// @dev Read an RLP unsigned integer of up to 32 bytes with no leading zero.
    function _uint(Memory.Slice field) private pure returns (uint256) {
        bytes memory data = field.readBytes();
        require(data.length <= 32 && (data.length == 0 || data[0] != 0), InvalidProof());
        return field.readUint256();
    }

    /// @dev Walk the authenticated secure trie and require the opening to end exactly at the inclusion or exclusion
    ///      result.
    // Reject malformed nodes and paths anywhere in the opening.
    // Inspect the first RLP byte and compare the full length-checked 32-byte reference.
    // forge-lint: disable-next-item(require-revert-in-loop, unsafe-typecast)
    function _open(bytes32 root, bytes32 key, bytes[] memory proof) private pure returns (bool, bytes memory) {
        if (proof.length == 0) {
            require(root == EMPTY_TRIE, InvalidProof());
            return (false, "");
        }
        require(
            proof.length <= KEY_NIBBLES + 1 && proof[0].length <= MAX_NODE_BYTES && keccak256(proof[0]) == root,
            InvalidProof()
        );
        bytes memory node = proof[0];
        uint256 next = 1;
        uint256 pos = 0;
        while (true) {
            Memory.Slice[] memory fields = RLP.decodeList(node);
            Memory.Slice child;
            if (fields.length == 17) {
                require(pos < KEY_NIBBLES && fields[16].readBytes().length == 0, InvalidProof());
                child = fields[_nibble(key, pos++)];
            } else {
                require(fields.length == 2, InvalidProof());
                (bool matches, bool leaf, uint256 end) = _compact(fields[0].readBytes(), key, pos);
                if (!matches) {
                    require(next == proof.length, InvalidProof());
                    return (false, "");
                }
                pos = end;
                if (leaf) {
                    require(next == proof.length, InvalidProof());
                    bytes memory value = fields[1].readBytes();
                    require(value.length != 0, InvalidProof());
                    return (true, value);
                }
                child = fields[1];
            }
            if (uint8(bytes1(child.load(0))) >= 0xc0) {
                require(child.length() < 32, InvalidProof());
                node = child.toBytes();
            } else {
                bytes memory ref = child.readBytes();
                if (ref.length == 0) {
                    require(fields.length == 17 && next == proof.length, InvalidProof());
                    return (false, "");
                }
                require(ref.length == 32 && next < proof.length, InvalidProof());
                bytes memory encoded = proof[next++];
                require(
                    encoded.length >= 32 && encoded.length <= MAX_NODE_BYTES && keccak256(encoded) == bytes32(ref),
                    InvalidProof()
                );
                node = encoded;
            }
        }
        revert InvalidProof();
    }

    /// @dev Decode and match a hex-prefix path, enforcing the allowed leaf and extension boundaries.
    // Reject malformed nodes and paths anywhere in the opening.
    // forge-lint: disable-next-item(require-revert-in-loop)
    function _compact(bytes memory path, bytes32 key, uint256 pos)
        private
        pure
        returns (bool matches, bool leaf, uint256 end)
    {
        require(path.length > 0 && path.length <= 33, InvalidProof());
        uint8 flag = uint8(path[0]) >> 4;
        uint256 skip = 2 - (flag & 1);
        uint256 length = path.length * 2 - skip;
        leaf = flag >= 2;
        end = pos + length;
        require(flag <= 3 && (skip != 2 || uint8(path[0]) & 15 == 0), InvalidProof());
        require(leaf ? end == KEY_NIBBLES : length != 0 && end < KEY_NIBBLES, InvalidProof());
        for (uint256 i; i < length; ++i) {
            uint256 j = i + skip;
            uint8 digit = uint8(path[j / 2]) >> (j % 2 == 0 ? 4 : 0) & 15;
            if (digit != _nibble(key, pos + i)) return (false, leaf, end);
        }
        return (true, leaf, end);
    }

    /// @dev Read a nibble from the secure trie key in path order.
    function _nibble(bytes32 key, uint256 pos) private pure returns (uint8) {
        return uint8(key[pos / 2]) >> (pos % 2 == 0 ? 4 : 0) & 15;
    }
}

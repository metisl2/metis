// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {SystemAccess} from "../system/SystemAccess.sol";

/// @notice Retains recent L1 execution origins authenticated by consensus.
/// @dev Genesis installs the first projection. The contract relies on the system caller to authenticate later projections.
contract L1Origin is SystemAccess {
    bytes32 private constant ORIGIN_DOMAIN = "METIS_L1_ORIGIN";

    /// @dev Authenticated projection of an Ethereum execution block, including its network and authentication version.
    struct Origin {
        uint64 blockNumber;
        uint64 timestamp;
        bytes32 blockHash;
        bytes32 stateRoot;
        bytes32 ethereumNetworkIdentity;
        bytes32 authenticationVersion;
    }
    /// @notice Maximum number of recorded projections retained, including the latest.
    uint64 public constant CAPACITY = 16;
    /// @notice Sequence of the latest projection. The genesis record has sequence zero.
    uint64 public latestSequence;
    bytes32 public ethereumNetworkIdentity;

    struct Entry {
        uint64 blockNumber;
        uint64 timestamp;
        bytes32 blockHash;
        bytes32 stateRoot;
        bytes32 authenticationVersion;
    }
    Entry[16] private records;
    mapping(bytes32 => uint8) private slotPlusOne;

    function _read(uint256 index) private view returns (Origin memory) {
        Entry storage e = records[index];
        return
            Origin(
                e.blockNumber, e.timestamp, e.blockHash, e.stateRoot, ethereumNetworkIdentity, e.authenticationVersion
            );
    }

    /// @notice Store the initial Ethereum origin as history sequence zero.
    /// @param initial Genesis origin projection.
    constructor(Origin memory initial) {
        require(initial.ethereumNetworkIdentity != 0);
        ethereumNetworkIdentity = initial.ethereumNetworkIdentity;
        _write(initial);
    }

    /// @notice Derive the historical lookup key from the full projection, including its network and authentication version.
    /// @param o Complete origin projection.
    /// @return Domain-separated lookup identity.
    function identity(Origin memory o) public pure returns (bytes32) {
        return keccak256(
            abi.encode(
                ORIGIN_DOMAIN,
                o.ethereumNetworkIdentity,
                o.authenticationVersion,
                o.blockNumber,
                o.blockHash,
                o.stateRoot,
                o.timestamp
            )
        );
    }

    /// @notice Return the most recently applied L1 projection.
    /// @return Most recently applied origin projection.
    function latest() external view returns (Origin memory) {
        return _read(latestSequence % CAPACITY);
    }

    /// @notice Return the most recent retained record for this identity. Reverts if no matching record remains.
    /// @param id Historical origin identity.
    /// @return o Latest retained projection with this identity.
    function getOrigin(bytes32 id) public view returns (Origin memory o) {
        uint256 encoded = slotPlusOne[id];
        require(encoded != 0);
        o = _read(encoded - 1);
        require(identity(o) == id);
    }

    /// @notice Return the execution state root for a retained origin identity.
    /// @param id Historical origin identity.
    /// @return Ethereum execution state root.
    function getStateRoot(bytes32 id) external view returns (bytes32) {
        return getOrigin(id).stateRoot;
    }

    /// @notice Apply the authenticated parent origin. Repeating the latest identity consumes no history slot.
    /// @param o Authenticated parent origin supplied by the system caller.
    function setOrigin(Origin calldata o) external onlySystem {
        require(o.ethereumNetworkIdentity == ethereumNetworkIdentity);
        if (identity(o) == identity(_read(latestSequence % CAPACITY))) return;
        ++latestSequence;
        _write(o);
    }

    // The ring has sixteen slots.
    function _write(Origin memory o) private {
        require(o.blockHash != 0 && o.stateRoot != 0 && o.authenticationVersion != 0);
        // forge-lint: disable-next-line(unsafe-typecast)
        uint8 index = uint8(latestSequence % CAPACITY);
        if (latestSequence >= CAPACITY) {
            bytes32 old = identity(_read(index));
            if (slotPlusOne[old] == index + 1) delete slotPlusOne[old];
        }
        records[index] = Entry(o.blockNumber, o.timestamp, o.blockHash, o.stateRoot, o.authenticationVersion);
        slotPlusOne[identity(o)] = index + 1;
    }
}

// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {ERC20} from "@openzeppelin/contracts/token/ERC20/ERC20.sol";
import {BridgeAssetToken} from "./BridgeAssetToken.sol";
import {IRegistry} from "../../shared/bridge/Bridge.sol";

/// @notice Metis representation of a mapped Ethereum ERC20. Bridge operations control its supply.
contract BridgedERC20 is BridgeAssetToken {
    /// @notice Underlying Ethereum token address.
    address public immutable l1Token;
    uint8 private immutable assetDecimals;

    /// @notice Bind the representation to its Ethereum token and display metadata.
    /// @param underlying Nonzero Ethereum token address.
    /// @param name_ ERC20 display name.
    /// @param symbol_ ERC20 ticker.
    /// @param decimals_ Display precision for the mapped asset.
    constructor(address underlying, string memory name_, string memory symbol_, uint8 decimals_) ERC20(name_, symbol_) {
        require(underlying != address(0), IRegistry.InvalidMapping());
        l1Token = underlying;
        assetDecimals = decimals_;
    }

    /// @notice Return the display precision configured at deployment.
    /// @return Number of decimal places.
    function decimals() public view override returns (uint8) {
        return assetDecimals;
    }
}

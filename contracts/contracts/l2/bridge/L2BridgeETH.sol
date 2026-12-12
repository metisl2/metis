// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;
import {BridgeAssetToken} from "../assets/BridgeAssetToken.sol";
import {L2ETH} from "../assets/L2ETH.sol";
import {L2_FEE_LEDGER} from "../system/SystemAddresses.sol";
import {Unauthorized} from "../system/SystemAccess.sol";

/// @notice Bridge-enabled runtime at the historical L2ETH address, with the same storage layout.
contract L2BridgeETH is L2ETH, BridgeAssetToken {
    /// @notice Mint the L2 Ether representation of an earned Ethereum service fee. Only the fixed fee ledger may call.
    /// @param recipient Recipient chosen by the Fee Ledger Owner.
    /// @param amountWei Earned fee in wei.
    function mintL1BridgeFee(address recipient, uint256 amountWei) external {
        require(msg.sender == L2_FEE_LEDGER, Unauthorized());
        _mint(recipient, amountWei);
    }
}

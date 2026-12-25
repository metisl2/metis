// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {ERC20} from "@openzeppelin/contracts/token/ERC20/ERC20.sol";
import {AssetTransfer, AssetKind, Payout, IRepresentation, IRegistry} from "../../shared/bridge/Bridge.sol";
import {Principal} from "../../shared/bridge/Principal.sol";
import {L2_OUTBOX, L2_BRIDGE_DISPATCHER, L2_ASSET_MAPPING_REGISTRY} from "../system/SystemAddresses.sol";

/// @dev Adds no storage to either ERC20 layout.
abstract contract BridgeAssetToken is ERC20, IRepresentation {
    function _check(bytes32 c, bool deposit) private view {
        Principal.Asset memory a = Principal.resolve(IRegistry(L2_ASSET_MAPPING_REGISTRY), c, deposit);
        require(
            a.representation == address(this) && (a.kind == AssetKind.ETH || a.kind == AssetKind.Standard),
            IRegistry.InvalidMapping()
        );
    }

    function burnBridgeAsset(bytes32 id, bytes32 c, address payer, uint256 amount) external {
        _check(c, false);
        Principal.consume(L2_OUTBOX, Principal.debit(msg.sig, id, c, address(this), payer, amount));
        _spendAllowance(payer, L2_OUTBOX, amount);
        _burn(payer, amount);
    }

    function mintBridgeAsset(bytes32 id, Payout purpose, AssetTransfer calldata t) external {
        _check(t.mappingCommitment, purpose == Payout.Delivery);
        Principal.consume(L2_BRIDGE_DISPATCHER, Principal.payout(msg.sig, id, purpose, address(this), t));
        _mint(Principal.payee(purpose, t), t.amount);
    }
}

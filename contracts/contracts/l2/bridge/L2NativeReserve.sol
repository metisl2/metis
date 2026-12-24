// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {
    AssetKind,
    AssetTransfer,
    IReserve,
    IRegistry,
    Payout,
    IPrincipalAuthority
} from "../../shared/bridge/Bridge.sol";
import {Principal} from "../../shared/bridge/Principal.sol";
import {L2_OUTBOX, L2_BRIDGE_DISPATCHER, L2_ASSET_MAPPING_REGISTRY} from "../system/SystemAddresses.sol";

contract L2NativeReserve is IReserve {
    function _check(bytes32 c, bool deposit) private view {
        Principal.Asset memory a = Principal.resolve(IRegistry(L2_ASSET_MAPPING_REGISTRY), c, deposit);
        require(a.kind == AssetKind.METIS && a.representation == address(this), IRegistry.InvalidMapping());
    }

    function lockNative(bytes32 id, bytes32 c, address payer, uint256 amount) external payable {
        _check(c, false);
        require(msg.value == amount, IPrincipalAuthority.InvalidPrincipal());
        Principal.consume(L2_OUTBOX, Principal.debit(msg.sig, id, c, address(this), payer, amount));
    }

    function payNative(bytes32 id, Payout purpose, AssetTransfer calldata t) external {
        _check(t.mappingCommitment, purpose == Payout.Delivery);
        Principal.consume(L2_BRIDGE_DISPATCHER, Principal.payout(msg.sig, id, purpose, address(this), t));
        Principal.forward(Principal.payee(purpose, t), t.amount);
    }
}

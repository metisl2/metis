// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {IERC20} from "@openzeppelin/contracts/token/ERC20/IERC20.sol";
import {ReentrancyGuardTransient} from "@openzeppelin/contracts/utils/ReentrancyGuardTransient.sol";
import {
    AssetKind,
    AssetTransfer,
    IRegistry,
    ILegacyAdmission,
    IRepresentation,
    Payout,
    IPrincipalAuthority
} from "../../shared/bridge/Bridge.sol";
import {Principal} from "../../shared/bridge/Principal.sol";
import {L2_OUTBOX, L2_BRIDGE_DISPATCHER, L2_ASSET_MAPPING_REGISTRY} from "../system/SystemAddresses.sol";

address constant LEGACY_TOKEN_CONTROLLER = 0x4200000000000000000000000000000000000010;

interface ILegacyToken is IERC20 {
    function l1Token() external view returns (address);
    function l2Bridge() external view returns (address);
    function mint(address recipient, uint256 amount) external;
    function burn(address account, uint256 amount) external;
}

contract LegacyTokenController is IRepresentation, ReentrancyGuardTransient {
    // Two historical slots remain readable and confer no authority.
    // forge-lint: disable-next-line(uninitialized-state)
    address public messenger;
    // forge-lint: disable-next-line(uninitialized-state)
    address public l1TokenBridge;

    function _token(bytes32 c, bool deposit) private view returns (ILegacyToken token) {
        Principal.Asset memory a = Principal.resolve(IRegistry(L2_ASSET_MAPPING_REGISTRY), c, deposit);
        token = ILegacyToken(a.representation);
        require(
            address(this) == LEGACY_TOKEN_CONTROLLER && a.kind == AssetKind.Legacy
                && address(token).codehash == ILegacyAdmission(L2_ASSET_MAPPING_REGISTRY).legacyL2CodeHash(c)
                && token.l1Token() == a.underlying && token.l2Bridge() == address(this),
            IRegistry.InvalidMapping()
        );
    }

    // An exact burn must reduce both the outbox balance and total supply.
    function burnBridgeAsset(bytes32 id, bytes32 c, address payer, uint256 amount) external nonReentrant {
        ILegacyToken token = _token(c, false);
        Principal.consume(L2_OUTBOX, Principal.debit(msg.sig, id, c, address(token), payer, amount));
        uint256 balance = token.balanceOf(L2_OUTBOX);
        uint256 supply = token.totalSupply();
        token.burn(L2_OUTBOX, amount);
        // forge-lint: disable-next-item(incorrect-strict-equality)
        require(
            token.balanceOf(L2_OUTBOX) == balance - amount && token.totalSupply() == supply - amount,
            IPrincipalAuthority.InvalidPrincipal()
        );
    }

    // An exact mint must increase both recipient balance and total supply.
    function mintBridgeAsset(bytes32 id, Payout purpose, AssetTransfer calldata t) external nonReentrant {
        ILegacyToken token = _token(t.mappingCommitment, purpose == Payout.Delivery);
        Principal.consume(L2_BRIDGE_DISPATCHER, Principal.payout(msg.sig, id, purpose, address(token), t));
        address recipient = Principal.payee(purpose, t);
        uint256 balance = token.balanceOf(recipient);
        uint256 supply = token.totalSupply();
        token.mint(recipient, t.amount);
        // forge-lint: disable-next-item(incorrect-strict-equality)
        require(
            token.balanceOf(recipient) == balance + t.amount && token.totalSupply() == supply + t.amount,
            IPrincipalAuthority.InvalidPrincipal()
        );
    }
}

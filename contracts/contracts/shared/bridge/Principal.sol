// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {AssetTransfer, AssetKind, Payout, IPrincipalAuthority, IRegistry} from "./Bridge.sol";
import {NativeTransfer, nativeTransferAddress} from "../NativeTransfer.sol";
import {L2_NATIVE_RESERVE} from "../../l2/system/SystemAddresses.sol";
import {IERC20} from "@openzeppelin/contracts/token/ERC20/IERC20.sol";
import {SafeERC20} from "@openzeppelin/contracts/token/ERC20/utils/SafeERC20.sol";

abstract contract PrincipalAuthority is IPrincipalAuthority {
    bytes32 private transient pendingPrincipal;

    // Every payout in a batch needs its own single-use authorization.
    function _authorize(address fund, bytes32 action) internal {
        // forge-lint: disable-next-line(require-revert-in-loop)
        require(pendingPrincipal == 0, InvalidPrincipal());
        pendingPrincipal = keccak256(abi.encode(fund, action));
    }

    function consumePrincipal(bytes32 action) external {
        require(
            pendingPrincipal != 0 && pendingPrincipal == keccak256(abi.encode(msg.sender, action)), InvalidPrincipal()
        );
        pendingPrincipal = 0;
    }

    // An unconsumed authorization invalidates the whole batch.
    function _consumed() internal view {
        // forge-lint: disable-next-line(require-revert-in-loop)
        require(pendingPrincipal == 0, InvalidPrincipal());
    }
}

library Principal {
    using SafeERC20 for IERC20;

    struct Asset {
        address underlying;
        address representation;
        AssetKind kind;
        uint8 decimals;
    }

    // Every transfer must resolve a valid route. Its commitment already binds the generation.
    function resolve(IRegistry registry, bytes32 c, bool deposit) internal view returns (Asset memory a) {
        uint8 mask;
        // forge-lint: disable-next-line(calls-loop, unused-return)
        (a.underlying, a.representation, a.kind, a.decimals,, mask) = registry.route(c);
        // forge-lint: disable-next-line(require-revert-in-loop)
        require(mask & (deposit ? 1 : 2) != 0, IRegistry.InvalidMapping());
    }

    function equivalent(IRegistry registry, bytes32 c, bool deposit, bytes32 withdrawal) internal view returns (bool) {
        Asset memory a = resolve(registry, c, deposit);
        Asset memory b = resolve(registry, withdrawal, false);
        // One immutable binding per representation fixes the underlying, kind and precision.
        return a.representation == b.representation;
    }

    // Invalid payout purposes must revert the batch.
    function payee(Payout purpose, AssetTransfer memory t) internal pure returns (address) {
        // forge-lint: disable-next-item(require-revert-in-loop)
        require(
            t.amount != 0 && t.recipient != address(0) && t.refundRecipient != address(0),
            IPrincipalAuthority.InvalidPrincipal()
        );
        return purpose == Payout.Delivery ? t.recipient : t.refundRecipient;
    }

    // Reject the batch if any transfer has an invalid recipient.
    function validatePayees(AssetKind kind, AssetTransfer memory t, bool deposit, address escrow) internal pure {
        address ethPayee = payee(deposit ? Payout.Refund : Payout.Delivery, t);
        address metisPayee = deposit ? t.recipient : t.refundRecipient;
        // forge-lint: disable-next-item(require-revert-in-loop)
        require(
            ethPayee != escrow && (kind != AssetKind.ETH || ethPayee != nativeTransferAddress())
                && (kind != AssetKind.METIS
                    || (metisPayee != L2_NATIVE_RESERVE && metisPayee != nativeTransferAddress())),
            IPrincipalAuthority.InvalidPrincipal()
        );
    }

    function debit(bytes4 selector, bytes32 id, bytes32 c, address token, address payer, uint256 amount)
        internal
        pure
        returns (bytes32)
    {
        require(payer != address(0) && amount != 0, IPrincipalAuthority.InvalidPrincipal());
        return keccak256(abi.encode(selector, id, c, token, payer, amount));
    }

    function payout(bytes4 selector, bytes32 id, Payout purpose, address token, AssetTransfer memory t)
        internal
        pure
        returns (bytes32)
    {
        return keccak256(abi.encode(selector, id, t.mappingCommitment, purpose, token, payee(purpose, t), t.amount));
    }

    function consume(address authority, bytes32 action) internal {
        require(msg.sender == authority, IPrincipalAuthority.InvalidPrincipal());
        IPrincipalAuthority(authority).consumePrincipal(action);
    }

    function forward(address recipient, uint256 amount) internal {
        address helper = nativeTransferAddress();
        require(
            recipient != address(this) && recipient != helper
                && helper.codehash == keccak256(type(NativeTransfer).runtimeCode),
            IPrincipalAuthority.InvalidPrincipal()
        );
        NativeTransfer(helper).forward{value: amount}(payable(recipient));
    }

    // The caller holds the business lock throughout the three balance comparisons.
    // Exact balance deltas exclude tokens that charge fees or change balances during transfer.
    function transferExact(IERC20 token, address from, address to, uint256 amount) internal {
        uint256 beforeFrom = token.balanceOf(from);
        uint256 beforeTo = token.balanceOf(to);
        uint256 supply = token.totalSupply();
        if (from == address(this)) {
            token.safeTransfer(to, amount);
        } else {
            uint256 approved = token.allowance(from, address(this));
            require(approved >= amount, IPrincipalAuthority.InvalidPrincipal());
            token.safeTransferFrom(from, to, amount);
            uint256 remaining = token.allowance(from, address(this));
            require(
                remaining == approved - amount || (approved == type(uint256).max && remaining == approved),
                IPrincipalAuthority.InvalidPrincipal()
            );
        }
        // forge-lint: disable-next-item(incorrect-strict-equality)
        require(
            token.balanceOf(from) == beforeFrom - amount && token.balanceOf(to) == beforeTo + amount
                && token.totalSupply() == supply,
            IPrincipalAuthority.InvalidPrincipal()
        );
    }
}

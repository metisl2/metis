// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {IERC20} from "@openzeppelin/contracts/token/ERC20/IERC20.sol";
import {Initializable} from "@openzeppelin/contracts/proxy/utils/Initializable.sol";
import {ReentrancyGuardTransient} from "@openzeppelin/contracts/utils/ReentrancyGuardTransient.sol";
import {
    AssetKind,
    AssetTransfer,
    IEscrow,
    IRegistry,
    ILegacyBacking,
    OpeningBacking,
    Payout,
    IPrincipalAuthority
} from "../shared/bridge/Bridge.sol";
import {Principal} from "../shared/bridge/Principal.sol";

contract L1BridgeEscrow is IEscrow, ReentrancyGuardTransient {
    address public immutable hub;
    address public immutable dispatcher;
    address public immutable metisToken;
    IRegistry public immutable registry;
    mapping(address token => uint256) public lockedERC20;

    constructor(address h, address d, address metis, IRegistry r) {
        require(
            h != address(0) && d != address(0) && metis != address(0) && address(r) != address(0),
            IPrincipalAuthority.InvalidPrincipal()
        );
        hub = h;
        dispatcher = d;
        metisToken = metis;
        registry = r;
    }
    receive() external payable {}

    function lockETH(bytes32 id, bytes32 c, address payer, uint256 amount) external payable {
        require(
            Principal.resolve(registry, c, true).kind == AssetKind.ETH && msg.value == amount,
            IPrincipalAuthority.InvalidPrincipal()
        );
        Principal.consume(hub, Principal.debit(msg.sig, id, c, address(0), payer, amount));
    }

    function payETH(bytes32 id, Payout purpose, AssetTransfer calldata t) external {
        require(
            Principal.resolve(registry, t.mappingCommitment, purpose == Payout.Refund).kind == AssetKind.ETH,
            IPrincipalAuthority.InvalidPrincipal()
        );
        Principal.consume(dispatcher, Principal.payout(msg.sig, id, purpose, address(0), t));
        Principal.forward(Principal.payee(purpose, t), t.amount);
    }

    function lockERC20(bytes32 id, bytes32 c, address payer, uint256 amount) external nonReentrant {
        address token = Principal.resolve(registry, c, true).underlying;
        require(token != address(0) && payer != address(this), IPrincipalAuthority.InvalidPrincipal());
        Principal.consume(hub, Principal.debit(msg.sig, id, c, token, payer, amount));
        Principal.transferExact(IERC20(token), payer, address(this), amount);
        if (token != metisToken) lockedERC20[token] += amount;
    }

    function payERC20(bytes32 id, Payout purpose, AssetTransfer calldata t) external nonReentrant {
        address token = Principal.resolve(registry, t.mappingCommitment, purpose == Payout.Refund).underlying;
        address recipient = Principal.payee(purpose, t);
        require(token != address(0) && recipient != address(this), IPrincipalAuthority.InvalidPrincipal());
        Principal.consume(dispatcher, Principal.payout(msg.sig, id, purpose, token, t));
        if (token != metisToken) lockedERC20[token] -= t.amount;
        Principal.transferExact(IERC20(token), address(this), recipient, t.amount);
    }

    function lockedPrincipal(address token) external view returns (uint256) {
        if (token == address(0)) return address(this).balance;
        uint256 balance = IERC20(token).balanceOf(address(this));
        return token == metisToken || balance < lockedERC20[token] ? balance : lockedERC20[token];
    }
}

contract LegacyL1BridgeEscrow is L1BridgeEscrow, ILegacyBacking, Initializable {
    constructor(address h, address d, address metis, IRegistry r) L1BridgeEscrow(h, d, metis, r) {
        _disableInitializers();
    }

    // Opening balances must be strictly ordered and valid as a single set.
    function initializeLegacyBacking(OpeningBacking[] calldata entries) external initializer {
        require(address(this).code.length == 0, IPrincipalAuthority.InvalidPrincipal());
        address last = address(0);
        for (uint256 i; i < entries.length; ++i) {
            OpeningBacking calldata e = entries[i];
            // forge-lint: disable-next-line(require-revert-in-loop)
            require(e.token > last && e.token != metisToken && e.amount != 0, IPrincipalAuthority.InvalidPrincipal());
            lockedERC20[e.token] = e.amount;
            last = e.token;
        }
    }
}

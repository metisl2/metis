// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {IERC20Metadata} from "@openzeppelin/contracts/token/ERC20/extensions/IERC20Metadata.sol";
import {Create2} from "@openzeppelin/contracts/utils/Create2.sol";
import {BridgedERC20} from "../../l2/assets/BridgedERC20.sol";
import {
    L2_ETH,
    L2_NATIVE_RESERVE,
    L2_ASSET_MAPPING_REGISTRY,
    L2_OUTBOX,
    L2_BRIDGE_DISPATCHER
} from "../../l2/system/SystemAddresses.sol";
import {DETERMINISTIC_FACTORY, nativeTransferAddress} from "../NativeTransfer.sol";
import {AssetKind, AssetDomain, Registration, IRegistry} from "./Bridge.sol";
import {BridgeOwner} from "./BridgeOwner.sol";

abstract contract AssetMappingRegistry is BridgeOwner, IRegistry {
    struct Binding {
        address l1Token;
        AssetKind kind;
        uint8 decimals;
    }

    struct Route {
        address l2Asset;
        uint32 generation;
        uint8 directions;
    }

    struct Underlying {
        address standardL2;
        uint32 maxGeneration;
    }

    mapping(address => Binding) private bindings;
    mapping(bytes32 => Route) private routes;
    mapping(address => Underlying) private underlying;

    bytes32 public immutable assetDomain;
    bytes32 public immutable l1Network;
    bool public immutable onEthereum;
    address public immutable metisToken;
    address public immutable l1Escrow;
    address private immutable localRegistry;

    constructor(address admin, AssetDomain memory d, address metis, bool ethereum) BridgeOwner(admin) {
        require(
            (admin == address(0)) == ethereum && d.l1Network != 0 && d.l2Network != 0 && metis != address(0)
                && d.l1Registry != address(0) && d.l1Hub != address(0) && d.l1Dispatcher != address(0)
                && d.l1Escrow != address(0) && d.l2Registry == L2_ASSET_MAPPING_REGISTRY && d.l2Outbox == L2_OUTBOX
                && d.l2Dispatcher == L2_BRIDGE_DISPATCHER && d.l2NativeReserve == L2_NATIVE_RESERVE
                && d.nativeTransfer == nativeTransferAddress(),
            InvalidMapping()
        );
        assetDomain = keccak256(abi.encode(keccak256("METIS_ASSET_DOMAIN_V1"), d));
        l1Network = d.l1Network;
        l1Escrow = d.l1Escrow;
        metisToken = metis;
        onEthereum = ethereum;
        localRegistry = ethereum ? d.l1Registry : d.l2Registry;
    }

    function route(bytes32 c) external view returns (address, address, AssetKind, uint8, uint32, uint8) {
        Route memory r = routes[c];
        require(r.l2Asset != address(0), InvalidMapping());
        Binding memory b = bindings[r.l2Asset];
        return (b.l1Token, r.l2Asset, b.kind, b.decimals, r.generation, r.directions);
    }

    // The owner check only reads state and runs before entering the guard.
    // forge-lint: disable-next-line(non-reentrant-not-first)
    function register(Registration[] calldata entries) external onlyOwner nonReentrant {
        require(entries.length != 0, InvalidMapping());
        for (uint256 i; i < entries.length; ++i) {
            Registration calldata m = entries[i];
            AssetKind kind = _kind(m, false);
            _register(m, kind, keccak256(abi.encode(keccak256("METIS_ASSET_MAPPING_V1"), assetDomain, kind, m)));
        }
    }

    // Reject the entire registration batch for an invalid asset kind.
    function _kind(Registration calldata m, bool inherited) internal view virtual returns (AssetKind) {
        if (m.l1Token == address(0)) {
            // forge-lint: disable-next-line(require-revert-in-loop)
            require(m.l2Asset == L2_ETH && m.decimals == 18, InvalidMapping());
            return AssetKind.ETH;
        }
        if (m.l1Token == metisToken) {
            // forge-lint: disable-next-line(require-revert-in-loop)
            require(m.l2Asset == L2_NATIVE_RESERVE && m.decimals == 18, InvalidMapping());
            return AssetKind.METIS;
        }
        // forge-lint: disable-next-line(require-revert-in-loop)
        require(m.l2Asset != L2_ETH && m.l2Asset != L2_NATIVE_RESERVE, InvalidMapping());
        return inherited ? AssetKind.Legacy : AssetKind.Standard;
    }

    // Registration checks each binding atomically, including reads of token metadata.
    function _register(Registration calldata m, AssetKind kind, bytes32 c) internal {
        Underlying storage u = underlying[m.l1Token];
        // forge-lint: disable-next-item(require-revert-in-loop)
        require(
            address(this) == localRegistry && m.generation > u.maxGeneration && m.directions != 0 && m.directions <= 3
                && m.l2Asset != address(0) && m.l2CodeHash != 0 && (m.l1Token == address(0)) == (m.l1CodeHash == 0)
                && c != 0 && routes[c].l2Asset == address(0),
            InvalidMapping()
        );
        Binding memory b = bindings[m.l2Asset];
        if (b.kind == AssetKind.Unknown) bindings[m.l2Asset] = Binding(m.l1Token, kind, m.decimals);
        // forge-lint: disable-next-line(require-revert-in-loop)
        else require(b.kind == kind && b.l1Token == m.l1Token && b.decimals == m.decimals, InvalidMapping());
        if (onEthereum) {
            if (kind != AssetKind.ETH) {
                // forge-lint: disable-next-item(calls-loop, require-revert-in-loop)
                require(
                    m.l1Token.code.length != 0 && m.l1Token.codehash == m.l1CodeHash
                        && IERC20Metadata(m.l1Token).decimals() == m.decimals,
                    InvalidMapping()
                );
            }
        } else {
            // forge-lint: disable-next-line(require-revert-in-loop)
            require(m.l2Asset.code.length != 0 && m.l2Asset.codehash == m.l2CodeHash, InvalidMapping());
            // forge-lint: disable-next-line(calls-loop, require-revert-in-loop)
            if (kind != AssetKind.METIS) require(IERC20Metadata(m.l2Asset).decimals() == m.decimals, InvalidMapping());
            if (kind == AssetKind.Standard) {
                if (u.standardL2 == address(0)) {
                    BridgedERC20 token = BridgedERC20(m.l2Asset);
                    bytes32 salt =
                        keccak256(abi.encode(keccak256("METIS_BRIDGED_ERC20_CREATE2_V1"), l1Network, m.l1Token));
                    bytes32 initHash = keccak256(
                        bytes.concat(
                            type(BridgedERC20).creationCode,
                            // forge-lint: disable-next-line(calls-loop)
                            abi.encode(m.l1Token, token.name(), token.symbol(), m.decimals)
                        )
                    );
                    // forge-lint: disable-next-item(calls-loop, require-revert-in-loop)
                    require(
                        token.l1Token() == m.l1Token
                            && m.l2Asset == Create2.computeAddress(salt, initHash, DETERMINISTIC_FACTORY),
                        InvalidMapping()
                    );
                    u.standardL2 = m.l2Asset;
                } else {
                    // forge-lint: disable-next-line(require-revert-in-loop)
                    require(u.standardL2 == m.l2Asset, InvalidMapping());
                }
            }
        }
        u.maxGeneration = m.generation;
        routes[c] = Route(m.l2Asset, m.generation, m.directions);
        emit AssetRegistered(c, kind, m);
    }
}

contract L1AssetMappingRegistry is AssetMappingRegistry {
    constructor(AssetDomain memory d, address metis) AssetMappingRegistry(address(0), d, metis, true) {}

    function initialize(address admin) external initializer {
        _initializeOwner(admin);
    }
}

contract L2AssetMappingRegistry is AssetMappingRegistry {
    constructor(address admin, AssetDomain memory d, address metis) AssetMappingRegistry(admin, d, metis, false) {}
}

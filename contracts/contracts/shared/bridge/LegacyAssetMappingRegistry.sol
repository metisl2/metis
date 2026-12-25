// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {L2_ETH, L2_NATIVE_RESERVE} from "../../l2/system/SystemAddresses.sol";
import {L1BridgeEscrow} from "../../l1/L1BridgeEscrow.sol";
import {MerkleProof} from "@openzeppelin/contracts/utils/cryptography/MerkleProof.sol";
import {AssetMappingRegistry} from "./AssetMappingRegistry.sol";
import {
    AssetKind,
    AssetDomain,
    Registration,
    FundingAcceptance,
    LegacyRegistration,
    LegacyPair,
    ILegacyRegistryInitializer,
    ILegacyAdmission
} from "./Bridge.sol";
import {LegacyTokenController, ILegacyToken, LEGACY_TOKEN_CONTROLLER} from "../../l2/bridge/LegacyTokenController.sol";

abstract contract LegacyAssetMappingRegistry is AssetMappingRegistry, ILegacyAdmission {
    address private constant WRAPPED_METIS = 0xDeadDeAddeAddEAddeadDEaDDEAdDeaDDeAD0000;
    bytes32 public immutable approvedMappings;
    mapping(bytes32 => bytes32) public legacyL2CodeHash;
    mapping(address => address) public legacyUnderlying;
    mapping(address => bool) public hasLegacyToken;

    constructor(address admin, AssetDomain memory d, address metis, bool ethereum, bytes32 approved)
        AssetMappingRegistry(admin, d, metis, ethereum)
    {
        approvedMappings = approved;
    }

    // Reserve the complete inventory before any registration, including zero-supply
    // tokens and tokens awaiting funding. Approval alone can be an empty subset.
    // Preserve all legacy bindings atomically.
    function _preserve(LegacyPair[] memory tokens) internal {
        for (uint256 i; i < tokens.length; ++i) {
            LegacyPair memory t = tokens[i];
            // forge-lint: disable-next-item(require-revert-in-loop)
            require(
                t.l1Token != address(0) && t.l1Token != metisToken && t.l2Asset != address(0) && t.l2Asset != L2_ETH
                    && t.l2Asset != L2_NATIVE_RESERVE && t.l2Asset != WRAPPED_METIS
                    && legacyUnderlying[t.l2Asset] == address(0),
                InvalidMapping()
            );
            legacyUnderlying[t.l2Asset] = t.l1Token;
            hasLegacyToken[t.l1Token] = true;
        }
    }

    // Each legacy binding must match the admitted token or the entire batch reverts.
    function _kind(Registration calldata m, bool inherited) internal view override returns (AssetKind kind) {
        // forge-lint: disable-next-line(require-revert-in-loop)
        require(m.l2Asset != WRAPPED_METIS, InvalidMapping());
        kind = super._kind(m, inherited);
        if (kind == AssetKind.Legacy) {
            // forge-lint: disable-next-line(require-revert-in-loop)
            require(legacyUnderlying[m.l2Asset] == m.l1Token && m.directions == 3, InvalidMapping());
        } else if (!inherited) {
            // forge-lint: disable-next-item(require-revert-in-loop)
            require(
                kind == AssetKind.Standard && !hasLegacyToken[m.l1Token] && legacyUnderlying[m.l2Asset] == address(0),
                InvalidMapping()
            );
            if (!onEthereum) {
                // forge-lint: disable-next-line(calls-loop)
                try ILegacyToken(m.l2Asset).l2Bridge() returns (address bridge) {
                    // forge-lint: disable-next-line(require-revert-in-loop)
                    require(bridge != LEGACY_TOKEN_CONTROLLER, InvalidMapping());
                } catch {}
            }
        }
    }

    // Owner authorization is read-only. Validate all token bindings atomically under the guard.
    // forge-lint: disable-next-line(non-reentrant-not-first)
    function registerLegacy(LegacyRegistration[] calldata entries) external onlyOwner nonReentrant {
        require(entries.length != 0 && approvedMappings != 0, InvalidMapping());
        bytes32 runtimeHash = keccak256(type(LegacyTokenController).runtimeCode);
        // forge-lint: disable-next-item(require-revert-in-loop)
        for (uint256 i; i < entries.length; ++i) {
            Registration calldata m = entries[i].registration;
            FundingAcceptance calldata f = entries[i].funding;
            AssetKind kind = _kind(m, true);
            require(
                f.liabilityRoot != 0 && f.backingBlockHash != 0 && f.settlementEvidence != 0
                    && f.attributableBacking >= f.totalLiability,
                InvalidMapping()
            );
            bytes32 c = keccak256(
                abi.encode(
                    keccak256("METIS_LEGACY_MAPPING_APPROVAL_V1"),
                    assetDomain,
                    kind,
                    m,
                    LEGACY_TOKEN_CONTROLLER,
                    runtimeHash,
                    f
                )
            );
            require(MerkleProof.verifyCalldata(entries[i].proof, approvedMappings, c), InvalidMapping());
            if (onEthereum) {
                // forge-lint: disable-next-item(calls-loop)
                require(
                    L1BridgeEscrow(payable(l1Escrow)).lockedPrincipal(m.l1Token) >= f.attributableBacking,
                    InvalidMapping()
                );
            } else if (kind == AssetKind.Legacy) {
                ILegacyToken token = ILegacyToken(m.l2Asset);
                // forge-lint: disable-next-item(calls-loop)
                require(
                    LEGACY_TOKEN_CONTROLLER.codehash == runtimeHash && token.l2Bridge() == LEGACY_TOKEN_CONTROLLER
                        && token.l1Token() == m.l1Token,
                    InvalidMapping()
                );
                legacyL2CodeHash[c] = m.l2CodeHash;
            }
            _register(m, kind, c);
        }
    }
}

contract LegacyL1AssetMappingRegistry is LegacyAssetMappingRegistry, ILegacyRegistryInitializer {
    constructor(AssetDomain memory d, address metis, bytes32 approved)
        LegacyAssetMappingRegistry(address(0), d, metis, true, approved)
    {}

    function initialize(address admin, LegacyPair[] calldata tokens) external initializer {
        _initializeOwner(admin);
        _preserve(tokens);
    }
}

contract LegacyL2AssetMappingRegistry is LegacyAssetMappingRegistry {
    constructor(address admin, AssetDomain memory d, address metis, bytes32 approved, LegacyPair[] memory tokens)
        LegacyAssetMappingRegistry(admin, d, metis, false, approved)
    {
        _preserve(tokens);
    }
}

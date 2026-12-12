// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {IERC20Metadata} from "@openzeppelin/contracts/token/ERC20/extensions/IERC20Metadata.sol";
import {Ownable2StepUpgradeable} from "@openzeppelin/contracts-upgradeable/access/Ownable2StepUpgradeable.sol";
import {BridgedERC20} from "../../l2/assets/BridgedERC20.sol";
import {L2_ETH, L2_NATIVE_RESERVE} from "../../l2/system/SystemAddresses.sol";
import {
    AssetOperation,
    AssetDisposition,
    InvalidAssetDisposition,
    IAssetDispositionContext
} from "./AssetDisposition.sol";

import {Create2} from "@openzeppelin/contracts/utils/Create2.sol";
import {StorageSlot} from "@openzeppelin/contracts/utils/StorageSlot.sol";
import {DETERMINISTIC_FACTORY, nativeTransferAddress} from "../NativeTransfer.sol";
import {BridgeCodec as B} from "./BridgeCodec.sol";

uint8 constant STANDARD_ERC20 = 1;
uint8 constant NATIVE_ETH = 2;
uint8 constant NATIVE_METIS = 3;

/// @notice Source Hub interface for confirming the Ethereum custody account.
interface IBridgeCustody {
    /// @notice Return the Ethereum custody account used by the source Hub.
    /// @return Escrow address.
    function escrow() external view returns (address);
}

/// @dev Versioned cross-chain asset descriptor committed to by both registries.
struct ERC20Mapping {
    bytes32 l1Network;
    bytes32 l2Network;
    bytes32 assetId;
    uint32 version;
    uint8 assetType;
    uint8 representationKind;
    address l1Token;
    address l2Token;
    address l1Adapter;
    address l2Adapter;
    bytes32 l1TokenCode;
    bytes32 l2TokenCode;
    bytes32 l1AdapterCode;
    bytes32 l2AdapterCode;
    uint8 decimals;
    uint8 directions;
    uint64 serviceGasUnits;
    address l1Escrow;
}

/// @dev Local projection of the shared mapping, including custody token, adapter and fee policy.
struct AssetRoute {
    bytes32 commitment;
    address token;
    address adapter;
    uint64 serviceGasUnits;
    uint8 directions;
    address l1Escrow;
    uint8 assetType;
}

/// @notice Each chain owns an independent append-only registry of audited fresh asset routes.
contract AssetMappingRegistry is Ownable2StepUpgradeable {
    uint8 internal constant BRIDGED_ERC20 = 1;
    uint8 internal constant L2_ETH_REPRESENTATION = 3;
    uint8 internal constant NATIVE_METIS_REPRESENTATION = 4;
    uint8 internal constant NATIVE_DECIMALS = 18;
    /// @notice Ethereum network instance required in mapping descriptors.
    bytes32 public immutable l1Network;
    /// @notice Metis network instance required in mapping descriptors.
    bytes32 public immutable l2Network;
    /// @notice Whether this registry validates the Ethereum side of each mapping.
    bool public immutable onEthereum;
    /// @notice Configured Ethereum ERC20 backing for native METIS.
    address public immutable metisToken;
    /// @notice Local source Hub or Outbox authorized to lock or burn principal.
    address public immutable source;
    /// @notice Local Dispatcher authorized to deliver or refund principal.
    address public immutable dispatcher;
    mapping(bytes32 => mapping(uint32 => AssetRoute)) private routes;
    /// @notice Highest registered mapping version for an asset, or zero when unregistered.
    mapping(bytes32 => uint32) public latestVersion;
    /// @notice Asset ID already bound to a Metis representation address, or zero when unbound.
    mapping(address => bytes32) public representedAsset;
    /// @notice Records an appended mapping version, its commitment and full cross-chain descriptor.
    /// @param assetId Asset identifier bound to its Ethereum identity.
    /// @param version Newly appended mapping version.
    /// @param commitment Hash of the full mapping descriptor.
    /// @param descriptor Registered cross-chain mapping.
    event AssetMappingRegistered(
        bytes32 indexed assetId, uint32 indexed version, bytes32 indexed commitment, ERC20Mapping descriptor
    );
    /// @notice The mapping conflicts with the registry, local deployment, permitted direction or payee rules.
    error InvalidMapping();

    /// @notice Bind the registry to the network pair, local chain and custody authorities.
    /// @param owner_ Initial registry owner.
    /// @param l1 Ethereum network instance ID.
    /// @param l2 Metis network instance ID.
    /// @param ethereum True for the registry on Ethereum.
    /// @param metis Ethereum address of the METIS token.
    /// @param sender Local source Hub or Outbox.
    /// @param receiver Local Dispatcher.
    constructor(
        address owner_,
        bytes32 l1,
        bytes32 l2,
        bool ethereum,
        address metis,
        address sender,
        address receiver
    ) {
        initialize(owner_);
        require(
            l1 != 0 && l2 != 0 && metis != address(0) && sender != address(0) && receiver != address(0),
            InvalidMapping()
        );
        l1Network = l1;
        l2Network = l2;
        onEthereum = ethereum;
        metisToken = metis;
        source = sender;
        dispatcher = receiver;
    }

    /// @notice Set the initial registry owner once in the calling storage context.
    /// @param owner_ Initial business owner.
    function initialize(address owner_) public initializer {
        __Ownable_init(owner_);
    }

    /// @notice Always reverts. Transfer ownership through the two-step process.
    function renounceOwnership() public pure override {
        revert OwnableInvalidOwner(address(0));
    }

    /// @notice Read a registered asset mapping's local route. Reverts for an unknown version.
    /// @param asset Asset identifier.
    /// @param version Mapping version.
    /// @return r Approved local route.
    function route(bytes32 asset, uint32 version) external view returns (AssetRoute memory r) {
        r = routes[asset][version];
        require(r.commitment != 0, InvalidMapping());
    }

    /// @notice Read the route after checking its transfer direction and custody payee restrictions.
    /// @param a Asset transfer to validate on this route.
    /// @return r Approved local route.
    function checkedRoute(B.AssetTransfer calldata a) external view returns (AssetRoute memory r) {
        r = routes[a.assetId][a.mappingVersion];
        require((r.directions & (uint8(1) << uint8(a.direction))) != 0, InvalidMapping());
        address l1Payee = a.direction == B.Direction.EthereumToMetis ? a.refundRecipient : a.recipient;
        require(l1Payee != r.l1Escrow, InvalidMapping());
        if (r.assetType == NATIVE_ETH) require(l1Payee != nativeTransferAddress(), InvalidMapping());
        if (r.assetType == NATIVE_METIS) {
            address l2Payee = a.direction == B.Direction.EthereumToMetis ? a.recipient : a.refundRecipient;
            require(l2Payee != L2_NATIVE_RESERVE && l2Payee != nativeTransferAddress(), InvalidMapping());
        }
    }

    /// @notice As owner, append a new mapping version after validating the local token, adapter and custody binding.
    /// @param m Full cross-chain descriptor. Enabling the source route requires a matching destination commitment.
    function register(ERC20Mapping calldata m) external virtual onlyOwner {
        _register(m, BRIDGED_ERC20, bytes32(0));
    }

    /// @notice Return the ordinary L2 representation first registered for the asset, or zero if unbound.
    /// @param assetId Ethereum asset identity.
    /// @return The canonical standard representation. Only the Metis registry establishes this binding.
    function standardRepresentation(bytes32 assetId) external view returns (address) {
        return _representationSlot(assetId).value;
    }

    // Domain-separated so that inherited historical registry storage keeps its original slots.
    function _representationSlot(bytes32 assetId) private pure returns (StorageSlot.AddressSlot storage) {
        return StorageSlot.getAddressSlot(keccak256(abi.encode(keccak256("METIS_STANDARD_REPRESENTATION_V1"), assetId)));
    }

    function _bindStandardRepresentation(ERC20Mapping calldata m) private {
        StorageSlot.AddressSlot storage binding = _representationSlot(m.assetId);
        if (binding.value != address(0)) {
            require(binding.value == m.l2Token, InvalidMapping());
            return;
        }
        IERC20Metadata token = IERC20Metadata(m.l2Token);
        bytes32 salt = keccak256(abi.encode(keccak256("METIS_BRIDGED_ERC20_CREATE2_V1"), m.assetId));
        bytes32 initHash = keccak256(
            bytes.concat(
                type(BridgedERC20).creationCode, abi.encode(m.l1Token, token.name(), token.symbol(), m.decimals)
            )
        );
        require(Create2.computeAddress(salt, initHash, DETERMINISTIC_FACTORY) == m.l2Token, InvalidMapping());
        binding.value = m.l2Token;
    }

    function _register(ERC20Mapping calldata m, uint8 standardKind, bytes32 migrationApproval)
        internal
        returns (bytes32 commitment)
    {
        require(
            m.l1Network == l1Network && m.l2Network == l2Network
                && m.assetId == keccak256(abi.encode(keccak256("METIS_ASSET_ID_V1"), l1Network, m.assetType, m.l1Token))
                && m.version > latestVersion[m.assetId] && m.directions > 0 && m.directions <= 3
                && m.l1Adapter != address(0) && m.l2Adapter != address(0) && m.l1AdapterCode != 0
                && m.l2AdapterCode != 0 && m.l1Escrow != address(0) && m.l2TokenCode != 0,
            InvalidMapping()
        );
        if (m.assetType == STANDARD_ERC20) {
            require(
                m.representationKind == standardKind && m.l1Token != address(0) && m.l1Token != metisToken
                    && m.l2Token != address(0) && m.l2Token != L2_ETH && m.l2Token != L2_NATIVE_RESERVE,
                InvalidMapping()
            );
        } else if (m.assetType == NATIVE_ETH) {
            require(
                m.representationKind == L2_ETH_REPRESENTATION && m.l1Token == address(0) && m.l1TokenCode == 0
                    && m.l2Token == L2_ETH && m.decimals == NATIVE_DECIMALS,
                InvalidMapping()
            );
        } else {
            require(
                m.assetType == NATIVE_METIS && m.representationKind == NATIVE_METIS_REPRESENTATION
                    && m.l1Token == metisToken && m.l2Token == L2_NATIVE_RESERVE && m.decimals == NATIVE_DECIMALS,
                InvalidMapping()
            );
        }
        require(m.assetType == NATIVE_ETH || m.l1TokenCode != 0, InvalidMapping());
        bool native = onEthereum ? m.assetType == NATIVE_ETH : m.assetType == NATIVE_METIS;
        address token = onEthereum ? (native ? m.l1Escrow : m.l1Token) : m.l2Token;
        address adapter = onEthereum ? m.l1Adapter : m.l2Adapter;
        require(
            adapter.code.length != 0 && address(ERC20Adapter(adapter).registry()) == address(this)
                && adapter.codehash == (onEthereum ? m.l1AdapterCode : m.l2AdapterCode),
            InvalidMapping()
        );
        if (!(native && onEthereum)) {
            require(
                token.code.length != 0 && token.codehash == (onEthereum ? m.l1TokenCode : m.l2TokenCode),
                InvalidMapping()
            );
        }
        if (!native) require(IERC20Metadata(token).decimals() == m.decimals, InvalidMapping());
        if (onEthereum) {
            require(IBridgeCustody(source).escrow() == m.l1Escrow, InvalidMapping());
        } else if (m.assetType == STANDARD_ERC20) {
            require(BridgedERC20(token).l1Token() == m.l1Token, InvalidMapping());
            if (standardKind == BRIDGED_ERC20) _bindStandardRepresentation(m);
        }
        bytes32 previousAsset = representedAsset[m.l2Token];
        require(previousAsset == 0 || previousAsset == m.assetId, InvalidMapping());
        representedAsset[m.l2Token] = m.assetId;
        bytes32 domain = keccak256("METIS_ASSET_MAPPING_V1");
        commitment = migrationApproval == 0
            ? keccak256(abi.encode(domain, m))
            : keccak256(abi.encode(domain, m, migrationApproval));
        routes[m.assetId][m.version] =
            AssetRoute(commitment, token, adapter, m.serviceGasUnits, m.directions, m.l1Escrow, m.assetType);
        latestVersion[m.assetId] = m.version;
        emit AssetMappingRegistered(m.assetId, m.version, commitment, m);
    }
}

/// @notice Checks that a proposed principal operation matches the registered local route and active bridge context.
contract ERC20Adapter {
    /// @notice Mapping registry trusted by this adapter.
    AssetMappingRegistry public immutable registry;

    /// @notice Bind the adapter to a nonzero registry.
    /// @param registry_ Local asset mapping registry.
    constructor(AssetMappingRegistry registry_) {
        require(address(registry_) != address(0), InvalidAssetDisposition());
        registry = registry_;
    }

    /// @notice Confirm a disposition from the authorized source or Dispatcher against its registered mapping.
    /// @param assetId Asset identifier.
    /// @param version Mapping version.
    /// @param ctx Active custody disposition supplied by the authorized caller.
    /// @return operation Approved custody operation.
    /// @return token Local token or native custody address.
    /// @return account Account debited or credited by the operation.
    /// @return amount Exact principal in smallest asset units.
    function plan(bytes32 assetId, uint32 version, AssetDisposition calldata ctx)
        external
        view
        returns (AssetOperation operation, address token, address account, uint256 amount)
    {
        bool sending = ctx.operation == AssetOperation.Lock || ctx.operation == AssetOperation.Burn;
        require(
            msg.sender == (sending ? registry.source() : registry.dispatcher())
                && IAssetDispositionContext(msg.sender).activeAssetDisposition() == keccak256(abi.encode(ctx)),
            InvalidAssetDisposition()
        );
        AssetRoute memory r = registry.route(assetId, version);
        require(
            r.adapter == address(this) && r.commitment == ctx.mappingCommitment && r.token == ctx.token,
            InvalidAssetDisposition()
        );
        return (ctx.operation, ctx.token, ctx.account, ctx.amount);
    }
}

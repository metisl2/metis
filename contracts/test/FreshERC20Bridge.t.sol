// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {MessageState, messageStatusSlot} from "../contracts/shared/bridge/MessageState.sol";

import {LegacyDisposition} from "../contracts/l2/bridge/LegacyDisposition.sol";
import {LegacyTokenController, LEGACY_TOKEN_CONTROLLER} from "../contracts/l2/bridge/LegacyTokenController.sol";
import {L2_ASSET_ADAPTER_REGISTRY} from "../contracts/l2/system/SystemAddresses.sol";
import {ITransparentUpgradeableProxy} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {ProxyAdmin} from "@openzeppelin/contracts/proxy/transparent/ProxyAdmin.sol";
import {ERC1967Utils} from "@openzeppelin/contracts/proxy/ERC1967/ERC1967Utils.sol";
import {Vm} from "forge-std/Vm.sol";
import {Test} from "forge-std/Test.sol";
import {Hashes} from "@openzeppelin/contracts/utils/cryptography/Hashes.sol";
import {ERC20} from "@openzeppelin/contracts/token/ERC20/ERC20.sol";
import {RLP} from "@openzeppelin/contracts/utils/RLP.sol";
import {BridgeCodec as B} from "../contracts/shared/bridge/BridgeCodec.sol";
import {GenericOutbox} from "../contracts/shared/bridge/GenericOutbox.sol";
import {GenericDelivery} from "../contracts/shared/bridge/GenericDelivery.sol";
import {GenericCallerFactory} from "../contracts/shared/bridge/GenericCallerFactory.sol";
import {OutboxStorage} from "../contracts/shared/proofs/OutboxStorage.sol";
import {StateProof} from "../contracts/shared/proofs/StateProof.sol";
import {EpochIMT} from "../contracts/shared/proofs/EpochIMT.sol";
import {AssetMappingRegistry, ERC20Mapping, ERC20Adapter} from "../contracts/shared/bridge/AssetMappingRegistry.sol";
import {
    AssetDisposition,
    AssetOperation,
    InvalidAssetDisposition
} from "../contracts/shared/bridge/AssetDisposition.sol";
import {
    RetirementBoundary,
    RefundEntitlement,
    EntitlementProof,
    boundaryID,
    closureSlot,
    entitlementSlot,
    refundCommitment
} from "../contracts/shared/bridge/AssetRetirement.sol";
import {L1BridgeEscrow} from "../contracts/l1/L1BridgeEscrow.sol";
import {BridgedERC20} from "../contracts/l2/assets/BridgedERC20.sol";
import {DevelopmentERC20} from "../contracts/dev/l1/DevelopmentERC20.sol";
import {DevelopmentMETIS} from "../contracts/dev/l1/DevelopmentMETIS.sol";
import {L2NativeReserve} from "../contracts/l2/bridge/L2NativeReserve.sol";
import {L2BridgeETH} from "../contracts/l2/bridge/L2BridgeETH.sol";
import {DETERMINISTIC_FACTORY, NativeTransfer, nativeTransferAddress} from "../contracts/shared/NativeTransfer.sol";

import {L2_NATIVE_RESERVE, L2_ETH, L2_OUTBOX, L2_BRIDGE_DISPATCHER} from "../contracts/l2/system/SystemAddresses.sol";

/// @dev Invoke the genesis CREATE2 factory with the default-profile creation bytecode.
function deployStandardToken(
    Vm vm,
    bytes32 assetId,
    address underlying,
    string memory name,
    string memory symbol,
    uint8 decimals
) returns (BridgedERC20) {
    bytes32 salt = keccak256(abi.encode(keccak256("METIS_BRIDGED_ERC20_CREATE2_V1"), assetId));
    bytes memory code = vm.getCode("out/BridgedERC20.sol/BridgedERC20.json");
    (bool ok, bytes memory deployed) =
        DETERMINISTIC_FACTORY.call(bytes.concat(salt, code, abi.encode(underlying, name, symbol, decimals)));
    require(ok && deployed.length == 20);
    return BridgedERC20(address(bytes20(deployed)));
}

/// @dev Exercises production source principal and epoch logic with directly supplied test commitments.
contract AssetSourceFixture is GenericOutbox, LegacyDisposition {
    AssetMappingRegistry private immutable registry;
    uint64 private assetUnits;
    /// @dev Ethereum escrow holding source-side fixture principal.
    L1BridgeEscrow public immutable escrow;

    /// @dev Initialize the source fixture with its local registry and custody pool.
    constructor(B.SourceDomain memory d, AssetMappingRegistry r, L1BridgeEscrow pool) GenericOutbox(d) {
        _setGenericLimits(100000, 4096);
        registry = r;
        escrow = pool;
        _initializeTree(3);
        if (d.direction == B.Direction.EthereumToMetis) assetUnits = 50000;
        _setFee(13, 0, 0);
    }

    function _assetUnits() internal view override returns (uint64) {
        return assetUnits;
    }

    /// @dev Exercise a later Hub price without changing either registry.
    function setFees(uint256 base, uint256 perByte, uint256 perGas, uint64 units) external {
        _setFee(base, perByte, perGas);
        assetUnits = units;
    }

    /// @dev Quote a distinct fee for the next source message.
    function setBaseFee(uint256 value) external {
        _setFee(value, 0, 0);
    }

    /// @dev Enable the mapping using the test-supplied preparation commitment.
    function enable(bytes32 asset, uint32 version, bytes32 proven) external {
        _enableAsset(sourceDomain, asset, version, proven);
    }

    /// @dev Commit a source closure for the given asset version.
    function close(bytes32 asset, uint32 version, uint32 next) external nonReentrant {
        _closeAssetSending(sourceDomain, asset, version, next);
    }

    function _registry() internal view override returns (AssetMappingRegistry) {
        return registry;
    }

    function _takePrincipal(AssetDisposition memory ctx) internal override {
        if (ctx.token == address(escrow)) {
            escrow.lockETH{value: ctx.amount}(ctx);
        } else if (ctx.token == L2_NATIVE_RESERVE) {
            L2NativeReserve(L2_NATIVE_RESERVE).lockNative{value: ctx.amount}(ctx);
        } else if (direction == B.Direction.EthereumToMetis) {
            escrow.lockERC20(ctx);
        } else if (address(registry) == L2_ASSET_ADAPTER_REGISTRY && _beginLegacy(ctx, activeAssetDisposition)) {
            _collectLegacyBurn(ctx);
        } else {
            BridgedERC20(ctx.token).burnBridgeAsset(ctx);
        }
    }

    function _collectFee(bytes32, uint256) internal override {}
}

/// @dev Exercises production asset delivery and refunds with roots and storage evidence supplied by tests.
contract AssetTargetFixture is GenericDelivery, LegacyDisposition {
    /// @dev Apply a restriction through the same state transition as either Dispatcher.
    function restrictMessage(bytes32 id, bool disabled) external {
        _setMessageDisabled(id, disabled);
    }

    // The fixture supplies trusted roots. GenericDelivery checks their identity and membership.
    function _authenticateBatchRoot(bytes32 key, RootInput calldata input) internal override {
        require(abi.decode(input.authenticationEvidence, (bytes32)) == input.identity.root, InvalidDelivery());
        _certify(key, keccak256(input.authenticationEvidence));
    }

    /// @dev Use test-supplied commitments on first use and the production Dispatcher cache on replay.
    function executeMessages(ExecutionBatch calldata batch) external nonReentrant {
        _accrue(_deliverBatch(batch));
    }

    /// @dev Same contiguous range path used by the production Dispatchers.
    function executeRange(RootInput calldata input, MessageRange calldata part) external nonReentrant {
        bytes32 key = _identity(input.identity);
        if (!authenticatedRoots[key].authenticated) _authenticateBatchRoot(key, input);
        _accrue(_deliverRange(input.identity, part.envelopes, part.auxiliaryHashes));
    }

    AssetMappingRegistry private immutable registry;
    L1BridgeEscrow private immutable escrow;
    /// @dev Cumulative fees earned by fixture deliveries.
    uint256 public earned;

    /// @dev Initialize the target fixture with its local registry and custody pool.
    constructor(B.SourceDomain memory d, AssetMappingRegistry r, L1BridgeEscrow pool)
        GenericDelivery(d, 3, GenericCallerFactory(address(1)))
    {
        registry = r;
        escrow = pool;
    }

    /// @dev Prepare the mapping for the source domain.
    function prepare(bytes32 asset, uint32 version) external {
        _prepareAsset(sourceDomain, asset, version);
    }

    /// @dev Apply the test-supplied source closure commitment as the retirement cutoff.
    function retire(RetirementBoundary calldata b, bytes32 proven) external nonReentrant {
        _retire(b, proven);
    }

    /// @dev Pause ordinary asset delivery.
    function pause() external {
        deliveryPaused = true;
    }

    /// @dev Deliver a single proven envelope using the fixture root.
    function execute(RootIdentity calldata r, bytes calldata raw, bytes32[] calldata aux) external nonReentrant {
        _identity(r);
        (bool first, uint256 fee) = _deliver(r, raw, aux);
        if (first) _accrue(fee);
    }

    function _accrue(uint256 fee) private {
        // The Ethereum Dispatcher discards the delivery fee. The source already collected it.
        if (sourceDirection == B.Direction.EthereumToMetis) earned += fee;
    }

    /// @dev Run the shared principal refund against the test's remote storage root.
    function refund(
        bytes calldata raw,
        RefundEntitlement calldata entitlement,
        bytes32 root,
        EntitlementProof calldata proof
    ) external nonReentrant {
        _refund(raw, entitlement, root, proof);
    }

    function _registry() internal view override returns (AssetMappingRegistry) {
        return registry;
    }

    function _deliverPrincipal(AssetDisposition memory ctx) internal override {
        if (ctx.token == L2_NATIVE_RESERVE) {
            L2NativeReserve(ctx.token).releaseNative(ctx);
        } else if (address(registry) == L2_ASSET_ADAPTER_REGISTRY && _beginLegacy(ctx, activeAssetDisposition)) {
            LegacyTokenController(LEGACY_TOKEN_CONTROLLER).mintBridgeAsset(ctx.token, ctx.account, ctx.amount);
        } else if (ctx.operation == AssetOperation.Mint) {
            BridgedERC20(ctx.token).mintBridgeAsset(ctx);
        } else if (ctx.token == address(escrow)) {
            escrow.releaseETH(ctx);
        } else {
            escrow.releaseERC20(ctx);
        }
    }

    function _refundPrincipal(AssetDisposition memory ctx) internal override {
        if (ctx.token == L2_NATIVE_RESERVE) {
            L2NativeReserve(ctx.token).refundNative(ctx);
        } else if (address(registry) == L2_ASSET_ADAPTER_REGISTRY && _beginLegacy(ctx, activeAssetDisposition)) {
            LegacyTokenController(LEGACY_TOKEN_CONTROLLER).restoreBridgeBurn(ctx.token, ctx.account, ctx.amount);
        } else if (ctx.operation == AssetOperation.RestoreBurn) {
            BridgedERC20(ctx.token).restoreBridgeBurn(ctx);
        } else if (ctx.token == address(escrow)) {
            escrow.refundETH(ctx);
        } else {
            escrow.refundERC20(ctx);
        }
    }
}

/// @dev ERC20 whose inexact transfers exercise bridge custody balance checks.
contract TransferFeeFixture is ERC20 {
    /// @dev Mint the fixture's test balance.
    constructor() ERC20("Fee token", "FEE") {
        _mint(msg.sender, 100);
    }

    function _update(address from, address to, uint256 value) internal override {
        if (from != address(0) && to != address(0) && value > 0) {
            super._update(from, address(0), 1);
            --value;
        }
        super._update(from, to, value);
    }
}

abstract contract AssetLifecycleFixture is Test {
    function _repriceDeposit(AssetSourceFixture hub, AssetSourceFixture outbox, bytes32 asset) internal {
        hub.setFees(1, 1, 1, 60000);
        (,, B.SourceFee memory next) = hub.quoteAssetFee(asset, 1);
        assertEq(next.amountWei, 60545);
        assertEq(next.serviceGasUnits, 60000);
        (,, B.SourceFee memory reverse) = outbox.quoteAssetFee(asset, 1);
        assertEq(reverse.feeVersion, 1);
        assertEq(reverse.amountWei, 13);
        assertEq(reverse.serviceGasUnits, 0);
        assertEq(reverse.canonicalMessageBytes, 0);
    }

    /// @dev Exercise a one-leaf deposit with a new price at retirement and another at refund.
    function _refundRepricedDeposit(
        AssetSourceFixture hub,
        AssetTargetFixture l1,
        AssetTargetFixture l2,
        bytes memory raw,
        bytes32 id
    ) internal {
        B.Envelope memory e = abi.decode(raw, (B.Envelope));
        B.AssetTransfer memory a = abi.decode(e.payload, (B.AssetTransfer));
        assertEq(B.messageID(e), id);
        assertEq(e.sourceFee.serviceGasUnits, 50000);
        assertEq(e.sourceFee.amountWei, 50545);
        hub.setFees(1, 1, 1, 60000);
        (, bytes32 commitment, B.SourceFee memory price) = hub.quoteAssetFee(a.assetId, 1);
        assertEq(price.amountWei, 60545);
        hub.close(a.assetId, 1, 0);
        bytes32 closure = vm.load(address(hub), closureSlot(e.sourceDomain, a.assetId, 1));
        l2.retire(
            RetirementBoundary(
                e.sourceDomain, hub.outboxInstance(), a.assetId, 1, commitment, B.Direction.EthereumToMetis, 1
            ),
            closure
        );
        _deliver(hub, l2, raw);
        _deliver(hub, l2, raw);
        assertEq(uint8(l2.messageStatus(id)), uint8(MessageState.Status.Failed));
        assertEq(l2.earned(), 50545);
        RefundEntitlement memory entitlement = RefundEntitlement(
            e.sourceDomain, id, a.assetId, 1, a.amount, a.refundRecipient, hub.sourceAssetCommitment(id), closure
        );
        assertEq(vm.load(address(l2), entitlementSlot(id)), refundCommitment(entitlement));
        (bytes32 root, EntitlementProof memory proof) = _opening(l2, id);
        hub.setFees(1, 1, 1, 0);
        (, bytes32 current, B.SourceFee memory latest) = hub.quoteAssetFee(a.assetId, 1);
        assertEq(current, commitment);
        assertEq(latest.amountWei, 545);
        l1.refund(raw, entitlement, root, proof);
        assertTrue(l1.refundPaid(id));
        vm.expectRevert(GenericDelivery.InvalidDelivery.selector);
        l1.refund(raw, entitlement, root, proof);
        assertEq(l2.earned(), 50545);
    }

    function _deliver(AssetSourceFixture source, AssetTargetFixture target, bytes memory raw) internal {
        (GenericDelivery.RootIdentity memory r, bytes32[] memory aux) = _deliveryProof(source, raw);
        target.execute(r, raw, aux);
    }

    function _deliveryProof(AssetSourceFixture source, bytes memory raw)
        internal
        view
        returns (GenericDelivery.RootIdentity memory r, bytes32[] memory aux)
    {
        B.Envelope memory e = abi.decode(raw, (B.Envelope));
        (bytes32 root, uint64 count, uint64 capacity) = source.checkpointFor(e.sourceDomain);
        bytes32 instance = source.outboxInstance();
        r = GenericDelivery.RootIdentity(e.sourceDomain, instance, 1, capacity, 0, 0, count, count, root);
        aux = new bytes32[](32);
        for (uint256 i = 1; i < 32; ++i) aux[i] = Hashes.efficientKeccak256(aux[i - 1], aux[i - 1]);
    }

    // Two-key storage trie containing the actual terminal and entitlement words.
    function _opening(AssetTargetFixture target, bytes32 id)
        internal
        view
        returns (bytes32 root, EntitlementProof memory proof)
    {
        return _twoLeaves(
            keccak256(abi.encode(messageStatusSlot(id))),
            uint256(vm.load(address(target), messageStatusSlot(id))),
            keccak256(abi.encode(entitlementSlot(id))),
            uint256(vm.load(address(target), entitlementSlot(id)))
        );
    }

    function _twoLeaves(bytes32 keyO, uint256 outcome, bytes32 keyE, uint256 entitlement)
        internal
        pure
        returns (bytes32 root, EntitlementProof memory proof)
    {
        uint256 common;
        while (_nibble(keyO, common) == _nibble(keyE, common)) ++common;
        bytes[] memory children = new bytes[](17);
        for (uint256 i; i < children.length; ++i) children[i] = hex"80";
        bytes memory leafO = _node(_path(keyO, common + 1, 64, true), RLP.encode(outcome));
        bytes memory leafE = _node(_path(keyE, common + 1, 64, true), RLP.encode(entitlement));
        children[_nibble(keyO, common)] = RLP.encode(keccak256(leafO));
        children[_nibble(keyE, common)] = RLP.encode(keccak256(leafE));
        bytes memory branch = RLP.encode(children);
        uint256 n = common == 0 ? 2 : 3;
        proof.terminal = new bytes[](n);
        proof.entitlement = new bytes[](n);
        proof.terminal[n - 1] = leafO;
        proof.entitlement[n - 1] = leafE;
        proof.terminal[n - 2] = branch;
        proof.entitlement[n - 2] = branch;
        if (common != 0) {
            bytes memory extension = _node(_path(keyO, 0, common, false), abi.encodePacked(keccak256(branch)));
            proof.terminal[0] = extension;
            proof.entitlement[0] = extension;
        }
        root = keccak256(proof.terminal[0]);
    }

    function _node(bytes memory key, bytes memory value) internal pure returns (bytes memory) {
        bytes[] memory fields = new bytes[](2);
        fields[0] = RLP.encode(key);
        fields[1] = RLP.encode(value);
        return RLP.encode(fields);
    }

    function _nibble(bytes32 key, uint256 pos) private pure returns (uint8) {
        return uint8(key[pos / 2]) >> (pos % 2 == 0 ? 4 : 0) & 15;
    }

    function _path(bytes32 key, uint256 start, uint256 end, bool leaf) internal pure returns (bytes memory path) {
        uint256 n = end - start;
        path = new bytes(1 + n / 2);
        path[0] = bytes1(uint8((leaf ? 2 : 0) + n % 2) << 4);
        if (n % 2 == 1) path[0] |= bytes1(_nibble(key, start++));
        for (uint256 i = 1; start < end; start += 2) {
            path[i++] = bytes1((_nibble(key, start) << 4) | _nibble(key, start + 1));
        }
    }
}

/// @dev Covers mapped asset custody, historical Outbox roots, retirement and one-time refunds.
contract FreshERC20BridgeTest is AssetLifecycleFixture {
    bytes32 private constant ethereum = bytes32(uint256(1));
    bytes32 private constant metis = bytes32(uint256(2));
    AssetSourceFixture private constant hub = AssetSourceFixture(address(0x1030));
    AssetSourceFixture private constant outbox = AssetSourceFixture(L2_OUTBOX);
    AssetTargetFixture private constant l1 = AssetTargetFixture(address(0x1060));
    AssetTargetFixture private constant l2 = AssetTargetFixture(L2_BRIDGE_DISPATCHER);
    AssetMappingRegistry private l1Registry;
    AssetMappingRegistry private l2Registry;
    L1BridgeEscrow private escrow;
    DevelopmentMETIS private metisToken;
    DevelopmentERC20 private original;
    BridgedERC20 private representation;
    ERC20Mapping private mappingConfig;
    bytes32 private asset;
    bytes private l1Args;
    address private constant refundRecipient = address(0x900);
    uint256 private constant amount = 123456789;

    function setUp() external {
        metisToken = DevelopmentMETIS(deployCode("DevelopmentMETIS", abi.encode(address(this), 4 * amount)));
        l1Registry = AssetMappingRegistry(
            deployCode(
                "AssetMappingRegistry.sol:AssetMappingRegistry",
                abi.encode(address(this), ethereum, metis, true, address(metisToken), address(hub), address(l1))
            )
        );
        l2Registry = AssetMappingRegistry(
            deployCode(
                "AssetMappingRegistry.sol:AssetMappingRegistry",
                abi.encode(address(this), ethereum, metis, false, address(metisToken), address(outbox), address(l2))
            )
        );
        escrow = L1BridgeEscrow(
            deployCode("L1BridgeEscrow.sol:L1BridgeEscrow", abi.encode(address(hub), address(l1), address(metisToken)))
        );
        original = DevelopmentERC20(
            deployCode("DevelopmentERC20.sol:DevelopmentERC20", abi.encode("Test", "TT", address(this)))
        );
        asset = keccak256(abi.encode(keccak256("METIS_ASSET_ID_V1"), ethereum, uint8(1), address(original)));
        representation = deployStandardToken(vm, asset, address(original), "Test", "TT", 6);
        ERC20Adapter a1 = new ERC20Adapter(l1Registry);
        ERC20Adapter a2 = new ERC20Adapter(l2Registry);
        mappingConfig = ERC20Mapping(
            ethereum,
            metis,
            asset,
            1,
            1,
            1,
            address(original),
            address(representation),
            address(a1),
            address(a2),
            address(original).codehash,
            address(representation).codehash,
            address(a1).codehash,
            address(a2).codehash,
            6,
            3,
            address(escrow)
        );
        B.SourceDomain memory e2m = B.SourceDomain(
            block.chainid, ethereum, block.chainid, metis, bytes32(uint256(3)), 1, B.Direction.EthereumToMetis
        );
        B.SourceDomain memory m2e = B.SourceDomain(
            block.chainid, metis, block.chainid, ethereum, bytes32(uint256(4)), 1, B.Direction.MetisToEthereum
        );
        deployCodeTo("AssetSourceFixture", abi.encode(e2m, l1Registry, escrow), address(hub));
        deployCodeTo("AssetSourceFixture", abi.encode(m2e, l2Registry, escrow), address(outbox));
        deployCodeTo("AssetTargetFixture", abi.encode(e2m, l2Registry, escrow), address(l2));
        l1Args = abi.encode(m2e, l1Registry, escrow);
        l1Registry.register(mappingConfig);
        l2Registry.register(mappingConfig);
        deployCodeTo(
            "TransparentUpgradeableProxy.sol:TransparentUpgradeableProxy",
            abi.encode(deployCode("AssetTargetFixture", l1Args), address(this), abi.encodeCall(l1.prepare, (asset, 1))),
            address(l1)
        );
        l2.prepare(asset, 1);
        hub.enable(asset, 1, l2Registry.route(asset, 1).commitment);
        outbox.enable(asset, 1, l1Registry.route(asset, 1).commitment);
    }

    function _upgradeReceiver() private {
        address admin = address(uint160(uint256(vm.load(address(l1), ERC1967Utils.ADMIN_SLOT))));
        address replacement = deployCode("AssetTargetFixture", l1Args);
        ProxyAdmin(admin).upgradeAndCall(ITransparentUpgradeableProxy(address(l1)), replacement, "");
        assertEq(address(uint160(uint256(vm.load(address(l1), ERC1967Utils.IMPLEMENTATION_SLOT)))), replacement);
    }

    function _send(AssetSourceFixture source) private returns (bytes memory raw, bytes32 id) {
        (bytes32 domain,, B.SourceFee memory fee) = source.quoteAssetFee(asset, mappingConfig.version);
        B.AssetTransfer memory transfer =
            B.AssetTransfer(asset, mappingConfig.version, source.direction(), amount, address(this), refundRecipient);
        (, uint64 nonce) = source.checkpoint();
        raw = abi.encode(
            B.Envelope(domain, nonce, address(this), B.MessageType.AssetTransfer, fee, abi.encode(transfer))
        );
        bool native = address(source) == address(hub) ? mappingConfig.assetType == 2 : mappingConfig.assetType == 3;
        id = source.sendAsset{value: fee.amountWei + (native ? amount : 0)}(
            asset, mappingConfig.version, amount, address(this), refundRecipient, domain, fee.feeVersion
        );
    }

    function _registerNative(bool eth) private {
        (bool deployed,) = address(0x4e59b44847b379578588920cA78FbF26c0B4956C)
            .call(abi.encodePacked(keccak256("Metis.NativeTransfer.v1"), type(NativeTransfer).creationCode));
        assertTrue(deployed);
        mappingConfig.assetType = eth ? 2 : 3;
        mappingConfig.representationKind = eth ? 3 : 4;
        mappingConfig.decimals = 18;
        mappingConfig.l1Token = eth ? address(0) : address(metisToken);
        mappingConfig.l1TokenCode = eth ? bytes32(0) : address(metisToken).codehash;
        mappingConfig.l2Token = eth ? L2_ETH : L2_NATIVE_RESERVE;
        if (eth) {
            deployCodeTo("L2BridgeETH", L2_ETH);
        } else {
            deployCodeTo("L2NativeReserve", L2_NATIVE_RESERVE);
            vm.deal(L2_NATIVE_RESERVE, 4 * amount);
            metisToken.transfer(address(escrow), amount);
        }
        mappingConfig.l2TokenCode = mappingConfig.l2Token.codehash;
        asset = keccak256(
            abi.encode(keccak256("METIS_ASSET_ID_V1"), ethereum, mappingConfig.assetType, mappingConfig.l1Token)
        );
        mappingConfig.assetId = asset;
        l1Registry.register(mappingConfig);
        l2Registry.register(mappingConfig);
        l1.prepare(asset, 1);
        l2.prepare(asset, 1);
        hub.enable(asset, 1, l2Registry.route(asset, 1).commitment);
        outbox.enable(asset, 1, l1Registry.route(asset, 1).commitment);
    }

    function testETHRepricedRetiredDeposit() external {
        _registerNative(true);
        hub.setFees(1, 1, 1, 50000);
        (bytes memory raw, bytes32 id) = _send(hub);
        assertEq(address(escrow).balance, amount);
        _refundRepricedDeposit(hub, l1, l2, raw, id);
        assertEq(refundRecipient.balance, amount);
        assertEq(address(escrow).balance, 0);
        assertEq(L2BridgeETH(L2_ETH).totalSupply(), 0);
    }

    function testMETISRepricedRetiredDeposit() external {
        _registerNative(false);
        metisToken.approve(address(escrow), amount);
        hub.setFees(1, 1, 1, 50000);
        (bytes memory raw, bytes32 id) = _send(hub);
        assertEq(escrow.lockedPrincipal(address(metisToken)), 2 * amount);
        _refundRepricedDeposit(hub, l1, l2, raw, id);
        assertEq(metisToken.balanceOf(refundRecipient), amount);
        assertEq(escrow.lockedPrincipal(address(metisToken)), amount);
        assertEq(L2_NATIVE_RESERVE.balance, 4 * amount);
        assertEq(metisToken.totalSupply(), 4 * amount);
    }

    function testETHNativeValueAndHistoricalBurnRelease() external {
        _registerNative(true);
        bytes32 domain = hub.sourceDomain();
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        hub.sendAsset{value: amount}(asset, 1, amount, address(this), refundRecipient, domain, 1);
        vm.expectRevert(AssetMappingRegistry.InvalidMapping.selector);
        hub.sendAsset{value: amount + 13}(asset, 1, amount, address(this), nativeTransferAddress(), domain, 1);
        (bytes memory raw,) = _send(hub);
        assertEq(address(escrow).balance, amount);
        _repriceDeposit(hub, outbox, asset);
        _deliver(hub, l2, raw);
        assertEq(l2.earned(), 13);
        L2BridgeETH(L2_ETH).approve(address(outbox), amount);
        (raw,) = _send(outbox);
        assertEq(L2BridgeETH(L2_ETH).totalSupply(), 0);
        uint256 before = address(this).balance;
        _deliver(outbox, l1, raw);
        _deliver(outbox, l1, raw);
        assertEq(address(this).balance, before + amount);
        assertEq(address(escrow).balance, 0);
    }

    /// @dev Check the historical Outbox tree opening with the shared proof verifier.
    function verifyTree(bytes32 root, GenericDelivery.RootIdentity calldata r, OutboxStorage.Proof calldata p)
        external
        pure
    {
        OutboxStorage.verify(root, r, p);
    }

    function testOpensSealedAndCurrentEpochs() external {
        original.approve(address(escrow), 4 * amount);
        bytes32 domain = hub.sourceDomain();
        bytes32 instance = hub.outboxInstance();
        for (uint256 i; i < 3; ++i) {
            hub.sendAsset{value: 13}(asset, 1, amount, address(this), refundRecipient, domain, 1);
        }
        (bytes32 full, uint64 fullCount) = hub.checkpoint();
        assertEq(fullCount, 3);
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        hub.sealedRoot(domain, 0);
        vm.roll(block.number + 1);
        hub.sendAsset{value: 13}(asset, 1, amount, address(this), refundRecipient, domain, 1);
        (bytes32 current, uint64 count) = hub.checkpoint();
        bytes32 sealedEpoch = hub.sealedRoot(domain, 0);
        assertEq(sealedEpoch, full);
        assertEq(hub.sourceDomain(), domain);
        assertEq(hub.outboxInstance(), instance);
        assertEq(count, 4);
        bytes32 base = keccak256(abi.encode(keccak256("METIS_OUTBOX_TREE_V1"), domain));
        uint256 packed = uint256(vm.load(address(hub), base));
        assertEq(packed, (uint256(4) << 64) | 3);
        for (uint64 epoch; epoch < 2; ++epoch) {
            bytes32 slot =
                epoch == 0 ? keccak256(abi.encode(uint64(0), uint256(base) + 35)) : bytes32(uint256(base) + 2);
            bytes32 treeRoot = vm.load(address(hub), slot);
            assertEq(treeRoot, epoch == 0 ? sealedEpoch : current);
            (bytes32 storageRoot, EntitlementProof memory opens) =
                _twoLeaves(keccak256(abi.encode(base)), packed, keccak256(abi.encode(slot)), uint256(treeRoot));
            OutboxStorage.Proof memory proof = OutboxStorage.Proof(opens.terminal, opens.entitlement);
            GenericDelivery.RootIdentity memory r = GenericDelivery.RootIdentity(
                domain, instance, 1, 3, epoch, epoch * 3, epoch == 0 ? 3 : 1, epoch == 0 ? 3 : 4, treeRoot
            );
            this.verifyTree(storageRoot, r, proof);
            r.sourceDomain = keccak256("foreign domain");
            vm.expectRevert(StateProof.InvalidProof.selector);
            this.verifyTree(storageRoot, r, proof);
        }
    }

    function testMETISNativeLockRefundUsesOriginalLock() external {
        _registerNative(false);
        bytes32 domain = outbox.sourceDomain();
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        outbox.sendAsset{value: 13}(asset, 1, amount, address(this), refundRecipient, domain, 1);
        (bytes memory raw, bytes32 id) = _send(outbox);
        assertEq(L2_NATIVE_RESERVE.balance, 5 * amount);
        _repriceDeposit(hub, outbox, asset);
        bytes32 commitment = l2Registry.route(asset, 1).commitment;
        assertEq(
            outbox.sourceAssetCommitment(id),
            keccak256(
                abi.encode(
                    keccak256("METIS_SOURCE_ASSET_V1"),
                    id,
                    domain,
                    uint64(0),
                    asset,
                    uint32(1),
                    commitment,
                    AssetOperation.Lock,
                    amount,
                    refundRecipient
                )
            )
        );
        bytes32 originalInstance = outbox.outboxInstance();
        (bytes32 firstRoot,) = outbox.checkpoint();
        _enableSuccessor();
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        outbox.close(asset, 1, 1);
        outbox.close(asset, 1, 2);
        bytes32 closure = vm.load(address(outbox), closureSlot(domain, asset, 1));
        l1.retire(
            RetirementBoundary(domain, originalInstance, asset, 1, commitment, B.Direction.MetisToEthereum, 1), closure
        );
        (bytes memory newRaw, bytes32 newID) = _send(outbox);
        assertNotEq(newID, id);
        (bytes32 currentRoot, uint64 count) = outbox.checkpoint();
        assertEq(count, 2);
        GenericDelivery.RootIdentity memory r =
            GenericDelivery.RootIdentity(domain, originalInstance, 1, 3, 0, 0, 2, 2, currentRoot);
        bytes32[] memory aux = new bytes32[](32);
        for (uint256 i = 1; i < 32; ++i) aux[i] = Hashes.efficientKeccak256(aux[i - 1], aux[i - 1]);
        aux[0] = B.leaf(raw);
        l1.execute(r, newRaw, aux);
        assertEq(metisToken.balanceOf(address(this)), 4 * amount);
        r.root = firstRoot;
        r.epochCount = 1;
        r.rootGlobalCount = 1;
        aux[0] = 0;
        l1.execute(r, raw, aux);
        assertEq(metisToken.balanceOf(address(escrow)), 0);
        RefundEntitlement memory entitlement =
            RefundEntitlement(domain, id, asset, 1, amount, refundRecipient, outbox.sourceAssetCommitment(id), closure);
        (bytes32 root, EntitlementProof memory proof) = _opening(l1, id);
        l2.refund(raw, entitlement, root, proof);
        assertEq(L2_NATIVE_RESERVE.balance, 5 * amount);
        assertEq(refundRecipient.balance, amount);
        assertTrue(l2.refundPaid(id));
    }

    function testPrincipalRoundTripAndRealSpenders() external {
        uint256 starting = original.balanceOf(address(this));
        original.approve(address(hub), amount);
        bytes32 hubDomain = hub.sourceDomain();
        vm.expectRevert();
        hub.sendAsset{value: 13}(asset, 1, amount, address(this), refundRecipient, hubDomain, 1);
        (, uint64 count) = hub.checkpoint();
        assertEq(count, 0);
        original.approve(address(escrow), amount);
        (bytes memory deposit, bytes32 id) = _send(hub);
        assertEq(original.balanceOf(address(escrow)), amount);
        assertEq(escrow.lockedPrincipal(address(original)), amount);
        _deliver(hub, l2, deposit);
        _deliver(hub, l2, deposit);
        assertEq(l2.earned(), 13);
        assertEq(uint256(l2.messageStatus(id)), uint256(MessageState.Status.Succeeded));
        assertEq(representation.balanceOf(address(this)), amount);
        assertEq(representation.totalSupply(), amount);
        representation.approve(mappingConfig.l2Adapter, amount);
        bytes32 sourceDomain = outbox.sourceDomain();
        vm.expectRevert();
        outbox.sendAsset{value: 13}(asset, 1, amount, address(this), refundRecipient, sourceDomain, 1);
        representation.approve(address(outbox), amount);
        (bytes memory withdrawal,) = _send(outbox);
        assertEq(representation.allowance(address(this), address(outbox)), 0);
        assertEq(representation.totalSupply(), 0);
        _deliver(outbox, l1, withdrawal);
        _deliver(outbox, l1, withdrawal);
        assertEq(original.balanceOf(address(this)), starting);
        assertEq(escrow.lockedPrincipal(address(original)), 0);
        assertEq(original.balanceOf(address(escrow)), 0);
    }

    function testDisabledAssetInBothDirectionsAcrossRangesAndRoots() external {
        original.approve(address(escrow), 2 * amount);
        _deliverPair(hub, l2, ERC20(address(representation)));
        representation.approve(address(outbox), 2 * amount);
        _deliverPair(outbox, l1, original);
        assertEq(original.balanceOf(address(escrow)), 0);
        assertEq(representation.totalSupply(), 0);
    }

    function _deliverPair(AssetSourceFixture source, AssetTargetFixture target, ERC20 token) private {
        (bytes memory a, bytes32 idA) = _send(source);
        (GenericDelivery.RootIdentity memory first, bytes32[] memory siblings) = _deliveryProof(source, a);
        source.setBaseFee(29);
        (bytes memory b, bytes32 idB) = _send(source);
        (GenericDelivery.RootIdentity memory both, bytes32[] memory second) = _deliveryProof(source, b);
        second[0] = B.leaf(a);
        uint256 beforeBalance = token.balanceOf(address(this));
        target.restrictMessage(idA, true);
        for (uint256 mode; mode < 2; ++mode) {
            uint256 snapshot = vm.snapshotState();
            GenericDelivery.ExecutionBatch memory batch;
            batch.roots = new GenericDelivery.RootInput[](mode + 1);
            batch.ranges = new GenericDelivery.MessageRange[](mode + 1);
            batch.roots[mode] = GenericDelivery.RootInput(both, abi.encode(both.root));
            if (mode == 0) {
                bytes[] memory raws = new bytes[](2);
                (raws[0], raws[1]) = (a, b);
                bytes32[] memory tail = new bytes32[](31);
                for (uint256 i; i < 31; ++i) tail[i] = siblings[i + 1];
                batch.ranges[0] = GenericDelivery.MessageRange(0, 0, raws, tail);
            } else {
                batch.roots[0] = GenericDelivery.RootInput(first, abi.encode(first.root));
                bytes[] memory left = new bytes[](1);
                bytes[] memory right = new bytes[](1);
                left[0] = a;
                right[0] = b;
                batch.ranges[0] = GenericDelivery.MessageRange(0, 0, left, siblings);
                batch.ranges[1] = GenericDelivery.MessageRange(1, 1, right, second);
            }
            batch.ranges[0].auxiliaryHashes[0] ^= bytes32(uint256(1));
            vm.expectRevert(EpochIMT.InvalidRange.selector);
            _submitPair(target, batch);
            assertEq(uint8(target.messageStatus(idB)), 0);
            assertEq(token.balanceOf(address(this)), beforeBalance);
            batch.ranges[0].auxiliaryHashes[0] ^= bytes32(uint256(1));
            _submitPair(target, batch);
            for (uint256 i; i < batch.roots.length; ++i) batch.roots[i].authenticationEvidence = "";
            _submitPair(target, batch);
            assertEq(uint8(target.messageStatus(idA)), 3);
            assertEq(uint8(target.messageStatus(idB)), 1);
            assertEq(vm.load(address(target), entitlementSlot(idA)), 0);
            assertEq(token.balanceOf(address(this)), beforeBalance + amount);
            assertEq(target.earned(), address(target) == address(l2) ? 29 : 0);
            target.restrictMessage(idA, false);
            _submitPair(target, batch);
            _submitPair(target, batch);
            assertEq(uint8(target.messageStatus(idA)), 1);
            assertEq(token.balanceOf(address(this)), beforeBalance + 2 * amount);
            assertEq(target.earned(), address(target) == address(l2) ? 42 : 0);
            if (mode == 0) assertTrue(vm.revertToState(snapshot));
        }
    }

    function _submitPair(AssetTargetFixture target, GenericDelivery.ExecutionBatch memory batch) private {
        if (batch.roots.length == 1) target.executeRange(batch.roots[0], batch.ranges[0]);
        else target.executeMessages(batch);
    }

    function testAssetDeliveryErrorsRemainRetryableAfterRelease() external {
        original.approve(address(escrow), amount);
        (bytes memory raw, bytes32 id) = _send(hub);
        (GenericDelivery.RootIdentity memory root, bytes32[] memory aux) = _deliveryProof(hub, raw);
        l2.restrictMessage(id, true);
        l2.execute(root, raw, aux);
        assertEq(representation.totalSupply(), 0);
        l2.restrictMessage(id, false);
        vm.mockCallRevert(
            address(representation), abi.encodeWithSelector(representation.mintBridgeAsset.selector), hex"abcd"
        );
        vm.expectRevert(bytes(hex"abcd"));
        l2.execute(root, raw, aux);
        assertEq(uint8(l2.messageStatus(id)), 0);
        assertEq(l2.earned(), 0);
        assertEq(vm.load(address(l2), entitlementSlot(id)), 0);
        vm.clearMockedCalls();
        l2.execute(root, raw, aux);
        assertEq(representation.totalSupply(), amount);
        assertEq(l2.earned(), 13);

        representation.approve(address(outbox), amount);
        (raw, id) = _send(outbox);
        (root, aux) = _deliveryProof(outbox, raw);
        l1.restrictMessage(id, true);
        l1.execute(root, raw, aux);
        assertEq(original.balanceOf(address(escrow)), amount);
        l1.restrictMessage(id, false);
        deal(address(original), address(escrow), 0);
        vm.expectRevert();
        l1.execute(root, raw, aux);
        assertEq(uint8(l1.messageStatus(id)), 0);
        assertEq(vm.load(address(l1), entitlementSlot(id)), 0);
        assertEq(escrow.lockedPrincipal(address(original)), amount);
        deal(address(original), address(escrow), amount);
        l1.execute(root, raw, aux);
        assertEq(uint8(l1.messageStatus(id)), 1);
        assertEq(escrow.lockedPrincipal(address(original)), 0);
    }

    function testRetiredDepositRefundAndReplay() external {
        _retiredDepositRefundAndReplay(false);
    }

    function testDisabledRetiredDepositRefundAndReplay() external {
        _retiredDepositRefundAndReplay(true);
    }

    function _retiredDepositRefundAndReplay(bool disabled) private {
        original.approve(address(escrow), amount);
        (bytes memory raw, bytes32 id) = _send(hub);
        if (disabled) {
            l2.restrictMessage(id, true);
            _deliver(hub, l2, raw);
            assertEq(uint8(l2.messageStatus(id)), 3);
            assertEq(vm.load(address(l2), entitlementSlot(id)), bytes32(0));
            assertEq(l2.earned(), 0);
            assertEq(original.balanceOf(address(escrow)), amount);
        }
        bytes32 domain = hub.sourceDomain();
        bytes32 commitment = l1Registry.route(asset, 1).commitment;
        hub.close(asset, 1, 0);
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        hub.sendAsset{value: 13}(asset, 1, 1, address(this), refundRecipient, domain, 1);
        RetirementBoundary memory b =
            RetirementBoundary(domain, hub.outboxInstance(), asset, 1, commitment, B.Direction.EthereumToMetis, 1);
        bytes32 closure = vm.load(address(hub), closureSlot(domain, asset, 1));
        assertEq(closure, boundaryID(b));
        l2.pause();
        vm.warp(block.timestamp + 30 days);
        _deliver(hub, l2, raw);
        assertEq(uint256(l2.messageStatus(id)), disabled ? 3 : 0);
        assertEq(vm.load(address(l2), entitlementSlot(id)), bytes32(0));
        assertEq(l2.earned(), 0);
        RefundEntitlement memory entitlement =
            RefundEntitlement(domain, id, asset, 1, amount, refundRecipient, hub.sourceAssetCommitment(id), closure);
        EntitlementProof memory absent = EntitlementProof(new bytes[](0), new bytes[](0));
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        l1.refund(raw, entitlement, keccak256(hex"80"), absent);
        assertFalse(l1.refundPaid(id));
        assertEq(original.balanceOf(refundRecipient), 0);
        b.closeSourceNonce = 2;
        vm.expectRevert(GenericDelivery.InvalidDelivery.selector);
        l2.retire(b, closure);
        b.closeSourceNonce = 1;
        l2.retire(b, closure);
        _deliver(hub, l2, raw);
        _deliver(hub, l2, raw);
        assertEq(l2.earned(), 13);
        assertEq(representation.totalSupply(), 0);
        assertEq(uint256(l2.messageStatus(id)), uint256(MessageState.Status.Failed));
        assertEq(vm.load(address(l2), entitlementSlot(id)), refundCommitment(entitlement));
        assertEq(l2.retirementCutoff(asset, 1), 1);
        vm.expectRevert(MessageState.MessageAlreadyTerminal.selector);
        l2.restrictMessage(id, false);
        _rejectInvalidRefund(l1, raw, entitlement);
        (bytes32 root, EntitlementProof memory proof) = _opening(l2, id);
        entitlement.refundRecipient = address(this);
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        l1.refund(raw, entitlement, root, proof);
        entitlement.refundRecipient = refundRecipient;
        l1.pause();
        deal(address(original), address(escrow), 0);
        vm.expectRevert();
        l1.refund(raw, entitlement, root, proof);
        assertFalse(l1.refundPaid(id));
        assertEq(escrow.lockedPrincipal(address(original)), amount);
        deal(address(original), address(escrow), amount);
        l1.refund(raw, entitlement, root, proof);
        assertTrue(l1.refundPaid(id));
        assertEq(original.balanceOf(refundRecipient), amount);
        assertEq(original.balanceOf(address(escrow)), 0);
        if (disabled) {
            _upgradeReceiver();
            assertTrue(l1.refundPaid(id));
            assertTrue(l1.deliveryPaused());
        }
        vm.expectRevert(GenericDelivery.InvalidDelivery.selector);
        l1.refund(raw, entitlement, root, proof);
        assertEq(original.balanceOf(refundRecipient), amount);
    }

    function testRetiredWithdrawalRestoresOnlyOriginalBurn() external {
        _retiredWithdrawalRestoresOnlyOriginalBurn(false);
    }

    function testDisabledRetiredWithdrawalRestoresOnlyOriginalBurn() external {
        _retiredWithdrawalRestoresOnlyOriginalBurn(true);
    }

    function _retiredWithdrawalRestoresOnlyOriginalBurn(bool disabled) private {
        original.approve(address(escrow), amount);
        (bytes memory deposit,) = _send(hub);
        _deliver(hub, l2, deposit);
        representation.approve(address(outbox), amount);
        (bytes memory raw, bytes32 id) = _send(outbox);
        if (disabled) {
            l1.restrictMessage(id, true);
            _deliver(outbox, l1, raw);
            assertEq(uint8(l1.messageStatus(id)), 3);
            assertEq(vm.load(address(l1), entitlementSlot(id)), bytes32(0));
            assertEq(l1.earned(), 0);
            assertEq(original.balanceOf(address(escrow)), amount);
        }
        _enableSuccessor();
        outbox.close(asset, 1, 2);
        bytes32 domain = outbox.sourceDomain();
        bytes32 closure = vm.load(address(outbox), closureSlot(domain, asset, 1));
        l1.retire(
            RetirementBoundary(
                domain,
                outbox.outboxInstance(),
                asset,
                1,
                l2Registry.route(asset, 1).commitment,
                B.Direction.MetisToEthereum,
                1
            ),
            closure
        );
        _deliver(outbox, l1, raw);
        assertEq(uint256(l1.messageStatus(id)), uint256(MessageState.Status.Failed));
        assertEq(original.balanceOf(address(escrow)), amount);
        RefundEntitlement memory entitlement =
            RefundEntitlement(domain, id, asset, 1, amount, refundRecipient, outbox.sourceAssetCommitment(id), closure);
        assertEq(l1.retirementCutoff(asset, 1), 1);
        vm.expectRevert(MessageState.MessageAlreadyTerminal.selector);
        l1.restrictMessage(id, false);
        if (disabled) {
            _upgradeReceiver();
            assertEq(uint256(l1.messageStatus(id)), 2);
            assertEq(vm.load(address(l1), entitlementSlot(id)), refundCommitment(entitlement));
            assertEq(l1.retirementCutoff(asset, 1), 1);
            assertFalse(l2.refundPaid(id));
            vm.recordLogs();
            _deliver(outbox, l1, raw);
            assertEq(vm.getRecordedLogs().length, 0);
            assertEq(l1.earned(), 0);
        }
        _rejectInvalidRefund(l2, raw, entitlement);
        (bytes32 root, EntitlementProof memory proof) = _opening(l1, id);
        (bytes32 wrongRoot, EntitlementProof memory wrong) = _twoLeaves(
            keccak256(abi.encode(messageStatusSlot(id))),
            uint256(MessageState.Status.Succeeded),
            keccak256(abi.encode(entitlementSlot(id))),
            uint256(refundCommitment(entitlement))
        );
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        l2.refund(raw, entitlement, wrongRoot, wrong);
        assertFalse(l2.refundPaid(id));
        l2.refund(raw, entitlement, root, proof);
        assertEq(representation.balanceOf(refundRecipient), amount);
        assertEq(representation.totalSupply(), amount);
        assertEq(original.balanceOf(address(escrow)), amount);
        vm.expectRevert(GenericDelivery.InvalidDelivery.selector);
        l2.refund(raw, entitlement, root, proof);
    }

    function _rejectInvalidRefund(AssetTargetFixture payer, bytes memory raw, RefundEntitlement memory entitlement)
        private
    {
        bytes32 id = entitlement.messageID;
        bytes32 terminal = keccak256(abi.encode(keccak256(abi.encode(id, uint256(0)))));
        bytes32 key = keccak256(abi.encode(entitlementSlot(id)));
        // A one-leaf trie proves Failed and non-membership of the entitlement
        // against exactly the same storage root in both directions.
        bytes[] memory leaf = new bytes[](1);
        leaf[0] = _node(_path(terminal, 0, 64, true), RLP.encode(uint256(2)));
        bytes32 root = keccak256(leaf[0]);
        EntitlementProof memory proof = EntitlementProof(leaf, leaf);
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        payer.refund(raw, entitlement, root, proof);
        assertFalse(payer.refundPaid(id));
        (root, proof) = _twoLeaves(terminal, 3, key, uint256(refundCommitment(entitlement)));
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        payer.refund(raw, entitlement, root, proof);
        (root, proof) = _twoLeaves(terminal, 2, key, 1);
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        payer.refund(raw, entitlement, root, proof);

        // Even a matching proof cannot rewrite the source amount or recipient.
        entitlement.amount++;
        (root, proof) = _twoLeaves(terminal, 2, key, uint256(refundCommitment(entitlement)));
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        payer.refund(raw, entitlement, root, proof);
        entitlement.amount--;
        entitlement.refundRecipient = address(this);
        (root, proof) = _twoLeaves(terminal, 2, key, uint256(refundCommitment(entitlement)));
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        payer.refund(raw, entitlement, root, proof);
        entitlement.refundRecipient = refundRecipient;

        B.Envelope memory generic = abi.decode(raw, (B.Envelope));
        generic.messageType = B.MessageType.GenericCall;
        generic.payload = abi.encode(B.GenericCall(address(this), "", generic.sourceFee.serviceGasUnits));
        (root, proof) = _twoLeaves(terminal, 2, key, uint256(refundCommitment(entitlement)));
        vm.expectRevert(B.InvalidEnvelope.selector);
        payer.refund(abi.encode(generic), entitlement, root, proof);
        assertFalse(payer.refundPaid(id));
    }

    function _enableSuccessor() private {
        mappingConfig.version = 2;
        ERC20Adapter replacement = new ERC20Adapter(l2Registry);
        mappingConfig.l2Adapter = address(replacement);
        mappingConfig.l2AdapterCode = address(replacement).codehash;
        l2Registry.register(mappingConfig);
        l1Registry.register(mappingConfig);
        l1.prepare(asset, 2);
        outbox.enable(asset, 2, l1Registry.route(asset, 2).commitment);
    }

    function testUpgradePreservesAllowanceCustodyAndInFlightDeposit() external {
        original.approve(address(escrow), 2 * amount);
        (bytes memory deposit,) = _send(hub);
        representation.approve(address(outbox), amount);
        bytes32 oldCommitment = l2Registry.route(asset, 1).commitment;
        _enableSuccessor();
        assertEq(l1Registry.route(asset, 2).commitment, l2Registry.route(asset, 2).commitment);
        assertNotEq(l2Registry.route(asset, 2).commitment, oldCommitment);
        outbox.close(asset, 1, 2);
        _deliver(hub, l2, deposit);
        assertEq(representation.balanceOf(address(this)), amount);
        assertEq(original.allowance(address(this), address(escrow)), amount);
        assertEq(representation.allowance(address(this), address(outbox)), amount);
        assertEq(escrow.lockedPrincipal(address(original)), amount);
        (bytes memory withdrawal,) = _send(outbox);
        _deliver(outbox, l1, withdrawal);
        assertEq(representation.totalSupply(), 0);
        assertEq(representation.allowance(address(this), address(outbox)), 0);
        assertEq(escrow.lockedPrincipal(address(original)), 0);
        assertEq(original.balanceOf(address(escrow)), 0);
    }

    function testEscrowRejectsInexactTokenReceipts() external {
        TransferFeeFixture feeToken = new TransferFeeFixture();
        feeToken.approve(address(escrow), 10);
        AssetDisposition memory ctx = AssetDisposition(
            bytes32(uint256(7)),
            hub.sourceDomain(),
            0,
            l1Registry.route(asset, 1).commitment,
            AssetOperation.Lock,
            address(feeToken),
            address(this),
            10,
            address(this),
            refundRecipient
        );
        vm.mockCall(
            address(hub), abi.encodeWithSignature("activeAssetDisposition()"), abi.encode(keccak256(abi.encode(ctx)))
        );
        vm.prank(address(hub));
        vm.expectRevert(InvalidAssetDisposition.selector);
        escrow.lockERC20(ctx);
        assertEq(feeToken.balanceOf(address(this)), 100);
        assertEq(feeToken.balanceOf(address(escrow)), 0);
        assertEq(feeToken.allowance(address(this), address(escrow)), 10);
        assertEq(escrow.lockedPrincipal(address(feeToken)), 0);
    }

    function testMappingBindsActualCustody() external {
        mappingConfig.version = 2;
        mappingConfig.l1Escrow = address(1);
        vm.expectRevert(AssetMappingRegistry.InvalidMapping.selector);
        l1Registry.register(mappingConfig);
    }

    function testFirstRegistrationRequiresCanonicalDeployment() external {
        DevelopmentERC20 underlying =
            DevelopmentERC20(deployCode("DevelopmentERC20", abi.encode("USD", "USD", address(this))));
        bytes32 newAsset =
            keccak256(abi.encode(keccak256("METIS_ASSET_ID_V1"), ethereum, uint8(1), address(underlying)));
        mappingConfig.assetId = newAsset;
        mappingConfig.l1Token = address(underlying);
        BridgedERC20 wrong =
            BridgedERC20(deployCode("BridgedERC20", abi.encode(address(underlying), "USD", "USD", uint8(6))));
        mappingConfig.l2Token = address(wrong);
        mappingConfig.l2TokenCode = address(wrong).codehash;
        vm.expectRevert(AssetMappingRegistry.InvalidMapping.selector);
        l2Registry.register(mappingConfig);
        assertEq(l2Registry.standardRepresentation(newAsset), address(0));
        assertEq(l2Registry.latestVersion(newAsset), 0);
        assertEq(l2Registry.representedAsset(address(wrong)), bytes32(0));
        BridgedERC20 standard = deployStandardToken(vm, newAsset, address(underlying), "USD", "USD", 6);
        assertEq(address(standard).codehash, address(wrong).codehash);
        mappingConfig.l2Token = address(standard);
        l2Registry.register(mappingConfig);
        assertEq(l2Registry.standardRepresentation(newAsset), address(standard));
    }

    function testOrdinaryVersionCannotRebindEvenToCanonicalDeployment() external {
        BridgedERC20 second = deployStandardToken(vm, asset, address(original), "Second", "T2", 6);
        mappingConfig.version = 2;
        mappingConfig.l2Token = address(second);
        mappingConfig.l2TokenCode = address(second).codehash;
        vm.expectRevert(AssetMappingRegistry.InvalidMapping.selector);
        l2Registry.register(mappingConfig);
        assertEq(l2Registry.latestVersion(asset), 1);
        assertEq(l2Registry.standardRepresentation(asset), address(representation));
        assertEq(l1Registry.standardRepresentation(asset), address(0));
    }

    function testTwoChainsMustMatchEntireDescriptor() external {
        mappingConfig.version = 2;
        l1Registry.register(mappingConfig);
        ERC20Adapter replacement = new ERC20Adapter(l2Registry);
        mappingConfig.l2Adapter = address(replacement);
        mappingConfig.l2AdapterCode = address(replacement).codehash;
        l2Registry.register(mappingConfig);
        l2.prepare(asset, 2);
        bytes32 remote = l2Registry.route(asset, 2).commitment;
        assertTrue(remote != l1Registry.route(asset, 2).commitment);
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        hub.enable(asset, 2, remote);
        l1.prepare(asset, 2);
        bytes32 l1Commitment = l1Registry.route(asset, 2).commitment;
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        outbox.enable(asset, 2, l1Commitment);
    }

    function testCloseRedemptionRequiresEquivalentOpenPath() external {
        bytes32 domain = outbox.sourceDomain();
        vm.expectRevert(AssetMappingRegistry.InvalidMapping.selector);
        outbox.close(asset, 1, 2);
        mappingConfig.version = 2;
        l2Registry.register(mappingConfig);
        l1Registry.register(mappingConfig);
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        outbox.close(asset, 1, 2);
        l1.prepare(asset, 2);
        outbox.enable(asset, 2, l1Registry.route(asset, 2).commitment);
        outbox.close(asset, 1, 2);
        assertTrue(vm.load(address(outbox), closureSlot(domain, asset, 1)) != bytes32(0));
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        outbox.close(asset, 2, 1);
    }

    function testRetirementPreservesDeliveredOutcome() external {
        original.approve(address(escrow), amount);
        (bytes memory raw, bytes32 id) = _send(hub);
        _deliver(hub, l2, raw);
        hub.close(asset, 1, 0);
        bytes32 domain = hub.sourceDomain();
        RetirementBoundary memory b = RetirementBoundary(
            domain,
            hub.outboxInstance(),
            asset,
            1,
            l1Registry.route(asset, 1).commitment,
            B.Direction.EthereumToMetis,
            1
        );
        l2.retire(b, vm.load(address(hub), closureSlot(domain, asset, 1)));
        _deliver(hub, l2, raw);
        assertEq(uint256(l2.messageStatus(id)), uint256(MessageState.Status.Succeeded));
        assertEq(vm.load(address(l2), entitlementSlot(id)), bytes32(0));
        assertEq(representation.totalSupply(), amount);
    }
}

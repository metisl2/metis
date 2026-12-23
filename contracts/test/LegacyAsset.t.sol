// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;
import {BridgeCodec as B} from "../contracts/shared/bridge/BridgeCodec.sol";
import {
    deployStandardToken,
    AssetLifecycleFixture,
    AssetSourceFixture,
    AssetTargetFixture
} from "./FreshERC20Bridge.t.sol";
import {L1BridgeEscrow, LegacyL1BridgeEscrow} from "../contracts/l1/L1BridgeEscrow.sol";
import {DevelopmentERC20} from "../contracts/dev/l1/DevelopmentERC20.sol";
import {
    RetirementBoundary,
    RefundEntitlement,
    EntitlementProof,
    closureSlot
} from "../contracts/shared/bridge/AssetRetirement.sol";
import {GenericOutbox} from "../contracts/shared/bridge/GenericOutbox.sol";
import {GenericDelivery} from "../contracts/shared/bridge/GenericDelivery.sol";
import {Test} from "forge-std/Test.sol";
import {ERC20} from "@openzeppelin/contracts/token/ERC20/ERC20.sol";
import {
    AssetOperation,
    AssetDisposition,
    InvalidAssetDisposition
} from "../contracts/shared/bridge/AssetDisposition.sol";
import {ERC20Mapping, ERC20Adapter, AssetMappingRegistry} from "../contracts/shared/bridge/AssetMappingRegistry.sol";
import {LegacyAssetMappingRegistry} from "../contracts/shared/bridge/LegacyAssetMappingRegistry.sol";
import {BridgedERC20} from "../contracts/l2/assets/BridgedERC20.sol";
import {LegacyDisposition} from "../contracts/l2/bridge/LegacyDisposition.sol";
import {LegacyTokenController, LEGACY_TOKEN_CONTROLLER} from "../contracts/l2/bridge/LegacyTokenController.sol";
import {L2_OUTBOX, L2_BRIDGE_DISPATCHER, L2_ASSET_ADAPTER_REGISTRY} from "../contracts/l2/system/SystemAddresses.sol";

contract HistoricalRepresentation is ERC20 {
    address public immutable l1Token;
    address public constant l2Bridge = LEGACY_TOKEN_CONTROLLER;
    bool public exact = true;

    constructor(address underlying) ERC20("Historic", "H") {
        l1Token = underlying;
        _mint(msg.sender, 100);
    }

    function mint(address to, uint256 amount) external {
        require(msg.sender == l2Bridge);
        _mint(to, amount);
    }

    function burn(address account, uint256 amount) external {
        require(msg.sender == l2Bridge);
        _burn(account, exact ? amount : amount - 1);
    }

    function decimals() public pure override returns (uint8) {
        return 6;
    }

    function inexact() external {
        exact = false;
    }
}

contract LegacyEndpointFixture is LegacyDisposition {
    function dispose(AssetDisposition memory ctx, bytes32 active) external {
        require(_beginLegacy(ctx, active), InvalidAssetDisposition());
        if (ctx.operation == AssetOperation.Burn) {
            _collectLegacyBurn(ctx);
            return;
        }
        if (ctx.operation == AssetOperation.RestoreBurn) {
            LegacyTokenController(LEGACY_TOKEN_CONTROLLER).restoreBridgeBurn(ctx.token, ctx.account, ctx.amount);
            return;
        }
        LegacyTokenController(LEGACY_TOKEN_CONTROLLER).mintBridgeAsset(ctx.token, ctx.account, ctx.amount);
    }
}

contract LegacyAssetTest is Test {
    function testFrozenMappingApproval() external pure {
        ERC20Mapping memory m = ERC20Mapping(
            bytes32(uint256(1)),
            bytes32(uint256(2)),
            0x8db63705e16e9c0fb2eebcd97b31b2a258d213551554af20bbc20eb09621254d,
            1,
            1,
            2,
            address(10),
            address(11),
            address(12),
            address(13),
            bytes32(uint256(14)),
            bytes32(uint256(15)),
            bytes32(uint256(16)),
            bytes32(uint256(17)),
            6,
            3,
            address(18)
        );
        LegacyAssetMappingRegistry.FundingAcceptance memory values = LegacyAssetMappingRegistry.FundingAcceptance(
            bytes32(uint256(19)), bytes32(uint256(20)), bytes32(uint256(21)), 100, 100
        );
        bytes32 leaf = keccak256(
            abi.encode(
                keccak256("METIS_LEGACY_MAPPING_APPROVAL_V1"), m, LEGACY_TOKEN_CONTROLLER, bytes32(uint256(22)), values
            )
        );
        assertEq(leaf, 0x42c6aae227c90a1baaa0627e36f5b953b55e0ef293842ac3aabba66467797823);
        assertEq(
            keccak256(abi.encode(keccak256("METIS_ASSET_MAPPING_V1"), m, leaf)),
            0x2e71a111ecb8af33d3728ee0434e2f81b7148ccb13d32af4690b50b9405247ee
        );
    }

    HistoricalRepresentation token;
    LegacyAssetMappingRegistry registry = LegacyAssetMappingRegistry(L2_ASSET_ADAPTER_REGISTRY);
    ERC20Mapping mappingConfig;
    LegacyAssetMappingRegistry.FundingAcceptance acceptance;
    bytes32 commitment;

    function setUp() external {
        address original = address(0xcafe);
        token = new HistoricalRepresentation(original);
        vm.etch(LEGACY_TOKEN_CONTROLLER, type(LegacyTokenController).runtimeCode);
        vm.etch(L2_OUTBOX, type(LegacyEndpointFixture).runtimeCode);
        vm.etch(L2_BRIDGE_DISPATCHER, type(LegacyEndpointFixture).runtimeCode);
        ERC20Adapter adapter = new ERC20Adapter(registry);
        bytes32 l1 = bytes32(uint256(1));
        bytes32 l2 = bytes32(uint256(2));
        bytes32 asset = keccak256(abi.encode(keccak256("METIS_ASSET_ID_V1"), l1, uint8(1), original));
        mappingConfig = ERC20Mapping(
            l1,
            l2,
            asset,
            1,
            1,
            2,
            original,
            address(token),
            address(3),
            address(adapter),
            bytes32(uint256(4)),
            address(token).codehash,
            bytes32(uint256(5)),
            address(adapter).codehash,
            6,
            3,
            address(6)
        );
        acceptance = LegacyAssetMappingRegistry.FundingAcceptance(
            bytes32(uint256(1)), bytes32(uint256(2)), bytes32(uint256(3)), 100, 100
        );
        bytes32 leaf = keccak256(
            abi.encode(
                keccak256("METIS_LEGACY_MAPPING_APPROVAL_V1"),
                mappingConfig,
                LEGACY_TOKEN_CONTROLLER,
                LEGACY_TOKEN_CONTROLLER.codehash,
                acceptance
            )
        );
        deployCodeTo(
            "LegacyAssetMappingRegistry",
            abi.encode(address(this), l1, l2, false, address(7), L2_OUTBOX, L2_BRIDGE_DISPATCHER, leaf),
            address(registry)
        );
        registry.registerLegacy(mappingConfig, acceptance, new bytes32[](0));
        commitment = registry.route(asset, 1).commitment;
        assertEq(commitment, keccak256(abi.encode(keccak256("METIS_ASSET_MAPPING_V1"), mappingConfig, leaf)));
    }

    function context(AssetOperation op) private view returns (AssetDisposition memory) {
        return AssetDisposition(
            bytes32(uint256(1)),
            bytes32(uint256(2)),
            3,
            commitment,
            op,
            address(token),
            address(this),
            30,
            address(this),
            address(this)
        );
    }

    function testBurnMintRestoreAndConsumedTicket() external {
        token.approve(L2_OUTBOX, 30);
        AssetDisposition memory ctx = context(AssetOperation.Burn);
        LegacyEndpointFixture(L2_OUTBOX).dispose(ctx, keccak256(abi.encode(ctx)));
        assertEq(token.allowance(address(this), L2_OUTBOX), 0);
        assertEq(token.balanceOf(L2_OUTBOX), 0);
        assertEq(token.totalSupply(), 70);
        assertEq(token.balanceOf(address(this)), 70);
        vm.prank(L2_OUTBOX);
        vm.expectRevert(InvalidAssetDisposition.selector);
        LegacyTokenController(LEGACY_TOKEN_CONTROLLER).burnBridgeAsset(address(token), 30);
        ctx = context(AssetOperation.RestoreBurn);
        LegacyEndpointFixture(L2_BRIDGE_DISPATCHER).dispose(ctx, keccak256(abi.encode(ctx)));
        assertEq(token.totalSupply(), 100);
        ctx = context(AssetOperation.Mint);
        LegacyEndpointFixture(L2_BRIDGE_DISPATCHER).dispose(ctx, keccak256(abi.encode(ctx)));
        assertEq(token.totalSupply(), 130);
        assertEq(token.balanceOf(address(this)), 130);
    }

    function testHistoricalTokenCannotReplaceRedemptionWithOrdinaryRoute() external {
        mappingConfig.version = 2;
        mappingConfig.representationKind = 1;
        vm.expectRevert(AssetMappingRegistry.InvalidMapping.selector);
        registry.register(mappingConfig);

        assertEq(registry.standardRepresentation(mappingConfig.assetId), address(0));
        BridgedERC20 fresh =
            deployStandardToken(vm, mappingConfig.assetId, mappingConfig.l1Token, "Fresh", "F", mappingConfig.decimals);
        string memory vector = vm.readFile("../spec/testvectors/bridge/standard-representation.json");
        assertEq(mappingConfig.assetId, vm.parseJsonBytes32(vector, ".assetId"));
        assertEq(address(fresh), vm.parseJsonAddress(vector, ".address"));
        mappingConfig.l2Token = address(fresh);
        mappingConfig.l2TokenCode = address(fresh).codehash;
        registry.register(mappingConfig);
        assertEq(registry.route(mappingConfig.assetId, 2).token, address(fresh));
        assertEq(registry.route(mappingConfig.assetId, 1).token, address(token));
        assertEq(registry.standardRepresentation(mappingConfig.assetId), address(fresh));
        mappingConfig.version = 3;
        BridgedERC20 second = deployStandardToken(
            vm, mappingConfig.assetId, mappingConfig.l1Token, "Second", "S", mappingConfig.decimals
        );
        mappingConfig.l2Token = address(second);
        mappingConfig.l2TokenCode = address(second).codehash;
        vm.expectRevert(AssetMappingRegistry.InvalidMapping.selector);
        registry.register(mappingConfig);
    }

    function testFundingShortfallRejectsAdmission() external {
        acceptance.attributableBacking = 99;
        vm.expectRevert(AssetMappingRegistry.InvalidMapping.selector);
        registry.registerLegacy(mappingConfig, acceptance, new bytes32[](0));
    }

    function testRollbackAndFrozenAdmission() external {
        token.approve(L2_OUTBOX, 30);
        token.inexact();
        AssetDisposition memory ctx = context(AssetOperation.Burn);
        vm.expectRevert(InvalidAssetDisposition.selector);
        LegacyEndpointFixture(L2_OUTBOX).dispose(ctx, keccak256(abi.encode(ctx)));
        assertEq(token.allowance(address(this), L2_OUTBOX), 30);
        assertEq(token.balanceOf(address(this)), 100);
        assertEq(token.totalSupply(), 100);
        vm.expectRevert(InvalidAssetDisposition.selector);
        LegacyEndpointFixture(L2_OUTBOX).dispose(ctx, bytes32(0));
        mappingConfig.l2Token = address(new HistoricalRepresentation(mappingConfig.l1Token));
        vm.expectRevert(AssetMappingRegistry.InvalidMapping.selector);
        registry.registerLegacy(mappingConfig, acceptance, new bytes32[](0));
        vm.prank(0x4200000000000000000000000000000000000007);
        vm.expectRevert(InvalidAssetDisposition.selector);
        LegacyTokenController(LEGACY_TOKEN_CONTROLLER).mintBridgeAsset(address(token), address(this), 30);
    }
}

contract LegacyAssetLifecycleTest is AssetLifecycleFixture {
    AssetSourceFixture constant hub = AssetSourceFixture(address(0x1030));
    AssetSourceFixture constant outbox = AssetSourceFixture(L2_OUTBOX);
    AssetTargetFixture constant l1 = AssetTargetFixture(address(0x1060));
    AssetTargetFixture constant l2 = AssetTargetFixture(L2_BRIDGE_DISPATCHER);
    address constant l1reg = address(0x9000);
    address constant refund = address(0x999);
    DevelopmentERC20 underlying;
    HistoricalRepresentation token;
    LegacyL1BridgeEscrow escrow;
    ERC20Mapping route;
    LegacyAssetMappingRegistry.FundingAcceptance approval;

    function leaf() private view returns (bytes32) {
        return keccak256(
            abi.encode(
                keccak256("METIS_LEGACY_MAPPING_APPROVAL_V1"),
                route,
                LEGACY_TOKEN_CONTROLLER,
                LEGACY_TOKEN_CONTROLLER.codehash,
                approval
            )
        );
    }

    function setUp() external {
        underlying = new DevelopmentERC20("Old asset", "OLD", address(this));
        token = new HistoricalRepresentation(address(underlying));
        vm.etch(LEGACY_TOKEN_CONTROLLER, type(LegacyTokenController).runtimeCode);
        LegacyL1BridgeEscrow.OpeningBacking[] memory opening = new LegacyL1BridgeEscrow.OpeningBacking[](1);
        opening[0] = LegacyL1BridgeEscrow.OpeningBacking(address(underlying), 100);
        escrow = new LegacyL1BridgeEscrow(address(hub), address(l1), address(7), opening);
        AssetMappingRegistry r1 = AssetMappingRegistry(l1reg);
        AssetMappingRegistry r2 = AssetMappingRegistry(L2_ASSET_ADAPTER_REGISTRY);
        ERC20Adapter a1 = new ERC20Adapter(r1);
        ERC20Adapter a2 = new ERC20Adapter(r2);
        bytes32 eth = bytes32(uint256(1));
        bytes32 metis = bytes32(uint256(2));
        bytes32 asset = keccak256(abi.encode(keccak256("METIS_ASSET_ID_V1"), eth, uint8(1), address(underlying)));
        route = ERC20Mapping(
            eth,
            metis,
            asset,
            1,
            1,
            2,
            address(underlying),
            address(token),
            address(a1),
            address(a2),
            address(underlying).codehash,
            address(token).codehash,
            address(a1).codehash,
            address(a2).codehash,
            6,
            3,
            address(escrow)
        );
        approval = LegacyAssetMappingRegistry.FundingAcceptance(
            bytes32(uint256(1)), bytes32(uint256(2)), bytes32(uint256(3)), 100, 100
        );
        bytes32 first = leaf();
        route.version = 2;
        bytes32 second = leaf();
        bytes32 root = first < second ? keccak256(abi.encode(first, second)) : keccak256(abi.encode(second, first));
        deployCodeTo(
            "LegacyAssetMappingRegistry",
            abi.encode(address(this), eth, metis, true, address(7), address(hub), address(l1), root),
            l1reg
        );
        deployCodeTo(
            "LegacyAssetMappingRegistry",
            abi.encode(address(this), eth, metis, false, address(7), L2_OUTBOX, L2_BRIDGE_DISPATCHER, root),
            address(r2)
        );
        B.SourceDomain memory em = B.SourceDomain(
            block.chainid, eth, block.chainid, metis, bytes32(uint256(3)), 1, B.Direction.EthereumToMetis
        );
        B.SourceDomain memory me = B.SourceDomain(
            block.chainid, metis, block.chainid, eth, bytes32(uint256(4)), 1, B.Direction.MetisToEthereum
        );
        deployCodeTo("AssetSourceFixture", abi.encode(em, r1, escrow), address(hub));
        deployCodeTo("AssetSourceFixture", abi.encode(me, r2, escrow), L2_OUTBOX);
        deployCodeTo("AssetTargetFixture", abi.encode(me, r1, escrow), address(l1));
        deployCodeTo("AssetTargetFixture", abi.encode(em, r2, escrow), L2_BRIDGE_DISPATCHER);
        registerRoutes(first, second);
    }

    function registerRoutes(bytes32 first, bytes32 second) private {
        AssetMappingRegistry r1 = AssetMappingRegistry(l1reg);
        AssetMappingRegistry r2 = AssetMappingRegistry(L2_ASSET_ADAPTER_REGISTRY);
        bytes32 asset = route.assetId;
        bytes32[] memory proof = new bytes32[](1);
        route.version = 1;
        proof[0] = second;
        vm.expectRevert(AssetMappingRegistry.InvalidMapping.selector);
        LegacyAssetMappingRegistry(l1reg).registerLegacy(route, approval, proof);
        underlying.transfer(address(escrow), 100);
        for (uint32 v = 1; v <= 2; v++) {
            route.version = v;
            proof[0] = v == 1 ? second : first;
            LegacyAssetMappingRegistry(l1reg).registerLegacy(route, approval, proof);
            LegacyAssetMappingRegistry(address(r2)).registerLegacy(route, approval, proof);
            l1.prepare(asset, v);
            l2.prepare(asset, v);
            hub.enable(asset, v, r2.route(asset, v).commitment);
            outbox.enable(asset, v, r1.route(asset, v).commitment);
        }
    }

    function send(AssetSourceFixture source) private returns (bytes memory raw, bytes32 id) {
        bytes32 asset = route.assetId;
        (bytes32 domain,, B.SourceFee memory fee) = source.quoteAssetFee(asset, 1);
        B.AssetTransfer memory a = B.AssetTransfer(asset, 1, source.direction(), 30, address(this), refund);
        raw = abi.encode(B.Envelope(domain, 0, address(this), B.MessageType.AssetTransfer, fee, abi.encode(a)));
        id = source.sendAsset{value: fee.amountWei}(asset, 1, 30, address(this), refund, domain, fee.feeVersion);
    }

    function testRedeemOpeningBackingAndNewDeposit() external {
        assertEq(escrow.lockedPrincipal(address(0)), 0);
        token.transfer(L2_OUTBOX, 7);
        token.approve(L2_OUTBOX, 30);
        (bytes memory withdrawal,) = send(outbox);
        _deliver(outbox, l1, withdrawal);
        _deliver(outbox, l1, withdrawal);
        assertEq(underlying.balanceOf(address(escrow)), 70);
        assertEq(escrow.lockedPrincipal(address(underlying)), 70);
        assertEq(token.totalSupply(), 70);
        underlying.approve(address(escrow), 30);
        hub.setFees(1, 1, 1, 50000);
        (bytes memory deposit,) = send(hub);
        _repriceDeposit(hub, outbox, route.assetId);
        _deliver(hub, l2, deposit);
        _deliver(hub, l2, deposit);
        assertEq(l2.earned(), 50545);
        assertEq(token.balanceOf(L2_OUTBOX), 7);
        assertEq(token.balanceOf(address(this)), 93);
        assertEq(token.totalSupply(), 100);
        assertEq(escrow.lockedPrincipal(address(underlying)), 100);
    }

    function testNewStandardRepresentationCannotCloseHistoricalRedemption() external {
        AssetMappingRegistry r1 = AssetMappingRegistry(l1reg);
        AssetMappingRegistry r2 = AssetMappingRegistry(L2_ASSET_ADAPTER_REGISTRY);
        BridgedERC20 fresh = deployStandardToken(vm, route.assetId, route.l1Token, "Fresh", "F", route.decimals);
        route.version = 3;
        route.representationKind = 1;
        route.l2Token = address(fresh);
        route.l2TokenCode = address(fresh).codehash;
        r1.register(route);
        r2.register(route);
        l1.prepare(route.assetId, 3);
        outbox.enable(route.assetId, 3, r1.route(route.assetId, 3).commitment);
        outbox.close(route.assetId, 2, 1);
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        outbox.close(route.assetId, 1, 3);
        token.approve(L2_OUTBOX, 30);
        (bytes memory withdrawal,) = send(outbox);
        _deliver(outbox, l1, withdrawal);
        assertEq(escrow.lockedPrincipal(address(underlying)), 70);
        assertEq(token.totalSupply(), 70);
        assertEq(fresh.totalSupply(), 0);
    }

    function testLegacyRepricedRetiredDeposit() external {
        underlying.approve(address(escrow), 30);
        hub.setFees(1, 1, 1, 50000);
        (bytes memory raw, bytes32 id) = send(hub);
        assertEq(escrow.lockedPrincipal(address(underlying)), 130);
        _refundRepricedDeposit(hub, l1, l2, raw, id);
        assertEq(underlying.balanceOf(refund), 30);
        assertEq(underlying.balanceOf(address(escrow)), 100);
        assertEq(escrow.lockedPrincipal(address(underlying)), 100);
        assertEq(token.totalSupply(), 100);
    }

    function testLegacyRefundAfterRetirement() external {
        token.approve(L2_OUTBOX, 30);
        (bytes memory raw, bytes32 id) = send(outbox);
        _repriceDeposit(hub, outbox, route.assetId);
        bytes32 domain = outbox.sourceDomain();
        bytes32 asset = route.assetId;
        outbox.close(asset, 1, 2);
        bytes32 closure = vm.load(L2_OUTBOX, closureSlot(domain, asset, 1));
        bytes32 mappingID = AssetMappingRegistry(l1reg).route(asset, 1).commitment;
        l1.retire(
            RetirementBoundary(domain, outbox.outboxInstance(), asset, 1, mappingID, B.Direction.MetisToEthereum, 1),
            closure
        );
        _deliver(outbox, l1, raw);
        RefundEntitlement memory entitlement =
            RefundEntitlement(domain, id, asset, 1, 30, refund, outbox.sourceAssetCommitment(id), closure);
        (bytes32 root, EntitlementProof memory proof) = _opening(l1, id);
        hub.setFees(1, 1, 1, 0);
        l2.refund(raw, entitlement, root, proof);
        vm.expectRevert(GenericDelivery.InvalidDelivery.selector);
        l2.refund(raw, entitlement, root, proof);
        assertEq(token.balanceOf(refund), 30);
        assertEq(token.totalSupply(), 100);
        assertEq(underlying.balanceOf(address(escrow)), 100);
    }
}

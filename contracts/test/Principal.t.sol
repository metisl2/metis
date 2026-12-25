// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {ReentrancyGuardTransient} from "@openzeppelin/contracts/utils/ReentrancyGuardTransient.sol";
import {Test} from "forge-std/Test.sol";
import {ERC1967Proxy} from "@openzeppelin/contracts/proxy/ERC1967/ERC1967Proxy.sol";
import {ERC20} from "@openzeppelin/contracts/token/ERC20/ERC20.sol";
import {L1BridgeEscrow, LegacyL1BridgeEscrow} from "../contracts/l1/L1BridgeEscrow.sol";
import {PrincipalAuthority, Principal} from "../contracts/shared/bridge/Principal.sol";
import {
    IRegistry,
    Registration,
    AssetDomain,
    AssetKind,
    AssetTransfer,
    Payout,
    IEscrow,
    IPrincipalAuthority,
    OpeningBacking
} from "../contracts/shared/bridge/Bridge.sol";
import {L1AssetMappingRegistry, L2AssetMappingRegistry} from "../contracts/shared/bridge/AssetMappingRegistry.sol";
import {
    L2_NATIVE_RESERVE,
    L2_OUTBOX,
    L2_BRIDGE_DISPATCHER,
    L2_ASSET_MAPPING_REGISTRY,
    L2_ETH
} from "../contracts/l2/system/SystemAddresses.sol";
import {nativeTransferAddress, DETERMINISTIC_FACTORY} from "../contracts/shared/NativeTransfer.sol";
import {BridgedERC20} from "../contracts/l2/assets/BridgedERC20.sol";

contract PrincipalToken is ERC20 {
    bool public short;
    bytes32 public nested;
    bool public checked;

    function checkWindow(bytes32 commitment) external {
        nested = commitment;
    }

    constructor() ERC20("Base", "B") {
        _mint(msg.sender, 100);
    }

    function chargeFee() external {
        short = true;
    }

    function transferFrom(address from, address to, uint256 amount) public override returns (bool) {
        if (nested != 0) {
            AssetTransfer memory t = AssetTransfer(nested, 1, address(21), address(22));
            try IEscrow(msg.sender).payERC20("nested", Payout.Delivery, t) {
                revert();
            } catch (bytes memory err) {
                require(bytes4(err) == ReentrancyGuardTransient.ReentrancyGuardReentrantCall.selector);
                checked = true;
            }
        }
        return super.transferFrom(from, to, short ? amount - 1 : amount);
    }
}

contract PrincipalHarness is PrincipalAuthority {
    function lock(IEscrow e, address token, bytes32 c, address payer) external {
        _authorize(
            address(e), keccak256(abi.encode(IEscrow.lockERC20.selector, bytes32("id"), c, token, payer, uint256(30)))
        );
        e.lockERC20("id", c, payer, 30);
        _consumed();
    }

    function refund(IEscrow e, address token, AssetTransfer calldata t, Payout purpose) external {
        _authorize(
            address(e),
            keccak256(
                abi.encode(
                    IEscrow.payERC20.selector,
                    bytes32("id"),
                    t.mappingCommitment,
                    uint8(1),
                    token,
                    t.refundRecipient,
                    t.amount
                )
            )
        );
        e.payERC20("id", purpose, t);
        _consumed();
    }

    function mismatch(IEscrow e, address token, AssetTransfer calldata t, uint8 mode) external {
        _authorize(
            address(e),
            keccak256(
                abi.encode(
                    mode == 0 ? IEscrow.payETH.selector : IEscrow.payERC20.selector,
                    bytes32("id"),
                    t.mappingCommitment,
                    uint8(1),
                    token,
                    mode == 1 ? t.recipient : t.refundRecipient,
                    mode == 2 ? t.amount - 1 : t.amount
                )
            )
        );
        e.payERC20("id", Payout.Refund, t);
        _consumed();
    }

    function misuse(uint8 mode) external {
        _authorize(mode == 1 ? msg.sender : address(this), "a");
        if (mode != 0) this.consumePrincipal("a");
        if (mode == 2) this.consumePrincipal("a");
        if (mode == 3) _authorize(address(this), "b");
        _consumed();
    }
}

contract PrincipalTest is Test {
    L1AssetMappingRegistry registry;
    L1BridgeEscrow escrow;
    PrincipalHarness auth;
    PrincipalToken token;
    AssetDomain d;
    bytes32 c;
    address constant METIS = address(0x8888);

    function setUp() public {
        auth = new PrincipalHarness();
        token = new PrincipalToken();
        uint64 n = vm.getNonce(address(this));
        d = AssetDomain(
            "E",
            "M",
            vm.computeCreateAddress(address(this), n + 1),
            address(auth),
            address(auth),
            vm.computeCreateAddress(address(this), n + 2),
            L2_ASSET_MAPPING_REGISTRY,
            L2_OUTBOX,
            L2_BRIDGE_DISPATCHER,
            L2_NATIVE_RESERVE,
            nativeTransferAddress()
        );
        L1AssetMappingRegistry impl = new L1AssetMappingRegistry(d, METIS);
        registry = L1AssetMappingRegistry(
            address(new ERC1967Proxy(address(impl), abi.encodeCall(impl.initialize, (address(this)))))
        );
        escrow = new L1BridgeEscrow(address(auth), address(auth), METIS, registry);
        assertEq(d.l1Escrow, address(escrow));
        Registration[] memory entries = new Registration[](1);
        entries[0] = Registration(address(token), address(0xaaaa), 1, 3, 18, address(token).codehash, "token");
        c = keccak256(abi.encode(keccak256("METIS_ASSET_MAPPING_V1"), registry.assetDomain(), uint8(3), entries[0]));
        registry.register(entries);
        token.approve(address(escrow), 30);
    }

    function testSingleConsumptionAndExactRefund() external {
        for (uint8 i; i < 4; ++i) {
            vm.expectRevert(IPrincipalAuthority.InvalidPrincipal.selector);
            auth.misuse(i);
        }
        vm.expectRevert();
        auth.lock(escrow, METIS, c, address(this));
        assertEq(token.balanceOf(address(this)), 100);
        auth.lock(escrow, address(token), c, address(this));
        assertEq(token.balanceOf(address(this)), 70);
        assertEq(token.allowance(address(this), address(escrow)), 0);
        token.transfer(address(escrow), 7);
        assertEq(escrow.lockedPrincipal(address(token)), 30);
        AssetTransfer memory asset = AssetTransfer(c, 30, address(41), address(42));
        vm.expectRevert();
        auth.refund(escrow, address(token), asset, Payout.Delivery);
        auth.refund(escrow, address(token), asset, Payout.Refund);
        assertEq(token.balanceOf(address(41)), 0);
        assertEq(token.balanceOf(address(42)), 30);
        assertEq(token.balanceOf(address(escrow)), 7);
        assertEq(escrow.lockedERC20(address(token)), 0);
        asset.amount = 1;
        vm.expectRevert();
        auth.refund(escrow, address(token), asset, Payout.Refund);
    }

    function testSharedBalanceWindowAndExactPayoutAuthorization() external {
        token.checkWindow(c);
        auth.lock(escrow, address(token), c, address(this));
        assertTrue(token.checked());
        AssetTransfer memory t = AssetTransfer(c, 30, address(21), address(22));
        for (uint8 i; i < 3; ++i) {
            vm.expectRevert(IPrincipalAuthority.InvalidPrincipal.selector);
            auth.mismatch(escrow, address(token), t, i);
            assertEq(token.balanceOf(address(escrow)), 30);
            assertEq(escrow.lockedERC20(address(token)), 30);
        }
        auth.refund(escrow, address(token), t, Payout.Refund);
        assertEq(token.balanceOf(t.refundRecipient), 30);
        assertEq(escrow.lockedERC20(address(token)), 0);
    }

    function testFixedKindsAndZeroHashRules() external {
        Registration[] memory entries = new Registration[](1);
        entries[0] = Registration(address(0), L2_ETH, 1, 3, 17, 0, "L2ETH");
        vm.expectRevert(IRegistry.InvalidMapping.selector);
        registry.register(entries);
        entries[0].decimals = 18;
        entries[0].l1CodeHash = "ETH";
        vm.expectRevert(IRegistry.InvalidMapping.selector);
        registry.register(entries);
        entries[0].l1CodeHash = 0;
        entries[0].l2CodeHash = 0;
        vm.expectRevert(IRegistry.InvalidMapping.selector);
        registry.register(entries);
        entries[0].l2CodeHash = "L2ETH";
        registry.register(entries);
        entries[0] = Registration(address(token), L2_NATIVE_RESERVE, 2, 3, 18, address(token).codehash, "Reserve");
        vm.expectRevert(IRegistry.InvalidMapping.selector);
        registry.register(entries);
        entries[0].l2Asset = address(23);
        entries[0].l1CodeHash = 0;
        vm.expectRevert(IRegistry.InvalidMapping.selector);
        registry.register(entries);
    }

    function testInexactTransferRevertsAllowanceAndBalance() external {
        token.chargeFee();
        vm.expectRevert();
        auth.lock(escrow, address(token), c, address(this));
        assertEq(token.allowance(address(this), address(escrow)), 30);
        assertEq(token.balanceOf(address(this)), 100);
        assertEq(escrow.lockedERC20(address(token)), 0);
    }

    function testAtomicBatchReservedIdentityAndOldBinding() external {
        Registration[] memory entries = new Registration[](2);
        entries[0] = Registration(address(token), address(0xaaaa), 7, 2, 18, address(token).codehash, "token");
        entries[1] = Registration(address(token), L2_ETH, 8, 3, 18, address(token).codehash, "token");
        vm.expectRevert();
        registry.register(entries);
        entries[1].l2Asset = address(0xaaaa);
        registry.register(entries);
        vm.expectRevert();
        registry.register(entries);
        (address underlying,, AssetKind kind,, uint32 generation, uint8 directions) = registry.route(c);
        assertEq(underlying, address(token));
        assertEq(uint8(kind), 3);
        assertEq(generation, 1);
        assertEq(directions, 3);
        vm.expectRevert();
        registry.route(bytes32(0));
    }

    function testLocalChecksBeforeFirstBinding() external {
        Registration[] memory entries = new Registration[](1);
        entries[0] = Registration(address(0), L2_ETH, 1, 3, 18, 0, "eth");
        vm.prank(address(77));
        vm.expectRevert();
        registry.register(entries);
        entries[0].decimals = 17;
        vm.expectRevert(IRegistry.InvalidMapping.selector);
        registry.register(entries);
        entries[0].decimals = 18;
        entries[0].l1CodeHash = keccak256("");
        vm.expectRevert(IRegistry.InvalidMapping.selector);
        registry.register(entries);
        entries[0].l1CodeHash = 0;
        entries[0].l2Asset = L2_NATIVE_RESERVE;
        vm.expectRevert(IRegistry.InvalidMapping.selector);
        registry.register(entries);
        entries[0].l2Asset = L2_ETH;
        entries[0].directions = 0;
        vm.expectRevert(IRegistry.InvalidMapping.selector);
        registry.register(entries);
        entries[0].directions = 4;
        vm.expectRevert(IRegistry.InvalidMapping.selector);
        registry.register(entries);
        entries[0].directions = 2;
        registry.register(entries);

        entries[0] = Registration(address(token), address(0xbbbb), 2, 3, 18, 0, "ordinary");
        vm.expectRevert(IRegistry.InvalidMapping.selector);
        registry.register(entries);
        entries[0].l1CodeHash = "unapproved";
        vm.expectRevert(IRegistry.InvalidMapping.selector);
        registry.register(entries);
        entries[0].l1CodeHash = address(token).codehash;
        entries[0].l2CodeHash = 0;
        vm.expectRevert(IRegistry.InvalidMapping.selector);
        registry.register(entries);
        entries[0].l2CodeHash = "ordinary";
        entries[0].decimals = 6;
        vm.expectRevert(IRegistry.InvalidMapping.selector);
        registry.register(entries);
        entries[0].decimals = 18;
        registry.register(entries);
    }

    function testCanonicalStandardCannotRebind() external {
        deployCodeTo(
            "AssetMappingRegistry.sol:L2AssetMappingRegistry",
            abi.encode(address(this), d, METIS),
            L2_ASSET_MAPPING_REGISTRY
        );
        L2AssetMappingRegistry r = L2AssetMappingRegistry(L2_ASSET_MAPPING_REGISTRY);
        assertEq(registry.assetDomain(), r.assetDomain());
        Registration[] memory entries = new Registration[](1);
        bytes32 salt = keccak256(abi.encode(keccak256("METIS_BRIDGED_ERC20_CREATE2_V1"), d.l1Network, address(token)));
        address other = address(new BridgedERC20(address(token), "First", "F", 18));
        entries[0] = Registration(address(token), other, 1, 3, 18, address(token).codehash, other.codehash);
        vm.expectRevert();
        r.register(entries);
        vm.startPrank(DETERMINISTIC_FACTORY);
        address first = address(new BridgedERC20{salt: salt}(address(token), "First", "F", 18));
        address second = address(new BridgedERC20{salt: salt}(address(token), "Second", "S", 18));
        vm.stopPrank();
        entries[0].l2Asset = first;
        entries[0].l2CodeHash = first.codehash;
        r.register(entries);
        entries[0].generation = 2;
        entries[0].l2Asset = second;
        entries[0].l2CodeHash = second.codehash;
        vm.expectRevert();
        r.register(entries);
    }

    function testProxyOpeningDoesNotCreateBalance() external {
        LegacyL1BridgeEscrow impl = new LegacyL1BridgeEscrow(address(auth), address(auth), METIS, registry);
        OpeningBacking[] memory entries = new OpeningBacking[](1);
        entries[0] = OpeningBacking(address(token), 50);
        bytes memory init = abi.encodeCall(impl.initializeLegacyBacking, (entries));
        LegacyL1BridgeEscrow proxy = LegacyL1BridgeEscrow(payable(address(new ERC1967Proxy(address(impl), init))));
        assertEq(impl.lockedERC20(address(token)), 0);
        assertEq(token.balanceOf(address(proxy)), 0);
        assertEq(proxy.lockedERC20(address(token)), 50);
        assertEq(proxy.lockedPrincipal(address(token)), 0);
        vm.expectRevert();
        proxy.initializeLegacyBacking(entries);
        vm.expectRevert();
        impl.initializeLegacyBacking(entries);
        token.transfer(address(proxy), 60);
        assertEq(proxy.lockedPrincipal(address(token)), 50);
    }
}

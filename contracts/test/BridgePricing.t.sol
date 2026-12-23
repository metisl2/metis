// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {
    AssetLifecycleFixture,
    AssetSourceFixture,
    AssetTargetFixture,
    deployStandardToken
} from "./FreshERC20Bridge.t.sol";
import {Hashes} from "@openzeppelin/contracts/utils/cryptography/Hashes.sol";
import {ERC20} from "@openzeppelin/contracts/token/ERC20/ERC20.sol";
import {ProxyAdmin} from "@openzeppelin/contracts/proxy/transparent/ProxyAdmin.sol";
import {ITransparentUpgradeableProxy} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {ERC1967Utils} from "@openzeppelin/contracts/proxy/ERC1967/ERC1967Utils.sol";
import {BridgeCodec as B} from "../contracts/shared/bridge/BridgeCodec.sol";
import {GenericOutbox} from "../contracts/shared/bridge/GenericOutbox.sol";
import {GenericDelivery} from "../contracts/shared/bridge/GenericDelivery.sol";
import {AssetMappingRegistry, ERC20Mapping, ERC20Adapter} from "../contracts/shared/bridge/AssetMappingRegistry.sol";
import {
    RetirementBoundary,
    RefundEntitlement,
    EntitlementProof,
    boundaryID
} from "../contracts/shared/bridge/AssetRetirement.sol";
import {EpochIMT} from "../contracts/shared/proofs/EpochIMT.sol";
import {L1BridgeHub} from "../contracts/l1/L1BridgeHub.sol";
import {L1BridgeEscrow} from "../contracts/l1/L1BridgeEscrow.sol";
import {L2_OUTBOX, L2_BRIDGE_DISPATCHER} from "../contracts/l2/system/SystemAddresses.sol";

/// @dev An approved token that is also the Hub owner can reprice during custody transfer.
contract PricingToken is ERC20 {
    L1BridgeHub private immutable source;

    constructor(L1BridgeHub hub) ERC20("Test", "TT") {
        source = hub;
        _mint(msg.sender, 100);
    }

    function _update(address from, address to, uint256 value) internal override {
        super._update(from, to, value);
        if (from != address(0) && source.owner() == address(this) && source.feeVersion() == 1) {
            source.setFees(1, 1, 1, 60000);
        }
    }
}

/// @dev Exercise actual Hub proxy storage, exact custody and messages using test-supplied preparation and roots.
contract BridgePricingTest is AssetLifecycleFixture {
    L1BridgeHub private constant hub = L1BridgeHub(address(0x1030));
    AssetTargetFixture private constant l1 = AssetTargetFixture(address(0x1060));
    AssetTargetFixture private constant l2 = AssetTargetFixture(L2_BRIDGE_DISPATCHER);
    address private constant refundRecipient = address(0x900);
    bytes32 private constant ethereum = bytes32(uint256(1));
    bytes32 private constant metis = bytes32(uint256(2));
    AssetMappingRegistry private local;
    AssetMappingRegistry private remote;
    L1BridgeEscrow private escrow;
    PricingToken private token;
    ERC20 private representation;
    bytes32 private asset;
    bytes32 private domain;
    bytes private args;

    /// @dev Settlement network used by the Hub constructor.
    function network() external pure returns (bytes32) {
        return metis;
    }

    function setUp() external {
        address nativeToken = makeAddr("METIS");
        local = AssetMappingRegistry(
            deployCode("AssetMappingRegistry", abi.encode(address(this), ethereum, metis, true, nativeToken, hub, l1))
        );
        remote = AssetMappingRegistry(
            deployCode(
                "AssetMappingRegistry", abi.encode(address(this), ethereum, metis, false, nativeToken, L2_OUTBOX, l2)
            )
        );
        escrow = L1BridgeEscrow(deployCode("L1BridgeEscrow", abi.encode(hub, l1, nativeToken)));
        B.SourceDomain memory d = B.SourceDomain(
            block.chainid, ethereum, block.chainid, metis, bytes32(uint256(3)), 1, B.Direction.EthereumToMetis
        );
        deployCodeTo("AssetTargetFixture", abi.encode(d, remote, escrow), address(l2));
        deployCodeTo(
            "AssetTargetFixture",
            abi.encode(
                B.SourceDomain(
                    block.chainid, metis, block.chainid, ethereum, bytes32(uint256(4)), 1, B.Direction.MetisToEthereum
                ),
                local,
                escrow
            ),
            address(l1)
        );
        args = abi.encode(d, local, escrow, address(this), l2, uint64(0));
        address implementation = deployCode("L1BridgeHub", args);
        deployCodeTo(
            "TransparentUpgradeableProxy.sol:TransparentUpgradeableProxy",
            abi.encode(
                implementation,
                address(this),
                abi.encodeCall(
                    L1BridgeHub.initialize, (address(this), 3, 160000, 4096, 1, 1, 1, 50000, bytes32(uint256(7)))
                )
            ),
            address(hub)
        );
        domain = hub.sourceDomain();
        vm.store(address(hub), keccak256(abi.encode(domain, uint256(0))), bytes32(uint256(1)));
        token = new PricingToken(hub);
        (asset, representation) = _register(token, 1);
        token.approve(address(escrow), 100);
    }

    function _register(PricingToken underlying, uint32 version) private returns (bytes32 id, ERC20 wrapped) {
        id = keccak256(abi.encode(keccak256("METIS_ASSET_ID_V1"), ethereum, uint8(1), underlying));
        wrapped = version == 1
            ? ERC20(address(deployStandardToken(vm, id, address(underlying), "Test", "TT", 18)))
            : representation;
        address a = address(new ERC20Adapter(local));
        address b = address(new ERC20Adapter(remote));
        ERC20Mapping memory m = ERC20Mapping(
            ethereum,
            metis,
            id,
            version,
            1,
            1,
            address(underlying),
            address(wrapped),
            a,
            b,
            address(underlying).codehash,
            address(wrapped).codehash,
            a.codehash,
            b.codehash,
            18,
            3,
            address(escrow)
        );
        local.register(m);
        remote.register(m);
        l2.prepare(id, version);
        vm.store(
            address(hub),
            keccak256(abi.encode(keccak256("METIS_ASSET_SEND_ENABLED_V1"), domain, id, version)),
            remote.route(id, version).commitment
        );
    }

    function _checkAsset(bytes32 id, uint32 v, uint64 rate, uint64 units, uint256 price) private view {
        (, bytes32 commitment, B.SourceFee memory f) = hub.quoteAssetFee(id, v);
        assertEq(commitment, remote.route(id, v).commitment);
        assertEq(f.feeVersion, rate);
        assertEq(f.serviceGasUnits, units);
        assertEq(f.amountWei, price);
        assertEq(f.canonicalMessageBytes, 544);
    }

    function testGlobalReprice() external {
        _register(token, 2);
        PricingToken otherToken = new PricingToken(hub);
        (bytes32 other, ERC20 wrapped) = _register(otherToken, 1);
        otherToken.approve(address(escrow), 17);
        (, uint256 beforePrice, uint64 old,,) = hub.quoteGenericFee(address(this), "", 100);
        assertEq(old, 1);
        for (uint256 i; i < 3; ++i) _checkAsset(i == 2 ? other : asset, i == 1 ? 2 : 1, 1, 50000, 50545);
        vm.expectEmit(true, true, false, true, address(hub));
        emit L1BridgeHub.FeeConfigUpdated(domain, 2, 1, 1, 1, 60000);
        hub.setFees(1, 1, 1, 60000);
        for (uint256 i; i < 3; ++i) {
            bytes32 id = i == 2 ? other : asset;
            uint32 v = i == 1 ? 2 : 1;
            _checkAsset(id, v, 2, 60000, 60545);
            vm.expectRevert(GenericOutbox.InvalidSend.selector);
            hub.sendAsset{value: 50545}(id, v, 17, address(this), refundRecipient, domain, old);
            vm.expectRevert(GenericOutbox.InvalidSend.selector);
            hub.sendAsset{value: 60545}(id, v, 17, address(this), refundRecipient, domain, old);
            assertEq(escrow.totalLockedFeeWei(), 60545 * i);
            bytes32 sent = hub.sendAsset{value: 60545}(id, v, 17, address(this), refundRecipient, domain, 2);
            assertNotEq(hub.sourceAssetCommitment(sent), bytes32(0));
        }
        assertEq(escrow.lockedPrincipal(address(token)), 34);
        assertEq(escrow.lockedPrincipal(address(otherToken)), 17);
        assertEq(wrapped.totalSupply(), 0);
        (, uint256 price, uint64 rate,, uint64 gasUnits) = hub.quoteGenericFee(address(this), "", 100);
        assertEq(rate, 2);
        assertEq(price, beforePrice);
        assertEq(gasUnits, 100);
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        hub.sendGeneric{value: price}(address(this), "", 100, domain, old);
        hub.setFees(1, 1, 1, 60000);
        _checkAsset(other, 1, 3, 60000, 60545);
        hub.setFees(1, 1, 1, 0);
        _checkAsset(asset, 2, 4, 0, 545);
        hub.setFees(1, 1, 0, 50000);
        _checkAsset(other, 1, 5, 50000, 545);
        hub.setFees(1, 1, type(uint256).max, 50000);
        vm.expectRevert();
        hub.quoteAssetFee(asset, 1);
        assertEq(escrow.totalLockedFeeWei(), 181635);
    }

    function testSamePriceInvalidatesAssetQuote() external {
        hub.setFees(1, 1, 0, 50000);
        _checkAsset(asset, 1, 2, 50000, 545);
        uint64[3] memory weights = [uint64(60000), 60000, 0];
        for (uint64 i; i < weights.length; ++i) {
            uint64 old = 2 + i;
            (bytes32 root, uint64 count) = hub.checkpoint();
            hub.setFees(1, 1, 0, weights[i]);
            _checkAsset(asset, 1, old + 1, weights[i], 545);
            vm.expectRevert(GenericOutbox.InvalidSend.selector);
            hub.sendAsset{value: 545}(asset, 1, 17, address(this), refundRecipient, domain, old);
            (bytes32 afterRoot, uint64 afterCount) = hub.checkpoint();
            assertEq(afterRoot, root);
            assertEq(afterCount, count);
            assertEq(escrow.totalLockedFeeWei(), 545 * i);
            assertEq(escrow.lockedPrincipal(address(token)), 17 * i);
            _send(i, old + 1, weights[i], 545);
        }
        assertEq(escrow.totalLockedFeeWei(), 1635);
    }

    function testLimitAndFeeOwnership() external {
        assertEq(hub.maxTargetGas(), 160000);
        assertEq(hub.maxDataBytes(), 4096);
        vm.expectRevert();
        hub.initialize(address(this), 3, 1, 0, 0, 0, 0, 0, bytes32(uint256(7)));
        address next = makeAddr("new owner");
        hub.transferOwnership(next);
        vm.startPrank(next);
        vm.expectRevert();
        hub.setFees(1, 2, 3, 4);
        vm.expectRevert();
        hub.setGenericLimits(1, 0);
        hub.acceptOwnership();
        vm.stopPrank();
        vm.expectRevert();
        hub.setFees(1, 2, 3, 4);
        vm.expectRevert();
        hub.setGenericLimits(1, 0);
        vm.startPrank(next);
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        hub.setGenericLimits(0, 10);
        assertEq(hub.maxTargetGas(), 160000);
        assertEq(hub.maxDataBytes(), 4096);
        hub.pauseSending(true);
        vm.expectEmit(false, false, false, true, address(hub));
        emit GenericOutbox.GenericLimitsUpdated(10, 0);
        hub.setGenericLimits(10, 0);
        assertEq(hub.feeVersion(), 1);
        hub.setFees(2, 3, 4, 5);
        assertTrue(hub.sendingPaused());
        _checkAsset(asset, 1, 2, 5, 1654);
        assertEq(hub.maxTargetGas(), 10);
        assertEq(hub.maxDataBytes(), 0);
        bytes32 slot = bytes32(uint256(2));
        vm.store(address(hub), slot, vm.load(address(hub), slot) | bytes32(uint256(type(uint64).max) << 8));
        vm.expectRevert();
        hub.setFees(1, 2, 3, 0);
        _checkAsset(asset, 1, type(uint64).max, 5, 1654);
        vm.stopPrank();
    }

    function testLimitChangesPreserveEligibleQuote() external {
        bytes memory data = new bytes(4096);
        (, uint256 price, uint64 v,,) = hub.quoteGenericFee(address(this), data, 160000);
        (, uint256 small,,,) = hub.quoteGenericFee(address(this), "", 0);
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        hub.quoteGenericFee(address(this), data, 160001);
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        hub.quoteGenericFee(address(this), new bytes(4097), 160000);
        hub.setGenericLimits(1, 0);
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        hub.quoteGenericFee(address(this), hex"00", 0);
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        hub.sendGeneric{value: price}(address(this), data, 160000, domain, v);
        _assertEmpty();
        hub.sendGeneric{value: small}(address(this), "", 0, domain, v);
        hub.setGenericLimits(160001, 4097);
        (, price,,,) = hub.quoteGenericFee(address(this), new bytes(4097), 160001);
        hub.sendGeneric{value: price}(address(this), new bytes(4097), 160001, domain, v);
        assertEq(escrow.totalLockedFeeWei(), price + small);
    }

    function _send(uint64 nonce, uint64 v, uint64 units, uint256 price) private returns (bytes memory raw, bytes32 id) {
        B.AssetTransfer memory a =
            B.AssetTransfer(asset, 1, B.Direction.EthereumToMetis, 17, address(this), refundRecipient);
        B.Envelope memory e = B.Envelope(
            domain, nonce, address(this), B.MessageType.AssetTransfer, B.SourceFee(v, price, 544, units), abi.encode(a)
        );
        id = B.messageID(e);
        raw = abi.encode(e);
        vm.expectEmit(true, false, false, true, address(escrow));
        emit L1BridgeEscrow.FeeLocked(id, price);
        vm.expectEmit(true, true, true, true, address(hub));
        emit GenericOutbox.MessageAppended(id, domain, nonce, raw);
        assertEq(hub.sendAsset{value: price}(asset, 1, 17, address(this), refundRecipient, domain, v), id);
        assertNotEq(hub.sourceAssetCommitment(id), bytes32(0));
        assertEq(escrow.lockedPrincipal(address(token)), 17 * (nonce + 1));
    }

    function _assertEmpty() private view {
        (, uint64 count) = hub.checkpoint();
        assertEq(count, 0);
        assertEq(escrow.totalLockedFeeWei(), 0);
        assertEq(escrow.lockedPrincipal(address(token)), 0);
        assertEq(token.balanceOf(address(this)), 100);
        _checkAsset(asset, 1, 1, 50000, 50545);
    }

    function _callback() private {
        hub.transferOwnership(address(token));
        vm.prank(address(token));
        hub.acceptOwnership();
    }

    function testCallbackAndExactFeeRollback() external {
        _callback();
        for (uint256 price = 50544; price <= 50546; ++price) {
            if (price == 50545) continue;
            vm.expectRevert(GenericOutbox.InvalidSend.selector);
            hub.sendAsset{value: price}(asset, 1, 17, address(this), refundRecipient, domain, 1);
        }
        token.approve(address(escrow), 0);
        vm.expectRevert();
        hub.sendAsset{value: 50545}(asset, 1, 17, address(this), refundRecipient, domain, 1);
        token.approve(address(escrow), 100);
        vm.mockCallRevert(address(escrow), abi.encodePacked(L1BridgeEscrow.lockFee.selector), hex"abcd");
        vm.expectRevert(bytes(hex"abcd"));
        hub.sendAsset{value: 50545}(asset, 1, 17, address(this), refundRecipient, domain, 1);
        vm.clearMockedCalls();
        _assertEmpty();
        bytes32 slot = EpochIMT.treeSlot(domain);
        bytes32 previous = vm.load(address(hub), slot);
        vm.store(address(hub), slot, previous | bytes32(uint256(type(uint64).max) << 64));
        vm.expectRevert(EpochIMT.InvalidEpoch.selector);
        hub.sendAsset{value: 50545}(asset, 1, 17, address(this), refundRecipient, domain, 1);
        vm.store(address(hub), slot, previous);
        _assertEmpty();
        _send(0, 1, 50000, 50545);
        _checkAsset(asset, 1, 2, 60000, 60545);
        _send(1, 2, 60000, 60545);
        assertEq(escrow.totalLockedFeeWei(), 111090);
    }

    // Commit malformed pricing under a matching test root to isolate validation from membership.
    function _rejectBasis(AssetTargetFixture target, bytes32 source, bytes32 instance, B.Envelope memory e) private {
        bytes memory raw = abi.encode(e);
        bytes32 root = B.leaf(raw);
        bytes32[] memory aux = new bytes32[](32);
        for (uint256 i; i < 32; ++i) {
            if (i > 0) aux[i] = Hashes.efficientKeccak256(aux[i - 1], aux[i - 1]);
            root = Hashes.efficientKeccak256(root, aux[i]);
        }
        GenericDelivery.RootIdentity memory r = GenericDelivery.RootIdentity(source, instance, 1, 3, 0, 0, 1, 1, root);
        vm.expectRevert(B.InvalidEnvelope.selector);
        target.execute(r, raw, aux);
        assertEq(target.earned(), 0);
    }

    function testMalformedBasisWithMembership() external {
        (bytes memory raw,) = _send(0, 1, 50000, 50545);
        B.Envelope memory e = abi.decode(raw, (B.Envelope));
        e.sourceFee.canonicalMessageBytes--;
        _rejectBasis(l2, domain, hub.outboxInstance(), e);
        e.messageType = B.MessageType.GenericCall;
        e.payload = abi.encode(B.GenericCall(address(this), "", 123));
        e.sourceFee.canonicalMessageBytes = uint64(abi.encode(e).length);
        _rejectBasis(l2, domain, hub.outboxInstance(), e);
        e.sourceDomain = l1.sourceDomain();
        e.sourceFee = B.SourceFee(1, 13, 0, 1);
        _rejectBasis(l1, e.sourceDomain, bytes32(uint256(4)), e);
        e.sourceFee = B.SourceFee(1, 13, 1, 0);
        _rejectBasis(l1, e.sourceDomain, bytes32(uint256(4)), e);
    }

    function testHistoricalFeesAndUpgrade() external {
        _pair(false);
    }

    function testHistoricalFeesAndRefund() external {
        _pair(true);
    }

    function _pair(bool retire) private {
        (bytes memory first, bytes32 id) = _send(0, 1, 50000, 50545);
        hub.setFees(1, 1, 1, 60000);
        hub.setGenericLimits(110000, 99);
        (bytes memory second,) = _send(1, 2, 60000, 60545);
        (GenericDelivery.RootIdentity memory r, bytes32[] memory aux) =
            _deliveryProof(AssetSourceFixture(address(hub)), first);
        assertEq(r.epochCount, 2);
        assertEq(escrow.totalLockedFeeWei(), 111090);
        ProxyAdmin admin = ProxyAdmin(address(uint160(uint256(vm.load(address(hub), ERC1967Utils.ADMIN_SLOT)))));
        admin.upgradeAndCall(ITransparentUpgradeableProxy(address(hub)), deployCode("L1BridgeHub", args), "");
        (bytes32 root, uint64 count) = hub.checkpoint();
        assertEq(root, r.root);
        assertEq(count, 2);
        assertEq(hub.maxTargetGas(), 110000);
        assertEq(hub.maxDataBytes(), 99);
        _checkAsset(asset, 1, 2, 60000, 60545);
        hub.setFees(1, 1, 1, 70000);
        aux[0] = B.leaf(first);
        l2.execute(r, second, aux);
        assertEq(l2.earned(), 60545);
        aux[0] = B.leaf(second);
        for (uint256 i; i < 3; ++i) {
            B.Envelope memory e = abi.decode(first, (B.Envelope));
            if (i == 0) e.sourceFee.serviceGasUnits++;
            if (i == 1) e.sourceFee.amountWei++;
            if (i == 2) e.sourceFee.feeVersion++;
            vm.expectRevert(EpochIMT.InvalidRange.selector);
            l2.execute(r, abi.encode(e), aux);
        }
        bytes32 closure;
        if (retire) {
            l2.restrictMessage(id, true);
            l2.execute(r, first, aux);
            assertEq(l2.earned(), 60545);
            hub.closeAssetSending(domain, asset, 1, 0);
            RetirementBoundary memory b = RetirementBoundary(
                domain, hub.outboxInstance(), asset, 1, local.route(asset, 1).commitment, B.Direction.EthereumToMetis, 2
            );
            closure = boundaryID(b);
            l2.retire(b, closure);
        }
        l2.execute(r, first, aux);
        l2.execute(r, first, aux);
        assertEq(l2.earned(), 111090);
        assertEq(representation.totalSupply(), retire ? 17 : 34);
        if (!retire) return;
        hub.setFees(1, 1, 1, 0);
        RefundEntitlement memory ent =
            RefundEntitlement(domain, id, asset, 1, 17, refundRecipient, hub.sourceAssetCommitment(id), closure);
        (bytes32 state, EntitlementProof memory proof) = _opening(l2, id);
        l1.refund(first, ent, state, proof);
        vm.expectRevert();
        l1.refund(first, ent, state, proof);
        assertEq(token.balanceOf(refundRecipient), 17);
        assertEq(escrow.lockedPrincipal(address(token)), 17);
        assertEq(escrow.totalLockedFeeWei(), 111090);
        assertEq(l2.earned(), 111090);
    }
}

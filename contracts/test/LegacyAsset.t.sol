// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {ITransparentUpgradeableProxy} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {ProxyAdmin} from "@openzeppelin/contracts/proxy/transparent/ProxyAdmin.sol";
import {Hashes} from "@openzeppelin/contracts/utils/cryptography/Hashes.sol";
import {ERC20} from "@openzeppelin/contracts/token/ERC20/ERC20.sol";
import {DevelopmentERC20} from "../contracts/dev/l1/DevelopmentERC20.sol";
import {BridgeFixture} from "./BridgeFixture.sol";
import {L1BridgeEscrow, LegacyL1BridgeEscrow} from "../contracts/l1/L1BridgeEscrow.sol";
import {L1AssetMappingRegistry} from "../contracts/shared/bridge/AssetMappingRegistry.sol";
import {LEGACY_TOKEN_CONTROLLER} from "../contracts/l2/bridge/LegacyTokenController.sol";
import {L2_OUTBOX, L2_ASSET_MAPPING_REGISTRY} from "../contracts/l2/system/SystemAddresses.sol";
import {
    LegacyPair,
    ILegacyRegistryInitializer,
    AssetKind,
    AssetTransfer,
    Registration,
    LegacyRegistration,
    ILegacyAdmission,
    FundingAcceptance,
    OpeningBacking,
    MessageRange,
    StateOpening
} from "../contracts/shared/bridge/Bridge.sol";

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

abstract contract LegacyFixture is BridgeFixture {
    HistoricalRepresentation legacy;
    bytes32 c;
    bytes32 approvalRoot;

    function _funding() internal pure virtual returns (uint256) {
        return 100;
    }

    function _root() internal view virtual returns (bytes32) {
        return c;
    }

    function _beforeInstall() internal virtual override {
        legacy = new HistoricalRepresentation(address(token));
        vm.etch(LEGACY_TOKEN_CONTROLLER, vm.getDeployedCode("out/LegacyTokenController.sol/LegacyTokenController.json"));
    }

    function _entry() internal view returns (LegacyRegistration memory entry) {
        entry.registration =
            Registration(address(token), address(legacy), 1, 3, 6, address(token).codehash, address(legacy).codehash);
        entry.funding = FundingAcceptance("liability", "block", "settlement", _funding(), _funding());
        entry.proof = new bytes32[](0);
    }

    function _preserved() internal view virtual returns (LegacyPair[] memory tokens) {
        tokens = new LegacyPair[](1);
        tokens[0] = LegacyPair(address(token), address(legacy));
    }

    function _rejectReplacement() internal {
        Registration[] memory ordinary = new Registration[](1);
        ordinary[0] =
            Registration(address(token), address(rep), 9, 3, 6, address(token).codehash, address(rep).codehash);
        vm.expectRevert();
        r1.register(ordinary);
        vm.expectRevert();
        r2.register(ordinary);
    }

    function _custody(address h, address d, address r) internal override {
        OpeningBacking[] memory opening = new OpeningBacking[](1);
        opening[0] = OpeningBacking(address(token), _funding());
        address impl = deployCode("L1BridgeEscrow.sol:LegacyL1BridgeEscrow", abi.encode(h, d, metis, r));
        escrow = L1BridgeEscrow(
            payable(_proxy(impl, abi.encodeCall(LegacyL1BridgeEscrow.initializeLegacyBacking, (opening))))
        );
        c = _leaf(_entry());
        approvalRoot = _root();
        impl = deployCode(
            "LegacyAssetMappingRegistry.sol:LegacyL1AssetMappingRegistry", abi.encode(domain, metis, approvalRoot)
        );
        r1 = L1AssetMappingRegistry(
            _proxy(impl, abi.encodeCall(ILegacyRegistryInitializer.initialize, (address(this), _preserved())))
        );
    }

    function _leaf(LegacyRegistration memory entry) internal view returns (bytes32) {
        bytes32 assetDomain = keccak256(abi.encode(keccak256("METIS_ASSET_DOMAIN_V1"), domain));
        return keccak256(
            abi.encode(
                keccak256("METIS_LEGACY_MAPPING_APPROVAL_V1"),
                assetDomain,
                uint8(4),
                entry.registration,
                LEGACY_TOKEN_CONTROLLER,
                LEGACY_TOKEN_CONTROLLER.codehash,
                entry.funding
            )
        );
    }

    function _replaceApprovalRoot(bytes32 root) internal {
        ProxyAdmin admin = ProxyAdmin(vm.computeCreateAddress(address(r1), 1));
        address impl =
            deployCode("LegacyAssetMappingRegistry.sol:LegacyL1AssetMappingRegistry", abi.encode(domain, metis, root));
        ITransparentUpgradeableProxy proxy = ITransparentUpgradeableProxy(address(r1));
        vm.prank(USER);
        vm.expectRevert();
        admin.upgradeAndCall(proxy, impl, "");
        admin.upgradeAndCall(proxy, impl, "");
        // Model the approved L2 code installation without reinitializing any storage.
        address next = deployCode(
            "LegacyAssetMappingRegistry.sol:LegacyL2AssetMappingRegistry",
            abi.encode(address(this), domain, metis, root, _preserved())
        );
        vm.etch(address(r2), next.code);
        assertEq(r1.assetDomain(), r2.assetDomain());
        assertEq(r1.owner(), address(this));
        assertEq(r2.owner(), address(this));
    }

    function _registerL2() internal override {
        deployCodeTo(
            "LegacyAssetMappingRegistry.sol:LegacyL2AssetMappingRegistry",
            abi.encode(address(this), domain, metis, approvalRoot, _preserved()),
            L2_ASSET_MAPPING_REGISTRY
        );
    }
}

contract LegacyAssetTest is LegacyFixture {
    function testOneWayAndReplacementLeavesFailEvenWithMatchingApprovalRoot() external {
        token.transfer(address(escrow), 100);
        LegacyRegistration[] memory entries = new LegacyRegistration[](1);
        for (uint8 mask = 1; mask <= 3; ++mask) {
            entries[0] = _entry();
            entries[0].registration.directions = mask;
            if (mask == 3) {
                HistoricalRepresentation replacement = new HistoricalRepresentation(address(token));
                entries[0].registration.l2Asset = address(replacement);
                entries[0].registration.l2CodeHash = address(replacement).codehash;
            }
            _replaceApprovalRoot(_leaf(entries[0]));
            vm.expectRevert();
            ILegacyAdmission(address(r1)).registerLegacy(entries);
            vm.expectRevert();
            ILegacyAdmission(address(r2)).registerLegacy(entries);
        }
    }

    function testPendingInventoryBlocksSubstitutionButNotUnrelatedStandardAssets() external {
        _replaceApprovalRoot(0);
        _rejectReplacement();
        token = new DevelopmentERC20("Other", "O", address(this));
        _installStandard();
        Registration[] memory hijack = new Registration[](1);
        hijack[0] =
            Registration(address(token), address(legacy), 1, 3, 6, address(token).codehash, address(legacy).codehash);
        vm.expectRevert();
        r1.register(hijack);
        vm.expectRevert();
        r2.register(hijack);
        bytes32 standard = _both(AssetKind.Standard);
        token.approve(address(escrow), 9);
        AssetTransfer memory deposit = AssetTransfer(standard, 9, USER, RETURN);
        hub.sendAsset{value: 17}(deposit, em, 1);
        l2.executeMessages(_range(true, 0, address(this), deposit), 0, true);
        assertEq(rep.balanceOf(USER), 9);
        assertEq(legacy.totalSupply(), 100);
        assertEq(escrow.lockedPrincipal(address(token)), 9);
    }

    function _admit() private {
        LegacyRegistration[] memory entries = new LegacyRegistration[](1);
        entries[0] = _entry();
        token.transfer(address(escrow), 100);
        ILegacyAdmission(address(r1)).registerLegacy(entries);
        ILegacyAdmission(address(r2)).registerLegacy(entries);
        _bootstrap();
        _withdrawal(c);
    }

    function testFundingShortfallAndFrozenAdmission() external {
        LegacyRegistration[] memory entries = new LegacyRegistration[](1);
        entries[0] = _entry();
        _rejectReplacement();
        token.transfer(address(escrow), 99);
        vm.expectRevert();
        ILegacyAdmission(address(r1)).registerLegacy(entries);
        token.transfer(address(escrow), 1);
        entries[0].funding.totalLiability = 99;
        vm.expectRevert();
        ILegacyAdmission(address(r1)).registerLegacy(entries);
        Registration[] memory ordinary = new Registration[](1);
        ordinary[0] = entries[0].registration;
        vm.expectRevert();
        r2.register(ordinary);
        ordinary[0].l2Asset = 0xDeadDeAddeAddEAddeadDEaDDEAdDeaDDeAD0000;
        vm.expectRevert();
        r1.register(ordinary);
    }

    function testOpeningRedemptionBurnFromOutboxAndNewDeposit() external {
        _admit();
        _rejectReplacement();
        _deposit(c, c);
        legacy.transfer(L2_OUTBOX, 7);
        legacy.approve(L2_OUTBOX, 30);
        AssetTransfer memory a = AssetTransfer(c, 30, USER, RETURN);
        outbox.sendAsset{value: 13}(a, me, 1);
        assertEq(legacy.balanceOf(L2_OUTBOX), 7);
        assertEq(legacy.balanceOf(address(this)), 63);
        assertEq(legacy.allowance(address(this), L2_OUTBOX), 0);
        assertEq(legacy.totalSupply(), 70);
        l1.executeMessages(_range(false, 0, address(this), a), 0, true);
        assertEq(token.balanceOf(USER), 30);
        assertEq(escrow.lockedPrincipal(address(token)), 70);
        token.approve(address(escrow), 30);
        hub.sendAsset{value: 17}(a, em, 1);
        l2.executeMessages(_range(true, 0, address(this), a), 0, true);
        assertEq(legacy.balanceOf(USER), 30);
        assertEq(legacy.totalSupply(), 100);
        assertEq(escrow.lockedPrincipal(address(token)), 100);
    }

    function testFullExitDoesNotRetireOriginalToken() external {
        _admit();
        _deposit(c, c);
        legacy.approve(L2_OUTBOX, 100);
        AssetTransfer memory t = AssetTransfer(c, 100, USER, RETURN);
        outbox.sendAsset{value: 13}(t, me, 1);
        l1.executeMessages(_range(false, 0, address(this), t), 0, true);
        assertEq(legacy.totalSupply(), 0);
        assertEq(escrow.lockedPrincipal(address(token)), 0);
        _rejectReplacement();
        vm.expectRevert();
        hub.closeAssetSending(c, 0);
        vm.expectRevert();
        outbox.closeAssetSending(c, 0);
        vm.deal(USER, 30);
        vm.startPrank(USER);
        token.approve(address(escrow), 100);
        hub.sendAsset{value: 17}(t, em, 1);
        vm.stopPrank();
        l2.executeMessages(_range(true, 0, USER, t), 0, true);
        assertEq(legacy.balanceOf(USER), 100);
        assertEq(legacy.totalSupply(), 100);
        assertEq(escrow.lockedPrincipal(address(token)), 100);
        vm.startPrank(USER);
        legacy.approve(L2_OUTBOX, 100);
        outbox.sendAsset{value: 13}(t, me, 1);
        vm.stopPrank();
        l1.executeMessages(_range(false, 1, USER, t), 0, true);
        assertEq(token.balanceOf(USER), 100);
        assertEq(legacy.totalSupply(), 0);
        assertEq(escrow.lockedPrincipal(address(token)), 0);
    }

    function testCancelledWithdrawalRemintsActualLegacyRepresentation() external {
        _admit();
        AssetTransfer memory a = AssetTransfer(c, 30, USER, RETURN);
        legacy.approve(L2_OUTBOX, 30);
        bytes32 id = outbox.sendAsset{value: 13}(a, me, 1);
        MessageRange[] memory rr = _range(false, 0, address(this), a);
        vm.prank(USER);
        l1.cancelAsset(rr[0]);
        (bytes32 state, StateOpening memory p) = _slot(address(l1), _m(id, 0));
        bytes32 origin = _apply(state);
        l2.refundAsset(0, address(this), a, origin, p);
        assertEq(legacy.totalSupply(), 100);
        assertEq(legacy.balanceOf(RETURN), 30);
        assertEq(rep.totalSupply(), 0);
        vm.expectRevert();
        l2.refundAsset(0, address(this), a, origin, p);
    }

    function testCancelledLegacyDepositRefundsOnlyOriginalUnderlyingWhilePaused() external {
        _admit();
        _deposit(c, c);
        AssetTransfer memory a = AssetTransfer(c, 11, USER, RETURN);
        token.approve(address(escrow), 11);
        bytes32 id = hub.sendAsset{value: 17}(a, em, 1);
        assertEq(escrow.lockedPrincipal(address(token)), 111);
        hub.setAssetSendingPaused(c, true);
        outbox.setAssetSendingPaused(c, true);
        MessageRange[] memory rr = _range(true, 0, address(this), a);
        vm.prank(USER);
        l2.cancelAsset(rr[0]);
        (bytes32 state, StateOpening memory proof) = _slot(address(l2), _m(id, 0));
        (uint64 h, bytes32 accepted) = _accept(state);
        l1.refundAsset(0, address(this), a, h, accepted, proof);
        assertEq(token.balanceOf(RETURN), 11);
        assertEq(legacy.balanceOf(USER), 0);
        assertEq(legacy.totalSupply(), 100);
        assertEq(escrow.lockedPrincipal(address(token)), 100);
        vm.expectRevert();
        l1.refundAsset(0, address(this), a, h, accepted, proof);
    }

    function testBothLastPathsSurvivePauseAndReplacementWithOutstandingTransfers() external {
        _admit();
        _deposit(c, c);
        vm.expectRevert();
        hub.closeAssetSending(c, 0);
        vm.expectRevert();
        hub.closeAssetSending(c, c);
        hub.setAssetSendingPaused(c, true);
        outbox.setAssetSendingPaused(c, true);
        vm.expectRevert();
        hub.closeAssetSending(c, 0);
        vm.expectRevert();
        outbox.closeAssetSending(c, 0);
        hub.setAssetSendingPaused(c, false);
        outbox.setAssetSendingPaused(c, false);
        token.approve(address(escrow), 20);
        legacy.approve(L2_OUTBOX, 20);
        AssetTransfer memory t = AssetTransfer(c, 10, USER, RETURN);
        hub.sendAsset{value: 17}(t, em, 1);
        outbox.sendAsset{value: 13}(t, me, 1);

        LegacyRegistration[] memory entries = new LegacyRegistration[](1);
        entries[0] = _entry();
        entries[0].registration.generation = 2;
        entries[0].funding = FundingAcceptance("including in-flight", "next block", "new evidence", 110, 110);
        bytes32 next = _leaf(entries[0]);
        _replaceApprovalRoot(next);
        ILegacyAdmission(address(r1)).registerLegacy(entries);
        ILegacyAdmission(address(r2)).registerLegacy(entries);
        vm.expectRevert();
        outbox.closeAssetSending(c, next);
        _withdrawal(next);
        vm.expectRevert();
        hub.closeAssetSending(c, next);
        _deposit(next, next);
        hub.setAssetSendingPaused(next, true);
        outbox.setAssetSendingPaused(next, true);
        vm.expectRevert();
        hub.closeAssetSending(c, next);
        vm.expectRevert();
        outbox.closeAssetSending(c, next);
        hub.setAssetSendingPaused(next, false);
        outbox.setAssetSendingPaused(next, false);
        hub.closeAssetSending(c, next);
        outbox.closeAssetSending(c, next);
        vm.expectRevert();
        hub.closeAssetSending(next, c);
        vm.expectRevert();
        outbox.closeAssetSending(next, c);

        l2.executeMessages(_range(true, 0, address(this), t), 0, true);
        l1.executeMessages(_range(false, 0, address(this), t), 0, true);
        t.mappingCommitment = next;
        hub.sendAsset{value: 17}(t, em, 1);
        outbox.sendAsset{value: 13}(t, me, 1);
        l2.executeMessages(_range(true, 1, address(this), t), 0, true);
        l1.executeMessages(_range(false, 1, address(this), t), 0, true);
        assertEq(legacy.balanceOf(USER), 20);
        assertEq(token.balanceOf(USER), 20);
        assertEq(legacy.totalSupply(), 100);
        assertEq(escrow.lockedPrincipal(address(token)), 100);
    }

    function testInexactBurnRevertsTransferAndAllowance() external {
        _admit();
        legacy.approve(L2_OUTBOX, 30);
        legacy.inexact();
        vm.expectRevert();
        outbox.sendAsset{value: 13}(AssetTransfer(c, 30, USER, RETURN), me, 1);
        assertEq(legacy.balanceOf(address(this)), 100);
        assertEq(legacy.balanceOf(L2_OUTBOX), 0);
        assertEq(legacy.allowance(address(this), L2_OUTBOX), 30);
        assertEq(legacy.totalSupply(), 100);
    }
}

contract LegacySiblingsTest is LegacyFixture {
    HistoricalRepresentation second;

    function _beforeInstall() internal override {
        super._beforeInstall();
        second = new HistoricalRepresentation(address(token));
    }

    function _funding() internal pure override returns (uint256) {
        return 200;
    }

    function _preserved() internal view override returns (LegacyPair[] memory tokens) {
        tokens = new LegacyPair[](2);
        tokens[0] = LegacyPair(address(token), address(legacy));
        tokens[1] = LegacyPair(address(token), address(second));
    }

    function _second() private view returns (LegacyRegistration memory entry) {
        entry = _entry();
        entry.registration.generation = 2;
        entry.registration.l2Asset = address(second);
        entry.registration.l2CodeHash = address(second).codehash;
    }

    function _root() internal view override returns (bytes32) {
        return Hashes.commutativeKeccak256(c, _leaf(_second()));
    }

    function _batch() private view returns (LegacyRegistration[] memory entries) {
        entries = new LegacyRegistration[](2);
        entries[0] = _entry();
        entries[1] = _second();
        entries[0].proof = new bytes32[](1);
        entries[0].proof[0] = _leaf(entries[1]);
        entries[1].proof = new bytes32[](1);
        entries[1].proof[0] = c;
    }

    function _redeem(HistoricalRepresentation oldToken, bytes32 mappingID, uint64 nonce) private {
        _withdrawal(mappingID);
        oldToken.approve(L2_OUTBOX, 30);
        AssetTransfer memory t = AssetTransfer(mappingID, 30, USER, RETURN);
        outbox.sendAsset{value: 13}(t, me, 1);
        l1.executeMessages(_range(false, nonce, address(this), t), 0, true);
        assertEq(oldToken.totalSupply(), 70);
        assertEq(escrow.lockedPrincipal(address(token)), legacy.totalSupply() + second.totalSupply());
    }

    function testCompleteRegistrationBeforeFirstExit() external {
        token.transfer(address(escrow), 200);
        LegacyRegistration[] memory entries = _batch();
        (entries[0], entries[1]) = (entries[1], entries[0]);
        vm.expectRevert();
        ILegacyAdmission(address(r1)).registerLegacy(entries);
        entries = _batch();
        ILegacyAdmission(address(r1)).registerLegacy(entries);
        ILegacyAdmission(address(r2)).registerLegacy(entries);
        _bootstrap();
        _redeem(legacy, c, 0);
        bytes32 other = _leaf(_second());
        _redeem(second, other, 1);
        assertEq(token.balanceOf(USER), 60);
        vm.expectRevert();
        outbox.closeAssetSending(c, other);
        _deposit(c, c);
        _deposit(other, other);
        vm.expectRevert();
        hub.closeAssetSending(c, other);
        token.approve(address(escrow), 18);
        for (uint64 i; i < 2; ++i) {
            AssetTransfer memory t = AssetTransfer(i == 0 ? c : other, 9, USER, RETURN);
            hub.sendAsset{value: 17}(t, em, 1);
            l2.executeMessages(_range(true, i, address(this), t), 0, true);
        }
        assertEq(legacy.balanceOf(USER), 9);
        assertEq(second.balanceOf(USER), 9);
        assertEq(escrow.lockedPrincipal(address(token)), 158);
    }

    function testOldApprovalCannotBeReusedAgainstReducedBacking() external {
        token.transfer(address(escrow), 200);
        LegacyRegistration[] memory entries = new LegacyRegistration[](1);
        entries[0] = _batch()[0];
        ILegacyAdmission(address(r1)).registerLegacy(entries);
        ILegacyAdmission(address(r2)).registerLegacy(entries);
        _bootstrap();
        _redeem(legacy, c, 0);
        entries[0] = _batch()[1];
        vm.expectRevert();
        ILegacyAdmission(address(r1)).registerLegacy(entries);
        assertEq(second.totalSupply(), 100);
        assertEq(escrow.lockedPrincipal(address(token)), 170);
        _rejectReplacement();
        // Only a separately approved generation can cover the residual debt.
        entries[0] = _second();
        entries[0].registration.generation = 3;
        entries[0].funding = FundingAcceptance("170 due", "new block", "new evidence", 170, 170);
        bytes32 revised = _leaf(entries[0]);
        vm.expectRevert();
        ILegacyAdmission(address(r2)).registerLegacy(entries);
        vm.expectRevert();
        ILegacyAdmission(address(r1)).registerLegacy(entries);
        _replaceApprovalRoot(revised);
        ILegacyAdmission(address(r1)).registerLegacy(entries);
        ILegacyAdmission(address(r2)).registerLegacy(entries);
        _redeem(second, revised, 1);
        _rejectReplacement();
        _deposit(c, c);
        token.approve(address(escrow), 9);
        AssetTransfer memory deposit = AssetTransfer(c, 9, USER, RETURN);
        hub.sendAsset{value: 17}(deposit, em, 1);
        l2.executeMessages(_range(true, 0, address(this), deposit), 0, true);
        assertEq(legacy.balanceOf(USER), 9);
        assertEq(escrow.lockedPrincipal(address(token)), 149);
        // The earlier registration and authorization path still redeem.
        legacy.approve(L2_OUTBOX, 10);
        AssetTransfer memory exit = AssetTransfer(c, 10, USER, RETURN);
        outbox.sendAsset{value: 13}(exit, me, 1);
        l1.executeMessages(_range(false, 2, address(this), exit), 0, true);
        assertEq(token.balanceOf(USER), 70);
        assertEq(legacy.totalSupply(), 69);
        assertEq(second.totalSupply(), 70);
        assertEq(escrow.lockedPrincipal(address(token)), 139);
        _refundBeforeDepositEnabled(revised);
        _deposit(revised, revised);
    }

    function _refundBeforeDepositEnabled(bytes32 revised) private {
        AssetTransfer memory t = AssetTransfer(revised, 6, USER, RETURN);
        second.approve(L2_OUTBOX, 6);
        bytes32 id = outbox.sendAsset{value: 13}(t, me, 1);
        assertEq(second.totalSupply(), 64);
        MessageRange[] memory ranges = _range(false, 3, address(this), t);
        vm.prank(USER);
        l1.cancelAsset(ranges[0]);
        (bytes32 state, StateOpening memory proof) = _slot(address(l1), _m(id, 0));
        bytes32 origin = _apply(state);
        vm.prank(address(0x42));
        l2.refundAsset(3, address(this), t, origin, proof);
        assertEq(second.balanceOf(RETURN), 6);
        assertEq(second.totalSupply(), 70);
        assertEq(legacy.totalSupply(), 69);
        assertEq(rep.totalSupply(), 0);
        assertEq(escrow.lockedPrincipal(address(token)), 139);
        vm.expectRevert();
        l2.refundAsset(3, address(this), t, origin, proof);
    }
}

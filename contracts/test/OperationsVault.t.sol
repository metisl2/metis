// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {L2BridgeETH} from "../contracts/l2/bridge/L2BridgeETH.sol";
import {L2NativeReserve} from "../contracts/l2/bridge/L2NativeReserve.sol";
import {L2DepositEscrow} from "../contracts/l2/requests/L2DepositEscrow.sol";
import {L2RequestHub} from "../contracts/l2/requests/L2RequestHub.sol";
import {L2Treasury} from "../contracts/l2/assets/L2Treasury.sol";
import {Unauthorized} from "../contracts/l2/system/SystemAccess.sol";
import {
    AssetDisposition,
    AssetOperation,
    IAssetDispositionContext,
    InvalidAssetDisposition
} from "../contracts/shared/bridge/AssetDisposition.sol";
import {NativeTransfer, nativeTransferAddress} from "../contracts/shared/NativeTransfer.sol";
import {Test} from "forge-std/Test.sol";
import {Ownable} from "@openzeppelin/contracts/access/Ownable.sol";
import {ReentrancyGuardTransient} from "@openzeppelin/contracts/utils/ReentrancyGuardTransient.sol";
import {L2OperationsVault} from "../contracts/l2/assets/L2OperationsVault.sol";
import {
    AssetMappingRegistry,
    AssetRoute,
    ERC20Adapter,
    NATIVE_METIS
} from "../contracts/shared/bridge/AssetMappingRegistry.sol";
import {
    L2_BRIDGE_DISPATCHER,
    L2_OPERATIONS_VAULT,
    L2_OUTBOX,
    L2_NATIVE_RESERVE,
    L2_ASSET_ADAPTER_REGISTRY
} from "../contracts/l2/system/SystemAddresses.sol";
import {L2Outbox} from "../contracts/l2/bridge/L2Outbox.sol";
import {GenericOutbox} from "../contracts/shared/bridge/GenericOutbox.sol";
import {BridgeCodec as B} from "../contracts/shared/bridge/BridgeCodec.sol";
import {AcceptedStorage} from "../contracts/shared/proofs/AcceptedStorage.sol";
import {DeploymentProof} from "../contracts/shared/proofs/DeploymentProof.sol";

/// @dev Bypass only the remote bootstrap proof to exercise production sending and collection.
contract OperationsSource is L2Outbox {
    constructor(B.SourceDomain memory d, AcceptedStorage.Route memory route, uint64 capacity)
        L2Outbox(msg.sender, d, Config(100000, 4096, capacity, 0, 13), route, route.deployment)
    {}

    function enableNative(bytes32 asset, bytes32 commitment) external {
        _enableAsset(sourceDomain, asset, 1, commitment);
    }

    function enable() external {
        _enableGeneric(sourceDomain);
    }
}

/// @dev Tests core custody and its independence from source activation.
contract OperationsVaultTest is Test {
    L2OperationsVault private vault;
    bool private reject;
    bytes4 private nestedError;

    function setUp() external {
        deployCodeTo("L2OperationsVault.sol:L2OperationsVault", abi.encode(address(this)), L2_OPERATIONS_VAULT);
        vault = L2OperationsVault(payable(L2_OPERATIONS_VAULT));
    }

    receive() external payable {
        require(!reject);
        if (vault.pendingOwner() == address(this)) vault.acceptOwnership();
        try vault.withdraw(payable(address(42)), 1) {}
        catch (bytes memory reason) {
            nestedError = bytes4(reason);
        }
    }

    error OuterRollback();

    function withdrawThenRevert() external {
        vault.withdraw(payable(address(42)), 12);
        revert OuterRollback();
    }

    function testCoreCustody() external {
        vm.expectRevert(abi.encodeWithSelector(Ownable.OwnableInvalidOwner.selector, address(0)));
        new L2OperationsVault(address(0));
        assertEq(vault.owner(), address(this));
        assertEq(vault.pendingOwner(), address(0));
        vault.transferOwnership(address(42));
        vault.transferOwnership(address(0));
        vm.prank(address(42));
        vm.expectRevert();
        vault.acceptOwnership();
        vm.expectRevert(abi.encodeWithSelector(Ownable.OwnableInvalidOwner.selector, address(0)));
        vault.renounceOwnership();
        (bool paid,) = address(vault).call{value: 7}("");
        assertTrue(paid);
        new NativeTransfer().forward{value: 5}(payable(address(vault)));
        assertEq(vault.availableBalance(), 12);
        vm.expectRevert(OuterRollback.selector);
        this.withdrawThenRevert();
        assertEq(address(42).balance, 0);
        assertEq(vault.availableBalance(), 12);
        vm.expectRevert(L2OperationsVault.InvalidRecipient.selector);
        vault.withdraw(payable(address(0)), 1);
        vm.expectRevert(L2OperationsVault.InvalidRecipient.selector);
        vault.withdraw(payable(address(vault)), 1);
        vm.expectRevert(L2OperationsVault.InvalidAmount.selector);
        vault.withdraw(payable(address(this)), 0);
        vm.expectRevert(L2OperationsVault.InvalidAmount.selector);
        vault.withdraw(payable(address(this)), 13);
        reject = true;
        vm.expectRevert(L2OperationsVault.PaymentFailed.selector);
        vault.withdraw(payable(address(this)), 1);
        assertEq(vault.availableBalance(), 12);
        reject = false;
        vault.withdraw(payable(address(this)), 1);
        assertEq(nestedError, ReentrancyGuardTransient.ReentrancyGuardReentrantCall.selector);
        vm.expectEmit(address(vault));
        emit L2OperationsVault.Withdrawal(address(this), address(42), 11);
        vault.withdraw(payable(address(42)), 11);
        assertEq(vault.availableBalance(), 0);
        assertEq(address(42).balance, 11);
    }

    function testOwnershipAcceptedDuringWithdrawal() external {
        address authorizer = makeAddr("authorizer");
        vault.transferOwnership(authorizer);
        vm.startPrank(authorizer);
        vault.acceptOwnership();
        vault.transferOwnership(address(this));
        vm.deal(address(vault), 12);
        uint256 before = address(this).balance;
        vm.expectEmit(address(vault));
        emit L2OperationsVault.Withdrawal(authorizer, address(this), 7);
        vault.withdraw(payable(address(this)), 7);
        assertEq(address(this).balance, before + 7);
        assertEq(vault.availableBalance(), 5);
        assertEq(vault.owner(), address(this));
        assertEq(vault.pendingOwner(), address(0));
        assertEq(nestedError, ReentrancyGuardTransient.ReentrancyGuardReentrantCall.selector);

        vm.expectRevert(abi.encodeWithSelector(Ownable.OwnableUnauthorizedAccount.selector, authorizer));
        vault.withdraw(payable(address(42)), 5);
        vm.stopPrank();
        vault.withdraw(payable(address(42)), 5);
        assertEq(address(42).balance, 5);
        assertEq(vault.availableBalance(), 0);
    }

    function testVaultOwnerHasNoOtherPrivileges() external {
        address admin = makeAddr("other admin");
        address operator = vault.owner();
        L2Treasury treasury = new L2Treasury(admin);
        vm.deal(address(treasury), 1);
        L2RequestHub hub = L2RequestHub(deployCode("L2RequestHub", abi.encode(admin, bytes32(uint256(1)), 1)));
        L2BridgeETH eth = new L2BridgeETH();
        L2DepositEscrow escrow = new L2DepositEscrow();
        vm.etch(nativeTransferAddress(), type(NativeTransfer).runtimeCode);
        L2NativeReserve reserve = new L2NativeReserve();
        vm.expectRevert(abi.encodeWithSelector(Ownable.OwnableUnauthorizedAccount.selector, operator));
        treasury.withdraw(payable(operator), 1);
        vm.expectRevert(abi.encodeWithSelector(Ownable.OwnableUnauthorizedAccount.selector, operator));
        hub.setKeyRevealDAFee(0);
        vm.expectRevert(Unauthorized.selector);
        eth.mintL1BridgeFee(operator, 1);
        vm.expectRevert(L2DepositEscrow.UnauthorizedHub.selector);
        escrow.lockDeposit{value: 1 gwei}(1, operator, operator, 1);

        vm.deal(address(reserve), 1);
        AssetDisposition memory disposition = AssetDisposition(
            bytes32(uint256(1)),
            bytes32(uint256(2)),
            0,
            bytes32(uint256(3)),
            AssetOperation.Release,
            address(reserve),
            operator,
            1,
            operator,
            operator
        );
        vm.mockCall(
            L2_BRIDGE_DISPATCHER,
            abi.encodeCall(IAssetDispositionContext.activeAssetDisposition, ()),
            abi.encode(keccak256(abi.encode(disposition)))
        );
        vm.expectRevert(InvalidAssetDisposition.selector);
        reserve.releaseNative(disposition);
        assertEq(address(reserve).balance, 1);
        uint256 before = operator.balance;
        vm.prank(L2_BRIDGE_DISPATCHER);
        reserve.releaseNative(disposition);
        assertEq(operator.balance, before + 1);
    }

    function deploySource() private returns (OperationsSource) {
        bytes32 key = bytes32(uint256(1));
        B.SourceDomain memory d = B.SourceDomain(block.chainid, key, 1, key, key, 1, B.Direction.MetisToEthereum);
        return deploySource(d, 3);
    }

    function deploySource(B.SourceDomain memory d, uint64 capacity) private returns (OperationsSource) {
        bytes32 key = bytes32(uint256(1));
        DeploymentProof.Deployment memory account = DeploymentProof.Deployment(address(42), key);
        AcceptedStorage.Route memory route = AcceptedStorage.Route(account, d.sourceNetworkInstanceId, key);
        deployCodeTo("OperationsSource", abi.encode(d, route, capacity), L2_OUTBOX);
        return OperationsSource(L2_OUTBOX);
    }

    function testExecutionCheckpointRequests() external {
        string memory v = vm.readFile("../spec/testvectors/bridge/outbox-execution.json");
        B.SourceDomain memory d = B.SourceDomain(
            vm.parseJsonUint(v, ".Source.SourceChainId"),
            vm.parseJsonBytes32(v, ".Source.SourceNetworkInstanceId"),
            vm.parseJsonUint(v, ".Source.TargetChainId"),
            vm.parseJsonBytes32(v, ".Source.TargetNetworkInstanceId"),
            vm.parseJsonBytes32(v, ".Source.OutboxInstanceId"),
            uint32(vm.parseJsonUint(v, ".Source.BridgeVersion")),
            B.Direction(vm.parseJsonUint(v, ".Source.Direction"))
        );
        vm.chainId(d.sourceChainId);
        OperationsSource source = deploySource(d, uint64(vm.parseJsonUint(v, ".Capacity")));
        (bytes32 domain, bytes32 root, uint64 count) = source.executionCheckpoint();
        assertEq(abi.encode(domain, root, count), new bytes(96));
        assertEq(vm.parseJsonBytes(v, ".Disabled"), bytes(""));

        source.enable();
        (domain, root, count) = source.executionCheckpoint();
        assertEq(domain, source.sourceDomain());
        assertEq(count, 0);
        assertEq(abi.encodePacked(bytes1(0x71), abi.encode(domain, root, count)), vm.parseJsonBytes(v, ".Unchanged"));
        source.pauseSending(true);
        (domain, root, count) = source.executionCheckpoint();
        assertEq(abi.encodePacked(bytes1(0x71), abi.encode(domain, root, count)), vm.parseJsonBytes(v, ".Paused"));
        (bytes32 publicRoot, uint64 publicCount) = source.checkpoint();
        assertEq(publicRoot, root);
        assertEq(publicCount, count);
    }

    function testNativePrincipalRollsBackOnFailedCollection() external {
        OperationsSource source = deploySource();
        vm.etch(nativeTransferAddress(), type(NativeTransfer).runtimeCode);
        deployCodeTo("L2NativeReserve", L2_NATIVE_RESERVE);
        // Supply an approved route and adapter plan. The Outbox and Reserve execute the actual lock.
        bytes32 asset = keccak256("native asset");
        AssetRoute memory route = AssetRoute(
            keccak256("mapping"), L2_NATIVE_RESERVE, makeAddr("adapter"), 3, makeAddr("escrow"), NATIVE_METIS
        );
        vm.mockCall(
            L2_ASSET_ADAPTER_REGISTRY, abi.encodeCall(AssetMappingRegistry.route, (asset, 1)), abi.encode(route)
        );
        vm.mockCall(
            L2_ASSET_ADAPTER_REGISTRY,
            abi.encodeWithSelector(AssetMappingRegistry.checkedRoute.selector),
            abi.encode(route)
        );
        vm.mockCall(
            route.adapter,
            abi.encodeWithSelector(ERC20Adapter.plan.selector),
            abi.encode(AssetOperation.Lock, L2_NATIVE_RESERVE, address(this), 100)
        );
        source.enableNative(asset, route.commitment);
        bytes32 domain = source.sourceDomain();
        bytes memory code = address(vault).code;
        uint256 before = address(this).balance;
        source.pauseSending(true);
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        source.sendAsset{value: 113}(asset, 1, 100, address(this), address(this), domain, 1);
        assertEq(address(this).balance, before);
        assertEq(L2_NATIVE_RESERVE.balance, 0);
        assertEq(address(vault).balance, 0);
        source.pauseSending(false);
        vm.etch(address(vault), hex"60006000fd");
        // Both the failed send and its successful retry must reach custody and fee collection.
        vm.expectCall(L2_NATIVE_RESERVE, 100, abi.encodeWithSelector(L2NativeReserve.lockNative.selector), 2);
        vm.expectCall(address(vault), 13, "", 2);
        vm.recordLogs();
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        source.sendAsset{value: 113}(asset, 1, 100, address(this), address(this), domain, 1);
        assertEq(vm.getRecordedLogs().length, 0);
        assertEq(address(this).balance, before);
        assertEq(L2_NATIVE_RESERVE.balance, 0);
        assertEq(address(vault).balance, 0);
        (, uint64 count) = source.checkpoint();
        assertEq(count, 0);

        vm.etch(address(vault), code);
        bytes32 id = source.sendAsset{value: 113}(asset, 1, 100, address(this), address(this), domain, 1);
        assertNotEq(source.sourceAssetCommitment(id), bytes32(0));
        assertEq(L2_NATIVE_RESERVE.balance, 100);
        assertEq(vault.availableBalance(), 13);
        (, count) = source.checkpoint();
        assertEq(count, 1);
    }

    function testSourceLimitsAndOwnership() external {
        OperationsSource source = deploySource();
        source.enable();
        bytes32 domain = source.sourceDomain();
        assertEq(source.maxTargetGas(), 100000);
        assertEq(source.maxDataBytes(), 4096);
        source.setGenericLimits(160000, 4096);
        bytes memory data = new bytes(4096);
        (, uint256 fee, uint64 version, uint64 size, uint64 units) = source.quoteGenericFee(address(42), data, 160000);
        assertEq(fee, 13);
        assertEq(version, 1);
        assertEq(size, 0);
        assertEq(units, 0);
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        source.quoteGenericFee(address(42), data, 160001);
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        source.quoteGenericFee(address(42), new bytes(4097), 160000);
        source.quoteGenericFee(address(42), "", 0);
        address next = makeAddr("new owner");
        source.transferOwnership(next);
        vm.startPrank(next);
        vm.expectRevert();
        source.setGenericLimits(1, 0);
        source.acceptOwnership();
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        source.setGenericLimits(0, 1);
        assertEq(source.maxTargetGas(), 160000);
        assertEq(source.maxDataBytes(), 4096);
        source.pauseSending(true);
        vm.expectEmit(false, false, false, true, address(source));
        emit GenericOutbox.GenericLimitsUpdated(1, 0);
        source.setGenericLimits(1, 0);
        assertTrue(source.sendingPaused());
        source.pauseSending(false);
        vm.stopPrank();
        vm.expectRevert();
        source.setGenericLimits(1, 2);
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        source.quoteGenericFee(address(42), hex"00", 0);
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        source.sendGeneric{value: fee}(address(42), data, 160000, domain, version);
        (, uint64 count) = source.checkpoint();
        assertEq(count, 0);
        assertEq(address(vault).balance, 0);
        source.sendGeneric{value: fee}(address(42), "", 0, domain, version);
        vm.startPrank(next);
        source.setGenericLimits(160001, 4097);
        source.setFixedFee(17);
        vm.stopPrank();
        assertEq(source.feeVersion(), 2);
        source.sendGeneric{value: 17}(address(42), new bytes(4097), 160001, domain, 2);
        assertEq(address(vault).balance, 30);
    }

    function testSendingAndCollection() external {
        OperationsSource source = deploySource();
        bytes32 domain = source.sourceDomain();
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        source.sendGeneric{value: 13}(address(42), "", 1000, domain, 1);
        source.enable();
        bytes memory code = address(vault).code;
        vm.etch(address(vault), hex"60006000fd");
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        source.sendGeneric{value: 13}(address(42), "", 1000, domain, 1);
        (, uint64 count) = source.checkpoint();
        assertEq(count, 0);
        assertEq(address(vault).balance, 0);
        vm.etch(address(vault), code);
        for (uint64 i; i < 2; ++i) {
            uint256 fee = i == 0 ? 13 : 0;
            if (i == 1) source.setFixedFee(fee);
            B.Envelope memory e = B.Envelope(
                domain,
                i,
                address(this),
                B.MessageType.GenericCall,
                B.SourceFee(i + 1, fee, 0, 0),
                abi.encode(B.GenericCall(address(42), "", 1000))
            );
            bytes32 id = B.messageID(e);
            vm.expectEmit(address(source));
            emit L2Outbox.BridgeFeeCollected(id, fee);
            vm.expectEmit(address(source));
            emit GenericOutbox.MessageAppended(id, domain, i, abi.encode(e));
            assertEq(source.sendGeneric{value: fee}(address(42), "", 1000, domain, i + 1), id);
        }
        address candidate = makeAddr("candidate");
        source.transferOwnership(candidate);
        vm.prank(candidate);
        vm.expectRevert(abi.encodeWithSignature("OwnableUnauthorizedAccount(address)", candidate));
        source.pauseSending(true);
        assertFalse(source.sendingPaused());
        source.pauseSending(true);
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        source.sendGeneric(address(42), "", 1000, domain, 2);
        (, count) = source.checkpoint();
        assertEq(count, 2);
        vm.prank(candidate);
        source.acceptOwnership();
        vm.expectRevert(abi.encodeWithSignature("OwnableUnauthorizedAccount(address)", address(this)));
        source.pauseSending(false);
        assertTrue(source.sendingPaused());
        vm.prank(candidate);
        source.pauseSending(false);
        assertFalse(source.sendingPaused());
        assertEq(vault.availableBalance(), 13);
        vault.withdraw(payable(address(42)), 13);
        assertEq(vault.availableBalance(), 0);
    }
}

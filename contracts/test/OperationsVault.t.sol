// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {L2BridgeETH} from "../contracts/l2/bridge/L2BridgeETH.sol";
import {L2NativeReserve} from "../contracts/l2/bridge/L2NativeReserve.sol";
import {L2DepositEscrow} from "../contracts/l2/requests/L2DepositEscrow.sol";
import {L2RequestHub} from "../contracts/l2/requests/L2RequestHub.sol";
import {L2Treasury} from "../contracts/l2/assets/L2Treasury.sol";
import {Unauthorized} from "../contracts/l2/system/SystemAccess.sol";
import {
    IOutbox,
    Envelope,
    MessageType,
    SourceDomain,
    Direction,
    BootstrapStage,
    AssetTransfer,
    Payout
} from "../contracts/shared/bridge/Bridge.sol";

import {NativeTransfer, nativeTransferAddress} from "../contracts/shared/NativeTransfer.sol";
import {Test} from "forge-std/Test.sol";
import {Ownable} from "@openzeppelin/contracts/access/Ownable.sol";
import {ReentrancyGuardTransient} from "@openzeppelin/contracts/utils/ReentrancyGuardTransient.sol";
import {OperationsVault} from "../contracts/shared/OperationsVault.sol";
import {L2OperationsVault} from "../contracts/l2/assets/L2OperationsVault.sol";
import {L2_OUTBOX, L2_OPERATIONS_VAULT} from "../contracts/l2/system/SystemAddresses.sol";

import {L2Outbox} from "../contracts/l2/bridge/L2Outbox.sol";
import {GenericOutbox} from "../contracts/shared/bridge/GenericOutbox.sol";
import {BridgeCodec as B} from "../contracts/shared/bridge/BridgeCodec.sol";
import {AcceptedStorage} from "../contracts/shared/proofs/AcceptedStorage.sol";
import {DeploymentProof} from "../contracts/shared/proofs/DeploymentProof.sol";

/// @dev Bypass only the remote bootstrap proof to exercise production sending and collection.
contract OperationsSource is L2Outbox {
    constructor(SourceDomain memory d, AcceptedStorage.Route memory route, uint64 capacity)
        L2Outbox(msg.sender, d, Config(100000, 4096, capacity, 0, 13), route, route.deployment, address(79))
    {}

    function enable() external {
        bootstrap.stage = BootstrapStage.SendEnabledOnce;
        _enableGeneric(1);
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
        vm.expectRevert(OperationsVault.InvalidRecipient.selector);
        vault.withdraw(payable(address(0)), 1);
        vm.expectRevert(OperationsVault.InvalidRecipient.selector);
        vault.withdraw(payable(address(vault)), 1);
        vm.expectRevert(OperationsVault.InvalidAmount.selector);
        vault.withdraw(payable(address(this)), 0);
        vm.expectRevert(OperationsVault.InvalidAmount.selector);
        vault.withdraw(payable(address(this)), 13);
        reject = true;
        vm.expectRevert(OperationsVault.PaymentFailed.selector);
        vault.withdraw(payable(address(this)), 1);
        assertEq(vault.availableBalance(), 12);
        reject = false;
        vault.withdraw(payable(address(this)), 1);
        assertEq(nestedError, ReentrancyGuardTransient.ReentrancyGuardReentrantCall.selector);
        vm.expectEmit(address(vault));
        emit OperationsVault.Withdrawal(address(this), address(42), 11);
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
        emit OperationsVault.Withdrawal(authorizer, address(this), 7);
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
        vm.expectRevert();
        eth.mintBridgeAsset("id", Payout.Delivery, AssetTransfer("mapping", 1, operator, operator));
        vm.expectRevert(L2DepositEscrow.UnauthorizedHub.selector);
        escrow.lockDeposit{value: 1 gwei}(1, operator, operator, 1);
        vm.deal(address(reserve), 1);
        vm.expectRevert();
        reserve.payNative("id", Payout.Delivery, AssetTransfer("mapping", 1, operator, operator));
        assertEq(address(reserve).balance, 1);
    }

    function deploySource() private returns (OperationsSource) {
        bytes32 key = bytes32(uint256(1));
        SourceDomain memory d = SourceDomain(block.chainid, key, 1, key, key, 1, Direction.MetisToEthereum);
        return deploySource(d, 3);
    }

    function deploySource(SourceDomain memory d, uint64 capacity) private returns (OperationsSource) {
        bytes32 key = bytes32(uint256(1));
        DeploymentProof.Deployment memory account = DeploymentProof.Deployment(address(42), key);
        AcceptedStorage.Route memory route = AcceptedStorage.Route(account, d.sourceNetworkInstanceId, key);
        deployCodeTo("OperationsSource", abi.encode(d, route, capacity), L2_OUTBOX);
        return OperationsSource(L2_OUTBOX);
    }

    function testExecutionCheckpointRequests() external {
        string memory v = vm.readFile("../spec/testvectors/bridge/outbox-execution.json");
        SourceDomain memory d = SourceDomain(
            vm.parseJsonUint(v, ".Source.SourceChainId"),
            vm.parseJsonBytes32(v, ".Source.SourceNetworkInstanceId"),
            vm.parseJsonUint(v, ".Source.TargetChainId"),
            vm.parseJsonBytes32(v, ".Source.TargetNetworkInstanceId"),
            vm.parseJsonBytes32(v, ".Source.OutboxInstanceId"),
            uint32(vm.parseJsonUint(v, ".Source.BridgeVersion")),
            Direction(vm.parseJsonUint(v, ".Source.Direction"))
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
        (bytes32 publicRoot, uint64 publicCount,) = source.checkpoint();
        assertEq(publicRoot, root);
        assertEq(publicCount, count);
    }

    function testSourceLimitsAndOwnership() external {
        OperationsSource source = deploySource();
        source.enable();
        bytes32 domain = source.sourceDomain();
        assertEq(source.maxTargetGas(), 100000);
        assertEq(source.maxDataBytes(), 4096);
        source.setGenericLimits(160000, 4096);
        bytes memory data = new bytes(4096);
        (, uint64 version, uint256 fee, bool enabled, bool paused) = source.quoteGeneric(160000, data.length);
        assertEq(fee, 13);
        assertEq(version, 1);
        assertTrue(enabled);
        assertFalse(paused);
        vm.expectRevert(IOutbox.InvalidSend.selector);
        source.quoteGeneric(160001, data.length);
        vm.expectRevert(IOutbox.InvalidSend.selector);
        source.quoteGeneric(160000, 4097);
        vm.expectRevert(IOutbox.InvalidSend.selector);
        source.quoteGeneric(0, 0);

        address next = makeAddr("new owner");
        source.transferOwnership(next);
        vm.startPrank(next);
        vm.expectRevert();
        source.setGenericLimits(1, 0);
        source.acceptOwnership();
        vm.expectRevert(IOutbox.InvalidSend.selector);
        source.setGenericLimits(0, 1);
        assertEq(source.maxTargetGas(), 160000);
        assertEq(source.maxDataBytes(), 4096);
        source.pauseSending(true);
        vm.expectEmit(false, false, false, true, address(source));
        emit IOutbox.GenericLimitsChanged(1, 0);
        source.setGenericLimits(1, 0);
        assertTrue(source.paused());
        source.pauseSending(false);
        vm.stopPrank();
        vm.expectRevert();
        source.setGenericLimits(1, 2);
        vm.expectRevert(IOutbox.InvalidSend.selector);
        source.quoteGeneric(1, 1);
        vm.expectRevert(IOutbox.InvalidSend.selector);
        source.sendGeneric{value: fee}(address(42), data, 160000, domain, version);
        (, uint64 count,) = source.checkpoint();
        assertEq(count, 0);
        assertEq(address(vault).balance, 0);
        source.sendGeneric{value: fee}(address(42), "", 1, domain, version);
        vm.startPrank(next);
        source.setGenericLimits(160001, 4097);
        source.setFees(17);
        vm.stopPrank();
        assertEq(source.feeVersion(), 2);
        source.sendGeneric{value: 17}(address(42), new bytes(4097), 160001, domain, 2);
        assertEq(address(vault).balance, 30);
    }

    function testSendingAndCollection() external {
        OperationsSource source = deploySource();
        bytes32 domain = source.sourceDomain();
        vm.expectRevert(IOutbox.InvalidSend.selector);
        source.sendGeneric{value: 13}(address(42), "", 1000, domain, 1);
        source.enable();
        bytes memory code = address(vault).code;
        vm.etch(address(vault), hex"60006000fd");
        vm.expectRevert(IOutbox.InvalidSend.selector);
        source.sendGeneric{value: 13}(address(42), "", 1000, domain, 1);
        (, uint64 count,) = source.checkpoint();
        assertEq(count, 0);
        assertEq(address(vault).balance, 0);
        vm.etch(address(vault), code);
        for (uint64 i; i < 2; ++i) {
            uint256 fee = i == 0 ? 13 : 0;
            if (i == 1) source.setFees(fee);
            Envelope memory e =
                Envelope(address(this), MessageType.GenericCall, abi.encode(address(42), bytes(""), uint64(1000)));
            bytes32 id = B.messageID(domain, i, e);
            vm.expectEmit(address(source));
            emit IOutbox.MessageAppended(id, i, address(this), e.messageType, e.payload, i + 1, fee);

            assertEq(source.sendGeneric{value: fee}(address(42), "", 1000, domain, i + 1), id);
        }
        address candidate = makeAddr("candidate");
        source.transferOwnership(candidate);
        vm.prank(candidate);
        vm.expectRevert(abi.encodeWithSignature("OwnableUnauthorizedAccount(address)", candidate));
        source.pauseSending(true);
        assertFalse(source.paused());
        source.pauseSending(true);
        vm.expectRevert(IOutbox.InvalidSend.selector);
        source.sendGeneric(address(42), "", 1000, domain, 2);
        (, count,) = source.checkpoint();
        assertEq(count, 2);
        vm.prank(candidate);
        source.acceptOwnership();
        vm.expectRevert(abi.encodeWithSignature("OwnableUnauthorizedAccount(address)", address(this)));
        source.pauseSending(false);
        assertTrue(source.paused());
        vm.prank(candidate);
        source.pauseSending(false);
        assertFalse(source.paused());
        assertEq(vault.availableBalance(), 13);
        vault.withdraw(payable(address(42)), 13);
        assertEq(vault.availableBalance(), 0);
    }
}

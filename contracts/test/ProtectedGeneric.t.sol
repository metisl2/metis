// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {MessageState} from "../contracts/shared/bridge/MessageState.sol";

import {SignedTransaction} from "./SignedTransaction.sol";
import {TransparentUpgradeableProxy} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {Hashes} from "@openzeppelin/contracts/utils/cryptography/Hashes.sol";
import {BridgeCodec as B} from "../contracts/shared/bridge/BridgeCodec.sol";
import {GenericCallerFactory} from "../contracts/shared/bridge/GenericCallerFactory.sol";
import {IGenericDispatcher} from "../contracts/shared/bridge/GenericCaller.sol";
import {GenericDelivery} from "../contracts/shared/bridge/GenericDelivery.sol";

import {EpochIMT} from "../contracts/shared/proofs/EpochIMT.sol";
import {L1BridgeHub} from "../contracts/l1/L1BridgeHub.sol";
import {L1BridgeDispatcher} from "../contracts/l1/L1BridgeDispatcher.sol";
import {AcceptedRecord, OutboxCheckpoint} from "../contracts/l1/SettlementRange.sol";
import {BridgedERC20} from "../contracts/l2/assets/BridgedERC20.sol";

/// @dev Exercise public wallet execution through the L1 proxy against a specific Accepted fixture.
contract ProtectedGenericTest is SignedTransaction {
    L1BridgeDispatcher private dispatcher;
    address private implementation;
    BridgedERC20 private token;
    address private caller;
    AcceptedRecord private record;
    bytes32 private domain;
    bytes32 private id;
    bytes private raw;
    GenericDelivery.RootIdentity private root;
    L1BridgeDispatcher.RootProof private proof;
    bytes32[] private aux;
    B.SourceDomain private descriptor;

    function setUp() external {
        dispatcher = L1BridgeDispatcher(vm.computeCreateAddress(address(this), vm.getNonce(address(this)) + 2));
        address hub = makeAddr("hub");
        descriptor = B.SourceDomain(
            2,
            bytes32(uint256(3)),
            block.chainid,
            bytes32(uint256(4)),
            bytes32(uint256(5)),
            1,
            B.Direction.MetisToEthereum
        );
        domain = B.domain(descriptor);
        GenericCallerFactory factory = new GenericCallerFactory(IGenericDispatcher(address(dispatcher)));
        caller = factory.callerAddress(domain, address(this));
        vm.mockCall(hub, abi.encodeWithSignature("escrow()"), abi.encode(makeAddr("escrow")));
        implementation = deployCode(
            "L1BridgeDispatcher.sol:L1BridgeDispatcher",
            abi.encode(
                descriptor, uint64(3), factory, address(this), uint64(0), makeAddr("registry"), hub, makeAddr("outbox")
            )
        );
        TransparentUpgradeableProxy proxy = new TransparentUpgradeableProxy(
            implementation,
            makeAddr("upgrade owner"),
            abi.encodeCall(dispatcher.initialize, (address(this), bytes32(uint256(1))))
        );
        assertEq(address(proxy), address(dispatcher));
        token = BridgedERC20(deployCode("BridgedERC20.sol:BridgedERC20", abi.encode(hub, "Bridge", "BRG", uint8(18))));
        _checkpoint(
            B.MessageType.GenericCall,
            abi.encode(B.GenericCall(address(token), abi.encodeCall(token.approve, (hub, 1)), 100_000))
        );
        dispatcher.enableReceiving(domain, proof.height, proof.acceptedID);
    }

    function _checkpoint(B.MessageType kind, bytes memory payload) private {
        B.Envelope memory e = B.Envelope(domain, 0, address(this), kind, B.SourceFee(1, 13, 0, 0), payload);
        id = B.messageID(e);
        raw = abi.encode(e);
        bytes32 node = B.leaf(raw);
        bytes32 empty;
        delete aux;
        for (uint256 i; i < 32; ++i) {
            aux.push(empty);
            node = Hashes.efficientKeccak256(node, empty);
            empty = Hashes.efficientKeccak256(empty, empty);
        }
        root = GenericDelivery.RootIdentity(domain, descriptor.outboxInstanceId, 1, 3, 0, 0, 1, 1, node);
        record.postAnchor.executionHeight = 1;
        record.postAnchor.outbox = OutboxCheckpoint(true, domain, node, 1);
        proof.height = 1;
        proof.acceptedID = keccak256(abi.encode(record));
    }

    function network() external view returns (bytes32) {
        return descriptor.sourceNetworkInstanceId;
    }

    function readAcceptedRecord(uint64 height) external view returns (AcceptedRecord memory, bytes32) {
        require(height == proof.height);
        return (record, proof.acceptedID);
    }

    function testRejectsMissingOutboxCodeHashAtInitialization() external {
        address upgradeOwner = makeAddr("upgrade owner");
        vm.expectRevert(GenericDelivery.InvalidDelivery.selector);
        new TransparentUpgradeableProxy(
            implementation, upgradeOwner, abi.encodeCall(dispatcher.initialize, (address(this), bytes32(0)))
        );
    }

    function testHubPauseUsesCurrentOwnerAndLeavesInboundOpen() external {
        B.SourceDomain memory outbound = B.SourceDomain(
            block.chainid,
            descriptor.targetNetworkInstanceId,
            descriptor.sourceChainId,
            descriptor.sourceNetworkInstanceId,
            bytes32(uint256(6)),
            1,
            B.Direction.EthereumToMetis
        );
        address impl = deployCode(
            "L1BridgeHub.sol:L1BridgeHub",
            abi.encode(
                outbound,
                makeAddr("registry"),
                makeAddr("escrow"),
                address(this),
                makeAddr("receiver"),
                uint64(0),
                uint64(100000),
                uint64(4096)
            )
        );
        L1BridgeHub hub = L1BridgeHub(
            address(
                new TransparentUpgradeableProxy(
                    impl,
                    makeAddr("upgrade owner"),
                    abi.encodeCall(L1BridgeHub.initialize, (address(this), 3, 1, 0, 0, bytes32(uint256(7))))
                )
            )
        );
        address next = makeAddr("next");
        hub.transferOwnership(next);
        vm.prank(next);
        vm.expectRevert(abi.encodeWithSignature("OwnableUnauthorizedAccount(address)", next));
        hub.pauseSending(true);
        assertFalse(hub.sendingPaused());
        hub.pauseSending(true);
        assertTrue(hub.sendingPaused());
        assertFalse(dispatcher.deliveryPaused());
        vm.prank(next);
        hub.acceptOwnership();
        vm.expectRevert(abi.encodeWithSignature("OwnableUnauthorizedAccount(address)", address(this)));
        hub.pauseSending(false);
        vm.prank(next);
        hub.pauseSending(false);
        assertFalse(hub.sendingPaused());
    }

    function testOwnerRestrictionAndProtectedRollback() external {
        address next = makeAddr("next owner");
        dispatcher.transferOwnership(next);
        vm.recordLogs();
        vm.startPrank(next);
        vm.expectRevert(abi.encodeWithSignature("OwnableUnauthorizedAccount(address)", next));
        dispatcher.setMessageDisabled(id, true);
        vm.expectRevert(abi.encodeWithSignature("OwnableUnauthorizedAccount(address)", next));
        dispatcher.pauseDelivery(true);
        assertEq(vm.getRecordedLogs().length, 0);
        dispatcher.acceptOwnership();
        vm.stopPrank();
        vm.recordLogs();
        vm.expectRevert(abi.encodeWithSignature("OwnableUnauthorizedAccount(address)", address(this)));
        dispatcher.setMessageDisabled(id, true);
        vm.expectRevert(abi.encodeWithSignature("OwnableUnauthorizedAccount(address)", address(this)));
        dispatcher.pauseDelivery(true);
        assertEq(vm.getRecordedLogs().length, 0);

        bytes32 slot = keccak256(abi.encode(id, uint256(0)));
        assertEq(vm.load(address(dispatcher), slot), 0);
        vm.startPrank(next);
        vm.expectEmit(true, false, false, true, address(dispatcher));
        emit MessageState.MessageDisabled(id, true);
        vm.recordLogs();
        dispatcher.setMessageDisabled(id, true);
        dispatcher.setMessageDisabled(id, true);
        assertEq(vm.getRecordedLogs().length, 1);
        assertEq(uint256(vm.load(address(dispatcher), slot)), 3);
        assertEq(uint8(dispatcher.messageStatus(id)), 3);
        assertEq(uint8(dispatcher.messageStatus(bytes32(uint256(22)))), 0);
        assertFalse(dispatcher.deliveryPaused());
        vm.expectRevert(L1BridgeDispatcher.GenericNotDelivered.selector);
        dispatcher.executeGenericOrRevert(root, proof, raw, aux);
        (bool cached,) = dispatcher.authenticatedRoots(keccak256(abi.encode(keccak256("METIS_ROOT_IDENTITY_V1"), root)));
        assertFalse(cached);
        assertEq(caller.code.length, 0);

        dispatcher.pauseDelivery(true);
        vm.expectEmit(true, false, false, true, address(dispatcher));
        emit MessageState.MessageDisabled(id, false);
        dispatcher.setMessageDisabled(id, false);
        dispatcher.execute(root, proof, raw, aux);
        assertEq(uint8(dispatcher.messageStatus(id)), 0);
        assertEq(caller.code.length, 0);
        dispatcher.pauseDelivery(false);
        vm.etch(address(token), hex"00");
        dispatcher.executeGenericOrRevert(root, proof, raw, aux);
        assertEq(uint256(vm.load(address(dispatcher), slot)), 1);
        _assertIrreversible(1);
        vm.stopPrank();
    }

    function testGenericFailureIsTerminalWithoutRefund() external {
        vm.etch(address(token), hex"5f5ffd");
        dispatcher.execute(root, proof, raw, aux);
        assertEq(uint256(vm.load(address(dispatcher), keccak256(abi.encode(id, uint256(0))))), 2);
        vm.etch(address(token), hex"00");
        dispatcher.execute(root, proof, raw, aux);
        _assertIrreversible(2);
        assertFalse(dispatcher.refundPaid(id));
    }

    function _assertIrreversible(uint8 expected) private {
        vm.expectRevert(MessageState.MessageAlreadyTerminal.selector);
        dispatcher.setMessageDisabled(id, true);
        vm.expectRevert(MessageState.MessageAlreadyTerminal.selector);
        dispatcher.setMessageDisabled(id, false);
        assertEq(uint8(dispatcher.messageStatus(id)), expected);
    }

    function testExactAcceptedAndFirstProof() external {
        assertEq(address(dispatcher.settlement()), address(this));
        L1BridgeDispatcher.RootProof memory other = proof;
        other.acceptedID ^= bytes32(uint256(1));
        vm.expectRevert(GenericDelivery.InvalidDelivery.selector);
        dispatcher.execute(root, other, raw, aux);
        bytes32 key = keccak256(abi.encode(keccak256("METIS_ROOT_IDENTITY_V1"), root));
        (bool cached,) = dispatcher.authenticatedRoots(key);
        assertFalse(cached);
        dispatcher.pauseDelivery(true);
        proof.outboxAccount.push(hex"1234");
        dispatcher.execute(root, proof, raw, aux);
        (bool authenticated, bytes32 first) = dispatcher.authenticatedRoots(key);
        assertTrue(authenticated);
        assertEq(first, keccak256(abi.encode(proof)));
        assertEq(uint8(dispatcher.messageStatus(id)), uint8(MessageState.Status.None));
        dispatcher.pauseDelivery(false);
        vm.etch(address(token), hex"5f5f5260205ff3");
        dispatcher.execute(root, other, raw, aux);
        (, bytes32 retained) = dispatcher.authenticatedRoots(key);
        assertEq(retained, first);
        assertEq(uint8(dispatcher.messageStatus(id)), uint8(MessageState.Status.Succeeded));
    }

    function testDisabledCallWithinWithdrawalRange() external {
        _checkpoint(
            B.MessageType.GenericCall,
            abi.encode(B.GenericCall(address(token), abi.encodeCall(token.approve, (makeAddr("hub"), 1)), 160_000))
        );
        B.Envelope memory second = abi.decode(raw, (B.Envelope));
        second.sourceNonce = 1;
        second.payload =
            abi.encode(B.GenericCall(address(token), abi.encodeCall(token.approve, (makeAddr("hub"), 2)), 160_000));
        bytes[] memory raws = new bytes[](2);
        raws[0] = raw;
        raws[1] = abi.encode(second);
        bytes32 node = Hashes.efficientKeccak256(B.leaf(raw), B.leaf(raws[1]));
        bytes32[] memory siblings = new bytes32[](31);
        for (uint256 i; i < 31; ++i) {
            siblings[i] = aux[i + 1];
            node = Hashes.efficientKeccak256(node, siblings[i]);
        }
        root.epochCount = 2;
        root.rootGlobalCount = 2;
        root.root = node;
        record.postAnchor.outbox = OutboxCheckpoint(true, domain, node, 2);
        proof.acceptedID = keccak256(abi.encode(record));
        dispatcher.setMessageDisabled(id, true);
        dispatcher.executeRange(root, proof, raws, siblings);
        L1BridgeDispatcher.RootProof memory cached;
        dispatcher.executeRange(root, cached, raws, siblings);
        assertEq(uint8(dispatcher.messageStatus(id)), 3);
        assertEq(uint8(dispatcher.messageStatus(B.messageID(second))), 1);
        assertEq(token.allowance(caller, makeAddr("hub")), 2);
        dispatcher.setMessageDisabled(id, false);
        dispatcher.executeRange(root, cached, raws, siblings);
        assertEq(token.allowance(caller, makeAddr("hub")), 1);
        assertEq(uint8(dispatcher.messageStatus(id)), 1);
    }

    function testBatchFirstProofAndCachedDelivery() external {
        GenericDelivery.ExecutionBatch memory batch;
        batch.roots = new GenericDelivery.RootInput[](1);
        batch.ranges = new GenericDelivery.MessageRange[](1);
        bytes[] memory envelopes = new bytes[](1);
        envelopes[0] = raw;
        batch.ranges[0] = GenericDelivery.MessageRange(0, 0, envelopes, aux);
        bytes memory encoded = abi.encode(proof);
        batch.roots[0] = GenericDelivery.RootInput(root, bytes.concat(encoded, hex"00"));
        vm.expectRevert(GenericDelivery.InvalidDelivery.selector);
        dispatcher.executeMessages(batch);

        batch.roots[0].authenticationEvidence = encoded;
        dispatcher.pauseDelivery(true);
        bytes32 key = keccak256(abi.encode(keccak256("METIS_ROOT_IDENTITY_V1"), root));
        vm.expectEmit(true, true, false, true, address(dispatcher));
        emit L1BridgeDispatcher.FirstRootProof(key, keccak256(encoded), encoded);
        dispatcher.executeMessages(batch);
        assertEq(uint8(dispatcher.messageStatus(id)), uint8(MessageState.Status.None));

        dispatcher.pauseDelivery(false);
        batch.roots[0].authenticationEvidence = "";
        batch.roots[0].identity.outboxInstanceId ^= bytes32(uint256(1));
        vm.expectRevert(GenericDelivery.InvalidDelivery.selector);
        dispatcher.executeMessages(batch);
        batch.roots[0].identity = root;
        batch.roots[0].identity.bridgeVersion = 2;
        vm.expectRevert(GenericDelivery.InvalidDelivery.selector);
        dispatcher.executeMessages(batch);
        batch.roots[0].identity = root;
        batch.roots[0].identity.epochCapacity++;
        vm.expectRevert(GenericDelivery.InvalidDelivery.selector);
        dispatcher.executeMessages(batch);
        batch.roots[0].identity = root;
        vm.etch(address(token), hex"00");
        dispatcher.executeMessages(batch);
        assertEq(uint8(dispatcher.messageStatus(id)), uint8(MessageState.Status.Succeeded));
        (, bytes32 first) = dispatcher.authenticatedRoots(key);
        assertEq(first, keccak256(encoded));
    }

    function testProtectedBudgetAndReplay() external {
        vm.fee(0);
        vm.deal(vm.addr(1), 1 ether);
        bytes memory input = abi.encodeCall(dispatcher.executeGenericOrRevert, (root, proof, raw, aux));
        vm.expectCall(address(token), abi.encodeCall(token.approve, (makeAddr("hub"), 1)));
        string memory reason = string.concat(
            "vm.executeTransaction: transaction reverted: ",
            vm.toString(bytes.concat(L1BridgeDispatcher.GenericTargetFailed.selector))
        );
        vm.expectRevert(abi.encodeWithSignature("CheatcodeError(string)", reason));
        this.submit(input, 8_000_000);
        assertEq(uint8(dispatcher.messageStatus(id)), uint8(MessageState.Status.None));
        bytes32 key = keccak256(abi.encode(keccak256("METIS_ROOT_IDENTITY_V1"), root));
        (bool cached,) = dispatcher.authenticatedRoots(key);
        assertFalse(cached);
        assertEq(caller.code.length, 0);
        assertEq(token.allowance(caller, makeAddr("hub")), 0);
        executeSigned(1, address(dispatcher), input, 20_000_000);
        assertEq(token.allowance(caller, makeAddr("hub")), 1);
        assertEq(uint8(dispatcher.messageStatus(id)), uint8(MessageState.Status.Succeeded));
        vm.expectRevert(L1BridgeDispatcher.GenericNotDelivered.selector);
        dispatcher.executeGenericOrRevert(root, proof, raw, aux);
    }

    function submit(bytes calldata input, uint256 gasLimit) external {
        executeSigned(1, address(dispatcher), input, gasLimit);
    }

    function testProtectedRejectsAssetEnvelope() external {
        _checkpoint(
            B.MessageType.AssetTransfer,
            abi.encode(
                B.AssetTransfer(bytes32(uint256(1)), 1, B.Direction.MetisToEthereum, 1, address(this), address(this))
            )
        );
        vm.expectRevert(GenericDelivery.InvalidDelivery.selector);
        dispatcher.executeGenericOrRevert(root, proof, raw, aux);
        assertEq(uint8(dispatcher.messageStatus(id)), uint8(MessageState.Status.None));
    }

    function testProtectedWaitingProofAndTargetResults() external {
        dispatcher.pauseDelivery(true);
        vm.expectRevert(L1BridgeDispatcher.GenericNotDelivered.selector);
        dispatcher.executeGenericOrRevert(root, proof, raw, aux);
        dispatcher.pauseDelivery(false);
        aux[0] = bytes32(uint256(1));
        vm.expectRevert(EpochIMT.InvalidRange.selector);
        dispatcher.executeGenericOrRevert(root, proof, raw, aux);
        aux[0] = 0;
        vm.etch(address(token), "");
        vm.expectRevert(L1BridgeDispatcher.GenericNotDelivered.selector);
        dispatcher.executeGenericOrRevert(root, proof, raw, aux);
        vm.etch(address(token), hex"5f5ffd");
        vm.expectRevert(L1BridgeDispatcher.GenericTargetFailed.selector);
        dispatcher.executeGenericOrRevert(root, proof, raw, aux);
        assertEq(uint8(dispatcher.messageStatus(id)), uint8(MessageState.Status.None));
        vm.etch(address(token), hex"5f5f5260205ff3");
        dispatcher.executeGenericOrRevert(root, proof, raw, aux);
        assertEq(uint8(dispatcher.messageStatus(id)), uint8(MessageState.Status.Succeeded));
    }
}

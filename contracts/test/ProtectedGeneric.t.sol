// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {SignedTransaction} from "./SignedTransaction.sol";
import {TransparentUpgradeableProxy} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {Hashes} from "@openzeppelin/contracts/utils/cryptography/Hashes.sol";
import {BridgeCodec as B} from "../contracts/shared/bridge/BridgeCodec.sol";
import {GenericCallerFactory} from "../contracts/shared/bridge/GenericCallerFactory.sol";
import {IGenericDispatcher} from "../contracts/shared/bridge/GenericCaller.sol";
import {GenericDelivery} from "../contracts/shared/bridge/GenericDelivery.sol";
import {Outcome} from "../contracts/shared/bridge/AssetRetirement.sol";
import {EpochIMT} from "../contracts/shared/proofs/EpochIMT.sol";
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
        assertEq(uint8(dispatcher.outcomes(id)), uint8(Outcome.None));
        dispatcher.pauseDelivery(false);
        vm.etch(address(token), hex"5f5f5260205ff3");
        dispatcher.execute(root, other, raw, aux);
        (, bytes32 retained) = dispatcher.authenticatedRoots(key);
        assertEq(retained, first);
        assertEq(uint8(dispatcher.outcomes(id)), uint8(Outcome.Succeeded));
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
        assertEq(uint8(dispatcher.outcomes(id)), uint8(Outcome.None));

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
        assertEq(uint8(dispatcher.outcomes(id)), uint8(Outcome.Succeeded));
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
        assertEq(uint8(dispatcher.outcomes(id)), uint8(Outcome.None));
        bytes32 key = keccak256(abi.encode(keccak256("METIS_ROOT_IDENTITY_V1"), root));
        (bool cached,) = dispatcher.authenticatedRoots(key);
        assertFalse(cached);
        assertEq(caller.code.length, 0);
        assertEq(token.allowance(caller, makeAddr("hub")), 0);
        executeSigned(1, address(dispatcher), input, 20_000_000);
        assertEq(token.allowance(caller, makeAddr("hub")), 1);
        assertEq(uint8(dispatcher.outcomes(id)), uint8(Outcome.Succeeded));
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
        assertEq(uint8(dispatcher.outcomes(id)), uint8(Outcome.None));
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
        assertEq(uint8(dispatcher.outcomes(id)), uint8(Outcome.None));
        vm.etch(address(token), hex"5f5f5260205ff3");
        dispatcher.executeGenericOrRevert(root, proof, raw, aux);
        assertEq(uint8(dispatcher.outcomes(id)), uint8(Outcome.Succeeded));
    }
}

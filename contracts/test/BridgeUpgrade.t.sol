// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {MessageState} from "../contracts/shared/bridge/MessageState.sol";

import {
    TransparentUpgradeableProxy,
    ITransparentUpgradeableProxy
} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {ProxyAdmin} from "@openzeppelin/contracts/proxy/transparent/ProxyAdmin.sol";
import {ERC1967Utils} from "@openzeppelin/contracts/proxy/ERC1967/ERC1967Utils.sol";
import {Hashes} from "@openzeppelin/contracts/utils/cryptography/Hashes.sol";
import {SettlementRangeFixture} from "./SettlementRangeFixture.sol";
import {DevelopmentERC20} from "../contracts/dev/l1/DevelopmentERC20.sol";
import {DevelopmentProofFixtures} from "../contracts/dev/l1/DevelopmentProofFixtures.sol";
import {L1BridgeDispatcher} from "../contracts/l1/L1BridgeDispatcher.sol";
import {L1Settlement} from "../contracts/l1/L1Settlement.sol";
import {packRange} from "../contracts/l1/BatchManifest.sol";
import {AcceptedRecord, OutboxCheckpoint, acceptedID} from "../contracts/l1/SettlementRange.sol";
import {BridgeCodec as B} from "../contracts/shared/bridge/BridgeCodec.sol";
import {GenericCallerFactory} from "../contracts/shared/bridge/GenericCallerFactory.sol";
import {IGenericDispatcher} from "../contracts/shared/bridge/GenericCaller.sol";
import {GenericDelivery} from "../contracts/shared/bridge/GenericDelivery.sol";

/// @dev Exercise the deployed Dispatcher against two actual Settlement proof routes.
/// The checkpoint and range proof are development fixtures. Publication, record selection,
/// root authentication, IMT, target transfer and duplicate handling use the contracts.
contract BridgeUpgradeTest is SettlementRangeFixture {
    bytes32 private constant OUTBOX = keccak256("outbox");
    address private constant PAYEE = address(0xCAFE);

    L1BridgeDispatcher private dispatcher;
    DevelopmentERC20 private token;
    bytes32 private domain;
    address private caller;
    bytes private dispatcherArgs;

    struct Delivery {
        bytes raw;
        bytes32 message;
        bytes32 key;
        GenericDelivery.RootIdentity root;
        L1BridgeDispatcher.RootProof proof;
        bytes32[] siblings;
    }

    function setUp() external {
        B.SourceDomain memory source =
            B.SourceDomain(2, NETWORK, block.chainid, INSTANCE, OUTBOX, 1, B.Direction.MetisToEthereum);
        domain = B.domain(source);
        deploySettlement(domain);
        registry.setProver(address(this), true);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("checkpointVersions(bytes32)", CONFIG_HASH),
            abi.encode(uint32(1))
        );
        dispatcher = L1BridgeDispatcher(vm.computeCreateAddress(address(this), vm.getNonce(address(this)) + 2));
        GenericCallerFactory factory = new GenericCallerFactory(IGenericDispatcher(address(dispatcher)));
        caller = factory.callerAddress(domain, address(this));
        address hub = makeAddr("hub");
        vm.mockCall(hub, abi.encodeWithSignature("escrow()"), abi.encode(makeAddr("escrow")));
        dispatcherArgs = abi.encode(
            source, uint64(1), factory, registry, uint64(0), makeAddr("registry"), hub, makeAddr("historical outbox")
        );
        address implementation = deployCode("L1BridgeDispatcher.sol:L1BridgeDispatcher", dispatcherArgs);
        TransparentUpgradeableProxy proxy = new TransparentUpgradeableProxy(
            implementation, UPGRADE_OWNER, abi.encodeCall(dispatcher.initialize, (address(this), bytes32(uint256(1))))
        );
        assertEq(address(proxy), address(dispatcher));
        token = DevelopmentERC20(deployCode("DevelopmentERC20.sol:DevelopmentERC20", abi.encode("Test", "T", caller)));
    }

    function upgrade(address proxy, address replacement) private {
        bytes32 original = vm.load(proxy, ERC1967Utils.IMPLEMENTATION_SLOT);
        address admin = address(uint160(uint256(vm.load(proxy, ERC1967Utils.ADMIN_SLOT))));
        vm.prank(UPGRADE_OWNER);
        ProxyAdmin(admin).upgradeAndCall(ITransparentUpgradeableProxy(proxy), replacement, "");
        assertNotEq(original, vm.load(proxy, ERC1967Utils.IMPLEMENTATION_SLOT));
    }

    // K=1 puts the two messages in distinct epochs. Neither authentication
    // can warm the other root.
    function acceptP1(uint64 nonce, uint256 amount) private returns (Delivery memory d) {
        B.Envelope memory envelope = B.Envelope(
            domain,
            nonce,
            address(this),
            B.MessageType.GenericCall,
            B.SourceFee(1, 13, 0, 0),
            abi.encode(B.GenericCall(address(token), abi.encodeCall(token.transfer, (PAYEE, amount)), 160_000))
        );
        d.raw = abi.encode(envelope);
        d.message = B.messageID(envelope);
        d.siblings = new bytes32[](32);
        bytes32 node = B.leaf(d.raw);
        bytes32 empty;
        for (uint256 i; i < 32; ++i) {
            d.siblings[i] = empty;
            node = Hashes.efficientKeccak256(node, empty);
            empty = Hashes.efficientKeccak256(empty, empty);
        }
        d.root = GenericDelivery.RootIdentity(domain, OUTBOX, 1, 1, nonce, nonce, 1, nonce + 1, node);
        d.key = keccak256(abi.encode(keccak256("METIS_ROOT_IDENTITY_V1"), d.root));
        Range memory r = rangeFixture();
        r.v.post.executionHeight = nonce + 1;
        r.v.post.executionBlockHash = keccak256(abi.encode(node, nonce));
        r.v.post.executionStateRoot = keccak256(abi.encode(nonce, node));
        r.v.post.outbox = OutboxCheckpoint(true, domain, node, nonce + 1);
        initialVerifier().pin(abi.encode(r.v), hex"aa");
        registry.acceptRange(r.v.proofConfigHash, claim(r), hex"aa");
        d.proof.height = r.v.post.consensusHeight;
        (, d.proof.acceptedID) = registry.readAcceptedRecord(d.proof.height);
    }

    function acceptP2() private {
        DevelopmentProofFixtures next = new DevelopmentProofFixtures();
        DevelopmentProofFixtures third = new DevelopmentProofFixtures();
        vm.startPrank(UPGRADE_OWNER);
        registry.approveProofConfig(2, 1, L1Settlement.ProofApproval(next, P2), 0);
        registry.appendUpgrade(L1Settlement.ProtocolUpgrade(1000, 2), P2);
        registry.approveProofConfig(3, 1, L1Settlement.ProofApproval(third, P3), 0);
        registry.appendUpgrade(L1Settlement.ProtocolUpgrade(1100, 3), P3);
        vm.stopPrank();
        vm.warp(1200);
        Range memory r = unpublishedRange();
        r.m.range = packRange(3, 3, 1000, 1000);
        commitRange(r);
        r.v.post.executionHeight = 3;
        r.v.post.executionBlockHash = keccak256("E3");
        r.v.post.executionStateRoot = keccak256("state E3");
        r.v.proofConfigHash = P2;
        r.v.scheduleCommitment = registry.scheduleCommitments(2);
        vm.blobhashes(r.hashes);
        vm.prank(publisher);
        registry.publishDA(r.m, 0, new bytes32[](0));
        initialVerifier().pin(abi.encode(r.v), hex"bb");
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(r.v.proofConfigHash, claim(r), hex"bb");
        next.pin(abi.encode(r.v), hex"bb");
        registry.acceptRange(r.v.proofConfigHash, claim(r), hex"bb");
        (AcceptedRecord memory record,) = registry.readAcceptedRecord(3);
        assertEq(record.proofConfigHash, P2);
        assertEq(record.batchCommitment, r.v.batchCommitment);
    }

    function testDisabledWithdrawalCallAcrossAcceptedRoots() external {
        Delivery memory a = acceptP1(0, 13);
        Delivery memory b = acceptP1(1, 17);
        dispatcher.enableReceiving(domain, a.proof.height, a.proof.acceptedID);
        dispatcher.setMessageDisabled(a.message, true);
        GenericDelivery.ExecutionBatch memory batch;
        batch.roots = new GenericDelivery.RootInput[](2);
        batch.ranges = new GenericDelivery.MessageRange[](2);
        for (uint32 i; i < 2; ++i) {
            Delivery memory d = i == 0 ? a : b;
            batch.roots[i] = GenericDelivery.RootInput(d.root, abi.encode(d.proof));
            bytes[] memory envelopes = new bytes[](1);
            envelopes[0] = d.raw;
            batch.ranges[i] = GenericDelivery.MessageRange(i, i, envelopes, d.siblings);
        }
        dispatcher.executeMessages(batch);
        batch.roots[0].authenticationEvidence = "";
        batch.roots[1].authenticationEvidence = "";
        dispatcher.executeMessages(batch);
        assertEq(uint8(dispatcher.messageStatus(a.message)), 3);
        assertEq(uint8(dispatcher.messageStatus(b.message)), 1);
        assertEq(token.balanceOf(PAYEE), 17);
        dispatcher.setMessageDisabled(a.message, false);
        dispatcher.executeMessages(batch);
        dispatcher.executeMessages(batch);
        assertEq(token.balanceOf(PAYEE), 30);
        assertEq(uint8(dispatcher.messageStatus(a.message)), 1);
        for (uint256 i; i < 2; ++i) {
            vm.expectRevert(MessageState.MessageAlreadyTerminal.selector);
            dispatcher.setMessageDisabled(a.message, i == 0);
        }
    }

    function testFirstP1ConsumptionAfterP2Acceptance() external {
        Delivery memory warm = acceptP1(0, 13);
        dispatcher.enableReceiving(domain, warm.proof.height, warm.proof.acceptedID);
        dispatcher.pauseDelivery(true);
        dispatcher.execute(warm.root, warm.proof, warm.raw, warm.siblings);
        dispatcher.setMessageDisabled(warm.message, true);
        Delivery memory cold = acceptP1(1, 17);
        acceptP2();
        // No V1 work remains. Retire its verifier and replace both implementations
        // while the second root still has no authenticated cache entry.
        vm.prank(UPGRADE_OWNER);
        registry.disableProofConfig(CONFIG_HASH);
        upgrade(address(registry), address(deployImplementation(registry.historyRegistry(), domain)));
        upgrade(address(dispatcher), deployCode("L1BridgeDispatcher.sol:L1BridgeDispatcher", dispatcherArgs));
        (,,, bool enabled) = registry.proofConfigs(CONFIG_HASH);
        assertFalse(enabled);
        assertEq(registry.latestAcceptedHeight(), 3);
        (AcceptedRecord memory old, bytes32 id) = registry.readAcceptedRecord(2);
        assertEq(id, cold.proof.acceptedID);
        assertEq(old.proofConfigHash, CONFIG_HASH);
        assertEq(id, acceptedID(NETWORK, INSTANCE, old));
        assertTrue(dispatcher.deliveryPaused());
        assertEq(dispatcher.owner(), address(this));
        assertEq(dispatcher.outboxCodeHash(), bytes32(uint256(1)));
        assertEq(uint8(dispatcher.messageStatus(warm.message)), 3);
        dispatcher.pauseDelivery(false);
        old.proofConfigHash = P2;
        cold.proof.acceptedID = acceptedID(NETWORK, INSTANCE, old);
        vm.expectRevert(GenericDelivery.InvalidDelivery.selector);
        dispatcher.execute(cold.root, cold.proof, cold.raw, cold.siblings);
        cold.proof.acceptedID = id;
        (bool cached,) = dispatcher.authenticatedRoots(cold.key);
        assertFalse(cached);
        (cached,) = dispatcher.authenticatedRoots(warm.key);
        assertTrue(cached);
        assertEq(token.balanceOf(PAYEE), 0);
        uint256 funded = token.balanceOf(caller);
        dispatcher.execute(cold.root, cold.proof, cold.raw, cold.siblings);
        (bool verified, bytes32 digest) = dispatcher.authenticatedRoots(cold.key);
        assertTrue(verified);
        assertEq(digest, keccak256(abi.encode(cold.proof)));
        assertEq(uint8(dispatcher.messageStatus(cold.message)), uint8(MessageState.Status.Succeeded));
        assertEq(token.balanceOf(PAYEE), 17);
        L1BridgeDispatcher.RootProof memory empty;
        dispatcher.execute(cold.root, empty, cold.raw, cold.siblings);
        assertEq(token.balanceOf(PAYEE), 17);
        dispatcher.execute(warm.root, empty, warm.raw, warm.siblings);
        assertEq(token.balanceOf(PAYEE), 17);
        dispatcher.setMessageDisabled(warm.message, false);
        dispatcher.execute(warm.root, empty, warm.raw, warm.siblings);
        dispatcher.execute(warm.root, empty, warm.raw, warm.siblings);
        assertEq(uint8(dispatcher.messageStatus(warm.message)), uint8(MessageState.Status.Succeeded));
        assertEq(token.balanceOf(PAYEE), 30);
        assertEq(token.balanceOf(caller), funded - 30);
    }
}

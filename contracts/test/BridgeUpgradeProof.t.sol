// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {
    TransparentUpgradeableProxy,
    ITransparentUpgradeableProxy
} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {ProxyAdmin} from "@openzeppelin/contracts/proxy/transparent/ProxyAdmin.sol";
import {SettlementRangeFixture} from "./SettlementRangeFixture.sol";
import {DevelopmentERC20} from "../contracts/dev/l1/DevelopmentERC20.sol";
import {DevelopmentProofFixtures} from "../contracts/dev/l1/DevelopmentProofFixtures.sol";
import {L1BridgeDispatcher} from "../contracts/l1/L1BridgeDispatcher.sol";
import {L1Settlement} from "../contracts/l1/L1Settlement.sol";
import {packRange} from "../contracts/l1/BatchManifest.sol";
import {AcceptedRecord, OutboxCheckpoint, acceptedID} from "../contracts/l1/SettlementRange.sol";
import {BridgeCodec as B} from "../contracts/shared/bridge/BridgeCodec.sol";
import {GenericCallerFactory} from "../contracts/shared/bridge/GenericCallerFactory.sol";
import {
    Direction,
    Envelope,
    IDispatcher,
    MessageRange,
    MessageType,
    SourceDomain
} from "../contracts/shared/bridge/Bridge.sol";
import {StateProof} from "../contracts/shared/proofs/StateProof.sol";

// Exercise the real Settlement → Dispatcher boundary with development proof routes.
contract BridgeUpgradeProofTest is SettlementRangeFixture {
    address constant PAYEE = address(0xCAFE);
    L1BridgeDispatcher dispatcher;
    DevelopmentERC20 token;
    address caller;
    bytes32 domain;
    bytes dispatcherArgs;

    function setUp() external {
        SourceDomain memory source =
            SourceDomain(2, NETWORK, block.chainid, INSTANCE, "out", 1, Direction.MetisToEthereum);
        domain = B.domain(source);
        deploySettlement(domain);
        registry.setProver(address(this), true);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("checkpointVersions(bytes32)", CONFIG_HASH),
            abi.encode(uint32(1))
        );
        address proxy = vm.computeCreateAddress(address(this), vm.getNonce(address(this)) + 2);
        GenericCallerFactory factory = new GenericCallerFactory(IDispatcher(proxy));
        caller = factory.callerAddress(domain, address(this));
        // K=1 gives each transfer an independent root.
        dispatcherArgs =
            abi.encode(source, uint64(1), factory, registry, uint64(0), address(99), address(98), address(97));
        address impl = deployCode("L1BridgeDispatcher.sol:L1BridgeDispatcher", dispatcherArgs);
        dispatcher = L1BridgeDispatcher(
            address(
                new TransparentUpgradeableProxy(
                    impl,
                    UPGRADE_OWNER,
                    abi.encodeCall(L1BridgeDispatcher.initialize, (address(this), bytes32("outbox")))
                )
            )
        );
        assertEq(address(dispatcher), proxy);
        token = new DevelopmentERC20("Credit", "CR", caller);
    }

    function upgrade(address proxy, address replacement) private {
        ProxyAdmin admin = ProxyAdmin(vm.computeCreateAddress(proxy, 1));
        vm.prank(UPGRADE_OWNER);
        admin.upgradeAndCall(ITransparentUpgradeableProxy(proxy), replacement, "");
    }

    function acceptP1(uint64 nonce, uint256 amount) private returns (MessageRange memory part, bytes32 root) {
        part.startNonce = nonce;
        part.rootCount = nonce + 1;
        part.messages = new Envelope[](1);
        part.messages[0] = Envelope(
            address(this),
            MessageType.GenericCall,
            abi.encode(address(token), abi.encodeCall(token.transfer, (PAYEE, amount)), 160_000)
        );
        root = B.messageID(domain, nonce, part.messages[0]);
        Range memory r = rangeFixture();
        r.v.post.executionHeight = nonce + 1;
        r.v.post.executionBlockHash = keccak256(abi.encode(root, nonce));
        r.v.post.executionStateRoot = keccak256(abi.encode(nonce, root));
        r.v.post.outbox = OutboxCheckpoint(true, domain, root, nonce + 1);
        initialVerifier().pin(abi.encode(r.v), hex"aa");
        registry.acceptRange(CONFIG_HASH, claim(r), hex"aa");
        uint64 h = r.v.post.consensusHeight;
        (, bytes32 id) = registry.readAcceptedRecord(h);
        part.rootProof = abi.encode(h, id);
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
        registry.acceptRange(P2, claim(r), hex"bb");
        next.pin(abi.encode(r.v), hex"bb");
        registry.acceptRange(P2, claim(r), hex"bb");
        (AcceptedRecord memory record,) = registry.readAcceptedRecord(3);
        assertEq(record.proofConfigHash, P2);
        assertEq(record.batchCommitment, r.v.batchCommitment);
    }

    function testFirstP1ConsumptionAfterP2Acceptance() external {
        (MessageRange memory warm, bytes32 first) = acceptP1(0, 13);
        (, bytes32 firstID) = registry.readAcceptedRecord(1);
        dispatcher.prepareGenericReceiving(1, firstID);
        dispatcher.pauseDelivery(true);
        MessageRange[] memory ranges = new MessageRange[](1);
        ranges[0] = warm;
        dispatcher.executeMessages(ranges, 0, false);
        (MessageRange memory cold, bytes32 second) = acceptP1(1, 17);
        acceptP2();
        vm.prank(UPGRADE_OWNER);
        registry.disableProofConfig(CONFIG_HASH);
        upgrade(address(registry), address(deployImplementation(registry.historyRegistry(), domain)));
        upgrade(address(dispatcher), deployCode("L1BridgeDispatcher.sol:L1BridgeDispatcher", dispatcherArgs));
        (,,, bool enabled) = registry.proofConfigs(CONFIG_HASH);
        assertFalse(enabled);
        assertEq(registry.latestAcceptedHeight(), 3);
        (AcceptedRecord memory old, bytes32 id) = registry.readAcceptedRecord(2);
        assertEq(old.proofConfigHash, CONFIG_HASH);
        assertEq(id, acceptedID(NETWORK, INSTANCE, old));
        assertEq(cold.rootProof, abi.encode(uint64(2), id));
        assertTrue(dispatcher.paused());
        dispatcher.pauseDelivery(false);

        old.proofConfigHash = P2;
        ranges[0] = cold;
        ranges[0].rootProof = abi.encode(uint64(2), acceptedID(NETWORK, INSTANCE, old));
        vm.expectRevert(StateProof.InvalidProof.selector);
        dispatcher.executeMessages(ranges, 0, false);
        assertEq(dispatcher.authenticatedRoots(2, second), 0);
        assertEq(dispatcher.authenticatedRoots(1, first), keccak256(warm.rootProof));
        assertEq(token.balanceOf(PAYEE), 0);
        uint256 funded = token.balanceOf(caller);
        ranges[0].rootProof = abi.encode(uint64(2), id);
        dispatcher.executeMessages(ranges, 0, true);
        assertEq(dispatcher.authenticatedRoots(2, second), keccak256(ranges[0].rootProof));
        ranges[0].rootProof = "";
        dispatcher.executeMessages(ranges, 0, false);
        assertEq(token.balanceOf(PAYEE), 17);
        ranges[0] = warm;
        ranges[0].rootProof = "";
        dispatcher.executeMessages(ranges, 0, true);
        dispatcher.executeMessages(ranges, 0, false);
        assertEq(token.balanceOf(PAYEE), 30);
        assertEq(token.balanceOf(caller), funded - 30);
    }
}

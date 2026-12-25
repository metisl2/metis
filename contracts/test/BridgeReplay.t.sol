// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Test} from "forge-std/Test.sol";
import {Bytes} from "@openzeppelin/contracts/utils/Bytes.sol";
import {AcceptedRecord, acceptedID} from "../contracts/l1/SettlementRange.sol";
import {L1Origin} from "../contracts/l2/origin/L1Origin.sol";
import {L2BridgeDispatcher} from "../contracts/l2/bridge/L2BridgeDispatcher.sol";
import {L2Outbox} from "../contracts/l2/bridge/L2Outbox.sol";
import {
    L1_ORIGIN,
    L2_OUTBOX,
    L2_BRIDGE_DISPATCHER,
    L2_CALLER_FACTORY,
    L2_ETH,
    SYSTEM_CALLER
} from "../contracts/l2/system/SystemAddresses.sol";
import {
    SourceDomain,
    StateOpenings,
    IDispatcher,
    IOutbox,
    ResultCode,
    MessageRange,
    BootstrapStage
} from "../contracts/shared/bridge/Bridge.sol";
import {BridgeCodec} from "../contracts/shared/bridge/BridgeCodec.sol";
import {AcceptedStorage} from "../contracts/shared/proofs/AcceptedStorage.sol";
import {DeploymentProof} from "../contracts/shared/proofs/DeploymentProof.sol";
import {StateProof} from "../contracts/shared/proofs/StateProof.sol";

/// @dev Replay an actual applied Origin, Settlement bootstrap and sealed Hub proof.
contract BridgeReplayTest is Test {
    L1Origin constant origins = L1Origin(L1_ORIGIN);
    L2Outbox constant outbox = L2Outbox(L2_OUTBOX);
    L2BridgeDispatcher constant dispatcher = L2BridgeDispatcher(L2_BRIDGE_DISPATCHER);
    address owner;
    bytes32 messageID;
    bytes32 slot;
    string cache;
    string status;

    struct Arguments {
        address admin;
        SourceDomain source;
        L2Outbox.Config config;
        AcceptedStorage.Route route;
        DeploymentProof.Deployment receiver;
        address escrow;
    }

    struct BootstrapProof {
        Arguments args;
        bytes32 origin;
        bytes32 id;
        AcceptedRecord record;
        StateOpenings proof;
    }

    function setUp() public {
        cache = vm.readFile("../spec/testvectors/bridge/cache.json");
        status = vm.readFile("../spec/testvectors/bridge/message-status.json");
        vm.chainId(vm.parseJsonUint(cache, ".chainId"));
        owner = vm.parseJsonAddress(cache, ".owner");
        messageID = vm.parseJsonBytes32(cache, ".messageID");
        slot = vm.parseJsonBytes32(cache, ".slot");
        assertEq(slot, keccak256(abi.encode(messageID, uint256(0))));
        deployCodeTo(
            "L2BridgeDispatcher.sol:L2BridgeDispatcher", vm.parseJsonBytes(cache, ".deployment"), L2_BRIDGE_DISPATCHER
        );
        deployCodeTo("GenericCallerFactory.sol:GenericCallerFactory", abi.encode(dispatcher), L2_CALLER_FACTORY);
        deployCodeTo("L2BridgeETH.sol:L2BridgeETH", L2_ETH);
        string memory boot = vm.readFile("../spec/testvectors/bridge/bootstrap.json");
        deployCodeTo("L1Origin.sol:L1Origin", vm.parseJsonBytes(boot, ".origin"), L1_ORIGIN);
        deployCodeTo("L2Outbox.sol:L2Outbox", vm.parseJsonBytes(boot, ".deployment"), L2_OUTBOX);
    }

    function _opening() private view returns (BootstrapProof memory p) {
        string memory boot = vm.readFile("../spec/testvectors/bridge/bootstrap.json");
        p.args = abi.decode(vm.parseJsonBytes(boot, ".deployment"), (Arguments));
        bytes memory callData = vm.parseJsonBytes(boot, ".calldata");
        (p.origin, p.id, p.record, p.proof) =
            abi.decode(Bytes.slice(callData, 4), (bytes32, bytes32, AcceptedRecord, StateOpenings));
        assertEq(callData, abi.encodeCall(L2Outbox.proveBootstrap, (p.origin, p.id, p.record, p.proof)));
        assertEq(p.id, vm.parseJsonBytes32(boot, ".acceptedID"));
        assertEq(p.id, acceptedID(p.args.route.network, p.args.route.instance, p.record));
    }

    function _start() private {
        BootstrapProof memory p = _opening();
        outbox.proveBootstrap(p.origin, p.id, p.record, p.proof);
        (uint64 height, BootstrapStage stage) = outbox.bootstrap();
        assertEq(height, origins.latest().blockNumber);
        assertEq(uint8(stage), 1);
        vm.expectRevert(IOutbox.InvalidRoute.selector);
        outbox.proveBootstrap(p.origin, p.id, p.record, p.proof);
        vm.prank(owner);
        dispatcher.prepareGenericReceiving();
        assertTrue(dispatcher.genericPrepared(dispatcher.sourceDomain()));
        L1Origin.Origin memory delivery = abi.decode(vm.parseJsonBytes(cache, ".origin"), (L1Origin.Origin));
        vm.prank(SYSTEM_CALLER);
        origins.setOrigin(delivery);
    }

    function _reject(BootstrapProof memory p) private {
        L2Outbox candidate = L2Outbox(deployCode("L2Outbox.sol:L2Outbox", abi.encode(p.args)));
        bytes32 computed = acceptedID(p.args.route.network, p.args.route.instance, p.record);
        vm.expectRevert(StateProof.InvalidProof.selector);
        candidate.proveBootstrap(p.origin, computed, p.record, p.proof);
        (, BootstrapStage stage) = candidate.bootstrap();
        assertEq(uint8(stage), 0);
    }

    function testHistoricalRouteAndRecordSubstitution() external {
        BootstrapProof memory p = _opening();
        bytes32 mask = bytes32(uint256(1));
        vm.expectRevert(StateProof.InvalidProof.selector);
        outbox.proveBootstrap(p.origin, p.id ^ mask, p.record, p.proof);
        p.record.proofConfigHash ^= mask;
        vm.expectRevert(StateProof.InvalidProof.selector);
        outbox.proveBootstrap(p.origin, p.id, p.record, p.proof);
        // A recomputed ID still needs the original account and all record words.
        _reject(p);
        p.record.proofConfigHash ^= mask;
        AcceptedStorage.Route memory route = p.args.route;
        route.deployment.codeHash ^= mask;
        _reject(p);
        route.deployment.codeHash ^= mask;
        address approved = route.deployment.account;
        route.deployment.account = dispatcher.hub();
        _reject(p);
        route.deployment.account = approved;
        route.instance ^= mask;
        _reject(p);
        route.instance ^= mask;
        route.network ^= mask;
        p.args.source.sourceNetworkInstanceId = route.network;
        _reject(p);
        _start();
    }

    function _rejectControls(address who) private {
        bytes memory err = abi.encodeWithSignature("OwnableUnauthorizedAccount(address)", who);
        bool disable = vm.load(address(dispatcher), slot) == 0;
        bool pause = !dispatcher.paused();
        vm.recordLogs();
        vm.startPrank(who);
        vm.expectRevert(err);
        dispatcher.setMessageDisabled(messageID, disable);
        vm.expectRevert(err);
        dispatcher.pauseDelivery(pause);
        vm.stopPrank();
        assertEq(vm.getRecordedLogs().length, 0);
    }

    function testDispatcherOwnerHandoff() external {
        _start();
        address successor = makeAddr("successor");
        vm.prank(owner);
        dispatcher.transferOwnership(successor);
        _rejectControls(successor);
        vm.startPrank(successor);
        dispatcher.acceptOwnership();
        dispatcher.setMessageDisabled(messageID, true);
        dispatcher.pauseDelivery(true);
        vm.stopPrank();
        _rejectControls(owner);
        _status(".status.disabled");
        assertTrue(dispatcher.paused());
    }

    function _status(string memory path) private view {
        uint256 expected = vm.parseJsonUint(status, path);
        assertEq(uint256(vm.load(address(dispatcher), slot)), expected);
        (ResultCode code, uint64 cutoff) = dispatcher.result(messageID);
        assertEq(uint8(code), expected);
        assertEq(cutoff, 0);
    }

    function _evict() private {
        L1Origin.Origin memory o = origins.latest();
        bytes32 id = origins.identity(o);
        uint64 capacity = origins.CAPACITY();
        for (uint64 i; i < capacity; ++i) {
            ++o.blockNumber;
            o.blockHash = keccak256(abi.encode(o.blockHash, i));
            vm.prank(SYSTEM_CALLER);
            origins.setOrigin(o);
        }
        vm.expectRevert();
        origins.getStateRoot(id);
    }

    function _ranges() private view returns (MessageRange[] memory rr) {
        bytes memory data = vm.parseJsonBytes(cache, ".execute");
        (rr,,) = abi.decode(Bytes.slice(data, 4), (MessageRange[], uint64, bool));
        assertEq(data, abi.encodeCall(IDispatcher.executeMessages, (rr, 0, false)));
        assertEq(messageID, BridgeCodec.messageID(dispatcher.sourceDomain(), rr[0].startNonce, rr[0].messages[0]));
        assertEq(keccak256(rr[0].rootProof), vm.parseJsonBytes32(cache, ".rootVector.proofHash"));
    }

    function testSealedRootAndPublicReplayAfterEviction() external {
        _start();
        MessageRange[] memory rr = _ranges();
        bytes32 root = vm.parseJsonBytes32(cache, ".rootVector.identity.root");
        uint256 snapshot = vm.snapshotState();
        _evict();
        vm.expectRevert();
        dispatcher.executeMessages(rr, 0, false);
        assertTrue(vm.revertToState(snapshot));
        bytes memory canonical = rr[0].rootProof;
        rr[0].rootProof = bytes.concat(canonical, hex"00");
        vm.expectRevert(StateProof.InvalidProof.selector);
        dispatcher.executeMessages(rr, 0, false);
        rr[0].rootProof = canonical;
        _rejectControls(address(this));
        vm.startPrank(owner);
        dispatcher.setMessageDisabled(messageID, true);
        dispatcher.pauseDelivery(true);
        vm.stopPrank();
        dispatcher.executeMessages(rr, 0, false);
        _status(".status.disabled");
        assertEq(dispatcher.authenticatedRoots(rr[0].rootCount, root), keccak256(canonical));
        _evict();
        vm.prank(owner);
        dispatcher.pauseDelivery(false);
        dispatcher.executeMessages(rr, 0, false);
        _status(".status.disabled");
        vm.prank(owner);
        dispatcher.setMessageDisabled(messageID, false);
        _status(".status.none");
        rr[0].rootProof = "";
        vm.prank(makeAddr("public submitter"));
        dispatcher.executeMessages(rr, 0, true);
        _status(".status.succeeded");
        vm.startPrank(owner);
        vm.expectRevert(IDispatcher.InvalidDelivery.selector);
        dispatcher.setMessageDisabled(messageID, true);
        vm.expectRevert(IDispatcher.InvalidDelivery.selector);
        dispatcher.setMessageDisabled(messageID, false);
        vm.stopPrank();
        vm.recordLogs();
        dispatcher.executeMessages(rr, 0, false);
        assertEq(vm.getRecordedLogs().length, 0);
        assertEq(dispatcher.authenticatedRoots(rr[0].rootCount, root), keccak256(canonical));
        rr[0].auxiliaryHashes[0] ^= bytes32(uint256(1));
        vm.expectRevert();
        dispatcher.executeMessages(rr, 0, false);
    }
}

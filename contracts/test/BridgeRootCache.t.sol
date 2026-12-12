// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Bytes} from "@openzeppelin/contracts/utils/Bytes.sol";
import {BridgeCodec} from "../contracts/shared/bridge/BridgeCodec.sol";
import {Test} from "forge-std/Test.sol";
import {L2ExecutorRegistry} from "../contracts/l2/roles/L2ExecutorRegistry.sol";
import {L1Origin} from "../contracts/l2/origin/L1Origin.sol";
import {L2BridgeDispatcher} from "../contracts/l2/bridge/L2BridgeDispatcher.sol";
import {L2FeeLedger} from "../contracts/l2/bridge/L2FeeLedger.sol";
import {EpochIMT} from "../contracts/shared/proofs/EpochIMT.sol";
import {Outcome} from "../contracts/shared/bridge/AssetRetirement.sol";
import {GenericDelivery} from "../contracts/shared/bridge/GenericDelivery.sol";
import {
    L2_BRIDGE_DISPATCHER,
    L2_CALLER_FACTORY,
    L2_EXECUTOR_REGISTRY,
    L2_FEE_LEDGER,
    L2_ETH,
    L1_ORIGIN,
    SYSTEM_CALLER
} from "../contracts/l2/system/SystemAddresses.sol";

/// @dev Generic target with authority to rotate the registry work address during delivery.
contract RotatingTarget {
    address private immutable successor;

    constructor(address newExecutor) {
        successor = newExecutor;
    }

    fallback() external {
        L2ExecutorRegistry(L2_EXECUTOR_REGISTRY).setExecutor(successor);
    }
}

/// @dev Checks that an already authenticated Ethereum root remains usable after origin eviction.
contract BridgeRootCacheTest is Test {
    L1Origin private constant origins = L1Origin(L1_ORIGIN);
    L2BridgeDispatcher private constant dispatcher = L2BridgeDispatcher(L2_BRIDGE_DISPATCHER);
    L2FeeLedger private constant ledger = L2FeeLedger(L2_FEE_LEDGER);

    function install(string memory v, address registryOwner, address executor)
        private
        returns (L1Origin.Origin memory latest)
    {
        vm.chainId(vm.parseJsonUint(v, ".chainId"));
        address owner = vm.parseJsonAddress(v, ".owner");
        bytes memory start = vm.parseJsonBytes(v, ".initial");
        deployCodeTo("L1Origin.sol:L1Origin", start, L1_ORIGIN);
        deployCodeTo(
            "L2BridgeDispatcher.sol:L2BridgeDispatcher", vm.parseJsonBytes(v, ".deployment"), L2_BRIDGE_DISPATCHER
        );
        deployCodeTo("GenericCallerFactory.sol:GenericCallerFactory", abi.encode(dispatcher), L2_CALLER_FACTORY);
        deployCodeTo(
            "L2ExecutorRegistry.sol:L2ExecutorRegistry", abi.encode(registryOwner, executor), L2_EXECUTOR_REGISTRY
        );
        deployCodeTo("L2FeeLedger.sol:L2FeeLedger", L2_FEE_LEDGER);
        deployCodeTo("L2BridgeETH.sol:L2BridgeETH", L2_ETH);
        vm.prank(owner);
        invoke(vm.parseJsonBytes(v, ".enable"));
        latest = abi.decode(vm.parseJsonBytes(v, ".origin"), (L1Origin.Origin));
        vm.prank(SYSTEM_CALLER);
        origins.setOrigin(latest);
    }

    function testWaitingRootSurvivesOriginEviction() external {
        string memory v = vm.readFile("../spec/testvectors/bridge/cache.json");
        address owner = vm.parseJsonAddress(v, ".owner");
        L1Origin.Origin memory latest = install(v, owner, makeAddr("registered worker"));
        bytes32 referenceID = origins.identity(latest);
        bytes memory delivery = vm.parseJsonBytes(v, ".execute");
        uint256 beforeCache = vm.snapshotState();
        evict(latest);
        (bool opened,) = address(dispatcher).call(delivery);
        assertFalse(opened);
        assertTrue(vm.revertToState(beforeCache));

        vm.prank(owner);
        dispatcher.pauseDelivery(true);
        invoke(delivery);
        string memory rootVector = vm.readFile("../spec/testvectors/bridge/root.json");
        (bool cached,) = dispatcher.authenticatedRoots(vm.parseJsonBytes32(rootVector, ".id"));
        assertTrue(cached);
        assertEq(ledger.totalEarnedETHWei(), 0);
        evict(latest);
        vm.expectRevert();
        origins.getStateRoot(referenceID);
        vm.prank(owner);
        dispatcher.pauseDelivery(false);
        invoke(delivery);
        uint256 fee = vm.parseJsonUint(v, ".fee");
        assertEq(ledger.totalEarnedETHWei(), fee);
        assertEq(uint8(dispatcher.outcomes(vm.parseJsonBytes32(v, ".messageID"))), uint8(Outcome.Succeeded));
        invoke(delivery);
        assertEq(ledger.totalEarnedETHWei(), fee);
    }

    function testPublicDeliveryAcrossWorkerRotation() external {
        string memory v = vm.readFile("../spec/testvectors/bridge/cache.json");
        bytes memory delivery = vm.parseJsonBytes(v, ".execute");
        (
            GenericDelivery.RootIdentity memory root,
            L2BridgeDispatcher.RootProof memory proof,
            bytes memory envelope,
            bytes32[] memory aux
        ) = abi.decode(
            Bytes.slice(delivery, 4), (GenericDelivery.RootIdentity, L2BridgeDispatcher.RootProof, bytes, bytes32[])
        );
        BridgeCodec.Envelope memory message = abi.decode(envelope, (BridgeCodec.Envelope));
        BridgeCodec.GenericCall memory action = abi.decode(message.payload, (BridgeCodec.GenericCall));
        address owner = action.target;
        address worker = makeAddr("worker");
        address successor = makeAddr("new worker");
        install(v, owner, address(0));
        // Keep the fixture's real origin and storage openings. Only the Generic target call rotates the work address.
        vm.mockFunction(action.target, address(new RotatingTarget(successor)), action.data);
        L2ExecutorRegistry roles = L2ExecutorRegistry(L2_EXECUTOR_REGISTRY);
        vm.prank(owner);
        roles.setExecutor(worker);
        vm.prank(worker);
        vm.expectRevert();
        roles.setExecutor(worker);
        vm.expectEmit(true, true, false, false, L2_EXECUTOR_REGISTRY);
        emit L2ExecutorRegistry.ExecutorChanged(worker, address(0));
        vm.prank(owner);
        roles.setExecutor(address(0));
        GenericDelivery.ExecutionBatch memory batch;
        batch.roots = new GenericDelivery.RootInput[](1);
        batch.roots[0] = GenericDelivery.RootInput(root, abi.encode(proof));
        bytes[] memory envelopes = new bytes[](1);
        envelopes[0] = envelope;
        batch.ranges = new GenericDelivery.MessageRange[](1);
        batch.ranges[0] = GenericDelivery.MessageRange(0, message.sourceNonce, envelopes, aux);
        bytes32 id = vm.parseJsonBytes32(v, ".messageID");
        assertEq(uint8(dispatcher.outcomes(id)), uint8(Outcome.None));
        // First delivery of the same proof through the range and batch entries in independent states.
        uint256 beforeDelivery = vm.snapshotState();
        vm.prank(worker);
        dispatcher.executeRange(root, proof, envelopes, aux);
        assertEq(uint8(dispatcher.outcomes(id)), uint8(Outcome.Succeeded));
        assertEq(ledger.totalEarnedETHWei(), message.sourceFee.amountWei);
        assertTrue(vm.revertToState(beforeDelivery));

        // A former worker submits while the registered address is zero. Its callback registers the successor.
        vm.prank(worker);
        dispatcher.executeMessages(batch);
        assertEq(roles.executor(), successor);
        assertEq(uint8(dispatcher.outcomes(id)), uint8(Outcome.Succeeded));
        assertEq(ledger.totalEarnedETHWei(), message.sourceFee.amountWei);

        vm.recordLogs();
        vm.prank(successor);
        dispatcher.execute(root, proof, envelope, aux);
        dispatcher.executeRange(root, proof, envelopes, aux);
        vm.prank(worker);
        dispatcher.executeMessages(batch);
        assertEq(vm.getRecordedLogs().length, 0);
        assertEq(ledger.totalEarnedETHWei(), message.sourceFee.amountWei);
        aux[0] ^= bytes32(uint256(1));
        vm.expectRevert(EpochIMT.InvalidRange.selector);
        dispatcher.execute(root, proof, envelope, aux);

        vm.prank(worker);
        vm.expectRevert(L2FeeLedger.InvalidClaim.selector);
        ledger.claimAllETH(worker);
        vm.prank(owner);
        ledger.claimAllETH(owner);
        assertEq(ledger.totalClaimedETHWei(), message.sourceFee.amountWei);
    }

    function evict(L1Origin.Origin memory o) private {
        uint64 capacity = origins.CAPACITY();
        for (uint64 i = 0; i < capacity; ++i) {
            ++o.blockNumber;
            o.blockHash = keccak256(abi.encode(o.blockHash, i));
            vm.prank(SYSTEM_CALLER);
            origins.setOrigin(o);
        }
    }

    function invoke(bytes memory callData) private {
        (bool ok, bytes memory reason) = address(dispatcher).call(callData);
        if (!ok) {
            assembly ("memory-safe") { revert(add(reason, 32), mload(reason)) }
        }
    }
}

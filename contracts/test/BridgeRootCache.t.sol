// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {MessageState} from "../contracts/shared/bridge/MessageState.sol";

import {Bytes} from "@openzeppelin/contracts/utils/Bytes.sol";
import {BridgeCodec} from "../contracts/shared/bridge/BridgeCodec.sol";
import {Test} from "forge-std/Test.sol";
import {L1Origin} from "../contracts/l2/origin/L1Origin.sol";
import {L2BridgeDispatcher} from "../contracts/l2/bridge/L2BridgeDispatcher.sol";
import {L2FeeLedger} from "../contracts/l2/bridge/L2FeeLedger.sol";
import {EpochIMT} from "../contracts/shared/proofs/EpochIMT.sol";

import {GenericDelivery} from "../contracts/shared/bridge/GenericDelivery.sol";
import {
    L2_BRIDGE_DISPATCHER,
    L2_CALLER_FACTORY,
    L2_FEE_LEDGER,
    L2_ETH,
    L1_ORIGIN,
    SYSTEM_CALLER
} from "../contracts/l2/system/SystemAddresses.sol";

/// @dev A nominated fee ledger owner accepts ownership in the delivery callback.
contract AcceptingTarget {
    fallback() external {
        L2FeeLedger(L2_FEE_LEDGER).acceptOwnership();
    }
}

/// @dev Checks that an already authenticated Ethereum root remains usable after origin eviction.
contract BridgeRootCacheTest is Test {
    L1Origin private constant origins = L1Origin(L1_ORIGIN);
    L2BridgeDispatcher private constant dispatcher = L2BridgeDispatcher(L2_BRIDGE_DISPATCHER);
    L2FeeLedger private constant ledger = L2FeeLedger(L2_FEE_LEDGER);

    function install(string memory v, address ledgerOwner) private returns (L1Origin.Origin memory latest) {
        vm.chainId(vm.parseJsonUint(v, ".chainId"));
        address owner = vm.parseJsonAddress(v, ".owner");
        bytes memory start = vm.parseJsonBytes(v, ".initial");
        deployCodeTo("L1Origin.sol:L1Origin", start, L1_ORIGIN);
        deployCodeTo(
            "L2BridgeDispatcher.sol:L2BridgeDispatcher", vm.parseJsonBytes(v, ".deployment"), L2_BRIDGE_DISPATCHER
        );
        deployCodeTo("GenericCallerFactory.sol:GenericCallerFactory", abi.encode(dispatcher), L2_CALLER_FACTORY);
        deployCodeTo("L2FeeLedger.sol:L2FeeLedger", abi.encode(ledgerOwner), L2_FEE_LEDGER);
        deployCodeTo("L2BridgeETH.sol:L2BridgeETH", L2_ETH);
        vm.prank(owner);
        invoke(vm.parseJsonBytes(v, ".enable"));
        latest = abi.decode(vm.parseJsonBytes(v, ".origin"), (L1Origin.Origin));
        vm.prank(SYSTEM_CALLER);
        origins.setOrigin(latest);
    }

    function testDispatcherOwnerHandoff() external {
        string memory v = vm.readFile("../spec/testvectors/bridge/cache.json");
        address owner = vm.parseJsonAddress(v, ".owner");
        bytes32 id = vm.parseJsonBytes32(v, ".messageID");
        install(v, owner);
        address next = makeAddr("new owner");
        vm.prank(owner);
        dispatcher.transferOwnership(next);
        _rejectControls(next, id);
        vm.startPrank(next);
        dispatcher.acceptOwnership();
        dispatcher.setMessageDisabled(id, true);
        dispatcher.pauseDelivery(true);
        vm.stopPrank();
        _rejectControls(owner, id);
        assertEq(uint8(dispatcher.messageStatus(id)), 3);
        assertTrue(dispatcher.deliveryPaused());
    }

    function _rejectControls(address account, bytes32 id) private {
        bytes memory unauthorized = abi.encodeWithSignature("OwnableUnauthorizedAccount(address)", account);
        bool disable = uint8(dispatcher.messageStatus(id)) == 0;
        bool pause = !dispatcher.deliveryPaused();
        vm.recordLogs();
        vm.startPrank(account);
        vm.expectRevert(unauthorized);
        dispatcher.setMessageDisabled(id, disable);
        vm.expectRevert(unauthorized);
        dispatcher.pauseDelivery(pause);
        vm.stopPrank();
        assertEq(vm.getRecordedLogs().length, 0);
    }

    function testWaitingRootSurvivesOriginEviction() external {
        string memory v = vm.readFile("../spec/testvectors/bridge/cache.json");
        address owner = vm.parseJsonAddress(v, ".owner");
        L1Origin.Origin memory latest = install(v, owner);
        bytes32 referenceID = origins.identity(latest);
        bytes memory delivery = vm.parseJsonBytes(v, ".execute");
        uint256 beforeCache = vm.snapshotState();
        evict(latest);
        (bool opened,) = address(dispatcher).call(delivery);
        assertFalse(opened);
        assertTrue(vm.revertToState(beforeCache));

        string memory vector = vm.readFile("../spec/testvectors/bridge/message-status.json");
        bytes32 id = vm.parseJsonBytes32(vector, ".messageID");
        bytes32 slot = vm.parseJsonBytes32(vector, ".slot");
        assertEq(id, vm.parseJsonBytes32(v, ".messageID"));
        assertEq(slot, keccak256(abi.encode(id, uint256(0))));
        vm.expectRevert(abi.encodeWithSignature("OwnableUnauthorizedAccount(address)", address(this)));
        dispatcher.setMessageDisabled(id, true);
        vm.expectRevert(abi.encodeWithSignature("OwnableUnauthorizedAccount(address)", address(this)));
        dispatcher.pauseDelivery(true);
        vm.prank(owner);
        dispatcher.setMessageDisabled(id, true);
        assertEq(uint256(vm.load(address(dispatcher), slot)), vm.parseJsonUint(vector, ".status.disabled"));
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
        assertEq(uint8(dispatcher.messageStatus(id)), 3);
        assertEq(ledger.totalEarnedETHWei(), 0);
        vm.prank(owner);
        dispatcher.setMessageDisabled(id, false);
        invoke(delivery);
        vm.startPrank(owner);
        vm.expectRevert(MessageState.MessageAlreadyTerminal.selector);
        dispatcher.setMessageDisabled(id, true);
        vm.expectRevert(MessageState.MessageAlreadyTerminal.selector);
        dispatcher.setMessageDisabled(id, false);
        vm.stopPrank();
        assertEq(uint256(vm.load(address(dispatcher), slot)), vm.parseJsonUint(vector, ".status.succeeded"));
        uint256 fee = vm.parseJsonUint(v, ".fee");
        assertEq(ledger.totalEarnedETHWei(), fee);
        assertEq(
            uint8(dispatcher.messageStatus(vm.parseJsonBytes32(v, ".messageID"))), uint8(MessageState.Status.Succeeded)
        );
        invoke(delivery);
        assertEq(ledger.totalEarnedETHWei(), fee);
    }

    function testPublicDeliveryAcrossFeeLedgerHandover() external {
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
        address successor = action.target;
        address owner = makeAddr("fee ledger owner");
        address sender = makeAddr("public submitter");
        install(v, owner);
        // Keep the fixture's real origin and storage openings. Only replace the target callback.
        vm.mockFunction(successor, address(new AcceptingTarget()), action.data);
        vm.prank(owner);
        ledger.transferOwnership(successor);
        GenericDelivery.ExecutionBatch memory batch;
        batch.roots = new GenericDelivery.RootInput[](1);
        batch.roots[0] = GenericDelivery.RootInput(root, abi.encode(proof));
        bytes[] memory envelopes = new bytes[](1);
        envelopes[0] = envelope;
        batch.ranges = new GenericDelivery.MessageRange[](1);
        batch.ranges[0] = GenericDelivery.MessageRange(0, message.sourceNonce, envelopes, aux);
        bytes32 id = vm.parseJsonBytes32(v, ".messageID");
        assertEq(uint8(dispatcher.messageStatus(id)), uint8(MessageState.Status.None));
        // First delivery of the same proof through the range and batch entries in independent states.
        uint256 beforeDelivery = vm.snapshotState();
        vm.prank(sender);
        dispatcher.executeRange(root, proof, envelopes, aux);
        assertEq(uint8(dispatcher.messageStatus(id)), uint8(MessageState.Status.Succeeded));
        assertEq(ledger.totalEarnedETHWei(), message.sourceFee.amountWei);
        assertTrue(vm.revertToState(beforeDelivery));

        batch.roots[0].authenticationEvidence = bytes.concat(abi.encode(proof), hex"00");
        vm.expectRevert(GenericDelivery.InvalidDelivery.selector);
        dispatcher.executeMessages(batch);
        batch.roots[0].authenticationEvidence = abi.encode(proof);

        // A public sender delivers the batch while the callback completes the Fee Ledger handover.
        vm.prank(sender);
        dispatcher.executeMessages(batch);
        assertEq(ledger.owner(), successor);
        assertEq(uint8(dispatcher.messageStatus(id)), uint8(MessageState.Status.Succeeded));
        assertEq(ledger.totalEarnedETHWei(), message.sourceFee.amountWei);

        batch.roots[0].authenticationEvidence = "";
        vm.recordLogs();
        vm.prank(successor);
        dispatcher.execute(root, proof, envelope, aux);
        dispatcher.executeRange(root, proof, envelopes, aux);
        vm.prank(sender);
        dispatcher.executeMessages(batch);
        assertEq(vm.getRecordedLogs().length, 0);
        assertEq(ledger.totalEarnedETHWei(), message.sourceFee.amountWei);
        aux[0] ^= bytes32(uint256(1));
        vm.expectRevert(EpochIMT.InvalidRange.selector);
        dispatcher.executeMessages(batch);
        vm.expectRevert(EpochIMT.InvalidRange.selector);
        dispatcher.execute(root, proof, envelope, aux);

        vm.prank(sender);
        vm.expectRevert(L2FeeLedger.InvalidClaim.selector);
        ledger.claimAllETH(sender);
        vm.prank(owner);
        vm.expectRevert(L2FeeLedger.InvalidClaim.selector);
        ledger.claimAllETH(owner);
        vm.prank(successor);
        ledger.claimAllETH(successor);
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

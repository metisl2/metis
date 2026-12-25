// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {BridgeFixture} from "./BridgeFixture.sol";
import {L2Outbox} from "../contracts/l2/bridge/L2Outbox.sol";
import {IOutbox, StateOpening, StateOpenings, BootstrapStage, AssetKind} from "../contracts/shared/bridge/Bridge.sol";
import {AcceptedRecord, acceptedID} from "../contracts/l1/SettlementRange.sol";
import {L1Origin} from "../contracts/l2/origin/L1Origin.sol";
import {SYSTEM_CALLER} from "../contracts/l2/system/SystemAddresses.sol";

contract BridgeBootstrapTest is BridgeFixture {
    function testAppliedOriginAndHistoricalSettlement() external {
        vm.expectRevert();
        l2.prepareGenericReceiving();
        (bytes32 s, bytes32 root, uint64 g) = outbox.executionCheckpoint();
        assertEq(abi.encode(s, root, g), new bytes(96));
        _bootstrap();
        (uint64 blockNumber, BootstrapStage stage) = outbox.bootstrap();
        assertEq(blockNumber, 80);
        assertEq(uint8(stage), 1);
        l2.prepareGenericReceiving();
        (s, root, g) = outbox.executionCheckpoint();
        assertEq(abi.encode(s, root, g), new bytes(96));
        l1.prepareGenericReceiving(1, bytes32(uint256(1)));
        (bytes32 state, StateOpening memory p) = _slot(address(l1), _m(me, 2));
        L1Origin.Origin memory old = L1Origin.Origin(79, 79, bytes32(uint256(79)), state, E, bytes32(uint256(6)));
        bytes32 oldID = origins.identity(old);
        vm.prank(SYSTEM_CALLER);
        origins.setOrigin(old);
        vm.expectRevert();
        outbox.enableGenericSending(oldID, p);
        bytes32 origin = _apply(state);
        outbox.enableGenericSending(origin, p);
        vm.expectRevert();
        outbox.enableGenericSending(origin, p);
        (s, root, g) = outbox.executionCheckpoint();
        assertEq(s, me);
        assertEq(root, 0);
        assertEq(g, 0);
        outbox.pauseSending(true);
        (s, root, g) = outbox.executionCheckpoint();
        assertEq(s, me);
        assertEq(root, 0);
        assertEq(g, 0);
    }

    function testBootstrapRequiresPostGenesisExecutionHeight() external {
        StateOpenings memory p;
        (p.account, p.values) = abi.decode(vm.parseJsonBytes(vector, ".bootstrap"), (bytes[], bytes[][]));
        AcceptedRecord memory record = abi.decode(vm.parseJsonBytes(vector, ".record"), (AcceptedRecord));
        bytes32 id = vm.parseJsonBytes32(vector, ".acceptedID");
        assertEq(acceptedID(M, vm.parseJsonBytes32(vector, ".instance"), record), id);
        assertEq(record.postAnchor.executionHeight, 42);
        assertEq(p.values.length, 14);
        // Keep the same authenticated record and opening. Only Genesis E changes.
        for (uint64 g = 41; g <= 43; ++g) {
            L2Outbox candidate =
                L2Outbox(deployCode("L2Outbox.sol:L2Outbox", _outboxArgs(address(l1), address(escrow), g)));
            assertEq(candidate.genesisExecutionHeight(), g);
            if (g >= 42) vm.expectRevert(IOutbox.InvalidRoute.selector);
            candidate.proveBootstrap(bootstrapID, id, record, p);
            (uint64 blockNumber, BootstrapStage stage) = candidate.bootstrap();
            assertEq(blockNumber, g == 41 ? 80 : 0);
            assertEq(uint8(stage), g == 41 ? 1 : 0);
            (bytes32 source, bytes32 root, uint64 count) = candidate.executionCheckpoint();
            assertEq(abi.encode(source, root, count), new bytes(96));
        }
    }

    function testHistoricalIdentityAndRecordOpening() external {
        StateOpenings memory p;
        (p.account, p.values) = abi.decode(vm.parseJsonBytes(vector, ".bootstrap"), (bytes[], bytes[][]));
        AcceptedRecord memory record = abi.decode(vm.parseJsonBytes(vector, ".record"), (AcceptedRecord));
        bytes32 id = vm.parseJsonBytes32(vector, ".acceptedID");
        vm.expectRevert();
        outbox.proveBootstrap(bootstrapID, bytes32(uint256(id) + 1), record, p);
        record.postAnchor.executionHeight = 10;
        vm.expectRevert();
        outbox.proveBootstrap(bootstrapID, id, record, p);
        record.postAnchor.executionHeight = 42;
        outbox.proveBootstrap(bootstrapID, id, record, p);
        vm.expectRevert();
        outbox.proveBootstrap(bootstrapID, id, record, p);
        bytes32 c = _register(AssetKind.METIS, 1, 2);
        _withdrawal(c);
        (bytes32 s, bytes32 root, uint64 g) = outbox.executionCheckpoint();
        assertEq(s, me);
        assertEq(root, 0);
        assertEq(g, 0);
    }
}

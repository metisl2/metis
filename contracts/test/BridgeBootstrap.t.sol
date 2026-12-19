// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Bytes} from "@openzeppelin/contracts/utils/Bytes.sol";
import {AcceptedRecord, acceptedID} from "../contracts/l1/SettlementRange.sol";
import {Test} from "forge-std/Test.sol";
import {L1_ORIGIN} from "../contracts/l2/system/SystemAddresses.sol";
import {L2BridgeDispatcher} from "../contracts/l2/bridge/L2BridgeDispatcher.sol";
import {BridgeCodec as B} from "../contracts/shared/bridge/BridgeCodec.sol";
import {AcceptedStorage} from "../contracts/shared/proofs/AcceptedStorage.sol";
import {StateProof} from "../contracts/shared/proofs/StateProof.sol";
import {DeploymentProof} from "../contracts/shared/proofs/DeploymentProof.sol";

/// @dev Checks bridge preparation from an applied origin and an authenticated historical settlement deployment.
contract BridgeBootstrapTest is Test {
    struct Arguments {
        address owner;
        B.SourceDomain source;
        uint64 genesisE;
        AcceptedStorage.Route route;
        DeploymentProof.Deployment hub;
        uint64 capacity;
    }

    struct Fixture {
        Arguments args;
        bytes callData;
        bytes32 originID;
        bytes32 id;
        AcceptedRecord record;
        AcceptedStorage.Proof proof;
    }

    function fixture() private returns (Fixture memory d) {
        string memory v = vm.readFile("../spec/testvectors/bridge/bootstrap.json");
        deployCodeTo("L1Origin.sol:L1Origin", vm.parseJsonBytes(v, ".origin"), L1_ORIGIN);
        d.args = abi.decode(vm.parseJsonBytes(v, ".deployment"), (Arguments));
        vm.chainId(d.args.source.targetChainId);
        d.callData = vm.parseJsonBytes(v, ".calldata");
        (, d.originID, d.id, d.record, d.proof) =
            abi.decode(Bytes.slice(d.callData, 4), (bytes32, bytes32, bytes32, AcceptedRecord, AcceptedStorage.Proof));
    }

    function deploy(Arguments memory a) private returns (L2BridgeDispatcher) {
        return new L2BridgeDispatcher(a.owner, a.source, a.genesisE, a.route, a.hub, a.capacity);
    }

    function testAppliedOriginAndHistoricalSettlement() external {
        Fixture memory d = fixture();
        L2BridgeDispatcher dispatcher = deploy(d.args);
        vm.prank(d.args.owner);
        (bool ok, bytes memory result) = address(dispatcher).call(d.callData);
        if (!ok) {
            assembly ("memory-safe") { revert(add(result, 32), mload(result)) }
        }
        assertTrue(dispatcher.receivePrepared(B.domain(d.args.source)));
        vm.prank(d.args.owner);
        vm.expectRevert(L2BridgeDispatcher.InvalidBootstrap.selector);
        (ok,) = address(dispatcher).call(d.callData);
    }

    function testHistoricalIdentityAndRecordOpening() external {
        Fixture memory d = fixture();
        AcceptedStorage.Route memory route = d.args.route;
        assertEq(acceptedID(route.network, route.instance, d.record), d.id);
        L2BridgeDispatcher dispatcher = deploy(d.args);
        // A substituted proof configuration must fail with the original ID
        // and when the sender also changes the ID to match the false record.
        bytes32 mask = bytes32(uint256(1));
        bytes32 domain = B.domain(d.args.source);
        vm.startPrank(d.args.owner);
        vm.expectRevert(StateProof.InvalidProof.selector);
        dispatcher.enableReceiving(domain, d.originID, d.id ^ mask, d.record, d.proof);
        d.record.proofConfigHash ^= mask;
        vm.expectRevert(StateProof.InvalidProof.selector);
        dispatcher.enableReceiving(domain, d.originID, d.id, d.record, d.proof);
        vm.expectRevert(StateProof.InvalidProof.selector);
        dispatcher.enableReceiving(
            domain, d.originID, acceptedID(route.network, route.instance, d.record), d.record, d.proof
        );
        d.record.proofConfigHash ^= mask;
        assertFalse(dispatcher.receivePrepared(domain));
        vm.stopPrank();

        route.deployment.codeHash ^= mask;
        rejectRoute(d);
        route.deployment.codeHash ^= mask;
        address settlement = route.deployment.account;
        route.deployment.account = d.args.hub.account;
        rejectRoute(d);
        route.deployment.account = settlement;
        route.instance ^= mask;
        rejectRoute(d);
        route.instance ^= mask;
        route.network ^= mask;
        d.args.source.targetNetworkInstanceId = route.network;
        rejectRoute(d);
    }

    // Recompute the claimed ID so that rejection requires the historical
    // account or business storage proof.
    function rejectRoute(Fixture memory d) private {
        L2BridgeDispatcher dispatcher = deploy(d.args);
        bytes32 domain = B.domain(d.args.source);
        bytes32 id = acceptedID(d.args.route.network, d.args.route.instance, d.record);
        vm.prank(d.args.owner);
        vm.expectRevert(StateProof.InvalidProof.selector);
        dispatcher.enableReceiving(domain, d.originID, id, d.record, d.proof);
        assertFalse(dispatcher.receivePrepared(domain));
    }
}

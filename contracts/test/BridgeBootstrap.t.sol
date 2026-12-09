// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {InstanceTransition} from "../contracts/shared/bridge/OutboxInstances.sol";
import {Test} from "forge-std/Test.sol";
import {L1Origin} from "../contracts/l2/origin/L1Origin.sol";
import {L1_ORIGIN} from "../contracts/l2/system/SystemAddresses.sol";
import {L2BridgeDispatcher} from "../contracts/l2/bridge/L2BridgeDispatcher.sol";
import {BridgeCodec as B} from "../contracts/shared/bridge/BridgeCodec.sol";
import {AcceptedStorage} from "../contracts/shared/proofs/AcceptedStorage.sol";
import {StateProof} from "../contracts/shared/proofs/StateProof.sol";
import {HistoricalDeployment} from "../contracts/shared/proofs/HistoricalDeployment.sol";

/// @dev Checks bridge preparation from an applied origin and an authenticated historical settlement deployment.
contract BridgeBootstrapTest is Test {
    function testAppliedOriginAndHistoricalSettlement() external {
        string memory v = vm.readFile("../spec/testvectors/bridge/bootstrap.json");
        L1Origin.Origin memory origin = abi.decode(vm.parseJsonBytes(v, ".origin"), (L1Origin.Origin));
        deployCodeTo("L1Origin.sol:L1Origin", abi.encode(origin), L1_ORIGIN);
        (
            address owner,
            B.SourceDomain memory source,
            uint64 genesisE,
            AcceptedStorage.Route memory route,
            HistoricalDeployment.Proxy memory hub,
            uint64 capacity,
            InstanceTransition memory transition
        ) = abi.decode(
            vm.parseJsonBytes(v, ".deployment"),
            (
                address,
                B.SourceDomain,
                uint64,
                AcceptedStorage.Route,
                HistoricalDeployment.Proxy,
                uint64,
                InstanceTransition
            )
        );
        vm.chainId(source.targetChainId);
        L2BridgeDispatcher dispatcher =
            new L2BridgeDispatcher(owner, source, genesisE, route, hub, capacity, transition);
        bytes memory callData = vm.parseJsonBytes(v, ".calldata");
        vm.prank(owner);
        (bool ok, bytes memory result) = address(dispatcher).call(callData);
        if (!ok) {
            assembly ("memory-safe") { revert(add(result, 32), mload(result)) }
        }
        assertTrue(dispatcher.receivePrepared(B.domain(source)));
        vm.prank(owner);
        vm.expectRevert(L2BridgeDispatcher.InvalidBootstrap.selector);
        (ok,) = address(dispatcher).call(callData);

        // Same record and openings under another approved implementation must fail.
        route.deployment.implementation.codeHash ^= bytes32(uint256(1));
        dispatcher = new L2BridgeDispatcher(owner, source, genesisE, route, hub, capacity, transition);
        vm.prank(owner);
        vm.expectRevert(StateProof.InvalidProof.selector);
        (ok,) = address(dispatcher).call(callData);
        assertFalse(dispatcher.receivePrepared(B.domain(source)));
    }
}

// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {TransparentUpgradeableProxy} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {SettlementVerifierFixture} from "./SettlementVerifierFixture.sol";
import {IProofVerifier} from "../contracts/l1/IProofVerifier.sol";
import {Test} from "forge-std/Test.sol";
import {HistoryRegistry} from "../contracts/l1/HistoryRegistry.sol";
import {L1Settlement} from "../contracts/l1/L1Settlement.sol";
import {
    SettlementProgram,
    settlementProgramCommitment,
    productionProofConfigHash,
    settlementInstanceID
} from "../contracts/l1/SettlementConfig.sol";

contract SettlementConfigTest is Test {
    function testProductionConfigurationVector() external {
        string memory json = vm.readFile("../spec/testvectors/da/settlement-config.json");
        SettlementProgram memory program = SettlementProgram(
            vm.parseJsonBytes32(json, ".settlementProgram.aggregationProgramID"),
            vm.parseJsonBytes32(json, ".settlementProgram.childProgramsCommitment"),
            vm.parseJsonBytes32(json, ".settlementProgram.verificationKeyCommitment"),
            vm.parseJsonBytes32(json, ".settlementProgram.backendJournalSchema")
        );
        bytes32 commitment = settlementProgramCommitment(program);
        assertEq(commitment, vm.parseJsonBytes32(json, ".settlementProgramCommitment"));
        address registry = vm.parseJsonAddress(json, ".history");
        vm.etch(
            registry,
            address(
                new HistoryRegistry(
                    vm.parseJsonBytes32(json, ".genesisHash"),
                    vm.parseJsonBytes32(json, ".historyInstance"),
                    uint64(vm.parseJsonUint(json, ".gloasEpoch")),
                    uint64(vm.parseJsonUint(json, ".slotsPerEpoch")),
                    uint32(vm.parseJsonUint(json, ".historyVersion"))
                )
            )
            .code
        );
        assertEq(HistoryRegistry(registry).historyVersion(), vm.parseJsonUint(json, ".historyVersion"));
        uint32 initialVersion = uint32(vm.parseJsonUint(json, ".initialProtocolVersion"));
        uint256[] memory starts = vm.parseJsonUintArray(json, ".upgradeTimestamps");
        uint256[] memory versions = vm.parseJsonUintArray(json, ".upgradeVersions");
        bytes32 network = vm.parseJsonBytes32(json, ".network");
        bytes32 genesis = vm.parseJsonBytes32(json, ".genesisHash");
        L1Settlement implementation =
            L1Settlement(deployCode("L1Settlement.sol:L1Settlement", abi.encode(registry, bytes32(0), false)));
        L1Settlement.GenesisAnchor memory anchor = L1Settlement.GenesisAnchor(network, network, network, network);
        bytes32 p1 = vm.parseJsonBytes32(json, ".prefixes[0].proofConfigHash");
        L1Settlement.ProofApproval memory initial = L1Settlement.ProofApproval(new SettlementVerifierFixture(p1), p1);
        address predicted = vm.computeCreateAddress(address(this), vm.getNonce(address(this)));
        bytes32 instance = settlementInstanceID(block.chainid, genesis, predicted);
        bytes memory init = abi.encodeCall(
            L1Settlement.initialize, (address(1), network, instance, initialVersion, initial, commitment, anchor)
        );
        L1Settlement first =
            L1Settlement(address(new TransparentUpgradeableProxy(address(implementation), address(this), init)));
        assertEq(first.settlementInstance(), instance);
        assertEq(first.initialProtocolVersion(), initialVersion);
        assertEq(first.upgradeCount(), 0);
        // An H1 approval cannot be copied to H2 even for the same protocol and adapter.
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        first.approveProofConfig(initialVersion, 2, initial, commitment);

        // Each proxy authenticates its own instance at deployment.
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        new TransparentUpgradeableProxy(address(implementation), address(this), init);
        // Reuse the same approved adapter and program under another Ethereum genesis,
        // Registry instance, preset, fork epoch and Metis network.
        HistoryRegistry alternate =
            new HistoryRegistry(keccak256("other genesis"), keccak256("other instance"), 42, 32, 1);
        L1Settlement otherImplementation =
            L1Settlement(deployCode("L1Settlement.sol:L1Settlement", abi.encode(alternate, bytes32(0), false)));
        predicted = vm.computeCreateAddress(address(this), vm.getNonce(address(this)));
        bytes32 other = settlementInstanceID(block.chainid, alternate.network(), predicted);
        init = abi.encodeCall(
            L1Settlement.initialize,
            (address(1), keccak256("other network"), other, initialVersion, initial, commitment, anchor)
        );
        L1Settlement second =
            L1Settlement(address(new TransparentUpgradeableProxy(address(otherImplementation), address(this), init)));
        assertEq(second.settlementInstance(), other);
        assertNotEq(second.network(), first.network());
        assertEq(address(second.historyRegistry()), address(alternate));
        assertNotEq(other, instance);
        checkRoute(second, p1, initialVersion);
        assertNotEq(productionProofConfigHash(initialVersion, 1, 2, commitment), p1);
        assertNotEq(productionProofConfigHash(initialVersion, 2, 1, commitment), p1);
        assertEq(first.historyRegistry().historyVersion(), HistoryRegistry(registry).historyVersion());
        for (uint256 i; i < starts.length; ++i) {
            uint32 version = uint32(versions[i]);
            L1Settlement.ProtocolUpgrade memory entry = L1Settlement.ProtocolUpgrade(uint64(starts[i]), version);
            bytes32 expected =
                productionProofConfigHash(version, 1, HistoryRegistry(registry).historyVersion(), commitment);
            // Neither a previous version nor a mismatched adapter or program can extend the plan.
            vm.expectRevert(L1Settlement.InvalidRange.selector);
            first.approveProofConfig(version, 1, initial, commitment);
            vm.expectRevert(L1Settlement.InvalidRange.selector);
            first.approveProofConfig(version, 1, L1Settlement.ProofApproval(initial.verifier, expected), commitment);
            L1Settlement.ProofApproval memory route =
                L1Settlement.ProofApproval(new SettlementVerifierFixture(expected), expected);
            vm.expectRevert(L1Settlement.InvalidRange.selector);
            first.approveProofConfig(version, 1, route, bytes32(0));
            assertEq(first.upgradeCount(), i);
            first.approveProofConfig(version, 1, route, commitment);
            first.appendUpgrade(entry, expected);
            (uint64 timestamp, uint32 installed) = first.upgrades(i);
            assertEq(timestamp, starts[i]);
            assertEq(installed, version);
            entry.timestamp++;
            second.approveProofConfig(version, 1, route, commitment);
            second.appendUpgrade(entry, expected);
            checkRoute(second, expected, version);
            assertNotEq(second.scheduleCommitments(version), first.scheduleCommitments(version));
        }
        for (uint256 i; i <= starts.length; ++i) {
            string memory key = string.concat(".prefixes[", vm.toString(i), "]");
            uint32 version = uint32(vm.parseJsonUint(json, string.concat(key, ".protocolVersion")));
            checkRoute(first, vm.parseJsonBytes32(json, string.concat(key, ".proofConfigHash")), version);
            assertEq(
                first.scheduleCommitments(version), vm.parseJsonBytes32(json, string.concat(key, ".scheduleCommitment"))
            );
        }
    }

    function checkRoute(L1Settlement target, bytes32 key, uint32 version) private view {
        (IProofVerifier verifier, uint32 protocol, uint32 history, bool enabled) = target.proofConfigs(key);
        assertEq(protocol, version);
        assertEq(history, 1);
        assertTrue(enabled);
        assertEq(SettlementVerifierFixture(address(verifier)).proofConfigHash(), key);
        assertEq(
            vm.load(address(target), keccak256(abi.encode(key, uint256(7)))),
            bytes32(
                uint256(uint160(address(verifier))) | (uint256(protocol) << 160) | (uint256(history) << 192)
                    | (uint256(1) << 224)
            )
        );
    }
}

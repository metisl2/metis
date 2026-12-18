// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {TransparentUpgradeableProxy} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {ProfiledVerifierFixture} from "./ProfiledVerifierFixture.sol";
import {Test} from "forge-std/Test.sol";
import {HistoryRegistry} from "../contracts/l1/HistoryRegistry.sol";
import {L1AcceptedFinalityVerifier} from "../contracts/l1/L1AcceptedFinalityVerifier.sol";
import {L1Settlement} from "../contracts/l1/L1Settlement.sol";
import {
    SettlementProgram,
    settlementProgramCommitment,
    productionSettlementProfile,
    settlementInstanceID
} from "../contracts/l1/SettlementProfile.sol";
import {ProofConfig, childProgramsCommitment, ZIREN_JOURNAL_SCHEMA} from "../contracts/l1/SettlementRange.sol";

contract SettlementProfileTest is Test {
    /// @dev The vector's program is that of its proof configuration and verifier key hash.
    function checkVectorProgram(string memory json, SettlementProgram memory program) private pure {
        // The verifier's address is not committed: its key hash is.
        ProofConfig memory config = ProofConfig(
            address(0),
            vm.parseJsonBytes32(json, ".proofConfig.aggregationVkey"),
            vm.parseJsonBytes32(json, ".proofConfig.rangeVkeyCommitment"),
            vm.parseJsonBytes32(json, ".proofConfig.daVkeyCommitment"),
            vm.parseJsonBytes32(json, ".proofConfig.signatureVkeyCommitment"),
            vm.parseJsonBytes32(json, ".proofConfig.rollupConfigHash")
        );
        assertEq(program.aggregationProgramID, config.aggregationVkey);
        assertEq(program.childProgramsCommitment, childProgramsCommitment(config));
        assertEq(program.verificationKeyCommitment, vm.parseJsonBytes32(json, ".verifierHash"));
        assertEq(program.backendJournalSchema, ZIREN_JOURNAL_SCHEMA);
    }

    function deployedConfig(address range) private pure returns (ProofConfig memory) {
        return ProofConfig(
            range,
            keccak256("aggregation"),
            keccak256("range"),
            keccak256("da"),
            keccak256("signature"),
            keccak256("rollup")
        );
    }

    function deployedProgram(ProofConfig memory config, address range) private pure returns (bytes32) {
        return settlementProgramCommitment(
            SettlementProgram(
                config.aggregationVkey,
                childProgramsCommitment(config),
                ProfiledVerifierFixture(range).VERIFIER_HASH(),
                ZIREN_JOURNAL_SCHEMA
            )
        );
    }

    function testProductionProfileVector() external {
        string memory json = vm.readFile("../spec/testvectors/da/settlement-profile.json");
        SettlementProgram memory program = SettlementProgram(
            vm.parseJsonBytes32(json, ".settlementProgram.aggregationProgramID"),
            vm.parseJsonBytes32(json, ".settlementProgram.childProgramsCommitment"),
            vm.parseJsonBytes32(json, ".settlementProgram.verificationKeyCommitment"),
            vm.parseJsonBytes32(json, ".settlementProgram.backendJournalSchema")
        );
        checkVectorProgram(json, program);
        bytes32 commitment = settlementProgramCommitment(program);
        assertEq(commitment, vm.parseJsonBytes32(json, ".commitment"));
        address registry = vm.parseJsonAddress(json, ".history");
        vm.etch(
            registry,
            address(
                new HistoryRegistry(
                    vm.parseJsonBytes32(json, ".genesisHash"),
                    vm.parseJsonBytes32(json, ".historyInstance"),
                    vm.parseJsonBytes32(json, ".historyProfile"),
                    uint64(vm.parseJsonUint(json, ".gloasEpoch")),
                    uint64(vm.parseJsonUint(json, ".slotsPerEpoch"))
                )
            )
            .code
        );
        uint256[] memory starts = vm.parseJsonUintArray(json, ".profileStarts");
        bytes32[] memory profiles = vm.parseJsonBytes32Array(json, ".profiles");
        L1Settlement.SourceProfileRange[] memory schedule = new L1Settlement.SourceProfileRange[](starts.length);
        for (uint256 i; i < starts.length; ++i) {
            schedule[i] = L1Settlement.SourceProfileRange(uint64(starts[i]), profiles[i]);
        }
        bytes32 network = vm.parseJsonBytes32(json, ".network");
        bytes32 profile = productionSettlementProfile(
            network,
            keccak256(abi.encode(keccak256("METIS_SOURCE_PROFILE_SCHEDULE_V1"), schedule)),
            1,
            HistoryRegistry(registry),
            commitment
        );
        assertEq(profile, vm.parseJsonBytes32(json, ".profile"));

        // A deployed settlement's program commits to its genesis proof configuration and its verifier.
        address range = address(new ProfiledVerifierFixture(0));
        ProofConfig memory config = deployedConfig(range);
        commitment = deployedProgram(config, range);
        profile = productionSettlementProfile(
            network,
            keccak256(abi.encode(keccak256("METIS_SOURCE_PROFILE_SCHEDULE_V1"), schedule)),
            1,
            HistoryRegistry(registry),
            commitment
        );
        bytes32 genesis = vm.parseJsonBytes32(json, ".genesisHash");
        L1Settlement implementation = new L1Settlement(HistoryRegistry(registry), 0, 0, 0, commitment);
        L1Settlement.GenesisAnchor memory anchor = L1Settlement.GenesisAnchor(network, network, network, network);
        address predicted = vm.computeCreateAddress(address(this), vm.getNonce(address(this)));
        bytes32 instance = settlementInstanceID(block.chainid, genesis, predicted);
        bytes memory init = abi.encodeCall(
            L1Settlement.initialize, (address(this), network, instance, profile, schedule, anchor, config)
        );
        L1Settlement first =
            L1Settlement(address(new TransparentUpgradeableProxy(address(implementation), address(this), init)));
        assertEq(first.settlementInstance(), instance);

        // Two proxies can share the same implementation. Only the address-specific InstanceID can initialize each.
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        new TransparentUpgradeableProxy(address(implementation), address(this), init);
        predicted = vm.computeCreateAddress(address(this), vm.getNonce(address(this)));
        bytes32 other = settlementInstanceID(block.chainid, genesis, predicted);
        init =
            abi.encodeCall(L1Settlement.initialize, (address(this), network, other, profile, schedule, anchor, config));
        L1Settlement second =
            L1Settlement(address(new TransparentUpgradeableProxy(address(implementation), address(this), init)));
        assertEq(second.settlementInstance(), other);
        assertNotEq(other, instance);

        ProfiledVerifierFixture wrong = new ProfiledVerifierFixture(profile ^ bytes32(uint256(1)));
        vm.expectRevert(L1AcceptedFinalityVerifier.InvalidEvidence.selector);
        new L1AcceptedFinalityVerifier(first, wrong);
        ProfiledVerifierFixture matching = new ProfiledVerifierFixture(profile);
        L1AcceptedFinalityVerifier finality = new L1AcceptedFinalityVerifier(first, matching);
        assertEq(address(finality.verifier()), address(matching));
    }
}

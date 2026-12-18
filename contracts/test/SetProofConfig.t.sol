// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Test} from "forge-std/Test.sol";
import {ProxyAdmin} from "@openzeppelin/contracts/proxy/transparent/ProxyAdmin.sol";
import {
    TransparentUpgradeableProxy,
    ITransparentUpgradeableProxy
} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {ERC1967Utils} from "@openzeppelin/contracts/proxy/ERC1967/ERC1967Utils.sol";
import {HistoryRegistry} from "../contracts/l1/HistoryRegistry.sol";
import {L1Settlement} from "../contracts/l1/L1Settlement.sol";
import {
    SettlementProgram,
    settlementProgramCommitment,
    productionSettlementProfile,
    settlementInstanceID
} from "../contracts/l1/SettlementProfile.sol";
import {ProofConfig, childProgramsCommitment, ZIREN_JOURNAL_SCHEMA} from "../contracts/l1/SettlementRange.sol";
import {SetProofConfig} from "../script/SetProofConfig.s.sol";
import {PinnedZirenVerifier} from "./SettlementProofConfig.t.sol";

/// @dev Checks the script that plans a proof configuration, against the document the prover pins for the
///      configuration of `testRollupConfigHashVectors` (`prover/tests/data/proof-config.json` there).
contract SetProofConfigTest is Test {
    bytes32 private constant VECTOR_HASH = 0xf2607cd802b99cfe51f6a44954709f0ad32c48c9f141f70b2636692f12931f6c;
    bytes32 private constant NETWORK =
        bytes32(uint256(0x1111111111111111111111111111111111111111111111111111111111111111));
    bytes32 private constant OUTBOX =
        bytes32(uint256(0x3333333333333333333333333333333333333333333333333333333333333333));
    bytes32 private constant SUCCESSOR =
        bytes32(uint256(0x4444444444444444444444444444444444444444444444444444444444444444));
    bytes32 private constant GENESIS =
        bytes32(uint256(0x5555555555555555555555555555555555555555555555555555555555555555));
    uint256 private constant L1_CHAIN = 754157;
    address private constant UPGRADE_OWNER = address(0x2345);
    bytes32 private constant ERC1967_IMPLEMENTATION =
        0x360894a13ba1a3210667c828492db98dca3e2076cc3735a920a3ca505d382bbc;

    string private constant DOCUMENT = "{\"proofConfig\":{"
        "\"aggregationVkey\":\"0xa1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1\","
        "\"rangeVkeyCommitment\":\"0xa2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2\","
        "\"daVkeyCommitment\":\"0xa3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3\","
        "\"signatureVkeyCommitment\":\"0xa4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4\","
        "\"rollupConfigHash\":\"0xf2607cd802b99cfe51f6a44954709f0ad32c48c9f141f70b2636692f12931f6c\"},"
        "\"rollupConfig\":{" "\"instance\":\"0x1111111111111111111111111111111111111111111111111111111111111111\","
        "\"chainId\":\"1088\","
        "\"executionProfile\":\"0x2222222222222222222222222222222222222222222222222222222222222222\","
        "\"hubUpgrades\":[\"5\",\"9\"],\"executionGenesis\":\"7\"," "\"hasOutbox\":true,"
        "\"outboxInitial\":\"0x3333333333333333333333333333333333333333333333333333333333333333\","
        "\"hasSuccessor\":true,\"successorActivationE\":\"20\","
        "\"successorDomain\":\"0x4444444444444444444444444444444444444444444444444444444444444444\","
        "\"authority\":{\"preset\":\"1\",\"chainId\":\"754157\","
        "\"executionGenesis\":\"0x5555555555555555555555555555555555555555555555555555555555555555\","
        "\"genesisTime\":\"1795873690\","
        "\"genesisValidatorsRoot\":\"0x6666666666666666666666666666666666666666666666666666666666666666\","
        "\"slotSeconds\":\"3\",\"fuluEpoch\":\"0\",\"gloasEpoch\":\"16\","
        "\"checkpoint\":\"0x7777777777777777777777777777777777777777777777777777777777777777\","
        "\"forkVersion\":\"0x060b81ed\",\"hasGloasVersion\":true,\"gloasVersion\":\"0x070b81ed\","
        "\"hasOsaka\":true,\"osakaTime\":\"0\",\"hasAmsterdam\":true,\"amsterdamTime\":\"1795874074\","
        "\"blobForks\":["
        "{\"hasTime\":true,\"time\":\"0\",\"hasSchedule\":true,\"max\":\"6\",\"baseFeeUpdateFraction\":\"3338477\"},"
        "{\"hasTime\":true,\"time\":\"0\",\"hasSchedule\":true,\"max\":\"9\",\"baseFeeUpdateFraction\":\"5007716\"},"
        "{\"hasTime\":true,\"time\":\"10\",\"hasSchedule\":false,\"max\":\"0\",\"baseFeeUpdateFraction\":\"0\"},"
        "{\"hasTime\":false,\"time\":\"0\",\"hasSchedule\":false,\"max\":\"0\",\"baseFeeUpdateFraction\":\"0\"},"
        "{\"hasTime\":false,\"time\":\"0\",\"hasSchedule\":true,\"max\":\"12\",\"baseFeeUpdateFraction\":\"111\"},"
        "{\"hasTime\":false,\"time\":\"0\",\"hasSchedule\":false,\"max\":\"0\",\"baseFeeUpdateFraction\":\"0\"},"
        "{\"hasTime\":false,\"time\":\"0\",\"hasSchedule\":false,\"max\":\"0\",\"baseFeeUpdateFraction\":\"0\"}]}}}";

    PinnedZirenVerifier private zkm = new PinnedZirenVerifier();
    SetProofConfig private script = new SetProofConfig();

    function setUp() public {
        vm.chainId(L1_CHAIN);
    }

    function documentConfig() private view returns (ProofConfig memory) {
        return ProofConfig(
            address(zkm),
            bytes32(uint256(0xa1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1)),
            bytes32(uint256(0xa2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2)),
            bytes32(uint256(0xa3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3)),
            bytes32(uint256(0xa4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4)),
            VECTOR_HASH
        );
    }

    /// @dev A production settlement of the document's network, initialized with `genesis`.
    function settlement(ProofConfig memory genesis, uint64 activation, uint64 gloasEpoch, uint64 slotsPerEpoch)
        private
        returns (L1Settlement)
    {
        HistoryRegistry history =
            new HistoryRegistry(GENESIS, keccak256("history"), keccak256("profile"), gloasEpoch, slotsPerEpoch);
        bytes32 program = settlementProgramCommitment(
            SettlementProgram(
                genesis.aggregationVkey, childProgramsCommitment(genesis), zkm.VERIFIER_HASH(), ZIREN_JOURNAL_SCHEMA
            )
        );
        L1Settlement.SourceProfileRange[] memory schedule = new L1Settlement.SourceProfileRange[](1);
        schedule[0] = L1Settlement.SourceProfileRange(1, keccak256("source profile"));
        bytes32 profile = productionSettlementProfile(
            NETWORK, keccak256(abi.encode(keccak256("METIS_SOURCE_PROFILE_SCHEDULE_V1"), schedule)), 1, history, program
        );
        L1Settlement implementation = new L1Settlement(history, OUTBOX, SUCCESSOR, activation, program);
        address proxy = vm.computeCreateAddress(address(this), vm.getNonce(address(this)));
        bytes memory init = abi.encodeCall(
            L1Settlement.initialize,
            (
                address(this),
                NETWORK,
                settlementInstanceID(block.chainid, GENESIS, proxy),
                profile,
                schedule,
                L1Settlement.GenesisAnchor(NETWORK, NETWORK, NETWORK, NETWORK),
                genesis
            )
        );
        return L1Settlement(address(new TransparentUpgradeableProxy(address(implementation), UPGRADE_OWNER, init)));
    }

    function otherConfig(bytes32 rollup) private view returns (ProofConfig memory) {
        return ProofConfig(
            address(zkm), keccak256("aggregation"), keccak256("range"), keccak256("da"), keccak256("signature"), rollup
        );
    }

    function selector(bytes memory data) private pure returns (bytes4) {
        return bytes4(data);
    }

    /// @dev Another rollup configuration hash than the settlement holds: `setProofConfig` with all five values.
    function testPlansProofConfigForAnotherHash() public {
        L1Settlement s = settlement(otherConfig(keccak256("rollup")), 20, 16, 8);
        SetProofConfig.Plan memory p = script.plan(DOCUMENT, s, address(zkm));
        assertFalse(p.keepsRollupConfigHash);
        assertEq(p.data, abi.encodeCall(L1Settlement.setProofConfig, (documentConfig())));
        assertEq(p.owner, UPGRADE_OWNER);
        assertEq(ProxyAdmin(p.admin).owner(), UPGRADE_OWNER);
        assertEq(abi.encode(s.proofConfig()), abi.encode(documentConfig()));
    }

    /// @dev The hash the settlement holds: `setProgramKeys`, which cannot change it. The planned call is the one
    ///      the upgrade owner sends.
    function testPlansProgramKeysForTheSameHash() public {
        L1Settlement s = settlement(otherConfig(VECTOR_HASH), 20, 16, 8);
        uint256 before = vm.snapshotState();
        SetProofConfig.Plan memory p = script.plan(DOCUMENT, s, address(zkm));
        assertTrue(p.keepsRollupConfigHash);
        assertEq(selector(p.data), L1Settlement.setProgramKeys.selector);

        vm.revertToState(before);
        assertEq(abi.encode(s.proofConfig()), abi.encode(otherConfig(VECTOR_HASH)));
        vm.prank(UPGRADE_OWNER);
        (bool ok,) = p.admin.call(p.call);
        assertTrue(ok);
        assertEq(abi.encode(s.proofConfig()), abi.encode(documentConfig()));

        vm.expectRevert(bytes("proof configuration already set"));
        script.plan(DOCUMENT, s, address(zkm));
    }

    /// @dev A document whose rollup configuration is not the one of its hash.
    function testRejectsConfigurationOfAnotherHash() public {
        L1Settlement s = settlement(otherConfig(keccak256("rollup")), 20, 16, 8);
        string[4] memory from =
            ["\"hubUpgrades\":[\"5\",\"9\"]", "\"slotSeconds\":\"3\"", "\"max\":\"12\"", "\"hasOsaka\":true"];
        string[4] memory to =
            ["\"hubUpgrades\":[\"5\",\"8\"]", "\"slotSeconds\":\"4\"", "\"max\":\"13\"", "\"hasOsaka\":false"];
        for (uint256 i; i < from.length; ++i) {
            string memory changed = vm.replace(DOCUMENT, from[i], to[i]);
            assertNotEq(changed, DOCUMENT);
            vm.expectRevert(bytes("rollup configuration hash"));
            script.plan(changed, s, address(zkm));
        }
    }

    /// @dev A document that holds its hash, of another network, Outbox schedule or Ethereum than the settlement's.
    function testRejectsConfigurationOfAnotherSettlement() public {
        L1Settlement s = settlement(otherConfig(keccak256("rollup")), 21, 16, 8);
        vm.expectRevert(bytes("Outbox schedule"));
        script.plan(DOCUMENT, s, address(zkm));
        s = settlement(otherConfig(keccak256("rollup")), 20, 17, 8);
        vm.expectRevert(bytes("Gloas epoch"));
        script.plan(DOCUMENT, s, address(zkm));
        s = settlement(otherConfig(keccak256("rollup")), 20, 16, 32);
        vm.expectRevert(bytes("Beacon preset"));
        script.plan(DOCUMENT, s, address(zkm));

        s = settlement(otherConfig(keccak256("rollup")), 20, 16, 8);
        vm.mockCall(address(s), abi.encodeCall(s.network, ()), abi.encode(keccak256("other network")));
        vm.expectRevert(bytes("network instance"));
        script.plan(DOCUMENT, s, address(zkm));
        vm.clearMockedCalls();
        HistoryRegistry history = s.historyRegistry();
        vm.mockCall(address(history), abi.encodeCall(history.network, ()), abi.encode(keccak256("other genesis")));
        vm.expectRevert(bytes("L1 Genesis hash"));
        script.plan(DOCUMENT, s, address(zkm));
        vm.clearMockedCalls();
        vm.chainId(1);
        vm.expectRevert(bytes("L1 chain ID"));
        script.plan(DOCUMENT, s, address(zkm));
    }

    /// @dev A new Ziren version brings a new verifier: the document's keys are set with it, by the same call. A
    ///      verifier without code is no verifier.
    function testPlansTheVerifierWithTheKeys() public {
        L1Settlement s = settlement(otherConfig(VECTOR_HASH), 20, 16, 8);
        vm.expectRevert(bytes("verifier without code"));
        script.plan(DOCUMENT, s, address(0xdead));

        PinnedZirenVerifier next = new PinnedZirenVerifier();
        address implementation = address(uint160(uint256(vm.load(address(s), ERC1967_IMPLEMENTATION))));
        SetProofConfig.Plan memory p = script.plan(DOCUMENT, s, address(next));
        assertTrue(p.keepsRollupConfigHash);
        assertEq(selector(p.data), L1Settlement.setProgramKeys.selector);
        ProofConfig memory want = documentConfig();
        want.verifier = address(next);
        assertEq(abi.encode(s.proofConfig()), abi.encode(want));
        assertEq(s.rangeVerifier(), address(next));
        // The implementation stays in place.
        assertEq(p.implementation, implementation);
        assertEq(address(uint160(uint256(vm.load(address(s), ERC1967_IMPLEMENTATION)))), implementation);

        // The same keys under the verifier in place are a change too.
        script.plan(DOCUMENT, s, address(zkm));
        assertEq(s.rangeVerifier(), address(zkm));
    }

    /// @dev After a withdrawal the settlement holds neither a hash nor a verifier: `setProofConfig` with the
    ///      verifier given, and `run` names the missing one when none is.
    function testPlansProofConfigAfterWithdrawal() public {
        L1Settlement s = settlement(otherConfig(VECTOR_HASH), 20, 16, 8);
        address admin = address(uint160(uint256(vm.load(address(s), ERC1967Utils.ADMIN_SLOT))));
        address implementation = address(uint160(uint256(vm.load(address(s), ERC1967Utils.IMPLEMENTATION_SLOT))));
        vm.prank(UPGRADE_OWNER);
        ProxyAdmin(admin)
            .upgradeAndCall(
                ITransparentUpgradeableProxy(address(s)),
                implementation,
                abi.encodeCall(L1Settlement.withdrawProofConfig, ())
            );
        assertEq(s.rangeVerifier(), address(0));

        vm.setEnv("METIS_SETTLEMENT", vm.toString(address(s)));
        vm.setEnv("METIS_PROOF_CONFIG", DOCUMENT);
        vm.expectRevert(bytes("configuration withdrawn: give the verifier in METIS_RANGE_VERIFIER"));
        script.run();

        SetProofConfig.Plan memory p = script.plan(DOCUMENT, s, address(zkm));
        assertFalse(p.keepsRollupConfigHash);
        assertEq(s.rangeVerifier(), address(zkm));
        assertEq(s.proofConfig().rollupConfigHash, VECTOR_HASH);
    }
}

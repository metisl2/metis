// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;
import {
    TransparentUpgradeableProxy,
    ITransparentUpgradeableProxy
} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {ProxyAdmin} from "@openzeppelin/contracts/proxy/transparent/ProxyAdmin.sol";
import {ERC1967Utils} from "@openzeppelin/contracts/proxy/ERC1967/ERC1967Utils.sol";
import {SettlementRangeFixture} from "./SettlementRangeFixture.sol";
import {L1Settlement} from "../contracts/l1/L1Settlement.sol";
import {DevelopmentProofFixtures} from "../contracts/dev/l1/DevelopmentProofFixtures.sol";
import {AcceptedRecord} from "../contracts/l1/SettlementRange.sol";
import {packRange} from "../contracts/l1/BatchManifest.sol";
import {HistoryRegistry} from "../contracts/l1/HistoryRegistry.sol";
import {SYSTEM_CALLER} from "../contracts/l2/system/SystemAddresses.sol";

/// @dev Checks checkpoint registration and retention after Beacon root eviction.
contract HistoryRegistryTest is SettlementRangeFixture {
    address constant BEACON_ROOTS = 0x000F3df6D732807Ef1319fB7B8bB8522d0Beac02;

    function putRoot(bytes32 root) internal {
        vm.prank(SYSTEM_CALLER);
        (bool ok,) = BEACON_ROOTS.call(abi.encode(root));
        assertTrue(ok);
    }

    function finalizedHeader() private pure returns (HistoryRegistry.Header memory) {
        return HistoryRegistry.Header(
            64,
            3,
            0xb4f982fc362bea857663230ba75e8ab4117e8d00d83a2bc15ba112f914e4e681,
            0x6ff6dd75487e358b462cbabbffa26e778ec27edb00395d637353e622d94b26ec,
            0x5850e1d5824d987baec26cebf885967d7db08a02a9f56c0e4b5157da38c83263
        );
    }

    function testCheckpointValidationAcrossPresets() external {
        vm.expectRevert(HistoryRegistry.InvalidCheckpoint.selector);
        new HistoryRegistry(NETWORK, INSTANCE, 32, 0);
        // Independent Gloas fixture at gindex 735 with LE64(8) and zero siblings.
        bytes32 observedState = 0x44525ccc040997a81db50d4a7a4ed36c64c1f17798018356d1f26648ca4e3ee5;
        HistoryRegistry minimal = new HistoryRegistry(bytes32(uint256(1)), bytes32(uint256(2)), 8, 1);
        HistoryRegistry mainnet = new HistoryRegistry(minimal.network(), minimal.instance(), 32, 1);
        HistoryRegistry.Header memory observed = HistoryRegistry.Header(256, 1, 0, observedState, 0);
        HistoryRegistry.Header memory finalized = finalizedHeader();
        bytes32[] memory branch = new bytes32[](9);
        branch[0] = bytes32(uint256(8) << 248);
        uint256 timestamp = 100;
        vm.mockCall(BEACON_ROOTS, abi.encode(timestamp), abi.encode(minimal.headerRoot(observed)));
        bytes32 expected = 0x809fc0a5da24e2170a960274cdd715373f2172a3a1a3807ace808dbb375468c0;
        assertEq(minimal.registerFinalizedCheckpoint(timestamp, observed, 8, finalized, branch), expected);
        assertEq(mainnet.registerFinalizedCheckpoint(timestamp, observed, 8, finalized, branch), expected);
        assertEq(minimal.checkpointVersions(expected), 1);
        assertEq(mainnet.checkpointVersions(expected), 1);
        // A pre-Gloas branch must fail even with an authentic observed root.
        observed.stateRoot = 0x04d7fcb74f620a2decdce6b64f5eb66c84c264333d0953ee433967cfa07fa226;
        vm.mockCall(BEACON_ROOTS, abi.encode(timestamp), abi.encode(minimal.headerRoot(observed)));
        branch = new bytes32[](7);
        branch[0] = bytes32(uint256(8) << 248);
        vm.expectRevert(HistoryRegistry.InvalidCheckpoint.selector);
        mainnet.registerFinalizedCheckpoint(timestamp, observed, 8, finalized, branch);
    }

    function testDelayedProofUsesRegisteredHistoryAcrossProxyUpgrade() external {
        HistoryRegistry impl = new HistoryRegistry(NETWORK, INSTANCE, 32, 1);
        HistoryRegistry history = HistoryRegistry(
            address(
                new TransparentUpgradeableProxy(address(impl), UPGRADE_OWNER, abi.encodeCall(impl.historyVersion, ()))
            )
        );
        deploySettlementWithHistory(0, history);
        registry.setProver(address(this), true);
        // Reuse the Gloas observation from the preset test for both implementations.
        HistoryRegistry.Header memory observed =
            HistoryRegistry.Header(256, 1, 0, 0x44525ccc040997a81db50d4a7a4ed36c64c1f17798018356d1f26648ca4e3ee5, 0);
        bytes32[] memory branch = new bytes32[](9);
        branch[0] = bytes32(uint256(8) << 248);
        vm.mockCall(BEACON_ROOTS, abi.encode(uint256(100)), abi.encode(history.headerRoot(observed)));
        bytes32 h1 = history.registerFinalizedCheckpoint(100, observed, 8, finalizedHeader(), branch);
        Range memory delayed = rangeFixture();
        delayed.v.historyCheckpointID = h1;
        initialVerifier().pin(abi.encode(delayed.v), hex"aa");
        delayed.v.historyCheckpointID = keccak256("unregistered");
        initialVerifier().pin(abi.encode(delayed.v), hex"aa");
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(delayed.v.proofConfigHash, claim(delayed), hex"aa");
        delayed.v.historyCheckpointID = h1;
        DevelopmentProofFixtures h2Verifier = new DevelopmentProofFixtures();
        bytes32 p12 = 0xf8ca4a661d3eab1fe845cdc53a9113af3c0d5de3ed411f416e1819acc5f29595;
        vm.prank(UPGRADE_OWNER);
        registry.approveProofConfig(1, 2, L1Settlement.ProofApproval(h2Verifier, p12), 0);
        HistoryRegistry next = new HistoryRegistry(NETWORK, INSTANCE, 32, 2);
        ProxyAdmin admin = ProxyAdmin(address(uint160(uint256(vm.load(address(history), ERC1967Utils.ADMIN_SLOT)))));
        vm.prank(UPGRADE_OWNER);
        admin.upgradeAndCall(ITransparentUpgradeableProxy(address(history)), address(next), "");
        bytes32 h2 = history.registerFinalizedCheckpoint(100, observed, 8, finalizedHeader(), branch);
        assertNotEq(h1, h2);
        assertEq(history.checkpointVersions(h1), 1);
        assertEq(history.checkpointVersions(h2), 2);
        assertEq(registry.upgradeCount(), 0);
        assertEq(registry.scheduleCommitments(1), delayed.v.scheduleCommitment);
        registry.acceptRange(delayed.v.proofConfigHash, claim(delayed), hex"aa");
        (AcceptedRecord memory old, bytes32 oldID) = registry.readAcceptedRecord(1);
        assertEq(old.proofConfigHash, CONFIG_HASH);

        Range memory fresh = rangeFixture();
        fresh.v.historyCheckpointID = h2;
        initialVerifier().pin(abi.encode(fresh.v), hex"bb");
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(fresh.v.proofConfigHash, claim(fresh), hex"bb");
        fresh.v.proofConfigHash = p12;
        h2Verifier.pin(abi.encode(fresh.v), hex"bb");
        registry.acceptRange(fresh.v.proofConfigHash, claim(fresh), hex"bb");
        (AcceptedRecord memory current,) = registry.readAcceptedRecord(2);
        assertEq(current.proofConfigHash, p12);
        // Only an approved V2/H2 route can activate V2 under H2.
        L1Settlement.ProtocolUpgrade memory entry = L1Settlement.ProtocolUpgrade(1000, 2);
        bytes32 p22 = 0xeaca7cfcbabde2e4c24137da0f798de48e65c28696db114cb9cee8e4a9bb1852;
        vm.startPrank(UPGRADE_OWNER);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.appendUpgrade(entry, p22);
        registry.approveProofConfig(2, 2, L1Settlement.ProofApproval(h2Verifier, p22), 0);
        registry.appendUpgrade(entry, p22);
        vm.stopPrank();
        Range memory upgraded = unpublishedRange();
        upgraded.m.range = packRange(3, 3, 1000, 1000);
        commitRange(upgraded);
        upgraded.v.historyCheckpointID = h2;
        upgraded.v.proofConfigHash = p22;
        upgraded.v.scheduleCommitment = registry.scheduleCommitments(2);
        vm.blobhashes(upgraded.hashes);
        vm.prank(publisher);
        registry.publishDA(upgraded.m, 0, new bytes32[](0));
        h2Verifier.pin(abi.encode(upgraded.v), hex"cc");
        // H1 is registered, but V2/H1 has never been approved.
        // Pin the exact fallback values that a mistaken lookup by current version would accept.
        upgraded.v.historyCheckpointID = h1;
        h2Verifier.pin(abi.encode(upgraded.v), hex"cc");
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(upgraded.v.proofConfigHash, claim(upgraded), hex"cc");
        upgraded.v.historyCheckpointID = h2;
        registry.acceptRange(upgraded.v.proofConfigHash, claim(upgraded), hex"cc");
        (AcceptedRecord memory v2,) = registry.readAcceptedRecord(3);
        assertEq(v2.proofConfigHash, p22);
        (, bytes32 retained) = registry.readAcceptedRecord(1);
        assertEq(retained, oldID);
    }

    // Captured Gloas headers and finalized_checkpoint branch from spec/genesis/evidence.json.
    function testFinalizedCheckpointSurvivesRootEviction() external {
        HistoryRegistry impl = new HistoryRegistry(bytes32(uint256(1)), bytes32(uint256(2)), 32, 1);
        vm.expectRevert(bytes4(keccak256("ERC1967ProxyUninitialized()")));
        new TransparentUpgradeableProxy(address(impl), address(this), "");
        HistoryRegistry reg = HistoryRegistry(
            address(
                new TransparentUpgradeableProxy(
                    address(impl), address(this), abi.encodeWithSignature("historyVersion()")
                )
            )
        );
        assertEq(reg.network(), bytes32(uint256(1)));
        assertEq(reg.instance(), bytes32(uint256(2)));
        assertEq(reg.historyVersion(), 1);
        assertEq(reg.slotsPerEpoch(), 32);
        vm.etch(
            BEACON_ROOTS,
            hex"3373fffffffffffffffffffffffffffffffffffffffe14604d57602036146024575f5ffd5b5f35801560495762001fff810690815414603c575f5ffd5b62001fff01545f5260205ff35b5f5ffd5b62001fff42064281555f359062001fff015500"
        );
        HistoryRegistry.Header memory observed = HistoryRegistry.Header(
            128,
            2,
            0x5b7dd76bc17a6b6f4476fb8d980473082c19a139d85c30681205cecb04b06af2,
            0x2eeae195dd1a45fcad76ca6caf8d5d7171510a28e54c6d91f99c8bbe39d67109,
            0xe4999bbc96aad4c65b8a89d5b56db768e7c4d4d46d6de35079db134cbd2205ac
        );
        HistoryRegistry.Header memory finalized = finalizedHeader();
        bytes32[] memory branch = new bytes32[](9);
        branch[0] = 0x0200000000000000000000000000000000000000000000000000000000000000;
        branch[1] = 0xd9f91b2849f1681ef1e7e9c9984e0840b7b8bd48e47817cd1e3ccaaf97f7eb27;
        branch[2] = 0x2ad6c6cf2cedfd0f21a368bb06ef7d568f6543b5cdd3f4c8d71d9b2ab5945e50;
        branch[3] = 0x844ae148b94d5d1a482ae36ff7e1f542b8e367e7fa9c72079fc5d54c529f85e2;
        branch[4] = 0xee24d7647d8d5b3addfd281a10209d415844abb0cbb7f191498553ae701b19a1;
        branch[5] = 0x4796c96aa2d2f62d2fb3cd4a991075c5c8302ed720d86b49bcb3851654e9bc03;
        branch[6] = 0xebbf4d3c4ac6bc6109c71d1d7375bf646ad9968be4eb876e210ee2bf3bb01361;
        branch[7] = 0x287f2c6b00000000000000000000000000000000000000000000000000000000;
        branch[8] = 0xffffffffff3f0000000000000000000000000000000000000000000000000000;

        uint256 timestamp = 100;
        vm.warp(timestamp);
        putRoot(reg.headerRoot(observed));
        bytes32 id = impl.registerFinalizedCheckpoint(timestamp, observed, 2, finalized, branch);
        string memory vector = vm.readFile("../spec/testvectors/da/history-checkpoint.json");
        assertEq(id, vm.parseJsonBytes32(vector, ".CheckpointID"));
        assertEq(reg.headerRoot(finalized), vm.parseJsonBytes32(vector, ".BlockRoot"));
        assertEq(reg.checkpointVersions(id), 0);
        assertEq(reg.registerFinalizedCheckpoint(timestamp, observed, 2, finalized, branch), id);
        assertEq(vm.load(address(reg), keccak256(abi.encode(id, uint256(0)))), bytes32(uint256(1)));
        HistoryRegistry next = new HistoryRegistry(reg.network(), reg.instance(), reg.slotsPerEpoch(), 2);
        ProxyAdmin admin = ProxyAdmin(address(uint160(uint256(vm.load(address(reg), ERC1967Utils.ADMIN_SLOT)))));
        assertEq(admin.owner(), address(this));
        admin.upgradeAndCall(ITransparentUpgradeableProxy(address(reg)), address(next), "");
        assertEq(vm.load(address(reg), ERC1967Utils.IMPLEMENTATION_SLOT), bytes32(uint256(uint160(address(next)))));
        assertEq(next.checkpointVersions(id), 0);
        assertEq(reg.checkpointVersions(id), 1);
        assertEq(reg.historyVersion(), 2);
        bytes32 newID = 0x5feb6f171b33975bf829ab342b3879fc23b0ef16794a8f0f174b70b69381e733;
        vm.expectEmit(true, false, false, true, address(reg));
        emit HistoryRegistry.CheckpointRegistered(
            newID, 2, finalized.slot, reg.headerRoot(finalized), finalized.stateRoot, 2
        );
        assertEq(reg.registerFinalizedCheckpoint(timestamp, observed, 2, finalized, branch), newID);
        assertEq(reg.checkpointVersions(newID), 2);
        assertEq(reg.registerFinalizedCheckpoint(timestamp, observed, 2, finalized, branch), newID);
        vm.expectRevert(HistoryRegistry.InvalidCheckpoint.selector);
        reg.registerFinalizedCheckpoint(timestamp, observed, 3, finalized, branch);
        branch[1] ^= bytes32(uint256(1));
        vm.expectRevert(HistoryRegistry.InvalidCheckpoint.selector);
        reg.registerFinalizedCheckpoint(timestamp, observed, 2, finalized, branch);
        branch[1] ^= bytes32(uint256(1));
        vm.warp(timestamp + 8191);
        putRoot(bytes32(uint256(55)));
        vm.expectRevert(HistoryRegistry.InvalidCheckpoint.selector);
        reg.registerFinalizedCheckpoint(timestamp, observed, 2, finalized, branch);
        assertEq(reg.checkpointVersions(id), 1);
    }
}

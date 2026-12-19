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
            112,
            0xb77dc359c708c163f7cf3dd2cb0e51035f9743d01c8acc01e6a689974f50d5e7,
            0x489451bf2d90eb6deb6aa0d8954e6a9784d06ce1087afa100d447bb6ff5aa77a,
            0x6d2b4ba47c991a9ba0a73a6407e0a7c40dd8c8416c24fbab6a92f3db0fd900b8
        );
    }

    function testCheckpointValidationAcrossForksAndPresets() external {
        vm.expectRevert(HistoryRegistry.InvalidCheckpoint.selector);
        new HistoryRegistry(NETWORK, INSTANCE, 33, 32, 0);
        // Use the same finalized header and epoch in all four cases. At slot 256 the observed
        // epoch is 32 (minimal) or 8 (mainnet). Both layouts are tested at a fork boundary.
        checkPreset(33, 0xfab10ab861e8aa4b82a5722d655c79eda1e9fe5ed5d9c728a27da6db4f9bcca1, 7);
        checkPreset(8, 0x0510d6c95183807564ff3224db4875583481c3c51b9ccb08a814e830a75773da, 9);
    }

    function checkPreset(uint64 fork, bytes32 observedState, uint256 depth) private {
        // Independent viem fixtures. Starting at the shared finalized block root, fold
        // SHA-256 at gindex 169 or 735 with LE64(8) then zero siblings. Hash the eight ABI
        // words with keccak256 for each preset. The observation is synthetic.
        HistoryRegistry minimal = new HistoryRegistry(bytes32(uint256(1)), bytes32(uint256(2)), fork, 8, 1);
        HistoryRegistry mainnet = new HistoryRegistry(minimal.network(), minimal.instance(), fork, 32, 1);
        HistoryRegistry.Header memory observed = HistoryRegistry.Header(256, 1, 0, observedState, 0);
        HistoryRegistry.Header memory finalized = finalizedHeader();
        bytes32[] memory branch = new bytes32[](depth);
        branch[0] = bytes32(uint256(8) << 248);
        uint256 timestamp = 100 + uint256(fork);
        vm.mockCall(BEACON_ROOTS, abi.encode(timestamp), abi.encode(minimal.headerRoot(observed)));
        bytes32 expected = 0x2de1cd16caf727512c7e1b364a0498a31dfe26bdb209a9380560c7c5ebf828bc;
        assertEq(minimal.registerFinalizedCheckpoint(timestamp, observed, 8, finalized, branch), expected);
        assertEq(mainnet.registerFinalizedCheckpoint(timestamp, observed, 8, finalized, branch), expected);
        assertEq(minimal.checkpointVersions(expected), 1);
        assertEq(mainnet.checkpointVersions(expected), 1);
        HistoryRegistry wrongLayout =
            new HistoryRegistry(minimal.network(), minimal.instance(), fork == 8 ? 33 : 8, 32, 1);
        vm.expectRevert(HistoryRegistry.InvalidCheckpoint.selector);
        wrongLayout.registerFinalizedCheckpoint(timestamp, observed, 8, finalized, branch);
    }

    function testDelayedProofUsesRegisteredHistoryAcrossProxyUpgrade() external {
        HistoryRegistry impl = new HistoryRegistry(NETWORK, INSTANCE, 33, 32, 1);
        HistoryRegistry history = HistoryRegistry(
            address(
                new TransparentUpgradeableProxy(address(impl), UPGRADE_OWNER, abi.encodeCall(impl.historyVersion, ()))
            )
        );
        deploySettlementWithHistory(0, history);
        registry.setProver(address(this), true);
        // Reuse the Fulu observation from the preset test for both implementations.
        HistoryRegistry.Header memory observed =
            HistoryRegistry.Header(256, 1, 0, 0xfab10ab861e8aa4b82a5722d655c79eda1e9fe5ed5d9c728a27da6db4f9bcca1, 0);
        bytes32[] memory branch = new bytes32[](7);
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
        HistoryRegistry next = new HistoryRegistry(NETWORK, INSTANCE, 32, 32, 2);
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

    // Captured Fulu headers and finalized_checkpoint branch from spec/genesis/evidence.json.
    function testFinalizedCheckpointSurvivesRootEviction() external {
        HistoryRegistry impl = new HistoryRegistry(bytes32(uint256(1)), bytes32(uint256(2)), type(uint64).max, 32, 1);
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
        assertEq(reg.gloasEpoch(), type(uint64).max);
        assertEq(reg.slotsPerEpoch(), 32);
        vm.etch(
            BEACON_ROOTS,
            hex"3373fffffffffffffffffffffffffffffffffffffffe14604d57602036146024575f5ffd5b5f35801560495762001fff810690815414603c575f5ffd5b62001fff01545f5260205ff35b5f5ffd5b62001fff42064281555f359062001fff015500"
        );
        HistoryRegistry.Header memory observed = HistoryRegistry.Header(
            128,
            99,
            0xe8fb4c4011bd89be02aae27b86b1ecf9dc6a07b66896114816fb0b871f4b0643,
            0xecaedb90d62943e98cfc530de37d1350b735d80ce2d3b507f6a59534c6598cb6,
            0xa53b426bd834ad7fb91c1caa857c25ad848ed4cc946ae60d3159d3d329ac3788
        );
        HistoryRegistry.Header memory finalized = finalizedHeader();
        bytes32[] memory branch = new bytes32[](7);
        branch[0] = 0x0200000000000000000000000000000000000000000000000000000000000000;
        branch[1] = 0x974ea8bd2b7b773225885c2a945143947ce814ad673925e69cd7f548b5dda2b2;
        branch[2] = 0x23a66230925831c2e9001e25692ad4da0010e0c3dfc043133e78dbda05b31c5d;
        branch[3] = 0xc19081e9c2cc0bda2387f658935789d5456d49cd749f6b4903280df6cae23691;
        branch[4] = 0x5f5f7265bccf03fb88791709bc1061045f24339672251a5dda136b85b99db351;
        branch[5] = 0xf7bd399175e77b370464522f58f1300df53ae242dc330786faf06ce71f6cf458;
        branch[6] = 0x5c1df8456e0d1650cd78a2a02270fd8111f5f268cd59c994bc1b0273998aa074;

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
        HistoryRegistry next =
            new HistoryRegistry(reg.network(), reg.instance(), reg.gloasEpoch(), reg.slotsPerEpoch(), 2);
        ProxyAdmin admin = ProxyAdmin(address(uint160(uint256(vm.load(address(reg), ERC1967Utils.ADMIN_SLOT)))));
        assertEq(admin.owner(), address(this));
        admin.upgradeAndCall(ITransparentUpgradeableProxy(address(reg)), address(next), "");
        assertEq(vm.load(address(reg), ERC1967Utils.IMPLEMENTATION_SLOT), bytes32(uint256(uint160(address(next)))));
        assertEq(next.checkpointVersions(id), 0);
        assertEq(reg.checkpointVersions(id), 1);
        assertEq(reg.historyVersion(), 2);
        bytes32 newID = 0x28ac0315d01e52cd8f1d593e9830eb81829f4c797f27187d5c5b40cd998bb69b;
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

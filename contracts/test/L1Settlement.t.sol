// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;
import {Test} from "forge-std/Test.sol";
import {Vm} from "forge-std/Vm.sol";
import {ProxyAdmin} from "@openzeppelin/contracts/proxy/transparent/ProxyAdmin.sol";
import {
    TransparentUpgradeableProxy,
    ITransparentUpgradeableProxy
} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {IZKMVerifier} from "@zkm-contracts/IZKMVerifier.sol";
import {L1Settlement} from "../contracts/l1/L1Settlement.sol";
import {BatchManifest, batchId} from "../contracts/l1/BatchManifest.sol";

import {blobRoot, BLOB_LEAF, InvalidBlobRangeProof} from "../contracts/l1/BlobCoverage.sol";
import {HistoryRegistry} from "../contracts/l1/HistoryRegistry.sol";
import {MockProofVerifier} from "../contracts/dev/l1/MockProofVerifier.sol";
import {
    SettlementPublicValues,
    SettlementProofValues,
    ProofConfig,
    SettlementClaim,
    StateAnchor,
    AcceptedRecord,
    BATCHES_TAG,
    batchCommitment,
    REPLAYS_TAG,
    chainDigest,
    acceptedID
} from "../contracts/l1/SettlementRange.sol";
import {DevelopmentProofFixtures} from "../contracts/dev/l1/DevelopmentProofFixtures.sol";
import {L1AcceptedFinalityVerifier} from "../contracts/l1/L1AcceptedFinalityVerifier.sol";

/// @dev Wrapper for checking the immediate publisher and actual blob transaction context.
contract PublicationForwarder {
    /// @dev Forward initial one-blob publication through the wrapper.
    function forward(L1Settlement registry, BatchManifest calldata manifest) external returns (bytes32) {
        return registry.publishDA(manifest, 0, new bytes32[](0));
    }

    function accept(L1Settlement registry, SettlementClaim calldata claim, bytes calldata proof) external {
        registry.acceptRange(claim, proof);
    }
}

/// @dev Checks publication coverage, range acceptance, Outbox cutover and specific Accepted finality.
contract L1SettlementTest is Test {
    L1Settlement registry;
    uint64 constant TWO_BLOB_MIN_BYTES = 4096 * 31 + 1;
    bytes32 constant NETWORK = keccak256("network");
    bytes32 constant INSTANCE = keccak256("instance");
    bytes32 constant PROFILE = keccak256("profile");
    address publisher = address(0x1234);
    address private constant UPGRADE_OWNER = address(0x2345);

    function setUp() public {
        deploySettlement(0, 0, 0);
    }

    /// @dev Verifier of the test settlements' proof configuration.
    DevelopmentProofFixtures private fixtures = new DevelopmentProofFixtures();

    /// @dev Verifier, program keys and rollup configuration the test settlements are initialized with.
    function proofConfig() private view returns (ProofConfig memory) {
        return ProofConfig(
            address(fixtures),
            keccak256("aggregation vkey"),
            keccak256("range vkey"),
            keccak256("da vkey"),
            keccak256("signature vkey"),
            keccak256("rollup config")
        );
    }

    /// @dev Have the development verifier accept `proof` for `v` under the genesis configuration.
    function pin(SettlementPublicValues memory v, bytes memory proof) private {
        DevelopmentProofFixtures(registry.rangeVerifier()).pin(committed(v), proof);
    }

    /// @dev The bytes a proof of `v` commits for the current settlement under the genesis configuration, as the
    ///      aggregation program builds them.
    function committed(SettlementPublicValues memory v) private view returns (bytes memory) {
        ProofConfig memory config = proofConfig();
        return abi.encode(
            SettlementProofValues(
                v.network,
                v.instance,
                address(registry),
                v.profile,
                v.batch,
                v.replay,
                v.historyCheckpointID,
                config.rollupConfigHash,
                config.rangeVkeyCommitment,
                config.daVkeyCommitment,
                config.signatureVkeyCommitment,
                v.parent,
                v.post
            )
        );
    }

    /// @dev Initializer call with this test as owner and the test proof configuration.
    function initializer(
        bytes32 network,
        bytes32 instance,
        bytes32 profile,
        L1Settlement.SourceProfileRange[] memory schedule,
        L1Settlement.GenesisAnchor memory anchor
    ) private view returns (bytes memory) {
        return abi.encodeCall(
            L1Settlement.initialize, (address(this), network, instance, profile, schedule, anchor, proofConfig())
        );
    }

    function deployProxy(L1Settlement implementation, address admin, bytes memory init) private returns (L1Settlement) {
        return L1Settlement(address(new TransparentUpgradeableProxy(address(implementation), admin, init)));
    }

    function deploySettlement(bytes32 outboxDomain, bytes32 successor, uint64 activationE) private {
        L1Settlement.SourceProfileRange[] memory profiles = new L1Settlement.SourceProfileRange[](1);
        profiles[0] = L1Settlement.SourceProfileRange(1, PROFILE);
        HistoryRegistry history = new HistoryRegistry(NETWORK, INSTANCE, PROFILE, type(uint64).max, 32);
        L1Settlement implementation = new L1Settlement(history, outboxDomain, successor, activationE, 0);
        L1Settlement.GenesisAnchor memory anchor = L1Settlement.GenesisAnchor(NETWORK, PROFILE, INSTANCE, PROFILE);
        registry = deployProxy(implementation, UPGRADE_OWNER, initializer(NETWORK, INSTANCE, PROFILE, profiles, anchor));
        registry.setDAPublisher(publisher, true);
    }

    function testSettlementCalldataGrowsByOneWordPerBatch() public pure {
        // Selector, offsets of the claim and the proof, 13 claim words, the length and the IDs of the Batches,
        // the length of the proof and the proof.
        SettlementClaim memory c;
        for (uint256 n = 1; n <= 3; ++n) {
            c.batches = new bytes32[](n);
            bytes memory callData = abi.encodeCall(L1Settlement.acceptRange, (c, new bytes(32)));
            assertEq(callData.length, 4 + 2 * 32 + 13 * 32 + 32 + n * 32 + 32 + 32);
        }
    }

    function one(bytes32 id) private pure returns (bytes32[] memory ids) {
        ids = new bytes32[](1);
        ids[0] = id;
    }

    /// @dev `batchCommitment` of a list in memory.
    function commit(bytes32[] memory ids) private pure returns (bytes32) {
        return keccak256(abi.encodePacked(BATCHES_TAG, ids.length, ids));
    }

    /// @dev The claim of the one Batch of `r`, whose public values carry the commitment to its ID.
    function claim(Range memory r) private pure returns (SettlementClaim memory) {
        return SettlementClaim(one(batchId(r.m)), r.v.replay, r.v.historyCheckpointID, r.v.post);
    }

    function testFirstActiveSettlementWritesOnlyAcceptedRecordAndHead() public {
        bytes32 domain = keccak256("active outbox");
        deploySettlement(domain, 0, 0);
        registry.setProver(address(this), true);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("registered(bytes32)", PROFILE),
            abi.encode(true)
        );
        Range memory r = rangeFixture();
        r.v.post.executionHeight = 1;
        r.v.post.executionBlockHash = keccak256("new execution");
        r.v.post.executionStateRoot = keccak256("new state");
        r.v.post.outbox.present = true;
        r.v.post.outbox.identity = domain;
        r.v.post.outbox.root = keccak256("epoch");
        r.v.post.outbox.count = 1;
        pin(r.v, hex"aa");

        // The first nonempty Accepted can allocate every field and the previously empty head.
        vm.record();
        registry.acceptRange(claim(r), hex"aa");
        (, bytes32[] memory writes) = vm.accesses(address(registry));
        bytes32 base = keccak256(abi.encode(uint64(1), uint256(12)));
        uint256 seen;
        for (uint256 i; i < writes.length; ++i) {
            bytes32 slot = writes[i];
            uint256 index = slot == bytes32(uint256(4)) ? 12 : uint256(slot) - uint256(base);
            assertLt(index, 13);
            assertTrue(vm.load(address(registry), slot) != 0);
            seen |= 1 << index;
        }
        assertEq(seen, (1 << 13) - 1);
    }

    function testNonemptyOutboxAndCLOnlyInheritance() public {
        bytes32 domain = keccak256("bridge domain");
        deploySettlement(domain, 0, 0);
        registry.setProver(address(this), true);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("registered(bytes32)", PROFILE),
            abi.encode(true)
        );
        Range memory r = rangeFixture();
        r.v.post.executionHeight++;
        r.v.post.executionBlockHash = keccak256("execution block");
        r.v.post.executionStateRoot = keccak256("execution state");
        r.v.post.outbox.present = true;
        r.v.post.outbox.identity = domain;
        r.v.post.outbox.root = keccak256("epoch root");
        r.v.post.outbox.count = 1;
        r.v.post.outbox.identity = NETWORK;
        pin(r.v, hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.post.outbox.identity = domain;
        pin(r.v, hex"aa");
        registry.acceptRange(claim(r), hex"aa");
        (, bytes32 first) = registry.readAcceptedRecord(1);
        r = rangeFixture();
        r.v.post.outbox.count++;
        pin(r.v, hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.post.outbox.count--;
        pin(r.v, hex"aa");
        registry.acceptRange(claim(r), hex"aa");
        (AcceptedRecord memory inherited, bytes32 second) = registry.readAcceptedRecord(2);
        assertEq(inherited.postAnchor.outbox.root, keccak256("epoch root"));
        assertEq(inherited.postAnchor.outbox.count, 1);
        assertNotEq(first, second);
    }

    function testOutboxCutoverUsesExecutionHeightAndKeepsHistoricalRecord() public {
        bytes32 oldDomain = keccak256("initial outbox");
        bytes32 nextDomain = keccak256("successor outbox");
        bytes32 oldRoot = keccak256("old partially filled epoch");
        bytes32 newRoot = keccak256("successor empty epoch");
        deploySettlement(oldDomain, nextDomain, 2);
        registry.setProver(address(this), true);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("registered(bytes32)", PROFILE),
            abi.encode(true)
        );

        // H1/E1 opens the old outbox. Even a verifier-approved successor is premature.
        Range memory r = rangeFixture();
        r.v.post.executionHeight = 1;
        r.v.post.executionBlockHash = keccak256("E1");
        r.v.post.executionStateRoot = keccak256("state E1");
        r.v.post.outbox.present = true;
        r.v.post.outbox.identity = nextDomain;
        r.v.post.outbox.count = 3;
        r.v.post.outbox.root = oldRoot;
        pin(r.v, hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.post.outbox.identity = oldDomain;
        pin(r.v, hex"aa");
        registry.acceptRange(claim(r), hex"aa");
        (, bytes32 historicalID) = registry.readAcceptedRecord(1);

        // H2/E1 inherits the primary despite H reaching the numeric boundary.
        r = rangeFixture();
        r.v.post.outbox.identity = nextDomain;
        pin(r.v, hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.post.outbox.identity = oldDomain;
        pin(r.v, hex"aa");
        registry.acceptRange(claim(r), hex"aa");

        // H3/E2 may reset the count only while binding the approved new identity.
        r = rangeFixture();
        r.v.post.executionHeight = 2;
        r.v.post.executionBlockHash = keccak256("E2");
        r.v.post.executionStateRoot = keccak256("state E2");
        pin(r.v, hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.post.outbox.identity = nextDomain;
        r.v.post.outbox.count = 0;
        r.v.post.outbox.root = newRoot;
        pin(r.v, hex"aa");
        registry.acceptRange(claim(r), hex"aa");

        (AcceptedRecord memory old, bytes32 oldID) = registry.readAcceptedRecord(1);
        assertEq(oldID, historicalID);
        assertEq(old.postAnchor.outbox.root, oldRoot);
        assertEq(old.postAnchor.outbox.count, 3);
        assertEq(old.postAnchor.outbox.identity, oldDomain);
        (AcceptedRecord memory next, bytes32 nextID) = registry.readAcceptedRecord(3);
        assertNotEq(oldID, nextID);
        assertEq(next.postAnchor.outbox.identity, nextDomain);
        assertEq(next.postAnchor.outbox.root, newRoot);
        assertEq(next.postAnchor.outbox.count, 0);
        r = rangeFixture();
        r.v.post.outbox.identity = oldDomain;
        pin(r.v, hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
    }

    function testPublicationEnforcesManifestEncodedExtent() public {
        Range memory r = rangeFixture();
        registry.setProver(address(this), true);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("registered(bytes32)", PROFILE),
            abi.encode(true)
        );
        for (uint256 i; i < 2; ++i) {
            r.m.encodedLength = i == 0 ? 0 : (16 << 20) + 1;
            vm.prank(publisher);
            vm.expectRevert(L1Settlement.InvalidManifest.selector);
            registry.publishDA(r.m, 0, new bytes32[](0));
        }
        r.m.encodedLength = 1;
        r.v.batch = commit(one(batchId(r.m)));
        vm.prank(publisher);
        registry.publishDA(r.m, 0, new bytes32[](0));
        pin(r.v, hex"aa");
        registry.acceptRange(claim(r), hex"aa");
        assertEq(registry.latestAcceptedHeight(), 1);
    }

    function testWrapperAuthorizationAndActualCarrierIdentity() public {
        bytes32[] memory expected = new bytes32[](1);
        expected[0] = bytes32(uint256(1) << 248);
        BatchManifest memory m = BatchManifest(NETWORK, 1, INSTANCE, 1, 1, 0, 0, 0, 42, blobRoot(expected));
        bytes32 id = batchId(m);
        bytes32[] memory actual = new bytes32[](1);
        actual[0] = bytes32(uint256(expected[0]) + 1);
        vm.blobhashes(actual);

        PublicationForwarder forwarder = new PublicationForwarder();
        vm.prank(publisher);
        vm.expectRevert(L1Settlement.Unauthorized.selector);
        forwarder.forward(registry, m);
        assertEq(registry.publishedBitmap(id), 0);
        registry.setDAPublisher(address(forwarder), true);
        vm.expectRevert(InvalidBlobRangeProof.selector);
        forwarder.forward(registry, m);
        assertEq(registry.publishedBitmap(id), 0);
        vm.blobhashes(expected);
        assertEq(forwarder.forward(registry, m), id);
        assertEq(registry.publishedBitmap(id), 1);
    }

    function testRejectsFlatBlobCommitment() public {
        Range memory r = rangeFixture();
        r.m.blobHashesRoot = keccak256(abi.encode(r.hashes));
        bytes32 oldID = batchId(r.m);
        vm.blobhashes(r.hashes);
        vm.prank(publisher);
        vm.expectRevert(InvalidBlobRangeProof.selector);
        registry.publishDA(r.m, 0, new bytes32[](0));
        assertEq(registry.publishedBitmap(oldID), 0);
    }

    function testOutOfOrderAndRevocation() public {
        bytes32[] memory hashes = new bytes32[](2);
        hashes[0] = bytes32(uint256(1) << 248);
        hashes[1] = bytes32(uint256(hashes[0]) + 1);
        BatchManifest memory m =
            BatchManifest(NETWORK, 1, INSTANCE, 1, 2, 0, 0, 0, TWO_BLOB_MIN_BYTES, blobRoot(hashes));
        bytes32 id = batchId(m);
        bytes32[] memory proof = new bytes32[](1);
        proof[0] = keccak256(abi.encode(BLOB_LEAF, uint32(0), hashes[0]));
        bytes32[] memory part = new bytes32[](1);
        part[0] = hashes[1];
        vm.blobhashes(part);
        vm.startPrank(publisher);

        bytes memory data = abi.encodeCall(L1Settlement.publishDA, (m, 1, proof));
        uint256[4] memory narrowWords = [uint256(1), 3, 4, 8];
        for (uint256 i; i < narrowWords.length; ++i) {
            uint256 start = 4 + narrowWords[i] * 32;
            data[start] = 0x01;
            (bool ok,) = address(registry).call(data);
            assertFalse(ok);
            data[start] = 0x00;
        }
        m.encodedLength = (16 << 20) + 1;
        vm.expectRevert(L1Settlement.InvalidManifest.selector);
        registry.publishDA(m, 1, proof);
        m.encodedLength = TWO_BLOB_MIN_BYTES;
        vm.expectRevert(L1Settlement.InvalidPublication.selector);
        registry.publishDA(m, 2, proof);
        vm.expectRevert(InvalidBlobRangeProof.selector);
        registry.publishDA(m, 0, proof);
        vm.expectRevert(InvalidBlobRangeProof.selector);
        registry.publishDA(m, 1, new bytes32[](0));
        vm.expectRevert(InvalidBlobRangeProof.selector);
        registry.publishDA(m, 1, new bytes32[](2));
        vm.blobhashes(new bytes32[](0));
        vm.expectRevert(L1Settlement.InvalidPublication.selector);
        registry.publishDA(m, 1, proof);
        assertEq(registry.publishedBitmap(id), 0);

        vm.blobhashes(part);
        vm.recordLogs();
        assertEq(registry.publishDA(m, 1, proof), id);
        assertEq(registry.publishDA(m, 1, proof), id);
        Vm.Log[] memory logs = vm.getRecordedLogs();
        assertEq(logs.length, 3);
        assertEq(logs[0].topics[0], keccak256("BatchRegistered(bytes32,bytes)"));
        assertEq(logs[0].topics[1], id);
        assertEq(abi.decode(logs[0].data, (bytes)), abi.encode(m));
        for (uint256 i = 1; i < logs.length; ++i) {
            assertEq(logs[i].topics[0], keccak256("DAPublished(bytes32,uint32,uint32)"));
            assertEq(logs[i].topics[1], id);
            assertEq(logs[i].data, abi.encode(uint32(1), uint32(1)));
        }
        assertEq(registry.publishedBitmap(id), 2);
        vm.stopPrank();
        registry.setDAPublisher(publisher, false);
        vm.prank(publisher);
        vm.expectRevert(L1Settlement.Unauthorized.selector);
        registry.publishDA(m, 0, proof);

        address secondPublisher = address(0x4321);
        registry.setDAPublisher(secondPublisher, true);
        vm.blobhashes(hashes);
        vm.prank(secondPublisher);
        vm.expectRevert(L1Settlement.InvalidPublication.selector);
        registry.publishDA(m, 1, proof);
        part[0] = hashes[0];
        proof[0] = keccak256(abi.encode(BLOB_LEAF, uint32(1), hashes[1]));
        vm.blobhashes(part);
        vm.prank(secondPublisher);
        registry.publishDA(m, 0, proof);
        assertEq(registry.publishedBitmap(id), 3);
    }

    /// @dev Versioned hash of the Blob a vector's opening commits to.
    function hashFromVector(string memory json, string memory path) private pure returns (bytes32[] memory hashes) {
        bytes memory commitment = vm.parseJsonBytes(json, string.concat(path, ".Commitment"));
        assertEq(commitment.length, 48);
        hashes = new bytes32[](1);
        hashes[0] = bytes32((uint256(sha256(commitment)) & type(uint248).max) | (uint256(1) << 248));
    }

    function testPublishedFuluRangeVector() public {
        checkRangeVector(vm.readFile("../spec/testvectors/da/accepted-range.json"));
    }

    function testCurrentRangeVector() public {
        checkRangeVector(vm.readFile("../spec/testvectors/da/current-range.json"));
    }

    function checkRangeVector(string memory json) private {
        BatchManifest memory manifest = abi.decode(vm.parseJsonBytes(json, ".manifest"), (BatchManifest));
        bytes memory publicValues = vm.parseJsonBytes(json, ".publicValues");
        SettlementPublicValues memory v = abi.decode(publicValues, (SettlementPublicValues));
        bytes32[] memory hashes = hashFromVector(json, ".opening");
        assertEq(batchId(manifest), vm.parseJsonBytes32(json, ".batchID"));
        assertEq(v.batch, commit(one(batchId(manifest))));
        assertEq(v.replay, manifest.replayCommitment);
        assertEq(hashes[0], vm.parseJsonBytes32(json, ".blobVersionedHashes[0]"));
        assertEq(blobRoot(hashes), manifest.blobHashesRoot);
        bytes32 expected = vm.parseJsonBytes32(json, ".acceptedID");
        assertEq(acceptedID(v.network, v.instance, AcceptedRecord(v.batch, v.profile, v.post)), expected);

        HistoryRegistry history = registry.historyRegistry();
        DevelopmentProofFixtures fixture = DevelopmentProofFixtures(address(registry.rangeVerifier()));
        L1Settlement.SourceProfileRange[] memory schedule = new L1Settlement.SourceProfileRange[](1);
        schedule[0] = L1Settlement.SourceProfileRange(1, v.profile);
        L1Settlement.GenesisAnchor memory genesis = L1Settlement.GenesisAnchor(
            v.parent.consensusBlockID,
            v.parent.consensusStateRoot,
            v.parent.executionBlockHash,
            v.parent.executionStateRoot
        );
        registry = deployProxy(
            new L1Settlement(history, 0, 0, 0, 0),
            UPGRADE_OWNER,
            initializer(v.network, v.instance, v.profile, schedule, genesis)
        );
        registry.setDAPublisher(publisher, true);
        registry.setProver(address(this), true);
        vm.blobhashes(hashes);
        vm.prank(publisher);
        registry.publishDA(manifest, 0, new bytes32[](0));
        vm.mockCall(address(history), abi.encodeCall(history.registered, (v.historyCheckpointID)), abi.encode(true));
        // The proof commits the vector's values with the settlement's address and configuration.
        assertEq(abi.encode(v), publicValues);
        pin(v, hex"01");
        assertEq(
            registry.proofPublicValues(
                SettlementClaim(one(batchId(manifest)), v.replay, v.historyCheckpointID, v.post)
            ),
            committed(v)
        );
        registry.acceptRange(SettlementClaim(one(batchId(manifest)), v.replay, v.historyCheckpointID, v.post), hex"01");
        (, bytes32 actual) = registry.readAcceptedRecord(v.post.consensusHeight);
        assertEq(actual, expected);
    }

    /// @dev Inputs for a development settlement range and its proof.
    struct Range {
        BatchManifest m;
        bytes32[] hashes;
        SettlementPublicValues v;
    }

    function testDeferredProfileHistory() public {
        string memory json = vm.readFile("../spec/testvectors/da/deferred-profiles.json");
        Range[] memory ranges = new Range[](3);
        L1Settlement.SourceProfileRange[] memory schedule = new L1Settlement.SourceProfileRange[](3);
        for (uint256 i; i < ranges.length; ++i) {
            string memory prefix = string.concat(".Ranges[", vm.toString(i), "]");
            ranges[i].m = abi.decode(vm.parseJsonBytes(json, string.concat(prefix, ".Manifest")), (BatchManifest));
            string memory profile = string.concat(".Profiles[", vm.toString(i), "]");
            schedule[i] = L1Settlement.SourceProfileRange(
                uint64(vm.parseUint(vm.parseJsonString(json, string.concat(profile, ".start")))),
                vm.parseJsonBytes32(json, string.concat(profile, ".profile"))
            );
            Range memory r = ranges[i];
            r.v.network = r.m.networkInstanceId;
            r.v.instance = INSTANCE;
            r.v.profile = PROFILE;
            r.v.batch = commit(one(batchId(r.m)));
            r.v.replay = r.m.replayCommitment;
            r.hashes = hashFromVector(json, string.concat(prefix, ".Opening"));
            r.v.historyCheckpointID = PROFILE;
            r.v.post.consensusHeight = uint64(vm.parseJsonUint(json, string.concat(prefix, ".Post.H")));
            r.v.post.consensusBlockID = vm.parseJsonBytes32(json, string.concat(prefix, ".Post.BlockID"));
            r.v.post.consensusStateRoot = vm.parseJsonBytes32(json, string.concat(prefix, ".Post.ConsensusRoot"));
            r.v.post.executionHeight = uint64(vm.parseJsonUint(json, string.concat(prefix, ".Post.E")));
            r.v.post.executionBlockHash = vm.parseJsonBytes32(json, string.concat(prefix, ".Post.ExecutionHash"));
            r.v.post.executionStateRoot = vm.parseJsonBytes32(json, string.concat(prefix, ".Post.ExecutionRoot"));
        }
        L1Settlement.GenesisAnchor memory g = L1Settlement.GenesisAnchor(
            vm.parseJsonBytes32(json, ".Genesis.GenesisBlockID"),
            vm.parseJsonBytes32(json, ".Genesis.ConsensusStateRoot"),
            vm.parseJsonBytes32(json, ".Genesis.ExecutionBlockHash"),
            vm.parseJsonBytes32(json, ".Genesis.ExecutionStateRoot")
        );
        HistoryRegistry history = registry.historyRegistry();
        DevelopmentProofFixtures fixture = DevelopmentProofFixtures(address(registry.rangeVerifier()));
        registry = deployProxy(
            new L1Settlement(history, 0, 0, 0, 0),
            address(this),
            initializer(ranges[0].m.networkInstanceId, INSTANCE, PROFILE, schedule, g)
        );
        registry.setDAPublisher(address(this), true);
        registry.setProver(address(this), true);
        vm.mockCall(address(history), abi.encodeCall(history.registered, (PROFILE)), abi.encode(true));
        for (uint256 i; i < ranges.length; ++i) {
            Range memory r = ranges[i];
            vm.blobhashes(r.hashes);
            if (i == 0) {
                r.m.endHeight = 2;
                vm.expectRevert(L1Settlement.InvalidManifest.selector);
                registry.publishDA(r.m, 0, new bytes32[](0));
                r.m.endHeight = 1;
            }
            registry.publishDA(r.m, 0, new bytes32[](0));
            r.v.parent = i == 0 ? registry.currentAnchor() : ranges[i - 1].v.post;
            pin(r.v, hex"01");
        }
        Range memory later = ranges[2];
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(claim(later), hex"01");
        for (uint256 i; i < ranges.length; ++i) {
            Range memory r = ranges[i];
            registry.acceptRange(claim(r), hex"01");
            assertEq(abi.encode(registry.currentAnchor()), abi.encode(r.v.post));
        }
        assertEq(registry.latestAcceptedHeight(), 5);
    }

    function rangeFixture() private returns (Range memory r) {
        StateAnchor memory parent = registry.currentAnchor();
        // The zero polynomial's commitment and its evaluation proof are G1 infinity.
        bytes memory infinity = new bytes(48);
        infinity[0] = 0xc0;
        bytes32[] memory hashes = new bytes32[](1);
        hashes[0] = bytes32((uint256(sha256(infinity)) & type(uint248).max) | (uint256(1) << 248));
        r.m = BatchManifest(
            NETWORK,
            1,
            INSTANCE,
            parent.consensusHeight + 1,
            parent.consensusHeight + 1,
            parent.consensusBlockID,
            keccak256(abi.encode(parent)),
            INSTANCE,
            32,
            blobRoot(hashes)
        );
        r.hashes = hashes;
        r.v.network = NETWORK;
        r.v.instance = INSTANCE;
        r.v.profile = PROFILE;
        r.v.batch = commit(one(batchId(r.m)));
        r.v.replay = INSTANCE;
        r.v.historyCheckpointID = PROFILE;
        r.v.parent = parent;
        r.v.post = registry.currentAnchor();
        r.v.post.consensusHeight++;
        r.v.post.consensusBlockID = r.m.lastBlockId;
        vm.blobhashes(hashes);
        vm.prank(publisher);
        registry.publishDA(r.m, 0, new bytes32[](0));
    }

    function reject(Range memory r, bytes4 reason) private {
        uint64 beforeH = registry.latestAcceptedHeight();
        vm.expectRevert(reason);
        registry.acceptRange(claim(r), hex"aa");
        assertEq(registry.latestAcceptedHeight(), beforeH);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.readAcceptedRecord(r.v.post.consensusHeight);
    }

    function testRangeRejectsReorderedPublication() public {
        Range memory r = rangeFixture();
        bytes32 first = r.hashes[0];
        bytes32 second = first ^ bytes32(uint256(1));
        r.hashes = new bytes32[](2);
        r.hashes[0] = first;
        r.hashes[1] = second;
        r.m.blobHashesRoot = blobRoot(r.hashes);
        r.m.encodedLength = TWO_BLOB_MIN_BYTES;
        r.v.batch = commit(one(batchId(r.m)));
        (r.hashes[0], r.hashes[1]) = (second, first);
        vm.blobhashes(r.hashes);
        vm.prank(publisher);
        vm.expectRevert(InvalidBlobRangeProof.selector);
        registry.publishDA(r.m, 0, new bytes32[](0));
        registry.setProver(address(this), true);
        reject(r, L1Settlement.InvalidRange.selector);
    }

    function testOverlappingPublicationsCompleteCoverage() public {
        Range memory r = rangeFixture();
        bytes32 hash = r.hashes[0];
        r.hashes = new bytes32[](3);
        for (uint256 i; i < 3; ++i) r.hashes[i] = hash;
        r.m.blobHashesRoot = blobRoot(r.hashes);
        r.m.encodedLength = 2 * (TWO_BLOB_MIN_BYTES - 1) + 1;
        r.v.batch = commit(one(batchId(r.m)));
        registry.setProver(address(this), true);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("registered(bytes32)", PROFILE),
            abi.encode(true)
        );
        pin(r.v, hex"aa");

        bytes32[] memory pair = new bytes32[](2);
        pair[0] = hash;
        pair[1] = hash;
        vm.blobhashes(pair);
        bytes32[] memory proof = new bytes32[](1);
        proof[0] = keccak256(abi.encode(BLOB_LEAF, uint32(0), hash));
        vm.prank(publisher);
        registry.publishDA(r.m, 1, proof);
        assertEq(registry.publishedBitmap(batchId(r.m)), 6);
        proof[0] = keccak256(abi.encode(BLOB_LEAF, uint32(2), hash));
        vm.prank(publisher);
        registry.publishDA(r.m, 0, proof);
        assertEq(registry.publishedBitmap(batchId(r.m)), 7);
        registry.acceptRange(claim(r), hex"aa");
        assertEq(registry.latestAcceptedHeight(), 1);
    }

    function testForwardedAcceptanceEmitsAnchors() public {
        Range memory r = rangeFixture();
        PublicationForwarder forwarder = new PublicationForwarder();
        registry.setProver(address(forwarder), true);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("registered(bytes32)", PROFILE),
            abi.encode(true)
        );
        pin(r.v, hex"aa");
        vm.recordLogs();
        forwarder.accept(registry, claim(r), hex"aa");
        Vm.Log[] memory logs = vm.getRecordedLogs();
        assertEq(logs.length, 1);
        assertEq(logs[0].emitter, address(registry));
        assertEq(logs[0].topics[0], L1Settlement.RangeAccepted.selector);
        assertEq(logs[0].topics[2], r.v.batch);
        // The Batches are named beside their commitment.
        assertEq(logs[0].data, abi.encode(uint64(1), uint64(1), one(batchId(r.m)), r.v.parent, r.v.post));
    }

    /// @dev The verifier reverts for an invalid proof. Any revert rejects the range and writes nothing.
    function testRejectsVerifierRevertAtomically() public {
        Range memory r = rangeFixture();
        registry.setProver(address(this), true);
        HistoryRegistry history = registry.historyRegistry();
        vm.mockCall(address(history), abi.encodeCall(history.registered, (PROFILE)), abi.encode(true));
        address verifier = registry.rangeVerifier();
        bytes memory query =
            abi.encodeCall(IZKMVerifier.verifyProof, (proofConfig().aggregationVkey, committed(r.v), hex"aa"));
        reject(r, L1Settlement.InvalidRange.selector);
        vm.mockCallRevert(verifier, query, hex"abcd");
        reject(r, L1Settlement.InvalidRange.selector);
        vm.mockCallRevert(verifier, query, "");
        reject(r, L1Settlement.InvalidRange.selector);
        assertEq(registry.latestAcceptedHeight(), 0);
        vm.clearMockedCalls();
        vm.mockCall(address(history), abi.encodeCall(history.registered, (PROFILE)), abi.encode(true));
        vm.mockCall(verifier, query, "");
        registry.acceptRange(claim(r), hex"aa");
        assertEq(registry.latestAcceptedHeight(), 1);
    }

    function testProtectedUpgradePreservesAcceptedHistoryAndPendingProof() public {
        Range memory first = rangeFixture();
        registry.setProver(address(this), true);
        HistoryRegistry history = registry.historyRegistry();
        DevelopmentProofFixtures verifier = DevelopmentProofFixtures(address(registry.rangeVerifier()));
        vm.mockCall(address(history), abi.encodeCall(history.registered, (PROFILE)), abi.encode(true));
        pin(first.v, hex"aa");
        registry.acceptRange(claim(first), hex"aa");
        (AcceptedRecord memory original, bytes32 id) = registry.readAcceptedRecord(1);
        MockProofVerifier finalityVerifier =
            new MockProofVerifier(abi.encode(NETWORK, address(registry), INSTANCE, PROFILE, PROFILE, id), hex"bb");
        L1AcceptedFinalityVerifier cache = new L1AcceptedFinalityVerifier(registry, finalityVerifier);
        Range memory pending = rangeFixture();
        pin(pending.v, hex"aa");

        L1Settlement replacement = new L1Settlement(history, 0, 0, 0, 0);
        bytes32 slot = bytes32(uint256(keccak256("eip1967.proxy.admin")) - 1);
        ProxyAdmin admin = ProxyAdmin(address(uint160(uint256(vm.load(address(registry), slot)))));
        ITransparentUpgradeableProxy proxy = ITransparentUpgradeableProxy(address(registry));
        vm.expectRevert(abi.encodeWithSignature("OwnableUnauthorizedAccount(address)", address(this)));
        admin.upgradeAndCall(proxy, address(replacement), "");
        vm.prank(UPGRADE_OWNER);
        admin.upgradeAndCall(proxy, address(replacement), "");

        (AcceptedRecord memory retained, bytes32 retainedID) = registry.readAcceptedRecord(1);
        assertEq(abi.encode(retained), abi.encode(original));
        assertEq(retainedID, id);
        assertEq(registry.settlementInstance(), INSTANCE);
        assertEq(registry.publishedBitmap(batchId(first.m)), 1);
        cache.authenticateAcceptedFinality(id, PROFILE, hex"bb");
        assertTrue(cache.isAcceptedFinalized(id));
        registry.acceptRange(claim(pending), hex"aa");
        assertEq(registry.latestAcceptedHeight(), 2);
    }

    function testRangeAtomicityAndSpecificFinality() public {
        Range memory r = rangeFixture();
        reject(r, L1Settlement.Unauthorized.selector);
        registry.setProver(address(this), true);
        // A registered batch and valid proof inputs still require an on-chain checkpoint.
        reject(r, L1Settlement.InvalidRange.selector);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("registered(bytes32)", PROFILE),
            abi.encode(true)
        );
        StateAnchor memory parent = registry.currentAnchor();
        r.v.parent.consensusStateRoot = 0;
        pin(r.v, hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.parent = parent;
        r.v.network = INSTANCE;
        pin(r.v, hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.network = NETWORK;
        r.v.instance = NETWORK;
        pin(r.v, hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.instance = INSTANCE;
        r.v.profile = INSTANCE;
        pin(r.v, hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.profile = PROFILE;
        bytes32 batch = r.v.batch;
        r.v.batch = 0;
        pin(r.v, hex"aa");
        r.v.batch = batch;
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.post.consensusHeight = 0;
        pin(r.v, hex"aa");
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(claim(r), hex"aa");
        r.v.post.consensusHeight = 1;
        pin(r.v, hex"aa");
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(claim(r), hex"ab");
        assertEq(registry.latestAcceptedHeight(), 0);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.readAcceptedRecord(1);
        registry.acceptRange(claim(r), hex"aa");
        (, bytes32 first) = registry.readAcceptedRecord(1);
        registry.setProver(address(123), true);
        vm.prank(address(123));
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(claim(r), hex"aa");
        r = rangeFixture();
        pin(r.v, hex"aa");
        registry.acceptRange(claim(r), hex"aa");
        (, bytes32 again) = registry.readAcceptedRecord(1);
        (, bytes32 second) = registry.readAcceptedRecord(2);
        assertEq(first, again);
        assertNotEq(first, second);
        MockProofVerifier verifier =
            new MockProofVerifier(abi.encode(NETWORK, address(registry), INSTANCE, PROFILE, PROFILE, first), hex"bb");
        L1AcceptedFinalityVerifier cache = new L1AcceptedFinalityVerifier(registry, verifier);
        vm.expectRevert(L1AcceptedFinalityVerifier.InvalidEvidence.selector);
        cache.authenticateAcceptedFinality(second, PROFILE, hex"bb");
        assertFalse(cache.isAcceptedFinalized(second));
        bytes memory query = abi.encodeCall(
            verifier.verify, (abi.encode(NETWORK, address(registry), INSTANCE, PROFILE, PROFILE, second), hex"bb")
        );
        vm.mockCall(address(verifier), query, abi.encode(true, true));
        vm.expectRevert(L1AcceptedFinalityVerifier.InvalidEvidence.selector);
        cache.authenticateAcceptedFinality(second, PROFILE, hex"bb");
        assertFalse(cache.isAcceptedFinalized(second));
        cache.authenticateAcceptedFinality(first, PROFILE, hex"bb");
        cache.authenticateAcceptedFinality(first, PROFILE, hex"bb");
        assertTrue(cache.isAcceptedFinalized(first));
    }

    function nextBatch(Range memory previous) private returns (Range memory r) {
        r.hashes = previous.hashes;
        r.m = BatchManifest(
            NETWORK,
            1,
            INSTANCE,
            previous.m.endHeight + 1,
            previous.m.endHeight + 1,
            previous.m.lastBlockId,
            keccak256(abi.encode(previous.m.lastBlockId)),
            keccak256(abi.encode("replay", previous.m.endHeight)),
            32,
            previous.m.blobHashesRoot
        );
        r.v.batch = commit(one(batchId(r.m)));
        r.v.replay = r.m.replayCommitment;
        vm.blobhashes(r.hashes);
        vm.prank(publisher);
        registry.publishDA(r.m, 0, new bytes32[](0));
    }

    function testMultiBatchRange() public {
        registry.setProver(address(this), true);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("registered(bytes32)", PROFILE),
            abi.encode(true)
        );
        Range[] memory rs = new Range[](3);
        rs[0] = rangeFixture();
        rs[1] = nextBatch(rs[0]);
        rs[2] = nextBatch(rs[1]);

        // The public values commit to the Batches in order and end at the last Batch.
        SettlementPublicValues memory v = rs[0].v;
        bytes32 first = batchId(rs[0].m);
        bytes32[] memory ids = new bytes32[](3);
        (ids[0], ids[1], ids[2]) = (first, batchId(rs[1].m), batchId(rs[2].m));
        v.batch = commit(ids);
        v.replay = chainDigest(REPLAYS_TAG, chainDigest(REPLAYS_TAG, rs[0].v.replay, rs[1].v.replay), rs[2].v.replay);
        v.post.consensusHeight = 3;
        v.post.consensusBlockID = rs[2].m.lastBlockId;
        // The claim names the Batches; the contract commits to them in the order given.
        SettlementClaim memory all = SettlementClaim(ids, v.replay, v.historyCheckpointID, v.post);
        assertEq(registry.proofPublicValues(all), committed(v));
        // A proof of the first Batch's commitment does not settle all three, nor the reverse.
        SettlementPublicValues memory firstOnly = abi.decode(abi.encode(v), (SettlementPublicValues));
        firstOnly.batch = commit(one(first));
        SettlementClaim memory single =
            SettlementClaim(one(first), firstOnly.replay, firstOnly.historyCheckpointID, firstOnly.post);
        pin(firstOnly, hex"aa");
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(all, hex"aa");
        pin(v, hex"bb");
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(single, hex"bb");
        // Nor do the same Batches in another order, or no Batch at all.
        bytes32[] memory swapped = new bytes32[](3);
        (swapped[0], swapped[1], swapped[2]) = (ids[1], ids[0], ids[2]);
        SettlementClaim memory other = SettlementClaim(swapped, v.replay, v.historyCheckpointID, v.post);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(other, hex"bb");
        // The commitment binds the number of the IDs and each of them, so no value stands in the list for the
        // Batches it commits to: neither the commitment to the first two Batches in their place nor the whole
        // commitment as one ID commits to the same value. This does not depend on what is registered.
        bytes32[] memory collapsed = new bytes32[](2);
        bytes32[] memory firstTwo = new bytes32[](2);
        (firstTwo[0], firstTwo[1]) = (ids[0], ids[1]);
        (collapsed[0], collapsed[1]) = (commit(firstTwo), ids[2]);
        assertTrue(commit(collapsed) != v.batch);
        assertTrue(commit(one(v.batch)) != v.batch);
        for (uint256 i; i < 2; ++i) {
            other.batches = i == 0 ? collapsed : one(v.batch);
            // Registered or not, the list has other public values, which the proof does not cover.
            for (uint256 k; k < other.batches.length; ++k) {
                vm.store(
                    address(registry),
                    keccak256(abi.encode(other.batches[k], registry.PUBLISHED_BITMAP_SLOT())),
                    bytes32(uint256(1))
                );
            }
            assertTrue(keccak256(registry.proofPublicValues(other)) != keccak256(committed(v)));
            vm.expectRevert(L1Settlement.InvalidRange.selector);
            registry.acceptRange(other, hex"bb");
        }
        other.batches = new bytes32[](0);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(other, hex"bb");
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.proofPublicValues(other);
        assertEq(registry.latestAcceptedHeight(), 0);
        // The transaction grows by one word for each further Batch.
        assertEq(
            abi.encodeCall(L1Settlement.acceptRange, (all, hex"bb")).length,
            abi.encodeCall(L1Settlement.acceptRange, (single, hex"bb")).length + 2 * 32
        );

        AcceptedRecord memory record = AcceptedRecord(v.batch, PROFILE, v.post);
        vm.expectEmit(address(registry));
        emit L1Settlement.RangeAccepted(1, 3, acceptedID(NETWORK, INSTANCE, record), v.batch, ids, v.parent, v.post);
        registry.acceptRange(all, hex"bb");
        assertEq(registry.latestAcceptedHeight(), 3);
        assertEq(abi.encode(registry.currentAnchor()), abi.encode(v.post));
        (AcceptedRecord memory stored, bytes32 id) = registry.readAcceptedRecord(3);
        assertEq(stored.batchID, v.batch);
        assertEq(id, acceptedID(NETWORK, INSTANCE, record));
        // Interior heights have no Accepted record.
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.readAcceptedRecord(1);

        // A single Batch is committed as a list of one: the record carries the commitment, not the Batch's ID.
        Range memory next = rangeFixture();
        pin(next.v, hex"aa");
        registry.acceptRange(claim(next), hex"aa");
        (stored,) = registry.readAcceptedRecord(4);
        assertEq(stored.batchID, commit(one(batchId(next.m))));
        assertTrue(stored.batchID != batchId(next.m));
    }

    /// @dev The proof reads `publishedBitmap[id]` at `keccak256(abi.encode(id, PUBLISHED_BITMAP_SLOT))`.
    /// @dev A claim of `count` registered Batches that advances the consensus height by `heights`.
    function boundedClaim(uint256 count, uint64 heights) private returns (SettlementClaim memory c) {
        c.batches = new bytes32[](count);
        for (uint256 i; i < count; ++i) {
            c.batches[i] = keccak256(abi.encode("bounded batch", i));
            // Registered, as `publishDA` leaves a Batch: a nonzero bitmap.
            vm.store(
                address(registry),
                keccak256(abi.encode(c.batches[i], registry.PUBLISHED_BITMAP_SLOT())),
                bytes32(uint256(1))
            );
        }
        c.replay = INSTANCE;
        c.historyCheckpointID = PROFILE;
        c.post = registry.currentAnchor();
        c.post.consensusHeight += heights;
        c.post.consensusBlockID = keccak256("bounded head");
    }

    /// @dev One settlement names at most `MAX_SETTLED_BATCHES` Batches and advances at most `MAX_SETTLED_HEIGHTS`
    ///      consensus heights, which is what a node recovers as one range. A valid proof of more is rejected.
    function testSettlementIsBoundedInBatchesAndHeights() public {
        registry.setProver(address(this), true);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("registered(bytes32)", PROFILE),
            abi.encode(true)
        );
        DevelopmentProofFixtures verifier = DevelopmentProofFixtures(registry.rangeVerifier());
        uint256 maxBatches = registry.MAX_SETTLED_BATCHES();
        uint64 maxHeights = registry.MAX_SETTLED_HEIGHTS();
        assertEq(maxBatches, 64);
        assertEq(maxHeights, 1024);

        // One Batch too many: no public values, and nothing settles.
        SettlementClaim memory c = boundedClaim(maxBatches + 1, 1);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.proofPublicValues(c);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(c, hex"aa");

        // One height too many, with the proof the verifier accepts.
        c = boundedClaim(maxBatches, maxHeights + 1);
        verifier.pin(registry.proofPublicValues(c), hex"aa");
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(c, hex"aa");
        assertEq(registry.latestAcceptedHeight(), 0);

        // The most of both settles.
        c = boundedClaim(maxBatches, maxHeights);
        verifier.pin(registry.proofPublicValues(c), hex"bb");
        registry.acceptRange(c, hex"bb");
        assertEq(registry.latestAcceptedHeight(), maxHeights);
    }

    function testPublicationStorageIsWhatTheProofReads() public {
        Range memory r = rangeFixture();
        bytes32 slot = keccak256(abi.encode(batchId(r.m), registry.PUBLISHED_BITMAP_SLOT()));
        assertEq(vm.load(address(registry), slot), bytes32(uint256(1)));
        assertEq(registry.publishedBitmap(batchId(r.m)), 1);
    }

    /// @dev A production settlement asks the verifier it is initialized with for its key hash. A contract that
    ///      gives none is no Ziren verifier, and the configuration is rejected as such.
    function testProductionInitializeRejectsVerifierWithoutKeyHash() public {
        L1Settlement implementation = new L1Settlement(registry.historyRegistry(), 0, 0, 0, bytes32(uint256(1)));
        L1Settlement.SourceProfileRange[] memory profiles = new L1Settlement.SourceProfileRange[](1);
        profiles[0] = L1Settlement.SourceProfileRange(1, PROFILE);
        L1Settlement.GenesisAnchor memory g = L1Settlement.GenesisAnchor(NETWORK, PROFILE, INSTANCE, PROFILE);
        ProofConfig memory config = proofConfig();
        config.verifier = address(registry.historyRegistry());
        vm.expectRevert(L1Settlement.InvalidProofConfig.selector);
        new TransparentUpgradeableProxy(
            address(implementation),
            address(this),
            abi.encodeCall(L1Settlement.initialize, (address(this), NETWORK, INSTANCE, PROFILE, profiles, g, config))
        );
    }

    function testInitializeRejectsIncompleteProofConfig() public {
        L1Settlement implementation = new L1Settlement(registry.historyRegistry(), 0, 0, 0, 0);
        L1Settlement.SourceProfileRange[] memory profiles = new L1Settlement.SourceProfileRange[](1);
        profiles[0] = L1Settlement.SourceProfileRange(1, PROFILE);
        L1Settlement.GenesisAnchor memory g = L1Settlement.GenesisAnchor(NETWORK, PROFILE, INSTANCE, PROFILE);
        ProofConfig memory config = proofConfig();
        config.signatureVkeyCommitment = 0;
        vm.expectRevert(L1Settlement.InvalidProofConfig.selector);
        new TransparentUpgradeableProxy(
            address(implementation),
            address(this),
            abi.encodeCall(L1Settlement.initialize, (address(this), NETWORK, INSTANCE, PROFILE, profiles, g, config))
        );
    }

    function testChainDigestVector() public pure {
        (bytes32 a, bytes32 b) = (keccak256("a"), keccak256("b"));
        // Also pinned in crates/da-blob/src/settlement.rs.
        assertEq(chainDigest(REPLAYS_TAG, a, b), 0x56ffcc711787e70fa38f1f9209aeda3b140a085b24ffecfd7fc8e4ab1adabc41);
    }

    /// @dev `batchCommitment` as the contract computes it, from calldata.
    function commitment(bytes32[] calldata ids) external pure returns (bytes32) {
        return batchCommitment(ids);
    }

    /// @dev Also pinned in crates/da-blob/src/settlement.rs and internal/l1sync/evidence_test.go.
    function testBatchCommitmentVector() public view {
        bytes32[] memory ids = new bytes32[](3);
        (ids[0], ids[1], ids[2]) = (keccak256("a"), keccak256("b"), keccak256("c"));
        bytes32 three = 0x4aac8551ee2bd83f6ca4265387cbfb3f604f15d817ecd26c62bb081492d08460;
        assertEq(this.commitment(ids), three);
        assertEq(commit(ids), three);
        assertEq(three, keccak256(abi.encode(BATCHES_TAG, uint256(3), ids[0], ids[1], ids[2])));
        bytes32[] memory two = new bytes32[](2);
        (two[0], two[1]) = (ids[0], ids[1]);
        bytes32 pair = 0x6cc7b7ece8b5d04cf287c35347a02dffb475abdcd1aea7e4a32ec2e38eef6dc8;
        assertEq(this.commitment(two), pair);
        bytes32 single = 0x5469d76be6d9a0e13088bf492ce06ccb1e5a996df35b4309ceaee9e16f0f23a2;
        assertEq(this.commitment(one(ids[0])), single);
        // The commitment to one Batch is not its ID, and no commitment stands in a list for the Batches it
        // commits to.
        assertTrue(single != ids[0]);
        (two[0], two[1]) = (pair, ids[2]);
        assertTrue(this.commitment(two) != three);
        assertTrue(this.commitment(one(three)) != three);
        (two[0], two[1]) = (ids[1], ids[0]);
        assertTrue(this.commitment(two) != pair);
    }
}

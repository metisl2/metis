// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;
import {Test} from "forge-std/Test.sol";
import {Vm} from "forge-std/Vm.sol";
import {ProxyAdmin} from "@openzeppelin/contracts/proxy/transparent/ProxyAdmin.sol";
import {
    TransparentUpgradeableProxy,
    ITransparentUpgradeableProxy
} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {L1Settlement} from "../contracts/l1/L1Settlement.sol";
import {BatchManifest, batchId} from "../contracts/l1/BatchManifest.sol";

import {blobRoot, BLOB_LEAF, InvalidBlobRangeProof} from "../contracts/l1/BlobCoverage.sol";
import {HistoryRegistry} from "../contracts/l1/HistoryRegistry.sol";
import {MockProofVerifier} from "../contracts/dev/l1/MockProofVerifier.sol";
import {
    SettlementPublicValues,
    StateAnchor,
    AcceptedRecord,
    OpeningPosition
} from "../contracts/l1/SettlementRange.sol";
import {DevelopmentProofFixtures} from "../contracts/dev/l1/DevelopmentProofFixtures.sol";
import {InvalidOpening, openingHashes, verifyOpenings, acceptedID} from "../contracts/l1/SettlementRange.sol";
import {L1AcceptedFinalityVerifier} from "../contracts/l1/L1AcceptedFinalityVerifier.sol";

/// @dev Wrapper for checking the immediate publisher and actual blob transaction context.
contract PublicationForwarder {
    /// @dev Forward initial one-blob publication through the wrapper.
    function forward(L1Settlement registry, BatchManifest calldata manifest) external returns (bytes32) {
        return registry.publishDA(manifest, 0, new bytes32[](0));
    }

    function accept(
        L1Settlement registry,
        BatchManifest calldata manifest,
        bytes calldata openings,
        bytes32 checkpoint,
        StateAnchor calldata post,
        bytes calldata proof
    ) external {
        registry.acceptRange(manifest, openings, checkpoint, post, proof);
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

    function deploySettlement(bytes32 outboxDomain, bytes32 successor, uint64 activationE) private {
        L1Settlement.SourceProfileRange[] memory profiles = new L1Settlement.SourceProfileRange[](1);
        profiles[0] = L1Settlement.SourceProfileRange(1, PROFILE);
        registry = L1Settlement(
            address(
                new TransparentUpgradeableProxy(
                    address(
                        new L1Settlement(
                            new HistoryRegistry(NETWORK, INSTANCE, PROFILE, type(uint64).max, 32),
                            new DevelopmentProofFixtures(),
                            outboxDomain,
                            successor,
                            activationE,
                            0
                        )
                    ),
                    UPGRADE_OWNER,
                    abi.encodeCall(
                        L1Settlement.initialize,
                        (
                            address(this),
                            NETWORK,
                            INSTANCE,
                            PROFILE,
                            profiles,
                            L1Settlement.GenesisAnchor(NETWORK, PROFILE, INSTANCE, PROFILE)
                        )
                    )
                )
            )
        );
        registry.setDAPublisher(publisher, true);
    }

    function testMaximumCanonicalDevelopmentCalldata() public pure {
        // 16 MiB at 31 payload bytes per field element.
        uint32 blobs = 133;
        BatchManifest memory manifest;
        bytes memory openings = new bytes(uint256(blobs) * 160);
        StateAnchor memory post;
        bytes memory callData =
            abi.encodeCall(L1Settlement.acceptRange, (manifest, openings, bytes32(0), post, new bytes(32)));
        assertEq(callData.length, 22116);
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
        DevelopmentProofFixtures(address(registry.rangeVerifier())).pin(abi.encode(r.v), hex"aa");

        // The first nonempty Accepted can allocate every field and the previously empty head.
        vm.record();
        registry.acceptRange(r.m, r.o, r.v.historyCheckpointID, r.v.post, hex"aa");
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
        DevelopmentProofFixtures fixture = DevelopmentProofFixtures(address(registry.rangeVerifier()));
        r.v.post.outbox.identity = NETWORK;
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.post.outbox.identity = domain;
        fixture.pin(abi.encode(r.v), hex"aa");
        registry.acceptRange(r.m, r.o, r.v.historyCheckpointID, r.v.post, hex"aa");
        (, bytes32 first) = registry.readAcceptedRecord(1);
        r = rangeFixture();
        r.v.post.outbox.count++;
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.post.outbox.count--;
        fixture.pin(abi.encode(r.v), hex"aa");
        registry.acceptRange(r.m, r.o, r.v.historyCheckpointID, r.v.post, hex"aa");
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
        DevelopmentProofFixtures fixture = DevelopmentProofFixtures(address(registry.rangeVerifier()));

        // H1/E1 opens the old outbox. Even a verifier-approved successor is premature.
        Range memory r = rangeFixture();
        r.v.post.executionHeight = 1;
        r.v.post.executionBlockHash = keccak256("E1");
        r.v.post.executionStateRoot = keccak256("state E1");
        r.v.post.outbox.present = true;
        r.v.post.outbox.identity = nextDomain;
        r.v.post.outbox.count = 3;
        r.v.post.outbox.root = oldRoot;
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.post.outbox.identity = oldDomain;
        fixture.pin(abi.encode(r.v), hex"aa");
        registry.acceptRange(r.m, r.o, r.v.historyCheckpointID, r.v.post, hex"aa");
        (, bytes32 historicalID) = registry.readAcceptedRecord(1);

        // H2/E1 inherits the primary despite H reaching the numeric boundary.
        r = rangeFixture();
        r.v.post.outbox.identity = nextDomain;
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.post.outbox.identity = oldDomain;
        fixture.pin(abi.encode(r.v), hex"aa");
        registry.acceptRange(r.m, r.o, r.v.historyCheckpointID, r.v.post, hex"aa");

        // H3/E2 may reset the count only while binding the approved new identity.
        r = rangeFixture();
        r.v.post.executionHeight = 2;
        r.v.post.executionBlockHash = keccak256("E2");
        r.v.post.executionStateRoot = keccak256("state E2");
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.post.outbox.identity = nextDomain;
        r.v.post.outbox.count = 0;
        r.v.post.outbox.root = newRoot;
        fixture.pin(abi.encode(r.v), hex"aa");
        registry.acceptRange(r.m, r.o, r.v.historyCheckpointID, r.v.post, hex"aa");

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
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
    }

    function testBothEntrypointsEnforceManifestEncodedExtent() public {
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
            reject(r, L1Settlement.InvalidManifest.selector);
        }
        r.m.encodedLength = 1;
        r.v.batch = batchId(r.m);
        vm.prank(publisher);
        registry.publishDA(r.m, 0, new bytes32[](0));
        DevelopmentProofFixtures(address(registry.rangeVerifier())).pin(abi.encode(r.v), hex"aa");
        registry.acceptRange(r.m, r.o, r.v.historyCheckpointID, r.v.post, hex"aa");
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

    function openingFromVector(string memory json, string memory path) private pure returns (bytes memory) {
        bytes memory commitment = vm.parseJsonBytes(json, string.concat(path, ".Commitment"));
        bytes memory proof = vm.parseJsonBytes(json, string.concat(path, ".Proof"));
        assertEq(commitment.length, 48);
        assertEq(proof.length, 48);
        return abi.encodePacked(
            vm.parseJsonBytes32(json, string.concat(path, ".Z")),
            vm.parseJsonBytes32(json, string.concat(path, ".Y")),
            commitment,
            proof
        );
    }

    function checkOpenings(bytes calldata openings) external view returns (bytes32, bytes32[] memory hashes) {
        hashes = openingHashes(openings, openings.length / 160);
        return (verifyOpenings(hashes, openings), hashes);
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
        bytes memory openings = openingFromVector(json, ".opening");
        assertEq(batchId(manifest), v.batch);
        assertEq(v.batch, vm.parseJsonBytes32(json, ".batchID"));
        (bytes32 digest, bytes32[] memory hashes) = this.checkOpenings(openings);
        assertEq(openings, vm.parseJsonBytes(json, ".packedOpenings"));
        assertEq(abi.encodePacked(hashes[0], openings), vm.parseJsonBytes(json, ".pointEvaluationInput"));
        assertEq(blobRoot(hashes), manifest.blobHashesRoot);
        assertEq(digest, v.openings);
        assertEq(v.openings, vm.parseJsonBytes32(json, ".openingDigest"));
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
        registry = L1Settlement(
            address(
                new TransparentUpgradeableProxy(
                    address(new L1Settlement(history, fixture, 0, 0, 0, 0)),
                    UPGRADE_OWNER,
                    abi.encodeCall(
                        L1Settlement.initialize, (address(this), v.network, v.instance, v.profile, schedule, genesis)
                    )
                )
            )
        );
        registry.setDAPublisher(publisher, true);
        registry.setProver(address(this), true);
        vm.blobhashes(hashes);
        vm.prank(publisher);
        registry.publishDA(manifest, 0, new bytes32[](0));
        vm.mockCall(address(history), abi.encodeCall(history.registered, (v.historyCheckpointID)), abi.encode(true));
        // Pin the original wire bytes, then verify the new call reconstructs them exactly.
        fixture.pin(publicValues, hex"01");
        registry.acceptRange(manifest, openings, v.historyCheckpointID, v.post, hex"01");
        (, bytes32 actual) = registry.readAcceptedRecord(v.post.consensusHeight);
        assertEq(actual, expected);
    }

    function testRejectsMalformedKZGOpening() public {
        string memory json = vm.readFile("../spec/testvectors/da/accepted-range.json");
        bytes memory openings = openingFromVector(json, ".opening");
        openings[159] ^= 0x01;
        vm.expectRevert(InvalidOpening.selector);
        this.checkOpenings(openings);
        openings = openingFromVector(json, ".opening");
        for (uint256 i; i < 32; ++i) openings[i] = 0xff;
        vm.expectRevert(InvalidOpening.selector);
        this.checkOpenings(openings);
        openings = openingFromVector(json, ".opening");
        for (uint256 i = 64; i < 112; ++i) openings[i] = 0;
        vm.expectRevert(InvalidOpening.selector);
        this.checkOpenings(openings);
    }

    /// @dev Inputs for a development settlement range and its proof.
    struct Range {
        BatchManifest m;
        bytes o;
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
            r.o = openingFromVector(json, string.concat(prefix, ".Opening"));
            r.v.network = r.m.networkInstanceId;
            r.v.instance = INSTANCE;
            r.v.profile = PROFILE;
            r.v.batch = batchId(r.m);
            r.v.replay = r.m.replayCommitment;
            (r.v.openings, r.hashes) = this.checkOpenings(r.o);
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
        registry = L1Settlement(
            address(
                new TransparentUpgradeableProxy(
                    address(new L1Settlement(history, fixture, 0, 0, 0, 0)),
                    address(this),
                    abi.encodeCall(
                        L1Settlement.initialize,
                        (address(this), ranges[0].m.networkInstanceId, INSTANCE, PROFILE, schedule, g)
                    )
                )
            )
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
            fixture.pin(abi.encode(r.v), hex"01");
        }
        Range memory later = ranges[2];
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(later.m, later.o, later.v.historyCheckpointID, later.v.post, hex"01");
        for (uint256 i; i < ranges.length; ++i) {
            Range memory r = ranges[i];
            registry.acceptRange(r.m, r.o, r.v.historyCheckpointID, r.v.post, hex"01");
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
        r.o = abi.encodePacked(bytes32(uint256(7)), bytes32(0), infinity, infinity);
        OpeningPosition[] memory positions = new OpeningPosition[](1);
        positions[0] = OpeningPosition(0, hashes[0], bytes32(uint256(7)), 0);
        r.v.network = NETWORK;
        r.v.instance = INSTANCE;
        r.v.profile = PROFILE;
        r.v.batch = batchId(r.m);
        r.v.replay = INSTANCE;
        r.v.openings = keccak256(abi.encode(keccak256("METIS_OPENINGS_V1"), positions));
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
        registry.acceptRange(r.m, r.o, r.v.historyCheckpointID, r.v.post, hex"aa");
        assertEq(registry.latestAcceptedHeight(), beforeH);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.readAcceptedRecord(r.m.endHeight);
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
        r.v.batch = batchId(r.m);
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
        r.v.batch = batchId(r.m);
        r.o = bytes.concat(r.o, r.o, r.o);
        (r.v.openings,) = this.checkOpenings(r.o);
        registry.setProver(address(this), true);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("registered(bytes32)", PROFILE),
            abi.encode(true)
        );
        DevelopmentProofFixtures(address(registry.rangeVerifier())).pin(abi.encode(r.v), hex"aa");

        bytes32[] memory pair = new bytes32[](2);
        pair[0] = hash;
        pair[1] = hash;
        vm.blobhashes(pair);
        bytes32[] memory proof = new bytes32[](1);
        proof[0] = keccak256(abi.encode(BLOB_LEAF, uint32(0), hash));
        vm.prank(publisher);
        registry.publishDA(r.m, 1, proof);
        assertEq(registry.publishedBitmap(r.v.batch), 6);
        reject(r, L1Settlement.InvalidRange.selector);
        proof[0] = keccak256(abi.encode(BLOB_LEAF, uint32(2), hash));
        vm.prank(publisher);
        registry.publishDA(r.m, 0, proof);
        assertEq(registry.publishedBitmap(r.v.batch), 7);
        bytes memory packed = r.o;
        r.o = new bytes(packed.length - 1);
        reject(r, InvalidOpening.selector);
        r.o = bytes.concat(packed, hex"00");
        reject(r, InvalidOpening.selector);
        r.o = packed;
        registry.acceptRange(r.m, r.o, r.v.historyCheckpointID, r.v.post, hex"aa");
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
        DevelopmentProofFixtures(address(registry.rangeVerifier())).pin(abi.encode(r.v), hex"aa");
        vm.recordLogs();
        forwarder.accept(registry, r.m, r.o, r.v.historyCheckpointID, r.v.post, hex"aa");
        Vm.Log[] memory logs = vm.getRecordedLogs();
        assertEq(logs.length, 1);
        assertEq(logs[0].emitter, address(registry));
        assertEq(logs[0].topics[2], r.v.batch);
        assertEq(logs[0].data, abi.encode(uint64(1), uint64(1), r.v.parent, r.v.post));
    }

    function testRejectsMalformedVerifierReturnsAtomically() public {
        Range memory r = rangeFixture();
        registry.setProver(address(this), true);
        HistoryRegistry history = registry.historyRegistry();
        vm.mockCall(address(history), abi.encodeCall(history.registered, (PROFILE)), abi.encode(true));
        address verifier = address(registry.rangeVerifier());
        bytes memory query = abi.encodeCall(registry.rangeVerifier().verify, (abi.encode(r.v), hex"aa"));
        bytes[4] memory invalid = [bytes(""), abi.encode(false), abi.encode(uint256(2)), abi.encode(true, true)];
        for (uint256 i; i < invalid.length; ++i) {
            vm.mockCall(verifier, query, invalid[i]);
            reject(r, L1Settlement.InvalidRange.selector);
        }
        vm.mockCallRevert(verifier, query, hex"abcd");
        reject(r, L1Settlement.InvalidRange.selector);
        vm.clearMockedCalls();
        vm.mockCall(address(history), abi.encodeCall(history.registered, (PROFILE)), abi.encode(true));
        vm.mockCall(verifier, query, abi.encode(true));
        registry.acceptRange(r.m, r.o, r.v.historyCheckpointID, r.v.post, hex"aa");
        assertEq(registry.latestAcceptedHeight(), 1);
    }

    function testProtectedUpgradePreservesAcceptedHistoryAndPendingProof() public {
        Range memory first = rangeFixture();
        registry.setProver(address(this), true);
        HistoryRegistry history = registry.historyRegistry();
        DevelopmentProofFixtures verifier = DevelopmentProofFixtures(address(registry.rangeVerifier()));
        vm.mockCall(address(history), abi.encodeCall(history.registered, (PROFILE)), abi.encode(true));
        verifier.pin(abi.encode(first.v), hex"aa");
        registry.acceptRange(first.m, first.o, first.v.historyCheckpointID, first.v.post, hex"aa");
        (AcceptedRecord memory original, bytes32 id) = registry.readAcceptedRecord(1);
        MockProofVerifier finalityVerifier =
            new MockProofVerifier(abi.encode(NETWORK, address(registry), INSTANCE, PROFILE, PROFILE, id), hex"bb");
        L1AcceptedFinalityVerifier cache = new L1AcceptedFinalityVerifier(registry, finalityVerifier);
        Range memory pending = rangeFixture();
        verifier.pin(abi.encode(pending.v), hex"aa");

        L1Settlement replacement = new L1Settlement(history, verifier, 0, 0, 0, 0);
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
        assertEq(registry.publishedBitmap(first.v.batch), 1);
        cache.authenticateAcceptedFinality(id, PROFILE, hex"bb");
        assertTrue(cache.isAcceptedFinalized(id));
        registry.acceptRange(pending.m, pending.o, pending.v.historyCheckpointID, pending.v.post, hex"aa");
        assertEq(registry.latestAcceptedHeight(), 2);
    }

    function testRangeAtomicityAndSpecificFinality() public {
        Range memory r = rangeFixture();
        reject(r, L1Settlement.Unauthorized.selector);
        registry.setProver(address(this), true);
        DevelopmentProofFixtures fixture = DevelopmentProofFixtures(address(registry.rangeVerifier()));
        // A registered batch and valid proof inputs still require an on-chain checkpoint.
        reject(r, L1Settlement.InvalidRange.selector);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("registered(bytes32)", PROFILE),
            abi.encode(true)
        );
        StateAnchor memory parent = registry.currentAnchor();
        r.v.parent.consensusStateRoot = 0;
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.parent = parent;
        r.v.network = INSTANCE;
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.network = NETWORK;
        r.v.instance = NETWORK;
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.instance = INSTANCE;
        r.v.profile = INSTANCE;
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.profile = PROFILE;
        r.o[64] = 0;
        reject(r, L1Settlement.InvalidRange.selector);
        r.o[64] = 0xc0;
        r.m.endHeight++;
        reject(r, L1Settlement.InvalidRange.selector);
        r.m.endHeight--;
        r.o[63] = 0x01;
        reject(r, InvalidOpening.selector);
        r.o[63] = 0;
        bytes32 digest = r.v.openings;
        r.v.openings = 0;
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.openings = digest;
        fixture.pin(abi.encode(r.v), hex"aa");
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(r.m, r.o, r.v.historyCheckpointID, r.v.post, hex"ab");
        assertEq(registry.latestAcceptedHeight(), 0);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.readAcceptedRecord(1);
        registry.acceptRange(r.m, r.o, r.v.historyCheckpointID, r.v.post, hex"aa");
        (, bytes32 first) = registry.readAcceptedRecord(1);
        registry.setProver(address(123), true);
        vm.prank(address(123));
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(r.m, r.o, r.v.historyCheckpointID, r.v.post, hex"aa");
        r = rangeFixture();
        DevelopmentProofFixtures(address(registry.rangeVerifier())).pin(abi.encode(r.v), hex"aa");
        registry.acceptRange(r.m, r.o, r.v.historyCheckpointID, r.v.post, hex"aa");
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
}

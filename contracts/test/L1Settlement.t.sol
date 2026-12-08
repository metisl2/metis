// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;
import {Test} from "forge-std/Test.sol";
import {Vm} from "forge-std/Vm.sol";
import {TransparentUpgradeableProxy} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {L1Settlement} from "../contracts/l1/L1Settlement.sol";
import {BatchManifest, batchId, publicationId} from "../contracts/l1/BatchManifest.sol";

import {HistoryRegistry} from "../contracts/l1/HistoryRegistry.sol";
import {MockProofVerifier} from "../contracts/dev/l1/MockProofVerifier.sol";
import {
    SettlementPublicValues,
    StateAnchor,
    Opening,
    AcceptedRecord,
    OpeningPosition
} from "../contracts/l1/SettlementRange.sol";
import {DevelopmentProofFixtures} from "../contracts/dev/l1/DevelopmentProofFixtures.sol";
import {InvalidOpening, openingHashes, verifyOpenings, acceptedID} from "../contracts/l1/SettlementRange.sol";
import {L1AcceptedFinalityVerifier} from "../contracts/l1/L1AcceptedFinalityVerifier.sol";

/// @dev Wrapper for checking the immediate publisher and actual blob transaction context.
contract PublicationForwarder {
    /// @dev Forward initial one-blob publication through the wrapper.
    function forward(L1Settlement registry, bytes32 id, bytes calldata manifest) external {
        registry.publishDA(id, 0, 1, manifest);
    }

    function accept(
        L1Settlement registry,
        BatchManifest calldata manifest,
        uint32[] calldata lengths,
        Opening[] calldata openings,
        SettlementPublicValues calldata values,
        bytes calldata proof
    ) external {
        registry.acceptRange(manifest, lengths, openings, values, proof);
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
                            activationE
                        )
                    ),
                    address(this),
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
        uint32[] memory lengths = new uint32[](blobs);
        Opening[] memory openings = new Opening[](blobs);
        for (uint32 i; i < blobs; ++i) {
            lengths[i] = 1;
            openings[i] = Opening(0, 0, new bytes(48), new bytes(48));
        }
        SettlementPublicValues memory values;
        bytes memory callData =
            abi.encodeCall(L1Settlement.acceptRange, (manifest, lengths, openings, values, new bytes(32)));
        assertEq(callData.length, 52516);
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
        registry.acceptRange(r.m, r.lengths, r.o, r.v, hex"aa");
        (, bytes32[] memory writes) = vm.accesses(address(registry));
        bytes32 base = keccak256(abi.encode(uint64(1), uint256(13)));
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
        registry.acceptRange(r.m, r.lengths, r.o, r.v, hex"aa");
        (, bytes32 first) = registry.readAcceptedRecord(1);
        r = rangeFixture();
        r.v.post.outbox.count++;
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.post.outbox.count--;
        fixture.pin(abi.encode(r.v), hex"aa");
        registry.acceptRange(r.m, r.lengths, r.o, r.v, hex"aa");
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
        registry.acceptRange(r.m, r.lengths, r.o, r.v, hex"aa");
        (, bytes32 historicalID) = registry.readAcceptedRecord(1);

        // H2/E1 inherits the primary despite H reaching the numeric boundary.
        r = rangeFixture();
        r.v.post.outbox.identity = nextDomain;
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.post.outbox.identity = oldDomain;
        fixture.pin(abi.encode(r.v), hex"aa");
        registry.acceptRange(r.m, r.lengths, r.o, r.v, hex"aa");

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
        registry.acceptRange(r.m, r.lengths, r.o, r.v, hex"aa");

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

    function testWrapperAuthorizationAndActualCarrierIdentity() public {
        bytes32[] memory expected = new bytes32[](1);
        expected[0] = bytes32(uint256(1) << 248);
        BatchManifest memory m =
            BatchManifest(NETWORK, 1, 1, INSTANCE, 1, 1, 0, 0, 0, 42, keccak256(abi.encode(expected)));
        bytes32 id = batchId(m);
        bytes32[] memory actual = new bytes32[](1);
        actual[0] = bytes32(uint256(expected[0]) + 1);
        vm.blobhashes(actual);

        PublicationForwarder forwarder = new PublicationForwarder();
        vm.prank(publisher);
        vm.expectRevert(L1Settlement.Unauthorized.selector);
        forwarder.forward(registry, id, abi.encode(m));
        assertEq(registry.batchBlobCount(id), 0);

        registry.setDAPublisher(address(forwarder), true);
        forwarder.forward(registry, id, abi.encode(m));
        bytes32 domain = keccak256("METIS_PUBLICATION_V1");
        assertTrue(registry.publications(keccak256(abi.encode(domain, INSTANCE, id, uint32(0), actual))));
        assertFalse(registry.publications(keccak256(abi.encode(domain, INSTANCE, id, uint32(0), expected))));
    }

    function testOutOfOrderAndRevocation() public {
        bytes32[] memory hashes = new bytes32[](2);
        hashes[0] = bytes32(uint256(1) << 248);
        hashes[1] = bytes32(uint256(hashes[0]) + 1);
        BatchManifest memory m =
            BatchManifest(NETWORK, 1, 1, INSTANCE, 1, 2, 0, 0, 0, TWO_BLOB_MIN_BYTES, keccak256(abi.encode(hashes)));
        bytes32 id = batchId(m);
        bytes memory manifest = abi.encode(m);
        assertEq(manifest.length, 352);
        bytes32[] memory part = new bytes32[](1);
        part[0] = hashes[1];
        vm.blobhashes(part);
        vm.startPrank(publisher);
        vm.expectRevert(L1Settlement.InvalidManifest.selector);
        registry.publishDA(id, 1, 1, bytes.concat(manifest, hex"00"));
        vm.expectRevert(L1Settlement.InvalidManifest.selector);
        registry.publishDA(id, 1, 1, new bytes(manifest.length - 1));
        vm.expectRevert(L1Settlement.InvalidManifest.selector);
        registry.publishDA(id ^ bytes32(uint256(1)), 1, 1, manifest);
        vm.expectRevert(L1Settlement.InvalidManifest.selector);
        registry.publishDA(id, 1, 1, "");
        // Codec version, replay mode, both heights and encoded length are narrow integers.
        uint256[5] memory narrowWords = [uint256(1), 2, 4, 5, 9];
        for (uint256 i; i < narrowWords.length; ++i) {
            uint256 start = narrowWords[i] * 32;
            manifest[start] = 0x01;
            vm.expectRevert();
            registry.publishDA(id, 1, 1, manifest);
            manifest[start] = 0x00;
        }
        vm.expectRevert(L1Settlement.InvalidPublication.selector);
        registry.publishDA(id, 0, 2, manifest);
        assertEq(registry.batchBlobCount(id), 0);
        registry.publishDA(id, 1, 1, manifest);
        vm.expectRevert(L1Settlement.InvalidManifest.selector);
        registry.publishDA(id, 1, 1, bytes.concat(manifest, hex"00"));
        registry.publishDA(id, 1, 1, "");
        bytes32 publication = keccak256(abi.encode(keccak256("METIS_PUBLICATION_V1"), INSTANCE, id, uint32(1), part));
        assertTrue(registry.publications(publication));
        vm.stopPrank();
        registry.setDAPublisher(publisher, false);
        vm.prank(publisher);
        vm.expectRevert(L1Settlement.Unauthorized.selector);
        registry.publishDA(id, 0, 1, "");
        assertTrue(registry.publications(publication));
    }

    /// @dev Verify supplied blob openings through the settlement helper.
    function checkOpenings(Opening[] calldata openings) external view returns (bytes32, bytes32[] memory hashes) {
        hashes = openingHashes(openings);
        return (verifyOpenings(hashes, openings), hashes);
    }

    function testPublishedFuluRangeVector() public view {
        string memory json = vm.readFile("../spec/testvectors/da/accepted-range.json");
        BatchManifest memory manifest = abi.decode(vm.parseJsonBytes(json, ".manifest"), (BatchManifest));
        SettlementPublicValues memory v = abi.decode(vm.parseJsonBytes(json, ".publicValues"), (SettlementPublicValues));
        Opening[] memory openings = new Opening[](1);
        openings[0] = Opening(
            vm.parseJsonBytes32(json, ".opening.Z"),
            vm.parseJsonBytes32(json, ".opening.Y"),
            vm.parseJsonBytes(json, ".opening.Commitment"),
            vm.parseJsonBytes(json, ".opening.Proof")
        );
        assertEq(batchId(manifest), v.batch);
        assertEq(v.batch, vm.parseJsonBytes32(json, ".batchID"));
        (bytes32 digest, bytes32[] memory hashes) = this.checkOpenings(openings);
        assertEq(keccak256(abi.encode(hashes)), manifest.blobHashesCommitment);
        assertEq(digest, v.openings);
        assertEq(v.openings, vm.parseJsonBytes32(json, ".openingDigest"));
        assertEq(
            acceptedID(v.network, v.instance, AcceptedRecord(v.batch, v.profile, v.post)),
            vm.parseJsonBytes32(json, ".acceptedID")
        );
    }

    /// @dev Inputs for a development settlement range and its proof.
    struct Range {
        BatchManifest m;
        Opening[] o;
        bytes32[] hashes;
        uint32[] lengths;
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
            r.o = new Opening[](1);
            r.o[0] = Opening(
                vm.parseJsonBytes32(json, string.concat(prefix, ".Opening.Z")),
                vm.parseJsonBytes32(json, string.concat(prefix, ".Opening.Y")),
                vm.parseJsonBytes(json, string.concat(prefix, ".Opening.Commitment")),
                vm.parseJsonBytes(json, string.concat(prefix, ".Opening.Proof"))
            );
            r.lengths = new uint32[](1);
            r.lengths[0] = 1;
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
                    address(new L1Settlement(history, fixture, 0, 0, 0)),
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
                registry.publishDA(batchId(r.m), 0, 1, abi.encode(r.m));
                r.m.endHeight = 1;
            }
            registry.publishDA(r.v.batch, 0, 1, abi.encode(r.m));
            r.v.parent = i == 0 ? registry.currentAnchor() : ranges[i - 1].v.post;
            fixture.pin(abi.encode(r.v), hex"01");
        }
        Range memory later = ranges[2];
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(later.m, later.lengths, later.o, later.v, hex"01");
        for (uint256 i; i < ranges.length; ++i) {
            Range memory r = ranges[i];
            registry.acceptRange(r.m, r.lengths, r.o, r.v, hex"01");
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
            1,
            INSTANCE,
            parent.consensusHeight + 1,
            parent.consensusHeight + 1,
            parent.consensusBlockID,
            keccak256(abi.encode(parent)),
            INSTANCE,
            32,
            keccak256(abi.encode(hashes))
        );
        r.hashes = hashes;
        r.o = new Opening[](1);
        r.o[0] = Opening(bytes32(uint256(7)), 0, infinity, infinity);
        r.lengths = new uint32[](1);
        r.lengths[0] = 1;
        OpeningPosition[] memory positions = new OpeningPosition[](1);
        positions[0] = OpeningPosition(0, hashes[0], r.o[0].z, 0);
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
        registry.publishDA(r.v.batch, 0, 1, abi.encode(r.m));
    }

    function reject(Range memory r, bytes4 reason) private {
        uint64 beforeH = registry.latestAcceptedHeight();
        vm.expectRevert(reason);
        registry.acceptRange(r.m, r.lengths, r.o, r.v, hex"aa");
        assertEq(registry.latestAcceptedHeight(), beforeH);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.readAcceptedRecord(r.m.endHeight);
    }

    function testRangeRejectsReorderedPublication() public {
        Range memory r = rangeFixture();
        Opening memory firstOpening = r.o[0];
        bytes memory secondCommitment = new bytes(48);
        r.o = new Opening[](2);
        r.o[0] = firstOpening;
        r.o[1] = Opening(0, 0, secondCommitment, new bytes(48));
        bytes32 first = r.hashes[0];
        bytes32 second = bytes32((uint256(sha256(secondCommitment)) & type(uint248).max) | (uint256(1) << 248));
        r.hashes = new bytes32[](2);
        r.hashes[0] = first;
        r.hashes[1] = second;
        r.m.blobHashesCommitment = keccak256(abi.encode(r.hashes));
        r.m.encodedLength = TWO_BLOB_MIN_BYTES;
        r.v.batch = batchId(r.m);
        bytes32[] memory reversed = new bytes32[](2);
        reversed[0] = second;
        reversed[1] = first;
        vm.blobhashes(reversed);
        vm.prank(publisher);
        registry.publishDA(r.v.batch, 0, 2, abi.encode(r.m));
        registry.setProver(address(this), true);
        r.lengths[0] = 2;
        reject(r, L1Settlement.InvalidPublication.selector);
    }

    function testPublicationPartitionUsesRegisteredOffsets() public {
        Range memory r = rangeFixture();
        bytes32 first = r.hashes[0];
        r.hashes = new bytes32[](2);
        r.hashes[0] = first;
        r.hashes[1] = first;
        r.m.blobHashesCommitment = keccak256(abi.encode(r.hashes));
        r.m.encodedLength = TWO_BLOB_MIN_BYTES;
        r.v.batch = batchId(r.m);
        vm.blobhashes(r.hashes);
        vm.prank(publisher);
        registry.publishDA(r.v.batch, 0, 2, abi.encode(r.m));
        Opening memory opening = r.o[0];
        r.o = new Opening[](2);
        r.o[0] = opening;
        r.o[1] = opening;
        (r.v.openings, r.hashes) = this.checkOpenings(r.o);
        registry.setProver(address(this), true);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("registered(bytes32)", PROFILE),
            abi.encode(true)
        );
        DevelopmentProofFixtures(address(registry.rangeVerifier())).pin(abi.encode(r.v), hex"aa");
        r.lengths = new uint32[](2);
        r.lengths[0] = 1;
        r.lengths[1] = 1;
        reject(r, L1Settlement.InvalidPublication.selector);
        r.lengths = new uint32[](1);
        r.lengths[0] = 2;
        registry.acceptRange(r.m, r.lengths, r.o, r.v, hex"aa");
        assertEq(registry.latestAcceptedHeight(), 1);
    }

    function testForwardedAcceptanceEmitsSelectedPublicationIDs() public {
        Range memory r = rangeFixture();
        PublicationForwarder forwarder = new PublicationForwarder();
        registry.setProver(address(forwarder), true);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("registered(bytes32)", PROFILE),
            abi.encode(true)
        );
        DevelopmentProofFixtures(address(registry.rangeVerifier())).pin(abi.encode(r.v), hex"aa");

        // A competing Blob at the same offset can register without supplying the accepted carrier.
        bytes32[] memory competing = new bytes32[](1);
        competing[0] = r.hashes[0] ^ bytes32(uint256(1));
        vm.blobhashes(competing);
        vm.prank(publisher);
        registry.publishDA(r.v.batch, 0, 1, "");

        vm.recordLogs();
        forwarder.accept(registry, r.m, r.lengths, r.o, r.v, hex"aa");
        Vm.Log[] memory logs = vm.getRecordedLogs();
        assertEq(logs.length, 1);
        assertEq(logs[0].emitter, address(registry));
        assertEq(logs[0].topics[2], r.v.batch);
        (,,,, bytes32[] memory ids) = abi.decode(logs[0].data, (uint64, uint64, StateAnchor, StateAnchor, bytes32[]));
        assertEq(ids.length, 1);
        assertEq(ids[0], publicationId(INSTANCE, r.v.batch, 0, r.hashes));
    }

    function testRangeAtomicityAndSpecificFinality() public {
        Range memory r = rangeFixture();
        reject(r, L1Settlement.Unauthorized.selector);
        registry.setProver(address(this), true);
        DevelopmentProofFixtures fixture = DevelopmentProofFixtures(address(registry.rangeVerifier()));
        fixture.pin(abi.encode(r.v), hex"aa");
        // Valid KZG and an approved output still require the exact on-chain checkpoint.
        reject(r, L1Settlement.InvalidRange.selector);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("registered(bytes32)", PROFILE),
            abi.encode(true)
        );
        r.v.parent.consensusStateRoot = 0;
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.parent = registry.currentAnchor();
        r.v.network = INSTANCE;
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.network = NETWORK;
        r.v.instance = NETWORK;
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.instance = INSTANCE;
        r.v.profile = INSTANCE;
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.profile = PROFILE;
        r.o[0].commitment[0] = 0x00;
        reject(r, L1Settlement.InvalidRange.selector);
        r.o[0].commitment[0] = 0xc0;
        r.m.endHeight++;
        reject(r, L1Settlement.InvalidRange.selector);
        r.m.endHeight--;
        r.lengths[0] = 0;
        reject(r, L1Settlement.InvalidPublication.selector);
        r.lengths[0] = 1;
        r.o[0].y = bytes32(uint256(1));
        reject(r, InvalidOpening.selector);
        r.o[0].y = 0;
        bytes32 digest = r.v.openings;
        r.v.openings = 0;
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.openings = digest;
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(r.m, r.lengths, r.o, r.v, hex"ab");
        assertEq(registry.latestAcceptedHeight(), 0);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.readAcceptedRecord(1);
        registry.acceptRange(r.m, r.lengths, r.o, r.v, hex"aa");
        (, bytes32 first) = registry.readAcceptedRecord(1);
        registry.setProver(address(123), true);
        vm.prank(address(123));
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(r.m, r.lengths, r.o, r.v, hex"aa");
        r = rangeFixture();
        DevelopmentProofFixtures(address(registry.rangeVerifier())).pin(abi.encode(r.v), hex"aa");
        registry.acceptRange(r.m, r.lengths, r.o, r.v, hex"aa");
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
        cache.authenticateAcceptedFinality(first, PROFILE, hex"bb");
        cache.authenticateAcceptedFinality(first, PROFILE, hex"bb");
        assertTrue(cache.isAcceptedFinalized(first));
    }
}

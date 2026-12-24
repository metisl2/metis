// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;
import {SettlementRangeFixture} from "./SettlementRangeFixture.sol";
import {Vm} from "forge-std/Vm.sol";
import {ProxyAdmin} from "@openzeppelin/contracts/proxy/transparent/ProxyAdmin.sol";
import {
    TransparentUpgradeableProxy,
    ITransparentUpgradeableProxy
} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {IProofVerifier} from "../contracts/l1/IProofVerifier.sol";
import {GroupVectors} from "./GroupVectors.sol";
import {L1Settlement} from "../contracts/l1/L1Settlement.sol";
import {
    BatchManifest,
    metadataCommitment,
    batchId,
    packCodecAndLength,
    packRange,
    unpackRange
} from "../contracts/l1/BatchManifest.sol";

import {
    packTotalAndGroupIndex,
    BLOB_NODE,
    BLOB_ROOT,
    blobRoot,
    BLOB_GROUP,
    InvalidBlobRangeProof
} from "../contracts/l1/BlobCoverage.sol";
import {productionProofConfigHash} from "../contracts/l1/SettlementConfig.sol";
import {HistoryRegistry} from "../contracts/l1/HistoryRegistry.sol";
import {SettlementPublicValues, StateAnchor, AcceptedRecord} from "../contracts/l1/SettlementRange.sol";
import {DevelopmentProofFixtures} from "../contracts/dev/l1/DevelopmentProofFixtures.sol";
import {
    SettlementClaim,
    batchCommitment,
    rangePublicationCommitment,
    acceptedID
} from "../contracts/l1/SettlementRange.sol";

/// @dev Wrapper for checking the immediate publisher and actual blob transaction context.
contract PublicationForwarder {
    /// @dev Forward initial one-blob publication through the wrapper.
    function forward(L1Settlement registry, BatchManifest calldata manifest) external returns (bytes32) {
        return registry.publishDA(manifest, 0, new bytes32[](0));
    }

    function both(L1Settlement registry, BatchManifest calldata manifest, bytes32 first, bytes32 second) external {
        bytes32[] memory proof = new bytes32[](1);
        proof[0] = second;
        registry.publishDA(manifest, 0, proof);
        proof[0] = first;
        registry.publishDA(manifest, 1, proof);
    }

    function accept(L1Settlement registry, bytes32 config, SettlementClaim calldata c, bytes calldata proof) external {
        registry.acceptRange(config, c, proof);
    }
}

abstract contract L1SettlementTestBase is SettlementRangeFixture {
    uint64 constant TWO_BLOB_MIN_BYTES = 130_049;

    function setUp() public {
        deploySettlement(0);
    }

    function rejectManifest(Range memory r) internal {
        vm.prank(publisher);
        vm.expectRevert(L1Settlement.InvalidManifest.selector);
        registry.publishDA(r.m, 0, new bytes32[](0));
        reject(r, L1Settlement.InvalidRange.selector);
        assertEq(registry.publishedBitmap(batchId(r.m)), 0);
    }

    function reject(Range memory r, bytes4 reason) internal {
        uint64 beforeH = registry.latestAcceptedHeight();
        vm.expectRevert(reason);
        registry.acceptRange(r.v.proofConfigHash, claim(r), hex"aa");
        assertEq(registry.latestAcceptedHeight(), beforeH);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        (, uint64 endHeight,,) = unpackRange(r.m.range);
        registry.readAcceptedRecord(endHeight);
    }
}

contract L1SettlementTestOutbox is L1SettlementTestBase {
    function testFirstActiveSettlementWritesOnlyAcceptedRecordHeadAndTime() public {
        bytes32 domain = keccak256("active outbox");
        deploySettlement(domain);
        registry.setProver(address(this), true);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("checkpointVersions(bytes32)", CONFIG_HASH),
            abi.encode(uint32(1))
        );
        Range memory r = rangeFixture();
        r.v.post.executionHeight = 1;
        r.v.post.executionBlockHash = keccak256("new execution");
        r.v.post.executionStateRoot = keccak256("new state");
        r.v.post.outbox.present = true;
        r.v.post.outbox.identity = domain;
        r.v.post.outbox.root = keccak256("epoch");
        r.v.post.outbox.count = 1;
        initialVerifier().pin(abi.encode(r.v), hex"aa");

        // The first nonempty Accepted can allocate every field and the previously empty head.
        vm.record();
        registry.acceptRange(r.v.proofConfigHash, claim(r), hex"aa");
        (, bytes32[] memory writes) = vm.accesses(address(registry));
        bytes32 base = keccak256(abi.encode(uint64(1), uint256(12)));
        uint256 seen;
        for (uint256 i; i < writes.length; ++i) {
            bytes32 slot = writes[i];
            uint256 index =
                slot == bytes32(uint256(4)) ? 12 : slot == bytes32(uint256(13)) ? 13 : uint256(slot) - uint256(base);
            assertLt(index, 14);
            assertTrue(vm.load(address(registry), slot) != 0);
            seen |= 1 << index;
        }
        assertEq(seen, (1 << 14) - 1);
        assertEq(registry.latestAcceptedExecutionTime(), 999);
    }

    function testNonemptyOutboxAndCLOnlyInheritance() public {
        bytes32 domain = keccak256("bridge domain");
        deploySettlement(domain);
        registry.setProver(address(this), true);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("checkpointVersions(bytes32)", CONFIG_HASH),
            abi.encode(uint32(1))
        );
        Range memory r = rangeFixture();
        r.v.post.executionHeight++;
        r.v.post.executionBlockHash = keccak256("execution block");
        r.v.post.executionStateRoot = keccak256("execution state");
        r.v.post.outbox.present = true;
        r.v.post.outbox.identity = domain;
        r.v.post.outbox.root = keccak256("epoch root");
        r.v.post.outbox.count = 1;
        DevelopmentProofFixtures fixture = initialVerifier();
        r.v.post.outbox.identity = NETWORK;
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.post.outbox.identity = domain;
        r.v.post.outbox.count = 0;
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.post.outbox.count = 1;
        fixture.pin(abi.encode(r.v), hex"aa");
        registry.acceptRange(r.v.proofConfigHash, claim(r), hex"aa");
        (, bytes32 first) = registry.readAcceptedRecord(1);
        r = rangeFixture();
        r.v.post.outbox.count++;
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.post.outbox.count--;
        fixture.pin(abi.encode(r.v), hex"aa");
        registry.acceptRange(r.v.proofConfigHash, claim(r), hex"aa");
        (AcceptedRecord memory inherited, bytes32 second) = registry.readAcceptedRecord(2);
        assertEq(inherited.postAnchor.outbox.root, keccak256("epoch root"));
        assertEq(inherited.postAnchor.outbox.count, 1);
        assertNotEq(first, second);
    }

    function testFixedOutboxPreservesCountAndHistoricalRecord() public {
        bytes32 oldDomain = keccak256("initial outbox");
        bytes32 nextDomain = keccak256("foreign outbox");
        bytes32 oldRoot = keccak256("old partially filled epoch");
        bytes32 newRoot = keccak256("next epoch");
        deploySettlement(oldDomain);
        registry.setProver(address(this), true);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("checkpointVersions(bytes32)", CONFIG_HASH),
            abi.encode(uint32(1))
        );
        DevelopmentProofFixtures fixture = initialVerifier();

        // H1/E1 opens the configured Outbox.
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
        registry.acceptRange(r.v.proofConfigHash, claim(r), hex"aa");
        (, bytes32 historicalID) = registry.readAcceptedRecord(1);

        // H2/E1 inherits the same checkpoint.
        r = rangeFixture();
        r.v.post.outbox.identity = nextDomain;
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.post.outbox.identity = oldDomain;
        fixture.pin(abi.encode(r.v), hex"aa");
        registry.acceptRange(r.v.proofConfigHash, claim(r), hex"aa");

        // H3/E2 cannot change identity or reset the global count across epochs.
        r = rangeFixture();
        r.v.post.executionHeight = 2;
        r.v.post.executionBlockHash = keccak256("E2");
        r.v.post.executionStateRoot = keccak256("state E2");
        r.v.post.outbox.identity = nextDomain;
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.post.outbox.identity = oldDomain;
        r.v.post.outbox.count = 0;
        r.v.post.outbox.root = newRoot;
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.post.outbox.count = 3;
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.post.outbox.count = 4;
        fixture.pin(abi.encode(r.v), hex"aa");
        registry.acceptRange(r.v.proofConfigHash, claim(r), hex"aa");

        (AcceptedRecord memory old, bytes32 oldID) = registry.readAcceptedRecord(1);
        assertEq(oldID, historicalID);
        assertEq(old.postAnchor.outbox.root, oldRoot);
        assertEq(old.postAnchor.outbox.count, 3);
        assertEq(old.postAnchor.outbox.identity, oldDomain);
        (AcceptedRecord memory next, bytes32 nextID) = registry.readAcceptedRecord(3);
        assertNotEq(oldID, nextID);
        assertEq(next.postAnchor.outbox.identity, oldDomain);
        assertEq(next.postAnchor.outbox.root, newRoot);
        assertEq(next.postAnchor.outbox.count, 4);
    }
}

contract L1SettlementTestPublication is GroupVectors, L1SettlementTestBase {
    function testMaximumProofPublication() public {
        string memory v = vm.readFile("../spec/testvectors/da/merkle-group.json");
        bytes32[] memory sample = vm.parseJsonBytes32Array(v, ".hashes");
        Range memory r = unpublishedRange();
        r.m.codecAndLength = packCodecAndLength(1, 193 * (TWO_BLOB_MIN_BYTES - 1));
        bytes32[] memory all = new bytes32[](193);
        for (uint256 i; i < 193; ++i) all[i] = sample[i];
        r.m.blobHashesRoot = blobRoot(all);
        bytes32 id = batchId(r.m);
        bytes32 metadata = metadataCommitment(r.m);
        bytes32[] memory part = new bytes32[](6);
        for (uint256 i; i < 6; ++i) part[i] = sample[i + 6];
        vm.blobhashes(part);
        vm.startPrank(publisher);
        bytes32[] memory proof = vectorProof(v, 193, 1);
        assertEq(proof.length, 6);
        assertEq(registry.publishDA(r.m, 1, proof), id);
        uint256 initial = 63 << 6;
        assertEq(registry.publishedBitmap(id), initial);
        for (uint256 i; i < 6; ++i) part[i] = sample[i];
        vm.blobhashes(part);
        proof = vectorProof(v, 193, 0);
        assertEq(proof.length, 6);
        uint64 span = packTotalAndGroupIndex(193, 0);
        bytes memory full = abi.encodeCall(L1Settlement.publishDA, (r.m, 0, proof));
        bytes memory compact = abi.encodeCall(L1Settlement.publishDACompact, (metadata, span, proof));
        assertEq(full.length, 548);
        assertEq(compact.length, 324);
        assertEq(full.length - compact.length, 224);

        vm.recordLogs();
        proof[5] ^= bytes32(uint256(1));
        vm.expectRevert(L1Settlement.InvalidPublication.selector);
        registry.publishDACompact(metadata, span, proof);
        assertEq(registry.publishedBitmap(id), initial);
        assertEq(vm.getRecordedLogs().length, 0);

        vm.recordLogs();
        (bool ok, bytes memory result) = address(registry).call(compact);
        assertTrue(ok);
        assertEq(abi.decode(result, (bytes32)), id);
        Vm.Log[] memory logs = vm.getRecordedLogs();
        assertEq(logs.length, 1);
        assertEq(logs[0].topics[0], keccak256("DAPublished(bytes32,uint32)"));
        assertEq(logs[0].topics[1], id);
        assertEq(logs[0].data, abi.encode(uint32(0)));
        assertEq(registry.publishedBitmap(id), initial | 63);
        (ok, result) = address(registry).call(full);
        assertTrue(ok);
        assertEq(abi.decode(result, (bytes32)), id);
        vm.stopPrank();
        assertEq(registry.publishedBitmap(id), initial | 63);
    }

    function testLastBlobCompletesFullBitmap() public {
        registry.setProver(address(this), true);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("checkpointVersions(bytes32)", CONFIG_HASH),
            abi.encode(uint32(1))
        );
        string memory v = vm.readFile("../spec/testvectors/da/merkle-group.json");
        bytes32[] memory sample = vm.parseJsonBytes32Array(v, ".hashes");
        Range memory r = unpublishedRange();
        r.hashes = new bytes32[](256);
        for (uint256 i; i < 256; ++i) r.hashes[i] = sample[i % 63];
        r.m.blobHashesRoot = blobRoot(r.hashes);
        r.m.codecAndLength = packCodecAndLength(1, 33_292_288);
        commitRange(r);
        initialVerifier().pin(abi.encode(r.v), hex"aa");

        // Seed the first 252 positions, then publish the last real slice via BLOBHASH.
        bytes32 id = batchId(r.m);
        vm.store(address(registry), keccak256(abi.encode(id, uint256(10))), bytes32(type(uint256).max >> 4));
        reject(r, L1Settlement.InvalidRange.selector);
        bytes32[] memory last = new bytes32[](4);
        for (uint256 i; i < 4; ++i) last[i] = r.hashes[252 + i];
        vm.blobhashes(last);
        bytes32[] memory proof = vectorProof(v, 256, 42);
        vm.prank(publisher);
        assertEq(registry.publishDACompact(metadataCommitment(r.m), packTotalAndGroupIndex(256, 42), proof), id);
        assertEq(registry.publishedBitmap(id), type(uint256).max);
        registry.acceptRange(r.v.proofConfigHash, claim(r), hex"aa");
        assertEq(registry.latestAcceptedHeight(), 1);
    }

    function testPublicationEnforcesManifestEncodingAndExtent() public {
        Range memory r = rangeFixture();
        registry.setProver(address(this), true);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("checkpointVersions(bytes32)", CONFIG_HASH),
            abi.encode(uint32(1))
        );
        r.m.codecAndLength = packCodecAndLength(1, 0);
        rejectManifest(r);
        r.m.codecAndLength = packCodecAndLength(1, 33_292_289);
        rejectManifest(r);
        r.m.codecAndLength = packCodecAndLength(0x80000001, 1);
        rejectManifest(r);
        r.m.codecAndLength = packCodecAndLength(1, 1);
        commitRange(r);
        initialVerifier().pin(abi.encode(r.v), hex"aa");

        bytes memory publication = abi.encodeCall(L1Settlement.publishDA, (r.m, 0, new bytes32[](0)));
        // Set the last padding byte of the Manifest's uint96 ABI word.
        publication[4 + 32 + 19] = 0x01;
        vm.prank(publisher);
        (bool published,) = address(registry).call(publication);
        assertFalse(published);
        assertEq(registry.publishedBitmap(batchId(r.m)), 0);
        vm.prank(publisher);
        registry.publishDA(r.m, 0, new bytes32[](0));
        assertEq(registry.latestAcceptedHeight(), 0);
        registry.acceptRange(r.v.proofConfigHash, claim(r), hex"aa");
        assertEq(registry.latestAcceptedHeight(), 1);
    }

    function testWrapperAuthorizationAndActualCarrierIdentity() public {
        bytes32[] memory expected = new bytes32[](1);
        expected[0] = bytes32(uint256(1) << 248);
        BatchManifest memory m = BatchManifest(
            NETWORK, packCodecAndLength(1, 42), INSTANCE, packRange(1, 1, 999, 999), 0, 0, 0, blobRoot(expected)
        );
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

    function testUnopenedSiblingCannotCompleteRealBatch() public {
        Range memory r = unpublishedRange();
        bytes32[] memory hashes = new bytes32[](7);
        hashes[0] = bytes32(uint256(1) << 248);
        for (uint256 i = 1; i < 7; ++i) hashes[i] = bytes32(uint256(hashes[0]) + i);
        r.m.codecAndLength = packCodecAndLength(1, 780_289);
        r.m.blobHashesRoot = blobRoot(hashes);
        bytes32 real = batchId(r.m);
        bytes32 leaf = keccak256(
            abi.encode(BLOB_GROUP, uint32(0), hashes[0], hashes[1], hashes[2], hashes[3], hashes[4], hashes[5])
        );
        bytes32[] memory proof = new bytes32[](1);
        proof[0] = keccak256("unopened");
        r.m.blobHashesRoot =
            keccak256(abi.encode(BLOB_ROOT, uint32(7), keccak256(abi.encode(BLOB_NODE, leaf, proof[0]))));
        assertNotEq(blobRoot(hashes), r.m.blobHashesRoot);
        bytes32[] memory part = new bytes32[](6);
        for (uint256 i; i < 6; ++i) part[i] = hashes[i];
        vm.blobhashes(part);
        vm.startPrank(publisher);
        bytes32 declared = registry.publishDA(r.m, 0, proof);
        assertNotEq(real, declared);
        part = new bytes32[](1);
        part[0] = hashes[6];
        vm.blobhashes(part);
        proof[0] = leaf;
        vm.recordLogs();
        vm.expectRevert(InvalidBlobRangeProof.selector);
        registry.publishDA(r.m, 1, proof);
        vm.expectRevert(L1Settlement.InvalidPublication.selector);
        registry.publishDACompact(metadataCommitment(r.m), packTotalAndGroupIndex(7, 1), proof);
        vm.stopPrank();
        assertEq(vm.getRecordedLogs().length, 0);
        assertEq(registry.publishedBitmap(declared), 63);
        assertEq(registry.publishedBitmap(real), 0);
    }

    function testTailFirstAndExactGroupExtent() public {
        string memory v = vm.readFile("../spec/testvectors/da/merkle-group.json");
        bytes32[] memory sample = vm.parseJsonBytes32Array(v, ".hashes");
        bytes32[] memory hashes = new bytes32[](14);
        for (uint256 i; i < 14; ++i) hashes[i] = sample[i];
        BatchManifest memory m = unpublishedRange().m;
        m.codecAndLength = packCodecAndLength(1, 14 * (TWO_BLOB_MIN_BYTES - 1));
        m.blobHashesRoot = blobRoot(hashes);
        bytes32 id = batchId(m);
        address other = address(0x4321);
        registry.setDAPublisher(other, true);

        uint32[4] memory order = [uint32(2), 0, 1, 1];
        uint256[4] memory masks = [uint256(0x3000), 0x303f, 0x3fff, 0x3fff];
        vm.recordLogs();
        for (uint256 i; i < 4; ++i) {
            uint32 g = order[i];
            bytes32[] memory proof = vectorProof(v, 14, g);
            bytes32[] memory part = new bytes32[](g == 2 ? 2 : 6);
            for (uint256 j; j < part.length; ++j) part[j] = hashes[g * 6 + j];
            vm.blobhashes(part);
            vm.startPrank(i == 1 ? other : publisher);
            if (g == 0) {
                vm.expectRevert(L1Settlement.InvalidPublication.selector);
                registry.publishDACompact(metadataCommitment(m), packTotalAndGroupIndex(13, g), proof);
            }
            if (i == 0 || i == 2) registry.publishDA(m, g, proof);
            else registry.publishDACompact(metadataCommitment(m), packTotalAndGroupIndex(14, g), proof);
            vm.stopPrank();
            assertEq(registry.publishedBitmap(id), masks[i]);
        }
        Vm.Log[] memory logs = vm.getRecordedLogs();
        assertEq(logs.length, 5);
        for (uint256 i; i < logs.length; ++i) {
            assertEq(logs[i].emitter, address(registry));
            assertEq(logs[i].topics.length, 2);
            assertEq(logs[i].topics[1], id);
            if (i == 0) {
                assertEq(logs[i].topics[0], 0x38730cf6c4e8602cd3f6b76b5f4264af8471233dc5fe864821bc615b962d72d8);
                assertEq(logs[i].data, abi.encode(m));
            } else {
                assertEq(logs[i].topics[0], 0x44c207bde63c45d62caa42243d893ad84f973408cf3ebad54bca32556f184cda);
                assertEq(logs[i].data, abi.encode(order[i - 1]));
            }
        }
        vm.startPrank(publisher);
        bytes32[] memory p = vectorProof(v, 14, 0);
        vm.expectRevert(L1Settlement.InvalidPublication.selector);
        registry.publishDA(m, type(uint32).max, p);
        for (uint256 size = 3; size <= 5; size += 2) {
            uint32 group = size == 3 ? 2 : 0;
            bytes32[] memory bad = new bytes32[](size);
            for (uint256 j; j < size; ++j) bad[j] = sample[group * 6 + j];
            vm.blobhashes(bad);
            p = vectorProof(v, 14, group);
            vm.expectRevert(L1Settlement.InvalidPublication.selector);
            registry.publishDA(m, group, p);
        }
        vm.stopPrank();
    }

    function testOutOfOrderAndRevocation() public {
        bytes32[] memory hashes = new bytes32[](7);
        hashes[0] = bytes32(uint256(1) << 248);
        for (uint256 i = 1; i < 7; ++i) hashes[i] = bytes32(uint256(hashes[0]) + i);
        BatchManifest memory m = BatchManifest(
            NETWORK, packCodecAndLength(1, 780_289), INSTANCE, packRange(1, 2, 999, 999), 0, 0, 0, blobRoot(hashes)
        );
        bytes32 id = batchId(m);
        bytes32[] memory proof = new bytes32[](1);
        proof[0] = keccak256(
            abi.encode(BLOB_GROUP, uint32(0), hashes[0], hashes[1], hashes[2], hashes[3], hashes[4], hashes[5])
        );
        bytes32[] memory part = new bytes32[](1);
        part[0] = hashes[6];
        vm.blobhashes(part);
        vm.startPrank(publisher);

        m.codecAndLength = packCodecAndLength(1, 33_292_289);
        vm.expectRevert(L1Settlement.InvalidManifest.selector);
        registry.publishDA(m, 1, proof);
        m.codecAndLength = packCodecAndLength(1, 780_289);
        vm.expectRevert(L1Settlement.InvalidPublication.selector);
        registry.publishDA(m, 2, proof);
        vm.expectRevert(L1Settlement.InvalidPublication.selector);
        registry.publishDA(m, 0, proof);
        vm.expectRevert(InvalidBlobRangeProof.selector);
        registry.publishDA(m, 1, new bytes32[](0));
        vm.expectRevert(InvalidBlobRangeProof.selector);
        registry.publishDA(m, 1, new bytes32[](2));
        vm.blobhashes(new bytes32[](0));
        vm.expectRevert(L1Settlement.InvalidPublication.selector);
        registry.publishDA(m, 1, proof);
        assertEq(registry.publishedBitmap(id), 0);

        bytes32 metadata = metadataCommitment(m);
        uint64 span = packTotalAndGroupIndex(7, 1);
        vm.expectRevert(L1Settlement.InvalidPublication.selector);
        registry.publishDACompact(metadata, span, proof);
        vm.blobhashes(part);
        vm.expectRevert(L1Settlement.InvalidPublication.selector);
        registry.publishDACompact(metadata, span, proof);
        vm.recordLogs();
        assertEq(registry.publishDA(m, 1, proof), id);
        assertEq(registry.publishDA(m, 1, proof), id);
        assertEq(registry.publishDACompact(metadata, span, proof), id);
        Vm.Log[] memory logs = vm.getRecordedLogs();
        assertEq(logs.length, 4);
        assertEq(logs[0].topics[0], 0x38730cf6c4e8602cd3f6b76b5f4264af8471233dc5fe864821bc615b962d72d8);
        assertEq(logs[0].topics[1], id);
        for (uint256 j; j < logs.length; ++j) {
            assertEq(logs[j].emitter, address(registry));
            assertEq(logs[j].topics.length, 2);
        }
        assertEq(logs[0].data, abi.encode(m));
        for (uint256 i = 1; i < logs.length; ++i) {
            assertEq(logs[i].topics[0], keccak256("DAPublished(bytes32,uint32)"));
            assertEq(logs[i].topics[1], id);
            assertEq(logs[i].data, abi.encode(uint32(1)));
        }
        vm.recordLogs();
        vm.expectRevert(L1Settlement.InvalidPublication.selector);
        registry.publishDACompact(bytes32(uint256(metadata) ^ 1), span, proof);
        vm.expectRevert(L1Settlement.InvalidPublication.selector);
        registry.publishDACompact(metadata, packTotalAndGroupIndex(0, 0), proof);
        vm.expectRevert(L1Settlement.InvalidPublication.selector);
        registry.publishDACompact(metadata, packTotalAndGroupIndex(257, 0), proof);
        vm.expectRevert(L1Settlement.InvalidPublication.selector);
        registry.publishDACompact(metadata, packTotalAndGroupIndex(12, 12), proof);
        vm.expectRevert(L1Settlement.InvalidPublication.selector);
        registry.publishDACompact(metadata, packTotalAndGroupIndex(1, 0), new bytes32[](0));
        vm.expectRevert(InvalidBlobRangeProof.selector);
        registry.publishDACompact(metadata, span, new bytes32[](0));
        vm.expectRevert(InvalidBlobRangeProof.selector);
        registry.publishDACompact(metadata, span, new bytes32[](2));
        assertEq(registry.publishedBitmap(id), 64);
        assertEq(vm.getRecordedLogs().length, 0);
        vm.stopPrank();
        registry.setDAPublisher(publisher, false);
        vm.prank(publisher);
        vm.expectRevert(L1Settlement.Unauthorized.selector);
        registry.publishDA(m, 0, proof);

        vm.prank(publisher);
        vm.expectRevert(L1Settlement.Unauthorized.selector);
        registry.publishDACompact(metadata, span, proof);
        address secondPublisher = address(0x4321);
        registry.setDAPublisher(secondPublisher, true);
        vm.blobhashes(hashes);
        vm.prank(secondPublisher);
        vm.expectRevert(L1Settlement.InvalidPublication.selector);
        registry.publishDA(m, 1, proof);
        vm.prank(secondPublisher);
        vm.expectRevert(L1Settlement.InvalidPublication.selector);
        registry.publishDACompact(metadata, span, proof);
        part = new bytes32[](6);
        for (uint256 i; i < 6; ++i) part[i] = hashes[i];
        proof[0] = keccak256(abi.encode(BLOB_GROUP, uint32(1), hashes[6]));
        vm.blobhashes(part);
        vm.prank(secondPublisher);
        assertEq(registry.publishDACompact(metadata, packTotalAndGroupIndex(7, 0), proof), id);
        assertEq(registry.publishedBitmap(id), 127);
        vm.prank(secondPublisher);
        assertEq(registry.publishDA(m, 0, proof), id);
    }
}

contract L1SettlementTest is L1SettlementTestBase {
    function testCanonicalDevelopmentCalldata() public pure {
        SettlementClaim memory c;
        c.batches = new bytes32[](1);
        assertEq(abi.encodeCall(L1Settlement.acceptRange, (CONFIG_HASH, c, new bytes(32))).length, 676);
        c.batches = new bytes32[](64);
        assertEq(abi.encodeCall(L1Settlement.acceptRange, (CONFIG_HASH, c, new bytes(32))).length, 2692);
    }

    function testRejectPriorJournalAndWrongPrefix() public {
        Range memory r = rangeFixture();
        registry.setProver(address(this), true);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("checkpointVersions(bytes32)", CONFIG_HASH),
            abi.encode(uint32(1))
        );
        DevelopmentProofFixtures verifier = initialVerifier();
        // Give the previous 27-word layout an otherwise valid fixture. L1 must still send all 28 words.
        bytes memory prior = abi.encode(
            r.v.network,
            r.v.instance,
            r.v.proofConfigHash,
            r.v.batchCommitment,
            r.v.replayCommitment,
            r.v.rangePublicationCommitment,
            r.v.historyCheckpointID,
            r.v.parent,
            r.v.post
        );
        assertEq(prior.length, 864);
        verifier.pin(prior, hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        bytes32 prefix = r.v.scheduleCommitment;
        r.v.scheduleCommitment = keccak256("wrong prefix");
        verifier.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.scheduleCommitment = prefix;
        verifier.pin(abi.encode(r.v), hex"aa");
        registry.acceptRange(r.v.proofConfigHash, claim(r), hex"aa");
        assertEq(registry.latestAcceptedHeight(), 1);
    }

    function testIndependentProgramRotationAndDisable() public {
        Range memory r = rangeFixture();
        registry.setProver(address(this), true);
        HistoryRegistry history = registry.historyRegistry();
        vm.mockCall(address(history), abi.encodeCall(history.checkpointVersions, (CONFIG_HASH)), abi.encode(uint32(1)));
        DevelopmentProofFixtures old = initialVerifier();
        old.pin(abi.encode(r.v), hex"aa");
        DevelopmentProofFixtures revised = new DevelopmentProofFixtures();
        bytes32 program = keccak256("second program");
        bytes32 key = productionProofConfigHash(1, 1, 1, program);
        L1Settlement.ProofApproval memory approval = L1Settlement.ProofApproval(revised, key);
        vm.startPrank(UPGRADE_OWNER);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.approveProofConfig(1, 1, approval, keccak256("wrong program"));
        registry.approveProofConfig(1, 1, approval, program);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.approveProofConfig(1, 1, L1Settlement.ProofApproval(old, key), program);
        vm.stopPrank();
        assertEq(registry.upgradeCount(), 0);
        assertEq(registry.scheduleCommitments(1), r.v.scheduleCommitment);
        registry.acceptRange(CONFIG_HASH, claim(r), hex"aa");
        (AcceptedRecord memory original, bytes32 originalID) = registry.readAcceptedRecord(1);
        vm.expectRevert(L1Settlement.Unauthorized.selector);
        registry.disableProofConfig(CONFIG_HASH);
        vm.startPrank(UPGRADE_OWNER);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.disableProofConfig(keccak256("unknown"));
        registry.disableProofConfig(CONFIG_HASH);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.disableProofConfig(CONFIG_HASH);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.approveProofConfig(1, 1, L1Settlement.ProofApproval(old, CONFIG_HASH), 0);
        vm.stopPrank();
        r = rangeFixture();
        old.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.proofConfigHash = key;
        old.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        revised.pin(abi.encode(r.v), hex"aa");
        registry.acceptRange(key, claim(r), hex"aa");
        (AcceptedRecord memory retained, bytes32 retainedID) = registry.readAcceptedRecord(1);
        assertEq(originalID, retainedID);
        assertEq(abi.encode(original), abi.encode(retained));
        (AcceptedRecord memory second,) = registry.readAcceptedRecord(2);
        assertEq(second.proofConfigHash, key);
        (IProofVerifier selected, uint32 version, uint32 h, bool enabled) = registry.proofConfigs(CONFIG_HASH);
        assertEq(address(selected), address(old));
        assertEq(version, 1);
        assertEq(h, 1);
        assertFalse(enabled);
    }

    function testUpgradeAfterRegistration() public {
        Range memory r = unpublishedRange();
        r.m.range = packRange(1, 2, 1000, 1100);
        r.v.post.consensusHeight = 2;
        commitRange(r);
        registry.setProver(address(this), true);
        initialVerifier().pin(abi.encode(r.v), hex"aa");
        vm.blobhashes(r.hashes);
        bytes32[] memory proof = new bytes32[](0);
        DevelopmentProofFixtures next = new DevelopmentProofFixtures();
        vm.prank(UPGRADE_OWNER);
        registry.approveProofConfig(2, 1, L1Settlement.ProofApproval(next, P2), 0);
        uint256 beforeRegistration = vm.snapshotState();
        vm.prank(publisher);
        bytes32 id = registry.publishDA(r.m, 0, proof);
        vm.prank(UPGRADE_OWNER);
        registry.appendUpgrade(L1Settlement.ProtocolUpgrade(1050, 2), P2);
        vm.startPrank(publisher);
        assertEq(registry.publishDA(r.m, 0, proof), id);
        assertEq(registry.publishDACompact(metadataCommitment(r.m), packTotalAndGroupIndex(1, 0), proof), id);
        vm.stopPrank();
        assertEq(registry.publishedBitmap(id), 1);
        reject(r, L1Settlement.InvalidRange.selector);
        assertTrue(vm.revertToState(beforeRegistration));
        vm.prank(UPGRADE_OWNER);
        registry.appendUpgrade(L1Settlement.ProtocolUpgrade(1050, 2), P2);
        vm.blobhashes(r.hashes);
        rejectManifest(r);
    }

    function testExecutionTimeBoundaryAndDelayedAcceptance() public {
        Range memory historical = unpublishedRange();
        DevelopmentProofFixtures verifier = initialVerifier();
        assertEq(abi.encode(historical.v).length, 896);
        verifier.pin(abi.encode(historical.v), hex"aa");
        DevelopmentProofFixtures second = new DevelopmentProofFixtures();
        bytes32 p2 = P2;
        vm.prank(UPGRADE_OWNER);
        registry.approveProofConfig(2, 1, L1Settlement.ProofApproval(second, p2), 0);
        vm.prank(UPGRADE_OWNER);
        registry.appendUpgrade(L1Settlement.ProtocolUpgrade(1000, 2), P2);
        bytes32 prefix2 = registry.scheduleCommitments(2);
        DevelopmentProofFixtures third = new DevelopmentProofFixtures();
        vm.prank(UPGRADE_OWNER);
        registry.approveProofConfig(3, 1, L1Settlement.ProofApproval(third, P3), 0);
        vm.prank(UPGRADE_OWNER);
        registry.appendUpgrade(L1Settlement.ProtocolUpgrade(1100, 3), P3);
        assertEq(registry.scheduleCommitments(1), historical.v.scheduleCommitment);
        assertEq(registry.scheduleCommitments(2), prefix2);
        assertEq(registry.versionAt(999), 1);
        assertEq(registry.versionAt(1000), 2);
        assertEq(registry.versionAt(1001), 2);
        assertEq(registry.versionAt(1100), 3);
        assertEq(registry.versionAt(type(uint64).max), 3);
        registry.setProver(address(this), true);
        HistoryRegistry history = registry.historyRegistry();
        vm.mockCall(address(history), abi.encodeCall(history.checkpointVersions, (CONFIG_HASH)), abi.encode(uint32(1)));
        Range memory r = unpublishedRange();
        assertEq(abi.encode(r.v), abi.encode(historical.v));
        bytes32 correct = batchId(r.m);
        vm.blobhashes(r.hashes);

        r.m.range = packRange(0, 1, 999, 999);
        rejectManifest(r);
        r.m.range = packRange(2, 1, 999, 999);
        rejectManifest(r);

        // H1 at 999 and H2 at 1000 cannot be published or accepted together.
        r.v.post.consensusHeight = 2;
        r.m.range = packRange(1, 2, 999, 1000);
        rejectManifest(r);
        r.m.range = packRange(1, 2, 999, 998);
        rejectManifest(r);

        // A false same-version claim can publish before either correct Batch.
        r.m.range = packRange(1, 2, 1000, 1000);
        r.v.proofConfigHash = p2;
        r.v.scheduleCommitment = prefix2;
        rejectFalseClaim(r, second);
        // Isolate the BatchID check on the selected V2 verifier. Pin a control with the
        // original H1 BatchID and the exact configuration and prefix for the false claim.
        r.m.range = packRange(1, 1, 1000, 1000);
        r.v.post.consensusHeight = 1;
        commitRange(r);
        r.v.batchCommitment = historical.v.batchCommitment;
        second.pin(abi.encode(r.v), hex"aa");
        rejectFalseClaim(r, second);
        assertEq(registry.publishedBitmap(correct), 0);

        vm.warp(1200);
        r.m.range = packRange(1, 1, 999, 999);
        vm.prank(publisher);
        assertEq(registry.publishDA(r.m, 0, new bytes32[](0)), correct);
        assertEq(registry.publishedBitmap(correct), 1);
        registry.acceptRange(CONFIG_HASH, claim(r), hex"aa");
        assertEq(registry.latestAcceptedHeight(), 1);

        // The next batch can start exactly at T while L1 has already advanced past both upgrades.
        r = unpublishedRange();
        r.m.range = packRange(2, 2, 1000, 1000);
        commitRange(r);
        vm.prank(publisher);
        registry.publishDA(r.m, 0, new bytes32[](0));
        // A V1 proof, the correct values pinned only on the V1 verifier and a wrong prefix
        // at the V2 verifier must all fail, even with the correct batch and parent.
        second.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.proofConfigHash = p2;
        second.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.scheduleCommitment = prefix2;
        verifier.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        second.pin(abi.encode(r.v), hex"aa");
        registry.acceptRange(r.v.proofConfigHash, claim(r), hex"aa");
        assertEq(registry.latestAcceptedHeight(), 2);
        (AcceptedRecord memory oldRecord,) = registry.readAcceptedRecord(1);
        (AcceptedRecord memory newRecord,) = registry.readAcceptedRecord(2);
        assertEq(oldRecord.batchCommitment, historical.v.batchCommitment);
        assertEq(newRecord.batchCommitment, r.v.batchCommitment);
        assertEq(oldRecord.proofConfigHash, CONFIG_HASH);
        assertEq(newRecord.proofConfigHash, p2);
    }

    function rejectFalseClaim(Range memory r, DevelopmentProofFixtures verifier) private {
        commitRange(r);
        assertEq(registry.publishedBitmap(batchId(r.m)), 0);
        vm.prank(publisher);
        registry.publishDA(r.m, 0, new bytes32[](0));
        assertEq(registry.publishedBitmap(batchId(r.m)), 1);
        vm.expectCall(address(verifier), abi.encodeCall(verifier.verify, (abi.encode(r.v), hex"aa")));
        reject(r, L1Settlement.InvalidRange.selector);
    }

    function testRangeRejectsReorderedPublication() public {
        Range memory r = rangeFixture();
        bytes32 first = r.hashes[0];
        bytes32 second = first ^ bytes32(uint256(1));
        r.hashes = new bytes32[](2);
        r.hashes[0] = first;
        r.hashes[1] = second;
        r.m.blobHashesRoot = blobRoot(r.hashes);
        r.m.codecAndLength = packCodecAndLength(1, TWO_BLOB_MIN_BYTES);
        commitRange(r);
        (r.hashes[0], r.hashes[1]) = (second, first);
        vm.blobhashes(r.hashes);
        vm.prank(publisher);
        vm.expectRevert(InvalidBlobRangeProof.selector);
        registry.publishDA(r.m, 0, new bytes32[](0));
        registry.setProver(address(this), true);
        reject(r, L1Settlement.InvalidRange.selector);
    }

    function testRepeatedGroupsCompleteCoverage() public {
        Range memory r = rangeFixture();
        bytes32 hash = r.hashes[0];
        r.hashes = new bytes32[](12);
        for (uint256 i; i < 12; ++i) r.hashes[i] = hash;
        r.m.blobHashesRoot = blobRoot(r.hashes);
        r.m.codecAndLength = packCodecAndLength(1, 11 * (TWO_BLOB_MIN_BYTES - 1) + 1);
        commitRange(r);
        registry.setProver(address(this), true);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("checkpointVersions(bytes32)", CONFIG_HASH),
            abi.encode(uint32(1))
        );
        initialVerifier().pin(abi.encode(r.v), hex"aa");

        bytes32[] memory pair = new bytes32[](6);
        for (uint256 i; i < 6; ++i) pair[i] = hash;
        vm.blobhashes(pair);
        bytes32[] memory proof = new bytes32[](1);
        proof[0] = keccak256(abi.encode(BLOB_GROUP, uint32(0), hash, hash, hash, hash, hash, hash));
        vm.prank(publisher);
        registry.publishDA(r.m, 1, proof);
        assertEq(registry.publishedBitmap(batchId(r.m)), 4032);
        reject(r, L1Settlement.InvalidRange.selector);
        proof[0] = keccak256(abi.encode(BLOB_GROUP, uint32(1), hash, hash, hash, hash, hash, hash));
        vm.prank(publisher);
        registry.publishDA(r.m, 0, proof);
        assertEq(registry.publishedBitmap(batchId(r.m)), 4095);
        PublicationForwarder wrapper = new PublicationForwarder();
        registry.setDAPublisher(address(wrapper), true);
        vm.recordLogs();
        wrapper.both(
            registry, r.m, keccak256(abi.encode(BLOB_GROUP, uint32(0), hash, hash, hash, hash, hash, hash)), proof[0]
        );
        Vm.Log[] memory logs = vm.getRecordedLogs();
        assertEq(logs.length, 2);
        for (uint32 j; j < 2; ++j) {
            assertEq(logs[j].emitter, address(registry));
            assertEq(logs[j].topics.length, 2);
            assertEq(logs[j].topics[0], keccak256("DAPublished(bytes32,uint32)"));
            assertEq(logs[j].topics[1], batchId(r.m));
            assertEq(logs[j].data, abi.encode(j));
        }
        registry.acceptRange(r.v.proofConfigHash, claim(r), hex"aa");
        assertEq(registry.latestAcceptedHeight(), 1);
    }

    function testForwardedAcceptanceEmitsAnchors() public {
        Range memory r = rangeFixture();
        PublicationForwarder forwarder = new PublicationForwarder();
        registry.setProver(address(forwarder), true);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("checkpointVersions(bytes32)", CONFIG_HASH),
            abi.encode(uint32(1))
        );
        initialVerifier().pin(abi.encode(r.v), hex"aa");
        vm.recordLogs();
        forwarder.accept(registry, r.v.proofConfigHash, claim(r), hex"aa");
        Vm.Log[] memory logs = vm.getRecordedLogs();
        assertEq(logs.length, 1);
        assertEq(logs[0].emitter, address(registry));
        assertEq(logs[0].topics[2], r.v.batchCommitment);
        assertEq(
            logs[0].data, abi.encode(uint64(1), uint64(1), r.v.parent, r.v.post, r.v.proofConfigHash, claim(r).batches)
        );
    }

    function testRejectsMalformedVerifierReturnsAtomically() public {
        Range memory r = rangeFixture();
        registry.setProver(address(this), true);
        HistoryRegistry history = registry.historyRegistry();
        vm.mockCall(address(history), abi.encodeCall(history.checkpointVersions, (CONFIG_HASH)), abi.encode(uint32(1)));
        address verifier = address(initialVerifier());
        bytes memory query = abi.encodeCall(initialVerifier().verify, (abi.encode(r.v), hex"aa"));
        bytes[4] memory invalid = [bytes(""), abi.encode(false), abi.encode(uint256(2)), abi.encode(true, true)];
        for (uint256 i; i < invalid.length; ++i) {
            vm.mockCall(verifier, query, invalid[i]);
            reject(r, L1Settlement.InvalidRange.selector);
        }
        vm.mockCallRevert(verifier, query, hex"abcd");
        reject(r, L1Settlement.InvalidRange.selector);
        vm.clearMockedCalls();
        vm.mockCall(address(history), abi.encodeCall(history.checkpointVersions, (CONFIG_HASH)), abi.encode(uint32(1)));
        vm.mockCall(verifier, query, abi.encode(true));
        registry.acceptRange(r.v.proofConfigHash, claim(r), hex"aa");
        assertEq(registry.latestAcceptedHeight(), 1);
    }

    function testProtectedUpgradePreservesAcceptedHistoryAndPendingProof() public {
        Range memory first = rangeFixture();
        registry.setProver(address(this), true);
        HistoryRegistry history = registry.historyRegistry();
        DevelopmentProofFixtures verifier = initialVerifier();
        vm.mockCall(address(history), abi.encodeCall(history.checkpointVersions, (CONFIG_HASH)), abi.encode(uint32(1)));
        verifier.pin(abi.encode(first.v), hex"aa");
        registry.acceptRange(first.v.proofConfigHash, claim(first), hex"aa");
        (AcceptedRecord memory original, bytes32 id) = registry.readAcceptedRecord(1);
        Range memory pending = rangeFixture();
        verifier.pin(abi.encode(pending.v), hex"aa");

        L1Settlement replacement = deployImplementation(history, 0);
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
        registry.acceptRange(pending.v.proofConfigHash, claim(pending), hex"aa");
        assertEq(registry.latestAcceptedHeight(), 2);
    }

    function testRangeAtomicityAndDistinctAcceptedIDs() public {
        Range memory r = rangeFixture();
        reject(r, L1Settlement.Unauthorized.selector);
        registry.setProver(address(this), true);
        DevelopmentProofFixtures fixture = initialVerifier();
        // A registered batch and valid proof inputs still require an on-chain checkpoint.
        reject(r, L1Settlement.InvalidRange.selector);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("checkpointVersions(bytes32)", CONFIG_HASH),
            abi.encode(uint32(1))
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
        r.v.proofConfigHash = INSTANCE;
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.proofConfigHash = CONFIG_HASH;
        r.v.scheduleCommitment = registry.scheduleCommitments(1);
        r.m.range = packRange(1, 2, 999, 999);
        reject(r, L1Settlement.InvalidRange.selector);
        r.m.range = packRange(1, 1, 999, 999);
        bytes32 digest = r.v.rangePublicationCommitment;
        r.v.rangePublicationCommitment = 0;
        fixture.pin(abi.encode(r.v), hex"aa");
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.rangePublicationCommitment = digest;
        fixture.pin(abi.encode(r.v), hex"aa");
        // A proof for one checkpoint cannot be submitted with a different registered fact.
        bytes32 checkpoint = r.v.historyCheckpointID;
        r.v.historyCheckpointID = keccak256("another registered checkpoint");
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("checkpointVersions(bytes32)", r.v.historyCheckpointID),
            abi.encode(uint32(1))
        );
        reject(r, L1Settlement.InvalidRange.selector);
        r.v.historyCheckpointID = checkpoint;
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(r.v.proofConfigHash, claim(r), hex"ab");
        assertEq(registry.latestAcceptedHeight(), 0);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.readAcceptedRecord(1);
        registry.acceptRange(r.v.proofConfigHash, claim(r), hex"aa");
        (, bytes32 first) = registry.readAcceptedRecord(1);
        registry.setProver(address(123), true);
        vm.prank(address(123));
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(r.v.proofConfigHash, claim(r), hex"aa");
        r = rangeFixture();
        initialVerifier().pin(abi.encode(r.v), hex"aa");
        registry.acceptRange(r.v.proofConfigHash, claim(r), hex"aa");
        (, bytes32 again) = registry.readAcceptedRecord(1);
        (, bytes32 second) = registry.readAcceptedRecord(2);
        assertEq(first, again);
        assertNotEq(first, second);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.readAcceptedRecord(0);
    }
}

contract L1SettlementTestVectors is L1SettlementTestBase {
    function testProtectedAppendAndAcceptedWatermark() public {
        L1Settlement.ProofApproval memory config = L1Settlement.ProofApproval(initialVerifier(), P2);
        L1Settlement.ProtocolUpgrade memory entry = L1Settlement.ProtocolUpgrade(1000, 2);
        // The business owner and ordinary accounts cannot change proof policy.
        vm.expectRevert(L1Settlement.Unauthorized.selector);
        registry.approveProofConfig(2, 1, config, 0);
        vm.prank(publisher);
        vm.expectRevert(L1Settlement.Unauthorized.selector);
        registry.approveProofConfig(2, 1, config, 0);
        vm.expectRevert(L1Settlement.Unauthorized.selector);
        registry.appendUpgrade(entry, P2);
        vm.prank(publisher);
        vm.expectRevert(L1Settlement.Unauthorized.selector);
        registry.appendUpgrade(entry, P2);
        vm.startPrank(UPGRADE_OWNER);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.appendUpgrade(entry, P2);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.approveProofConfig(2, 0, config, 0);
        registry.approveProofConfig(2, 1, config, 0);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.approveProofConfig(2, 1, config, 0);
        bytes32 retiredProgram = keccak256("retired V2");
        bytes32 retired = productionProofConfigHash(2, 1, 1, retiredProgram);
        registry.approveProofConfig(2, 1, L1Settlement.ProofApproval(config.verifier, retired), retiredProgram);
        registry.disableProofConfig(retired);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.appendUpgrade(entry, retired);
        vm.expectRevert(L1Settlement.InvalidManifest.selector);
        registry.appendUpgrade(L1Settlement.ProtocolUpgrade(1000, 3), P3);
        vm.expectRevert(L1Settlement.InvalidManifest.selector);
        registry.appendUpgrade(L1Settlement.ProtocolUpgrade(uint64(block.timestamp) + 1, 2), P2);
        vm.stopPrank();
        Range memory r = rangeFixture();
        registry.setProver(address(this), true);
        vm.mockCall(
            address(registry.historyRegistry()),
            abi.encodeWithSignature("checkpointVersions(bytes32)", CONFIG_HASH),
            abi.encode(uint32(1))
        );
        initialVerifier().pin(abi.encode(r.v), hex"aa");
        registry.acceptRange(r.v.proofConfigHash, claim(r), hex"aa");
        (AcceptedRecord memory original, bytes32 beforeID) = registry.readAcceptedRecord(1);
        vm.startPrank(UPGRADE_OWNER);
        vm.expectRevert(L1Settlement.InvalidManifest.selector);
        registry.appendUpgrade(L1Settlement.ProtocolUpgrade(999, 2), P2);
        registry.appendUpgrade(entry, P2);
        vm.expectRevert(L1Settlement.InvalidManifest.selector);
        registry.appendUpgrade(entry, P2);
        vm.expectRevert(L1Settlement.InvalidManifest.selector);
        registry.appendUpgrade(L1Settlement.ProtocolUpgrade(1000, 3), P3);
        registry.approveProofConfig(3, 1, L1Settlement.ProofApproval(config.verifier, P3), 0);
        registry.appendUpgrade(L1Settlement.ProtocolUpgrade(1100, 3), P3);
        vm.stopPrank();
        (AcceptedRecord memory afterRecord, bytes32 afterID) = registry.readAcceptedRecord(1);
        assertEq(beforeID, afterID);
        assertEq(abi.encode(original), abi.encode(afterRecord));
        assertEq(abi.encode(afterRecord).length, 384);
        assertEq(registry.upgradeCount(), 2);
    }

    function testOrderedRangeCommitmentVectors() public view {
        string memory json = vm.readFile("../spec/testvectors/da/settlement-ranges.json");
        uint256[3] memory sizes = [uint256(1), 2, 64];
        for (uint256 i; i < sizes.length; ++i) {
            string memory key = string.concat(".vectors[", vm.toString(i), "]");
            bytes32[] memory ids = vm.parseJsonBytes32Array(json, string.concat(key, ".batches"));
            bytes32[] memory replays = vm.parseJsonBytes32Array(json, string.concat(key, ".replays"));
            bytes32[] memory words = vm.parseJsonBytes32Array(json, string.concat(key, ".bitmaps"));
            assertEq(ids.length, sizes[i]);
            assertEq(ids.length, words.length);
            assertEq(ids.length, replays.length);
            bytes32 range = vm.parseJsonBytes32(json, string.concat(key, ".range"));
            uint256[] memory masks = new uint256[](words.length);
            bytes32 replay = replays[0];
            for (uint256 j; j < words.length; ++j) {
                masks[j] = uint256(words[j]);
                if (j != 0) replay = keccak256(abi.encode(keccak256("METIS_REPLAYS_V1"), replay, replays[j]));
            }
            assertEq(batchCommitment(ids), vm.parseJsonBytes32(json, string.concat(key, ".batchCommitment")));
            assertEq(replay, vm.parseJsonBytes32(json, string.concat(key, ".replayCommitment")));
            assertEq(
                rangePublicationCommitment(range, masks),
                vm.parseJsonBytes32(json, string.concat(key, ".rangePublicationCommitment"))
            );
        }
    }

    function testPublishedFirstRangeVector() public {
        checkRangeVector(vm.readFile("../spec/testvectors/da/accepted-range.json"), 0);
    }

    function testCurrentRangeVector() public {
        string memory config = vm.readFile("../spec/testvectors/da/settlement-config.json");
        checkRangeVector(
            vm.readFile("../spec/testvectors/da/current-range.json"),
            vm.parseJsonBytes32(config, ".settlementProgramCommitment")
        );
    }

    function checkRangeVector(string memory json, bytes32 program) private {
        BatchManifest memory manifest = decodeManifest(vm.parseJsonBytes(json, ".manifest"));
        bytes memory publicValues = vm.parseJsonBytes(json, ".publicValues");
        assertEq(publicValues.length, 896);
        SettlementPublicValues memory v = abi.decode(publicValues, (SettlementPublicValues));
        assertEq(abi.encode(v), publicValues);
        bytes32 id = batchId(manifest);
        assertEq(id, vm.parseJsonBytes32(json, ".batchID"));
        bytes32[] memory ids = new bytes32[](1);
        ids[0] = id;
        assertEq(v.batchCommitment, batchCommitment(ids));
        assertEq(v.batchCommitment, vm.parseJsonBytes32(json, ".batchCommitment"));
        assertEq(v.rangePublicationCommitment, vm.parseJsonBytes32(json, ".rangePublicationCommitment"));
        assertEq(v.replayCommitment, manifest.replayCommitment);
        bytes32[] memory hashes = vm.parseJsonBytes32Array(json, ".blobVersionedHashes");
        assertEq(blobRoot(hashes), manifest.blobHashesRoot);
        uint256[] memory masks = new uint256[](1);
        masks[0] = (uint256(1) << hashes.length) - 1;
        assertEq(v.rangePublicationCommitment, rangePublicationCommitment(manifest.range, masks));
        bytes32 expected = vm.parseJsonBytes32(json, ".acceptedID");
        assertEq(
            acceptedID(v.network, v.instance, AcceptedRecord(v.batchCommitment, v.proofConfigHash, v.post)), expected
        );
        acceptVector(manifest, publicValues, v, ids, expected, hashes, program);
    }

    function acceptVector(
        BatchManifest memory manifest,
        bytes memory publicValues,
        SettlementPublicValues memory v,
        bytes32[] memory ids,
        bytes32 expected,
        bytes32[] memory hashes,
        bytes32 program
    ) private {
        HistoryRegistry history = registry.historyRegistry();
        DevelopmentProofFixtures fixture = initialVerifier();
        L1Settlement.GenesisAnchor memory genesis = L1Settlement.GenesisAnchor(
            v.parent.consensusBlockID,
            v.parent.consensusStateRoot,
            v.parent.executionBlockHash,
            v.parent.executionStateRoot
        );
        registry = L1Settlement(
            address(
                new TransparentUpgradeableProxy(
                    address(deployImplementation(history, 0)),
                    UPGRADE_OWNER,
                    abi.encodeCall(
                        L1Settlement.initialize,
                        (
                            address(this),
                            v.network,
                            v.instance,
                            1,
                            L1Settlement.ProofApproval(fixture, v.proofConfigHash),
                            program,
                            genesis
                        )
                    )
                )
            )
        );
        registry.setDAPublisher(publisher, true);
        registry.setProver(address(this), true);
        vm.blobhashes(hashes);
        vm.prank(publisher);
        registry.publishDA(manifest, 0, new bytes32[](0));
        vm.mockCall(
            address(history), abi.encodeCall(history.checkpointVersions, (v.historyCheckpointID)), abi.encode(uint32(1))
        );
        // The live development verifier pins the public values and their Keccak digest.
        bytes memory proof = abi.encode(keccak256(publicValues));
        fixture.pin(publicValues, proof);
        SettlementClaim memory c =
            SettlementClaim(ids, manifest.range, v.replayCommitment, v.historyCheckpointID, v.post);
        assertEq(abi.encodeCall(L1Settlement.acceptRange, (v.proofConfigHash, c, proof)).length, 676);
        registry.acceptRange(v.proofConfigHash, c, proof);
        (, bytes32 actual) = registry.readAcceptedRecord(v.post.consensusHeight);
        assertEq(actual, expected);
    }

    function decodeManifest(bytes memory raw) private pure returns (BatchManifest memory m) {
        assertEq(raw.length, 256);
        m = abi.decode(raw, (BatchManifest));
        assertEq(abi.encode(m), raw);
    }

    function testMultiBatchCoverageOrderAndAtomicity() external {
        registry.setProver(address(this), true);
        HistoryRegistry history = registry.historyRegistry();
        vm.mockCall(address(history), abi.encodeCall(history.checkpointVersions, (CONFIG_HASH)), abi.encode(uint32(1)));
        Range memory first = rangeFixture();
        Range memory next = unpublishedRange();
        next.m.range = packRange(2, 1025, 999, 999);
        next.m.parentBlockId = first.m.lastBlockId;
        next.m.lastBlockId = keccak256("last");
        next.m.replayCommitment = keccak256("last replay");
        next.m.codecAndLength = packCodecAndLength(1, 780_289);
        bytes32 hash = first.hashes[0];
        next.hashes = new bytes32[](7);
        for (uint256 i; i < 7; ++i) next.hashes[i] = hash;
        next.m.blobHashesRoot = blobRoot(next.hashes);
        SettlementClaim memory c = claim(first);
        c.batches = new bytes32[](2);
        c.batches[0] = batchId(first.m);
        c.batches[1] = batchId(next.m);
        c.range = packRange(1, 1025, 999, 999);
        c.post.consensusHeight = 1025;
        c.post.consensusBlockID = next.m.lastBlockId;
        c.replayCommitment =
            keccak256(abi.encode(keccak256("METIS_REPLAYS_V1"), first.m.replayCommitment, next.m.replayCommitment));
        uint256[] memory masks = new uint256[](2);
        masks[0] = 1;
        masks[1] = 127;
        SettlementPublicValues memory v = first.v;
        v.batchCommitment = batchCommitment(c.batches);
        v.replayCommitment = c.replayCommitment;
        v.rangePublicationCommitment = rangePublicationCommitment(c.range, masks);
        v.post = c.post;
        DevelopmentProofFixtures fixture = initialVerifier();
        fixture.pin(abi.encode(v), hex"aa");
        // An absent ID is rejected before calling the verifier, even if pinned.
        masks[1] = 0;
        v.rangePublicationCommitment = rangePublicationCommitment(c.range, masks);
        fixture.pin(abi.encode(v), hex"aa");
        rejectClaim(c);
        bytes32[] memory six = new bytes32[](6);
        for (uint256 i; i < 6; ++i) six[i] = hash;
        vm.blobhashes(six);
        bytes32[] memory proof = new bytes32[](1);
        proof[0] = keccak256(abi.encode(BLOB_GROUP, uint32(1), hash));
        vm.prank(publisher);
        registry.publishDA(next.m, 0, proof);
        // L1 commits the actual partial mask. The complete mask pinned above cannot match.
        masks[1] = 63;
        v.rangePublicationCommitment = rangePublicationCommitment(c.range, masks);
        vm.expectCall(address(fixture), abi.encodeCall(fixture.verify, (abi.encode(v), hex"aa")));
        rejectClaim(c);
        proof[0] = keccak256(abi.encode(BLOB_GROUP, uint32(0), hash, hash, hash, hash, hash, hash));
        vm.blobhashes(first.hashes);
        vm.prank(publisher);
        registry.publishDA(next.m, 1, proof);
        bytes32[] memory ids = c.batches;
        // Give the verifier the exact public values for each invalid shape. The
        // contract must enforce these bounds independently of the proof.
        c.batches = new bytes32[](0);
        v.batchCommitment = batchCommitment(c.batches);
        v.rangePublicationCommitment = rangePublicationCommitment(c.range, new uint256[](0));
        fixture.pin(abi.encode(v), hex"aa");
        rejectClaim(c);
        c.batches = new bytes32[](65);
        uint256[] memory oversized = new uint256[](65);
        for (uint256 i; i < c.batches.length; ++i) {
            c.batches[i] = ids[0];
            oversized[i] = 1;
        }
        v.batchCommitment = batchCommitment(c.batches);
        v.rangePublicationCommitment = rangePublicationCommitment(c.range, oversized);
        fixture.pin(abi.encode(v), hex"aa");
        rejectClaim(c);
        c.batches = ids;
        v.batchCommitment = batchCommitment(ids);
        masks[1] = 127;
        c.range = packRange(1, 1, 999, 999);
        c.post.consensusHeight = 1;
        v.rangePublicationCommitment = rangePublicationCommitment(c.range, masks);
        fixture.pin(abi.encode(v), hex"aa");
        rejectClaim(c);
        c.post.consensusHeight = 1025;
        vm.startPrank(UPGRADE_OWNER);
        registry.approveProofConfig(2, 1, L1Settlement.ProofApproval(fixture, P2), 0);
        registry.appendUpgrade(L1Settlement.ProtocolUpgrade(1000, 2), P2);
        vm.stopPrank();
        c.range = packRange(1, 1025, 999, 1000);
        v.rangePublicationCommitment = rangePublicationCommitment(c.range, masks);
        fixture.pin(abi.encode(v), hex"aa");
        rejectClaim(c);
        c.range = packRange(1, 1025, 999, 999);
        (ids[0], ids[1]) = (ids[1], ids[0]);
        rejectClaim(c);
        ids[0] = ids[1];
        rejectClaim(c);
        ids[1] = batchId(next.m);
        c.range = packRange(1, 1025, 998, 999);
        rejectClaim(c);
        c.range = packRange(1, 1025, 999, 999);
        c.replayCommitment = next.m.replayCommitment;
        rejectClaim(c);
        c.replayCommitment = v.replayCommitment;
        vm.recordLogs();
        registry.acceptRange(CONFIG_HASH, c, hex"aa");
        Vm.Log[] memory logs = vm.getRecordedLogs();
        (AcceptedRecord memory record, bytes32 id) = registry.readAcceptedRecord(1025);
        assertEq(logs.length, 1);
        assertEq(logs[0].topics[1], id);
        assertEq(logs[0].topics[2], record.batchCommitment);
        assertEq(logs[0].data, abi.encode(uint64(1), uint64(1025), v.parent, c.post, CONFIG_HASH, ids));
        assertEq(record.batchCommitment, batchCommitment(ids));
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.readAcceptedRecord(1);
    }

    function rejectClaim(SettlementClaim memory c) private {
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(CONFIG_HASH, c, hex"aa");
        assertEq(registry.latestAcceptedHeight(), 0);
    }

    function testBacklogHistory() public {
        string memory json = vm.readFile("../spec/testvectors/da/backlog-ranges.json");
        Range[] memory ranges = new Range[](3);
        uint32 initialVersion = uint32(vm.parseJsonUint(json, ".Schedule.initialProtocolVersion"));
        assertEq(initialVersion, 1);
        for (uint256 i; i < ranges.length; ++i) {
            string memory prefix = string.concat(".Ranges[", vm.toString(i), "]");
            ranges[i].m = decodeManifest(vm.parseJsonBytes(json, string.concat(prefix, ".Manifest")));
            Range memory r = ranges[i];
            r.hashes = vm.parseJsonBytes32Array(json, string.concat(prefix, ".BlobVersionedHashes"));
            r.v.network = r.m.networkInstanceId;
            r.v.instance = INSTANCE;
            r.v.proofConfigHash = CONFIG_HASH;
            r.v.scheduleCommitment = registry.scheduleCommitments(1);
            commitRange(r);
            assertEq(blobRoot(r.hashes), r.m.blobHashesRoot);
            r.v.historyCheckpointID = CONFIG_HASH;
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
        DevelopmentProofFixtures fixture = initialVerifier();
        registry = L1Settlement(
            address(
                new TransparentUpgradeableProxy(
                    address(deployImplementation(history, 0)),
                    address(this),
                    abi.encodeCall(
                        L1Settlement.initialize,
                        (
                            address(this),
                            ranges[0].m.networkInstanceId,
                            INSTANCE,
                            initialVersion,
                            L1Settlement.ProofApproval(fixture, CONFIG_HASH),
                            0,
                            g
                        )
                    )
                )
            )
        );
        registry.setDAPublisher(address(this), true);
        registry.setProver(address(this), true);
        vm.mockCall(address(history), abi.encodeCall(history.checkpointVersions, (CONFIG_HASH)), abi.encode(uint32(1)));
        for (uint256 i; i < ranges.length; ++i) {
            Range memory r = ranges[i];
            vm.blobhashes(r.hashes);
            registry.publishDA(r.m, 0, new bytes32[](0));
            r.v.parent = i == 0 ? registry.currentAnchor() : ranges[i - 1].v.post;
            fixture.pin(abi.encode(r.v), hex"01");
        }
        Range memory later = ranges[2];
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(later.v.proofConfigHash, claim(later), hex"01");
        for (uint256 i; i < ranges.length; ++i) {
            Range memory r = ranges[i];
            registry.acceptRange(r.v.proofConfigHash, claim(r), hex"01");
            assertEq(abi.encode(registry.currentAnchor()), abi.encode(r.v.post));
        }
        assertEq(registry.latestAcceptedHeight(), 5);
    }
}

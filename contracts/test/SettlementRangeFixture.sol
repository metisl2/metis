// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Test} from "forge-std/Test.sol";
import {TransparentUpgradeableProxy} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {IProofVerifier} from "../contracts/l1/IProofVerifier.sol";
import {L1Settlement} from "../contracts/l1/L1Settlement.sol";
import {BatchManifest, batchId, packCodecAndLength, packRange} from "../contracts/l1/BatchManifest.sol";
import {blobRoot} from "../contracts/l1/BlobCoverage.sol";
import {HistoryRegistry} from "../contracts/l1/HistoryRegistry.sol";
import {
    SettlementPublicValues,
    StateAnchor,
    SettlementClaim,
    batchCommitment,
    rangePublicationCommitment
} from "../contracts/l1/SettlementRange.sol";
import {DevelopmentProofFixtures} from "../contracts/dev/l1/DevelopmentProofFixtures.sol";

/// @dev Test-only settlement deployment and a one-Blob range with an authenticated publication mask.
abstract contract SettlementRangeFixture is Test {
    L1Settlement registry;
    bytes32 constant NETWORK = keccak256("network");
    bytes32 constant INSTANCE = keccak256("instance");
    // Independently encoded zero-program development profiles for (V1,H1), (V2,H1), (V3,H1).
    bytes32 constant CONFIG_HASH = 0x6310a9012f0404be5b512c196e2b11917bac7ea60a433482d64c5ade016cc552;
    bytes32 constant P2 = 0xc222efcd84d36b479184202cd0bcd8f823f5cc978253a73077fd98d21bb37846;
    bytes32 constant P3 = 0xf0cc1a2ba960c26a0b905ab4fa71096a6245139f43b780a34c1f011b04a1c5b2;
    address publisher = address(0x1234);
    address internal constant UPGRADE_OWNER = address(0x2345);

    /// @dev Inputs for a development settlement range and its proof.
    struct Range {
        BatchManifest m;
        bytes32[] hashes;
        SettlementPublicValues v;
    }

    function initialVerifier() internal view returns (DevelopmentProofFixtures) {
        (IProofVerifier selected,,,) = registry.proofConfigs(CONFIG_HASH);
        return DevelopmentProofFixtures(address(selected));
    }

    // Load the implementation artifact separately to stay below Amsterdam's size limit.
    function deployImplementation(HistoryRegistry history, bytes32 outboxDomain) internal returns (L1Settlement) {
        return L1Settlement(deployCode("L1Settlement.sol:L1Settlement", abi.encode(history, outboxDomain, true)));
    }

    function deploySettlement(bytes32 outboxDomain) internal {
        HistoryRegistry history = HistoryRegistry(
            deployCode(
                "HistoryRegistry.sol:HistoryRegistry",
                abi.encode(NETWORK, INSTANCE, type(uint64).max, uint64(32), uint32(1))
            )
        );
        deploySettlementWithHistory(outboxDomain, history);
    }

    function deploySettlementWithHistory(bytes32 outboxDomain, HistoryRegistry history) internal {
        registry = L1Settlement(
            address(
                new TransparentUpgradeableProxy(
                    address(deployImplementation(history, outboxDomain)),
                    UPGRADE_OWNER,
                    abi.encodeCall(
                        L1Settlement.initialize,
                        (
                            address(this),
                            NETWORK,
                            INSTANCE,
                            1,
                            L1Settlement.ProofApproval(new DevelopmentProofFixtures(), CONFIG_HASH),
                            0,
                            L1Settlement.GenesisAnchor(NETWORK, CONFIG_HASH, INSTANCE, CONFIG_HASH)
                        )
                    )
                )
            )
        );
        registry.setDAPublisher(publisher, true);
    }

    function unpublishedRange() internal view returns (Range memory r) {
        StateAnchor memory parent = registry.currentAnchor();
        // The zero polynomial commitment is the compressed G1 point at infinity.
        bytes memory infinity = new bytes(48);
        infinity[0] = 0xc0;
        bytes32[] memory hashes = new bytes32[](1);
        hashes[0] = bytes32((uint256(sha256(infinity)) & type(uint248).max) | (uint256(1) << 248));
        r.m = BatchManifest(
            NETWORK,
            packCodecAndLength(1, 32),
            INSTANCE,
            packRange(parent.consensusHeight + 1, parent.consensusHeight + 1, 999, 999),
            parent.consensusBlockID,
            keccak256(abi.encode(parent)),
            INSTANCE,
            blobRoot(hashes)
        );
        r.hashes = hashes;
        r.v.network = NETWORK;
        r.v.instance = INSTANCE;
        r.v.proofConfigHash = CONFIG_HASH;
        r.v.scheduleCommitment = registry.scheduleCommitments(1);
        commitRange(r);
        r.v.historyCheckpointID = CONFIG_HASH;
        r.v.parent = parent;
        r.v.post = registry.currentAnchor();
        r.v.post.consensusHeight++;
        r.v.post.consensusBlockID = r.m.lastBlockId;
    }

    function rangeFixture() internal returns (Range memory r) {
        r = unpublishedRange();
        vm.blobhashes(r.hashes);
        vm.prank(publisher);
        registry.publishDA(r.m, 0, new bytes32[](0));
    }

    function claim(Range memory r) internal pure returns (SettlementClaim memory c) {
        c.batches = new bytes32[](1);
        c.batches[0] = batchId(r.m);
        c.range = r.m.range;
        c.replayCommitment = r.m.replayCommitment;
        c.historyCheckpointID = r.v.historyCheckpointID;
        c.post = r.v.post;
    }

    function commitRange(Range memory r) internal pure {
        r.v.batchCommitment = batchCommitment(claim(r).batches);
        r.v.replayCommitment = r.m.replayCommitment;
        uint256[] memory masks = new uint256[](1);
        masks[0] = type(uint256).max >> (256 - r.hashes.length);
        r.v.rangePublicationCommitment = rangePublicationCommitment(r.m.range, masks);
    }
}

// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Test} from "forge-std/Test.sol";
import {BatchManifest, batchId, publicationId} from "../contracts/l1/BatchManifest.sol";

/// @dev Checks batch and publication identifiers against the shared replay vectors.
contract BatchManifestTest is Test {
    function testSignedHistoryVector() public view {
        string memory json = vm.readFile("../spec/testvectors/da/maximum-record-openings.json");
        BatchManifest memory m = BatchManifest({
            networkInstanceId: vm.parseJsonBytes32(json, ".Manifest.networkInstanceId"),
            settlementProfileId: vm.parseJsonBytes32(json, ".Manifest.settlementProfileId"),
            sourceProtocolProfileId: vm.parseJsonBytes32(json, ".Manifest.sourceProtocolProfileId"),
            daCodecVersion: uint32(vm.parseJsonUint(json, ".Manifest.daCodecVersion")),
            replayMode: uint8(vm.parseJsonUint(json, ".Manifest.replayMode")),
            authListCommitment: vm.parseJsonBytes32(json, ".Manifest.authListCommitment"),
            startHeight: uint64(vm.parseJsonUint(json, ".Manifest.startHeight")),
            endHeight: uint64(vm.parseJsonUint(json, ".Manifest.endHeight")),
            parentBlockId: vm.parseJsonBytes32(json, ".Manifest.parentBlockId"),
            lastBlockId: vm.parseJsonBytes32(json, ".Manifest.lastBlockId"),
            replayCommitment: vm.parseJsonBytes32(json, ".Manifest.replayCommitment"),
            encodedLength: uint64(vm.parseJsonUint(json, ".Manifest.encodedLength")),
            blobVersionedHashes: vm.parseJsonBytes32Array(json, ".Manifest.blobVersionedHashes")
        });
        bytes32 expected = vm.parseJsonBytes32(json, ".Batch");
        assertEq(batchId(m), expected);
        (m.blobVersionedHashes[0], m.blobVersionedHashes[1]) = (m.blobVersionedHashes[1], m.blobVersionedHashes[0]);
        assertNotEq(batchId(m), expected);
    }

    function testPublicationPositionVector() public view {
        string memory v = vm.readFile("../spec/testvectors/da/publication.json");
        bytes32 actual = publicationId(
            vm.parseJsonBytes32(v, ".instance"),
            vm.parseJsonBytes32(v, ".batch"),
            uint32(vm.parseJsonUint(v, ".offset")),
            vm.parseJsonBytes32Array(v, ".hashes")
        );
        assertEq(actual, vm.parseJsonBytes32(v, ".id"));
    }
}

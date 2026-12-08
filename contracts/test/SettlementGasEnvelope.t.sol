// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {SignedTransaction} from "./SignedTransaction.sol";
import {TransparentUpgradeableProxy} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {L1Settlement} from "../contracts/l1/L1Settlement.sol";
import {HistoryRegistry} from "../contracts/l1/HistoryRegistry.sol";
import {DevelopmentProofFixtures} from "../contracts/dev/l1/DevelopmentProofFixtures.sol";
import {BatchManifest, batchId, publicationId} from "../contracts/l1/BatchManifest.sol";
import {
    StateAnchor,
    OutboxCheckpoint,
    SettlementPublicValues,
    Opening,
    OpeningPosition
} from "../contracts/l1/SettlementRange.sol";

/// @dev Checks settlement gas limits under Osaka and Amsterdam, including Outbox domain cutover.
contract SettlementGasEnvelopeTest is SignedTransaction {
    bytes32 private constant NETWORK = keccak256("network");
    bytes32 private constant INSTANCE = keccak256("instance");
    bytes32 private constant PROFILE = keccak256("profile");
    bytes32 private constant INITIAL = keccak256("initial");
    bytes32 private constant NEXT = keccak256("next");
    bytes32 private constant EPOCH = keccak256("epoch");
    uint256 private constant PROVER_KEY = 1;
    uint32 private constant MAX_OPENINGS = 133;
    uint64 private constant SUCCESS_PATHS = 24;
    uint256 private constant CALL_GAS = 13_000_000;
    uint64 private constant ACTIVATION = 20;

    L1Settlement private registry;
    DevelopmentProofFixtures private verifier;

    // A zero domain in a row denotes Disabled. E=0 denotes the fresh Genesis parent.
    /// @dev Fixture state and identities for a fork-specific settlement run.
    struct Path {
        uint64 parentE;
        uint64 postE;
        bytes32 parentDomain;
        bytes32 postDomain;
        bool increment;
    }

    function testWorstCalldataByteCostFitsTransactionCap() external pure {
        // Both forks charge at most 12 extra intrinsic gas when an ABI byte becomes nonzero.
        assertEq(CALL_GAS + 12 * uint256(30724), 13_368_688);
        assertLt(uint256(13_368_688), 1 << 24);
    }

    function testMaximumSettlementTransactionOsaka() external {
        vm.expectCall(address(0x0a), bytes(""), uint64(MAX_OPENINGS) * SUCCESS_PATHS);
        _run("osaka", true);
        _run("osaka", false);
    }

    function testMaximumSettlementTransactionAmsterdam() external {
        vm.expectCall(address(0x0a), bytes(""), uint64(MAX_OPENINGS) * SUCCESS_PATHS);
        _run("amsterdam", true);
        _run("amsterdam", false);
    }

    function _run(string memory fork, bool scheduled) private {
        vm.setEvmVersion(fork);
        vm.fee(0);
        vm.deal(vm.addr(PROVER_KEY), 1 ether);
        HistoryRegistry history = new HistoryRegistry(NETWORK, INSTANCE, PROFILE, type(uint64).max, 32);
        verifier = new DevelopmentProofFixtures();
        L1Settlement implementation =
            new L1Settlement(history, verifier, INITIAL, scheduled ? NEXT : bytes32(0), scheduled ? ACTIVATION : 0, 0);
        L1Settlement.SourceProfileRange[] memory profiles = new L1Settlement.SourceProfileRange[](1);
        profiles[0] = L1Settlement.SourceProfileRange(1, PROFILE);
        registry = L1Settlement(
            address(
                new TransparentUpgradeableProxy(
                    address(implementation),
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
        registry.setProver(vm.addr(PROVER_KEY), true);
        vm.store(address(history), keccak256(abi.encode(PROFILE, uint256(0))), bytes32(uint256(1)));
        assertTrue(history.registered(PROFILE));

        Path[15] memory cases = [
            Path(0, 0, 0, 0, false),
            Path(0, 1, 0, 0, false),
            Path(0, 1, 0, INITIAL, false),
            Path(0, 20, 0, NEXT, false),
            Path(5, 5, 0, 0, false),
            Path(5, 6, 0, 0, false),
            Path(5, 6, 0, INITIAL, false),
            Path(5, 20, 0, NEXT, false),
            Path(5, 5, INITIAL, INITIAL, false),
            Path(5, 6, INITIAL, INITIAL, false),
            Path(5, 6, INITIAL, INITIAL, true),
            Path(5, 20, INITIAL, NEXT, false),
            Path(20, 20, NEXT, NEXT, false),
            Path(20, 21, NEXT, NEXT, false),
            Path(20, 21, NEXT, NEXT, true)
        ];
        uint64 peak;
        for (uint256 i; i < cases.length; ++i) {
            if (!scheduled && cases[i].postDomain == NEXT) continue;
            uint256 snapshot = vm.snapshotState();
            uint64 used = _acceptMaximum(cases[i]);
            if (used > peak) peak = used;
            assertTrue(vm.revertToState(snapshot));
        }
        emit log_named_uint(
            scheduled ? "maximum frame execution gas with successor" : "maximum frame execution gas without successor",
            peak
        );
    }

    function _acceptMaximum(Path memory path) private returns (uint64 gasSpent) {
        uint64 parentH = path.parentE == 0 ? 0 : path.parentE + 3;
        if (parentH != 0) {
            // Seed a previously accepted parent. The real proxy must read and verify the complete anchor.
            vm.store(address(registry), bytes32(uint256(4)), bytes32(uint256(parentH)));
            uint256 base = uint256(keccak256(abi.encode(parentH, uint256(13))));
            bytes32[12] memory record = [
                NETWORK,
                PROFILE,
                bytes32(uint256(parentH)),
                NETWORK,
                PROFILE,
                bytes32(uint256(path.parentE)),
                INSTANCE,
                PROFILE,
                bytes32(uint256(path.parentDomain == 0 ? 0 : 1)),
                path.parentDomain,
                path.parentDomain == 0 ? bytes32(0) : EPOCH,
                bytes32(uint256(path.parentDomain == 0 ? 0 : 3))
            ];
            for (uint256 i; i < 12; ++i) vm.store(address(registry), bytes32(base + i), record[i]);
        }
        StateAnchor memory parent = registry.currentAnchor();
        StateAnchor memory post = registry.currentAnchor();
        post.consensusHeight = parentH + 1 + path.postE - path.parentE;
        post.consensusBlockID = keccak256("next block");
        post.consensusStateRoot = keccak256("next CL");
        post.executionHeight = path.postE;
        if (path.postE != path.parentE) {
            post.executionBlockHash = keccak256("next EL");
            post.executionStateRoot = keccak256("next state");
        }
        if (path.postDomain != 0) post.outbox = OutboxCheckpoint(true, path.postDomain, EPOCH, path.increment ? 4 : 3);
        bytes memory infinity = new bytes(48);
        infinity[0] = 0xc0;
        bytes32 versioned = bytes32(uint256(uint248(uint256(sha256(infinity)))) | (uint256(1) << 248));
        bytes32[] memory hashes = new bytes32[](MAX_OPENINGS);
        Opening[] memory opens = new Opening[](MAX_OPENINGS);
        OpeningPosition[] memory positions = new OpeningPosition[](MAX_OPENINGS);
        uint32[] memory cover = new uint32[](MAX_OPENINGS);
        for (uint32 i; i < MAX_OPENINGS; ++i) {
            hashes[i] = versioned;
            cover[i] = 1;
            opens[i] = Opening(bytes32(uint256(i) + 1), 0, bytes32(infinity), 0, bytes32(infinity), 0);
            positions[i] = OpeningPosition(i, versioned, opens[i].z, 0);
        }
        BatchManifest memory manifest = BatchManifest(
            NETWORK,
            1,
            1,
            INSTANCE,
            parentH + 1,
            post.consensusHeight,
            parent.consensusBlockID,
            post.consensusBlockID,
            INSTANCE,
            16 << 20,
            keccak256(abi.encode(hashes))
        );
        bytes32 id = batchId(manifest);
        // Every singleton lookup has a distinct cold key, including equal hashes at different positions.
        vm.store(address(registry), keccak256(abi.encode(id, uint256(10))), bytes32(uint256(MAX_OPENINGS)));
        bytes32[] memory one = new bytes32[](1);
        one[0] = versioned;
        for (uint32 i; i < MAX_OPENINGS; ++i) {
            vm.store(
                address(registry),
                keccak256(abi.encode(publicationId(INSTANCE, id, i, one), uint256(11))),
                bytes32(uint256(1))
            );
        }
        SettlementPublicValues memory values = SettlementPublicValues(
            NETWORK,
            INSTANCE,
            PROFILE,
            id,
            INSTANCE,
            keccak256(abi.encode(keccak256("METIS_OPENINGS_V1"), positions)),
            PROFILE,
            parent,
            post
        );
        bytes memory proof = abi.encode(keccak256(abi.encode(values)));
        verifier.pin(abi.encode(values), proof);
        bytes memory data =
            abi.encodeCall(L1Settlement.acceptRange, (manifest, cover, opens, values.historyCheckpointID, post, proof));
        assertEq(data.length, 30724);
        gasSpent = _execute(data);
        assertEq(registry.latestAcceptedHeight(), post.consensusHeight);
    }

    function _execute(bytes memory data) private returns (uint64) {
        executeSigned(PROVER_KEY, address(registry), data, CALL_GAS);
        return vm.lastFrameGas().gasTotalUsed;
    }
}

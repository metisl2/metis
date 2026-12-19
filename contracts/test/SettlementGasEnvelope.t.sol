// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Vm} from "forge-std/Vm.sol";
import {SignedTransaction} from "./SignedTransaction.sol";
import {TransparentUpgradeableProxy} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {L1Settlement} from "../contracts/l1/L1Settlement.sol";
import {HistoryRegistry} from "../contracts/l1/HistoryRegistry.sol";
import {DevelopmentProofFixtures} from "../contracts/dev/l1/DevelopmentProofFixtures.sol";
import {packRange} from "../contracts/l1/BatchManifest.sol";
import {
    StateAnchor,
    OutboxCheckpoint,
    SettlementPublicValues,
    SettlementClaim,
    batchCommitment,
    rangePublicationCommitment
} from "../contracts/l1/SettlementRange.sol";

/// @dev Checks settlement gas limits under Osaka and Amsterdam.
contract SettlementGasEnvelopeTest is SignedTransaction {
    bytes32 private constant NETWORK = keccak256("network");
    bytes32 private constant INSTANCE = keccak256("instance");
    bytes32 private constant CONFIG_HASH = 0x6310a9012f0404be5b512c196e2b11917bac7ea60a433482d64c5ade016cc552;
    bytes32 private constant INITIAL = keccak256("initial");
    bytes32 private constant EPOCH = keccak256("epoch");
    uint256 private constant PROVER_KEY = 1;
    uint32 private constant MAX_BATCHES = 64;
    uint256 private constant CALL_GAS = 13_000_000;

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
        assertEq(CALL_GAS + 12 * uint256(2692), 13_032_304);
        assertLt(uint256(13_032_304), 1 << 24);
    }

    /// forge-config: default.isolate = true
    function testMaximumSettlementTransactionOsaka() external {
        _run("osaka");
    }

    /// forge-config: default.isolate = true
    function testMaximumSettlementTransactionAmsterdam() external {
        _run("amsterdam");
    }

    function _run(string memory fork) private {
        vm.setEvmVersion(fork);
        assertTrue(vm.isIsolateMode());
        // Each path runs once signed and once as an isolated proxy call with the same calldata.
        vm.expectCall(address(0x0a), bytes(""), uint64(0));
        vm.fee(0);
        vm.deal(vm.addr(PROVER_KEY), 1 ether);
        HistoryRegistry history = new HistoryRegistry(NETWORK, INSTANCE, type(uint64).max, 32, 1);
        verifier = new DevelopmentProofFixtures();
        L1Settlement implementation = new L1Settlement(history, INITIAL, true);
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
                            1,
                            L1Settlement.ProofApproval(verifier, CONFIG_HASH),
                            0,
                            L1Settlement.GenesisAnchor(NETWORK, CONFIG_HASH, INSTANCE, CONFIG_HASH)
                        )
                    )
                )
            )
        );
        registry.setProver(vm.addr(PROVER_KEY), true);
        vm.store(address(history), keccak256(abi.encode(CONFIG_HASH, uint256(0))), bytes32(uint256(1)));
        assertEq(history.checkpointVersions(CONFIG_HASH), 1);

        Path[9] memory cases = [
            Path(0, 0, 0, 0, false),
            Path(0, 1, 0, 0, false),
            Path(0, 1, 0, INITIAL, false),
            Path(5, 5, 0, 0, false),
            Path(5, 6, 0, 0, false),
            Path(5, 6, 0, INITIAL, false),
            Path(5, 5, INITIAL, INITIAL, false),
            Path(5, 6, INITIAL, INITIAL, false),
            Path(5, 6, INITIAL, INITIAL, true)
        ];
        uint64 peak;
        uint256 peakTransaction;
        for (uint256 i; i < cases.length; ++i) {
            uint256 snapshot = vm.snapshotState();
            (uint64 used, uint256 total) = _acceptMaximum(cases[i]);
            if (total > peakTransaction) peakTransaction = total;
            if (used > peak) peak = used;
            assertTrue(vm.revertToState(snapshot));
        }
        emit log_named_uint("maximum frame execution gas", peak);
        emit log_named_uint("maximum transaction gas", peakTransaction);
    }

    function _acceptMaximum(Path memory path) private returns (uint64 frameGas, uint256 totalGas) {
        uint64 parentH = path.parentE == 0 ? 0 : path.parentE + 3;
        if (parentH != 0) {
            // Seed a previously accepted parent. The real proxy must read and verify the complete anchor.
            vm.store(address(registry), bytes32(uint256(4)), bytes32(uint256(parentH)));
            uint256 base = uint256(keccak256(abi.encode(parentH, uint256(12))));
            bytes32[12] memory record = [
                NETWORK,
                CONFIG_HASH,
                bytes32(uint256(parentH)),
                NETWORK,
                CONFIG_HASH,
                bytes32(uint256(path.parentE)),
                INSTANCE,
                CONFIG_HASH,
                bytes32(uint256(path.parentDomain == 0 ? 0 : 1)),
                path.parentDomain,
                path.parentDomain == 0 ? bytes32(0) : EPOCH,
                bytes32(uint256(path.parentDomain == 0 ? 0 : 3))
            ];
            for (uint256 i; i < 12; ++i) vm.store(address(registry), bytes32(base + i), record[i]);
        }
        StateAnchor memory parent = registry.currentAnchor();
        StateAnchor memory post = registry.currentAnchor();
        post.consensusHeight = parentH + MAX_BATCHES;
        post.consensusBlockID = keccak256("next block");
        post.consensusStateRoot = keccak256("next CL");
        post.executionHeight = path.postE;
        if (path.postE != path.parentE) {
            post.executionBlockHash = keccak256("next EL");
            post.executionStateRoot = keccak256("next state");
        }
        if (path.postDomain != 0) post.outbox = OutboxCheckpoint(true, path.postDomain, EPOCH, path.increment ? 4 : 3);
        // Every ID opens a distinct cold mapping slot. Blob count no longer changes calldata.
        bytes32[] memory ids = new bytes32[](MAX_BATCHES);
        uint256[] memory masks = new uint256[](MAX_BATCHES);
        for (uint256 i; i < MAX_BATCHES; ++i) {
            ids[i] = keccak256(abi.encode("batch", i));
            masks[i] = (uint256(1) << 133) - 1;
            vm.store(address(registry), keccak256(abi.encode(ids[i], uint256(10))), bytes32(masks[i]));
        }
        bytes32 range = packRange(parentH + 1, post.consensusHeight, 999, 999);
        SettlementClaim memory claim = SettlementClaim(ids, range, INSTANCE, CONFIG_HASH, post);
        SettlementPublicValues memory values = SettlementPublicValues(
            NETWORK,
            INSTANCE,
            CONFIG_HASH,
            registry.scheduleCommitments(1),
            batchCommitment(ids),
            INSTANCE,
            rangePublicationCommitment(range, masks),
            CONFIG_HASH,
            parent,
            post
        );
        bytes memory proof = abi.encode(keccak256(abi.encode(values)));
        verifier.pin(abi.encode(values), proof);
        bytes memory data = abi.encodeCall(L1Settlement.acceptRange, (CONFIG_HASH, claim, proof));
        assertEq(data.length, 2692);

        // executeTransaction exposes the implementation frame under the proxy's DELEGATECALL.
        uint256 snapshot = vm.snapshotState();
        executeSigned(PROVER_KEY, address(registry), data, CALL_GAS);
        frameGas = vm.lastFrameGas().gasTotalUsed;
        assertEq(registry.latestAcceptedHeight(), post.consensusHeight);
        assertTrue(vm.revertToState(snapshot));

        // Isolation measures the entire transaction, including intrinsic, proxy and state gas.
        vm.prank(vm.addr(PROVER_KEY));
        (bool success,) = address(registry).call{gas: CALL_GAS}(data);
        Vm.Gas memory transaction = vm.lastFrameGas();
        assertTrue(success);
        assertEq(registry.latestAcceptedHeight(), post.consensusHeight);
        assertEq(transaction.gasLimit, CALL_GAS);
        assertEq(transaction.gasRefunded, 0);
        totalGas = CALL_GAS - transaction.gasRemaining;
        assertEq(int256(totalGas), int256(uint256(transaction.gasTotalUsed)) + transaction.gasStateUsed);
        assertGt(totalGas, frameGas);
        assertLe(totalGas, CALL_GAS);
    }
}

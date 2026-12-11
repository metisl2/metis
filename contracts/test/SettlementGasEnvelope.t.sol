// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {SignedTransaction} from "./SignedTransaction.sol";
import {TransparentUpgradeableProxy} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {L1Settlement} from "../contracts/l1/L1Settlement.sol";
import {HistoryRegistry} from "../contracts/l1/HistoryRegistry.sol";
import {DevelopmentProofFixtures} from "../contracts/dev/l1/DevelopmentProofFixtures.sol";
import {
    StateAnchor,
    OutboxCheckpoint,
    SettlementClaim,
    ProofConfig,
    GENESIS_PROOF_CONFIG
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
    uint256 private constant CALL_GAS = 2_000_000;
    /// @dev The contract does not bound the Batches of one settlement. Each adds one calldata word, one storage read,
    ///      one hash and one word of event data; the envelope is measured for this many.
    uint256 private constant SETTLED_BATCHES = 64;
    uint256 private constant CALLDATA_BYTES = 4 + 3 * 32 + 13 * 32 + 32 + SETTLED_BATCHES * 32 + 32 + 32;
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
        assertEq(CALL_GAS + 12 * CALLDATA_BYTES, 2_031_920);
        assertLt(uint256(2_031_920), 1 << 24);
    }

    function testMaximumSettlementTransactionOsaka() external {
        vm.expectCall(address(0x0a), bytes(""), 0);
        _run("osaka", true);
        _run("osaka", false);
    }

    function testMaximumSettlementTransactionAmsterdam() external {
        vm.expectCall(address(0x0a), bytes(""), 0);
        _run("amsterdam", true);
        _run("amsterdam", false);
    }

    function proofConfig() private pure returns (ProofConfig memory) {
        return ProofConfig(
            keccak256("aggregation vkey"),
            keccak256("range vkey"),
            keccak256("da vkey"),
            keccak256("signature vkey"),
            keccak256("rollup config")
        );
    }

    function initializer(L1Settlement.SourceProfileRange[] memory profiles) private view returns (bytes memory) {
        return abi.encodeCall(
            L1Settlement.initialize,
            (
                address(this),
                NETWORK,
                INSTANCE,
                PROFILE,
                profiles,
                L1Settlement.GenesisAnchor(NETWORK, PROFILE, INSTANCE, PROFILE),
                proofConfig()
            )
        );
    }

    function _run(string memory fork, bool scheduled) private {
        vm.setEvmVersion(fork);
        vm.fee(0);
        vm.deal(vm.addr(PROVER_KEY), 1 ether);
        HistoryRegistry history = new HistoryRegistry(NETWORK, INSTANCE, PROFILE, type(uint64).max, 32);
        verifier = new DevelopmentProofFixtures();
        L1Settlement implementation = new L1Settlement(
            history, address(verifier), INITIAL, scheduled ? NEXT : bytes32(0), scheduled ? ACTIVATION : 0, 0
        );
        L1Settlement.SourceProfileRange[] memory profiles = new L1Settlement.SourceProfileRange[](1);
        profiles[0] = L1Settlement.SourceProfileRange(1, PROFILE);
        registry = L1Settlement(
            address(new TransparentUpgradeableProxy(address(implementation), address(this), initializer(profiles)))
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
            uint256 base = uint256(keccak256(abi.encode(parentH, uint256(12))));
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
        // A settlement of several Batches: the call names each by its ID.
        bytes32[] memory batches = new bytes32[](SETTLED_BATCHES);
        for (uint256 i; i < SETTLED_BATCHES; ++i) {
            batches[i] = keccak256(abi.encode("batch", i));
            // Registered, as `publishDA` leaves a Batch: a nonzero bitmap, read cold by the settlement.
            vm.store(
                address(registry),
                keccak256(abi.encode(batches[i], registry.PUBLISHED_BITMAP_SLOT())),
                bytes32(uint256(1))
            );
        }
        SettlementClaim memory claim = SettlementClaim(batches, INSTANCE, PROFILE, post);
        bytes memory values = registry.proofPublicValues(GENESIS_PROOF_CONFIG, claim);
        bytes memory proof = abi.encode(keccak256(values));
        verifier.pin(values, proof);
        bytes memory data = abi.encodeCall(L1Settlement.acceptRange, (GENESIS_PROOF_CONFIG, claim, proof));
        assertEq(data.length, CALLDATA_BYTES);
        gasSpent = _execute(data);
        assertEq(registry.latestAcceptedHeight(), post.consensusHeight);
    }

    function _execute(bytes memory data) private returns (uint64) {
        executeSigned(PROVER_KEY, address(registry), data, CALL_GAS);
        return vm.lastFrameGas().gasTotalUsed;
    }
}

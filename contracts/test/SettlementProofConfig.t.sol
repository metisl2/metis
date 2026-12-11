// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Test} from "forge-std/Test.sol";
import {ProxyAdmin} from "@openzeppelin/contracts/proxy/transparent/ProxyAdmin.sol";
import {
    TransparentUpgradeableProxy,
    ITransparentUpgradeableProxy
} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {ERC1967Utils} from "@openzeppelin/contracts/proxy/ERC1967/ERC1967Utils.sol";
import {IZKMVerifierWithHash} from "@zkm-contracts/IZKMVerifier.sol";
import {HistoryRegistry} from "../contracts/l1/HistoryRegistry.sol";
import {L1Settlement} from "../contracts/l1/L1Settlement.sol";
import {
    SettlementProgram,
    settlementProgramCommitment,
    productionSettlementProfile,
    settlementInstanceID
} from "../contracts/l1/SettlementProfile.sol";
import {
    AcceptedRecord,
    ProofConfig,
    SettlementProofValues,
    SettlementClaim,
    StateAnchor,
    OutboxCheckpoint,
    RollupConfig,
    rollupConfigHash,
    childProgramsCommitment,
    isValidProofConfig,
    GENESIS_PROOF_CONFIG,
    ZIREN_CHILD_PROGRAMS_TAG,
    ZIREN_JOURNAL_SCHEMA
} from "../contracts/l1/SettlementRange.sol";

/// @dev Stands in for a Ziren verifier: accepts exactly the pinned (key, values, proof) triples.
contract PinnedZirenVerifier is IZKMVerifierWithHash {
    mapping(bytes32 => bool) private pinned;

    function pin(bytes32 key, bytes calldata values, bytes calldata proof) external {
        pinned[keccak256(abi.encode(key, values, proof))] = true;
    }

    function VERIFIER_HASH() external pure returns (bytes32) {
        return keccak256("verifier key");
    }

    function verifyProof(bytes32 key, bytes calldata values, bytes calldata proof) external view {
        require(pinned[keccak256(abi.encode(key, values, proof))], "invalid proof");
    }
}

/// @dev Checks the proof configuration of a production settlement: the values the proof commits, the genesis
///      program commitment, and a new configuration approved on the upgrade path.
contract SettlementProofConfigTest is Test {
    bytes32 private constant AGGREGATION = keccak256("aggregation vkey");
    bytes32 private constant RANGE = bytes32(uint256(9));
    bytes32 private constant DA = bytes32(uint256(10));
    bytes32 private constant SIGNATURE = bytes32(uint256(11));
    bytes32 private constant ROLLUP = bytes32(uint256(8));
    bytes32 private constant NETWORK = keccak256("network");
    bytes32 private constant GENESIS = keccak256("ethereum genesis");
    address private constant UPGRADE_OWNER = address(0x2345);

    PinnedZirenVerifier private zkm = new PinnedZirenVerifier();

    function genesisConfig() private pure returns (ProofConfig memory) {
        return ProofConfig(AGGREGATION, RANGE, DA, SIGNATURE, ROLLUP);
    }

    function program(ProofConfig memory c) private view returns (bytes32) {
        return settlementProgramCommitment(
            SettlementProgram(
                c.aggregationVkey,
                keccak256(
                    abi.encode(
                        ZIREN_CHILD_PROGRAMS_TAG,
                        c.rangeVkeyCommitment,
                        c.daVkeyCommitment,
                        c.signatureVkeyCommitment,
                        c.rollupConfigHash
                    )
                ),
                zkm.VERIFIER_HASH(),
                ZIREN_JOURNAL_SCHEMA
            )
        );
    }

    function vectorAnchor(uint64 height, uint256 base, uint64 count) private pure returns (StateAnchor memory a) {
        a.consensusHeight = height;
        a.consensusBlockID = bytes32(base);
        a.consensusStateRoot = bytes32(base + 1);
        a.executionHeight = height - 1;
        a.executionBlockHash = bytes32(base + 2);
        a.executionStateRoot = bytes32(base + 3);
        a.outbox = OutboxCheckpoint(true, bytes32(base + 4), bytes32(base + 5), count);
    }

    /// @dev `SettlementProofValues` encodes as the aggregation program's public values. The vector is pinned in the
    ///      program's own tests.
    function testProofValuesMatchAggregationProgram() public pure {
        bytes memory values = abi.encode(
            SettlementProofValues(
                bytes32(uint256(1)),
                bytes32(uint256(2)),
                address(6),
                bytes32(uint256(3)),
                bytes32(uint256(4)),
                bytes32(uint256(5)),
                bytes32(uint256(7)),
                ROLLUP,
                RANGE,
                DA,
                SIGNATURE,
                vectorAnchor(100, 17, 7),
                vectorAnchor(130, 33, 9)
            )
        );
        assertEq(values.length, 992);
        assertEq(keccak256(values), 0x61d0513c90e093246341a279151f3d33e4135df6bd9f7d07b9b2f2c4115778af);
    }

    function testProofConfigValidityAndChildCommitment() public pure {
        ProofConfig memory c = genesisConfig();
        assertTrue(isValidProofConfig(c));
        assertEq(
            childProgramsCommitment(c), keccak256(abi.encode(ZIREN_CHILD_PROGRAMS_TAG, RANGE, DA, SIGNATURE, ROLLUP))
        );
        bytes32[5] memory values = [AGGREGATION, RANGE, DA, SIGNATURE, ROLLUP];
        for (uint256 i; i < values.length; ++i) {
            bytes32 kept = values[i];
            values[i] = 0;
            assertFalse(isValidProofConfig(ProofConfig(values[0], values[1], values[2], values[3], values[4])));
            values[i] = kept;
        }
    }

    function slotAddress(address proxy, bytes32 slot) private view returns (address) {
        return address(uint160(uint256(vm.load(proxy, slot))));
    }

    function acceptedRecord(L1Settlement settlement, uint64 height) private view returns (bytes memory) {
        (AcceptedRecord memory record, bytes32 id) = settlement.readAcceptedRecord(height);
        return abi.encode(record, id);
    }

    HistoryRegistry private history;
    L1Settlement private implementation;
    L1Settlement private registry;
    bytes32 private profile;
    bytes32 private constant CHECKPOINT = keccak256("checkpoint");

    function schedule() private pure returns (L1Settlement.SourceProfileRange[] memory s) {
        s = new L1Settlement.SourceProfileRange[](1);
        s[0] = L1Settlement.SourceProfileRange(1, keccak256("source profile"));
    }

    /// @dev Initializer call for a proxy at `proxy` with a genesis proof configuration.
    function initializer(address proxy, ProofConfig memory config) private view returns (bytes memory) {
        return abi.encodeCall(
            L1Settlement.initialize,
            (
                address(this),
                NETWORK,
                settlementInstanceID(block.chainid, GENESIS, proxy),
                profile,
                schedule(),
                L1Settlement.GenesisAnchor(NETWORK, NETWORK, NETWORK, NETWORK),
                config
            )
        );
    }

    /// @dev A production settlement whose profile commits to the genesis proof configuration and the verifier.
    function setUp() public {
        history = new HistoryRegistry(GENESIS, keccak256("history"), keccak256("profile"), 10, 32);
        profile = productionSettlementProfile(
            NETWORK,
            keccak256(abi.encode(keccak256("METIS_SOURCE_PROFILE_SCHEDULE_V1"), schedule())),
            1,
            history,
            program(genesisConfig())
        );
        implementation = new L1Settlement(history, address(zkm), 0, 0, 0, program(genesisConfig()));
        address predicted = vm.computeCreateAddress(address(this), vm.getNonce(address(this)));
        bytes memory init = initializer(predicted, genesisConfig());
        registry = L1Settlement(address(new TransparentUpgradeableProxy(address(implementation), UPGRADE_OWNER, init)));
        registry.setProver(address(this), true);
        vm.mockCall(address(history), abi.encodeCall(history.registered, (CHECKPOINT)), abi.encode(true));
    }

    /// @dev The program commitment binds every value of the genesis configuration.
    function testProductionInitializerRequiresCommittedGenesisConfiguration() public {
        for (uint256 i; i < 5; ++i) {
            ProofConfig memory other = genesisConfig();
            if (i == 0) other.aggregationVkey = keccak256("other");
            if (i == 1) other.rangeVkeyCommitment = keccak256("other");
            if (i == 2) other.daVkeyCommitment = keccak256("other");
            if (i == 3) other.signatureVkeyCommitment = keccak256("other");
            if (i == 4) other.rollupConfigHash = keccak256("other");
            bytes memory init = initializer(vm.computeCreateAddress(address(this), vm.getNonce(address(this))), other);
            vm.expectRevert(L1Settlement.InvalidRange.selector);
            new TransparentUpgradeableProxy(address(implementation), UPGRADE_OWNER, init);
        }
        assertEq(registry.settlementProgram(), program(genesisConfig()));
        assertEq(registry.currentProofConfig(), GENESIS_PROOF_CONFIG);
        assertEq(abi.encode(registry.proofConfigs(GENESIS_PROOF_CONFIG)), abi.encode(genesisConfig()));
    }

    function claimAt(uint64 height) private returns (SettlementClaim memory) {
        StateAnchor memory post = registry.currentAnchor();
        post.consensusHeight = height;
        post.consensusBlockID = keccak256(abi.encode("H", height));
        post.consensusStateRoot = keccak256(abi.encode("CL", height));
        bytes32[] memory batches = new bytes32[](2);
        batches[0] = keccak256(abi.encode("first batch", height));
        batches[1] = keccak256(abi.encode("second batch", height));
        // Registered, as `publishDA` leaves a Batch: a nonzero bitmap.
        for (uint256 i; i < batches.length; ++i) {
            vm.store(
                address(registry),
                keccak256(abi.encode(batches[i], registry.PUBLISHED_BITMAP_SLOT())),
                bytes32(uint256(1))
            );
        }
        return SettlementClaim(batches, keccak256(abi.encode("replays", height)), CHECKPOINT, post);
    }

    /// @dev `acceptRange` verifies under the named configuration's aggregation key, over values the settlement
    ///      builds itself.
    function testProductionSettlementVerifiesUnderGenesisConfiguration() public {
        SettlementClaim memory claim = claimAt(2);
        bytes memory values = registry.proofPublicValues(GENESIS_PROOF_CONFIG, claim);
        SettlementProofValues memory c = abi.decode(values, (SettlementProofValues));
        assertEq(c.settlement, address(registry));
        assertEq(c.profile, profile);
        assertEq(c.instance, registry.settlementInstance());
        assertEq(c.rollupConfigHash, ROLLUP);
        assertEq(c.rangeVkeyCommitment, RANGE);
        assertEq(c.daVkeyCommitment, DA);
        assertEq(c.signatureVkeyCommitment, SIGNATURE);

        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(GENESIS_PROOF_CONFIG, claim, hex"aa");
        // The right values under another program key.
        zkm.pin(keccak256("other aggregation vkey"), values, hex"aa");
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(GENESIS_PROOF_CONFIG, claim, hex"aa");
        zkm.pin(AGGREGATION, values, hex"aa");
        claim.replay = keccak256("other replays");
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(GENESIS_PROOF_CONFIG, claim, hex"aa");
        claim = claimAt(2);
        registry.acceptRange(GENESIS_PROOF_CONFIG, claim, hex"aa");
        assertEq(registry.latestAcceptedHeight(), 2);
    }

    function accept(bytes32 name, bytes32 key, uint64 height, bytes memory proof) private {
        SettlementClaim memory claim = claimAt(height);
        zkm.pin(key, registry.proofPublicValues(name, claim), proof);
        registry.acceptRange(name, claim, proof);
    }

    /// @dev A Ziren upgrade: new program keys, approved under a new name through `upgradeAndCall` with the
    ///      implementation left in place. The implementation, the profile, the published Batches and the Accepted
    ///      records do not change. A proof under the previous configuration is accepted until its retirement
    ///      time and rejected from then on.
    function testApprovingConfigurationKeepsImplementationProfileAndRecords() public {
        accept(GENESIS_PROOF_CONFIG, AGGREGATION, 2, hex"aa");
        bytes32 name = keccak256("ziren 2");
        ProofConfig memory next =
            ProofConfig(keccak256("next aggregation vkey"), keccak256("next range"), DA, SIGNATURE, ROLLUP);
        uint64 retiresAt = uint64(vm.getBlockTimestamp() + 7 days);
        bytes32 published = keccak256("published batch");
        vm.store(address(registry), keccak256(abi.encode(published, uint256(10))), bytes32(uint256(7)));
        bytes memory recordBefore = acceptedRecord(registry, 2);
        bytes32 codeHash = address(implementation).codehash;

        ProxyAdmin admin = ProxyAdmin(slotAddress(address(registry), ERC1967Utils.ADMIN_SLOT));
        vm.prank(UPGRADE_OWNER);
        admin.upgradeAndCall(
            ITransparentUpgradeableProxy(address(registry)),
            address(implementation),
            abi.encodeCall(L1Settlement.approveProofConfig, (name, next, retiresAt))
        );
        assertEq(slotAddress(address(registry), ERC1967Utils.IMPLEMENTATION_SLOT), address(implementation));
        assertEq(address(implementation).codehash, codeHash);
        assertEq(registry.settlementProfile(), profile);
        assertEq(vm.load(address(registry), bytes32(uint256(7))), profile);
        assertEq(registry.settlementProgram(), program(genesisConfig()));
        assertEq(registry.publishedBitmap(published), 7);
        assertEq(acceptedRecord(registry, 2), recordBefore);
        assertEq(registry.latestAcceptedHeight(), 2);
        assertEq(registry.currentProofConfig(), name);
        assertEq(registry.previousProofConfig(), GENESIS_PROOF_CONFIG);

        // A proof under the new configuration is not one under the previous name.
        SettlementClaim memory claim = claimAt(3);
        zkm.pin(next.aggregationVkey, registry.proofPublicValues(name, claim), hex"bb");
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(GENESIS_PROOF_CONFIG, claim, hex"bb");
        // It settles under its own key, and its record carries the same profile.
        registry.acceptRange(name, claim, hex"bb");
        (AcceptedRecord memory record,) = registry.readAcceptedRecord(3);
        assertEq(record.settlementProfileID, profile);
        assertEq(acceptedRecord(registry, 2), recordBefore);

        // A proof in flight under the previous configuration is accepted until its retirement time.
        claim = claimAt(4);
        zkm.pin(AGGREGATION, registry.proofPublicValues(GENESIS_PROOF_CONFIG, claim), hex"cc");
        uint256 snapshot = vm.snapshotState();
        vm.warp(retiresAt - 1);
        registry.acceptRange(GENESIS_PROOF_CONFIG, claim, hex"cc");
        assertEq(registry.latestAcceptedHeight(), 4);
        vm.revertToState(snapshot);
        // From then on it is rejected.
        vm.warp(retiresAt);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(GENESIS_PROOF_CONFIG, claim, hex"cc");
        assertEq(registry.latestAcceptedHeight(), 3);
    }

    function reject(bytes32 name, SettlementClaim memory claim, bytes memory proof) private {
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(name, claim, proof);
        assertEq(registry.latestAcceptedHeight(), 0);
    }

    /// @dev The contract fills in its own network, instance, address, profile and parent anchor and the named
    ///      configuration's values: a proof that commits others is rejected, whatever the prover submits.
    function testRangeProofBindsSettlementIdentityProgramKeysAndRollupConfig() public {
        SettlementClaim memory claim = claimAt(1);
        bytes memory values = registry.proofPublicValues(GENESIS_PROOF_CONFIG, claim);
        // One word of each field the claim does not carry: network, instance, settlement, profile, rollup
        // configuration, range, DA and Signature keys, and the parent's consensus state root.
        uint8[9] memory words = [0, 1, 2, 3, 7, 8, 9, 10, 13];
        for (uint256 i; i < words.length; ++i) {
            bytes memory other = bytes.concat(values);
            other[uint256(words[i]) * 32 + 31] ^= 0x01;
            zkm.pin(AGGREGATION, other, hex"aa");
            reject(GENESIS_PROOF_CONFIG, claim, hex"aa");
        }
        // The address is the proxy's, whose storage holds the publications the proof read; not the
        // implementation's.
        SettlementProofValues memory c = abi.decode(values, (SettlementProofValues));
        assertEq(c.parent.consensusStateRoot, NETWORK);
        c.settlement = address(implementation);
        zkm.pin(AGGREGATION, abi.encode(c), hex"aa");
        reject(GENESIS_PROOF_CONFIG, claim, hex"aa");
        // The bare claim values without the settlement's additions.
        zkm.pin(AGGREGATION, abi.encode(c.network, c.instance, c.profile, claim, c.parent), hex"aa");
        reject(GENESIS_PROOF_CONFIG, claim, hex"aa");

        zkm.pin(AGGREGATION, values, hex"aa");
        registry.acceptRange(GENESIS_PROOF_CONFIG, claim, hex"aa");
        assertEq(registry.latestAcceptedHeight(), 1);
    }

    /// @dev Call the settlement on the protected upgrade path: the upgrade owner has the proxy admin upgrade to
    ///      the implementation already in place, with the call as data.
    function onUpgradePath(bytes memory data) private {
        ProxyAdmin admin = ProxyAdmin(slotAddress(address(registry), ERC1967Utils.ADMIN_SLOT));
        vm.prank(UPGRADE_OWNER);
        admin.upgradeAndCall(ITransparentUpgradeableProxy(address(registry)), address(implementation), data);
    }

    function nextConfig() private pure returns (ProofConfig memory) {
        return ProofConfig(
            keccak256("aggregation vkey 2"),
            keccak256("range vkey 2"),
            keccak256("da vkey 2"),
            keccak256("signature vkey 2"),
            keccak256("rollup 2")
        );
    }

    /// @dev Only the protected upgrade path approves and retires configurations; the Owner cannot.
    function testOnlyUpgradePathManagesProofConfigs() public {
        bytes32 name = keccak256("v2");
        uint64 retiresAt = uint64(vm.getBlockTimestamp() + 7 days);
        // Not the Owner, which this test is, nor the upgrade owner directly: only the proxy admin, and it only by
        // an upgrade call.
        assertEq(registry.owner(), address(this));
        vm.expectRevert(L1Settlement.Unauthorized.selector);
        registry.approveProofConfig(name, nextConfig(), retiresAt);
        vm.expectRevert(L1Settlement.Unauthorized.selector);
        registry.retireProofConfig(GENESIS_PROOF_CONFIG, retiresAt);
        vm.prank(UPGRADE_OWNER);
        vm.expectRevert(L1Settlement.Unauthorized.selector);
        registry.approveProofConfig(name, nextConfig(), retiresAt);
        // The upgrade owner is the owner of the proxy admin, not of the settlement.
        ProxyAdmin admin = ProxyAdmin(slotAddress(address(registry), ERC1967Utils.ADMIN_SLOT));
        bytes memory approve = abi.encodeCall(L1Settlement.approveProofConfig, (name, nextConfig(), retiresAt));
        vm.expectRevert(abi.encodeWithSignature("OwnableUnauthorizedAccount(address)", address(this)));
        admin.upgradeAndCall(ITransparentUpgradeableProxy(address(registry)), address(implementation), approve);

        // The name nonzero and never approved; every value nonzero; a retirement time for the replaced one.
        vm.expectRevert(L1Settlement.InvalidProofConfig.selector);
        onUpgradePath(abi.encodeCall(L1Settlement.approveProofConfig, (0, nextConfig(), retiresAt)));
        vm.expectRevert(L1Settlement.InvalidProofConfig.selector);
        onUpgradePath(abi.encodeCall(L1Settlement.approveProofConfig, (GENESIS_PROOF_CONFIG, nextConfig(), retiresAt)));
        vm.expectRevert(L1Settlement.InvalidProofConfig.selector);
        onUpgradePath(abi.encodeCall(L1Settlement.approveProofConfig, (name, nextConfig(), 0)));
        for (uint256 i; i < 5; ++i) {
            ProofConfig memory config = nextConfig();
            if (i == 0) config.aggregationVkey = 0;
            if (i == 1) config.rangeVkeyCommitment = 0;
            if (i == 2) config.daVkeyCommitment = 0;
            if (i == 3) config.signatureVkeyCommitment = 0;
            if (i == 4) config.rollupConfigHash = 0;
            vm.expectRevert(L1Settlement.InvalidProofConfig.selector);
            onUpgradePath(abi.encodeCall(L1Settlement.approveProofConfig, (name, config, retiresAt)));
        }
        // Only the current or the previous configuration is retired, at a nonzero time.
        vm.expectRevert(L1Settlement.InvalidProofConfig.selector);
        onUpgradePath(abi.encodeCall(L1Settlement.retireProofConfig, (name, retiresAt)));
        vm.expectRevert(L1Settlement.InvalidProofConfig.selector);
        onUpgradePath(abi.encodeCall(L1Settlement.retireProofConfig, (0, retiresAt)));
        vm.expectRevert(L1Settlement.InvalidProofConfig.selector);
        onUpgradePath(abi.encodeCall(L1Settlement.retireProofConfig, (GENESIS_PROOF_CONFIG, 0)));

        // A name never approved has no public values and settles nothing.
        assertEq(registry.currentProofConfig(), GENESIS_PROOF_CONFIG);
        assertEq(registry.previousProofConfig(), 0);
        SettlementClaim memory claim = claimAt(1);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.proofPublicValues(name, claim);
        reject(name, claim, hex"aa");

        vm.expectEmit(address(registry));
        emit L1Settlement.ProofConfigRetired(GENESIS_PROOF_CONFIG, retiresAt);
        vm.expectEmit(address(registry));
        emit L1Settlement.ProofConfigApproved(name, nextConfig());
        onUpgradePath(approve);
        assertEq(registry.currentProofConfig(), name);
        assertEq(registry.previousProofConfig(), GENESIS_PROOF_CONFIG);
        assertEq(registry.proofConfigRetiresAt(GENESIS_PROOF_CONFIG), retiresAt);
        assertEq(registry.proofConfigRetiresAt(name), 0);
        assertEq(abi.encode(registry.proofConfigs(name)), abi.encode(nextConfig()));
    }

    /// @dev At most two configurations are accepted, each until its retirement time, and a retired name stays
    ///      retired.
    function testProofConfigRetirement() public {
        bytes32 name = keccak256("v2");
        uint64 retiresAt = uint64(vm.getBlockTimestamp() + 7 days);
        onUpgradePath(abi.encodeCall(L1Settlement.approveProofConfig, (name, nextConfig(), retiresAt)));
        SettlementClaim memory claim = claimAt(1);
        bytes memory old = registry.proofPublicValues(GENESIS_PROOF_CONFIG, claim);
        zkm.pin(AGGREGATION, old, hex"aa");

        // A third approval retires the oldest at once, whatever its time was.
        uint256 snapshot = vm.snapshotState();
        bytes32 third = keccak256("v3");
        uint64 later = retiresAt + 30 days;
        vm.expectEmit(address(registry));
        emit L1Settlement.ProofConfigRetired(GENESIS_PROOF_CONFIG, uint64(vm.getBlockTimestamp()));
        onUpgradePath(abi.encodeCall(L1Settlement.approveProofConfig, (third, nextConfig(), later)));
        assertEq(registry.currentProofConfig(), third);
        assertEq(registry.previousProofConfig(), name);
        assertEq(registry.proofConfigRetiresAt(name), later);
        assertEq(registry.proofConfigs(GENESIS_PROOF_CONFIG).aggregationVkey, 0);
        reject(GENESIS_PROOF_CONFIG, claim, hex"aa");
        // It cannot be brought back.
        vm.expectRevert(L1Settlement.InvalidProofConfig.selector);
        onUpgradePath(abi.encodeCall(L1Settlement.retireProofConfig, (GENESIS_PROOF_CONFIG, later)));
        vm.revertToState(snapshot);

        // From its retirement time on a configuration reads as all zero and settles nothing, and its name cannot
        // be approved again.
        vm.warp(retiresAt);
        assertEq(registry.proofConfigs(GENESIS_PROOF_CONFIG).aggregationVkey, 0);
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.proofPublicValues(GENESIS_PROOF_CONFIG, claim);
        reject(GENESIS_PROOF_CONFIG, claim, hex"aa");
        vm.expectRevert(L1Settlement.InvalidProofConfig.selector);
        onUpgradePath(abi.encodeCall(L1Settlement.approveProofConfig, (GENESIS_PROOF_CONFIG, nextConfig(), retiresAt)));

        // The current one has no retirement time. A time that has passed withdraws it at once.
        vm.warp(uint256(retiresAt) + 3650 days);
        bytes memory values = registry.proofPublicValues(name, claim);
        zkm.pin(nextConfig().aggregationVkey, values, hex"bb");
        snapshot = vm.snapshotState();
        onUpgradePath(abi.encodeCall(L1Settlement.retireProofConfig, (name, 1)));
        reject(name, claim, hex"bb");
        vm.revertToState(snapshot);
        // The retirement time of the previous one can be moved: later brings it back while it is the previous one.
        snapshot = vm.snapshotState();
        onUpgradePath(abi.encodeCall(L1Settlement.retireProofConfig, (GENESIS_PROOF_CONFIG, retiresAt + 3650 days + 1)));
        registry.acceptRange(GENESIS_PROOF_CONFIG, claim, hex"aa");
        assertEq(registry.latestAcceptedHeight(), 1);
        vm.revertToState(snapshot);

        registry.acceptRange(name, claim, hex"bb");
        assertEq(registry.latestAcceptedHeight(), 1);
        assertEq(slotAddress(address(registry), ERC1967Utils.IMPLEMENTATION_SLOT), address(implementation));
        assertEq(registry.settlementProfile(), profile);
    }

    function testRollupConfigHashVectors() public pure {
        RollupConfig memory c = RollupConfig({
            instance: bytes32(uint256(0x1111111111111111111111111111111111111111111111111111111111111111)),
            chainId: 1088,
            executionProfile: bytes32(uint256(0x2222222222222222222222222222222222222222222222222222222222222222)),
            hubUpgrades: [uint64(5), 9],
            executionGenesis: 7,
            hasOutbox: true,
            outboxInitial: bytes32(uint256(0x3333333333333333333333333333333333333333333333333333333333333333)),
            hasSuccessor: true,
            successorActivationE: 20,
            successorDomain: bytes32(uint256(0x4444444444444444444444444444444444444444444444444444444444444444)),
            authority: '{"genesis":"0x01"}'
        });
        bytes32 full = 0x1852e2bb220d243d2d3c025d55858ee3be8a46f975c5b90ea449cea938b1da4a;
        assertEq(rollupConfigHash(c), full);

        // No successor: its flag, height and domain hash as zero, whatever the fields hold.
        c.hasSuccessor = false;
        bytes32 noSuccessor = 0x2762d2979590812f80d5d0cf8adfa1cb157a66293f187696d14b5cd8091ba74f;
        assertEq(rollupConfigHash(c), noSuccessor);
        (c.successorActivationE, c.successorDomain) = (0, 0);
        assertEq(rollupConfigHash(c), noSuccessor);

        // No Outbox and no Hub upgrade.
        c.hubUpgrades = [uint64(0), 0];
        c.hasOutbox = false;
        bytes32 bare = 0x180548cee4e198c406c88f725b201c0265d11082bd61d3d1390b74225f74f3c1;
        assertEq(rollupConfigHash(c), bare);
        c.hasSuccessor = true;
        assertEq(rollupConfigHash(c), bare);

        // The authority is bound by its exact text.
        c.authority = '{"genesis":"0x01"} ';
        assertNotEq(rollupConfigHash(c), bare);
    }
}

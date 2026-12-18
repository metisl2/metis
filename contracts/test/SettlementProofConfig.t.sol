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
    L1Authority,
    L1BlobFork,
    l1AuthorityHash,
    childProgramsCommitment,
    isValidProofConfig,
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
///      program commitment, and the configuration replaced or withdrawn on the upgrade path.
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

    function genesisConfig() private view returns (ProofConfig memory) {
        return ProofConfig(address(zkm), AGGREGATION, RANGE, DA, SIGNATURE, ROLLUP);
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

    function testProofConfigValidityAndChildCommitment() public view {
        ProofConfig memory c = genesisConfig();
        assertTrue(isValidProofConfig(c));
        assertEq(
            childProgramsCommitment(c), keccak256(abi.encode(ZIREN_CHILD_PROGRAMS_TAG, RANGE, DA, SIGNATURE, ROLLUP))
        );
        bytes32[5] memory values = [AGGREGATION, RANGE, DA, SIGNATURE, ROLLUP];
        for (uint256 i; i < values.length; ++i) {
            bytes32 kept = values[i];
            values[i] = 0;
            assertFalse(
                isValidProofConfig(ProofConfig(address(zkm), values[0], values[1], values[2], values[3], values[4]))
            );
            values[i] = kept;
        }
        c.verifier = address(0);
        assertFalse(isValidProofConfig(c));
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
        implementation = new L1Settlement(history, 0, 0, 0, program(genesisConfig()));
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
        assertEq(abi.encode(registry.proofConfig()), abi.encode(genesisConfig()));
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

    /// @dev `acceptRange` verifies under the proof configuration's aggregation key, over values the settlement
    ///      builds itself.
    function testProductionSettlementVerifiesUnderGenesisConfiguration() public {
        SettlementClaim memory claim = claimAt(2);
        bytes memory values = registry.proofPublicValues(claim);
        SettlementProofValues memory c = abi.decode(values, (SettlementProofValues));
        assertEq(c.settlement, address(registry));
        assertEq(c.profile, profile);
        assertEq(c.instance, registry.settlementInstance());
        assertEq(c.rollupConfigHash, ROLLUP);
        assertEq(c.rangeVkeyCommitment, RANGE);
        assertEq(c.daVkeyCommitment, DA);
        assertEq(c.signatureVkeyCommitment, SIGNATURE);

        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(claim, hex"aa");
        // The right values under another program key.
        zkm.pin(keccak256("other aggregation vkey"), values, hex"aa");
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(claim, hex"aa");
        zkm.pin(AGGREGATION, values, hex"aa");
        claim.replay = keccak256("other replays");
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(claim, hex"aa");
        claim = claimAt(2);
        registry.acceptRange(claim, hex"aa");
        assertEq(registry.latestAcceptedHeight(), 2);
    }

    function accept(bytes32 key, uint64 height, bytes memory proof) private {
        SettlementClaim memory claim = claimAt(height);
        zkm.pin(key, registry.proofPublicValues(claim), proof);
        registry.acceptRange(claim, proof);
    }

    /// @dev A Ziren upgrade: new program keys, set by `setProgramKeys` through `upgradeAndCall` with the
    ///      implementation left in place. The rollup configuration hash, the implementation, the profile, the
    ///      published Batches and the Accepted records do not change. A proof under the replaced configuration is
    ///      rejected from the same transaction on.
    function testSettingConfigurationKeepsImplementationProfileAndRecords() public {
        accept(AGGREGATION, 2, hex"aa");
        ProofConfig memory next = ProofConfig(
            address(zkm), keccak256("next aggregation vkey"), keccak256("next range"), DA, SIGNATURE, ROLLUP
        );
        bytes32 published = keccak256("published batch");
        vm.store(address(registry), keccak256(abi.encode(published, uint256(10))), bytes32(uint256(7)));
        bytes memory recordBefore = acceptedRecord(registry, 2);
        bytes32 codeHash = address(implementation).codehash;
        // A proof in flight under the configuration about to be replaced.
        SettlementClaim memory claim = claimAt(3);
        zkm.pin(AGGREGATION, registry.proofPublicValues(claim), hex"cc");

        vm.expectEmit(address(registry));
        emit L1Settlement.ProofConfigSet(next);
        onUpgradePath(programKeys(next));
        assertEq(slotAddress(address(registry), ERC1967Utils.IMPLEMENTATION_SLOT), address(implementation));
        assertEq(address(implementation).codehash, codeHash);
        assertEq(registry.settlementProfile(), profile);
        assertEq(vm.load(address(registry), bytes32(uint256(7))), profile);
        assertEq(registry.settlementProgram(), program(genesisConfig()));
        assertEq(registry.publishedBitmap(published), 7);
        assertEq(acceptedRecord(registry, 2), recordBefore);
        assertEq(registry.latestAcceptedHeight(), 2);
        assertEq(abi.encode(registry.proofConfig()), abi.encode(next));

        // The proof under the replaced configuration no longer settles, also not with its values under the new key.
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(claim, hex"cc");
        zkm.pin(next.aggregationVkey, _valuesUnder(genesisConfig(), claim), hex"cc");
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(claim, hex"cc");
        // A proof under the new one settles, and its record carries the same profile.
        zkm.pin(next.aggregationVkey, registry.proofPublicValues(claim), hex"bb");
        registry.acceptRange(claim, hex"bb");
        (AcceptedRecord memory record,) = registry.readAcceptedRecord(3);
        assertEq(record.settlementProfileID, profile);
        assertEq(acceptedRecord(registry, 2), recordBefore);
    }

    /// @dev The public values of the next settlement as they would be under another configuration.
    function _valuesUnder(ProofConfig memory config, SettlementClaim memory claim) private view returns (bytes memory) {
        SettlementProofValues memory v = abi.decode(registry.proofPublicValues(claim), (SettlementProofValues));
        v.rollupConfigHash = config.rollupConfigHash;
        v.rangeVkeyCommitment = config.rangeVkeyCommitment;
        v.daVkeyCommitment = config.daVkeyCommitment;
        v.signatureVkeyCommitment = config.signatureVkeyCommitment;
        return abi.encode(v);
    }

    function reject(SettlementClaim memory claim, bytes memory proof) private {
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.acceptRange(claim, proof);
        assertEq(registry.latestAcceptedHeight(), 0);
    }

    /// @dev The contract fills in its own network, instance, address, profile and parent anchor and the proof
    ///      configuration's values: a proof that commits others is rejected, whatever the prover submits.
    function testRangeProofBindsSettlementIdentityProgramKeysAndRollupConfig() public {
        SettlementClaim memory claim = claimAt(1);
        bytes memory values = registry.proofPublicValues(claim);
        // One word of each field the claim does not carry: network, instance, settlement, profile, rollup
        // configuration, range, DA and Signature keys, and the parent's consensus state root.
        uint8[9] memory words = [0, 1, 2, 3, 7, 8, 9, 10, 13];
        for (uint256 i; i < words.length; ++i) {
            bytes memory other = bytes.concat(values);
            other[uint256(words[i]) * 32 + 31] ^= 0x01;
            zkm.pin(AGGREGATION, other, hex"aa");
            reject(claim, hex"aa");
        }
        // The address is the proxy's, whose storage holds the publications the proof read; not the
        // implementation's.
        SettlementProofValues memory c = abi.decode(values, (SettlementProofValues));
        assertEq(c.parent.consensusStateRoot, NETWORK);
        c.settlement = address(implementation);
        zkm.pin(AGGREGATION, abi.encode(c), hex"aa");
        reject(claim, hex"aa");
        // The bare claim values without the settlement's additions.
        zkm.pin(AGGREGATION, abi.encode(c.network, c.instance, c.profile, claim, c.parent), hex"aa");
        reject(claim, hex"aa");

        zkm.pin(AGGREGATION, values, hex"aa");
        registry.acceptRange(claim, hex"aa");
        assertEq(registry.latestAcceptedHeight(), 1);
    }

    /// @dev Call the settlement on the protected upgrade path: the upgrade owner has the proxy admin upgrade to
    ///      the implementation already in place, with the call as data.
    function onUpgradePath(bytes memory data) private {
        ProxyAdmin admin = ProxyAdmin(slotAddress(address(registry), ERC1967Utils.ADMIN_SLOT));
        vm.prank(UPGRADE_OWNER);
        admin.upgradeAndCall(ITransparentUpgradeableProxy(address(registry)), address(implementation), data);
    }

    function nextConfig() private view returns (ProofConfig memory) {
        return ProofConfig(
            address(zkm),
            keccak256("aggregation vkey 2"),
            keccak256("range vkey 2"),
            keccak256("da vkey 2"),
            keccak256("signature vkey 2"),
            keccak256("rollup 2")
        );
    }

    /// @dev Only the protected upgrade path sets and withdraws the configuration; the Owner cannot.
    function testOnlyUpgradePathManagesProofConfig() public {
        // Not the Owner, which this test is, nor the upgrade owner directly: only the proxy admin, and it only by
        // an upgrade call.
        assertEq(registry.owner(), address(this));
        vm.expectRevert(L1Settlement.Unauthorized.selector);
        registry.setProofConfig(nextConfig());
        vm.expectRevert(L1Settlement.Unauthorized.selector);
        registry.withdrawProofConfig();
        vm.startPrank(UPGRADE_OWNER);
        vm.expectRevert(L1Settlement.Unauthorized.selector);
        registry.setProofConfig(nextConfig());
        vm.expectRevert(L1Settlement.Unauthorized.selector);
        registry.withdrawProofConfig();
        vm.stopPrank();
        // The upgrade owner is the owner of the proxy admin, not of the settlement.
        ProxyAdmin admin = ProxyAdmin(slotAddress(address(registry), ERC1967Utils.ADMIN_SLOT));
        bytes memory set = abi.encodeCall(L1Settlement.setProofConfig, (nextConfig()));
        vm.expectRevert(abi.encodeWithSignature("OwnableUnauthorizedAccount(address)", address(this)));
        admin.upgradeAndCall(ITransparentUpgradeableProxy(address(registry)), address(implementation), set);

        // Every value nonzero.
        for (uint256 i; i < 5; ++i) {
            ProofConfig memory config = nextConfig();
            if (i == 0) config.aggregationVkey = 0;
            if (i == 1) config.rangeVkeyCommitment = 0;
            if (i == 2) config.daVkeyCommitment = 0;
            if (i == 3) config.signatureVkeyCommitment = 0;
            if (i == 4) config.rollupConfigHash = 0;
            vm.expectRevert(L1Settlement.InvalidProofConfig.selector);
            onUpgradePath(abi.encodeCall(L1Settlement.setProofConfig, (config)));
        }
        assertEq(abi.encode(registry.proofConfig()), abi.encode(genesisConfig()));

        vm.expectEmit(address(registry));
        emit L1Settlement.ProofConfigSet(nextConfig());
        onUpgradePath(set);
        assertEq(abi.encode(registry.proofConfig()), abi.encode(nextConfig()));
    }

    /// @dev The call that sets the verifier and program keys of a configuration, without its rollup configuration
    ///      hash.
    function programKeys(ProofConfig memory c) private pure returns (bytes memory) {
        return abi.encodeCall(
            L1Settlement.setProgramKeys,
            (c.verifier, c.aggregationVkey, c.rangeVkeyCommitment, c.daVkeyCommitment, c.signatureVkeyCommitment)
        );
    }

    /// @dev The verifier is part of the proof configuration, not of the implementation. A new Ziren verifier is
    ///      set on the upgrade path like new program keys: the implementation's address and code, the profile and
    ///      the program commitment do not change, and the replaced verifier is no longer asked.
    function testVerifierIsSetWithTheProofConfiguration() public {
        assertEq(registry.rangeVerifier(), address(zkm));
        // A verifier is a contract.
        for (uint256 i; i < 2; ++i) {
            ProofConfig memory none = genesisConfig();
            none.verifier = i == 0 ? address(0) : address(0xdead);
            vm.expectRevert(L1Settlement.InvalidProofConfig.selector);
            onUpgradePath(abi.encodeCall(L1Settlement.setProofConfig, (none)));
            vm.expectRevert(L1Settlement.InvalidProofConfig.selector);
            onUpgradePath(programKeys(none));
        }
        assertEq(abi.encode(registry.proofConfig()), abi.encode(genesisConfig()));

        // A proof the verifier in place accepts.
        SettlementClaim memory claim = claimAt(1);
        bytes memory values = registry.proofPublicValues(claim);
        zkm.pin(AGGREGATION, values, hex"aa");
        bytes32 codeHash = address(implementation).codehash;

        PinnedZirenVerifier next = new PinnedZirenVerifier();
        ProofConfig memory config = genesisConfig();
        config.verifier = address(next);
        vm.expectEmit(address(registry));
        emit L1Settlement.ProofConfigSet(config);
        onUpgradePath(programKeys(config));
        assertEq(registry.rangeVerifier(), address(next));
        assertEq(abi.encode(registry.proofConfig()), abi.encode(config));
        assertEq(slotAddress(address(registry), ERC1967Utils.IMPLEMENTATION_SLOT), address(implementation));
        assertEq(address(implementation).codehash, codeHash);
        assertEq(registry.settlementProfile(), profile);
        assertEq(registry.settlementProgram(), program(genesisConfig()));
        // The verifier is not among the values the proof commits.
        assertEq(registry.proofPublicValues(claim), values);

        // What only the replaced verifier accepts no longer settles. What the new one accepts does.
        reject(claim, hex"aa");
        next.pin(AGGREGATION, values, hex"aa");
        registry.acceptRange(claim, hex"aa");
        assertEq(registry.latestAcceptedHeight(), 1);

        // Withdrawn: no verifier.
        onUpgradePath(abi.encodeCall(L1Settlement.withdrawProofConfig, ()));
        assertEq(registry.rangeVerifier(), address(0));
    }

    /// @dev A program upgrade cannot change the rollup configuration: `setProgramKeys` takes no hash and keeps the
    ///      one in place. Only `setProofConfig` changes it.
    function testProgramKeysKeepRollupConfigHash() public {
        // Only the protected upgrade path, as for the whole configuration.
        vm.expectRevert(L1Settlement.Unauthorized.selector);
        registry.setProgramKeys(address(zkm), AGGREGATION, RANGE, DA, SIGNATURE);
        vm.prank(UPGRADE_OWNER);
        vm.expectRevert(L1Settlement.Unauthorized.selector);
        registry.setProgramKeys(address(zkm), AGGREGATION, RANGE, DA, SIGNATURE);

        // Every key nonzero.
        for (uint256 i; i < 4; ++i) {
            ProofConfig memory zero = nextConfig();
            if (i == 0) zero.aggregationVkey = 0;
            if (i == 1) zero.rangeVkeyCommitment = 0;
            if (i == 2) zero.daVkeyCommitment = 0;
            if (i == 3) zero.signatureVkeyCommitment = 0;
            vm.expectRevert(L1Settlement.InvalidProofConfig.selector);
            onUpgradePath(programKeys(zero));
        }
        assertEq(abi.encode(registry.proofConfig()), abi.encode(genesisConfig()));

        // The keys of the next configuration under the hash in place, not under its own.
        ProofConfig memory kept = nextConfig();
        kept.rollupConfigHash = ROLLUP;
        vm.expectEmit(address(registry));
        emit L1Settlement.ProofConfigSet(kept);
        onUpgradePath(programKeys(nextConfig()));
        assertEq(abi.encode(registry.proofConfig()), abi.encode(kept));
        SettlementClaim memory claim = claimAt(1);
        SettlementProofValues memory values = abi.decode(registry.proofPublicValues(claim), (SettlementProofValues));
        assertEq(values.rollupConfigHash, ROLLUP);
        assertEq(values.rangeVkeyCommitment, kept.rangeVkeyCommitment);

        // A change of the rollup configuration goes through `setProofConfig`, and later keys keep the new hash.
        onUpgradePath(abi.encodeCall(L1Settlement.setProofConfig, (nextConfig())));
        onUpgradePath(programKeys(genesisConfig()));
        ProofConfig memory changed = genesisConfig();
        changed.rollupConfigHash = nextConfig().rollupConfigHash;
        assertEq(abi.encode(registry.proofConfig()), abi.encode(changed));

        // Withdrawn: there is no hash to keep, so the keys alone do not bring a configuration back.
        onUpgradePath(abi.encodeCall(L1Settlement.withdrawProofConfig, ()));
        vm.expectRevert(L1Settlement.InvalidProofConfig.selector);
        onUpgradePath(programKeys(nextConfig()));
        assertEq(abi.encode(registry.proofConfig()), abi.encode(ProofConfig(address(0), 0, 0, 0, 0, 0)));
        onUpgradePath(abi.encodeCall(L1Settlement.setProofConfig, (nextConfig())));
        assertEq(abi.encode(registry.proofConfig()), abi.encode(nextConfig()));
    }

    /// @dev There is one configuration. One that was withdrawn for a faulty program is not accepted again when
    ///      another is set, whatever time passes: nothing but setting it again brings it back.
    function testWithdrawnProofConfigStaysWithdrawn() public {
        SettlementClaim memory claim = claimAt(1);
        zkm.pin(AGGREGATION, registry.proofPublicValues(claim), hex"aa");

        vm.expectEmit(address(registry));
        emit L1Settlement.ProofConfigWithdrawn();
        onUpgradePath(abi.encodeCall(L1Settlement.withdrawProofConfig, ()));
        // Withdrawn: all zero, no public values, nothing settles.
        assertEq(abi.encode(registry.proofConfig()), abi.encode(ProofConfig(address(0), 0, 0, 0, 0, 0)));
        vm.expectRevert(L1Settlement.InvalidRange.selector);
        registry.proofPublicValues(claim);
        reject(claim, hex"aa");

        // Setting the next one does not bring the withdrawn one back, now or later.
        onUpgradePath(abi.encodeCall(L1Settlement.setProofConfig, (nextConfig())));
        reject(claim, hex"aa");
        vm.warp(vm.getBlockTimestamp() + 3650 days);
        reject(claim, hex"aa");
        // Nor do its public values under the new aggregation key.
        zkm.pin(nextConfig().aggregationVkey, _valuesUnder(genesisConfig(), claim), hex"aa");
        reject(claim, hex"aa");

        // The new one settles. Replacing it withdraws it in the same way.
        bytes memory values = registry.proofPublicValues(claim);
        zkm.pin(nextConfig().aggregationVkey, values, hex"bb");
        uint256 snapshot = vm.snapshotState();
        onUpgradePath(abi.encodeCall(L1Settlement.setProofConfig, (genesisConfig())));
        reject(claim, hex"bb");
        vm.revertToState(snapshot);
        registry.acceptRange(claim, hex"bb");
        assertEq(registry.latestAcceptedHeight(), 1);
        assertEq(slotAddress(address(registry), ERC1967Utils.IMPLEMENTATION_SLOT), address(implementation));
        assertEq(registry.settlementProfile(), profile);
    }

    /// @dev The L1 authority of the hash vectors. The range program pins the same vectors.
    function vectorAuthority() private pure returns (L1Authority memory a) {
        a.preset = 1;
        a.chainId = 754157;
        a.executionGenesis = bytes32(uint256(0x5555555555555555555555555555555555555555555555555555555555555555));
        a.genesisTime = 1795873690;
        a.genesisValidatorsRoot = bytes32(uint256(0x6666666666666666666666666666666666666666666666666666666666666666));
        a.slotSeconds = 3;
        a.gloasEpoch = 16;
        a.checkpoint = bytes32(uint256(0x7777777777777777777777777777777777777777777777777777777777777777));
        a.forkVersion = 0x060b81ed;
        (a.hasGloasVersion, a.gloasVersion) = (true, 0x070b81ed);
        a.hasOsaka = true;
        (a.hasAmsterdam, a.amsterdamTime) = (true, 1795874074);
        a.blobForks[0] = L1BlobFork(true, 0, true, 6, 3338477);
        a.blobForks[1] = L1BlobFork(true, 0, true, 9, 5007716);
        a.blobForks[2] = L1BlobFork(true, 10, false, 0, 0);
        a.blobForks[4] = L1BlobFork(false, 0, true, 12, 111);
    }

    function testL1AuthorityHashVectors() public pure {
        L1Authority memory a = vectorAuthority();
        bytes32 full = 0x31baebf44f9ccdf6bde16130758b18ca92fb0b8aa6a5be2547e37e37aa05ad86;
        assertEq(l1AuthorityHash(a), full);

        // An absent time or schedule hashes as zero, whatever the fields hold.
        (a.blobForks[2].max, a.blobForks[2].baseFeeUpdateFraction) = (3, 4);
        a.blobForks[3] = L1BlobFork(false, 9, false, 9, 9);
        a.blobForks[4].time = 5;
        assertEq(l1AuthorityHash(a), full);

        // No Gloas: its version and the Amsterdam time hash as zero.
        a = vectorAuthority();
        (a.gloasEpoch, a.hasGloasVersion, a.hasAmsterdam) = (type(uint64).max, false, false);
        bytes32 noGloas = 0x75bb297820f11ec6b974d8d6e1ba7ae0987b955450ca5946ac9676f1bbfb7436;
        assertEq(l1AuthorityHash(a), noGloas);
        (a.gloasVersion, a.amsterdamTime) = (0, 0);
        assertEq(l1AuthorityHash(a), noGloas);

        // A present value is bound, also in the last fork.
        a = vectorAuthority();
        a.checkpoint = bytes32(uint256(1));
        assertNotEq(l1AuthorityHash(a), full);
        a = vectorAuthority();
        a.blobForks[6] = L1BlobFork(true, 0, false, 0, 0);
        assertNotEq(l1AuthorityHash(a), full);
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
            authority: vectorAuthority()
        });
        bytes32 full = 0xf2607cd802b99cfe51f6a44954709f0ad32c48c9f141f70b2636692f12931f6c;
        assertEq(rollupConfigHash(c), full);

        // No successor: its flag, height and domain hash as zero, whatever the fields hold.
        c.hasSuccessor = false;
        bytes32 noSuccessor = 0x49793b9bef05d8b6f0b69241ad361d29a7e1595918640159364a8cb40fd5d028;
        assertEq(rollupConfigHash(c), noSuccessor);
        (c.successorActivationE, c.successorDomain) = (0, 0);
        assertEq(rollupConfigHash(c), noSuccessor);

        // No Outbox and no Hub upgrade.
        c.hubUpgrades = [uint64(0), 0];
        c.hasOutbox = false;
        bytes32 bare = 0x399891dc9b38c016dc6f5341523fa8fd747456f460de75e70de48844af30eed3;
        assertEq(rollupConfigHash(c), bare);
        c.hasSuccessor = true;
        assertEq(rollupConfigHash(c), bare);

        // The L1 authority is bound by its hash.
        c.authority.slotSeconds = 2;
        assertNotEq(rollupConfigHash(c), bare);
    }
}

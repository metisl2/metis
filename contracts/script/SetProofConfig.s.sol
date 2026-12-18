// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Script, console2} from "forge-std/Script.sol";
import {SafeCast} from "@openzeppelin/contracts/utils/math/SafeCast.sol";
import {ProxyAdmin} from "@openzeppelin/contracts/proxy/transparent/ProxyAdmin.sol";
import {ITransparentUpgradeableProxy} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {ERC1967Utils} from "@openzeppelin/contracts/proxy/ERC1967/ERC1967Utils.sol";
import {HistoryRegistry} from "../contracts/l1/HistoryRegistry.sol";
import {L1Settlement} from "../contracts/l1/L1Settlement.sol";
import {
    ProofConfig,
    RollupConfig,
    L1Authority,
    L1BlobFork,
    L1_BLOB_FORKS,
    rollupConfigHash,
    isValidProofConfig
} from "../contracts/l1/SettlementRange.sol";

/// @notice Checks a proof configuration against a deployed settlement and gives the call that sets it. Nothing is
///         broadcast: the upgrade owner sends the call.
/// @dev The configuration is the document the prover prints: the program keys and rollup configuration hash of a
///      `ProofConfig`, and the rollup configuration the last of them is the hash of. The script
///      1. hashes the rollup configuration with `rollupConfigHash` and requires the hash of the document;
///      2. requires the fields the settlement and its HistoryRegistry hold on L1 to be the ones of the document;
///      3. picks `setProgramKeys` when the settlement holds that hash already and `setProofConfig` otherwise;
///      4. runs the call as the owner of the proxy admin and requires the settlement to hold the configuration.
///      The settlement holds nothing to check the other fields against: the execution chain ID and profile, the Hub
///      upgrade heights, the execution Genesis height and the rest of the L1 authority.
contract SetProofConfig is Script {
    using SafeCast for uint256;

    /// @notice The call that sets a proof configuration.
    struct Plan {
        /// @dev Proxy admin of the settlement, the target of `call`.
        address admin;
        /// @dev Owner of the proxy admin, the sender of `call`.
        address owner;
        /// @dev Implementation of the settlement, left in place.
        address implementation;
        /// @dev Whether the rollup configuration hash is kept: `data` is `setProgramKeys`, not `setProofConfig`.
        bool keepsRollupConfigHash;
        /// @dev The configuration set.
        ProofConfig config;
        /// @dev Call on the settlement.
        bytes data;
        /// @dev `ProxyAdmin.upgradeAndCall` of the implementation in place with `data`.
        bytes call;
    }

    /// @notice Check the configuration of `METIS_PROOF_CONFIG` against the settlement `METIS_SETTLEMENT` and print
    ///         the call that sets it.
    function run() external {
        L1Settlement settlement = L1Settlement(vm.envAddress("METIS_SETTLEMENT"));
        // The document names no verifier. A new Ziren version gives one in `METIS_RANGE_VERIFIER`, and a new
        // program version alone keeps the one in place.
        address verifier = vm.envOr("METIS_RANGE_VERIFIER", settlement.rangeVerifier());
        // A withdrawn configuration has no verifier to keep.
        require(verifier != address(0), "configuration withdrawn: give the verifier in METIS_RANGE_VERIFIER");
        Plan memory p = plan(vm.envString("METIS_PROOF_CONFIG"), settlement, verifier);
        console2.log("verifier", verifier);
        console2.log(
            p.keepsRollupConfigHash
                ? "setProgramKeys: the rollup configuration hash is kept"
                : "setProofConfig: the rollup configuration hash changes"
        );
        console2.log("rollupConfigHash", vm.toString(p.config.rollupConfigHash));
        console2.log("from (owner of the proxy admin)", p.owner);
        console2.log("to (proxy admin)", p.admin);
        console2.log("implementation (unchanged)", p.implementation);
        console2.log("settlement call", vm.toString(p.data));
        console2.log("calldata", vm.toString(p.call));
    }

    /// @notice Check a configuration document against a settlement and build the call that sets it.
    /// @param json Configuration document.
    /// @param settlement Settlement proxy.
    /// @param verifier Ziren verifier the configuration is set with, a contract.
    /// @return p The call, which this function has run as the owner of the proxy admin.
    function plan(string memory json, L1Settlement settlement, address verifier) public returns (Plan memory p) {
        require(verifier.code.length != 0, "verifier without code");
        p.config = ProofConfig(
            verifier,
            vm.parseJsonBytes32(json, ".proofConfig.aggregationVkey"),
            vm.parseJsonBytes32(json, ".proofConfig.rangeVkeyCommitment"),
            vm.parseJsonBytes32(json, ".proofConfig.daVkeyCommitment"),
            vm.parseJsonBytes32(json, ".proofConfig.signatureVkeyCommitment"),
            vm.parseJsonBytes32(json, ".proofConfig.rollupConfigHash")
        );
        require(isValidProofConfig(p.config), "zero value in the proof configuration");
        // The fields read here and no other, as for the blob forks: a field this script does not know is not one
        // it has checked.
        require(vm.parseJsonKeys(json, "$").length == 2, "document fields");
        require(vm.parseJsonKeys(json, ".proofConfig").length == 5, "proof configuration fields");
        require(vm.parseJsonKeys(json, ".rollupConfig").length == 11, "rollup configuration fields");
        require(vm.parseJsonKeys(json, ".rollupConfig.authority").length == 17, "L1 authority fields");
        RollupConfig memory c = rollupConfig(json);
        require(rollupConfigHash(c) == p.config.rollupConfigHash, "rollup configuration hash");
        checkSettlement(c, settlement);

        ProofConfig memory current = settlement.proofConfig();
        require(keccak256(abi.encode(current)) != keccak256(abi.encode(p.config)), "proof configuration already set");
        p.keepsRollupConfigHash = current.rollupConfigHash == p.config.rollupConfigHash;
        p.data = p.keepsRollupConfigHash
            ? abi.encodeCall(
                L1Settlement.setProgramKeys,
                (
                    p.config.verifier,
                    p.config.aggregationVkey,
                    p.config.rangeVkeyCommitment,
                    p.config.daVkeyCommitment,
                    p.config.signatureVkeyCommitment
                )
            )
            : abi.encodeCall(L1Settlement.setProofConfig, (p.config));
        p.admin = slotAddress(address(settlement), ERC1967Utils.ADMIN_SLOT);
        p.implementation = slotAddress(address(settlement), ERC1967Utils.IMPLEMENTATION_SLOT);
        p.owner = ProxyAdmin(p.admin).owner();
        p.call = abi.encodeCall(
            ProxyAdmin.upgradeAndCall, (ITransparentUpgradeableProxy(address(settlement)), p.implementation, p.data)
        );

        vm.prank(p.owner);
        (bool ok,) = p.admin.call(p.call);
        require(ok, "upgrade call reverted");
        require(
            keccak256(abi.encode(settlement.proofConfig())) == keccak256(abi.encode(p.config))
                && slotAddress(address(settlement), ERC1967Utils.IMPLEMENTATION_SLOT) == p.implementation,
            "settlement after the call"
        );
    }

    /// @dev The fields of the rollup configuration the settlement and its HistoryRegistry hold on L1.
    function checkSettlement(RollupConfig memory c, L1Settlement settlement) private view {
        require(c.instance == settlement.network(), "network instance");
        bytes32 domain = settlement.outboxDomain();
        uint64 activation = settlement.outboxActivationE();
        require(
            c.hasOutbox == (domain != 0) && (!c.hasOutbox || c.outboxInitial == domain)
                && c.hasSuccessor == (c.hasOutbox && activation != 0)
                && (!c.hasSuccessor
                    || (c.successorActivationE == activation
                        && c.successorDomain == settlement.successorOutboxDomain())),
            "Outbox schedule"
        );
        HistoryRegistry history = settlement.historyRegistry();
        L1Authority memory a = c.authority;
        require(a.chainId == block.chainid, "L1 chain ID");
        require(a.executionGenesis == history.network(), "L1 Genesis hash");
        require(a.gloasEpoch == history.gloasEpoch(), "Gloas epoch");
        require(a.preset <= 1 && history.slotsPerEpoch() == (a.preset == 0 ? 32 : 8), "Beacon preset");
    }

    function slotAddress(address proxy, bytes32 slot) private view returns (address) {
        return address(uint160(uint256(vm.load(proxy, slot))));
    }

    function number(string memory json, string memory key) private pure returns (uint64) {
        return vm.parseJsonUint(json, key).toUint64();
    }

    function bytes4At(string memory json, string memory key) private pure returns (bytes4) {
        bytes memory value = vm.parseJsonBytes(json, key);
        require(value.length == 4, key);
        return bytes4(value);
    }

    function rollupConfig(string memory json) private view returns (RollupConfig memory c) {
        c.instance = vm.parseJsonBytes32(json, ".rollupConfig.instance");
        c.chainId = number(json, ".rollupConfig.chainId");
        c.executionProfile = vm.parseJsonBytes32(json, ".rollupConfig.executionProfile");
        c.hubUpgrades = [number(json, ".rollupConfig.hubUpgrades[0]"), number(json, ".rollupConfig.hubUpgrades[1]")];
        c.executionGenesis = number(json, ".rollupConfig.executionGenesis");
        c.hasOutbox = vm.parseJsonBool(json, ".rollupConfig.hasOutbox");
        c.outboxInitial = vm.parseJsonBytes32(json, ".rollupConfig.outboxInitial");
        c.hasSuccessor = vm.parseJsonBool(json, ".rollupConfig.hasSuccessor");
        c.successorActivationE = number(json, ".rollupConfig.successorActivationE");
        c.successorDomain = vm.parseJsonBytes32(json, ".rollupConfig.successorDomain");
        c.authority = authority(json);
    }

    function authority(string memory json) private view returns (L1Authority memory a) {
        a.preset = vm.parseJsonUint(json, ".rollupConfig.authority.preset").toUint8();
        a.chainId = number(json, ".rollupConfig.authority.chainId");
        a.executionGenesis = vm.parseJsonBytes32(json, ".rollupConfig.authority.executionGenesis");
        a.genesisTime = number(json, ".rollupConfig.authority.genesisTime");
        a.genesisValidatorsRoot = vm.parseJsonBytes32(json, ".rollupConfig.authority.genesisValidatorsRoot");
        a.slotSeconds = number(json, ".rollupConfig.authority.slotSeconds");
        a.fuluEpoch = number(json, ".rollupConfig.authority.fuluEpoch");
        a.gloasEpoch = number(json, ".rollupConfig.authority.gloasEpoch");
        a.checkpoint = vm.parseJsonBytes32(json, ".rollupConfig.authority.checkpoint");
        a.forkVersion = bytes4At(json, ".rollupConfig.authority.forkVersion");
        a.hasGloasVersion = vm.parseJsonBool(json, ".rollupConfig.authority.hasGloasVersion");
        a.gloasVersion = bytes4At(json, ".rollupConfig.authority.gloasVersion");
        a.hasOsaka = vm.parseJsonBool(json, ".rollupConfig.authority.hasOsaka");
        a.osakaTime = number(json, ".rollupConfig.authority.osakaTime");
        a.hasAmsterdam = vm.parseJsonBool(json, ".rollupConfig.authority.hasAmsterdam");
        a.amsterdamTime = number(json, ".rollupConfig.authority.amsterdamTime");
        require(
            !vm.keyExistsJson(
                json, string.concat(".rollupConfig.authority.blobForks[", vm.toString(L1_BLOB_FORKS), "]")
            ),
            "blob forks"
        );
        for (uint256 i; i < L1_BLOB_FORKS; ++i) {
            string memory fork = string.concat(".rollupConfig.authority.blobForks[", vm.toString(i), "]");
            // The five fields read below and no other.
            require(vm.parseJsonKeys(json, fork).length == 5, "blob fork");
            a.blobForks[i] = L1BlobFork(
                vm.parseJsonBool(json, string.concat(fork, ".hasTime")),
                number(json, string.concat(fork, ".time")),
                vm.parseJsonBool(json, string.concat(fork, ".hasSchedule")),
                number(json, string.concat(fork, ".max")),
                number(json, string.concat(fork, ".baseFeeUpdateFraction"))
            );
        }
    }
}

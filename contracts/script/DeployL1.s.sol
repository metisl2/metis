// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {NATIVE_TRANSFER_SALT, DETERMINISTIC_FACTORY} from "../contracts/shared/NativeTransfer.sol";
import {Script} from "forge-std/Script.sol";
import {IERC20} from "@openzeppelin/contracts/token/ERC20/IERC20.sol";
import {SafeCast} from "@openzeppelin/contracts/utils/math/SafeCast.sol";
import {BridgeCodec as B} from "../contracts/shared/bridge/BridgeCodec.sol";
import {InstanceTransition} from "../contracts/shared/bridge/OutboxInstances.sol";
import {L2_OUTBOX, L2_BRIDGE_DISPATCHER} from "../contracts/l2/system/SystemAddresses.sol";
import {AssetMappingRegistry} from "../contracts/shared/bridge/AssetMappingRegistry.sol";
import {L1BridgeHub} from "../contracts/l1/L1BridgeHub.sol";
import {L1BridgeEscrow} from "../contracts/l1/L1BridgeEscrow.sol";
import {L1BridgeDispatcher} from "../contracts/l1/L1BridgeDispatcher.sol";
import {L1AcceptedFinalityVerifier} from "../contracts/l1/L1AcceptedFinalityVerifier.sol";
import {L1Settlement} from "../contracts/l1/L1Settlement.sol";
import {ProofConfig, childProgramsCommitment, ZIREN_JOURNAL_SCHEMA} from "../contracts/l1/SettlementRange.sol";
import {IZKMVerifierWithHash} from "@zkm-contracts/IZKMVerifier.sol";
import {
    SettlementProgram,
    settlementInstanceID,
    settlementProgramCommitment
} from "../contracts/l1/SettlementProfile.sol";

/// @notice Simulate or broadcast one fresh deployment stage using the pinned build artifacts.
contract DeployL1 is Script {
    using SafeCast for uint256;
    uint32 private constant MESSAGE_VERSION = 1;
    uint32 private constant COMMITMENT_VERSION = 1;

    string private cfg;
    address private signer;
    address private owner;
    address private adminOwner;
    uint256 private nonce;
    bool private development;
    string private records;

    function configAddress(string memory key) private view returns (address) {
        return vm.parseJsonAddress(cfg, key);
    }

    function configHash(string memory key) private view returns (bytes32) {
        return vm.parseJsonBytes32(cfg, key);
    }

    function configUint(string memory key) private view returns (uint256) {
        return vm.parseJsonUint(cfg, key);
    }

    function configUint64(string memory key) private view returns (uint64) {
        return configUint(key).toUint64();
    }

    modifier stage() {
        cfg = vm.envString("METIS_L1_CONFIG");
        signer = configAddress(".deployer");
        owner = configAddress(".owner");
        adminOwner = configAddress(".upgradeOwner");
        nonce = configUint(".nonce");
        development = vm.parseJsonBool(cfg, ".development");
        require(block.chainid == configUint(".chainId") && vm.getNonce(signer) == nonce, "chain or nonce mismatch");
        require(owner != address(0) && adminOwner != address(0) && owner != adminOwner, "governance owners");
        vm.startBroadcast(signer);
        _;
        vm.stopBroadcast();
        vm.writeJson(records, vm.envString("METIS_L1_SIMULATION"));
    }

    function record(string memory name, address account, bool reused) private returns (address) {
        require(account.code.length != 0, name);
        string memory expected = vm.envOr("METIS_L1_EXPECTED", string(""));
        if (bytes(expected).length != 0) {
            string memory key = string.concat(".", name);
            require(
                account == vm.parseJsonAddress(expected, string.concat(key, ".address"))
                    && account.codehash == vm.parseJsonBytes32(expected, string.concat(key, ".codeHash"))
                    && reused == vm.parseJsonBool(expected, string.concat(key, ".reused")),
                name
            );
        }
        vm.serializeAddress(name, "address", account);
        vm.serializeBytes32(name, "codeHash", account.codehash);
        records = vm.serializeString("contracts", name, vm.serializeBool(name, "reused", reused));
        return account;
    }

    function deploy(string memory name, string memory artifact, bytes memory args) private returns (address) {
        string memory source =
            keccak256(bytes(artifact)) == keccak256("ERC20Adapter") ? "AssetMappingRegistry" : artifact;
        string memory path = string.concat(vm.projectRoot(), "/out/", source, ".sol/", artifact, ".json");
        return record(name, deployCode(path, args), false);
    }

    function externalContract(string memory name, string memory key) private returns (address) {
        address target = configAddress(string.concat(key, ".address"));
        require(target.codehash == configHash(string.concat(key, ".codeHash")), name);
        return record(name, target, true);
    }

    function proxy(string memory name, address implementation, bytes memory init) private returns (address) {
        string memory path = string.concat(
            vm.projectRoot(), "/out/TransparentUpgradeableProxy.sol/TransparentUpgradeableProxy.default.json"
        );
        return record(name, deployCode(path, abi.encode(implementation, adminOwner, init)), false);
    }

    /// @dev Proof configuration the settlement is initialized with: the verifier, programs and rollup configuration
    ///      of its range proof. The development verifier accepts pinned pairs whatever the program keys, so a
    ///      development deployment only needs nonzero values.
    function proofConfig(address range) private view returns (ProofConfig memory) {
        if (development) {
            return ProofConfig(
                range,
                keccak256("Metis.Dev.AggregationVkey"),
                keccak256("Metis.Dev.RangeVkeyCommitment"),
                keccak256("Metis.Dev.DaVkeyCommitment"),
                keccak256("Metis.Dev.SignatureVkeyCommitment"),
                keccak256("Metis.Dev.RollupConfigHash")
            );
        }
        return ProofConfig(
            range,
            configHash(".proofConfig.aggregationVkey"),
            configHash(".proofConfig.rangeVkeyCommitment"),
            configHash(".proofConfig.daVkeyCommitment"),
            configHash(".proofConfig.signatureVkeyCommitment"),
            configHash(".proofConfig.rollupConfigHash")
        );
    }

    function settlement() external stage {
        address history = deploy(
            "HistoryRegistry",
            "HistoryRegistry",
            abi.encode(
                configHash(".genesisHash"),
                configHash(".historyInstance"),
                configHash(".historyProfile"),
                configUint64(".gloasEpoch"),
                configUint64(".slotsPerEpoch")
            )
        );
        address range = development
            ? deploy("RangeVerifier", "DevelopmentProofFixtures", "")
            : externalContract("RangeVerifier", ".rangeVerifier");
        bytes32 profile = configHash(".settlementProfile");
        // The production profile commits to the genesis proof configuration and the verifier's key hash.
        ProofConfig memory genesisConfig = proofConfig(range);
        bytes32 program;
        if (!development) {
            program = settlementProgramCommitment(
                SettlementProgram(
                    genesisConfig.aggregationVkey,
                    childProgramsCommitment(genesisConfig),
                    IZKMVerifierWithHash(range).VERIFIER_HASH(),
                    ZIREN_JOURNAL_SCHEMA
                )
            );
        }
        address impl = deploy(
            "SettlementImplementation",
            "L1Settlement",
            abi.encode(
                history,
                configHash(".outboxDomain"),
                configHash(".successorOutboxDomain"),
                configUint64(".outboxActivationE"),
                program
            )
        );
        // Development deploys a fresh range verifier. Production reuses the approved Ziren verifier.
        address expectedProxy = predicted(development ? 3 : 2);
        bytes32 instance = settlementInstanceID(block.chainid, configHash(".genesisHash"), expectedProxy);
        bytes32[] memory anchor = vm.parseJsonBytes32Array(cfg, ".anchor");
        uint256[] memory starts = vm.parseJsonUintArray(cfg, ".profileStarts");
        bytes32[] memory ids = vm.parseJsonBytes32Array(cfg, ".profiles");
        require(anchor.length == 4 && starts.length == ids.length, "anchor or profile schedule");
        L1Settlement.SourceProfileRange[] memory schedule = new L1Settlement.SourceProfileRange[](ids.length);
        for (uint256 i; i < ids.length; ++i) {
            schedule[i] = L1Settlement.SourceProfileRange(starts[i].toUint64(), ids[i]);
        }
        address target = proxy(
            "Settlement",
            impl,
            abi.encodeCall(
                L1Settlement.initialize,
                (
                    owner,
                    configHash(".network"),
                    instance,
                    profile,
                    schedule,
                    L1Settlement.GenesisAnchor(anchor[0], anchor[1], anchor[2], anchor[3]),
                    genesisConfig
                )
            )
        );
        require(target == expectedProxy, "settlement proxy address");
        address verifier = development
            ? deploy("FinalityVerifier", "DevelopmentProofFixtures", "")
            : externalContract("FinalityVerifier", ".finalityVerifier");
        deploy("AcceptedFinality", "L1AcceptedFinalityVerifier", abi.encode(target, verifier));
        address[] memory publishers = vm.parseJsonAddressArray(cfg, ".publishers");
        address[] memory provers = vm.parseJsonAddressArray(cfg, ".provers");
        for (uint256 i; i < publishers.length; ++i) {
            require(publishers[i] != address(0), "zero DA publisher");
            if (signer == owner) L1Settlement(target).setDAPublisher(publishers[i], true);
        }
        for (uint256 i; i < provers.length; ++i) {
            require(provers[i] != address(0), "zero prover");
            if (signer == owner) L1Settlement(target).setProver(provers[i], true);
        }
        if (development && vm.keyExistsJson(cfg, ".funding")) {
            fund(configAddress(".funding.relay"), configUint(".funding.relayWei"));
            fund(configAddress(".funding.registrar"), configUint(".funding.registrarWei"));
        }
    }

    function fund(address recipient, uint256 amount) private {
        (bool ok,) = recipient.call{value: amount}("");
        require(ok, "development gas funding");
    }

    function transition(string memory key) private view returns (InstanceTransition memory) {
        if (!vm.keyExistsJson(cfg, key)) return InstanceTransition(0, 0, 0);
        return InstanceTransition(
            configHash(string.concat(key, ".SuccessorInstance")),
            configUint64(string.concat(key, ".SuccessorCapacity")),
            configUint64(string.concat(key, ".ActivationBlock"))
        );
    }

    function predicted(uint256 offset) private view returns (address) {
        return vm.computeCreateAddress(signer, nonce + offset);
    }

    function bridge() external stage {
        address finality = configAddress(".finality");
        B.SourceDomain memory e2m = B.SourceDomain(
            block.chainid,
            configHash(".genesisHash"),
            configUint(".l2ChainId"),
            configHash(".network"),
            configHash(".l1OutboxInstance"),
            MESSAGE_VERSION,
            COMMITMENT_VERSION,
            B.Direction.EthereumToMetis
        );
        B.SourceDomain memory m2e = B.SourceDomain(
            e2m.targetChainId,
            e2m.targetNetworkInstanceId,
            block.chainid,
            e2m.sourceNetworkInstanceId,
            configHash(".l2OutboxInstance"),
            MESSAGE_VERSION,
            COMMITMENT_VERSION,
            B.Direction.MetisToEthereum
        );
        require(B.domain(m2e) == configHash(".outboxDomain"), "settlement outbox domain");
        uint64 capacity = configUint64(".epochCapacity");
        address hub = predicted(3);
        address receiver = predicted(6);
        address registry = predicted(8);
        address metis = development ? predicted(11) : externalContract("METIS", ".metis");
        address impl = deploy("EscrowImplementation", "L1BridgeEscrow", abi.encode(hub, receiver, metis));
        address escrow = proxy("Escrow", impl, abi.encodeWithSignature("hub()"));
        impl = deploy(
            "HubImplementation",
            "L1BridgeHub",
            abi.encode(
                e2m,
                L1BridgeHub.Config(
                    AssetMappingRegistry(registry),
                    L1BridgeEscrow(payable(escrow)),
                    L1AcceptedFinalityVerifier(finality),
                    L2_BRIDGE_DISPATCHER,
                    configUint64(".genesisHeight"),
                    configUint64(".maxTargetGas"),
                    configUint64(".maxDataBytes")
                ),
                transition(".l1Transition")
            )
        );
        require(
            hub
                == proxy(
                    "Hub",
                    impl,
                    abi.encodeCall(
                        L1BridgeHub.initialize,
                        (
                            owner,
                            capacity,
                            configUint(".baseFee"),
                            configUint(".perByteFee"),
                            configUint(".perGasFee"),
                            configHash(".receiverCodeHash")
                        )
                    )
                ),
            "hub prediction"
        );
        address factory = deploy("CallerFactory", "GenericCallerFactory", abi.encode(receiver));
        impl = deploy(
            "DispatcherImplementation",
            "L1BridgeDispatcher",
            abi.encode(
                m2e,
                capacity,
                factory,
                finality,
                configUint64(".genesisHeight"),
                registry,
                hub,
                L2_OUTBOX,
                transition(".l2Transition")
            )
        );
        require(
            receiver
                == proxy(
                    "Dispatcher",
                    impl,
                    abi.encodeCall(L1BridgeDispatcher.initialize, (owner, m2e, configHash(".outboxCodeHash")))
                ),
            "dispatcher prediction"
        );
        impl = deploy(
            "RegistryImplementation",
            "AssetMappingRegistry",
            abi.encode(owner, e2m.sourceNetworkInstanceId, e2m.targetNetworkInstanceId, true, metis, hub, receiver)
        );
        require(
            registry == proxy("Registry", impl, abi.encodeCall(AssetMappingRegistry.initialize, (owner))),
            "registry prediction"
        );
        deploy("ERC20Adapter", "ERC20Adapter", abi.encode(registry));
        if (development) {
            deploy("DevelopmentERC20", "DevelopmentERC20", abi.encode("Development USD", "DUSD", owner));
            require(
                metis == deploy("METIS", "DevelopmentMETIS", abi.encode(owner, configUint(".issuanceWei"))),
                "METIS prediction"
            );
        }
        require(DETERMINISTIC_FACTORY.codehash == configHash(".factoryCodeHash"), "factory code");
        record("DeterministicFactory", DETERMINISTIC_FACTORY, true);
        string memory artifact = string.concat(vm.projectRoot(), "/out/NativeTransfer.sol/NativeTransfer.json");
        bytes memory code = vm.getCode(artifact);
        address forwarder = vm.computeCreate2Address(NATIVE_TRANSFER_SALT, keccak256(code), DETERMINISTIC_FACTORY);
        bool reused = forwarder.code.length != 0;
        if (!reused) {
            (bool ok,) = DETERMINISTIC_FACTORY.call(abi.encodePacked(NATIVE_TRANSFER_SALT, code));
            require(ok, "NativeTransfer CREATE2");
        }
        require(forwarder.codehash == keccak256(vm.getDeployedCode(artifact)), "NativeTransfer code");
        record("NativeTransfer", forwarder, reused);
        if (development && vm.keyExistsJson(cfg, ".funding")) {
            fund(adminOwner, configUint(".funding.upgradeOwnerWei"));
            if (vm.keyExistsJson(cfg, ".funding.backingWei")) {
                uint256 backing = configUint(".funding.backingWei");
                require(IERC20(metis).transfer(escrow, backing), "development METIS funding");
                require(IERC20(metis).balanceOf(escrow) == backing, "development METIS backing");
            }
        }
    }
}

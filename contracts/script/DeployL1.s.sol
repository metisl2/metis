// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {
    NATIVE_TRANSFER_SALT,
    DETERMINISTIC_FACTORY,
    nativeTransferAddress
} from "../contracts/shared/NativeTransfer.sol";
import {Script} from "forge-std/Script.sol";
import {IERC20} from "@openzeppelin/contracts/token/ERC20/IERC20.sol";
import {SafeCast} from "@openzeppelin/contracts/utils/math/SafeCast.sol";
import {BridgeCodec as B} from "../contracts/shared/bridge/BridgeCodec.sol";
import {
    L2_OUTBOX,
    L2_BRIDGE_DISPATCHER,
    L2_ASSET_MAPPING_REGISTRY,
    L2_NATIVE_RESERVE
} from "../contracts/l2/system/SystemAddresses.sol";
import {
    SourceDomain,
    Direction,
    AssetDomain,
    OpeningBacking,
    LegacyPair,
    ILegacyRegistryInitializer,
    IRegistry,
    ILegacyBacking
} from "../contracts/shared/bridge/Bridge.sol";
import {IAcceptedRecords} from "../contracts/shared/proofs/OutboxStorage.sol";
import {L1AssetMappingRegistry} from "../contracts/shared/bridge/AssetMappingRegistry.sol";
import {L1BridgeHub} from "../contracts/l1/L1BridgeHub.sol";
import {L1BridgeEscrow} from "../contracts/l1/L1BridgeEscrow.sol";
import {L1BridgeDispatcher} from "../contracts/l1/L1BridgeDispatcher.sol";
import {IProofVerifier} from "../contracts/l1/IProofVerifier.sol";
import {L1Settlement} from "../contracts/l1/L1Settlement.sol";
import {
    SettlementProgram,
    settlementInstanceID,
    settlementProgramCommitment
} from "../contracts/l1/SettlementConfig.sol";

/// @notice Simulate or broadcast one fresh deployment stage using the pinned build artifacts.
contract DeployL1 is Script {
    using SafeCast for uint256;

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
        string memory source = artifact;
        bytes32 kind = keccak256(bytes(artifact));
        if (kind == keccak256("L1AssetMappingRegistry")) source = "AssetMappingRegistry";
        if (kind == keccak256("LegacyL1AssetMappingRegistry")) source = "LegacyAssetMappingRegistry";
        if (kind == keccak256("LegacyL1BridgeEscrow")) source = "L1BridgeEscrow";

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

    function settlement() external stage {
        address historyImpl = deploy(
            "HistoryRegistryImplementation",
            "HistoryRegistry",
            abi.encode(
                configHash(".genesisHash"),
                configHash(".historyInstance"),
                configUint64(".slotsPerEpoch"),
                configUint(".historyVersion").toUint32()
            )
        );
        address history = proxy("HistoryRegistry", historyImpl, abi.encodeWithSignature("historyVersion()"));
        address range = development
            ? deploy("RangeVerifier", "DevelopmentProofFixtures", "")
            : externalContract("RangeVerifier", ".rangeVerifier");
        bytes32 program;
        if (!development) {
            program = settlementProgramCommitment(
                SettlementProgram(
                    configHash(".settlementProgram.aggregationProgramID"),
                    configHash(".settlementProgram.childProgramsCommitment"),
                    configHash(".settlementProgram.verificationKeyCommitment"),
                    configHash(".settlementProgram.backendJournalSchema")
                )
            );
        }
        address impl = deploy(
            "SettlementImplementation", "L1Settlement", abi.encode(history, configHash(".outboxDomain"), development)
        );
        // Development deploys a fresh range verifier. Production reuses the approved adapter.
        address expectedProxy = predicted(development ? 4 : 3);
        bytes32 instance = settlementInstanceID(block.chainid, configHash(".genesisHash"), expectedProxy);
        bytes32[] memory anchor = vm.parseJsonBytes32Array(cfg, ".anchor");
        require(anchor.length == 4, "anchor");
        address target = proxy(
            "Settlement",
            impl,
            abi.encodeCall(
                L1Settlement.initialize,
                (
                    owner,
                    configHash(".network"),
                    instance,
                    configUint(".initialProtocolVersion").toUint32(),
                    L1Settlement.ProofApproval(IProofVerifier(range), configHash(".proofConfigHash")),
                    program,
                    L1Settlement.GenesisAnchor(anchor[0], anchor[1], anchor[2], anchor[3])
                )
            )
        );
        require(target == expectedProxy, "settlement proxy address");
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
            fund(adminOwner, configUint(".funding.upgradeOwnerWei"));
            uint256 proverWei = configUint(".funding.proverWei");
            for (uint256 i; i < provers.length; ++i) {
                fund(provers[i], proverWei);
            }
            fund(configAddress(".funding.registrar"), configUint(".funding.registrarWei"));
            uint256 publisherWei = configUint(".funding.publisherWei");
            for (uint256 i; i < publishers.length; ++i) {
                fund(publishers[i], publisherWei);
            }
        }
    }

    function fund(address recipient, uint256 amount) private {
        (bool ok,) = recipient.call{value: amount}("");
        require(ok, "development gas funding");
    }

    function predicted(uint256 offset) private view returns (address) {
        return vm.computeCreateAddress(signer, nonce + offset);
    }

    function bridge() external stage {
        L1Settlement target = L1Settlement(configAddress(".settlement"));
        SourceDomain memory e2m = SourceDomain(
            block.chainid,
            configHash(".genesisHash"),
            configUint(".l2ChainId"),
            configHash(".network"),
            configHash(".l1OutboxInstance"),
            configUint(".l1BridgeVersion").toUint32(),
            Direction.EthereumToMetis
        );
        SourceDomain memory m2e = SourceDomain(
            e2m.targetChainId,
            e2m.targetNetworkInstanceId,
            block.chainid,
            e2m.sourceNetworkInstanceId,
            configHash(".l2OutboxInstance"),
            configUint(".l2BridgeVersion").toUint32(),
            Direction.MetisToEthereum
        );
        require(B.domain(m2e) == configHash(".outboxDomain"), "settlement outbox domain");
        uint64 capacity = configUint64(".epochCapacity");
        address hub = predicted(3);
        address receiver = predicted(6);
        address registry = predicted(8);
        address metis = development ? predicted(11) : externalContract("METIS", ".metis");
        bool legacy = vm.keyExistsJson(cfg, ".legacy");
        bytes memory init = abi.encodeWithSignature("hub()");
        if (legacy) {
            address[] memory tokens = vm.parseJsonAddressArray(cfg, ".legacy.tokens");
            uint256[] memory amounts = vm.parseJsonUintArray(cfg, ".legacy.amounts");
            require(tokens.length == amounts.length, "opening length");
            OpeningBacking[] memory entries = new OpeningBacking[](tokens.length);
            for (uint256 i; i < tokens.length; ++i) entries[i] = OpeningBacking(tokens[i], amounts[i]);
            init = abi.encodeCall(ILegacyBacking.initializeLegacyBacking, (entries));
        }
        address impl = deploy(
            "EscrowImplementation",
            legacy ? "LegacyL1BridgeEscrow" : "L1BridgeEscrow",
            abi.encode(hub, receiver, metis, registry)
        );
        address escrow = proxy("Escrow", impl, init);
        require(escrow == predicted(1) && L1BridgeEscrow(payable(escrow)).hub() == hub, "escrow prediction");

        impl = deploy(
            "HubImplementation",
            "L1BridgeHub",
            abi.encode(
                e2m,
                L1BridgeHub.Config(
                    IRegistry(registry),
                    escrow,
                    IAcceptedRecords(address(target)),
                    receiver,
                    predicted(9),
                    configUint64(".genesisHeight")
                )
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
                            configAddress(".outboxOwner"),
                            capacity,
                            configUint64(".maxTargetGas"),
                            configUint64(".maxDataBytes"),
                            configUint(".baseFee"),
                            configUint(".perByteFee"),
                            configUint(".perGasFee"),
                            configUint(".assetFee"),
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
            abi.encode(m2e, capacity, factory, target, configUint64(".genesisHeight"), registry, hub, escrow)
        );
        require(
            receiver
                == proxy(
                    "Dispatcher",
                    impl,
                    abi.encodeCall(
                        L1BridgeDispatcher.initialize,
                        (configAddress(".dispatcherOwner"), configHash(".outboxCodeHash"))
                    )
                ),
            "dispatcher prediction"
        );
        AssetDomain memory d = AssetDomain(
            e2m.sourceNetworkInstanceId,
            e2m.targetNetworkInstanceId,
            registry,
            hub,
            receiver,
            escrow,
            L2_ASSET_MAPPING_REGISTRY,
            L2_OUTBOX,
            L2_BRIDGE_DISPATCHER,
            L2_NATIVE_RESERVE,
            nativeTransferAddress()
        );
        impl = deploy(
            "RegistryImplementation",
            legacy ? "LegacyL1AssetMappingRegistry" : "L1AssetMappingRegistry",
            legacy ? abi.encode(d, metis, configHash(".legacy.approvedMappings")) : abi.encode(d, metis)
        );
        require(
            registry
                == proxy(
                    "Registry",
                    impl,
                    legacy
                        ? abi.encodeCall(
                            ILegacyRegistryInitializer.initialize,
                            (
                                configAddress(".registryOwner"),
                                abi.decode(vm.parseJson(cfg, ".legacy.preservedTokens"), (LegacyPair[]))
                            )
                        )
                        : abi.encodeCall(L1AssetMappingRegistry.initialize, (configAddress(".registryOwner")))
                ),
            "registry prediction"
        );
        require(
            predicted(9) == deploy("Vault", "L1OperationsVault", abi.encode(configAddress(".vaultOwner"))),
            "vault prediction"
        );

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
        if (development && vm.keyExistsJson(cfg, ".funding.backingWei")) {
            uint256 backing = configUint(".funding.backingWei");
            require(IERC20(metis).transfer(escrow, backing), "development METIS funding");
            require(IERC20(metis).balanceOf(escrow) == backing, "development METIS backing");
        }
    }
}

// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Test} from "forge-std/Test.sol";
import {RLP} from "@openzeppelin/contracts/utils/RLP.sol";
import {TransparentUpgradeableProxy} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {FixtureRecords} from "./GenericDelivery.t.sol";
import {
    AssetDomain,
    AssetTransfer,
    Registration,
    AssetKind,
    BootstrapStage,
    Envelope,
    MessageRange,
    Direction,
    MessageType,
    SourceDomain,
    StateOpening,
    StateOpenings,
    IRegistry
} from "../contracts/shared/bridge/Bridge.sol";
import {L1AssetMappingRegistry, L2AssetMappingRegistry} from "../contracts/shared/bridge/AssetMappingRegistry.sol";
import {L1BridgeEscrow} from "../contracts/l1/L1BridgeEscrow.sol";
import {L1BridgeHub} from "../contracts/l1/L1BridgeHub.sol";
import {L1BridgeDispatcher} from "../contracts/l1/L1BridgeDispatcher.sol";
import {L1OperationsVault} from "../contracts/l1/L1OperationsVault.sol";
import {L2BridgeDispatcher} from "../contracts/l2/bridge/L2BridgeDispatcher.sol";
import {L2Outbox} from "../contracts/l2/bridge/L2Outbox.sol";
import {L1Origin} from "../contracts/l2/origin/L1Origin.sol";
import {
    L1_ORIGIN,
    L2_OUTBOX,
    L2_OPERATIONS_VAULT,
    L2_NATIVE_RESERVE,
    L2_CALLER_FACTORY,
    L2_ETH,
    L2_BRIDGE_DISPATCHER,
    L2_ASSET_MAPPING_REGISTRY,
    SYSTEM_CALLER
} from "../contracts/l2/system/SystemAddresses.sol";
import {AcceptedRecord} from "../contracts/l1/SettlementRange.sol";
import {AcceptedStorage} from "../contracts/shared/proofs/AcceptedStorage.sol";
import {DeploymentProof} from "../contracts/shared/proofs/DeploymentProof.sol";
import {NativeTransfer, nativeTransferAddress, DETERMINISTIC_FACTORY} from "../contracts/shared/NativeTransfer.sol";
import {DevelopmentMETIS} from "../contracts/dev/l1/DevelopmentMETIS.sol";
import {DevelopmentERC20} from "../contracts/dev/l1/DevelopmentERC20.sol";
import {BridgedERC20} from "../contracts/l2/assets/BridgedERC20.sol";
import {BridgeCodec as B} from "../contracts/shared/bridge/BridgeCodec.sol";

/// @dev Model separate chain anchors with installed contracts, actual slot words and
///      small independently encoded storage/account tries. No proof bypass in either bridge.
abstract contract BridgeFixture is Test {
    bytes32 constant E = bytes32(uint256(2));
    bytes32 constant M = bytes32(uint256(4));
    address constant USER = address(0x4211);
    address constant RETURN = address(0x4222);
    L2BridgeDispatcher constant l2 = L2BridgeDispatcher(L2_BRIDGE_DISPATCHER);
    L2Outbox constant outbox = L2Outbox(L2_OUTBOX);
    L2AssetMappingRegistry constant r2 = L2AssetMappingRegistry(L2_ASSET_MAPPING_REGISTRY);
    L1Origin constant origins = L1Origin(L1_ORIGIN);
    FixtureRecords records;
    L1BridgeHub hub;
    L1BridgeDispatcher l1;
    L1BridgeEscrow escrow;
    L1AssetMappingRegistry r1;
    L1OperationsVault vault;
    DevelopmentMETIS metis;
    DevelopmentERC20 token;
    BridgedERC20 rep;
    AssetDomain domain;
    SourceDomain inbound;
    SourceDomain outbound;
    bytes32 em;
    bytes32 me;
    bytes32 bootstrapID;
    string vector;
    uint64 height = 100;
    uint64 fixtureCapacity = 1;

    struct Paths {
        bytes[] head;
        bytes[] tail;
    }

    function _proxy(address impl, bytes memory init) internal returns (address) {
        return address(new TransparentUpgradeableProxy(impl, address(this), init));
    }

    function _installL1() internal virtual {
        uint64 n = vm.getNonce(address(this));
        address h = vm.computeCreateAddress(address(this), n + 1);
        address d = vm.computeCreateAddress(address(this), n + 3);
        address e = vm.computeCreateAddress(address(this), n + 5);
        address r = vm.computeCreateAddress(address(this), n + 7);
        address f = vm.computeCreateAddress(address(this), n + 8);
        domain = AssetDomain(
            E,
            M,
            r,
            h,
            d,
            e,
            L2_ASSET_MAPPING_REGISTRY,
            L2_OUTBOX,
            L2_BRIDGE_DISPATCHER,
            L2_NATIVE_RESERVE,
            nativeTransferAddress()
        );
        address impl = deployCode(
            "L1BridgeHub.sol:L1BridgeHub",
            abi.encode(inbound, L1BridgeHub.Config(IRegistry(r), e, records, d, address(vault), 10))
        );
        hub = L1BridgeHub(
            _proxy(
                impl,
                abi.encodeCall(
                    L1BridgeHub.initialize,
                    (address(this), fixtureCapacity, 160000, 4096, 10, 2, 3, 17, L2_BRIDGE_DISPATCHER.codehash)
                )
            )
        );
        impl = deployCode(
            "L1BridgeDispatcher.sol:L1BridgeDispatcher",
            abi.encode(outbound, fixtureCapacity, f, records, uint64(10), r, h, e)
        );
        l1 = L1BridgeDispatcher(
            _proxy(impl, abi.encodeCall(L1BridgeDispatcher.initialize, (address(this), L2_OUTBOX.codehash)))
        );
        _custody(h, d, r);
        assertEq(deployCode("GenericCallerFactory.sol:GenericCallerFactory", abi.encode(d)), f);
        assertEq(address(hub), h);
        assertEq(address(l1), d);
        assertEq(address(escrow), e);
        assertEq(address(r1), r);
    }

    function _custody(address h, address d, address r) internal virtual {
        address impl = deployCode("L1BridgeEscrow.sol:L1BridgeEscrow", abi.encode(h, d, metis, r));
        escrow = L1BridgeEscrow(payable(_proxy(impl, abi.encodeWithSignature("hub()"))));
        impl = deployCode("AssetMappingRegistry.sol:L1AssetMappingRegistry", abi.encode(domain, metis));
        r1 = L1AssetMappingRegistry(_proxy(impl, abi.encodeCall(L1AssetMappingRegistry.initialize, (address(this)))));
    }
    function _beforeInstall() internal virtual {}

    function _registerL2() internal virtual {
        deployCodeTo(
            "out/AssetMappingRegistry.sol/L2AssetMappingRegistry.json",
            abi.encode(address(this), domain, metis),
            L2_ASSET_MAPPING_REGISTRY
        );
    }

    function _outboxArgs(address d, address e, uint64 genesisE) internal view returns (bytes memory) {
        DeploymentProof.Deployment memory account = DeploymentProof.Deployment(
            vm.parseJsonAddress(vector, ".settlement.who"), vm.parseJsonBytes32(vector, ".settlement.code")
        );
        AcceptedStorage.Route memory settlement =
            AcceptedStorage.Route(account, M, vm.parseJsonBytes32(vector, ".instance"));
        return abi.encode(
            address(this),
            outbound,
            L2Outbox.Config(160000, 4096, fixtureCapacity, genesisE, 13),
            settlement,
            DeploymentProof.Deployment(d, bytes32("proxy")),
            e
        );
    }

    function _installL2(address h, address d, address e) internal {
        deployCodeTo("L2Outbox.sol:L2Outbox", _outboxArgs(d, e, 10), L2_OUTBOX);
        deployCodeTo(
            "L2BridgeDispatcher.sol:L2BridgeDispatcher",
            abi.encode(address(this), inbound, DeploymentProof.Deployment(h, bytes32("proxy")), fixtureCapacity, e),
            L2_BRIDGE_DISPATCHER
        );
    }

    function setUp() public virtual {
        vm.deal(address(this), 100 ether);
        vm.chainId(3);
        records = new FixtureRecords();
        vault = new L1OperationsVault(address(this));
        metis = new DevelopmentMETIS(address(this), 1 ether);
        token = new DevelopmentERC20("Mock", "M", address(this));
        vm.etch(nativeTransferAddress(), type(NativeTransfer).runtimeCode);
        deployCodeTo("L2BridgeETH.sol:L2BridgeETH", L2_ETH);
        deployCodeTo("L2NativeReserve.sol:L2NativeReserve", L2_NATIVE_RESERVE);
        vm.deal(L2_NATIVE_RESERVE, 1 ether);
        deployCodeTo("L2OperationsVault.sol:L2OperationsVault", abi.encode(address(this)), L2_OPERATIONS_VAULT);
        deployCodeTo(
            "GenericCallerFactory.sol:GenericCallerFactory", abi.encode(L2_BRIDGE_DISPATCHER), L2_CALLER_FACTORY
        );
        inbound = SourceDomain(1, E, 3, M, bytes32(uint256(5)), 1, Direction.EthereumToMetis);
        outbound = SourceDomain(3, M, 1, E, bytes32(uint256(6)), 1, Direction.MetisToEthereum);
        em = B.domain(inbound);
        me = B.domain(outbound);
        vector = vm.readFile("../spec/testvectors/bridge/openings.json");
        L1Origin.Origin memory o = L1Origin.Origin(
            80, 82, bytes32(uint256(81)), vm.parseJsonBytes32(vector, ".stateRoot"), E, bytes32(uint256(6))
        );
        deployCodeTo("L1Origin.sol:L1Origin", abi.encode(o), L1_ORIGIN);
        bootstrapID = origins.identity(o);
        _beforeInstall();
        // Each fixed-address constructor runs one external call in this test transaction.
        uint64 n = vm.getNonce(address(this));
        _installL2(
            vm.computeCreateAddress(address(this), n + 3),
            vm.computeCreateAddress(address(this), n + 5),
            vm.computeCreateAddress(address(this), n + 7)
        );
        vm.chainId(1);
        _installL1();
        vm.chainId(3);
        // Simulate the final approved proxy bindings selected before constructing Genesis.
        vm.store(L2_BRIDGE_DISPATCHER, bytes32(uint256(6)), address(hub).codehash);
        vm.store(L2_OUTBOX, bytes32(uint256(10)), address(l1).codehash);
        _registerL2();
        _installStandard();
        records.install(1, me, 0, 0, 0);
    }

    function _installStandard() internal {
        bytes32 salt = keccak256(abi.encode(keccak256("METIS_BRIDGED_ERC20_CREATE2_V1"), E, address(token)));
        bytes memory init = bytes.concat(
            vm.getCode("out/BridgedERC20.sol/BridgedERC20.json"),
            abi.encode(address(token), "Representation", "R", uint8(6))
        );
        address canonical;
        vm.prank(DETERMINISTIC_FACTORY);
        assembly ("memory-safe") { canonical := create2(0, add(init, 32), mload(init), salt) }
        require(canonical != address(0));
        rep = BridgedERC20(canonical);
    }

    function _bootstrap() internal {
        StateOpenings memory proof;
        (proof.account, proof.values) = abi.decode(vm.parseJsonBytes(vector, ".bootstrap"), (bytes[], bytes[][]));
        AcceptedRecord memory record = abi.decode(vm.parseJsonBytes(vector, ".record"), (AcceptedRecord));
        outbox.proveBootstrap(bootstrapID, vm.parseJsonBytes32(vector, ".acceptedID"), record, proof);
    }

    function _register(AssetKind kind, uint32 generation, uint8 directions) internal returns (bytes32 c) {
        address base = kind == AssetKind.ETH ? address(0) : kind == AssetKind.METIS ? address(metis) : address(token);
        address asset = kind == AssetKind.ETH ? L2_ETH : kind == AssetKind.METIS ? L2_NATIVE_RESERVE : address(rep);
        Registration[] memory entries = new Registration[](1);
        entries[0] = Registration(
            base,
            asset,
            generation,
            directions,
            kind == AssetKind.Standard ? 6 : 18,
            base == address(0) ? bytes32(0) : base.codehash,
            asset.codehash
        );
        r1.register(entries);
        r2.register(entries);
        assertEq(r1.assetDomain(), r2.assetDomain());
        c = keccak256(abi.encode(keccak256("METIS_ASSET_MAPPING_V1"), r1.assetDomain(), kind, entries[0]));
    }

    function _m(bytes32 k, uint256 p) internal pure returns (bytes32) {
        return keccak256(abi.encode(k, p));
    }

    function _route(bytes32 s, bytes32 c) internal pure returns (bytes32) {
        return _m(c, uint256(_m(s, 1)));
    }

    function _apply(bytes32 root) internal returns (bytes32) {
        ++height;
        L1Origin.Origin memory o =
            L1Origin.Origin(height, height + 1, bytes32(uint256(height)), root, E, bytes32(uint256(6)));
        vm.prank(SYSTEM_CALLER);
        origins.setOrigin(o);
        return origins.identity(o);
    }

    function _account(address target, bytes32 storageRoot) private view returns (bytes[] memory p) {
        p = new bytes[](1);
        p[0] = _node(
            abi.encodePacked(hex"20", keccak256(abi.encodePacked(target))),
            abi.encodePacked(hex"f8440180a0", storageRoot, hex"a0", target.codehash)
        );
    }

    function _slot(address target, bytes32 key) internal view returns (bytes32 root, StateOpening memory p) {
        uint256 word = uint256(vm.load(target, key));
        require(word != 0);
        p.value = new bytes[](1);
        p.value[0] = _node(abi.encodePacked(hex"20", keccak256(abi.encode(key))), RLP.encode(word));
        p.account = _account(target, keccak256(p.value[0]));
        root = keccak256(p.account[0]);
    }

    function _accept(bytes32 state) internal returns (uint64, bytes32) {
        (bytes32 root, uint64 count,) = outbox.checkpoint();
        records.install(++height, me, count, root, state);
        return (height, bytes32(uint256(height)));
    }

    function _withdrawal(bytes32 c) internal {
        l1.prepareAssetReceiving(c, 1, bytes32(uint256(1)));
        (bytes32 state, StateOpening memory p) = _slot(address(l1), _route(me, c));
        outbox.enableAssetSending(c, _apply(state), p);
    }

    function _deposit(bytes32 c, bytes32 w) internal {
        l2.prepareAssetReceiving(c, w);
        (bytes32 state, StateOpening memory p) = _slot(address(l2), _route(em, c));
        (uint64 h, bytes32 id) = _accept(state);
        hub.enableAssetSending(c, h, id, p);
    }

    function _both(AssetKind kind) internal returns (bytes32 c) {
        _bootstrap();
        c = _register(kind, 1, 3);
        _withdrawal(c);
        _deposit(c, c);
    }

    function _proof(uint64 nonce) internal returns (bytes memory) {
        bytes32 t = _m(em, 0);
        bytes32 slot = _m(bytes32(uint256(nonce / fixtureCapacity)), uint256(t) + 1);
        (bytes32 storageRoot, Paths memory paths) = _twoLeaves(
            keccak256(abi.encode(t)),
            uint256(vm.load(address(hub), t)),
            keccak256(abi.encode(slot)),
            uint256(vm.load(address(hub), slot))
        );
        bytes[] memory account = _account(address(hub), storageRoot);
        bytes[] memory tail = new bytes[](paths.tail.length - 1);
        for (uint256 i; i < tail.length; ++i) tail[i] = paths.tail[i + 1];
        return abi.encode(_apply(keccak256(account[0])), account, paths.head, tail);
    }

    function _range(bool deposit, uint64 nonce, address sender, AssetTransfer memory t)
        internal
        returns (MessageRange[] memory ranges)
    {
        ranges = new MessageRange[](1);
        Envelope[] memory messages = new Envelope[](1);
        messages[0] = Envelope(sender, MessageType.AssetTransfer, abi.encode(t));
        bytes memory proof;
        if (deposit) {
            proof = _proof(nonce);
        } else {
            (uint64 h, bytes32 id) = _accept(0);
            proof = abi.encode(h, id);
        }
        ranges[0] = MessageRange(nonce + 1, proof, nonce, messages, new bytes32[](0));
    }

    function _twoLeaves(bytes32 keyO, uint256 outcome, bytes32 keyE, uint256 entitlement)
        internal
        pure
        returns (bytes32 root, Paths memory proof)
    {
        uint256 common;
        while (_nibble(keyO, common) == _nibble(keyE, common)) ++common;
        bytes[] memory children = new bytes[](17);
        for (uint256 i; i < children.length; ++i) children[i] = hex"80";
        bytes memory leafO = _node(_path(keyO, common + 1, 64, true), RLP.encode(outcome));
        bytes memory leafE = _node(_path(keyE, common + 1, 64, true), RLP.encode(entitlement));
        children[_nibble(keyO, common)] = RLP.encode(keccak256(leafO));
        children[_nibble(keyE, common)] = RLP.encode(keccak256(leafE));
        bytes memory branch = RLP.encode(children);
        uint256 n = common == 0 ? 2 : 3;
        proof.head = new bytes[](n);
        proof.tail = new bytes[](n);
        proof.head[n - 1] = leafO;
        proof.tail[n - 1] = leafE;
        proof.head[n - 2] = branch;
        proof.tail[n - 2] = branch;
        if (common != 0) {
            bytes memory extension = _node(_path(keyO, 0, common, false), abi.encodePacked(keccak256(branch)));
            proof.head[0] = extension;
            proof.tail[0] = extension;
        }
        root = keccak256(proof.head[0]);
    }

    function _node(bytes memory key, bytes memory value) internal pure returns (bytes memory) {
        bytes[] memory fields = new bytes[](2);
        fields[0] = RLP.encode(key);
        fields[1] = RLP.encode(value);
        return RLP.encode(fields);
    }

    function _nibble(bytes32 key, uint256 pos) private pure returns (uint8) {
        return uint8(key[pos / 2]) >> (pos % 2 == 0 ? 4 : 0) & 15;
    }

    function _path(bytes32 key, uint256 start, uint256 end, bool leaf) internal pure returns (bytes memory path) {
        uint256 n = end - start;
        path = new bytes(1 + n / 2);
        path[0] = bytes1(uint8((leaf ? 2 : 0) + n % 2) << 4);
        if (n % 2 == 1) path[0] |= bytes1(_nibble(key, start++));
        for (uint256 i = 1; start < end; start += 2) {
            path[i++] = bytes1((_nibble(key, start) << 4) | _nibble(key, start + 1));
        }
    }
}

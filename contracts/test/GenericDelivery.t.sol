// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {MessageState} from "../contracts/shared/bridge/MessageState.sol";

import {AssetDisposition} from "../contracts/shared/bridge/AssetDisposition.sol";
import {AssetMappingRegistry} from "../contracts/shared/bridge/AssetMappingRegistry.sol";
import {SignedTransaction} from "./SignedTransaction.sol";
import {BridgedERC20} from "../contracts/l2/assets/BridgedERC20.sol";
import {StdConstants} from "forge-std/StdConstants.sol";
import {Vm} from "forge-std/Vm.sol";
import {Hashes} from "@openzeppelin/contracts/utils/cryptography/Hashes.sol";
import {BridgeCodec as B} from "../contracts/shared/bridge/BridgeCodec.sol";
import {entitlementSlot} from "../contracts/shared/bridge/AssetRetirement.sol";
import {GenericDelivery} from "../contracts/shared/bridge/GenericDelivery.sol";
import {GenericCallerFactory} from "../contracts/shared/bridge/GenericCallerFactory.sol";
import {IGenericDispatcher} from "../contracts/shared/bridge/GenericCaller.sol";
import {GenericOutbox} from "../contracts/shared/bridge/GenericOutbox.sol";
import {EpochIMT} from "../contracts/shared/proofs/EpochIMT.sol";

// Component fixture for an already prepared source and authenticated epoch.
/// @dev Generic Outbox fixture with direct test activation and fee accounting.
contract SourceFixture is GenericOutbox {
    function _assetUnits() internal pure override returns (uint64) {
        return 0;
    }

    function _takePrincipal(AssetDisposition memory) internal pure override {
        StdConstants.VM.assertTrue(false, "unexpected asset disposition in Generic fixture");
    }

    function _registry() internal pure override returns (AssetMappingRegistry) {
        return AssetMappingRegistry(address(0));
    }
    /// @dev Service fees collected by the source fixture.
    uint256 public locked;

    /// @dev Deploy a source that accepts Generic messages under the test's configured domain.
    constructor(B.SourceDomain memory source, uint64 maxGas) GenericOutbox(source) {
        _setGenericLimits(maxGas, 4096);
        _initializeTree(3);
        if (source.direction == B.Direction.EthereumToMetis) _setFee(10, 2, 3);
        else _setFee(10, 0, 0);
    }

    /// @dev Enable the test's Generic send path for the supplied domain.
    function enable(bytes32 domain) external {
        _enableGeneric(domain);
    }

    /// @dev Reduce both limits while an earlier Generic call is in transit.
    function lowerLimits() external {
        _setGenericLimits(1, 0);
    }

    /// @dev Reapply the original quote so the price is unchanged but the version advances.
    function refreshFee() external {
        _setFee(10, 2, 3);
    }

    function _collectFee(bytes32, uint256 fee) internal override {
        locked += fee;
    }
}

/// @dev Generic destination fixture that validates root identity geometry with test-supplied roots.
contract DeliveryFixture is GenericDelivery {
    /// @dev Apply a restriction through the same state transition as either Dispatcher.
    function restrictMessage(bytes32 id, bool disabled) external {
        _setMessageDisabled(id, disabled);
    }

    // The fixture supplies trusted roots. GenericDelivery checks their identity and membership.
    function _authenticateBatchRoot(bytes32, RootInput calldata) internal pure override {}

    /// @dev Execute the test's ordered batch through the shared range logic.
    function executeMessages(ExecutionBatch calldata batch) external nonReentrant {
        earned += _deliverBatch(batch);
    }

    function _refundPrincipal(AssetDisposition memory) internal pure override {
        StdConstants.VM.assertTrue(false, "unexpected asset disposition in Generic fixture");
    }

    function _deliverPrincipal(AssetDisposition memory) internal pure override {
        StdConstants.VM.assertTrue(false, "unexpected asset disposition in Generic fixture");
    }

    function _registry() internal pure override returns (AssetMappingRegistry) {
        return AssetMappingRegistry(address(0));
    }
    /// @dev Cumulative service fees earned by fixture delivery.
    uint256 public earned;

    /// @dev Deploy the target and prepare receiving for its test domain.
    constructor(B.SourceDomain memory source, GenericCallerFactory factory, uint64 capacity)
        GenericDelivery(source, capacity, factory)
    {
        _prepare(sourceDomain);
    }

    /// @dev Import a checkpoint authenticated by the test before processing a cached batch.
    function certify(RootIdentity calldata r) external {
        _certify(_identity(r), r.root);
    }

    /// @dev Validate the supplied root identity and execute the proven range.
    function executeRange(RootIdentity calldata r, bytes[] calldata raws, bytes32[] calldata aux)
        external
        nonReentrant
    {
        _identity(r);
        earned += _deliverRange(r, raws, aux);
    }

    /// @dev Validate the supplied root identity and execute one proven message.
    function execute(RootIdentity calldata r, bytes calldata raw, bytes32[] calldata aux) external nonReentrant {
        _identity(r);
        (bool fresh, uint256 fee) = _deliver(r, raw, aux);
        if (fresh) earned += fee;
    }
}

/// @dev Covers epoch transitions, ordered execution, batched roots and permanent call outcomes.
contract GenericDeliveryTest is SignedTransaction {
    SourceFixture private source;
    DeliveryFixture private delivery;
    GenericCallerFactory private factory;
    address private target;
    bytes32 private domain;
    uint256 private fee;
    uint64 private version;
    uint64 private size;
    uint64 private constant budget = 160_000;
    bytes32 private constant outbox = bytes32(uint256(4));

    function setUp() external {
        B.SourceDomain memory d = B.SourceDomain(
            block.chainid,
            bytes32(uint256(2)),
            block.chainid,
            bytes32(uint256(3)),
            outbox,
            1,
            B.Direction.EthereumToMetis
        );
        source = SourceFixture(deployCode("GenericDelivery.t.sol:SourceFixture", abi.encode(d, budget)));
        domain = B.domain(d);
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        source.enable(keccak256("foreign domain"));
        source.enable(domain);
        address expectedDispatcher = vm.computeCreateAddress(address(this), vm.getNonce(address(this)) + 1);
        factory = new GenericCallerFactory(IGenericDispatcher(expectedDispatcher));
        delivery = new DeliveryFixture(d, factory, 3);
        assertEq(address(delivery), expectedDispatcher);
        target = makeAddr("target");
    }

    function testDirectPrecompilesAcceptedAtSource() external {
        address[3] memory targets = [address(1), address(0x11), address(0x100)];
        for (uint8 direction; direction <= uint8(B.Direction.MetisToEthereum); ++direction) {
            B.SourceDomain memory d = B.SourceDomain(
                block.chainid,
                bytes32(uint256(2)),
                block.chainid,
                bytes32(uint256(3)),
                outbox,
                1,
                B.Direction(direction)
            );
            SourceFixture sender =
                SourceFixture(deployCode("GenericDelivery.t.sol:SourceFixture", abi.encode(d, budget)));
            bytes32 sendDomain = B.domain(d);
            sender.enable(sendDomain);
            uint256 totalFees;
            for (uint256 i; i < targets.length; ++i) {
                (bytes32 quotedDomain, uint256 price, uint64 tariff,,) = sender.quoteGenericFee(targets[i], "", budget);
                assertEq(quotedDomain, sendDomain);
                sender.sendGeneric{value: price}(targets[i], "", budget, quotedDomain, tariff);
                totalFees += price;
            }
            (, uint64 count) = sender.checkpoint();
            assertEq(count, targets.length);
            assertEq(sender.locked(), totalFees);
        }
    }

    function testStaleQuoteDoesNotAppendOrLock() external {
        (domain, fee, version,,) = source.quoteGenericFee(target, "", budget);
        source.refreshFee();
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        source.sendGeneric{value: fee}(target, "", budget, domain, version);
        (, uint64 count) = source.checkpoint();
        assertEq(count, 0);
        assertEq(source.locked(), 0);
        (, uint256 currentFee, uint64 currentVersion,,) = source.quoteGenericFee(target, "", budget);
        assertEq(currentFee, fee);
        assertEq(currentVersion, version + 1);
        source.sendGeneric{value: fee}(target, "", budget, domain, currentVersion);
        (, count) = source.checkpoint();
        assertEq(count, 1);
        assertEq(source.locked(), fee);
    }

    function testEarlierRootAndFixedSourceIdentity() external {
        vm.etch(target, hex"00");
        (domain, fee, version, size,) = source.quoteGenericFee(target, "", budget);
        bytes32 oldID = source.sendGeneric{value: fee}(target, "", budget, domain, version);
        B.Envelope memory e = B.Envelope(
            domain,
            0,
            address(this),
            B.MessageType.GenericCall,
            B.SourceFee(version, fee, size, budget),
            abi.encode(B.GenericCall(target, "", budget))
        );
        (bytes32 oldRoot,) = source.checkpoint();
        vm.roll(block.number + 1);
        bytes32 foreign = B.domain(
            B.SourceDomain(
                block.chainid,
                bytes32(uint256(2)),
                block.chainid,
                bytes32(uint256(3)),
                bytes32(uint256(9)),
                1,
                B.Direction.EthereumToMetis
            )
        );
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        source.sendGeneric{value: fee}(target, "", budget, foreign, version);
        bytes32 nextID = source.sendGeneric{value: fee}(target, "", budget, domain, version);
        assertNotEq(nextID, oldID);
        GenericDelivery.RootIdentity memory r = GenericDelivery.RootIdentity(domain, outbox, 1, 3, 0, 0, 1, 1, oldRoot);
        bytes32[] memory aux = new bytes32[](32);
        for (uint256 i = 1; i < 32; ++i) aux[i] = Hashes.efficientKeccak256(aux[i - 1], aux[i - 1]);
        delivery.execute(r, abi.encode(e), aux);
        assertEq(uint8(delivery.messageStatus(oldID)), uint8(MessageState.Status.Succeeded));
        r.sourceDomain = foreign;
        vm.expectRevert(GenericDelivery.InvalidDelivery.selector);
        delivery.execute(r, abi.encode(e), aux);
        r.sourceDomain = domain;
        r.outboxInstanceId = bytes32(uint256(9));
        vm.expectRevert(GenericDelivery.InvalidDelivery.selector);
        delivery.execute(r, abi.encode(e), aux);
        r.outboxInstanceId = outbox;
        (r.root, r.rootGlobalCount) = source.checkpoint();
        assertEq(r.rootGlobalCount, 2);
        r.epochCount = 2;
        aux[0] = B.leaf(abi.encode(e));
        e.sourceNonce = 1;
        delivery.execute(r, abi.encode(e), aux);
        assertEq(uint8(delivery.messageStatus(nextID)), uint8(MessageState.Status.Succeeded));
        assertNotEq(factory.callerAddress(domain, address(this)), factory.callerAddress(foreign, address(this)));
        assertEq(delivery.earned(), 2 * fee);
    }

    function testConsecutiveRangeVerifiesAllBeforeDelivery() external {
        vm.etch(target, hex"00");
        (domain, fee, version, size,) = source.quoteGenericFee(target, "", budget);
        bytes[] memory raws = new bytes[](2);
        bytes32[] memory ids = new bytes32[](2);
        for (uint64 i; i < 2; ++i) {
            ids[i] = source.sendGeneric{value: fee}(target, "", budget, domain, version);
            raws[i] = abi.encode(
                B.Envelope(
                    domain,
                    i,
                    address(this),
                    B.MessageType.GenericCall,
                    B.SourceFee(version, fee, size, budget),
                    abi.encode(B.GenericCall(target, "", budget))
                )
            );
        }
        (bytes32 root, uint64 count) = source.checkpoint();
        GenericDelivery.RootIdentity memory r =
            GenericDelivery.RootIdentity(domain, outbox, 1, 3, 0, 0, count, count, root);
        bytes32[] memory aux = new bytes32[](31);
        aux[0] = Hashes.efficientKeccak256(0, 0);
        for (uint256 i = 1; i < aux.length; ++i) aux[i] = Hashes.efficientKeccak256(aux[i - 1], aux[i - 1]);
        bytes memory second = raws[1];
        raws[1] = raws[0];
        vm.expectRevert(GenericDelivery.InvalidDelivery.selector);
        delivery.executeRange(r, raws, aux);
        raws[1] = second;
        bytes32 saved = aux[30];
        aux[30] = bytes32(0);
        vm.expectRevert(EpochIMT.InvalidRange.selector);
        delivery.executeRange(r, raws, aux);
        assertEq(delivery.earned(), 0);
        assertEq(uint8(delivery.messageStatus(ids[0])), uint8(MessageState.Status.None));
        assertEq(factory.callerAddress(domain, address(this)).code.length, 0);
        delivery.restrictMessage(ids[0], true);
        vm.expectRevert(EpochIMT.InvalidRange.selector);
        delivery.executeRange(r, raws, aux);
        assertEq(uint8(delivery.messageStatus(ids[1])), 0);
        aux[30] = saved;
        delivery.executeRange(r, raws, aux);
        assertEq(uint8(delivery.messageStatus(ids[0])), 3);
        assertEq(uint8(delivery.messageStatus(ids[1])), 1);
        assertEq(delivery.earned(), fee);
        delivery.restrictMessage(ids[0], false);
        delivery.executeRange(r, raws, aux);
        assertEq(uint8(delivery.messageStatus(ids[0])), uint8(MessageState.Status.Succeeded));
        assertEq(uint8(delivery.messageStatus(ids[1])), uint8(MessageState.Status.Succeeded));
        assertEq(delivery.earned(), 2 * fee);
        delivery.executeRange(r, raws, aux);
        assertEq(delivery.earned(), 2 * fee);
    }

    function testMultiRootCommonPositionAndOrderedExecution() external {
        vm.etch(target, hex"00");
        (domain, fee, version, size,) = source.quoteGenericFee(target, "", budget);
        GenericDelivery.ExecutionBatch memory batch;
        batch.roots = new GenericDelivery.RootInput[](2);
        batch.ranges = new GenericDelivery.MessageRange[](2);
        bytes32[] memory ids = new bytes32[](2);
        for (uint64 i; i < 2; ++i) {
            ids[i] = source.sendGeneric{value: fee}(target, "", budget, domain, version);
            (bytes32 root, uint64 count) = source.checkpoint();
            batch.roots[i].identity = GenericDelivery.RootIdentity(domain, outbox, 1, 3, 0, 0, count, count, root);
            GenericDelivery.MessageRange memory part;
            part.rootIndex = uint32(i);
            part.startNonce = i;
            part.envelopes = new bytes[](1);
            part.envelopes[0] = abi.encode(
                B.Envelope(
                    domain,
                    i,
                    address(this),
                    B.MessageType.GenericCall,
                    B.SourceFee(version, fee, size, budget),
                    abi.encode(B.GenericCall(target, "", budget))
                )
            );
            part.auxiliaryHashes = new bytes32[](32);
            for (uint256 j = 1; j < 32; ++j) {
                part.auxiliaryHashes[j] =
                    Hashes.efficientKeccak256(part.auxiliaryHashes[j - 1], part.auxiliaryHashes[j - 1]);
            }
            if (i == 1) part.auxiliaryHashes[0] = B.leaf(batch.ranges[1].envelopes[0]);
            batch.ranges[1 - i] = part;
        }
        // The older and newer roots both cover source position zero.
        GenericDelivery.MessageRange memory good = batch.ranges[0];
        batch.ranges[0] = batch.ranges[1];
        batch.ranges[0].rootIndex = 1;
        batch.ranges[0].auxiliaryHashes = new bytes32[](32);
        for (uint256 j = 1; j < 32; ++j) {
            batch.ranges[0].auxiliaryHashes[j] = Hashes.efficientKeccak256(
                batch.ranges[0].auxiliaryHashes[j - 1], batch.ranges[0].auxiliaryHashes[j - 1]
            );
        }
        batch.ranges[0].auxiliaryHashes[0] = B.leaf(good.envelopes[0]);
        vm.expectRevert(GenericDelivery.InvalidDelivery.selector);
        delivery.executeMessages(batch);
        assertEq(delivery.earned(), 0);
        batch.ranges[0] = good;
        // Struct assignment aliases memory; restore the preserved older branch.
        batch.ranges[1].rootIndex = 0;
        batch.ranges[1].auxiliaryHashes[0] = 0;
        uint256 snapshot = vm.snapshotState();
        delivery.restrictMessage(ids[1], true);
        delivery.executeMessages(batch);
        assertEq(uint8(delivery.messageStatus(ids[0])), 1);
        assertEq(uint8(delivery.messageStatus(ids[1])), 3);
        assertEq(delivery.earned(), fee);
        assertTrue(vm.revertToState(snapshot));
        vm.recordLogs();
        delivery.executeMessages(batch);
        Vm.Log[] memory logs = vm.getRecordedLogs();
        uint256 services;
        for (uint256 i; i < logs.length; ++i) {
            if (
                logs[i].emitter == address(delivery) && logs[i].topics[0] == keccak256("MessageExecuted(bytes32,uint8)")
            ) {
                assertEq(logs[i].topics[1], ids[1 - services++]);
            }
        }
        assertEq(services, 2);
        assertEq(delivery.earned(), 2 * fee);
        delivery.executeMessages(batch);
        assertEq(delivery.earned(), 2 * fee);
    }

    function testDisjointRangesReuseOneRoot() external {
        vm.etch(target, hex"00");
        (domain, fee, version, size,) = source.quoteGenericFee(target, "", budget);
        bytes[3] memory raws;
        bytes32[3] memory ids;
        for (uint64 i; i < 3; ++i) {
            ids[i] = source.sendGeneric{value: fee}(target, "", budget, domain, version);
            raws[i] = abi.encode(
                B.Envelope(
                    domain,
                    i,
                    address(this),
                    B.MessageType.GenericCall,
                    B.SourceFee(version, fee, size, budget),
                    abi.encode(B.GenericCall(target, "", budget))
                )
            );
        }
        (bytes32 root, uint64 count) = source.checkpoint();
        GenericDelivery.ExecutionBatch memory batch;
        batch.roots = new GenericDelivery.RootInput[](1);
        batch.roots[0].identity = GenericDelivery.RootIdentity(domain, outbox, 1, 3, 0, 0, count, count, root);
        batch.ranges = new GenericDelivery.MessageRange[](2);
        for (uint64 i; i < 2; ++i) {
            GenericDelivery.MessageRange memory part;
            part.startNonce = i * 2;
            part.envelopes = new bytes[](1);
            part.envelopes[0] = raws[part.startNonce];
            part.auxiliaryHashes = new bytes32[](32);
            for (uint256 j = 1; j < 32; ++j) {
                part.auxiliaryHashes[j] =
                    Hashes.efficientKeccak256(part.auxiliaryHashes[j - 1], part.auxiliaryHashes[j - 1]);
            }
            if (i == 0) {
                part.auxiliaryHashes[0] = B.leaf(raws[1]);
                part.auxiliaryHashes[1] = Hashes.efficientKeccak256(B.leaf(raws[2]), 0);
            } else {
                part.auxiliaryHashes[1] = Hashes.efficientKeccak256(B.leaf(raws[0]), B.leaf(raws[1]));
            }
            batch.ranges[i] = part;
        }
        bytes[] memory last = batch.ranges[1].envelopes;
        batch.ranges[1].envelopes = new bytes[](0);
        vm.expectRevert(GenericDelivery.InvalidDelivery.selector);
        delivery.executeMessages(batch);
        batch.ranges[1].envelopes = last;
        batch.ranges[1].rootIndex = 1;
        vm.expectRevert(GenericDelivery.InvalidDelivery.selector);
        delivery.executeMessages(batch);
        batch.ranges[1].rootIndex = 0;
        GenericDelivery.RootInput[] memory roots = batch.roots;
        batch.roots = new GenericDelivery.RootInput[](2);
        batch.roots[0] = roots[0];
        batch.roots[1] = roots[0];
        vm.expectRevert(GenericDelivery.InvalidDelivery.selector);
        delivery.executeMessages(batch);
        assertEq(delivery.earned(), 0);
        batch.roots = roots;
        delivery.executeMessages(batch);
        assertEq(uint8(delivery.messageStatus(ids[0])), uint8(MessageState.Status.Succeeded));
        assertEq(uint8(delivery.messageStatus(ids[1])), uint8(MessageState.Status.None));
        assertEq(uint8(delivery.messageStatus(ids[2])), uint8(MessageState.Status.Succeeded));
        assertEq(delivery.earned(), 2 * fee);
    }

    // Nodes 512..1023 are the first 512 leaves. Outside that subtree the siblings are empty.
    function _wideRange(bytes[] memory raws, bytes32[] memory nodes, uint64 start, uint64 end)
        private
        pure
        returns (GenericDelivery.MessageRange memory part)
    {
        part.startNonce = start;
        part.envelopes = new bytes[](end - start);
        for (uint64 i = start; i < end; ++i) part.envelopes[i - start] = raws[i];
        bytes32[] memory aux = new bytes32[](64);
        uint256 used;
        bytes32 empty;
        for (uint256 level; level < 32; level++) {
            uint256 offset = 512 >> level;
            if (start & 1 != 0) aux[used++] = nodes[offset + start - 1];
            if (end & 1 != 0) aux[used++] = level < 9 ? nodes[offset + end] : empty;
            start >>= 1;
            end = (end + 1) >> 1;
            empty = Hashes.efficientKeccak256(empty, empty);
        }
        assembly ("memory-safe") { mstore(aux, used) }
        part.auxiliaryHashes = aux;
    }

    function testWideEpochOneAndThirtyTwoRanges() external {
        B.SourceDomain memory d = B.SourceDomain(
            block.chainid,
            bytes32(uint256(2)),
            block.chainid,
            bytes32(uint256(3)),
            outbox,
            1,
            B.Direction.EthereumToMetis
        );
        address dispatcher = vm.computeCreateAddress(address(this), vm.getNonce(address(this)) + 1);
        factory = new GenericCallerFactory(IGenericDispatcher(dispatcher));
        delivery = new DeliveryFixture(d, factory, 300);
        vm.etch(target, hex"00");
        (, fee, version, size,) = source.quoteGenericFee(target, "", 10000);
        bytes[] memory raws = new bytes[](257);
        bytes32[] memory nodes = new bytes32[](1024);
        for (uint64 i; i < 257; ++i) {
            raws[i] = abi.encode(
                B.Envelope(
                    domain,
                    i,
                    address(this),
                    B.MessageType.GenericCall,
                    B.SourceFee(version, fee, size, 10000),
                    abi.encode(B.GenericCall(target, "", 10000))
                )
            );
            nodes[512 + i] = B.leaf(raws[i]);
        }
        for (uint256 i = 511; i > 0; --i) nodes[i] = Hashes.efficientKeccak256(nodes[i * 2], nodes[i * 2 + 1]);
        bytes32 empty;
        bytes32 root = nodes[1];
        for (uint256 i; i < 32; ++i) {
            if (i >= 9) root = Hashes.efficientKeccak256(root, empty);
            empty = Hashes.efficientKeccak256(empty, empty);
        }
        GenericDelivery.ExecutionBatch memory batch;
        batch.roots = new GenericDelivery.RootInput[](1);
        batch.roots[0].identity = GenericDelivery.RootIdentity(domain, outbox, 1, 300, 0, 0, 257, 257, root);
        delivery.certify(batch.roots[0].identity);
        batch.ranges = new GenericDelivery.MessageRange[](33);
        for (uint64 i; i < 33; ++i) batch.ranges[i] = _wideRange(raws, nodes, i, i + 1);
        vm.expectRevert(GenericDelivery.InvalidDelivery.selector);
        delivery.executeMessages(batch);
        batch.ranges = new GenericDelivery.MessageRange[](32);
        for (uint64 i; i < 32; ++i) batch.ranges[31 - i] = _wideRange(raws, nodes, i * 8, i == 31 ? 257 : i * 8 + 8);
        bytes32 saved = batch.ranges[31].auxiliaryHashes[0];
        batch.ranges[31].auxiliaryHashes[0] = bytes32(uint256(42));
        vm.expectRevert(EpochIMT.InvalidRange.selector);
        delivery.executeMessages(batch);
        assertEq(delivery.earned(), 0);
        batch.ranges[31].auxiliaryHashes[0] = saved;
        delivery.executeMessages(batch);
        assertEq(delivery.earned(), 257 * fee);
        batch.ranges = new GenericDelivery.MessageRange[](1);
        batch.ranges[0] = _wideRange(raws, nodes, 0, 257);
        delivery.executeMessages(batch);
        assertEq(delivery.earned(), 257 * fee);
    }

    function testHistoricCallbackBudget() external {
        uint64 historicBudget = 100_000;
        BridgedERC20 token =
            BridgedERC20(deployCode("BridgedERC20.sol:BridgedERC20", abi.encode(target, "Bridge", "BRG", uint8(18))));
        bytes memory data = abi.encodeCall(token.approve, (target, 1));
        (domain, fee, version, size,) = source.quoteGenericFee(address(token), data, historicBudget);
        bytes32 id = source.sendGeneric{value: fee}(address(token), data, historicBudget, domain, version);
        bytes memory raw = abi.encode(
            B.Envelope(
                domain,
                0,
                address(this),
                B.MessageType.GenericCall,
                B.SourceFee(version, fee, size, historicBudget),
                abi.encode(B.GenericCall(address(token), data, historicBudget))
            )
        );
        (bytes32 root,) = source.checkpoint();
        GenericDelivery.RootIdentity memory r = GenericDelivery.RootIdentity(domain, outbox, 1, 3, 0, 0, 1, 1, root);
        bytes32[] memory aux = new bytes32[](32);
        for (uint256 i = 1; i < aux.length; ++i) aux[i] = Hashes.efficientKeccak256(aux[i - 1], aux[i - 1]);
        source.lowerLimits();
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        source.quoteGenericFee(address(token), data, historicBudget);
        bytes memory input = abi.encodeCall(delivery.execute, (r, raw, aux));
        address caller = factory.callerAddress(domain, address(this));
        (bool delivered,) = address(delivery).call{gas: historicBudget}(input);
        assertFalse(delivered);
        assertEq(uint8(delivery.messageStatus(id)), uint8(MessageState.Status.None));
        assertEq(caller.code.length, 0);
        assertEq(token.allowance(caller, target), 0);
        assertEq(delivery.earned(), 0);

        vm.deal(vm.addr(1), 1 ether);
        vm.fee(0);
        uint256 beforeDelivery = vm.snapshotState();
        uint256 fundedGasLimit = 20_000_000;
        for (uint256 i; i < 2; ++i) {
            // A funded replay must preserve the terminal failure from the empty-reservoir transaction.
            executeSigned(1, address(delivery), input, i == 0 ? 8_000_000 : fundedGasLimit);
            assertEq(uint8(delivery.messageStatus(id)), uint8(MessageState.Status.Failed));
            assertEq(delivery.earned(), fee);
            assertEq(token.allowance(caller, target), 0);
        }

        // Submit the identical envelope with state gas available before it has a terminal outcome.
        assertTrue(vm.revertToStateAndDelete(beforeDelivery));
        executeSigned(1, address(delivery), input, fundedGasLimit);
        assertEq(uint8(delivery.messageStatus(id)), uint8(MessageState.Status.Succeeded));
        assertEq(token.allowance(caller, target), 1);
        assertEq(delivery.earned(), fee);
    }

    function testMaxGenericAndPermanentFailure() external {
        // A standard CALL returns success even if the target ABI returns false.
        vm.etch(target, hex"5f5f5260205ff3");
        bytes memory data = new bytes(4096);
        for (uint256 i; i < data.length; ++i) data[i] = 0xff;
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        source.quoteGenericFee(target, data, budget + 1);
        (domain, fee, version, size,) = source.quoteGenericFee(target, data, budget);
        assertEq(fee, 10 + 2 * uint256(size) + 3 * uint256(budget));
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        source.sendGeneric{value: fee - 1}(target, data, budget, domain, version);
        vm.expectRevert(GenericOutbox.InvalidSend.selector);
        source.sendGeneric{value: fee}(target, data, budget, domain, version + 1);
        bytes32 id = source.sendGeneric{value: fee}(target, data, budget, domain, version);
        bytes memory raw = abi.encode(
            B.Envelope(
                domain,
                0,
                address(this),
                B.MessageType.GenericCall,
                B.SourceFee(version, fee, size, budget),
                abi.encode(B.GenericCall(target, data, budget))
            )
        );
        (bytes32 root, uint64 count) = source.checkpoint();
        assertEq(count, 1);
        assertEq(source.locked(), fee);
        GenericDelivery.RootIdentity memory r =
            GenericDelivery.RootIdentity(domain, outbox, 1, 3, 0, 0, count, count, root);
        bytes32[] memory aux = new bytes32[](32);
        for (uint256 i = 1; i < 32; ++i) aux[i] = Hashes.efficientKeccak256(aux[i - 1], aux[i - 1]);
        aux[0] = bytes32(uint256(1));
        vm.expectRevert(EpochIMT.InvalidRange.selector);
        delivery.execute(r, raw, aux);
        assertEq(factory.callerAddress(domain, address(this)).code.length, 0);
        aux[0] = 0;
        vm.etch(target, "");
        delivery.execute(r, raw, aux);
        assertEq(factory.callerAddress(domain, address(this)).code.length, 0);
        assertEq(delivery.earned(), 0);
        address implementation = makeAddr("delegated target");
        vm.etch(target, abi.encodePacked(hex"ef0100", address(4)));
        delivery.execute(r, raw, aux);
        vm.etch(target, abi.encodePacked(hex"ef0100", implementation));
        delivery.execute(r, raw, aux);
        assertEq(uint8(delivery.messageStatus(id)), uint8(MessageState.Status.None));
        assertEq(vm.load(address(delivery), entitlementSlot(id)), bytes32(0));
        assertEq(delivery.earned(), 0);
        assertEq(factory.callerAddress(domain, address(this)).code.length, 0);
        vm.etch(implementation, hex"5f5f5260205ff3");
        delivery.execute(r, raw, aux);
        assertEq(uint8(delivery.messageStatus(id)), uint8(MessageState.Status.Succeeded));
        delivery.execute(r, raw, aux);
        assertEq(delivery.earned(), fee);
        assertFalse(delivery.activeMessageContext().active);
        bytes32 firstLeaf = B.leaf(raw);
        id = source.sendGeneric{value: fee}(target, data, budget, domain, version);
        (r.root, r.epochCount) = source.checkpoint();
        r.rootGlobalCount = r.epochCount;
        raw = abi.encode(
            B.Envelope(
                domain,
                1,
                address(this),
                B.MessageType.GenericCall,
                B.SourceFee(version, fee, size, budget),
                abi.encode(B.GenericCall(target, data, budget))
            )
        );
        aux[0] = firstLeaf;
        vm.etch(target, hex"5f5ffd");
        vm.expectEmit(true, false, false, true, address(delivery));
        emit MessageState.MessageExecuted(id, MessageState.Status.Failed);
        delivery.execute(r, raw, aux);
        assertEq(uint8(delivery.messageStatus(id)), uint8(MessageState.Status.Failed));
        assertEq(vm.load(address(delivery), entitlementSlot(id)), bytes32(0));
        assertEq(delivery.earned(), 2 * fee);
        vm.recordLogs();
        delivery.execute(r, raw, aux);
        assertEq(vm.getRecordedLogs().length, 0);
        assertEq(delivery.earned(), source.locked());
    }
}

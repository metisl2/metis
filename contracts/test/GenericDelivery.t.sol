// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Test} from "forge-std/Test.sol";
import {TransparentUpgradeableProxy} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {AcceptedRecord, OutboxCheckpoint} from "../contracts/l1/SettlementRange.sol";
import {L1BridgeDispatcher} from "../contracts/l1/L1BridgeDispatcher.sol";
import {IAcceptedRecords} from "../contracts/shared/proofs/OutboxStorage.sol";
import {GenericCallerFactory} from "../contracts/shared/bridge/GenericCallerFactory.sol";
import {BridgeCodec as B} from "../contracts/shared/bridge/BridgeCodec.sol";
import {
    IDispatcher,
    IL1Outbox,
    IRegistry,
    SourceDomain,
    MessageRange,
    Envelope,
    Direction,
    MessageType,
    ResultCode
} from "../contracts/shared/bridge/Bridge.sol";

contract FixtureRecords is IAcceptedRecords {
    bytes32 public constant network = bytes32(uint256(4));
    mapping(uint64 => AcceptedRecord) private records;

    function install(uint64 h, bytes32 source, uint64 count, bytes32 root, bytes32 state) external {
        AcceptedRecord storage record = records[h];
        record.postAnchor.consensusHeight = h;
        record.postAnchor.executionHeight = 10 + h;
        record.postAnchor.executionStateRoot = state;
        record.postAnchor.outbox = OutboxCheckpoint(true, source, root, count);
    }

    function readAcceptedRecord(uint64 height) external view returns (AcceptedRecord memory record, bytes32 id) {
        return (records[height], bytes32(uint256(height)));
    }
}

contract Application {
    uint256 public calls;
    address public last;

    function act(bool fail) external returns (bool) {
        calls++;
        last = msg.sender;
        require(!fail);
        return false;
    }

    function changeOwnerAndPause(L1BridgeDispatcher d) external {
        d.acceptOwnership();
        d.pauseDelivery(true);
    }
}

abstract contract DispatcherFixture is Test {
    FixtureRecords records;
    GenericCallerFactory factory;
    L1BridgeDispatcher d;
    Application app;
    bytes32 source;
    address sender = address(0x9876);
    address caller;

    function descriptor() internal view returns (SourceDomain memory) {
        return SourceDomain(333, bytes32(uint256(4)), block.chainid, "E", "out", 1, Direction.MetisToEthereum);
    }

    function implementation() internal returns (L1BridgeDispatcher) {
        return new L1BridgeDispatcher(
            descriptor(), 64, factory, records, 10, IRegistry(address(99)), IL1Outbox(address(98)), address(97)
        );
    }

    function setUp() public virtual {
        app = new Application();
        records = new FixtureRecords();
        address proxy = vm.computeCreateAddress(address(this), vm.getNonce(address(this)) + 2);
        factory = new GenericCallerFactory(IDispatcher(proxy));
        L1BridgeDispatcher impl = implementation();
        d = L1BridgeDispatcher(
            address(
                new TransparentUpgradeableProxy(
                    address(impl), address(this), abi.encodeCall(impl.initialize, (address(this), bytes32("outbox")))
                )
            )
        );
        assertEq(address(d), proxy);
        source = B.domain(descriptor());
        records.install(1, source, 0, 0, 0);
        d.prepareGenericReceiving(1, bytes32(uint256(1)));
        caller = factory.callerAddress(source, sender);
    }

    function message(address target, bytes memory data, uint64 gasLimit) internal view returns (Envelope memory) {
        return Envelope(sender, MessageType.GenericCall, abi.encode(target, data, gasLimit));
    }

    function action(bool fail) internal view returns (Envelope memory) {
        return message(address(app), abi.encodeCall(app.act, (fail)), 500000);
    }

    function one(Envelope memory e, uint64 nonce, uint64 h) internal returns (MessageRange memory r) {
        r.rootCount = nonce + 1;
        r.startNonce = nonce;
        r.messages = new Envelope[](1);
        r.messages[0] = e;
        bytes32 root = B.messageID(source, nonce, e);
        require(nonce % 64 == 0);
        records.install(h, source, nonce + 1, root, 0);
        r.rootProof = abi.encode(h, bytes32(uint256(h)));
    }

    function pair(Envelope memory a, Envelope memory b)
        internal
        returns (MessageRange[] memory ranges, bytes32 x, bytes32 y, bytes32 root)
    {
        x = B.messageID(source, 0, a);
        y = B.messageID(source, 1, b);
        root = keccak256(abi.encode(x, y));
        records.install(2, source, 2, root, 0);
        ranges = new MessageRange[](2);
        for (uint64 i; i < 2; ++i) {
            ranges[i].rootCount = 2;
            ranges[i].startNonce = i;
            ranges[i].messages = new Envelope[](1);
            ranges[i].messages[0] = i == 0 ? a : b;
            ranges[i].auxiliaryHashes = new bytes32[](1);
            ranges[i].auxiliaryHashes[0] = i == 0 ? y : x;
        }
        ranges[0].rootProof = abi.encode(uint64(2), bytes32(uint256(2)));
    }

    function check(bytes32 id, ResultCode expected) internal view {
        (ResultCode code, uint64 cutoff) = d.result(id);
        assertEq(uint8(code), uint8(expected));
        assertEq(cutoff, 0);
    }
}

contract GenericDeliveryTest is DispatcherFixture {
    function testRealFailureRollsBackEarlierEffectsAndFirstAuthentication() external {
        (MessageRange[] memory ranges, bytes32 a, bytes32 b, bytes32 root) = pair(action(false), action(true));
        vm.expectRevert();
        d.executeMessages(ranges, 0, false);
        assertEq(app.calls(), 0);
        assertEq(caller.code.length, 0);
        assertEq(d.authenticatedRoots(2, root), 0);
        check(a, ResultCode.None);
        check(b, ResultCode.None);
        d.setMessageDisabled(b, true);
        d.executeMessages(ranges, 0, false);
        assertEq(d.authenticatedRoots(2, root), keccak256(ranges[0].rootProof));
        assertEq(app.calls(), 1);
        assertEq(app.last(), caller);
        check(a, ResultCode.Succeeded);
        check(b, ResultCode.Disabled);
        vm.expectRevert();
        d.setMessageDisabled(a, true);
        ranges[0].rootProof = hex"00";
        d.executeMessages(ranges, 0, false);
        assertEq(app.calls(), 1);
        vm.expectRevert();
        d.executeMessages(ranges, 0, true);
        ranges[0].auxiliaryHashes[0] = "wrong";
        vm.expectRevert();
        d.executeMessages(ranges, 0, false);
    }

    function testSameIDGasRetryExactExecutionAndIgnoredFalse() external {
        MessageRange[] memory ranges = new MessageRange[](1);
        Envelope memory e = message(address(app), abi.encodeCall(app.act, (false)), 1);
        ranges[0] = one(e, 0, 2);
        bytes32 id = B.messageID(source, 0, e);
        vm.expectRevert();
        d.executeMessages(ranges, 0, false);
        check(id, ResultCode.None);
        vm.prank(address(44));
        d.executeMessages(ranges, 500000, true);
        assertEq(app.calls(), 1);
        check(id, ResultCode.Succeeded);
        (bytes32 active, address who, bytes32 hash) = d.activeGenericCall();
        assertEq(active, 0);
        assertEq(who, address(0));
        assertEq(hash, 0);
    }

    function testBatchSeesOwnerHandoverAndPause() external {
        d.transferOwnership(address(app));
        MessageRange[] memory other = new MessageRange[](2);
        other[0] = one(message(address(app), abi.encodeCall(app.changeOwnerAndPause, (d)), 250000), 64, 3);
        other[1] = one(action(false), 128, 4);
        d.executeMessages(other, 0, false);
        assertEq(d.owner(), address(app));
        assertTrue(d.paused());
        assertEq(app.calls(), 0);
    }

    function testNoOverlapAcrossDifferentRootsAndAllValidationFirst() external {
        (MessageRange[] memory ranges,,,) = pair(action(false), action(false));
        ranges[1] = one(action(false), 0, 3);
        vm.expectRevert();
        d.executeMessages(ranges, 0, false);
        assertEq(app.calls(), 0);
        ranges[1] = one(action(false), 64, 4);
        ranges[1].rootProof = bytes.concat(ranges[1].rootProof, hex"00");
        vm.expectRevert();
        d.executeMessages(ranges, 0, false);
        assertEq(app.calls(), 0);
    }

    function testThirtyTwoUnsortedRangesAndThirtyThreeMessages() external {
        MessageRange[] memory ranges = new MessageRange[](32);
        for (uint64 i; i < 32; ++i) ranges[i] = one(action(false), (31 - i) * 64, i + 2);
        d.executeMessages(ranges, 0, true);
        assertEq(app.calls(), 32);
        ranges = new MessageRange[](33);
        vm.expectRevert();
        d.executeMessages(ranges, 0, false);
        ranges = new MessageRange[](1);
        MessageRange memory r;
        r.rootCount = 33;
        r.messages = new Envelope[](33);
        bytes32[] memory leaves = new bytes32[](33);
        for (uint64 i; i < 33; ++i) {
            r.messages[i] = message(address(4), hex"deadbeef", 100000);
            leaves[i] = B.messageID(source, i, r.messages[i]);
        }
        for (uint256 n = 33; n > 1; n = (n + 1) / 2) {
            for (uint256 i; i < n; i += 2) {
                leaves[i / 2] = (i + 1 < n) ? keccak256(abi.encode(leaves[i], leaves[i + 1])) : leaves[i];
            }
        }
        records.install(40, source, 33, leaves[0], 0);
        r.rootProof = abi.encode(uint64(40), bytes32(uint256(40)));
        ranges[0] = r;
        d.executeMessages(ranges, 0, true);
        check(B.messageID(source, 32, r.messages[32]), ResultCode.Succeeded);
    }

    function testDirectPrecompilesAndSingleDelegation() external {
        for (uint160 i = 1; i <= 17; ++i) assertTrue(d.isExecutableTarget(address(i)));
        assertTrue(d.isExecutableTarget(address(256)));
        assertFalse(d.isExecutableTarget(address(18)));
        address a = makeAddr("a");
        address b = makeAddr("b");
        vm.etch(a, abi.encodePacked(hex"ef0100", address(4)));
        assertFalse(d.isExecutableTarget(a));
        vm.etch(a, abi.encodePacked(hex"ef0100", b));
        assertFalse(d.isExecutableTarget(a));
        vm.etch(b, abi.encodePacked(hex"ef0100", address(app)));
        assertTrue(d.isExecutableTarget(a));
    }
}

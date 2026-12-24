// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;
import {Test} from "forge-std/Test.sol";
import {StateOpenings, SendStatus} from "../contracts/shared/bridge/Bridge.sol";
import {AcceptedStorage} from "../contracts/shared/proofs/AcceptedStorage.sol";
import {DeploymentProof} from "../contracts/shared/proofs/DeploymentProof.sol";
import {OutboxStorage as O, IAcceptedRecords} from "../contracts/shared/proofs/OutboxStorage.sol";
import {AcceptedRecord, acceptedID} from "../contracts/l1/SettlementRange.sol";
import {StateProof} from "../contracts/shared/proofs/StateProof.sol";

contract BridgeOpeningsTest is Test {
    string private f;
    bytes32 private state;
    bytes32 private origin;
    AcceptedStorage.Route private route;
    DeploymentProof.Deployment private hub;
    bool private exact;

    function setUp() external {
        f = vm.readFile("../spec/testvectors/bridge/openings.json");
        state = vm.parseJsonBytes32(f, ".stateRoot");
        origin = vm.parseJsonBytes32(f, ".originID");
        route = AcceptedStorage.Route(
            DeploymentProof.Deployment(
                vm.parseJsonAddress(f, ".settlement.who"), vm.parseJsonBytes32(f, ".settlement.code")
            ),
            vm.parseJsonBytes32(f, ".network"),
            vm.parseJsonBytes32(f, ".instance")
        );
        hub = DeploymentProof.Deployment(vm.parseJsonAddress(f, ".hub.who"), vm.parseJsonBytes32(f, ".hub.code"));
    }

    function open(
        AcceptedStorage.Route calldata r,
        AcceptedRecord calldata record,
        bytes32 id,
        StateOpenings calldata p
    ) external view {
        AcceptedStorage.verify(state, r, record, id, p);
    }

    function testAllBootstrapWords() external {
        AcceptedRecord memory record = abi.decode(vm.parseJsonBytes(f, ".record"), (AcceptedRecord));
        bytes32 id = vm.parseJsonBytes32(f, ".acceptedID");
        StateOpenings memory p;
        (p.account, p.values) = abi.decode(vm.parseJsonBytes(f, ".bootstrap"), (bytes[], bytes[][]));
        assertEq(p.values.length, 14);
        this.open(route, record, id, p);
        for (uint256 i; i < 14; ++i) {
            bytes memory node = p.values[i][0];
            node[0] ^= 0x01;
            vm.expectRevert();
            this.open(route, record, id, p);
            node[0] ^= 0x01;
        }
        record.proofConfigHash ^= bytes32(uint256(1));
        bytes32 changed = acceptedID(route.network, route.instance, record);
        vm.expectRevert(StateProof.InvalidProof.selector);
        this.open(route, record, changed, p);
        record.proofConfigHash ^= bytes32(uint256(1));
        route.deployment.codeHash ^= bytes32(uint256(1));
        vm.expectRevert(StateProof.InvalidProof.selector);
        this.open(route, record, id, p);
    }

    function readAcceptedRecord(uint64 h) external view returns (AcceptedRecord memory r, bytes32 id) {
        require(h == 17);
        r = abi.decode(vm.parseJsonBytes(f, ".record"), (AcceptedRecord));
        r.postAnchor.executionStateRoot = state;
        if (!exact) r.postAnchor.outbox.count = 4;
        id = vm.parseJsonBytes32(f, ".acceptedID");
    }

    function verify(O.Claim calldata c, bytes calldata proof, bool applied) external view {
        if (applied) O.verifyApplied(hub, state, origin, c, proof);
        else O.verifyAccepted(IAcceptedRecords(address(this)), hub, c, proof);
    }

    function testBothBranchesAndWrongExtent() external {
        O.Claim memory c = O.Claim(vm.parseJsonBytes32(f, ".source"), 3, 3, vm.parseJsonBytes32(f, ".root"));
        bytes memory a = vm.parseJsonBytes(f, ".applied");
        bytes memory b = vm.parseJsonBytes(f, ".historical");
        bytes memory direct = vm.parseJsonBytes(f, ".exact");
        this.verify(c, a, true);
        this.verify(c, b, false);
        vm.expectRevert();
        this.verify(c, direct, false);
        exact = true;
        this.verify(c, direct, false);
        vm.expectRevert();
        this.verify(c, b, false);
        vm.expectRevert();
        this.verify(c, bytes.concat(a, hex"00"), true);
        c.count = 2;
        vm.expectRevert();
        this.verify(c, a, true);
        c.count = 3;
        c.root ^= bytes32(uint256(1));
        vm.expectRevert();
        this.verify(c, a, true);
        vm.expectRevert();
        this.verify(c, direct, false);
    }

    function cancellation(uint256 word, uint64 nonce, uint64 cutoff) external pure {
        O.checkCancellation(word, nonce, SendStatus.Closed, cutoff);
    }

    function testCutoff() external {
        assertEq(O.closed(2), 0);
        assertEq(O.closed(0x2a02), 42);
        this.cancellation(0x2a03, 41, 42);
        this.cancellation(2, 42, 0);
        vm.expectRevert();
        this.cancellation(0x2a03, 42, 42);
        vm.expectRevert();
        this.cancellation(3, 0, 0);
        vm.expectRevert();
        this.cancellation((uint256(1) << 72) | 0x2a03, 41, 42);
    }
}

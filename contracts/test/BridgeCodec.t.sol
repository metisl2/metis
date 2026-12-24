// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Test} from "forge-std/Test.sol";
import {BridgeCodec as B} from "../contracts/shared/bridge/BridgeCodec.sol";
import {SourceDomain, Direction, Envelope, MessageType} from "../contracts/shared/bridge/Bridge.sol";

contract BridgeCodecTest is Test {
    function decode(bytes calldata raw) external pure returns (Envelope memory) {
        return B.decodeEnvelope(raw);
    }

    function domain(SourceDomain calldata d) external pure returns (bytes32) {
        return B.domain(d);
    }

    function testBothSourceDomains() external {
        for (uint256 kind = 1; kind <= 2; kind++) {
            string memory json = vm.readFile(
                kind == 1 ? "../spec/testvectors/bridge/asset.json" : "../spec/testvectors/bridge/generic.json"
            );
            for (uint256 dir; dir < 2; dir++) {
                string memory p = dir == 0 ? "[0]." : "[1].";
                SourceDomain memory d = SourceDomain(
                    dir == 0 ? 1 : 3,
                    bytes32(dir == 0 ? uint256(2) : 4),
                    dir == 0 ? 3 : 1,
                    bytes32(dir == 0 ? uint256(4) : 2),
                    bytes32(5 + dir),
                    1,
                    Direction(dir)
                );
                bytes32 s = B.domain(d);
                assertEq(s, vm.parseJsonBytes32(json, string.concat(p, "sourceDomain")));
                bytes memory raw = vm.parseJsonBytes(json, string.concat(p, "canonical"));
                Envelope memory e = this.decode(raw);
                assertEq(e.sourceSender, address(8));
                assertEq(uint256(e.messageType), kind);
                assertEq(raw, abi.encode(e.sourceSender, e.messageType, e.payload));
                bytes32 id = B.messageID(s, 7, e);
                assertEq(id, vm.parseJsonBytes32(json, string.concat(p, "messageID")));
                assertEq(id, vm.parseJsonBytes32(json, string.concat(p, "leaf")));
                assertEq(B.sourceKey(s, e.sourceSender), vm.parseJsonBytes32(json, string.concat(p, "sourceKey")));
                assertNotEq(id, B.messageID(s, 8, e));
                d.outboxInstanceId = bytes32(uint256(42));
                assertNotEq(id, B.messageID(B.domain(d), 7, e));
                if (kind == 1) assertEq(B.assetAction(e.payload).amount, (uint256(1) << 96) + 1);
                else assertEq(B.genericAction(e.payload).targetGas, 65537);
                for (uint32 version = 0; version <= 2; version += 2) {
                    d.bridgeVersion = version;
                    vm.expectRevert(B.InvalidEnvelope.selector);
                    this.domain(d);
                }
            }
        }
    }

    function testInvalidArchives() external {
        string memory json = vm.readFile("../spec/testvectors/bridge/wire.json");
        for (uint256 i; i < 18; ++i) {
            bytes memory raw = vm.parseJsonBytes(json, string.concat(".bad[", vm.toString(i), "].raw"));
            vm.expectRevert();
            this.decode(raw);
        }
    }
}

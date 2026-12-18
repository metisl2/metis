// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;
import {
    TransparentUpgradeableProxy,
    ITransparentUpgradeableProxy
} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {ProxyAdmin} from "@openzeppelin/contracts/proxy/transparent/ProxyAdmin.sol";
import {ERC1967Utils} from "@openzeppelin/contracts/proxy/ERC1967/ERC1967Utils.sol";
import {Test} from "forge-std/Test.sol";
import {HistoryRegistry} from "../contracts/l1/HistoryRegistry.sol";
import {SYSTEM_CALLER} from "../contracts/l2/system/SystemAddresses.sol";

/// @dev Checks checkpoint registration and retention after Beacon root eviction.
contract HistoryRegistryTest is Test {
    address constant BEACON_ROOTS = 0x000F3df6D732807Ef1319fB7B8bB8522d0Beac02;

    function putRoot(bytes32 root) internal {
        vm.prank(SYSTEM_CALLER);
        (bool ok,) = BEACON_ROOTS.call(abi.encode(root));
        assertTrue(ok);
    }

    // Captured Fulu headers and finalized_checkpoint branch from spec/genesis/evidence.json.
    function testFinalizedCheckpointSurvivesRootEviction() external {
        HistoryRegistry impl =
            new HistoryRegistry(bytes32(uint256(1)), bytes32(uint256(2)), bytes32(uint256(3)), type(uint64).max, 32);
        vm.expectRevert(bytes4(keccak256("ERC1967ProxyUninitialized()")));
        new TransparentUpgradeableProxy(address(impl), address(this), "");
        HistoryRegistry reg = HistoryRegistry(
            address(
                new TransparentUpgradeableProxy(
                    address(impl), address(this), abi.encodeWithSignature("historyProfile()")
                )
            )
        );
        assertEq(reg.network(), bytes32(uint256(1)));
        assertEq(reg.instance(), bytes32(uint256(2)));
        assertEq(reg.historyProfile(), bytes32(uint256(3)));
        assertEq(reg.gloasEpoch(), type(uint64).max);
        assertEq(reg.slotsPerEpoch(), 32);
        vm.etch(
            BEACON_ROOTS,
            hex"3373fffffffffffffffffffffffffffffffffffffffe14604d57602036146024575f5ffd5b5f35801560495762001fff810690815414603c575f5ffd5b62001fff01545f5260205ff35b5f5ffd5b62001fff42064281555f359062001fff015500"
        );
        HistoryRegistry.Header memory observed = HistoryRegistry.Header(
            128,
            99,
            0xe8fb4c4011bd89be02aae27b86b1ecf9dc6a07b66896114816fb0b871f4b0643,
            0xecaedb90d62943e98cfc530de37d1350b735d80ce2d3b507f6a59534c6598cb6,
            0xa53b426bd834ad7fb91c1caa857c25ad848ed4cc946ae60d3159d3d329ac3788
        );
        HistoryRegistry.Header memory finalized = HistoryRegistry.Header(
            64,
            112,
            0xb77dc359c708c163f7cf3dd2cb0e51035f9743d01c8acc01e6a689974f50d5e7,
            0x489451bf2d90eb6deb6aa0d8954e6a9784d06ce1087afa100d447bb6ff5aa77a,
            0x6d2b4ba47c991a9ba0a73a6407e0a7c40dd8c8416c24fbab6a92f3db0fd900b8
        );
        bytes32[] memory branch = new bytes32[](7);
        branch[0] = 0x0200000000000000000000000000000000000000000000000000000000000000;
        branch[1] = 0x974ea8bd2b7b773225885c2a945143947ce814ad673925e69cd7f548b5dda2b2;
        branch[2] = 0x23a66230925831c2e9001e25692ad4da0010e0c3dfc043133e78dbda05b31c5d;
        branch[3] = 0xc19081e9c2cc0bda2387f658935789d5456d49cd749f6b4903280df6cae23691;
        branch[4] = 0x5f5f7265bccf03fb88791709bc1061045f24339672251a5dda136b85b99db351;
        branch[5] = 0xf7bd399175e77b370464522f58f1300df53ae242dc330786faf06ce71f6cf458;
        branch[6] = 0x5c1df8456e0d1650cd78a2a02270fd8111f5f268cd59c994bc1b0273998aa074;

        uint256 timestamp = 100;
        vm.warp(timestamp);
        putRoot(reg.headerRoot(observed));
        bytes32 id = impl.registerFinalizedCheckpoint(timestamp, observed, 2, finalized, branch);
        assertFalse(reg.registered(id));
        assertEq(reg.registerFinalizedCheckpoint(timestamp, observed, 2, finalized, branch), id);
        assertEq(vm.load(address(reg), keccak256(abi.encode(id, uint256(0)))), bytes32(uint256(1)));
        HistoryRegistry next = new HistoryRegistry(
            reg.network(), reg.instance(), reg.historyProfile(), reg.gloasEpoch(), reg.slotsPerEpoch()
        );
        ProxyAdmin admin = ProxyAdmin(address(uint160(uint256(vm.load(address(reg), ERC1967Utils.ADMIN_SLOT)))));
        assertEq(admin.owner(), address(this));
        admin.upgradeAndCall(ITransparentUpgradeableProxy(address(reg)), address(next), "");
        assertEq(vm.load(address(reg), ERC1967Utils.IMPLEMENTATION_SLOT), bytes32(uint256(uint160(address(next)))));
        assertFalse(next.registered(id));
        assertTrue(reg.registered(id));
        assertEq(reg.registerFinalizedCheckpoint(timestamp, observed, 2, finalized, branch), id);
        vm.expectRevert(HistoryRegistry.InvalidCheckpoint.selector);
        reg.registerFinalizedCheckpoint(timestamp, observed, 3, finalized, branch);
        branch[1] ^= bytes32(uint256(1));
        vm.expectRevert(HistoryRegistry.InvalidCheckpoint.selector);
        reg.registerFinalizedCheckpoint(timestamp, observed, 2, finalized, branch);
        branch[1] ^= bytes32(uint256(1));
        vm.warp(timestamp + 8191);
        putRoot(bytes32(uint256(55)));
        vm.expectRevert(HistoryRegistry.InvalidCheckpoint.selector);
        reg.registerFinalizedCheckpoint(timestamp, observed, 2, finalized, branch);
        assertTrue(reg.registered(id));
    }
}

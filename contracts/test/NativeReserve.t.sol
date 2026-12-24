// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {BridgeFixture} from "./BridgeFixture.sol";
import {AssetTransfer, AssetKind, MessageRange} from "../contracts/shared/bridge/Bridge.sol";
import {L2_NATIVE_RESERVE} from "../contracts/l2/system/SystemAddresses.sol";

contract NativeReserveTest is BridgeFixture {
    function _cut(uint256 pendingEM, uint256 pendingME) private view {
        uint256 backing = metis.balanceOf(address(escrow));
        uint256 circulating = 1 ether + 400 - L2_NATIVE_RESERVE.balance;
        assertEq(backing, circulating + pendingEM + pendingME);
        assertEq(escrow.lockedERC20(address(metis)), 0);
        assertEq(metis.totalSupply(), 1 ether);
    }

    function testInitialSupportCoversFirstMetisExitAndLaterDeposit() external {
        bytes32 c = _both(AssetKind.METIS);
        metis.transfer(address(escrow), 400);
        _cut(0, 0);
        AssetTransfer memory t = AssetTransfer(c, 19, USER, RETURN);
        outbox.sendAsset{value: 32}(t, me, 1);
        _cut(0, 19);
        l1.executeMessages(_range(false, 0, address(this), t), 0, true);
        _cut(0, 0);
        assertEq(metis.balanceOf(USER), 19);
        metis.approve(address(escrow), 19);
        hub.sendAsset{value: 17}(t, em, 1);
        _cut(19, 0);
        l2.executeMessages(_range(true, 0, address(this), t), 0, true);
        assertEq(USER.balance, 19);
        _cut(0, 0);
    }

    function testBurnDoesNotReopenIssuance() external {
        assertEq(metis.decimals(), 18);
        metis.burn(1);
        (bool ok,) = address(metis).call(abi.encodeWithSignature("mint(address,uint256)", USER, 1));
        assertFalse(ok);
        assertEq(metis.totalSupply(), 1 ether - 1);
    }
}

// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {SignedTransaction} from "./SignedTransaction.sol";
import {ProofHarness} from "./ProofFeasibility.t.sol";
import {BridgedERC20} from "../contracts/l2/assets/BridgedERC20.sol";

/// @dev Ordinary transactions leave allowance and balances cold at the start of each callback.
contract GenericTokenGasTest is SignedTransaction {
    function testAmsterdamEmptyReservoir() external {
        _callbacks(500_000);
    }

    function testAmsterdamFundedReservoir() external {
        _callbacks(20_000_000);
    }

    function _callbacks(uint256 txGas) private {
        vm.setEvmVersion("amsterdam");
        vm.fee(0);
        vm.deal(vm.addr(1), 1 ether);
        ProofHarness caller = new ProofHarness();
        address recipient = makeAddr("recipient");
        BridgedERC20 token = new BridgedERC20(recipient, "Bridge", "BRG", 18);
        deal(address(token), address(caller), 10, true);
        for (uint256 amount = 1; amount <= 2; ++amount) {
            _call(caller, token, abi.encodeCall(token.approve, (recipient, amount)), txGas);
            assertEq(token.allowance(address(caller), recipient), amount);
            _call(caller, token, abi.encodeCall(token.transfer, (recipient, amount)), txGas);
            uint256 transferred = amount == 1 ? 1 : 3;
            assertEq(token.balanceOf(recipient), transferred);
            assertEq(token.balanceOf(address(caller)), 10 - transferred);
        }
    }

    function _call(ProofHarness caller, BridgedERC20 token, bytes memory data, uint256 txGas) private {
        bytes memory input = abi.encodeCall(caller.exact, (address(token), data, 160_000, 1000));
        assertTrue(abi.decode(executeSigned(1, address(caller), input, txGas), (bool)));
    }
}

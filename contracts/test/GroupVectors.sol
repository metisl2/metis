// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;
import {Test} from "forge-std/Test.sol";

abstract contract GroupVectors is Test {
    function vectorProof(string memory v, uint256 total, uint256 g) internal pure returns (bytes32[] memory) {
        uint256 rows = vm.parseJsonArrayLength(v, ".cases");
        for (uint256 i; i < rows; ++i) {
            string memory row = string.concat(".cases[", vm.toString(i), "]");
            if (
                vm.parseJsonUint(v, string.concat(row, ".total")) == total
                    && vm.parseJsonUint(v, string.concat(row, ".groupIndex")) == g
            ) {
                return vm.parseJsonBytes32Array(v, string.concat(row, ".proof"));
            }
        }
        revert("missing group");
    }
}

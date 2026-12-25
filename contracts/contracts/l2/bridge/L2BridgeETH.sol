// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {L2ETH} from "../assets/L2ETH.sol";
import {BridgeAssetToken} from "../assets/BridgeAssetToken.sol";

contract L2BridgeETH is L2ETH, BridgeAssetToken {}

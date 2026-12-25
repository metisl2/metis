// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {GasEnvelope} from "../GasEnvelope.sol";
import {BridgeCodec} from "./BridgeCodec.sol";
import {IDispatcher, IGenericCaller} from "./Bridge.sol";

/// @notice Immutable application identity for one authenticated source sender.
contract GenericCaller is IGenericCaller {
    IDispatcher public immutable dispatcher;
    bytes32 public immutable sourceDomain;
    address public immutable sourceSender;

    constructor(IDispatcher d, bytes32 source, address sender) {
        require(address(d) != address(0) && sender != address(0), UnauthorizedCall());
        dispatcher = d;
        sourceDomain = source;
        sourceSender = sender;
    }

    function execute(address target, bytes calldata data, uint64 effective) external {
        require(msg.sender == address(dispatcher), UnauthorizedCall());
        (bytes32 id, address caller, bytes32 commitment) = dispatcher.activeGenericCall();
        bytes32 key = BridgeCodec.sourceKey(sourceDomain, sourceSender);
        require(
            caller == address(this) && commitment == BridgeCodec.callHash(id, key, target, data, effective),
            UnauthorizedCall()
        );
        require(GasEnvelope.callExact(target, data, effective, 1000), CallFailed());
    }
}

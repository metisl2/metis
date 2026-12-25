// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Create2} from "@openzeppelin/contracts/utils/Create2.sol";
import {BridgeCodec} from "./BridgeCodec.sol";
import {GenericCaller} from "./GenericCaller.sol";
import {IDispatcher, IGenericCaller, IGenericCallerFactory} from "./Bridge.sol";

contract GenericCallerFactory is IGenericCallerFactory {
    IDispatcher public immutable dispatcher;
    mapping(bytes32 sourceKey => bytes32 runtimeHash) private deployedCode;

    constructor(IDispatcher d) {
        require(address(d) != address(0), IGenericCaller.UnauthorizedCall());
        dispatcher = d;
    }

    function callerAddress(bytes32 source, address sender) public view returns (address) {
        bytes32 initHash =
            keccak256(bytes.concat(type(GenericCaller).creationCode, abi.encode(dispatcher, source, sender)));
        return Create2.computeAddress(BridgeCodec.sourceKey(source, sender), initHash);
    }

    // Only the active caller address is needed to authorize creation.
    function getOrCreate(bytes32 source, address sender) external returns (address caller) {
        require(msg.sender == address(dispatcher), IGenericCaller.UnauthorizedCall());
        bytes32 key = BridgeCodec.sourceKey(source, sender);
        caller = callerAddress(source, sender);
        // forge-lint: disable-next-line(unused-return)
        (, address active,) = dispatcher.activeGenericCall();
        require(caller == active, IGenericCaller.UnauthorizedCall());
        bytes32 expected = deployedCode[key];
        if (expected == 0) {
            address deployed = address(new GenericCaller{salt: key}(dispatcher, source, sender));
            require(deployed == caller, IGenericCaller.UnauthorizedCall());
            deployedCode[key] = caller.codehash;
        } else {
            require(caller.codehash == expected, IGenericCaller.UnauthorizedCall());
        }
    }
}

// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Test} from "forge-std/Test.sol";
import {GenericCallerFactory} from "../contracts/shared/bridge/GenericCallerFactory.sol";
import {IDispatcher, IGenericCaller} from "../contracts/shared/bridge/Bridge.sol";

/// @dev An isolated Dispatcher boundary lets each context field vary without
///      replacing the Caller or its CREATE2 factory.
contract BridgeCallerTest is Test {
    GenericCallerFactory factory;
    bytes32 constant SOURCE = bytes32("source");
    address constant SENDER = address(0x123456);
    bytes32 constant ID = bytes32("message");
    uint64 constant BUDGET = 240000;
    bytes32 private activeID;
    bytes32 private commitment;
    address private caller;
    address private active;
    uint256 private calls;

    function activeGenericCall() external view returns (bytes32, address, bytes32) {
        return (activeID, active, commitment);
    }

    function perform() external payable {
        require(msg.sender == caller && msg.value == 0);
        ++calls;
    }

    function _commit(bytes32 domain, address sender) private view returns (bytes32) {
        bytes32 key = keccak256(abi.encode(keccak256("METIS_SOURCE_KEY_V1"), domain, sender));
        return keccak256(
            abi.encode(
                keccak256("METIS_GENERIC_CALL_V1"), ID, key, address(this), abi.encodeCall(this.perform, ()), BUDGET
            )
        );
    }

    function setUp() public {
        factory = new GenericCallerFactory(IDispatcher(address(this)));
        caller = factory.callerAddress(SOURCE, SENDER);
        activeID = ID;
        commitment = _commit(SOURCE, SENDER);
        active = caller;
    }

    function testOnlyMatchingContextCanForward() external {
        bytes memory action = abi.encodeCall(this.perform, ());
        IGenericCaller c = IGenericCaller(factory.getOrCreate(SOURCE, SENDER));
        vm.prank(SENDER);
        vm.expectRevert(IGenericCaller.UnauthorizedCall.selector);
        c.execute(address(this), action, BUDGET);
        vm.expectRevert(IGenericCaller.UnauthorizedCall.selector);
        c.execute(address(4), action, BUDGET);
        vm.expectRevert(IGenericCaller.UnauthorizedCall.selector);
        c.execute(address(this), bytes.concat(action, hex"00"), BUDGET);
        vm.expectRevert(IGenericCaller.UnauthorizedCall.selector);
        c.execute(address(this), action, BUDGET + 1);
        activeID = "different";
        vm.expectRevert(IGenericCaller.UnauthorizedCall.selector);
        c.execute(address(this), action, BUDGET);
        activeID = ID;
        active = SENDER;
        vm.expectRevert(IGenericCaller.UnauthorizedCall.selector);
        c.execute(address(this), action, BUDGET);
        active = caller;
        commitment = _commit("different", SENDER);
        vm.expectRevert(IGenericCaller.UnauthorizedCall.selector);
        c.execute(address(this), action, BUDGET);
        commitment = _commit(SOURCE, address(this));
        vm.expectRevert(IGenericCaller.UnauthorizedCall.selector);
        c.execute(address(this), action, BUDGET);
        commitment = _commit(SOURCE, SENDER);
        c.execute(address(this), action, BUDGET);
        assertEq(calls, 1);
    }

    function testRuntimeContinuityAndFactoryAuthority() external {
        vm.prank(SENDER);
        vm.expectRevert(IGenericCaller.UnauthorizedCall.selector);
        factory.getOrCreate(SOURCE, SENDER);
        vm.expectRevert(IGenericCaller.UnauthorizedCall.selector);
        factory.getOrCreate(SOURCE, address(this));
        assertEq(caller.code.length, 0);
        assertEq(factory.getOrCreate(SOURCE, SENDER), caller);
        bytes memory approved = caller.code;
        vm.etch(caller, hex"00");
        vm.expectRevert(IGenericCaller.UnauthorizedCall.selector);
        factory.getOrCreate(SOURCE, SENDER);
        vm.etch(caller, "");
        vm.expectRevert(IGenericCaller.UnauthorizedCall.selector);
        factory.getOrCreate(SOURCE, SENDER);
        vm.etch(caller, approved);
        assertEq(factory.getOrCreate(SOURCE, SENDER), caller);
    }
}

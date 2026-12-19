// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

/// @dev The ordinal identifies the operation in the genesis request schema.
enum RequestKind {
    TopUp,
    FundRewards,
    WithdrawPrincipal,
    Reserved3,
    Reserved4,
    Exit,
    SetParameters,
    AppointValidator,
    CreateSequencer,
    ApproveSequencer,
    RevokeSequencer,
    ConfigurePayout,
    SetSequencerKey,
    NominateOwner,
    AcceptOwner,
    RestoreSequencer,
    TopUpBid,
    WithdrawBidBalance,
    ForceRemoveSequencer
}

/// @dev The Hub assigns the sequence, consensus height and execution time. Execution time selects the original encoding.
///      The kind determines how to interpret entity, recipient and values. gweiAmount is in whole Gwei of native METIS.
struct Request {
    uint64 enqueuedExecutionTime;
    bytes32 instance;
    uint64 sequence;
    uint64 enqueuedHeight;
    RequestKind kind;
    uint64 entity;
    address applicant;
    address recipient;
    uint64 gweiAmount;
    uint64[5] values;
    address beneficiary;
    bytes32 keyID;
}

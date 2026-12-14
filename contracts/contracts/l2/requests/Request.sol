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

/// @dev The Hub assigns sequence and consensus height at enqueue time. The schema and network instance travel with the request.
///      The kind determines how to interpret entity, recipient and values. gweiAmount is in whole Gwei of native METIS.
struct Request {
    bytes32 schema;
    bytes32 instance;
    uint64 sequence;
    RequestKind kind;
    uint64 entity;
    address applicant;
    address recipient;
    uint64 gweiAmount;
    uint64 enqueuedHeight;
    uint64[5] values;
    address beneficiary;
    bytes32 keyID;
}

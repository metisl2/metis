// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Request, RequestKind} from "./Request.sol";

/// @dev Gas weights and the METIS/ETH rate are scaled by 1,000,000.
struct DAPricing {
    uint64 blobWeight;
    uint64 executionWeight;
    uint64 ethToMetisRate;
    uint64 minPriceWei;
    uint64 maxPriceWei;
}

struct AuctionParameters {
    uint64 minBondGwei;
    uint64 maxBidGwei;
    uint64 slashBPS;
    uint64 maxBondGwei;
    uint64 maxBondBoostBPS;
}

struct RewardParameters {
    uint64 fixedRewardGwei;
    uint64 jailSeconds;
    uint64 withdrawalDelaySeconds;
}

struct ExecutionLimits {
    uint64 targetGasLimit;
    uint64 maxTransactions;
    uint64 maxCandidateBytes;
}

/// @dev Maps business arguments to the V1 request tuple. Unused words stay zero.
library RequestCodec {
    function member(RequestKind kind, uint64 index) internal pure returns (Request memory r) {
        r.kind = kind;
        r.entity = index;
    }

    function recipient(RequestKind kind, uint64 index, address target) internal pure returns (Request memory r) {
        r = member(kind, index);
        r.recipient = target;
    }

    function principal(RequestKind kind, uint64 index, address target, uint64 amountGwei)
        internal
        pure
        returns (Request memory r)
    {
        r = recipient(kind, index, target);
        r.gweiAmount = amountGwei;
    }

    function rewardFunding(uint64 amountGwei) internal pure returns (Request memory r) {
        r.kind = RequestKind.FundRewards;
        r.gweiAmount = amountGwei;
    }

    function creation(address beneficiary, uint64 bondGwei, bytes32 keyID, address refund)
        internal
        pure
        returns (Request memory r)
    {
        r.kind = RequestKind.CreateSequencer;
        r.recipient = refund;
        r.gweiAmount = bondGwei;
        r.beneficiary = beneficiary;
        r.keyID = keyID;
    }

    function appointment(address beneficiary, bytes32 keyID) internal pure returns (Request memory r) {
        r.kind = RequestKind.AppointValidator;
        r.recipient = beneficiary;
        r.keyID = keyID;
    }

    function rotation(uint64 index, bytes32 keyID) internal pure returns (Request memory r) {
        r = member(RequestKind.SetSequencerKey, index);
        r.keyID = keyID;
    }

    function acceptance(uint64 index, uint64 nomination) internal pure returns (Request memory r) {
        r = member(RequestKind.AcceptOwner, index);
        r.values[0] = nomination;
    }

    function daPricing(DAPricing calldata p) internal pure returns (Request memory r) {
        r.kind = RequestKind.SetParameters;
        r.entity = 1;
        r.values = [p.blobWeight, p.executionWeight, p.ethToMetisRate, p.minPriceWei, p.maxPriceWei];
    }

    function auction(AuctionParameters calldata p) internal pure returns (Request memory r) {
        r.kind = RequestKind.SetParameters;
        r.entity = 2;
        r.values = [p.minBondGwei, p.maxBidGwei, p.slashBPS, p.maxBondGwei, p.maxBondBoostBPS];
    }

    function rewards(RewardParameters calldata p) internal pure returns (Request memory r) {
        r.kind = RequestKind.SetParameters;
        r.entity = 3;
        r.values = [p.fixedRewardGwei, p.jailSeconds, p.withdrawalDelaySeconds, 0, 0];
    }

    function keyRevealTimeout(uint64 heights) internal pure returns (Request memory r) {
        r.kind = RequestKind.SetParameters;
        r.entity = 4;
        r.values[0] = heights;
    }

    function execution(ExecutionLimits calldata p) internal pure returns (Request memory r) {
        r.kind = RequestKind.SetParameters;
        r.entity = 5;
        r.values = [p.targetGasLimit, p.maxTransactions, p.maxCandidateBytes, 0, 0];
    }
}

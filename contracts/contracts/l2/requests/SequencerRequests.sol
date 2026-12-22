// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Request, RequestKind} from "./Request.sol";
import {RequestCodec} from "./RequestCodec.sol";
import {RequestFunding, KeyReveal} from "./RequestFunding.sol";

/// @dev Admission uses the last installed identities. Consensus rechecks the member at consumption.
abstract contract SequencerRequests is RequestFunding {
    error InvalidIdentityUpdate();
    error UnauthorizedMember();
    error MemberRequestPending();
    error ZeroRequestRecipient();
    error ZeroRequestAmount();
    error ZeroPayoutAddress();

    struct SequencerInfo {
        address owner;
        bool exiting;
        uint64 lastRequest;
    }

    struct PendingOwner {
        address nominee;
        uint64 nomination;
    }

    struct IdentityUpdate {
        uint64 index;
        address owner;
        bool exiting;
        address nominee;
        uint64 nomination;
    }

    /// @notice Admission identities at the last installed NORMAL plus the latest member request sequence.
    mapping(uint64 => SequencerInfo) public sequencers;
    /// @notice Accepted nominations, keyed by permanent Sequencer index.
    mapping(uint64 => PendingOwner) public pendingOwners;

    /// @notice Up to 16 activations, 16 exported requests and 16 final principal payments.
    uint256 public constant MAX_IDENTITY_UPDATES = 48;

    /// @notice Apply the ordered CL identity changes without consuming or releasing queue slots.
    // Invalid batches must revert atomically before committing any identity.
    // forge-lint: disable-next-item(require-revert-in-loop)
    function syncSequencers(IdentityUpdate[] calldata updates) external onlySystem {
        require(updates.length > 0 && updates.length <= MAX_IDENTITY_UPDATES, InvalidIdentityUpdate());
        uint256 offset;
        assembly ("memory-safe") {
            offset := updates.offset
        }
        require(offset == 68 && msg.data.length == 68 + 160 * updates.length, InvalidCalldata());
        for (uint256 i; i < updates.length; ++i) {
            IdentityUpdate calldata u = updates[i];
            require(i == 0 || updates[i - 1].index < u.index, InvalidIdentityUpdate());
            require((u.nominee == address(0)) == (u.nomination == 0), InvalidIdentityUpdate());
            if (u.owner == address(0)) {
                require(!u.exiting && u.nomination == 0, InvalidIdentityUpdate());
                delete sequencers[u.index];
                delete pendingOwners[u.index];
            } else {
                require(!u.exiting || u.nomination == 0, InvalidIdentityUpdate());
                SequencerInfo storage info = sequencers[u.index];
                info.owner = u.owner;
                info.exiting = u.exiting;
                pendingOwners[u.index] = PendingOwner(u.nominee, u.nomination);
            }
        }
    }

    /// @notice Add whole Gwei to the caller's Sequencer Bond.
    function topUp(uint64 sequencerIndex) external payable returns (uint64 sequence) {
        return memberDeposit(RequestKind.TopUp, sequencerIndex);
    }

    /// @notice Add whole Gwei to the caller's Sequencer bidding balance.
    function topUpBid(uint64 sequencerIndex) external payable returns (uint64 sequence) {
        return memberDeposit(RequestKind.TopUpBid, sequencerIndex);
    }

    function memberDeposit(RequestKind kind, uint64 index) private returns (uint64 sequence) {
        require(msg.data.length == 36, InvalidCalldata());
        uint64 amount = depositGwei();
        sequence = submitOwner(index, RequestCodec.principal(kind, index, msg.sender, amount));
        ESCROW.lockMemberDeposit{value: msg.value}(sequence, msg.sender, amount);
    }

    /// @notice Request a withdrawal from the Bond, including during exit.
    function withdrawBond(uint64 index, address recipient, uint64 amountGwei) external returns (uint64) {
        return withdraw(RequestKind.WithdrawPrincipal, index, recipient, amountGwei);
    }

    /// @notice Request a withdrawal from bidding principal, including during exit.
    function withdrawBidBalance(uint64 index, address recipient, uint64 amountGwei) external returns (uint64) {
        return withdraw(RequestKind.WithdrawBidBalance, index, recipient, amountGwei);
    }

    function withdraw(RequestKind kind, uint64 index, address recipient, uint64 amountGwei) private returns (uint64) {
        require(msg.data.length == 100, InvalidCalldata());
        require(recipient != address(0), ZeroRequestRecipient());
        require(amountGwei > 0, ZeroRequestAmount());
        SequencerInfo storage info = sequencers[index];
        require(info.owner != address(0) && info.owner == msg.sender, UnauthorizedMember());
        return submitMember(info, RequestCodec.principal(kind, index, recipient, amountGwei));
    }

    /// @notice Leave the roster without withdrawing either principal.
    function exitSequencer(uint64 index) external returns (uint64) {
        require(msg.data.length == 36, InvalidCalldata());
        return submitOwner(index, RequestCodec.member(RequestKind.Exit, index));
    }

    /// @notice Request a new beneficiary for subsequent payouts.
    function configurePayout(uint64 index, address beneficiary) external returns (uint64) {
        require(beneficiary != address(0), ZeroPayoutAddress());
        return submitOwner(index, RequestCodec.recipient(RequestKind.ConfigurePayout, index, beneficiary));
    }

    /// @notice Nominate a successor, or use the zero address to cancel a nomination.
    function nominateOwner(uint64 index, address nominee) external returns (uint64) {
        return submitOwner(index, RequestCodec.recipient(RequestKind.NominateOwner, index, nominee));
    }

    /// @notice Only the nominee may accept the exact installed nomination.
    function acceptOwner(uint64 index, uint64 nomination) external returns (uint64) {
        PendingOwner storage pending = pendingOwners[index];
        require(
            nomination != 0 && pending.nomination == nomination && pending.nominee == msg.sender, UnauthorizedMember()
        );
        return submitMember(sequencers[index], RequestCodec.acceptance(index, nomination));
    }

    /// @notice Request a change to the operator key and pay for the later reveal.
    function setSequencerKey(uint64 index, KeyReveal calldata reveal) external payable returns (uint64 sequence) {
        uint256 daFee = checkKeyReveal(reveal, 0);
        sequence = submitOwner(index, RequestCodec.rotation(index, reveal.keyID));
        fundKeyReveal(sequence, reveal, daFee);
    }

    function submitOwner(uint64 index, Request memory r) private returns (uint64) {
        SequencerInfo storage info = sequencers[index];
        require(info.owner != address(0) && info.owner == msg.sender && !info.exiting, UnauthorizedMember());
        return submitMember(info, r);
    }

    /// @dev Owners and nominees share one slot until export, regardless of the CL outcome.
    function submitMember(SequencerInfo storage info, Request memory r) private returns (uint64 sequence) {
        require(info.lastRequest <= exported, MemberRequestPending());
        sequence = enqueue(r, ORDINARY_LIMIT);
        info.lastRequest = sequence;
    }

    /// @notice As Hub owner, request approval or revocation of sequencer permission.
    function authorizeSequencer(uint64 index, bool approved) external onlyOwner returns (uint64) {
        return governMember(index, approved ? RequestKind.ApproveSequencer : RequestKind.RevokeSequencer);
    }

    /// @notice As Hub owner, request reinstatement of a sequencer.
    function restoreSequencer(uint64 index) external onlyOwner returns (uint64) {
        return governMember(index, RequestKind.RestoreSequencer);
    }

    /// @notice Request removal of an undercollateralized member, preserving both principals.
    function forceRemoveSequencer(uint64 index) external onlyOwner returns (uint64) {
        require(msg.data.length == 36, InvalidCalldata());
        return governMember(index, RequestKind.ForceRemoveSequencer);
    }

    /// @dev An administrative action targets a member without occupying its self-service slot.
    function governMember(uint64 index, RequestKind kind) private returns (uint64) {
        require(sequencers[index].owner != address(0), UnauthorizedMember());
        return enqueue(RequestCodec.member(kind, index), QUEUE_CAPACITY);
    }
}

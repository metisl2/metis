// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {SafeCast} from "@openzeppelin/contracts/utils/math/SafeCast.sol";
import {L2_OPERATIONS_VAULT, L2_DEPOSIT_ESCROW, L2_TREASURY} from "../system/SystemAddresses.sol";

import {SystemAccess} from "../system/SystemAccess.sol";
import {Request, RequestKind} from "./Request.sol";

import {BusinessOwner} from "../../shared/access/BusinessOwner.sol";

interface IRequestEscrow {
    function lockMemberDeposit(uint64 sequence, address payer, uint64 amountGwei) external payable;
    function lockRewardFunding(uint64 sequence, address payer, uint64 amountGwei) external payable;
    function lockDeposit(uint64 sequence, address payer, address refund, uint64 amountGwei) external payable;
    function lockKeyRevealTip(uint64 sequence, address payer, address refund, uint256 tip) external payable;
}

/// @notice Queues execution-layer requests for ordered processing by consensus.
/// @dev A returned sequence confirms admission to the queue. Consensus decides the outcome after export.
///      Every enqueue reverts while QUEUE_CAPACITY requests are pending.
contract L2RequestHub is SystemAccess, BusinessOwner {
    IRequestEscrow private constant ESCROW = IRequestEscrow(L2_DEPOSIT_ESCROW);
    bytes32 internal constant KEY_REVEAL_REQUEST_SCHEMA = "METIS_REQUEST_KEY_REVEAL";

    error ZeroApplicant();
    error InvalidCalldata();
    error InvalidIdentityUpdate();
    error UnauthorizedMember();
    error MemberRequestPending();
    error UnauthorizedTreasury();
    error ZeroRefundAddress();
    error ZeroDepositAmount();
    error FractionalGweiDeposit();
    error InvalidRequestKind();
    error NonzeroExitRecipient();
    error NonzeroExitAmount();
    error ZeroRequestRecipient();
    error ZeroRequestAmount();
    error RequestQueueFull();
    error ZeroBeneficiary();
    error ZeroKeyID();
    error CreationNotAuthorized();
    error ZeroBondAmount();
    error InsufficientBondPayment(uint256 suppliedWei, uint256 bondWei);
    error InvalidCreationFeePayment(uint256 suppliedFeeWei, uint256 daFeeWei, uint256 tipWei);
    error InvalidKeyRevealFeePayment(uint256 suppliedFeeWei, uint256 daFeeWei, uint256 tipWei);
    error KeyRevealDAFeeTransferFailed();
    error ZeroPayoutAddress();

    /// @notice Changes the unused creation authorization of an applicant.
    event SequencerCreationAuthorizationChanged(address indexed applicant, bool authorized);

    event KeyRevealDAFeeUpdated(uint256 oldFee, uint256 newFee);
    event KeyRevealFeeSubmitted(
        uint64 indexed sequence, address indexed payer, address indexed refund, uint256 daFee, uint256 tip
    );

    /// @notice Bind the Hub owner and network and record the runtime release and queue layout.
    /// @param admin Initial Hub owner.
    /// @param network Network instance written into requests.
    /// @param initialKeyRevealDAFee Initial fixed KeyReveal DA fee in Wei.
    constructor(address admin, bytes32 network, uint256 initialKeyRevealDAFee) BusinessOwner(admin) {
        keyRevealDAFee = initialKeyRevealDAFee;
        instance = network;
        appliedRelease = release();
        layoutID = keccak256("METIS_HUB_LAYOUT_KEY_REVEAL");
    }
    /// @notice Maximum number of requests exported in one system dequeue.
    uint256 public constant BATCH_SIZE = 16;
    /// @notice Maximum number of requests awaiting export.
    uint64 public constant QUEUE_CAPACITY = 128;

    /// @notice Schema identifier attached to requests at enqueue time.
    /// @return Schema identifier for the current request encoding.
    function requestSchema() public pure virtual returns (bytes32) {
        return KEY_REVEAL_REQUEST_SCHEMA;
    }

    /// @notice Return the release number of the current Hub runtime.
    /// @return Runtime release number.
    function release() public pure virtual returns (uint256) {
        return 2;
    }
    /// @notice Network instance bound to each request.
    bytes32 public instance;
    /// @notice Last sequence exported to consensus. Zero denotes an empty export history.
    uint64 public exported;
    /// @notice Last sequence assigned. Pending requests occupy sequences exported + 1 through allocated.
    uint64 public allocated;
    mapping(uint64 sequence => bytes) private queue;
    /// @notice Release recorded when the Hub was initialized or upgraded.
    uint256 public appliedRelease;
    /// @notice Identifier of the persisted encoded request queue layout.
    bytes32 public layoutID;
    /// @notice Whether an applicant has an unused one-time creation authorization.
    mapping(address applicant => bool) public creationAuthorized;

    /// @notice The fixed KeyReveal DA fee in Wei charged when a request is submitted.
    uint256 public keyRevealDAFee;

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

    /// @notice Set the KeyReveal DA fee for subsequent submissions.
    function setKeyRevealDAFee(uint256 newFee) external onlyOwner {
        uint256 oldFee = keyRevealDAFee;
        keyRevealDAFee = newFee;
        emit KeyRevealDAFeeUpdated(oldFee, newFee);
    }

    /// @notice Authorize an applicant to enqueue one funded creation request.
    /// @param applicant Intended caller of the creation entry point.
    function authorizeSequencerCreation(address applicant) external onlyOwner {
        require(applicant != address(0), ZeroApplicant());
        // forge-lint: disable-next-line(missing-events-access-control)
        creationAuthorized[applicant] = true;
        emit SequencerCreationAuthorizationChanged(applicant, true);
    }

    /// @notice Withdraw an applicant's unused authorization.
    /// @param applicant Intended caller of the creation entry point.
    function revokeSequencerCreation(address applicant) external onlyOwner {
        require(applicant != address(0), ZeroApplicant());
        // forge-lint: disable-next-line(missing-events-access-control)
        delete creationAuthorized[applicant];
        emit SequencerCreationAuthorizationChanged(applicant, false);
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
        sequence = enqueueMember(prepare(kind, index, msg.sender, msg.sender, amount));
        // forge-lint: disable-next-line(arbitrary-send-eth)
        ESCROW.lockMemberDeposit{value: msg.value}(sequence, msg.sender, amount);
    }

    /// @notice Lock a nonrefundable Treasury contribution for the reward pool.
    function fundRewards() external payable returns (uint64 sequence) {
        require(msg.data.length == 4, InvalidCalldata());
        require(msg.sender == L2_TREASURY, UnauthorizedTreasury());
        uint64 amount = depositGwei();
        sequence = enqueue(prepare(RequestKind.FundRewards, 0, msg.sender, address(0), amount));
        // forge-lint: disable-next-line(arbitrary-send-eth)
        ESCROW.lockRewardFunding{value: msg.value}(sequence, msg.sender, amount);
    }

    function depositGwei() private view returns (uint64) {
        require(msg.value > 0, ZeroDepositAmount());
        require(msg.value % 1 gwei == 0, FractionalGweiDeposit());
        return SafeCast.toUint64(msg.value / 1 gwei);
    }

    /// @notice Withdraw Bond or bidding principal, or exit without withdrawing.
    function request(RequestKind kind, uint64 entity, address recipient, uint64 amount) external returns (uint64) {
        require(msg.data.length == 132, InvalidCalldata());
        require(
            kind == RequestKind.WithdrawPrincipal || kind == RequestKind.WithdrawBidBalance || kind == RequestKind.Exit,
            InvalidRequestKind()
        );
        if (kind == RequestKind.Exit) {
            require(recipient == address(0), NonzeroExitRecipient());
            require(amount == 0, NonzeroExitAmount());
        } else {
            require(recipient != address(0), ZeroRequestRecipient());
            require(amount > 0, ZeroRequestAmount());
        }
        return enqueueMember(prepare(kind, entity, msg.sender, recipient, amount));
    }

    /// @dev Bind a pending request to the network, schema and current consensus height.
    function prepare(RequestKind kind, uint64 entity, address applicant, address recipient, uint64 amount)
        private
        view
        returns (Request memory r)
    {
        r.schema = requestSchema();
        r.instance = instance;
        // enqueuedHeight records consensus height H; consensus-only results advance H while block.number stays unchanged.
        r.enqueuedHeight = uint64(block.slotnum);
        r.kind = kind;
        r.entity = entity;
        r.applicant = applicant;
        r.recipient = recipient;
        r.gweiAmount = amount;
    }

    function enqueueMember(Request memory r) private returns (uint64 sequence) {
        SequencerInfo storage info = sequencers[r.entity];
        bool withdrawing = r.kind == RequestKind.WithdrawPrincipal || r.kind == RequestKind.WithdrawBidBalance;
        require(info.owner != address(0) && (!info.exiting || withdrawing), UnauthorizedMember());
        if (r.kind == RequestKind.AcceptOwner) {
            PendingOwner storage pending = pendingOwners[r.entity];
            require(
                pending.nominee == msg.sender && pending.nomination != 0 && pending.nomination == r.values[0],
                UnauthorizedMember()
            );
        } else {
            require(info.owner == msg.sender, UnauthorizedMember());
        }
        require(info.lastRequest <= exported, MemberRequestPending());
        sequence = enqueue(r);
        info.lastRequest = sequence;
    }

    /// @dev Store the release-specific encoding under the assigned sequence.
    function enqueue(Request memory r) private returns (uint64) {
        require(allocated - exported < QUEUE_CAPACITY, RequestQueueFull());
        // forge-lint: disable-next-line(missing-events-arithmetic)
        r.sequence = ++allocated;
        queue[r.sequence] = encodeRequest(r);
        return r.sequence;
    }

    /// @dev Encode the request as an ABI tuple under the current schema. Overrides may use a different ABI layout.
    function encodeRequest(Request memory r) internal pure virtual returns (bytes memory) {
        return abi.encode(r);
    }

    /// @notice As Hub owner, queue a parameter group for consensus validation.
    /// @param family Parameter group identifier (1 through 5).
    /// @param values Five entries in index order [0] through [4]. Reserved entries shown as 0 must be zero.
    ///   1. DA pricing [blobWeight, executionWeight, ethToMetisRate, minPrice, maxPrice].
    ///      Weights (L1 gas per DA gas) and rate (METIS wei per ETH wei) are scaled by 1,000,000.
    ///      Both price bounds are in METIS wei per DA gas.
    ///   2. Bond and bidding [minBondGwei, maxBidGwei, slashGwei, maxBondGwei, maxBondBoostBPS].
    ///   3. Rewards and delays [fixedRewardGwei, jailSeconds, withdrawalDelaySeconds, 0, 0].
    ///   4. Key reveal [timeoutInConsensusHeights, 0, 0, 0, 0].
    ///   5. Execution [targetGasLimit, maxTransactions, maxCandidateBytes, 0, 0].
    ///      For family 5 only, zero in entries [0] through [2] leaves that limit unchanged.
    ///      At least one limit must be specified and every specified limit must strictly increase.
    /// @return sequence Assigned Hub sequence.
    function setParameters(uint64 family, uint64[5] calldata values) external onlyOwner returns (uint64 sequence) {
        Request memory r = prepare(RequestKind.SetParameters, family, msg.sender, address(0), 0);
        r.values = values;
        return enqueue(r);
    }

    /// @notice As Hub owner, propose a validator key and reward beneficiary.
    /// @param beneficiary Nonzero validator reward recipient.
    /// @param keyID Network-scoped native consensus KeyID.
    /// @param refund Fixed recipient of any Tip refund.
    /// @param tip Additional Wei escrowed for the block that includes the reveal.
    /// @return sequence Assigned Hub sequence.
    function appointValidator(address beneficiary, bytes32 keyID, address refund, uint256 tip)
        external
        payable
        onlyOwner
        returns (uint64 sequence)
    {
        require(beneficiary != address(0), ZeroBeneficiary());
        require(keyID != bytes32(0), ZeroKeyID());
        require(refund != address(0), ZeroRefundAddress());
        uint256 daFee = keyRevealDAFee;
        require(msg.value >= daFee && msg.value - daFee == tip, InvalidKeyRevealFeePayment(msg.value, daFee, tip));
        Request memory r = prepare(RequestKind.AppointValidator, 0, msg.sender, beneficiary, 0);
        r.keyID = keyID;
        sequence = enqueue(r);
        fundKeyReveal(sequence, refund, daFee, tip);
    }

    /// @notice Consume a creation authorization, lock the Bond and Tip separately, and pay the Operations Vault.
    /// @param refund Fixed recipient of either refund.
    /// @param beneficiary Nonzero sequencer reward recipient.
    /// @param keyID Network-scoped native consensus KeyID.
    /// @param bondGwei Initial bond in whole Gwei.
    /// @param tip Additional Wei escrowed for the block that includes the reveal.
    /// @return sequence Assigned Hub sequence.
    function createSequencer(address refund, address beneficiary, bytes32 keyID, uint64 bondGwei, uint256 tip)
        external
        payable
        returns (uint64 sequence)
    {
        require(creationAuthorized[msg.sender], CreationNotAuthorized());
        require(refund != address(0), ZeroRefundAddress());
        require(beneficiary != address(0), ZeroBeneficiary());
        require(keyID != bytes32(0), ZeroKeyID());
        require(bondGwei > 0, ZeroBondAmount());
        uint256 bondWei = uint256(bondGwei) * 1 gwei;
        uint256 daFee = keyRevealDAFee;
        require(msg.value >= bondWei, InsufficientBondPayment(msg.value, bondWei));
        uint256 feeWei = msg.value - bondWei;
        require(feeWei >= daFee && feeWei - daFee == tip, InvalidCreationFeePayment(feeWei, daFee, tip));

        // forge-lint: disable-next-line(missing-events-access-control)
        delete creationAuthorized[msg.sender];
        emit SequencerCreationAuthorizationChanged(msg.sender, false);
        Request memory r = prepare(RequestKind.CreateSequencer, 0, msg.sender, refund, bondGwei);
        r.beneficiary = beneficiary;
        r.keyID = keyID;
        sequence = enqueue(r);
        // Forward the caller's Bond to the fixed Escrow.
        // forge-lint: disable-next-line(arbitrary-send-eth)
        ESCROW.lockDeposit{value: bondWei}(sequence, msg.sender, refund, bondGwei);
        fundKeyReveal(sequence, refund, daFee, tip);
    }

    /// @notice Request an operator key change for the sequencer, binding the caller and commitment.
    /// @param entity Sequencer identifier.
    /// @param keyID Network-scoped native consensus KeyID.
    /// @param refund Fixed recipient of any Tip refund.
    /// @param tip Additional Wei escrowed for the block that includes the reveal.
    /// @return sequence Assigned Hub sequence.
    function setSequencerKey(uint64 entity, bytes32 keyID, address refund, uint256 tip)
        external
        payable
        returns (uint64 sequence)
    {
        require(keyID != bytes32(0), ZeroKeyID());
        require(refund != address(0), ZeroRefundAddress());
        uint256 daFee = keyRevealDAFee;
        require(msg.value >= daFee && msg.value - daFee == tip, InvalidKeyRevealFeePayment(msg.value, daFee, tip));
        Request memory r = prepare(RequestKind.SetSequencerKey, entity, msg.sender, address(0), 0);
        r.keyID = keyID;
        sequence = enqueueMember(r);
        fundKeyReveal(sequence, refund, daFee, tip);
    }

    // Both destinations are fixed system contracts. Each payment is a portion of msg.value.
    // forge-lint: disable-next-item(reentrancy-events)
    function fundKeyReveal(uint64 sequence, address refund, uint256 daFee, uint256 tip) private {
        ESCROW.lockKeyRevealTip{value: tip}(sequence, msg.sender, refund, tip);
        if (daFee != 0) {
            // forge-lint: disable-next-line(arbitrary-send-eth)
            (bool paid,) = L2_OPERATIONS_VAULT.call{value: daFee}("");
            require(paid, KeyRevealDAFeeTransferFailed());
        }
        emit KeyRevealFeeSubmitted(sequence, msg.sender, refund, daFee, tip);
    }

    /// @notice As Hub owner, request approval or revocation of sequencer permission.
    /// @param entity Sequencer identifier.
    /// @param approved True to request approval, false to request revocation.
    /// @return Assigned Hub sequence.
    function authorizeSequencer(uint64 entity, bool approved) external onlyOwner returns (uint64) {
        return enqueue(
            prepare(
                approved ? RequestKind.ApproveSequencer : RequestKind.RevokeSequencer, entity, msg.sender, address(0), 0
            )
        );
    }

    /// @notice As Hub owner, request reinstatement of a sequencer.
    /// @param entity Sequencer identifier.
    /// @return Assigned Hub sequence.
    function restoreSequencer(uint64 entity) external onlyOwner returns (uint64) {
        return enqueue(prepare(RequestKind.RestoreSequencer, entity, msg.sender, address(0), 0));
    }

    /// @notice Ask consensus to remove an undercollateralized Sequencer, preserving both principals.
    function forceRemoveSequencer(uint64 sequencerIndex) external onlyOwner returns (uint64 sequence) {
        require(msg.data.length == 36, InvalidCalldata());
        return enqueue(prepare(RequestKind.ForceRemoveSequencer, sequencerIndex, msg.sender, address(0), 0));
    }

    /// @notice Request a new payout address for the sequencer.
    /// @param entity Sequencer identifier.
    /// @param payout Proposed nonzero payout address.
    /// @return Assigned Hub sequence.
    function configurePayout(uint64 entity, address payout) external returns (uint64) {
        require(payout != address(0), ZeroPayoutAddress());
        return enqueueMember(prepare(RequestKind.ConfigurePayout, entity, msg.sender, payout, 0));
    }

    /// @notice Queue a sequencer ownership nomination for consensus processing.
    /// @param entity Sequencer identifier.
    /// @param nominee Proposed successor, or zero to request cancellation of the current nomination.
    /// @return Assigned Hub sequence.
    function nominateOwner(uint64 entity, address nominee) external returns (uint64) {
        return enqueueMember(prepare(RequestKind.NominateOwner, entity, msg.sender, nominee, 0));
    }

    /// @notice Queue acceptance of a sequencer ownership nomination.
    /// @param entity Sequencer identifier.
    /// @param nomination Sequence of the nomination being accepted.
    /// @return sequence Assigned Hub sequence.
    function acceptOwner(uint64 entity, uint64 nomination) external returns (uint64 sequence) {
        Request memory r = prepare(RequestKind.AcceptOwner, entity, msg.sender, address(0), 0);
        r.values[0] = nomination;
        return enqueueMember(r);
    }

    /// @notice Export and remove the oldest pending requests. Only the system caller may advance the queue.
    /// @return prefix Requests in ascending sequence order, limited to BATCH_SIZE. An empty queue returns an empty array.
    function dequeue() external onlySystem returns (bytes[] memory prefix) {
        uint256 count = allocated - exported;
        if (count > BATCH_SIZE) count = BATCH_SIZE;
        prefix = new bytes[](count);
        for (uint256 i; i < count; ++i) {
            uint64 sequence = ++exported;
            prefix[i] = queue[sequence];
            delete queue[sequence];
        }
    }
}

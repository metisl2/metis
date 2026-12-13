// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {SafeCast} from "@openzeppelin/contracts/utils/math/SafeCast.sol";
import {L2_OPERATIONS_VAULT, L2_DEPOSIT_ESCROW} from "../system/SystemAddresses.sol";

import {SystemAccess} from "../system/SystemAccess.sol";
import {Request, RequestKind} from "./Request.sol";

import {BusinessOwner} from "../../shared/access/BusinessOwner.sol";

interface IRequestEscrow {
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
    error InvalidDepositKind();
    error InvalidDepositEntity();
    error ZeroRefundAddress();
    error ZeroDepositAmount();
    error FractionalGweiDeposit();
    error InvalidRequestKind();
    error InvalidRequestEntity();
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

    /// @notice Queue a bond top-up or reward-pool contribution and lock its principal in Escrow.
    /// @param kind Top-up or reward-pool funding.
    /// @param entity Sequencer ID for a top-up, or zero for reward-pool funding.
    /// @param refund Address entitled to a refund if rejected.
    /// @return sequence Assigned Hub sequence.
    function deposit(RequestKind kind, uint64 entity, address refund) external payable returns (uint64 sequence) {
        require(kind == RequestKind.TopUp || kind == RequestKind.FundRewards, InvalidDepositKind());
        require((kind == RequestKind.TopUp) == (entity != 0), InvalidDepositEntity());
        require(refund != address(0), ZeroRefundAddress());
        require(msg.value > 0, ZeroDepositAmount());
        require(msg.value % 1 gwei == 0, FractionalGweiDeposit());
        uint64 amount = SafeCast.toUint64(msg.value / 1 gwei);
        sequence = enqueue(prepare(kind, entity, msg.sender, refund, amount));
        // Forward only the caller's payment to the fixed Escrow.
        // forge-lint: disable-next-line(arbitrary-send-eth)
        ESCROW.lockDeposit{value: msg.value}(sequence, msg.sender, refund, amount);
    }

    /// @notice Queue a principal withdrawal, bid claim, reward claim or sequencer exit as the caller.
    /// @param kind Withdrawal, bid claim, reward claim or exit.
    /// @param entity Nonzero entity ID, or zero for a bid claim.
    /// @param recipient Nonzero payout address for claims or withdrawals, or zero for exit.
    /// @param amount Positive requested amount in Gwei, or zero for an exit.
    /// @return Assigned Hub sequence.
    function request(RequestKind kind, uint64 entity, address recipient, uint64 amount) external returns (uint64) {
        require(kind >= RequestKind.WithdrawPrincipal && kind <= RequestKind.Exit, InvalidRequestKind());
        require((kind == RequestKind.ClaimBid) == (entity == 0), InvalidRequestEntity());
        if (kind == RequestKind.Exit) {
            require(recipient == address(0), NonzeroExitRecipient());
            require(amount == 0, NonzeroExitAmount());
        } else {
            require(recipient != address(0), ZeroRequestRecipient());
            require(amount > 0, ZeroRequestAmount());
        }
        return enqueue(prepare(kind, entity, msg.sender, recipient, amount));
    }

    /// @dev Allocate a sequence and bind a pending request to the network, schema and current consensus height.
    function prepare(RequestKind kind, uint64 entity, address applicant, address recipient, uint64 amount)
        private
        returns (Request memory r)
    {
        require(allocated - exported < QUEUE_CAPACITY, RequestQueueFull());
        // The sequence is recorded in the queued request and returned to the submitter.
        // forge-lint: disable-next-line(missing-events-arithmetic)
        r.sequence = ++allocated;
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

    /// @dev Store the release-specific encoding under the assigned sequence.
    function enqueue(Request memory r) private returns (uint64) {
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
    ///   2. Bond and bidding [minBondGwei, maxBidGwei, slashGwei, 0, 0].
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
        sequence = enqueue(r);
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

    /// @notice Request a new payout address for the sequencer.
    /// @param entity Sequencer identifier.
    /// @param payout Proposed nonzero payout address.
    /// @return Assigned Hub sequence.
    function configurePayout(uint64 entity, address payout) external returns (uint64) {
        require(payout != address(0), ZeroPayoutAddress());
        return enqueue(prepare(RequestKind.ConfigurePayout, entity, msg.sender, payout, 0));
    }

    /// @notice Queue a sequencer ownership nomination for consensus processing.
    /// @param entity Sequencer identifier.
    /// @param nominee Proposed successor, or zero to request cancellation of the current nomination.
    /// @return Assigned Hub sequence.
    function nominateOwner(uint64 entity, address nominee) external returns (uint64) {
        return enqueue(prepare(RequestKind.NominateOwner, entity, msg.sender, nominee, 0));
    }

    /// @notice Queue acceptance of a sequencer ownership nomination.
    /// @param entity Sequencer identifier.
    /// @param nomination Sequence of the nomination being accepted.
    /// @return sequence Assigned Hub sequence.
    function acceptOwner(uint64 entity, uint64 nomination) external returns (uint64 sequence) {
        Request memory r = prepare(RequestKind.AcceptOwner, entity, msg.sender, address(0), 0);
        r.values[0] = nomination;
        return enqueue(r);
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

// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {L2_DEPOSIT_ESCROW} from "../system/SystemAddresses.sol";

import {SystemAccess} from "../system/SystemAccess.sol";
import {Request, RequestKind} from "./Request.sol";

import {BusinessOwner} from "../../shared/access/BusinessOwner.sol";

interface IKeyRevealFeeEscrow {
    function lockKeyRevealFee(uint64 sequence, address payer, uint256 tip) external payable;
}

/// @notice Queues execution-layer requests for ordered processing by consensus.
/// @dev A returned sequence confirms admission to the queue. Consensus decides the outcome after export.
///      Every enqueue reverts while QUEUE_CAPACITY requests are pending.
contract L2RequestHub is SystemAccess, BusinessOwner {
    bytes32 internal constant KEY_REVEAL_REQUEST_SCHEMA = "METIS_REQUEST_KEY_REVEAL";

    /// @notice Changes the unused creation authorization of an applicant.
    event SequencerCreationAuthorizationChanged(address indexed applicant, bool authorized);

    /// @notice Bind the Hub owner and network and record the runtime release and queue layout.
    /// @param admin Initial Hub owner.
    /// @param network Network instance written into requests.
    constructor(address admin, bytes32 network) BusinessOwner(admin) {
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

    /// @notice Authorize an applicant to enqueue one funded creation request.
    /// @param applicant Intended caller of the creation entry point.
    function authorizeSequencerCreation(address applicant) external onlyOwner {
        require(applicant != address(0));
        creationAuthorized[applicant] = true;
        emit SequencerCreationAuthorizationChanged(applicant, true);
    }

    /// @notice Withdraw an applicant's unused authorization.
    /// @param applicant Intended caller of the creation entry point.
    function revokeSequencerCreation(address applicant) external onlyOwner {
        require(applicant != address(0));
        delete creationAuthorized[applicant];
        emit SequencerCreationAuthorizationChanged(applicant, false);
    }

    /// @notice Only the fixed deposit escrow may enqueue a funded top-up or reward-pool request.
    /// @param kind Top-up or reward-pool funding.
    /// @param entity Sequencer ID for a top-up, or zero for reward-pool funding.
    /// @param payer Original depositor recorded by the trusted escrow.
    /// @param refund Address entitled to a refund if rejected.
    /// @param amount Whole Gwei held in escrow.
    /// @return Assigned Hub sequence.
    function enqueueDeposit(RequestKind kind, uint64 entity, address payer, address refund, uint64 amount)
        external
        returns (uint64)
    {
        require(msg.sender == L2_DEPOSIT_ESCROW);
        require((kind == RequestKind.TopUp && entity != 0) || (kind == RequestKind.FundRewards && entity == 0));
        return enqueue(prepare(kind, entity, payer, refund, amount));
    }

    /// @notice Queue a principal withdrawal, bid claim, reward claim or sequencer exit as the caller.
    /// @param kind Withdrawal, bid claim, reward claim or exit.
    /// @param entity Nonzero entity ID, or zero for a bid claim.
    /// @param recipient Nonzero payout address for claims or withdrawals, or zero for exit.
    /// @param amount Positive requested amount in Gwei, or zero for an exit.
    /// @return Assigned Hub sequence.
    function request(RequestKind kind, uint64 entity, address recipient, uint64 amount) external returns (uint64) {
        require(kind >= RequestKind.WithdrawPrincipal && kind <= RequestKind.Exit);
        require((kind == RequestKind.ClaimBid) == (entity == 0));
        if (kind == RequestKind.Exit) require(recipient == address(0) && amount == 0);
        else require(recipient != address(0) && amount > 0);
        return enqueue(prepare(kind, entity, msg.sender, recipient, amount));
    }

    /// @dev Allocate a sequence and bind a pending request to the network, schema and current consensus height.
    function prepare(RequestKind kind, uint64 entity, address applicant, address recipient, uint64 amount)
        private
        returns (Request memory r)
    {
        require(allocated - exported < QUEUE_CAPACITY);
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
    /// @param family Parameter group identifier.
    /// @param values Proposed values interpreted according to the group.
    /// @return sequence Assigned Hub sequence.
    function setParameters(uint64 family, uint64[5] calldata values) external onlyOwner returns (uint64 sequence) {
        Request memory r = prepare(RequestKind.SetParameters, family, msg.sender, address(0), 0);
        r.values = values;
        return enqueue(r);
    }

    /// @notice As Hub owner, propose a validator key and reward beneficiary.
    /// @param beneficiary Nonzero validator reward recipient.
    /// @param keyID Network-scoped native consensus KeyID.
    /// @param tip Additional Wei escrowed for the block that includes the reveal.
    /// @return sequence Assigned Hub sequence.
    function appointValidator(address beneficiary, bytes32 keyID, uint256 tip)
        external
        payable
        onlyOwner
        returns (uint64 sequence)
    {
        require(beneficiary != address(0));
        require(keyID != bytes32(0));
        Request memory r = prepare(RequestKind.AppointValidator, 0, msg.sender, beneficiary, 0);
        r.keyID = keyID;
        sequence = enqueue(r);
        IKeyRevealFeeEscrow(L2_DEPOSIT_ESCROW).lockKeyRevealFee{value: msg.value}(sequence, msg.sender, tip);
    }

    /// @notice Only the fixed deposit escrow may enqueue a sequencer creation backed by the initial bond.
    /// @param payer Original depositor recorded by escrow.
    /// @param refund Address entitled to a refund if rejected.
    /// @param amount Initial bond in Gwei.
    /// @param beneficiary Nonzero sequencer reward recipient.
    /// @param keyID Network-scoped native consensus KeyID.
    /// @return sequence Assigned Hub sequence.
    function enqueueCreation(address payer, address refund, uint64 amount, address beneficiary, bytes32 keyID)
        external
        returns (uint64 sequence)
    {
        require(msg.sender == L2_DEPOSIT_ESCROW && creationAuthorized[payer]);
        require(refund != address(0) && amount > 0 && beneficiary != address(0) && keyID != bytes32(0));
        delete creationAuthorized[payer];
        emit SequencerCreationAuthorizationChanged(payer, false);
        Request memory r = prepare(RequestKind.CreateSequencer, 0, payer, refund, amount);
        r.beneficiary = beneficiary;
        r.keyID = keyID;
        return enqueue(r);
    }

    /// @notice Request an operator key change for the sequencer, binding the caller and commitment.
    /// @param entity Sequencer identifier.
    /// @param keyID Network-scoped native consensus KeyID.
    /// @param tip Additional Wei escrowed for the block that includes the reveal.
    /// @return sequence Assigned Hub sequence.
    function setSequencerKey(uint64 entity, bytes32 keyID, uint256 tip) external payable returns (uint64 sequence) {
        require(keyID != bytes32(0));
        Request memory r = prepare(RequestKind.SetSequencerKey, entity, msg.sender, address(0), 0);
        r.keyID = keyID;
        sequence = enqueue(r);
        // Forward only the caller's payment to the fixed Escrow.
        // forge-lint: disable-next-line(arbitrary-send-eth)
        IKeyRevealFeeEscrow(L2_DEPOSIT_ESCROW).lockKeyRevealFee{value: msg.value}(sequence, msg.sender, tip);
    }

    /// @notice Request cancellation of an earlier key request. Consensus checks the caller against the pending request.
    /// @param targetSequence Sequence of the key request to cancel.
    /// @return sequence Assigned Hub sequence of the cancellation.
    function cancelKeyRequest(uint64 targetSequence) external returns (uint64 sequence) {
        require(requestSchema() == KEY_REVEAL_REQUEST_SCHEMA && targetSequence > 0 && targetSequence <= allocated);
        Request memory r = prepare(RequestKind.CancelKeyRequest, 0, msg.sender, address(0), 0);
        r.values[0] = targetSequence;
        r.values[1] = msg.sender == owner() ? 1 : 0;
        return enqueue(r);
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
        require(payout != address(0));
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

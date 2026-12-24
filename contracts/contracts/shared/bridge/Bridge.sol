// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {AcceptedRecord} from "../../l1/SettlementRange.sol";

enum Direction {
    EthereumToMetis,
    MetisToEthereum
}
enum MessageType {
    Invalid,
    AssetTransfer,
    GenericCall
}
enum AssetKind {
    Unknown,
    ETH,
    METIS,
    Standard,
    Legacy
}
enum Payout {
    Delivery,
    Refund
}
enum ResultCode {
    None,
    Succeeded,
    CancelledByRecipient,
    CancelledByRetirement,
    Disabled
}
enum DebitStatus {
    None,
    Recorded,
    Refunded
}
enum SendStatus {
    Disabled,
    Enabled,
    Closed,
    Paused
}
enum ReceiveStatus {
    Unprepared,
    Prepared,
    Retired
}
enum BootstrapStage {
    Unverified,
    Verified,
    SendEnabledOnce
}

struct SourceDomain {
    uint256 sourceChainId;
    bytes32 sourceNetworkInstanceId;
    uint256 targetChainId;
    bytes32 targetNetworkInstanceId;
    bytes32 outboxInstanceId;
    uint32 bridgeVersion;
    Direction direction;
}

struct Envelope {
    address sourceSender;
    MessageType messageType;
    bytes payload;
}

struct AssetTransfer {
    bytes32 mappingCommitment;
    uint256 amount;
    address recipient;
    address refundRecipient;
}

struct GenericCall {
    address target;
    bytes data;
    uint64 targetGas;
}

struct MessageRange {
    uint64 rootCount;
    bytes rootProof;
    uint64 startNonce;
    Envelope[] messages;
    bytes32[] auxiliaryHashes;
}

struct MessageResult {
    ResultCode code;
    uint64 cutoff;
}

struct SendRoute {
    SendStatus status;
    uint64 cutoff;
}

struct ReceiveRoute {
    ReceiveStatus status;
    uint64 cutoff;
}

struct Bootstrap {
    uint64 l1BlockNumber;
    BootstrapStage stage;
}

struct StateOpening {
    bytes[] account;
    bytes[] value;
}

struct StateOpenings {
    bytes[] account;
    bytes[][] values;
}

struct Registration {
    address l1Token;
    address l2Asset;
    uint32 generation;
    uint8 directions;
    uint8 decimals;
    bytes32 l1CodeHash;
    bytes32 l2CodeHash;
}

struct FundingAcceptance {
    bytes32 liabilityRoot;
    bytes32 backingBlockHash;
    bytes32 settlementEvidence;
    uint256 totalLiability;
    uint256 attributableBacking;
}

struct LegacyPair {
    address l1Token;
    address l2Asset;
}

struct LegacyRegistration {
    Registration registration;
    FundingAcceptance funding;
    bytes32[] proof;
}

struct OpeningBacking {
    address token;
    uint256 amount;
}

struct AssetDomain {
    bytes32 l1Network;
    bytes32 l2Network;
    address l1Registry;
    address l1Hub;
    address l1Dispatcher;
    address l1Escrow;
    address l2Registry;
    address l2Outbox;
    address l2Dispatcher;
    address l2NativeReserve;
    address nativeTransfer;
}

interface IRegistry {
    error InvalidMapping();
    event AssetRegistered(bytes32 indexed commitment, AssetKind indexed kind, Registration registration);
    function register(Registration[] calldata entries) external;
    function route(bytes32 commitment)
        external
        view
        returns (address l1Token, address l2Asset, AssetKind kind, uint8 decimals, uint32 generation, uint8 directions);
}

interface ILegacyRegistryInitializer {
    function initialize(address admin, LegacyPair[] calldata tokens) external;
}

interface ILegacyAdmission {
    function legacyUnderlying(address l2Asset) external view returns (address);
    function hasLegacyToken(address l1Token) external view returns (bool);
    function registerLegacy(LegacyRegistration[] calldata entries) external;
    function legacyL2CodeHash(bytes32 commitment) external view returns (bytes32);
}

interface IPrincipalAuthority {
    error InvalidPrincipal();
    function consumePrincipal(bytes32 actionHash) external;
}

interface IEscrow {
    function lockETH(bytes32 id, bytes32 commitment, address payer, uint256 amount) external payable;
    function lockERC20(bytes32 id, bytes32 commitment, address payer, uint256 amount) external;
    function payETH(bytes32 id, Payout purpose, AssetTransfer calldata asset) external;
    function payERC20(bytes32 id, Payout purpose, AssetTransfer calldata asset) external;
}

interface ILegacyBacking {
    function initializeLegacyBacking(OpeningBacking[] calldata backing) external;
}

interface IReserve {
    function lockNative(bytes32 id, bytes32 commitment, address payer, uint256 amount) external payable;
    function payNative(bytes32 id, Payout purpose, AssetTransfer calldata asset) external;
}

interface IRepresentation {
    function burnBridgeAsset(bytes32 id, bytes32 commitment, address payer, uint256 amount) external;
    function mintBridgeAsset(bytes32 id, Payout purpose, AssetTransfer calldata asset) external;
}

interface IOutbox is IPrincipalAuthority {
    error InvalidSend();
    error InvalidRoute();
    error InvalidRefund();
    event MessageAppended(
        bytes32 indexed messageId,
        uint64 indexed nonce,
        address indexed sourceSender,
        MessageType messageType,
        bytes payload,
        uint64 feeVersion,
        uint256 feeAmount
    );
    event EpochSealed(uint64 indexed epoch, bytes32 root);
    event SendingPaused(bool paused);
    event SendRouteChanged(bytes32 indexed commitment, SendStatus status, uint64 cutoff);
    event GenericEnabled(bytes32 indexed domain);
    event GenericLimitsChanged(uint64 maxTargetGas, uint64 maxDataBytes);
    function sendGeneric(
        address target,
        bytes calldata data,
        uint64 targetGas,
        bytes32 expectedSourceDomain,
        uint64 expectedFeeVersion
    ) external payable returns (bytes32 id);
    function sendAsset(AssetTransfer calldata asset, bytes32 expectedSourceDomain, uint64 expectedFeeVersion)
        external
        payable
        returns (bytes32 id);
    function quoteGeneric(uint64 targetGas, uint256 dataLength)
        external
        view
        returns (bytes32 domain, uint64 feeVersion, uint256 fee, bool enabled, bool paused);
    function quoteAsset(AssetTransfer calldata asset)
        external
        view
        returns (
            bytes32 domain,
            uint64 feeVersion,
            uint256 fee,
            uint256 requiredValue,
            address approvalToken,
            address spender,
            SendStatus status,
            bool paused
        );
    function checkpoint() external view returns (bytes32 root, uint64 globalCount, uint64 capacity);
    function sealedRoot(uint64 epoch) external view returns (bytes32 root);
    function sendRoute(bytes32 domain, bytes32 commitment) external view returns (SendStatus status, uint64 cutoff);
    function genericEnabled(bytes32 domain) external view returns (bool);
    function debit(bytes32 id) external view returns (DebitStatus);
    function setGenericLimits(uint64 maxTargetGas, uint64 maxDataBytes) external;
    function pauseSending(bool paused) external;
    function setAssetSendingPaused(bytes32 commitment, bool paused) external;
    function closeAssetSending(bytes32 commitment, bytes32 successor) external;
}

interface IL1Outbox is IOutbox {
    event FeesChanged(uint64 indexed version, uint256 baseFee, uint256 bytePrice, uint256 gasPrice, uint256 assetFee);
    function setFees(uint256 baseFee, uint256 bytePrice, uint256 gasPrice, uint256 assetFee) external;
    function enableGenericSending(uint64 height, bytes32 acceptedID, StateOpening calldata opening) external;
    function enableAssetSending(bytes32 commitment, uint64 height, bytes32 acceptedID, StateOpening calldata opening)
        external;
    function consumeRefund(
        uint64 nonce,
        address sender,
        AssetTransfer calldata asset,
        uint64 height,
        bytes32 acceptedID,
        StateOpening calldata opening
    ) external returns (bytes32 id);
}

interface IL2Outbox is IOutbox {
    event FeesChanged(uint64 indexed version, uint256 fixedFee);
    event BootstrapVerified(bytes32 indexed originID, bytes32 indexed acceptedID, uint64 blockNumber);
    function setFees(uint256 fixedFee) external;
    function bootstrap() external view returns (uint64 l1BlockNumber, BootstrapStage stage);
    function proveBootstrap(
        bytes32 originID,
        bytes32 acceptedID,
        AcceptedRecord calldata record,
        StateOpenings calldata proof
    ) external;
    function executionCheckpoint() external view returns (bytes32 domain, bytes32 root, uint64 count);
    function enableGenericSending(bytes32 originID, StateOpening calldata opening) external;
    function enableAssetSending(bytes32 commitment, bytes32 originID, StateOpening calldata opening) external;
    function consumeRefund(
        uint64 nonce,
        address sender,
        AssetTransfer calldata asset,
        bytes32 originID,
        StateOpening calldata opening
    ) external returns (bytes32 id);
}

interface IDispatcher is IPrincipalAuthority {
    error InvalidDelivery();
    error InvalidCancellation();
    error InvalidRoute();
    event MessageExecuted(bytes32 indexed messageId);
    event AssetCancelled(bytes32 indexed messageId, ResultCode reason, uint64 cutoff);
    event PrincipalRefunded(bytes32 indexed messageId, address indexed refundRecipient, uint256 amount);
    event MessageDisabled(bytes32 indexed messageId, bool disabled);
    event DeliveryPaused(bool paused);
    event ReceiveRouteChanged(bytes32 indexed commitment, ReceiveStatus status, uint64 cutoff);
    event GenericPrepared(bytes32 indexed domain);
    function executeMessages(MessageRange[] calldata ranges, uint64 gasFloor, bool requireAll) external;
    function cancelAsset(MessageRange calldata one) external;
    function result(bytes32 id) external view returns (ResultCode code, uint64 cutoff);
    function receiveRoute(bytes32 domain, bytes32 commitment)
        external
        view
        returns (ReceiveStatus status, uint64 cutoff);
    function genericPrepared(bytes32 domain) external view returns (bool);
    function authenticatedRoots(uint64 count, bytes32 root) external view returns (bytes32 digest);
    function pauseDelivery(bool paused) external;
    function isExecutableTarget(address target) external view returns (bool);
    function setMessageDisabled(bytes32 id, bool disabled) external;
    function activeGenericCall() external view returns (bytes32 id, address caller, bytes32 commitment);
}

interface IL1Dispatcher is IDispatcher {
    event RootAuthenticated(uint64 indexed rootCount, bytes32 indexed root, bytes proof);
    function prepareGenericReceiving(uint64 height, bytes32 acceptedID) external;
    function prepareAssetReceiving(bytes32 commitment, uint64 height, bytes32 acceptedID) external;
    function retireAssetReceiving(bytes32 commitment, uint64 height, bytes32 acceptedID, StateOpening calldata opening)
        external;
    function refundAsset(
        uint64 nonce,
        address sender,
        AssetTransfer calldata asset,
        uint64 height,
        bytes32 acceptedID,
        StateOpening calldata opening
    ) external;
}

interface IL2Dispatcher is IDispatcher {
    event RootAuthenticated(uint64 indexed rootCount, bytes32 indexed root, bytes32 proofHash);
    function prepareGenericReceiving() external;
    function prepareAssetReceiving(bytes32 commitment, bytes32 withdrawal) external;
    function retireAssetReceiving(bytes32 commitment, bytes32 originID, StateOpening calldata opening) external;
    function refundAsset(
        uint64 nonce,
        address sender,
        AssetTransfer calldata asset,
        bytes32 originID,
        StateOpening calldata opening
    ) external;
}

interface IGenericCaller {
    error UnauthorizedCall();
    error CallFailed();
    function execute(address target, bytes calldata data, uint64 effective) external;
}

interface IGenericCallerFactory {
    function callerAddress(bytes32 domain, address sender) external view returns (address);
    function getOrCreate(bytes32 domain, address sender) external returns (address);
}

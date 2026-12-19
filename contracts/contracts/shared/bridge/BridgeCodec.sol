// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

/// @notice Canonical encoding, decoding and domain-separated commitments for bridge messages.
library BridgeCodec {
    /// @notice The source, message encoding, action or fee fields are invalid.
    error InvalidEnvelope();

    /// @dev Bridge direction committed to by the source domain.
    enum Direction {
        EthereumToMetis,
        MetisToEthereum
    }
    /// @dev Discriminator for the payload encoding.
    enum MessageType {
        Invalid,
        AssetTransfer,
        GenericCall
    }

    /// @dev Identifies a source Outbox instance, network pair, direction and bridge version.
    struct SourceDomain {
        uint256 sourceChainId;
        bytes32 sourceNetworkInstanceId;
        uint256 targetChainId;
        bytes32 targetNetworkInstanceId;
        bytes32 outboxInstanceId;
        uint32 bridgeVersion;
        Direction direction;
    }

    /// @dev Source fee version and amount, with byte and gas units for Ethereum-to-Metis pricing.
    struct SourceFee {
        uint64 feeVersion;
        uint256 amountWei;
        uint64 canonicalMessageBytes;
        uint64 serviceGasUnits;
    }

    /// @dev Canonical message, including its source position, sender, fee and encoded action.
    struct Envelope {
        bytes32 sourceDomain;
        uint64 sourceNonce;
        address sourceSender;
        MessageType messageType;
        SourceFee sourceFee;
        bytes payload;
    }

    /// @dev Asset message payload containing the mapping and exact principal terms.
    struct AssetTransfer {
        bytes32 assetId;
        uint32 mappingVersion;
        Direction direction;
        uint256 amount;
        address recipient;
        address refundRecipient;
    }

    /// @dev Zero-value call payload with fixed calldata and target gas limit.
    struct GenericCall {
        address target;
        bytes data;
        uint64 targetGasLimit;
    }

    bytes32 internal constant DOMAIN_SOURCE_DOMAIN = keccak256("METIS_SOURCE_DOMAIN_V1");
    bytes32 internal constant DOMAIN_MESSAGE_PAYLOAD = keccak256("METIS_MESSAGE_PAYLOAD_V1");
    bytes32 internal constant DOMAIN_MESSAGE_ID = keccak256("METIS_MESSAGE_ID_V1");
    bytes32 internal constant DOMAIN_IMT_LEAF = keccak256("METIS_IMT_LEAF_V1");
    bytes32 internal constant DOMAIN_SOURCE_KEY = keccak256("METIS_SOURCE_KEY_V1");

    /// @dev Hash the source descriptor under the source-domain tag.
    // Any unsupported descriptor invalidates the entire batch.
    // forge-lint: disable-next-item(require-revert-in-loop)
    function domain(SourceDomain memory descriptor) internal pure returns (bytes32) {
        require(descriptor.bridgeVersion == 1, InvalidEnvelope());
        return keccak256(abi.encode(DOMAIN_SOURCE_DOMAIN, descriptor));
    }

    /// @dev Bind source domain, position, message type, sender, fee and payload into a message ID.
    function messageID(Envelope memory envelope) internal pure returns (bytes32) {
        bytes32 payloadHash =
            keccak256(abi.encode(DOMAIN_MESSAGE_PAYLOAD, envelope.sourceSender, envelope.sourceFee, envelope.payload));
        return keccak256(
            abi.encode(
                DOMAIN_MESSAGE_ID, envelope.sourceDomain, envelope.sourceNonce, envelope.messageType, payloadHash
            )
        );
    }

    /// @dev Hash the canonical envelope bytes as an Outbox leaf.
    function leaf(bytes memory canonical) internal pure returns (bytes32) {
        return keccak256(abi.encode(DOMAIN_IMT_LEAF, canonical));
    }

    /// @dev Derive the target Caller identity from the source domain and sender.
    function sourceKey(bytes32 sourceDomain, address sender) internal pure returns (bytes32) {
        return keccak256(abi.encode(DOMAIN_SOURCE_KEY, sourceDomain, sender));
    }

    /// @dev Decode a canonical Generic envelope and validate its action and direction-specific fee fields.
    function decodeGeneric(bytes calldata raw, SourceDomain memory descriptor)
        internal
        pure
        returns (Envelope memory envelope, GenericCall memory action)
    {
        envelope = decodeEnvelope(raw, domain(descriptor));
        action = genericAction(envelope, descriptor.direction, raw.length);
    }

    /// @dev Decode the canonical Generic payload and check its target and fee units.
    // Any invalid envelope or fee invalidates the entire range.
    // forge-lint: disable-next-item(require-revert-in-loop)
    function genericAction(Envelope memory envelope, Direction direction, uint256 size)
        internal
        pure
        returns (GenericCall memory action)
    {
        require(envelope.messageType == MessageType.GenericCall, InvalidEnvelope());
        action = abi.decode(envelope.payload, (GenericCall));
        require(
            action.target != address(0) && keccak256(envelope.payload) == keccak256(abi.encode(action)),
            InvalidEnvelope()
        );
        validateFee(envelope.sourceFee, direction, size, action.targetGasLimit);
    }

    /// @dev Decode a canonical asset envelope using a complete source descriptor.
    function decodeAsset(bytes calldata raw, SourceDomain memory descriptor, uint64 serviceGasUnits)
        internal
        pure
        returns (Envelope memory envelope, AssetTransfer memory asset)
    {
        return decodeSourceAsset(raw, domain(descriptor), descriptor.direction, serviceGasUnits);
    }

    /// @dev Decode a canonical asset envelope for a known source domain and validate the route's fee units.
    function decodeSourceAsset(bytes calldata raw, bytes32 source, Direction direction, uint64 serviceGasUnits)
        internal
        pure
        returns (Envelope memory envelope, AssetTransfer memory asset)
    {
        envelope = decodeEnvelope(raw, source);
        asset = assetAction(envelope, direction);
        validateFee(envelope.sourceFee, direction, raw.length, serviceGasUnits);
    }

    /// @dev Decode the canonical asset payload and require its direction, nonzero principal and payees.
    // Any invalid envelope or fee invalidates the entire range.
    // forge-lint: disable-next-item(require-revert-in-loop)
    function assetAction(Envelope memory envelope, Direction direction)
        internal
        pure
        returns (AssetTransfer memory asset)
    {
        require(envelope.messageType == MessageType.AssetTransfer, InvalidEnvelope());
        asset = abi.decode(envelope.payload, (AssetTransfer));
        require(
            asset.assetId != 0 && asset.amount != 0 && asset.direction == direction && asset.recipient != address(0)
                && asset.refundRecipient != address(0) && keccak256(envelope.payload) == keccak256(abi.encode(asset)),
            InvalidEnvelope()
        );
    }

    /// @dev Decode an envelope and enforce canonical ABI encoding, a nonzero sender and the expected source domain.
    // Any invalid envelope or fee invalidates the entire range.
    // forge-lint: disable-next-item(require-revert-in-loop)
    function decodeEnvelope(bytes calldata raw, bytes32 source) internal pure returns (Envelope memory envelope) {
        envelope = abi.decode(raw, (Envelope));
        require(
            envelope.sourceDomain == source && envelope.sourceSender != address(0)
                && keccak256(raw) == keccak256(abi.encode(envelope)),
            InvalidEnvelope()
        );
    }

    /// @dev Require length and gas units for Ethereum-to-Metis fees and zero units for fixed Metis-to-Ethereum fees.
    // Any invalid envelope or fee invalidates the entire range.
    // forge-lint: disable-next-item(require-revert-in-loop)
    function validateFee(SourceFee memory fee, Direction direction, uint256 size, uint64 gasUnits) internal pure {
        if (direction == Direction.EthereumToMetis) {
            require(fee.canonicalMessageBytes == size && fee.serviceGasUnits == gasUnits, InvalidEnvelope());
        } else {
            require(fee.canonicalMessageBytes == 0 && fee.serviceGasUnits == 0, InvalidEnvelope());
        }
    }
}

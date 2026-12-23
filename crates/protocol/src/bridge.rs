//! Bridge ABI and domain-separated commitments for native replay.
use alloy_primitives::{Address, B256, keccak256};
use alloy_sol_types::{SolValue, sol};
use anyhow::{Result, ensure};

sol! {
    #[derive(serde::Deserialize)]
    struct SourceDomain {
        uint256 sourceChainId;
        bytes32 sourceNetworkInstanceId;
        uint256 targetChainId;
        bytes32 targetNetworkInstanceId;
        bytes32 outboxInstanceId;
        uint32 bridgeVersion;
        uint8 direction;
    }
    #[derive(serde::Deserialize)]
    struct RootIdentity {
        bytes32 sourceDomain;
        bytes32 outboxInstanceId;
        uint32 bridgeVersion;
        uint64 epochCapacity;
        uint64 epoch;
        uint64 epochStartNonce;
        uint64 epochCount;
        uint64 rootGlobalCount;
        bytes32 root;
    }
    struct SourceFee {
        uint64 feeVersion;
        uint256 amountWei;
        uint64 canonicalMessageBytes;
        uint64 serviceGasUnits;
    }
    struct Envelope {
        bytes32 sourceDomain;
        uint64 sourceNonce;
        address sourceSender;
        uint8 messageType;
        SourceFee sourceFee;
        bytes payload;
    }
    struct AssetTransfer {
        bytes32 assetId;
        uint32 mappingVersion;
        uint8 direction;
        uint256 amount;
        address recipient;
        address refundRecipient;
    }
    struct GenericCall {
        address target;
        bytes data;
        uint64 targetGasLimit;
    }
}

const BRIDGE_V1: crate::BridgeVersion = crate::BridgeVersion(1);
const TREE_DEPTH: u32 = 32;
const TILE_V1: crate::TileFormatVersion = crate::TileFormatVersion(1);

impl SourceDomain {
    pub fn hash(&self) -> Result<B256> {
        ensure!(
            crate::BridgeVersion(self.bridgeVersion) == BRIDGE_V1 && self.direction <= 1,
            "unsupported bridge source"
        );
        Ok(keccak256(
            (keccak256(b"METIS_SOURCE_DOMAIN_V1"), self.clone()).abi_encode_params(),
        ))
    }

    /// The approved outbox fixes the capacity for the life of the tree.
    pub fn tree_id(&self, capacity: u64) -> Result<B256> {
        ensure!(
            (1..=1u64 << TREE_DEPTH).contains(&capacity),
            "invalid tree capacity"
        );
        Ok(keccak256(
            (
                keccak256(b"METIS_TREE_ID_V1"),
                self.hash()?,
                self.outboxInstanceId,
                self.bridgeVersion,
                capacity,
                TREE_DEPTH,
            )
                .abi_encode_params(),
        ))
    }
}

impl RootIdentity {
    pub fn verify_source(&self, source: &SourceDomain, capacity: u64) -> Result<B256> {
        ensure!(
            self.sourceDomain == source.hash()?
                && self.outboxInstanceId == source.outboxInstanceId
                && self.bridgeVersion == source.bridgeVersion
                && self.epochCapacity == capacity,
            "root identity differs from approved source"
        );
        self.id()
    }
    pub fn id(&self) -> Result<B256> {
        ensure!(
            crate::BridgeVersion(self.bridgeVersion) == BRIDGE_V1
                && (1..=1u64 << TREE_DEPTH).contains(&self.epochCapacity)
                && (1..=self.epochCapacity).contains(&self.epochCount)
                && self.epoch.checked_mul(self.epochCapacity) == Some(self.epochStartNonce)
                && self.epochStartNonce.checked_add(self.epochCount) == Some(self.rootGlobalCount),
            "invalid root identity"
        );
        Ok(keccak256(
            (keccak256(b"METIS_ROOT_IDENTITY_V1"), self.clone()).abi_encode_params(),
        ))
    }
}

/// Verify the static object against an authenticated root and evidence.
/// Tile encoding is independent of the on-chain root and source tree.
pub fn root_ref_id(raw: &[u8], root: B256, evidence: B256) -> Result<B256> {
    ensure!(raw.len() == 96, "invalid root reference width");
    let (id, version, proof) = <(B256, u32, B256)>::abi_decode_validate(raw)?;
    ensure!(
        id == root && proof == evidence && crate::TileFormatVersion(version) == TILE_V1,
        "unapproved root reference"
    );
    Ok(keccak256(
        (keccak256(b"METIS_ROOT_REF_V1"), keccak256(raw)).abi_encode_params(),
    ))
}

pub struct Commitments {
    pub message_id: B256,
    pub leaf: B256,
    pub source_key: B256,
}

fn decode_envelope(source: &SourceDomain, raw: &[u8], kind: u8) -> Result<Envelope> {
    let domain = source.hash()?;
    let e = Envelope::abi_decode_validate(raw)?;
    ensure!(
        e.abi_encode() == raw
            && e.sourceDomain == domain
            && e.sourceSender != Address::ZERO
            && e.messageType == kind,
        "invalid bridge envelope"
    );
    Ok(e)
}

pub fn decode_generic(
    source: &SourceDomain,
    raw: &[u8],
) -> Result<(Envelope, GenericCall, Commitments)> {
    let e = decode_envelope(source, raw, 2)?;
    let action = GenericCall::abi_decode_validate(&e.payload)?;
    ensure!(
        action.abi_encode() == e.payload && action.target != Address::ZERO,
        "invalid generic payload"
    );
    ensure!(
        source.direction != 0 || e.sourceFee.serviceGasUnits == action.targetGasLimit,
        "invalid generic fee units"
    );
    let ids = commitments(&e, raw, source.direction)?;
    Ok((e, action, ids))
}

pub fn decode_asset(
    source: &SourceDomain,
    raw: &[u8],
) -> Result<(Envelope, AssetTransfer, Commitments)> {
    let e = decode_envelope(source, raw, 1)?;
    let asset = AssetTransfer::abi_decode_validate(&e.payload)?;
    ensure!(
        asset.abi_encode() == e.payload
            && asset.direction == source.direction
            && asset.assetId != B256::ZERO
            && !asset.amount.is_zero()
            && asset.recipient != Address::ZERO
            && asset.refundRecipient != Address::ZERO,
        "invalid asset payload"
    );
    let ids = commitments(&e, raw, source.direction)?;
    Ok((e, asset, ids))
}

fn commitments(e: &Envelope, raw: &[u8], direction: u8) -> Result<Commitments> {
    let domain = e.sourceDomain;
    ensure!(
        match direction {
            0 => e.sourceFee.canonicalMessageBytes == u64::try_from(raw.len())?,
            1 => e.sourceFee.canonicalMessageBytes == 0 && e.sourceFee.serviceGasUnits == 0,
            _ => anyhow::bail!("invalid bridge direction"),
        },
        "invalid bridge fee basis"
    );
    let payload = keccak256(
        (
            keccak256(b"METIS_MESSAGE_PAYLOAD_V1"),
            e.sourceSender,
            e.sourceFee.clone(),
            &e.payload,
        )
            .abi_encode_params(),
    );
    // The validated uint8 enum and this unsigned ABI word have identical encodings.
    let message_id = keccak256(
        (
            keccak256(b"METIS_MESSAGE_ID_V1"),
            domain,
            e.sourceNonce,
            u64::from(e.messageType),
            payload,
        )
            .abi_encode_params(),
    );
    let leaf = keccak256((keccak256(b"METIS_IMT_LEAF_V1"), raw).abi_encode_params());
    let source_key =
        keccak256((keccak256(b"METIS_SOURCE_KEY_V1"), domain, e.sourceSender).abi_encode_params());
    Ok(Commitments {
        message_id,
        leaf,
        source_key,
    })
}

/// Independent EIP-7685 family emitted by the bridge-enabled system contract.
pub const OUTBOX_REQUEST_TYPE: u8 = 0x71;

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub struct Checkpoint {
    pub identity: B256,
    pub root: B256,
    pub count: u64,
}

pub fn checkpoint(domain: B256, raw: &[u8]) -> Result<Option<Checkpoint>> {
    ensure!(raw.len() == 96, "invalid checkpoint width");
    if raw == [0u8; 96] {
        return Ok(None);
    }
    ensure!(
        domain != B256::ZERO && raw[..32] == domain[..] && raw[64..88] == [0u8; 24],
        "invalid checkpoint identity or count"
    );
    Ok(Some(Checkpoint {
        identity: domain,
        root: B256::from_slice(&raw[32..64]),
        count: u64::from_be_bytes(raw[88..].try_into()?),
    }))
}

/// Verify the contiguous leaves inside an authenticated depth-32 epoch.
pub fn verify_range(
    root: B256,
    count: u64,
    mut start: u64,
    mut leaves: Vec<B256>,
    aux: &[B256],
) -> Result<()> {
    ensure!(
        count <= 1u64 << TREE_DEPTH
            && start < count
            && !leaves.is_empty()
            && leaves.len() as u64 <= count - start
            && aux.len() <= 2 * TREE_DEPTH as usize,
        "invalid range extent"
    );
    let mut nodes = aux.iter();
    for _ in 0..TREE_DEPTH {
        let mut write = 0;
        let mut read = 0;
        if start & 1 != 0 {
            let left = nodes
                .next()
                .ok_or_else(|| anyhow::anyhow!("missing left sibling"))?;
            leaves[0] = keccak256([left.0, leaves[0].0].concat());
            read = 1;
            write = 1;
        }
        while read < leaves.len() {
            let right = if read + 1 < leaves.len() {
                leaves[read + 1]
            } else {
                *nodes
                    .next()
                    .ok_or_else(|| anyhow::anyhow!("missing right sibling"))?
            };
            leaves[write] = keccak256([leaves[read].0, right.0].concat());
            read += 2;
            write += 1;
        }
        leaves.truncate(write);
        start >>= 1;
    }
    ensure!(
        nodes.next().is_none() && leaves.as_slice() == [root],
        "range root or auxiliary length mismatch"
    );
    Ok(())
}

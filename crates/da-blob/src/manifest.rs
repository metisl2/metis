//! Manifest identity, ordered blob evaluations and batch-local canonical replay.
use super::{BLOB_BYTES, CAPACITY, Position, decode_segment};
use alloy_primitives::{B256, Keccak256, keccak256};
use alloy_sol_types::{SolValue, sol};
use anyhow::{Result, anyhow, ensure};
use metis_protocol::{
    BlockIDDomain, Hash, HeaderRoot, derive_block_id,
    normal::{ReplayInputs, ReplayRecord},
    signature_batch::{append_auth_height, initial_auth_list_commitment},
};
use ssz::{Decode, Encode};
use tree_hash::TreeHash;

const DEVELOPMENT_CODEC_VERSION: u32 = 1;
const STREAM_EXTENT_BYTES: usize = 4;
/// Maximum encoded or expanded batch size in bytes.
pub const MAX_BATCH_BYTES: usize = 16 << 20;
const MAX_SEGMENT_BYTES: usize = 4 << 20;

sol! {
    #[derive(Debug, serde::Deserialize)]
    struct BatchManifest {
        /// Identity of the Metis network whose records are carried.
        bytes32 networkInstanceId;
        /// Codec version for decoding the batch stream.
        uint32 daCodecVersion;
        /// Commitment to the ordered historical signature obligations.
        bytes32 authListCommitment;
        /// First consensus height in the batch, inclusive.
        uint64 startHeight;
        /// Last consensus height in the batch, inclusive.
        uint64 endHeight;
        /// Consensus BlockID at the height immediately before the batch.
        bytes32 parentBlockId;
        /// Consensus BlockID at the last height in the batch.
        bytes32 lastBlockId;
        /// Rolling commitment to the ordered canonical unsigned replay inputs.
        bytes32 replayCommitment;
        /// Length of the encoded batch stream in bytes before Blob padding.
        uint64 encodedLength;
        /// Position-bound Merkle root of the ordered Blob versioned hashes.
        bytes32 blobHashesRoot;
    }
}

pub fn blob_hash_root(hashes: &[B256]) -> B256 {
    let leaf = keccak256(b"METIS_BLOB_LEAF_V1");
    let pad = keccak256(b"METIS_BLOB_PAD_V1");
    let node = keccak256(b"METIS_BLOB_NODE_V1");
    let width = hashes.len().next_power_of_two();
    let mut tree: Vec<_> = (0..width)
        .map(|i| match hashes.get(i) {
            Some(hash) => keccak256((leaf, i as u32, *hash).abi_encode_params()),
            None => keccak256((pad, i as u32).abi_encode_params()),
        })
        .collect();
    let mut size = width;
    while size > 1 {
        size /= 2;
        for i in 0..size {
            tree[i] = keccak256((node, tree[2 * i], tree[2 * i + 1]).abi_encode_params());
        }
    }
    keccak256(
        (
            keccak256(b"METIS_BLOB_ROOT_V1"),
            hashes.len() as u32,
            tree[0],
        )
            .abi_encode_params(),
    )
}

impl BatchManifest {
    pub fn verify_blob_hashes(&self, hashes: &[B256]) -> Result<()> {
        let length = usize::try_from(self.encodedLength)?;
        ensure!(
            (1..=MAX_BATCH_BYTES).contains(&length)
                && hashes.len() == length.div_ceil(CAPACITY)
                && hashes.iter().all(|hash| hash[0] == 1)
                && blob_hash_root(hashes) == self.blobHashesRoot,
            "ordered Blob hashes differ from Manifest"
        );
        Ok(())
    }

    pub fn id(&self) -> B256 {
        keccak256((keccak256(b"METIS_BATCH_V1"), self.clone()).abi_encode_params())
    }

    /// Bind the unsigned inputs and commitment to the expected Manifest. Verify
    /// the returned (z,y) against the Ethereum KZG commitments before use.
    pub fn bind_replay(
        &self,
        expected_id: B256,
        settlement_instance: B256,
        block_domain: BlockIDDomain,
        carriers: (&[B256], &[[u8; BLOB_BYTES]]),
        max_raw_bytes: usize,
        mut visit: impl FnMut(ReplayInputs) -> Result<()>,
    ) -> Result<Vec<(B256, B256)>> {
        ensure!(
            self.id() == expected_id && self.daCodecVersion == DEVELOPMENT_CODEC_VERSION,
            "unexpected batch or codec"
        );
        let (hashes, blobs) = carriers;
        self.verify_blob_hashes(hashes)?;
        ensure!(blobs.len() == hashes.len(), "invalid carrier length");
        let mut replay = ReplayAccumulator::new(self, block_domain)?;
        let length = usize::try_from(self.encodedLength)?;
        let mut stream = Vec::with_capacity(length);
        let mut openings = Vec::with_capacity(blobs.len());
        for (idx, (blob, hash)) in blobs.iter().zip(hashes).enumerate() {
            let pos = Position {
                network: self.networkInstanceId.0,
                settlement: settlement_instance.0,
                batch: expected_id.0,
                index: idx.try_into()?,
            };
            let bound = pos.bind(blob, hash.0, (length - stream.len()).min(CAPACITY))?;
            openings.push((bound.point.into(), bound.claim.into()));
            stream.extend(bound.payload);
        }
        visit_proven_stream(&stream, max_raw_bytes, |inputs| {
            replay.push_replay(&inputs)?;
            visit(inputs)
        })?;
        replay.finish()?;
        Ok(openings)
    }
}

/// Visit canonical unsigned inputs. The caller must authenticate the carrier
/// and use isolated state until the entire stream and its evidence pass.
pub fn visit_proven_stream(
    stream: &[u8],
    max_expanded_bytes: usize,
    mut visit: impl FnMut(ReplayInputs) -> Result<()>,
) -> Result<()> {
    ensure!(
        (STREAM_EXTENT_BYTES + 1..=MAX_BATCH_BYTES).contains(&stream.len()),
        "invalid Proven Replay stream extent"
    );
    let size = u32::from_le_bytes(stream[..STREAM_EXTENT_BYTES].try_into()?) as usize;
    ensure!(
        size == stream.len() - STREAM_EXTENT_BYTES,
        "invalid Proven Replay stream extent"
    );
    let budget = max_expanded_bytes
        .min(MAX_BATCH_BYTES)
        .checked_sub(STREAM_EXTENT_BYTES)
        .ok_or_else(|| anyhow!("batch raw byte budget exceeded"))?;
    visit_replay_segments(&stream[STREAM_EXTENT_BYTES..], budget, &mut visit)
}

fn visit_replay_segments(
    mut segments: &[u8],
    mut budget: usize,
    mut visit: impl FnMut(ReplayInputs) -> Result<()>,
) -> Result<()> {
    while !segments.is_empty() {
        let header = segments
            .get(..22)
            .ok_or_else(|| anyhow!("short segment header"))?;
        let encoded = usize::try_from(u64::from_le_bytes(header[14..22].try_into()?))?;
        let size = encoded
            .checked_add(header.len())
            .ok_or_else(|| anyhow!("segment size overflow"))?;
        let (segment, tail) = segments
            .split_at_checked(size)
            .ok_or_else(|| anyhow!("short segment"))?;
        let declared = usize::try_from(u64::from_le_bytes(header[6..14].try_into()?))?;
        ensure!(declared <= budget, "batch raw byte budget exceeded");
        let raw = decode_segment(segment, MAX_SEGMENT_BYTES)?;
        budget -= raw.len();
        let mut records = raw.as_slice();
        // decode_segment has already checked every record extent and the segment count.
        while !records.is_empty() {
            let len = u32::from_le_bytes(records[..4].try_into()?);
            let (bytes, rest) = records[4..].split_at(len as usize);
            let inputs = ReplayInputs::from_ssz_bytes(bytes)
                .map_err(|e| anyhow!("invalid replay inputs: {e:?}"))?;
            ensure!(inputs.as_ssz_bytes() == bytes, "noncanonical replay inputs");
            visit(inputs)?;
            records = rest;
        }
        segments = tail;
    }
    Ok(())
}

/// Per-record state shared by carrier recovery and consumers of canonical replay bytes.
pub struct ReplayAccumulator<'a> {
    manifest: &'a BatchManifest,
    domain: BlockIDDomain,
    digest: B256,
    parent: B256,
    auth: B256,
    count: u64,
    profiles: Option<([u8; 32], [u8; 32])>,
    record_domain: B256,
    step_domain: B256,
}

impl<'a> ReplayAccumulator<'a> {
    pub fn new(manifest: &'a BatchManifest, domain: BlockIDDomain) -> Result<Self> {
        ensure!(
            manifest.startHeight > 0 && manifest.endHeight >= manifest.startHeight,
            "invalid batch range"
        );
        let mut initial = Keccak256::new();
        initial.update(keccak256(b"METIS_REPLAY_INIT_V1"));
        initial.update(manifest.networkInstanceId);
        initial.update(manifest.startHeight.to_be_bytes());
        initial.update(manifest.endHeight.to_be_bytes());
        initial.update(manifest.parentBlockId);

        Ok(Self {
            auth: B256::ZERO,
            manifest,
            domain,
            digest: initial.finalize(),
            parent: manifest.parentBlockId,
            count: 0,
            profiles: None,
            record_domain: keccak256(b"METIS_REPLAY_RECORD_V1"),
            step_domain: keccak256(b"METIS_REPLAY_STEP_V1"),
        })
    }

    /// Advance only after encoding, height, profile and parent checks have succeeded.
    pub fn push(&mut self, bytes: &[u8]) -> Result<B256> {
        let r = ReplayRecord::decode_canonical(bytes)?;
        self.push_replay(&r.replay_inputs())
    }

    /// Advance the structural commitments over an unsigned input. Historical
    /// role authorization and the STF are separate relations.
    pub fn push_replay(&mut self, inputs: &ReplayInputs) -> Result<B256> {
        let raw = inputs.as_ssz_bytes();
        ensure!(
            raw.len() <= metis_protocol::normal::MAX_RECORD_BYTES,
            "replay inputs exceed record size limit"
        );
        self.push_inputs(inputs, &raw)?;
        Ok(self.digest)
    }

    fn push_inputs(&mut self, r: &ReplayInputs, inputs: &[u8]) -> Result<()> {
        r.verify_body_commitments()?;
        let h = &r.header;
        let height = self
            .manifest
            .startHeight
            .checked_add(self.count)
            .ok_or_else(|| anyhow!("height overflow"))?;
        ensure!(
            height <= self.manifest.endHeight
                && h.height == height
                && h.network_id == self.manifest.networkInstanceId.0
                && h.parent_id == self.parent.0,
            "record outside manifest history"
        );
        let profiles = (r.open.protocol_profile, r.open.execution_profile);
        ensure!(
            self.profiles.is_none_or(|p| p == profiles)
                && r.open.height == height
                && r.open.instance == h.network_id
                && r.open.parent.block_id == h.parent_id,
            "record context differs from batch profile or header"
        );
        let mut record = Keccak256::new();
        record.update(self.record_domain);
        record.update(height.to_be_bytes());

        record.update(u32::try_from(inputs.len())?.to_be_bytes());
        record.update(inputs);

        let mut step = Keccak256::new();
        step.update(self.step_domain);
        step.update(self.digest);
        step.update(record.finalize());
        let roots = r.auth_roots(self.domain)?;
        let initial_auth = if self.profiles.is_some() {
            self.auth
        } else {
            initial_auth_list_commitment(
                self.manifest.networkInstanceId,
                r.open.protocol_profile.into(),
                self.manifest.startHeight,
                self.manifest.endHeight,
                self.manifest.parentBlockId,
            )
        };
        self.auth = append_auth_height(initial_auth, height, &roots)?;
        self.digest = step.finalize();
        self.profiles = Some(profiles);
        self.parent = B256::from(
            derive_block_id(HeaderRoot(Hash(h.tree_hash_root().0)), self.domain)
                .0
                .0,
        );
        self.count += 1;

        Ok(())
    }

    pub fn finish(self) -> Result<B256> {
        ensure!(
            self.count == self.manifest.endHeight - self.manifest.startHeight + 1
                && self.parent == self.manifest.lastBlockId
                && self.auth == self.manifest.authListCommitment
                && self.digest == self.manifest.replayCommitment,
            "batch replay commitment or terminal identity mismatch"
        );
        Ok(self.digest)
    }
}

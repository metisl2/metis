//! Manifest identity, ordered Blob KZG commitments and batch-local canonical replay.
#[cfg(feature = "kzg")]
use super::{BLOB_BYTES, unpack_blob};
use super::{CAPACITY, decode_segment};
use alloy_primitives::{B256, aliases::U96, keccak256};
use alloy_sol_types::SolValue;
use anyhow::{Result, anyhow, ensure};
use metis_protocol::{
    DACodecVersion, Hash, HeaderRoot, ProtocolVersion, ReplaySchedule, derive_block_id,
    normal::{ReplayInputs, ReplayRecord, RevealKeys},
    proof_artifact::{append_replay_height, initial_replay_commitment},
    signature_batch::{append_auth_height, initial_auth_list_commitment},
};
use ssz::{Decode, Encode};
use std::collections::{BTreeMap, BTreeSet};
use tree_hash::TreeHash;

const STREAM_EXTENT_BYTES: usize = 4;
/// Maximum encoded or expanded batch size in bytes.
pub const MAX_BATCH_BYTES: usize = MAX_BATCH_BLOBS * CAPACITY;
const MAX_BATCH_BLOBS: usize = 256;
const MAX_SEGMENT_BYTES: usize = 16 << 20;
const DICTIONARY_COUNT_BYTES: usize = 4;
const DICTIONARY_ENTRY_HEADER_BYTES: usize = 2 + 32 + 4;

/// Batch-local canonical public keys indexed by their network-scoped KeyIDs.
pub type PublicKeyDictionary<'a> = BTreeMap<[u8; 32], (u16, &'a [u8])>;

/// Semantic fields retained by replay, JSON archives and statement checks.
/// Only the Solidity ABI and BatchID use the packed words below.
#[derive(Debug, Clone, PartialEq, Eq, serde::Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct BatchManifest {
    pub network_instance_id: B256,
    pub da_codec_version: DACodecVersion,
    pub auth_list_commitment: B256,
    pub start_height: u64,
    pub end_height: u64,
    pub start_execution_time: u64,
    pub end_execution_time: u64,
    pub parent_block_id: B256,
    pub last_block_id: B256,
    pub replay_commitment: B256,
    pub encoded_length: u64,
    pub blob_hashes_root: B256,
}

mod wire {
    alloy_sol_types::sol! {
        struct Manifest {
            bytes32 networkInstanceId;
            // 20 zero bytes, BE32(DA codec version), BE64(stream byte length).
            uint96 codecAndLength;
            bytes32 authListCommitment;
            // BE64 for each inclusive height, then each endpoint Open execution time.
            bytes32 range;
            bytes32 parentBlockId;
            bytes32 lastBlockId;
            bytes32 replayCommitment;
            bytes32 blobHashesRoot;
        }
    }
}

pub const BLOBS_PER_GROUP: usize = 6;

pub fn blob_hash_root(hashes: &[B256]) -> B256 {
    if !(1..=MAX_BATCH_BLOBS).contains(&hashes.len()) {
        return B256::ZERO;
    }
    let leaf = keccak256(b"METIS_BLOB_GROUP_V1");
    let node = keccak256(b"METIS_BLOB_NODE_V1");
    let mut tree: Vec<_> = hashes
        .chunks(BLOBS_PER_GROUP)
        .enumerate()
        .map(|(i, group)| {
            let mut bytes = (leaf, i as u32).abi_encode_params();
            for hash in group {
                bytes.extend_from_slice(hash.as_slice());
            }
            keccak256(bytes)
        })
        .collect();
    let mut size = tree.len();
    while size > 1 {
        for i in 0..size / 2 {
            tree[i] = keccak256((node, tree[2 * i], tree[2 * i + 1]).abi_encode_params());
        }
        if size % 2 == 1 {
            tree[size / 2] = tree[size - 1];
        }
        size = size.div_ceil(2);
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

/// The Manifest and the SettlementClaim use the same four consecutive
/// big-endian uint64 fields, with no additional alignment or padding.
pub fn range_word(first: &BatchManifest, last: &BatchManifest) -> B256 {
    let mut range = B256::ZERO;
    for (slot, value) in range.0.as_chunks_mut::<8>().0.iter_mut().zip([
        first.start_height,
        last.end_height,
        first.start_execution_time,
        last.end_execution_time,
    ]) {
        *slot = value.to_be_bytes();
    }
    range
}

impl BatchManifest {
    fn packed(&self) -> wire::Manifest {
        wire::Manifest {
            networkInstanceId: self.network_instance_id,
            codecAndLength: (U96::from(self.da_codec_version.0) << 64)
                | U96::from(self.encoded_length),
            authListCommitment: self.auth_list_commitment,
            range: range_word(self, self),
            parentBlockId: self.parent_block_id,
            lastBlockId: self.last_block_id,
            replayCommitment: self.replay_commitment,
            blobHashesRoot: self.blob_hashes_root,
        }
    }

    pub fn abi_encode(&self) -> Vec<u8> {
        self.packed().abi_encode()
    }

    /// Check canonical width and uint96 padding before unpacking. Replay
    /// separately authenticates the expected BatchID, codec, range and length.
    pub fn decode(raw: &[u8]) -> Result<Self> {
        ensure!(
            Some(raw.len()) == <wire::Manifest as alloy_sol_types::SolType>::ENCODED_SIZE,
            "invalid BatchManifest length"
        );
        let m = wire::Manifest::abi_decode_validate(raw)?;
        let codec = m.codecAndLength.to_be_bytes::<12>();
        let range = m.range.0.as_chunks::<8>().0;
        Ok(Self {
            network_instance_id: m.networkInstanceId,
            da_codec_version: DACodecVersion(u32::from_be_bytes(codec[..4].try_into()?)),
            auth_list_commitment: m.authListCommitment,
            start_height: u64::from_be_bytes(range[0]),
            end_height: u64::from_be_bytes(range[1]),
            start_execution_time: u64::from_be_bytes(range[2]),
            end_execution_time: u64::from_be_bytes(range[3]),
            parent_block_id: m.parentBlockId,
            last_block_id: m.lastBlockId,
            replay_commitment: m.replayCommitment,
            encoded_length: u64::from_be_bytes(codec[4..].try_into()?),
            blob_hashes_root: m.blobHashesRoot,
        })
    }

    pub(crate) fn check_range(&self) -> Result<()> {
        // Bound the declared span by the expanded stream, independently
        // of local signature download limits. Every record has a LE32 extent.
        let budget = MAX_BATCH_BYTES - STREAM_EXTENT_BYTES - DICTIONARY_COUNT_BYTES;
        let max_heights = budget / (size_of::<u32>() + ReplayInputs::minimum_ssz_bytes());
        ensure!(
            self.da_codec_version == DACodecVersion::V1
                && self.start_height > 0
                && self.end_height >= self.start_height
                && self.end_height - self.start_height < max_heights as u64
                && self.start_execution_time > 0
                && self.start_execution_time <= self.end_execution_time
                && (self.start_height != self.end_height
                    || self.start_execution_time == self.end_execution_time),
            "invalid batch range or codec"
        );
        Ok(())
    }

    pub fn blob_count(&self) -> Result<usize> {
        let length = usize::try_from(self.encoded_length)?;
        ensure!(
            (1..=MAX_BATCH_BYTES).contains(&length),
            "invalid Batch length"
        );
        Ok(length.div_ceil(CAPACITY))
    }

    pub fn verify_blob_hashes(&self, hashes: &[B256]) -> Result<()> {
        ensure!(
            hashes.len() == self.blob_count()?
                && hashes.iter().all(|hash| hash[0] == 1)
                && blob_hash_root(hashes) == self.blob_hashes_root,
            "ordered Blob hashes differ from Manifest"
        );
        Ok(())
    }

    pub fn metadata_commitment(&self) -> B256 {
        let words = self.packed().abi_encode_params();
        keccak256(
            [
                keccak256(b"METIS_BATCH_METADATA_V1").as_slice(),
                &words[..224],
            ]
            .concat(),
        )
    }

    pub fn id(&self) -> B256 {
        keccak256(
            (
                keccak256(b"METIS_BATCH_V2"),
                self.metadata_commitment(),
                self.blob_hashes_root,
            )
                .abi_encode_params(),
        )
    }

    /// Expected public output of the DA relation. The Guest must also
    /// authenticate every full Blob and reconstruct the two record folds.
    pub fn statement(&self) -> metis_protocol::proof_artifact::AvailabilityStatement {
        metis_protocol::proof_artifact::AvailabilityStatement {
            da_codec_version: self.da_codec_version,
            batch_id: self.id().0,
            replay_commitment: self.replay_commitment.0,
            auth_list_commitment: self.auth_list_commitment.0,
            blob_hashes_root: self.blob_hashes_root.0,
        }
    }

    /// Authenticate every complete Blob and replay the unsigned records.
    /// The ordered, position-bound hash tree is committed by the BatchID.
    #[cfg(feature = "kzg")]
    pub fn bind_replay(
        &self,
        expected_id: B256,
        carriers: (&[B256], &[[u8; BLOB_BYTES]]),
        max_raw_bytes: usize,
        visit: impl FnMut(ReplayInputs) -> Result<()>,
    ) -> Result<metis_protocol::proof_artifact::AvailabilityStatement> {
        self.bind_replay_with(
            ReplaySchedule::client(self.network_instance_id),
            expected_id,
            carriers,
            max_raw_bytes,
            visit,
        )
    }

    /// Guest entry point. Pass the same journal-authenticated Witness
    /// prefix to DA, State and signature verification.
    #[cfg(feature = "kzg")]
    pub fn bind_replay_with(
        &self,
        schedule: ReplaySchedule<'_>,
        expected_id: B256,
        carriers: (&[B256], &[[u8; BLOB_BYTES]]),
        max_raw_bytes: usize,
        visit: impl FnMut(ReplayInputs) -> Result<()>,
    ) -> Result<metis_protocol::proof_artifact::AvailabilityStatement> {
        ensure!(self.id() == expected_id, "unexpected batch");
        let (hashes, blobs) = carriers;
        self.verify_blob_hashes(hashes)?;
        ensure!(blobs.len() == hashes.len(), "invalid carrier length");
        let length = usize::try_from(self.encoded_length)?;
        let mut stream = Vec::with_capacity(length);
        for (blob, hash) in blobs.iter().zip(hashes) {
            let used = (length - stream.len()).min(CAPACITY);
            stream.extend(unpack_blob(blob, *hash, used)?);
        }
        self.bind_stream_with(schedule, &stream, max_raw_bytes, visit)
    }

    /// Replay the unsigned records of the Batch stream. The caller has
    /// unpacked `stream` from the complete ordered Blobs with
    /// [`unpack_payload`](super::unpack_payload) and authenticated every Blob
    /// against its versioned hash, for example by a KZG opening.
    pub fn bind_stream_with(
        &self,
        schedule: ReplaySchedule<'_>,
        stream: &[u8],
        max_raw_bytes: usize,
        visit: impl FnMut(ReplayInputs) -> Result<()>,
    ) -> Result<metis_protocol::proof_artifact::AvailabilityStatement> {
        ensure!(
            u64::try_from(stream.len())? == self.encoded_length,
            "stream length differs from Manifest"
        );
        let mut replay = ReplayAccumulator::with_schedule(self, schedule)?;
        visit_stream(
            stream,
            max_raw_bytes,
            |inputs, encoded| replay.push_inputs(inputs, encoded).map(Some),
            visit,
        )?;
        replay.finish()?;
        Ok(self.statement())
    }
}

/// Frame encoded segments with their exact NORMAL reveal openings. Validate
/// both byte budgets and the relation between the records and supplied keys.
pub fn encode_proven_stream(segments: &[u8], keys: &PublicKeyDictionary<'_>) -> Result<Vec<u8>> {
    let mut size = STREAM_EXTENT_BYTES + DICTIONARY_COUNT_BYTES;
    ensure!(
        !segments.is_empty() && segments.len() <= MAX_BATCH_BYTES - size,
        "invalid segment extent"
    );
    size += segments.len();
    for (algorithm, key) in keys.values() {
        ensure!(
            metis_protocol::public_key_size(*algorithm) == Some(key.len()),
            "invalid dictionary public key length"
        );
        size += DICTIONARY_ENTRY_HEADER_BYTES + key.len();
        ensure!(
            size <= MAX_BATCH_BYTES,
            "batch encoded byte budget exceeded"
        );
    }
    let mut stream = Vec::with_capacity(size);
    stream.extend(u32::try_from(segments.len())?.to_le_bytes());
    stream.extend_from_slice(segments);
    stream.extend(u32::try_from(keys.len())?.to_le_bytes());
    for (id, (algorithm, key)) in keys {
        stream.extend(algorithm.to_le_bytes());
        stream.extend(id);
        stream.extend(u32::try_from(key.len())?.to_le_bytes());
        stream.extend_from_slice(key);
    }
    visit_proven_stream(&stream, MAX_BATCH_BYTES, |_| Ok(()))?;
    Ok(stream)
}

/// Visit canonical unsigned inputs. The caller must authenticate the carrier
/// and use isolated state until the entire stream and its evidence pass.
pub fn visit_proven_stream(
    stream: &[u8],
    max_expanded_bytes: usize,
    visit: impl FnMut(ReplayInputs) -> Result<()>,
) -> Result<PublicKeyDictionary<'_>> {
    visit_stream(
        stream,
        max_expanded_bytes,
        |inputs, _| inputs.verify_execution_time().map(|_| None),
        visit,
    )
}

// Verify the Open under the client or Witness schedule before selecting
// enrollment rules. Expose the record only after checking its dictionary.
pub(super) fn visit_stream(
    stream: &[u8],
    max_expanded_bytes: usize,
    mut verify_record: impl FnMut(&ReplayInputs, &[u8]) -> Result<Option<RevealKeys>>,
    mut visit: impl FnMut(ReplayInputs) -> Result<()>,
) -> Result<PublicKeyDictionary<'_>> {
    ensure!(
        (STREAM_EXTENT_BYTES + 1..=MAX_BATCH_BYTES).contains(&stream.len()),
        "invalid Proven Replay stream extent"
    );
    let size = u32::from_le_bytes(stream[..STREAM_EXTENT_BYTES].try_into()?) as usize;
    let (segments, dictionary) = stream[STREAM_EXTENT_BYTES..]
        .split_at_checked(size)
        .ok_or_else(|| anyhow!("invalid segment extent"))?;
    ensure!(
        !segments.is_empty() && dictionary.len() >= DICTIONARY_COUNT_BYTES,
        "invalid dictionary extent"
    );
    let budget = max_expanded_bytes
        .min(MAX_BATCH_BYTES)
        .checked_sub(STREAM_EXTENT_BYTES + dictionary.len())
        .ok_or_else(|| anyhow!("batch raw byte budget exceeded"))?;
    let count = u32::from_le_bytes(dictionary[..DICTIONARY_COUNT_BYTES].try_into()?) as usize;
    let mut rest = &dictionary[DICTIONARY_COUNT_BYTES..];
    ensure!(
        count <= rest.len() / DICTIONARY_ENTRY_HEADER_BYTES,
        "invalid dictionary count"
    );
    let mut keys = BTreeMap::new();
    let mut previous = None;
    for _ in 0..count {
        let (header, tail) = rest
            .split_at_checked(DICTIONARY_ENTRY_HEADER_BYTES)
            .ok_or_else(|| anyhow!("short dictionary entry"))?;
        let algorithm = u16::from_le_bytes(header[..2].try_into()?);
        let id: [u8; 32] = header[2..34].try_into()?;
        let len = u32::from_le_bytes(header[34..].try_into()?) as usize;
        ensure!(
            metis_protocol::public_key_size(algorithm) == Some(len)
                && previous.is_none_or(|p| p < id),
            "invalid dictionary entry"
        );
        let (key, tail) = tail
            .split_at_checked(len)
            .ok_or_else(|| anyhow!("short dictionary public key"))?;
        keys.insert(id, (algorithm, key));
        previous = Some(id);
        rest = tail;
    }
    ensure!(rest.is_empty(), "trailing dictionary bytes");
    let mut seen = BTreeSet::new();
    let mut source = None;
    visit_replay_segments(segments, budget, |inputs: ReplayInputs, encoded: &[u8]| {
        let identity = (
            inputs.body.context.network_instance_id,
            inputs.body.context.protocol_version,
        );
        ensure!(
            source.get_or_insert(identity) == &identity,
            "mixed dictionary source network or version"
        );
        let reveals = verify_record(&inputs, encoded)?;
        if inputs.header.kind == 1 {
            let policy =
                metis_protocol::SignaturePolicy::enrollment(inputs.body.context.protocol_version)?;
            let reveals = match reveals {
                Some(keys) => keys,
                None => inputs.normal_reveal_keys()?.collect(),
            };

            for (expected_algorithm, id) in reveals {
                let &(algorithm, key) = keys
                    .get(&id)
                    .ok_or_else(|| anyhow!("missing public key dictionary entry"))?;
                ensure!(
                    algorithm == expected_algorithm,
                    "dictionary algorithm differs"
                );
                ensure!(policy.allows(algorithm), "ineligible key algorithm");
                if seen.insert(id) {
                    ensure!(
                        policy.validate_public_key(
                            inputs.body.context.network_instance_id,
                            algorithm,
                            id,
                            key
                        ),
                        "invalid dictionary public key"
                    );
                }
            }
        }
        visit(inputs)
    })?;
    ensure!(seen.len() == keys.len(), "unreferenced dictionary entry");
    Ok(keys)
}

fn visit_replay_segments(
    mut segments: &[u8],
    mut budget: usize,
    mut visit: impl FnMut(ReplayInputs, &[u8]) -> Result<()>,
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
            ensure!(
                (len as usize) <= metis_protocol::normal::MAX_RECORD_BYTES,
                "oversized replay record"
            );
            let (bytes, rest) = records[4..].split_at(len as usize);
            let inputs = ReplayInputs::from_ssz_bytes(bytes)
                .map_err(|e| anyhow!("invalid replay inputs: {e:?}"))?;
            ensure!(inputs.as_ssz_bytes() == bytes, "noncanonical replay inputs");
            visit(inputs, bytes)?;
            records = rest;
        }
        segments = tail;
    }
    Ok(())
}

/// Per-record state shared by carrier recovery and consumers of canonical replay bytes.
pub struct ReplayAccumulator<'a> {
    schedule: ReplaySchedule<'a>,
    manifest: &'a BatchManifest,
    version: ProtocolVersion,
    digest: B256,
    parent: B256,
    auth: B256,
    count: u64,
    parent_time: Option<u64>,
}

impl<'a> ReplayAccumulator<'a> {
    pub fn new(manifest: &'a BatchManifest) -> Result<Self> {
        Self::with_schedule(
            manifest,
            ReplaySchedule::client(manifest.network_instance_id),
        )
    }

    pub fn with_schedule(
        manifest: &'a BatchManifest,
        schedule: ReplaySchedule<'a>,
    ) -> Result<Self> {
        ensure!(
            schedule.network() == manifest.network_instance_id,
            "schedule network differs from manifest"
        );
        manifest.check_range()?;
        let version = schedule
            .open_rules(manifest.start_execution_time)?
            .protocol_version;
        ensure!(
            version == schedule.plan().version_at(manifest.end_execution_time),
            "batch crosses protocol versions"
        );
        Ok(Self {
            schedule,
            auth: initial_auth_list_commitment(
                manifest.network_instance_id,
                version,
                manifest.start_height,
                manifest.end_height,
                manifest.parent_block_id,
            ),
            manifest,
            version,
            digest: initial_replay_commitment(
                manifest.network_instance_id,
                manifest.start_height,
                manifest.end_height,
                manifest.parent_block_id,
            ),
            parent: manifest.parent_block_id,
            count: 0,
            parent_time: None,
        })
    }

    /// Advance only after encoding, height, version and parent checks have succeeded.
    pub fn push(&mut self, bytes: &[u8]) -> Result<B256> {
        let r = ReplayRecord::decode_canonical(bytes)?;
        self.push_replay(&r.replay_inputs())
    }

    /// Advance the structural commitments over an unsigned input. Historical
    /// role authorization and the STF are separate relations.
    pub fn push_replay(&mut self, inputs: &ReplayInputs) -> Result<B256> {
        let raw = inputs.as_ssz_bytes();
        self.push_inputs(inputs, &raw)?;
        Ok(self.digest)
    }

    /// `inputs` is the canonical encoding of `r`. Returns the keys of the key
    /// reveals among the obligations folded, which a caller that opens them
    /// would otherwise derive from the candidate a second time.
    fn push_inputs(&mut self, r: &ReplayInputs, inputs: &[u8]) -> Result<RevealKeys> {
        r.verify_body_commitments()?;
        let h = &r.header;
        let height = self
            .manifest
            .start_height
            .checked_add(self.count)
            .ok_or_else(|| anyhow!("height overflow"))?;
        ensure!(
            height <= self.manifest.end_height
                && h.height == height
                && h.network_instance_id == self.manifest.network_instance_id.0
                && h.parent_id == self.parent.0,
            "record outside manifest history"
        );
        r.verify_scheduled_time(self.schedule)?;
        ensure!(
            self.version == r.body.context.protocol_version
                && self
                    .parent_time
                    .is_none_or(|t| t == r.body.context.parent.time)
                && (self.count > 0 || h.execution_time == self.manifest.start_execution_time)
                && h.execution_time <= self.manifest.end_execution_time
                && (height < self.manifest.end_height
                    || h.execution_time == self.manifest.end_execution_time)
                && r.body.context.height == height
                && r.body.context.network_instance_id == h.network_instance_id
                && r.body.context.parent.block_id == h.parent_id,
            "record context differs from batch time, version or header"
        );
        let digest = append_replay_height(self.digest, height, inputs)?;
        let (roots, reveals) = r.auth_obligations()?;
        self.auth = append_auth_height(self.auth, height, &roots)?;
        self.digest = digest;
        self.parent_time = Some(h.time);
        self.parent = B256::from(derive_block_id(HeaderRoot(Hash(h.tree_hash_root().0))).0.0);
        self.count += 1;

        Ok(reveals)
    }

    pub fn finish(self) -> Result<B256> {
        ensure!(
            self.count == self.manifest.end_height - self.manifest.start_height + 1
                && self.parent == self.manifest.last_block_id
                && self.auth == self.manifest.auth_list_commitment
                && self.digest == self.manifest.replay_commitment,
            "batch replay commitment or terminal identity mismatch"
        );
        Ok(self.digest)
    }
}

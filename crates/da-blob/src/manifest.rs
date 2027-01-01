//! Manifest identity, ordered Blob KZG commitments and batch-local canonical replay.
#[cfg(feature = "kzg")]
use super::{BLOB_BYTES, unpack_blob};
use super::{CAPACITY, frame::take_segment};
use alloy_primitives::{B256, Bytes, aliases::U96, keccak256};
use alloy_sol_types::SolValue;
use anyhow::{Result, anyhow, ensure};
use metis_protocol::{
    DACodecVersion, Hash, HeaderRoot, ProtocolVersion, ReplaySchedule, derive_block_id,
    normal::{
        MAX_CANDIDATE_BYTES, MIN_CANDIDATE_BYTES, NORMAL, ReconstructedReplay, ReplayInputs,
        ReplayRecord,
    },
    proof_artifact::{append_replay_height, initial_replay_commitment},
    signature_batch::{append_auth_height, initial_auth_list_commitment},
};
use ssz::Encode;
use std::collections::{BTreeMap, BTreeSet};
use tree_hash::TreeHash;

const STREAM_EXTENT_BYTES: usize = 4;
/// Maximum encoded or expanded batch size in bytes.
pub const MAX_BATCH_BYTES: usize = MAX_BATCH_BLOBS * CAPACITY;
const MAX_BATCH_BLOBS: usize = 256;
const MAX_SEGMENT_BYTES: usize = 16 << 20;
const DICTIONARY_COUNT_BYTES: usize = 4;
const DICTIONARY_ENTRY_HEADER_BYTES: usize = 2 + 32 + 4;

/// The framing and dictionary are charged against both Q and R.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum BatchBudgetError {
    Framing,
    Compact,
    Expanded,
}

impl std::fmt::Display for BatchBudgetError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(match self {
            Self::Framing => "batch framing exceeds both byte budgets",
            Self::Compact => "batch compact byte budget exceeded (Q)",
            Self::Expanded => "batch expanded byte budget exceeded (R)",
        })
    }
}

impl std::error::Error for BatchBudgetError {}

/// Batch-local canonical public keys indexed by their network-scoped KeyIDs.
pub type PublicKeyDictionary<'a> = BTreeMap<[u8; 32], (u16, &'a [u8])>;

/// Private input to one DA proof. No opening is carried by the Blob.
#[derive(Debug, Clone, serde::Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct PublishedOpening {
    pub parent_published_anchor_root: B256,
    pub proof: Bytes,
}

impl PublishedOpening {
    pub fn verify(&self, network: B256, parent: [u8; 32]) -> Result<()> {
        ensure!(
            self.parent_published_anchor_root != B256::ZERO,
            "missing parent Published root"
        );
        metis_protocol::native::verify_published(
            metis_protocol::NetworkInstanceID(Hash(network.0)),
            parent,
            self.parent_published_anchor_root.0,
            &self.proof,
        )
        .map_err(anyhow::Error::msg)
    }
}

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
        opening: &PublishedOpening,
        max_raw_bytes: usize,
        visit: impl FnMut(ReplayInputs) -> Result<()>,
    ) -> Result<metis_protocol::proof_artifact::AvailabilityStatement> {
        self.bind_replay_with(
            ReplaySchedule::client(self.network_instance_id),
            expected_id,
            carriers,
            opening,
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
        opening: &PublishedOpening,
        max_raw_bytes: usize,
        visit: impl FnMut(ReplayInputs) -> Result<()>,
    ) -> Result<metis_protocol::proof_artifact::AvailabilityStatement> {
        // Fail before unpacking or visiting a record: a caller's state
        // changes only under the hashes the Manifest commits to.
        ensure!(self.id() == expected_id, "unexpected batch");
        let (hashes, blobs) = carriers;
        ensure!(
            blobs.len() == hashes.len() && hashes.len() == self.blob_count()?,
            "invalid carrier length"
        );
        self.verify_blob_hashes(hashes)?;
        let length = usize::try_from(self.encoded_length)?;
        let mut stream = Vec::with_capacity(length);
        for (blob, hash) in blobs.iter().zip(hashes) {
            let used = (length - stream.len()).min(CAPACITY);
            stream.extend(unpack_blob(blob, *hash, used)?);
        }

        let replayed = self.bind_stream_with(schedule, &stream, opening, max_raw_bytes, visit)?;
        self.checked_statement(expected_id, replayed)
    }

    /// Replay the unsigned records of a Batch stream. The result says that
    /// `stream` replays to the folds of this Manifest, and nothing of where
    /// the stream came from: [`available`](Self::available) finishes.
    pub fn bind_stream_with(
        &self,
        schedule: ReplaySchedule<'_>,
        stream: &[u8],
        opening: &PublishedOpening,
        max_raw_bytes: usize,
        mut visit: impl FnMut(ReplayInputs) -> Result<()>,
    ) -> Result<ReplayedStream> {
        ensure!(
            u64::try_from(stream.len())? == self.encoded_length,
            "stream length differs from Manifest"
        );
        let mut replay = ReplayAccumulator::with_schedule(self, schedule)?;
        visit_stream(
            stream,
            BatchParent::Opening(opening),
            max_raw_bytes,
            Some(schedule),
            |row| {
                replay.push_inputs(
                    row.inputs(),
                    &row.inputs().as_ssz_bytes(),
                    || Ok(row.auth_roots()),
                    row.block_id().into(),
                )
            },
            |record, _| visit(record),
        )?;

        Ok(ReplayedStream {
            batch: self.id(),
            replay_commitment: replay.finish()?,
        })
    }

    /// The public entry point for a caller-supplied [`ReplayedStream`]: it
    /// checks the ordered Blob hashes of the Manifest and then the statement
    /// under the BatchID the caller expects. The caller has unpacked the
    /// stream from the complete Blobs of `hashes`, in order, with
    /// [`unpack_payload`](super::unpack_payload), and authenticated every
    /// Blob against its hash. This checks only the ordered hashes: the DA
    /// Guest still recomputes each Blob's commitment from all 4,096 field
    /// elements, and a valid Blob proof is accepted only at Host admission.
    /// [`bind_replay_with`](Self::bind_replay_with) authenticates the Blobs
    /// itself and ends in `checked_statement`.
    pub fn available(
        &self,
        expected_id: B256,
        hashes: &[B256],
        replayed: ReplayedStream,
    ) -> Result<metis_protocol::proof_artifact::AvailabilityStatement> {
        self.verify_blob_hashes(hashes)?;
        self.checked_statement(expected_id, replayed)
    }

    /// The statement of a replayed stream under the BatchID the caller
    /// expects and the folds of this Manifest: the last step of both
    /// [`available`](Self::available) and
    /// [`bind_replay_with`](Self::bind_replay_with). The ordered Blob hashes
    /// are the caller's to have checked: [`available`](Self::available) does.
    fn checked_statement(
        &self,
        expected_id: B256,
        replayed: ReplayedStream,
    ) -> Result<metis_protocol::proof_artifact::AvailabilityStatement> {
        ensure!(self.id() == expected_id, "unexpected batch");
        ensure!(
            replayed.batch == expected_id && replayed.replay_commitment == self.replay_commitment,
            "stream replayed for another Manifest"
        );

        Ok(self.statement())
    }
}

/// What [`BatchManifest::bind_stream_with`] checked: a stream replayed to the
/// two folds of the Manifest of this BatchID, which commits to both. Only
/// that replay makes one. It is no statement of availability.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
#[must_use]
pub struct ReplayedStream {
    batch: B256,
    replay_commitment: B256,
}

impl ReplayedStream {
    /// The Batch whose Manifest replayed the stream.
    pub fn batch(&self) -> B256 {
        self.batch
    }

    /// The fold of the replayed records, which is the Manifest's.
    pub fn replay_commitment(&self) -> B256 {
        self.replay_commitment
    }
}

/// Frame encoded segments with their exact NORMAL reveal openings. Validate
/// all three byte budgets and the relation between the records and supplied keys.
pub fn encode_proven_stream(
    segments: &[u8],
    keys: &PublicKeyDictionary<'_>,
    published: B256,
) -> Result<Vec<u8>> {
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
    visit_proven_stream(&stream, published, MAX_BATCH_BYTES, |_, _| Ok(()))?;
    Ok(stream)
}

/// Visit canonical unsigned inputs. The caller must authenticate the carrier
/// and use isolated state until the entire stream and its evidence pass.
pub fn visit_proven_stream(
    stream: &[u8],
    published: B256,
    max_expanded_bytes: usize,
    visit: impl FnMut(ReplayInputs, Option<&[u8]>) -> Result<()>,
) -> Result<PublicKeyDictionary<'_>> {
    visit_stream(
        stream,
        BatchParent::Installed(published),
        max_expanded_bytes,
        None,
        |_| Ok(()),
        visit,
    )
}

enum BatchParent<'a> {
    Installed(B256),
    Opening(&'a PublishedOpening),
}

// Verify the Open under the client or Witness schedule before selecting
// enrollment rules. Expose the record only after checking its dictionary.
fn visit_stream<'s>(
    stream: &'s [u8],
    parent: BatchParent<'_>,
    max_expanded_bytes: usize,
    schedule: Option<ReplaySchedule<'_>>,
    mut verify_record: impl FnMut(&ReconstructedReplay) -> Result<()>,
    mut visit: impl FnMut(ReplayInputs, Option<&[u8]>) -> Result<()>,
) -> Result<PublicKeyDictionary<'s>> {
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
    let segment_budget = max_expanded_bytes
        .min(MAX_BATCH_BYTES)
        .checked_sub(STREAM_EXTENT_BYTES + dictionary.len())
        .ok_or(BatchBudgetError::Framing)?;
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
    visit_replay_segments(segments, parent, segment_budget, schedule, |row, anchor| {
        let inputs = row.inputs();
        let identity = (
            inputs.body.context.network_instance_id,
            inputs.body.context.protocol_version,
        );
        ensure!(
            source.get_or_insert(identity) == &identity,
            "mixed dictionary source network or version"
        );
        verify_record(&row)?;
        if inputs.header.kind == NORMAL {
            let policy =
                metis_protocol::SignaturePolicy::enrollment(inputs.body.context.protocol_version)?;
            for (expected_algorithm, id) in row.reveal_keys() {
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
        visit(row.into_inputs(), anchor)
    })?;
    ensure!(seen.len() == keys.len(), "unreferenced dictionary entry");
    Ok(keys)
}

fn visit_replay_segments(
    mut segments: &[u8],
    parent: BatchParent<'_>,
    mut budget: usize,
    schedule: Option<ReplaySchedule<'_>>,
    mut visit: impl FnMut(ReconstructedReplay, Option<&[u8]>) -> Result<()>,
) -> Result<()> {
    let mut published = match parent {
        BatchParent::Installed(root) => root.0,
        BatchParent::Opening(opening) => opening.parent_published_anchor_root.0,
    };
    let mut remaining = budget;
    let mut link = None;
    while !segments.is_empty() {
        let (count, raw, tail) = take_segment(segments, budget, MAX_SEGMENT_BYTES)?;
        budget -= raw.len();
        let checked = super::compact::preflight(&raw, count, published, MAX_SEGMENT_BYTES)?;
        remaining = remaining
            .checked_sub(checked.expanded)
            .ok_or(BatchBudgetError::Expanded)?;
        for (i, entry) in checked.records.into_iter().enumerate() {
            let row = super::compact::restore(
                entry.compact,
                entry.prefix,
                i == 0,
                link.as_ref(),
                schedule,
            )?;
            if link.is_none()
                && let BatchParent::Opening(opening) = parent
            {
                // The first record has an explicit parent. The link spans all
                // segments, so this check runs exactly once per Batch.
                let c = &row.inputs().body.context;
                opening.verify(c.network_instance_id.into(), c.parent.consensus_root)?;
            }
            entry.check_publication(row.inputs(), &mut published)?;
            link = Some(super::compact::Link::next(&row)?);
            visit(row, entry.anchor)?;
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
        inputs.verify_scheduled_time(self.schedule)?;
        ensure!(
            (MIN_CANDIDATE_BYTES..=MAX_CANDIDATE_BYTES)
                .contains(&inputs.body.context.max_candidate_bytes),
            "candidate byte limit outside protocol bounds"
        );
        inputs.verify_body_commitments()?;
        let raw = inputs.as_ssz_bytes();
        let block = derive_block_id(HeaderRoot(Hash(inputs.header.tree_hash_root().0)))
            .0
            .0;
        self.push_inputs(inputs, &raw, || inputs.auth_roots(), block.into())?;
        Ok(self.digest)
    }

    // Both the standalone input path and compact reconstruction have checked
    // the Open against this accumulator's schedule before reaching the fold.
    fn push_inputs(
        &mut self,
        r: &ReplayInputs,
        inputs: &[u8],
        roots: impl FnOnce() -> Result<Vec<[u8; 32]>>,
        block: B256,
    ) -> Result<()> {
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
        self.auth = append_auth_height(self.auth, height, &roots()?)?;
        self.digest = digest;
        self.parent_time = Some(h.time);
        self.parent = block;
        self.count += 1;

        Ok(())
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

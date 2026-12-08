//! Manifest identity, ordered blob evaluations and batch-local canonical replay.
use super::{BLOB_BYTES, CAPACITY, Position, decode_segment};
use alloy_primitives::{B256, Keccak256, keccak256};
use alloy_sol_types::{SolValue, sol};
use anyhow::{Result, anyhow, ensure};
use metis_protocol::{
    BlockIDDomain, Hash, HeaderRoot, derive_block_id,
    normal::{ReplayInputs, ReplayRecord, Signature},
};
use ssz::{Decode, Encode};
use tree_hash::TreeHash;

const DEVELOPMENT_CODEC_VERSION: u32 = 1;
/// Maximum encoded or expanded Raw Replay batch size in bytes.
pub const MAX_BATCH_BYTES: usize = 16 << 20;
const MAX_SEGMENT_BYTES: usize = 4 << 20;

/// Identity of an official registration, including its actual ordered transaction hashes.
pub fn publication_id(instance: B256, batch: B256, offset: u32, hashes: &[B256]) -> B256 {
    keccak256(
        (
            keccak256(b"METIS_PUBLICATION_V1"),
            instance,
            batch,
            offset,
            hashes,
        )
            .abi_encode_params(),
    )
}

sol! {
    #[derive(Debug, serde::Deserialize)]
    struct BatchManifest {
        /// Identity of the Metis network whose records are carried.
        bytes32 networkInstanceId;
        /// Codec version for decoding the batch stream.
        uint32 daCodecVersion;
        /// Authentication mode used by the replay stream.
        uint8 replayMode;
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
        /// Keccak-256 of the ABI-encoded ordered Blob versioned hashes.
        bytes32 blobHashesCommitment;
    }
}

pub fn blob_hashes_commitment(hashes: &[B256]) -> B256 {
    keccak256((hashes,).abi_encode_params())
}

impl BatchManifest {
    pub fn verify_blob_hashes(&self, hashes: &[B256]) -> Result<()> {
        let length = usize::try_from(self.encodedLength)?;
        ensure!(
            (1..=MAX_BATCH_BYTES).contains(&length)
                && hashes.len() == length.div_ceil(CAPACITY)
                && hashes.iter().all(|hash| hash[0] == 1)
                && blob_hashes_commitment(hashes) == self.blobHashesCommitment,
            "ordered Blob hashes differ from Manifest"
        );
        Ok(())
    }

    pub fn id(&self) -> B256 {
        keccak256((keccak256(b"METIS_BATCH_V1"), self.clone()).abi_encode_params())
    }

    /// Check the frozen manifest and stream the signed records recovered from its Raw payload.
    /// The visitor checks each Open against the approved historical profile and authenticates
    /// the stage signatures against the parent. Verify the returned (z,y) against the Ethereum
    /// KZG commitments before using the result.
    pub fn bind_replay(
        &self,
        expected_id: B256,
        settlement_instance: B256,
        block_domain: BlockIDDomain,
        carriers: (&[B256], &[[u8; BLOB_BYTES]]),
        max_raw_bytes: usize,
        mut visit: impl FnMut(ReplayRecord) -> Result<()>,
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
        ensure!(
            stream.len() >= 37 && self.replayMode == 1,
            "invalid raw batch frame"
        );
        let segment_size = u32::from_le_bytes(stream[..4].try_into()?) as usize;
        let (mut segments, auth) = stream[4..]
            .split_at_checked(segment_size)
            .ok_or_else(|| anyhow!("bad segment extent"))?;
        ensure!(
            auth.len() >= 33
                && auth[0] == self.replayMode
                && auth[1..33] == self.authListCommitment.0,
            "authentication envelope mismatch"
        );
        let mut budget = max_raw_bytes
            .min(MAX_BATCH_BYTES)
            .checked_sub(stream.len() - segment_size)
            .ok_or_else(|| anyhow!("batch raw byte budget exceeded"))?;
        let mut auth = &auth[33..];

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
                let count = replay.push_inputs(&inputs, bytes)?;
                let signatures = read_raw_signatures(&mut auth, count)?;
                visit(inputs.with_signatures(&signatures)?)?;
                records = rest;
            }
            segments = tail;
        }
        ensure!(auth.is_empty(), "trailing authentication data");
        replay.finish()?;
        Ok(openings)
    }
}

fn read_raw_signatures(auth: &mut &[u8], expected: u8) -> Result<Vec<Signature>> {
    ensure!(
        auth.first() == Some(&expected),
        "signature count differs from source obligations"
    );
    *auth = &auth[1..];
    let mut signatures = Vec::with_capacity(usize::from(expected));
    for _ in 0..expected {
        let (length, bytes) = auth
            .split_at_checked(4)
            .ok_or_else(|| anyhow!("short raw signature length"))?;
        let length = u32::from_le_bytes(length.try_into()?) as usize;
        ensure!(
            (1..=metis_protocol::MAX_NATIVE_SIGNATURE_BYTES).contains(&length),
            "invalid raw signature length"
        );
        let (signature, remaining) = bytes
            .split_at_checked(length)
            .ok_or_else(|| anyhow!("short raw signature payload"))?;
        signatures.push(
            Signature::new(signature.to_vec())
                .map_err(|_| anyhow!("signature exceeds envelope"))?,
        );
        *auth = remaining;
    }
    Ok(signatures)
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
        let inputs = r.replay_inputs();
        let raw = inputs.as_ssz_bytes();
        self.push_inputs(&inputs, &raw)?;
        Ok(self.digest)
    }

    fn push_inputs(&mut self, r: &ReplayInputs, inputs: &[u8]) -> Result<u8> {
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
        let count = u8::try_from(roots.len())?;
        let mut auth = Keccak256::new();
        let initial_auth = if self.profiles.is_some() {
            self.auth
        } else {
            let mut initial = Keccak256::new();
            initial.update(keccak256(b"METIS_AUTH_LIST"));
            initial.update(self.manifest.networkInstanceId);
            initial.update(r.open.protocol_profile);
            initial.update(self.manifest.startHeight.to_be_bytes());
            initial.update(self.manifest.endHeight.to_be_bytes());
            initial.update(self.manifest.parentBlockId);
            initial.finalize()
        };
        auth.update(initial_auth);
        auth.update(height.to_be_bytes());
        auth.update([count]);
        auth.update(roots.as_flattened());
        self.auth = auth.finalize();
        self.digest = step.finalize();
        self.profiles = Some(profiles);
        self.parent = B256::from(
            derive_block_id(HeaderRoot(Hash(h.tree_hash_root().0)), self.domain)
                .0
                .0,
        );
        self.count += 1;

        Ok(count)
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

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn shared_raw_signature_wire() {
        let v: serde_json::Value = serde_json::from_str(include_str!(
            "../../../spec/testvectors/native-signatures.json"
        ))
        .unwrap();
        let v = &v["rawSignatures"];
        let bytes = |item: &serde_json::Value| {
            alloy_primitives::hex::decode(item.as_str().unwrap()).unwrap()
        };
        let mut raw = bytes(&v["framed"]);
        let mut wire = raw.as_slice();
        let got = read_raw_signatures(&mut wire, 2).unwrap();
        assert!(wire.is_empty());
        for (value, expected) in got.iter().zip(v["values"].as_array().unwrap()) {
            assert_eq!(&value[..], bytes(expected));
        }
        for i in 0..raw.len() {
            assert!(read_raw_signatures(&mut &raw[..i], 2).is_err());
        }
        for (obsolete, expected) in [(4, 2), (5, 3)] {
            let mut old = raw.clone();
            old[0] = obsolete;
            assert_eq!(
                read_raw_signatures(&mut old.as_slice(), expected)
                    .unwrap_err()
                    .to_string(),
                "signature count differs from source obligations"
            );
        }
        for bad in [0, metis_protocol::MAX_NATIVE_SIGNATURE_BYTES as u32 + 1] {
            raw[1..5].copy_from_slice(&bad.to_le_bytes());
            assert!(read_raw_signatures(&mut raw.as_slice(), 2).is_err());
        }
    }
}
